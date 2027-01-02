//go:build integration

package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"
)

func TestEquivalenceMaintenanceConcurrentAccountingAndCompletionAvoidsGlobalLockStarvation(t *testing.T) {
	f := newOrganizationFixture(t)
	other := maintenanceOtherTeam(t, f)
	for i := range 20 {
		f.organizationEvidence(t, i%len(f.owners), fmt.Sprintf("Team A concurrent sentence %d.", i), nil)
		other.organizationEvidence(t, i%len(other.owners), fmt.Sprintf("Team B concurrent sentence %d.", i), nil)
	}
	config := concurrencyConfig(t, f, 4, 2)
	window := maintenanceWindow(t, f, config)
	ctx := t.Context()

	_, claimA := maintenanceClaim(t, f, window)
	_, claimB := maintenanceClaim(t, f, window)

	claims := []*contract.MaintenanceClaim{claimA, claimB}
	assessmentIDs := []string{uuid.NewString(), uuid.NewString()}
	withHeldLocks := func(stateLock string, run func(context.Context) error) error {
		return f.store.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
			if err := tx.Exec(stateLock).Error; err != nil {
				return err
			}
			if err := tx.Exec(`SELECT 1 FROM equivalence_maintenance_windows WHERE window_id=?::uuid FOR NO KEY UPDATE`, window.ID).Error; err != nil {
				return err
			}
			bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			return run(bounded)
		})
	}

	require.NoError(t, withHeldLocks(`SELECT 1 FROM equivalence_maintenance_state WHERE singleton FOR SHARE`, func(bounded context.Context) error {
		var group errgroup.Group
		for index, claim := range claims {
			group.Go(func() error {
				for attempt := 1; attempt <= 3; attempt++ {
					if err := f.store.AdmitMaintenanceAttempt(bounded, *claim, assessmentIDs[index], attempt, 1000, 500, time.Now().UTC()); err != nil {
						return fmt.Errorf("admit batch %s attempt %d: %w", claim.ID, attempt, err)
					}
				}
				return nil
			})
		}
		return group.Wait()
	}), "attempt admission must finish while state is shared-locked and the window is write-locked")

	require.NoError(t, withHeldLocks(`SELECT 1 FROM equivalence_maintenance_state WHERE singleton FOR UPDATE`, func(bounded context.Context) error {
		var group errgroup.Group
		for index, claim := range claims {
			group.Go(func() error {
				for attempt := 1; attempt <= 3; attempt++ {
					if err := f.store.ReconcileMaintenanceAttempt(bounded, *claim, assessmentIDs[index], contract.AssessmentAttempt{
						Number: attempt, ReportedInputTokens: 900, ReportedOutputTokens: 200, ReportedTotalTokens: 1100,
					}); err != nil {
						return fmt.Errorf("reconcile batch %s attempt %d: %w", claim.ID, attempt, err)
					}
				}
				outcomes := make([]contract.OrganizationOutcome, 0, len(claim.Sources))
				for _, source := range claim.Sources {
					outcomes = append(outcomes, contract.OrganizationOutcome{Source: source, Status: "completed"})
				}
				result := contract.OrganizationResult{AssessmentID: assessmentIDs[index], Current: true, Outcomes: outcomes}
				if err := f.store.CompleteMaintenanceBatch(bounded, *claim, result, "", time.Now().UTC()); err != nil {
					return fmt.Errorf("complete batch %s: %w", claim.ID, err)
				}
				return nil
			})
		}
		group.Go(func() error {
			_, err := f.store.MaintenanceStatus(bounded, time.Now().UTC())
			return err
		})
		group.Go(func() error {
			_, err := f.store.previewMaintenanceTurn(bounded, window.ID, time.Now().UTC())
			return err
		})
		return group.Wait()
	}), "reconciliation, completion and reads must finish under an exclusive admission lock")

	status, err := f.store.MaintenanceStatus(ctx, time.Now().UTC())
	require.NoError(t, err)
	require.Zero(t, status.Usage.UnreconciledAttempts)
	require.EqualValues(t, 6, status.Usage.Attempts)
	require.EqualValues(t, 5400, status.Usage.ReportedInputTokens)
	require.EqualValues(t, 1200, status.Usage.ReportedOutputTokens)
	require.NotNil(t, status.LastSuccessfulProgress, "per-team progress must surface in MaintenanceStatus")
}

func TestEquivalenceMaintenanceBatchDefersContendedTeamLease(t *testing.T) {
	fixture := newOrganizationFixture(t)
	maintenanceEvidence(t, fixture, "Pending equivalence during team-row contention.")
	config := maintenanceSettings(t, fixture)
	window := maintenanceWindow(t, fixture, config)
	ctx := t.Context()
	now := time.Now().UTC()
	turn, err := fixture.store.ClaimMaintenanceTurn(ctx, window.ID, now, time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	for range 6 {
		require.NoError(t, fixture.store.discoverMaintenanceError(ctx, *turn, contract.MaintenancePageSize))
	}
	fence := scope{TeamID: turn.TeamID, SpaceID: turn.SpaceID, Generation: turn.Generation}
	require.NoError(t, fixture.store.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		if err := lockMaintenanceProgressTeam(tx, fence); err != nil {
			return err
		}
		bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		claim, err := fixture.store.ClaimMaintenanceEquivalence(bounded, *turn, window.ID, now)
		require.NoError(t, err)
		require.Nil(t, claim)
		return nil
	}))
	claim, err := fixture.store.ClaimMaintenanceEquivalence(ctx, *turn, window.ID, time.Now().UTC())
	require.NoError(t, err)
	require.NotNil(t, claim)
	_, err = fixture.store.admitMaintenanceBatch(ctx, *turn, claim, time.Now().UTC())
	require.ErrorIs(t, err, contract.ErrLeaseLost)
}
