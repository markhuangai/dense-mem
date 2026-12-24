//go:build integration

package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	auditapp "github.com/markhuangai/dense-mem/internal/audit"
	auditpostgres "github.com/markhuangai/dense-mem/internal/audit/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/markhuangai/dense-mem/internal/topics/assignment"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestOntologyMaintenanceInvalidationFamilies(t *testing.T) {
	t.Run("retired_override_cannot_schedule_work", func(t *testing.T) {
		f := newOrganizationFixture(t)
		first := f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
		second := f.organizationEvidence(t, 1, "Atlas stores records in PostgreSQL.", nil)
		markers := func() int64 {
			var count int64
			require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_markers WHERE team_id=?::uuid`, f.team).Row().Scan(&count))
			return count
		}
		before := markers()
		override := topic.Record{ID: uuid.NewString(), Kind: topic.OverrideKind,
			Override: &topic.Override{Action: topic.KeepSeparate, Members: []topic.SourceHandle{first, second}},
			Sources:  []topic.SourceDependency{f.source(t, first), f.source(t, second)}}
		_, err := f.store.PublishManager(f.actor(0, "manager"), f.team, testPublication("retired-override", 0, topic.Change{Record: override}))
		require.ErrorIs(t, err, topic.ErrOverride)
		require.Equal(t, before, markers())
	})
	families := []string{"evidence_fragments", "knowledge_ingests", "evidence_sources", "evidence_occurrences", "evidence_quarantines", "ontology_definition", "teams"}
	for _, family := range families {
		t.Run(family, func(t *testing.T) {
			f := newOrganizationFixture(t)
			ctx := context.Background()
			config := maintenanceSettings(t, f)
			_, err := config.UpdateTopicMaintenanceSettings(ctx, map[string]string{domain.AppConfigTopicMaintenanceContextWindow: "300000"}, "control", "", "")
			require.NoError(t, err)
			var target topic.SourceHandle
			var mutation func()
			unavailable := false
			markerFamily := family
			system := func(fn func(*gorm.DB) error) { require.NoError(t, f.rls.WithSystemTx(ctx, f.app, fn)) }
			switch family {
			case "evidence_sources":
				source := func(revision, previous string) topic.SourceHandle {
					result, err := f.knowledge.CreateIngestForTest(ctx, knowledge.CreateIngestInput{TeamID: f.team, OwnerProfileID: f.owners[0], IdempotencyKey: "source-" + revision, RequestHash: testHash(revision), Evidence: []knowledge.EvidenceInput{{Content: "Atlas uses PostgreSQL " + revision, SourceType: "document", Authority: "primary", SourceKey: "doc://maintenance-policy", SourceRevisionToken: revision, ExpectedPreviousRevisionToken: previous}}})
					require.NoError(t, err)
					return topic.SourceHandle{Kind: topic.EvidenceSource, ID: result.Evidence[0].FragmentID, Version: 1}
				}
				target = source("rev-1", "")
				unavailable = true
				mutation = func() { source("rev-2", "rev-1") }
			case "ontology_definition":
				markerFamily = "topic_record_heads"
				target = f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
				mutation = func() {
					page, err := f.store.ListRecords(ctx, f.team, topic.AssignmentKind, "", 2)
					require.NoError(t, err)
					require.Len(t, page.Records, 1)
					require.Equal(t, target, page.Records[0].Assignment.Source)
					manager := managementService(f)
					actor := f.actor(0, "manager")
					view, err := manager.Record(actor, page.Records[0].Assignment.DefinitionID, 0)
					require.NoError(t, err)
					view.Definition.Label = "Database systems"
					_, err = manager.SaveEdits(actor, managementEdits(topic.ManagementEdit{Action: "define", RecordID: view.ID, ExpectedVersion: view.EditVersion, Kind: topic.Topic, Definition: view.Definition}))
					require.NoError(t, err)
				}
			case "knowledge_ingests":
				initial := f.evidence(t, 0, "Atlas uses PostgreSQL.")
				ingestID, fragmentID := uuid.NewString(), uuid.NewString()
				system(func(tx *gorm.DB) error {
					if err := tx.Exec(`INSERT INTO knowledge_ingests SELECT (jsonb_populate_record(NULL::knowledge_ingests,to_jsonb(ingest)||jsonb_build_object('ingest_id',?::uuid,'idempotency_key',?::text,'status','processing','completed_at',NULL))).* FROM knowledge_ingests AS ingest WHERE team_id=?::uuid AND ingest_id=?::uuid`, ingestID, "maintenance-stage:"+ingestID, f.team, initial.IngestID).Error; err != nil {
						return err
					}
					return tx.Exec(`INSERT INTO evidence_fragments SELECT (jsonb_populate_record(NULL::evidence_fragments,to_jsonb(fragment)||jsonb_build_object('fragment_id',?::uuid,'ingest_id',?::uuid,'force_insert',true))).* FROM evidence_fragments AS fragment WHERE team_id=?::uuid AND fragment_id=?::uuid`, fragmentID, ingestID, f.team, initial.Evidence[0].FragmentID).Error
				})
				target = topic.SourceHandle{Kind: topic.EvidenceSource, ID: fragmentID, Version: 1}
				mutation = func() {
					system(func(tx *gorm.DB) error {
						return tx.Exec(`UPDATE knowledge_ingests SET status='completed',completed_at=clock_timestamp(),updated_at=clock_timestamp() WHERE team_id=?::uuid AND ingest_id=?::uuid`, f.team, ingestID).Error
					})
				}
			default:
				initial := f.evidence(t, 0, "Atlas uses PostgreSQL.")
				target = topic.SourceHandle{Kind: topic.EvidenceSource, ID: initial.Evidence[0].FragmentID, Version: 1}
				switch family {
				case "evidence_fragments":
					mutation = func() { target = f.organizationEvidence(t, 0, "Atlas uses PostgreSQL for a new workload.", nil) }
				case "evidence_occurrences":
					mutation = func() {
						ingestID := uuid.NewString()
						system(func(tx *gorm.DB) error {
							if err := tx.Exec(`INSERT INTO knowledge_ingests SELECT (jsonb_populate_record(NULL::knowledge_ingests,to_jsonb(ingest)||jsonb_build_object('ingest_id',?::uuid,'idempotency_key',?::text))).* FROM knowledge_ingests AS ingest WHERE team_id=?::uuid AND ingest_id=?::uuid`, ingestID, "occurrence:"+ingestID, f.team, initial.IngestID).Error; err != nil {
								return err
							}
							return tx.Exec(`INSERT INTO evidence_occurrences SELECT (jsonb_populate_record(NULL::evidence_occurrences,to_jsonb(occurrence)||jsonb_build_object('occurrence_id',?::uuid,'ingest_id',?::uuid,'created_at',clock_timestamp()))).* FROM evidence_occurrences AS occurrence WHERE team_id=?::uuid AND canonical_fragment_id=?::uuid LIMIT 1`, uuid.NewString(), ingestID, f.team, target.ID).Error
						})
					}
				case "evidence_quarantines":
					unavailable = true
					mutation = func() {
						system(func(tx *gorm.DB) error {
							return tx.Exec(`INSERT INTO evidence_quarantines(team_id,fragment_id,ingest_id,owner_profile_id,space_id,space_generation,status,reason) SELECT team_id,fragment_id,ingest_id,owner_profile_id,space_id,space_generation,'active','maintenance quarantine' FROM evidence_fragments WHERE team_id=?::uuid AND fragment_id=?::uuid`, f.team, target.ID).Error
						})
					}
				case "teams":
					mutation = func() {
						require.NoError(t, f.rls.WithSystemTx(ctx, f.admin, func(tx *gorm.DB) error {
							if err := tx.Exec(`UPDATE teams SET deleted_at=clock_timestamp() WHERE id=?::uuid`, f.team).Error; err != nil {
								return err
							}
							return tx.Exec(`UPDATE teams SET deleted_at=NULL WHERE id=?::uuid`, f.team).Error
						}))
					}
				}
			}
			service, calls := maintenanceServiceFixture(t, f, config, nil)
			drainMaintenance(t, service)
			status, err := service.Status(ctx)
			require.NoError(t, err)
			require.True(t, status.DiscoveryComplete)
			require.Zero(t, status.Counts.Pending)
			require.Zero(t, status.Counts.Failed)
			var baselineSequence, revision int64
			require.NoError(t, f.admin.Raw(`SELECT last_value FROM topic_maintenance_marker_seq`).Row().Scan(&baselineSequence))
			require.NoError(t, f.admin.Raw(`SELECT revision FROM topic_maintenance_sources WHERE team_id=?::uuid AND source_kind=? AND source_id=?`, f.team, target.Kind, target.ID).Row().Scan(&revision))
			priorCalls := calls()
			mutation()
			var freshMarkers int
			require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_markers WHERE team_id=?::uuid AND anchor_kind=? AND marker_sequence>?`, f.team, markerFamily, baselineSequence).Row().Scan(&freshMarkers))
			require.Greater(t, freshMarkers, 0)
			status, err = service.Status(ctx)
			require.NoError(t, err)
			require.False(t, status.DiscoveryComplete)
			require.False(t, status.CoverageComplete)
			window := maintenanceWindow(t, f, config)
			turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now().UTC(), time.Minute)
			require.NoError(t, err)
			require.NotNil(t, turn)
			for range 20 {
				require.NoError(t, f.store.discoverMaintenanceError(ctx, *turn, topic.MaintenancePageSize))
			}
			var currentRevision int64
			var state string
			require.NoError(t, f.admin.Raw(`SELECT revision,status FROM topic_maintenance_sources WHERE team_id=?::uuid AND source_kind=? AND source_id=?`, f.team, target.Kind, target.ID).Row().Scan(&currentRevision, &state))
			if family == "teams" {
				require.Equal(t, revision, currentRevision)
				require.Equal(t, "organized", state)
			} else if family == "evidence_fragments" {
				require.Equal(t, "pending", state)
			} else {
				require.Greater(t, currentRevision, revision)
				if unavailable {
					require.Equal(t, "unavailable", state)
				} else {
					require.Equal(t, "pending", state)
				}
			}
			require.Equal(t, priorCalls, calls(), "discovery must not dispatch assessments")
			require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn))
		})
	}
}

