//go:build integration

package postgres

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	auditapp "github.com/markhuangai/dense-mem/internal/audit/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/topics/assignment"
	topiccontract "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestOntologyMaintenanceIndexMigrationRestoresLockTimeout(t *testing.T) {
	f := newHistoricalOntologyFixture(t)
	ctx := context.Background()
	db, err := f.admin.DB()
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	name := "20261006010002_ontology_maintenance_indexes.sql"
	source, err := os.ReadFile(filepath.Join(storage.LegacyMigrationsDir(), "v2_6", name))
	require.NoError(t, err)
	provider, err := goose.NewProvider(goose.DialectPostgres, db, fstest.MapFS{name: &fstest.MapFile{Data: source}},
		goose.WithTableName("ontology_maintenance_timeout_probe"), goose.WithDisableGlobalRegistry(true))
	require.NoError(t, err)
	for _, direction := range []string{"up", "down"} {
		t.Run(direction, func(t *testing.T) {
			_, err := db.ExecContext(ctx, "RESET lock_timeout")
			require.NoError(t, err)
			if direction == "up" {
				_, err = provider.Up(ctx)
			} else {
				_, err = provider.Down(ctx)
			}
			require.NoError(t, err)
			var timeout string
			require.NoError(t, db.QueryRowContext(ctx, "SHOW lock_timeout").Scan(&timeout))
			require.Equal(t, "0", timeout, "migration must not leave its timeout on a pooled application connection")
		})
	}
}

func TestOntologyMaintenanceRunCompletionUsesActiveScope(t *testing.T) {
	for _, failedStatus := range []string{"failed", "ambiguous"} {
		t.Run(failedStatus, func(t *testing.T) {
			f := newOrganizationFixture(t)
			f.organizationEvidence(t, 0, "Historical generation evidence.", nil)
			config := maintenanceSettings(t, f)
			window := maintenanceWindow(t, f, config)
			ctx := context.Background()
			turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now().UTC(), time.Minute)
			require.NoError(t, err)
			require.NotNil(t, turn)
			for range 6 {
				require.NoError(t, f.store.discoverMaintenanceError(ctx, *turn, topiccontract.MaintenancePageSize))
			}
			require.NoError(t, f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error {
				if err := tx.Exec(`UPDATE topic_maintenance_sources SET status=?,last_run_id=?::uuid WHERE team_id=?::uuid`, failedStatus, turn.RunID, f.team).Error; err != nil {
					return err
				}
				return tx.Exec(`UPDATE memory_spaces SET generation=generation+1 WHERE team_id=?::uuid AND id=?::uuid`, f.team, f.space).Error
			}))
			require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn))
			service, calls := maintenanceServiceFixture(t, f, config, nil)
			drainMaintenance(t, service)
			status, err := service.Status(ctx)
			require.NoError(t, err)
			require.True(t, status.CoverageComplete)
			require.Zero(t, status.Counts.Eligible)
			require.Zero(t, calls())
			var runStatus string
			require.NoError(t, f.admin.Raw(`SELECT status FROM topic_maintenance_runs WHERE run_id=?::uuid`, turn.RunID).Row().Scan(&runStatus))
			require.Equal(t, "completed", runStatus)
			_, err = f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "retry", OperationKey: "historical-retry", RetryRunID: turn.RunID}, time.Now().UTC(), nil)
			require.ErrorIs(t, err, topiccontract.ErrInvalid)
		})
	}
}

