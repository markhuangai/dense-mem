//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/provider/decision"
	"github.com/markhuangai/dense-mem/internal/topics"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	assignment "github.com/markhuangai/dense-mem/internal/topics/assignment"
	"github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestCommunityPlacementChecksRevisionsAndAccountsForProviderWork(t *testing.T) {
	ctx := t.Context()
	f := newOntologyFixture(t)
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	child := testTopic("postgresql-backup")
	child.ID = "10000000-0000-4000-8000-000000000001"
	child.Definition.Label = "PostgreSQL backup"
	parent := testTopic("postgresql")
	parent.ID = "10000000-0000-4000-8000-000000000002"
	parent.Definition.Label = "PostgreSQL"
	_, err := f.store.PublishManager(f.actor(0, "manager"), f.team, testPublication("community-seed", 0,
		contract.Change{Record: child}, contract.Change{Record: parent}))
	require.NoError(t, err)

	claim := func() (contract.CommunityInput, contract.MaintenanceClaim) {
		t.Helper()
		turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
		input, batch, err := f.store.ClaimCommunity(ctx, *turn, window.ID, time.Now())
		require.NoError(t, err)
		require.NotNil(t, input)
		require.NotNil(t, batch)
		return *input, *batch
	}

	input, batch := claim()
	require.Equal(t, child.ID, input.Topic.ID)
	require.Len(t, input.Candidates, 1)
	require.Equal(t, parent.ID, input.Candidates[0].ID)
	attempt := uuid.NewString()
	require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, batch, attempt, 1, 100, 200, time.Now()))
	require.NoError(t, f.store.ReconcileMaintenanceAttempt(ctx, batch, attempt, contract.AssessmentAttempt{Number: 1}))
	require.NoError(t, f.store.CompleteCommunity(ctx, batch, input, contract.CommunityOutcome{
		InputHash: "sha256:placement", Method: "generation", Status: "placed", ParentID: parent.ID,
	}, "", time.Now()))
	visible, err := f.store.GetRecord(f.actor(1, "member"), f.team, child.ID, 0)
	require.NoError(t, err)
	require.Equal(t, "placed", visible.CommunityPlacement)
	require.Equal(t, parent.ID, visible.CommunityParentID)

	view, err := f.store.GetRecord(f.actor(0, "manager"), f.team, parent.ID, 0)
	require.NoError(t, err)
	view.Definition.Description = "Database administration and operations."
	_, err = f.store.PublishManager(f.actor(0, "manager"), f.team, testPublication("change-parent", 1,
		contract.Change{Record: view.Record, ExpectedVersion: 1}))
	require.NoError(t, err)
	coverage, err := f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 2, coverage.Communities.Pending)
	require.False(t, coverage.CoverageComplete)
	team, err := f.store.TeamTopicStatus(f.actor(0, "manager"), f.team)
	require.NoError(t, err)
	require.Equal(t, coverage.Communities.Pending, team.Communities.Pending)
	input, batch = claim()
	require.Equal(t, child.ID, input.Topic.ID)
	require.Len(t, input.Candidates, 1)
	view, err = f.store.GetRecord(f.actor(0, "manager"), f.team, parent.ID, 0)
	require.NoError(t, err)
	view.Retired = true
	_, err = f.store.PublishManager(f.actor(0, "manager"), f.team, testPublication("retire-parent", 2,
		contract.Change{Record: view.Record, ExpectedVersion: 2}))
	require.NoError(t, err)
	err = f.store.CompleteCommunity(ctx, batch, input, contract.CommunityOutcome{
		InputHash: "sha256:stale-placement", Method: "decision", Status: "placed", ParentID: parent.ID,
	}, "", time.Now())
	require.ErrorIs(t, err, contract.ErrSourceStale)
	require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, batch, contract.OrganizationResult{}, "source_stale", time.Now()))
	input, batch = claim()
	require.Equal(t, child.ID, input.Topic.ID)
	require.Empty(t, input.Candidates)
	require.NoError(t, f.store.CompleteCommunity(ctx, batch, input, contract.CommunityOutcome{
		InputHash: "sha256:standalone", Method: "deterministic", Status: "standalone",
	}, "", time.Now()))
	status, err := f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 1, status.Communities.Standalone)
	require.Zero(t, status.ActiveWork)
	require.Zero(t, status.Usage.UnreconciledAttempts)
	require.EqualValues(t, 1, status.Usage.UnavailableUsageAttempts)

	t.Run("manager publication rolls back when a later edge closes a mixed cycle", testCommunityMixedHierarchyPublicationRollback)
	for _, batch := range []bool{false, true} {
		t.Run(fmt.Sprintf("exclude known descendants batch=%t", batch), func(t *testing.T) {
			testCommunityParentChoices(t, batch)
		})
	}
	t.Run("parent metadata revision preserves effective edges", testCommunityParentRevision)
	t.Run("placement revalidates after a concurrent assignment refresh", testCommunityAssignmentRefresh)
	for _, stop := range []string{"pause", "timeout"} {
		t.Run(stop+" before dispatch leaves placement due", func(t *testing.T) { testPlacementBeforeDispatch(t, stop) })
	}
	t.Run("rejected hierarchy placement is deferred", testCommunityHierarchyRejectionDeferred)
	t.Run("stale batch placement is retried", func(t *testing.T) { testCommunityStaleBatchPlacementRetried(t, false) })
	t.Run("stale placement does not mask a sibling write failure", func(t *testing.T) { testCommunityStaleBatchPlacementRetried(t, true) })
	t.Run("stale single placement is retried", testCommunityStaleSinglePlacementRetried)
	t.Run("admitted decision outlives the preparation lease", testCommunityDecisionRenewsLease)
}

