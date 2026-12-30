//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	access "github.com/markhuangai/dense-mem/internal/access/contract"
	audit "github.com/markhuangai/dense-mem/internal/audit/contract"
	auditpg "github.com/markhuangai/dense-mem/internal/audit/postgres"
	knowledgecontract "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	knowledgepostgres "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	operationspg "github.com/markhuangai/dense-mem/internal/operations/postgres"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	recall "github.com/markhuangai/dense-mem/internal/recall/postgres"
	searchcontract "github.com/markhuangai/dense-mem/internal/search/contract"
	searchpostgres "github.com/markhuangai/dense-mem/internal/search/postgres"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
)

func deletionEvent(id uuid.UUID) audit.Entry {
	team := id.String()
	return audit.Entry{ID: uuid.NewString(), ProfileID: &team, EntityID: team, Timestamp: time.Now().UTC(), Operation: "DELETE", EntityType: "team", ActorRole: "control", CorrelationID: uuid.NewString(), Metadata: []byte("{}")}
}
func deleteFixtureTeam(ctx context.Context, r *teamRepository, id uuid.UUID) error {

	_, err := r.WithTeamMemoryPurger(privacy.NewPrivateMemoryRepository(r.db, r.rls)).DeleteLocal(ctx, id, deletionEvent(id))
	return err
}

// Historical selector retained for the registered database precheck.
func TestTeamSoftDeletePreservesSemanticLedgerAndRejectsFutureWork(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "team-delete-tombstone")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "owner-delete-tombstone")
	otherTeamID := createLedgerTeam(t, adminDB, rls, "team-delete-transfer-target")
	insertSearchTestContract(t, adminDB, rls, "team-delete-search-read", 3, "exact", "")
	secondaryProfileID := createLedgerProfile(t, adminDB, rls, teamID, "secondary-delete-tombstone")
	ledger := knowledgepostgres.NewStore(appDB, rls)

	created, err := ledger.CreateIngestForTest(ctx, CreateIngestInput{
		TeamID:         teamID,
		OwnerProfileID: ownerID,
		IdempotencyKey: "team-delete-preserve",
		RequestHash:    "team-delete-preserve-hash",
		Evidence: []EvidenceInput{{
			Content: "Team deletion preserves accepted evidence provenance.",
		}},
	})
	require.NoError(t, err)
	require.NotNil(t, created)
	projectionRepo := knowledgepostgres.NewStore(appDB, rls)
	searchDoc, err := projectionRepo.UpsertSearchDocument(ctx, UpsertSearchDocumentInput{
		TeamID:         teamID,
		OwnerProfileID: ownerID,
		SourceKind:     "evidence",
		SourceID:       created.Evidence[0].FragmentID,
		SourceVersion:  1,
		DocumentText:   "Team deletion preserves accepted evidence provenance.",
	})
	require.NoError(t, err)
	require.NotEmpty(t, searchDoc.SearchDocumentID)
	apiKeyRepo := NewCredentialRepository(appDB, rls, nil)
	apiRows, err := apiKeyRepo.UpdateNameForTeam(ctx, uuid.MustParse(teamID), uuid.MustParse(ownerID), "owner-before-delete")
	require.NoError(t, err)
	require.EqualValues(t, 1, apiRows)
	ssoRepo := NewSSORepository(appDB, rls)
	provider := &domain.SSOProvider{
		Name:         "team delete oidc",
		Kind:         domain.SSOProviderKindGenericOIDC,
		IssuerURL:    "https://idp.example.test",
		ClientID:     "client",
		GroupsScopes: []string{},
		Enabled:      true,
	}
	require.NoError(t, ssoRepo.CreateProvider(ctx, provider))
	mapping := &domain.SSOGroupMapping{
		ID:         uuid.New(),
		ProviderID: provider.ID,
		TeamID:     uuid.MustParse(teamID),
		GroupID:    "group-delete",
		GroupName:  "Delete Team Group",
		Scopes:     []string{"read"},
		Role:       "member",
		Enabled:    true,
	}
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Exec(`
			INSERT INTO sso_group_mappings (
			    id, provider_id, team_id, group_id, group_name, scopes, role, enabled
			) VALUES (
			    ?::uuid, ?::uuid, ?::uuid, ?, ?, ?::text[], ?, true
			)
		`, mapping.ID, mapping.ProviderID, mapping.TeamID, mapping.GroupID, mapping.GroupName, pq.Array(mapping.Scopes), mapping.Role).Error
	}))

	id := uuid.MustParse(teamID)
	profileRepo := NewTeamRepository(appDB, rls)
	usage := operationspg.NewUsageMetricsRepository(appDB, rls)
	start := time.Now().UTC().Truncate(time.Minute)
	bucket := domain.UsageMetricBucket{
		BucketStart: start, TeamID: id, KeyID: uuid.MustParse(secondaryProfileID), CredentialID: uuid.New(),
		Route: "/mcp", Method: "POST", StatusClass: 2, RequestCount: 7, MCPToolCalls: 4, LastSeenAt: start,
	}
	flush := func(b domain.UsageMetricBucket) error {
		return usage.UpsertBuckets(ctx, uuid.New(), []domain.UsageMetricBucket{b})
	}
	require.NoError(t, flush(bucket))
	revoked, err := apiKeyRepo.RevokeForTeam(ctx, id, uuid.MustParse(secondaryProfileID))
	require.NoError(t, err)
	require.EqualValues(t, 1, revoked)
	require.NoError(t, deleteFixtureTeam(ctx, profileRepo, id))
	require.ErrorIs(t, deleteFixtureTeam(ctx, profileRepo, id), access.ErrTeamNotFound)
	// A late flush can still use the retired alias. Credential buckets need
	// only the recorded team, not a matching ownership alias.
	require.NoError(t, flush(bucket))
	require.NoError(t, storage.RunUp(ctx, adminDB))
	for _, credential := range []*uuid.UUID{nil, &bucket.CredentialID} {
		snapshot, err := usage.Snapshot(ctx, domain.UsageMetricsFilter{
			From: start, To: start.Add(time.Minute), TeamID: &id, CredentialID: credential,
		})
		require.NoError(t, err)
		require.EqualValues(t, 14, snapshot.System.Requests)
		require.NotNil(t, snapshot.System.MCPToolCalls)
		require.EqualValues(t, 8, *snapshot.System.MCPToolCalls)
	}
	invalid := bucket
	invalid.KeyID = bucket.CredentialID
	require.ErrorContains(t, flush(invalid), "missing usage owner")
	invalid.TeamID = uuid.New()
	require.ErrorContains(t, flush(invalid), "missing team identity")
	require.ErrorContains(t, rls.WithSystemTx(ctx, appDB, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE usage_credential_buckets SET team_id=? WHERE team_id=?", invalid.TeamID, id).Error
	}), "missing team identity")
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		for _, table := range []string{"credentials", "memory_spaces", "knowledge_ingests", "evidence_fragments", "search_documents", "sso_group_mappings"} {
			var n int
			require.NoError(t, tx.Raw("SELECT count(*) FROM "+table+" WHERE team_id=?", id).Row().Scan(&n))
			require.Zero(t, n, table)
		}
		var audited bool
		require.NoError(t, tx.Raw("SELECT EXISTS(SELECT FROM team_deletions d JOIN audit_log a ON a.id=d.deletion_id AND a.team_id=d.team_id WHERE d.team_id=? AND a.operation='DELETE' AND a.actor_role='control')", id).Row().Scan(&audited))
		require.True(t, audited)
		return nil
	}))
	replacement := &domain.Team{Name: "team-delete-tombstone"}
	require.NoError(t, profileRepo.Create(ctx, replacement))
	require.NotEqual(t, id, replacement.ID)

	_, err = ledger.CreateIngestForTest(ctx, CreateIngestInput{
		TeamID:         teamID,
		OwnerProfileID: ownerID,
		IdempotencyKey: "team-delete-rejected",
		RequestHash:    "team-delete-rejected-hash",
		Evidence: []EvidenceInput{{
			Content: "This write must not commit after the team is deleted.",
		}},
	})
	require.ErrorIs(t, err, ErrTeamInactive)

	apiRows, err = apiKeyRepo.UpdateScopesForTeam(ctx, uuid.MustParse(teamID), uuid.MustParse(ownerID), []string{"read"})
	require.ErrorIs(t, err, ErrTeamInactive)
	require.Zero(t, apiRows)

	hits, err := searchpostgres.NewStore(appDB, rls).SearchFullText(ctx, searchcontract.FullTextSearchInput{
		TeamID: teamID,
		Query:  "provenance",
		Limit:  5,
	})
	require.NoError(t, err)
	require.Empty(t, hits)
	mapping.TeamID = uuid.MustParse(otherTeamID)
	err = ssoRepo.UpdateMapping(ctx, mapping)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
}