func TestOntologyMaintenanceQueuedMarkerCoalescingAndConsumption(t *testing.T) {
	f := newOrganizationFixture(t)
	ctx := context.Background()
	source := maintenanceEvidence(t, f, "Queued marker source")
	config := maintenanceSettings(t, f)
	window := maintenanceWindow(t, f, config)
	turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now().UTC(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	defer func() { require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn)) }()
	for range 8 {
		require.NoError(t, f.store.discoverMaintenanceError(ctx, *turn, topiccontract.MaintenancePageSize))
	}
	mutate := func(ctx context.Context, revision int) error {
		return f.rls.WithTeamTx(ctx, f.app, f.team, func(tx *gorm.DB) error {
			return tx.Exec(`SELECT dense_mem_enqueue_topic_marker(?::uuid,?::uuid,?,'evidence_fragments',?,'evidence',?)`, f.team, f.space, f.generation, source.ID, source.ID).Error
		})
	}
	marker := func() (int64, string) {
		t.Helper()
		var sequence int64
		var cursor string
		require.NoError(t, f.admin.Raw(`SELECT marker_sequence,cursor FROM topic_maintenance_markers WHERE team_id=?::uuid AND anchor_kind='evidence_fragments' AND anchor_id=?`, f.team, source.ID).Row().Scan(&sequence, &cursor))
		return sequence, cursor
	}
	require.NoError(t, mutate(ctx, 1))
	sequence, cursor := marker()
	require.Empty(t, cursor)
	var allocatedSequence int64
	require.NoError(t, f.admin.Raw(`SELECT last_value FROM topic_maintenance_marker_seq`).Row().Scan(&allocatedSequence))
	require.NoError(t, mutate(ctx, 2))
	coalesced, _ := marker()
	require.Equal(t, sequence, coalesced, "already queued work retains its position")
	var coalescedSequence int64
	require.NoError(t, f.admin.Raw(`SELECT last_value FROM topic_maintenance_marker_seq`).Row().Scan(&coalescedSequence))
	require.Equal(t, allocatedSequence, coalescedSequence, "coalesced writes avoid allocating a global queue sequence")
	require.NoError(t, f.rls.WithTeamTx(ctx, f.app, f.team, func(tx *gorm.DB) error {
		return tx.Exec(`UPDATE topic_maintenance_markers SET cursor=? WHERE team_id=?::uuid AND anchor_kind='evidence_fragments' AND anchor_id=?`, topiccontract.SourceKey(source), f.team, source.ID).Error
	}))
	require.NoError(t, mutate(ctx, 3))
	reset, cursor := marker()
	require.Greater(t, reset, sequence)
	require.Empty(t, cursor, "a change restarts partially expanded work")
	writerCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	started, finished := make(chan struct{}), make(chan error, 1)
	require.NoError(t, f.rls.WithTeamTx(ctx, f.app, f.team, func(tx *gorm.DB) error {
		var current maintenanceMarker
		if err := tx.Raw(`SELECT anchor_kind,anchor_id,target_kind,target_id,marker_sequence,cursor FROM topic_maintenance_markers WHERE team_id=?::uuid AND anchor_kind='evidence_fragments' AND anchor_id=? FOR UPDATE`, f.team, source.ID).Row().Scan(&current.AnchorKind, &current.AnchorID, &current.TargetKind, &current.TargetID, &current.Sequence, &current.Cursor); err != nil {
			return err
		}
		go func() { close(started); finished <- mutate(writerCtx, 4) }()
		<-started
		require.Eventually(t, func() bool {
			var blocked bool
			err := f.admin.Raw(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%dense_mem_enqueue_topic_marker%' AND pid<>pg_backend_pid())`).Row().Scan(&blocked)
			return err == nil && blocked
		}, 3*time.Second, 10*time.Millisecond)
		fence := scope{TeamID: f.team, SpaceID: f.space, Generation: f.generation}
		if err := refreshMaintenanceSource(tx, fence, source, false); err != nil {
			return err
		}
		return deleteMaintenanceMarker(tx, fence, current)
	}))
	require.NoError(t, <-finished)
	requeued, cursor := marker()
	require.Greater(t, requeued, reset)
	require.Empty(t, cursor)
	require.NoError(t, f.store.discoverMaintenanceError(ctx, *turn, topiccontract.MaintenancePageSize))
	var version int64
	require.NoError(t, f.admin.Raw(`SELECT source_version FROM topic_maintenance_sources WHERE team_id=?::uuid AND source_kind='evidence' AND source_id=?`, f.team, source.ID).Row().Scan(&version))
	require.EqualValues(t, 1, version, "Evidence retains its immutable source version after rediscovery")
}

func TestOntologyMaintenanceDefinitionMarkersTargetReceiptsAndVocabulary(t *testing.T) {
	f := newOrganizationFixture(t)
	ctx := context.Background()
	support := f.organizationEvidence(t, 0, "Evidence supporting the taxonomy.", nil)
	dependent := f.organizationEvidence(t, 1, "Atlas uses PostgreSQL.", nil)
	unrelated := f.organizationEvidence(t, 0, "Vega writes Swift.", nil)
	root := testTopic("systems")
	root.Sources = []topiccontract.SourceDependency{f.source(t, support)}
	_, err := f.store.PublishManager(f.actor(0, "manager"), f.team, testPublication("marker-root", 0, topiccontract.Change{Record: root}))
	require.NoError(t, err)
	child := testTopic("postgresql")
	child.Definition.ParentID = root.ID
	child.Dependencies = []topiccontract.RevisionRef{{ID: root.ID, Version: 1}}
	_, err = f.store.PublishManager(f.actor(0, "manager"), f.team, testPublication("marker-child", 1, topiccontract.Change{Record: child}))
	require.NoError(t, err)
	config := maintenanceSettings(t, f)
	service, _ := maintenanceServiceFixture(t, f, config, func(_ assignmentTestRequest, response *assignmentTestAnswer) { response.Matches = nil })
	for range 30 {
		progress, _ := service.RunTurn(ctx)
		if !progress {
			break
		}
	}
	status, err := service.Status(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 3, status.Counts.Failed)
	selectSources := func(marker maintenanceMarker) []topiccontract.SourceHandle {
		t.Helper()
		var handles []topiccontract.SourceHandle
		require.NoError(t, f.store.withScope(ctx, f.team, true, func(tx *gorm.DB, fence scope) error {
			var err error
			handles, err = maintenanceMarkerSources(tx, fence, marker, topiccontract.MaintenancePageSize)
			return err
		}))
		return handles
	}
	handles := selectSources(maintenanceMarker{AnchorKind: "source_dependency", AnchorID: topiccontract.SourceKey(support), TargetKind: "definition", TargetID: support.ID})
	require.Equal(t, []topiccontract.SourceHandle{support}, handles, "a source dependency marker follows materialized catalog dependencies")
	membership := topiccontract.Record{ID: uuid.NewString(), Kind: topiccontract.AssignmentKind,
		Assignment: &topiccontract.Assignment{Source: dependent, DefinitionID: child.ID}, Sources: []topiccontract.SourceDependency{f.source(t, dependent)}}
	revalidationPublish(t, f, topiccontract.Change{Record: membership})
	handles = selectSources(maintenanceMarker{AnchorKind: "topic_record_heads", AnchorID: child.ID, TargetKind: "definition", TargetID: child.ID})
	require.Equal(t, []topiccontract.SourceHandle{dependent}, handles, "a Topic revision marker finds its direct members")
	page, err := f.store.ListRecords(ctx, f.team, "", "", 1)
	require.NoError(t, err)
	topic := testTopic("swift")
	_, err = f.store.PublishManager(f.actor(0, "manager"), f.team, testPublication("new-vocabulary", page.Revision, topiccontract.Change{Record: topic}))
	require.NoError(t, err)
	handles = selectSources(maintenanceMarker{AnchorKind: "topic_record_heads", AnchorID: topic.ID, TargetKind: "definition", TargetID: topic.ID})
	require.Empty(t, handles, "new vocabulary must not reach an unlinked failed source")
	require.NotContains(t, handles, unrelated)
}