func TestCommunityBatchEligibilityAndPerItemFences(t *testing.T) {
	t.Run("first failure tracks the manager declared parent", func(t *testing.T) {
		ctx := t.Context()
		f := newOntologyFixture(t)
		parent, child := testTopic("declared-parent"), testTopic("declared-child")
		child.Definition.ParentID = parent.ID
		revalidationPublish(t, f, contract.Change{Record: parent}, contract.Change{Record: child})
		window := maintenanceWindow(t, f, maintenanceSettings(t, f))
		turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
		inputs, claim, err := f.store.ClaimCommunities(ctx, *turn, window.ID, time.Now())
		require.NoError(t, err)
		require.Len(t, inputs, 2)
		require.NotNil(t, claim)
		claim.Participants = []string{child.ID}
		id := uuid.NewString()
		require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, *claim, id, 1, 100, 100, time.Now()))
		require.NoError(t, f.store.ReconcileMaintenanceAttempt(ctx, *claim, id, contract.AssessmentAttempt{Number: 1}))
		claim.ReleaseUnstarted = true
		claim.Failures = map[string]contract.WorkFailure{child.ID: {Reason: "provider_authentication_failed"}}
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, contract.OrganizationResult{}, "provider_authentication_failed", time.Now()))
		page, err := f.store.ListTopicWork(ctx, "community", "", "failed", 0, 10)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		require.Equal(t, child.ID, page.Items[0].ID)
		parent.Definition.Description = "New material parent definition"
		revalidationPublish(t, f, contract.Change{Record: parent, ExpectedVersion: 1})
		page, err = f.store.ListTopicWork(ctx, "community", "", "pending", 0, 10)
		require.NoError(t, err)
		require.True(t, slices.ContainsFunc(page.Items, func(item contract.WorkItem) bool { return item.ID == child.ID }))
	})
	t.Run("alias change during a historical retry", func(t *testing.T) {
		ctx := t.Context()
		rejection := runCommunityHierarchyRejection(t, "", nil)
		require.NoError(t, rejection.err)
		f := rejection.f
		// This retry must reach the provider even though the rejected child
		// is now excluded. The other rejection fixtures need only two Topics.
		catalog, err := f.store.ListRecords(f.actor(0, "manager"), f.team, "", "", 1)
		require.NoError(t, err)
		_, err = f.store.PublishAutomatic(ctx, f.team, testPublication("alternative-parent", catalog.Revision,
			contract.Change{Record: testTopic("database-archive")}))
		require.NoError(t, err)
		require.NoError(t, f.admin.Exec("UPDATE topic_maintenance_work SET historical=true,attempts=NULL WHERE team_id=?::uuid AND stage='community'", f.team).Error)
		page, err := f.store.ListTopicWork(ctx, "community", "", "failed", 0, 10)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		retry, err := f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "retry", OperationKey: uuid.NewString(), RetryRunID: page.Items[0].RunID, MaxBatches: 1}, time.Now(), nil)
		require.NoError(t, err)
		var calls atomic.Int32
		transport := communityPlacementTransport(func(call context.Context, _ modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
			if err := modelprovider.NotifyAdmission(call); err != nil {
				return modelprovider.StructuredResult{}, err
			}
			calls.Add(1)
			err := f.admin.Exec("UPDATE topic_maintenance_community_work SET work_id=gen_random_uuid(),lease_batch_id=NULL,lease_until=NULL WHERE team_id=?::uuid AND topic_id=?::uuid", f.team, rejection.parentID).Error
			return modelprovider.StructuredResult{Content: `{"parent_id":""}`}, err
		})
		limits := maintenanceFixtureLimits()
		service := topics.NewMaintenanceService(topics.MaintenanceDependencies{Repository: f.store, Config: maintenanceSettings(t, f), Communities: f.store,
			Placement: topics.CommunityAssessor{Transport: transport, Limits: limits},
			Organizer: func(model string, capacity int64, _ assessment.AttemptAccounting) *topics.Service {
				return topics.NewService(nil, assessment.NewProvider(nil, model, limits, int(capacity)))
			}})
		_, err = service.RunTurn(ctx)
		require.ErrorIs(t, err, contract.ErrSourceStale)
		page, err = f.store.ListTopicWork(ctx, "community", retry.ID, "failed", 0, 10)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		require.Nil(t, page.Items[0].NextAt)
		require.Equal(t, "publication_unconfirmed", page.Items[0].Reason)
		drainMaintenance(t, service)
		require.EqualValues(t, 1, calls.Load())
	})
	t.Run("moving an intermediate ancestor clears the rejected cycle", func(t *testing.T) {
		ctx := t.Context()
		rejection := runCommunityHierarchyRejection(t, "indirect", nil)
		require.NoError(t, rejection.err)
		f := rejection.f
		page, err := f.store.ListTopicWork(ctx, "community", "", "failed", 0, 10)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		require.Equal(t, rejection.parentID, page.Items[0].ID)
		run := page.Items[0].RunID
		repairIntermediateParent(t, f)
		retryable, err := f.store.MaintenanceRunRetryable(ctx, run)
		require.NoError(t, err)
		require.False(t, retryable)
		var ready bool
		require.NoError(t, f.admin.Raw(`SELECT EXISTS(SELECT FROM topic_maintenance_community_work work JOIN topics AS current USING(team_id,shared_space_id,space_generation,topic_id)
 WHERE work.team_id=?::uuid AND work.topic_id=?::uuid AND `+communityEligible+` AND `+communitySelection("")+`)`, f.team, rejection.parentID).Row().Scan(&ready))
		require.True(t, ready)
	})
	t.Run("manager repairs an ancestor between rejection and failure recording", func(t *testing.T) {
		var wrapper *repairingCommunityStore
		rejection := runCommunityHierarchyRejection(t, "indirect", func(f *ontologyFixture) contract.CommunityRepository {
			wrapper = &repairingCommunityStore{Store: f.store, repair: func() { repairIntermediateParent(t, f) }}
			return wrapper
		})
		require.NoError(t, rejection.err)
		require.NotEmpty(t, wrapper.runID)
		require.EqualValues(t, 1, rejection.calls)
		f := rejection.f
		var rejectedPath []string
		require.NoError(t, f.admin.Raw(`SELECT conflict_path FROM topic_maintenance_work WHERE team_id=?::uuid AND run_id=?::uuid AND topic_id=?::uuid AND reason='community_hierarchy_conflict'`, f.team, wrapper.runID, rejection.parentID).Row().Scan(pq.Array(&rejectedPath)))
		require.Equal(t, []string{intermediateParentID, rejection.parentID}, rejectedPath)
		page, err := f.store.ListTopicWork(t.Context(), "community", "", "failed", 0, 10)
		require.NoError(t, err)
		require.Empty(t, page.Items)
		retryable, err := f.store.MaintenanceRunRetryable(t.Context(), wrapper.runID)
		require.NoError(t, err)
		require.False(t, retryable)
		var ready bool
		require.NoError(t, f.admin.Raw(`SELECT EXISTS(SELECT FROM topic_maintenance_community_work work JOIN topics AS current USING(team_id,shared_space_id,space_generation,topic_id)
 WHERE work.team_id=?::uuid AND work.topic_id=?::uuid AND `+communityEligible+` AND `+communitySelection("")+`)`, f.team, rejection.parentID).Row().Scan(&ready))
		require.True(t, ready)
	})
	t.Run("rejected parent changes before retry", func(t *testing.T) {
		ctx := t.Context()
		rejection := runCommunityHierarchyRejection(t, "", nil)
		require.NoError(t, rejection.err)
		f := rejection.f
		page, err := f.store.ListTopicWork(ctx, "community", "", "failed", 0, 10)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		run := page.Items[0].RunID
		require.NotEmpty(t, run)
		manager := f.actor(0, "manager")
		candidate, err := f.store.GetRecord(manager, f.team, rejection.childID, 0)
		require.NoError(t, err)
		candidate.Definition.Description = "Revised scope of the rejected parent"
		_, err = managementService(f).SaveEdits(manager, contract.SaveEditsInput{OperationKey: "revise-rejected-parent", Reason: "Change rejected endpoint", Edits: []contract.ManagementEdit{{Action: "define", RecordID: rejection.childID, Kind: contract.Topic, ExpectedVersion: candidate.EditVersion, Definition: candidate.Definition}}})
		require.NoError(t, err)
		retryable, err := f.store.MaintenanceRunRetryable(ctx, run)
		require.NoError(t, err)
		require.False(t, retryable)
		var ready bool
		require.NoError(t, f.admin.Raw(`SELECT EXISTS(SELECT FROM topic_maintenance_community_work work
            JOIN topics AS current USING(team_id,shared_space_id,space_generation,topic_id)
            WHERE work.team_id=?::uuid AND work.topic_id=?::uuid AND work.topic_version=current.definition_version
            AND NOT current.retired AND `+communityEligible+` AND `+communitySelection("")+`)`, f.team, rejection.parentID).Row().Scan(&ready))
		require.True(t, ready, "changed rejected parent must allow fresh placement immediately")
	})

	ctx := t.Context()
	f := newOrganizationFixture(t)
	manager := f.actor(0, "manager")
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	first, second, third, automatic := testTopic("batch-first"), testTopic("batch-second"), testTopic("batch-third"), testTopic("batch-automatic")
	publication, err := f.store.PublishManager(manager, f.team, testPublication("community-batch-manager", 0,
		contract.Change{Record: first}, contract.Change{Record: second}, contract.Change{Record: third}))
	require.NoError(t, err)
	_, err = f.store.PublishAutomatic(ctx, f.team, testPublication("community-batch-auto", publication.Revision, contract.Change{Record: automatic}))
	require.NoError(t, err)
	firstMember := f.organizationEvidence(t, 0, "First automatic Topic member.", nil)
	secondMember := f.organizationEvidence(t, 1, "Second automatic Topic member.", nil)
	publishMember := func(source contract.SourceHandle, text string) {
		t.Helper()
		input := assignment.Scope{TeamID: f.team, SpaceID: f.space, Generation: f.generation, OperationID: uuid.NewString()}
		item := assignment.Publication{EvidenceID: source.ID, Outcome: assignment.Outcome{Text: text, Method: "decision", InputHash: testHash(text), Matches: []assignment.Match{{ID: automatic.ID, Version: 1}}}}
		require.NoError(t, f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error {
			return f.store.PublishAssignmentsTx(ctx, tx, input, []assignment.Publication{item})
		}))
	}
	publishMember(firstMember, "First automatic Topic member.")
	status, err := f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 3, status.Communities.Pending)

	turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), 3*time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	inputs, claim, err := f.store.ClaimCommunities(ctx, *turn, window.ID, time.Now())
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.Len(t, inputs, 3)
	var leased int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_community_work WHERE lease_batch_id=?::uuid`, claim.ID).Row().Scan(&leased))
	require.Equal(t, 3, leased)
	second.Definition.Description = "Edited during the placement assessment."
	revalidationPublish(t, f, contract.Change{Record: second, ExpectedVersion: 1})
	stale, committed := 0, 0
	for _, input := range inputs {
		err := f.store.CompleteCommunityItem(ctx, *claim, input, contract.CommunityOutcome{InputHash: testHash(input.Topic.ID), Method: "decision", Status: "standalone"}, "", time.Now())
		if input.Topic.ID == second.ID {
			require.ErrorIs(t, err, contract.ErrSourceStale)
			stale++
		} else {
			require.NoError(t, err)
			committed++
		}
	}
	require.Equal(t, 1, stale)
	require.Equal(t, 2, committed)
	require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, contract.OrganizationResult{}, "stale_input", time.Now()))
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_community_work WHERE lease_batch_id=?::uuid`, claim.ID).Row().Scan(&leased))
	require.Zero(t, leased)
	status, err = f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 2, status.Communities.Standalone)
	require.EqualValues(t, 1, status.Communities.Pending)
	publishMember(secondMember, "Second automatic Topic member.")
	status, err = f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 2, status.Communities.Pending, "a second active member makes the automatic Topic eligible")
	turn, err = f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), 3*time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	inputs, expired, err := f.store.ClaimCommunities(ctx, *turn, window.ID, time.Now())
	require.NoError(t, err)
	require.NotNil(t, expired)
	require.True(t, slices.ContainsFunc(inputs, func(input contract.CommunityInput) bool { return input.Topic.ID == automatic.ID }))
	require.NoError(t, f.store.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		_, err := expireMaintenanceBatches(tx, time.Now().Add(4*time.Minute))
		return err
	}))
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_community_work WHERE lease_batch_id=?::uuid`, expired.ID).Row().Scan(&leased))
	require.Zero(t, leased, "expired community leases must be released")

	t.Run("daily placement outage stops after three assessments", func(t *testing.T) { testPlacementOutage(t, false) })
	t.Run("split placement outage leaves undispatched siblings due", func(t *testing.T) { testPlacementOutage(t, true) })
	t.Run("retracted Evidence does not qualify an automatic Topic", func(t *testing.T) { testCommunityEligibilityAfterRetraction(t, false) })
	t.Run("withdrawal during failed-run retry prevents placement", func(t *testing.T) { testCommunityEligibilityAfterRetraction(t, true) })
}

func testPlacementOutage(t *testing.T, split bool) {
	ctx := t.Context()
	f := newOntologyFixture(t)
	first, second := testTopic("outage-sql"), testTopic("outage-storage")
	budget := 64000
	if split {
		budget = 1750
		first.Definition.Description = strings.TrimSpace(strings.Repeat(" database", 8) + " " + strings.Repeat(" x", 450))
		second.Definition.Description = first.Definition.Description
	}
	_, err := f.store.PublishManager(f.actor(0, "manager"), f.team, testPublication("placement-outage", 0, contract.Change{Record: first}, contract.Change{Record: second}))
	require.NoError(t, err)
	var calls atomic.Int32
	var invalidate atomic.Bool
	edited := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if invalidate.CompareAndSwap(true, false) {
			// Reproduce the queue change from alias enrichment without changing the material version.
			edited <- f.admin.Exec(`UPDATE topic_maintenance_community_work SET work_id=gen_random_uuid(),lease_batch_id=NULL,lease_until=NULL WHERE team_id=?::uuid AND topic_id=?::uuid`, f.team, first.ID).Error
		}
		http.Error(w, "temporary outage", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	limits := maintenanceFixtureLimits()
	protector := observability.NewCredentialProtector("placement-outage-fixture")
	var trace bytes.Buffer
	logger := observability.NewConsoleWithProtector(observability.LevelTrace, protector, &trace)
	provider, err := decisionprovider.New(config.DecisionProviderConfig{Provider: "openai", APIURL: server.URL, APIKey: "placement-outage-fixture", Model: "fixture", MaxInputTokens: budget, MaxQuestionInputTokens: budget, TimeoutSeconds: 5, MaxConcurrency: 1}, limits.Tokenizer, server.Client(), logger, protector, nil)
	require.NoError(t, err)
	settings := maintenanceSettings(t, f)
	service := topics.NewMaintenanceService(topics.MaintenanceDependencies{
		Repository: f.store, Config: settings, Communities: f.store, Logger: logger.Slog(), ProviderTimeout: time.Second, DecisionTimeout: 5 * time.Second,
		Placement: topics.CommunityAssessor{Decisions: provider, Settings: communityDecisionSettings{}, Limits: limits},
		Organizer: func(model string, capacity int64, _ assessment.AttemptAccounting) *topics.Service {
			return topics.NewService(nil, assessment.NewProvider(nil, model, limits, int(capacity)))
		},
	})
	for attempt := 1; attempt <= 3; attempt++ {
		invalidate.Store(attempt == 3)
		before := calls.Load()
		progress, err := service.RunTurn(ctx)
		require.True(t, progress)
		require.Error(t, err)
		require.Greater(t, calls.Load(), before)
		page, err := f.store.ListTopicWork(ctx, "community", "", "failed", 0, 10)
		require.NoError(t, err)
		if split {
			require.Len(t, page.Items, 1)
			require.NotNil(t, page.Items[0].NextAt)
			var due, outcomes int
			require.NoError(t, f.admin.Raw(`SELECT (SELECT count(*) FROM topic_maintenance_community_work work JOIN topics AS current USING(team_id,shared_space_id,space_generation,topic_id) WHERE work.team_id=?::uuid AND `+communityWorkReady+` AND lease_batch_id IS NULL),(SELECT count(*) FROM community_placement_outcomes WHERE team_id=?::uuid)`, f.team, f.team).Row().Scan(&due, &outcomes))
			require.Equal(t, 1, due)
			require.Equal(t, 1, outcomes)
			progress, err = service.RunTurn(ctx)
			require.True(t, progress)
			require.Error(t, err)
			page, err = f.store.ListTopicWork(ctx, "community", "", "failed", 0, 10)
			require.NoError(t, err)
			require.Len(t, page.Items, 2)
			for _, item := range page.Items {
				require.Equal(t, 1, *item.Attempts)
			}
			return
		}
		if attempt == 3 {
			require.False(t, invalidate.Load())
			require.NoError(t, <-edited)
		}
		require.Len(t, page.Items, 2)
		for _, item := range page.Items {
			require.NotEmpty(t, item.RunID)
			require.Equal(t, "attempted", item.Dispatch)
			require.NotNil(t, item.Attempts)
			require.Equal(t, attempt, *item.Attempts)
			if attempt < 3 {
				require.NotNil(t, item.NextAt)
				require.Equal(t, 24*time.Hour, item.NextAt.Sub(*item.UpdatedAt))
			} else {
				require.Nil(t, item.NextAt)
			}
		}
		held := calls.Load()
		for range 3 {
			_, err = service.RunTurn(ctx)
			require.NoError(t, err)
		}
		require.Equal(t, held, calls.Load())
		// Advance the retry deadline without sleeping for a day.
		require.NoError(t, f.admin.Exec(`UPDATE topic_maintenance_work SET next_at=next_at-interval '25 hours' WHERE stage='community'`).Error)
	}
	held := calls.Load()
	_, err = service.RunTurn(ctx)
	require.NoError(t, err)
	require.Equal(t, held, calls.Load())
	var previous []string
	for _, line := range bytes.Split(bytes.TrimSpace(trace.Bytes()), []byte("\n")) {
		var fields map[string]any
		require.NoError(t, json.Unmarshal(line, &fields))
		if fields["msg"] != "topic_maintenance.item_disposition" || fields["item_id"] != first.ID {
			continue
		}
		require.Positive(t, fields["input_revision"])
		previous = append(previous, fields["previous_state"].(string))
	}
	require.Equal(t, []string{"pending", "failed", "failed"}, previous)
	require.Contains(t, trace.String(), "wait_for_maintenance")
	require.Contains(t, trace.String(), "inspect_failed_run")
	require.Contains(t, trace.String(), first.ID)
	require.Contains(t, trace.String(), second.ID)
	require.NotContains(t, trace.String(), "placement-outage-fixture")
	require.Contains(t, trace.String(), "503")
}

func testCommunityEligibilityAfterRetraction(t *testing.T, retry bool) {
	ctx := t.Context()
	f := newOrganizationFixture(t)
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	automatic, managerTopic := testTopic("automatic-eligibility"), testTopic("manager-eligibility")
	created, err := f.store.PublishAutomatic(ctx, f.team, testPublication("automatic-eligibility", 0, contract.Change{Record: automatic}))
	require.NoError(t, err)
	_, err = f.store.PublishManager(f.actor(0, "manager"), f.team, testPublication("manager-eligibility", created.Revision, contract.Change{Record: managerTopic}))
	require.NoError(t, err)
	first := f.organizationEvidence(t, 0, "First eligible member.", nil)
	second := f.organizationEvidence(t, 1, "Second eligible member.", nil)
	input := assignment.Scope{TeamID: f.team, SpaceID: f.space, Generation: f.generation, OperationID: uuid.NewString()}
	items := []assignment.Publication{
		{EvidenceID: first.ID, Outcome: assignment.Outcome{Text: "First eligible member.", Method: "decision", InputHash: testHash("first eligible"), Matches: []assignment.Match{{ID: automatic.ID, Version: 1}}}},
		{EvidenceID: second.ID, Outcome: assignment.Outcome{Text: "Second eligible member.", Method: "decision", InputHash: testHash("second eligible"), Matches: []assignment.Match{{ID: automatic.ID, Version: 1}}}},
	}
	require.NoError(t, f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error { return f.store.PublishAssignmentsTx(ctx, tx, input, items) }))
	status, err := f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 2, status.Communities.Pending)
	var retryInput contract.CommunityInput
	var retryClaim *contract.MaintenanceClaim
	if retry {
		turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
		inputs, batch, err := f.store.ClaimCommunities(ctx, *turn, window.ID, time.Now())
		require.NoError(t, err)
		require.NotNil(t, batch)
		require.Len(t, inputs, 2)
		for _, item := range inputs {
			outcome := contract.CommunityOutcome{InputHash: testHash(item.Topic.ID), Method: "generation", Status: "standalone"}
			reason := ""
			if item.Topic.ID == automatic.ID {
				outcome.Status = "failed"
				reason = "provider_unavailable"
			}
			require.NoError(t, f.store.CompleteCommunityItem(ctx, *batch, item, outcome, reason, time.Now()))
		}
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *batch, contract.OrganizationResult{}, "provider_unavailable", time.Now()))
		_, err = f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "retry", OperationKey: uuid.NewString(), RetryRunID: batch.RunID, MaxBatches: 1}, time.Now(), nil)
		require.NoError(t, err)
		turn, err = f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
		require.Equal(t, batch.RunID, turn.RetryRunID)
		inputs, retryClaim, err = f.store.ClaimCommunities(ctx, *turn, window.ID, time.Now())
		require.NoError(t, err)
		require.NotNil(t, retryClaim)
		require.Len(t, inputs, 1)
		retryInput = inputs[0]
		require.Equal(t, automatic.ID, retryInput.Topic.ID)
		retryClaim.Participants = []string{automatic.ID}
		require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, *retryClaim, uuid.NewString(), 1, 100, 100, time.Now()))
	}
	_, err = f.knowledge.RetractEvidence(f.actor(0, "member"), knowledge.RetractEvidenceInput{TeamID: f.team, OwnerProfileID: f.owners[0], EvidenceIDs: []string{first.ID}, Reason: "Withdraw a member", IdempotencyKey: uuid.NewString(), RequestHash: testHash("withdraw member")})
	require.NoError(t, err)
	if retry {
		err = f.store.CompleteCommunityItem(ctx, *retryClaim, retryInput, contract.CommunityOutcome{InputHash: testHash("retry"), Method: "generation", Status: "standalone"}, "", time.Now())
		require.ErrorIs(t, err, contract.ErrSourceStale)
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *retryClaim, contract.OrganizationResult{}, "stale_input", time.Now()))
		var outcomes int
		require.NoError(t, f.admin.Raw(`SELECT count(*) FROM community_placement_outcomes WHERE operation_id=?::uuid`, retryClaim.ID).Row().Scan(&outcomes))
		require.Zero(t, outcomes)
		return
	}
	revalidationDiscover(t, f, window)
	status, err = f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 1, status.Communities.Pending)
	turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), 3*time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	inputs, claim, err := f.store.ClaimCommunities(ctx, *turn, window.ID, time.Now())
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.Len(t, inputs, 1)
	require.Equal(t, managerTopic.ID, inputs[0].Topic.ID)
}

type communityDecisionSettings struct{}

func (communityDecisionSettings) DecisionRuntimeConfig(context.Context) (domain.DecisionRuntimeConfig, error) {
	return domain.DecisionRuntimeConfig{Revision: "lease-regression", Effective: domain.DecisionTasks{CommunityPlacement: true}}, nil
}

func testCommunityDecisionRenewsLease(t *testing.T) {
	ctx := t.Context()
	f := newOntologyFixture(t)
	manager := f.actor(0, "manager")
	child, parent := testTopic("postgresql-backup"), testTopic("postgresql")
	child.ID, parent.ID = "10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002"
	child.Definition.Label, parent.Definition.Label = "PostgreSQL backup", "PostgreSQL"
	_, err := f.store.PublishManager(manager, f.team, testPublication("community-decision-lease", 0,
		contract.Change{Record: child}, contract.Change{Record: parent}))
	require.NoError(t, err)

	const providerTimeout = time.Second
	const decisionTimeout = 30 * time.Second
	const preparationLease = 3*providerTimeout + 15*time.Second
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Input     string                           `json:"input"`
			Questions []modelprovider.DecisionQuestion `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var groups map[string]contract.CommunityInput
		if err := json.Unmarshal([]byte(request.Input), &groups); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		timer := time.NewTimer(preparationLease + time.Second)
		defer timer.Stop()
		select {
		case <-r.Context().Done():
			return
		case <-timer.C:
		}
		w.Header().Set("Content-Type", "application/json")
		answers := make([]map[string]any, 0, len(request.Questions))
		for _, question := range request.Questions {
			group := groups["community_"+strings.TrimPrefix(question.Name, "parent_")]
			selected := "standalone"
			if group.Topic.ID == child.ID {
				selected = parent.ID
			}
			probabilities := make([]map[string]any, 0, len(question.Choices))
			for _, option := range question.Choices {
				probability := 0
				if option.Value == selected {
					probability = 1
				}
				probabilities = append(probabilities, map[string]any{"value": option.Value, "probability": probability})
			}
			answers = append(answers, map[string]any{"name": question.Name, "type": "choice", "choice": selected, "confidence": 1, "probabilities": probabilities})
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"model": "fixture", "answers": answers, "usage": map[string]int{"input_tokens": 8, "output_tokens": 2, "total_tokens": 10}}); err != nil && r.Context().Err() == nil {
			t.Error(err)
		}
	}))
	defer upstream.Close()
	limits := maintenanceFixtureLimits()
	protector := observability.NewCredentialProtector("decision-lease-fixture")
	logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, io.Discard)
	provider, err := decisionprovider.New(config.DecisionProviderConfig{
		Provider: "openai", APIURL: upstream.URL, APIKey: "decision-lease-fixture", Model: "fixture",
		MaxInputTokens: 64000, MaxQuestionInputTokens: 64000, TimeoutSeconds: int(decisionTimeout.Seconds()), MaxConcurrency: 1,
	}, limits.Tokenizer, upstream.Client(), logger, protector, nil)
	require.NoError(t, err)
	service := topics.NewMaintenanceService(topics.MaintenanceDependencies{
		Repository: f.store, Config: maintenanceSettings(t, f), Communities: f.store,
		ProviderTimeout: providerTimeout, DecisionTimeout: decisionTimeout,
		Placement: topics.CommunityAssessor{Decisions: provider, Settings: communityDecisionSettings{}, Limits: limits},
		Organizer: func(model string, capacity int64, _ assessment.AttemptAccounting) *topics.Service {
			return topics.NewService(nil, assessment.NewProvider(nil, model, limits, int(capacity)))
		},
	})
	progress, err := service.RunTurn(ctx)
	require.NoError(t, err)
	require.True(t, progress)
	view, err := f.store.GetRecord(manager, f.team, child.ID, 0)
	require.NoError(t, err)
	require.Equal(t, parent.ID, view.CommunityParentID)
	status, err := f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 1, status.Communities.Placed)
	require.EqualValues(t, 1, status.Usage.Attempts)
	require.EqualValues(t, 10, status.Usage.ReportedTotalTokens)
	require.Zero(t, status.Usage.UnreconciledAttempts)
	require.Zero(t, status.ActiveWork)
}