type pausedMemoryPurge struct {
	TeamMemoryPurger
	locked, release chan struct{}
}

func (p pausedMemoryPurge) PurgeTeamMemoryTx(ctx context.Context, tx *gorm.DB, id uuid.UUID, begin func() error) error {
	close(p.locked)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.release:
	}
	return p.TeamMemoryPurger.PurgeTeamMemoryTx(ctx, tx, id, begin)
}

// Keep the deletion open until every competing writer is waiting on its
// expected first lock, before it can take a dependent row needed by deletion.
func deleteDuringWrites(t *testing.T, admin *gorm.DB, repo *teamRepository, team uuid.UUID, lockQuery string, writes ...func(context.Context) error) []error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pause := pausedMemoryPurge{privacy.NewPrivateMemoryRepository(repo.db, repo.rls), make(chan struct{}), make(chan struct{})}
	repo.WithTeamMemoryPurger(pause)
	deleted := make(chan error, 1)
	go func() { _, err := repo.DeleteLocal(ctx, team, deletionEvent(team)); deleted <- err }()
	select {
	case <-pause.locked:
	case err := <-deleted:
		t.Fatalf("deletion did not reach inventory: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	done := make([]chan error, len(writes))
	for i, write := range writes {
		done[i] = make(chan error, 1)
		go func() { done[i] <- write(ctx) }()
	}
	require.Eventually(t, func() bool {
		var waiting int
		return admin.Raw(`SELECT count(*) FROM pg_stat_activity WHERE datname=current_database()
 AND wait_event_type='Lock' AND cardinality(pg_blocking_pids(pid))>0 AND query LIKE ?`, lockQuery).Row().Scan(&waiting) == nil && waiting == len(writes)
	}, 3*time.Second, 10*time.Millisecond)
	close(pause.release)
	require.NoError(t, <-deleted)
	results := make([]error, len(writes))
	for i := range done {
		results[i] = <-done[i]
	}
	return results
}

func checkDeletionClaimRaces(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	owner := privacy.NewPrivateMemoryRepository(app, rls)
	require.NoError(t, owner.Prepare(ctx))
	team := uuid.MustParse(createLedgerTeam(t, admin, rls, "deletion-race"))
	sibling := uuid.MustParse(createLedgerTeam(t, admin, rls, "other-claim"))
	target := func(id uuid.UUID) (uuid.UUID, uuid.UUID) {
		key := uuid.MustParse(createLedgerProfile(t, admin, rls, id.String(), uuid.NewString()))
		var space uuid.UUID
		require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
			return tx.Raw(`SELECT s.id FROM memory_spaces s JOIN team_memberships m ON m.id=s.owner_membership_id WHERE m.team_id=? AND m.actor_identity_id=?`, id, key).Row().Scan(&space)
		}))
		return key, space
	}
	request := func(id uuid.UUID) *domain.PrivateMemoryErasureOperation {
		_, space := target(id)
		op, created, err := owner.RequestControlErasure(ctx, space, privacycontract.Hash("scope", space.String()), privacycontract.Hash("request", space.String()), "race")
		require.NoError(t, err)
		require.True(t, created)
		return op
	}
	request(team)
	running, err := owner.ClaimNext(ctx, "race", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, running)
	request(team)
	expired, err := owner.ClaimNext(ctx, "last-attempt", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, expired)
	queued := request(team)
	// More than a full page of earlier requests is busy. Keep a second
	// eligible team behind the oldest available operation.
	for range 10 {
		request(team)
	}
	free := request(sibling)
	later := request(uuid.MustParse(createLedgerTeam(t, admin, rls, "later-claim")))
	key, space := target(team)
	require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
		if err := tx.Exec("UPDATE memory_spaces SET private_content_at=now()-interval '90 days' WHERE id=?", space).Error; err != nil {
			return err
		}
		return tx.Exec("UPDATE private_memory_erasure_operations SET lease_until=now()-interval '1 minute',attempt_count=? WHERE id=?", privacycontract.MaximumAttempts, expired.ID).Error
	}))
	pause := pausedMemoryPurge{owner, make(chan struct{}), make(chan struct{})}
	repo := NewTeamRepository(app, rls).WithTeamMemoryPurger(pause)
	done := make(chan error, 1)
	go func() { _, err := repo.DeleteLocal(ctx, team, deletionEvent(team)); done <- err }()
	select {
	case <-pause.locked:
	case err := <-done:
		t.Fatalf("deletion did not reach inventory: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	next, err := owner.ClaimNext(ctx, "skip-busy", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, next)
	require.Equal(t, free.ID, next.ID)
	last, err := owner.ClaimNext(ctx, "next-eligible", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, last)
	require.Equal(t, later.ID, last.ID)
	run, _, err := owner.RunRetention(ctx, privacy.PrivateMemoryRetentionRequest{ActorClass: domain.PrivateMemoryActorControl, RetentionDays: 30, IdempotencyScopeHash: strings.Repeat("a", 64), RequestHash: strings.Repeat("b", 64), Now: time.Now()})
	require.NoError(t, err)
	require.Zero(t, run.QueuedCount)
	results := make(chan error, 4)
	go func() { results <- owner.RenewClaim(ctx, running.ID, running.WorkerID, running.Fence, time.Minute) }()
	go func() {
		results <- owner.ReleaseClaim(ctx, running.ID, running.WorkerID, running.Fence, "request_cancelled")
	}()
	go func() {
		_, _, err := owner.RequestControlErasure(ctx, space, strings.Repeat("c", 64), strings.Repeat("d", 64), "race")
		results <- err
	}()
	go func() {
		_, err := privacy.NewCredentialDeletionRepository(app, rls).RetireCredential(ctx, team, key, time.Now(), nil)
		results <- err
	}()
	require.Eventually(t, func() bool {
		var waiting int
		return admin.Raw("SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'").Row().Scan(&waiting) == nil && waiting >= 4
	}, 3*time.Second, 10*time.Millisecond)
	close(pause.release)
	require.NoError(t, <-done)
	expected := []error{privacy.ErrPrivateMemoryClaimLost, privacy.ErrPrivateMemoryClaimLost, privacy.ErrPrivateMemoryNotFound, storage.ErrTeamInactive}
	for range 4 {
		err := <-results
		for i, want := range expected {
			if errors.Is(err, want) {
				expected = append(expected[:i], expected[i+1:]...)
				break
			}
		}
		require.Error(t, err)
		require.NotContains(t, err.Error(), "40P01")
	}
	require.Empty(t, expected)
	for _, op := range []*domain.PrivateMemoryErasureOperation{queued, expired, running} {
		final, err := owner.GetOperation(ctx, op.ID)
		require.NoError(t, err)
		require.Equal(t, domain.PrivateMemoryErasureCompleted, final.Status)
		require.Equal(t, op.Fence+1, final.Fence)
	}
}

// The grant observer runs after retirement commits, before Access checks
// whether the credential actor still has any active memberships.
type pausedRevocationObserver struct{ committed, resume chan struct{} }

func (p pausedRevocationObserver) ObserveOAuthGrantsRevoked(ctx context.Context, _ []domain.OAuthGrantRevocation) {
	close(p.committed)
	select {
	case <-p.resume:
	case <-ctx.Done():
	}
}

func checkRetiredActorDuringDeletion(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	team := createLedgerTeam(t, admin, rls, "retiring-actor")
	key := createLedgerProfile(t, admin, rls, team, "retiring-key")
	oauth := NewOAuthASRepository(app, rls)
	issueOAuthASTestGrant(t, ctx, oauth, createOAuthASTestClient(t, ctx, oauth), oauthASTeamKeySubject(t, ctx, admin, rls, team, key))
	pause := pausedRevocationObserver{make(chan struct{}), make(chan struct{})}
	keys := NewCredentialRepository(app, rls, privacy.NewCredentialDeletionRepository(app, rls).WithOAuthGrantRevocationObserver(pause))
	done := make(chan error, 1)
	go func() {
		rows, err := keys.DeleteForTeamWithAudit(ctx, uuid.MustParse(team), uuid.MustParse(key), CredentialDeletionAuditInput{ActorRole: "control"})
		if err == nil && rows != 1 {
			err = fmt.Errorf("retired %d credentials", rows)
		}
		done <- err
	}()
	select {
	case <-pause.committed:
	case err := <-done:
		t.Fatalf("retirement missed the grant observer: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	results := deleteDuringWrites(t, admin, NewTeamRepository(app, rls), uuid.MustParse(team), "%FROM teams%FOR SHARE%", func(context.Context) error {
		close(pause.resume)
		return <-done
	})
	require.NoError(t, results[0])
	var gone bool
	require.NoError(t, admin.Raw(`SELECT NOT EXISTS(SELECT FROM actor_identities WHERE team_id=$1)
 AND NOT EXISTS(SELECT FROM credentials WHERE team_id=$1)`, team).Row().Scan(&gone))
	require.True(t, gone)
}

func checkDelayedRecallWrites(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	team := uuid.MustParse(createLedgerTeam(t, admin, rls, "retained-feedback"))
	sibling := uuid.MustParse(createLedgerTeam(t, admin, rls, "prunable-feedback"))
	human := createLedgerSSOIdentity(t, admin, rls, team)
	var space uuid.UUID
	var generation int64
	require.NoError(t, admin.Raw(`SELECT s.id,s.generation FROM memory_spaces s JOIN team_memberships m ON m.id=s.owner_membership_id
 WHERE s.team_id=? AND m.actor_identity_id=?`, team, human).Row().Scan(&space, &generation))
	store := recall.NewFeedbackStore(app, rls)
	cutoff := time.Now().UTC()
	old := cutoff.Add(-time.Hour)
	original := domain.RecallFeedbackEvent{RecallID: uuid.NewString(), CreatedAt: old, TeamID: &team, ProfileID: &human,
		SpaceID: &space, SpaceGeneration: generation, Query: "original"}
	require.NoError(t, store.RecordSnapshot(ctx, original))
	for _, id := range []*uuid.UUID{&sibling, nil} {
		require.NoError(t, store.RecordSnapshot(ctx, domain.RecallFeedbackEvent{RecallID: uuid.NewString(), CreatedAt: old, TeamID: id}))
	}
	late := original
	late.RecallID, late.Query = uuid.NewString(), "late"
	feedback := original
	feedback.FeedbackAt, feedback.FeedbackComment = &cutoff, "late judgment"
	results := deleteDuringWrites(t, admin, NewTeamRepository(app, rls), team, "%FROM teams%FOR SHARE%",
		func(ctx context.Context) error {
			// Pruning skips the locked team and still visits other expired history.
			if err := store.PruneBefore(ctx, cutoff); err != nil {
				return err
			}
			return store.RecordSnapshot(ctx, late)
		},
		func(ctx context.Context) error { return store.RecordFeedback(ctx, feedback) })
	for _, err := range results {
		require.ErrorIs(t, err, recall.ErrRecallFeedbackEventNotFound)
	}
	var intact bool
	require.NoError(t, admin.Raw(`SELECT count(*)=1 AND bool_and(recall_id=? AND query='original' AND feedback_at IS NULL
 AND feedback_comment='' AND space_id=? AND space_generation=?) FROM recall_feedback_events`, original.RecallID, space, generation).Row().Scan(&intact))
	require.True(t, intact)
	hidden, err := store.Get(ctx, original.RecallID)
	require.NoError(t, err)
	require.Nil(t, hidden)
	require.NoError(t, store.PruneBefore(ctx, cutoff))
	var remaining int
	require.NoError(t, admin.Raw("SELECT count(*) FROM recall_feedback_events").Row().Scan(&remaining))
	require.Zero(t, remaining)
}

func checkDeletionDuringMaintenance(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	ledger := knowledgepostgres.NewStore(app, rls)
	contract := insertSearchTestContract(t, admin, rls, "retire-before-delete", 2, "exact", "")
	team := createLedgerTeam(t, admin, rls, "maintenance-deleted")
	sibling := createLedgerTeam(t, admin, rls, "maintenance-sibling")
	for _, id := range []string{team, sibling} {
		key := createLedgerProfile(t, admin, rls, id, "maintenance-key")
		const source = "doc://maintenance"
		first, err := ledger.CreateIngestForTest(ctx, CreateIngestInput{
			TeamID: id, OwnerProfileID: key, IdempotencyKey: "first", RequestHash: "first",
			Evidence: []EvidenceInput{{Content: "first version", SourceKey: source, SourceRevisionToken: "first",
				SourceRevisionContentHash: "sha256:" + privacycontract.Hash("first")}},
		})
		require.NoError(t, err)
		_, err = ledger.UpsertSearchDocument(ctx, UpsertSearchDocumentInput{TeamID: id, OwnerProfileID: key,
			SourceKind: "evidence", SourceID: first.Evidence[0].FragmentID, SourceVersion: 1,
			DocumentText: "first version", EmbeddingContractID: contract})
		require.NoError(t, err)
		_, err = ledger.AdvanceSourceRevision(ctx, knowledgecontract.AdvanceSourceRevisionInput{
			TeamID: id, OwnerProfileID: key, SourceKey: source, RevisionToken: "second",
			ExpectedPreviousRevisionToken: "first", ContentHash: "sha256:" + privacycontract.Hash("second"),
		})
		require.NoError(t, err)
		input := knowledgecontract.RememberInvocationDiagnosticInput{TeamID: id, OwnerProfileID: key,
			InvocationID: uuid.NewString(), Outcome: "failed", CreatedAt: time.Now().UTC().Add(-8 * 24 * time.Hour)}
		require.NoError(t, ledger.RecordRememberInvocationDiagnostic(ctx, input))
		input.InvocationID = uuid.NewString()
		require.NoError(t, admin.Raw("SELECT id,generation FROM memory_spaces WHERE team_id=? AND kind='team_shared'", id).
			Row().Scan(&input.SpaceID, &input.SpaceGeneration))
		require.NoError(t, ledger.RecordRememberInvocationDiagnostic(ctx, input))
	}
	selected, err := ledger.SelectSearchReconciliationDocuments(ctx, knowledgecontract.SearchReconciliationSelectionInput{
		EmbeddingContractID: contract, EmbeddingDimensions: 2, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, selected, 2)
	batch := knowledgecontract.ApplySearchReconciliationInput{EmbeddingContractID: contract, EmbeddingDimensions: 2}
	for _, d := range selected {
		require.True(t, d.Retired)
		batch.Documents = append(batch.Documents, knowledgecontract.SearchDocumentEmbedding{
			TeamID: d.TeamID, SearchDocumentID: d.SearchDocumentID, OwnerProfileID: d.OwnerProfileID,
			SourceKind: d.SourceKind, SourceID: d.SourceID, SourceVersion: d.SourceVersion,
			ProjectionFormat: d.ProjectionFormat, ProjectionGenerationID: d.ProjectionGenerationID,
			DocumentVersion: d.DocumentVersion, DocumentHash: d.DocumentHash, DocumentText: d.DocumentText,
			SpaceID: d.SpaceID, SpaceGeneration: d.SpaceGeneration, Retired: d.Retired,
		})
	}
	var applied *knowledgecontract.SearchReconciliationApplyResult
	var pruned int
	results := deleteDuringWrites(t, admin, NewTeamRepository(app, rls), uuid.MustParse(team), "%FROM teams%FOR SHARE%",
		func(ctx context.Context) error {
			var err error
			pruned, err = ledger.PurgeExpiredDiagnostics(ctx)
			if err != nil {
				return err
			}
			applied, err = ledger.CompleteSearchReconciliationDocuments(ctx, batch)
			return err
		})
	require.NoError(t, results[0])
	require.Equal(t, 2, pruned)
	require.EqualValues(t, 1, applied.SkippedCount)
	require.EqualValues(t, 1, applied.UpdatedCount)
	var clean bool
	require.NoError(t, admin.Raw(`SELECT NOT EXISTS(SELECT FROM remember_invocation_diagnostics)
 AND NOT EXISTS(SELECT FROM search_documents WHERE team_id=?)
 AND EXISTS(SELECT FROM search_documents WHERE team_id=? AND search_state='not_required')`, team, sibling).Row().Scan(&clean))
	require.True(t, clean)
}

func TestTeamHardDeleteRemovesEmptyTeamMemorySpaceCatalog(t *testing.T) {
	t.Run("claim_and_request_races", checkDeletionClaimRaces)
	t.Run("diagnostic_expiry_and_search_retirement", checkDeletionDuringMaintenance)
	t.Run("retired_actor", checkRetiredActorDuringDeletion)
	t.Run("delayed_recall_writes", checkDelayedRecallWrites)
	t.Run("logout", func(t *testing.T) {
		admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
		defer cleanup()
		ctx := t.Context()
		repo := NewSSORepository(app, rls)
		team := createLedgerTeam(t, admin, rls, "logout-race")
		subject, provider, mapping := renewalSSOFixture(t, ctx, repo, team)
		check := publishRenewalFixture(t, ctx, repo, provider, "employee", []string{mapping.GroupID})
		session := domain.SSOSession{SessionHash: uuid.NewString(), CSRFHash: uuid.NewString(), IdentityID: subject.IdentityID,
			ProviderID: provider.ID, TeamID: subject.TeamID, MembershipID: subject.MembershipID,
			OwnerID: subject.OwnerID, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)}
		require.NoError(t, repo.CreateSession(access.WithSSOEntitlementCheck(ctx, check), session))
		results := deleteDuringWrites(t, admin, NewTeamRepository(app, rls), subject.TeamID, "%FROM teams%FOR SHARE%",
			func(ctx context.Context) error { return repo.DeleteSession(ctx, session.SessionHash) })
		require.NoError(t, results[0])
		var remaining int
		require.NoError(t, admin.Raw("SELECT count(*) FROM sso_sessions WHERE session_hash=?", session.SessionHash).Row().Scan(&remaining))
		require.Zero(t, remaining)
	})
	t.Run("provider_retirement_after_logout", func(t *testing.T) {
		admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
		defer cleanup()
		ctx := t.Context()
		sso := NewSSORepository(app, rls)
		oauth := NewOAuthASRepository(app, rls)
		team := createLedgerTeam(t, admin, rls, "old-provider-team")
		subject, provider := oauthASSSOSubject(t, ctx, sso, team, "moved")
		session := domain.SSOSession{SessionHash: uuid.NewString(), CSRFHash: uuid.NewString(), IdentityID: subject.IdentityID,
			ProviderID: provider.ID, TeamID: subject.TeamID, MembershipID: subject.MembershipID,
			OwnerID: subject.OwnerID, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)}
		require.NoError(t, sso.CreateSession(ctx, session))
		client := createOAuthASTestClient(t, ctx, oauth)
		issueOAuthASTestGrant(t, ctx, oauth, client, subject)
		createOAuthASTestCode(t, ctx, oauth, client, subject, time.Now().UTC())
		mappings, err := sso.ListMappings(ctx, provider.ID)
		require.NoError(t, err)
		require.Len(t, mappings, 1)
		mappings[0].TeamID = uuid.MustParse(createLedgerTeam(t, admin, rls, "new-provider-team"))
		require.NoError(t, sso.UpdateMapping(ctx, mappings[0]))
		require.NoError(t, sso.DeleteSession(ctx, session.SessionHash))
		var outstanding bool
		require.NoError(t, admin.Raw(`SELECT NOT EXISTS(SELECT FROM sso_sessions WHERE team_id=$1)
 AND NOT EXISTS(SELECT FROM sso_group_mappings WHERE team_id=$1)
 AND EXISTS(SELECT FROM oauth_grants WHERE team_id=$1 AND revoked_at IS NULL)
 AND EXISTS(SELECT FROM oauth_authorization_codes WHERE team_id=$1)`, team).Row().Scan(&outstanding))
		require.True(t, outstanding)
		results := deleteDuringWrites(t, admin, NewTeamRepository(app, rls), subject.TeamID, "%UPDATE sso_providers%enabled = false%",
			func(ctx context.Context) error { return sso.DeleteProvider(ctx, provider.ID) })
		require.NoError(t, results[0])
		require.Zero(t, countOAuthASRows(t, ctx, admin, rls, "SELECT count(*) FROM oauth_grants WHERE team_id=$1", team))
		require.Zero(t, countOAuthASRows(t, ctx, admin, rls, "SELECT count(*) FROM oauth_authorization_codes WHERE team_id=$1", team))
	})
	t.Run("manual_mapping_and_login", func(t *testing.T) {
		admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
		defer cleanup()
		repo := NewSSORepository(app, rls)
		team := createLedgerTeam(t, admin, rls, "manual-mapping-race")
		subject, provider, mapping := renewalSSOFixture(t, t.Context(), repo, team)
		check := publishRenewalFixture(t, t.Context(), repo, provider, "employee", []string{mapping.GroupID})
		now := time.Now().UTC()
		session := domain.SSOSession{
			SessionHash: uuid.NewString(), CSRFHash: uuid.NewString(), IdentityID: subject.IdentityID,
			ProviderID: provider.ID, TeamID: subject.TeamID, MembershipID: subject.MembershipID,
			OwnerID: subject.OwnerID, CreatedAt: now, LastSeenAt: now, ExpiresAt: now.Add(time.Hour),
		}
		mappingID := mapping.ID
		results := deleteDuringWrites(t, admin, NewTeamRepository(app, rls), subject.TeamID, "%FROM sso_providers%FOR SHARE%",
			func(ctx context.Context) error {
				return repo.CreateSession(access.WithSSOEntitlementCheck(ctx, check), session)
			},
			func(ctx context.Context) error { return repo.UpdateMapping(ctx, &mapping) },
			func(ctx context.Context) error { return repo.DeleteMapping(ctx, provider.ID, mappingID) })
		for _, err := range results {
			require.ErrorIs(t, err, gorm.ErrRecordNotFound)
		}
	})
	t.Run("pending_key_activity", func(t *testing.T) {
		admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
		defer cleanup()
		team := uuid.MustParse(createLedgerTeam(t, admin, rls, "pending-activity"))
		human := createLedgerSSOIdentity(t, admin, rls, team) // keeps a deleted parent
		key := uuid.MustParse(createLedgerProfile(t, admin, rls, team.String(), "pending-key"))
		other := createLedgerTeam(t, admin, rls, "active-sibling")
		otherHuman := createLedgerSSOIdentity(t, admin, rls, uuid.MustParse(other))
		sibling := uuid.MustParse(createLedgerProfile(t, admin, rls, other, "sibling-key"))
		var mode, scope string
		require.NoError(t, app.Callback().Raw().Before("gorm:raw").Register("observe_grant_deletion", func(tx *gorm.DB) {
			if strings.HasPrefix(tx.Statement.SQL.String(), "DELETE FROM membership_grants") {
				tx.AddError(tx.Statement.ConnPool.QueryRowContext(tx.Statement.Context,
					"SELECT current_setting('app.tx_mode'),current_setting('app.current_team_id')").Scan(&mode, &scope))
			}
		}))
		at := time.Now().UTC().Truncate(time.Microsecond)
		keys := NewCredentialRepository(app, rls, nil)
		results := deleteDuringWrites(t, admin, NewTeamRepository(app, rls), team, "%FROM teams%FOR SHARE%", func(ctx context.Context) error {
			return keys.TouchLastUsedBatch(ctx, []LastUsedUpdate{
				{ID: key, At: at}, {ID: sibling, At: at}, {ID: uuid.New(), At: at},
			})
		})
		require.NoError(t, results[0])
		require.Equal(t, "team", mode)
		require.Equal(t, team.String(), scope)
		var isolated bool
		require.NoError(t, admin.Raw(`SELECT count(*) FILTER(WHERE m.actor_identity_id=? AND m.status='revoked' AND g.membership_id IS NULL)=1
 AND count(*) FILTER(WHERE m.actor_identity_id=? AND m.status='active' AND g.membership_id IS NOT NULL)=2
 FROM team_memberships m LEFT JOIN membership_grants g ON g.membership_id=m.id`, human, otherHuman).Row().Scan(&isolated))
		require.True(t, isolated)
		var valid bool
		require.NoError(t, admin.Raw(`SELECT EXISTS(SELECT FROM teams WHERE id=? AND deleted_at IS NOT NULL)
 AND NOT EXISTS(SELECT FROM credentials WHERE id=?)
 AND EXISTS(SELECT FROM credentials WHERE id=? AND last_used_at=?)`, team, key, sibling, at).Row().Scan(&valid))
		require.True(t, valid)
	})
	t.Run("overlapping_and_delayed_audit", func(t *testing.T) {
		admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
		defer cleanup()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		team := createLedgerTeam(t, admin, rls, "late-audit")
		entry := audit.Entry{ID: uuid.NewString(), ProfileID: &team, Timestamp: time.Now().UTC(), Operation: "UPDATE", EntityType: "profile", EntityID: team, ActorRole: "control", CorrelationID: uuid.NewString(), BeforePayload: []byte(`{"name":"before"}`), AfterPayload: []byte(`{"name":"after"}`), Metadata: []byte(`{"text":"private"}`)}
		deleted := make(chan error, 1)
		require.NoError(t, rls.WithSystemTx(ctx, app, func(tx *gorm.DB) error {
			if err := storage.InsertAuditEntryTx(ctx, tx, entry); err != nil {
				return err
			}
			go func() { deleted <- deleteFixtureTeam(ctx, NewTeamRepository(app, rls), uuid.MustParse(team)) }()
			require.Eventually(t, func() bool {
				var blocked bool
				return tx.Raw("SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database() AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))").Row().Scan(&blocked) == nil && blocked
			}, 3*time.Second, 10*time.Millisecond)
			return nil
		}))
		require.NoError(t, <-deleted)
		entry.ID = uuid.NewString()
		require.NoError(t, auditpg.NewStore(app, rls).Append(ctx, entry))
		require.NoError(t, rls.WithSystemTx(ctx, app, func(tx *gorm.DB) error {
			var count int
			if err := tx.Raw(`SELECT count(*) FROM audit_log WHERE team_id=? AND correlation_id=? AND before_payload IS NULL AND after_payload IS NULL AND metadata='{"private_content_erased":true}'`, team, entry.CorrelationID).Row().Scan(&count); err != nil {
				return err
			}
			require.Equal(t, 2, count)
			return nil
		}))
	})
	t.Run("delayed_logs", func(t *testing.T) {
		admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
		defer cleanup()
		ctx := t.Context()
		id := uuid.MustParse(createLedgerTeam(t, admin, rls, "log-delete"))
		sibling := uuid.MustParse(createLedgerTeam(t, admin, rls, "log-preserve"))
		logs := operationspg.NewOperationLogRepository(app, rls)
		entry := func(team uuid.UUID) domain.OperationLog {
			return domain.OperationLog{ID: uuid.New(), Timestamp: time.Now().UTC(), Severity: "warn", SeverityRank: 13, TeamID: &team, Message: "private message", Error: "private error", Attrs: map[string]any{"body": "private content"}, CorrelationID: uuid.NewString()}
		}
		old, other, late, warning := entry(id), entry(sibling), entry(id), entry(id)
		require.NoError(t, logs.AppendBatch(ctx, []domain.OperationLog{old, other}))
		require.NoError(t, deleteFixtureTeam(ctx, NewTeamRepository(app, rls), id))
		warning.Message = "team_deletion"
		warning.Error = ""
		warning.Attrs = map[string]any{"actor_role": "control", "stage": "coordination", "outcome": "committed", "reason": "cleanup_failed", "next_action": "inspect_cache", "duration_ms": 42, "extra": "private content"}
		zero, mixed, degraded := entry(id), entry(id), entry(id)
		for _, event := range []*domain.OperationLog{&zero, &mixed, &degraded} {
			event.Message = "team_deletion"
			event.Error = ""
			event.Attrs = map[string]any{"actor_role": "control", "stage": "commit", "outcome": "deleted", "reason": "local_purge_verified", "next_action": "none", "duration_ms": 12, "extra": "private content"}
		}
		mixed.Attrs["reason"] = "local_purge_with_sealed_exceptions"
		mixed.Attrs["next_action"] = "review_sealed_count"
		mixed.Attrs["retained_sealed_records"] = 2
		degraded.Attrs = map[string]any{"actor_role": "control", "stage": "coordination", "outcome": "committed", "reason": "cleanup_failed", "next_action": "inspect_cache", "duration_ms": 23, "retained_sealed_records": 2, "extra": "private content"}
		require.NoError(t, logs.AppendBatch(ctx, []domain.OperationLog{late, warning, zero, mixed, degraded}))
		require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
			for _, item := range []domain.OperationLog{old, other, late, warning, zero, mixed, degraded} {
				var msg, detail, attrs string
				require.NoError(t, tx.Raw("SELECT message,error,attrs::text FROM operation_logs WHERE id=? AND correlation_id=?", item.ID, item.CorrelationID).Row().Scan(&msg, &detail, &attrs))
				switch item.ID {
				case other.ID:
					require.Equal(t, other.Message, msg)
					require.Equal(t, other.Error, detail)
					require.Contains(t, attrs, "private content")
				case zero.ID, mixed.ID, degraded.ID:
					require.Equal(t, "team_deletion", msg)
					require.Empty(t, detail)
					delete(item.Attrs, "extra")
					item.Attrs["team_id"] = id.String()
					expected, err := json.Marshal(item.Attrs)
					require.NoError(t, err)
					require.JSONEq(t, string(expected), attrs)
				case warning.ID:
					require.Equal(t, "team_deletion", msg)
					require.Contains(t, attrs, "cleanup_failed")
					require.Contains(t, attrs, "inspect_cache")
					require.NotContains(t, attrs, "private content")
				default:
					require.Equal(t, "deleted_team_event", msg)
					require.Empty(t, detail)
					require.JSONEq(t, `{"team_content_erased":true}`, attrs)
				}
			}
			return nil
		}))
	})
	t.Run("rollback_and_stale_claim", func(t *testing.T) {
		admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
		defer cleanup()
		ctx := t.Context()
		id := uuid.MustParse(createLedgerTeam(t, admin, rls, "delete-lock"))
		key := createLedgerProfile(t, admin, rls, id.String(), "delete-claim")
		var space uuid.UUID
		require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
			return tx.Raw(`SELECT s.id FROM memory_spaces s JOIN team_memberships m ON s.owner_membership_id=m.id
 JOIN credentials c ON c.actor_identity_id=m.actor_identity_id AND c.team_id=m.team_id WHERE c.id=?`, key).Row().Scan(&space)
		}))
		owner := privacy.NewPrivateMemoryRepository(app, rls)
		require.NoError(t, owner.Prepare(ctx))
		op, created, err := owner.RequestControlErasure(ctx, space, strings.Repeat("1", 64), strings.Repeat("2", 64), "stale_worker")
		require.NoError(t, err)
		require.True(t, created)
		// A claim must skip the team before touching the operation. The
		// deletion transaction takes the same lock as the transfer trigger.
		require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
			if err := lockDeletionTx(tx, id); err != nil {
				return err
			}
			bounded, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			skipped, err := owner.ClaimNext(bounded, "blocked", time.Minute)
			require.NoError(t, err)
			require.Nil(t, skipped)
			return nil
		}))
		claim, err := owner.ClaimNext(ctx, "pre_delete", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, claim)
		require.Equal(t, op.ID, claim.ID)
		repo := NewTeamRepository(app, rls)
		require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
			var locked uuid.UUID
			require.NoError(t, tx.Raw("SELECT id FROM memory_spaces WHERE id=? FOR UPDATE", space).Row().Scan(&locked))
			started := time.Now()
			err := deleteFixtureTeam(ctx, repo, id)
			require.ErrorContains(t, err, "55P03")
			require.Less(t, time.Since(started), 15*time.Second)
			var intact bool
			require.NoError(t, tx.Raw(`SELECT EXISTS(SELECT FROM teams WHERE id=$1 AND deleted_at IS NULL)
 AND NOT EXISTS(SELECT FROM team_deletions WHERE team_id=$1)
 AND NOT EXISTS(SELECT FROM audit_log WHERE team_id=$1 AND entity_type='team' AND operation='DELETE')
 AND EXISTS(SELECT FROM private_memory_erasure_operations WHERE team_id=$1 AND status='processing')`, id).Row().Scan(&intact))
			require.True(t, intact)
			return nil
		}))
		require.NoError(t, deleteFixtureTeam(ctx, repo, id))
		require.ErrorIs(t, owner.RenewClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, time.Minute), privacy.ErrPrivateMemoryClaimLost)
		require.ErrorIs(t, owner.ReleaseClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, "request_cancelled"), privacy.ErrPrivateMemoryClaimLost)
		_, err = owner.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, nil)
		require.ErrorIs(t, err, privacy.ErrPrivateMemoryClaimLost)
	})

	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "team-hard-delete-empty"))
	ownerID := createLedgerProfile(t, adminDB, rls, teamID.String(), "team-hard-delete-diagnostic")
	var spaceID uuid.UUID
	var spaceGeneration int64
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`
			SELECT id, generation
			FROM memory_spaces
			WHERE team_id = ? AND kind = 'team_shared'
		`, teamID).Row().Scan(&spaceID, &spaceGeneration)
	}))
	invocationID := uuid.New()
	require.NoError(t, knowledgepostgres.NewStore(appDB, rls).RecordRememberInvocationDiagnostic(ctx, knowledgecontract.RememberInvocationDiagnosticInput{
		TeamID: teamID.String(), OwnerProfileID: ownerID, InvocationID: invocationID.String(),
		SpaceID: spaceID.String(), SpaceGeneration: spaceGeneration,
		Classification: "execution", Outcome: "failed", RequestBody: []byte(`{"secret":"team-delete"}`), RequestCaptureState: "captured",
	}))

	require.NoError(t, deleteFixtureTeam(ctx, NewTeamRepository(appDB, rls), teamID))
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		var teamCount, spaceCount, invocationCount int64
		if err := tx.Raw(`SELECT COUNT(*) FROM teams WHERE id = ?`, teamID).Scan(&teamCount).Error; err != nil {
			return err
		}
		if err := tx.Raw(`SELECT COUNT(*) FROM memory_spaces WHERE team_id = ?`, teamID).Scan(&spaceCount).Error; err != nil {
			return err
		}
		if err := tx.Raw(`SELECT COUNT(*) FROM remember_invocation_diagnostics WHERE team_id = ?`, teamID).Scan(&invocationCount).Error; err != nil {
			return err
		}
		require.Zero(t, teamCount)
		require.Zero(t, spaceCount)
		require.Zero(t, invocationCount)
		return nil
	}))
}

