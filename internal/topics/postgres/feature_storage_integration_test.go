//go:build integration

package postgres

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/assessor"
	audit "github.com/markhuangai/dense-mem/internal/audit/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	topiccontract "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func newHistoricalOntologyFixture(t *testing.T) *ontologyFixture {
	t.Helper()
	return newOntologyFixtureWithInstaller(t, func(db *gorm.DB) {
		require.NoError(t, storage.RunV2Fixture(t.Context(), db, "before-evidence"))
		pool, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, testfixture.InstallLegacyOntologyStorage(t.Context(), pool))
	})
}

type beforeTopicPurge struct {
	access.TeamMemoryPurger
	whileLocked func(*gorm.DB) error
}

func (p beforeTopicPurge) PurgeTeamMemoryTx(ctx context.Context, tx *gorm.DB, team uuid.UUID, begin func() error) error {
	if err := p.whileLocked(tx); err != nil {
		return err
	}
	return p.TeamMemoryPurger.PurgeTeamMemoryTx(ctx, tx, team, begin)
}

func TestFeatureStoragePostgresPreservesOrganizationDraftsAndIsolation(t *testing.T) {
	f := newHistoricalOntologyFixture(t)

	require.NoError(t, storage.RunV2Fixture(t.Context(), f.admin, "evidence"))
	third := &domain.Credential{ID: uuid.New(), TeamID: uuid.MustParse(f.team), Name: "third-owner", KeyHash: "synthetic-third", KeyPrefix: uuid.NewString()[:20], KeySuffix: "test", Scopes: []string{"read", "write"}}
	require.NoError(t, testfixture.CreateLegacyCredential(context.Background(), f.admin, f.rls, third))
	f.credentials = append(f.credentials, third)
	f.owners = append(f.owners, third.ID.String())
	a := f.organizationEvidence(t, 0, "Exact storage Evidence A. café 🧭", nil)
	b := f.organizationEvidence(t, 0, "Exact storage Evidence A. café 🧭", nil)
	otherOwner := f.organizationEvidence(t, 1, "Exact storage Evidence B. 🧭", nil)
	topic := testTopic("feature-storage")
	assignment := func(source topiccontract.SourceHandle) topiccontract.Record {
		return topiccontract.Record{ID: uuid.NewString(), Kind: topiccontract.AssignmentKind, Assignment: &topiccontract.Assignment{Source: source, DefinitionID: topic.ID}, Sources: []topiccontract.SourceDependency{f.source(t, source)}}
	}
	left, right, peer := assignment(a), assignment(b), assignment(otherOwner)
	group := topiccontract.Record{ID: uuid.NewString(), Kind: topiccontract.EvidenceGroup, Group: &topiccontract.Group{Members: []topiccontract.SourceHandle{a, b}}, Sources: []topiccontract.SourceDependency{f.source(t, a), f.source(t, b)}}
	seedHistoricalRecords(t, f, "all-features", topic, left, right, peer, group)
	pin := topiccontract.Record{ID: uuid.NewString(), Kind: topiccontract.OverrideKind, Override: &topiccontract.Override{Action: topiccontract.PinDefinition, TargetID: topic.ID}}
	original := seedHistoricalRecords(t, f, "pin", pin)
	originalReceipt := seedHistoricalAssessment(t, f, a)
	manager := managementService(f)
	input := managementInput(2,
		topiccontract.ManagementEdit{Action: "define", Kind: topiccontract.Topic, Definition: &topiccontract.Definition{Key: "draft-feature", Label: "Exact draft label"}},
		topiccontract.ManagementEdit{Action: "group_together", Members: []topiccontract.SourceHandle{a, b}})
	draft := topiccontract.ManagementDraft{ID: uuid.NewString(), Version: 1, State: "open", BaseRevision: input.ExpectedRevision, Reason: input.Reason, Edits: input.Edits, UpdatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	hash, err := topiccontract.ManagementRequestHash("save", "", input)
	require.NoError(t, err)
	draftTopic := testTopic("draft-feature")
	draftTopic.Definition = input.Edits[0].Definition
	draftGroup := topiccontract.Record{ID: uuid.NewString(), Kind: topiccontract.OverrideKind, Override: &topiccontract.Override{Action: topiccontract.GroupTogether, Members: []topiccontract.SourceHandle{a, b}}}
	seedHistoricalDraftRevision(t, f, f.owners[0], input.OperationKey, hash,
		storedManagementDraft{Draft: draft, Prepared: testPublication(input.OperationKey, input.ExpectedRevision, topiccontract.Change{Record: draftTopic}, topiccontract.Change{Record: draftGroup})})
	before := f.canonicalSnapshot(t)
	var holds string
	require.NoError(t, f.rls.WithSystemTx(context.Background(), f.admin, func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO private_memory_legal_holds(team_id,space_id,reason_code,actor_class) SELECT team_id,id,'feature-storage-fixture','control' FROM memory_spaces WHERE owner_membership_id=?::uuid`, f.credentials[0].MembershipID).Error; err != nil {
			return err
		}
		return tx.Raw(`SELECT COALESCE(jsonb_agg(to_jsonb(row) ORDER BY id)::text,'[]') FROM private_memory_legal_holds row`).Row().Scan(&holds)
	}))
	ids := []string{topic.ID, left.ID, right.ID, peer.ID, group.ID, pin.ID}
	require.NoError(t, storage.RunV2Checkpoint(t.Context(), f.admin))
	readTopics := func() topiccontract.TopicReadResult {
		t.Helper()
		var result topiccontract.TopicReadResult
		ctx := f.actor(2, "member")
		require.NoError(t, f.rls.WithTeamReadOnlyRepeatableTx(ctx, f.app, f.team, func(tx *gorm.DB) error {
			var err error
			result, err = f.store.ReadEvidenceTopics(ctx, tx, f.team, topiccontract.TopicReadInput{TopicIDs: []string{topic.ID}})
			return err
		}))
		return result
	}
	topics := readTopics()
	require.Len(t, topics.Topics, 1)
	require.Equal(t, f.space, topics.SpaceID)
	require.Equal(t, f.generation, topics.Generation)
	require.Empty(t, topics.Rejected)
	require.Equal(t, topic.ID, topics.Topics[0].ID)
	require.Equal(t, original[topic.ID].Version, topics.Topics[0].Version)
	require.Equal(t, topic.Definition.Label, topics.Topics[0].Name)
	require.Equal(t, topic.Definition.Description, topics.Topics[0].Description)
	require.ElementsMatch(t, []string{a.ID, b.ID, otherOwner.ID}, topics.Topics[0].EvidenceIDs)
	require.ElementsMatch(t, []string{left.ID, right.ID, peer.ID}, topics.Topics[0].AssignmentIDs)
	organizer, calls := organizationFixtureServiceWithIdentity(t, f, nil, nil, "historical-fixture-model", assessor.DefaultSemanticAssessmentLimits())
	recalled, err := organizer.Organize(context.Background(), f.team, topiccontract.OrganizationInput{OperationKey: originalReceipt.OperationKey, Sources: []topiccontract.SourceHandle{a}})
	require.NoError(t, err)
	require.True(t, recalled.Existing)
	require.Equal(t, originalReceipt.ID, recalled.AssessmentID)
	require.Equal(t, originalReceipt.Result.Outcomes, recalled.Outcomes)
	require.Zero(t, calls.Load())

	for _, id := range ids {
		actual, err := f.store.GetRecord(f.actor(2, "member"), f.team, id, 0)
		require.NoError(t, err)
		require.Equal(t, original[id], actual.Record)
	}
	actualDraft, err := manager.Draft(f.actor(0, "manager"), draft.ID)
	require.NoError(t, err)
	require.Equal(t, draft, actualDraft)
	replay, err := manager.ReplayDraft(f.actor(0, "manager"), "", "save", input.OperationKey, input)
	require.NoError(t, err)
	require.Equal(t, draft, replay)
	for _, owner := range []int{1, 2} {
		_, err = manager.Draft(f.actor(owner, "manager"), draft.ID)
		require.ErrorIs(t, err, topiccontract.ErrNotFound)
	}
	samples := make([]time.Duration, 20)
	for index := range samples {
		start := time.Now()
		require.Equal(t, topics, readTopics())
		samples[index] = time.Since(start)
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	t.Logf("feature_storage_topic_fixture phase=after samples=20 p50_us=%d p95_us=%d", samples[9].Microseconds(), samples[18].Microseconds())
	current, err := manager.Record(f.actor(0, "manager"), topic.ID, 0)
	require.NoError(t, err)
	renamed := *topic.Definition
	renamed.Label = "Editable after historic pin"
	_, err = manager.SaveEdits(f.actor(0, "manager"), topiccontract.SaveEditsInput{
		OperationKey: uuid.NewString(), Reason: "Edit a migrated Topic",
		Edits: []topiccontract.ManagementEdit{{Action: "define", RecordID: topic.ID, ExpectedVersion: current.EditVersion, Kind: topiccontract.Topic, Definition: &renamed}},
	})
	require.NoError(t, err)
	for _, id := range []string{left.ID, right.ID, peer.ID} {
		view, err := f.store.GetRecord(f.actor(2, "member"), f.team, id, 0)
		require.NoError(t, err)
		require.True(t, view.Current, "a migrated Assignment retains its accepted dependencies after a Topic edit")
	}
	updatedTopics := readTopics()
	require.ElementsMatch(t, []string{a.ID, b.ID, otherOwner.ID}, updatedTopics.Topics[0].EvidenceIDs)
	retainedPin, err := manager.Record(f.actor(0, "manager"), pin.ID, 1)
	require.NoError(t, err)
	require.Equal(t, original[pin.ID], retainedPin.Record)

	require.Equal(t, before, f.canonicalSnapshot(t))
	var retained string
	require.NoError(t, f.rls.WithSystemTx(context.Background(), f.admin, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT COALESCE(jsonb_agg(to_jsonb(row) ORDER BY id)::text,'[]') FROM private_memory_legal_holds row`).Row().Scan(&retained)
	}))
	require.JSONEq(t, holds, retained)
	ctx := t.Context()
	require.NoError(t, storage.RunUp(ctx, f.admin))
	maintenanceEvidence(t, f, "Unassigned Evidence at deletion.")
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	run, err := f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "run", OperationKey: uuid.NewString(), MaxBatches: 1}, time.Now(), nil)
	require.NoError(t, err)
	_, claim := maintenanceClaim(t, f, window)
	require.Equal(t, f.team, claim.TeamID)
	require.Equal(t, run.ID, claim.RunID)
	reporting, abandoned := uuid.NewString(), uuid.NewString()
	for _, id := range []string{reporting, abandoned} {
		require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, *claim, id, 1, 100, 100, time.Now()))
	}
	// Keep the maintenance turn deterministic. Even an empty sibling is
	// eligible for discovery when the global window first opens.
	other := &domain.Team{Name: "foreign-feature-team"}
	require.NoError(t, access.NewTeamRepository(f.admin, f.rls).Create(context.Background(), other))
	var visible int
	require.NoError(t, f.rls.WithTeamTx(context.Background(), f.app, other.ID.String(), func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM topic_revision_payloads WHERE record_id=?::uuid`, topic.ID).Row().Scan(&visible)
	}))
	require.Zero(t, visible)
	var privateVisible int
	require.NoError(t, f.rls.WithSystemTx(context.Background(), f.admin, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM topic_revision_payloads payload JOIN memory_spaces space ON space.id=payload.shared_space_id WHERE space.kind<>'team_shared'`).Row().Scan(&privateVisible)
	}))
	require.Zero(t, privateVisible)

	// A terminal status alone cannot authorize a missing shared space.
	require.ErrorContains(t, f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE topic_maintenance_batches SET status='lost',shared_space_id=NULL WHERE batch_id=?", claim.ID).Error
	}), "required batch space")
	team := uuid.MustParse(f.team)
	finished := make(chan error, 1)
	repo := access.NewTeamRepository(f.app, f.rls).WithTeamMemoryPurger(beforeTopicPurge{
		TeamMemoryPurger: privacy.NewPrivateMemoryRepository(f.app, f.rls),
		whileLocked: func(tx *gorm.DB) error {
			var pid int
			if err := tx.Raw("SELECT pg_backend_pid()").Row().Scan(&pid); err != nil {
				return err
			}
			// The worker must wait before locking the batch that deletion
			// needs to mark lost. Waiting in a row trigger would be too late.
			go func() {
				finished <- f.store.CompleteMaintenanceBatch(ctx, *claim, topiccontract.OrganizationResult{}, "", time.Now().UTC())
			}()
			require.Eventually(t, func() bool {
				var waiting bool
				err := f.admin.Raw(`SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database()
				 AND wait_event_type='Lock' AND query LIKE '%FROM teams%FOR SHARE%' AND ?=ANY(pg_blocking_pids(pid)))`, pid).Row().Scan(&waiting)
				return err == nil && waiting
			}, 3*time.Second, 10*time.Millisecond)
			return nil
		},
	})
	count, err := repo.DeleteLocal(ctx, team, audit.Entry{ID: uuid.NewString(), EntityID: f.team, ProfileID: &f.team, Timestamp: time.Now().UTC(), ActorRole: "control", Operation: "DELETE", EntityType: "team", Metadata: []byte("{}"), CorrelationID: uuid.NewString()})
	require.NoError(t, err)
	require.Zero(t, count)
	require.ErrorIs(t, <-finished, topiccontract.ErrLeaseLost)
	require.ErrorIs(t, f.store.CompleteMaintenanceBatch(ctx, *claim, topiccontract.OrganizationResult{}, "", time.Now().UTC()), topiccontract.ErrLeaseLost)
	// Accounting remains open until the lease expires. A real late report
	// survives, and the abandoned request ends with unknown usage.
	var deadline time.Time
	require.NoError(t, f.admin.Raw("SELECT lease_until FROM topic_maintenance_batches WHERE batch_id=?", claim.ID).Row().Scan(&deadline))
	require.NoError(t, f.store.expireOverdueMaintenanceBatches(ctx, deadline.Add(-time.Second)))
	require.NoError(t, f.store.ReconcileMaintenanceAttempt(ctx, *claim, reporting, topiccontract.AssessmentAttempt{
		Number: 1, ReportedInputTokens: 17, ReportedOutputTokens: 9, ReportedTotalTokens: 26,
	}))
	for range 2 {
		require.NoError(t, f.store.expireOverdueMaintenanceBatches(ctx, deadline))
		var accounted bool
		require.NoError(t, f.admin.Raw(`SELECT EXISTS(SELECT FROM topic_maintenance_runs WHERE run_id=$1
 AND status='incomplete' AND failure_code='lease_lost') AND count(*)=2 AND bool_and(reconciled_at IS NOT NULL)
 AND bool_or(assessment_id=$2 AND reported_total=26)
 AND bool_or(assessment_id=$3 AND reported_input IS NULL AND reported_output IS NULL AND reported_total IS NULL)
 FROM topic_maintenance_attempts WHERE batch_id=$4`, run.ID, reporting, abandoned, claim.ID).Row().Scan(&accounted))
		require.True(t, accounted)
	}
	require.NoError(t, f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error {
		var clean bool
		err := tx.Raw(`SELECT EXISTS(SELECT FROM teams WHERE id=$2 AND deleted_at IS NULL)
 AND NOT EXISTS(SELECT FROM topics WHERE team_id=$1)
 AND NOT EXISTS(SELECT FROM topic_memberships WHERE team_id=$1)
 AND NOT EXISTS(SELECT FROM topic_draft_heads WHERE team_id=$1)
 AND NOT EXISTS(SELECT FROM topic_record_revisions WHERE team_id=$1)
 AND NOT EXISTS(SELECT FROM topic_embeddings WHERE team_id=$1)
 AND EXISTS(SELECT FROM topic_maintenance_batches WHERE batch_id=$3 AND team_id=$1 AND shared_space_id IS NULL AND status='lost')
 AND NOT EXISTS(SELECT FROM topic_maintenance_batches WHERE team_id=$1 AND (status='running' OR sources<>'[]'::jsonb))`, team, other.ID, claim.ID).Row().Scan(&clean)
		require.NoError(t, err)
		require.True(t, clean)
		return nil
	}))
	require.NoError(t, storage.RunUp(ctx, f.admin))
	// Simulate a damaged restore before user triggers are installed. The retained
	// batch now names a live sibling that has no retired shared-space receipt.
	require.NoError(t, f.admin.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("ALTER TABLE topic_maintenance_batches DISABLE TRIGGER require_batch_space").Error; err != nil {
			return err
		}
		moved := tx.Exec("UPDATE topic_maintenance_batches SET team_id=? WHERE batch_id=?", other.ID, claim.ID)
		require.EqualValues(t, 1, moved.RowsAffected)
		if moved.Error != nil {
			return moved.Error
		}
		return tx.Exec("ALTER TABLE topic_maintenance_batches ENABLE TRIGGER require_batch_space").Error
	}))
	require.ErrorContains(t, storage.RunUp(ctx, f.admin), "team_deletions")
	require.ErrorContains(t, f.rls.WithSystemTx(ctx, f.admin, func(tx *gorm.DB) error {
		return storage.VerifyV3Lineage(ctx, tx.Statement.ConnPool, domain.V3Upgrade)
	}), "team_deletions")
}