type communityPlacementTransport func(context.Context, modelprovider.StructuredRequest) (modelprovider.StructuredResult, error)

func (transport communityPlacementTransport) Complete(ctx context.Context, request modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
	return transport(ctx, request)
}

func testCommunityParentChoices(t *testing.T, batch bool) {
	ctx := t.Context()
	f := newOntologyFixture(t)
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	subject, parent := testTopic("database"), testTopic("database-storage")
	child, leaf := testTopic("database-backup"), testTopic("database-snapshot")
	subject.Definition.ParentID = parent.ID
	child.Definition.ParentID = subject.ID
	leaf.Definition.ParentID = child.ID
	revalidationPublish(t, f, contract.Change{Record: subject}, contract.Change{Record: parent},
		contract.Change{Record: child}, contract.Change{Record: leaf})
	require.NoError(t, f.admin.Exec("UPDATE topic_maintenance_community_work SET ready_at=NULL WHERE team_id=?::uuid AND topic_id<>?::uuid", f.team, subject.ID).Error)
	turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	var input *contract.CommunityInput
	if batch {
		inputs, _, err := f.store.ClaimCommunities(ctx, *turn, window.ID, time.Now())
		require.NoError(t, err)
		require.Len(t, inputs, 1)
		input = &inputs[0]
	} else {
		input, _, err = f.store.ClaimCommunity(ctx, *turn, window.ID, time.Now())
		require.NoError(t, err)
		require.NotNil(t, input)
	}
	require.Equal(t, subject.ID, input.Topic.ID)
	require.Equal(t, parent.ID, input.Current)
	require.Len(t, input.Candidates, 1)
	require.Equal(t, parent.ID, input.Candidates[0].ID)
	require.Equal(t, map[string]int64{subject.ID: 1, parent.ID: 1}, input.EndpointVersions)
}

