package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"gorm.io/gorm"
)

type relation struct {
	Name       string
	Scope      string
	Projection string
}

func teamRelation(name string) relation {
	return relation{Name: name, Scope: "t.team_id=$1", Projection: "to_jsonb(t)"}
}

const selectedActorIDs = "SELECT actor_identity_id FROM team_memberships WHERE team_id=$1 UNION SELECT canonical_identity_id FROM ownership_aliases WHERE team_id=$1 UNION SELECT owner_identity_id FROM credentials WHERE team_id=$1"

var inventory = func() []relation {
	result := []relation{
		{Name: "embedding_contracts", Scope: "t.embedding_contract_id IN (SELECT embedding_contract_id FROM search_documents WHERE team_id=$1 UNION SELECT embedding_contract_id FROM recall_heading_vectors WHERE team_id=$1 UNION SELECT embedding_contract_id FROM topic_embeddings WHERE team_id=$1 UNION SELECT embedding_contract_id FROM topic_consolidation_assessments WHERE team_id=$1)", Projection: "to_jsonb(t)-'metadata'"},
		{Name: "teams", Scope: "t.id=$1", Projection: `jsonb_set(to_jsonb(t),'{status}','"active"'::jsonb)`},
		{Name: "sso_providers", Scope: "t.id IN (SELECT provider_id FROM sso_identities WHERE id IN (" + selectedActorIDs + ") UNION SELECT sso_provider_id FROM team_memberships WHERE team_id=$1 UNION SELECT provider_id FROM sso_group_mappings WHERE team_id=$1)", Projection: `to_jsonb(t)-'client_secret_env'-'protected_resource_config'-'entitlement_lookup'`},
		{Name: "sso_identities", Scope: "t.id IN (" + selectedActorIDs + ")", Projection: "to_jsonb(t)"},
		{Name: "actor_identities", Scope: "t.id IN (" + selectedActorIDs + ")", Projection: "to_jsonb(t)"},
		{Name: "identity_external_links", Scope: "t.identity_id IN (" + selectedActorIDs + ")", Projection: "to_jsonb(t)"},
		{Name: "membership_grants", Scope: "t.membership_id IN (SELECT id FROM team_memberships WHERE team_id=$1)", Projection: "to_jsonb(t)"},
		{Name: "private_memory_erasure_idempotency_keys", Scope: "t.operation_id IN (SELECT id FROM private_memory_erasure_operations WHERE team_id=$1)", Projection: "to_jsonb(t)"},
		{Name: "audit_log", Scope: "t.team_id=$1 AND t.operation NOT LIKE 'transfer_%'", Projection: `jsonb_build_object('id',t.id,'team_id',t.team_id,'timestamp',t.timestamp,'operation',t.operation,'entity_type',t.entity_type,'entity_id',t.entity_id,'actor_profile_id',t.actor_profile_id,'memory_space_id',t.memory_space_id)`},
	}
	for _, name := range []string{
		"team_memberships", "credentials", "ownership_aliases", "memory_spaces", "sso_group_mappings",
		"knowledge_ingests", "remember_attempts", "remember_attempt_events", "remember_submitted_items", "remember_item_partitions", "remember_headings", "recall_heading_vectors",
		"evidence_sources", "evidence_source_revisions", "evidence_fragments", "evidence_occurrences", "evidence_exact_aliases",
		"evidence_security_events", "evidence_security_signals", "evidence_quarantines", "evidence_lifecycle_operations", "evidence_lifecycle_events",
		"evidence_conflict_cases", "evidence_conflict_positions", "evidence_conflict_events", "semantic_assessments",
		"session_submissions", "session_events", "session_extraction_checkpoints", "session_submission_receipts",
		"private_memory_legal_holds", "private_memory_erasure_operations", "private_memory_erased_operations", "private_memory_migration_records",
		"search_documents", "search_projection_generations", "recall_feedback_events", "recall_outcomes", "recall_rerank_outcomes",
		"topics", "topic_memberships", "evidence_equivalences", "topic_embeddings", "topic_catalog_heads", "topic_publications",
		"topic_record_heads", "topic_record_revisions", "topic_source_dependencies", "topic_revision_dependencies",
		"topic_draft_heads", "topic_draft_revisions", "topic_draft_envelopes", "historical_organization_assessments",
		"topic_revision_payloads", "topic_membership_revision_payloads", "evidence_equivalence_revision_payloads", "historical_topic_override_revision_payloads",
		"topic_draft_payloads", "topic_membership_draft_payloads", "evidence_equivalence_draft_payloads", "historical_topic_override_draft_payloads",
		"topic_assignment_outcomes", "community_placement_outcomes", "evidence_equivalence_outcomes", "historical_topic_marker_dispositions", "topic_consolidation_assessments",
	} {
		result = append(result, teamRelation(name))
	}
	for index := range result {
		// Keep the section index for signed inventories. Historic hold identities
		// belong only to the installation that recorded them.
		if result[index].Name == "private_memory_legal_holds" {
			result[index].Scope += " AND false"
		}
		if result[index].Name == "remember_headings" {
			result[index].Projection = "to_jsonb(t)-'local_heading_intake'-'checked_at'"
		}
		if result[index].Name == "credentials" {
			result[index].Scope += " AND t.kind='api_key'"
		}
		if result[index].Name == "recall_outcomes" || result[index].Name == "recall_rerank_outcomes" {
			result[index].Scope = "t.recall_id IN (SELECT recall_id FROM recall_feedback_events WHERE team_id=$1)"
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}()

var exclusions = map[string]string{
	"retained_team_records":                      "Local sealed record attribution.",
	"detached_memory_links":                      "Local retired reference receipts.",
	"migration_record_omissions":                 "Local legacy conversion proof.",
	"team_deletions":                             "Local deletion receipts do not grant authority on another host.",
	"retired_memory_spaces":                      "Historical identities stay with local migration proof.",
	"retired_team_memberships":                   "Retired memberships confer no access.",
	"retired_ownership_aliases":                  "Deleted owner identities remain local.",
	"app_config":                                 "Host configuration stays local. Selected team overrides require explicit local application.",
	"search_index_generations":                   "B owns its physical search generations.",
	"embedding_jobs":                             "Active provider work and leases stay local.",
	"search_reconciliation_runs":                 "Host search coordination stays local.",
	"heading_maintenance":                        "Host heading leases, scan position and counters stay local.",
	"operation_logs":                             "Operator diagnostics stay on their host.",
	"remember_attempt_diagnostics":               "Transient diagnostics stay on their host.",
	"remember_invocation_diagnostics":            "Transient invocation diagnostics stay on their host.",
	"remember_failure_artifacts":                 "Transient failure captures stay on their host. Durable attempt outcomes travel.",
	"session_submission_diagnostics":             "Transient session diagnostics stay on their host.",
	"security_settings":                          "B retains its security policy.",
	"security_ip_bans":                           "Host security state stays local.",
	"security_ip_failures":                       "Failed authentication diagnostics stay local.",
	"sso_entitlement_cache":                      "Current entitlements must be verified on B.",
	"sso_oauth_states":                           "Sign-in state stays local.",
	"sso_sessions":                               "Users sign in again on B.",
	"user_portal_sessions":                       "Users sign in again on B.",
	"control_token_sessions":                     "Control authority stays local.",
	"sso_control_admin_groups":                   "Control administrator grants stay local.",
	"sso_control_sessions":                       "Control sessions stay local.",
	"sso_control_oauth_states":                   "Control sign-in state stays local.",
	"sso_directory_connectors":                   "Directory credentials and authority stay local. Review provisioning on B.",
	"sso_directory_users":                        "Directory authority must be provisioned locally.",
	"sso_directory_groups":                       "Directory authority must be provisioned locally.",
	"sso_directory_group_memberships":            "Current directory grants must be verified locally.",
	"sso_directory_group_bindings":               "Imported directory bindings require local preview and activation.",
	"sso_directory_issues":                       "Host directory diagnostics stay local.",
	"sso_directory_oauth_tokens":                 "Upstream credentials stay local.",
	"oauth_clients":                              "B owns its OAuth authority.",
	"oauth_auth_requests":                        "Clients grant fresh consent on B.",
	"oauth_grants":                               "Clients grant fresh consent on B.",
	"oauth_authorization_codes":                  "Authorization codes never transfer.",
	"oauth_access_tokens":                        "Access tokens never transfer.",
	"oauth_refresh_tokens":                       "Refresh tokens never transfer.",
	"private_memory_migration_state":             "Host upgrade coordination stays local. Scoped lineage travels.",
	"private_memory_migration_constraints":       "Host upgrade coordination stays local.",
	"private_memory_retention_runs":              "Global retention runs and transfer copy holds stay local. Scoped erasure operations travel.",
	"data_migration_runs":                        "Host upgrade coordination stays local.",
	"data_migration_checkpoints":                 "Host upgrade coordination stays local.",
	"usage_metric_buckets":                       "Host usage aggregation stays local.",
	"usage_metric_flushes":                       "Host usage coordination stays local.",
	"usage_credential_buckets":                   "Host usage aggregation stays local.",
	"telemetry_first_disposition_backfill_state": "Host telemetry coordination stays local.",
	"v2_compatibility_markers":                   "Host upgrade markers stay local.",
	"v2_migration_runs":                          "Retained host upgrade control history stays local.",
	"v2_migration_corpus_items":                  "Retained host upgrade control history stays local.",
	"v2_migration_source_maps":                   "Retained host upgrade control history stays local.",
	"v2_migration_checkpoints":                   "Retained host upgrade control history stays local.",
	"v2_migration_errors":                        "Retained host upgrade control history stays local.",
	"v2_migration_exclusions":                    "Retained host upgrade control history stays local.",
	"v2_migration_gate_results":                  "Retained host upgrade control history stays local.",
	"v2_migration_operator_actions":              "Retained host upgrade control history stays local.",
	"identity_compatibility_state":               "Host upgrade markers stay local.",
	"goose_db_version":                           "Migration authority stays local.",
	"topic_maintenance_attempts":                 "Host maintenance attempts stay local; canonical Topic history travels.",
	"topic_maintenance_batches":                  "Host maintenance batches stay local.",
	"topic_maintenance_community_work":           "Host placement scheduling stays local; settled outcomes travel.",
	"topic_maintenance_markers":                  "B reconstructs maintenance markers from imported canonical state.",
	"topic_maintenance_runs":                     "Host maintenance runs stay local.",
	"topic_maintenance_sources":                  "Host maintenance source checkpoints stay local.",
	"topic_maintenance_state":                    "Host maintenance scheduling and leases stay local.",
	"topic_maintenance_teams":                    "Host maintenance team scheduling stays local.",
	"topic_maintenance_windows":                  "Host maintenance windows stay local.",
	"topic_maintenance_work":                     "Local retry and repair state belongs to the host.",
}

func classifyLocal(name string) bool {
	if _, ok := exclusions[name]; ok {
		return true
	}
	switch name {
	case "team_transfer_identity", "team_transfer_pairings", "team_transfer_choices", "team_transfer_reviews", "team_transfer_jobs",
		"team_transfer_start_receipts", "team_transfer_nonces", "team_transfer_comparisons", "team_transfer_comparison_progress", "team_transfer_fences",
		"team_transfer_identity_mappings", "team_transfer_group_comparisons", "team_transfer_embedding_mappings", "team_transfer_mapping_snapshots",
		"team_transfer_parts", "team_transfer_fragments", "team_transfer_validated_rows", "team_transfer_record_copies",
		"team_transfer_snapshot_cursors", "team_transfer_rebuild_documents", "team_transfer_rebuild_consents", "team_transfer_rebuild_history",
		"team_transfer_history", "team_transfer_copies", "team_transfer_privacy_operations", "team_transfer_privacy_targets",
		"team_transfer_privacy_hold_spaces", "team_transfer_privacy_peer_polls":
		return true
	}
	return false
}

func schemaTx(tx *gorm.DB) (string, error) {
	var tables []string
	if err := tx.Raw("SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relkind IN ('r','p') AND NOT c.relispartition ORDER BY c.relname").Scan(&tables).Error; err != nil {
		return "", err
	}
	expected := map[string]bool{}
	for _, item := range inventory {
		expected[item.Name] = true
	}
	for _, name := range tables {
		if !expected[name] && !classifyLocal(name) {
			return "", fmt.Errorf("%w: unclassified durable relation %s", transfer.ErrBlocked, name)
		}
		delete(expected, name)
	}
	if len(expected) != 0 {
		return "", fmt.Errorf("%w: missing transfer relations", transfer.ErrBlocked)
	}
	rows, err := tx.Raw(`SELECT c.relname,a.attname,format_type(a.atttypid,a.atttypmod),a.attnotnull,a.attgenerated::text
        FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace JOIN pg_attribute a ON a.attrelid=c.oid
        WHERE n.nspname='public' AND c.relkind IN ('r','p') AND NOT c.relispartition AND a.attnum>0 AND NOT a.attisdropped
        AND c.relname<>'operation_logs' ORDER BY c.relname,a.attnum`).Rows()
	if err != nil {
		return "", err
	}
	defer rows.Close()
	hash := sha256.New()
	for rows.Next() {
		var table, column, kind, generated string
		var required bool
		if err := rows.Scan(&table, &column, &kind, &required, &generated); err != nil {
			return "", err
		}
		fmt.Fprintf(hash, "%s/%s/%s/%t/%s\n", table, column, kind, required, generated)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (r *store) Schema(ctx context.Context) (string, error) {
	var fingerprint string
	err := r.rls.WithSystemReadOnlyRepeatableTx(ctx, r.db, func(tx *gorm.DB) error { var err error; fingerprint, err = schemaTx(tx); return err })
	return fingerprint, storageError(err)
}

func primaryColumns(tx *gorm.DB, name string) ([]string, error) {
	var columns []string
	err := tx.Raw(`SELECT a.attname FROM pg_index i CROSS JOIN LATERAL unnest(i.indkey) WITH ORDINALITY k(attnum,position)
        JOIN pg_attribute a ON a.attrelid=i.indrelid AND a.attnum=k.attnum WHERE i.indrelid=?::regclass AND i.indisprimary ORDER BY k.position`, "public."+name).Scan(&columns).Error
	if err != nil {
		return nil, err
	}
	if len(columns) == 0 {
		return nil, transfer.ErrBlocked
	}
	return columns, nil
}

func rowQuery(tx *gorm.DB, item relation, cursor json.RawMessage, limit int) (string, []any, error) {
	columns, err := primaryColumns(tx, item.Name)
	if err != nil {
		return "", nil, err
	}
	quoted := pq.QuoteIdentifier(item.Name)
	left, right, order := []string{}, []string{}, []string{}
	for _, column := range columns {
		name := pq.QuoteIdentifier(column)
		left = append(left, "t."+name)
		right = append(right, "previous."+name)
		order = append(order, "t."+name)
	}
	query := "SELECT (" + item.Projection + ")::text,to_jsonb(t)::text FROM " + quoted + " t WHERE " + item.Scope
	args := []any{}
	if len(cursor) > 0 && string(cursor) != "[]" && string(cursor) != "{}" {
		query += " AND (" + strings.Join(left, ",") + ") > (SELECT " + strings.Join(right, ",") + " FROM jsonb_populate_record(NULL::" + quoted + ",$2::jsonb) previous)"
		args = append(args, string(cursor))
	}
	query += " ORDER BY " + strings.Join(order, ",")
	if limit > 0 {
		query += fmt.Sprintf(" LIMIT %d", limit)
	}
	return query, args, nil
}

func inspectSearchTx(tx *gorm.DB) (transfer.SearchContract, error) {
	var result transfer.SearchContract
	var document, query int
	err := tx.Raw(`SELECT provider,model,dimensions,distance_metric,vector_normalization,document_format_version,query_format_version
        FROM embedding_contracts WHERE lifecycle_state='active'`).Row().Scan(&result.Provider, &result.Model, &result.Dimensions, &result.Metric, &result.Normalization, &document, &query)
	if err != nil {
		return result, err
	}
	result.DocumentVersion, result.QueryVersion = fmt.Sprint(document), fmt.Sprint(query)
	data, err := marshal(result)
	if err != nil {
		return result, err
	}
	result.Fingerprint = transfer.Digest(data)
	return result, nil
}

func (r *store) inspectSourceTx(tx *gorm.DB, team uuid.UUID) (*transfer.Inventory, error) {
	result := &transfer.Inventory{TeamID: team, Categories: []transfer.Category{}, Providers: []transfer.ProviderMapping{}, Findings: []transfer.Finding{}, Exclusions: []string{}}
	var err error
	result.Schema, err = schemaTx(tx)
	if err != nil {
		return nil, err
	}
	if err := tx.Raw("SELECT name FROM teams WHERE id=? AND deleted_at IS NULL", team).Row().Scan(&result.TeamName); err != nil {
		return nil, err
	}
	whole := sha256.New()
	for section, item := range inventory {
		query, args, err := rowQuery(tx, item, nil, 0)
		if err != nil {
			return nil, err
		}
		rows, err := tx.Raw(query, append([]any{team}, args...)...).Rows()
		if err != nil {
			return nil, err
		}
		part := sha256.New()
		category := transfer.Category{Name: item.Name}
		for rows.Next() {
			var body, unused string
			if err := rows.Scan(&body, &unused); err != nil {
				rows.Close()
				return nil, err
			}
			fmt.Fprintln(part, transfer.Digest([]byte(body)))
			category.Rows++
			category.Bytes += int64(len(body) + len(fmt.Sprintf("{\"section\":%d,\"row\":", section)) + 2)
			if result.Rows+category.Rows > transfer.MaxTeamRows || result.Bytes+category.Bytes > transfer.MaxTeamBytes {
				rows.Close()
				return nil, transfer.ErrBlocked
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		category.Fingerprint = hex.EncodeToString(part.Sum(nil))
		result.Categories = append(result.Categories, category)
		result.Rows += category.Rows
		result.Bytes += category.Bytes
		fmt.Fprintf(whole, "%s/%d/%s\n", category.Name, category.Rows, category.Fingerprint)
	}
	result.RecordFingerprint = hex.EncodeToString(whole.Sum(nil))
	verifiers, err := tx.Raw("SELECT key_hash FROM credentials WHERE team_id=? AND kind='api_key' ORDER BY id", team).Rows()
	if err != nil {
		return nil, err
	}
	invalidVerifier := false
	for verifiers.Next() {
		var verifier *string
		if err := verifiers.Scan(&verifier); err != nil {
			verifiers.Close()
			return nil, err
		}
		if verifier == nil || !crypto.ValidateKeyHash(*verifier) {
			invalidVerifier = true
		}
	}
	err = verifiers.Err()
	verifiers.Close()
	if err != nil {
		return nil, err
	}
	if invalidVerifier {
		result.Findings = append(result.Findings, transfer.Finding{Code: "credential_verifier_unsupported", Level: "blocked", Message: "An API credential has an invalid or unsupported stored verifier.", Remedy: "Repair or rotate the affected credential on A, then repeat compatibility review."})
	}
	if r.rebuildConfiguration == nil || len(r.searchOwners) != 2 {
		return nil, transfer.ErrBlocked
	}
	config, err := r.rebuildConfiguration(tx.Statement.Context)
	if err != nil {
		return nil, err
	}
	result.Search.Contract = config.Contract
	for _, owner := range r.searchOwners {
		documents, err := owner.TransferSearchPlanTx(tx.Statement.Context, tx, team.String(), config.ActiveContract)
		if err != nil {
			return nil, err
		}
		for _, document := range documents {
			if document.Kind == "topic" {
				result.Search.TopicDocuments++
			} else if document.Private {
				result.Search.PrivateDocuments++
			} else {
				result.Search.SharedDocuments++
			}
			result.Search.InputBytes += int64(len(document.Text))
			tokens, err := transfer.EstimateEmbeddingInputTokens(document.Text)
			if err != nil {
				return nil, err
			}
			result.Search.InputTokens += tokens
			if !document.Current {
				result.Search.RequiresRebuild = true
			}
		}
	}
	result.Search.TokenEstimateMethod = transfer.EmbeddingTokenEstimateMethod
	result.Search.Disclosure = transfer.RebuildDisclosure + " Counts and cost are preliminary until the frozen snapshot is validated."
	if err := tx.Raw("SELECT embedding_contract_id FROM embedding_contracts WHERE lifecycle_state='active'").Row().Scan(&result.ActiveContractID); err != nil {
		return nil, err
	}
	if err := tx.Raw(`SELECT embedding_contract_id AS id,contract_key AS key,version,provider,model,dimensions,distance_metric AS metric,vector_normalization AS normalization,document_format_version AS document_version,query_format_version AS query_version FROM embedding_contracts t WHERE `+inventory[sectionFor("embedding_contracts")].Scope+` ORDER BY embedding_contract_id`, team).Scan(&result.EmbeddingContracts).Error; err != nil {
		return nil, err
	}
	rows, err := tx.Raw(`SELECT DISTINCT t.id,t.name,t.kind,t.issuer_url,t.tenant_id,t.client_id,t.identity_claim FROM sso_providers t WHERE `+inventory[sectionFor("sso_providers")].Scope+` ORDER BY t.id`, team).Rows()
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var provider transfer.ProviderMapping
		if err := rows.Scan(&provider.SourceID, &provider.Name, &provider.Kind, &provider.Issuer, &provider.Tenant, &provider.ClientID, &provider.IdentityClaim); err != nil {
			rows.Close()
			return nil, err
		}
		result.Providers = append(result.Providers, provider)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	var directoryManaged bool
	if err := tx.Raw("SELECT directory_managed FROM teams WHERE id=?", team).Row().Scan(&directoryManaged); err != nil {
		return nil, err
	}
	if directoryManaged {
		result.Findings = append(result.Findings, transfer.Finding{Code: "directory_local_setup", Level: "warning", Message: "The imported team becomes manually managed because directory connector authority stays on each host.", Remedy: "Review B's directory plan and current group entitlement before granting imported users access."})
	}
	var sourceDenied int64
	if err := tx.Raw("SELECT count(*) FROM team_memberships membership JOIN actor_identities actor ON actor.id=membership.actor_identity_id LEFT JOIN sso_providers provider ON provider.id=membership.sso_provider_id WHERE membership.team_id=? AND (membership.transfer_access_denied OR membership.status<>'active' OR NOT actor.active OR provider.enabled=false OR membership.sso_entitlement_status='denied')", team).Row().Scan(&sourceDenied); err != nil {
		return nil, err
	}
	if sourceDenied > 0 {
		result.Findings = append(result.Findings, transfer.Finding{Code: "preserved_access_denials", Level: "warning", Message: "Source-denied memberships remain denied on B even when an existing destination identity is active.", Remedy: "Review the preserved membership and provider states before moving this team."})
	}
	var pending bool
	if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM private_memory_erasure_operations WHERE team_id=? AND status IN ('queued','processing'))", team).Row().Scan(&pending); err != nil {
		return nil, err
	}
	if pending {
		result.Findings = append(result.Findings, transfer.Finding{Code: "privacy_pending", Level: "blocked", Message: "Private-memory erasure is pending.", Remedy: "Complete the privacy operation before moving this team."})
	}
	for _, reason := range exclusions {
		result.Exclusions = append(result.Exclusions, reason)
	}
	sort.Strings(result.Exclusions)
	result.RetentionDays, result.MaintenanceConcurrency, err = r.sourceSettings(tx.Statement.Context, team)
	if err != nil {
		return nil, err
	}
	result.SourceStagingBytes, err = transfer.EstimatedStagingBytes(*result, result.Search.Contract, false)
	if err != nil {
		return nil, err
	}
	result.Summary, err = sourceSummaryTx(tx, team)
	if err != nil {
		return nil, err
	}
	result.Fingerprint, err = transfer.InventoryFingerprint(*result)
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (r *store) InspectSource(ctx context.Context, team uuid.UUID, _ string) (*transfer.Inventory, error) {
	var result *transfer.Inventory
	err := r.rls.WithSystemReadOnlyRepeatableTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.transfer_job_id',COALESCE((SELECT job_id::text FROM team_transfer_fences WHERE team_id=? AND state='paused' AND NOT invalidated),''),true)", team).Error; err != nil {
			return err
		}
		var err error
		result, err = r.inspectSourceTx(tx, team)
		return err
	})
	return result, storageError(err)
}

func (r *store) inspectDestinationTx(tx *gorm.DB, source transfer.Inventory, name, challenge string) (string, []transfer.ProviderMapping, []transfer.Finding, error) {
	findings := []transfer.Finding{}
	mappings := []transfer.ProviderMapping{}
	schema, err := schemaTx(tx)
	if err != nil {
		return "", nil, nil, err
	}
	if schema != source.Schema {
		findings = append(findings, transfer.Finding{Code: "schema_incompatible", Level: "blocked", Message: "The hosts have different transfer schemas.", Remedy: "Install compatible releases on both hosts."})
	}
	var occupied bool
	if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM teams WHERE id=? OR (deleted_at IS NULL AND lower(name)=lower(?)))", source.TeamID, name).Row().Scan(&occupied); err != nil {
		return "", nil, nil, err
	}
	// Recovery tests also run the original transfer protocol at the pre-deletion prefix.
	var receipts bool
	if err := tx.Raw("SELECT to_regclass('public.team_deletions') IS NOT NULL").Row().Scan(&receipts); err != nil {
		return "", nil, nil, err
	}
	if !occupied && receipts {
		if err := tx.Raw("SELECT EXISTS(SELECT FROM team_deletions WHERE team_id=?)", source.TeamID).Row().Scan(&occupied); err != nil {
			return "", nil, nil, err
		}
	}
	if occupied {
		findings = append(findings, transfer.Finding{Code: "team_conflict", Level: "blocked", Message: "The team identifier or destination name is already used.", Remedy: "Choose an unused name. An occupied identifier requires a different source team."})
	}
	if r.rebuildConfiguration == nil {
		return "", nil, nil, transfer.ErrBlocked
	}
	config, err := r.rebuildConfiguration(tx.Statement.Context)
	if err != nil {
		return "", nil, nil, err
	}
	search := config.Contract
	if search.Fingerprint != source.Search.Contract.Fingerprint || source.Search.RequiresRebuild {
		findings = append(findings, transfer.Finding{Code: "search_rebuild", Level: "warning", Message: "Search must be rebuilt using B's embedding provider.", Remedy: "Review the provider, private-memory disclosure and estimated cost before approving a rebuild."})
	}
	hash := sha256.New()
	pricingTokens := source.Search.InputTokens
	if search.Fingerprint == source.Search.Contract.Fingerprint && !source.Search.RequiresRebuild {
		pricingTokens = 0
	}
	cost, currency, unpriced, err := r.priceRebuild(tx.Statement.Context, search.Model, pricingTokens)
	if err != nil {
		return "", nil, nil, err
	}
	pricing, err := json.Marshal(struct {
		Cost                     *float64
		Currency, Reason, Method string
	}{cost, currency, unpriced, transfer.EmbeddingTokenEstimateMethod})
	if err != nil {
		return "", nil, nil, err
	}
	fmt.Fprintln(hash, string(pricing))
	reservation, err := transfer.EstimatedStagingBytes(source, search, search.Fingerprint != source.Search.Contract.Fingerprint || source.Search.RequiresRebuild)
	if err != nil {
		return "", nil, nil, err
	}
	var pairing uuid.UUID
	if err := tx.Raw("SELECT id FROM team_transfer_pairings WHERE direction='destination' AND body->'request'->>'challenge'=?", challenge).Row().Scan(&pairing); err != nil {
		return "", nil, nil, err
	}
	priorJob, err := destinationStagingJobTx(tx, pairing, source.TeamID)
	if err != nil {
		return "", nil, nil, err
	}
	reserved, err := reservedStagingTx(tx, priorJob)
	if err != nil {
		return "", nil, nil, err
	}
	if reservation > transfer.MaxStagingBytes || reserved > transfer.MaxStagingBytes-reservation {
		findings = append(findings, transfer.Finding{Code: "staging_capacity", Level: "blocked", Message: "The conservative encrypted staging and rebuild estimate exceeds available transfer capacity.", Remedy: "Complete tracked disposal of another transfer or reduce the selected team's size before repeating review."})
	}
	fmt.Fprintf(hash, "%s/%s/%s/%t/%d\n", schema, search.Fingerprint, name, occupied, reservation)
	settingsFingerprint, settingsFindings, err := r.destinationSettings(tx.Statement.Context, source)
	if err != nil {
		return "", nil, nil, err
	}
	fmt.Fprintln(hash, settingsFingerprint)
	findings = append(findings, settingsFindings...)
	embeddingFingerprint, embeddingFindings, err := inspectEmbeddingMappingsTx(tx, source, challenge)
	if err != nil {
		return "", nil, nil, err
	}
	fmt.Fprintln(hash, embeddingFingerprint)
	findings = append(findings, embeddingFindings...)
	for _, provider := range source.Providers {
		var id uuid.UUID
		var enabled bool
		var matches int64
		if err := tx.Raw("SELECT count(*) FROM sso_providers WHERE kind=? AND issuer_url=? AND tenant_id=? AND client_id=? AND identity_claim=? AND retired_at IS NULL", provider.Kind, provider.Issuer, provider.Tenant, provider.ClientID, provider.IdentityClaim).Row().Scan(&matches); err != nil {
			return "", nil, nil, err
		}
		if matches > 1 {
			findings = append(findings, transfer.Finding{Code: "sso_mapping_ambiguous_" + provider.SourceID.String(), Level: "blocked", Message: "More than one destination provider has the same verified subject namespace.", Remedy: "Resolve the provider ambiguity and repeat compatibility review."})
		}
		err := tx.Raw("SELECT id,enabled FROM sso_providers WHERE kind=? AND issuer_url=? AND tenant_id=? AND client_id=? AND identity_claim=? AND retired_at IS NULL ORDER BY id", provider.Kind, provider.Issuer, provider.Tenant, provider.ClientID, provider.IdentityClaim).Row().Scan(&id, &enabled)
		if err != nil && err != sql.ErrNoRows {
			return "", nil, nil, err
		}
		if err == sql.ErrNoRows {
			var collision bool
			if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM sso_providers WHERE id=? OR lower(name)=lower(?))", provider.SourceID, provider.Name).Row().Scan(&collision); err != nil {
				return "", nil, nil, err
			}
			if collision {
				findings = append(findings, transfer.Finding{Code: "sso_identifier_conflict_" + provider.SourceID.String(), Level: "blocked", Message: "An incoming provider identifier or name has a different destination binding.", Remedy: "Resolve the conflict without overwriting the existing provider."})
			}
		}
		provider.DestinationID = id
		if id != uuid.Nil {
			if r.accessOwner == nil {
				return "", nil, nil, transfer.ErrBlocked
			}
			secretBound, directory, fingerprint, err := r.accessOwner.TeamTransferProviderReadinessTx(tx.Statement.Context, tx, id)
			if err != nil {
				return "", nil, nil, err
			}
			fmt.Fprintf(hash, "provider_readiness/%s/%t/%t/%s\n", id, secretBound, directory, fingerprint)
			if !secretBound {
				findings = append(findings, transfer.Finding{Code: "sso_secret_setup_" + provider.SourceID.String(), Level: "warning", Message: "A destination provider has no local client-secret binding.", Remedy: "Verify destination provider credentials before users sign in."})
			}
			if directory {
				findings = append(findings, transfer.Finding{Code: "sso_directory_entitlement_" + provider.SourceID.String(), Level: "warning", Message: "Destination directory authority will decide imported users' current access.", Remedy: "Review local provisioning and group entitlement; source directory records and sessions do not transfer."})
			}
		}
		provider.Disabled = err == sql.ErrNoRows || !enabled
		if provider.Disabled {
			findings = append(findings, transfer.Finding{Code: "sso_setup_" + provider.SourceID.String(), Level: "warning", Message: "Users of an SSO provider will remain blocked until local setup is complete.", Remedy: "Review provider configuration and entitlement on B before enabling access."})
		}
		mappings = append(mappings, provider)
		data, err := marshal(provider)
		if err != nil {
			return "", nil, nil, err
		}
		fmt.Fprintln(hash, string(data))
	}
	return hex.EncodeToString(hash.Sum(nil)), mappings, findings, nil
}

