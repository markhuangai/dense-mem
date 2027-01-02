package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/domain"
	group "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"gorm.io/gorm"
)

const workSourceJoin = maintenanceActiveSourceJoin + `
 LEFT JOIN live_source live ON (live.team_id,live.shared_space_id,live.space_generation,live.source_id)=
 (source.team_id,source.shared_space_id,source.space_generation,source.source_id)`

func (s *Store) ListEquivalenceWork(ctx context.Context, stage, run, state string, offset, limit int) (group.WorkPage, error) {
	if stage != "" && stage != "equivalence" {
		return group.WorkPage{}, group.ErrInvalid
	}
	page := group.WorkPage{Items: []group.WorkItem{}}
	err := s.readMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		var paused, enabled, open bool
		var observed time.Time
		if err := tx.Raw(`SELECT statement_timestamp(),paused,COALESCE((SELECT value='true' FROM app_config WHERE key=?),false),
 EXISTS(SELECT FROM equivalence_maintenance_windows WHERE starts_at<=statement_timestamp() AND ends_at>statement_timestamp())
 FROM equivalence_maintenance_state WHERE singleton`, domain.AppConfigEquivalenceMaintenanceEnabled).Row().Scan(&observed, &paused, &enabled, &open); err != nil {
			return err
		}
		rows, err := tx.Raw(`WITH live_source AS MATERIALIZED (
 SELECT b.team_id,b.shared_space_id,b.space_generation,item->>'id' AS source_id,b.batch_kind,b.batch_id,b.run_id,b.created_at
 FROM equivalence_maintenance_batches b CROSS JOIN LATERAL jsonb_array_elements(b.sources) item
 WHERE b.status='running' AND b.lease_until>statement_timestamp()
 ), unresolved AS (
 SELECT source.equivalence_status AS state,source.team_id,source.source_id AS id,
 COALESCE(live.run_id,CASE WHEN source.equivalence_status='failed' THEN source.equivalence_last_run_id END) AS run_id,
 COALESCE(live.batch_id,CASE WHEN source.equivalence_status='failed' THEN source.equivalence_batch_id END) AS batch_id,
 COALESCE(live.created_at,source.updated_at) AS updated_at,
 CASE WHEN live.batch_id IS NOT NULL THEN 'in_progress'
 WHEN source.equivalence_status='pending' AND NOT EXISTS(SELECT FROM search_documents d JOIN embedding_contracts ec USING(embedding_contract_id) JOIN search_index_generations g USING(embedding_contract_id)
 WHERE (d.team_id,d.space_id,d.space_generation,d.source_kind,d.source_id,d.source_version)=(source.team_id,source.shared_space_id,source.space_generation,'evidence',source.source_id::uuid,source.source_version)
 AND d.search_state='current' AND d.embedding IS NOT NULL AND ec.lifecycle_state='active' AND g.activation_state='active') THEN 'evidence_embedding_unavailable'
 WHEN source.equivalence_status='pending' THEN 'pending_equivalence' ELSE source.equivalence_reason END AS reason`+workSourceJoin+`
 WHERE source.eligible AND source.equivalence_status IN ('failed','pending')
 ), page AS MATERIALIZED (SELECT * FROM unresolved u WHERE (?='' OR state=? OR (?='blocked' AND state='failed'))
 AND (?='' OR run_id=NULLIF(?,'')::uuid)
 ORDER BY state,updated_at DESC NULLS LAST,team_id,id LIMIT ? OFFSET ?)
 SELECT u.state,u.team_id::text,u.id,COALESCE(u.run_id::text,''),
 COALESCE(u.batch_id::text,historical_id,''),COALESCE(u.updated_at,historical_time),COALESCE(NULLIF(u.reason,''),'history_unavailable'),
 CASE WHEN calls.participated THEN CASE WHEN u.reason='lease_lost' THEN 'uncertain' ELSE 'attempted' END
 WHEN (u.reason='in_progress' OR (b.status='completed' AND b.logical_count IS NOT NULL)) AND calls.unknown=0 THEN 'none' ELSE 'unknown' END,
 calls.total,COALESCE(CASE WHEN u.reason IN ('reported_context_limit','configured_context_limit') THEN b.limit_failure::text END,'null'),
 COALESCE(b.failure_code,historical_failure,''),COALESCE(exchange.provider,''),COALESCE(exchange.model,'') FROM page u
 LEFT JOIN equivalence_maintenance_batches b ON b.batch_id=u.batch_id
 CROSS JOIN LATERAL (
   SELECT NULLIF(count(*),0) AS total,count(*) FILTER(WHERE a.participants IS NULL) AS unknown,
          bool_or(u.id=ANY(a.participants)) AS participated
   FROM equivalence_maintenance_attempts a WHERE a.batch_id=u.batch_id AND NOT a.canceled_before_dispatch
 ) calls
 LEFT JOIN LATERAL (
 SELECT a.request_identity->>'provider' AS provider,a.request_identity->>'model' AS model
 FROM equivalence_maintenance_attempts a WHERE a.batch_id=u.batch_id AND NOT a.canceled_before_dispatch
 AND u.id=ANY(a.participants)
 ORDER BY a.admitted_at DESC,a.assessment_id DESC,a.attempt DESC LIMIT 1
 ) exchange ON true
 LEFT JOIN LATERAL (
   SELECT min(candidate.batch_id::text) AS historical_id,max(candidate.completed_at) AS historical_time,
          max(candidate.failure_code) AS historical_failure
   FROM (
     SELECT b.batch_id,b.completed_at,b.failure_code FROM equivalence_maintenance_batches b
     JOIN memory_spaces m ON (m.team_id,m.id,m.generation)=(b.team_id,b.shared_space_id,b.space_generation)
 WHERE u.batch_id IS NULL AND u.state='failed' AND b.run_id=u.run_id AND b.team_id=u.team_id
       AND m.kind='team_shared' AND m.lifecycle_state='active' AND b.status='completed'
       AND b.sources @> jsonb_build_array(jsonb_build_object('kind','evidence','id',u.id))
     LIMIT 2
   ) candidate HAVING count(*)=1
 ) history ON true
 ORDER BY u.state,u.updated_at DESC NULLS LAST,u.team_id,u.id`, state, state, state, run, run, limit+1, offset).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		var runIDs []string
		for rows.Next() {
			var i group.WorkItem
			i.Stage = "equivalence"
			var over string
			if err := rows.Scan(&i.State, &i.TeamID, &i.ID, &i.RunID, &i.BatchID, &i.UpdatedAt, &i.Reason, &i.Dispatch, &i.BatchAttempts, &over, &i.BatchFailure, &i.Provider, &i.Model); err != nil {
				return err
			}
			if len(page.Items) == limit {
				page.More = true
				break
			}
			if err := json.Unmarshal([]byte(over), &i.LimitFailures); err != nil {
				return err
			}
			if i.Reason == "in_progress" {
				i.StoredState = i.State
				i.State = "active"
				i.Blocker = "active_batch"
			} else if i.State == "pending" {
				switch {
				case !enabled:
					i.Blocker = "maintenance_disabled"
				case paused:
					i.Blocker = "maintenance_paused"
				case !open:
					i.Blocker = "window_closed"
				case i.Reason == "evidence_embedding_unavailable":
					i.Blocker = "missing_evidence_vector"
				default:
					i.Blocker = "awaiting_admission"
				}
			}
			if i.RunID != "" && i.State != "active" {
				runIDs = append(runIDs, i.RunID)
			}
			page.Items = append(page.Items, i)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		// Use the same run-wide scope as the retry command, even on a filtered page.
		scopes, err := maintenanceRetryScopes(tx, runIDs)
		if err != nil {
			return err
		}
		for n := range page.Items {
			item := &page.Items[n]
			if item.State != "active" {
				item.RetryScope = scopes[item.RunID]
			}
		}
		return nil
	})
	return page, err
}