type communityHierarchyRejection struct {
	f                 *ontologyFixture
	parentID, childID string
	calls             int32
	progress          bool
	err               error
}

// Replay an older worker's unfiltered shortlist to exercise the independent
// publication check and the durable failure and repair paths below.
type priorCommunityClaim struct {
	contract.CommunityRepository
	contract.CommunityBatchRepository
	subject string
	child   contract.RecordView
}

func (s priorCommunityClaim) ClaimCommunities(ctx context.Context, turn contract.MaintenanceTurn, window string, now time.Time) ([]contract.CommunityInput, *contract.MaintenanceClaim, error) {
	inputs, claim, err := s.CommunityBatchRepository.ClaimCommunities(ctx, turn, window, now)
	for i := range inputs {
		if inputs[i].Topic.ID == s.subject {
			inputs[i].Candidates = append(inputs[i].Candidates, communityCandidate(s.child.Record))
			inputs[i].EndpointVersions[s.child.ID] = s.child.EditVersion
		}
	}
	return inputs, claim, err
}

type repairingCommunityStore struct {
	*Store
	repair func()
	runID  string
}

func (s *repairingCommunityStore) CompleteCommunityItem(ctx context.Context, claim contract.MaintenanceClaim, input contract.CommunityInput, outcome contract.CommunityOutcome, failure string, now time.Time) error {
	if failure == "community_hierarchy_conflict" {
		s.runID = claim.RunID
		s.repair()
	}
	return s.Store.CompleteCommunityItem(ctx, claim, input, outcome, failure, now)
}

func repairIntermediateParent(t *testing.T, f *ontologyFixture) {
	t.Helper()
	manager := f.actor(0, "manager")
	middle, err := f.store.GetRecord(manager, f.team, intermediateParentID, 0)
	require.NoError(t, err)
	middle.Definition.ParentID = ""
	_, err = managementService(f).SaveEdits(manager, contract.SaveEditsInput{OperationKey: uuid.NewString(), Reason: "Remove the intermediate parent edge", Edits: []contract.ManagementEdit{{Action: "define", Kind: contract.Topic, RecordID: middle.ID, ExpectedVersion: middle.EditVersion, Definition: middle.Definition}}})
	require.NoError(t, err)
}

