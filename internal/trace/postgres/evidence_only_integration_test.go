//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	accesspostgres "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/markhuangai/dense-mem/internal/tools/registry"
	traceapp "github.com/markhuangai/dense-mem/internal/trace"
	tracecontract "github.com/markhuangai/dense-mem/internal/trace/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestEvidenceOnlyPostgresTraceDefaultEventBudgetReportsOmissions(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	team := createLedgerTeam(t, admin, rls, "default-trace-budget")
	owner := createLedgerProfile(t, admin, rls, team, "trace owner")
	store := knowledge.NewStore(app, rls)
	evidence := []knowledge.EvidenceInput{{
		Content:      "Exact trace budget Evidence.",
		ForceInsert:  true,
		InitialEvent: &knowledge.SecurityEventDraft{EventKind: "deterministic_scan", Decision: "pass", Reason: "accepted"},
	}}
	ingest, err := store.CreateIngestForTest(ctx, knowledge.CreateIngestInput{TeamID: team, OwnerProfileID: owner, IdempotencyKey: "trace-budget", RequestHash: "trace-budget", Evidence: evidence})
	require.NoError(t, err)
	id := ingest.Evidence[0].FragmentID
	originalIngest := ingest.IngestID
	var space string
	var generation int64
	require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT space_id::text,space_generation FROM evidence_fragments WHERE team_id=?::uuid AND fragment_id=?::uuid`, team, id).Row().Scan(&space, &generation)
	}))
	actorCtx := requestctx.WithActor(ctx, requestctx.Actor{TeamID: uuid.MustParse(team), OwnerID: uuid.MustParse(owner), Grants: []string{"read", "write"}, AllowedSpaces: []domain.MemorySpaceAccess{{ID: uuid.MustParse(space), Kind: domain.MemorySpaceTeamShared, Generation: generation}}})
	require.NoError(t, rls.WithTeamProfileTx(actorCtx, app, team, owner, func(tx *gorm.DB) error {
		for range 99 {
			ingestID := uuid.NewString()
			if err := tx.Exec(`INSERT INTO knowledge_ingests
 SELECT (jsonb_populate_record(NULL::knowledge_ingests,to_jsonb(ingest)||jsonb_build_object('ingest_id',?::uuid,'idempotency_key',?::text))).*
 FROM knowledge_ingests ingest WHERE team_id=?::uuid AND ingest_id=?::uuid`, ingestID, "trace-history:"+ingestID, team, originalIngest).Error; err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO evidence_occurrences
 SELECT (jsonb_populate_record(NULL::evidence_occurrences,to_jsonb(occurrence)||jsonb_build_object('occurrence_id',?::uuid,'ingest_id',?::uuid))).*
 FROM evidence_occurrences occurrence WHERE team_id=?::uuid AND occurrence_id=?::uuid`, uuid.NewString(), ingestID, team, id).Error; err != nil {
				return err
			}
		}
		return nil
	}))
	excludeContent := false
	budgeted, err := New(app, rls).TraceEvidence(actorCtx, tracecontract.Input{TeamID: team, EvidenceID: id, IncludeEvidenceContent: &excludeContent})
	require.NoError(t, err)
	require.Len(t, budgeted.Occurrences, 100)
	require.Contains(t, budgeted.Omissions, "decisions_max_events")
	require.Contains(t, budgeted.Omissions, "evidence_content_excluded_by_request")
	require.True(t, budgeted.Evidence.ContentOmitted)
}

