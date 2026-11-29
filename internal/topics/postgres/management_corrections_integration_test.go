//go:build integration

package postgres

import (
	"context"
	"sync"
	"testing"

	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	topiccontract "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
)

func TestOntologyManagementPinUnpinRollbackAndHistory(t *testing.T) {
	f := newOntologyFixture(t)
	service := managementService(f)
	ctx := f.actor(0, "manager")
	topic := testTopic("storage")
	_, err := f.store.PublishAutomatic(context.Background(), f.team, testPublication("seed", 0, topiccontract.Change{Record: topic}))
	require.NoError(t, err)
	before := f.canonicalSnapshot(t)
	definition := *topic.Definition
	definition.Label = "Durable storage"
	definition.Description = "Manager-maintained label"
	definition.Aliases = []string{"database platform"}
	edit := topiccontract.ManagementEdit{Action: "define", RecordID: topic.ID, ExpectedVersion: 1, Kind: topiccontract.Topic, Definition: &definition}
	published, err := service.SaveEdits(ctx, managementEdits(edit))
	require.NoError(t, err)
	page, err := service.Records(ctx, topiccontract.OverrideKind, "", 200)
	require.NoError(t, err)
	require.Empty(t, page.Records)
	edit.ExpectedVersion = published.Records[0].Version
	edit.Definition = topic.Definition
	restore := managementEdits(edit)
	restored, err := service.SaveEdits(ctx, restore)
	require.NoError(t, err)
	replayed, err := service.SaveEdits(ctx, restore)
	require.NoError(t, err)
	require.True(t, replayed.Existing)
	require.Equal(t, restored.ID, replayed.ID)
	history, err := service.Publication(ctx, restored.ID)
	require.NoError(t, err)
	require.Len(t, history.RecordsView, 1)
	require.Equal(t, topic.Definition.Label, history.RecordsView[0].Definition.Label)
	page1, err := service.Publications(ctx, 0, 1)
	require.NoError(t, err)
	require.Len(t, page1.Publications, 1)
	require.NotZero(t, page1.NextRevision)
	page2, err := service.Publications(ctx, page1.NextRevision, 200)
	require.NoError(t, err)
	require.Len(t, page2.Publications, 2)
	require.Equal(t, before, f.canonicalSnapshot(t))
}

func TestOntologyManagementPreviewsAreBoundedAndPreserveOtherGroups(t *testing.T) {
	f := newOrganizationFixture(t)
	service := managementService(f)
	ctx := f.actor(0, "manager")
	handles := []topiccontract.SourceHandle{}
	for range 12 {
		handles = append(handles, f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil))
	}
	other := []topiccontract.SourceHandle{f.organizationEvidence(t, 1, "Unrelated uses Redis.", nil), f.organizationEvidence(t, 1, "Unrelated uses Redis.", nil)}
	organizer, calls := organizationFixtureService(t, f, func(assessment.Item, assessment.Item) bool { return true }, nil)
	_, err := organizer.Organize(context.Background(), f.team, topiccontract.OrganizationInput{OperationKey: "group-target", Sources: handles})
	require.NoError(t, err)
	_, err = organizer.Organize(context.Background(), f.team, topiccontract.OrganizationInput{OperationKey: "group-other", Sources: other})
	require.NoError(t, err)
	otherPage, err := f.store.ListRecords(ctx, f.team, topiccontract.EvidenceGroup, "", 200)
	require.NoError(t, err)
	var otherID string
	for _, record := range otherPage.Records {
		for _, member := range record.Group.Members {
			if member.ID == other[0].ID {
				otherID = record.ID
			}
		}
	}
	require.NotEmpty(t, otherID)
	before := f.canonicalSnapshot(t)
	priorCalls := calls.Load()
	_, err = service.SaveEdits(ctx, managementEdits(topiccontract.ManagementEdit{Action: "keep_separate", Members: handles}))
	require.ErrorIs(t, err, topiccontract.ErrInvalid)
	require.Equal(t, priorCalls, calls.Load())
	view, err := service.Record(ctx, otherID, 0)
	require.NoError(t, err)
	require.True(t, view.Current)
	status, err := service.Status(ctx)
	require.NoError(t, err)
	require.Positive(t, status.PendingMarkers)
	require.False(t, status.CoverageComplete)
	topics, err := service.Records(ctx, topiccontract.Topic, "", 200)
	require.NoError(t, err)
	require.Len(t, topics.Records, 1)
	definition := *topics.Records[0].Definition
	definition.Label = "Shared storage topic"
	result, err := service.SaveEdits(ctx, managementEdits(topiccontract.ManagementEdit{Action: "define", RecordID: topics.Records[0].ID, ExpectedVersion: topics.Records[0].EditVersion, Kind: topiccontract.Topic, Definition: &definition}))
	require.NoError(t, err)
	require.Len(t, result.Records, 1)
	view, err = service.Record(ctx, otherID, 0)
	require.NoError(t, err)
	require.True(t, view.Current)
	require.Equal(t, priorCalls, calls.Load())
	require.Equal(t, before, f.canonicalSnapshot(t))
}

