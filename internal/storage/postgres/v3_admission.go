package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"
)

// SHA-256 of the private planner version followed by "\nfresh\n".
const freshPrivateFingerprint = "sha256:3d916e523d26eda801105206b1208178304465aec565e82eed123e36b63759ff"

type admission struct {
	origin  string
	applied int
	retired bool
	empty   bool
}

const (
	groupingStep   = localHistoryStep + 1
	personalStep   = groupingStep + 1
	cleanupStep    = personalStep + 1
	spaceProofStep = cleanupStep + 1
)

func (a admission) grouping() bool { return a.applied >= groupingStep }

func (a admission) localHistory() bool { return a.applied >= localHistoryStep }

func refused(object, reason string) error {
	return &MigrationFailure{Cause: ErrInvalidMigrationState, Reason: "v3 " + object + ": " + reason}
}

func referenceText(file string) string {
	bytes, err := reference.ReadFile(file)
	if err != nil {
		panic(err)
	}
	return string(bytes)
}

var (
	catalogQuery               = referenceText("v3_catalog.sql")
	receiptQuery               = referenceText("v2_receipts.sql")
	currentPrivateMappingQuery = referenceText("v2_private_mappings.sql")
	privateMappingQuery        = strings.Replace(currentPrivateMappingQuery, "-- Historical Recall payloads", `SELECT NULL::uuid AS owner_profile_id,space_id,space_generation FROM recall_feedback_events WHERE m.source_table='recall_feedback_events' AND team_id=m.team_id AND recall_id=m.source_key->>0
 UNION ALL`, 1)
	checkpointVersions = func() []int64 {
		var out []int64
		for _, s := range strings.Fields(referenceText("v2_checkpoint.txt")) {
			v, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				panic(err)
			}
			out = append(out, v)
		}
		return out
	}()
	// PG18 can reparse an array cast or a nested AND and assign generated
	// NOT NULL names differently during a strict pg_dump/psql round trip.
	// Each object can have either exact rendering. A logical restore followed
	// by later v2 migrations mixes restored tables with newly created ones.
	checkpointCatalog      = catalogDigests("v3_catalog.sha256")
	integrityCatalog       = catalogDigests("v3_integrity.sha256")
	auditRetentionCatalog  = catalogDigests("v3_audit_retention.sha256")
	oauthRetirementCatalog = catalogDigests("v3_oauth_retirement.sha256")
	deletionCatalog        = catalogDigests("v3_deletion.sha256")
	localHistoryCatalog    = catalogDigests("v3_local_history.sha256")
	groupingCatalog        = catalogDigests("v3_grouping.sha256")
	personalCatalog        = catalogDigests("v3_personal.sha256")
	cleanupCatalog         = catalogDigests("v3_cleanup.sha256")
	spaceProofCatalog      = catalogDigests("v3_space_proof.sha256")
	dailyPartition         = regexp.MustCompile(`^operation_logs_p[0-9]{8}$`)
)

func catalogDigests(file string) map[string][]string {
	out := map[string][]string{}
	for _, line := range strings.Split(strings.TrimSpace(referenceText(file)), "\n") {
		hash, name, _ := strings.Cut(line, "  ")
		out[name] = append(out[name], hash)
	}
	return out
}

// Admission never invokes Goose. It must also work before the version table
// exists and must not initialize an apparently empty database.
type txBeginner interface {
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
}

func (b *v3Bundle) inspect(ctx context.Context, db txBeginner) (admission, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return admission{}, err
	}
	defer tx.Rollback()
	return b.classify(ctx, tx)
}

