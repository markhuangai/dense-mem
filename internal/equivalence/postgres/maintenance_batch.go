package postgres

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	group "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"gorm.io/gorm"
)

// Each worker transaction needs the shared space for outcome RLS. Never
// expand an authenticated actor's allowed spaces. Callers check the live
// shared space and generation before reading any group history.
func maintenanceReadScope(ctx context.Context, id string, generation int64) (context.Context, error) {
	if _, actor := requestctx.ActorFromContext(ctx); actor {
		return ctx, nil
	}
	space, err := uuid.Parse(id)
	if err != nil {
		return ctx, group.ErrLeaseLost
	}
	return requestctx.WithAllowedSpaces(ctx, []domain.MemorySpaceAccess{{ID: space, Kind: domain.MemorySpaceTeamShared, Generation: generation}}), nil
}

func (s *Store) admitMaintenanceBatch(ctx context.Context, turn group.MaintenanceTurn, claim *group.MaintenanceClaim, now time.Time) (*group.MaintenanceClaim, error) {
	var admitted bool
	err := s.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		var err error
		admitted, err = admitMaintenanceBatchTx(ctx, tx, turn, claim, now)
		return err
	})
	if err != nil || !admitted {
		return nil, err
	}
	return claim, nil
}

// admitMaintenanceBatchTx admits a claim into its run without waiting on the
// run or team rows. A refusal because either row is unavailable is recorded
// in ctx for the turn's preparation event.
func admitMaintenanceBatchTx(ctx context.Context, tx *gorm.DB, turn group.MaintenanceTurn, claim *group.MaintenanceClaim, now time.Time) (bool, error) {
	locked, err := storage.LockSystemWriteTeams(tx, []string{turn.TeamID}, storage.TeamWriteOptions{SkipLocked: true})
	if err != nil {
		return false, err
	}
	if len(locked) == 0 {
		group.RecordMaintenanceRefusal(ctx, claim.Kind, group.MaintenanceTeamLocked)
		return false, nil
	}
	paused, err := maintenanceState(tx)
	if err != nil {
		return false, err
	}
	if paused {
		return false, group.ErrMaintenancePaused
	}
	enabled, err := maintenanceEnabled(tx)
	if err != nil {
		return false, err
	}
	if !enabled {
		return false, group.ErrMaintenanceDisabled
	}
	if claim.TeamID != turn.TeamID || claim.SpaceID != turn.SpaceID || claim.Generation != turn.Generation || claim.LeaseToken != turn.LeaseToken {
		return false, group.ErrLeaseLost
	}
	var runID string
	err = tx.Raw(`SELECT run.run_id::text FROM equivalence_maintenance_runs AS run JOIN equivalence_maintenance_windows AS win USING(window_id)
		WHERE run.run_id=?::uuid AND run.window_id=?::uuid AND win.ends_at>? AND run.kind IN ('scheduled','run','retry') AND run.status IN ('pending','running')
		 AND `+runCapacity+`
		 FOR NO KEY UPDATE OF run SKIP LOCKED`, turn.RunID, claim.WindowID, now).Row().Scan(&runID)
	if errors.Is(err, sql.ErrNoRows) {
		group.RecordMaintenanceRefusal(ctx, claim.Kind, group.MaintenanceRunUnavailable)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	claim.RunID = runID
	const liveTeamLease = `SELECT true FROM equivalence_maintenance_teams AS state JOIN teams AS team ON team.id=state.team_id
		JOIN memory_spaces AS space ON space.team_id=state.team_id AND space.id=state.shared_space_id AND space.generation=state.space_generation
		WHERE state.team_id=?::uuid AND state.shared_space_id=?::uuid AND state.space_generation=?
		AND team.status='active' AND team.deleted_at IS NULL AND space.lifecycle_state='active'
		AND state.lease_token=?::uuid AND state.lease_until>clock_timestamp()`
	var valid bool
	leaseArgs := []any{turn.TeamID, turn.SpaceID, turn.Generation, turn.LeaseToken}
	err = tx.Raw(liveTeamLease+` FOR NO KEY UPDATE OF state SKIP LOCKED`, leaseArgs...).Row().Scan(&valid)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.Raw(liveTeamLease, leaseArgs...).Row().Scan(&valid)
		if errors.Is(err, sql.ErrNoRows) {
			return false, group.ErrLeaseLost
		}
		if err == nil {
			group.RecordMaintenanceRefusal(ctx, claim.Kind, group.MaintenanceTeamLocked)
		}
		return false, err
	}
	if err != nil {
		return false, err
	}

	sources, err := json.Marshal(claim.Sources)
	if err != nil {
		return false, err
	}
	revisions, err := json.Marshal(claim.Revisions)
	if err != nil {
		return false, err
	}
	kind := claim.Kind
	if kind != "equivalence" {
		return false, group.ErrInvalid
	}
	encoded, err := json.Marshal(claim.Fingerprints)
	if err != nil {
		return false, err
	}
	if err := tx.Exec(`INSERT INTO equivalence_maintenance_batches(batch_id,run_id,window_id,team_id,shared_space_id,space_generation,lease_token,lease_until,sources,revisions,equivalence_fingerprints,created_at,batch_kind) VALUES(?::uuid,?::uuid,?::uuid,?::uuid,?::uuid,?,?::uuid,?,?::jsonb,?::jsonb,?::jsonb,?,?)`, claim.ID, runID, claim.WindowID, claim.TeamID, claim.SpaceID, claim.Generation, claim.LeaseToken, claim.LeaseUntil, string(sources), string(revisions), string(encoded), now, kind).Error; err != nil {
		return false, err
	}
	if err := tx.Exec(`UPDATE equivalence_maintenance_runs SET status='running',updated_at=clock_timestamp() WHERE run_id=?::uuid`, runID).Error; err != nil {
		return false, err
	}
	claim.RetryRunID = turn.RetryRunID
	if turn.RetryRunID != "" {
		for _, source := range claim.Sources {
			var valid bool
			if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM equivalence_maintenance_sources WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND source_kind=? AND source_id=? AND eligible
 AND equivalence_status='failed' AND equivalence_last_run_id=?::uuid AND fingerprint=?)`, claim.TeamID, claim.SpaceID, claim.Generation, source.Kind, source.ID, turn.RetryRunID, claim.Fingerprints[group.SourceKey(source)]).Row().Scan(&valid); err != nil {
				return false, err
			}
			if !valid {
				return false, group.ErrSourceStale
			}
		}
	}
	return true, releaseMaintenanceTurnTx(tx, turn)
}

// Match maintenanceBusySources in reads that cannot acquire a claim.
const sourceBusy = `EXISTS (SELECT FROM equivalence_maintenance_batches live
 WHERE (live.team_id,live.shared_space_id,live.space_generation)=(source.team_id,source.shared_space_id,source.space_generation)
 AND live.status='running' AND live.lease_until>statement_timestamp()
 AND live.sources @> jsonb_build_array(jsonb_build_object('id',source.source_id)))`

func maintenanceBusySources(tx *gorm.DB, fence scope) (map[string]bool, error) {
	rows, err := tx.Raw(`SELECT sources FROM equivalence_maintenance_batches WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND status='running' AND lease_until>clock_timestamp()`, fence.TeamID, fence.SpaceID, fence.Generation).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	busy := map[string]bool{}
	for rows.Next() {
		var body []byte
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		var sources []group.SourceHandle
		if err := json.Unmarshal(body, &sources); err != nil {
			return nil, err
		}
		for _, source := range sources {
			busy[group.SourceKey(source)] = true
		}
	}
	return busy, rows.Err()
}

func hasMaintenanceSource(sources []group.SourceHandle, source group.SourceHandle) bool {
	for _, existing := range sources {
		if group.SourceKey(existing) == group.SourceKey(source) {
			return true
		}
	}
	return false
}

func (s *Store) maintenanceGroupClosure(tx *gorm.DB, fence scope, initial []group.SourceHandle) ([]group.SourceHandle, bool, error) {
	handles := append([]group.SourceHandle{}, initial...)
	for {
		if len(handles) > group.MaxOrganizationSources {
			return nil, true, nil
		}
		records, err := organizationSourceRecords(tx, fence, handles)
		if err != nil {
			return nil, false, err
		}
		views, err := s.organizationViews(tx, fence, records)
		if err != nil {
			return nil, false, err
		}
		before := len(handles)
		for _, record := range views {
			var members []group.SourceHandle
			if !record.Retired && record.Group != nil {
				members = record.Group.Members
			}
			for _, member := range members {
				if hasMaintenanceSource(handles, member) {
					continue
				}
				latest, err := latestMaintenanceHandle(member)
				if err != nil {
					return nil, false, err
				}
				if !record.Current {
					// Withdrawn members remain in immutable history. They cannot
					// participate in a new assessment of the remaining peers.
					snapshot, err := readSource(tx, fence, latest)
					if errors.Is(err, group.ErrSourceStale) || err == nil && !snapshot.Eligible {
						continue
					}
					if err != nil {
						return nil, false, err
					}
				}
				handles = append(handles, latest)
			}
		}
		if len(handles) == before {
			sort.Slice(handles, func(i, j int) bool { return group.SourceKey(handles[i]) < group.SourceKey(handles[j]) })
			return handles, false, nil
		}
	}
}

func (s *Store) CompleteMaintenanceBatch(ctx context.Context, claim group.MaintenanceClaim, result group.OrganizationResult, failure string, now time.Time) error {
	started, phase := time.Now(), "batch_fence"
	// Only the transaction context carries the claim, for lock-wait reports.
	err := s.withMaintenanceTeam(group.WithMaintenanceClaim(ctx, claim), claim.TeamID, func(tx *gorm.DB) error {
		if err := completeMaintenanceBatch(tx, claim, result, failure, now, &phase); err != nil {
			return err
		}
		phase = "commit"
		return nil
	})
	return maintenanceFinalizationError(ctx, claim, phase, started, err)
}

func interrupted(code string) bool {
	switch code {
	case "maintenance_paused", "maintenance_disabled", "window_closed", "configuration_invalid", "request_cancelled", "lease_lost":
		return true
	}
	return false
}

func completeMaintenanceBatch(tx *gorm.DB, claim group.MaintenanceClaim, result group.OrganizationResult, failure string, now time.Time, phase *string) error {
	*phase = "batch_fence"
	var status string
	var live bool
	err := timeMaintenanceLock(tx, group.LockWait{Lock: "batch_fence", Phase: "batch_completion", Stage: claim.Kind, TeamID: claim.TeamID, RunID: claim.RunID, BatchID: claim.ID}, func() error {
		return tx.Raw(`SELECT status,lease_until>? AND lease_until>clock_timestamp() FROM equivalence_maintenance_batches
		 WHERE batch_id=?::uuid AND run_id=?::uuid AND window_id=?::uuid AND team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND lease_token=?::uuid FOR UPDATE`, now, claim.ID, claim.RunID, claim.WindowID, claim.TeamID, claim.SpaceID, claim.Generation, claim.LeaseToken).Row().Scan(&status, &live)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return group.ErrLeaseLost
	}
	if err != nil {
		return err
	}
	if status == "completed" {
		return nil
	}
	if status != "running" || !live {
		return group.ErrLeaseLost
	}
	progress := false
	outcomes := map[string]group.OrganizationOutcome{}
	for _, outcome := range result.Outcomes {
		outcomes[group.SourceKey(outcome.Source)] = outcome
	}
	*phase = "source_updates"
	if len(claim.Sources) > 0 {
		if err := lockMaintenanceProgressTeam(tx, scope{TeamID: claim.TeamID, SpaceID: claim.SpaceID, Generation: claim.Generation}); err != nil {
			return err
		}
	}
	for _, source := range claim.Sources {
		key := group.SourceKey(source)
		out := outcomes[key]
		// Admission interrupts cannot turn a previously failed source into fresh work.
		// An item with its own successful publication has already been checkpointed.
		if interrupted(failure) || interrupted(out.Reason) || out.Status == "pending" {
			var sent bool
			if err := tx.Raw(`SELECT EXISTS(SELECT FROM equivalence_maintenance_attempts WHERE NOT canceled_before_dispatch AND batch_id=?::uuid AND (participants IS NULL OR ?=ANY(participants)))`, claim.ID, source.ID).Row().Scan(&sent); err != nil {
				return err
			}
			if !sent {
				continue
			}
			if out.Status != "completed" {
				outcomes[key] = group.OrganizationOutcome{Source: source, Status: "failed", Reason: cmp.Or(out.Reason, failure, "publication_unconfirmed")}
			}
		}
		outcome, exists := outcomes[key]
		state := "failed"
		if exists {
			state = outcome.Status
		}
		if state != "completed" && state != "failed" && state != "pending" {
			return group.ErrInvalid
		}
		updated := tx.Exec(`UPDATE equivalence_maintenance_sources SET equivalence_batch_id=?::uuid,equivalence_status=?,equivalence_reason=NULLIF(?,''),equivalence_last_run_id=?::uuid,updated_at=clock_timestamp()
				WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND source_kind=? AND source_id=?
				AND eligible AND fingerprint=? AND equivalence_fingerprint=? AND equivalence_status IN ('pending','failed')`,
			claim.ID, state, cmp.Or(outcome.Reason, failure), claim.RunID, claim.TeamID, claim.SpaceID, claim.Generation, source.Kind, source.ID, claim.Fingerprints[key], claim.Fingerprints[key])
		if updated.Error != nil {
			return updated.Error
		}
		progress = progress || (state == "completed" && updated.RowsAffected > 0)
		// The seed receipt can already have checkpointed this exact batch.
		if !progress && state == "completed" {
			if err := tx.Raw(`SELECT EXISTS(SELECT FROM equivalence_maintenance_sources WHERE team_id=?::uuid AND shared_space_id=?::uuid
 AND space_generation=? AND source_kind=? AND source_id=? AND eligible AND fingerprint=? AND equivalence_fingerprint=fingerprint
 AND equivalence_batch_id=?::uuid AND equivalence_status='completed')`, claim.TeamID, claim.SpaceID, claim.Generation, source.Kind, source.ID, claim.Fingerprints[key], claim.ID).Row().Scan(&progress); err != nil {
				return err
			}
		}
	}
	*phase = "batch_update"
	updated := tx.Exec(`UPDATE equivalence_maintenance_batches SET status='completed',failure_code=?,completed_at=clock_timestamp() WHERE batch_id=?::uuid AND status='running' AND lease_until>clock_timestamp()`, failure, claim.ID)
	if updated.Error != nil {
		return updated.Error
	}
	if updated.RowsAffected != 1 {
		return group.ErrLeaseLost
	}
	if err := recordDisposition(tx, claim); err != nil {
		return err
	}
	// Lock the run last, after the batch and scoped source rows.
	*phase = "run_fence"
	if err := lockMaintenanceRun(tx, claim.RunID); err != nil {
		return err
	}
	*phase = "run_update"
	var bounded, lost bool
	var runFailure string
	if err := tx.Raw(`UPDATE equivalence_maintenance_runs run SET completed_batches=completed_batches+1,failure_code=CASE WHEN ?<>'' THEN ? ELSE failure_code END,
	 updated_at=clock_timestamp() WHERE run_id=?::uuid RETURNING CASE WHEN max_batches>0 THEN completed_batches+`+chargedLosses+`>=max_batches ELSE false END,
 max_batches>0 AND completed_batches<max_batches,failure_code`, failure, failure, claim.RunID).Row().Scan(&bounded, &lost, &runFailure); err != nil {
		return err
	}
	if bounded {
		requiredFailure := failure
		if lost {
			requiredFailure = "lease_lost"
		}
		if requiredFailure == "" {
			requiredFailure = result.FailureCode
		}
		// A healthy sibling can finish last after the bounded run was interrupted.
		if requiredFailure == "" && interrupted(runFailure) {
			requiredFailure = runFailure
		}
		if err := completeMaintenanceRun(tx, claim.RunID, "", false, requiredFailure); err != nil {
			return err
		}
	}
	if progress && failure == "" && result.FailureCode == "" && result.Current {
		return recordTeamMaintenanceProgress(tx, claim.TeamID, claim.SpaceID, claim.Generation)
	}
	return nil
}
