//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/markhuangai/dense-mem/internal/observability"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	searchmaintenance "github.com/markhuangai/dense-mem/internal/search/maintenance"
	searchpostgres "github.com/markhuangai/dense-mem/internal/search/postgres"
	semantic "github.com/markhuangai/dense-mem/internal/semanticwrite/contract"
	"github.com/markhuangai/dense-mem/internal/topics"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	"github.com/markhuangai/dense-mem/internal/topics/assignment"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestTopicConsolidationPreservesMembershipsAndHierarchy(t *testing.T) {
	f := newOrganizationFixture(t)
	ctx := context.Background()
	_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
	require.NoError(t, err)
	winner, loser, child, parent := testTopic("storage"), testTopic("database-storage"), testTopic("storage-backup"), testTopic("platform")
	winner.ID, loser.ID, child.ID, parent.ID = "10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002", "10000000-0000-4000-8000-000000000003", "10000000-0000-4000-8000-000000000004"
	manager := f.actor(0, "manager")
	initial, err := f.store.PublishManager(manager, f.team, testPublication("consolidation-winner", 0, topic.Change{Record: winner}))
	require.NoError(t, err)
	created, err := f.store.PublishAutomatic(ctx, f.team, testPublication("consolidation-loser", initial.Revision, topic.Change{Record: loser}))
	require.NoError(t, err)
	child.Definition.ParentID = loser.ID
	_, err = f.store.PublishManager(manager, f.team, testPublication("consolidation-child", created.Revision, topic.Change{Record: child}, topic.Change{Record: parent}))
	require.NoError(t, err)
	require.NoError(t, f.admin.Exec(`UPDATE topics SET placement='placed',parent_topic_id=?::uuid,version=version+1 WHERE team_id=?::uuid AND topic_id=?::uuid`, parent.ID, f.team, winner.ID).Error)
	first := f.organizationEvidence(t, 0, "First storage observation.", nil)
	second := f.organizationEvidence(t, 0, "Second storage observation.", nil)
	survivorOnly := f.organizationEvidence(t, 0, "Survivor-only storage observation.", nil)
	input := assignment.Scope{TeamID: f.team, SpaceID: f.space, Generation: f.generation, OperationID: uuid.NewString()}
	items := []assignment.Publication{
		{EvidenceID: first.ID, Outcome: assignment.Outcome{Text: "First storage observation.", InputHash: testHash("first"), Method: "decision", Matches: []assignment.Match{{ID: winner.ID, Version: 1}, {ID: loser.ID, Version: 1}}}},
		{EvidenceID: second.ID, Outcome: assignment.Outcome{Text: "Second storage observation.", InputHash: testHash("second"), Method: "decision", Matches: []assignment.Match{{ID: loser.ID, Version: 1}}}},
		{EvidenceID: survivorOnly.ID, Outcome: assignment.Outcome{Text: "Survivor-only storage observation.", InputHash: testHash("survivor"), Method: "decision", Matches: []assignment.Match{{ID: winner.ID, Version: 1}}}},
	}
	require.NoError(t, f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error { return f.store.PublishAssignmentsTx(ctx, tx, input, items) }))
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	revalidationDiscover(t, f, window)
	require.NoError(t, f.admin.Exec(`UPDATE topic_maintenance_sources SET status='organized' WHERE team_id=?::uuid AND source_id=?`, f.team, survivorOnly.ID).Error)
	priorQueue := revalidationQueue(t, f, survivorOnly)
	acceptedID := topic.OrganizationRecordID(f.team, topic.AssignmentKind, topic.SourceKey(first)+":"+winner.ID)
	before, err := f.store.GetRecord(manager, f.team, acceptedID, 0)
	require.NoError(t, err)
	require.True(t, before.Current)

	pairs, claim := consolidationFixtureClaim(t, f)
	var selected topic.TopicConsolidationPair
	for _, pair := range pairs {
		if pair.Left.ID == winner.ID && pair.Right.ID == loser.ID {
			selected = pair
		}
	}
	require.NotEmpty(t, selected.Left.ID)
	// A failed assignment stays held until its membership set changes.
	require.NoError(t, f.admin.Exec(`UPDATE topic_maintenance_sources SET status='failed',
        failure_dependencies=`+assignmentDependencies+`,assignment_support=`+assignmentSupport+`
        WHERE team_id=?::uuid AND source_id=?`, f.team, first.ID).Error)
	discoverFailed := func() {
		require.NoError(t, f.store.withScope(ctx, f.team, false, func(tx *gorm.DB, fence scope) error {
			_, err := knownMaintenanceSources(tx, fence, []topic.SourceHandle{first})
			return err
		}))
	}
	discoverFailed()
	require.Equal(t, "failed", revalidationQueue(t, f, first).Status)
	merged, err := f.store.CompleteTopicConsolidationPair(ctx, *claim, selected, true)
	require.NoError(t, err)
	require.Equal(t, winner.ID, merged.SurvivorID)
	require.Equal(t, loser.ID, merged.RetiredID)
	require.Equal(t, 1, merged.MovedMemberships)
	require.Equal(t, 2, merged.RetiredMemberships)
	require.Equal(t, 1, merged.ReparentedChildren)
	claim.SettleConsolidationSeeds = true
	require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, topic.OrganizationResult{}, "", time.Now()))
	var survivorMarkers int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_markers WHERE team_id=?::uuid AND anchor_kind='topic_record_heads' AND anchor_id=?`, f.team, winner.ID).Row().Scan(&survivorMarkers))
	require.Zero(t, survivorMarkers)
	revalidationDiscover(t, f, window)
	discoverFailed()
	require.Equal(t, "pending", revalidationQueue(t, f, first).Status)
	// Rebuild from transferable outcomes and membership revisions alone.
	// One member moved and another already belonged to the survivor.
	for i, source := range []topic.SourceHandle{first, second} {
		candidates, err := f.store.ReadAssignmentCandidates(manager, input, assignment.Slice{EvidenceID: source.ID, SourceFingerprint: revalidationQueue(t, f, source).Fingerprint, PriorInputHash: items[i].Outcome.InputHash, Text: items[i].Outcome.Text})
		require.NoError(t, err)
		require.True(t, candidates.Current)
		require.False(t, candidates.NeedsRepair)
	}
	require.Equal(t, priorQueue, revalidationQueue(t, f, survivorOnly), "alias enrichment must not requeue survivor members after markers drain")
	after, err := f.store.GetRecord(manager, f.team, acceptedID, 0)
	require.NoError(t, err)
	require.True(t, after.Current)
	require.Equal(t, before.Version, after.Version)
	childView, err := f.store.GetRecord(manager, f.team, child.ID, 0)
	require.NoError(t, err)
	require.Equal(t, winner.ID, childView.Definition.ParentID)
	winnerView, err := f.store.GetRecord(manager, f.team, winner.ID, 0)
	require.NoError(t, err)
	require.Equal(t, "placed", winnerView.CommunityPlacement)
	require.Equal(t, parent.ID, winnerView.CommunityParentID)
	var count int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_memberships WHERE team_id=?::uuid AND topic_id=?::uuid AND NOT retired`, f.team, winner.ID).Row().Scan(&count))
	require.Equal(t, 3, count)

	for _, change := range []string{"material revision", "changed occurrence", "withdrawn source", "endpoint changed during repair"} {
		t.Run(change, func(t *testing.T) { testConsolidationStaleMembership(t, change) })
	}
}