func TestEvidenceOnlyPostgresTraceBudgetsAndCanonicalProvenance(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	team := createLedgerTeam(t, admin, rls, "evidence-only-trace")
	owner := createLedgerProfile(t, admin, rls, team, "owner A")
	peer := createLedgerProfile(t, admin, rls, team, "reader B")
	store := knowledge.NewStore(app, rls)
	content := strings.Repeat("界🙂", 9000) + "尾"
	ingest, err := store.CreateIngestForTest(ctx, knowledge.CreateIngestInput{TeamID: team, OwnerProfileID: owner, IdempotencyKey: "retained-long-evidence", RequestHash: "retained-long-evidence", Evidence: []knowledge.EvidenceInput{{Content: content, SourceKey: "document:trace", SourceRevisionToken: "revision-1", SourceRef: "document:trace", SourceRevisionEnvelope: map[string]any{"exact": "Original source envelope"}}}})
	require.NoError(t, err)
	id := ingest.Evidence[0].FragmentID
	var spaceID string
	var generation int64
	require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT space_id::text,space_generation FROM evidence_fragments WHERE team_id=?::uuid AND fragment_id=?::uuid`, team, id).Row().Scan(&spaceID, &generation)
	}))
	actorCtx := requestctx.WithActor(ctx, requestctx.Actor{TeamID: uuid.MustParse(team), OwnerID: uuid.MustParse(peer), Grants: []string{"read"}, AllowedSpaces: []domain.MemorySpaceAccess{{ID: uuid.MustParse(spaceID), Kind: domain.MemorySpaceTeamShared, Generation: generation}}})
	adapter := New(app, rls)
	path := filepath.Join(t.TempDir(), "trace-export.jsonl")
	output, err := os.Create(path)
	require.NoError(t, err)
	defer output.Close()
	previous := os.Stdout
	os.Stdout = output
	logger := observability.NewWithProtector(slog.LevelDebug, observability.NewCredentialProtector("trace-export-credential-canary"))
	os.Stdout = previous
	service := traceapp.NewSemantic(adapter, logger)
	active, err := registry.BuildActive(registry.Dependencies{TraceBindings: registry.TraceBindings{Service: service}})
	require.NoError(t, err)
	tool, present := active.Get(registry.ToolTraceMemory)
	require.True(t, present)
	wire, err := tool.Invoke(actorCtx, team, map[string]any{"evidence_id": id})
	require.NoError(t, err)
	require.NoError(t, registry.ValidateInput(registry.Tool{InputSchema: tool.OutputSchema}, wire))
	require.Equal(t, []any{}, wire["lifecycle"])
	for _, maximum := range []int{1, 2000, 16384, 99999} {
		request := traceapp.TraceRequest{EvidenceID: id, MaxFragmentContentRunes: maximum}
		result, err := service.Trace(actorCtx, "", request)
		require.NoError(t, err)
		expected := min(maximum, 16384)
		require.Equal(t, string([]rune(content)[:expected]), result.Semantic.Evidence.Content)
		require.True(t, result.Semantic.Truncated)
		require.Contains(t, result.Semantic.Omissions, "evidence_content_max_runes")
		require.Equal(t, owner, result.Semantic.Evidence.OwnerProfileID)
	}
	no := false
	omitted, err := adapter.TraceEvidence(actorCtx, tracecontract.Input{TeamID: team, EvidenceID: id, IncludeEvidenceContent: &no, IncludeTransitions: &no})
	require.NoError(t, err)
	require.Empty(t, omitted.Evidence.Content)
	require.True(t, omitted.Evidence.ContentOmitted)
	require.False(t, omitted.Evidence.ContentTruncated)
	require.Contains(t, omitted.Omissions, "evidence_content_excluded_by_request")
	require.Contains(t, omitted.Omissions, "lifecycle_excluded_by_request")
	bounded, err := adapter.TraceEvidence(actorCtx, tracecontract.Input{TeamID: team, EvidenceID: id, MaxEvents: 1})
	require.NoError(t, err)
	require.LessOrEqual(t, len(bounded.Occurrences)+len(bounded.SourceRevisions)+len(bounded.Decisions)+len(bounded.Lifecycle)+len(bounded.SearchDocuments), 1)
	require.True(t, bounded.Truncated)
	require.Contains(t, bounded.Omissions, "source_revisions_max_events")
	retained, err := adapter.TraceEvidence(actorCtx, tracecontract.Input{TeamID: team, EvidenceID: id})
	require.NoError(t, err)
	require.Len(t, retained.SourceRevisions, 1)
	require.Equal(t, "revision-1", retained.SourceRevisions[0].RevisionToken)
	require.Equal(t, map[string]any{"exact": "Original source envelope"}, retained.SourceRevisions[0].Envelope)
	require.Equal(t, owner, retained.Evidence.OwnerProfileID)
	foreign := createLedgerTeam(t, admin, rls, "foreign trace")
	foreignOwner := createLedgerProfile(t, admin, rls, foreign, "reader C")
	foreignCtx := requestctx.WithActor(context.Background(), requestctx.Actor{TeamID: uuid.MustParse(foreign), OwnerID: uuid.MustParse(foreignOwner), Grants: []string{"read"}})
	require.NoError(t, output.Close())
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(body), "trace-export-credential-canary")
	traced := 0
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record))
		require.Equal(t, "DEBUG", record["level"])
		switch record["msg"] {
		case "trace_evidence_selection":
			traced++
			require.Equal(t, id, record["evidence_id"])
			require.Equal(t, team, record["team_id"])
			require.NotEmpty(t, record["limits"])
			require.NotEmpty(t, record["selection"])
			require.NotEmpty(t, record["omissions"])
			require.Equal(t, "completed", record["outcome"])
		}
	}
	require.Equal(t, 5, traced)

	t.Run("historical_alias_lifecycle", func(t *testing.T) {
		aliases := []string{uuid.NewString(), uuid.NewString()}
		credentials := accesspostgres.NewCredentialRepository(app, rls, nil)
		credential, err := credentials.GetByIDForTeam(ctx, uuid.MustParse(team), uuid.MustParse(owner))
		require.NoError(t, err)
		require.NotNil(t, credential)
		ownerCtx := requestctx.WithActor(ctx, requestctx.Actor{TeamID: credential.TeamID, OwnerID: credential.OwnerID, IdentityID: credential.ActorIdentityID, MembershipID: credential.MembershipID, CredentialID: &credential.ID, Grants: credential.Scopes, AllowedSpaces: credential.MemorySpaces()})
		peerCredential, err := credentials.GetByIDForTeam(ctx, uuid.MustParse(team), uuid.MustParse(peer))
		require.NoError(t, err)
		require.NotNil(t, peerCredential)
		peerCtx := requestctx.WithActor(ctx, requestctx.Actor{TeamID: peerCredential.TeamID, OwnerID: peerCredential.OwnerID, IdentityID: peerCredential.ActorIdentityID, MembershipID: peerCredential.MembershipID, CredentialID: &peerCredential.ID, Grants: peerCredential.Scopes, AllowedSpaces: peerCredential.MemorySpaces()})
		require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
			for index, alias := range aliases {
				if err := tx.Exec(`INSERT INTO evidence_occurrences
 SELECT (jsonb_populate_record(NULL::evidence_occurrences,to_jsonb(occurrence)||jsonb_build_object('occurrence_id',?::uuid,'evidence_index',?::int))).*
 FROM evidence_occurrences occurrence WHERE team_id=?::uuid AND occurrence_id=?::uuid`, alias, index+1, team, id).Error; err != nil {
					return err
				}
				if err := tx.Exec(`INSERT INTO evidence_fragments
 SELECT (jsonb_populate_record(NULL::evidence_fragments,to_jsonb(fragment)||jsonb_build_object('fragment_id',?::uuid,'evidence_index',?::int))).*
 FROM evidence_fragments fragment WHERE team_id=?::uuid AND fragment_id=?::uuid`, alias, index+1, team, id).Error; err != nil {
					return err
				}
				if err := tx.Exec(`INSERT INTO evidence_exact_aliases(team_id,alias_fragment_id,alias_owner_profile_id,canonical_fragment_id,canonical_owner_profile_id,space_id,space_generation)
 SELECT team_id,?::uuid,owner_profile_id,fragment_id,owner_profile_id,space_id,space_generation
 FROM evidence_fragments WHERE team_id=?::uuid AND fragment_id=?::uuid`, alias, team, id).Error; err != nil {
					return err
				}
			}
			return nil
		}))
		_, err = store.RetractEvidence(peerCtx, knowledge.RetractEvidenceInput{TeamID: team, OwnerProfileID: peer, EvidenceIDs: []string{aliases[0]}, Reason: "Foreign owner", IdempotencyKey: "alias-peer-retraction", RequestHash: "alias-peer-retraction"})
		require.Error(t, err)
		retracted, err := store.RetractEvidence(ownerCtx, knowledge.RetractEvidenceInput{TeamID: team, OwnerProfileID: owner, EvidenceIDs: []string{aliases[0]}, Reason: "Historical alias retraction", IdempotencyKey: "alias-retraction", RequestHash: "alias-retraction"})
		require.NoError(t, err)
		require.Equal(t, "completed", retracted.ProcessingState)
		replacement, err := store.CreateIngestForTest(ownerCtx, knowledge.CreateIngestInput{TeamID: team, OwnerProfileID: owner, SpaceID: spaceID, SpaceGeneration: generation, IdempotencyKey: "alias-replacement", RequestHash: "alias-replacement", Evidence: []knowledge.EvidenceInput{{Content: "Replacement for a historical alias.", IdempotencyKey: "alias-replacement-evidence", SupersedesEvidenceIDs: []string{aliases[1]}}}})
		require.NoError(t, err)
		for _, evidenceID := range append([]string{id}, aliases...) {
			traced, err := adapter.TraceEvidence(actorCtx, tracecontract.Input{TeamID: team, EvidenceID: evidenceID})
			require.NoError(t, err)
			require.Equal(t, id, traced.Evidence.FragmentID)
			require.Len(t, traced.Lifecycle, 2)
			events := map[string]tracecontract.TraceEvidenceLifecycleEvent{}
			for _, event := range traced.Lifecycle {
				events[event.TargetFragmentID] = event
			}
			require.Equal(t, "retract", events[aliases[0]].Action)
			require.Equal(t, "supersede", events[aliases[1]].Action)
			require.Equal(t, replacement.Evidence[0].FragmentID, events[aliases[1]].ReplacementFragmentID)
			_, err = adapter.TraceEvidence(foreignCtx, tracecontract.Input{TeamID: foreign, EvidenceID: evidenceID})
			require.ErrorIs(t, err, tracecontract.ErrEvidenceNotFound)
		}
		withoutTransitions, err := adapter.TraceEvidence(actorCtx, tracecontract.Input{TeamID: team, EvidenceID: aliases[0], IncludeTransitions: &no})
		require.NoError(t, err)
		require.Empty(t, withoutTransitions.Lifecycle)
		require.Contains(t, withoutTransitions.Omissions, "lifecycle_excluded_by_request")
		limited, err := adapter.TraceEvidence(actorCtx, tracecontract.Input{TeamID: team, EvidenceID: aliases[0], MaxEvents: 1})
		require.NoError(t, err)
		require.LessOrEqual(t, len(limited.Occurrences)+len(limited.SourceRevisions)+len(limited.Decisions)+len(limited.Lifecycle)+len(limited.SearchDocuments), 1)
		require.True(t, limited.Truncated)
	})
}
