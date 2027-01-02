//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/markhuangai/dense-mem/internal/settings"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func concurrencyConfig(t *testing.T, f *equivalenceFixture, global, team int) *settings.AppConfigServiceImpl {
	t.Helper()
	config := maintenanceSettings(t, f)
	_, err := config.UpdateEquivalenceMaintenanceSettings(context.Background(), map[string]string{
		domain.AppConfigEquivalenceMaintenanceConcurrency: fmt.Sprint(global), domain.AppConfigEquivalenceMaintenanceTeamConcurrency: fmt.Sprint(team),
	}, "control", "", "")
	require.NoError(t, err)
	return config
}

func concurrencySources(t *testing.T, f *equivalenceFixture) {
	t.Helper()
	for i := range 25 {
		f.organizationEvidence(t, i%len(f.owners), fmt.Sprintf("Parallel cohort shared sentence %d.", i), nil)
	}
}

func assertDisjointClaims(t *testing.T, claims ...*contract.MaintenanceClaim) {
	t.Helper()
	seen := map[string]bool{}
	for _, claim := range claims {
		for _, source := range claim.Sources {
			key := contract.SourceKey(source)
			require.False(t, seen[key], "source owned by two live batches: %s", key)
			seen[key] = true
		}
	}
}

func TestEquivalenceMaintenanceProgressBeyondFormerBudgets(t *testing.T) {
	started := time.Now()
	f := newOrganizationFixture(t)
	teams := []*equivalenceFixture{f, maintenanceOtherTeam(t, f), maintenanceOtherTeam(t, f)}
	for index, team := range teams {
		for i := range 60 {
			team.organizationEvidence(t, i%len(team.owners), fmt.Sprintf("Independent backlog %d sample %d.", index, i), nil)
		}
	}
	config := concurrencyConfig(t, f, 8, 3)
	window := maintenanceWindow(t, f, config)
	before := map[string]map[string]string{}
	for _, team := range teams {
		before[team.team] = team.canonicalSnapshot(t)
	}
	ctx := context.Background()
	var claims []*contract.MaintenanceClaim
	var ids []string
	seen := map[string]bool{}
	for range 8 {
		turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), 3*time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
		for range 8 {
			require.NoError(t, f.store.discoverMaintenanceError(ctx, *turn, contract.MaintenancePageSize))
		}
		claim, err := f.store.ClaimMaintenanceEquivalence(ctx, *turn, window.ID, time.Now())
		require.NoError(t, err)
		require.NotNil(t, claim)
		id := uuid.NewString()
		require.NoError(t, NewStore(f.app, f.rls).AdmitMaintenanceAttempt(ctx, *claim, id, 1, 50000, 65536, time.Now()))
		claims = append(claims, claim)
		ids = append(ids, id)
		seen[claim.TeamID] = true
	}
	require.Len(t, seen, 3)
	assertDisjointClaims(t, claims...)
	blocked, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), time.Minute)
	require.NoError(t, err)
	require.Nil(t, blocked)
	status, err := f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.Equal(t, 8, status.ActiveWork)
	require.EqualValues(t, 8, status.Usage.UnreconciledAttempts)
	var outputCapacity int64
	require.NoError(t, f.admin.Raw(`SELECT sum(max_output_tokens) FROM equivalence_maintenance_attempts WHERE window_id=?::uuid`, window.ID).Row().Scan(&outputCapacity))
	require.Greater(t, outputCapacity, int64(500000), "per-call response capacity is not an aggregate allowance")
	for i, claim := range claims {
		attempt := contract.AssessmentAttempt{Number: 1, ReportedInputTokens: 40000, ReportedOutputTokens: 20000, ReportedTotalTokens: 60000}
		if i == 0 {
			attempt = contract.AssessmentAttempt{Number: 1}
		}
		require.NoError(t, f.store.ReconcileMaintenanceAttempt(ctx, *claim, ids[i], attempt))
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, contract.OrganizationResult{}, "maintenance_paused", time.Now()))
	}
	status, err = f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.Greater(t, status.Usage.ReportedInputTokens, int64(250000))
	require.Greater(t, status.Usage.ReportedOutputTokens, int64(100000))
	require.EqualValues(t, 1, status.Usage.UnavailableUsageAttempts)
	require.Zero(t, status.Usage.UnreconciledAttempts)
	require.Zero(t, status.ActiveWork)
	for _, team := range teams {
		require.Equal(t, before[team.team], team.canonicalSnapshot(t))
	}
	next, err := NewStore(f.app, f.rls).ClaimMaintenanceTurn(ctx, window.ID, time.Now(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, next, "reported totals and completed unknown usage must not stop future work")
	require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *next))
	t.Logf("teams=%d admitted_attempts=%d reported_input=%d reported_output=%d unavailable_usage=%d elapsed=%s", len(seen), len(claims), status.Usage.ReportedInputTokens, status.Usage.ReportedOutputTokens, status.Usage.UnavailableUsageAttempts, time.Since(started))
}

