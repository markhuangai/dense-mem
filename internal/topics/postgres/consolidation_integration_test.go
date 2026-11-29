//go:build integration

package postgres

import (
	"context"
	"errors"
	"fmt"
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
	merged, err := f.store.CompleteTopicConsolidationPair(ctx, *claim, selected, true)
	require.NoError(t, err)
	require.Equal(t, winner.ID, merged.SurvivorID)
	require.Equal(t, loser.ID, merged.RetiredID)
	require.Equal(t, 1, merged.MovedMemberships)
	require.Equal(t, 2, merged.RetiredMemberships)
	require.Equal(t, 1, merged.ReparentedChildren)
	require.NoError(t, f.store.FinishTopicConsolidation(ctx, *claim, true))
	require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, topic.OrganizationResult{}, "", time.Now()))
	var survivorMarkers int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_markers WHERE team_id=?::uuid AND anchor_kind='topic_record_heads' AND anchor_id=?`, f.team, winner.ID).Row().Scan(&survivorMarkers))
	require.Zero(t, survivorMarkers)
	revalidationDiscover(t, f, window)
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

	for _, change := range []string{"material revision", "changed occurrence", "withdrawn source"} {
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
	} else if change == "changed occurrence" {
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
	}
	require.Equal(t, 0, merged.MovedMemberships)
	require.NoError(t, f.store.FinishTopicConsolidation(ctx, *claim, !needsRepair))
	require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, topic.OrganizationResult{}, "", time.Now()))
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
		turn, err := f.store.ClaimMaintenanceTurn(topic.WithConsolidationStage(ctx), claim.WindowID, time.Now(), 3*time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
		pairs, retry, err := f.store.ClaimTopicConsolidation(ctx, *turn, claim.WindowID, time.Now())
		require.NoError(t, err)
		require.NotNil(t, retry)
		require.Len(t, pairs, 1)
		merged, err = f.store.CompleteTopicConsolidationPair(ctx, *retry, pairs[0], true)
		require.NoError(t, err)
		require.Equal(t, loser.ID, merged.RetiredID)
		require.NoError(t, f.store.FinishTopicConsolidation(ctx, *retry, true))
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *retry, topic.OrganizationResult{}, "", time.Now()))
	} else {
		require.Equal(t, "unavailable", status)
	}
}

func TestTopicConsolidationConcurrentPublishers(t *testing.T) {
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
			require.NoError(t, f.store.FinishTopicConsolidation(ctx, *claim, mergeErr == nil))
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
		require.NoError(t, f.store.FinishTopicConsolidation(ctx, *claim, false))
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
	require.NoError(t, f.store.FinishTopicConsolidation(ctx, *claim, false))
	require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, topic.OrganizationResult{}, "context_bound", time.Now()))
}
