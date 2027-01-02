package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	group "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"gorm.io/gorm"
)

func (s *Store) AdmitMaintenanceAttempt(ctx context.Context, claim group.MaintenanceClaim, assessmentID string, number, input, output int, now time.Time) error {
	if _, err := uuid.Parse(assessmentID); err != nil || number < 1 || number > 3 || input < 1 || output < 1 {
		return group.ErrInvalid
	}
	insertReadyToCommit := false
	err := s.withMaintenanceTeam(ctx, claim.TeamID, func(tx *gorm.DB) error {
		paused, err := maintenanceStateShared(tx)
		if err != nil {
			return err
		}
		if paused {
			return group.ErrMaintenancePaused
		}
		enabled, err := maintenanceEnabled(tx)
		if err != nil {
			return err
		}
		if !enabled {
			return group.ErrMaintenanceDisabled
		}
		window, err := scanMaintenanceWindow(tx.Raw(`SELECT `+maintenanceWindowColumns+` FROM equivalence_maintenance_windows WHERE window_id=?::uuid`, claim.WindowID).Row())
		if err != nil {
			return err
		}
		if window == nil || now.Before(window.StartsAt) || !now.Before(window.EndsAt) || window.Policy.ContextWindowTokens == 0 {
			return group.ErrWindowClosed
		}
		if err := maintenancePublicationFence(group.WithMaintenanceClaim(ctx, claim), tx, scope{TeamID: claim.TeamID, SpaceID: claim.SpaceID, Generation: claim.Generation}); err != nil {
			return err
		}
		var reservedInput, reservedOutput int
		var canceled bool
		err = tx.Raw(`SELECT estimated_input_tokens,max_output_tokens,canceled_before_dispatch FROM equivalence_maintenance_attempts WHERE batch_id=?::uuid AND assessment_id=?::uuid AND attempt=?`, claim.ID, assessmentID, number).Row().Scan(&reservedInput, &reservedOutput, &canceled)
		if err == nil {
			if canceled || reservedInput != input || reservedOutput != output {
				return group.ErrConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if claim.DecisionMaxInputTokens > 0 && int64(input) > claim.DecisionMaxInputTokens ||
			claim.DecisionMaxInputTokens == 0 && int64(input)+int64(output) > window.Policy.ContextWindowTokens {
			return group.ErrConfiguration
		}
		// The window records the frozen maintenance policy and settings.
		var identity any
		if claim.RequestIdentity != nil {
			encoded, err := json.Marshal(claim.RequestIdentity)
			if err != nil {
				return err
			}
			identity = string(encoded)
		}
		renewedUntil := now.Add(claim.AttemptLease)
		if err := tx.Exec(`WITH recorded AS (
			INSERT INTO equivalence_maintenance_attempts(batch_id,assessment_id,attempt,window_id,reserved_input,reserved_output,estimated_input_tokens,max_output_tokens,admitted_at,participants,call_kind,request_identity)
			VALUES(?::uuid,?::uuid,?,?::uuid,0,0,?,?,?,?::text[],?,?::jsonb) RETURNING batch_id
		)
		UPDATE equivalence_maintenance_batches SET lease_until=? WHERE ? AND lease_until<? AND batch_id IN(SELECT batch_id FROM recorded)`,
			claim.ID, assessmentID, number, claim.WindowID, input, output, now, pq.Array(claim.Participants), claim.CallKind, identity, renewedUntil, claim.AttemptLease > 0, renewedUntil).Error; err != nil {
			return err
		}
		insertReadyToCommit = true
		return nil
	})
	if err == nil || !insertReadyToCommit {
		return err
	}
	recoverAdmission := s.closeUnacknowledgedMaintenanceAdmission
	if len(claim.Participants) > 0 {
		recoverAdmission = s.CancelMaintenanceAdmission
	}
	if recoveryErr := recoverAdmission(ctx, claim, assessmentID, number, now); recoveryErr != nil {
		return errors.Join(err, fmt.Errorf("%w: close unacknowledged admission: %w", group.ErrAccounting, recoveryErr))
	}
	return err
}

// CancelMaintenanceAdmission releases only a reservation that the caller
// knows did not reach HTTP. An expired batch keeps its conservative charge.
func (s *Store) CancelMaintenanceAdmission(ctx context.Context, claim group.MaintenanceClaim, assessmentID string, number int, admittedAt time.Time) error {
	recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	return s.withMaintenanceTeam(recoveryCtx, claim.TeamID, func(tx *gorm.DB) error {
		var status string
		if err := tx.Raw(`SELECT status FROM equivalence_maintenance_batches WHERE batch_id=?::uuid AND window_id=?::uuid FOR UPDATE`, claim.ID, claim.WindowID).Row().Scan(&status); err != nil {
			return err
		}
		if status != "running" {
			return group.ErrLeaseLost
		}
		closed := tx.Exec(`UPDATE equivalence_maintenance_attempts SET reconciled_at=clock_timestamp(),canceled_before_dispatch=true WHERE batch_id=?::uuid AND window_id=?::uuid AND assessment_id=?::uuid
        AND attempt=? AND admitted_at=? AND reconciled_at IS NULL`, claim.ID, claim.WindowID, assessmentID, number, admittedAt)
		return closed.Error
	})
}

func (s *Store) closeUnacknowledgedMaintenanceAdmission(ctx context.Context, claim group.MaintenanceClaim, assessmentID string, number int, admittedAt time.Time) error {
	recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	return s.withMaintenanceSystem(recoveryCtx, func(tx *gorm.DB) error {
		// Wait for the admission transaction's batch lock before checking for its insert.
		if err := tx.Exec(`SELECT 1 FROM equivalence_maintenance_batches WHERE batch_id=?::uuid AND window_id=?::uuid FOR UPDATE`, claim.ID, claim.WindowID).Error; err != nil {
			return err
		}
		return tx.Exec(`UPDATE equivalence_maintenance_attempts SET reconciled_at=clock_timestamp(),canceled_before_dispatch=true
			WHERE batch_id=?::uuid AND window_id=?::uuid AND assessment_id=?::uuid AND attempt=? AND admitted_at=? AND reconciled_at IS NULL`,
			claim.ID, claim.WindowID, assessmentID, number, admittedAt).Error
	})
}

func (s *Store) ReconcileMaintenanceAttempt(ctx context.Context, claim group.MaintenanceClaim, assessmentID string, attempt group.AssessmentAttempt) error {
	if attempt.Number < 1 || attempt.Number > 3 || attempt.ReportedInputTokens < 0 || attempt.ReportedOutputTokens < 0 || attempt.ReportedTotalTokens < 0 {
		return group.ErrInvalid
	}
	return s.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		var windowExists bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM equivalence_maintenance_windows WHERE window_id=?::uuid)`, claim.WindowID).Row().Scan(&windowExists); err != nil {
			return err
		}
		if !windowExists {
			return group.ErrAccounting
		}
		var reportedInput, reportedOutput, reportedTotal sql.NullInt64
		var reconciled sql.NullTime
		err := tx.Raw(`SELECT reported_input,reported_output,reported_total,reconciled_at FROM equivalence_maintenance_attempts WHERE batch_id=?::uuid AND assessment_id=?::uuid AND attempt=? AND window_id=?::uuid FOR UPDATE`, claim.ID, assessmentID, attempt.Number, claim.WindowID).Row().Scan(&reportedInput, &reportedOutput, &reportedTotal, &reconciled)
		if err != nil {
			return err
		}
		if reconciled.Valid {
			if reportedInput.Int64 != int64(attempt.ReportedInputTokens) || reportedOutput.Int64 != int64(attempt.ReportedOutputTokens) || reportedTotal.Int64 != int64(attempt.ReportedTotalTokens) {
				return group.ErrConflict
			}
			return nil
		}
		return tx.Exec(`UPDATE equivalence_maintenance_attempts SET reported_input=?,reported_output=?,reported_total=?,reconciled_at=clock_timestamp()
		 WHERE batch_id=?::uuid AND assessment_id=?::uuid AND attempt=? AND window_id=?::uuid`, attempt.ReportedInputTokens, attempt.ReportedOutputTokens, attempt.ReportedTotalTokens, claim.ID, assessmentID, attempt.Number, claim.WindowID).Error
	})
}