func TestTopicMaintenanceReassessmentReplayAndIsolation(t *testing.T) {
	t.Run("success", func(t *testing.T) { testReassessment(t, false) })
	t.Run("failed reassessment requires original run", func(t *testing.T) { testReassessment(t, true) })
}

func testReassessment(t *testing.T, fail bool) {
	f := newOrganizationFixture(t)
	ctx := context.Background()
	first := f.organizationEvidence(t, 0, "A foreground uncategorized note.", nil)
	second := f.organizationEvidence(t, 1, "Another uncategorized note.", nil)
	assigned := f.organizationEvidence(t, 0, "Already categorized note.", nil)
	other := maintenanceOtherTeam(t, f)
	foreign := other.organizationEvidence(t, 0, "Other team's note.", nil)
	private := &domain.Credential{ID: uuid.New(), TeamID: uuid.MustParse(f.team), Name: "private reassessment", KeyHash: "synthetic-" + uuid.NewString(), KeyPrefix: uuid.NewString()[:24], KeySuffix: "test", Scopes: []string{"read", "write"}}
	require.NoError(t, access.NewCredentialRepository(f.app, f.rls, nil).CreateCredential(ctx, private))
	privateCtx := requestctx.WithAllowedSpaces(ctx, []domain.MemorySpaceAccess{{ID: private.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: private.MemorySpaceGeneration}})
	privateResult, err := f.knowledge.CreateIngestForTest(privateCtx, knowledge.CreateIngestInput{TeamID: f.team, OwnerProfileID: private.ID.String(), SpaceID: private.MemorySpaceID.String(), SpaceGeneration: private.MemorySpaceGeneration, Evidence: []knowledge.EvidenceInput{{Content: "Private note."}}})
	require.NoError(t, err)
	definition := testTopic("categorized")
	revalidationPublish(t, f, topic.Change{Record: definition})
	scope := assignment.Scope{TeamID: f.team, SpaceID: f.space, Generation: f.generation, OperationID: uuid.NewString()}
	items := []assignment.Publication{
		{EvidenceID: first.ID, Outcome: assignment.Outcome{Text: "A foreground uncategorized note.", Method: "decision", InputHash: testHash("first")}},
		{EvidenceID: second.ID, Outcome: assignment.Outcome{Text: "Another uncategorized note.", Method: "decision", InputHash: testHash("second")}},
		{EvidenceID: assigned.ID, Outcome: assignment.Outcome{Text: "Already categorized note.", Method: "decision", InputHash: testHash("assigned"), Matches: []assignment.Match{{ID: definition.ID, Version: 1}}}},
	}
	require.NoError(t, f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error { return f.store.PublishAssignmentsTx(ctx, tx, scope, items) }))
	config := maintenanceSettings(t, f)
	service, _ := maintenanceServiceFixture(t, f, config, nil, auditapp.New(auditpostgres.NewStore(f.app, f.rls)))
	for _, rejected := range []string{assigned.ID, foreign.ID, privateResult.Evidence[0].FragmentID, uuid.NewString()} {
		command := domain.TopicMaintenanceCommand{Action: "reassess", OperationKey: uuid.NewString(), TeamID: f.team, EvidenceIDs: []string{first.ID, rejected}}
		_, err := service.Command(ctx, command, "192.0.2.30", "reassess-test")
		require.ErrorIs(t, err, topic.ErrInvalid)
		var rows int
		require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_sources WHERE team_id=?::uuid AND source_id=?`, f.team, first.ID).Row().Scan(&rows))
		require.Zero(t, rows, "a rejected selection must not queue its valid member")
		require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_runs WHERE operation_key=?`, command.OperationKey).Row().Scan(&rows))
		require.Zero(t, rows, "a rejected selection must not retain a run")
	}
	command := domain.TopicMaintenanceCommand{Action: "reassess", OperationKey: uuid.NewString(), TeamID: f.team, EvidenceIDs: []string{second.ID, first.ID}}
	run, err := service.Command(ctx, command, "192.0.2.30", "reassess-test")
	require.NoError(t, err)
	replay, err := service.Command(ctx, command, "192.0.2.30", "reassess-test")
	require.NoError(t, err)
	require.Equal(t, run.ID, replay.ID)
	var audits int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM audit_log WHERE operation='TOPIC_MAINTENANCE_COMMAND' AND entity_id=? AND correlation_id='reassess-test'`, run.ID).Row().Scan(&audits))
	require.Equal(t, 2, audits)
	turn, err := f.store.ClaimMaintenanceTurn(ctx, run.WindowID, time.Now(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	require.Equal(t, run.ID, turn.RunID)
	_, err = f.store.DiscoverMaintenance(ctx, *turn, topic.MaintenancePageSize)
	require.NoError(t, err)
	claim, err := f.store.ClaimMaintenanceBatch(ctx, *turn, run.WindowID, time.Now())
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.ElementsMatch(t, []topic.SourceHandle{first, second}, claim.Sources)
	for _, source := range claim.Sources {
		require.Empty(t, claim.PriorAssignmentHashes[topic.SourceKey(source)], "only explicit reassessment bypasses the accepted outcome")
	}
	if fail {
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, topic.OrganizationResult{}, "provider_unavailable", time.Now()))
		require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn))
		command.OperationKey = uuid.NewString()
		_, err = service.Command(ctx, command, "192.0.2.30", "reassess-test")
		require.ErrorIs(t, err, topic.ErrInvalid)
		var retained int
		require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_sources WHERE team_id=?::uuid AND status='failed' AND last_run_id=?::uuid`, f.team, run.ID).Row().Scan(&retained))
		require.Equal(t, 2, retained)
		_, err = service.Command(ctx, domain.TopicMaintenanceCommand{Action: "retry", OperationKey: uuid.NewString(), RetryRunID: run.ID, MaxBatches: 1}, "192.0.2.30", "retry-test")
		require.NoError(t, err)
		return
	}
	result := topic.OrganizationResult{Current: true, IsolatedOutcomes: true}
	for _, source := range claim.Sources {
		require.Empty(t, claim.PriorAssignmentHashes[topic.SourceKey(source)])
		snapshot, err := f.store.ReadSources(ctx, f.team, []topic.SourceHandle{source})
		require.NoError(t, err)
		fingerprint, err := topic.SourceFingerprint(snapshot[0])
		require.NoError(t, err)
		outcome, err := f.store.CommitMaintenanceItemAssignment(topic.WithMaintenanceClaim(ctx, *claim), *claim, assignment.Publication{EvidenceID: source.ID, ExpectedFingerprint: fingerprint,
			Outcome: assignment.Outcome{Text: topic.SourceDisplayText(snapshot[0]), Method: "decision", InputHash: testHash("reassessed:" + source.ID)}})
		require.NoError(t, err)
		require.Equal(t, "uncategorized", outcome.Status)
		result.Outcomes = append(result.Outcomes, outcome)
	}
	require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, result, "", time.Now()))
	for _, source := range claim.Sources {
		var status string
		var forced bool
		require.NoError(t, f.admin.Raw(`SELECT status,force_reassessment FROM topic_maintenance_sources WHERE team_id=?::uuid AND source_id=?`, f.team, source.ID).Row().Scan(&status, &forced))
		require.Equal(t, "uncategorized", status)
		require.False(t, forced)
	}
	require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn))
	turn, err = f.store.ClaimMaintenanceTurn(topic.WithEquivalenceStage(ctx), run.WindowID, time.Now(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	if turn.TeamID != f.team {
		require.Equal(t, other.team, turn.TeamID)
		require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn))
		turn, err = f.store.ClaimMaintenanceTurn(topic.WithEquivalenceStage(ctx), run.WindowID, time.Now(), time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
	}
	require.Equal(t, f.team, turn.TeamID)
	eq, err := f.store.ClaimMaintenanceEquivalence(ctx, *turn, run.WindowID, time.Now())
	require.NoError(t, err)
	require.NotNil(t, eq)
	require.Contains(t, eq.Sources, first)
	require.Contains(t, eq.Sources, second)
	eq.Participants = []string{first.ID, second.ID}
	require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, *eq, uuid.NewString(), 1, 100, 100, time.Now()))
	// Only the second Evidence gains a new occurrence. Both assignment
	// revisions advance while the dispatched comparisons are in flight.
	command.OperationKey = uuid.NewString()
	command.EvidenceIDs = []string{first.ID}
	_, err = service.Command(ctx, command, "192.0.2.30", "reassess-while-comparing")
	require.NoError(t, err)
	require.NoError(t, f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error { return appendMaintenanceOccurrence(tx, f, second) }))
	revalidationRefresh(t, f, second)
	require.NoError(t, f.store.expireOverdueMaintenanceBatches(ctx, eq.LeaseUntil.Add(time.Minute)))
	page, err := f.store.ListTopicWork(ctx, "equivalence", eq.RunID, "failed", 0, 10)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, first.ID, page.Items[0].ID)
	require.Equal(t, "uncertain", page.Items[0].Dispatch)
	var pending bool
	require.NoError(t, f.admin.Raw(`SELECT equivalence_status='pending' AND fingerprint<>? FROM topic_maintenance_sources WHERE team_id=?::uuid AND source_id=?`, eq.Fingerprints[topic.SourceKey(second)], f.team, second.ID).Row().Scan(&pending))
	require.True(t, pending)
}