func TestOntologyMaintenanceTransitiveInvalidation(t *testing.T) {
	t.Run("support refreshed before dependent marker", func(t *testing.T) {
		f := newOrganizationFixture(t)
		ctx := t.Context()
		a := f.organizationEvidence(t, 0, "Definition support.", nil)
		b := f.organizationEvidence(t, 1, "Atlas uses PostgreSQL.", nil)
		def := testTopic("postgresql")
		def.Sources = []topiccontract.SourceDependency{f.source(t, a)}
		revalidationPublish(t, f, topiccontract.Change{Record: def})
		settings := maintenanceSettings(t, f)
		service, _ := maintenanceServiceFixture(t, f, settings, nil)
		drainMaintenance(t, service)
		var hash, fp string
		require.NoError(t, f.admin.Raw("UPDATE topic_maintenance_sources SET status='pending' WHERE source_id=? RETURNING last_assignment_input_hash,fingerprint", b.ID).Row().Scan(&hash, &fp))
		window := maintenanceWindow(t, f, settings)
		turn, claim := maintenanceClaim(t, f, window)
		require.Contains(t, claim.Sources, b)
		_, err := f.knowledge.RetractEvidence(f.actor(0, "member"), knowledge.RetractEvidenceInput{TeamID: f.team, OwnerProfileID: f.owners[0], EvidenceIDs: []string{a.ID}, Reason: "withdraw support", IdempotencyKey: "withdraw-support", RequestHash: testHash("withdraw-support")})
		require.NoError(t, err)
		revalidationRefresh(t, f, a)
		_, err = f.store.CommitMaintenanceItemAssignment(ctx, *claim, assignment.Publication{EvidenceID: b.ID, ExpectedFingerprint: fp, Outcome: assignment.Outcome{Unchanged: true, InputHash: hash}})
		require.ErrorIs(t, err, topiccontract.ErrSourceStale)
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, topiccontract.OrganizationResult{IsolatedOutcomes: true, Outcomes: []topiccontract.OrganizationOutcome{{Source: b, Status: "pending", Reason: "stale_input"}}}, "", time.Now()))
		require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn))
		restarted, calls := maintenanceServiceFixture(t, f, settings, nil)
		drainMaintenance(t, restarted)
		require.EqualValues(t, 1, calls())
		drainMaintenance(t, restarted)
		require.EqualValues(t, 1, calls())
	})

	t.Run("former membership cannot strand an assignment failure", func(t *testing.T) {
		f := newOrganizationFixture(t)
		ctx := t.Context()
		source := f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
		former, current := testTopic("database"), testTopic("postgresql")
		revalidationPublish(t, f, topiccontract.Change{Record: former}, topiccontract.Change{Record: current})
		member := func(id string) topiccontract.Record {
			return topiccontract.Record{ID: uuid.NewString(), Kind: topiccontract.AssignmentKind, Assignment: &topiccontract.Assignment{Source: source, DefinitionID: id}, Sources: []topiccontract.SourceDependency{f.source(t, source)}}
		}
		old := member(former.ID)
		revalidationPublish(t, f, topiccontract.Change{Record: old}, topiccontract.Change{Record: member(current.ID)})
		accepted, err := f.store.GetRecord(f.actor(0, "manager"), f.team, old.ID, 0)
		require.NoError(t, err)
		old = accepted.Record
		old.Retired = true
		revalidationPublish(t, f, topiccontract.Change{Record: old, ExpectedVersion: 1})
		config := maintenanceSettings(t, f)
		window := maintenanceWindow(t, f, config)
		_, claim := maintenanceClaim(t, f, window)
		require.Contains(t, claim.Sources, source)
		claim.Participants = []string{source.ID}
		require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, *claim, uuid.NewString(), 1, 100, 100, time.Now()))
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, topiccontract.OrganizationResult{}, "provider_unavailable", time.Now()))
		former.Definition.Description = "Storage engines"
		revalidationPublish(t, f, topiccontract.Change{Record: former, ExpectedVersion: 1})
		service, calls := maintenanceServiceFixture(t, f, config, nil)
		drainMaintenance(t, service)
		require.Zero(t, calls())
		page, err := f.store.ListTopicWork(ctx, "assignment", claim.RunID, "failed", 0, 1)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		require.Equal(t, source.ID, page.Items[0].ID)
		retryable, err := f.store.MaintenanceRunRetryable(ctx, claim.RunID)
		require.NoError(t, err)
		require.True(t, retryable)
	})

	for _, mode := range []string{"failure", "expiry", "undiscovered retry", "new occurrence"} {
		t.Run("material edit during "+mode, func(t *testing.T) {
			f := newOrganizationFixture(t)
			ctx := t.Context()
			source := f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
			def := testTopic("postgresql")
			revalidationPublish(t, f, topiccontract.Change{Record: def})
			config := maintenanceSettings(t, f)
			service, _ := maintenanceServiceFixture(t, f, config, nil)
			drainMaintenance(t, service)
			require.Equal(t, "organized", revalidationQueue(t, f, source).Status)
			def.Definition.Description = "PostgreSQL storage"
			revalidationPublish(t, f, topiccontract.Change{ExpectedVersion: 1, Record: def})
			window := maintenanceWindow(t, f, config)
			_, claim := maintenanceClaim(t, f, window)
			require.Contains(t, claim.Sources, source)
			claim.Participants = []string{source.ID}
			require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, *claim, uuid.NewString(), 1, 100, 100, time.Now()))
			if mode == "undiscovered retry" || mode == "new occurrence" {
				require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, topiccontract.OrganizationResult{}, "provider_unavailable", time.Now()))
				retryable, err := f.store.MaintenanceRunRetryable(ctx, claim.RunID)
				require.NoError(t, err)
				require.True(t, retryable)
			}
			// Leave the edit marker outstanding, as for a member beyond the first page.
			if mode == "new occurrence" {
				retry, err := f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "retry", RetryRunID: claim.RunID, OperationKey: uuid.NewString(), MaxBatches: 1}, time.Now(), nil)
				require.NoError(t, err)
				turn, err := f.store.ClaimMaintenanceTurn(ctx, retry.WindowID, time.Now(), time.Minute)
				require.NoError(t, err)
				require.NotNil(t, turn)
				require.Equal(t, retry.ID, turn.RunID)
				require.NoError(t, f.rls.WithTeamProfileTx(f.actor(0, "member"), f.app, f.team, f.owners[0], func(tx *gorm.DB) error { return appendMaintenanceOccurrence(tx, f, source) }))
				stale, err := f.store.ClaimMaintenanceBatch(ctx, *turn, retry.WindowID, time.Now())
				require.NoError(t, err)
				require.Nil(t, stale)
				require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn))
				// The empty retry closes on its own tick before scheduled work resumes.
				empty, err := f.store.ClaimMaintenanceTurn(ctx, retry.WindowID, time.Now(), time.Minute)
				require.NoError(t, err)
				require.Nil(t, empty)
				require.NotEqual(t, "running", maintenanceRunByID(t, f, retry.ID).Status)
			} else {
				def.Definition.Description = "PostgreSQL data storage and replication"
				revalidationPublish(t, f, topiccontract.Change{ExpectedVersion: 2, Record: def})
			}
			if mode == "undiscovered retry" {
				require.Equal(t, "failed", revalidationQueue(t, f, source).Status)
				retryable, err := f.store.MaintenanceRunRetryable(ctx, claim.RunID)
				require.NoError(t, err)
				require.False(t, retryable)
				_, err = f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "retry", RetryRunID: claim.RunID, OperationKey: uuid.NewString(), MaxBatches: 1}, time.Now(), nil)
				require.ErrorIs(t, err, topiccontract.ErrInvalid)
			} else if mode == "new occurrence" {
				require.Equal(t, "pending", revalidationQueue(t, f, source).Status)
			} else if mode == "expiry" {
				require.NoError(t, f.store.expireOverdueMaintenanceBatches(ctx, claim.LeaseUntil.Add(time.Second)))
			} else {
				require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, topiccontract.OrganizationResult{}, "provider_unavailable", time.Now()))
			}
			if mode != "undiscovered retry" {
				require.Equal(t, "pending", revalidationQueue(t, f, source).Status)
			}
			restarted, calls := maintenanceServiceFixture(t, f, config, nil)
			drainMaintenance(t, restarted)
			require.EqualValues(t, 1, calls())
			require.Equal(t, "organized", revalidationQueue(t, f, source).Status)
			revalidationRefresh(t, f, source)
			drainMaintenance(t, restarted)
			require.EqualValues(t, 1, calls())
		})
	}

	f := newOrganizationFixture(t)
	a := f.organizationEvidence(t, 0, "Evidence supporting database vocabulary.", nil)
	b := f.organizationEvidence(t, 1, "Atlas uses PostgreSQL.", nil)
	topic := testTopic("postgresql")
	topic.Sources = []topiccontract.SourceDependency{f.source(t, a)}
	_, err := f.store.PublishManager(f.actor(0, "manager"), f.team, testPublication("supported-topic", 0, topiccontract.Change{Record: topic}))
	require.NoError(t, err)
	config := maintenanceSettings(t, f)
	service, _ := maintenanceServiceFixture(t, f, config, nil)
	drainMaintenance(t, service)
	viewPage, err := f.store.ListRecords(context.Background(), f.team, topiccontract.AssignmentKind, "", 20)
	require.NoError(t, err)
	var dependent string
	for _, record := range viewPage.Records {
		if record.Assignment.Source.ID == b.ID {
			dependent = record.ID
			require.True(t, record.Current)
		}
	}
	require.NotEmpty(t, dependent)
	restarted, calls := maintenanceServiceFixture(t, f, config, nil)
	revalidationRefresh(t, f, b)
	drainMaintenance(t, restarted)
	require.Zero(t, calls(), "a marker without a dependency change leaves the accepted assignment current")
	// Simulate a settled pre-upgrade row without a local support snapshot.
	require.NoError(t, f.admin.Exec("UPDATE topic_maintenance_sources SET assignment_support=NULL WHERE source_id=?", b.ID).Error)
	_, err = f.knowledge.RetractEvidence(f.actor(0, "member"), knowledge.RetractEvidenceInput{TeamID: f.team, OwnerProfileID: f.owners[0], EvidenceIDs: []string{a.ID}, Reason: "withdraw definition support", IdempotencyKey: "withdraw-definition", RequestHash: testHash("withdraw-definition")})
	require.NoError(t, err)
	window := maintenanceWindow(t, f, config)
	turn, err := f.store.ClaimMaintenanceTurn(context.Background(), window.ID, time.Now().UTC(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	for range 10 {
		require.NoError(t, f.store.discoverMaintenanceError(context.Background(), *turn, topiccontract.MaintenancePageSize))
	}
	status, err := service.Status(context.Background())
	require.NoError(t, err)
	require.Greater(t, status.Counts.Pending, int64(0))
	require.False(t, status.CoverageComplete)
	var state string
	require.NoError(t, f.admin.Raw(`SELECT status FROM topic_maintenance_sources WHERE team_id=?::uuid AND source_kind='evidence' AND source_id=?`, f.team, b.ID).Row().Scan(&state))
	require.Equal(t, "pending", state)
	view, err := f.store.GetRecord(context.Background(), f.team, dependent, 0)
	require.NoError(t, err)
	require.True(t, view.Current, "the accepted Assignment remains visible while its dependent source is queued for reassessment")
	ctx := t.Context()
	failed, err := f.store.ClaimMaintenanceBatch(ctx, *turn, window.ID, time.Now())
	require.NoError(t, err)
	require.NotNil(t, failed)
	require.Contains(t, failed.Sources, b)
	failed.Participants = []string{b.ID}
	require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, *failed, uuid.NewString(), 1, 100, 100, time.Now()))
	require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *failed, topiccontract.OrganizationResult{}, "provider_unavailable", time.Now()))
	require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn))
	drainMaintenance(t, restarted)
	require.Zero(t, calls())
	_, err = f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "retry", OperationKey: uuid.NewString(), RetryRunID: failed.RunID, MaxBatches: 1}, time.Now(), nil)
	require.NoError(t, err)
	drainMaintenance(t, restarted)
	require.EqualValues(t, 1, calls(), "withdrawn Topic support requires one fresh assessment on retry")
	revalidationRefresh(t, f, b)
	drainMaintenance(t, restarted)
	require.EqualValues(t, 1, calls(), "a repeated marker cannot reset supporting Evidence")
}

