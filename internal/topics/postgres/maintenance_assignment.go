package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	assignment "github.com/markhuangai/dense-mem/internal/topics/assignment"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"gorm.io/gorm"
)

func (s *Store) CommitMaintenanceAssignments(ctx context.Context, claim topic.MaintenanceClaim, publications []assignment.Publication) ([]topic.OrganizationOutcome, error) {
	var outcomes []topic.OrganizationOutcome
	// Only the transaction context carries the claim, for lock-wait reports.
	err := s.withMaintenanceTeam(topic.WithMaintenanceClaim(ctx, claim), claim.TeamID, func(tx *gorm.DB) error {
		fence, err := sharedScope(ctx, tx, claim.TeamID)
		if err != nil {
			return err
		}
		if fence.SpaceID != claim.SpaceID || fence.Generation != claim.Generation {
			return topic.ErrLeaseLost
		}
		if err := maintenancePublicationFence(topic.WithMaintenanceClaim(ctx, claim), tx, fence); err != nil {
			return err
		}
		// The run row is locked last, by completeMaintenanceBatch.
		if err := lockMaintenanceProgressTeam(tx, fence); err != nil {
			return err
		}
		input := assignment.Scope{TeamID: fence.TeamID, SpaceID: fence.SpaceID, Generation: fence.Generation, OperationID: claim.ID}
		for _, source := range claim.Sources {
			if err := checkAssignmentRetry(tx, claim, source); err != nil {
				return err
			}
		}
		changed := make([]assignment.Publication, 0, len(publications))
		byEvidence := make(map[string]assignment.Outcome, len(publications))
		for _, publication := range publications {
			byEvidence[publication.EvidenceID] = publication.Outcome
			if !publication.Outcome.Unchanged {
				changed = append(changed, publication)
			}
		}
		if len(changed) > 0 {
			if err := s.PublishAssignmentsTx(ctx, tx, input, changed); err != nil {
				return err
			}
		}
		for _, source := range claim.Sources {
			var status, inputHash string
			err := tx.Raw(`SELECT status,input_hash FROM topic_assignment_outcomes WHERE team_id=?::uuid AND shared_space_id=?::uuid
				AND space_generation=? AND evidence_id=?::uuid AND (? OR operation_id=?::uuid) ORDER BY created_at DESC,outcome_id LIMIT 1`,
				fence.TeamID, fence.SpaceID, fence.Generation, source.ID, byEvidence[source.ID].Unchanged, claim.ID).Row().Scan(&status, &inputHash)
			if err != nil {
				return err
			}
			outcome := topic.OrganizationOutcome{Source: source, Status: "organized"}
			if status == "uncategorized" || status == "ambiguous" {
				outcome.Status, outcome.Reason = status, status
			} else if status != "assigned" {
				return errors.New("topic assignment did not reach a valid outcome")
			}
			update := tx.Exec(`UPDATE topic_maintenance_sources SET assignment_support=`+assignmentSupport+`,last_assignment_input_hash=? WHERE team_id=?::uuid AND shared_space_id=?::uuid
				AND space_generation=? AND source_kind=? AND source_id=? AND revision=?`, inputHash, fence.TeamID, fence.SpaceID,
				fence.Generation, source.Kind, source.ID, claim.Revisions[topic.SourceKey(source)])
			if update.Error != nil {
				return update.Error
			}
			if update.RowsAffected != 1 {
				return topic.ErrSourceStale
			}
			outcomes = append(outcomes, outcome)
		}
		phase := "batch_fence"
		result := topic.OrganizationResult{Current: true, Outcomes: outcomes}
		return completeMaintenanceBatch(tx, claim, result, "", time.Now(), &phase)
	})
	return outcomes, err
}

func checkAssignmentRetry(tx *gorm.DB, claim topic.MaintenanceClaim, source topic.SourceHandle) error {
	// Discovery can refresh a supporting source before its dependent marker
	// reaches this item. Never record that new support for an older assessment.
	var live string
	if claim.RetryRunID != "" {
		snapshot, err := readSource(tx, scope{TeamID: claim.TeamID, SpaceID: claim.SpaceID, Generation: claim.Generation}, source)
		if err != nil {
			return err
		}
		live, err = topic.SourceFingerprint(snapshot)
		if err != nil {
			return err
		}
	}
	var current bool
	err := tx.Raw(`SELECT EXISTS(SELECT FROM topic_maintenance_sources JOIN topic_maintenance_batches b ON b.batch_id=?::uuid
 WHERE topic_maintenance_sources.team_id=?::uuid AND topic_maintenance_sources.shared_space_id=?::uuid AND topic_maintenance_sources.space_generation=?
 AND source_kind='evidence' AND source_id=? AND eligible AND revision=? AND b.assignment_inputs->source_id=`+assignmentInputs+`
 AND (?='' OR (topic_maintenance_sources.status='failed' AND `+failedAssignmentCurrent+` AND last_run_id=NULLIF(?,'')::uuid AND fingerprint=?)))`,
		claim.ID, claim.TeamID, claim.SpaceID, claim.Generation, source.ID, claim.Revisions[topic.SourceKey(source)], claim.RetryRunID, claim.RetryRunID, live).Row().Scan(&current)
	if err != nil {
		return err
	}
	if !current {
		return topic.ErrSourceStale
	}
	return nil
}