func testConsolidationStaleMembership(t *testing.T, change string) {
	f := newOrganizationFixture(t)
	ctx := context.Background()
	_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
	require.NoError(t, err)
	winner, loser := testTopic("stale-winner"), testTopic("stale-loser")
	winner.ID, loser.ID = "10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002"
	initial, err := f.store.PublishManager(f.actor(0, "manager"), f.team, testPublication("stale-winner", 0, topic.Change{Record: winner}))
	require.NoError(t, err)
	_, err = f.store.PublishAutomatic(ctx, f.team, testPublication("stale-loser", initial.Revision, topic.Change{Record: loser}))
	require.NoError(t, err)
	stale := f.organizationEvidence(t, 0, "Stale loser membership.", nil)
	overlap := f.organizationEvidence(t, 1, "Independent survivor membership.", nil)
	input := assignment.Scope{TeamID: f.team, SpaceID: f.space, Generation: f.generation, OperationID: uuid.NewString()}
	items := []assignment.Publication{
		{EvidenceID: stale.ID, Outcome: assignment.Outcome{Text: "Stale loser membership.", Method: "decision", InputHash: testHash("stale loser"), Matches: []assignment.Match{{ID: loser.ID, Version: 1}}}},
		{EvidenceID: overlap.ID, Outcome: assignment.Outcome{Text: "Independent survivor membership.", Method: "decision", InputHash: testHash("overlap"), Matches: []assignment.Match{{ID: winner.ID, Version: 1}, {ID: loser.ID, Version: 1}}}},
	}
	require.NoError(t, f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error { return f.store.PublishAssignmentsTx(ctx, tx, input, items) }))
	if change == "material revision" {
		loser.Definition.Description = "A materially different subject."
		catalog, readErr := f.store.ListRecords(ctx, f.team, "", "", 1)
		require.NoError(t, readErr)
		_, err = f.store.PublishAutomatic(ctx, f.team, testPublication("material-loser", catalog.Revision, topic.Change{Record: loser, ExpectedVersion: 1}))
	} else if change == "changed occurrence" || change == "endpoint changed during repair" {
		err = f.rls.WithSystemTx(ctx, f.admin, func(tx *gorm.DB) error { return appendMaintenanceOccurrence(tx, f, stale) })
	} else {
		_, err = f.knowledge.RetractEvidence(f.actor(0, "member"), knowledge.RetractEvidenceInput{TeamID: f.team, OwnerProfileID: f.owners[0], EvidenceIDs: []string{stale.ID}, Reason: "Withdraw source", IdempotencyKey: uuid.NewString(), RequestHash: testHash("withdraw stale")})
	}
	require.NoError(t, err)
	pairs, claim := consolidationFixtureClaim(t, f)
	require.Len(t, pairs, 1)
	merged, err := f.store.CompleteTopicConsolidationPair(ctx, *claim, pairs[0], true)
	needsRepair := change != "withdrawn source"
	require.NoError(t, err)
	if needsRepair {
		require.True(t, merged.ReassessmentRequired)
		require.Contains(t, merged.Dependencies, stale.ID)
		pending, err := f.store.ListTopicWork(ctx, "consolidation", claim.RunID, "", 0, 1)
		require.NoError(t, err)
		require.Len(t, pending.Items, 1)
		require.Equal(t, "waiting", pending.Items[0].State)
	}
	require.Equal(t, 0, merged.MovedMemberships)
	claim.SettleConsolidationSeeds = !needsRepair
	require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, topic.OrganizationResult{}, "", time.Now()))
	if change == "endpoint changed during repair" {
		winner.Definition.Description = "New subject for this endpoint."
		revalidationPublish(t, f, topic.Change{Record: winner, ExpectedVersion: 1})
		waiting, err := f.store.ListTopicWork(ctx, "consolidation", "", "waiting", 0, 10)
		require.NoError(t, err)
		require.Empty(t, waiting.Items)
		fresh, updated := consolidationFixtureClaim(t, f)
		require.Len(t, fresh, 1)
		require.False(t, fresh[0].Resume)
		require.EqualValues(t, 2, fresh[0].Left.Version)
		require.Equal(t, loser.ID, fresh[0].Right.ID)
		_, err = f.store.CompleteTopicConsolidationPair(ctx, *updated, fresh[0], false)
		require.NoError(t, err)
		updated.SettleConsolidationSeeds = true
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *updated, topic.OrganizationResult{}, "", time.Now()))
		original, err := f.store.GetRecord(ctx, f.team, loser.ID, 0)
		require.NoError(t, err)
		require.False(t, original.Retired)
		return
	}
	var staleWinner, survivorVersion int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_memberships WHERE team_id=?::uuid AND topic_id=?::uuid AND evidence_id=?::uuid AND NOT retired`, f.team, winner.ID, stale.ID).Row().Scan(&staleWinner))
	require.Zero(t, staleWinner)
	require.NoError(t, f.admin.Raw(`SELECT version FROM topic_memberships WHERE team_id=?::uuid AND topic_id=?::uuid AND evidence_id=?::uuid AND NOT retired`, f.team, winner.ID, overlap.ID).Row().Scan(&survivorVersion))
	require.Equal(t, 1, survivorVersion)
	var status string
	var forced bool
	require.NoError(t, f.admin.Raw(`SELECT status,force_reassessment FROM topic_maintenance_sources WHERE team_id=?::uuid AND source_id=?`, f.team, stale.ID).Row().Scan(&status, &forced))
	if needsRepair {
		require.Equal(t, "pending", status)
		require.True(t, forced)
		var recorded bool
		require.NoError(t, f.admin.Raw(`SELECT EXISTS(SELECT 1 FROM topic_consolidation_assessments WHERE team_id=?::uuid AND left_topic_id=?::uuid AND right_topic_id=?::uuid)`, f.team, pairs[0].Left.ID, pairs[0].Right.ID).Row().Scan(&recorded))
		require.False(t, recorded, "a deferred pair must be considered again after reassessment")
		var loserRetired bool
		require.NoError(t, f.admin.Raw(`SELECT retired FROM topics WHERE team_id=?::uuid AND topic_id=?::uuid`, f.team, loser.ID).Row().Scan(&loserRetired))
		require.False(t, loserRetired, "the original membership must remain available for forced reassessment")
		if change == "changed occurrence" {
			// Fail the actual forced reassessment. Discovery and ordinary turns may
			// neither release this dependency nor assess the held pair again.
			config := maintenanceSettings(t, f)
			broken := true
			service, calls := maintenanceServiceFixture(t, f, config, func(request assignmentTestRequest, response *assignmentTestAnswer) {
				if broken && request.Evidence == "Stale loser membership." {
					response.Matches = nil
				}
			})
			for range 10 {
				_, err = service.RunTurn(ctx)
				if err != nil {
					break
				}
			}
			require.Error(t, err)
			drainMaintenance(t, service)
			failed, err := f.store.ListTopicWork(ctx, "assignment", "", "failed", 0, 10)
			require.NoError(t, err)
			require.Len(t, failed.Items, 1)
			require.Equal(t, stale.ID, failed.Items[0].ID)
			before := calls()
			for range 2 {
				revalidationRefresh(t, f, stale)
				drainMaintenance(t, service)
				waiting, err := f.store.ListTopicWork(ctx, "consolidation", "", "waiting", 0, 10)
				require.NoError(t, err)
				require.Len(t, waiting.Items, 1)
				require.Equal(t, failed.Items[0].RunID, waiting.Items[0].DependencyRun)
			}
			require.Equal(t, before, calls())
			broken = false
			_, err = f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "retry", OperationKey: uuid.NewString(), RetryRunID: failed.Items[0].RunID, MaxBatches: 1}, time.Now(), nil)
			require.NoError(t, err)
			drainMaintenance(t, service)
			require.EqualValues(t, before+1, calls())
		}
		var reassessed []assignment.Publication
		loserVersion := int64(1)
		if change == "material revision" {
			loserVersion = 2
		}
		for _, item := range items {
			handle := topic.SourceHandle{Kind: topic.EvidenceSource, ID: item.EvidenceID, Version: 1}
			sources, err := f.store.ReadSources(ctx, f.team, []topic.SourceHandle{handle})
			require.NoError(t, err)
			fingerprint, err := topic.SourceFingerprint(sources[0])
			require.NoError(t, err)
			reassessed = append(reassessed, assignment.Publication{EvidenceID: item.EvidenceID, ExpectedFingerprint: fingerprint,
				Outcome: assignment.Outcome{Text: item.Outcome.Text, Method: "decision", InputHash: testHash("reassessed:" + item.EvidenceID), Reviewed: []assignment.Topic{{ID: loser.ID, Version: loserVersion}}}})
		}
		input.OperationID = uuid.NewString()
		require.NoError(t, f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error { return f.store.PublishAssignmentsTx(ctx, tx, input, reassessed) }))
		report, err := f.store.MaintenanceStatus(ctx, time.Now())
		require.NoError(t, err)
		require.Zero(t, report.Work.WaitingPairs)
		require.EqualValues(t, 1, report.Work.ReadyPairs)
		pending, err := f.store.ListTopicWork(ctx, "consolidation", "", "pending", 0, 10)
		require.NoError(t, err)
		var ready int
		for _, item := range pending.Items {
			if item.Reason == "pending_publication" {
				ready++
				require.Empty(t, item.Dependency)
				require.NotEmpty(t, item.Blocker)
			}
		}
		require.Equal(t, 1, ready)
		turn, err := f.store.ClaimMaintenanceTurn(topic.WithConsolidationStage(ctx), claim.WindowID, time.Now(), 3*time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
		pairs, retry, err := f.store.ClaimTopicConsolidation(ctx, *turn, claim.WindowID, time.Now())
		require.NoError(t, err)
		require.NotNil(t, retry)
		require.Len(t, pairs, 1)
		require.True(t, pairs[0].Resume)
		require.InDelta(t, 1, pairs[0].Similarity, 0.00001)
		if change == "material revision" {
			expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
			_, err = f.store.CompleteTopicConsolidationPair(expired, *retry, pairs[0], true)
			cancel()
			require.ErrorIs(t, err, context.DeadlineExceeded)
			retry.SettleConsolidationSeeds = true
			require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *retry, topic.OrganizationResult{}, "publication_unconfirmed", time.Now()))
			command, err := f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "retry", OperationKey: uuid.NewString(), RetryRunID: retry.RunID, MaxBatches: 1}, time.Now(), nil)
			require.NoError(t, err)
			turn, err = f.store.ClaimMaintenanceTurn(topic.WithConsolidationStage(ctx), claim.WindowID, time.Now(), 3*time.Minute)
			require.NoError(t, err)
			require.NotNil(t, turn)
			pairs, retry, err = f.store.ClaimTopicConsolidation(ctx, *turn, claim.WindowID, time.Now())
			require.NoError(t, err)
			require.NotNil(t, retry)
			require.Equal(t, command.ID, retry.RunID)
			require.Len(t, pairs, 1)
			require.True(t, pairs[0].Resume, "retry should publish the validated proposal locally")
		}
		merged, err = f.store.CompleteTopicConsolidationPair(ctx, *retry, pairs[0], true)
		require.NoError(t, err)
		require.Equal(t, loser.ID, merged.RetiredID)
		retry.SettleConsolidationSeeds = true
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *retry, topic.OrganizationResult{}, "", time.Now()))
	} else {
		require.Equal(t, "unavailable", status)
	}
}

func TestTopicConsolidationConcurrentPublishers(t *testing.T) {
	t.Run("one HTTP assessment across two workers and held repair", func(t *testing.T) {
		d := newConsolidationDeferral(t, 2)
		f := d.f
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		started, release := make(chan struct{}), make(chan struct{})
		provider, _, counts := maintenanceHTTPProviders(t, true, func() {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
		var trace bytes.Buffer
		root := observability.NewConsoleWithProtector(observability.LevelTrace, observability.NewCredentialProtector("fixture-http-token"), &trace)
		sink := &dispositionLogSink{}
		require.NoError(t, root.AttachSink(sink))
		settings := maintenanceSettings(t, f)
		worker := func() *topics.MaintenanceService {
			return topics.NewMaintenanceService(topics.MaintenanceDependencies{Repository: f.store, Config: settings, Consolidation: f.store, Decisions: provider, DecisionSettings: interleavingDecisions{}, Logger: root.Slog(),
				Organizer: func(model string, capacity int64, _ assessment.AttemptAccounting) *topics.Service {
					return topics.NewService(nil, assessment.NewProvider(nil, model, maintenanceFixtureLimits(), int(capacity)))
				}})
		}
		first, second := worker(), worker()
		finished := make(chan error, 1)
		go func() { _, err := first.RunTurn(ctx); finished <- err }()
		select {
		case <-started:
		case err := <-finished:
			t.Fatalf("worker ended before dispatch: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		_, err := second.RunTurn(ctx)
		require.NoError(t, err)
		stale := f.organizationEvidence(t, 0, "Stale pair repair.", nil)
		input := assignment.Scope{TeamID: f.team, SpaceID: f.space, Generation: f.generation, OperationID: uuid.NewString()}
		publication := assignment.Publication{EvidenceID: stale.ID, Outcome: assignment.Outcome{Text: "Stale pair repair.", Method: "decision", InputHash: testHash("stale pair"), Matches: []assignment.Match{{ID: d.ids[1], Version: 1}}}}
		require.NoError(t, f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error {
			return f.store.PublishAssignmentsTx(ctx, tx, input, []assignment.Publication{publication})
		}))
		require.NoError(t, f.rls.WithSystemTx(ctx, f.admin, func(tx *gorm.DB) error { return appendMaintenanceOccurrence(tx, f, stale) }))
		close(release)
		require.NoError(t, <-finished)
		sink.mu.Lock()
		records := append([]observability.LogRecord(nil), sink.records...)
		sink.mu.Unlock()
		logged, err := json.Marshal(records)
		require.NoError(t, err)
		for _, log := range []string{trace.String(), string(logged)} {
			require.Contains(t, log, "membership_reassessment_pending")
			require.Contains(t, log, "repair_dependencies")
			require.Contains(t, log, stale.ID)
			for _, id := range d.ids {
				require.Contains(t, log, id)
			}
		}
		repair, calls := maintenanceServiceFixture(t, f, settings, func(_ assignmentTestRequest, answer *assignmentTestAnswer) { answer.Matches = nil })
		for range 10 {
			_, err = repair.RunTurn(ctx)
			if err != nil {
				break
			}
		}
		require.Error(t, err)
		require.Positive(t, calls())
		before := calls()
		drainMaintenance(t, repair)
		require.Equal(t, before, calls())
		for range 3 {
			_, err = second.RunTurn(ctx)
			require.NoError(t, err)
		}
		held, err := f.store.ListTopicWork(ctx, "consolidation", "", "waiting", 0, 10)
		require.NoError(t, err)
		require.Len(t, held.Items, 1)
		require.Equal(t, stale.ID, held.Items[0].Dependency)
		require.NotEmpty(t, held.Items[0].DependencyRun)
		require.EqualValues(t, 1, counts.requests.Load())
		require.EqualValues(t, 1, counts.questions.Load())
	})

	t.Run("dispatched loss consumes only retry slot", func(t *testing.T) {
		ctx := topic.WithConsolidationStage(t.Context())
		d := newConsolidationDeferral(t, 3)
		store := d.f.store
		claimPairs := func() *topic.MaintenanceClaim {
			turn, err := store.ClaimMaintenanceTurn(ctx, d.window.ID, time.Now(), time.Minute)
			require.NoError(t, err)
			require.NotNil(t, turn)
			_, claim, err := store.ClaimTopicConsolidation(ctx, *turn, d.window.ID, time.Now())
			require.NoError(t, err)
			require.NotNil(t, claim)
			return claim
		}
		first := claimPairs()
		require.GreaterOrEqual(t, len(first.Subjects), 2)
		first.SettleConsolidationSeeds = true
		require.NoError(t, store.CompleteMaintenanceBatch(ctx, *first, topic.OrganizationResult{}, "request_invalid", time.Now()))
		retry, err := store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "retry", OperationKey: uuid.NewString(), RetryRunID: first.RunID, MaxBatches: 1}, time.Now(), nil)
		require.NoError(t, err)
		selected := claimPairs()
		require.Equal(t, retry.ID, selected.RunID)
		require.Len(t, selected.Subjects, 1)
		pair := selected.Subjects[0]
		selected.Participants = []string{pair.ID + ":" + pair.Peer}
		checkCancel := func(expected string) {
			id, at := uuid.NewString(), time.Now()
			require.NoError(t, store.AdmitMaintenanceAttempt(ctx, *selected, id, 1, 100, 100, at))
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			require.NoError(t, store.CancelMaintenanceAdmission(canceled, *selected, id, 1, at))
			var dispatch string
			require.NoError(t, d.f.admin.Raw(`SELECT dispatch FROM topic_maintenance_work WHERE batch_id=?::uuid`, selected.ID).Row().Scan(&dispatch))
			require.Equal(t, expected, dispatch)
		}
		checkCancel("none")
		require.NoError(t, store.AdmitMaintenanceAttempt(ctx, *selected, uuid.NewString(), 1, 100, 100, time.Now()))
		checkCancel("attempted")
		require.NoError(t, store.expireOverdueMaintenanceBatches(ctx, selected.LeaseUntil.Add(selected.AttemptLease+time.Second)))
		turn, err := store.ClaimMaintenanceTurn(ctx, d.window.ID, time.Now(), time.Minute)
		require.NoError(t, err)
		if turn != nil {
			require.NotEqual(t, retry.ID, turn.RunID)
			require.NoError(t, store.ReleaseMaintenanceTurn(ctx, *turn))
		}
		var status string
		require.NoError(t, d.f.admin.Raw(`SELECT status FROM topic_maintenance_runs WHERE run_id=?::uuid`, retry.ID).Row().Scan(&status))
		require.Equal(t, "incomplete", status)
		remaining, err := store.ListTopicWork(ctx, "consolidation", first.RunID, "failed", 0, 20)
		require.NoError(t, err)
		require.Len(t, remaining.Items, len(first.Subjects)-1)
		// Simulate a manager edit between pendingPair and batch admission.
		again, err := store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "retry", OperationKey: uuid.NewString(), RetryRunID: first.RunID, MaxBatches: 1}, time.Now(), nil)
		require.NoError(t, err)
		turn, err = store.ClaimMaintenanceTurn(ctx, again.WindowID, time.Now(), time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
		require.Equal(t, again.ID, turn.RunID)
		var pairs []topic.TopicConsolidationPair
		require.NoError(t, store.withScope(ctx, d.f.team, true, func(tx *gorm.DB, _ scope) error {
			var e error
			pairs, e = pendingPair(tx, *turn)
			return e
		}))
		require.Len(t, pairs, 1)
		p := pairs[0]
		view, err := store.GetRecord(d.f.actor(0, "manager"), d.f.team, p.Right.ID, 0)
		require.NoError(t, err)
		view.Definition.Description = "Edited before admission"
		revalidationPublish(t, d.f, topic.Change{Record: view.Record, ExpectedVersion: p.Right.Version})
		stale := &topic.MaintenanceClaim{ID: uuid.NewString(), Kind: "consolidation", WindowID: again.WindowID, TeamID: turn.TeamID, SpaceID: turn.SpaceID, Generation: turn.Generation, LeaseToken: turn.LeaseToken, LeaseUntil: turn.LeaseUntil, Sources: []topic.SourceHandle{}, Revisions: map[string]int64{}, Subjects: []topic.MaintenanceSubject{{ID: p.Left.ID, Version: p.Left.Version, Peer: p.Right.ID, PeerVersion: p.Right.Version, Contract: p.EmbeddingContractID}}}
		admitted, err := store.admitMaintenanceBatch(ctx, *turn, stale, nil, time.Now())
		require.ErrorIs(t, err, topic.ErrSourceStale)
		require.Nil(t, admitted)
		require.NoError(t, store.ReleaseMaintenanceTurn(ctx, *turn))
	})

	t.Run("rollback before dispatch preserves discoverable pair", func(t *testing.T) {
		ctx := t.Context()
		d := newConsolidationDeferral(t, 2)
		store := d.f.store
		turn, err := store.ClaimMaintenanceTurn(topic.WithConsolidationStage(ctx), d.window.ID, time.Now(), time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
		pairs, claim, err := store.ClaimTopicConsolidation(ctx, *turn, d.window.ID, time.Now())
		require.NoError(t, err)
		require.NotNil(t, claim)
		require.Len(t, pairs, 1)
		claim.SettleConsolidationSeeds = true
		rollback := errors.New("interrupt before commit")
		err = store.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
			phase := ""
			if err := completeMaintenanceBatch(tx, *claim, topic.OrganizationResult{}, "request_invalid", time.Now(), &phase); err != nil {
				return err
			}
			return rollback
		})
		require.ErrorIs(t, err, rollback)
		require.NoError(t, store.expireOverdueMaintenanceBatches(ctx, claim.LeaseUntil.Add(time.Second)))
		var pending int
		require.NoError(t, d.f.admin.Raw(`SELECT count(*) FROM topic_embeddings WHERE team_id=?::uuid AND consolidation_pending AND consolidation_batch_id IS NULL`, d.f.team).Row().Scan(&pending))
		require.Positive(t, pending)
	})

	for _, writer := range []string{"remember", "manager"} {
		t.Run(writer, func(t *testing.T) {
			f := newOrganizationFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			managerCtx, cancelManager := context.WithTimeout(f.actor(0, "manager"), 20*time.Second)
			defer cancelManager()
			_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
			require.NoError(t, err)
			winner, loser := testTopic("race-winner"), testTopic("race-loser")
			winner.ID, loser.ID = "10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002"
			initial, err := f.store.PublishManager(f.actor(0, "manager"), f.team, testPublication("race-winner", 0, topic.Change{Record: winner}))
			require.NoError(t, err)
			_, err = f.store.PublishAutomatic(ctx, f.team, testPublication("race-loser", initial.Revision, topic.Change{Record: loser}))
			require.NoError(t, err)
			source := f.organizationEvidence(t, 0, "Concurrent storage observation.", nil)
			pairs, claim := consolidationFixtureClaim(t, f)
			require.Len(t, pairs, 1)
			duplicate := *claim
			duplicate.ID = uuid.NewString()
			require.ErrorIs(t, f.store.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
				return reserveWork(tx, topic.MaintenanceTurn{}, &duplicate)
			}), topic.ErrSourceStale, "a second seed cannot reserve an already active pair")
			start := make(chan struct{})
			merged := make(chan error, 1)
			published := make(chan error, 1)
			go func() {
				<-start
				_, err := f.store.CompleteTopicConsolidationPair(ctx, *claim, pairs[0], true)
				merged <- err
			}()
			go func() {
				<-start
				if writer == "manager" {
					definition := *loser.Definition
					definition.Description = "Manager changed the candidate during consolidation."
					_, err := managementService(f).SaveEdits(managerCtx, topic.SaveEditsInput{OperationKey: uuid.NewString(), Reason: "Race manager save with consolidation", Edits: []topic.ManagementEdit{{Action: "define", RecordID: loser.ID, ExpectedVersion: 1, Kind: topic.Topic, Definition: &definition}}})
					published <- err
					return
				}
				scope := assignment.Scope{TeamID: f.team, SpaceID: f.space, Generation: f.generation, OperationID: uuid.NewString()}
				item := assignment.Publication{EvidenceID: source.ID, Outcome: assignment.Outcome{Text: "Concurrent storage observation.", Method: "decision", InputHash: testHash("race"), Matches: []assignment.Match{{ID: loser.ID, Version: 1}}}}
				published <- f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error {
					return f.store.PublishAssignmentsTx(ctx, tx, scope, []assignment.Publication{item})
				})
			}()
			close(start)
			mergeErr, publishErr := <-merged, <-published
			require.NoError(t, ctx.Err(), "concurrent production calls must not deadlock")
			require.NoError(t, managerCtx.Err(), "concurrent manager save must not deadlock")
			if writer == "manager" {
				require.True(t, (mergeErr == nil && errors.Is(publishErr, topic.ErrNotFound)) || (publishErr == nil && errors.Is(mergeErr, topic.ErrSourceStale)), "merge=%v save=%v", mergeErr, publishErr)
			} else {
				require.NoError(t, mergeErr)
				require.True(t, publishErr == nil || errors.Is(publishErr, assignment.ErrStale), "publication=%v", publishErr)
			}
			var phantom int
			require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_memberships AS member JOIN topics AS target USING(team_id,shared_space_id,space_generation,topic_id) WHERE member.team_id=?::uuid AND NOT member.retired AND target.retired`, f.team).Row().Scan(&phantom))
			require.Zero(t, phantom)
			if writer == "remember" && publishErr == nil {
				var moved int
				require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_memberships WHERE team_id=?::uuid AND evidence_id=?::uuid AND topic_id=?::uuid AND NOT retired`, f.team, source.ID, winner.ID).Row().Scan(&moved))
				require.Equal(t, 1, moved)
			}
			claim.SettleConsolidationSeeds = mergeErr == nil
			require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, topic.OrganizationResult{}, "", time.Now()))
		})
	}
}

func consolidationFixtureClaim(t *testing.T, f *ontologyFixture) ([]topic.TopicConsolidationPair, *topic.MaintenanceClaim) {
	t.Helper()
	ctx := context.Background()
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	embedFixtureTopics(t, f, window)
	turn, err := f.store.ClaimMaintenanceTurn(topic.WithConsolidationStage(ctx), window.ID, time.Now(), 3*time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	pairs, claim, err := f.store.ClaimTopicConsolidation(ctx, *turn, window.ID, time.Now())
	require.NoError(t, err)
	require.NotNil(t, claim)
	return pairs, claim
}

// embedFixtureTopics stores an identical vector for every current Topic revision without one.
func embedFixtureTopics(t *testing.T, f *ontologyFixture, window *topic.MaintenanceWindow) {
	t.Helper()
	ctx := context.Background()
	turn, err := f.store.ClaimMaintenanceTurn(topic.WithTopicEmbeddingStage(ctx), window.ID, time.Now(), 3*time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	batch, err := f.store.ReadTopicEmbeddingBatch(ctx, *turn)
	require.NoError(t, err)
	require.NotEmpty(t, batch.Topics)
	vectors := semantic.Result{Fence: batch.Fence, Model: batch.Fence.Model}
	for _, candidate := range batch.Topics {
		vectors.Embeddings = append(vectors.Embeddings, semantic.Embedding{DocumentHash: fmt.Sprintf("%s@%d", candidate.ID, candidate.Version), Vector: []float32{1, 0, 0}})
	}
	_, err = f.store.CompleteTopicEmbeddingBatch(ctx, *turn, *batch, vectors)
	require.NoError(t, err)
	require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn))
}

// consolidationDecisionStub answers pair equivalence by pair reference and can act while deciding.
type consolidationDecisionStub struct {
	equivalent map[string]bool
	during     func() error
}

func (s *consolidationDecisionStub) DecisionRuntimeConfig(context.Context) (domain.DecisionRuntimeConfig, error) {
	return domain.DecisionRuntimeConfig{Revision: "consolidation-deferral", Effective: domain.DecisionTasks{TopicAssignment: true}}, nil
}

func (s *consolidationDecisionStub) Decide(_ context.Context, request modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
	if s.during != nil {
		if err := s.during(); err != nil {
			return modelprovider.DecisionResult{}, err
		}
	}
	answers := make(map[string]modelprovider.DecisionAnswer, len(request.Groups))
	for _, group := range request.Groups {
		probability := 0.01
		if s.equivalent[group.Reference] {
			probability = 0.99
		}
		answers[group.Questions[0].Name] = modelprovider.DecisionAnswer{Type: modelprovider.DecisionPredicate, Probability: &probability}
	}
	return modelprovider.DecisionResult{Answers: answers}, nil
}

type consolidationDeferral struct {
	f         *ontologyFixture
	ids       []string
	window    *topic.MaintenanceWindow
	decisions *consolidationDecisionStub
	service   *topics.MaintenanceService
}

// newConsolidationDeferral publishes Topics with ascending IDs and identical vectors, so pair order
// follows the IDs and the two lowest IDs are the seeds. The first Topic is manager-authored, so the
// survivor policy keeps it. The service runs only the consolidation stage against the real store.
func newConsolidationDeferral(t *testing.T, count int, equivalent ...[2]int) *consolidationDeferral {
	t.Helper()
	f := newOrganizationFixture(t)
	ctx := context.Background()
	_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
	require.NoError(t, err)
	records := make([]topic.Record, count)
	ids := make([]string, count)
	for i := range records {
		records[i] = testTopic(fmt.Sprintf("deferral-%d", i))
		records[i].ID = fmt.Sprintf("10000000-0000-4000-8000-%012d", i+1)
		ids[i] = records[i].ID
	}
	initial, err := f.store.PublishManager(f.actor(0, "manager"), f.team, testPublication("deferral-survivor", 0, topic.Change{Record: records[0]}))
	require.NoError(t, err)
	changes := make([]topic.Change, 0, count-1)
	for _, record := range records[1:] {
		changes = append(changes, topic.Change{Record: record})
	}
	_, err = f.store.PublishAutomatic(ctx, f.team, testPublication("deferral-candidates", initial.Revision, changes...))
	require.NoError(t, err)
	config := maintenanceSettings(t, f)
	window := maintenanceWindow(t, f, config)
	embedFixtureTopics(t, f, window)
	decisions := &consolidationDecisionStub{equivalent: map[string]bool{}}
	for _, pair := range equivalent {
		decisions.equivalent[ids[pair[0]]+":"+ids[pair[1]]] = true
	}
	limits := maintenanceFixtureLimits()
	service := topics.NewMaintenanceService(topics.MaintenanceDependencies{
		Repository: f.store, Config: config, Consolidation: f.store, Decisions: decisions, DecisionSettings: decisions,
		Organizer: func(model string, capacity int64, _ assessment.AttemptAccounting) *topics.Service {
			return topics.NewService(nil, assessment.NewProvider(nil, model, limits, int(capacity)))
		},
	})
	return &consolidationDeferral{f: f, ids: ids, window: window, decisions: decisions, service: service}
}

func (d *consolidationDeferral) batchOutcome(t *testing.T) (failure, runStatus, runFailure string) {
	t.Helper()
	require.NoError(t, d.f.admin.Raw(`SELECT COALESCE(batch.failure_code,''),run.status,COALESCE(run.failure_code,'')
		FROM topic_maintenance_batches AS batch JOIN topic_maintenance_runs AS run ON run.run_id=batch.run_id
		WHERE batch.team_id=?::uuid AND batch.batch_kind='consolidation'`, d.f.team).Row().Scan(&failure, &runStatus, &runFailure))
	return failure, runStatus, runFailure
}

func (d *consolidationDeferral) assessments(t *testing.T) []string {
	t.Helper()
	var assessed []string
	require.NoError(t, d.f.admin.Raw(`SELECT left_topic_id::text||'@'||left_version||':'||right_topic_id::text||'@'||right_version
		FROM topic_consolidation_assessments WHERE team_id=?::uuid ORDER BY 1`, d.f.team).Scan(&assessed).Error)
	return assessed
}

func TestTopicConsolidationDefersPairsTouchingMergedTopics(t *testing.T) {
	t.Run("503 honors longer provider delay", func(t *testing.T) {
		ctx := t.Context()
		d := newConsolidationDeferral(t, 2)
		limits := maintenanceFixtureLimits()
		service := topics.NewMaintenanceService(topics.MaintenanceDependencies{Repository: d.f.store, Config: maintenanceSettings(t, d.f), Consolidation: d.f.store, Decisions: maintenanceDecisionOutage(t), DecisionSettings: equivalenceBudget(64000), DecisionTimeout: time.Minute,
			Organizer: func(model string, capacity int64, _ assessment.AttemptAccounting) *topics.Service {
				return topics.NewService(nil, assessment.NewProvider(nil, model, limits, int(capacity)))
			}})
		_, err := service.RunTurn(ctx)
		require.Error(t, err)
		page, err := d.f.store.ListTopicWork(ctx, "consolidation", "", "failed", 0, 10)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		item := page.Items[0]
		require.NotNil(t, item.NextAt)
		require.Equal(t, 3*time.Minute, item.NextAt.Sub(*item.UpdatedAt))
		// Finish unrelated discovery and placement before the held pair becomes due.
		other, _ := maintenanceServiceFixture(t, d.f, maintenanceSettings(t, d.f), nil)
		drainMaintenance(t, other)
		require.NoError(t, d.f.admin.Exec(`UPDATE topic_maintenance_work SET next_at=statement_timestamp() WHERE batch_id=?::uuid`, item.BatchID).Error)
		checkCoverage := func(active int64) {
			t.Helper()
			control, err := d.f.store.MaintenanceStatus(ctx, time.Now())
			require.NoError(t, err)
			team, err := d.f.store.TeamTopicStatus(d.f.actor(0, "manager"), d.f.team)
			require.NoError(t, err)
			for _, counts := range []topic.WorkCounts{control.Work, team.Work} {
				require.Zero(t, counts.PendingSeeds)
				require.Equal(t, active, counts.ActivePairs)
				require.Equal(t, active == 0, counts.Complete())
			}
			require.Equal(t, active == 0, team.CoverageComplete)
			require.Equal(t, active == 0, control.CoverageComplete)
		}
		retryCtx := topic.WithConsolidationStage(ctx)
		turn, err := d.f.store.ClaimMaintenanceTurn(retryCtx, d.window.ID, time.Now(), time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
		pairs, claim, err := d.f.store.ClaimTopicConsolidation(retryCtx, *turn, d.window.ID, time.Now())
		require.NoError(t, err)
		require.NotNil(t, claim)
		require.Len(t, pairs, 1)
		checkCoverage(1)
		_, err = d.f.store.CompleteTopicConsolidationPair(ctx, *claim, pairs[0], false)
		require.NoError(t, err)
		claim.SettleConsolidationSeeds = true
		require.NoError(t, d.f.store.CompleteMaintenanceBatch(ctx, *claim, topic.OrganizationResult{}, "", time.Now()))
		checkCoverage(0)
	})

	t.Run("sibling pairs after a merge are deferred", func(t *testing.T) {
		ctx := context.Background()
		d := newConsolidationDeferral(t, 3, [2]int{0, 1})
		f, a, b, c := d.f, d.ids[0], d.ids[1], d.ids[2]
		// Pairs (A,B) merge, (A,C) and (B,C) touch the merged Topics.
		progress, err := d.service.RunTurn(ctx)
		require.True(t, progress)
		require.NoError(t, err)
		failure, runStatus, runFailure := d.batchOutcome(t)
		require.Empty(t, failure)
		require.NotEqual(t, "incomplete", runStatus)
		require.Empty(t, runFailure)
		var retired bool
		require.NoError(t, f.admin.Raw(`SELECT retired FROM topics WHERE team_id=?::uuid AND topic_id=?::uuid`, f.team, b).Row().Scan(&retired))
		require.True(t, retired)
		var retiredEmbeddings int
		require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_embeddings WHERE team_id=?::uuid AND topic_id=?::uuid`, f.team, b).Row().Scan(&retiredEmbeddings))
		require.Zero(t, retiredEmbeddings)
		require.Equal(t, []string{a + "@1:" + b + "@1"}, d.assessments(t), "deferred pairs record no assessment")
		var pending, leased bool
		require.NoError(t, f.admin.Raw(`SELECT consolidation_pending,consolidation_batch_id IS NOT NULL FROM topic_embeddings
			WHERE team_id=?::uuid AND topic_id=?::uuid`, f.team, a).Row().Scan(&pending, &leased))
		require.True(t, pending, "a batch with deferred pairs leaves its seeds pending")
		require.False(t, leased)

		embedFixtureTopics(t, f, d.window)
		turn, err := f.store.ClaimMaintenanceTurn(topic.WithConsolidationStage(ctx), d.window.ID, time.Now(), 3*time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
		pairs, claim, err := f.store.ClaimTopicConsolidation(ctx, *turn, d.window.ID, time.Now())
		require.NoError(t, err)
		require.NotNil(t, claim)
		require.Len(t, pairs, 1, "the re-embedded survivor is paired again")
		require.Equal(t, a, pairs[0].Left.ID)
		require.EqualValues(t, 2, pairs[0].Left.Version)
		require.Equal(t, c, pairs[0].Right.ID)
		require.EqualValues(t, 1, pairs[0].Right.Version)
		claim.SettleConsolidationSeeds = false
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, topic.OrganizationResult{}, "", time.Now()))
	})

	t.Run("external revision still fails the batch", func(t *testing.T) {
		ctx := context.Background()
		d := newConsolidationDeferral(t, 4, [2]int{0, 2})
		f, a, b, c, revised := d.f, d.ids[0], d.ids[1], d.ids[2], d.ids[3]
		// Pairs: (A,B) recorded, (A,C) merged, (A,D) and (B,C) deferred, (B,D) stale from another writer.
		d.decisions.during = func() error {
			view, err := f.store.GetRecord(f.actor(0, "manager"), f.team, revised, 0)
			if err != nil {
				return err
			}
			definition := *view.Definition
			definition.Description = "Revised by a manager while the batch was assessed."
			_, err = managementService(f).SaveEdits(f.actor(0, "manager"), topic.SaveEditsInput{OperationKey: uuid.NewString(), Reason: "Revise a consolidation candidate",
				Edits: []topic.ManagementEdit{{Action: "define", RecordID: revised, ExpectedVersion: view.EditVersion, Kind: topic.Topic, Definition: &definition}}})
			return err
		}
		progress, err := d.service.RunTurn(ctx)
		require.True(t, progress)
		require.ErrorIs(t, err, topic.ErrSourceStale)
		failure, runStatus, _ := d.batchOutcome(t)
		require.Equal(t, "stale_input", failure)
		require.Equal(t, "incomplete", runStatus)
		require.Equal(t, []string{a + "@1:" + b + "@1", a + "@1:" + c + "@1"}, d.assessments(t))
		var version int64
		require.NoError(t, f.admin.Raw(`SELECT definition_version FROM topics WHERE team_id=?::uuid AND topic_id=?::uuid`, f.team, revised).Row().Scan(&version))
		require.EqualValues(t, 2, version, "the external writer revised the stale pair's Topic")
	})
}