func TestOntologyMaintenanceControlInterruptionResumesSameWindow(t *testing.T) {
	for _, action := range []string{"pause", "disable"} {
		t.Run(action, func(t *testing.T) {
			f := newOrganizationFixture(t)
			f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
			config := maintenanceSettings(t, f)
			window := maintenanceWindow(t, f, config)
			turn, claim := maintenanceClaim(t, f, window)
			ctx := context.Background()
			failure := "maintenance_paused"
			if action == "pause" {
				_, err := f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "pause", OperationKey: "before-admission"}, time.Now().UTC(), nil)
				require.NoError(t, err)
			} else {
				_, err := config.UpdateTopicMaintenanceSettings(ctx, map[string]string{domain.AppConfigTopicMaintenanceEnabled: "false"}, "control", "", "")
				require.NoError(t, err)
				failure = "maintenance_disabled"
			}
			err := f.store.AdmitMaintenanceAttempt(ctx, *claim, uuid.NewString(), 1, 100, 100, time.Now().UTC())
			require.Error(t, err)
			require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, topiccontract.OrganizationResult{}, failure, time.Now().UTC()))
			require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn))
			status, err := f.store.MaintenanceStatus(ctx, time.Now().UTC())
			require.NoError(t, err)
			require.EqualValues(t, 1, status.Counts.Pending)
			require.Zero(t, status.Usage.ReportedInputTokens)
			if action == "pause" {
				_, err = f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "resume", OperationKey: "resume-same-window"}, time.Now().UTC(), nil)
			} else {
				_, err = config.UpdateTopicMaintenanceSettings(ctx, map[string]string{domain.AppConfigTopicMaintenanceEnabled: "true"}, "control", "", "")
			}
			require.NoError(t, err)
			service, calls := maintenanceServiceFixture(t, f, config, nil)
			drainMaintenance(t, service)
			status, err = service.Status(ctx)
			require.NoError(t, err)
			require.Equal(t, window.ID, status.Window.ID)
			require.EqualValues(t, 1, status.Counts.Organized)
			require.EqualValues(t, 1, calls())
		})
	}
}