const intermediateParentID = "10000000-0000-4000-8000-000000000003"

func runCommunityHierarchyRejection(t *testing.T, stop string, wrap func(*ontologyFixture) contract.CommunityRepository) communityHierarchyRejection {
	t.Helper()
	ctx := t.Context()
	f := newOntologyFixture(t)
	manager := f.actor(0, "manager")
	parent, child := testTopic("database"), testTopic("database-backup")
	parent.ID, child.ID = "10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002"
	parent.Definition.Label, child.Definition.Label = "Database", "Database backup"
	child.Definition.ParentID = parent.ID
	changes := []contract.Change{{Record: parent}, {Record: child}}
	if stop == "indirect" {
		middle := testTopic("database-operations")
		middle.ID = intermediateParentID
		middle.Definition.ParentID = parent.ID
		child.Definition.ParentID = middle.ID
		changes = append(changes, contract.Change{Record: middle})
	}
	_, err := f.store.PublishManager(manager, f.team, testPublication("hierarchy-rejection-seed", 0, changes...))
	require.NoError(t, err)
	prior, err := f.store.GetRecord(manager, f.team, child.ID, 0)
	require.NoError(t, err)
	if stop == "indirect" {
		require.NoError(t, f.admin.Exec("UPDATE topic_maintenance_community_work SET ready_at=NULL WHERE team_id=?::uuid AND topic_id<>?::uuid", f.team, parent.ID).Error)
	}

	pause := sync.OnceValue(func() error {
		_, err := f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "pause", OperationKey: uuid.NewString()}, time.Now(), nil)
		return err
	})
	var calls atomic.Int32
	transport := communityPlacementTransport(func(ctx context.Context, request modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		if stop == "timeout" {
			return modelprovider.StructuredResult{}, context.DeadlineExceeded
		}
		if stop == "pause" {
			if err := pause(); err != nil {
				return modelprovider.StructuredResult{}, err
			}
		}
		if err := modelprovider.NotifyAdmission(ctx); err != nil {
			return modelprovider.StructuredResult{}, err
		}
		if request.SchemaName != "community_placement_v1" {
			return modelprovider.StructuredResult{}, fmt.Errorf("unexpected schema %s", request.SchemaName)
		}
		var input contract.CommunityInput
		if err := json.Unmarshal([]byte(request.Messages[1].Content), &input); err != nil {
			return modelprovider.StructuredResult{}, err
		}
		selected := parent.ID
		if input.Topic.ID == parent.ID {
			selected = child.ID
		}
		calls.Add(1)
		return modelprovider.StructuredResult{Content: `{"parent_id":"` + selected + `"}`}, nil
	})
	limits := maintenanceFixtureLimits()
	var communities contract.CommunityRepository = f.store
	if wrap != nil {
		communities = wrap(f)
	}
	communities = priorCommunityClaim{communities, communities.(contract.CommunityBatchRepository), parent.ID, prior}
	service := topics.NewMaintenanceService(topics.MaintenanceDependencies{
		Repository: f.store, Config: maintenanceSettings(t, f), Communities: communities,
		Placement: topics.CommunityAssessor{Transport: transport, Limits: limits},
		Organizer: func(model string, capacity int64, _ assessment.AttemptAccounting) *topics.Service {
			return topics.NewService(nil, assessment.NewProvider(nil, model, limits, int(capacity)))
		},
	})
	progress, err := service.RunTurn(ctx)
	return communityHierarchyRejection{f: f, parentID: parent.ID, childID: child.ID, calls: calls.Load(), progress: progress, err: err}
}

func testPlacementBeforeDispatch(t *testing.T, stop string) {
	ctx := t.Context()
	result := runCommunityHierarchyRejection(t, stop, nil)
	f := result.f
	require.True(t, result.progress)
	require.Zero(t, result.calls)
	status, err := f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.Equal(t, stop == "pause", status.Paused)
	require.Zero(t, status.Communities.Failed)
	require.EqualValues(t, 2, status.Communities.Pending)
	require.Zero(t, status.Usage.Attempts)
	team, err := f.store.TeamTopicStatus(f.actor(0, "manager"), f.team)
	require.NoError(t, err)
	require.Equal(t, status.Communities, team.Communities)
	var outcomes, due int
	require.NoError(t, f.admin.Raw(`SELECT
 (SELECT count(*) FROM community_placement_outcomes WHERE team_id=?::uuid),
 (SELECT count(*) FROM topic_maintenance_community_work WHERE team_id=?::uuid AND ready_at<=statement_timestamp())`, f.team, f.team).Row().Scan(&outcomes, &due))
	require.Zero(t, outcomes)
	require.Equal(t, 2, due)
	page, err := f.store.ListTopicWork(ctx, "community", "", "blocked", 0, 10)
	require.NoError(t, err)
	require.Empty(t, page.Items)
}

func testCommunityHierarchyRejectionDeferred(t *testing.T) {
	ctx := t.Context()
	rejection := runCommunityHierarchyRejection(t, "", nil)
	f, manager := rejection.f, rejection.f.actor(0, "manager")
	require.True(t, rejection.progress)
	require.NoError(t, rejection.err, "a durably recorded hierarchy conflict is an item outcome")
	require.EqualValues(t, 2, rejection.calls)
	var disposition, failure, runStatus, runFailure string
	var deferred bool
	require.NoError(t, f.admin.Raw(`SELECT outcome.status,COALESCE(batch.failure_code,''),run.status,COALESCE(run.failure_code,''),
		NOT (`+communityWorkReady+`)
		FROM community_placement_outcomes AS outcome
		JOIN topic_maintenance_batches AS batch ON batch.batch_id=outcome.operation_id
		JOIN topic_maintenance_runs AS run ON run.run_id=batch.run_id
		JOIN topic_maintenance_community_work AS work
		  ON (work.team_id,work.shared_space_id,work.space_generation,work.topic_id)=(outcome.team_id,outcome.shared_space_id,outcome.space_generation,outcome.topic_id)
		JOIN topics AS current ON (current.team_id,current.shared_space_id,current.space_generation,current.topic_id)=
          (work.team_id,work.shared_space_id,work.space_generation,work.topic_id)
        WHERE work.team_id=?::uuid AND work.topic_id=?::uuid`, f.team, rejection.parentID).
		Row().Scan(&disposition, &failure, &runStatus, &runFailure, &deferred))
	require.Equal(t, "failed", disposition)
	require.Empty(t, failure)
	require.NotEqual(t, "incomplete", runStatus)
	require.Empty(t, runFailure)
	require.True(t, deferred)
	page, err := f.store.ListTopicWork(ctx, "community", "", "", 0, 1)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, rejection.parentID, page.Items[0].ID)
	require.Equal(t, 1, page.Items[0].RetryScope["community"])
	require.Nil(t, page.Items[0].NextAt)
	require.Equal(t, "community_hierarchy_conflict", page.Items[0].Reason)
	require.Equal(t, rejection.childID, page.Items[0].ConflictParent)
	retryable, err := f.store.MaintenanceRunRetryable(ctx, page.Items[0].RunID)
	require.NoError(t, err)
	require.True(t, retryable)
	failed, err := f.store.GetRecord(f.actor(1, "member"), f.team, rejection.parentID, 0)
	require.NoError(t, err)
	require.Equal(t, "failed", failed.CommunityPlacement)
	require.Empty(t, failed.Definition.ParentID)

	view, err := f.store.GetRecord(manager, f.team, rejection.childID, 0)
	require.NoError(t, err)
	require.Equal(t, rejection.parentID, view.CommunityParentID)
	require.Equal(t, rejection.parentID, view.Definition.ParentID)
	status, err := f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 1, status.Communities.Failed)
	require.Zero(t, status.ActiveWork)
	require.EqualValues(t, 2, status.Usage.Attempts)
	require.Zero(t, status.Usage.UnreconciledAttempts)

	// A retry lost after dispatch has no known rejected parent.
	retry, err := f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "retry", OperationKey: uuid.NewString(), RetryRunID: page.Items[0].RunID, MaxBatches: 1}, time.Now(), nil)
	require.NoError(t, err)
	turn, err := f.store.ClaimMaintenanceTurn(ctx, retry.WindowID, time.Now(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	_, batch, err := f.store.ClaimCommunities(ctx, *turn, retry.WindowID, time.Now())
	require.NoError(t, err)
	require.NotNil(t, batch)
	batch.Participants = []string{rejection.parentID}
	require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, *batch, uuid.NewString(), 1, 100, 100, time.Now()))
	require.NoError(t, f.store.expireOverdueMaintenanceBatches(ctx, batch.LeaseUntil.Add(batch.AttemptLease+time.Second)))
	expired, err := f.store.ListTopicWork(ctx, "community", retry.ID, "failed", 0, 1)
	require.NoError(t, err)
	require.Len(t, expired.Items, 1)
	require.Equal(t, "lease_lost", expired.Items[0].Reason)
	require.Empty(t, expired.Items[0].ConflictParent)

	failed.Definition.Description = "Updated database vocabulary"
	_, err = managementService(f).SaveEdits(manager, contract.SaveEditsInput{
		OperationKey: "revise-after-placement-failure", Reason: "Update database vocabulary",
		Edits: []contract.ManagementEdit{{Action: "define", RecordID: rejection.parentID, Kind: contract.Topic, ExpectedVersion: failed.EditVersion, Definition: failed.Definition}},
	})
	require.NoError(t, err)
	current, err := f.store.GetRecord(manager, f.team, rejection.parentID, 0)
	require.NoError(t, err)
	require.Empty(t, current.CommunityPlacement, "the failure belongs to the previous Topic revision")
}

