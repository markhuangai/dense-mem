package contract

import (
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestMaintenanceWindowBoundaries(t *testing.T) {
	policy := domain.TopicMaintenanceConfig{CadenceHours: 12, StartTimeLocal: "03:00", Timezone: "UTC", MaxConcurrency: 1, ContextWindowTokens: 300000}
	now := time.Date(2026, 10, 6, 16, 0, 0, 0, time.UTC)
	start, end, err := MaintenanceWindowBounds(policy, now, nil)
	require.NoError(t, err)
	require.Equal(t, now.Add(-time.Hour), start)
	require.Equal(t, start.Add(12*time.Hour), end)
	previous := &MaintenanceWindow{StartsAt: start, EndsAt: end, Policy: policy}
	policy.CadenceHours = 24
	start, _, err = MaintenanceWindowBounds(policy, end, previous)
	require.NoError(t, err)
	require.Equal(t, end, start)
	policy.StartTimeLocal = "04:00"
	start, _, err = MaintenanceWindowBounds(policy, end, previous)
	require.NoError(t, err)
	require.True(t, start.IsZero(), "a changed schedule must not overlap the previous window")
	start, end, err = MaintenanceWindowBounds(policy, now.Add(72*time.Hour), previous)
	require.NoError(t, err)
	require.Equal(t, 24*time.Hour, end.Sub(start))
	require.True(t, start.After(previous.EndsAt), "missed windows must not be recreated")
	policy.Timezone = "America/New_York"
	policy.StartTimeLocal = "03:00"
	start, end, err = MaintenanceWindowBounds(policy, time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC), nil)
	require.NoError(t, err)
	require.Equal(t, 3, start.In(mustLocation(t, policy.Timezone)).Hour())
	require.Equal(t, 3, end.In(mustLocation(t, policy.Timezone)).Hour())
	policy.Timezone = "invalid/timezone"
	_, _, err = MaintenanceWindowBounds(policy, now, nil)
	require.ErrorIs(t, err, ErrInvalid)
}

func mustLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	location, err := time.LoadLocation(name)
	require.NoError(t, err)
	return location
}

func TestMaintenanceCommandsAndOutcomes(t *testing.T) {
	t.Run("logical retry bounds", func(t *testing.T) {
		now := time.Unix(10000, 0)
		f := WorkFailure{Transient: true}
		for _, stage := range []string{"topic_embedding", "consolidation", "community"} {
			first, second := time.Minute, 4*time.Minute
			if stage == "community" {
				first, second = 24*time.Hour, 24*time.Hour
			}
			require.Equal(t, now.Add(first), *f.Next(stage, 1, now))
			require.Equal(t, now.Add(second), *f.Next(stage, 2, now))
			require.Nil(t, f.Next(stage, 3, now))
			require.Nil(t, WorkFailure{}.Next(stage, 1, now))
		}
		f.RetryAfter = 5 * time.Minute
		require.Equal(t, now.Add(5*time.Minute), *f.Next("topic_embedding", 1, now))
		require.Nil(t, f.Next("assignment", 1, now))
		require.Nil(t, f.Next("equivalence", 1, now))
	})
	command, err := PrepareMaintenanceCommand(domain.TopicMaintenanceCommand{OperationKey: "bounded", Action: "run"})
	require.NoError(t, err)
	require.Equal(t, 1, command.MaxBatches)
	for _, command := range []domain.TopicMaintenanceCommand{{OperationKey: "invalid", Action: "run", MaxBatches: 101}, {OperationKey: "invalid", Action: "pause", MaxBatches: 1}, {OperationKey: "invalid", Action: "retry"}, {Action: "run"}} {
		_, err := PrepareMaintenanceCommand(command)
		require.ErrorIs(t, err, ErrInvalid)
	}
	source := SourceHandle{Kind: EvidenceSource, ID: "source", Version: 1}
	result := OrganizationResult{AmbiguousComparisons: []AmbiguousComparison{{Left: source}}}
	require.Equal(t, "ambiguous", MaintenanceOutcomeState(OrganizationOutcome{Source: source, Status: "organized"}, result, ""))
	require.Equal(t, "pending", MaintenanceOutcomeState(OrganizationOutcome{}, OrganizationResult{}, "lease_lost"))
	require.Equal(t, "pending", MaintenanceOutcomeState(OrganizationOutcome{}, OrganizationResult{}, "window_closed"))
	require.Equal(t, "failed", MaintenanceOutcomeState(OrganizationOutcome{}, OrganizationResult{}, "accounting_unavailable"))
	for _, failure := range []string{"stale_input", "provider_response_invalid", "provider_unavailable", "request_cancelled", "request_timeout", "accounting_unavailable"} {
		t.Run(failure, func(t *testing.T) {
			for _, status := range []string{"organized", "ambiguous", "oversized", "unavailable", "failed"} {
				outcome := OrganizationOutcome{Source: source, Status: status}
				require.Equal(t, "failed", MaintenanceOutcomeState(outcome, OrganizationResult{FailureCode: failure}, failure))
			}
		})
	}
	for _, failure := range []string{"maintenance_paused", "maintenance_disabled", "lease_lost", "window_closed", "configuration_invalid"} {
		t.Run(failure, func(t *testing.T) {
			require.Equal(t, "pending", MaintenanceOutcomeState(OrganizationOutcome{Status: "failed"}, OrganizationResult{FailureCode: failure}, failure))
		})
	}
}

