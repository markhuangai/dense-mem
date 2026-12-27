//go:build integration

package postgres

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	search "github.com/markhuangai/dense-mem/internal/search/maintenance"
	searchpg "github.com/markhuangai/dense-mem/internal/search/postgres"
	semantic "github.com/markhuangai/dense-mem/internal/semanticwrite/contract"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/markhuangai/dense-mem/internal/topics/assignment"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
)

func retryTopic[T any](t *testing.T, f *ontologyFixture, op func(*Store) (T, error)) T {
	t.Helper()
	return testfixture.RetriedResult(t, f.app, func(d *gorm.DB) (T, error) { return op(NewStore(d, f.rls)) })
}

func TestTopicAssignmentRecovery(t *testing.T) {
	f := newOrganizationFixture(t)
	ctx := t.Context()
	config := maintenanceSettings(t, f)
	const text = "Atlas stores backups."
	evidence := f.organizationEvidence(t, 0, text, nil)
	dep := f.source(t, evidence)
	policy, err := config.TopicMaintenanceRuntimeConfig(ctx)
	require.NoError(t, err)
	now := time.Now().UTC()
	window := retryTopic(t, f, func(s *Store) (*topic.MaintenanceWindow, error) { return s.EnsureMaintenanceWindow(ctx, policy, now) })
	require.NotNil(t, window)
	turn := retryTopic(t, f, func(s *Store) (*topic.MaintenanceTurn, error) {
		return s.ClaimMaintenanceTurn(ctx, window.ID, time.Now().UTC(), 5*time.Minute)
	})
	require.NotNil(t, turn)
	testfixture.AfterInterruptions(t, f.app, func(d *gorm.DB) error {
		return NewStore(d, f.rls).discoverMaintenanceError(ctx, *turn, topic.MaintenancePageSize)
	})
	for range 7 {
		require.NoError(t, f.store.discoverMaintenanceError(ctx, *turn, topic.MaintenancePageSize))
	}
	claim := retryTopic(t, f, func(s *Store) (*topic.MaintenanceClaim, error) {
		return s.ClaimMaintenanceBatch(ctx, *turn, window.ID, time.Now().UTC())
	})
	require.NotNil(t, claim)
	require.Equal(t, []topic.SourceHandle{evidence}, claim.Sources)
	publications := func() []assignment.Publication {
		return []assignment.Publication{{EvidenceID: evidence.ID, ExpectedFingerprint: dep.Fingerprint, Outcome: assignment.Outcome{Text: text, Method: "generation", InputHash: testHash(text), Proposals: []assignment.Proposal{{Label: "Backups", Description: "Backup storage", Quote: "backups"}}}}}
	}
	stale := *claim
	stale.Generation++
	_, err = f.store.CommitMaintenanceAssignments(ctx, stale, publications())
	require.ErrorIs(t, err, topic.ErrLeaseLost)
	outcomes := retryTopic(t, f, func(s *Store) ([]topic.OrganizationOutcome, error) {
		return s.CommitMaintenanceAssignments(ctx, *claim, publications())
	})
	require.Len(t, outcomes, 1)
	require.Equal(t, "organized", outcomes[0].Status)
	require.Equal(t, "organized", revalidationQueue(t, f, evidence).Status)
	require.Equal(t, testHash(text), assignmentInputHash(t, f, evidence))
	var memberships int
	require.NoError(t, f.admin.Raw("SELECT count(*) FROM topic_memberships WHERE evidence_id=? AND NOT retired", evidence.ID).Row().Scan(&memberships))
	require.Equal(t, 1, memberships)
	testfixture.AfterInterruptions(t, f.app, func(d *gorm.DB) error { return NewStore(d, f.rls).ReleaseMaintenanceTurn(ctx, *turn) })
	status := retryTopic(t, f, func(s *Store) (topic.MaintenanceStatus, error) { return s.MaintenanceStatus(ctx, time.Now()) })
	require.True(t, status.Enabled)
	require.NotNil(t, status.LatestRun)
	runs := retryTopic(t, f, func(s *Store) (topic.MaintenanceRunPage, error) { return s.ListMaintenanceRuns(ctx, "", 10) })
	require.NotEmpty(t, runs.Runs)
	require.Equal(t, claim.RunID, runs.Runs[0].ID)
}