func (r *store) InspectDestination(ctx context.Context, source transfer.Inventory, name, challenge string) (string, []transfer.ProviderMapping, []transfer.Finding, error) {
	var fingerprint string
	var mappings []transfer.ProviderMapping
	var findings []transfer.Finding
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		var err error
		fingerprint, mappings, findings, err = r.inspectDestinationTx(tx, source, name, challenge)
		return err
	})
	return fingerprint, mappings, findings, storageError(err)
}

func (r *store) DestinationSearch(ctx context.Context, source transfer.Inventory) (transfer.SearchImpact, error) {
	if r.rebuildConfiguration == nil {
		return transfer.SearchImpact{}, transfer.ErrBlocked
	}
	config, err := r.rebuildConfiguration(ctx)
	if err != nil {
		return transfer.SearchImpact{}, err
	}
	result := source.Search
	result.Contract = config.Contract
	result.RequiresRebuild = source.Search.RequiresRebuild || source.Search.Contract.Fingerprint != config.Contract.Fingerprint
	tokens := result.InputTokens
	if !result.RequiresRebuild {
		tokens = 0
	}
	result.EstimatedCost, result.CostCurrency, result.UnpricedReason, err = r.priceRebuild(ctx, config.Contract.Model, tokens)
	if err != nil {
		return transfer.SearchImpact{}, err
	}
	result.TokenEstimateMethod = transfer.EmbeddingTokenEstimateMethod
	result.Disclosure = transfer.RebuildDisclosure + " Counts and cost are preliminary until the frozen snapshot is validated."
	return result, nil
}

