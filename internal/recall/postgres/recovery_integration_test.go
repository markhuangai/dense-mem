//go:build integration

package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	conflict "github.com/markhuangai/dense-mem/internal/conflict/postgres"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	recall "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
)

func TestCitedConflictRecovery(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	insertSearchTestContract(t, admin, rls, "citation-retry", 2, "exact", "")
	team := createLedgerTeam(t, admin, rls, "citation-retry")
	owner := createLedgerProfile(t, admin, rls, team, "author")
	space, generation := duplicateTeamSharedSpace(t, admin, rls, team)
	input := citedEvidenceRememberInput(team, owner, "review", "Alice approved the change.", "Alice rejected the change.", space, generation)
	store := func(d *gorm.DB) *recallKnowledgeConflictFixtureStore {
		return newRecallKnowledgeConflictFixtureStore(d, rls)
	}
	plan, err := store(app).PlanRememberEmbeddings(ctx, input)
	require.NoError(t, err)
	result := testfixture.RetriedResult(t, app, func(d *gorm.DB) (*knowledge.SynchronousRememberCommitResult, error) {
		return store(d).CommitRememberWithEmbeddings(ctx, input, rememberTestEmbeddings(plan, false))
	})
	require.Equal(t, "completed", result.Outcome)
	id := conflictIDForTest(t, admin, rls, team)
	query := RecallEvidenceInput{TeamID: team, Query: "approved", Limit: 10, QueryEmbedding: []float32{1, 0}}
	recalled := testfixture.RetriedResult(t, app, func(d *gorm.DB) (*RecallEvidenceResult, error) {
		return newSearchFixtureStore(d, rls).RecallEvidence(ctx, query)
	})
	require.NotEmpty(t, recalled.Results)
	require.Len(t, recalled.EvidenceConflicts, 1)
	require.Equal(t, id, recalled.EvidenceConflicts[0].ConflictID)
	request := EvidenceConflictResolutionInput{TeamID: team, ConflictID: id, ExpectedVersion: 1, Decision: "resolve", Reason: "verified against the original", ActorKind: "control", ActorID: "fixture"}
	resolved := testfixture.RetriedResult(t, app, func(d *gorm.DB) (*EvidenceConflictCaseRecord, error) {
		return store(d).ResolveEvidenceConflict(ctx, request)
	})
	require.Equal(t, "resolved", resolved.Status)
	_, err = store(app).ResolveEvidenceConflict(ctx, request)
	require.Error(t, err)
	detail := testfixture.RetriedResult(t, app, func(d *gorm.DB) (*conflict.EvidenceConflictGetResult, error) {
		return store(d).GetEvidenceConflict(ctx, EvidenceConflictGetInput{TeamID: team, ConflictID: id, EventLimit: 10})
	})
	require.Equal(t, 2, detail.Conflict.Version)
	require.Len(t, detail.Conflict.Events, 2)
	require.Equal(t, "resolved", detail.Conflict.Events[0].Action)
	require.Len(t, detail.Conflict.Events[0].CitationSnapshot, 2)
	require.Equal(t, "opened", detail.Conflict.Events[1].Action)
}

func TestRecallBridgeRecovery(t *testing.T) {
	f := newRecallOntologyFixture(t)
	seed := f.evidence(t, 0, "Launchcode cytomorphism", nil)
	peer := f.evidence(t, 1, "Cytomorphism in the second study", nil)
	third := f.evidence(t, 2, "Independent evidence in the trial", nil)
	def := topic.Record{ID: uuid.NewString(), Kind: topic.Topic, Definition: &topic.Definition{Key: "clinical trial", Label: "Clinical trial"}}
	f.publication(t, def, f.assignment(t, def.ID, seed), f.assignment(t, def.ID, third))
	ctx := f.actor(2, "member")
	store := func(d *gorm.DB) *Store {
		return newSearchFixtureStore(d, f.rls).recall.WithTopics(f.topicStore.NewTopicReader())
	}
	search, err := store(f.app).GetActiveSearchContract(ctx)
	require.NoError(t, err)
	require.NotNil(t, search)
	input := RecallEvidenceInput{TeamID: f.team, SpaceKind: "team_shared", SpaceID: f.space, Query: "Launchcode", Limit: 10, OrganizationEnabled: true, ExpansionEnabled: true}
	bridges := testfixture.RetriedResult(t, f.app, func(d *gorm.DB) ([]recall.EvidenceBridge, error) {
		return store(d).ReadEvidenceBridges(ctx, input, search, []string{seed.ID})
	})
	require.NotEmpty(t, bridges)
	_, err = store(f.app).ReadEvidenceBridges(ctx, input, search, make([]string, maxExpansionSeeds+1))
	require.ErrorContains(t, err, "seed limit")
	hints := testfixture.RetriedResult(t, f.app, func(d *gorm.DB) (recall.RelatedTopicResult, error) {
		return store(d).RelatedEvidenceTopics(ctx, input, []string{seed.ID}, 2)
	})
	require.Len(t, hints.Topics, 1)
	require.Equal(t, def.ID, hints.Topics[0].TopicID)
	require.EqualValues(t, 1, hints.Topics[0].AdditionalEvidenceCount)
	input.TopicIDs = []string{def.ID}
	visible := testfixture.RetriedResult(t, f.app, func(d *gorm.DB) (map[string]RecallEvidenceHit, error) {
		return store(d).HydrateEvidence(ctx, input, search, []string{seed.ID, peer.ID, third.ID})
	})
	require.Contains(t, visible, seed.ID)
	require.Contains(t, visible, third.ID)
	require.NotContains(t, visible, peer.ID)
}
