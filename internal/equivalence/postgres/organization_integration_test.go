//go:build integration

package postgres

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	organization "github.com/markhuangai/dense-mem/internal/equivalence"
	"github.com/markhuangai/dense-mem/internal/equivalence/assessment"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestEquivalenceAtomicReplayAndIsolation(t *testing.T) {
	f := newOrganizationFixture(t)
	a := f.organizationEvidence(t, 0, "Atlas stores data in PostgreSQL.", nil)
	b := f.organizationEvidence(t, 1, "PostgreSQL is Atlas's data store.", nil)
	before := f.canonicalSnapshot(t)
	service, calls := organizationFixtureService(t, f, func(assessment.Item, assessment.Item) bool { return true }, nil)
	input := contract.OrganizationInput{OperationKey: "equivalence:organize", Sources: []contract.SourceHandle{b, a}}
	result, err := service.Organize(context.Background(), f.team, input)
	require.NoError(t, err)
	require.Equal(t, int32(1), calls.Load())
	require.NotNil(t, result.Publication)
	require.True(t, result.Current)
	groups, err := f.store.ListRecords(context.Background(), f.team, contract.EvidenceGroup, "", 20)
	require.NoError(t, err)
	require.Len(t, groups.Records, 1)
	require.True(t, groups.Records[0].Current)
	require.Len(t, groups.Records[0].Group.Members, 2)
	require.Equal(t, result.AssessmentID, groups.Records[0].Group.AssessmentID)
	replay, err := service.Organize(context.Background(), f.team, input)
	require.NoError(t, err)
	require.True(t, replay.Existing)
	require.Equal(t, result.AssessmentID, replay.AssessmentID)
	require.Equal(t, int32(1), calls.Load())
	input.OperationKey = "equivalence:another-key"
	input.Sources = []contract.SourceHandle{a, b}
	replay, err = service.Organize(context.Background(), f.team, input)
	require.NoError(t, err)
	require.True(t, replay.Existing)
	require.Equal(t, result.AssessmentID, replay.AssessmentID)
	require.Equal(t, int32(1), calls.Load())
	require.Equal(t, 2, receiptCount(t, f))

	// Both receipts must point at the same publication, including on a versioned read.
	group := groups.Records[0]
	history, err := f.store.History(t.Context(), f.team, 0, 10)
	require.NoError(t, err)
	require.Len(t, history, 1)
	require.Equal(t, result.Publication.ID, history[0].ID)
	require.Equal(t, []contract.RevisionRef{{ID: group.ID, Version: group.Version}}, history[0].Records)
	for _, version := range []int64{0, group.Version} {
		view, err := f.store.GetRecord(t.Context(), f.team, group.ID, version)
		require.NoError(t, err)
		require.Equal(t, group, view)
	}
	_, err = f.store.GetRecord(t.Context(), f.team, group.ID, group.Version+1)
	require.ErrorIs(t, err, contract.ErrNotFound)
	later, err := f.store.History(t.Context(), f.team, history[0].Revision, 10)
	require.NoError(t, err)
	require.Empty(t, later)

	input.Sources = input.Sources[:1]
	_, err = service.Organize(context.Background(), f.team, input)
	require.ErrorIs(t, err, contract.ErrConflict)
	_, err = service.Organize(f.actor(1, "member"), f.team, contract.OrganizationInput{OperationKey: "equivalence:request-mode", Sources: []contract.SourceHandle{a}})
	require.ErrorIs(t, err, contract.ErrUnauthorized)
	other := &domain.Team{Name: "organization-c-" + uuid.NewString()}
	require.NoError(t, access.NewTeamRepository(f.admin, f.rls).Create(context.Background(), other))
	_, err = f.store.GetRecord(t.Context(), other.ID.String(), group.ID, 0)
	require.ErrorIs(t, err, contract.ErrNotFound)
	_, err = f.store.History(f.actor(1, "member"), other.ID.String(), 0, 10)
	require.ErrorIs(t, err, contract.ErrUnauthorized)
	var count int
	require.NoError(t, f.rls.WithTeamTx(context.Background(), f.app, other.ID.String(), func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM evidence_equivalence_outcomes WHERE team_id=?::uuid`, f.team).Row().Scan(&count)
	}))
	require.Zero(t, count)
	_, err = service.Organize(context.Background(), other.ID.String(), contract.OrganizationInput{OperationKey: "equivalence:foreign-source", Sources: []contract.SourceHandle{a}})
	require.NoError(t, err)
	require.Equal(t, int32(1), calls.Load())

	// Retiring the group requires a current catalog revision and preserves the original read.
	retired := group.Record
	retired.Retired = true
	change := contract.Publication{OperationKey: "retire", Reason: "withdraw comparison", ExpectedRevision: groups.Revision,
		Changes: []contract.Change{{ExpectedVersion: group.Version, Record: retired}}}
	_, err = f.store.PublishAutomatic(f.actor(1, "member"), f.team, change)
	require.ErrorIs(t, err, contract.ErrUnauthorized)
	published, err := f.store.PublishAutomatic(t.Context(), f.team, change)
	require.NoError(t, err)
	require.Equal(t, groups.Revision+1, published.Revision)
	repeated, err := f.store.PublishAutomatic(t.Context(), f.team, change)
	require.NoError(t, err)
	require.True(t, repeated.Existing)
	require.Equal(t, published.ID, repeated.ID)
	change.Reason = "different request"
	_, err = f.store.PublishAutomatic(t.Context(), f.team, change)
	require.ErrorIs(t, err, contract.ErrConflict)
	change.OperationKey = "stale"
	_, err = f.store.PublishAutomatic(t.Context(), f.team, change)
	require.ErrorIs(t, err, contract.ErrConflict)
	var rejection *contract.PublicationRejection
	require.ErrorAs(t, err, &rejection)
	require.Equal(t, "catalog_revision", rejection.Reason)
	current, err := f.store.GetRecord(t.Context(), f.team, group.ID, 0)
	require.NoError(t, err)
	require.Equal(t, "retired", current.StaleReason)
	previous, err := f.store.GetRecord(t.Context(), f.team, group.ID, group.Version)
	require.NoError(t, err)
	require.Equal(t, group.Record, previous.Record)
	require.Equal(t, "historical_revision", previous.StaleReason)
	require.Equal(t, before, f.canonicalSnapshot(t))
	require.Error(t, f.admin.Exec(`UPDATE evidence_equivalence_outcomes SET body='{}'::jsonb WHERE team_id=?::uuid`, f.team).Error)
	require.Error(t, f.admin.Exec(`DELETE FROM evidence_equivalence_outcomes WHERE team_id=?::uuid`, f.team).Error)
}

func TestIncrementalEquivalence(t *testing.T) {
	f := newOrganizationFixture(t)
	const original = "Atlas stores PostgreSQL data."
	const paraphrase = "Atlas uses PostgreSQL for data storage."
	const extra = "Atlas stores PostgreSQL data and encrypts backups."
	a := f.organizationEvidence(t, 0, original, nil)
	b := f.organizationEvidence(t, 1, paraphrase, nil)
	c := f.organizationEvidence(t, 0, extra, nil)
	seedOrganizationVectors(t, f, []contract.SourceHandle{a, b, c})
	before := f.canonicalSnapshot(t)
	settings := maintenanceSettings(t, f)
	window := maintenanceWindow(t, f, settings)
	turn, claim := maintenanceClaim(t, f, window)
	ctx := t.Context()
	neighborhoods, err := f.store.ReadEquivalenceNeighborhoods(ctx, *claim)
	require.NoError(t, err)
	require.NotEmpty(t, neighborhoods)
	neighborhood := neighborhoods[0]
	require.NoError(t, neighborhood.Failure)
	require.ElementsMatch(t, []contract.SourceHandle{a, b, c}, neighborhood.Sources)
	input := contract.OrganizationInput{OperationKey: "equivalence:" + claim.ID + ":" + neighborhood.Seed.ID, Sources: neighborhood.Sources, EquivalenceOnly: true}
	claimCtx := contract.WithMaintenanceClaim(ctx, *claim)
	counter := &organizationReadCounter{Interface: f.app.Logger}
	f.store = NewStore(f.app.Session(&gorm.Session{Logger: counter}), f.rls)
	transport, calls := organizationFixtureTransport(t, func(a, b assessment.Item) bool {
		return a.Text == original && b.Text == paraphrase || a.Text == paraphrase && b.Text == original
	}, func(request assessment.Request, response *assessment.Response) {
		require.True(t, request.EquivalenceOnly)
		require.Empty(t, response.Items)
	}, "fixture-model")
	limits := maintenanceFixtureLimits()
	service := organization.NewService(f.store, assessment.NewProvider(transport, "fixture-model", limits, int(window.Policy.ContextWindowTokens)))
	result, err := service.Organize(claimCtx, f.team, input)
	require.NoError(t, err)
	require.True(t, result.Current)
	require.EqualValues(t, 1, calls.Load())
	groups, err := f.store.ListRecords(ctx, f.team, contract.EvidenceGroup, "", 20)
	require.NoError(t, err)
	require.Len(t, groups.Records, 1)
	require.True(t, groups.Records[0].Current)
	require.ElementsMatch(t, []contract.SourceHandle{a, b}, groups.Records[0].Group.Members)
	require.Equal(t, 1, receiptCount(t, f))
	var quietReads int64
	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
		protectionRoot := slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: level}))
		service.WithDiagnostics(func(_ context.Context, diagnostic assessment.Diagnostic) {
			if diagnostic.Stage == "completed" {
				require.Equal(t, level <= slog.LevelDebug, diagnostic.SourceContext != nil)
			}
		}, func(ctx context.Context) bool { return protectionRoot.Enabled(ctx, slog.LevelDebug) })
		counter.queries.Store(0)
		replayed, err := service.Organize(claimCtx, f.team, input)
		require.NoError(t, err)
		require.True(t, replayed.Existing)
		require.Equal(t, result.AssessmentID, replayed.AssessmentID)
		require.EqualValues(t, 1, calls.Load(), "a replay cannot call the provider")
		if level == slog.LevelInfo {
			quietReads = counter.queries.Load()
			require.Positive(t, quietReads)
		} else {
			require.Greater(t, counter.queries.Load(), quietReads, "only DEBUG rehydrates the cached diagnostic context")
		}
	}
	service.WithDiagnostics(nil, nil)
	require.Equal(t, before, f.canonicalSnapshot(t))
	badLease := *claim
	badLease.LeaseToken = uuid.NewString()
	_, err = service.Organize(contract.WithMaintenanceClaim(ctx, badLease), f.team, input)
	require.ErrorIs(t, err, contract.ErrLeaseLost)
	_, err = service.Organize(contract.WithMaintenanceClaim(f.actor(0, "member"), *claim), f.team, input)
	require.ErrorIs(t, err, contract.ErrUnauthorized)
	completion := contract.OrganizationResult{Current: true}
	for _, source := range claim.Sources {
		status := "pending"
		if source == neighborhood.Seed {
			status = "completed"
		}
		completion.Outcomes = append(completion.Outcomes, contract.OrganizationOutcome{Source: source, Status: status})
	}
	require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, completion, "", time.Now()))
	require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn))
	worker := organization.NewMaintenanceService(organization.MaintenanceDependencies{
		Repository: f.store, Equivalence: f.store, Config: settings, DefaultModel: "fixture-model", ProviderTimeout: time.Minute,
		Organizer: func(model string, capacity int64, accounting assessment.AttemptAccounting) *organization.Service {
			return organization.NewService(f.store, assessment.NewProviderWithAccounting(transport, model, limits, accounting, int(capacity)))
		},
	})
	drainMaintenance(t, worker)
	status, err := worker.Status(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 3, status.Equivalence.Completed)
	require.True(t, status.CoverageComplete)
	require.Equal(t, before, f.canonicalSnapshot(t))
}

func TestEquivalenceRecallRetainsAuthorBoundaries(t *testing.T) {
	f := newOrganizationFixture(t)
	other := maintenanceOtherTeam(t, f)
	a := f.organizationEvidence(t, 0, "The evacuation drill is on Friday.", nil)
	b := f.organizationEvidence(t, 1, "Friday is the day of the evacuation drill.", nil)
	service, _ := organizationFixtureService(t, f, func(assessment.Item, assessment.Item) bool { return true }, nil)
	outcome, err := service.Organize(t.Context(), f.team, contract.OrganizationInput{OperationKey: "equivalence:authors", Sources: []contract.SourceHandle{a, b}})
	require.NoError(t, err)
	require.NotNil(t, outcome.Publication)
	reader := f.store.NewRecallReader()
	read := func(who *equivalenceFixture, member int, id string) contract.RecallOrganization {
		ctx := who.actor(member, "member")
		var result contract.RecallOrganization
		require.NoError(t, who.rls.WithTeamReadOnlyRepeatableTx(ctx, who.app, who.team, func(tx *gorm.DB) error {
			var err error
			result, err = reader(ctx, tx, who.team, contract.RecallReadInput{SpaceID: who.space, EvidenceIDs: []string{id}})
			return err
		}))
		return result
	}
	for _, owner := range []int{0, 1} {
		result := read(f, owner, a.ID)
		require.Len(t, result.Groups, 1)
		require.ElementsMatch(t, []string{a.ID, b.ID}, result.Groups[0].Members)
	}
	require.Empty(t, read(other, 0, b.ID).Groups)
	_, err = f.knowledge.RetractEvidence(f.actor(0, "member"), knowledge.RetractEvidenceInput{TeamID: f.team, OwnerProfileID: f.owners[0], EvidenceIDs: []string{a.ID}, Reason: "withdraw own contribution", IdempotencyKey: uuid.NewString(), RequestHash: testHash("withdraw")})
	require.NoError(t, err)
	result := read(f, 1, b.ID)
	require.Empty(t, result.Groups)
	require.Equal(t, "equivalence_stale", result.Degradation)
	remaining, err := f.store.ReadSources(f.actor(1, "member"), f.team, []contract.SourceHandle{b})
	require.NoError(t, err)
	require.Equal(t, f.owners[1], remaining[0].OwnerID)
}
