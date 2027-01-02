package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/domain"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"
	"gorm.io/gorm"
)

const integrityVersion = "dense-mem.v3.integrity.v1"

// This is a host-local receipt. Only immutable attribution goes into it.
// Placement, erasure and live access still use the current rows.
type integrityProof struct {
	Origin    string                               `json:"origin"`
	Step      int64                                `json:"step"`
	Writers   []privacy.PrivateMemoryWriterMapping `json:"ownership_mappings"`
	Total     int64                                `json:"ownership_mapping_count"`
	Truncated bool                                 `json:"ownership_mappings_truncated"`
	Retained  json.RawMessage                      `json:"retained"`
	Mappings  inventoryDigest                      `json:"mappings"`
	Holds     inventoryDigest                      `json:"holds"`
}

type inventoryDigest struct {
	Count  int64  `json:"count"`
	Digest string `json:"digest"`
}

// VerifyV3Authority runs inside the caller's repeatable read system snapshot.
// The installer has already checked the full source manifest and catalog.
func VerifyV3Authority(ctx context.Context, tx gorm.ConnPool, origin string) error {
	history, err := readHistory(ctx, tx)
	if err != nil {
		return err
	}
	a, versions, err := classifyHistory(history)
	if err != nil {
		return err
	}
	if a.origin != origin || len(versions) < spaceProofStep || versions[0] != V3EntryVersion || versions[1] != V3IntegrityVersion || versions[2] != V3OAuthRetirementVersion || versions[3] != V3RecallRetirementVersion || versions[4] != V3AuditRetentionVersion || versions[5] != V3DeletionVersion || versions[6] != V3LocalHistoryVersion || versions[7] != V3GroupingVersion || versions[8] != V3PersonalVersion || versions[9] != V3CleanupVersion || versions[10] != V3SpaceProofVersion {
		return refused("v3 authority", "missing integrity history or incompatible origin")
	}
	for i := spaceProofStep; i < len(versions); i++ {
		if versions[i] <= versions[i-1] {
			return refused("v3 authority", "invalid subsequent history")
		}
	}
	var retiredOK bool
	if err := tx.QueryRowContext(ctx, `SELECT bool_and((to_regclass('public.'||name) IS NULL)=$1)
 FROM unnest($2::text[]) name`, a.retired, pq.Array(controlTables)).Scan(&retiredOK); err != nil {
		return err
	}
	if !retiredOK {
		return refused("retirement", "detached tables and receipt disagree")
	}
	return verifyIntegrity(ctx, tx, a)
}

var controlTables = func() []string {
	var names []string
	for name := range checkpointCatalog {
		if strings.HasPrefix(name, "v2_migration_") {
			names = append(names, name)
		}
	}
	return names
}()

