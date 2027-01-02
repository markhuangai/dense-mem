//go:build integration

package migrationapp

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	ledger "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	"github.com/markhuangai/dense-mem/internal/recall"
	recallpg "github.com/markhuangai/dense-mem/internal/recall/postgres"
	remember "github.com/markhuangai/dense-mem/internal/remember/service"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	search "github.com/markhuangai/dense-mem/internal/search/postgres"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	trace "github.com/markhuangai/dense-mem/internal/trace/contract"
	tracepg "github.com/markhuangai/dense-mem/internal/trace/postgres"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const progressText = "Exact progress Evidence. café 🧭"

type schemaData struct {
	a, b, c                                  *domain.Credential
	shared, private, submission, requestHash string
	request                                  remember.RememberRequest
	erasure                                  uuid.UUID
}

func fixtureActor(ctx context.Context, key *domain.Credential) context.Context {
	return requestctx.WithActor(ctx, requestctx.Actor{TeamID: key.TeamID, OwnerID: key.OwnerID, IdentityID: key.ActorIdentityID, MembershipID: key.MembershipID, CredentialID: &key.ID, KeyRevision: 1, ReadRevision: 1, AuthMethod: "api_key", Role: key.Role, Grants: key.Scopes, AllowedSpaces: key.MemorySpaces()})
}

