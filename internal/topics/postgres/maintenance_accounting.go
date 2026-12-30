package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"gorm.io/gorm"
)

func (s *Store) AdmitMaintenanceAttempt(ctx context.Context, claim topic.MaintenanceClaim, assessmentID string, number, input, output int, now time.Time) error {
	if _, err := uuid.Parse(assessmentID); err != nil || number < 1 || number > 3 || input < 1 || output < 1 {
		return topic.ErrInvalid
	}
	insertReadyToCommit := false
	err := s.withMaintenanceTeam(ctx, claim.TeamID, func(tx *gorm.DB) error {
		paused, err := maintenanceStateShared(tx)
		if err != nil {
			return err
		}
		if paused {
			return topic.ErrMaintenancePaused
		}
		enabled, err := maintenanceEnabled(tx)
		if err != nil {
			return err
		}
		if !enabled {
			return topic.ErrMaintenanceDisabled
		}
		window, err := scanMaintenanceWindow(tx.Raw(`SELECT `+maintenanceWindowColumns+` FROM topic_maintenance_windows WHERE window_id=?::uuid`, claim.WindowID).Row())
		if err != nil {
			return err
		}
		if window == nil || now.Before(window.StartsAt) || !now.Before(window.EndsAt) || window.Policy.ContextWindowTokens == 0 {
			return topic.ErrWindowClosed
		}
		if err := maintenancePublicationFence(topic.WithMaintenanceClaim(ctx, claim), tx, scope{TeamID: claim.TeamID, SpaceID: claim.SpaceID, Generation: claim.Generation}); err != nil {
			return err
		}
		var reservedInput, reservedOutput int
		var canceled bool
		err = tx.Raw(`SELECT estimated_input_tokens,max_output_tokens,canceled_before_dispatch FROM topic_maintenance_attempts WHERE batch_id=?::uuid AND assessment_id=?::uuid AND attempt=?`, claim.ID, assessmentID, number).Row().Scan(&reservedInput, &reservedOutput, &canceled)
		if err == nil {
			if canceled || reservedInput != input || reservedOutput != output {
				return topic.ErrConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if claim.DecisionMaxInputTokens > 0 && int64(input) > claim.DecisionMaxInputTokens ||
			claim.DecisionMaxInputTokens == 0 && int64(input)+int64(output) > window.Policy.ContextWindowTokens {
			return topic.ErrConfiguration
		}
		if claim.Kind == "assignment" && claim.RetryRunID != "" {
			for _, source := range claim.Sources {
				if len(claim.Participants) > 0 && !slices.Contains(claim.Participants, source.ID) {
					continue
				}
				if err := checkAssignmentRetry(tx, claim, source); err != nil {
					return err
				}
			}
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
			INSERT INTO topic_maintenance_attempts(batch_id,assessment_id,attempt,window_id,reserved_input,reserved_output,estimated_input_tokens,max_output_tokens,admitted_at,participants,call_kind,request_identity)
			VALUES(?::uuid,?::uuid,?,?::uuid,0,0,?,?,?,?::text[],?,?::jsonb) RETURNING batch_id
		)
		UPDATE topic_maintenance_batches SET lease_until=? WHERE ? AND lease_until<? AND batch_id IN(SELECT batch_id FROM recorded)`,
			claim.ID, assessmentID, number, claim.WindowID, input, output, now, pq.Array(claim.Participants), claim.CallKind, identity, renewedUntil, claim.AttemptLease > 0, renewedUntil).Error; err != nil {
			return err
		}
		// Leased rows are addressed by primary key through the claim's Topic
		// revisions; the batch fence keeps a row re-leased by a newer batch.
		var renewalErr error
		switch {
		case claim.Kind == "community" && claim.AttemptLease > 0:
			renewalErr = tx.Exec(`UPDATE topic_maintenance_community_work AS work SET lease_until=batch.lease_until
				FROM topic_maintenance_batches AS batch WHERE batch.batch_id=?::uuid
				AND work.team_id=batch.team_id AND work.shared_space_id=batch.shared_space_id AND work.space_generation=batch.space_generation
				AND work.topic_id=ANY(?::uuid[]) AND work.lease_batch_id=batch.batch_id AND work.lease_until IS DISTINCT FROM batch.lease_until`,
				claim.ID, pq.Array(claimTopicIDs(claim))).Error
		case claim.Kind == "consolidation" && claim.AttemptLease > 0:
			renewalErr = tx.Exec(`UPDATE topic_embeddings AS embedding SET consolidation_lease_until=batch.lease_until
				FROM topic_maintenance_batches AS batch WHERE batch.batch_id=?::uuid
				AND embedding.team_id=batch.team_id AND embedding.shared_space_id=batch.shared_space_id AND embedding.space_generation=batch.space_generation
				AND embedding.topic_id=ANY(?::uuid[]) AND embedding.consolidation_batch_id=batch.batch_id
				AND embedding.consolidation_lease_until IS DISTINCT FROM batch.lease_until`,
				claim.ID, pq.Array(claimTopicIDs(claim))).Error
		}
		if renewalErr == nil && len(claim.Subjects) > 0 {
			renewalErr = tx.Exec(`UPDATE topic_maintenance_work SET dispatch='attempted',attempts=attempts+1 WHERE batch_id=?::uuid AND state='active' AND dispatch='none'
 AND concat_ws(':',topic_id,peer_id)=ANY(?::text[])`, claim.ID, pq.Array(claim.Participants)).Error
		}
		insertReadyToCommit = renewalErr == nil
		return renewalErr
	})
	if err == nil || !insertReadyToCommit {
		return err
	}
	recoverAdmission := s.closeUnacknowledgedMaintenanceAdmission
	if len(claim.Subjects) > 0 || len(claim.Participants) > 0 {
		recoverAdmission = s.CancelMaintenanceAdmission
	}
	if recoveryErr := recoverAdmission(ctx, claim, assessmentID, number, now); recoveryErr != nil {
		return errors.Join(err, fmt.Errorf("%w: close unacknowledged admission: %w", topic.ErrAccounting, recoveryErr))
	}
	return err
}

// CancelMaintenanceAdmission releases only a reservation that the caller
// knows did not reach HTTP. An expired batch keeps its conservative charge.
func (s *Store) CancelMaintenanceAdmission(ctx context.Context, claim topic.MaintenanceClaim, assessmentID string, number int, admittedAt time.Time) error {
	recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	return s.withMaintenanceTeam(recoveryCtx, claim.TeamID, func(tx *gorm.DB) error {
		var status string
		if err := tx.Raw(`SELECT status FROM topic_maintenance_batches WHERE batch_id=?::uuid AND window_id=?::uuid FOR UPDATE`, claim.ID, claim.WindowID).Row().Scan(&status); err != nil {
			return err
		}
		if status != "running" {
			return topic.ErrLeaseLost
		}
		closed := tx.Exec(`UPDATE topic_maintenance_attempts SET reconciled_at=clock_timestamp(),canceled_before_dispatch=true WHERE batch_id=?::uuid AND window_id=?::uuid AND assessment_id=?::uuid
        AND attempt=? AND admitted_at=? AND reconciled_at IS NULL`, claim.ID, claim.WindowID, assessmentID, number, admittedAt)
		if closed.Error != nil || closed.RowsAffected == 0 || len(claim.Subjects) == 0 {
			return closed.Error
		}
		return tx.Exec(`UPDATE topic_maintenance_work w SET dispatch='none',attempts=attempts-1
        WHERE batch_id=?::uuid AND state='active' AND dispatch='attempted' AND concat_ws(':',topic_id,peer_id)=ANY(?::text[])
        AND NOT EXISTS(SELECT FROM topic_maintenance_attempts a WHERE NOT a.canceled_before_dispatch AND a.batch_id=w.batch_id
          AND (a.participants IS NULL OR concat_ws(':',w.topic_id,w.peer_id)=ANY(a.participants)))`, claim.ID, pq.Array(claim.Participants)).Error
	})
}

func (s *Store) closeUnacknowledgedMaintenanceAdmission(ctx context.Context, claim topic.MaintenanceClaim, assessmentID string, number int, admittedAt time.Time) error {
	recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	return s.withMaintenanceSystem(recoveryCtx, func(tx *gorm.DB) error {
		// Wait for the admission transaction's batch lock before checking for its insert.
		if err := tx.Exec(`SELECT 1 FROM topic_maintenance_batches WHERE batch_id=?::uuid AND window_id=?::uuid FOR UPDATE`, claim.ID, claim.WindowID).Error; err != nil {
			return err
		}
		return tx.Exec(`UPDATE topic_maintenance_attempts SET reconciled_at=clock_timestamp(),canceled_before_dispatch=true
			WHERE batch_id=?::uuid AND window_id=?::uuid AND assessment_id=?::uuid AND attempt=? AND admitted_at=? AND reconciled_at IS NULL`,
			claim.ID, claim.WindowID, assessmentID, number, admittedAt).Error
	})
}

func (s *Store) ReconcileMaintenanceAttempt(ctx context.Context, claim topic.MaintenanceClaim, assessmentID string, attempt topic.AssessmentAttempt) error {
	if attempt.Number < 1 || attempt.Number > 3 || attempt.ReportedInputTokens < 0 || attempt.ReportedOutputTokens < 0 || attempt.ReportedTotalTokens < 0 {
		return topic.ErrInvalid
	}
	return s.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		var windowExists bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM topic_maintenance_windows WHERE window_id=?::uuid)`, claim.WindowID).Row().Scan(&windowExists); err != nil {
			return err
		}
		if !windowExists {
			return topic.ErrAccounting
		}
		var reportedInput, reportedOutput, reportedTotal sql.NullInt64
		var reconciled sql.NullTime
		err := tx.Raw(`SELECT reported_input,reported_output,reported_total,reconciled_at FROM topic_maintenance_attempts WHERE batch_id=?::uuid AND assessment_id=?::uuid AND attempt=? AND window_id=?::uuid FOR UPDATE`, claim.ID, assessmentID, attempt.Number, claim.WindowID).Row().Scan(&reportedInput, &reportedOutput, &reportedTotal, &reconciled)
		if err != nil {
			return err
		}
		if reconciled.Valid {
			if reportedInput.Int64 != int64(attempt.ReportedInputTokens) || reportedOutput.Int64 != int64(attempt.ReportedOutputTokens) || reportedTotal.Int64 != int64(attempt.ReportedTotalTokens) {
				return topic.ErrConflict
			}
			return nil
		}
		return tx.Exec(`UPDATE topic_maintenance_attempts SET reported_input=?,reported_output=?,reported_total=?,reconciled_at=clock_timestamp()
		 WHERE batch_id=?::uuid AND assessment_id=?::uuid AND attempt=? AND window_id=?::uuid`, attempt.ReportedInputTokens, attempt.ReportedOutputTokens, attempt.ReportedTotalTokens, claim.ID, assessmentID, attempt.Number, claim.WindowID).Error
	})
}

// claimTopicIDs returns the Topic IDs a community or consolidation claim
// leased. Those claims key their revisions by Topic ID, which leads the
// primary keys of topic_maintenance_community_work and topic_embeddings.
func claimTopicIDs(claim topic.MaintenanceClaim) []string {
	return slices.Sorted(maps.Keys(claim.Revisions))
}