func (b *v3Bundle) classify(ctx context.Context, tx *sql.Tx) (admission, error) {
	a, err := b.readState(ctx, tx)
	// Run on preflight, locked admission and again under the table fence.
	// An empty installation has no application tables until entry commits.
	if err == nil && b.localHistory != "" && !a.empty && !a.localHistory() {
		err = verifyPendingPurges(ctx, tx)
		if err != nil && b.event != nil {
			b.event.version = V3LocalHistoryVersion
			b.event.verified(b, a)
		}
	}
	if err == nil && b.event != nil && !a.empty && a.applied < 4 {
		err = checkRecallRetirement(ctx, tx)
		if err != nil {
			b.event.version = V3RecallRetirementVersion
			b.event.verified(b, a)
		}
	}
	if err == nil && b.personal != "" && !a.empty && a.applied < cleanupStep {
		err = checkCleanupAdmission(ctx, tx, a)
	}
	if err == nil && a.applied >= cleanupStep {
		err = verifyCleanupProgress(ctx, tx, true)
	}
	if err == nil && b.historical && a.applied >= 2 {
		err = VerifyV3Lineage(ctx, tx, a.origin)
		if err == nil && a.origin == domain.V3Upgrade {
			err = verifyHistoricalProof(ctx, tx)
		}
	}
	if err != nil || b.privateFingerprint == "" {
		return a, err
	}
	actual := freshPrivateFingerprint
	if !a.empty {
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(source_fingerprint,'') FROM private_memory_migration_state WHERE singleton`).Scan(&actual); err != nil {
			return a, err
		}
	}
	if actual != b.privateFingerprint {
		return a, &MigrationFailure{Cause: privacy.ErrPrivateMemoryMigrationBlocked, Reason: "v3 private_memory_migration_state: source fingerprint changed"}
	}
	return a, nil
}

// A restored report and checkpoint can each be valid against live data
// while disagreeing with the original conversion. Only strict maintenance
// reconciles both historical inputs with the published integrity proof.
func verifyHistoricalProof(ctx context.Context, tx *sql.Tx) error {
	keys, err := retainedKeys(ctx, tx)
	if err != nil {
		return err
	}
	var report, receipt []byte
	var matches bool
	if err := tx.QueryRowContext(ctx, `SELECT s.report, m.metadata,
 COALESCE(m.metadata->'retained' = $2::jsonb, false)
 FROM private_memory_migration_state s CROSS JOIN v2_compatibility_markers m
 WHERE s.singleton AND m.marker_kind='v3_integrity' AND m.version=$1`, integrityVersion, string(keys)).Scan(&report, &receipt, &matches); err != nil {
		return err
	}
	if !matches {
		return refused("data_migration_checkpoints", "historical retention checkpoints changed")
	}
	var historical privacy.PrivateMemoryMigrationReport
	var proof integrityProof
	if json.Unmarshal(report, &historical) != nil || json.Unmarshal(receipt, &proof) != nil ||
		historical.MappingCount != proof.Total || historical.MappingsTruncated != proof.Truncated ||
		!slices.Equal(historical.Mappings, proof.Writers) {
		return refused("private_memory_migration_state", "historical writer inventory changed")
	}
	return nil
}

func (b *v3Bundle) readState(ctx context.Context, tx *sql.Tx) (admission, error) {
	var a admission
	var pathOK, extensionsOK, vectorOK bool
	if err := tx.QueryRowContext(ctx, `SELECT current_schemas(false)=ARRAY['public']::name[]
 AND current_schema()='public' AND NOT EXISTS (SELECT FROM pg_class WHERE relnamespace=pg_my_temp_schema()),
 NOT EXISTS (SELECT FROM pg_extension WHERE extname<>'plpgsql'
 AND (extnamespace<>'public'::regnamespace OR extname NOT IN ('pgcrypto','vector','pg_trgm','pg_stat_statements','pg_prewarm'))),
 EXISTS(SELECT FROM pg_extension WHERE extname='vector') OR
 (SELECT rolsuper FROM pg_roles WHERE rolname=current_user)`).Scan(&pathOK, &extensionsOK, &vectorOK); err != nil {
		return a, err
	}
	if !pathOK {
		return a, refused("search_path", "require an unshadowed public schema")
	}
	if !vectorOK {
		return a, refused("vector", "install pgvector in public before using a restricted owner")
	}
	if !extensionsOK {
		return a, refused("extensions", "unexpected extension or namespace")
	}
	// pg_get_expr and pg_get_*def render literals and identifiers using
	// session settings. Compare them in the reference dump's format.
	if _, err := tx.ExecContext(ctx, `SET LOCAL app.tx_mode='system'; SET LOCAL TIME ZONE 'UTC';
 SET LOCAL search_path=public; SET LOCAL quote_all_identifiers=off;
 SET LOCAL IntervalStyle=postgres; SET LOCAL bytea_output=hex;
 SET LOCAL DateStyle='ISO, MDY'; SET LOCAL standard_conforming_strings=on`); err != nil {
		return a, err
	}
	observed, err := readCatalog(ctx, tx)
	if err != nil {
		return a, err
	}
	if len(observed) == 0 {
		return admission{origin: domain.V3Fresh, empty: true}, nil
	}
	if observed["goose_db_version"] == "" || observed["goose_db_version_id_seq"] == "" {
		return a, refused("goose_db_version", "incomplete catalog")
	}
	history, err := readHistory(ctx, tx)
	if err != nil {
		return a, err
	}
	if len(history) == 0 && len(observed) == 2 {
		return admission{origin: domain.V3Fresh, empty: true}, nil
	}
	if len(history) == 0 {
		return a, refused("goose_db_version", "schema without migration history")
	}
	a, ordinary, err := classifyHistory(history)
	if err != nil {
		return a, err
	}
	if len(ordinary) > len(b.versions) || !slices.Equal(ordinary, b.versions[:len(ordinary)]) {
		return a, refused("goose_db_version", "unknown, unordered or newer v3 version")
	}
	return a, verifyInstalled(ctx, tx, observed, a)
}

// Both admission and the authority reader must interpret a retirement
// between ordinary steps in the same way. Only the installer owns the manifest.
func classifyHistory(history []int64) (admission, []int64, error) {
	var a admission
	a.origin = domain.V3Fresh
	var ordinary []int64
	for _, v := range history {
		if v == migrationControlRetirementMaintenanceVersion || v == V3RetirementVersion {
			if a.retired || len(ordinary) == 0 {
				return a, nil, refused("retirement", "misordered or duplicate receipt")
			}
			last := ordinary[len(ordinary)-1]
			if v == V3RetirementVersion && last < V3EntryVersion || v == migrationControlRetirementMaintenanceVersion && (last < 20260913020001 || last >= V3EntryVersion) {
				return a, nil, refused("retirement", "unexpected origin")
			}
			a.retired = true
			continue
		}
		ordinary = append(ordinary, v)
	}
	if len(ordinary) == 0 {
		return a, nil, refused("goose_db_version", "missing ordinary history")
	}
	if ordinary[0] != V3EntryVersion {
		a.origin = domain.V3Upgrade
		// v1.0 renumbered the v0.1.0 and v0.1.1 migrations. Goose retained
		// their original rows ahead of the complete renumbered history.
		v01 := []int64{2024010101, 2024010102, 2024010104, 2024010105, 2024010106, 2024010107, 2024010108}
		if len(ordinary) >= len(v01) && slices.Equal(ordinary[:len(v01)], v01) {
			ordinary = ordinary[len(v01):]
		}
		if len(ordinary) < len(checkpointVersions) || !slices.Equal(ordinary[:len(checkpointVersions)], checkpointVersions) {
			return a, nil, refused("goose_db_version", "complete the pinned v2.9.9 route and verify every prior step")
		}
		ordinary = ordinary[len(checkpointVersions):]
	} else if slices.Contains(history, migrationControlRetirementMaintenanceVersion) {
		return a, nil, refused("retirement", "historical receipt on fresh origin")
	}
	a.applied = len(ordinary)
	return a, ordinary, nil
}

func readHistory(ctx context.Context, tx gorm.ConnPool) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,version_id,is_applied FROM public.goose_db_version ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var history []int64
	var maxID int64
	for rows.Next() {
		var id, v int64
		var applied bool
		if err := rows.Scan(&id, &v, &applied); err != nil {
			return nil, err
		}
		if !applied || id <= 0 || len(history) == 0 && (v != 0 || id != 1) || len(history) > 0 && v <= 0 {
			return nil, refused("goose_db_version", "invalid initial row or unapplied step")
		}
		maxID = id
		history = append(history, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(history) == 0 {
		return nil, refused("goose_db_version", "missing zero row")
	}
	var value int64
	var called bool
	if err := tx.QueryRowContext(ctx, "SELECT last_value,is_called FROM public.goose_db_version_id_seq").Scan(&value, &called); err != nil {
		return nil, err
	}
	// Even a rolled-back first entry can allocate an ID. PostgreSQL never
	// rolls nextval back. Only committed rows describe migration history.
	if !called || value < maxID {
		return nil, refused("goose_db_version_id_seq", "inconsistent Goose sequence")
	}
	return history[1:], nil
}

// Entry replaces only the assessment placement trigger. The relation must
// match the exact v2 digest until entry and this exact digest afterwards.
const v3AssessmentsDigest = "984c8de9eab4a0f618eafbb648bb934c46ab7e275c3fc6827bdd50447ef90e72"

func readCatalog(ctx context.Context, tx *sql.Tx) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, catalogQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	observed := map[string]string{}
	for rows.Next() {
		var name, digest string
		if err := rows.Scan(&name, &digest); err != nil {
			return nil, err
		}
		if dailyPartition.MatchString(name) {
			name = "operation_logs_pYYYYMMDD"
			if previous := observed[name]; previous != "" && previous != digest {
				return nil, refused(name, "inconsistent partition schema")
			}
		}
		allowed, known := checkpointCatalog[name]
		if !known && spaceProofCatalog[name] == nil && personalCatalog[name] == nil && cleanupCatalog[name] == nil && integrityCatalog[name] == nil && auditRetentionCatalog[name] == nil && deletionCatalog[name] == nil && localHistoryCatalog[name] == nil && groupingCatalog[name] == nil {
			return nil, refused("catalog", "unexpected object (identifier omitted)")
		}
		if !slices.Contains(spaceProofCatalog[name], digest) && !slices.Contains(personalCatalog[name], digest) && !slices.Contains(cleanupCatalog[name], digest) && !slices.Contains(groupingCatalog[name], digest) && !slices.Contains(localHistoryCatalog[name], digest) && !slices.Contains(auditRetentionCatalog[name], digest) && !slices.Contains(deletionCatalog[name], digest) && !slices.Contains(allowed, digest) && !slices.Contains(integrityCatalog[name], digest) && !slices.Contains(oauthRetirementCatalog[name], digest) && !(name == transferGuardName && digest == retiredTransferGuardDigest) && !(name == "semantic_assessments" && digest == v3AssessmentsDigest) {
			return nil, refused(name, "catalog differs from checkpoint")
		}
		observed[name] = digest
	}
	return observed, rows.Err()
}

func verifyInstalled(ctx context.Context, tx *sql.Tx, observed map[string]string, a admission) error {
	for name, hashes := range spaceProofCatalog {
		if slices.Contains(hashes, observed[name]) != (a.applied >= spaceProofStep) {
			return refused(name, "deletion space proof catalog disagrees with journal")
		}
	}
	for name, hashes := range cleanupCatalog {
		if slices.Contains(hashes, observed[name]) != (a.applied >= cleanupStep) {
			return refused(name, "cleanup catalog disagrees with journal")
		}
	}
	for name, hashes := range personalCatalog {
		if (a.applied >= spaceProofStep && spaceProofCatalog[name] != nil) || (a.applied >= cleanupStep && cleanupCatalog[name] != nil) {
			continue
		}
		if slices.Contains(hashes, observed[name]) != (a.applied >= personalStep) {
			return refused(name, "personal credential catalog disagrees with journal")
		}
	}
	// Each changed object has an exact post-migration digest or an explicit
	// absence. Reject a new shape under an older journal, including on restart.
	for name, hashes := range groupingCatalog {
		if a.applied >= personalStep && personalCatalog[name] != nil {
			continue
		}
		digest := observed[name]
		if a.grouping() {
			if digest == "" && hashes[0] == "-" {
				continue
			}
			if !slices.Contains(hashes, digest) {
				return refused(name, "grouping catalog disagrees with journal")
			}
		} else if digest != "" && slices.Contains(hashes, digest) {
			return refused(name, "unrecorded grouping schema")
		}
	}
	for name, hashes := range localHistoryCatalog {
		if a.applied >= personalStep && personalCatalog[name] != nil {
			continue
		}
		if a.grouping() && groupingCatalog[name] != nil {
			continue
		}
		if a.localHistory() {
			if !(observed[name] == "" && hashes[0] == "-") && !slices.Contains(hashes, observed[name]) {
				return refused(name, "local history catalog disagrees with journal")
			}
		} else if observed[name] != "" && slices.Contains(hashes, observed[name]) {
			return refused(name, "unrecorded local history schema")
		}
	}
	for name, hashes := range deletionCatalog {
		if (a.applied >= personalStep && personalCatalog[name] != nil) || (a.grouping() && groupingCatalog[name] != nil) || (a.localHistory() && localHistoryCatalog[name] != nil) {
			continue
		}
		if name == "operation_logs_pYYYYMMDD" && observed[name] == "" {
			continue
		}
		if a.applied >= 6 {
			if !(observed[name] == "" && hashes[0] == "-") && !slices.Contains(hashes, observed[name]) {
				return refused(name, "local deletion catalog disagrees with journal")
			}
		} else if observed[name] != "" && slices.Contains(hashes, observed[name]) {
			return refused(name, "unrecorded local deletion schema")
		}
	}
	if !(a.applied >= 6 && deletionCatalog["semantic_assessments"] != nil) && (observed["semantic_assessments"] == v3AssessmentsDigest) != (a.applied > 0) {
		return refused("semantic_assessments", "placement trigger and entry history disagree")
	}
	for name, hashes := range auditRetentionCatalog {
		if (a.applied >= personalStep && personalCatalog[name] != nil) || (a.grouping() && groupingCatalog[name] != nil) || (a.localHistory() && localHistoryCatalog[name] != nil) || (a.applied >= 6 && deletionCatalog[name] != nil) {
			continue
		}
		if slices.Contains(hashes, observed[name]) != (a.applied >= 5) {
			return refused(name, "audit retention and catalog disagree")
		}
	}
	for name, hashes := range oauthRetirementCatalog {
		if (a.applied >= personalStep && personalCatalog[name] != nil) || (a.grouping() && groupingCatalog[name] != nil) || (a.localHistory() && localHistoryCatalog[name] != nil) || (a.applied >= 6 && deletionCatalog[name] != nil) {
			continue
		}
		if slices.Contains(hashes, observed[name]) != (a.applied >= 3) {
			return refused(name, "OAuth retirement and catalog disagree")
		}
	}
	for name, hashes := range integrityCatalog {
		if (a.applied >= personalStep && personalCatalog[name] != nil) || (a.grouping() && groupingCatalog[name] != nil) || (a.localHistory() && localHistoryCatalog[name] != nil) || (a.applied >= 6 && deletionCatalog[name] != nil) {
			continue
		}
		if slices.Contains(hashes, observed[name]) != (a.applied >= 2) {
			return refused(name, "integrity migration and catalog disagree")
		}
	}
	if a.applied < 6 && (observed[transferGuardName] == retiredTransferGuardDigest) != (a.applied >= 4) {
		return refused("transfer_guard", "Recall retirement and transfer guard disagree")
	}
	for name := range checkpointCatalog {
		if (a.applied >= personalStep && personalCatalog[name] != nil) || (a.grouping() && groupingCatalog[name] != nil) || (a.localHistory() && localHistoryCatalog[name] != nil) || (a.applied >= 6 && deletionCatalog[name] != nil) {
			continue
		}
		if name == "recall_feedback_events" || name == "recall_outcomes" || name == "recall_rerank_outcomes" {
			if (observed[name] == "") != (a.applied >= 4) {
				return refused(name, "Recall retirement and catalog disagree")
			}
			continue
		}
		if name == "operation_logs_pYYYYMMDD" {
			continue
		}
		if strings.HasPrefix(name, "v2_migration_") {
			if (observed[name] != "") == a.retired {
				return refused("retirement", "detached tables and receipt disagree")
			}
		} else if observed[name] == "" {
			return refused(name, "catalog and history disagree")
		}
	}
	var partitions, ann, extensions bool
	if err := tx.QueryRowContext(ctx, `SELECT
 NOT EXISTS(SELECT FROM pg_inherits i JOIN pg_class c ON c.oid=i.inhrelid
  WHERE i.inhparent='public.operation_logs'::regclass AND
   (i.inhdetachpending OR c.relnamespace<>'public'::regnamespace OR
    CASE WHEN c.relname='operation_logs_pdefault' THEN pg_get_expr(c.relpartbound,c.oid)<>'DEFAULT'
    WHEN c.relname ~ '^operation_logs_p[0-9]{8}$' THEN
    pg_get_expr(c.relpartbound,c.oid)<>format('FOR VALUES FROM (%L) TO (%L)',right(c.relname,8)::date::timestamptz,(right(c.relname,8)::date+1)::timestamptz)
    ELSE true END)),
 NOT EXISTS(SELECT FROM pg_index i JOIN pg_class idx ON idx.oid=i.indexrelid
    JOIN pg_class t ON t.oid=i.indrelid JOIN pg_am am ON am.oid=idx.relam
    WHERE t.relnamespace='public'::regnamespace AND am.amname='hnsw' AND
    (NOT i.indislive OR idx.relowner<>t.relowner OR NOT EXISTS (
      SELECT FROM search_index_generations g JOIN pg_opclass op ON op.oid=i.indclass[0]
      JOIN embedding_contracts contract ON contract.embedding_contract_id=g.embedding_contract_id
      CROSS JOIN LATERAL (SELECT left(replace(g.embedding_contract_id::text,'-',''),12)||'_'||
        g.embedding_dimensions||'_'||g.ann_strategy||'_idx' AS suffix) n
      WHERE contract.dimensions=g.embedding_dimensions AND op.opcname=g.operator_class
        AND i.indnkeyatts=1 AND i.indnatts=1 AND NOT i.indisunique
        -- The existing search bootstrap rebuilds an interrupted active derived
        -- index. Never relax the definition or the required search index.
        AND ((i.indisvalid AND i.indisready) OR ($1 AND NOT i.indisvalid
          AND g.activation_state='active' AND t.relname IN ('topic_embeddings','recall_heading_vectors')))
        AND g.physical_index_name IN ('search_'||n.suffix,'v2_search_'||n.suffix)
        AND CASE t.relname
          WHEN 'search_documents' THEN idx.relname IN ('search_'||n.suffix,g.physical_index_name)
          WHEN 'topic_embeddings' THEN idx.relname='topic_'||n.suffix
          WHEN 'recall_heading_vectors' THEN idx.relname='heading_'||n.suffix
          ELSE false END
        AND idx.reloptions=ARRAY['m='||g.hnsw_m,'ef_construction='||g.hnsw_ef_construction]
        AND pg_get_expr(i.indpred,i.indrelid)=format(
          '((embedding_contract_id = %L::uuid) AND (embedding_dimensions = %s)%s AND (embedding IS NOT NULL))',
          g.embedding_contract_id, g.embedding_dimensions,
          CASE t.relname WHEN 'search_documents' THEN ' AND (search_state = ''current''::text)' ELSE '' END)
        AND CASE g.ann_strategy
          WHEN 'vector_hnsw' THEN g.operator_class='vector_cosine_ops' AND
            pg_get_expr(i.indexprs,i.indrelid)=format('(embedding)::vector(%s)',g.embedding_dimensions)
          WHEN 'halfvec_hnsw' THEN g.operator_class='halfvec_cosine_ops' AND
            pg_get_expr(i.indexprs,i.indrelid)=format('(embedding)::halfvec(%s)',g.embedding_dimensions)
          WHEN 'binary_hnsw' THEN g.operator_class='bit_hamming_ops' AND
            pg_get_expr(i.indexprs,i.indrelid)=format('(binary_quantize(embedding))::bit(%s)',g.embedding_dimensions)
          ELSE false END ))),
 (SELECT count(*)=2 FROM pg_extension WHERE extname IN ('pgcrypto','vector') AND extnamespace='public'::regnamespace)`, a.applied > 0).Scan(&partitions, &ann, &extensions); err != nil {
		return err
	}
	if !partitions {
		return refused("operation_logs", "invalid partition bounds")
	}
	if !ann {
		return refused("search_index_generations", "incompatible ANN index")
	}
	if !extensions {
		return refused("extensions", "pgcrypto and vector are required")
	}
	state := "topic_maintenance_state"
	if a.grouping() {
		state = "equivalence_maintenance_state"
	}
	var complete bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM heading_maintenance WHERE singleton)
 AND EXISTS(SELECT FROM `+state+` WHERE singleton)
 AND EXISTS(SELECT FROM security_settings WHERE id)
 AND EXISTS(SELECT FROM app_config WHERE key='update_time')`).Scan(&complete); err != nil {
		return err
	}
	if !complete {
		return refused("initialization", "incomplete defaults or private history")
	}
	if a.applied >= 2 {
		return verifyIntegrity(ctx, tx, a)
	}
	var marker bool
	if err := tx.QueryRowContext(ctx, `SELECT count(*)=$1 AND count(*) FILTER(WHERE marker_kind=$2 AND version=$3 AND status='compatible'
   AND metadata->>'entry'='20261226010001')=$1 FROM v2_compatibility_markers WHERE marker_kind LIKE 'v3%'`,
		a.applied, a.origin, domain.V3AuthorityVersion).Scan(&marker); err != nil {
		return err
	}
	if !marker {
		return refused("v3 authority", "origin or entry receipt mismatch")
	}
	return VerifyV3Lineage(ctx, tx, a.origin)
}