func publishIntegrity(ctx context.Context, tx *sql.Tx, origin, ddl string) error {
	proof := integrityProof{Origin: origin, Step: V3IntegrityVersion, Writers: []privacy.PrivateMemoryWriterMapping{}, Retained: json.RawMessage("[]")}
	if origin == domain.V3Upgrade {
		// Keep the original cursor. Newer rows may already have displaced
		// that key from the end of the table since the v2 conversion.
		var raw []byte
		if err := tx.QueryRowContext(ctx, "SELECT report FROM private_memory_migration_state WHERE singleton").Scan(&raw); err != nil {
			return err
		}
		var report privacy.PrivateMemoryMigrationReport
		if err := json.Unmarshal(raw, &report); err != nil {
			return refused("private_memory_migration_state", "unreadable writer inventory")
		}
		if report.Mappings != nil {
			proof.Writers = report.Mappings
		}
		proof.Total, proof.Truncated = report.MappingCount, report.MappingsTruncated
		keys, err := retainedKeys(ctx, tx)
		if err != nil {
			return err
		}
		proof.Retained = keys
	}
	var err error
	proof.Mappings, err = mappingDigest(ctx, tx, false)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, ddl); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `CREATE POLICY v3_publish ON public.v2_compatibility_markers FOR INSERT WITH CHECK (
   current_setting('app.tx_mode',true)='system' AND status='compatible' AND
   ((marker_kind='v3_integrity' AND version='dense-mem.v3.integrity.v1') OR
    (marker_kind='v3_hold_page' AND version ~ '^dense-mem[.]v3[.]holds[.]v1[.][0-9]{19}$')))`); err != nil {
		return err
	}
	if origin == domain.V3Upgrade {
		proof.Holds, err = publishHolds(ctx, tx)
		if err != nil {
			return err
		}
	}
	body, err := json.Marshal(proof)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO public.v2_compatibility_markers(marker_kind,version,status,metadata,gate_report_hash)
 SELECT 'v3_integrity',$1,'compatible',$2::jsonb,encode(sha256(convert_to($2::jsonb::text,'UTF8')),'hex')`, integrityVersion, string(body)); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DROP POLICY v3_publish ON public.v2_compatibility_markers")
	return err
}

// Do not bind the destination generation or the time of a purge. Both change
// during legitimate erasure. The placement query checks them against live data.
const mappingFingerprint = `sha256(convert_to(jsonb_build_array(m.record_id,m.team_id,m.source_table,m.source_key,
   m.source_space_id,m.source_generation,m.original_membership_ids,m.destination_space_id,m.destination_key,
   m.destination_membership_id,m.supporting_copy,m.sealed,m.projection_rebuilt)::text,'UTF8'))`

func mappingDigest(ctx context.Context, tx gorm.ConnPool, local bool) (inventoryDigest, error) {
	return digestRows(ctx, tx, originSQL(`SELECT `+mappingFingerprint+`
 FROM private_memory_migration_records m
 WHERE NOT EXISTS(SELECT FROM historical_team_origins f WHERE f.team_id=m.team_id)
 ORDER BY m.record_id`, local))
}

func digestRows(ctx context.Context, tx gorm.ConnPool, query string) (inventoryDigest, error) {
	var result inventoryDigest
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	hash := sha256.New()
	for rows.Next() {
		var fingerprint []byte
		if err := rows.Scan(&fingerprint); err != nil {
			return result, err
		}
		hash.Write(fingerprint)
		result.Count++
	}
	result.Digest = fmt.Sprintf("%x", hash.Sum(nil))
	return result, rows.Err()
}

func verifyIntegrity(ctx context.Context, tx gorm.ConnPool, a admission) error {
	origin := a.origin
	markers := 2
	if a.localHistory() {
		markers++
	}
	var body []byte
	var valid bool
	err := tx.QueryRowContext(ctx, `SELECT
   (SELECT metadata FROM v2_compatibility_markers WHERE marker_kind='v3_integrity' AND version=$3),
   count(*) FILTER(WHERE marker_kind=$1 AND version=$2 AND status='compatible' AND metadata->>'entry'='20261226010001')=1
   AND count(*) FILTER(WHERE marker_kind='v3_integrity' AND version=$3 AND status='compatible'
      AND gate_report_hash=encode(sha256(convert_to(metadata::text,'UTF8')),'hex'))=1
   AND count(*) FILTER(WHERE marker_kind<>'v3_hold_page')=$4
 FROM v2_compatibility_markers WHERE marker_kind LIKE 'v3%'`, origin, domain.V3AuthorityVersion, integrityVersion, markers).Scan(&body, &valid)
	if err != nil {
		return err
	}
	var proof integrityProof
	if !valid || json.Unmarshal(body, &proof) != nil || proof.Origin != origin || proof.Step != V3IntegrityVersion {
		return refused("v3 authority", "invalid origin or integrity receipt")
	}
	if a.applied >= 6 {
		if err := verifyDeletionReceipts(ctx, tx, a); err != nil {
			return err
		}
	}
	if err := verifyWriterInventory(ctx, tx, proof, body, a); err != nil {
		return err
	}
	if err := verifyPrivateMappings(ctx, tx, a, body); err != nil {
		return err
	}
	if a.localHistory() {
		if err := verifyLocalHistory(ctx, tx); err != nil {
			return err
		}
	}
	mappings, err := mappingDigest(ctx, tx, a.localHistory())
	if err != nil {
		return err
	}
	if proof.Mappings != mappings {
		return refused("private_memory_migration_records", "local mapping identity or ownership changed")
	}
	if origin == domain.V3Upgrade {
		if err := verifyRetained(ctx, tx, proof.Retained, a); err != nil {
			return err
		}
	} else if proof.Total != 0 || string(proof.Retained) != "[]" || proof.Holds != (inventoryDigest{}) || mappings.Count != 0 {
		return refused("v3 authority", "unexpected local history on fresh installation")
	}
	return verifyHolds(ctx, tx, proof.Holds, a)
}

func verifyWriterInventory(ctx context.Context, tx gorm.ConnPool, p integrityProof, body []byte, a admission) error {
	n := int64(len(p.Writers))
	if p.Writers == nil || n > 1000 || n > p.Total || p.Truncated != (p.Total > n) {
		return refused("private_memory_migration_records", "invalid writer inventory")
	}
	if n == 0 {
		return nil
	}
	var ok bool
	if err := tx.QueryRowContext(ctx, a.historicalIdentityQuery(`WITH writers AS (
 SELECT * FROM jsonb_to_recordset($1::jsonb->'ownership_mappings')
 AS w(team_id uuid,source_space_id uuid,source_generation bigint,original_owner_id uuid,owner_membership_id uuid))
 SELECT count(*)=$2 AND count(DISTINCT (w.team_id,w.source_space_id,w.owner_membership_id))=$2 FROM writers w
 JOIN ownership_aliases a ON a.team_id=w.team_id AND a.legacy_owner_id=w.original_owner_id
 JOIN team_memberships u ON u.team_id=w.team_id AND u.actor_identity_id=a.canonical_identity_id AND u.id=w.owner_membership_id
 JOIN memory_spaces s ON s.team_id=w.team_id AND s.id=w.source_space_id AND s.kind='private' AND s.generation>=w.source_generation
 WHERE w.source_generation>0 AND NOT EXISTS (SELECT FROM historical_team_origins f
 WHERE f.team_id=w.team_id)`), string(body), n).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return refused("private_memory_migration_records", "unverified writer identity")
	}
	return nil
}

func retainedKeys(ctx context.Context, tx gorm.ConnPool) (json.RawMessage, error) {
	var keys []byte
	err := tx.QueryRowContext(ctx, `SELECT jsonb_agg(jsonb_build_object('work_unit',work_unit,'rows',row_count,'last_key',cursor) ORDER BY work_unit)
      FROM data_migration_checkpoints WHERE phase='verify' AND
       ((migration_version=20261113010001 AND work_unit IN ('private_memory_legal_holds','private_memory_erasure_operations',
        'private_memory_erasure_idempotency_keys','private_memory_erased_operations','private_memory_retention_runs'))
        OR (migration_version=20261124010001 AND work_unit IN ('translated_topic_markers','retired_definition_markers')))`).Scan(&keys)
	return keys, err
}

func verifyRetained(ctx context.Context, tx gorm.ConnPool, keys json.RawMessage, a admission) error {
	query := originSQL(referenceText("v3_retained.sql"), a.localHistory())
	if a.grouping() {
		query = strings.NewReplacer("historical_topic_marker_dispositions", "historical_migration_markers", "'translated_active_topic'", "'translated'").Replace(query)
	}
	var ok bool
	if err := tx.QueryRowContext(ctx, query, string(keys)).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return refused("v2.9.9", "incomplete retained records")
	}
	return nil
}

// VerifyDeletionIntegrity reuses the startup proof before and after local
// removal. A purge receipt cannot explain a row missing before deletion.
func VerifyDeletionIntegrity(ctx context.Context, tx gorm.ConnPool) error {
	var origin string
	if err := tx.QueryRowContext(ctx, `SELECT metadata->>'origin' FROM v2_compatibility_markers
 WHERE marker_kind='v3_integrity' AND version=$1`, integrityVersion).Scan(&origin); err != nil {
		return err
	}
	a := admission{origin: origin, applied: groupingStep}
	if origin != domain.V3Upgrade && origin != domain.V3Fresh {
		return refused("v3 authority", "invalid origin")
	}
	return verifyIntegrity(ctx, tx, a)
}

// Bind the non-content receipts to the immutable audit record. These
// identities outlive the child rows, including after an independent erasure.
// Order UUIDs and use the C collation so a restore has the same digest.
const deletionProofSQL = `SELECT encode(sha256(convert_to(string_agg(payload, E'\n'
 ORDER BY payload COLLATE "C"),'UTF8')),'hex') FROM (
 SELECT jsonb_build_array('link',team_id,relation_name,row_id,link_name,target_id)::text payload
 FROM detached_memory_links WHERE team_id=d.team_id
 UNION ALL
 SELECT jsonb_build_array('record',team_id,record_id,disposition,human_memberships)::text
 FROM retained_team_records WHERE team_id=d.team_id) receipts`

func DeletionAuditProof(ctx context.Context, tx gorm.ConnPool, teamID string) (int64, string, error) {
	var count int64
	var digest string
	err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM retained_team_records r
 WHERE r.team_id=d.team_id AND r.disposition='mixed'),coalesce((`+deletionProofSQL+`),'')
 FROM team_deletions d WHERE d.team_id=$1`, teamID).Scan(&count, &digest)
	return count, digest, err
}