// expiringCommunityLeaseStore expires an item's work-row lease just before its failed-outcome
// re-persist. The publication fence checks only the batch-row lease, so that write fails with a
// real ErrSourceStale before the outcome insert while the rest of the batch stays valid.
type expiringCommunityLeaseStore struct {
	*Store
	admin   *gorm.DB
	batchID string
}

func (s *expiringCommunityLeaseStore) CompleteCommunityItem(ctx context.Context, claim contract.MaintenanceClaim, input contract.CommunityInput, outcome contract.CommunityOutcome, failure string, now time.Time) error {
	if failure == "community_hierarchy_conflict" {
		s.batchID = claim.ID
		if err := s.admin.Exec(`UPDATE topic_maintenance_community_work SET lease_until=clock_timestamp()-interval '1 second'
			WHERE team_id=?::uuid AND topic_id=?::uuid AND work_id=?::uuid AND lease_batch_id=?::uuid`,
			claim.TeamID, input.Topic.ID, input.WorkID, claim.ID).Error; err != nil {
			return err
		}
	}
	return s.Store.CompleteCommunityItem(ctx, claim, input, outcome, failure, now)
}

func TestCommunityHierarchyRejectionPersistenceFailureFailsBatch(t *testing.T) {
	var wrapper *expiringCommunityLeaseStore
	rejection := runCommunityHierarchyRejection(t, "", func(f *ontologyFixture) contract.CommunityRepository {
		wrapper = &expiringCommunityLeaseStore{Store: f.store, admin: f.admin}
		return wrapper
	})
	f := rejection.f
	require.True(t, rejection.progress)
	require.ErrorIs(t, rejection.err, contract.ErrConflict)
	require.ErrorIs(t, rejection.err, contract.ErrSourceStale)
	require.EqualValues(t, 2, rejection.calls)
	require.NotEmpty(t, wrapper.batchID, "the hierarchy conflict must reach its failed-outcome re-persist")
	var failure, runStatus string
	require.NoError(t, f.admin.Raw(`SELECT batch.failure_code,run.status FROM topic_maintenance_batches AS batch
		JOIN topic_maintenance_runs AS run ON run.run_id=batch.run_id WHERE batch.batch_id=?::uuid`, wrapper.batchID).
		Row().Scan(&failure, &runStatus))
	require.Equal(t, "conflict", failure, "an unrecorded conflict still fails the batch")
	require.Equal(t, "incomplete", runStatus)
	var failed int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM community_placement_outcomes
		WHERE team_id=?::uuid AND topic_id=?::uuid AND status='failed'`, f.team, rejection.parentID).Row().Scan(&failed))
	require.Zero(t, failed)
}

func testCommunityStaleBatchPlacementRetried(t *testing.T, failWrite bool) {
	ctx := t.Context()
	f := newOntologyFixture(t)
	manager := f.actor(0, "manager")
	parent, child := testTopic("database"), testTopic("database-backup")
	parent.ID, child.ID = "10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002"
	parent.Definition.Label, child.Definition.Label = "Database", "Database backup"
	_, err := f.store.PublishManager(manager, f.team, testPublication("stale-community-batch", 0,
		contract.Change{Record: parent}, contract.Change{Record: child}))
	require.NoError(t, err)
	require.NoError(t, f.admin.Exec(`UPDATE topic_maintenance_community_work SET ready_at=statement_timestamp()
		WHERE team_id=?::uuid AND topic_id IN (?::uuid,?::uuid)`, f.team, parent.ID, child.ID).Error)

	if failWrite {
		require.NoError(t, f.admin.Exec(`CREATE FUNCTION reject_placement_write() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'fixture placement write failed'; END $$;
 CREATE TRIGGER reject_placement_write BEFORE INSERT ON community_placement_outcomes
 FOR EACH ROW EXECUTE FUNCTION reject_placement_write()`).Error)
	}
	var calls atomic.Int32
	transport := communityPlacementTransport(func(ctx context.Context, request modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		if err := modelprovider.NotifyAdmission(ctx); err != nil {
			return modelprovider.StructuredResult{}, err
		}
		var input contract.CommunityInput
		if err := json.Unmarshal([]byte(request.Messages[1].Content), &input); err != nil {
			return modelprovider.StructuredResult{}, err
		}
		if failWrite {
			if input.Topic.ID == parent.ID {
				if err := f.admin.Exec("UPDATE topic_maintenance_community_work SET work_id=gen_random_uuid(),lease_batch_id=NULL,lease_until=NULL WHERE team_id=?::uuid AND topic_id=?::uuid", f.team, parent.ID).Error; err != nil {
					return modelprovider.StructuredResult{}, err
				}
			}
			calls.Add(1)
			return modelprovider.StructuredResult{Content: `{"parent_id":""}`}, nil
		}
		selected := ""
		if input.Topic.ID == child.ID {
			if !slices.ContainsFunc(input.Candidates, func(candidate contract.CommunityCandidate) bool { return candidate.ID == parent.ID }) {
				return modelprovider.StructuredResult{}, fmt.Errorf("parent missing from child candidates")
			}
			selected = parent.ID
		}
		calls.Add(1)
		return modelprovider.StructuredResult{Content: `{"parent_id":"` + selected + `"}`}, nil
	})
	var logs bytes.Buffer
	limits := maintenanceFixtureLimits()
	service := topics.NewMaintenanceService(topics.MaintenanceDependencies{
		Repository: f.store, Config: maintenanceSettings(t, f), Communities: f.store,
		Logger:    slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Placement: topics.CommunityAssessor{Transport: transport, Limits: limits},
		Organizer: func(model string, capacity int64, _ assessment.AttemptAccounting) *topics.Service {
			return topics.NewService(nil, assessment.NewProvider(nil, model, limits, int(capacity)))
		},
	})
	progress, err := service.RunTurn(ctx)
	require.True(t, progress)
	require.ErrorIs(t, err, contract.ErrSourceStale)
	require.EqualValues(t, 2, calls.Load())

	status, err := f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	if failWrite {
		require.EqualValues(t, 1, status.Communities.Pending)
		require.EqualValues(t, 1, status.Communities.Failed)
		page, err := f.store.ListTopicWork(ctx, "community", "", "failed", 0, 10)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		require.Equal(t, child.ID, page.Items[0].ID)
		require.Equal(t, "publication_unconfirmed", page.Items[0].Reason)
		require.Nil(t, page.Items[0].NextAt)
		return
	}
	require.EqualValues(t, 1, status.Communities.Standalone)
	require.EqualValues(t, 1, status.Communities.Pending)
	require.Zero(t, status.Communities.Failed)
	var ready, unleased bool
	require.NoError(t, f.admin.Raw(`SELECT ready_at<=statement_timestamp(),lease_batch_id IS NULL
		FROM topic_maintenance_community_work WHERE team_id=?::uuid AND topic_id=?::uuid`, f.team, child.ID).Row().Scan(&ready, &unleased))
	require.True(t, ready)
	require.True(t, unleased)
	var failed int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM community_placement_outcomes
		WHERE team_id=?::uuid AND topic_id=?::uuid AND status='failed'`, f.team, child.ID).Row().Scan(&failed))
	require.Zero(t, failed)
	var staleLogged bool
	decoder := json.NewDecoder(bytes.NewReader(logs.Bytes()))
	for decoder.More() {
		var entry map[string]any
		require.NoError(t, decoder.Decode(&entry))
		if entry["msg"] == "community_placement.outcome" && entry["topic_id"] == child.ID && entry["failure_code"] == "stale_input" && entry["status"] == "not_committed" {
			staleLogged = true
		}
	}
	require.True(t, staleLogged, "the rejected item must identify stale input in its outcome log")

	progress, err = service.RunTurn(ctx)
	require.True(t, progress)
	require.NoError(t, err)
	require.EqualValues(t, 3, calls.Load())
	view, err := f.store.GetRecord(manager, f.team, child.ID, 0)
	require.NoError(t, err)
	require.Equal(t, "placed", view.CommunityPlacement)
	require.Equal(t, parent.ID, view.CommunityParentID)
}

type singleCommunityRepository struct{ contract.CommunityRepository }

