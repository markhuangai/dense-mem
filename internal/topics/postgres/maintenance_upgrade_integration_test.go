//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setHistoricalMaintenanceEnabled(t *testing.T, f *ontologyFixture, enabled bool) {
	t.Helper()
	require.NoError(t, f.admin.Exec(`INSERT INTO app_config(key,value) VALUES('ONTOLOGY_MAINTENANCE_ENABLED',?::boolean::text)
		ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value`, enabled).Error)
}

func seedHistoricalAssessment(t *testing.T, f *ontologyFixture, handle topic.SourceHandle) topic.OrganizationReceipt {
	t.Helper()
	id := uuid.NewString()
	model := assessment.NewProvider(nil, "historical-fixture-model", assessor.DefaultSemanticAssessmentLimits(), 300000).Identity()
	input := topic.OrganizationInput{OperationKey: "equivalence:historical-assessment", Sources: []topic.SourceHandle{handle}}
	inputHash, err := topic.OrganizationInputHash(input, model)
	require.NoError(t, err)
	sources := []topic.SourceDependency{f.source(t, handle)}
	batchHash, err := topic.OrganizationBatchHash(sources, model)
	require.NoError(t, err)
	contextHash, err := topic.OrganizationContextHash(topic.OrganizationContext{})
	require.NoError(t, err)
	receipt := topic.OrganizationReceipt{ID: id, OperationKey: input.OperationKey, InputHash: inputHash, BatchHash: batchHash, ContextHash: contextHash, ProviderIdentity: model, Sources: sources,
		Result: topic.OrganizationResult{AssessmentID: id, Current: true, Outcomes: []topic.OrganizationOutcome{{Source: handle, Status: "unchanged"}}}}
	require.NoError(t, topic.ValidateOrganizationReceipt(receipt))
	body, err := json.Marshal(receipt)
	require.NoError(t, err)
	require.NoError(t, f.rls.WithSystemTx(context.Background(), f.app, func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO ontology_assessments(team_id,shared_space_id,space_generation,operation_key,assessment_id,input_hash,batch_hash,body) VALUES(?,?,?,?,?,?,?,?::jsonb)`,
			f.team, f.space, f.generation, receipt.OperationKey, id, inputHash, batchHash, string(body)).Error
	}))
	return receipt
}

func upgradedPlacementFixture(t *testing.T, changeParent bool, neighbors ...topic.Record) *ontologyFixture {
	t.Helper()
	ctx := t.Context()
	f := newOntologyFixtureWithInstaller(t, func(db *gorm.DB) {
		require.NoError(t, storage.RunV2Fixture(ctx, db, "headings"))
	})
	var changes []topic.Change
	for _, name := range []string{"linked", "unlinked", "resolved", "retired"} {
		changes = append(changes, topic.Change{Record: testTopic(name)})
	}
	changes[1].Record.Definition.Description = "Citrus seedlings"
	for _, neighbor := range neighbors {
		changes = append(changes, topic.Change{Record: neighbor})
	}
	// Use the publication revision directly. ListRecords reads placement
	// holds, which do not exist on the pre-upgrade schema.
	manager := f.actor(0, "manager")
	seed, err := f.store.PublishManager(manager, f.team, testPublication(uuid.NewString(), 0, changes...))
	require.NoError(t, err)
	require.NoError(t, f.admin.Exec(`UPDATE topics SET retired=true WHERE topic_key='retired';
 INSERT INTO topic_maintenance_community_work(team_id,shared_space_id,space_generation,topic_id,topic_version,ready_at)
 SELECT team_id,shared_space_id,space_generation,topic_id,definition_version,now()-interval '1 day' FROM topics
 ON CONFLICT(team_id,shared_space_id,space_generation,topic_id) DO UPDATE SET ready_at=excluded.ready_at;
 WITH win AS (INSERT INTO topic_maintenance_windows(window_id,starts_at,ends_at,policy)
 VALUES(gen_random_uuid(),now()-interval '2 days',now()-interval '1 day','{"max_concurrency":1,"team_max_concurrency":1,"context_window_tokens":8192}') RETURNING window_id),
 run AS (INSERT INTO topic_maintenance_runs(run_id,window_id,operation_key,request_hash,command,kind,status,max_batches,created_at,updated_at)
 SELECT gen_random_uuid(),window_id,'placement-history','fixture','{}','run','failed',1,now(),now() FROM win RETURNING run_id,window_id),
 batch AS (INSERT INTO topic_maintenance_batches(batch_id,run_id,window_id,team_id,shared_space_id,space_generation,lease_token,lease_until,sources,revisions,status,created_at,completed_at,batch_kind,community_topic_id)
 SELECT gen_random_uuid(),run_id,window_id,team_id,shared_space_id,space_generation,gen_random_uuid(),now(),'[]','{}','completed',now(),now(),'community',topic_id FROM topics CROSS JOIN run WHERE topic_key='linked' RETURNING batch_id,community_topic_id)
 INSERT INTO community_placement_outcomes(team_id,shared_space_id,space_generation,operation_id,topic_id,topic_version,input_hash,method,status,created_at)
 SELECT team_id,shared_space_id,space_generation,batch_id,topic_id,definition_version,'historical','fixture','failed',now()-interval '1 hour' FROM topics LEFT JOIN batch ON topic_id=community_topic_id
 WHERE topic_key IN ('linked','unlinked','resolved','retired');
 INSERT INTO community_placement_outcomes(team_id,shared_space_id,space_generation,topic_id,topic_version,input_hash,method,status)
 SELECT team_id,shared_space_id,space_generation,topic_id,definition_version,'resolved','fixture','standalone' FROM topics WHERE topic_key='resolved'`).Error)
	if changeParent {
		parent := changes[2].Record
		require.NoError(t, f.admin.Exec("UPDATE topics SET parent_topic_id=?,placement='placed',version=version+1 WHERE topic_id IN (?,?)", parent.ID, changes[0].Record.ID, changes[1].Record.ID).Error)
		require.NoError(t, f.admin.Exec(`UPDATE topic_maintenance_community_work SET parent_topic_id=?,parent_topic_version=1 WHERE topic_id IN (?,?)`, parent.ID, changes[0].Record.ID, changes[1].Record.ID).Error)
		parent.Definition.Description = "Parent edited after placement failure"
		_, err = f.store.PublishManager(manager, f.team, testPublication(uuid.NewString(), seed.Revision, topic.Change{ExpectedVersion: 1, Record: parent}))
		require.NoError(t, err)
		require.NoError(t, f.admin.Exec(`INSERT INTO community_placement_outcomes(team_id,shared_space_id,space_generation,topic_id,topic_version,input_hash,method,status)
 SELECT team_id,shared_space_id,space_generation,topic_id,definition_version,'after-parent-edit','fixture','failed' FROM topics WHERE topic_key='unlinked'`).Error)
	}

	require.NoError(t, storage.RunV2Checkpoint(ctx, f.admin))
	require.NoError(t, storage.RunUp(ctx, f.admin))
	return f
}

func TestOntologyMaintenanceUpgradePreservesHistoryAndAdmission(t *testing.T) {
	t.Run("historical batch evidence requires one matching source and stage", func(t *testing.T) {
		f := newOrganizationFixture(t)
		source := maintenanceEvidence(t, f, "Historical comparison")
		_, claim := maintenanceClaim(t, f, maintenanceWindow(t, f, maintenanceSettings(t, f)))
		require.NoError(t, f.admin.Exec(`UPDATE topic_maintenance_batches SET status='completed',completed_at=now() WHERE batch_id=?::uuid`, claim.ID).Error)
		require.NoError(t, f.admin.Exec(`UPDATE topic_maintenance_sources SET equivalence_status='failed',equivalence_last_run_id=?::uuid WHERE team_id=?::uuid AND source_id=?`, claim.RunID, f.team, source.ID).Error)
		for matches := 0; matches <= 2; matches++ {
			if matches > 0 {
				require.NoError(t, f.admin.Exec(`INSERT INTO topic_maintenance_batches(batch_id,run_id,window_id,team_id,shared_space_id,space_generation,lease_token,lease_until,sources,revisions,status,created_at,completed_at,batch_kind,failure_code)
 SELECT gen_random_uuid(),run_id,window_id,team_id,shared_space_id,space_generation,gen_random_uuid(),lease_until,sources,revisions,status,created_at,completed_at,'equivalence','request_invalid' FROM topic_maintenance_batches WHERE batch_id=?::uuid`, claim.ID).Error)
			}
			page, err := f.store.ListTopicWork(t.Context(), "equivalence", claim.RunID, "failed", 0, 10)
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			item := page.Items[0]
			require.Equal(t, "unknown", item.Dispatch)
			require.Equal(t, "history_unavailable", item.Reason)
			require.Nil(t, item.Attempts)
			if matches == 1 {
				require.NotEmpty(t, item.BatchID)
				require.NotNil(t, item.UpdatedAt)
				require.Equal(t, "request_invalid", item.BatchFailure)
			} else {
				require.Empty(t, item.BatchID)
				require.Nil(t, item.UpdatedAt)
				require.Empty(t, item.BatchFailure)
			}
		}
	})
	t.Run("a material parent edit invalidates an older placement failure", func(t *testing.T) {
		f := upgradedPlacementFixture(t, true)
		var ready bool
		require.NoError(t, f.admin.Raw(`SELECT q.ready_at<=statement_timestamp() AND q.parent_topic_version=1 AND parent.material_definition_version=2
 AND NOT EXISTS(SELECT FROM topic_maintenance_work w WHERE w.team_id=q.team_id AND w.topic_id=q.topic_id AND w.stage='community')
 FROM topic_maintenance_community_work q JOIN topics child USING(team_id,shared_space_id,space_generation,topic_id)
 JOIN topics parent ON parent.team_id=q.team_id AND parent.topic_id=q.parent_topic_id WHERE child.topic_key='linked'`).Row().Scan(&ready))
		require.True(t, ready)
		var held bool
		require.NoError(t, f.admin.Raw(`SELECT w.historical AND w.next_at IS NULL AND w.parent_identity=concat_ws(':',q.parent_topic_id,2,false)
 FROM topic_maintenance_work w JOIN topic_maintenance_community_work q USING(team_id,shared_space_id,space_generation,topic_id)
 JOIN topics child USING(team_id,shared_space_id,space_generation,topic_id)
 WHERE child.topic_key='unlinked' AND w.stage='community'`).Row().Scan(&held))
		require.True(t, held, "failure after the parent edit must stay held")
	})
	for _, correction := range []string{"installed parent", "child without a parent"} {
		t.Run("recover unlinked hold by correcting "+correction, func(t *testing.T) {
			// The legacy catalog already includes a plausible rejected parent.
			// Only the failure was retained, so its target cannot be recovered.
			candidate, unrelated := testTopic("candidate-b"), testTopic("unrelated")
			candidate.Definition.Description = "Citrus plants"
			f := upgradedPlacementFixture(t, correction == "installed parent", candidate, unrelated)
			ctx := t.Context()
			service, _ := maintenanceServiceFixture(t, f, maintenanceSettings(t, f), nil)
			var child, parent string
			require.NoError(t, f.admin.Raw("SELECT topic_id FROM topics WHERE topic_key='unlinked'").Row().Scan(&child))
			require.NoError(t, f.admin.Raw("SELECT topic_id FROM topics WHERE topic_key='resolved'").Row().Scan(&parent))
			edit := func(id, description string) {
				t.Helper()
				view, err := f.store.GetRecord(ctx, f.team, id, 0)
				require.NoError(t, err)
				view.Record.Definition.Description = description
				revalidationPublish(t, f, topic.Change{ExpectedVersion: view.Record.Version, Record: view.Record})
			}
			checkChild := func(want int) {
				t.Helper()
				var attempts, outcomes int
				require.NoError(t, f.admin.Raw(`SELECT count(*),
 (SELECT count(*) FROM community_placement_outcomes WHERE topic_id=? AND status<>'failed')
 FROM topic_maintenance_attempts a JOIN topic_maintenance_batches b USING(batch_id)
 WHERE b.batch_kind='community' AND NOT a.canceled_before_dispatch AND ?=ANY(a.participants)`, child, child).Row().Scan(&attempts, &outcomes))
				require.Equal(t, want, attempts, "provider participation by this child")
				require.Equal(t, want, outcomes)
			}
			checkChild(0)
			for _, change := range []struct{ id, description string }{{}, {candidate.ID, "Citrus fruit trees"}, {unrelated.ID, "Garden tools"}} {
				if change.id != "" {
					edit(change.id, change.description)
					pending, err := service.Work(ctx, "community", "", "pending", 0, 10)
					require.NoError(t, err)
					require.Len(t, pending.Items, 1)
					require.Equal(t, change.id, pending.Items[0].ID)
				}
				drainMaintenance(t, service)
				checkChild(0)
				page, err := service.Work(ctx, "community", "", "failed", 0, 10)
				require.NoError(t, err)
				var held []string
				for _, item := range page.Items {
					if item.RunID == "" {
						held = append(held, item.ID)
						require.Empty(t, item.ConflictParent)
						require.Empty(t, item.RetryScope)
						require.Nil(t, item.NextAt)
						require.Contains(t, item.Remedy, "leave the hold in place")
					}
				}
				require.Equal(t, []string{child}, held)
			}
			want := []string{child}
			if correction == "installed parent" {
				edit(parent, "All plants in the garden")
				want = append(want, parent)
			} else {
				edit(child, "Indoor citrus seedlings")
			}
			pending, err := service.Work(ctx, "community", "", "pending", 0, 10)
			require.NoError(t, err)
			var ids []string
			for _, item := range pending.Items {
				ids = append(ids, item.ID)
				require.Empty(t, item.RunID)
			}
			require.ElementsMatch(t, want, ids)
			checkChild(0)
			drainMaintenance(t, service)
			checkChild(1)
		})
	}
	t.Run("latest placement outcome controls historical hold", func(t *testing.T) {
		f := upgradedPlacementFixture(t, false)
		ctx := t.Context()
		var keys []string
		require.NoError(t, f.admin.Raw(`SELECT topic_key FROM topic_maintenance_work JOIN topics USING(team_id,shared_space_id,space_generation,topic_id)
 WHERE historical AND attempts IS NULL AND next_at IS NULL AND (run_id IS NULL)=(topic_key='unlinked') ORDER BY topic_key`).Scan(&keys).Error)
		require.Equal(t, []string{"linked", "unlinked"}, keys)
		service, _ := maintenanceServiceFixture(t, f, maintenanceSettings(t, f), nil)
		drainMaintenance(t, service)
		var count int
		require.NoError(t, f.admin.Raw(`SELECT count(*) FROM community_placement_outcomes JOIN topics USING(team_id,shared_space_id,space_generation,topic_id) WHERE topic_key IN ('linked','unlinked')`).Row().Scan(&count))
		require.Equal(t, 2, count)
		page, err := service.Work(ctx, "community", "", "failed", 0, 10)
		require.NoError(t, err)
		require.Len(t, page.Items, 2)
		for _, item := range page.Items {
			require.Nil(t, item.Attempts)
			require.Nil(t, item.NextAt)
			require.NotEmpty(t, item.Remedy)
		}
	})
}

func TestOntologyMaintenanceUpgradePreservesPrivateAndGenerationFences(t *testing.T) {
	t.Run("historical holds respect profile scope", func(t *testing.T) {
		f := upgradedPlacementFixture(t, false)
		other := maintenanceOtherTeam(t, f)
		check := func(owner *ontologyFixture, index int, spaces []domain.MemorySpaceAccess, want int) {
			t.Helper()
			actor, ok := requestctx.ActorFromContext(owner.actor(index, "member"))
			require.True(t, ok)
			actor.AllowedSpaces = spaces
			ctx := requestctx.WithActor(t.Context(), actor)
			require.NoError(t, f.rls.WithTeamProfileTx(ctx, f.app, owner.team, owner.owners[index], func(tx *gorm.DB) error {
				var n int
				if err := tx.Raw("SELECT count(*) FROM topic_maintenance_work WHERE team_id=?::uuid", f.team).Row().Scan(&n); err != nil {
					return err
				}
				require.Equal(t, want, n)
				return nil
			}))
		}
		for i, c := range f.credentials {
			check(f, i, c.MemorySpaces(), 2)
			check(f, i, []domain.MemorySpaceAccess{{ID: c.MemorySpaceID, Generation: c.MemorySpaceGeneration, Kind: domain.MemorySpacePrivate}}, 0)
		}
		check(other, 0, other.credentials[0].MemorySpaces(), 0)
		require.NoError(t, f.admin.Exec("UPDATE memory_spaces SET generation=generation+1 WHERE id=?::uuid", f.space).Error)
		check(f, 0, f.credentials[0].MemorySpaces(), 0)
	})
}
