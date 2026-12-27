//go:build integration

package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/markhuangai/dense-mem/internal/topics"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
)

func TestCommunityPlacementRecovery(t *testing.T) {
	f := newOntologyFixture(t)
	ctx := t.Context()
	manager := f.actor(0, "manager")
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	first, second := testTopic("database-backups"), testTopic("databases")
	first.Definition.ParentID = second.ID
	_, err := f.store.PublishManager(manager, f.team, testPublication("seed", 0, topic.Change{Record: first}, topic.Change{Record: second}))
	require.NoError(t, err)
	turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), 5*time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	var claim *topic.MaintenanceClaim
	inputs := retryTopic(t, f, func(s *Store) ([]topic.CommunityInput, error) {
		items, batch, err := s.ClaimCommunities(ctx, *turn, window.ID, time.Now())
		claim = batch
		return items, err
	})
	require.Len(t, inputs, 2)
	require.NotNil(t, claim)
	write := func(op func(*Store) error) {
		t.Helper()
		testfixture.AfterInterruptions(t, f.app, func(d *gorm.DB) error { return op(NewStore(d, f.rls)) })
	}
	attempt := uuid.NewString()
	write(func(s *Store) error { return s.AdmitMaintenanceAttempt(ctx, *claim, attempt, 1, 100, 200, time.Now()) })
	write(func(s *Store) error {
		return s.ReconcileMaintenanceAttempt(ctx, *claim, attempt, topic.AssessmentAttempt{Number: 1})
	})
	child, parent := inputs[0], inputs[1]
	if child.Topic.ID != first.ID {
		child, parent = parent, child
	}
	require.Len(t, child.Candidates, 1)
	require.Equal(t, parent.Topic.ID, child.Candidates[0].ID)
	outcome := topic.CommunityOutcome{InputHash: testHash("placement"), Method: "generation", Status: "placed", ParentID: parent.Topic.ID}
	write(func(s *Store) error { return s.CompleteCommunityItem(ctx, *claim, child, outcome, "", time.Now()) })
	write(func(s *Store) error {
		return s.CompleteCommunityItem(ctx, *claim, parent, topic.CommunityOutcome{InputHash: testHash("standalone"), Method: "deterministic", Status: "standalone"}, "", time.Now())
	})
	write(func(s *Store) error {
		return s.CompleteMaintenanceBatch(ctx, *claim, topic.OrganizationResult{}, "", time.Now())
	})
	visible := retryTopic(t, f, func(s *Store) (topic.RecordView, error) {
		return s.GetRecord(f.actor(1, "member"), f.team, child.Topic.ID, 0)
	})
	require.Equal(t, parent.Topic.ID, visible.CommunityParentID)
	require.Equal(t, "placed", visible.CommunityPlacement)
	status := retryTopic(t, f, func(s *Store) (topic.TeamTopicStatus, error) { return s.TeamTopicStatus(manager, f.team) })
	require.Zero(t, status.Communities.Pending)

	// Editing the parent must invalidate the placement. A retry returns the
	// original publication without adding another revision.
	before, err := f.store.GetRecord(manager, f.team, parent.Topic.ID, 0)
	require.NoError(t, err)
	definition := *before.Definition
	definition.Label = "Updated parent"
	edit := managementEdits(topic.ManagementEdit{Action: "define", Kind: topic.Topic, RecordID: before.ID, ExpectedVersion: before.EditVersion, Definition: &definition})
	saved := retryTopic(t, f, func(s *Store) (topic.PublicationResult, error) {
		fixture := *f
		fixture.store = s
		return managementService(&fixture).SaveEdits(manager, edit)
	})
	replay, err := managementService(f).SaveEdits(manager, edit)
	require.NoError(t, err)
	require.True(t, replay.Existing)
	require.Equal(t, saved.ID, replay.ID)
	history := retryTopic(t, f, func(s *Store) (topic.ManagementPublicationPage, error) {
		return s.ListManagementPublications(manager, f.team, 0, 10)
	})
	require.Len(t, history.Publications, 2)
	latest := retryTopic(t, f, func(s *Store) (topic.ManagementPublication, error) {
		return s.GetManagementPublication(manager, f.team, saved.ID)
	})
	require.Len(t, latest.RecordsView, 1)
	require.Equal(t, definition.Label, latest.RecordsView[0].Definition.Label)
	status, err = f.store.TeamTopicStatus(manager, f.team)
	require.NoError(t, err)
	require.EqualValues(t, 2, status.Communities.Pending)
}