func testCommunityStaleSinglePlacementRetried(t *testing.T) {
	ctx := t.Context()
	f := newOntologyFixture(t)
	manager := f.actor(0, "manager")
	child, parent := testTopic("database-backup"), testTopic("database")
	child.ID, parent.ID = "10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002"
	child.Definition.Label, parent.Definition.Label = "Database backup", "Database"
	_, err := f.store.PublishManager(manager, f.team, testPublication("stale-community-single", 0,
		contract.Change{Record: child}, contract.Change{Record: parent}))
	require.NoError(t, err)
	require.NoError(t, f.admin.Exec(`UPDATE topic_maintenance_community_work SET ready_at=statement_timestamp()
		WHERE team_id=?::uuid AND topic_id IN (?::uuid,?::uuid)`, f.team, child.ID, parent.ID).Error)

	var calls atomic.Int32
	transport := communityPlacementTransport(func(ctx context.Context, request modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		if err := modelprovider.NotifyAdmission(ctx); err != nil {
			return modelprovider.StructuredResult{}, err
		}
		var input contract.CommunityInput
		if err := json.Unmarshal([]byte(request.Messages[1].Content), &input); err != nil {
			return modelprovider.StructuredResult{}, err
		}
		if input.Topic.ID != child.ID || !slices.ContainsFunc(input.Candidates, func(candidate contract.CommunityCandidate) bool { return candidate.ID == parent.ID }) {
			return modelprovider.StructuredResult{}, fmt.Errorf("expected child with its parent candidate")
		}
		if calls.Add(1) == 1 {
			view, err := f.store.GetRecord(manager, f.team, parent.ID, 0)
			if err != nil {
				return modelprovider.StructuredResult{}, err
			}
			view.Definition.Description = "Updated while placement was assessed."
			if _, err := f.store.PublishManager(manager, f.team, testPublication("update-community-parent", 1,
				contract.Change{Record: view.Record, ExpectedVersion: 1})); err != nil {
				return modelprovider.StructuredResult{}, err
			}
		}
		return modelprovider.StructuredResult{Content: `{"parent_id":"` + parent.ID + `"}`}, nil
	})
	var logs bytes.Buffer
	limits := maintenanceFixtureLimits()
	service := topics.NewMaintenanceService(topics.MaintenanceDependencies{
		Repository: f.store, Config: maintenanceSettings(t, f), Communities: singleCommunityRepository{f.store},
		Logger:    slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Placement: topics.CommunityAssessor{Transport: transport, Limits: limits},
		Organizer: func(model string, capacity int64, _ assessment.AttemptAccounting) *topics.Service {
			return topics.NewService(nil, assessment.NewProvider(nil, model, limits, int(capacity)))
		},
	})
	progress, err := service.RunTurn(ctx)
	require.True(t, progress)
	require.ErrorIs(t, err, contract.ErrSourceStale)
	status, err := f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.Zero(t, status.Communities.Failed)
	var failed int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM community_placement_outcomes
		WHERE team_id=?::uuid AND topic_id=?::uuid AND status='failed'`, f.team, child.ID).Row().Scan(&failed))
	require.Zero(t, failed)
	require.Contains(t, logs.String(), `"failure_code":"stale_input"`)

	progress, err = service.RunTurn(ctx)
	require.True(t, progress)
	require.NoError(t, err)
	view, err := f.store.GetRecord(manager, f.team, child.ID, 0)
	require.NoError(t, err)
	require.Equal(t, "placed", view.CommunityPlacement)
	require.Equal(t, parent.ID, view.CommunityParentID)
	require.EqualValues(t, 2, calls.Load())
}

func testCommunityMixedHierarchyPublicationRollback(t *testing.T) {
	ctx := t.Context()
	f := newOntologyFixture(t)
	manager := f.actor(0, "manager")
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	placed, placedParent, cycleChild := testTopic("postgresql"), testTopic("database-storage"), testTopic("infrastructure")
	placed.ID = "00000000-0000-4000-8000-000000000001"
	placedParent.Definition.Description = "PostgreSQL database storage"
	placedParent.Definition.ParentID = cycleChild.ID
	legalChild, legalParent := testTopic("log-retention"), testTopic("archiving")
	seed, err := f.store.PublishManager(manager, f.team, testPublication("mixed-hierarchy-seed", 0,
		contract.Change{Record: placed}, contract.Change{Record: cycleChild}, contract.Change{Record: placedParent},
		contract.Change{Record: legalChild}, contract.Change{Record: legalParent}))
	require.NoError(t, err)

	turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	input, batch, err := f.store.ClaimCommunity(ctx, *turn, window.ID, time.Now())
	require.NoError(t, err)
	require.NotNil(t, input)
	require.NotNil(t, batch)
	require.Equal(t, placed.ID, input.Topic.ID)
	require.Len(t, input.Candidates, 1)
	require.Equal(t, placedParent.ID, input.Candidates[0].ID)
	require.NoError(t, f.store.CompleteCommunity(ctx, *batch, *input, contract.CommunityOutcome{
		InputHash: testHash("mixed-hierarchy-placement"), Method: "generation", Status: "placed", ParentID: placedParent.ID,
	}, "", time.Now()))
	placedView, err := f.store.GetRecord(manager, f.team, placed.ID, 0)
	require.NoError(t, err)
	require.Equal(t, placedParent.ID, placedView.CommunityParentID)
	require.Equal(t, placedParent.ID, placedView.Definition.ParentID)
	original, err := f.store.GetRecord(manager, f.team, placed.ID, 1)
	require.NoError(t, err)
	require.Empty(t, original.Definition.ParentID)

	before, err := f.store.ListRecords(manager, f.team, contract.Topic, "", 10)
	require.NoError(t, err)
	legalChild.Definition.ParentID = legalParent.ID
	cycleChild.Definition.ParentID = placed.ID
	legal := contract.Change{Record: legalChild, ExpectedVersion: 1}
	cycle := contract.Change{Record: cycleChild, ExpectedVersion: 1}
	const operation = "edit-mixed-hierarchy"
	_, err = f.store.PublishManager(manager, f.team, testPublication(operation, seed.Revision, legal, cycle))
	require.ErrorIs(t, err, contract.ErrConflict)
	var rejection *contract.PublicationRejection
	require.ErrorAs(t, err, &rejection)
	require.Equal(t, "community_hierarchy_conflict", rejection.Reason)
	require.Equal(t, cycleChild.ID, rejection.RecordID)
	require.Equal(t, placed.ID, rejection.ParentID)

	after, err := f.store.ListRecords(manager, f.team, contract.Topic, "", 10)
	require.NoError(t, err)
	require.Equal(t, before, after)
	accepted, err := f.store.PublishManager(manager, f.team, testPublication(operation, seed.Revision, legal))
	require.NoError(t, err)
	require.Greater(t, accepted.Revision, seed.Revision)
	require.Equal(t, []contract.RevisionRef{{ID: legalChild.ID, Version: 2}}, accepted.Records)
}

func testCommunityParentRevision(t *testing.T) {
	ctx := t.Context()
	f := newOntologyFixture(t)
	manager := f.actor(0, "manager")
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	child, definitionParent, communityParent := testTopic("postgresql-backups"), testTopic("postgresql-reliability"), testTopic("postgresql-operations")
	child.ID = "10000000-0000-4000-8000-000000000001"
	definitionParent.ID = "10000000-0000-4000-8000-000000000002"
	communityParent.ID = "10000000-0000-4000-8000-000000000003"
	child.Definition.Label, definitionParent.Definition.Label, communityParent.Definition.Label = "PostgreSQL backups", "PostgreSQL reliability", "PostgreSQL operations"
	child.Definition.ParentID = definitionParent.ID
	seed, err := f.store.PublishManager(manager, f.team, testPublication("fallback-hierarchy-seed", 0,
		contract.Change{Record: child}, contract.Change{Record: definitionParent}, contract.Change{Record: communityParent}))
	require.NoError(t, err)

	place := func(childID, parentID string) {
		t.Helper()
		turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
		input, batch, err := f.store.ClaimCommunity(ctx, *turn, window.ID, time.Now())
		require.NoError(t, err)
		require.NotNil(t, input)
		require.NotNil(t, batch)
		require.Equal(t, childID, input.Topic.ID)
		require.NoError(t, f.store.CompleteCommunity(ctx, *batch, *input, contract.CommunityOutcome{
			InputHash: testHash(childID), Method: "generation", Status: "placed", ParentID: parentID,
		}, "", time.Now()))
	}
	place(child.ID, communityParent.ID)
	place(definitionParent.ID, child.ID)

	const operation = "edit-parent-description"
	communityParent.Definition.Description = "PostgreSQL operations and administration."
	result, err := f.store.PublishManager(manager, f.team, testPublication(operation, seed.Revision,
		contract.Change{Record: communityParent, ExpectedVersion: 1}))
	require.NoError(t, err)
	require.Greater(t, result.Revision, seed.Revision)
	view, err := f.store.GetRecord(manager, f.team, child.ID, 0)
	require.NoError(t, err)
	require.Equal(t, communityParent.ID, view.CommunityParentID)
	require.Equal(t, communityParent.ID, view.Definition.ParentID)
	view, err = f.store.GetRecord(manager, f.team, definitionParent.ID, 0)
	require.NoError(t, err)
	require.Equal(t, child.ID, view.Definition.ParentID)

	view, err = f.store.GetRecord(manager, f.team, child.ID, 0)
	require.NoError(t, err)
	definition := *view.Definition
	definition.ParentID = ""
	_, err = managementService(f).SaveEdits(manager, contract.SaveEditsInput{OperationKey: uuid.NewString(), Reason: "Remove the placed parent",
		Edits: []contract.ManagementEdit{{Action: "define", Kind: contract.Topic, RecordID: child.ID, ExpectedVersion: view.EditVersion, Definition: &definition}}})
	require.NoError(t, err)
	view, err = f.store.GetRecord(manager, f.team, child.ID, 0)
	require.NoError(t, err)
	require.Empty(t, view.Definition.ParentID)
	require.Empty(t, view.CommunityParentID)
}

func testCommunityAssignmentRefresh(t *testing.T) {
	for _, variant := range []struct {
		name           string
		declaredParent bool
		waitStatement  string
	}{
		{name: "restored declared parent", declaredParent: true, waitStatement: "%pg_advisory_xact_lock%"},
		{name: "root endpoint revision", waitStatement: "%FOR NO KEY UPDATE%"},
	} {
		t.Run(variant.name, func(t *testing.T) {
			f := newOntologyFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			window := maintenanceWindow(t, f, maintenanceSettings(t, f))
			oldSource := f.organizationEvidence(t, 0, "PostgreSQL backup guidance.", nil)
			const text = "PostgreSQL backup retention can be configured."
			newSource := f.organizationEvidence(t, 0, text, nil)
			parent, child := testTopic("postgresql-backup"), testTopic("postgresql")
			parent.ID = "10000000-0000-4000-8000-000000000001"
			child.ID = "10000000-0000-4000-8000-000000000002"
			parent.Definition.Label = "PostgreSQL backup"
			child.Definition.Label = "PostgreSQL"
			parent.Sources = []contract.SourceDependency{f.source(t, oldSource)}
			if variant.declaredParent {
				parent.Definition.ParentID = child.ID
			}
			_, err := f.store.PublishManager(f.actor(0, "manager"), f.team, testPublication("placement-refresh-fixture", 0,
				contract.Change{Record: parent}, contract.Change{Record: child}))
			require.NoError(t, err)

			claim := func(topicID string) (contract.CommunityInput, contract.MaintenanceClaim) {
				t.Helper()
				turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), time.Minute)
				require.NoError(t, err)
				require.NotNil(t, turn)
				input, batch, err := f.store.ClaimCommunity(ctx, *turn, window.ID, time.Now())
				require.NoError(t, err)
				require.NotNil(t, input)
				require.NotNil(t, batch)
				require.Equal(t, topicID, input.Topic.ID)
				return *input, *batch
			}
			input, batch := claim(parent.ID)
			require.NoError(t, f.store.CompleteCommunity(ctx, batch, input, contract.CommunityOutcome{
				InputHash: testHash("standalone parent"), Method: "generation", Status: "standalone",
			}, "", time.Now()))
			input, batch = claim(child.ID)
			require.Len(t, input.Candidates, 1)
			require.Equal(t, parent.ID, input.Candidates[0].ID)

			require.NoError(t, f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error {
				return appendMaintenanceOccurrence(tx, f, oldSource)
			}))
			before, err := f.store.GetRecord(f.actor(0, "manager"), f.team, parent.ID, 0)
			require.NoError(t, err)
			require.Equal(t, "source_changed", before.StaleReason)
			require.Equal(t, "standalone", before.CommunityPlacement)

			assignmentScope := assignment.Scope{TeamID: f.team, SpaceID: f.space, Generation: f.generation, OperationID: uuid.NewString()}
			item := assignment.Publication{EvidenceID: newSource.ID, Outcome: assignment.Outcome{
				Text: text, InputHash: testHash("refresh parent definition"), Method: "generation",
				Proposals: []assignment.Proposal{{Label: parent.Definition.Label, Quote: parent.Definition.Label, Description: "PostgreSQL backup guidance"}},
			}}
			publish := func(tx *gorm.DB) error {
				return f.store.PublishAssignmentsTx(ctx, tx, assignmentScope, []assignment.Publication{item})
			}
			if variant.declaredParent {
				require.NoError(t, f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error {
					fence := scope{TeamID: f.team, SpaceID: f.space, Generation: f.generation}
					if err := lockOrganizationCatalog(tx, fence); err != nil {
						return err
					}
					require.ErrorIs(t, f.rls.WithSystemTx(ctx, f.app, publish), assignment.ErrStale)
					return nil
				}))
			}

			finished := make(chan error, 1)
			require.NoError(t, f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error {
				if err := publish(tx); err != nil {
					return err
				}
				var writerPID int
				if err := tx.Raw(`SELECT pg_backend_pid()`).Row().Scan(&writerPID); err != nil {
					return err
				}
				go func() {
					finished <- f.store.CompleteCommunity(ctx, batch, input, contract.CommunityOutcome{
						InputHash: testHash("place under refreshed parent"), Method: "generation", Status: "placed", ParentID: parent.ID,
					}, "", time.Now())
				}()
				require.Eventually(t, func() bool {
					var blocked bool
					err := f.admin.Raw(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity
                        WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE ? AND ?=ANY(pg_blocking_pids(pid)))`,
						variant.waitStatement, writerPID).Row().Scan(&blocked)
					return err == nil && blocked
				}, 5*time.Second, 20*time.Millisecond)
				return nil
			}))
			require.ErrorIs(t, <-finished, contract.ErrSourceStale)
			current, err := f.store.GetRecord(f.actor(0, "manager"), f.team, parent.ID, 0)
			require.NoError(t, err)
			require.EqualValues(t, 2, current.Version)
			require.Equal(t, parent.Definition.ParentID, current.Definition.ParentID)
			current, err = f.store.GetRecord(f.actor(0, "manager"), f.team, child.ID, 0)
			require.NoError(t, err)
			require.Empty(t, current.Definition.ParentID)
			var placementCount int
			require.NoError(t, f.admin.Raw(`SELECT count(*) FROM community_placement_outcomes WHERE operation_id=?::uuid`, batch.ID).Row().Scan(&placementCount))
			require.Zero(t, placementCount)
		})
	}
}

