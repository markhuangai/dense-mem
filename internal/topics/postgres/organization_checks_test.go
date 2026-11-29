package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	organization "github.com/markhuangai/dense-mem/internal/topics"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func testOntologyOrganizationAtomicReplayAndIsolation(t *testing.T) {
	f := newOrganizationFixture(t)
	a := f.organizationEvidence(t, 0, "Atlas stores data in PostgreSQL.", nil)
	b := f.organizationEvidence(t, 1, "PostgreSQL is Atlas's data store.", nil)
	before := f.canonicalSnapshot(t)
	service, calls := organizationFixtureService(t, f, func(assessment.Item, assessment.Item) bool { return true }, nil)
	input := topic.OrganizationInput{OperationKey: "organize", Sources: []topic.SourceHandle{b, a}}
	result, err := service.Organize(context.Background(), f.team, input)
	require.NoError(t, err)
	require.Equal(t, int32(1), calls.Load())
	require.NotNil(t, result.Publication)
	require.True(t, result.Current)
	groups, err := f.store.ListRecords(context.Background(), f.team, topic.EvidenceGroup, "", 20)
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
	input.OperationKey = "another-key"
	input.Sources = []topic.SourceHandle{a, b}
	replay, err = service.Organize(context.Background(), f.team, input)
	require.NoError(t, err)
	require.True(t, replay.Existing)
	require.Equal(t, result.AssessmentID, replay.AssessmentID)
	require.Equal(t, int32(1), calls.Load())
	require.Equal(t, 2, receiptCount(t, f))
	input.Sources = input.Sources[:1]
	_, err = service.Organize(context.Background(), f.team, input)
	require.ErrorIs(t, err, topic.ErrConflict)
	_, err = service.Organize(f.actor(1, "member"), f.team, topic.OrganizationInput{OperationKey: "request-mode", Sources: []topic.SourceHandle{a}})
	require.ErrorIs(t, err, topic.ErrUnauthorized)
	other := &domain.Team{Name: "organization-c-" + uuid.NewString()}
	require.NoError(t, access.NewTeamRepository(f.admin, f.rls).Create(context.Background(), other))
	var count int
	require.NoError(t, f.rls.WithTeamTx(context.Background(), f.app, other.ID.String(), func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM historical_organization_assessments WHERE team_id=?::uuid`, f.team).Row().Scan(&count)
	}))
	require.Zero(t, count)
	_, err = service.Organize(context.Background(), other.ID.String(), topic.OrganizationInput{OperationKey: "foreign-source", Sources: []topic.SourceHandle{a}})
	require.NoError(t, err)
	require.Equal(t, int32(1), calls.Load())
	require.Equal(t, before, f.canonicalSnapshot(t))
	require.Error(t, f.admin.Exec(`UPDATE historical_organization_assessments SET body='{}'::jsonb WHERE team_id=?::uuid`, f.team).Error)
	require.Error(t, f.admin.Exec(`DELETE FROM historical_organization_assessments WHERE team_id=?::uuid`, f.team).Error)
}

func testOntologyOrganizationRejectsStaleAndMalformedPublication(t *testing.T) {
	t.Run("freshness comparison diagnostics", testOrganizationFreshnessComparisons)
	for _, mode := range []string{"definition_record", "definition_unused"} {
		t.Run("bounded complete rejection "+mode, func(t *testing.T) {
			f := newOrganizationFixture(t)
			a := f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
			b := f.organizationEvidence(t, 1, "PostgreSQL stores Atlas data.", nil)
			before := f.canonicalSnapshot(t)
			var turns atomic.Int32
			service, calls := organizationFixtureService(t, f, nil, func(_ assessment.Request, response *assessment.Response) {
				turn := turns.Add(1)
				if mode == "definition_record" {
					response.Definitions[0].Kind = topic.Kind("predicate_concept")
				} else {
					response.Definitions = append(response.Definitions, assessment.Definition{Ref: fmt.Sprintf("unused%d", turn), Kind: topic.Topic,
						Key: fmt.Sprintf("unused_topic_%d", turn), Label: "Unused proposal", Description: "New unused definition", Aliases: []string{}})
				}
			})
			input := topic.OrganizationInput{OperationKey: "exhausted-" + mode, Sources: []topic.SourceHandle{a, b}}
			result, err := service.Organize(context.Background(), f.team, input)
			require.ErrorContains(t, err, "provider_response_invalid")
			require.Equal(t, int32(3), calls.Load())
			require.Len(t, result.Attempts, 3)
			require.Equal(t, mode, result.Attempts[2].Validation.Code)
			require.Nil(t, result.Publication)
			for _, outcome := range result.Outcomes {
				require.Equal(t, "failed", outcome.Status)
			}
			replay, err := service.Organize(context.Background(), f.team, input)
			require.Error(t, err)
			require.True(t, replay.Existing)
			require.Equal(t, result.AssessmentID, replay.AssessmentID)
			require.Equal(t, int32(3), calls.Load())
			page, err := f.store.ListRecords(context.Background(), f.team, "", "", 20)
			require.NoError(t, err)
			require.Empty(t, page.Records)
			require.Equal(t, before, f.canonicalSnapshot(t))
		})
	}
	t.Run("stale source", func(t *testing.T) {
		f := newOrganizationFixture(t)
		source := f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
		service, calls := organizationFixtureService(t, f, nil, func(request assessment.Request, response *assessment.Response) {
			_, err := f.knowledge.RetractEvidence(f.actor(0, "member"), knowledge.RetractEvidenceInput{TeamID: f.team, OwnerProfileID: f.owners[0], EvidenceIDs: []string{source.ID}, Reason: "withdrawn during assessment", IdempotencyKey: "withdraw", RequestHash: testHash("withdraw")})
			require.NoError(t, err)
		})
		result, err := service.Organize(context.Background(), f.team, topic.OrganizationInput{OperationKey: "stale", Sources: []topic.SourceHandle{source}})
		require.Error(t, err)
		require.Equal(t, "stale_input", result.FailureCode)
		require.NotNil(t, result.FreshnessRejection)
		require.True(t, result.FreshnessRejection.Valid())
		require.Equal(t, "source_fingerprint", result.FreshnessRejection.Check)
		require.Equal(t, source, *result.FreshnessRejection.Source)
		require.NotEqual(t, result.FreshnessRejection.Expected, result.FreshnessRejection.Observed)
		require.Equal(t, int32(1), calls.Load())
		require.Equal(t, 1, receiptCount(t, f))
		page, err := f.store.ListRecords(context.Background(), f.team, "", "", 20)
		require.NoError(t, err)
		require.Empty(t, page.Records)
	})
	t.Run("invalid complete response", func(t *testing.T) {
		f := newOrganizationFixture(t)
		a := f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
		b := f.organizationEvidence(t, 1, "Atlas uses Redis.", nil)
		before := f.canonicalSnapshot(t)
		service, calls := organizationFixtureService(t, f, nil, func(request assessment.Request, response *assessment.Response) { response.Items = response.Items[:1] })
		input := topic.OrganizationInput{OperationKey: "invalid", Sources: []topic.SourceHandle{a, b}}
		result, err := service.Organize(context.Background(), f.team, input)
		require.Error(t, err)
		require.Equal(t, "provider_response_invalid", result.FailureCode)
		require.Equal(t, int32(3), calls.Load())
		require.Len(t, result.Attempts, 3)
		page, err := f.store.ListRecords(context.Background(), f.team, "", "", 20)
		require.NoError(t, err)
		require.Empty(t, page.Records)
		require.Equal(t, before, f.canonicalSnapshot(t))
		require.Equal(t, 1, receiptCount(t, f))
		_, err = service.Organize(context.Background(), f.team, input)
		require.Error(t, err)
		require.Equal(t, int32(3), calls.Load())
	})
	t.Run("revision race", func(t *testing.T) {
		f := newOrganizationFixture(t)
		a := f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
		b := f.organizationEvidence(t, 1, "Beacon uses Redis.", nil)
		barrier := make(chan struct{})
		var arrived sync.WaitGroup
		arrived.Add(2)
		service, _ := organizationFixtureService(t, f, nil, func(request assessment.Request, response *assessment.Response) { arrived.Done(); <-barrier })
		results := make(chan error, 2)
		var completed sync.WaitGroup
		for _, source := range []topic.SourceHandle{a, b} {
			completed.Add(1)
			go func(source topic.SourceHandle) {
				defer completed.Done()
				_, err := service.Organize(context.Background(), f.team, topic.OrganizationInput{OperationKey: source.ID, Sources: []topic.SourceHandle{source}})
				results <- err
			}(source)
		}
		arrived.Wait()
		close(barrier)
		completed.Wait()
		close(results)
		passed, conflicts := 0, 0
		for err := range results {
			if err == nil {
				passed++
			} else if errors.Is(err, topic.ErrConflict) || errors.Is(err, topic.ErrSourceStale) {
				conflicts++
			} else {
				t.Fatal(err)
			}
		}
		require.GreaterOrEqual(t, passed, 1)
		require.Equal(t, 2, passed+conflicts)
		require.Equal(t, 2, receiptCount(t, f))
	})
}

func testOntologyOrganizationOverridesAndIncompleteGroups(t *testing.T) {
	f := newOrganizationFixture(t)
	a := f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
	b := f.organizationEvidence(t, 1, "Atlas uses PostgreSQL.", nil)
	separation := topic.Record{ID: uuid.NewString(), Kind: topic.OverrideKind, Override: &topic.Override{Action: topic.KeepSeparate, Members: []topic.SourceHandle{a, b}}, Sources: []topic.SourceDependency{f.source(t, a), f.source(t, b)}}
	_, err := f.store.PublishManager(f.actor(0, "manager"), f.team, testPublication("separate", 0, topic.Change{Record: separation}))
	require.ErrorIs(t, err, topic.ErrOverride)
	_, err = f.store.GetRecord(context.Background(), f.team, separation.ID, 0)
	require.ErrorIs(t, err, topic.ErrNotFound)
	c := f.organizationEvidence(t, 0, "Atlas stores data in PostgreSQL.", nil)
	d := f.organizationEvidence(t, 1, "PostgreSQL is Atlas's data store.", nil)
	service, calls := organizationFixtureService(t, f, func(assessment.Item, assessment.Item) bool { return true }, nil)
	result, err := service.Organize(context.Background(), f.team, topic.OrganizationInput{OperationKey: "group", Sources: []topic.SourceHandle{c, d}})
	require.NoError(t, err)
	require.NotNil(t, result.Publication)
	beforeCalls := calls.Load()
	result, err = service.Organize(context.Background(), f.team, topic.OrganizationInput{OperationKey: "incomplete", Sources: []topic.SourceHandle{c}})
	require.NoError(t, err)
	require.Equal(t, "ambiguous", result.Outcomes[0].Status)
	require.Equal(t, "resubmit_complete_group", result.Outcomes[0].Reason)
	require.Equal(t, beforeCalls, calls.Load())
	_, err = service.Organize(context.Background(), f.team, topic.OrganizationInput{OperationKey: "unavailable", Sources: []topic.SourceHandle{{Kind: topic.EvidenceSource, ID: uuid.NewString(), Version: 1}}})
	require.NoError(t, err)
	_, err = service.Organize(context.Background(), f.team, topic.OrganizationInput{OperationKey: "too-many", Sources: append(make([]topic.SourceHandle, 20), a)})
	require.ErrorIs(t, err, topic.ErrInvalid)
}

func testOntologyOrganizationRejectsSplitGroupIdentityConflict(t *testing.T) {
	f := newOrganizationFixture(t)
	ctx := context.Background()
	var handles []topic.SourceHandle
	for _, text := range []string{
		"Atlas uses PostgreSQL.",
		"PostgreSQL stores Atlas data.",
		"Atlas backs up its PostgreSQL database.",
		"Atlas takes backups of PostgreSQL.",
	} {
		handles = append(handles, f.organizationEvidence(t, 0, text, nil))
	}
	input := topic.OrganizationInput{OperationKey: "original-four-member-group", Sources: handles}
	originalService, _ := organizationFixtureService(t, f, func(assessment.Item, assessment.Item) bool { return true }, nil)
	original, err := originalService.Organize(ctx, f.team, input)
	require.NoError(t, err)
	require.NotNil(t, original.Publication)
	groups, err := f.store.ListRecords(ctx, f.team, topic.EvidenceGroup, "", 20)
	require.NoError(t, err)
	require.Len(t, groups.Records, 1)
	group := groups.Records[0].Record
	require.Len(t, group.Group.Members, 4)
	require.NoError(t, f.rls.WithSystemTx(ctx, f.admin, func(tx *gorm.DB) error {
		return appendMaintenanceOccurrence(tx, f, handles[0])
	}))
	service, calls := organizationFixtureService(t, f, func(a, b assessment.Item) bool {
		return strings.Contains(a.Text, "back") == strings.Contains(b.Text, "back")
	}, nil)
	before := f.canonicalSnapshot(t)
	history, err := f.store.History(context.Background(), f.team, 0, 20)
	require.NoError(t, err)
	input.OperationKey = "reject-conflicting-group-reuse"
	result, err := service.Organize(context.Background(), f.team, input)
	require.ErrorIs(t, err, topic.ErrConflict)
	require.Equal(t, "commit_conflict", result.FailureCode)
	require.Nil(t, result.Publication)
	for _, outcome := range result.Outcomes {
		require.Equal(t, "failed", outcome.Status)
		require.Empty(t, outcome.RecordIDs)
	}
	afterHistory, err := f.store.History(context.Background(), f.team, 0, 20)
	require.NoError(t, err)
	require.Equal(t, history, afterHistory)
	stored, err := f.store.GetRecord(context.Background(), f.team, group.ID, 0)
	require.NoError(t, err)
	require.Equal(t, group.Group, stored.Group)
	require.Equal(t, group.Version, stored.Version)
	require.False(t, stored.Current)
	require.Equal(t, 2, receiptCount(t, f))
	priorCalls := calls.Load()
	replay, err := service.Organize(context.Background(), f.team, input)
	require.Error(t, err)
	require.True(t, replay.Existing)
	require.Equal(t, result.AssessmentID, replay.AssessmentID)
	require.Equal(t, priorCalls, calls.Load())
	require.Equal(t, before, f.canonicalSnapshot(t))
}

func testIncrementalEquivalence(t *testing.T) {
	f := newOrganizationFixture(t)
	const original = "Atlas stores PostgreSQL data."
	const paraphrase = "Atlas uses PostgreSQL for data storage."
	const extra = "Atlas stores PostgreSQL data and encrypts backups."
	a := f.organizationEvidence(t, 0, original, nil)
	b := f.organizationEvidence(t, 1, paraphrase, nil)
	c := f.organizationEvidence(t, 0, extra, nil)
	seedOrganizationVectors(t, f, []topic.SourceHandle{a, b, c})
	before := f.canonicalSnapshot(t)
	settings := maintenanceSettings(t, f)
	window := maintenanceWindow(t, f, settings)
	turn, assignmentClaim := maintenanceClaim(t, f, window)
	ctx := context.Background()
	assigned := topic.OrganizationResult{Current: true}
	for _, source := range assignmentClaim.Sources {
		assigned.Outcomes = append(assigned.Outcomes, topic.OrganizationOutcome{Source: source, Status: "uncategorized"})
	}
	require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *assignmentClaim, assigned, "", time.Now()))
	require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn))
	turn, err := f.store.ClaimMaintenanceTurn(topic.WithEquivalenceStage(ctx), window.ID, time.Now(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	claim, err := f.store.ClaimMaintenanceEquivalence(ctx, *turn, window.ID, time.Now())
	require.NoError(t, err)
	require.NotNil(t, claim)
	neighborhoods, err := f.store.ReadEquivalenceNeighborhoods(ctx, *claim)
	require.NoError(t, err)
	require.NotEmpty(t, neighborhoods)
	neighborhood := neighborhoods[0]
	require.NoError(t, neighborhood.Failure)
	require.ElementsMatch(t, []topic.SourceHandle{a, b, c}, neighborhood.Sources)
	input := topic.OrganizationInput{OperationKey: "equivalence:" + claim.ID + ":" + neighborhood.Seed.ID, Sources: neighborhood.Sources, EquivalenceOnly: true}
	claimCtx := topic.WithMaintenanceClaim(ctx, *claim)
	counter := &organizationReadCounter{Interface: f.app.Logger}
	f.store = NewStore(f.app.Session(&gorm.Session{Logger: counter}), f.rls)
	transport, calls := organizationFixtureTransport(t, func(a, b assessment.Item) bool {
		return a.Text == original && b.Text == paraphrase || a.Text == paraphrase && b.Text == original
	}, func(request assessment.Request, response *assessment.Response) {
		require.True(t, request.EquivalenceOnly)
		require.Empty(t, request.Definitions)
		require.Empty(t, response.Items)
	}, "fixture-model")
	limits := maintenanceFixtureLimits()
	service := organization.NewService(f.store, assessment.NewProvider(transport, "fixture-model", limits, int(window.Policy.ContextWindowTokens)).ForEquivalence())
	result, err := service.Organize(claimCtx, f.team, input)
	require.NoError(t, err)
	require.True(t, result.Current)
	require.EqualValues(t, 1, calls.Load())
	groups, err := f.store.ListRecords(ctx, f.team, topic.EvidenceGroup, "", 20)
	require.NoError(t, err)
	require.Len(t, groups.Records, 1)
	require.True(t, groups.Records[0].Current)
	require.ElementsMatch(t, []topic.SourceHandle{a, b}, groups.Records[0].Group.Members)
	var activeProofs, historicalProofs int
	require.NoError(t, f.rls.WithTeamTx(ctx, f.app, f.team, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT (SELECT count(*) FROM evidence_equivalence_outcomes WHERE team_id=? AND assessment_id=?),
			(SELECT count(*) FROM historical_organization_assessments WHERE team_id=? AND assessment_id=?)`,
			f.team, groups.Records[0].Group.AssessmentID, f.team, groups.Records[0].Group.AssessmentID).Row().Scan(&activeProofs, &historicalProofs)
	}))
	require.Equal(t, 1, activeProofs)
	require.Zero(t, historicalProofs)
	for _, kind := range []topic.Kind{topic.Topic, topic.AssignmentKind} {
		records, err := f.store.ListRecords(ctx, f.team, kind, "", 20)
		require.NoError(t, err)
		require.Empty(t, records.Records)
	}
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
	_, err = service.Organize(topic.WithMaintenanceClaim(ctx, badLease), f.team, input)
	require.ErrorIs(t, err, topic.ErrLeaseLost)
	_, err = service.Organize(topic.WithMaintenanceClaim(f.actor(0, "member"), *claim), f.team, input)
	require.ErrorIs(t, err, topic.ErrUnauthorized)
	completion := topic.OrganizationResult{Current: true, IsolatedOutcomes: true}
	for _, source := range claim.Sources {
		status := "pending"
		if source == neighborhood.Seed {
			status = "completed"
		}
		completion.Outcomes = append(completion.Outcomes, topic.OrganizationOutcome{Source: source, Status: status})
	}
	require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, completion, "", time.Now()))
	require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn))
	assigner := organization.NewAssignmentService(f.store, settings, nil, nil, limits, "fixture-model", nil)
	worker := organization.NewMaintenanceService(organization.MaintenanceDependencies{
		Repository: f.store, Config: settings, DefaultModel: "fixture-model", ProviderTimeout: time.Minute,
		Organizer: func(model string, capacity int64, accounting assessment.AttemptAccounting) *organization.Service {
			return organization.NewService(f.store, assessment.NewProviderWithAccounting(transport, model, limits, accounting, int(capacity)))
		},
	}).WithTopicProcessing(assigner, f.store, nil, organization.CommunityAssessor{}, nil)
	drainMaintenance(t, worker)
	status, err := worker.Status(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 3, status.Equivalence.Completed)
	require.True(t, status.CoverageComplete)
	require.Equal(t, before, f.canonicalSnapshot(t))
}
