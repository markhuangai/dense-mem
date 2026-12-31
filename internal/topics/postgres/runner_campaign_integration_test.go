//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/topics"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
)

func runnerMaintenanceSnapshot(t *testing.T, f *ontologyFixture) (evalharness.NativeObservation, []byte) {
	t.Helper()
	ctx := context.Background()
	pool, err := f.admin.DB()
	require.NoError(t, err)
	var raw []byte
	require.NoError(t, pool.QueryRowContext(ctx, evalharness.MaintenanceSnapshotSQL, f.team, f.owners[0], f.space, f.generation, f.credentials[0].ID).Scan(&raw))
	var observation evalharness.NativeObservation
	require.NoError(t, json.Unmarshal(raw, &observation))
	observation.TopicMaintenance, err = f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	return observation, raw
}

// Hide exactly one receipt from the real snapshot query on this connection.
// Rollback removes the projection without mutating the append-only outcomes.
func checkMissingEquivalence(t *testing.T, f *ontologyFixture, original evalharness.NativeObservation, position int) {
	t.Helper()
	ctx := t.Context()
	pool, err := f.admin.DB()
	require.NoError(t, err)
	tx, err := pool.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	var assessmentID, key string
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT a.assessment_id::text,e.operation_key
 FROM public.evidence_equivalence_outcomes e JOIN topic_maintenance_attempts a
 ON e.operation_key='equivalence:'||a.batch_id::text||':'||a.participants[$2::int]
 WHERE e.team_id=$1::uuid AND a.call_kind='verify' AND a.attempt=1 AND cardinality(a.participants)>1
 ORDER BY a.assessment_id LIMIT 1`, f.team, position).Scan(&assessmentID, &key))
	_, err = tx.ExecContext(ctx, `CREATE TEMP TABLE evidence_equivalence_outcomes ON COMMIT DROP AS
 SELECT * FROM public.evidence_equivalence_outcomes
 WHERE team_id<>$1::uuid OR operation_key IS DISTINCT FROM $2`, f.team, key)
	require.NoError(t, err)
	var hidden int
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM public.evidence_equivalence_outcomes)-
 (SELECT count(*) FROM pg_temp.evidence_equivalence_outcomes)`).Scan(&hidden))
	require.Equal(t, 1, hidden)
	var raw []byte
	require.NoError(t, tx.QueryRowContext(ctx, evalharness.MaintenanceSnapshotSQL, f.team, f.owners[0], f.space, f.generation, f.credentials[0].ID).Scan(&raw))
	var observed evalharness.NativeObservation
	require.NoError(t, json.Unmarshal(raw, &observed))
	require.Len(t, observed.ProviderAttempts, len(original.ProviderAttempts))
	// The same outcome can also serve a one-participant screen. Only the
	// selected verification attempt proves the all-participant check.
	terminal := func(snapshot evalharness.NativeObservation) bool {
		for _, a := range snapshot.ProviderAttempts {
			if a.AssessmentID == assessmentID && a.Number == 1 {
				return a.Terminal
			}
		}
		t.Fatal("missing multi-participant verification attempt")
		return false
	}
	require.True(t, terminal(original))
	require.False(t, terminal(observed))
}