func TestOntologyManagementRejectsCyclesAndExplicitReplacementCollisions(t *testing.T) {
	f := newOrganizationFixture(t)
	service := managementService(f)
	ctx := f.actor(0, "manager")
	a, b := testTopic("parent"), testTopic("child")
	b.Definition.ParentID = a.ID
	_, err := f.store.PublishAutomatic(context.Background(), f.team, testPublication("seed", 0, topiccontract.Change{Record: a}, topiccontract.Change{Record: b}))
	require.NoError(t, err)
	a.Definition.ParentID = b.ID
	_, err = service.SaveEdits(ctx, managementEdits(topiccontract.ManagementEdit{Action: "define", RecordID: a.ID, ExpectedVersion: 1, Kind: topiccontract.Topic, Definition: a.Definition}))
	require.ErrorIs(t, err, topiccontract.ErrInvalid)
	_, err = service.SaveEdits(ctx, managementEdits(topiccontract.ManagementEdit{Action: "define", Kind: topiccontract.Topic, Definition: &topiccontract.Definition{Key: "another", Label: "parent"}}))
	require.ErrorIs(t, err, topiccontract.ErrInvalid)
	handle := f.organizationEvidence(t, 1, "Atlas uses PostgreSQL.", nil)
	_, err = service.SaveEdits(ctx, managementEdits(topiccontract.ManagementEdit{Action: "classify", Source: &handle, DefinitionID: b.ID}))
	require.ErrorIs(t, err, topiccontract.ErrInvalid)
	page, err := service.Records(ctx, topiccontract.OverrideKind, "", 200)
	require.NoError(t, err)
	require.Empty(t, page.Records)

}

func TestOntologyManagementCorrectionWhileMaintenanceInFlight(t *testing.T) {
	f := newOrganizationFixture(t)
	manager := managementService(f)
	handles := []topiccontract.SourceHandle{f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil), f.organizationEvidence(t, 1, "Atlas uses PostgreSQL for data.", nil)}
	config := maintenanceSettings(t, f)
	var once sync.Once
	var publicationError error
	worker, calls := maintenanceServiceFixture(t, f, config, func(_ assignmentTestRequest, _ *assignmentTestAnswer) {
		once.Do(func() {
			_, publicationError = manager.SaveEdits(f.actor(0, "manager"), managementEdits(topiccontract.ManagementEdit{Action: "keep_separate", Members: handles}))
		})
	})
	for range 20 {
		_, runErr := worker.RunTurn(context.Background())
		require.NoError(t, runErr)
		if calls() > 0 {
			break
		}
	}
	require.Positive(t, calls())
	require.ErrorIs(t, publicationError, topiccontract.ErrInvalid)
	page, err := manager.Records(f.actor(0, "manager"), topiccontract.OverrideKind, "", 200)
	require.NoError(t, err)
	require.Empty(t, page.Records)
	drafts, err := manager.Drafts(f.actor(0, "manager"), "", 20)
	require.NoError(t, err)
	require.Empty(t, drafts.Drafts)
}