// VerifyV3Lineage validates historical input at entry, upgrade and explicit
// operator inspections. Normal operation after integrity uses verifyIntegrity.
func VerifyV3Lineage(ctx context.Context, tx gorm.ConnPool, origin string) error {
	// Historical inspection can run before entry or between committed steps.
	a := admission{origin: origin}
	if err := tx.QueryRowContext(ctx, `SELECT CASE
 WHEN to_regclass('public.equivalence_maintenance_state') IS NOT NULL THEN $3::integer
 WHEN to_regclass('public.historical_team_origins') IS NOT NULL THEN $1::integer
 WHEN to_regclass('public.team_deletions') IS NOT NULL THEN 6
 WHEN EXISTS (SELECT FROM goose_db_version WHERE version_id=$2 AND is_applied) THEN 4 ELSE 0 END`,
		localHistoryStep, V3RecallRetirementVersion, groupingStep).Scan(&a.applied); err != nil {
		return err
	}
	if a.localHistory() {
		if err := verifyLocalHistory(ctx, tx); err != nil {
			return err
		}
	}
	switch origin {
	case domain.V3Upgrade:
		if err := verifyV2CheckpointReceipts(ctx, tx, a); err != nil {
			return err
		}
	case domain.V3Fresh:
		var initialized bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM private_memory_migration_state
 WHERE singleton AND phase='complete' AND planner_version='v3-fresh' AND source_fingerprint=$1 AND report='{}'::jsonb)`, freshPrivateFingerprint).Scan(&initialized); err != nil {
			return err
		}
		if !initialized {
			return refused("initialization", "incomplete defaults or private history")
		}
		var invented bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM v2_compatibility_markers WHERE marker_kind IN ('v2_cutover','feature_storage','topic_storage','evidence_only'))
   OR EXISTS(SELECT FROM data_migration_runs) OR EXISTS(SELECT FROM data_migration_checkpoints)
   OR EXISTS(SELECT FROM private_memory_migration_constraints)`).Scan(&invented); err != nil {
			return err
		}
		if invented {
			return refused("v3 authority", "unexpected historical lineage on fresh database")
		}
	default:
		return refused("v3 authority", "unknown origin")
	}
	var report []byte
	if err := tx.QueryRowContext(ctx, "SELECT report FROM private_memory_migration_state WHERE singleton").Scan(&report); err != nil {
		return err
	}
	if a.applied >= 6 {
		if err := verifyDeletionReceipts(ctx, tx, a); err != nil {
			return err
		}
	}
	return verifyPrivateMappings(ctx, tx, a, report)
}