// Historical hold selector now verifies rollback on audit failure after erasure.
func TestTeamDeletionStillBlockedByPrivateHold(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "team-hard-delete-private-hold"))
	ownerID := createLedgerProfile(t, adminDB, rls, teamID.String(), "team-hard-delete-held-owner")
	var spaceID uuid.UUID
	var spaceGeneration int64
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`
			SELECT space.id, space.generation
			FROM credentials AS credential
			JOIN team_memberships AS membership
			  ON membership.team_id = credential.team_id AND membership.actor_identity_id = credential.actor_identity_id
			JOIN memory_spaces AS space ON space.owner_membership_id = membership.id
			WHERE credential.id = ? AND space.kind = 'private'
		`, ownerID).Row().Scan(&spaceID, &spaceGeneration)
	}))
	invocationID := uuid.New()
	require.NoError(t, knowledgepostgres.NewStore(appDB, rls).RecordRememberInvocationDiagnostic(ctx, knowledgecontract.RememberInvocationDiagnosticInput{
		TeamID: teamID.String(), OwnerProfileID: ownerID, InvocationID: invocationID.String(),
		SpaceID: spaceID.String(), SpaceGeneration: spaceGeneration,
		Classification: "execution", Outcome: "failed", RequestBody: []byte(`{"held":"private"}`), RequestCaptureState: "captured",
	}))
	counts := func() (teams, invocations int64) {
		require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
			if err := tx.Raw(`SELECT COUNT(*) FROM teams WHERE id = ?`, teamID).Scan(&teams).Error; err != nil {
				return err
			}
			return tx.Raw(`SELECT COUNT(*) FROM remember_invocation_diagnostics WHERE invocation_id = ?`, invocationID).Scan(&invocations).Error
		}))
		return teams, invocations
	}

	r := NewTeamRepository(appDB, rls).WithTeamMemoryPurger(privacy.NewPrivateMemoryRepository(appDB, rls))
	event := deletionEvent(teamID)
	event.Metadata = []byte("{")
	_, auditErr := r.DeleteLocal(ctx, teamID, event)
	require.ErrorContains(t, auditErr, "audit team deletion")
	teams, invocations := counts()
	require.EqualValues(t, 1, teams)
	require.EqualValues(t, 1, invocations)
	require.NoError(t, deleteFixtureTeam(ctx, r, teamID))
	teams, invocations = counts()
	require.Zero(t, teams)
	require.Zero(t, invocations)
}

