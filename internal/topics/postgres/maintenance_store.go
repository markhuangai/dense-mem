package postgres

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/domain"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"gorm.io/gorm"
)

func (s *Store) withMaintenanceSystem(ctx context.Context, fn func(*gorm.DB) error) error {
	if err := requireAutomatic(ctx); err != nil {
		return err
	}
	if s == nil || s.db == nil || s.rls == nil {
		return fmt.Errorf("%w: database and RLS required", topic.ErrAccounting)
	}
	return s.rls.WithSystemTx(s.lockWaitContext(ctx), s.db, fn)
}

// Lock the team before a worker locks the batch or its leased inputs. A
// provider may finish after deletion has invalidated the original claim.
func (s *Store) withMaintenanceTeam(ctx context.Context, team string, fn func(*gorm.DB) error) error {
	return s.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		locked, err := storage.LockSystemWriteTeams(tx, []string{team}, storage.TeamWriteOptions{})
		if err != nil {
			return err
		}
		if len(locked) == 0 {
			return topic.ErrLeaseLost
		}
		return fn(tx)
	})
}

// Discovery takes no batch locks. Skip teams undergoing deletion and recheck
// status and lease in the actual recovery/expiry statement.
func lockRunningBatchTeams(tx *gorm.DB, now time.Time, expired bool) (pq.StringArray, error) {
	eligible := recoverableAssignments
	if expired {
		eligible = " FROM topic_maintenance_batches AS batch WHERE batch.status='running' AND batch.lease_until<=?"
	}
	var locked pq.StringArray
	var after *string
	for {
		var page []string
		if err := tx.Raw(`SELECT DISTINCT batch.team_id`+eligible+`
		 AND (?::uuid IS NULL OR batch.team_id>?) ORDER BY batch.team_id LIMIT ?`,
			now, after, after, topic.MaintenancePageSize).Scan(&page).Error; err != nil {
			return nil, err
		}
		teams, err := storage.LockSystemWriteTeams(tx, page, storage.TeamWriteOptions{SkipLocked: true, IncludeInactive: expired})
		if err != nil {
			return nil, err
		}
		locked = append(locked, teams...)
		if len(page) < topic.MaintenancePageSize {
			return locked, nil
		}
		after = &page[len(page)-1]
	}
}

func (s *Store) readMaintenanceSystem(ctx context.Context, fn func(*gorm.DB) error) error {
	if err := requireAutomatic(ctx); err != nil {
		return err
	}
	if s == nil || s.db == nil || s.rls == nil {
		return fmt.Errorf("%w: database and RLS required", topic.ErrAccounting)
	}
	return s.rls.WithSystemReadOnlyRepeatableTx(ctx, s.db, fn)
}

const maintenanceWindowColumns = `window_id::text,starts_at,ends_at,policy`
const maintenanceRunColumns = `run_id::text,COALESCE(window_id::text,''),kind,status,operation_key,max_batches,completed_batches,failure_code,created_at,updated_at,COALESCE((command->>'input_tokens')::bigint,0),COALESCE((command->>'output_tokens')::bigint,0)`

type maintenanceScanner interface{ Scan(...any) error }

func scanMaintenanceWindow(row maintenanceScanner) (*topic.MaintenanceWindow, error) {
	result := &topic.MaintenanceWindow{}
	var policy []byte
	err := row.Scan(&result.ID, &result.StartsAt, &result.EndsAt, &policy)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(policy, &result.Policy); err != nil {
		return nil, err
	}
	result.Policy = maintenanceWindowPolicy(result.Policy)
	return result, nil
}

func maintenanceWindowPolicy(policy domain.TopicMaintenanceConfig) domain.TopicMaintenanceConfig {
	if policy.TeamMaxConcurrency == 0 {
		policy.TeamMaxConcurrency = domain.DefaultTopicTeamConcurrency
	}
	if policy.TeamConcurrencyOverrides == nil {
		policy.TeamConcurrencyOverrides = []domain.TopicTeamConcurrencyOverride{}
	}
	return policy
}

func scanMaintenanceRun(row maintenanceScanner) (topic.MaintenanceRun, error) {
	var value topic.MaintenanceRun
	err := row.Scan(&value.ID, &value.WindowID, &value.Kind, &value.Status, &value.OperationKey, &value.MaxBatches, &value.CompletedBatches, &value.FailureCode, &value.CreatedAt, &value.UpdatedAt, &value.InputTokens, &value.OutputTokens)
	return value, err
}

func maintenanceEnabled(tx *gorm.DB) (bool, error) {
	var value string
	err := tx.Raw(`SELECT value FROM app_config WHERE key=? FOR SHARE`, domain.AppConfigTopicMaintenanceEnabled).Row().Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return value == "true", err
}

func maintenanceState(tx *gorm.DB) (bool, error) {
	var paused bool
	err := timeMaintenanceLock(tx, topic.LockWait{Lock: "state"}, func() error {
		return tx.Raw(`SELECT paused FROM topic_maintenance_state WHERE singleton FOR UPDATE`).Row().Scan(&paused)
	})
	return paused, err
}

func maintenanceStateShared(tx *gorm.DB) (bool, error) {
	var paused bool
	err := timeMaintenanceLock(tx, topic.LockWait{Lock: "state"}, func() error {
		return tx.Raw(`SELECT paused FROM topic_maintenance_state WHERE singleton FOR SHARE`).Row().Scan(&paused)
	})
	return paused, err
}