// At earlier checkpoints the original activation inventory is still the
// authority. Validate it under lock before replacing it with local proof.
func verifyActivationInventory(ctx context.Context, tx gorm.ConnPool, origin string) error {
	var invalid bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
   SELECT FROM team_transfer_jobs j
   LEFT JOIN team_transfer_fences f ON f.job_id=j.id AND f.direction='destination' AND f.state='active'
   WHERE (f.job_id IS NOT NULL OR (j.direction='destination' AND j.body->'activated'='true'::jsonb))
   AND (j.direction='destination' AND f.team_id=j.team_id AND j.body->'activated'='true'::jsonb
     AND j.body#>>'{review,inventory,team_id}'=j.team_id::text
     AND jsonb_typeof(j.body#>'{review,inventory,categories}')='array'
     AND jsonb_path_query_array(j.body,'$.review.inventory.categories[*] ? (@.name == "private_memory_migration_records").rows')
       =jsonb_build_array((SELECT count(*) FROM private_memory_migration_records WHERE team_id=j.team_id))
   ) IS NOT TRUE)
   -- The v2 checkpoint accounts for every local move. Fresh hosts have
   -- none, even when a restore loses both the transfer job and its fence.
   OR ($1 AND EXISTS (SELECT FROM private_memory_migration_records m
       WHERE NOT m.completed OR NOT EXISTS (SELECT FROM team_transfer_fences f
         WHERE f.team_id=m.team_id AND f.direction='destination' AND f.state='active')))`, origin == domain.V3Fresh).Scan(&invalid); err != nil {
		return err
	}
	if invalid {
		return refused("private_memory_migration_records", "incomplete imported private migration inventory")
	}

	return nil
}

func verifyPrivateMappings(ctx context.Context, tx gorm.ConnPool, a admission, report []byte) error {
	if !a.localHistory() {
		if err := verifyActivationInventory(ctx, tx, a.origin); err != nil {
			return err
		}
	}
	// Erasure selects by original writer, including through a parent ingest or
	// source. Verify attribution against the same owner aliases as the converter.
	// Sealing advances the space generation before purge. Erasure deletes the
	// targeted records and rebases surviving mappings and records together.
	query := privateMappingQuery
	if a.applied >= 4 {
		query = currentPrivateMappingQuery
	}
	rows, err := tx.QueryContext(ctx, a.historicalIdentityQuery(query), string(report))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, source, table, space string
		var raw json.RawMessage
		var original, destination sql.NullString
		var valid bool
		if err := rows.Scan(&id, &source, &table, &raw, &space, &original, &destination, &valid); err != nil {
			return err
		}
		// Check every move, including non-Evidence rows. Relabeling a copy
		// would otherwise hide it from Trace. Use the converter's compact JSON key.
		key, err := json.Marshal(raw)
		if err != nil || id != privacy.PrivateMigrationRecordID(source, table, string(key), space) {
			return refused("private_memory_migration_records", "invalid private migration identity")
		}
		if !valid || (original.Valid && privacy.PrivateMigrationCopyID(space, original.String) != destination.String) {
			return refused("private_memory_migration_records", "invalid private migration destination or owner")
		}
	}
	return rows.Err()
}

// Recompute the feature receipt in the executor's original pg_class.relname
// order. Live rows can change after the cutover.
func verifyV2CheckpointReceipts(ctx context.Context, tx gorm.ConnPool, a admission) error {
	rows, err := tx.QueryContext(ctx, `SELECT work_unit,row_count,fingerprint FROM data_migration_checkpoints
 WHERE migration_version=20261113010001 AND phase='snapshot' ORDER BY work_unit COLLATE "C"`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var source string
	for rows.Next() {
		var table, fingerprint string
		var count int64
		if err := rows.Scan(&table, &count, &fingerprint); err != nil {
			return err
		}
		source = advanceFeatureFingerprint(source, []byte(fmt.Sprintf("%s\n%d\n%s", table, count, fingerprint)))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	inventory := sha256.Sum256([]byte(FeatureStorageLayout + "\n" + featureSourceInventory))
	var valid bool
	var report []byte
	if err := tx.QueryRowContext(ctx, originSQL(receiptQuery, a.localHistory()), "sha256:"+source, fmt.Sprintf("sha256:%x", inventory)).Scan(&valid, &report); err != nil {
		return err
	}
	if !valid || !validPrivateReport(report) {
		return refused("v2.9.9", "missing or incompatible cutover or data migration receipts")
	}
	keys, err := retainedKeys(ctx, tx)
	if err != nil {
		return err
	}
	return verifyRetained(ctx, tx, keys, a)
}

// The private command decodes the original preflight report on every read.
// Its status was pending when saved. Completion lives in the singleton phase.
// Only a verified empty conversion can omit the report.
func validPrivateReport(raw []byte) bool {
	if raw == nil {
		return true
	}
	var report privacy.PrivateMemoryMigrationReport
	if json.Unmarshal(raw, &report) != nil || report.Status != "pending" || len(report.Tables) == 0 || report.Mappings == nil {
		return false
	}
	for _, table := range report.Tables {
		if table.Name == "" || table.PrivateRows < 0 {
			return false
		}
	}
	shown := int64(len(report.Mappings))
	return report.MappingCount >= shown && report.MappingsTruncated == (report.MappingCount > shown) &&
		report.SupportCopyCount >= 0 && report.HandleMappingCount >= 0
}