func stageUsage(tx *gorm.DB, ids []string, window bool) (map[string][]group.StageUsage, error) {
	usage := map[string][]group.StageUsage{}
	if len(ids) == 0 {
		return usage, nil
	}
	key := "b.run_id"
	if window {
		key = "b.window_id"
	}
	rows, err := tx.Raw(`SELECT `+key+`::text,b.batch_kind,sum(a.calls),sum(a.input),sum(a.output),sum(a.missing),
 CASE WHEN bool_and(b.logical_count IS NOT NULL) THEN sum(b.logical_count) END,CASE WHEN bool_and(b.skipped_count IS NOT NULL) THEN sum(b.skipped_count) END,
 CASE WHEN bool_and(b.held_count IS NOT NULL) THEN sum(b.held_count) END,CASE WHEN bool_and(b.failed_count IS NOT NULL) THEN sum(b.failed_count) END
 FROM equivalence_maintenance_batches b CROSS JOIN LATERAL (
 SELECT count(*) calls,COALESCE(sum(reported_input),0) input,COALESCE(sum(reported_output),0) output,
 count(*) FILTER(WHERE reconciled_at IS NOT NULL AND COALESCE(reported_input,0)=0 AND COALESCE(reported_output,0)=0 AND COALESCE(reported_total,0)=0) missing
 FROM equivalence_maintenance_attempts a WHERE NOT a.canceled_before_dispatch AND a.batch_id=b.batch_id
 ) a WHERE `+key+`=ANY(?::uuid[]) GROUP BY 1,2 ORDER BY 1,2`, pq.Array(ids)).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var stage group.StageUsage
		if err := rows.Scan(&id, &stage.Stage, &stage.Calls, &stage.Input, &stage.Output, &stage.Missing, &stage.Logical, &stage.Skipped, &stage.Held, &stage.Failed); err != nil {
			return nil, err
		}
		usage[id] = append(usage[id], stage)
	}
	return usage, rows.Err()
}