func (s *Store) CommitMaintenanceItemAssignment(ctx context.Context, claim topic.MaintenanceClaim, publication assignment.Publication) (topic.OrganizationOutcome, error) {
	source := topic.SourceHandle{Kind: topic.EvidenceSource, ID: publication.EvidenceID, Version: 1}
	outcome := topic.OrganizationOutcome{Source: source}
	err := s.withMaintenanceTeam(ctx, claim.TeamID, func(tx *gorm.DB) error {
		fence, err := sharedScope(ctx, tx, claim.TeamID)
		if err != nil {
			return err
		}
		if fence.SpaceID != claim.SpaceID || fence.Generation != claim.Generation {
			return topic.ErrLeaseLost
		}
		if err := maintenancePublicationFence(topic.WithMaintenanceClaim(ctx, claim), tx, fence); err != nil {
			return err
		}
		if err := lockMaintenanceProgressTeam(tx, fence); err != nil {
			return err
		}
		if err := checkAssignmentRetry(tx, claim, source); err != nil {
			return err
		}
		snapshot, err := readSource(tx, fence, source)
		if err != nil {
			return err
		}
		fingerprint, err := topic.SourceFingerprint(snapshot)
		if err != nil {
			return err
		}
		if fingerprint != publication.ExpectedFingerprint {
			return topic.ErrSourceStale
		}
		if publication.Outcome.Unchanged {
			current, err := s.currentAssignment(tx, fence, assignment.Slice{EvidenceID: source.ID, SourceFingerprint: fingerprint, PriorInputHash: publication.Outcome.InputHash}, true)
			if err != nil {
				return err
			}
			if !current {
				return topic.ErrSourceStale
			}
			changed, retired, err := touchedAssignmentTopics(tx, fence, source.ID, fingerprint)
			if err != nil {
				return err
			}
			if len(changed)+len(retired) > 0 {
				return topic.ErrSourceStale
			}
		} else {
			input := assignment.Scope{TeamID: fence.TeamID, SpaceID: fence.SpaceID, Generation: fence.Generation, OperationID: claim.ID}
			if err := s.PublishAssignmentsTx(ctx, tx, input, []assignment.Publication{publication}); err != nil {
				return err
			}
		}
		var status, inputHash string
		if err := tx.Raw(`SELECT status,input_hash FROM topic_assignment_outcomes WHERE team_id=?::uuid AND shared_space_id=?::uuid
			AND space_generation=? AND evidence_id=?::uuid AND (? OR operation_id=?::uuid) ORDER BY created_at DESC,outcome_id LIMIT 1`,
			fence.TeamID, fence.SpaceID, fence.Generation, source.ID, publication.Outcome.Unchanged, claim.ID).Row().Scan(&status, &inputHash); err != nil {
			return err
		}
		outcome.Status = "organized"
		if status == "uncategorized" || status == "ambiguous" {
			outcome.Status, outcome.Reason = status, status
		} else if status != "assigned" {
			return errors.New("topic assignment did not reach a valid outcome")
		}
		updated := tx.Exec(`UPDATE topic_maintenance_sources SET assignment_support=`+assignmentSupport+`,status=?,reason=?,last_assignment_input_hash=?,last_run_id=?::uuid,force_reassessment=false,updated_at=clock_timestamp()
			WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND source_kind=? AND source_id=?
			AND revision=? AND status IN ('pending','failed')`, outcome.Status, outcome.Reason, inputHash, claim.RunID,
			fence.TeamID, fence.SpaceID, fence.Generation, source.Kind, source.ID, claim.Revisions[topic.SourceKey(source)])
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			var current int64
			var status string
			err := tx.Raw(`SELECT revision,status FROM topic_maintenance_sources WHERE team_id=?::uuid AND shared_space_id=?::uuid
				AND space_generation=? AND source_kind=? AND source_id=?`, fence.TeamID, fence.SpaceID, fence.Generation, source.Kind, source.ID).Row().Scan(&current, &status)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			observed := "missing"
			if err == nil {
				observed = fmt.Sprintf("%d:%s", current, status)
			}
			return &topic.PublicationRejection{Cause: topic.ErrSourceStale, Reason: "maintenance_source_revision_or_state", RecordID: source.ID,
				Expected: fmt.Sprintf("%d:pending_or_failed", claim.Revisions[topic.SourceKey(source)]), Observed: observed}
		}
		return recordTeamMaintenanceProgress(tx, fence.TeamID, fence.SpaceID, fence.Generation)
	})
	return outcome, err
}