func TestConcurrentTopicProposalsReuseScopedName(t *testing.T) {
	ctx := t.Context()
	f := newOntologyFixture(t)
	const label = "PostgreSQL backups"
	propose := func(contents ...string) []string {
		t.Helper()
		evidenceIDs := make([]string, len(contents))
		for i, content := range contents {
			evidenceIDs[i] = f.organizationEvidence(t, i, content, nil).ID
		}
		start := make(chan struct{})
		result := make(chan error, len(contents))
		for i, content := range contents {
			go func() {
				<-start
				outcome := assignment.Outcome{
					Text: content, InputHash: "sha256:proposal", Method: "generation",
					Proposals: []assignment.Proposal{{Label: label, Description: "Backing up a PostgreSQL database", Quote: label}},
				}
				result <- f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error {
					return f.store.PublishAssignmentsTx(ctx, tx, assignment.Scope{
						TeamID: f.team, SpaceID: f.space, Generation: f.generation, OperationID: uuid.NewString(),
					}, []assignment.Publication{{EvidenceID: evidenceIDs[i], Outcome: outcome}})
				})
			}()
		}
		close(start)
		for range contents {
			require.NoError(t, <-result)
		}
		return evidenceIDs
	}
	propose("PostgreSQL backups retain seven daily restore points.", "Test PostgreSQL backups after changing storage providers.")
	var topics, members, distinct int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FILTER(WHERE kind='topic'),
		count(*) FILTER(WHERE kind='assignment'),count(DISTINCT topic_id)
		FROM topic_record_heads WHERE team_id=?::uuid AND NOT retired`, f.team).Row().Scan(&topics, &members, &distinct))
	require.Equal(t, 1, topics)
	require.Equal(t, 2, members)
	require.Equal(t, 1, distinct)

	manager := f.actor(0, "manager")
	before, err := f.store.ListRecords(manager, f.team, contract.Topic, "", 10)
	require.NoError(t, err)
	require.Len(t, before.Records, 1)
	original := before.Records[0]
	require.Equal(t, contract.OrganizationRecordID(f.team, contract.Topic, contract.NormalizeName(label)), original.ID)
	renamed := original.Record
	definition := *renamed.Definition
	definition.Key, definition.Label = "snapshot archives", "Snapshot archives"
	renamed.Definition = &definition
	_, err = f.store.PublishManager(manager, f.team, testPublication("rename-backup-topic", before.Revision,
		contract.Change{Record: renamed, ExpectedVersion: original.Version}))
	require.NoError(t, err)

	evidenceIDs := propose("PostgreSQL backups use archive compression.", "Verify PostgreSQL backups every month.")
	after, err := f.store.ListRecords(manager, f.team, contract.Topic, "", 10)
	require.NoError(t, err)
	require.Len(t, after.Records, 2)
	for _, record := range after.Records {
		if record.ID == original.ID {
			require.Equal(t, original.Version+1, record.Version)
			require.Equal(t, renamed.Definition, record.Definition)
			continue
		}
		require.Equal(t, label, record.Definition.Label)
		require.EqualValues(t, 1, record.Version)
		for _, evidenceID := range evidenceIDs {
			var topicID string
			require.NoError(t, f.admin.Raw(`SELECT topic_id::text FROM topic_record_heads
				WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=?
				AND kind='assignment' AND NOT retired AND evidence_id=?::uuid`,
				f.team, f.space, f.generation, evidenceID).Row().Scan(&topicID))
			require.Equal(t, record.ID, topicID)
		}
	}
	historical, err := f.store.GetRecord(manager, f.team, original.ID, original.Version)
	require.NoError(t, err)
	require.Equal(t, original.Record, historical.Record)
}