// Aggregate before the mutable queue can move on to a new run. Regeneration,
// verification and transport retries share one logical participant.
func recordDisposition(tx *gorm.DB, c group.MaintenanceClaim) error {
	if c.LimitFailures != nil {
		data, err := json.Marshal(c.LimitFailures)
		if err != nil {
			return err
		}
		if err = tx.Exec(`UPDATE equivalence_maintenance_batches SET limit_failure=?::jsonb WHERE batch_id=?::uuid`, string(data), c.ID).Error; err != nil {
			return err
		}
	}
	return recordBatchCounts(tx, []string{c.ID}, []int64{int64(len(c.Sources))})
}

func recordBatchCounts(tx *gorm.DB, ids []string, sizes []int64) error {
	return tx.Exec(`WITH metrics AS (
 SELECT b.batch_id,claimed.items,
 (SELECT count(DISTINCT ref) FROM equivalence_maintenance_attempts a CROSS JOIN LATERAL unnest(a.participants) ref WHERE NOT a.canceled_before_dispatch AND a.batch_id=b.batch_id AND ref<>'') AS logical,
 (SELECT count(*) FROM equivalence_maintenance_sources s WHERE s.team_id=b.team_id AND s.shared_space_id=b.shared_space_id AND s.space_generation=b.space_generation
 AND s.source_id IN (SELECT item->>'id' FROM jsonb_array_elements(b.sources) item)
 AND s.equivalence_batch_id=b.batch_id AND s.equivalence_status='failed') failed
 FROM equivalence_maintenance_batches b JOIN unnest(?::uuid[],?::bigint[]) claimed(id,items) ON claimed.id=b.batch_id)
 UPDATE equivalence_maintenance_batches b SET logical_count=m.logical,skipped_count=greatest(0,m.items-m.logical),held_count=0,failed_count=m.failed
 FROM metrics m WHERE b.batch_id=m.batch_id`, pq.Array(ids), pq.Array(sizes)).Error
}