// Match the ordered tuples in the space proof migration. The checksum covers
// empty spaces too, without assuming that every membership had a space.
const spaceChecksumSQL = `encode(sha256(convert_to(string_agg(
 jsonb_build_array(team_id,space_id,owner_membership_id,generation,migration_archive)::text,
 E'\n' ORDER BY space_id),'UTF8')),'hex')`

// DeletionSpaceChecksum records the locked, live inventory before removal.
func DeletionSpaceChecksum(ctx context.Context, tx gorm.ConnPool, teamID string) (string, error) {
	var checksum string
	err := tx.QueryRowContext(ctx, `SELECT `+spaceChecksumSQL+` FROM (
 SELECT team_id,id AS space_id,owner_membership_id,generation,migration_archive
 FROM memory_spaces WHERE team_id=$1) spaces`, teamID).Scan(&checksum)
	return checksum, err
}

// The deletion prefix checks the original projection and disposal receipts.
// After conversion, a protected team/event key and the same space or a prior
// omission must account for every inherited audit mapping.
const legacyOmissions = ` OR EXISTS(SELECT FROM private_memory_migration_records m LEFT JOIN migration_record_omissions b USING(record_id)
 LEFT JOIN team_transfer_fences f ON f.team_id=m.team_id AND f.direction='destination' AND f.state='active'
 LEFT JOIN team_transfer_history h ON h.job_id=f.job_id AND h.source_event_id::text=m.destination_key->>0
 WHERE m.completed AND m.source_table IN ('audit_log','search_documents') AND (
  (b.record_id IS NOT NULL AND (b.team_id<>m.team_id OR b.source_table<>m.source_table OR b.destination_key<>m.destination_key
   OR b.destination_space_id<>m.destination_space_id OR (b.transfer_job_id IS NOT NULL AND b.transfer_job_id IS DISTINCT FROM f.job_id)))
  -- A search omission is an observation, not a claim about why a row is gone.
  -- Only audit events require proof against the local transfer history.
  OR (m.source_table='audit_log' AND (
    (h.source_event_id IS NOT NULL AND (h.team_id<>m.team_id OR h.memory_space_id IS DISTINCT FROM m.destination_space_id OR b.record_id IS NOT NULL
     OR NOT EXISTS(SELECT FROM team_transfer_jobs j WHERE j.id=h.job_id AND j.team_id=h.team_id AND j.direction='destination' AND j.body->'activated'='true'::jsonb)))
    -- A projected event existed after conversion, even if its copy was later disposed.
    OR (b.record_id IS NOT NULL AND EXISTS(
      SELECT FROM team_transfer_jobs j JOIN team_transfer_record_copies c ON c.job_id=j.id
      WHERE j.id=f.job_id AND j.team_id=m.team_id AND j.direction='destination' AND j.body->'activated'='true'::jsonb
       AND j.body#>'{review,inventory,categories}'->c.section->>'name'='audit_log'
       AND c.copy_id=dense_mem_transfer_copy_key('audit_log',m.destination_key)))
    OR (f.job_id IS NOT NULL AND h.source_event_id IS NULL AND b.record_id IS NULL)
    OR (h.source_event_id IS NULL AND b.record_id IS NULL
      AND NOT EXISTS(SELECT FROM audit_log a WHERE a.team_id=m.team_id AND a.id::text=m.destination_key->>0))))))
 OR EXISTS (SELECT FROM team_transfer_copies c WHERE c.disposal_receipt LIKE 'local-deletion:%'
   AND NOT EXISTS(SELECT FROM team_deletions d JOIN retired_memory_spaces r USING(team_id)
    WHERE d.team_id=c.team_id AND c.disposal_receipt='local-deletion:'||d.deletion_id::text
    AND r.space_id=c.space_id AND r.owner_membership_id IS NOT DISTINCT FROM c.owner_membership_id))
`
const localOmissions = ` OR EXISTS (
 SELECT FROM private_memory_migration_records m
 LEFT JOIN migration_record_omissions b USING(record_id)
 LEFT JOIN historical_team_origins f ON f.team_id=m.team_id
 LEFT JOIN historical_audit_events h ON h.team_id=m.team_id AND h.source_event_id::text=m.destination_key->>0
 WHERE m.completed AND m.source_table IN ('audit_log','search_documents') AND (
  (b.record_id IS NOT NULL AND (b.team_id<>m.team_id OR b.source_table<>m.source_table
   OR b.destination_key<>m.destination_key OR b.destination_space_id<>m.destination_space_id))
  OR (m.source_table='audit_log' AND (
    (h.source_event_id IS NOT NULL AND (f.team_id IS NULL OR h.memory_space_id IS DISTINCT FROM m.destination_space_id OR b.record_id IS NOT NULL))
    OR (h.source_event_id IS NULL AND b.record_id IS NULL AND (f.team_id IS NOT NULL OR
     NOT EXISTS(SELECT FROM audit_log a WHERE a.team_id=m.team_id AND a.id::text=m.destination_key->>0)))))))`