func seedSchemaData(t *testing.T, db *gorm.DB) schemaData {
	t.Helper()
	ctx, rls := t.Context(), storage.NewRLS()
	var f schemaData
	var team, owner uuid.UUID
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT e.team_id,owner_profile_id,max(fragment_id::text) FILTER(WHERE kind='team_shared'),max(fragment_id::text) FILTER(WHERE kind='private')
  FROM evidence_fragments e JOIN memory_spaces s ON s.id=e.space_id AND e.team_id=s.team_id
  GROUP BY e.team_id,owner_profile_id`).Row().Scan(&team, &owner, &f.shared, &f.private)
	}))
	a, err := testfixture.LegacyCredential(ctx, db, rls, team, owner)
	require.NoError(t, err)
	f.a = a
	other := &domain.Team{Name: "other-fixture"}
	require.NoError(t, access.NewTeamRepository(db, rls).Create(ctx, other))
	create := func(team uuid.UUID, name string) *domain.Credential {
		key := &domain.Credential{ID: uuid.New(), TeamID: team, Name: name, KeyHash: "synthetic-" + name, KeyPrefix: uuid.NewString()[:20], KeySuffix: "test", Scopes: []string{"read", "write"}}
		require.NoError(t, testfixture.CreateLegacyCredential(ctx, db, rls, key))
		return key
	}
	f.b, f.c = create(team, "teammate"), create(other.ID, "outsider")
	actor := fixtureActor(ctx, a)
	repo := ledger.NewStore(db, rls)
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Exec(`UPDATE app_config SET value='https://example.org/dense/' WHERE key='SSO_PUBLIC_BASE_URL';
  INSERT INTO embedding_contracts(embedding_contract_id,contract_key,version,provider,model,dimensions,distance_metric,vector_normalization,document_format_version,query_format_version,lifecycle_state)
  VALUES(gen_random_uuid(),'test-contract',1,'test','test-model',3,'cosine','provider',1,1,'active');
  INSERT INTO search_index_generations(search_index_generation_id,generation,embedding_contract_id,embedding_dimensions,ann_strategy,operator_class,indexed_expression,physical_index_name,exact_max_rows,allow_exact_fallback,activation_state,activated_at)
  SELECT gen_random_uuid(),1,embedding_contract_id,3,'exact','','','',10000,true,'active',now() FROM embedding_contracts`).Error
	}))
	for id, space := range map[string]uuid.UUID{f.shared: a.TeamSharedSpaceID, f.private: a.MemorySpaceID} {
		_, err := repo.UpsertSearchDocument(actor, knowledge.UpsertSearchDocumentInput{TeamID: team.String(), OwnerProfileID: owner.String(), SourceKind: "evidence", SourceID: id, SourceVersion: 1, SpaceID: space.String(), DocumentText: progressText})
		require.NoError(t, err)
	}
	f.request = remember.RememberRequest{TargetSpace: domain.MemorySpaceTeamShared, IdempotencyKey: "exact-replay", Evidence: []remember.RememberEvidenceInput{{Content: progressText, SourceType: "document", SourceKey: "doc://schema", SourceRevision: "first"}}}
	f.requestHash, err = remember.CanonicalRequestHash(f.request)
	require.NoError(t, err)
	ingest, err := repo.CreateIngestForTest(actor, knowledge.CreateIngestInput{TeamID: team.String(), OwnerProfileID: owner.String(), SpaceID: a.TeamSharedSpaceID.String(), SpaceGeneration: 1, IdempotencyKey: f.request.IdempotencyKey, RequestHash: f.requestHash, Metadata: map[string]any{"contract_version": domain.ContractVersion},
		Evidence: []knowledge.EvidenceInput{{Content: progressText, SourceType: "document", SourceKey: "doc://schema", SourceRevisionToken: "first", SourceRevisionContentHash: f.requestHash}}})
	require.NoError(t, err)
	f.submission = ingest.IngestID
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO evidence_exact_aliases(team_id,alias_fragment_id,alias_owner_profile_id,canonical_fragment_id,canonical_owner_profile_id,space_id,space_generation) VALUES(?,?,?,?,?,?,1)`, team, ingest.Evidence[0].FragmentID, owner, f.shared, owner, a.TeamSharedSpaceID).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO recall_feedback_events(recall_id,team_id,profile_id,key_id,query,result_refs,result_count,space_id,space_generation)
  VALUES('before-upgrade',?,?,?,'progress',jsonb_build_array(jsonb_build_object('evidence_id',?::text)),1,?,1)`, team, owner, owner, f.shared, a.TeamSharedSpaceID).Error
	}))
	require.NoError(t, repo.RecordRememberAttempt(actor, knowledge.RememberAttemptRecordInput{TeamID: team.String(), OwnerProfileID: owner.String(), AttemptID: f.submission, SpaceID: a.TeamSharedSpaceID.String(), SpaceGeneration: 1, IdempotencyKey: f.request.IdempotencyKey, RequestHash: f.requestHash, ContractVersion: domain.ContractVersion, SubmissionKind: "remember", Outcome: "completed", RetryabilitySet: true, EvidenceCount: 1, PublicResult: map[string]any{
		"contract_version": domain.ContractVersion, "submission_id": f.submission, "submission_kind": "remember", "processing_state": "completed", "space_kind": "team_shared", "search_state": "current", "correlation_id": f.submission, "errors": []any{},
		"evidence": []any{map[string]any{"evidence_id": f.shared, "evidence_index": 0, "content_hash": ingest.Evidence[0].ContentHash, "disposition": "stored", "search_state": "current", "superseded_evidence_ids": []any{}}}}}))
	retired, err := repo.CreateIngestForTest(actor, knowledge.CreateIngestInput{TeamID: team.String(), OwnerProfileID: owner.String(), SpaceID: a.TeamSharedSpaceID.String(), SpaceGeneration: 1, IdempotencyKey: "old", RequestHash: "old", Evidence: []knowledge.EvidenceInput{{Content: "Previously withdrawn statement"}}})
	require.NoError(t, err)
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Exec(`WITH retired AS (INSERT INTO evidence_lifecycle_operations(team_id,owner_profile_id,action,idempotency_key,request_hash,reason,actor_profile_id,space_id,space_generation)
 VALUES(?,?,'retract','prior-retraction','prior-hash','obsolete',?,?,1) RETURNING *)
 INSERT INTO evidence_lifecycle_events(team_id,lifecycle_operation_id,target_fragment_id,owner_profile_id,action,space_id,space_generation,target_occurrence_id)
 SELECT team_id,lifecycle_operation_id,?,owner_profile_id,action,space_id,space_generation,? FROM retired`, team, owner, owner, a.TeamSharedSpaceID, retired.Evidence[0].FragmentID, retired.Evidence[0].FragmentID).Error
	}))
	f.erasure = uuid.New()
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO private_memory_legal_holds(team_id,space_id,reason_code,actor_class) VALUES(?,?,'fixture-hold','control')`, team, a.MemorySpaceID).Error; err != nil {
			return err
		}
		if err := tx.Exec(`UPDATE memory_spaces SET generation=generation+1,lifecycle_state='sealed',sealed_at=now(),updated_at=now() WHERE id=?`, f.b.MemorySpaceID).Error; err != nil {
			return err
		}
		return tx.Exec(`WITH operation AS (
 INSERT INTO private_memory_erasure_operations(id,team_id,space_id,space_kind,action,actor_class,reason_code,target_generation,idempotency_scope_hash,request_hash)
 VALUES(?,?,?,'private','erase_private','control','fixture-erasure',1,repeat('1',64),repeat('2',64)) RETURNING *)
 INSERT INTO private_memory_erasure_idempotency_keys(idempotency_scope_hash,request_hash,operation_id)
 SELECT idempotency_scope_hash,request_hash,id FROM operation`, f.erasure, team, f.b.MemorySpaceID).Error
	}))
	return f
}