func TestTopicConsolidationOverBoundRollsBack(t *testing.T) {
	f := newOrganizationFixture(t)
	ctx := context.Background()
	_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
	require.NoError(t, err)
	winner, loser := testTopic("bounded-winner"), testTopic("bounded-loser")
	winner.ID, loser.ID = "10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002"
	initial, err := f.store.PublishManager(f.actor(0, "manager"), f.team, testPublication("bounded-winner", 0, topic.Change{Record: winner}))
	require.NoError(t, err)
	_, err = f.store.PublishAutomatic(ctx, f.team, testPublication("bounded-loser", initial.Revision, topic.Change{Record: loser}))
	require.NoError(t, err)
	input := assignment.Scope{TeamID: f.team, SpaceID: f.space, Generation: f.generation, OperationID: uuid.NewString()}
	var items []assignment.Publication
	for i := 0; i < 32; i++ {
		text := fmt.Sprintf("Bounded source %d.", i)
		source := f.organizationEvidence(t, 0, text, nil)
		items = append(items, assignment.Publication{EvidenceID: source.ID, Outcome: assignment.Outcome{Text: text, InputHash: testHash(text), Method: "decision", Matches: []assignment.Match{{ID: loser.ID, Version: 1}}}})
	}
	require.NoError(t, f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error { return f.store.PublishAssignmentsTx(ctx, tx, input, items) }))
	pairs, claim := consolidationFixtureClaim(t, f)
	require.Len(t, pairs, 1)
	_, err = f.store.CompleteTopicConsolidationPair(ctx, *claim, pairs[0], true)
	require.ErrorIs(t, err, topic.ErrContextBound)
	var active, retired int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FILTER(WHERE NOT retired),count(*) FILTER(WHERE retired) FROM topic_memberships WHERE team_id=?::uuid AND topic_id=?::uuid`, f.team, loser.ID).Row().Scan(&active, &retired))
	require.Equal(t, 32, active)
	require.Zero(t, retired)
	view, err := f.store.GetRecord(f.actor(0, "manager"), f.team, loser.ID, 0)
	require.NoError(t, err)
	require.False(t, view.Retired)
	claim.SettleConsolidationSeeds = false
	require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, topic.OrganizationResult{}, "context_bound", time.Now()))
}