func TestTeamHardDeletePreservesAuditRowWhenMemorySpaceIsRemoved(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "team-hard-delete-audit-space"))
	spaceID := uuid.New()
	auditID := uuid.New()
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		if err := tx.Raw(`SELECT id FROM memory_spaces WHERE team_id = ?::uuid AND kind = 'team_shared'`, teamID).Row().Scan(&spaceID); err != nil {
			return err
		}
		return tx.Exec(`
			INSERT INTO audit_log (
				id, team_id, operation, entity_type, entity_id, before_payload, metadata, memory_space_id
			) VALUES (?, ?, 'DELETE', 'memory', 'hard-delete-audit', '{"before":"retained"}'::jsonb, '{"source":"test"}'::jsonb, ?)
		`, auditID, teamID, spaceID).Error
	}))

	require.NoError(t, deleteFixtureTeam(ctx, NewTeamRepository(appDB, rls), teamID))

	var retainedTeamID string
	var retainedSpaceID *string
	var beforePayload, metadata []byte
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`
			SELECT team_id::text, memory_space_id::text, before_payload, metadata
			FROM audit_log
			WHERE id = ?
		`, auditID).Row().Scan(&retainedTeamID, &retainedSpaceID, &beforePayload, &metadata)
	}))
	assert.Equal(t, teamID.String(), retainedTeamID)
	assert.Nil(t, retainedSpaceID)
	assert.Empty(t, beforePayload)
	assert.JSONEq(t, `{"private_content_erased":true}`, string(metadata))
}