func seedOriginalSpans(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, storage.NewRLS().WithSystemTx(t.Context(), db, func(tx *gorm.DB) error {
		return tx.Exec(`SET LOCAL app.storage_layout='feature-storage-v1';
  INSERT INTO remember_submitted_items(team_id,source_item_id,ingest_id,owner_profile_id,space_id,space_generation,submitted_index,content,content_hash,policy_version,source_id,source_revision_id)
  SELECT team_id,gen_random_uuid(),ingest_id,owner_profile_id,space_id,space_generation,evidence_index,content,content_hash,'remember.semantic-partition.v1',source_id,source_revision_id FROM evidence_occurrences;
  INSERT INTO remember_item_partitions(team_id,source_item_id,owner_profile_id,space_id,space_generation,partition_index,occurrence_id,span_start,span_end)
  SELECT i.team_id,i.source_item_id,i.owner_profile_id,i.space_id,i.space_generation,0,o.occurrence_id,0,char_length(o.content)
  FROM remember_submitted_items i JOIN evidence_occurrences o USING(team_id,ingest_id,owner_profile_id) WHERE o.evidence_index=i.submitted_index`).Error
	}))
}

// Compare complete immutable rows. The added nullable replacement link is
// absent in v2.8.0. The historical denial field defaults to false.
// Apply those expectations before merging the actual fields so drift fails.
func preservedData(t *testing.T, db *gorm.DB, spans bool) map[string]string {
	t.Helper()
	tables := "teams credentials actor_identities team_memberships ownership_aliases memory_spaces knowledge_ingests evidence_sources evidence_source_revisions evidence_exact_aliases evidence_occurrences evidence_fragments evidence_lifecycle_operations evidence_lifecycle_events remember_attempts audit_log private_memory_legal_holds private_memory_erasure_operations private_memory_erasure_idempotency_keys search_documents"
	if spans {
		tables += " remember_submitted_items remember_item_partitions"
	}
	result := map[string]string{}
	require.NoError(t, storage.NewRLS().WithSystemReadOnlyRepeatableTx(t.Context(), db, func(tx *gorm.DB) error {
		for _, table := range strings.Fields(tables) {
			var rows string
			defaults := "{}"
			projection := "to_jsonb(row_value)"
			switch table {
			case "private_memory_legal_holds":
				projection = "(to_jsonb(row_value)-'reason_code'-'actor_class'-'retired_at')"
			case "team_memberships":
				defaults = `{"transfer_access_denied":false,"end_reason":null,"ended_at":null,"departure_evidence":null}`
			case "credentials":
				defaults = `{"management_class":"team","read_revision":1,"key_revision":1,"read_owner_notes":false,"issued_by_membership_id":null,"owner_membership_id":null}`
			case "ownership_aliases":
				projection = `jsonb_build_object('membership_id',(SELECT m.id FROM team_memberships m WHERE m.team_id=row_value.team_id AND m.actor_identity_id=row_value.canonical_identity_id)) || to_jsonb(row_value)`
			case "memory_spaces":
				defaults = `{"private_employee_membership_id":null}`
				projection = `jsonb_build_object('private_key_id',(SELECT c.id FROM credentials c JOIN team_memberships m ON m.actor_identity_id=c.actor_identity_id AND m.team_id=c.team_id WHERE m.id=row_value.owner_membership_id AND NOT row_value.migration_archive)) || to_jsonb(row_value)`
			case "evidence_lifecycle_events":
				defaults = `{"replacement_source_item_id":null}`
			}
			if err := tx.Raw(`SELECT coalesce(jsonb_agg(v ORDER BY v::text)::text,'[]') FROM (SELECT ?::jsonb || `+projection+` v FROM `+table+` row_value) q`, defaults).Row().Scan(&rows); err != nil {
				return err
			}
			require.NotEqual(t, "[]", rows, table)
			result[table] = rows
		}
		return nil
	}))
	return result
}