// Retry only the repository boundary. Provider work is outside the transaction.
type recoveringOrganization struct {
	*Store
	t       *testing.T
	fixture *ontologyFixture
}

func (r recoveringOrganization) CommitOrganization(ctx context.Context, team string, receipt topic.OrganizationReceipt, input topic.Publication) (topic.OrganizationResult, error) {
	return retryTopic(r.t, r.fixture, func(s *Store) (topic.OrganizationResult, error) {
		return s.CommitOrganization(ctx, team, receipt, input)
	}), nil
}

func (r recoveringOrganization) FindOrganization(ctx context.Context, team string, input topic.OrganizationInput, identity string) (topic.OrganizationResult, bool, error) {
	var found bool
	result := retryTopic(r.t, r.fixture, func(s *Store) (topic.OrganizationResult, error) {
		res, ok, err := s.FindOrganization(ctx, team, input, identity)
		found = ok
		return res, err
	})
	return result, found, nil
}

func TestEvidenceGroupingRecovery(t *testing.T) {
	f := newOrganizationFixture(t)
	ctx := t.Context()
	a := f.organizationEvidence(t, 0, "Atlas stores data in PostgreSQL.", nil)
	b := f.organizationEvidence(t, 1, "PostgreSQL is Atlas's data store.", nil)
	before := f.canonicalSnapshot(t)
	transport, calls := organizationFixtureTransport(t, func(assessment.Item, assessment.Item) bool { return true }, nil, "fixture-model")
	provider := assessment.NewProviderWithAccounting(transport, "fixture-model", assessor.DefaultSemanticAssessmentLimits(), nil, 300000)
	service := topics.NewService(recoveringOrganization{f.store, t, f}, provider)
	input := topic.OrganizationInput{OperationKey: "group", Sources: []topic.SourceHandle{a, b}}
	result, err := service.Organize(ctx, f.team, input)
	require.NoError(t, err)
	require.NotNil(t, result.Publication)
	replay, err := service.Organize(ctx, f.team, input)
	require.NoError(t, err)
	require.True(t, replay.Existing)
	require.Equal(t, result.AssessmentID, replay.AssessmentID)
	require.EqualValues(t, 1, calls.Load())
	require.Equal(t, 1, receiptCount(t, f))
	page := retryTopic(t, f, func(s *Store) (topic.Page, error) { return s.ListRecords(ctx, f.team, topic.EvidenceGroup, "", 20) })
	require.Len(t, page.Records, 1)
	group := page.Records[0].Record
	require.Equal(t, result.AssessmentID, group.Group.AssessmentID)
	require.Len(t, group.Group.Members, 2)
	validate := func(s *Store, rec topic.Record) error {
		return s.withScope(ctx, f.team, true, func(tx *gorm.DB, fence scope) error { return validateAssessmentProvenance(tx, fence, rec) })
	}
	testfixture.AfterInterruptions(t, f.app, func(d *gorm.DB) error { return validate(NewStore(d, f.rls), group) })
	wrong := group
	wrong.ID = uuid.NewString()
	require.ErrorIs(t, validate(f.store, wrong), topic.ErrInvalid)
	wrong = group
	wrong.Sources = append([]topic.SourceDependency(nil), group.Sources...)
	wrong.Sources[0].Fingerprint = testHash("other")
	require.ErrorIs(t, validate(f.store, wrong), topic.ErrSourceStale)
	require.Equal(t, before, f.canonicalSnapshot(t))
}