// verifyDeletionReceipts checks the same proof before commit and at startup.
// A detached space must have a deletion audit or proof of its expiry.
// The one shared-space receipt distinguishes team deletion from individual erasure.
func verifyDeletionReceipts(ctx context.Context, tx gorm.ConnPool, a admission) error {
	batches := "topic_maintenance_batches"
	if a.grouping() {
		batches = "equivalence_maintenance_batches"
	}
	history, omissions := "historical_audit_events", localOmissions
	if !a.localHistory() {
		history, omissions = "team_transfer_history", legacyOmissions
	}
	var invalid bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT FROM team_deletions d LEFT JOIN audit_log a ON a.id=d.deletion_id
 LEFT JOIN (SELECT team_id,`+spaceChecksumSQL+` AS checksum FROM retired_memory_spaces GROUP BY team_id) s ON s.team_id=d.team_id
 WHERE ((to_jsonb(d) ? 'retired_spaces_sha256' OR EXISTS(SELECT FROM goose_db_version WHERE version_id=$1 AND is_applied))
        AND (to_jsonb(d)->>'retired_spaces_sha256') IS DISTINCT FROM s.checksum)
 OR (coalesce(to_jsonb(d)->>'origin','control')='legacy_upgrade' AND (a.id IS NOT NULL OR d.audit_expired_at IS NOT NULL))
 OR (coalesce(to_jsonb(d)->>'origin','control')='control' AND (a.id IS NULL) <> (d.audit_expired_at IS NOT NULL))
 OR (a.id IS NOT NULL AND (a.team_id IS DISTINCT FROM d.team_id OR a.operation<>'DELETE'
     OR a.entity_type<>'team' OR a.entity_id IS DISTINCT FROM d.team_id::text OR a.actor_role IS DISTINCT FROM 'control'))
 OR coalesce(d.expired_sealed_count,(a.metadata->>'retained_sealed_records')::bigint,0)<>
    (SELECT count(*) FROM retained_team_records r WHERE r.team_id=d.team_id AND r.disposition='mixed')
 OR coalesce(d.expired_proof_sha256,a.metadata->>'deletion_proof_sha256') IS DISTINCT FROM (`+deletionProofSQL+`)
 OR EXISTS(SELECT FROM teams t WHERE t.id=d.team_id AND t.deleted_at IS NULL)
 OR (SELECT count(*) FROM retired_memory_spaces r WHERE r.team_id=d.team_id AND owner_membership_id IS NULL)<>1)
 OR EXISTS (SELECT FROM retired_memory_spaces r
 LEFT JOIN retired_team_memberships m ON m.id=r.owner_membership_id AND m.team_id=r.team_id
 WHERE (r.owner_membership_id IS NOT NULL AND m.id IS NULL AND NOT EXISTS(
    SELECT FROM team_memberships live WHERE live.id=r.owner_membership_id AND live.team_id=r.team_id
       AND live.status='revoked' AND NOT live.team_admin AND cardinality(live.maximum_grants)=0
       AND (EXISTS(SELECT FROM memory_spaces s WHERE s.team_id=live.team_id AND s.owner_membership_id=live.id)
         OR EXISTS(SELECT FROM retained_team_records kept JOIN private_memory_migration_records p USING(team_id,record_id)
                    WHERE kept.team_id=live.team_id AND live.id=ANY(p.original_membership_ids)))))
 OR EXISTS(SELECT FROM memory_spaces s WHERE s.id=r.space_id))
 OR EXISTS (SELECT FROM retired_team_memberships m JOIN team_memberships u ON u.id=m.id)
 OR EXISTS(SELECT FROM private_memory_migration_records m JOIN team_deletions d USING(team_id)
 WHERE m.completed AND m.sealed AND m.purged_at IS NULL AND NOT EXISTS(
  SELECT FROM retained_team_records r WHERE r.team_id=m.team_id AND r.record_id=m.record_id)
  AND (m.source_table<>'search_documents' OR EXISTS(SELECT FROM search_documents s
   WHERE s.team_id=m.team_id AND s.search_document_id::text=m.destination_key->>1)))
 OR EXISTS(SELECT FROM retained_team_records r
  LEFT JOIN private_memory_migration_records m USING(team_id,record_id)
  LEFT JOIN memory_spaces s ON s.id=m.destination_space_id AND s.team_id=m.team_id
  WHERE m.record_id IS NULL OR NOT m.sealed OR NOT m.completed OR NOT (r.human_memberships <@ m.original_membership_ids OR r.disposition='support')
  OR (m.purged_at IS NULL AND (s.id IS NULL OR NOT s.migration_archive OR s.lifecycle_state<>'sealed'))
  OR EXISTS(SELECT FROM unnest(r.human_memberships) h(id) WHERE NOT EXISTS(
   SELECT FROM team_memberships tm JOIN actor_identities a ON tm.actor_identity_id=a.id
   WHERE tm.team_id=r.team_id AND tm.id=h.id AND tm.status='revoked' AND a.kind='human'
   UNION ALL SELECT FROM retired_team_memberships rt
    WHERE rt.team_id=r.team_id AND rt.id=h.id AND (to_jsonb(rt)->>'human')::boolean)))
 OR EXISTS(SELECT FROM private_memory_migration_records m CROSS JOIN LATERAL unnest(m.original_membership_ids) writer(id)
 WHERE NOT EXISTS(SELECT FROM team_memberships tm WHERE tm.id=writer.id AND tm.team_id=m.team_id)
 AND NOT EXISTS(SELECT FROM retired_team_memberships tm WHERE tm.id=writer.id AND tm.team_id=m.team_id))
 `+omissions+`
 OR EXISTS (SELECT FROM retired_ownership_aliases a JOIN ownership_aliases b USING(team_id,legacy_owner_id))
 OR EXISTS (
  SELECT FROM (
   SELECT team_id FROM private_memory_erased_operations
   UNION ALL SELECT team_id FROM private_memory_erasure_operations
   UNION ALL SELECT team_id FROM private_memory_migration_records
   UNION ALL SELECT team_id FROM `+history+`
   UNION ALL SELECT team_id FROM usage_credential_buckets
   UNION ALL SELECT team_id FROM usage_metric_buckets
  ) ledger WHERE NOT EXISTS(SELECT FROM teams t WHERE t.id=ledger.team_id)
    AND NOT EXISTS(SELECT FROM team_deletions d WHERE d.team_id=ledger.team_id))
 OR EXISTS (
  SELECT FROM (
   SELECT team_id,space_id FROM private_memory_legal_holds
   UNION ALL SELECT team_id,space_id FROM private_memory_erasure_operations
   UNION ALL SELECT team_id,legacy_source_space_id FROM private_memory_erasure_operations
   UNION ALL SELECT team_id,source_space_id FROM private_memory_migration_records
   UNION ALL SELECT team_id,destination_space_id FROM private_memory_migration_records
  ) ledger WHERE ledger.space_id IS NOT NULL
    AND NOT EXISTS(SELECT FROM memory_spaces s WHERE s.team_id=ledger.team_id AND s.id=ledger.space_id)
    AND NOT EXISTS(SELECT FROM retired_memory_spaces r WHERE r.team_id=ledger.team_id AND r.space_id=ledger.space_id))
 OR EXISTS (SELECT FROM `+batches+` b WHERE b.shared_space_id IS NULL
   AND NOT EXISTS(SELECT FROM team_deletions d JOIN retired_memory_spaces r USING(team_id)
    WHERE d.team_id=b.team_id AND r.owner_membership_id IS NULL))
 OR EXISTS (SELECT FROM private_memory_migration_records p WHERE p.destination_membership_id IS NOT NULL
   AND NOT EXISTS(SELECT FROM team_memberships m WHERE m.team_id=p.team_id AND m.id=p.destination_membership_id)
   AND NOT EXISTS(SELECT FROM retired_team_memberships r WHERE r.team_id=p.team_id AND r.id=p.destination_membership_id))
 OR EXISTS (SELECT FROM usage_metric_buckets u
   WHERE NOT EXISTS(SELECT FROM ownership_aliases a WHERE a.team_id=u.team_id AND a.legacy_owner_id=u.key_id)
   AND NOT EXISTS(SELECT FROM retired_ownership_aliases r WHERE r.team_id=u.team_id AND r.legacy_owner_id=u.key_id))`, V3SpaceProofVersion).Scan(&invalid)
	if err != nil {
		return err
	}
	if invalid {
		return refused("team_deletions", "missing or inconsistent deletion receipt")
	}
	return verifyDetachedLinks(ctx, tx)
}

// A later independent erasure can remove a child. A child that remains must
// match its receipt exactly, and a removed target must never reappear.
func verifyDetachedLinks(ctx context.Context, tx gorm.ConnPool) error {
	const query = `WITH missing AS (
 SELECT team_id,'semantic_assessments' AS relation_name,semantic_assessment_id AS row_id,'attempt_id' AS link_name FROM semantic_assessments WHERE attempt_id IS NULL
 UNION ALL SELECT team_id,'remember_attempt_diagnostics' AS relation_name,diagnostic_id AS row_id,'attempt_id' AS link_name FROM remember_attempt_diagnostics WHERE attempt_id IS NULL
 UNION ALL SELECT team_id,'remember_failure_artifacts' AS relation_name,artifact_id AS row_id,'attempt_id' AS link_name FROM remember_failure_artifacts WHERE attempt_id IS NULL
 UNION ALL SELECT team_id,'evidence_conflict_positions' AS relation_name,position_id AS row_id,'canonical_evidence_id' AS link_name FROM evidence_conflict_positions WHERE canonical_evidence_id IS NULL
 UNION ALL SELECT team_id,'evidence_conflict_positions' AS relation_name,position_id AS row_id,'occurrence_id' AS link_name FROM evidence_conflict_positions WHERE occurrence_id IS NULL
 UNION ALL SELECT team_id,'evidence_occurrences' AS relation_name,occurrence_id AS row_id,'canonical_fragment_id' AS link_name FROM evidence_occurrences WHERE canonical_fragment_id IS NULL
 UNION ALL SELECT team_id,'evidence_security_events' AS relation_name,security_event_id AS row_id,'fragment_id' AS link_name FROM evidence_security_events WHERE fragment_id IS NULL
 UNION ALL SELECT team_id,'evidence_security_events' AS relation_name,security_event_id AS row_id,'occurrence_id' AS link_name FROM evidence_security_events WHERE occurrence_id IS NULL
 )
 SELECT EXISTS(SELECT FROM missing m LEFT JOIN detached_memory_links r USING(team_id,relation_name,row_id,link_name)
 WHERE r.target_id IS NULL)
 OR EXISTS(SELECT FROM detached_memory_links r WHERE CASE
 WHEN r.relation_name='semantic_assessments' AND r.link_name='attempt_id' THEN EXISTS(SELECT FROM semantic_assessments WHERE team_id=r.team_id AND semantic_assessment_id=r.row_id AND attempt_id IS NOT NULL) OR EXISTS(SELECT FROM remember_attempts WHERE team_id=r.team_id AND attempt_id=r.target_id)
 WHEN r.relation_name='remember_attempt_diagnostics' AND r.link_name='attempt_id' THEN EXISTS(SELECT FROM remember_attempt_diagnostics WHERE team_id=r.team_id AND diagnostic_id=r.row_id AND attempt_id IS NOT NULL) OR EXISTS(SELECT FROM remember_attempts WHERE team_id=r.team_id AND attempt_id=r.target_id)
 WHEN r.relation_name='remember_failure_artifacts' AND r.link_name='attempt_id' THEN EXISTS(SELECT FROM remember_failure_artifacts WHERE team_id=r.team_id AND artifact_id=r.row_id AND attempt_id IS NOT NULL) OR EXISTS(SELECT FROM remember_attempts WHERE team_id=r.team_id AND attempt_id=r.target_id)
 WHEN r.relation_name='evidence_conflict_positions' AND r.link_name='canonical_evidence_id' THEN EXISTS(SELECT FROM evidence_conflict_positions WHERE team_id=r.team_id AND position_id=r.row_id AND canonical_evidence_id IS NOT NULL) OR EXISTS(SELECT FROM evidence_fragments WHERE team_id=r.team_id AND fragment_id=r.target_id)
 WHEN r.relation_name='evidence_conflict_positions' AND r.link_name='occurrence_id' THEN EXISTS(SELECT FROM evidence_conflict_positions WHERE team_id=r.team_id AND position_id=r.row_id AND occurrence_id IS NOT NULL) OR EXISTS(SELECT FROM evidence_occurrences WHERE team_id=r.team_id AND occurrence_id=r.target_id)
 WHEN r.relation_name='evidence_occurrences' AND r.link_name='canonical_fragment_id' THEN EXISTS(SELECT FROM evidence_occurrences WHERE team_id=r.team_id AND occurrence_id=r.row_id AND canonical_fragment_id IS NOT NULL) OR EXISTS(SELECT FROM evidence_fragments WHERE team_id=r.team_id AND fragment_id=r.target_id)
 WHEN r.relation_name='evidence_security_events' AND r.link_name='fragment_id' THEN EXISTS(SELECT FROM evidence_security_events WHERE team_id=r.team_id AND security_event_id=r.row_id AND fragment_id IS NOT NULL) OR EXISTS(SELECT FROM evidence_fragments WHERE team_id=r.team_id AND fragment_id=r.target_id)
 WHEN r.relation_name='evidence_security_events' AND r.link_name='occurrence_id' THEN EXISTS(SELECT FROM evidence_security_events WHERE team_id=r.team_id AND security_event_id=r.row_id AND occurrence_id IS NOT NULL) OR EXISTS(SELECT FROM evidence_occurrences WHERE team_id=r.team_id AND occurrence_id=r.target_id)
 ELSE true END)`
	var invalid bool
	if err := tx.QueryRowContext(ctx, query).Scan(&invalid); err != nil {
		return err
	}
	if invalid {
		return refused("detached_memory_links", "missing or inconsistent reference")
	}
	return nil
}

// historicalIdentityQuery supplies the original ownership graph only to the
// two integrity readers. No authorization or application query sees these IDs.
// A removed destination can satisfy a mapping only after verified erasure.
func (a admission) historicalIdentityQuery(query string) string {
	query = originSQL(query, a.localHistory())
	if a.applied < 6 {
		return query
	}
	const identities = `WITH memory_spaces AS NOT MATERIALIZED (
    SELECT team_id,id,kind,owner_membership_id,generation,migration_archive,lifecycle_state FROM public.memory_spaces
    UNION ALL SELECT team_id,space_id,'private',owner_membership_id,generation,migration_archive,'detached'
      FROM public.retired_memory_spaces WHERE owner_membership_id IS NOT NULL
 ), team_memberships AS NOT MATERIALIZED (
    SELECT team_id,id,actor_identity_id FROM public.team_memberships
    UNION ALL SELECT team_id,id,actor_identity_id FROM public.retired_team_memberships
 ), ownership_aliases AS NOT MATERIALIZED (
    SELECT team_id,legacy_owner_id,canonical_identity_id,(to_jsonb(a)->>'membership_id')::uuid AS bound_membership FROM public.ownership_aliases a
    UNION ALL SELECT team_id,legacy_owner_id,canonical_identity_id,(to_jsonb(a)->>'membership_id')::uuid FROM public.retired_ownership_aliases a
 ), `
	query = strings.Replace(query, "u.actor_identity_id=alias.canonical_identity_id", "u.actor_identity_id=alias.canonical_identity_id AND (alias.bound_membership IS NULL OR alias.bound_membership=u.id)", 1)
	return strings.Replace(query, "WITH ", identities, 1)
}