func assertDefaults(t *testing.T, db *gorm.DB, baseURL string, retired bool) string {
	t.Helper()
	feedbackKeys := 2
	maintenanceKey, state := "TOPIC_MAINTENANCE_ENABLED", "topic_maintenance_state"
	if retired {
		feedbackKeys = 0
		maintenanceKey, state = "EQUIVALENCE_MAINTENANCE_ENABLED", "equivalence_maintenance_state"
	}
	var settings string
	require.NoError(t, storage.NewRLS().WithSystemReadOnlyRepeatableTx(t.Context(), db, func(tx *gorm.DB) error {
		var revision string
		var valid bool
		if err := tx.Raw(`SELECT (SELECT value FROM app_config WHERE key='update_time'),
   (SELECT jsonb_object_agg(key,value)::text FROM app_config WHERE key<>'update_time'),
   (SELECT count(*)=? AND count(*) FILTER(WHERE key IN ('RECALL_FEEDBACK_ENABLED','RECALL_FEEDBACK_RETENTION_DAYS'))=?
     AND count(*) FILTER(WHERE key IN ('SSO_PUBLIC_BASE_URL','MCP_PUBLIC_BASE_URL'))=0 FROM app_config)
   AND (SELECT value FROM app_config WHERE key='PUBLIC_BASE_URL')=?
   AND (SELECT value FROM app_config WHERE key='APP_TIMEZONE')='Local'
   AND (SELECT value FROM app_config WHERE key='OPERATION_LOG_MAX_MIB')='1024'
   AND (SELECT value FROM app_config WHERE key=?)='false'
   AND EXISTS(SELECT 1 FROM security_settings WHERE id AND NOT enabled AND failure_threshold=10 AND failure_window_seconds=600)
   AND EXISTS(SELECT 1 FROM `+state+` WHERE singleton AND NOT paused)
   AND EXISTS(SELECT 1 FROM heading_maintenance WHERE singleton AND NOT discovered AND scans=0)
   AND NOT EXISTS(SELECT 1 FROM remember_headings)
   AND NOT EXISTS(SELECT 1 FROM recall_heading_vectors)
   AND NOT EXISTS(SELECT 1 FROM pg_trigger WHERE tgname IN ('offline_upgrade_fence','feature_storage_write_gate','operation_logs_partition_fence'))
   AND EXISTS(SELECT 1 FROM private_memory_migration_state WHERE phase='complete')`, 18+feedbackKeys, feedbackKeys, baseURL, maintenanceKey).Row().Scan(&revision, &settings, &valid); err != nil {
			return err
		}
		require.True(t, valid)
		_, err := time.Parse(time.RFC3339Nano, revision)
		return err
	}))
	return settings
}

func assertDefaultsAndReceipts(t *testing.T, db *gorm.DB, baseURL string, gooseRows int) {
	t.Helper()
	assertDefaults(t, db, baseURL, false)
	require.NoError(t, storage.NewRLS().WithSystemReadOnlyRepeatableTx(t.Context(), db, func(tx *gorm.DB) error {
		var valid bool
		if err := tx.Raw(`SELECT (SELECT count(*)=3 FROM data_migration_runs WHERE migration_version IN (20261113010001,20261124010001,20261125010001) AND phase='complete' AND inventory_fingerprint<>'' AND schema_fingerprint<>'' AND source_fingerprint IS NOT NULL)
   AND (SELECT count(*)=4 FROM v2_compatibility_markers WHERE status='compatible' AND marker_kind IN ('v2_cutover','evidence_only','feature_storage','topic_storage'))
   AND (SELECT count(*)=? AND max(version_id)=20261223120001 AND bool_and(is_applied) FROM goose_db_version)`, gooseRows).Row().Scan(&valid); err != nil {
			return err
		}
		require.True(t, valid)
		return nil
	}))
}