// timeMaintenanceLock runs one lock statement and reports its duration, which
// for these single-row and advisory locks is the lock wait, to the
// transaction's LockWaitObserver once it reaches the report threshold. The
// phase defaults to the function that requested the lock.
func timeMaintenanceLock(tx *gorm.DB, wait topic.LockWait, lock func() error) error {
	started := time.Now()
	err := lock()
	wait.Wait = time.Since(started)
	if wait.Wait < topic.LockWaitReportThreshold || tx.Statement == nil || tx.Statement.Context == nil {
		return err
	}
	ctx := tx.Statement.Context
	observer := topic.LockWaitObserverFromContext(ctx)
	if observer == nil {
		return err
	}
	if claim, ok := topic.MaintenanceClaimFromContext(ctx); ok {
		wait.TeamID = cmp.Or(wait.TeamID, claim.TeamID)
		wait.RunID = cmp.Or(wait.RunID, claim.RunID)
		wait.BatchID = cmp.Or(wait.BatchID, claim.ID)
		wait.Stage = cmp.Or(wait.Stage, claim.Kind)
	}
	if wait.Phase == "" {
		wait.Phase = lockWaitCaller()
	}
	observer(ctx, wait)
	return err
}

// lockWaitCaller names the function that called the lock helper which called
// timeMaintenanceLock, without its package path.
func lockWaitCaller() string {
	pc, _, _, ok := runtime.Caller(3)
	if !ok {
		return ""
	}
	name := runtime.FuncForPC(pc).Name()
	return name[strings.LastIndex(name, "/")+1:]
}

func recordTeamMaintenanceProgress(tx *gorm.DB, teamID, spaceID string, generation int64) error {
	return tx.Exec(`UPDATE topic_maintenance_teams SET last_successful_progress=clock_timestamp()
		WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=?`, teamID, spaceID, generation).Error
}

func currentMaintenanceWindow(tx *gorm.DB, now time.Time) (*topic.MaintenanceWindow, error) {
	return scanMaintenanceWindow(tx.Raw(`SELECT `+maintenanceWindowColumns+` FROM topic_maintenance_windows
	 WHERE starts_at<=? AND ends_at>? AND jsonb_exists(policy,'context_window_tokens') ORDER BY starts_at DESC LIMIT 1`, now, now).Row())
}

func (s *Store) CurrentMaintenanceWindow(ctx context.Context, now time.Time) (*topic.MaintenanceWindow, error) {
	var result *topic.MaintenanceWindow
	err := s.readMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		var err error
		result, err = currentMaintenanceWindow(tx, now)
		return err
	})
	return result, err
}