func TestTeamHardDeleteSerializesInvocationDiagnosticInsert(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "team-hard-delete-diagnostic-race"))
	ownerID := createLedgerProfile(t, adminDB, rls, teamID.String(), "team-hard-delete-diagnostic-race-owner")
	var spaceID uuid.UUID
	var spaceGeneration int64
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`
			SELECT id, generation
			FROM memory_spaces
			WHERE team_id = ? AND kind = 'team_shared'
		`, teamID).Row().Scan(&spaceID, &spaceGeneration)
	}))

	invocationID := uuid.New()
	insertReady := make(chan struct{})
	releaseInsert := make(chan struct{})
	insertErr := make(chan error, 1)
	go func() {
		insertErr <- rls.WithTeamProfileTx(ctx, appDB, teamID.String(), ownerID, func(tx *gorm.DB) error {
			var locked bool
			if err := tx.Raw(`SELECT dense_mem_lock_memory_space(?::uuid, ?::uuid)`, teamID, spaceID).Row().Scan(&locked); err != nil {
				return err
			}
			if !locked {
				return fmt.Errorf("team hard-delete race could not lock shared space")
			}
			if err := tx.Exec(`
				INSERT INTO remember_invocation_diagnostics (
					team_id, invocation_id, owner_profile_id, space_id, space_generation,
					classification, outcome, request_bytes, request_capture_state,
					created_at, completed_at, expires_at
				) VALUES (?, ?, ?, ?, ?, 'execution', 'failed', ?, 'captured', now(), now(), now() + interval '1 day')
			`, teamID, invocationID, ownerID, spaceID, spaceGeneration, []byte(`{"race":"in-flight"}`)).Error; err != nil {
				return err
			}
			close(insertReady)
			<-releaseInsert
			return nil
		})
	}()
	select {
	case <-insertReady:
	case err := <-insertErr:
		require.NoError(t, err)
		return
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-flight diagnostic insert")
	}

	hardDeleteErr := make(chan error, 1)
	go func() {
		hardDeleteErr <- deleteFixtureTeam(ctx, NewTeamRepository(appDB, rls), teamID)
	}()
	select {
	case err := <-hardDeleteErr:
		close(releaseInsert)
		require.NoError(t, <-insertErr)
		t.Fatalf("hard delete completed while diagnostic insert held its space lock: %v", err)
	case <-time.After(500 * time.Millisecond):
	}

	close(releaseInsert)
	require.NoError(t, <-insertErr)
	require.NoError(t, <-hardDeleteErr)
	var remaining int64
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT COUNT(*) FROM remember_invocation_diagnostics WHERE invocation_id = ?`, invocationID).Scan(&remaining).Error
	}))
	require.Zero(t, remaining)
}

func TestTeamHardDeleteSerializesGlobalInvocationDiagnosticInsert(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "team-hard-delete-global-diagnostic-race"))
	ownerID := createLedgerProfile(t, adminDB, rls, teamID.String(), "team-hard-delete-global-diagnostic-owner")
	invocationID := uuid.New()
	insertReady := make(chan struct{})
	releaseInsert := make(chan struct{})
	insertErr := make(chan error, 1)
	go func() {
		insertErr <- rls.WithTeamProfileTx(ctx, appDB, teamID.String(), ownerID, func(tx *gorm.DB) error {
			if err := ensureActiveTeamForMutation(ctx, tx, teamID.String()); err != nil {
				return err
			}
			if err := tx.Exec(`
				INSERT INTO remember_invocation_diagnostics (
					team_id, invocation_id, owner_profile_id,
					classification, outcome, request_bytes, request_capture_state,
					created_at, completed_at, expires_at
				) VALUES (?, ?, ?, 'execution', 'failed', ?, 'captured', now(), now(), now() + interval '1 day')
			`, teamID, invocationID, ownerID, []byte(`{"race":"global-in-flight"}`)).Error; err != nil {
				return err
			}
			close(insertReady)
			<-releaseInsert
			return nil
		})
	}()
	select {
	case <-insertReady:
	case err := <-insertErr:
		require.NoError(t, err)
		return
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-flight global diagnostic insert")
	}

	hardDeleteErr := make(chan error, 1)
	go func() {
		hardDeleteErr <- deleteFixtureTeam(ctx, NewTeamRepository(appDB, rls), teamID)
	}()
	select {
	case err := <-hardDeleteErr:
		close(releaseInsert)
		require.NoError(t, <-insertErr)
		t.Fatalf("hard delete completed while global diagnostic insert held the team lock: %v", err)
	case <-time.After(500 * time.Millisecond):
	}

	close(releaseInsert)
	require.NoError(t, <-insertErr)
	require.NoError(t, <-hardDeleteErr)
	var remaining int64
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT COUNT(*) FROM remember_invocation_diagnostics WHERE invocation_id = ?`, invocationID).Scan(&remaining).Error
	}))
	require.Zero(t, remaining)
}