func sourceSummaryTx(tx *gorm.DB, team uuid.UUID) ([]transfer.Counter, error) {
	queries := []string{
		"SELECT 'people.'||kind AS name,count(*) AS count FROM actor_identities WHERE id IN (" + selectedActorIDs + ") GROUP BY kind",
		"SELECT 'memberships.'||status AS name,count(*) AS count FROM team_memberships WHERE team_id=$1 GROUP BY status",
		"SELECT 'credentials.'||CASE WHEN status='active' AND expires_at<=clock_timestamp() THEN 'expired' ELSE status END AS name,count(*) AS count FROM credentials WHERE team_id=$1 AND kind='api_key' GROUP BY 1",
		"SELECT 'spaces.'||kind||'.'||lifecycle_state AS name,count(*) AS count FROM memory_spaces WHERE team_id=$1 GROUP BY kind,lifecycle_state",
		"SELECT 'evidence.'||space.kind AS name,count(*) AS count FROM evidence_fragments fragment JOIN memory_spaces space ON space.team_id=fragment.team_id AND space.id=fragment.space_id WHERE fragment.team_id=$1 GROUP BY space.kind",
		"SELECT 'stored_membership_grants.'||grant_name AS name,count(*) AS count FROM membership_grants grant_row JOIN team_memberships membership ON membership.id=grant_row.membership_id WHERE membership.team_id=$1 AND grant_name IN ('read','write') GROUP BY grant_name",
	}
	result := []transfer.Counter{}
	for _, query := range queries {
		values := []transfer.Counter{}
		if err := tx.Raw(query, team).Scan(&values).Error; err != nil {
			return nil, err
		}
		result = append(result, values...)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result, nil
}