func TestRunnerCampaignTerminalUnknownUsageAndReceiptIdentity(t *testing.T) {
	t.Run("overlapping generative pairs require a merge or an assessment", func(t *testing.T) {
		d := newConsolidationDeferral(t, 3)
		limits := maintenanceFixtureLimits()
		transport := communityPlacementTransport(func(ctx context.Context, req modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
			if err := modelprovider.NotifyAdmission(ctx); err != nil {
				return modelprovider.StructuredResult{}, err
			}
			return modelprovider.StructuredResult{Content: `{"equivalent":true}`}, nil
		})
		service := topics.NewMaintenanceService(topics.MaintenanceDependencies{
			Repository: d.f.store, Config: maintenanceSettings(t, d.f), Consolidation: d.f.store,
			Placement: topics.CommunityAssessor{Transport: transport, Limits: limits}, ProviderTimeout: time.Minute,
			Organizer: func(model string, capacity int64, _ assessment.AttemptAccounting) *topics.Service {
				return topics.NewService(nil, assessment.NewProvider(nil, model, limits, int(capacity)))
			},
		})
		progress, err := service.RunTurn(t.Context())
		require.NoError(t, err)
		require.True(t, progress)
		require.Len(t, d.assessments(t), 1)
		observed, _ := runnerMaintenanceSnapshot(t, d.f)
		require.Greater(t, len(observed.ProviderAttempts), 1)
		for _, a := range observed.ProviderAttempts {
			require.True(t, a.Terminal)
		}
		require.NoError(t, d.f.admin.Exec("DELETE FROM topic_consolidation_assessments WHERE team_id=?::uuid", d.f.team).Error)
		missing, _ := runnerMaintenanceSnapshot(t, d.f)
		for _, a := range missing.ProviderAttempts {
			require.False(t, a.Terminal)
		}
	})
	t.Run("explicit Decision zero output", func(t *testing.T) {
		x := newFinalizationFixture(t)
		pool, err := x.f.admin.DB()
		require.NoError(t, err)
		n := evalharness.Native{DB: pool, Scope: evalharness.Scope{TeamID: x.f.team, SpaceID: x.f.space, Generation: x.f.generation}}
		claim := *x.claim
		claim.Participants = []string{claim.Sources[0].ID}
		// Each read covers all attempts admitted so far in this batch.
		for i, tc := range []struct {
			kind, policy, revision         string
			input, total, partial, unknown int
		}{
			{"decision", "topic_assignment", "rev-1", 100, 100, 0, 0},
			{"screen", "evidence_equivalence", "rev-1", 100, 100, 0, 0},
			{"screen", "evidence_equivalence_v1", "", 100, 100, 1, 0},
			{"decision", "topic_assignment", "rev-1", 0, 0, 1, 1},
			{"decision", "topic_assignment", "rev-1", 100, 99, 2, 1},
		} {
			id := uuid.NewString()
			claim.CallKind = tc.kind
			claim.RequestIdentity = &modelprovider.RequestIdentity{Provider: "openai", Model: "fixture", Policy: tc.policy, SettingsVersion: tc.revision, RequestHash: testHash(id)}
			require.NoError(t, x.f.store.AdmitMaintenanceAttempt(t.Context(), claim, id, 1, 100, 1, time.Now()))
			require.NoError(t, x.f.store.ReconcileMaintenanceAttempt(t.Context(), claim, id, topic.AssessmentAttempt{Number: 1, ReportedInputTokens: tc.input, ReportedTotalTokens: tc.total, ReportedUsageAvailable: tc.total > 0}))
			phase, err := n.TopicPhaseForTest(t.Context())
			require.NoError(t, err)
			u := phase.Stages[claim.Kind]
			require.NotNil(t, u)
			require.EqualValues(t, i+1, u.Requests)
			require.EqualValues(t, tc.partial, u.Partial)
			require.EqualValues(t, tc.unknown, u.Unknown)
		}
	})
	for _, mode := range []string{"unknown_usage", "failed_unknown_usage"} {
		t.Run(mode, func(t *testing.T) {
			x := newFinalizationFixture(t)
			canonical := x.f.canonicalSnapshot(t)
			x.stageOutcome(t, mode)
			before, raw := runnerMaintenanceSnapshot(t, x.f)
			require.Positive(t, before.TopicMaintenance.Usage.UnavailableUsageAttempts)
			require.Zero(t, before.TopicMaintenance.Usage.UnreconciledAttempts)
			require.Positive(t, before.ActiveBatches, "unfinished durable work must block capture")
			require.NoError(t, x.f.store.CompleteMaintenanceBatch(context.Background(), *x.claim, x.result, x.result.FailureCode, time.Now()))
			completed, retained := runnerMaintenanceSnapshot(t, x.f)
			require.Zero(t, completed.ActiveBatches)
			measurement, err := evalharness.MeasureAttempts(completed.ProviderAttempts)
			require.NoError(t, err)
			require.Equal(t, len(completed.ProviderAttempts), measurement.UnknownUsage)
			require.Zero(t, measurement.Unfinished)
			require.Equal(t, canonical, x.f.canonicalSnapshot(t))
			var existing map[string]any
			require.NoError(t, json.Unmarshal(retained, &existing))
			require.NotEqual(t, string(raw), string(retained))
			require.NoError(t, x.f.admin.Exec(`INSERT INTO historical_organization_assessments(team_id,shared_space_id,space_generation,operation_key,assessment_id,input_hash,batch_hash,body)
			 SELECT team_id,shared_space_id,space_generation,?,assessment_id,input_hash,batch_hash,body FROM historical_organization_assessments WHERE operation_key=?`, "different-operation:"+uuid.NewString(), "maintenance:"+x.claim.ID).Error)
			joined, _ := runnerMaintenanceSnapshot(t, x.f)
			require.Equal(t, completed.ProviderAttempts, joined.ProviderAttempts, "assessment ID reuse must not multiply durable attempts")
			if mode == "failed_unknown_usage" {
				require.Positive(t, completed.TopicMaintenance.Counts.Failed)
				require.False(t, completed.TopicMaintenance.CoverageComplete)
			}
		})
	}
}

func TestRunnerCampaignCapacityActivationAndPausedAdmission(t *testing.T) {
	for _, capacity := range []int{4, 8} {
		t.Run(fmt.Sprint(capacity), func(t *testing.T) {
			f := newOrganizationFixture(t)
			concurrencySources(t, f)
			config := concurrencyConfig(t, f, capacity, capacity)
			window := maintenanceWindow(t, f, config)
			before := f.canonicalSnapshot(t)
			ctx := context.Background()
			_, err := f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "pause", OperationKey: uuid.NewString()}, time.Now(), nil)
			require.NoError(t, err)
			claim, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), time.Minute)
			require.ErrorIs(t, err, topic.ErrMaintenancePaused)
			require.Nil(t, claim)
			active, _ := runnerMaintenanceSnapshot(t, f)
			require.Equal(t, capacity, active.TopicMaintenance.Window.Policy.MaxConcurrency)
			require.Equal(t, capacity, active.TopicMaintenance.Window.Policy.TeamConcurrency(f.team))
			nextCapacity := 4
			if capacity == 4 {
				nextCapacity = 8
			}
			_, err = config.UpdateTopicMaintenanceSettings(ctx, map[string]string{domain.AppConfigTopicMaintenanceConcurrency: fmt.Sprint(nextCapacity), domain.AppConfigTopicMaintenanceTeamConcurrency: fmt.Sprint(nextCapacity)}, "control", "", "")
			require.NoError(t, err)
			queued, _ := runnerMaintenanceSnapshot(t, f)
			require.Equal(t, active.TopicMaintenance.Window.Policy, queued.TopicMaintenance.Window.Policy, "pending settings cannot be reported as effective capacity")
			policy, err := config.TopicMaintenanceRuntimeConfig(ctx)
			require.NoError(t, err)
			next, err := f.store.EnsureMaintenanceWindow(ctx, policy, window.EndsAt)
			require.NoError(t, err)
			require.Equal(t, nextCapacity, next.Policy.MaxConcurrency)
			require.Equal(t, nextCapacity, next.Policy.TeamConcurrency(f.team))
			require.Equal(t, before, f.canonicalSnapshot(t))
		})
	}
}