func (s *Store) EnsureMaintenanceWindow(ctx context.Context, policy domain.TopicMaintenanceConfig, now time.Time) (*topic.MaintenanceWindow, error) {
	policy = maintenanceWindowPolicy(policy)
	if current, err := s.currentOpenMaintenanceWindow(ctx, policy, now); err != nil || current != nil {
		return current, err
	}
	var result *topic.MaintenanceWindow
	err := s.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		if _, err := maintenanceState(tx); err != nil {
			return err
		}
		var version string
		if err := tx.Raw(`SELECT value FROM app_config WHERE key=? FOR SHARE`, domain.AppConfigUpdateTimeKey).Row().Scan(&version); err != nil {
			return err
		}
		if policy.SettingsVersion == "" || version != policy.SettingsVersion {
			return topic.ErrConflict
		}
		previous, err := scanMaintenanceWindow(tx.Raw(`SELECT ` + maintenanceWindowColumns + ` FROM topic_maintenance_windows ORDER BY starts_at DESC LIMIT 1`).Row())
		if err != nil {
			return err
		}
		if previous != nil && previous.Policy.ContextWindowTokens > 0 && now.Before(previous.EndsAt) {
			result = previous
			return nil
		}
		if !policy.Enabled {
			return nil
		}
		if policy.ContextWindowTokens < 1 || policy.ContextWindowTokens > 1000000000 {
			return topic.ErrConfiguration
		}
		start, end, err := topic.MaintenanceWindowBounds(policy, now, previous)
		if err != nil {
			return err
		}
		if start.IsZero() {
			return nil
		}
		encoded, err := json.Marshal(policy)
		if err != nil {
			return err
		}
		result = &topic.MaintenanceWindow{ID: uuid.NewString(), StartsAt: start, EndsAt: end, Policy: policy}
		if err := tx.Exec(`INSERT INTO topic_maintenance_windows(window_id,starts_at,ends_at,policy) VALUES(?::uuid,?,?,?::jsonb)`, result.ID, start, end, string(encoded)).Error; err != nil {
			return err
		}
		if err := tx.Exec(`UPDATE topic_maintenance_runs SET status='incomplete',failure_code='window_closed',updated_at=? WHERE window_id<>?::uuid AND status IN ('pending','running')`, now, result.ID).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO topic_maintenance_runs(run_id,window_id,operation_key,request_hash,command,kind,status,max_batches,created_at,updated_at)
		 VALUES(?::uuid,?::uuid,?,'scheduled','{}','scheduled','pending',0,?,?)`, uuid.NewString(), result.ID, "scheduled:"+result.ID, now, now).Error
	})
	return result, err
}

// currentOpenMaintenanceWindow is EnsureMaintenanceWindow's lock-free fast
// path. In a read-only snapshot it applies the locked path's settings-version
// check and its selection of the latest window, and returns that window only
// when the locked path would also keep it. Every other case returns nil so the
// caller takes the locked path.
func (s *Store) currentOpenMaintenanceWindow(ctx context.Context, policy domain.TopicMaintenanceConfig, now time.Time) (*topic.MaintenanceWindow, error) {
	if policy.SettingsVersion == "" {
		return nil, nil
	}
	var result *topic.MaintenanceWindow
	err := s.readMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		var version string
		if err := tx.Raw(`SELECT value FROM app_config WHERE key=?`, domain.AppConfigUpdateTimeKey).Row().Scan(&version); err != nil {
			return err
		}
		if version != policy.SettingsVersion {
			return nil
		}
		latest, err := scanMaintenanceWindow(tx.Raw(`SELECT ` + maintenanceWindowColumns + ` FROM topic_maintenance_windows ORDER BY starts_at DESC LIMIT 1`).Row())
		if err != nil {
			return err
		}
		if latest != nil && latest.Policy.ContextWindowTokens > 0 && now.Before(latest.EndsAt) {
			result = latest
		}
		return nil
	})
	return result, err
}

func seedMaintenanceTeams(tx *gorm.DB) error {
	return tx.Exec(`INSERT INTO topic_maintenance_teams(team_id,shared_space_id,space_generation)
	 SELECT team.id,space.id,space.generation FROM teams AS team JOIN memory_spaces AS space
	 ON space.team_id=team.id AND space.kind='team_shared' AND space.lifecycle_state='active'
	 WHERE team.status='active' AND team.deleted_at IS NULL AND NOT EXISTS(
	 SELECT 1 FROM topic_maintenance_teams AS state WHERE state.team_id=team.id AND state.shared_space_id=space.id AND state.space_generation=space.generation)
	 ORDER BY team.id LIMIT ? ON CONFLICT DO NOTHING`, topic.MaintenancePageSize).Error
}

type maintenanceTurnPreview struct {
	runID, retryRunID, reassessTeamID string
	reassessEvidenceIDs               []string
	runUpdatedAt                      time.Time
	reopenScheduled                   bool
	active                            int
	candidates                        []scope
}

// Lost batches still consume a bounded run slot if a provider exchange
// was admitted. Keep them distinct from successfully finalized batches.
const dispatchedLoss = `batch.status='lost' AND (batch.vector_calls>0 OR EXISTS(
 SELECT FROM topic_maintenance_attempts a WHERE NOT a.canceled_before_dispatch AND a.batch_id=batch.batch_id))`
const chargedLosses = `(SELECT count(*) FROM topic_maintenance_batches batch WHERE batch.run_id=run.run_id AND ` + dispatchedLoss + `)`
const runCapacity = `(run.max_batches=0 OR run.completed_batches+(SELECT count(*) FROM topic_maintenance_batches batch WHERE batch.run_id=run.run_id AND (batch.status='running' OR (` + dispatchedLoss + `)))<run.max_batches)`

const nextMaintenanceRun = ` FROM topic_maintenance_runs AS run
	WHERE window_id=?::uuid AND kind IN ('scheduled','run','retry','reassess') AND status IN ('pending','running')
	AND ` + runCapacity + `
	ORDER BY (kind='scheduled'),created_at,run_id LIMIT 1`

func (s *Store) seedMissingMaintenanceTeams(ctx context.Context) error {
	return s.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		return seedMaintenanceTeams(tx)
	})
}

func (s *Store) expireOverdueMaintenanceBatches(ctx context.Context, now time.Time) error {
	logger := topic.RecoveryLogger(ctx)
	var work, sources []expiredDisposition
	err := s.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		teams, err := lockRunningBatchTeams(tx, now, true)
		if err != nil {
			return err
		}
		// Deletion already discarded the inputs and marked the batch lost.
		// Keep the original reporting deadline even when its team no longer
		// exists. A dispatched final slot can exhaust a run with no open attempt.
		var detached []string
		if err := tx.Raw(`SELECT batch.batch_id::text FROM topic_maintenance_batches batch
		 WHERE batch.shared_space_id IS NULL AND batch.status='lost' AND batch.lease_until<=?
		 AND (EXISTS(SELECT FROM topic_maintenance_attempts a WHERE a.batch_id=batch.batch_id AND a.reconciled_at IS NULL)
		   OR EXISTS(SELECT FROM topic_maintenance_runs run WHERE run.run_id=batch.run_id AND run.max_batches>0
		     AND run.status IN ('pending','running') AND `+dispatchedLoss+`))
		 ORDER BY batch.batch_id`, now).Scan(&detached).Error; err != nil {
			return err
		}
		if err := reconcileLostAttempts(tx, detached); err != nil {
			return err
		}
		if len(teams) == 0 {
			return closeExhaustedRuns(tx, detached)
		}
		// Count reserved subjects before releaseUnstarted restores their previous batch.
		var expired []struct {
			ID    string
			Items int64
		}
		if err := tx.Raw(`WITH expired AS (
			SELECT batch_id FROM topic_maintenance_batches
			WHERE status='running' AND lease_until<=? AND team_id=ANY(?::uuid[])
			ORDER BY batch_id FOR UPDATE SKIP LOCKED
		)
		UPDATE topic_maintenance_batches AS batch SET status='lost',failure_code='lease_lost'
		FROM expired WHERE batch.batch_id=expired.batch_id RETURNING batch.batch_id::text AS id,
        jsonb_array_length(batch.sources)+(SELECT count(*) FROM topic_maintenance_work w WHERE w.batch_id=batch.batch_id AND w.state='active') AS items`, now, teams).Scan(&expired).Error; err != nil {
			return err
		}
		expiredIDs, sizes := make([]string, len(expired)), make([]int64, len(expired))
		for i, b := range expired {
			expiredIDs[i], sizes[i] = b.ID, b.Items
		}
		if len(expiredIDs) == 0 {
			return closeExhaustedRuns(tx, detached)
		}
		// Snapshot the prior hold before releaseUnstarted restores or deletes it.
		if logger != nil {
			if err := tx.Raw(`SELECT team_id,shared_space_id AS space_id,space_generation,stage,run_id,batch_id,
           topic_id AS item_id,topic_version::text AS revision,peer_id,peer_version,contract_id,
           dispatch<>'none' AS admitted,previous->>'run_id' AS prior_run,previous->>'state' AS prior_state,
           previous->>'reason' AS prior_reason, (previous->>'next_at')::timestamptz AS next_at,
           CASE WHEN dispatch<>'none' THEN attempts WHEN previous IS NULL THEN 0 ELSE (previous->>'attempts')::int END AS attempts,
           CASE WHEN w.stage='topic_embedding' THEN EXISTS(
             SELECT FROM topic_maintenance_batches b CROSS JOIN LATERAL jsonb_array_elements(b.vector_exchanges) e
             WHERE b.batch_id=w.batch_id AND e->'participants' @> jsonb_build_array(w.topic_id::text) AND e->>'input' IS NOT NULL)
           ELSE EXISTS(SELECT FROM topic_maintenance_attempts a WHERE NOT a.canceled_before_dispatch AND a.batch_id=w.batch_id
             AND (a.participants IS NULL OR concat_ws(':',w.topic_id,w.peer_id)=ANY(a.participants))
             AND (a.reported_input>0 OR a.reported_output>0 OR a.reported_total>0)) END AS usage_available
           FROM topic_maintenance_work w WHERE state='active' AND batch_id=ANY(?::uuid[]) FOR UPDATE`, pq.Array(expiredIDs)).Scan(&work).Error; err != nil {
				return err
			}
		}
		if err := expireWork(tx, expiredIDs); err != nil {
			return err
		}
		if logger != nil {
			if err := tx.Raw(`SELECT b.team_id,b.shared_space_id AS space_id,b.space_generation,b.batch_kind AS stage,b.run_id,b.batch_id,
           item->>'id' AS item_id,b.revisions->>('evidence:'||(item->>'id')) AS revision,
           EXISTS(SELECT FROM topic_maintenance_attempts a WHERE NOT a.canceled_before_dispatch AND a.batch_id=b.batch_id AND (a.participants IS NULL OR item->>'id'=ANY(a.participants))) AS admitted,
           EXISTS(SELECT FROM topic_maintenance_attempts a WHERE NOT a.canceled_before_dispatch AND a.batch_id=b.batch_id AND (a.participants IS NULL OR item->>'id'=ANY(a.participants))
             AND (a.reported_input>0 OR a.reported_output>0 OR a.reported_total>0)) AS usage_available,
           CASE WHEN b.batch_kind='assignment' AND s.last_run_id=b.run_id THEN s.status
             WHEN b.batch_kind='equivalence' AND s.equivalence_batch_id=b.batch_id THEN s.equivalence_status END AS outcome
           FROM topic_maintenance_batches b CROSS JOIN LATERAL jsonb_array_elements(b.sources) item
           LEFT JOIN topic_maintenance_sources s ON (s.team_id,s.shared_space_id,s.space_generation,s.source_kind,s.source_id)=
           (b.team_id,b.shared_space_id,b.space_generation,'evidence',item->>'id')
           WHERE b.batch_id=ANY(?::uuid[]) AND b.batch_kind IN ('assignment','equivalence')`, pq.Array(expiredIDs)).Scan(&sources).Error; err != nil {
				return err
			}
		}
		// Only community and consolidation batches lease these rows, and their
		// revisions are keyed by Topic ID; other batches use evidence:<id> keys.
		if err := tx.Exec(`WITH leased AS MATERIALIZED (
				SELECT batch.batch_id,batch.team_id,batch.shared_space_id,batch.space_generation,revision.topic_id
				FROM topic_maintenance_batches AS batch CROSS JOIN LATERAL jsonb_object_keys(batch.revisions) AS revision(topic_id)
				WHERE batch.batch_id=ANY(?::uuid[]) AND batch.batch_kind='community')
			UPDATE topic_maintenance_community_work AS work SET lease_batch_id=NULL,lease_until=NULL FROM leased
			WHERE work.team_id=leased.team_id AND work.shared_space_id=leased.shared_space_id AND work.space_generation=leased.space_generation
			AND work.topic_id=leased.topic_id::uuid AND work.lease_batch_id=leased.batch_id`, pq.Array(expiredIDs)).Error; err != nil {
			return err
		}
		if err := tx.Exec(`WITH leased AS MATERIALIZED (
				SELECT batch.batch_id,batch.team_id,batch.shared_space_id,batch.space_generation,revision.topic_id
				FROM topic_maintenance_batches AS batch CROSS JOIN LATERAL jsonb_object_keys(batch.revisions) AS revision(topic_id)
				WHERE batch.batch_id=ANY(?::uuid[]) AND batch.batch_kind='consolidation')
			UPDATE topic_embeddings AS embedding SET consolidation_batch_id=NULL,consolidation_lease_until=NULL FROM leased
			WHERE embedding.team_id=leased.team_id AND embedding.shared_space_id=leased.shared_space_id AND embedding.space_generation=leased.space_generation
			AND embedding.topic_id=leased.topic_id::uuid AND embedding.consolidation_batch_id=leased.batch_id`, pq.Array(expiredIDs)).Error; err != nil {
			return err
		}
		if err := recordBatchCounts(tx, expiredIDs, sizes); err != nil {
			return err
		}
		return closeExhaustedRuns(tx, append(expiredIDs, detached...))
	})
	if err == nil && logger != nil {
		for _, d := range append(work, sources...) {
			d.log(context.WithoutCancel(ctx), logger)
		}
	}
	return err
}

type expiredDisposition struct {
	TeamID, SpaceID, Stage, RunID, BatchID, ItemID, Revision, PeerID, ContractID string
	SpaceGeneration, PeerVersion                                                 int64
	PriorRun, PriorState, PriorReason                                            string
	NextAt                                                                       *time.Time
	Attempts                                                                     *int
	Outcome                                                                      string
	Admitted, UsageAvailable                                                     bool
}

func (d expiredDisposition) log(ctx context.Context, logger *slog.Logger) {
	state, action, dispatch, reason := "pending", "resume_selection", "none", "lease_lost"
	var nextAt, attempts any
	if d.Attempts != nil {
		attempts = *d.Attempts
	}
	level := slog.LevelWarn
	if d.Outcome == "completed" || d.Outcome == "organized" || d.Outcome == "uncategorized" || d.Outcome == "ambiguous" {
		state, action, reason, level = d.Outcome, "retain_publication", "published", slog.LevelInfo
		if d.Admitted {
			dispatch = "attempted"
		}
	} else if d.Admitted {
		dispatch = "uncertain"
		if (d.Stage == "assignment" || d.Stage == "equivalence") && d.Outcome != "failed" {
			state, action = "unchanged", "recheck_dependencies"
		} else {
			state, action, level = "failed", "inspect_failed_run", slog.LevelError
		}
	} else if d.PriorState != "" {
		state, action, reason = d.PriorState, "restore_hold", d.PriorReason
		if d.NextAt != nil {
			nextAt = *d.NextAt
		}
	} else if d.Stage == "assignment" || d.Stage == "equivalence" {
		state = "unchanged"
	}
	logger.Log(ctx, level, "topic_maintenance.item_disposition", "team_id", d.TeamID, "space_id", d.SpaceID, "space_generation", d.SpaceGeneration,
		"stage", d.Stage, "run_id", d.RunID, "batch_id", d.BatchID, "item_id", d.ItemID, "input_revision", d.Revision, "peer_id", d.PeerID, "peer_version", d.PeerVersion, "contract_id", d.ContractID,
		"previous_state", "active", "prior_run_id", d.PriorRun, "resulting_state", state, "reason", reason, "dispatch", dispatch, "charged", d.Admitted,
		"logical_attempt", attempts, "next_at", nextAt, "next_action", action, "batch_outcome", "lease_lost", "usage_available", d.UsageAvailable)
}

func (s *Store) previewMaintenanceTurn(ctx context.Context, windowID string, now time.Time) (*maintenanceTurnPreview, error) {
	var preview *maintenanceTurnPreview
	err := s.readMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		var paused bool
		if err := tx.Raw(`SELECT paused FROM topic_maintenance_state WHERE singleton`).Row().Scan(&paused); err != nil {
			return err
		}
		if paused {
			return topic.ErrMaintenancePaused
		}
		var enabled string
		err := tx.Raw(`SELECT value FROM app_config WHERE key=?`, domain.AppConfigTopicMaintenanceEnabled).Row().Scan(&enabled)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if enabled != "true" {
			return topic.ErrMaintenanceDisabled
		}
		window, err := scanMaintenanceWindow(tx.Raw(`SELECT `+maintenanceWindowColumns+` FROM topic_maintenance_windows WHERE window_id=?::uuid`, windowID).Row())
		if err != nil {
			return err
		}
		if window == nil || !now.Before(window.EndsAt) {
			return topic.ErrWindowClosed
		}
		active, err := activeMaintenanceWork(tx, now)
		if err != nil {
			return err
		}
		if active >= window.Policy.MaxConcurrency {
			return nil
		}
		next := &maintenanceTurnPreview{active: active}
		var selected []byte
		err = tx.Raw(`SELECT run_id::text,COALESCE(command->>'retry_run_id',''),COALESCE(command->>'team_id',''),
			COALESCE(command->'evidence_ids','[]'::jsonb),updated_at`+nextMaintenanceRun, windowID).Row().Scan(
			&next.runID, &next.retryRunID, &next.reassessTeamID, &selected, &next.runUpdatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.Raw(`SELECT run_id::text,'[]'::jsonb,updated_at FROM topic_maintenance_runs
				WHERE window_id=?::uuid AND kind='scheduled' AND status IN ('completed','incomplete') ORDER BY created_at,run_id LIMIT 1`,
				windowID).Row().Scan(&next.runID, &selected, &next.runUpdatedAt)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			next.reopenScheduled = true
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal(selected, &next.reassessEvidenceIDs); err != nil {
			return err
		}
		limits, err := maintenanceTeamLimits(window.Policy)
		if err != nil {
			return err
		}
		rows, err := tx.Raw(`SELECT state.team_id::text,state.shared_space_id::text,state.space_generation FROM topic_maintenance_teams AS state
		 JOIN teams AS team ON team.id=state.team_id AND team.status='active' AND team.deleted_at IS NULL
		 JOIN memory_spaces AS space ON space.team_id=state.team_id AND space.id=state.shared_space_id AND space.generation=state.space_generation AND space.lifecycle_state='active'
		 WHERE (state.lease_until IS NULL OR state.lease_until<=?)
		 AND (SELECT count(*) FROM topic_maintenance_batches AS active_batch WHERE active_batch.team_id=state.team_id AND active_batch.shared_space_id=state.shared_space_id AND active_batch.space_generation=state.space_generation AND active_batch.status='running' AND active_batch.lease_until>?) < COALESCE((?::jsonb->>state.team_id::text)::int,?)
		 AND (?='' OR (state.team_id=NULLIF(?,'')::uuid AND EXISTS(SELECT 1 FROM topic_maintenance_sources AS chosen
		 WHERE chosen.team_id=state.team_id AND chosen.shared_space_id=state.shared_space_id AND chosen.space_generation=state.space_generation
		 AND chosen.source_kind='evidence' AND chosen.source_id=ANY(?::text[]) AND chosen.eligible AND chosen.status='pending')))
		 AND (?='' OR EXISTS(SELECT 1 FROM topic_maintenance_sources AS retry_source
		 WHERE retry_source.team_id=state.team_id AND retry_source.shared_space_id=state.shared_space_id AND retry_source.space_generation=state.space_generation AND retry_source.eligible AND NOT `+strings.ReplaceAll(sourceBusy, "source.", "retry_source.")+` AND
		 ((retry_source.last_run_id=NULLIF(?,'')::uuid AND retry_source.status='failed' AND `+strings.ReplaceAll(failedAssignmentCurrent, "topic_maintenance_sources.", "retry_source.")+`) OR
		  (? AND retry_source.equivalence_last_run_id=NULLIF(?,'')::uuid AND retry_source.equivalence_status='failed'))) OR EXISTS(SELECT 1`+currentWork+`
 AND (w.team_id,w.shared_space_id,w.space_generation)=(state.team_id,state.shared_space_id,state.space_generation)
 AND w.state='failed' AND w.run_id=NULLIF(?,'')::uuid AND (w.stage='community' OR (w.stage='topic_embedding' AND ?) OR (w.stage='consolidation' AND ?))))
		 AND (?<>'' OR state.discovery_kind<1 OR state.next_discovery_at<=clock_timestamp() OR EXISTS(
		 SELECT 1 FROM topic_maintenance_markers AS marker WHERE marker.team_id=state.team_id AND marker.shared_space_id=state.shared_space_id AND marker.space_generation=state.space_generation)
		 OR EXISTS(SELECT 1 FROM topic_maintenance_sources AS source WHERE source.team_id=state.team_id AND source.shared_space_id=state.shared_space_id AND source.space_generation=state.space_generation AND source.eligible AND NOT `+sourceBusy+` AND
		 (source.status='pending' OR (? AND source.equivalence_status='pending')))
		 OR (? AND EXISTS(SELECT 1`+topicVectorRows+`
		 WHERE (t.team_id,t.shared_space_id,t.space_generation)=(state.team_id,state.shared_space_id,state.space_generation)
		 AND NOT t.retired AND e.topic_id IS NULL AND `+vectorReady+`))
		 OR (? AND EXISTS(SELECT 1`+currentWork+` AND w.stage='consolidation'
 AND (w.team_id,w.shared_space_id,w.space_generation)=(state.team_id,state.shared_space_id,state.space_generation) AND (`+workDue+` OR `+repairReady+`)))
 OR (? AND EXISTS(SELECT 1 FROM topic_embeddings AS embedding JOIN topics AS current
		 USING(team_id,shared_space_id,space_generation,topic_id) JOIN embedding_contracts AS contract
		 ON contract.embedding_contract_id=embedding.embedding_contract_id AND contract.lifecycle_state='active'
		 WHERE embedding.team_id=state.team_id AND embedding.shared_space_id=state.shared_space_id AND embedding.space_generation=state.space_generation
		 AND embedding.consolidation_pending AND (embedding.consolidation_lease_until IS NULL OR embedding.consolidation_lease_until<=clock_timestamp())
		 AND embedding.topic_version=current.definition_version AND NOT current.retired))
		 OR EXISTS(SELECT 1 FROM topic_maintenance_community_work AS work JOIN topics AS current
		 USING(team_id,shared_space_id,space_generation,topic_id)
		 WHERE work.team_id=state.team_id AND work.shared_space_id=state.shared_space_id AND work.space_generation=state.space_generation
		 AND NOT current.retired AND `+communityEligible+` AND `+communityWorkReady+`))
		 ORDER BY state.last_turn,state.team_id LIMIT 16`, now, now, limits, window.Policy.TeamConcurrency(""),
			next.reassessTeamID, next.reassessTeamID, pq.Array(next.reassessEvidenceIDs),
			next.retryRunID, next.retryRunID, topic.EquivalenceStageEnabled(ctx), next.retryRunID, next.retryRunID, topic.TopicEmbeddingStageEnabled(ctx), topic.ConsolidationStageEnabled(ctx), next.retryRunID,
			topic.EquivalenceStageEnabled(ctx),
			topic.TopicEmbeddingStageEnabled(ctx), topic.ConsolidationStageEnabled(ctx), topic.ConsolidationStageEnabled(ctx)).Rows()
		if err != nil {
			return err
		}
		for rows.Next() {
			var item scope
			if err := rows.Scan(&item.TeamID, &item.SpaceID, &item.Generation); err != nil {
				rows.Close()
				return err
			}
			next.candidates = append(next.candidates, item)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		preview = next
		return nil
	})
	return preview, err
}

func (s *Store) ClaimMaintenanceTurn(ctx context.Context, windowID string, now time.Time, lease time.Duration) (*topic.MaintenanceTurn, error) {
	if _, err := uuid.Parse(windowID); err != nil || lease <= 0 {
		return nil, topic.ErrInvalid
	}
	if err := s.recoverMaintenanceBatches(ctx, now); err != nil {
		return nil, err
	}
	if err := s.expireOverdueMaintenanceBatches(ctx, now); err != nil {
		return nil, err
	}
	if err := s.seedMissingMaintenanceTeams(ctx); err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		preview, err := s.previewMaintenanceTurn(ctx, windowID, now)
		if err != nil || preview == nil {
			return nil, err
		}
		if len(preview.candidates) == 0 {
			if preview.active > 0 || preview.reopenScheduled {
				return nil, nil
			}
			return nil, s.completeEmptyMaintenanceRun(ctx, *preview, windowID, now)
		}
		var result *topic.MaintenanceTurn
		retryPreview := false
		err = s.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
			paused, err := maintenanceState(tx)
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
			window, err := scanMaintenanceWindow(tx.Raw(`SELECT `+maintenanceWindowColumns+` FROM topic_maintenance_windows WHERE window_id=?::uuid`, windowID).Row())
			if err != nil {
				return err
			}
			if window == nil || !now.Before(window.EndsAt) {
				return topic.ErrWindowClosed
			}
			active, err := activeMaintenanceWork(tx, now)
			if err != nil {
				return err
			}
			if active >= window.Policy.MaxConcurrency {
				return nil
			}
			candidate := &topic.MaintenanceTurn{LeaseToken: uuid.NewString(), LeaseUntil: now.Add(lease),
				RetryRunID: preview.retryRunID, ReassessTeamID: preview.reassessTeamID, ReassessEvidenceIDs: preview.reassessEvidenceIDs}
			reopen := false
			err = tx.Raw(`SELECT run_id::text`+nextMaintenanceRun+` FOR SHARE OF run SKIP LOCKED`, windowID).Row().Scan(&candidate.RunID)
			if errors.Is(err, sql.ErrNoRows) && preview.reopenScheduled {
				err = tx.Raw(`SELECT run_id::text FROM topic_maintenance_runs WHERE run_id=?::uuid AND status IN ('completed','incomplete')
					FOR NO KEY UPDATE SKIP LOCKED`, preview.runID).Row().Scan(&candidate.RunID)
				reopen = err == nil
			}
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if candidate.RunID != preview.runID {
				retryPreview = true
				return nil
			}
			limits, err := maintenanceTeamLimits(window.Policy)
			if err != nil {
				return err
			}
			teamIDs := make([]string, len(preview.candidates))
			spaceIDs := make([]string, len(preview.candidates))
			generations := make([]int64, len(preview.candidates))
			for i, item := range preview.candidates {
				teamIDs[i], spaceIDs[i], generations[i] = item.TeamID, item.SpaceID, item.Generation
			}
			locked, err := storage.LockSystemWriteTeams(tx, teamIDs, storage.TeamWriteOptions{SkipLocked: true})
			if err != nil {
				return err
			}
			err = tx.Raw(`WITH preselected AS (
				SELECT team_id,shared_space_id,space_generation
				FROM unnest(?::uuid[],?::uuid[],?::bigint[]) AS p(team_id,shared_space_id,space_generation)
			)
			SELECT state.team_id::text,state.shared_space_id::text,state.space_generation,state.next_stage
			FROM topic_maintenance_teams AS state
			JOIN preselected USING(team_id,shared_space_id,space_generation)
			JOIN teams AS team ON team.id=state.team_id AND team.status='active' AND team.deleted_at IS NULL
			JOIN memory_spaces AS space ON space.team_id=state.team_id AND space.id=state.shared_space_id AND space.generation=state.space_generation AND space.lifecycle_state='active'
			WHERE state.team_id=ANY(?::uuid[]) AND (state.lease_until IS NULL OR state.lease_until<=?)
			AND (SELECT count(*) FROM topic_maintenance_batches AS active_batch WHERE active_batch.team_id=state.team_id AND active_batch.shared_space_id=state.shared_space_id AND active_batch.space_generation=state.space_generation AND active_batch.status='running' AND active_batch.lease_until>?) < COALESCE((?::jsonb->>state.team_id::text)::int,?)
			ORDER BY state.last_turn,state.team_id LIMIT 1 FOR UPDATE OF state SKIP LOCKED`,
				pq.Array(teamIDs), pq.Array(spaceIDs), pq.Array(generations), locked,
				now, now, limits, window.Policy.TeamConcurrency("")).Row().Scan(&candidate.TeamID, &candidate.SpaceID, &candidate.Generation, &candidate.Stage)
			if errors.Is(err, sql.ErrNoRows) {
				if len(preview.candidates) == 16 && attempt == 0 {
					retryPreview = true
					return nil
				}
				return nil
			}
			if err != nil {
				return err
			}
			if reopen {
				if err := tx.Exec(`UPDATE topic_maintenance_runs SET status='pending',updated_at=clock_timestamp() WHERE run_id=?::uuid`, candidate.RunID).Error; err != nil {
					return err
				}
			}
			if err = tx.Exec(`UPDATE topic_maintenance_state SET turn_sequence=turn_sequence+1 WHERE singleton`).Error; err != nil {
				return err
			}
			if err = tx.Exec(`UPDATE topic_maintenance_teams SET last_turn=(SELECT turn_sequence FROM topic_maintenance_state WHERE singleton),next_stage=(next_stage+1)%5,lease_token=?::uuid,lease_until=? WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=?`, candidate.LeaseToken, candidate.LeaseUntil, candidate.TeamID, candidate.SpaceID, candidate.Generation).Error; err != nil {
				return err
			}
			result = candidate
			return nil
		})
		if err != nil {
			return nil, err
		}
		if retryPreview {
			continue
		}
		return result, nil
	}
	return nil, nil
}

func (store *Store) completeEmptyMaintenanceRun(ctx context.Context, preview maintenanceTurnPreview, windowID string, now time.Time) error {
	return store.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		var live bool
		err := tx.Raw(`SELECT true FROM topic_maintenance_runs AS run JOIN topic_maintenance_windows AS win USING(window_id)
			WHERE run.run_id=?::uuid AND run.window_id=?::uuid AND win.ends_at>? AND run.updated_at=?
			AND run.status IN ('pending','running')
			AND EXISTS(SELECT 1 FROM topic_maintenance_state WHERE singleton AND NOT paused)
			AND EXISTS(SELECT 1 FROM app_config WHERE key=? AND value='true')
			FOR NO KEY UPDATE OF run SKIP LOCKED`, preview.runID, windowID, now, preview.runUpdatedAt, domain.AppConfigTopicMaintenanceEnabled).Row().Scan(&live)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		active, err := activeMaintenanceWork(tx, now)
		if err != nil || active > 0 {
			return err
		}
		return completeMaintenanceRun(tx, preview.runID, preview.retryRunID, preview.retryRunID == "" && preview.reassessTeamID == "", "")
	})
}

func activeMaintenanceWork(tx *gorm.DB, now time.Time) (int, error) {
	var active int
	err := tx.Raw(`SELECT (SELECT count(*) FROM topic_maintenance_teams WHERE lease_until>?)
	 + (SELECT count(*) FROM topic_maintenance_batches WHERE status='running' AND lease_until>?)`, now, now).Row().Scan(&active)
	return active, err
}

func maintenanceTeamLimits(policy domain.TopicMaintenanceConfig) (string, error) {
	limits := map[string]int{}
	for _, override := range policy.TeamConcurrencyOverrides {
		limits[override.TeamID] = policy.TeamConcurrency(override.TeamID)
	}
	encoded, err := json.Marshal(limits)
	return string(encoded), err
}

func (s *Store) ReleaseMaintenanceTurn(ctx context.Context, turn topic.MaintenanceTurn) error {
	return s.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		locked, err := storage.LockSystemWriteTeams(tx, []string{turn.TeamID}, storage.TeamWriteOptions{})
		if err != nil || len(locked) == 0 {
			return err
		}
		return releaseMaintenanceTurnTx(tx, turn)
	})
}

func releaseMaintenanceTurnTx(tx *gorm.DB, turn topic.MaintenanceTurn) error {
	return tx.Exec(`UPDATE topic_maintenance_teams SET lease_token=NULL,lease_until=NULL WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND lease_token=?::uuid`, turn.TeamID, turn.SpaceID, turn.Generation, turn.LeaseToken).Error
}

func checkMaintenanceTurn(tx *gorm.DB, turn topic.MaintenanceTurn) error {
	var found bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM topic_maintenance_teams WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND lease_token=?::uuid AND lease_until>clock_timestamp())`, turn.TeamID, turn.SpaceID, turn.Generation, turn.LeaseToken).Row().Scan(&found); err != nil {
		return err
	}
	if !found {
		return topic.ErrLeaseLost
	}
	return nil
}