func TestTopicConsolidationRecovery(t *testing.T) {
	f := newOrganizationFixture(t)
	ctx := t.Context()
	_, err := searchpg.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, search.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
	require.NoError(t, err)
	manager := f.actor(0, "manager")
	winner, loser, child := testTopic("storage"), testTopic("data-storage"), testTopic("backups")
	child.Definition.ParentID = loser.ID
	published := retryTopic(t, f, func(s *Store) (topic.PublicationResult, error) {
		return s.PublishManager(manager, f.team, testPublication("first", 0, topic.Change{Record: winner}))
	})
	// Sequence values consumed by rolled-back publications may leave gaps.
	require.Positive(t, published.Revision)
	second := retryTopic(t, f, func(s *Store) (topic.PublicationResult, error) {
		return s.PublishAutomatic(ctx, f.team, testPublication("second", published.Revision, topic.Change{Record: loser}))
	})
	revalidationPublish(t, f, topic.Change{Record: child})
	history := retryTopic(t, f, func(s *Store) (topic.ManagementPublicationPage, error) {
		return s.ListManagementPublications(manager, f.team, 0, 10)
	})
	require.Len(t, history.Publications, 3)
	item := retryTopic(t, f, func(s *Store) (topic.ManagementPublication, error) {
		return s.GetManagementPublication(manager, f.team, second.ID)
	})
	require.Equal(t, "automatic", item.Origin)
	const text = "This evidence describes storage."
	source := f.organizationEvidence(t, 0, text, nil)
	input := assignment.Scope{TeamID: f.team, SpaceID: f.space, Generation: f.generation, OperationID: uuid.NewString()}
	testfixture.AfterInterruptions(t, f.app, func(db *gorm.DB) error {
		return f.rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			return f.store.PublishAssignmentsTx(ctx, tx, input, []assignment.Publication{{EvidenceID: source.ID, Outcome: assignment.Outcome{Text: text, InputHash: testHash(text), Method: "decision", Matches: []assignment.Match{{ID: loser.ID, Version: 1}}}}})
		})
	})
	// The manager and the maintenance worker must see the same source
	// through their respective read policies, including after a failed read.
	sources := retryTopic(t, f, func(s *Store) (topic.ManagementSourcePage, error) {
		return s.ListManagementSources(manager, f.team, topic.EvidenceSource, "", source.ID, 10)
	})
	require.Len(t, sources.Sources, 1)
	require.Equal(t, text, sources.Sources[0].Text)
	organization := retryTopic(t, f, func(s *Store) (topic.OrganizationContext, error) {
		return s.ReadOrganization(ctx, f.team, []topic.SourceHandle{source})
	})
	require.Len(t, organization.Sources, 1)
	require.Equal(t, source, organization.Sources[0].SourceHandle)
	equivalent := retryTopic(t, f, func(s *Store) (topic.OrganizationContext, error) {
		return s.ReadEquivalence(ctx, f.team, []topic.SourceHandle{source})
	})
	require.Equal(t, organization.Sources, equivalent.Sources)
	heads := retryTopic(t, f, func(s *Store) ([]topic.RecordView, error) { return s.ReadDefinitionHeads(ctx, f.team, child) })
	require.NotEmpty(t, heads)
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	turn, err := f.store.ClaimMaintenanceTurn(topic.WithTopicEmbeddingStage(ctx), window.ID, time.Now(), 5*time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	batch := retryTopic(t, f, func(s *Store) (*topic.TopicEmbeddingBatch, error) { return s.ReadTopicEmbeddingBatch(ctx, *turn) })
	require.Len(t, batch.Topics, 3)
	result := semantic.Result{Fence: batch.Fence, Model: batch.Fence.Model}
	for _, candidate := range batch.Topics {
		result.Embeddings = append(result.Embeddings, semantic.Embedding{DocumentHash: fmt.Sprintf("%s@%d", candidate.ID, candidate.Version), Vector: []float32{1, 0, 0}})
	}
	written := retryTopic(t, f, func(s *Store) (int, error) { return s.CompleteTopicEmbeddingBatch(ctx, *turn, *batch, result) })
	require.Equal(t, 3, written)
	var claim *topic.MaintenanceClaim
	pairs := retryTopic(t, f, func(s *Store) ([]topic.TopicConsolidationPair, error) {
		pairs, c, err := s.ClaimTopicConsolidation(ctx, *turn, window.ID, time.Now())
		claim = c
		return pairs, err
	})
	require.NotNil(t, claim)
	var selected topic.TopicConsolidationPair
	for _, p := range pairs {
		if (p.Left.ID == winner.ID && p.Right.ID == loser.ID) || (p.Left.ID == loser.ID && p.Right.ID == winner.ID) {
			selected = p
		}
	}
	require.NotEmpty(t, selected.Left.ID)
	merged := retryTopic(t, f, func(s *Store) (topic.TopicConsolidationResult, error) {
		return s.CompleteTopicConsolidationPair(ctx, *claim, selected, true)
	})
	require.Equal(t, winner.ID, merged.SurvivorID)
	require.Equal(t, loser.ID, merged.RetiredID)
	require.Equal(t, 1, merged.MovedMemberships)
	require.Equal(t, 1, merged.ReparentedChildren)
	claim.SettleConsolidationSeeds = true
	testfixture.AfterInterruptions(t, f.app, func(d *gorm.DB) error {
		return NewStore(d, f.rls).CompleteMaintenanceBatch(ctx, *claim, topic.OrganizationResult{}, "", time.Now())
	})
	current := retryTopic(t, f, func(s *Store) (topic.RecordView, error) { return s.GetRecord(manager, f.team, child.ID, 0) })
	require.Equal(t, winner.ID, current.Definition.ParentID)
	page := retryTopic(t, f, func(s *Store) (topic.Page, error) { return s.ListRecords(manager, f.team, topic.Topic, "", 10) })
	require.NotEmpty(t, page.Records)
	require.Greater(t, page.Revision, second.Revision)
}