func TestEquivalenceMaintenanceParallelClaimsAndLimits(t *testing.T) {
	f := newOrganizationFixture(t)
	concurrencySources(t, f)
	config := concurrencyConfig(t, f, 3, 2)
	window := maintenanceWindow(t, f, config)
	ctx := context.Background()
	_, first := maintenanceClaim(t, f, window)
	_, second := maintenanceClaim(t, f, window)
	assertDisjointClaims(t, first, second)
	require.LessOrEqual(t, len(first.Sources), contract.MaxOrganizationSources)
	blocked, err := NewStore(f.app, f.rls).ClaimMaintenanceTurn(ctx, window.ID, time.Now().UTC(), time.Minute)
	require.NoError(t, err)
	require.Nil(t, blocked, "the team cap applies across store instances")
	other := maintenanceOtherTeam(t, f)
	other.organizationEvidence(t, 0, "Foreign isolated cohort.", nil)
	turn, err := NewStore(f.app, f.rls).ClaimMaintenanceTurn(ctx, window.ID, time.Now().UTC(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	require.Equal(t, other.team, turn.TeamID, "fair rotation admits a competing team")
	blocked, err = f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now().UTC(), time.Minute)
	require.NoError(t, err)
	require.Nil(t, blocked, "preparation and batch slots share the global cap")
	var leaked int
	require.NoError(t, f.rls.WithTeamTx(other.actor(0, "member"), f.app, other.team, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM equivalence_maintenance_batches WHERE team_id=?::uuid`, f.team).Row().Scan(&leaked)
	}))
	require.Zero(t, leaked)
	require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn))
	require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *first, contract.OrganizationResult{}, "maintenance_paused", time.Now()))

}

func TestEquivalenceMaintenanceParallelWindowPolicy(t *testing.T) {
	f := newOrganizationFixture(t)
	setupMinute := time.Now().UTC().Truncate(time.Minute)
	config := concurrencyConfig(t, f, 4, 1)
	window := maintenanceWindow(t, f, config)
	require.WithinRange(t, window.StartsAt, setupMinute, time.Now().UTC())
	ctx := context.Background()
	var rawBefore string
	require.NoError(t, f.admin.Raw(`SELECT policy::text FROM equivalence_maintenance_windows WHERE window_id=?::uuid`, window.ID).Row().Scan(&rawBefore))
	overrides, err := json.Marshal([]domain.EquivalenceTeamConcurrencyOverride{{TeamID: f.team, MaxConcurrency: 8}})
	require.NoError(t, err)
	_, err = config.UpdateEquivalenceMaintenanceSettings(ctx, map[string]string{domain.AppConfigEquivalenceMaintenanceTeamConcurrency: "2", domain.AppConfigEquivalenceMaintenanceTeamOverrides: string(overrides)}, "control", "", "")
	require.NoError(t, err)
	policy, err := config.EquivalenceMaintenanceRuntimeConfig(ctx)
	require.NoError(t, err)
	same, err := f.store.EnsureMaintenanceWindow(ctx, policy, time.Now())
	require.NoError(t, err)
	require.Equal(t, 1, same.Policy.TeamConcurrency(f.team))
	var rawAfter string
	require.NoError(t, f.admin.Raw(`SELECT policy::text FROM equivalence_maintenance_windows WHERE window_id=?::uuid`, window.ID).Row().Scan(&rawAfter))
	require.Equal(t, rawBefore, rawAfter)
	_, err = f.store.ClaimMaintenanceTurn(ctx, window.ID, window.EndsAt, time.Minute)
	require.ErrorIs(t, err, contract.ErrWindowClosed)
	next, err := f.store.EnsureMaintenanceWindow(ctx, policy, window.EndsAt)
	require.NoError(t, err)
	require.Equal(t, 4, next.Policy.TeamConcurrency(f.team))
	require.Equal(t, 2, next.Policy.TeamConcurrency(uuid.NewString()))
	_, err = config.UpdateEquivalenceMaintenanceSettings(ctx, map[string]string{domain.AppConfigEquivalenceMaintenanceTeamOverrides: "[]"}, "control", "", "")
	require.NoError(t, err)
	policy, err = config.EquivalenceMaintenanceRuntimeConfig(ctx)
	require.NoError(t, err)
	last, err := f.store.EnsureMaintenanceWindow(ctx, policy, next.EndsAt)
	require.NoError(t, err)
	require.Equal(t, 2, last.Policy.TeamConcurrency(f.team))
}

func TestEquivalenceMaintenanceParallelDefaultAndManualBound(t *testing.T) {
	f := newOrganizationFixture(t)
	concurrencySources(t, f)
	config := concurrencyConfig(t, f, 3, 1)
	window := maintenanceWindow(t, f, config)
	ctx := context.Background()
	command, err := f.store.MaintenanceCommand(ctx, domain.EquivalenceMaintenanceCommand{OperationKey: uuid.NewString(), Action: "run", MaxBatches: 1}, time.Now(), nil)
	require.NoError(t, err)
	_, first := maintenanceClaim(t, f, window)
	require.Equal(t, command.ID, first.RunID)
	blocked, err := NewStore(f.app, f.rls).ClaimMaintenanceTurn(ctx, window.ID, time.Now(), time.Minute)
	require.NoError(t, err)
	require.Nil(t, blocked, "global concurrency alone must preserve serial team behavior")
	require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *first, contract.OrganizationResult{}, "maintenance_paused", time.Now()))
	_, second := maintenanceClaim(t, f, window)
	require.NotEqual(t, command.ID, second.RunID)
	var manualBatches int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM equivalence_maintenance_batches WHERE run_id=?::uuid`, command.ID).Row().Scan(&manualBatches))
	require.Equal(t, 1, manualBatches)
}

func TestEquivalenceMaintenanceParallelClosureAndLeaseRecovery(t *testing.T) {
	f := newOrganizationFixture(t)
	a := f.organizationEvidence(t, 0, "Alphaquartz", nil)
	config := concurrencyConfig(t, f, 3, 3)
	window := maintenanceWindow(t, f, config)
	ctx := context.Background()
	_, first := maintenanceClaim(t, f, window)
	require.Equal(t, []contract.SourceHandle{a}, first.Sources)
	b := f.organizationEvidence(t, 0, "Alphaquartz", nil)
	c := f.organizationEvidence(t, 0, "Gammacitrine", nil)
	group := contract.Record{ID: uuid.NewString(), Kind: contract.EvidenceGroup, Group: &contract.Group{Members: []contract.SourceHandle{a, b}}, Sources: []contract.SourceDependency{f.source(t, a), f.source(t, b)}}
	_, err := f.store.PublishAutomatic(ctx, f.team, testPublication("group-inflight", 0, contract.Change{Record: group}))
	require.NoError(t, err)
	_, second := maintenanceClaim(t, f, window)
	require.ElementsMatch(t, []contract.SourceHandle{b, c}, second.Sources)
	assertDisjointClaims(t, first, second)
	seedOrganizationVectors(t, f, []contract.SourceHandle{a, b})
	neighborhoods, err := f.store.ReadEquivalenceNeighborhoods(ctx, *second)
	require.NoError(t, err)
	require.Len(t, neighborhoods, 2)
	for _, neighborhood := range neighborhoods {
		if neighborhood.Seed == b {
			require.NoError(t, neighborhood.Failure)
			require.ElementsMatch(t, []contract.SourceHandle{a, b}, neighborhood.Sources)
		} else {
			require.Equal(t, c, neighborhood.Seed)
			require.ErrorIs(t, neighborhood.Failure, contract.ErrEvidenceEmbeddingUnavailable)
		}
	}
	before := f.canonicalSnapshot(t)
	require.NoError(t, f.admin.Exec(`UPDATE equivalence_maintenance_batches SET lease_until=clock_timestamp()-interval '1 second' WHERE batch_id=?::uuid`, first.ID).Error)
	_, reclaimed := maintenanceClaim(t, f, window)
	assertDisjointClaims(t, second, reclaimed)
	require.Equal(t, []contract.SourceHandle{a}, reclaimed.Sources)
	require.ErrorIs(t, f.store.CompleteMaintenanceBatch(ctx, *first, contract.OrganizationResult{}, "", time.Now()), contract.ErrLeaseLost)
	require.ErrorIs(t, f.store.AdmitMaintenanceAttempt(ctx, *first, uuid.NewString(), 1, 1, 1, time.Now()), contract.ErrLeaseLost)
	var status string
	require.NoError(t, f.admin.Raw(`SELECT status FROM equivalence_maintenance_batches WHERE batch_id=?::uuid`, first.ID).Row().Scan(&status))
	require.Equal(t, "lost", status)
	require.Equal(t, before, f.canonicalSnapshot(t))
}

func TestEquivalenceMaintenanceParallelTokenAdmissionAndDrain(t *testing.T) {
	f := newOrganizationFixture(t)
	concurrencySources(t, f)
	config := concurrencyConfig(t, f, 2, 2)
	var err error
	window := maintenanceWindow(t, f, config)
	_, a := maintenanceClaim(t, f, window)
	_, b := maintenanceClaim(t, f, window)
	ctx := context.Background()
	ids := []string{uuid.NewString(), uuid.NewString()}
	claims := []*contract.MaintenanceClaim{a, b}
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = NewStore(f.app, f.rls).AdmitMaintenanceAttempt(ctx, *claims[i], ids[i], 1, 80, 80, time.Now())
		}()
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	status, err := f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 2, status.Usage.UnreconciledAttempts)

	for _, action := range []string{"pause", "disable"} {
		if action == "pause" {
			_, err = f.store.MaintenanceCommand(ctx, domain.EquivalenceMaintenanceCommand{OperationKey: uuid.NewString(), Action: "pause"}, time.Now(), nil)
		} else {
			_, err = f.store.MaintenanceCommand(ctx, domain.EquivalenceMaintenanceCommand{OperationKey: uuid.NewString(), Action: "resume"}, time.Now(), nil)
			require.NoError(t, err)
			_, err = config.UpdateEquivalenceMaintenanceSettings(ctx, map[string]string{domain.AppConfigEquivalenceMaintenanceEnabled: "false"}, "control", "", "")
		}
		require.NoError(t, err)
		expected := contract.ErrMaintenancePaused
		if action == "disable" {
			expected = contract.ErrMaintenanceDisabled
		}
		require.ErrorIs(t, f.store.AdmitMaintenanceAttempt(ctx, *a, ids[0], 2, 1, 1, time.Now()), expected)
		_, err = f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), time.Minute)
		require.ErrorIs(t, err, expected)
	}
	before := f.canonicalSnapshot(t)
	for i, claim := range claims {
		require.NoError(t, f.store.ReconcileMaintenanceAttempt(ctx, *claim, ids[i], contract.AssessmentAttempt{Number: 1, ReportedInputTokens: 60, ReportedOutputTokens: 30}))
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, contract.OrganizationResult{}, "maintenance_disabled", time.Now()))
	}
	status, err = f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 120, status.Window.Usage.ReportedInputTokens)
	require.EqualValues(t, 60, status.Window.Usage.ReportedOutputTokens)
	require.Zero(t, status.Usage.UnreconciledAttempts)
	require.Zero(t, status.ActiveWork)
	require.Equal(t, before, f.canonicalSnapshot(t))
}