func maintenancePublicationFence(ctx context.Context, tx *gorm.DB, fence scope) error {
	claim, ok := topic.MaintenanceClaimFromContext(ctx)
	if !ok {
		return nil
	}
	if claim.TeamID != fence.TeamID || claim.SpaceID != fence.SpaceID || claim.Generation != fence.Generation {
		return topic.ErrUnauthorized
	}
	var status string
	err := timeMaintenanceLock(tx, topic.LockWait{Lock: "batch_fence", Phase: "publication_fence", Stage: claim.Kind, TeamID: claim.TeamID, RunID: claim.RunID, BatchID: claim.ID}, func() error {
		return tx.Raw(`SELECT status FROM topic_maintenance_batches WHERE batch_id=?::uuid AND team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND lease_token=?::uuid AND lease_until>clock_timestamp() FOR UPDATE`, claim.ID, fence.TeamID, fence.SpaceID, fence.Generation, claim.LeaseToken).Row().Scan(&status)
	})
	if errors.Is(err, sql.ErrNoRows) || (err == nil && status != "running") {
		return topic.ErrLeaseLost
	}
	return err
}

func lockMaintenanceRun(tx *gorm.DB, runID string) error {
	return timeMaintenanceLock(tx, topic.LockWait{Lock: "run", RunID: runID}, func() error {
		return tx.Exec(`SELECT 1 FROM topic_maintenance_runs WHERE run_id=?::uuid FOR NO KEY UPDATE`, runID).Error
	})
}