func TestMaintenanceRetiredAllowanceAndHistoricalHash(t *testing.T) {
	_, err := PrepareMaintenanceCommand(domain.TopicMaintenanceCommand{OperationKey: "grant", Action: "allowance"})
	require.ErrorIs(t, err, ErrInvalid)
	hash, err := MaintenanceCommandHash(domain.TopicMaintenanceCommand{OperationKey: "legacy-run", Action: "run", MaxBatches: 1})
	require.NoError(t, err)
	require.Equal(t, "sha256:1ea5e21f36698df9a0be8a879cfb26b2f5826703fa02b8dd7288b0051f10016d", hash)
}

func TestMaintenanceLegacyWindowTransitionsImmediately(t *testing.T) {
	now := time.Date(2026, 10, 23, 16, 0, 0, 0, time.UTC)
	policy := domain.TopicMaintenanceConfig{CadenceHours: 12, StartTimeLocal: "03:00", Timezone: "UTC", MaxConcurrency: 1, ContextWindowTokens: 300000}
	legacy := &MaintenanceWindow{StartsAt: now.Add(-time.Hour), EndsAt: now.Add(11 * time.Hour)}
	start, end, err := MaintenanceWindowBounds(policy, now, legacy)
	require.NoError(t, err)
	require.Equal(t, now, start)
	require.Equal(t, legacy.EndsAt, end)
	legacy.Policy = policy
	start, _, err = MaintenanceWindowBounds(policy, now, legacy)
	require.NoError(t, err)
	require.True(t, start.IsZero())
}

func TestMaintenanceExpiredLegacyWindowUsesSavedScheduleImmediately(t *testing.T) {
	now := time.Date(2026, 10, 23, 16, 0, 0, 0, time.UTC)
	legacy := &MaintenanceWindow{StartsAt: now.Add(-13 * time.Hour), EndsAt: now.Add(-time.Hour)}
	for _, testCase := range []struct {
		name, clock string
		cadence     int
		end         time.Time
	}{
		{"cadence_change", "03:00", 24, time.Date(2026, 10, 24, 3, 0, 0, 0, time.UTC)},
		{"start_time_change", "05:00", 12, time.Date(2026, 10, 23, 17, 0, 0, 0, time.UTC)},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			policy := domain.TopicMaintenanceConfig{CadenceHours: testCase.cadence, StartTimeLocal: testCase.clock, Timezone: "UTC", MaxConcurrency: 1, ContextWindowTokens: 300000}
			start, end, err := MaintenanceWindowBounds(policy, now, legacy)
			require.NoError(t, err)
			require.Equal(t, now, start)
			require.Equal(t, testCase.end, end)
			current := &MaintenanceWindow{StartsAt: start, EndsAt: end, Policy: policy}
			policy.StartTimeLocal = end.Add(time.Hour).Format("15:04")
			start, _, err = MaintenanceWindowBounds(policy, end, current)
			require.NoError(t, err)
			require.True(t, start.IsZero(), "subsequent schedule changes retain next-window activation")
		})
	}
}

func TestMaintenanceCompletionRetainsOnlyUnresolvedFailureReasons(t *testing.T) {
	status, reason := MaintenanceCompletion(false, "maintenance_paused")
	require.Equal(t, "completed", status)
	require.Empty(t, reason)
	status, reason = MaintenanceCompletion(true, "provider_unavailable")
	require.Equal(t, "incomplete", status)
	require.Equal(t, "provider_unavailable", reason)
	status, reason = MaintenanceCompletion(true, "")
	require.Equal(t, "incomplete", status)
	require.Empty(t, reason)
}