func TestOntologyMaintenancePrivateGenerationAndABCIsolation(t *testing.T) {
	f := newOrganizationFixture(t)
	other := maintenanceOtherTeam(t, f)
	ctx := context.Background()
	shared := f.organizationEvidence(t, 1, "Owner B shared fact.", nil)
	private := &domain.Credential{ID: uuid.New(), TeamID: uuid.MustParse(f.team), Name: "private", KeyHash: "synthetic-" + uuid.NewString(), KeyPrefix: uuid.NewString()[:24], KeySuffix: "test", Scopes: []string{"read", "write"}}
	require.NoError(t, access.NewCredentialRepository(f.app, f.rls, nil).CreateCredential(ctx, private))
	privateCtx := requestctx.WithAllowedSpaces(ctx, []domain.MemorySpaceAccess{{ID: private.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: private.MemorySpaceGeneration}})
	privateResult, err := f.knowledge.CreateIngestForTest(privateCtx, knowledge.CreateIngestInput{TeamID: f.team, OwnerProfileID: private.ID.String(), SpaceID: private.MemorySpaceID.String(), SpaceGeneration: private.MemorySpaceGeneration, Evidence: []knowledge.EvidenceInput{{Content: "Private source must remain excluded."}}})
	require.NoError(t, err)
	other.organizationEvidence(t, 0, "Actor C other-team fact.", nil)
	config := maintenanceSettings(t, f)
	service, _ := maintenanceServiceFixture(t, f, config, nil)
	drainMaintenance(t, service)
	var privateCount int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_sources WHERE source_id=?`, privateResult.Evidence[0].FragmentID).Row().Scan(&privateCount))
	require.Zero(t, privateCount)
	for _, owner := range []int{0, 1} {
		var count int
		require.NoError(t, f.rls.WithTeamTx(f.actor(owner, "member"), f.app, f.team, func(tx *gorm.DB) error {
			return tx.Raw(`SELECT count(*) FROM topic_maintenance_sources WHERE team_id=?::uuid AND source_id=?`, f.team, shared.ID).Row().Scan(&count)
		}))
		require.Equal(t, 1, count)
	}
	var leaked int
	require.NoError(t, f.rls.WithTeamTx(other.actor(0, "manager"), f.app, other.team, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM topic_maintenance_sources WHERE team_id=?::uuid`, f.team).Row().Scan(&leaked)
	}))
	require.Zero(t, leaked)
	_, err = service.Status(other.actor(0, "manager"))
	require.ErrorIs(t, err, topic.ErrUnauthorized)
	require.NoError(t, f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error {
		return tx.Exec(`UPDATE memory_spaces SET generation=generation+1 WHERE team_id=?::uuid AND id=?::uuid`, f.team, f.space).Error
	}))
	f.generation++
	f.organizationEvidence(t, 1, "New generation shared fact.", nil)
	drainMaintenance(t, service)
	var oldLive int
	require.NoError(t, f.rls.WithTeamTx(ctx, f.app, f.team, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM topic_maintenance_sources WHERE team_id=?::uuid AND space_generation<?`, f.team, f.generation).Row().Scan(&oldLive)
	}))
	require.Zero(t, oldLive)
	var current int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_batches WHERE team_id=?::uuid AND space_generation=? AND status='completed'`, f.team, f.generation).Row().Scan(&current))
	require.Greater(t, current, 0)
}