func lockMaintenanceProgressTeam(tx *gorm.DB, fence scope) error {
	return timeMaintenanceLock(tx, topic.LockWait{Lock: "team", TeamID: fence.TeamID}, func() error {
		return tx.Exec(`SELECT 1 FROM topic_maintenance_teams
			WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? FOR NO KEY UPDATE`,
			fence.TeamID, fence.SpaceID, fence.Generation).Error
	})
}

var _ topic.MaintenanceRepository = (*Store)(nil)

func expireMaintenanceBatches(tx *gorm.DB, now time.Time) (int64, error) {
	count, err := expireMaintenanceBatchRecords(tx, now)
	if err != nil {
		return count, err
	}
	err = tx.Exec(`UPDATE topic_maintenance_community_work SET lease_batch_id=NULL,lease_until=NULL
		WHERE lease_until<=?`, now).Error
	if err != nil {
		return count, err
	}
	err = tx.Exec(`UPDATE topic_embeddings SET consolidation_batch_id=NULL,consolidation_lease_until=NULL
		WHERE consolidation_lease_until<=?`, now).Error
	return count, err
}

// Lock runs last and count in a fresh statement after concurrent finalizers.
func closeExhaustedRuns(tx *gorm.DB, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	var runs []string
	if err := tx.Raw(`SELECT run_id::text FROM topic_maintenance_runs WHERE max_batches>0 AND status IN ('pending','running')
 AND run_id IN (SELECT batch.run_id FROM topic_maintenance_batches batch WHERE batch.batch_id=ANY(?::uuid[]) AND `+dispatchedLoss+`)
 ORDER BY run_id FOR NO KEY UPDATE`, pq.Array(ids)).Scan(&runs).Error; err != nil {
		return err
	}
	if len(runs) == 0 {
		return nil
	}
	return tx.Exec(`UPDATE topic_maintenance_runs run SET status='incomplete',failure_code='lease_lost',updated_at=clock_timestamp()
 WHERE run.run_id=ANY(?::uuid[]) AND run.completed_batches+`+chargedLosses+`>=run.max_batches`, pq.Array(runs)).Error
}

func expireMaintenanceBatchRecords(tx *gorm.DB, now time.Time) (int64, error) {
	var ids []string
	if err := tx.Raw(`UPDATE topic_maintenance_batches SET status='lost',failure_code='lease_lost' WHERE status='running' AND lease_until<=? RETURNING batch_id::text`, now).Scan(&ids).Error; err != nil {
		return 0, err
	}
	if err := expireWork(tx, ids); err != nil {
		return 0, err
	}
	return int64(len(ids)), closeExhaustedRuns(tx, ids)
}
