//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	organization "github.com/markhuangai/dense-mem/internal/topics"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	topiccontract "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestOntologyMaintenanceDiscoveryCommittedDiagnostics(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		t.Run(map[bool]string{false: "commit", true: "rollback"}[rollback], func(t *testing.T) {
			x := newDiscoveryFixture(t, []int{2}, nil, false)
			x.drain(t)
			definitions := coalescingDefinitions(t, x, 2, "overlap")
			enqueueCoalescingMarkers(t, x, definitions)
			if rollback {
				require.NoError(t, x.f.rls.WithSystemTx(t.Context(), x.f.admin, func(tx *gorm.DB) error {
					return tx.Exec(`UPDATE topic_maintenance_sources SET status='organized' WHERE team_id=?::uuid
						AND shared_space_id=?::uuid AND space_generation=? AND source_kind='evidence' AND source_id=?`,
						x.f.team, x.f.space, x.f.generation, x.sources[0].ID).Error
				}))
				topic := x.topic
				topic.Definition.Description = "PostgreSQL revised required definition"
				revalidationPublish(t, x.f, topiccontract.Change{ExpectedVersion: 1, Record: topic})
				require.NoError(t, x.f.admin.Exec(`CREATE FUNCTION reject_discovery_source() RETURNS trigger LANGUAGE plpgsql AS $$
				 BEGIN RAISE EXCEPTION 'synthetic-discovery-secret'; END $$;
				 CREATE TRIGGER reject_discovery_source BEFORE INSERT ON topic_maintenance_sources
				 FOR EACH ROW WHEN (NEW.source_id='00000000-0000-4000-8000-000000000002') EXECUTE FUNCTION reject_discovery_source()`).Error)
			}
			canonical, history, queue, markers := schedulerCanonical(t, x.f), revalidationReceiptHistory(t, x.f), x.queue(t), coalescingMarkerCursors(t, x)
			require.NoError(t, x.f.store.ReleaseMaintenanceTurn(context.Background(), x.turn))
			var output bytes.Buffer
			settings := maintenanceSettings(t, x.f)
			limits := maintenanceFixtureLimits()
			transport, _ := assignmentTestTransport(t, nil, nil)
			assigner := organization.NewAssignmentService(x.f.store, settings, transport, nil, limits, "fixture-model", nil)
			service := organization.NewMaintenanceService(organization.MaintenanceDependencies{
				Repository: x.f.store, Config: settings, DefaultModel: "fixture-model", ProviderTimeout: time.Minute,
				Logger: slog.New(slog.NewJSONHandler(&output, nil)),
				Organizer: func(model string, contextWindowTokens int64, _ assessment.AttemptAccounting) *organization.Service {
					return organization.NewService(x.f.store, assessment.NewProvider(nil, model, limits, int(contextWindowTokens)))
				},
			}).WithTopicProcessing(assigner, assignmentOnlyStore{x.f.store}, nil, organization.CommunityAssessor{}, nil)
			_, err := service.RunTurn(context.Background())
			if rollback {
				require.ErrorContains(t, err, "synthetic-discovery-secret")
				require.Equal(t, markers, coalescingMarkerCursors(t, x))
			} else {
				require.NoError(t, err)
				require.Empty(t, coalescingMarkerCursors(t, x))
			}
			require.NotContains(t, output.String(), "synthetic-discovery-secret")
			require.NotContains(t, output.String(), "PostgreSQL discovery measurement")
			var discovery, preparation map[string]any
			for _, line := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n")) {
				var fields map[string]any
				require.NoError(t, json.Unmarshal(line, &fields))
				switch fields["msg"] {
				case "topic maintenance discovery":
					discovery = fields
				case "topic maintenance preparation":
					preparation = fields
				}
			}
			require.NotEmpty(t, discovery)
			require.NotEmpty(t, preparation)
			require.Equal(t, !rollback, discovery["committed"])
			require.Equal(t, true, preparation["includes_discovery"])
			require.Positive(t, discovery["duration_ms"].(float64))
			require.GreaterOrEqual(t, preparation["duration_ms"].(float64), discovery["duration_ms"].(float64))
			counts, attempted := discovery["counts"].(map[string]any), discovery["attempted"].(map[string]any)
			if rollback {
				for _, value := range counts {
					require.Zero(t, value)
				}
				require.Positive(t, attempted["requeues"])
				require.EqualValues(t, 1, attempted["refreshed_sources"])
				require.NotEmpty(t, discovery["error_code"])
				require.NotEmpty(t, preparation["error_code"])
			} else {
				require.Equal(t, attempted, counts)
				require.EqualValues(t, 2, counts["refreshed_sources"])
				require.EqualValues(t, 2, counts["completed_markers"])
				require.Empty(t, discovery["error_code"])
				for i := range queue {
					require.Equal(t, "pending", queue[i].Status)
					queue[i].Status = "organized"
				}
			}
			require.Equal(t, queue, x.queue(t))
			require.Equal(t, canonical, schedulerCanonical(t, x.f))
			afterHistory := revalidationReceiptHistory(t, x.f)
			if rollback {
				require.Equal(t, history, afterHistory)
			} else {
				require.Equal(t, history, afterHistory)
				batchID, ok := preparation["batch_id"].(string)
				require.True(t, ok)
				require.NotEmpty(t, batchID)
				var completed int
				require.NoError(t, x.f.admin.Raw(`SELECT count(*) FROM topic_maintenance_sources AS source
					JOIN topic_maintenance_batches AS batch ON batch.run_id=source.last_run_id AND batch.team_id=source.team_id
					WHERE batch.batch_id=?::uuid AND source.status='organized' AND source.last_assignment_input_hash<>''`,
					batchID).Row().Scan(&completed))
				require.Equal(t, len(queue), completed)
			}
		})
	}
}