func TestOntologyMaintenanceMarkerFrameRLS(t *testing.T) {
	f := newOrganizationFixture(t)
	other := maintenanceOtherTeam(t, f)
	old := maintenanceEvidence(t, f, "Historical marker")
	peer := maintenanceEvidence(t, other, "Other-team marker")
	require.NoError(t, f.rls.WithSystemTx(context.Background(), f.app, func(tx *gorm.DB) error {
		return tx.Exec(`UPDATE memory_spaces SET generation=generation+1 WHERE team_id=?::uuid AND id=?::uuid`, f.team, f.space).Error
	}))
	f.generation++
	current := maintenanceEvidence(t, f, "Current marker")
	inspect := func(tx *gorm.DB) error {
		var visible, historical, crossTeam int
		err := tx.Raw(`SELECT count(DISTINCT anchor_id) FILTER (WHERE anchor_id=?),count(*) FILTER (WHERE anchor_id=?),count(*) FILTER (WHERE anchor_id=?) FROM topic_maintenance_markers`, current.ID, old.ID, peer.ID).Row().Scan(&visible, &historical, &crossTeam)
		if err != nil {
			return err
		}
		require.Equal(t, 1, visible)
		require.Zero(t, historical)
		require.Zero(t, crossTeam)
		return nil
	}
	for _, owner := range []int{0, 1} {
		ctx := f.actor(owner, "member")
		require.NoError(t, f.rls.WithTeamTx(ctx, f.app, f.team, inspect))
		require.NoError(t, f.rls.WithTeamProfileTx(ctx, f.app, f.team, f.owners[owner], func(tx *gorm.DB) error {
			if err := inspect(tx); err != nil {
				return err
			}
			if err := tx.Exec(`UPDATE topic_maintenance_markers SET cursor='expanded' WHERE anchor_kind='evidence_fragments' AND anchor_id=?`, current.ID).Error; err != nil {
				return err
			}
			if err := tx.Exec(`SELECT dense_mem_enqueue_topic_marker(?::uuid,?::uuid,?,'evidence_fragments',?,'evidence',?)`, f.team, f.space, f.generation, current.ID, current.ID).Error; err != nil {
				return err
			}
			var cursor string
			if err := tx.Raw(`SELECT cursor FROM topic_maintenance_markers WHERE anchor_kind='evidence_fragments' AND anchor_id=?`, current.ID).Row().Scan(&cursor); err != nil {
				return err
			}
			require.Empty(t, cursor)
			return nil
		}))
		err := f.rls.WithTeamProfileTx(ctx, f.app, f.team, f.owners[owner], func(tx *gorm.DB) error {
			return tx.Exec(`INSERT INTO topic_maintenance_markers(team_id,shared_space_id,space_generation,anchor_kind,anchor_id,target_kind,target_id) VALUES (?::uuid,?::uuid,?,'evidence_fragments',?,'evidence',?)`, f.team, f.space, f.generation-1, uuid.NewString(), old.ID).Error
		})
		require.ErrorContains(t, err, "row-level security")
	}
	require.NoError(t, f.rls.WithTeamProfileTx(other.actor(0, "member"), f.app, other.team, other.owners[0], func(tx *gorm.DB) error {
		var leaked int
		if err := tx.Raw(`SELECT count(*) FROM topic_maintenance_markers WHERE team_id=?::uuid`, f.team).Row().Scan(&leaked); err != nil {
			return err
		}
		require.Zero(t, leaked)
		return nil
	}))
	for _, mode := range []string{"system", "migration"} {
		require.NoError(t, f.rls.WithSystemTx(context.Background(), f.app, func(tx *gorm.DB) error {
			if err := tx.Exec(`SELECT set_config('app.tx_mode',?,true)`, mode).Error; err != nil {
				return err
			}
			var visible int
			if err := tx.Raw(`SELECT count(DISTINCT anchor_id) FROM topic_maintenance_markers WHERE anchor_id IN (?,?,?)`, current.ID, old.ID, peer.ID).Row().Scan(&visible); err != nil {
				return err
			}
			require.Equal(t, 3, visible)
			return nil
		}))
	}
}
