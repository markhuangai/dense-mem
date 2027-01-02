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
	"github.com/markhuangai/dense-mem/internal/domain"
	group "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"gorm.io/gorm"
)

func (s *Store) MaintenanceCommand(ctx context.Context, input domain.EquivalenceMaintenanceCommand, now time.Time, prepareAudit group.MaintenanceAudit) (group.MaintenanceRun, error) {
	input, err := group.PrepareMaintenanceCommand(input)
	if err != nil {
		return group.MaintenanceRun{}, err
	}
	var result group.MaintenanceRun
	err = s.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		var err error
		result, err = maintenanceCommandTx(ctx, tx, input, now, prepareAudit)
		return err
	})
	return result, err
}

func maintenanceCommandTx(ctx context.Context, tx *gorm.DB, input domain.EquivalenceMaintenanceCommand, now time.Time, prepareAudit group.MaintenanceAudit) (group.MaintenanceRun, error) {
	hash, err := group.MaintenanceCommandHash(input)
	if err != nil {
		return group.MaintenanceRun{}, err
	}
	var result group.MaintenanceRun
	err = func() error {
		paused, err := maintenanceState(tx)
		if err != nil {
			return err
		}
		var previousHash string
		err = tx.Raw(`SELECT request_hash FROM equivalence_maintenance_runs WHERE operation_key=?`, input.OperationKey).Row().Scan(&previousHash)
		if err == nil {
			if previousHash != hash {
				return group.ErrConflict
			}
			result, err = scanMaintenanceRun(tx.Raw(`SELECT `+maintenanceRunColumns+` FROM equivalence_maintenance_runs WHERE operation_key=?`, input.OperationKey).Row())
			if err != nil {
				return err
			}
			retryable, err := maintenanceRetryScopes(tx, []string{result.ID})
			result.RetryScope = retryable[result.ID]
			result.Retryable = len(result.RetryScope) > 0
			if err != nil {
				return err
			}
			return appendMaintenanceAuditTx(ctx, tx, result, prepareAudit)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		result = group.MaintenanceRun{ID: uuid.NewString(), Kind: input.Action, OperationKey: input.OperationKey, MaxBatches: input.MaxBatches, CreatedAt: now, UpdatedAt: now, Status: "completed"}
		if input.Action == "pause" || input.Action == "resume" {
			if err = tx.Exec(`UPDATE equivalence_maintenance_state SET paused=? WHERE singleton`, input.Action == "pause").Error; err != nil {
				return err
			}
		} else {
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
			window, err := currentMaintenanceWindow(tx, now)
			if err != nil {
				return err
			}
			if window == nil {
				return group.ErrWindowClosed
			}
			result.WindowID = window.ID
			result.Status = "pending"
			if input.Action == "retry" {
				var exists bool
				if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM equivalence_maintenance_runs WHERE run_id=?::uuid AND kind IN ('scheduled','run','retry'))`, input.RetryRunID).Row().Scan(&exists); err != nil {
					return err
				}
				if !exists {
					return group.ErrNotFound
				}
				retryable, err := maintenanceRetryScopes(tx, []string{input.RetryRunID})
				if err != nil {
					return err
				}
				if len(retryable[input.RetryRunID]) == 0 {
					return group.ErrInvalid
				}
			}
		}
		encoded, err := json.Marshal(input)
		if err != nil {
			return err
		}
		var windowID any
		if result.WindowID != "" {
			windowID = result.WindowID
		}
		if err := tx.Exec(`INSERT INTO equivalence_maintenance_runs(run_id,window_id,operation_key,request_hash,command,kind,status,max_batches,created_at,updated_at) VALUES(?::uuid,?::uuid,?,?,?::jsonb,?,?,?,?,?)`, result.ID, windowID, input.OperationKey, hash, string(encoded), result.Kind, result.Status, result.MaxBatches, now, now).Error; err != nil {
			return err
		}
		result, err = scanMaintenanceRun(tx.Raw(`SELECT `+maintenanceRunColumns+` FROM equivalence_maintenance_runs WHERE run_id=?::uuid`, result.ID).Row())
		if err != nil {
			return err
		}
		return appendMaintenanceAuditTx(ctx, tx, result, prepareAudit)
	}()
	return result, err
}

func appendMaintenanceAuditTx(ctx context.Context, tx *gorm.DB, run group.MaintenanceRun, prepareAudit group.MaintenanceAudit) error {
	if prepareAudit == nil {
		return nil
	}
	entry, err := prepareAudit(run)
	if err == nil {
		err = storagepostgres.InsertAuditEntryTx(ctx, tx, entry)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", group.ErrAuditUnavailable, err)
	}
	return nil
}

const maintenanceActiveSourceJoin = ` FROM equivalence_maintenance_sources AS source
 JOIN teams AS team ON team.id=source.team_id AND team.status='active' AND team.deleted_at IS NULL
 JOIN memory_spaces AS space ON space.team_id=source.team_id AND space.id=source.shared_space_id AND space.generation=source.space_generation AND space.lifecycle_state='active'`

func completeMaintenanceRun(tx *gorm.DB, runID, retryRunID string, allSources bool, requiredFailure string) error {
	unresolved, err := maintenanceRunHasUnresolvedSources(tx, runID, retryRunID, allSources)
	if err != nil {
		return err
	}
	return writeMaintenanceRunOutcome(tx, runID, unresolved, requiredFailure)
}

func maintenanceRunHasUnresolvedSources(tx *gorm.DB, runID, retryRunID string, allSources bool) (bool, error) {
	var unresolved bool
	err := tx.Raw(`SELECT EXISTS(SELECT 1`+maintenanceActiveSourceJoin+`
	 WHERE source.eligible AND (
	 ((source.equivalence_status='failed' OR (NOT ? AND source.equivalence_status='pending'))
	  AND (? OR source.equivalence_last_run_id IN (?::uuid,NULLIF(?,'')::uuid)))))`,
		allSources, allSources, runID, retryRunID).Row().Scan(&unresolved)
	return unresolved, err
}

func writeMaintenanceRunOutcome(tx *gorm.DB, runID string, unresolved bool, requiredFailure string) error {
	var previousFailure string
	if err := tx.Raw(`SELECT failure_code FROM equivalence_maintenance_runs WHERE run_id=?::uuid`, runID).Row().Scan(&previousFailure); err != nil {
		return err
	}
	if requiredFailure != "" {
		previousFailure = requiredFailure
	}
	status, reason := group.MaintenanceCompletion(unresolved || requiredFailure != "", previousFailure)
	return tx.Exec(`UPDATE equivalence_maintenance_runs SET status=?,failure_code=?,updated_at=clock_timestamp() WHERE run_id=?::uuid`, status, reason, runID).Error
}

func maintenanceRetryScopes(tx *gorm.DB, runIDs []string) (map[string]map[string]int, error) {
	result := make(map[string]map[string]int)
	if len(runIDs) == 0 {
		return result, nil
	}
	var matches []struct {
		RunID string
		Stage string
		Total int
	}
	if err := tx.Raw(`SELECT source.equivalence_last_run_id::text AS run_id,'equivalence' AS stage,count(*) AS total`+maintenanceActiveSourceJoin+`
 WHERE source.eligible AND source.equivalence_status='failed' AND NOT `+sourceBusy+` AND source.equivalence_last_run_id=ANY(?::uuid[])
 GROUP BY 1`, pq.Array(runIDs)).Scan(&matches).Error; err != nil {
		return nil, err
	}
	for _, m := range matches {
		if result[m.RunID] == nil {
			result[m.RunID] = make(map[string]int)
		}
		result[m.RunID][m.Stage] = m.Total
	}
	return result, nil
}

func (s *Store) MaintenanceRunRetryable(ctx context.Context, runID string) (bool, error) {
	var retryable bool
	err := s.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		values, err := maintenanceRetryScopes(tx, []string{runID})
		if err == nil {
			retryable = len(values[runID]) > 0
		}
		return err
	})
	return retryable, err
}

func (s *Store) RecordMaintenanceFailure(ctx context.Context, runID, code string, now time.Time) error {
	if len(code) > 128 {
		return group.ErrInvalid
	}
	return s.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		return recordMaintenanceFailureTx(tx, runID, code, now)
	})
}

func recordMaintenanceFailureTx(tx *gorm.DB, runID, code string, now time.Time) error {
	return tx.Exec(`UPDATE equivalence_maintenance_runs SET status='incomplete',failure_code=?,updated_at=? WHERE run_id=?::uuid AND status IN ('running','pending','incomplete')`, code, now, runID).Error
}

func (s *Store) MaintenanceStatus(ctx context.Context, now time.Time) (group.MaintenanceStatus, error) {
	result := group.MaintenanceStatus{ObservedAt: now}
	err := s.readMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		if err := tx.Raw(`SELECT state.paused,
			GREATEST(state.last_successful_progress,(SELECT max(team_state.last_successful_progress) FROM equivalence_maintenance_teams AS team_state))
			FROM equivalence_maintenance_state AS state WHERE state.singleton`).Row().Scan(&result.Paused, &result.LastSuccessfulProgress); err != nil {
			return err
		}
		var enabled string
		err := tx.Raw(`SELECT value FROM app_config WHERE key=?`, domain.AppConfigEquivalenceMaintenanceEnabled).Row().Scan(&enabled)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		result.Enabled = enabled == "true"
		if err := tx.Raw(`SELECT min(source.pending_at) FILTER(WHERE source.eligible AND source.equivalence_status='pending'),
		 count(*) FILTER(WHERE source.eligible AND source.equivalence_status='pending'),
		 count(*) FILTER(WHERE source.eligible AND source.equivalence_status='completed'),
		 count(*) FILTER(WHERE source.eligible AND source.equivalence_status='failed')`+maintenanceActiveSourceJoin).Row().Scan(&result.OldestPendingAt, &result.Equivalence.Pending, &result.Equivalence.Completed, &result.Equivalence.Failed); err != nil {
			return err
		}
		if err := tx.Raw(`SELECT NOT EXISTS(SELECT 1 FROM teams AS team JOIN memory_spaces AS space ON space.team_id=team.id AND space.kind='team_shared' AND space.lifecycle_state='active'
		 LEFT JOIN equivalence_maintenance_teams AS state ON state.team_id=team.id AND state.shared_space_id=space.id AND state.space_generation=space.generation
		 WHERE team.status='active' AND team.deleted_at IS NULL AND (state.team_id IS NULL OR state.discovery_kind<1 OR EXISTS(
		 SELECT 1 FROM equivalence_maintenance_markers AS marker WHERE marker.team_id=team.id AND marker.shared_space_id=space.id AND marker.space_generation=space.generation)))`).Row().Scan(&result.DiscoveryComplete); err != nil {
			return err
		}
		result.CoverageComplete = result.DiscoveryComplete && result.Equivalence.Pending == 0 && result.Equivalence.Failed == 0
		result.Window, err = currentMaintenanceWindow(tx, now)
		if err != nil {
			return err
		}
		result.ActiveWork, err = activeMaintenanceWork(tx, now)
		if err != nil {
			return err
		}
		windowID := ""
		if result.Window != nil {
			windowID = result.Window.ID
		}
		windowUsage, err := maintenanceUsageSummary(tx, windowID, &result.Usage, &result.HistoricalUsage)
		if err != nil {
			return err
		}
		if result.Window != nil {
			result.Window.Usage = windowUsage
			stages, err := stageUsage(tx, []string{windowID}, true)
			if err != nil {
				return err
			}
			result.Window.Stages = stages[windowID]
		}
		result.CoverageComplete = result.CoverageComplete && result.ActiveWork == 0 && result.Usage.UnreconciledAttempts == 0

		run, err := scanMaintenanceRun(tx.Raw(`SELECT ` + maintenanceRunColumns + ` FROM equivalence_maintenance_runs ORDER BY created_at DESC,run_id DESC LIMIT 1`).Row())
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			retryable, err := maintenanceRetryScopes(tx, []string{run.ID})
			if err != nil {
				return err
			}
			run.RetryScope = retryable[run.ID]
			run.Retryable = len(run.RetryScope) > 0
			result.LatestRun = &run
		}
		return nil
	})
	if err == nil && result.Enabled && !result.Paused && result.Window != nil && now.Before(result.Window.EndsAt) {
		preview, previewErr := s.previewMaintenanceTurn(ctx, result.Window.ID, now)
		if previewErr != nil && !errors.Is(previewErr, group.ErrMaintenancePaused) && !errors.Is(previewErr, group.ErrMaintenanceDisabled) && !errors.Is(previewErr, group.ErrWindowClosed) {
			return result, previewErr
		}
		result.Runnable = preview != nil && len(preview.candidates) > 0
	}
	return result, err
}

func maintenanceUsageSummary(tx *gorm.DB, windowID string, overall, historical *group.MaintenanceUsage) (group.MaintenanceUsage, error) {
	var windowUsage group.MaintenanceUsage
	const unavailablePred = `reconciled_at IS NOT NULL AND COALESCE(reported_input,0)=0 AND COALESCE(reported_output,0)=0 AND COALESCE(reported_total,0)=0`
	const partialPred = `reconciled_at IS NOT NULL AND (COALESCE(reported_input,0)>0 OR COALESCE(reported_output,0)>0 OR COALESCE(reported_total,0)>0) AND (COALESCE(reported_input,0)=0 OR COALESCE(reported_output,0)=0)`
	const histPred = `estimated_input_tokens IS NULL`
	const winPred = `(?<>'' AND window_id=NULLIF(?,'')::uuid)`
	err := tx.Raw(`SELECT
		count(*),
		count(*) FILTER(WHERE reconciled_at IS NULL),
		count(*) FILTER(WHERE `+unavailablePred+`),
		count(*) FILTER(WHERE `+partialPred+`),
		COALESCE(sum(reported_input),0),
		COALESCE(sum(reported_output),0),
		COALESCE(sum(reported_total),0),
		count(*) FILTER(WHERE `+histPred+`),
		count(*) FILTER(WHERE `+histPred+` AND reconciled_at IS NULL),
		count(*) FILTER(WHERE `+histPred+` AND `+unavailablePred+`),
		count(*) FILTER(WHERE `+histPred+` AND `+partialPred+`),
		COALESCE(sum(reported_input) FILTER(WHERE `+histPred+`),0),
		COALESCE(sum(reported_output) FILTER(WHERE `+histPred+`),0),
		COALESCE(sum(reported_total) FILTER(WHERE `+histPred+`),0),
		count(*) FILTER(WHERE `+winPred+`),
		count(*) FILTER(WHERE `+winPred+` AND reconciled_at IS NULL),
		count(*) FILTER(WHERE `+winPred+` AND `+unavailablePred+`),
		count(*) FILTER(WHERE `+winPred+` AND `+partialPred+`),
		COALESCE(sum(reported_input) FILTER(WHERE `+winPred+`),0),
		COALESCE(sum(reported_output) FILTER(WHERE `+winPred+`),0),
		COALESCE(sum(reported_total) FILTER(WHERE `+winPred+`),0)
		FROM equivalence_maintenance_attempts WHERE NOT canceled_before_dispatch`,
		windowID, windowID, windowID, windowID, windowID, windowID, windowID, windowID,
		windowID, windowID, windowID, windowID, windowID, windowID).Row().Scan(
		&overall.Attempts, &overall.UnreconciledAttempts, &overall.UnavailableUsageAttempts, &overall.PartialUsageAttempts,
		&overall.ReportedInputTokens, &overall.ReportedOutputTokens, &overall.ReportedTotalTokens,
		&historical.Attempts, &historical.UnreconciledAttempts, &historical.UnavailableUsageAttempts, &historical.PartialUsageAttempts,
		&historical.ReportedInputTokens, &historical.ReportedOutputTokens, &historical.ReportedTotalTokens,
		&windowUsage.Attempts, &windowUsage.UnreconciledAttempts, &windowUsage.UnavailableUsageAttempts, &windowUsage.PartialUsageAttempts,
		&windowUsage.ReportedInputTokens, &windowUsage.ReportedOutputTokens, &windowUsage.ReportedTotalTokens,
	)
	return windowUsage, err
}

func (s *Store) ListMaintenanceRuns(ctx context.Context, cursor string, limit int) (group.MaintenanceRunPage, error) {
	page := group.MaintenanceRunPage{Runs: []group.MaintenanceRun{}}
	if limit < 1 || limit > group.MaxPageSize {
		return page, group.ErrInvalid
	}
	if cursor != "" {
		if _, err := uuid.Parse(cursor); err != nil {
			return page, group.ErrInvalid
		}
	}
	err := s.readMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		var after sql.NullTime
		if cursor != "" {
			err := tx.Raw(`SELECT created_at FROM equivalence_maintenance_runs WHERE run_id=?::uuid`, cursor).Row().Scan(&after)
			if errors.Is(err, sql.ErrNoRows) {
				return group.ErrInvalid
			}
			if err != nil {
				return err
			}
		}
		rows, err := tx.Raw(`SELECT `+maintenanceRunColumns+` FROM equivalence_maintenance_runs WHERE (?::timestamptz IS NULL OR (created_at,run_id)<(?::timestamptz,NULLIF(?,'')::uuid)) ORDER BY created_at DESC,run_id DESC LIMIT ?`, after, after, cursor, limit+1).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			run, err := scanMaintenanceRun(rows)
			if err != nil {
				return err
			}
			page.Runs = append(page.Runs, run)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(page.Runs) > limit {
			page.Runs = page.Runs[:limit]
			page.NextCursor = page.Runs[limit-1].ID
		}
		ids := make([]string, len(page.Runs))
		for i, run := range page.Runs {
			ids[i] = run.ID
		}
		retryable, err := maintenanceRetryScopes(tx, ids)
		if err != nil {
			return err
		}
		usage, err := stageUsage(tx, ids, false)
		if err != nil {
			return err
		}
		for i := range page.Runs {
			page.Runs[i].Stages = usage[page.Runs[i].ID]
			page.Runs[i].RetryScope = retryable[page.Runs[i].ID]
			page.Runs[i].Retryable = len(page.Runs[i].RetryScope) > 0
		}
		return nil
	})
	return page, err
}