func TestOntologyMaintenanceRetryDoesNotReleaseUnselectedFailures(t *testing.T) {
	for _, stage := range []string{"assignment", "equivalence"} {
		t.Run(stage+" retry follows the stored count", func(t *testing.T) {
			f := newOrganizationFixture(t)
			ctx := t.Context()
			a := maintenanceEvidence(t, f, "First retry source.")
			b := maintenanceEvidence(t, f, "Second retry source.")
			claim := f.store.ClaimMaintenanceBatch
			success := "organized"
			if stage == "equivalence" {
				seedOrganizationVectors(t, f, []topiccontract.SourceHandle{a, b})
				ctx = topiccontract.WithEquivalenceStage(ctx)
				claim = f.store.ClaimMaintenanceEquivalence
				success = "completed"
			}
			window := maintenanceWindow(t, f, maintenanceSettings(t, f))
			revalidationDiscover(t, f, window)
			start := func() *topiccontract.MaintenanceClaim {
				t.Helper()
				turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), time.Minute)
				require.NoError(t, err)
				require.NotNil(t, turn)
				batch, err := claim(ctx, *turn, window.ID, time.Now())
				require.NoError(t, err)
				require.NotNil(t, batch)
				require.ElementsMatch(t, []topiccontract.SourceHandle{a, b}, batch.Sources)
				return batch
			}
			list := func(run, state string, offset, limit int) topiccontract.WorkPage {
				t.Helper()
				page, err := f.store.ListTopicWork(ctx, stage, run, state, offset, limit)
				require.NoError(t, err)
				return page
			}
			checkFailed := func(run string, count int) []topiccontract.WorkItem {
				t.Helper()
				status, err := f.store.MaintenanceStatus(ctx, time.Now())
				require.NoError(t, err)
				counts := status.Counts
				if stage == "equivalence" {
					counts.Failed, counts.Pending = status.Equivalence.Failed, status.Equivalence.Pending
				}
				require.EqualValues(t, count, counts.Failed)
				require.Zero(t, counts.Pending)
				require.Empty(t, list("", "pending", 0, 10).Items)
				failed := list("", "failed", 0, 10)
				require.Len(t, failed.Items, count)
				require.Equal(t, failed, list(run, "blocked", 0, 10))
				for i, item := range failed.Items {
					page := list(run, "failed", i, 1)
					require.Equal(t, []topiccontract.WorkItem{item}, page.Items)
					require.Equal(t, i+1 < count, page.More)
				}
				return failed.Items
			}
			initial := start()
			require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *initial, topiccontract.OrganizationResult{}, "provider_unavailable", time.Now()))
			for _, item := range checkFailed(initial.RunID, 2) {
				require.Equal(t, "failed", item.State)
				require.Empty(t, item.StoredState)
				require.Equal(t, 2, item.RetryScope[stage])
			}
			retry, err := f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "retry", OperationKey: uuid.NewString(), RetryRunID: initial.RunID, MaxBatches: 1}, time.Now(), nil)
			require.NoError(t, err)
			live := start()
			require.Equal(t, retry.ID, live.RunID)
			require.Empty(t, list(initial.RunID, "failed", 0, 10).Items)
			for _, item := range checkFailed(retry.ID, 2) {
				require.Equal(t, "none", item.Dispatch)
			}
			id := uuid.NewString()
			live.Participants = []string{a.ID, b.ID}
			require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, *live, id, 1, 10, 10, time.Now()))
			for _, item := range checkFailed(retry.ID, 2) {
				require.Equal(t, "active", item.State)
				require.Equal(t, "failed", item.StoredState)
				require.Equal(t, "active_batch", item.Blocker)
				require.Equal(t, "attempted", item.Dispatch)
				require.Equal(t, live.ID, item.BatchID)
				require.Equal(t, retry.ID, item.RunID)
				require.Empty(t, item.RetryScope)
			}
			require.NoError(t, f.store.ReconcileMaintenanceAttempt(ctx, *live, id, topiccontract.AssessmentAttempt{Number: 1, ReportedInputTokens: 10}))
			result := topiccontract.OrganizationResult{Current: true, Outcomes: []topiccontract.OrganizationOutcome{
				{Source: a, Status: success}, {Source: b, Status: "failed", Reason: "request_invalid"},
			}}
			require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *live, result, "", time.Now()))
			remaining := checkFailed(retry.ID, 1)[0]
			require.Equal(t, b.ID, remaining.ID)
			require.Equal(t, "failed", remaining.State)
			require.Empty(t, remaining.StoredState)
			require.Equal(t, 1, remaining.RetryScope[stage])
			require.Empty(t, list(initial.RunID, "blocked", 0, 10).Items)
		})
	}
	t.Run("a second operation cannot retry a leased failure", func(t *testing.T) {
		f := newOrganizationFixture(t)
		ctx := t.Context()
		source := maintenanceEvidence(t, f, "Busy assignment.")
		settings := concurrencyConfig(t, f, 2, 2)
		window := maintenanceWindow(t, f, settings)
		_, claim := maintenanceClaim(t, f, window)
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, topiccontract.OrganizationResult{}, "provider_unavailable", time.Now()))
		cmd := domain.TopicMaintenanceCommand{Action: "retry", OperationKey: uuid.NewString(), RetryRunID: claim.RunID, MaxBatches: 1}
		run, err := f.store.MaintenanceCommand(ctx, cmd, time.Now(), nil)
		require.NoError(t, err)
		_, live := maintenanceClaim(t, f, window)
		require.Equal(t, run.ID, live.RunID)
		live.Participants = []string{source.ID}
		require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, *live, uuid.NewString(), 1, 10, 10, time.Now()))
		cmd.OperationKey = uuid.NewString()
		_, err = f.store.MaintenanceCommand(ctx, cmd, time.Now(), nil)
		require.ErrorIs(t, err, topiccontract.ErrInvalid)
		page, err := f.store.ListTopicWork(ctx, "assignment", "", "failed", 0, 10)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		require.Equal(t, source.ID, page.Items[0].ID)
		require.Equal(t, "active", page.Items[0].State)
		require.Equal(t, live.ID, page.Items[0].BatchID)
		require.Equal(t, live.RunID, page.Items[0].RunID)
		require.Equal(t, "attempted", page.Items[0].Dispatch)
		require.NotNil(t, page.Items[0].BatchAttempts)
		require.Equal(t, 1, *page.Items[0].BatchAttempts)
		require.Empty(t, page.Items[0].RetryScope)
		var calls int
		require.NoError(t, f.admin.Raw("SELECT count(*) FROM topic_maintenance_attempts WHERE batch_id=?::uuid", live.ID).Row().Scan(&calls))
		require.Equal(t, 1, calls)
	})

	t.Run("competing operators share one bounded retry across stages", func(t *testing.T) {
		f := newOrganizationFixture(t)
		ctx := t.Context()
		config := maintenanceSettings(t, f)
		window := maintenanceWindow(t, f, config)
		source := f.organizationEvidence(t, 0, "Assignment and placement retry.", nil)
		rec := testTopic("retry-placement")
		revalidationPublish(t, f, topiccontract.Change{Record: rec})
		_, claim := maintenanceClaim(t, f, window)
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, topiccontract.OrganizationResult{}, "organization_failed", time.Now()))
		turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
		_, placement, err := f.store.ClaimCommunities(ctx, *turn, window.ID, time.Now())
		require.NoError(t, err)
		require.NotNil(t, placement)
		require.Equal(t, claim.RunID, placement.RunID)
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *placement, topiccontract.OrganizationResult{}, "organization_failed", time.Now()))
		page, err := f.store.ListTopicWork(ctx, "", claim.RunID, "failed", 0, 10)
		require.NoError(t, err)
		require.Len(t, page.Items, 2)
		require.Equal(t, map[string]int{"assignment": 1, "community": 1}, page.Items[0].RetryScope)
		filtered, err := f.store.ListTopicWork(ctx, "community", claim.RunID, "failed", 0, 1)
		require.NoError(t, err)
		require.Len(t, filtered.Items, 1)
		require.Equal(t, page.Items[0].RetryScope, filtered.Items[0].RetryScope)
		cmd := domain.TopicMaintenanceCommand{Action: "retry", OperationKey: uuid.NewString(), RetryRunID: claim.RunID, MaxBatches: 1}
		_, err = f.store.MaintenanceCommand(ctx, cmd, time.Now(), func(topiccontract.MaintenanceRun) (auditapp.Entry, error) {
			return auditapp.Entry{}, topiccontract.ErrAuditUnavailable
		})
		require.ErrorIs(t, err, topiccontract.ErrAuditUnavailable)
		var persisted int
		require.NoError(t, f.admin.Raw("SELECT count(*) FROM topic_maintenance_runs WHERE operation_key=?", cmd.OperationKey).Row().Scan(&persisted))
		require.Zero(t, persisted)
		unchanged, err := f.store.ListTopicWork(ctx, "", claim.RunID, "failed", 0, 10)
		require.NoError(t, err)
		require.Equal(t, page, unchanged)
		var ids [2]string
		var errs [2]error
		var wg sync.WaitGroup
		for i := range ids {
			wg.Go(func() {
				run, err := f.store.MaintenanceCommand(ctx, cmd, time.Now(), nil)
				ids[i], errs[i] = run.ID, err
			})
		}
		wg.Wait()
		require.NoError(t, errs[0])
		require.NoError(t, errs[1])
		require.NotEmpty(t, ids[0])
		require.Equal(t, ids[0], ids[1])
		service, _ := maintenanceServiceFixture(t, f, config, nil)
		drainMaintenance(t, service)
		page, err = f.store.ListTopicWork(ctx, "", claim.RunID, "failed", 0, 10)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		require.Contains(t, []string{source.ID, rec.ID}, page.Items[0].ID)
		var batches int
		require.NoError(t, f.admin.Raw("SELECT count(*) FROM topic_maintenance_batches WHERE run_id=?::uuid", ids[0]).Row().Scan(&batches))
		require.Equal(t, 1, batches)
	})

	f := newOrganizationFixture(t)
	f.organizationEvidence(t, 0, "alpha", nil)
	maintenanceOtherTeam(t, f).organizationEvidence(t, 0, "bravo", nil)
	maintenanceOtherTeam(t, f).organizationEvidence(t, 0, "charlie", nil)
	config := maintenanceSettings(t, f)
	_, err := config.UpdateTopicMaintenanceSettings(context.Background(), map[string]string{domain.AppConfigTopicMaintenanceContextWindow: "300000"}, "control", "", "")
	require.NoError(t, err)
	window := maintenanceWindow(t, f, config)
	var originalRun string
	require.NoError(t, f.admin.Raw(`SELECT run_id::text FROM topic_maintenance_runs WHERE window_id=?::uuid AND kind='scheduled'`, window.ID).Row().Scan(&originalRun))
	broken := true
	service, calls := maintenanceServiceFixture(t, f, config, func(_ assignmentTestRequest, response *assignmentTestAnswer) {
		if broken {
			response.Matches = nil
		}
	})
	for range 30 {
		progress, runErr := service.RunTurn(context.Background())
		if runErr != nil {
			var failure *modelprovider.MalformedResponseError
			require.ErrorAs(t, runErr, &failure)
			require.NotEmpty(t, failure.FailureClass)
		}
		if !progress {
			break
		}
	}
	status, err := service.Status(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 3, status.Counts.Failed)
	beforeCalls := calls()
	broken = false
	_, err = f.store.MaintenanceCommand(context.Background(), domain.TopicMaintenanceCommand{Action: "retry", OperationKey: "single-retry", RetryRunID: originalRun, MaxBatches: 1}, time.Now().UTC(), nil)
	require.NoError(t, err)
	drainMaintenance(t, service)
	status, err = service.Status(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 1, status.Counts.Organized)
	require.EqualValues(t, 2, status.Counts.Failed)
	require.EqualValues(t, beforeCalls+1, calls())
	broken = true
	unrelated, err := f.store.MaintenanceCommand(context.Background(), domain.TopicMaintenanceCommand{Action: "retry", OperationKey: "unrelated-failed-retry", RetryRunID: originalRun, MaxBatches: 1}, time.Now().UTC(), nil)
	require.NoError(t, err)
	_, err = service.RunTurn(context.Background())
	var failure *modelprovider.MalformedResponseError
	require.ErrorAs(t, err, &failure)
	broken = false
	retried, err := f.store.MaintenanceCommand(context.Background(), domain.TopicMaintenanceCommand{Action: "retry", OperationKey: "complete-selected-retry", RetryRunID: originalRun, MaxBatches: 100}, time.Now().UTC(), nil)
	require.NoError(t, err)
	drainMaintenance(t, service)
	status, err = service.Status(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 2, status.Counts.Organized)
	require.EqualValues(t, 1, status.Counts.Failed)
	require.False(t, status.CoverageComplete)
	var runStatus string
	require.NoError(t, f.admin.Raw(`SELECT status FROM topic_maintenance_runs WHERE run_id=?::uuid`, retried.ID).Row().Scan(&runStatus))
	require.Equal(t, "completed", runStatus)
	var unrelatedFailures int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_sources WHERE last_run_id=?::uuid AND status='failed'`, unrelated.ID).Row().Scan(&unrelatedFailures))
	require.Equal(t, 1, unrelatedFailures)
	runs, err := f.store.ListMaintenanceRuns(context.Background(), "", 100)
	require.NoError(t, err)
	var retryableIDs []string
	for _, run := range runs.Runs {
		if run.Retryable {
			retryableIDs = append(retryableIDs, run.ID)
		}
	}
	require.Equal(t, []string{unrelated.ID}, retryableIDs)
	for range 8 {
		_, err := service.RunTurn(context.Background())
		require.NoError(t, err)
	}
	require.EqualValues(t, beforeCalls+5, calls())
}

func TestOntologyMaintenanceCompetingAdmissionAndCrashRecovery(t *testing.T) {
	f := newOrganizationFixture(t)
	other := maintenanceOtherTeam(t, f)
	f.organizationEvidence(t, 0, "Atlas storage.", nil)
	other.organizationEvidence(t, 0, "Beacon storage.", nil)
	config := maintenanceSettings(t, f)
	_, err := config.UpdateTopicMaintenanceSettings(context.Background(), map[string]string{domain.AppConfigTopicMaintenanceConcurrency: "2"}, "control", "", "")
	require.NoError(t, err)
	window := maintenanceWindow(t, f, config)
	_, a := maintenanceClaim(t, f, window)
	_, b := maintenanceClaim(t, f, window)
	require.NotEqual(t, a.TeamID, b.TeamID)
	results := make(chan error, 2)
	var workers sync.WaitGroup
	for _, claim := range []*topiccontract.MaintenanceClaim{a, b} {
		workers.Add(1)
		go func() {
			defer workers.Done()
			results <- NewStore(f.app, f.rls).AdmitMaintenanceAttempt(context.Background(), *claim, uuid.NewString(), 1, 80, 80, time.Now().UTC())
		}()
	}
	workers.Wait()
	close(results)
	admitted, deferred := 0, 0
	for err := range results {
		if err == nil {
			admitted++
		} else {
			require.ErrorIs(t, err, topiccontract.ErrWindowClosed)
			deferred++
		}
	}
	require.Equal(t, 2, admitted)
	require.Zero(t, deferred)
	require.NoError(t, f.rls.WithSystemTx(context.Background(), f.app, func(tx *gorm.DB) error {
		if err := tx.Exec(`UPDATE topic_maintenance_teams SET lease_until=clock_timestamp()-interval '1 second' WHERE lease_token IS NOT NULL`).Error; err != nil {
			return err
		}
		return tx.Exec(`UPDATE topic_maintenance_batches SET lease_until=clock_timestamp()-interval '1 second' WHERE status='running'`).Error
	}))
	restarted := NewStore(f.app, f.rls)
	next, err := restarted.ClaimMaintenanceTurn(context.Background(), window.ID, time.Now().UTC(), time.Minute)
	require.NoError(t, err)
	if next != nil {
		claim, err := restarted.ClaimMaintenanceBatch(t.Context(), *next, window.ID, time.Now())
		require.NoError(t, err)
		require.Nil(t, claim)
		require.NoError(t, restarted.ReleaseMaintenanceTurn(t.Context(), *next))
	}
	for range 2 {
		require.NoError(t, restarted.expireOverdueMaintenanceBatches(t.Context(), time.Now()))
		status, err := restarted.MaintenanceStatus(t.Context(), time.Now())
		require.NoError(t, err)
		require.Zero(t, status.Usage.UnreconciledAttempts)
		require.EqualValues(t, 2, status.Usage.UnavailableUsageAttempts)
		require.EqualValues(t, 2, status.Usage.Attempts)
		require.EqualValues(t, 2, status.Counts.Failed)
		require.False(t, status.CoverageComplete)
	}
	var lost int
	require.NoError(t, f.admin.Raw("SELECT count(*) FROM topic_maintenance_batches WHERE status='lost'").Row().Scan(&lost))
	require.Equal(t, 2, lost)
}

func TestOntologyMaintenanceClaimRefreshesCurrentVersion(t *testing.T) {
	f := newOrganizationFixture(t)
	source := maintenanceEvidence(t, f, "Atlas")
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	turn, claim := maintenanceClaim(t, f, window)
	before := f.source(t, source).Fingerprint
	require.NoError(t, f.rls.WithTeamProfileTx(f.actor(0, "member"), f.app, f.team, f.owners[0], func(tx *gorm.DB) error {
		if err := appendMaintenanceOccurrence(tx, f, source); err != nil {
			return err
		}
		return collectMaintenanceRevisions(tx, scope{TeamID: f.team, SpaceID: f.space, Generation: f.generation}, claim)
	}))
	require.Equal(t, source, claim.Sources[0])
	require.NotEqual(t, before, f.source(t, source).Fingerprint)
	require.NoError(t, f.store.ReleaseMaintenanceTurn(context.Background(), *turn))
}

func assertNativeMaintenanceSeek(t *testing.T, f *ontologyFixture, cursor string) {
	t.Helper()
	var plan []byte
	require.NoError(t, f.rls.WithTeamTx(context.Background(), f.app, f.team, func(tx *gorm.DB) error {
		if err := tx.Exec(`SET LOCAL enable_seqscan=off`).Error; err != nil {
			return err
		}
		return tx.Raw(`EXPLAIN(ANALYZE,FORMAT JSON) `+maintenanceEvidencePageSQL, f.team, f.space, f.generation, cursor, 101).Row().Scan(&plan)
	}))
	require.Contains(t, string(plan), "Index Cond")
	require.Contains(t, string(plan), "fragment_id >")
	require.NotContains(t, string(plan), "((fragment_id)::text)")
	require.False(t, strings.Contains(string(plan), "Seq Scan"))
}