func (f schemaData) verifyStoredData(t *testing.T, db *gorm.DB, v3 bool) {
	t.Helper()
	ctx, rls := t.Context(), storage.NewRLS()
	require.NoError(t, rls.WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
		var valid bool
		markers := "historical_topic_marker_dispositions"
		if v3 {
			markers = "historical_migration_markers"
		}
		if err := tx.Raw(`SELECT (SELECT count(*)=2 FROM `+markers+`)
   AND EXISTS(SELECT 1 FROM memory_spaces WHERE id=? AND sealed_at IS NOT NULL)`, f.b.MemorySpaceID).Row().Scan(&valid); err != nil {
			return err
		}
		require.True(t, valid)
		return nil
	}))
	var retired bool
	require.NoError(t, db.Raw("SELECT EXISTS(SELECT FROM goose_db_version WHERE version_id=? AND is_applied)", storage.V3RecallRetirementVersion).Row().Scan(&retired))
	require.Equal(t, v3, retired)
	if !v3 {
		require.NoError(t, rls.WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
			var legacy bool
			if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM recall_outcomes WHERE recall_id='before-upgrade' AND method='legacy' AND result_refs->0->>'evidence_id'=?)`, f.shared).Row().Scan(&legacy); err != nil {
				return err
			}
			require.True(t, legacy)
			return nil
		}))
	}
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		query := "SELECT released_at IS NULL AND reason_code='fixture-hold' AND actor_class='control' FROM private_memory_legal_holds WHERE space_id=?"
		if v3 {
			query = "SELECT retired_at IS NOT NULL FROM private_memory_legal_holds WHERE space_id=?"
		}
		var verified bool
		if err := tx.Raw(query, f.a.MemorySpaceID).Row().Scan(&verified); err != nil {
			return err
		}
		require.True(t, verified)
		return nil
	}))
}

func (f schemaData) verifyV3(t *testing.T, db *gorm.DB) {
	t.Helper()
	f.verifyStoredData(t, db, true)
	ctx, rls := t.Context(), storage.NewRLS()
	p := privacy.NewPrivateMemoryRepository(db, rls)
	require.NoError(t, p.Prepare(ctx))
	op, err := p.GetOperation(ctx, f.erasure)
	require.NoError(t, err)
	require.NotNil(t, op)
	require.Equal(t, f.b.MemorySpaceID, *op.SpaceID)
	repo := ledger.NewStore(db, rls)
	reader := recall.NewRetrieval(recallpg.NewStore(db, rls, search.NewStore(db, rls), recallpg.LoadRecallEvidenceConflictRecords))
	for _, key := range []*domain.Credential{f.a, f.b, f.c} {
		actor := fixtureActor(ctx, key)
		team, owner := key.TeamID.String(), key.OwnerID.String()
		seen, err := p.GetOwnerOperation(actor, key.TeamID, f.erasure, nil, &key.ID)
		require.NoError(t, err)
		require.Equal(t, key == f.b, seen != nil)
		attempt, err := repo.LoadRememberAttempt(actor, knowledge.RememberAttemptLookupInput{TeamID: team, OwnerProfileID: owner, IdempotencyKey: f.request.IdempotencyKey, SpaceID: key.TeamSharedSpaceID.String(), SpaceGeneration: 1})
		if key == f.a {
			require.NoError(t, err)
			require.Equal(t, f.requestHash, attempt.RequestHash)
		} else {
			require.ErrorIs(t, err, ledger.ErrRememberAttemptNotFound)
		}
		for _, id := range []string{f.shared, f.private} {
			shared := id == f.shared
			allowed := key == f.a || shared && key == f.b
			tr, err := tracepg.New(db, rls).TraceEvidence(actor, trace.Input{TeamID: team, EvidenceID: id})
			if allowed {
				require.NoError(t, err)
				require.Equal(t, progressText, tr.Evidence.Content)
			} else {
				require.ErrorIs(t, err, trace.ErrEvidenceNotFound)
			}
			space, kind := key.MemorySpaceID, domain.MemorySpacePrivate
			if shared {
				space, kind = key.TeamSharedSpaceID, domain.MemorySpaceTeamShared
			}
			hits, err := reader.RecallEvidence(actor, recallpg.RecallEvidenceInput{TeamID: team, SpaceID: space.String(), SpaceKind: string(kind), Query: "progress", Limit: 10})
			require.NoError(t, err)
			if allowed {
				require.Len(t, hits.Results, 1)
				require.Equal(t, id, hits.Results[0].EvidenceID)
			} else {
				require.Empty(t, hits.Results)
			}
			if key != f.a {
				_, err = repo.RetractEvidence(actor, knowledge.RetractEvidenceInput{TeamID: team, OwnerProfileID: owner, EvidenceIDs: []string{id}, Reason: "denied", IdempotencyKey: "denied-" + id, RequestHash: "denied"})
				require.ErrorIs(t, err, ledger.ErrEvidenceLifecycleNotFound)
			}
		}
	}
	// No provider dependencies are installed. Only the durable attempt can succeed.
	service := remember.NewService(remember.Dependencies{Synchronous: remember.NewSynchronousProcessor(remember.ProcessorDependencies{Ledger: repo})})
	actor := fixtureActor(ctx, f.a)
	replay, err := service.Remember(actor, f.request)
	require.NoError(t, err)
	require.Equal(t, "dense-mem.v2.8.0", replay.ContractVersion)
	require.Equal(t, f.submission, replay.SubmissionID)
	require.Len(t, replay.Evidence, 1)
	require.Equal(t, f.shared, replay.Evidence[0].EvidenceID)
	changed := f.request
	changed.Evidence = []remember.RememberEvidenceInput{{Content: "different"}}
	_, err = service.Remember(actor, changed)
	require.ErrorIs(t, err, remember.ErrRememberConflict)
}