func TestSSORuntimeEntitlementsExcludeArchivedTeams(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	activeTeamID := createLedgerTeam(t, adminDB, rls, "sso-active-team")
	archivedTeamID := createLedgerTeam(t, adminDB, rls, "sso-archived-team")
	repo := NewSSORepository(appDB, rls)
	provider := &domain.SSOProvider{
		Name:         "sso-active-team-filter",
		Kind:         domain.SSOProviderKindGenericOIDC,
		IssuerURL:    "https://idp.example.test",
		ClientID:     "client",
		Enabled:      true,
		Scopes:       []string{"openid"},
		GroupClaims:  []string{"groups"},
		GroupsScopes: []string{},
	}
	require.NoError(t, repo.CreateProvider(ctx, provider))

	activeMapping := domain.SSOGroupMapping{
		ID:         uuid.New(),
		ProviderID: provider.ID,
		TeamID:     uuid.MustParse(activeTeamID),
		GroupID:    "shared-group",
		GroupName:  "Active team",
		Scopes:     []string{"read"},
		Role:       "member",
		Enabled:    true,
	}
	archivedMapping := activeMapping
	archivedMapping.ID = uuid.New()
	archivedMapping.TeamID = uuid.MustParse(archivedTeamID)
	archivedMapping.GroupName = "Archived team"
	require.NoError(t, repo.CreateMapping(ctx, &activeMapping))
	require.NoError(t, repo.CreateMapping(ctx, &archivedMapping))
	activeMapping.GroupName = "Active team updated"
	require.NoError(t, repo.UpdateMapping(ctx, &activeMapping))

	identity := domain.SSOIdentity{
		ProviderID:  provider.ID,
		Subject:     "subject-active-team-filter",
		Email:       "sso@example.test",
		DisplayName: "SSO User",
	}
	require.NoError(t, repo.UpsertIdentity(ctx, &identity))
	activeProfile, err := repo.UpsertTeamMembershipForMapping(ctx, identity, activeMapping, "active-profile")
	require.NoError(t, err)
	archivedProfile, err := repo.UpsertTeamMembershipForMapping(ctx, identity, archivedMapping, "archived-profile")
	require.NoError(t, err)
	duplicateAliasID := uuid.New()
	validSession := domain.SSOSession{
		SessionHash:  "sso-session-alias-filter-" + uuid.NewString(),
		IdentityID:   identity.ID,
		ProviderID:   provider.ID,
		MembershipID: activeProfile.ID,
		OwnerID:      activeProfile.OwnerID,
		TeamID:       activeMapping.TeamID,
		CSRFHash:     "sso-session-alias-filter-csrf",
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
		CreatedAt:    time.Now().UTC(),
	}
	require.NoError(t, repo.CreateSession(ctx, validSession))
	credentialAliasPrefix := strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO credentials (
				id, actor_identity_id, team_id, kind, key_hash, key_prefix, key_suffix, name, scopes
			) VALUES (?, ?, ?, 'api_key', 'sso-alias-filter-hash', ?, 'suffix', 'sso-alias-filter', ARRAY['read']::text[])
		`, duplicateAliasID, identity.ID, activeMapping.TeamID, credentialAliasPrefix).Error; err != nil {
			return err
		}
		// Keep this credential alias newest so a latest-alias lookup would fail the membership-only assertion below.
		return tx.Exec(`
			INSERT INTO ownership_aliases (
				team_id, legacy_owner_id, canonical_identity_id, credential_id, reason, created_at
			) VALUES (?, ?, ?, ?, 'credential', now() + interval '1 second')
		`, activeMapping.TeamID, duplicateAliasID, identity.ID, duplicateAliasID).Error
	}))
	err = repo.CreateSession(ctx, domain.SSOSession{
		SessionHash: "sso-session-credential-alias-" + uuid.NewString(),
		IdentityID:  identity.ID,
		ProviderID:  provider.ID,
		OwnerID:     duplicateAliasID,
		TeamID:      activeMapping.TeamID,
		CSRFHash:    "sso-session-credential-alias-csrf",
		ExpiresAt:   time.Now().UTC().Add(time.Hour),
		CreatedAt:   time.Now().UTC(),
	})
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	require.NoError(t, repo.UpdateSessionTeam(ctx, validSession.SessionHash, activeMapping.TeamID))
	t.Run("logout_follows_session_move", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		moving := validSession
		moving.SessionHash = uuid.NewString()
		require.NoError(t, repo.CreateSession(ctx, moving))
		done := make(chan error, 1)
		require.NoError(t, rls.WithTeamTx(ctx, appDB, activeTeamID, func(tx *gorm.DB) error {
			var blocker int64
			if err := tx.Raw("SELECT pg_backend_pid() FROM teams WHERE id=? FOR UPDATE", activeTeamID).Row().Scan(&blocker); err != nil {
				return err
			}
			go func() { done <- repo.DeleteSession(ctx, moving.SessionHash) }()
			waitForOAuthASBlockedBackend(t, ctx, adminDB, blocker, done, "logout")
			// Logout saw the original team. Switching to the second active
			// membership must not leave the session valid after logout.
			return repo.UpdateSessionTeam(ctx, moving.SessionHash, archivedMapping.TeamID)
		}))
		require.NoError(t, <-done)
		var remaining int
		require.NoError(t, adminDB.Raw("SELECT count(*) FROM sso_sessions WHERE session_hash=?", moving.SessionHash).Row().Scan(&remaining))
		require.Zero(t, remaining)
	})
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Exec(`
			UPDATE teams
			SET status = 'archived',
			    updated_at = now()
			WHERE id = ?::uuid
		`, archivedTeamID).Error
	}))

	_, err = repo.UpsertTeamMembershipForMapping(ctx, identity, archivedMapping, "archived-profile")
	require.ErrorIs(t, err, ErrTeamInactive)

	mappings, err := repo.ListMappingsForGroups(ctx, provider.ID, []string{"shared-group"})
	require.NoError(t, err)
	require.Len(t, mappings, 1)
	assert.Equal(t, activeMapping.TeamID, mappings[0].TeamID)
	assert.Equal(t, activeMapping.GroupName, mappings[0].GroupName)

	teams, err := repo.ListTeamMembershipsForIdentity(ctx, identity.ID)
	require.NoError(t, err)
	require.Len(t, teams, 1)
	require.Equal(t, activeProfile.ID, teams[0].Membership.ID)
	assert.Equal(t, activeMapping.TeamID, teams[0].Team.ID)
	assert.Equal(t, "active-profile", teams[0].Membership.Name)

	loadedActive, err := repo.GetTeamMembershipByOwnerID(ctx, activeProfile.OwnerID)
	require.NoError(t, err)
	require.NotNil(t, loadedActive)
	assert.Equal(t, "active-profile", loadedActive.Membership.Name)
	loadedArchived, err := repo.GetTeamMembershipByOwnerID(ctx, archivedProfile.OwnerID)
	require.NoError(t, err)
	assert.Nil(t, loadedArchived)
}

func TestActiveTeamMutationGuardSerializesWithTeamDelete(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "team-delete-lock-guard")
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() {
		releaseOnce.Do(func() {
			close(release)
		})
	}
	t.Cleanup(closeRelease)
	locked := make(chan error, 1)
	done := make(chan error, 1)

	go func() {
		done <- rls.WithTeamTx(ctx, appDB, teamID, func(tx *gorm.DB) error {
			err := ensureActiveTeamForMutation(ctx, tx, teamID)
			locked <- err
			if err != nil {
				return err
			}
			<-release
			return nil
		})
	}()

	require.NoError(t, <-locked)

	err := rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		if err := tx.Exec(`SET LOCAL lock_timeout = '100ms'`).Error; err != nil {
			return err
		}
		return tx.Exec(`
			UPDATE teams
			SET status = 'deleted',
			    deleted_at = now(),
			    updated_at = now()
			WHERE id = ?::uuid
		`, teamID).Error
	})
	require.Error(t, err)
	require.ErrorContains(t, err, "lock timeout")
	closeRelease()
	require.NoError(t, <-done)
}

func TestActiveTeamMutationGuardsAllowConcurrentTransactions(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "team-concurrent-mutation-guards")
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() {
		releaseOnce.Do(func() {
			close(release)
		})
	}
	t.Cleanup(closeRelease)
	locked := make(chan error, 1)
	done := make(chan error, 1)

	go func() {
		done <- rls.WithTeamTx(ctx, appDB, teamID, func(tx *gorm.DB) error {
			err := ensureActiveTeamForMutation(ctx, tx, teamID)
			locked <- err
			if err != nil {
				return err
			}
			<-release
			return nil
		})
	}()
	require.NoError(t, <-locked)

	err := rls.WithTeamTx(ctx, appDB, teamID, func(tx *gorm.DB) error {
		if err := tx.Exec(`SET LOCAL lock_timeout = '100ms'`).Error; err != nil {
			return err
		}
		if err := ensureActiveTeamForMutation(ctx, tx, teamID); err != nil {
			return err
		}
		return nil
	})
	require.NoError(t, err)
	closeRelease()
	require.NoError(t, <-done)
}
