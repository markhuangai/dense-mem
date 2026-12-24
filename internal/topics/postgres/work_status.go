package postgres

import (
	"context"
	"encoding/json"
	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/domain"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"gorm.io/gorm"
	"time"
)

func readWorkCounts(tx *gorm.DB, team string, c *topic.WorkCounts) error {
	if err := tx.Raw(`SELECT count(*) FILTER(WHERE w.stage='topic_embedding' AND w.state='failed'),
 count(*) FILTER(WHERE w.stage='consolidation' AND w.state='failed'),count(*) FILTER(WHERE w.state='waiting' AND NOT `+repairReady+`),count(*) FILTER(WHERE `+repairReady+`),count(*) FILTER(WHERE w.stage='consolidation' AND w.state='active'),
 count(*) FILTER(WHERE ?='' AND w.next_at>statement_timestamp())`+currentWork+` AND (?='' OR w.team_id=NULLIF(?,'')::uuid)`, team, team, team).Row().Scan(&c.FailedVectors, &c.FailedPairs, &c.WaitingPairs, &c.ReadyPairs, &c.ActivePairs, &c.Delayed); err != nil {
		return err
	}
	return tx.Raw(`SELECT count(*) FILTER(WHERE e.topic_id IS NULL AND NOT EXISTS(SELECT FROM topic_maintenance_work w WHERE
 (w.team_id,w.shared_space_id,w.space_generation,w.topic_id,w.topic_version,w.contract_id)=(t.team_id,t.shared_space_id,t.space_generation,t.topic_id,t.definition_version,ec.embedding_contract_id) AND w.stage='topic_embedding' AND w.state='failed')),count(*) FILTER(WHERE e.consolidation_pending)
 FROM topics t JOIN teams tm ON tm.id=t.team_id AND tm.status='active' AND tm.deleted_at IS NULL
 JOIN memory_spaces sp ON sp.team_id=t.team_id AND sp.id=t.shared_space_id AND sp.generation=t.space_generation AND sp.lifecycle_state='active'
 JOIN embedding_contracts ec ON ec.lifecycle_state='active' AND ec.distance_metric='cosine'
 LEFT JOIN topic_embeddings e ON (e.team_id,e.shared_space_id,e.space_generation,e.topic_id,e.topic_version,e.embedding_contract_id)=
 (t.team_id,t.shared_space_id,t.space_generation,t.topic_id,t.definition_version,ec.embedding_contract_id)
 WHERE NOT t.retired AND (?='' OR t.team_id=NULLIF(?,'')::uuid) AND EXISTS(SELECT 1 FROM search_index_generations g WHERE g.embedding_contract_id=ec.embedding_contract_id AND g.activation_state='active')`, team, team).Row().Scan(&c.MissingVectors, &c.PendingSeeds)
}

const workSourceJoin = maintenanceActiveSourceJoin + `
 LEFT JOIN live_source live ON (live.team_id,live.shared_space_id,live.space_generation,live.source_id)=
 (source.team_id,source.shared_space_id,source.space_generation,source.source_id)`

func (s *Store) ListTopicWork(ctx context.Context, stage, run, state string, offset, limit int) (topic.WorkPage, error) {
	page := topic.WorkPage{Items: []topic.WorkItem{}}
	err := s.readMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		var paused, enabled, open bool
		var observed time.Time
		if err := tx.Raw(`SELECT statement_timestamp(),paused,COALESCE((SELECT value='true' FROM app_config WHERE key=?),false),
 EXISTS(SELECT FROM topic_maintenance_windows WHERE starts_at<=statement_timestamp() AND ends_at>statement_timestamp())
 FROM topic_maintenance_state WHERE singleton`, domain.AppConfigTopicMaintenanceEnabled).Row().Scan(&observed, &paused, &enabled, &open); err != nil {
			return err
		}
		rows, err := tx.Raw(`WITH live_source AS MATERIALIZED (
 SELECT b.team_id,b.shared_space_id,b.space_generation,item->>'id' AS source_id,b.batch_kind,b.batch_id,b.run_id,b.created_at
 FROM topic_maintenance_batches b CROSS JOIN LATERAL jsonb_array_elements(b.sources) item
 WHERE b.status='running' AND b.lease_until>statement_timestamp() AND b.batch_kind IN ('assignment','equivalence')
 ), unresolved AS (
 SELECT 'assignment' AS stage,source.status AS state,source.team_id,source.source_id AS id,'' AS peer,CASE WHEN live.batch_kind='assignment' THEN live.run_id WHEN source.status='failed' AND `+currentSourceFailure+` AND live.batch_id IS NULL THEN source.last_run_id END AS run_id,CASE WHEN live.batch_kind='assignment' THEN live.batch_id WHEN source.status='failed' THEN source.assignment_batch_id END AS batch_id,
 CASE WHEN live.batch_kind='assignment' THEN live.created_at WHEN source.status='failed' THEN (SELECT b.completed_at FROM topic_maintenance_batches b WHERE b.batch_id=source.assignment_batch_id AND b.batch_kind='assignment' AND b.team_id=source.team_id) ELSE source.updated_at END AS updated_at,CASE WHEN live.batch_kind='assignment' THEN 'in_progress' WHEN source.status='pending' THEN 'pending_assignment' WHEN source.status='ambiguous' THEN 'ambiguous_assignment' ELSE source.reason END AS reason,'unknown' AS dispatch,NULL::integer AS attempts,NULL::timestamptz AS next_at,NULL::uuid AS dependency,NULL::uuid AS dependency_run,COALESCE(live.batch_kind<>'assignment',false) AS other_stage`+workSourceJoin+`
 WHERE source.eligible AND source.status IN ('failed','pending','ambiguous')
 UNION ALL SELECT 'equivalence',source.equivalence_status,source.team_id,source.source_id,'',CASE WHEN live.batch_kind='equivalence' THEN live.run_id WHEN source.equivalence_status='failed' AND live.batch_id IS NULL THEN source.equivalence_last_run_id END,CASE WHEN live.batch_kind='equivalence' THEN live.batch_id WHEN source.equivalence_status='failed' THEN source.equivalence_batch_id END,CASE WHEN live.batch_kind='equivalence' THEN live.created_at WHEN source.equivalence_status='failed' THEN (SELECT b.completed_at FROM topic_maintenance_batches b WHERE b.batch_id=source.equivalence_batch_id AND b.batch_kind='equivalence' AND b.team_id=source.team_id) ELSE source.updated_at END AS updated_at,CASE WHEN live.batch_kind='equivalence' THEN 'in_progress' WHEN source.equivalence_status='pending' AND NOT EXISTS(SELECT FROM search_documents d JOIN embedding_contracts ec USING(embedding_contract_id) JOIN search_index_generations g USING(embedding_contract_id)
 WHERE (d.team_id,d.space_id,d.space_generation,d.source_kind,d.source_id,d.source_version)=(source.team_id,source.shared_space_id,source.space_generation,'evidence',source.source_id::uuid,source.source_version)
 AND d.search_state='current' AND d.embedding IS NOT NULL AND ec.lifecycle_state='active' AND g.activation_state='active') THEN 'evidence_embedding_unavailable' WHEN source.equivalence_status='pending' THEN 'pending_equivalence' ELSE source.equivalence_reason END,'unknown',NULL,NULL,NULL,NULL,COALESCE(live.batch_kind<>'equivalence',false)`+workSourceJoin+`
 WHERE source.eligible AND source.equivalence_status IN ('failed','pending')
 UNION ALL SELECT CASE WHEN e.topic_id IS NULL THEN 'topic_embedding' ELSE 'consolidation' END,'pending',t.team_id,t.topic_id::text,'',NULL,NULL,NULL,
 CASE WHEN e.topic_id IS NULL THEN 'missing_vector' ELSE 'pending_seed' END,'unknown',NULL,NULL,NULL,NULL,false
 FROM topics t JOIN teams tm ON tm.id=t.team_id AND tm.status='active' AND tm.deleted_at IS NULL
 JOIN memory_spaces sp ON sp.team_id=t.team_id AND sp.id=t.shared_space_id AND sp.generation=t.space_generation AND sp.lifecycle_state='active'
 JOIN embedding_contracts ec ON ec.lifecycle_state='active' AND ec.distance_metric='cosine'
 LEFT JOIN topic_embeddings e ON (e.team_id,e.shared_space_id,e.space_generation,e.topic_id,e.topic_version,e.embedding_contract_id)=
 (t.team_id,t.shared_space_id,t.space_generation,t.topic_id,t.definition_version,ec.embedding_contract_id)
 WHERE NOT t.retired AND (e.consolidation_pending OR (e.topic_id IS NULL AND NOT EXISTS(SELECT 1 FROM topic_maintenance_work w
 WHERE (w.team_id,w.shared_space_id,w.space_generation,w.topic_id,w.topic_version,w.contract_id)=(t.team_id,t.shared_space_id,t.space_generation,t.topic_id,t.definition_version,ec.embedding_contract_id)
 AND w.stage='topic_embedding'))) AND EXISTS(SELECT 1 FROM search_index_generations g WHERE g.embedding_contract_id=ec.embedding_contract_id AND g.activation_state='active')
 UNION ALL SELECT 'community','pending',current.team_id,current.topic_id::text,'',NULL,NULL,NULL,'pending_placement','unknown',NULL,NULL,NULL,NULL,false
 FROM topic_maintenance_community_work work JOIN topics current USING(team_id,shared_space_id,space_generation,topic_id)
 JOIN teams tm ON tm.id=work.team_id AND tm.status='active' AND tm.deleted_at IS NULL
 JOIN memory_spaces sp ON sp.team_id=work.team_id AND sp.id=work.shared_space_id AND sp.generation=work.space_generation AND sp.lifecycle_state='active'
 WHERE work.ready_at IS NOT NULL AND work.topic_version=current.definition_version AND NOT current.retired AND `+communityEligible+` AND NOT EXISTS(SELECT 1`+placementWork+`)
 UNION ALL SELECT w.stage,CASE WHEN `+repairReady+` THEN 'pending' ELSE w.state END,w.team_id,w.topic_id::text,w.peer_id::text,w.run_id,w.batch_id,w.updated_at,CASE WHEN `+repairReady+` THEN 'pending_publication' WHEN w.state='active' THEN 'in_progress' ELSE w.reason END,w.dispatch,w.attempts,w.next_at,
 (SELECT src.source_id::uuid`+repairBlockers+` ORDER BY (src.status='failed') DESC,src.source_id LIMIT 1),
 (SELECT src.last_run_id`+repairBlockers+` AND src.status='failed' ORDER BY src.source_id LIMIT 1),false`+currentWork+` AND (w.state IN ('failed','waiting') OR (w.state='active' AND w.stage IN ('topic_embedding','community')))
 ), page AS MATERIALIZED (SELECT * FROM unresolved u WHERE (?='' OR state=? OR (?='pending' AND state='active') OR (?='blocked' AND state IN ('failed','waiting'))) AND (?='' OR stage=?) AND (?='' OR run_id=NULLIF(?,'')::uuid)
 ORDER BY state,updated_at DESC NULLS LAST,team_id,stage,id,peer LIMIT ? OFFSET ?)
 SELECT stage,state,team_id::text,id,COALESCE(peer,''),COALESCE(run_id::text,''),COALESCE(batch_id::text,historical_id,''),COALESCE(updated_at,historical_time),COALESCE(NULLIF(reason,''),'history_unavailable'),CASE WHEN dispatch='unknown' AND EXISTS(SELECT FROM topic_maintenance_attempts a WHERE NOT a.canceled_before_dispatch AND a.batch_id=u.batch_id AND u.id=ANY(a.participants)) THEN
 CASE WHEN reason='lease_lost' THEN 'uncertain' ELSE 'attempted' END WHEN u.stage IN ('assignment','equivalence') AND EXISTS(SELECT FROM topic_maintenance_batches b WHERE b.batch_id=u.batch_id AND b.status='completed' AND b.logical_count IS NOT NULL)
 AND NOT EXISTS(SELECT FROM topic_maintenance_attempts a WHERE NOT a.canceled_before_dispatch AND a.batch_id=u.batch_id AND a.participants IS NULL) THEN 'none' ELSE dispatch END,attempts,next_at,
 COALESCE(dependency::text,''),COALESCE(dependency_run::text,''),CASE WHEN stage='topic_embedding' THEN (SELECT b.vector_calls FROM topic_maintenance_batches b WHERE b.batch_id=u.batch_id) WHEN batch_id IS NOT NULL THEN
 (SELECT NULLIF(count(*),0) FROM topic_maintenance_attempts a WHERE NOT a.canceled_before_dispatch AND a.batch_id=u.batch_id) END,
 COALESCE((SELECT b.limit_failure::text FROM topic_maintenance_batches b WHERE b.batch_id=u.batch_id AND u.reason IN ('reported_context_limit','configured_context_limit')),'null'),
 COALESCE((SELECT jsonb_object_agg(r.stage,r.total)::text FROM (SELECT x.stage,count(*) AS total FROM unresolved x WHERE x.run_id=u.run_id AND x.state='failed' AND x.reason IS DISTINCT FROM 'in_progress' GROUP BY x.stage) r),'null')
 ,COALESCE((SELECT b.failure_code FROM topic_maintenance_batches b WHERE b.batch_id=u.batch_id),historical_failure,''),
 COALESCE((SELECT w.conflict_parent::text FROM topic_maintenance_work w WHERE u.reason='community_hierarchy_conflict' AND w.batch_id=u.batch_id AND w.topic_id::text=u.id AND w.stage='community'),'')
,COALESCE((SELECT jsonb_build_object('id',ec.embedding_contract_id,'model',ec.model,'dimensions',ec.dimensions)::text
 FROM topic_maintenance_work w JOIN embedding_contracts ec ON ec.embedding_contract_id=w.contract_id
 WHERE u.stage='topic_embedding' AND w.stage=u.stage AND w.team_id=u.team_id AND w.topic_id::text=u.id AND w.batch_id=u.batch_id),'null')
 ,other_stage,COALESCE(exchange.provider,''),COALESCE(exchange.model,'') FROM page u
 LEFT JOIN LATERAL (
 SELECT a.request_identity->>'provider' AS provider,a.request_identity->>'model' AS model
 FROM topic_maintenance_attempts a WHERE a.batch_id=u.batch_id AND NOT a.canceled_before_dispatch
 AND concat_ws(':',u.id,NULLIF(u.peer,''))=ANY(a.participants)
 ORDER BY a.admitted_at DESC,a.assessment_id DESC,a.attempt DESC LIMIT 1
 ) exchange ON true
 LEFT JOIN LATERAL (
   SELECT min(candidate.batch_id::text) AS historical_id,max(candidate.completed_at) AS historical_time,
          max(candidate.failure_code) AS historical_failure
   FROM (
     SELECT b.batch_id,b.completed_at,b.failure_code FROM topic_maintenance_batches b
     JOIN memory_spaces m ON (m.team_id,m.id,m.generation)=(b.team_id,b.shared_space_id,b.space_generation)
     WHERE u.batch_id IS NULL AND u.state='failed' AND u.stage IN ('assignment','equivalence')
       AND b.run_id=u.run_id AND b.batch_kind=u.stage AND b.team_id=u.team_id
       AND m.kind='team_shared' AND m.lifecycle_state='active' AND b.status='completed'
       AND b.sources @> jsonb_build_array(jsonb_build_object('kind','evidence','id',u.id))
     LIMIT 2
   ) candidate HAVING count(*)=1
 ) history ON true
 ORDER BY u.state,u.updated_at DESC NULLS LAST,u.team_id,u.stage,u.id,u.peer`, state, state, state, state, stage, stage, run, run, limit+1, offset).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var i topic.WorkItem
			var over, scope, embedding string
			var otherStage bool
			if err := rows.Scan(&i.Stage, &i.State, &i.TeamID, &i.ID, &i.Peer, &i.RunID, &i.BatchID, &i.UpdatedAt, &i.Reason, &i.Dispatch, &i.Attempts, &i.NextAt, &i.Dependency, &i.DependencyRun, &i.BatchAttempts, &over, &scope, &i.BatchFailure, &i.ConflictParent, &embedding, &otherStage, &i.Provider, &i.Model); err != nil {
				return err
			}
			if len(page.Items) == limit {
				page.More = true
				break
			}
			if err := json.Unmarshal([]byte(embedding), &i.Embedding); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(over), &i.LimitFailures); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(scope), &i.RetryScope); err != nil {
				return err
			}
			if otherStage {
				i.Blocker = "another_stage_in_progress"
			} else if i.Reason == "in_progress" {
				i.RetryScope = nil
				i.State = "active"
				i.Blocker = "active_batch"
			} else if i.State == "pending" || i.NextAt != nil && !i.NextAt.After(observed) {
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
			page.Items = append(page.Items, i)
		}
		return rows.Err()
	})
	return page, err
}

func stageUsage(tx *gorm.DB, ids []string, window bool) (map[string][]topic.StageUsage, error) {
	usage := map[string][]topic.StageUsage{}
	if len(ids) == 0 {
		return usage, nil
	}
	key := "b.run_id"
	if window {
		key = "b.window_id"
	}
	rows, err := tx.Raw(`SELECT `+key+`::text,b.batch_kind,sum(a.calls+b.vector_calls),sum(a.input+b.vector_input),sum(a.output),sum(a.missing+CASE WHEN b.status='running' THEN 0 ELSE b.vector_calls-b.vector_reports END),
 CASE WHEN bool_and(b.logical_count IS NOT NULL) THEN sum(b.logical_count) END,CASE WHEN bool_and(b.skipped_count IS NOT NULL) THEN sum(b.skipped_count) END,CASE WHEN bool_and(b.held_count IS NOT NULL) THEN sum(b.held_count) END,CASE WHEN bool_and(b.failed_count IS NOT NULL) THEN sum(b.failed_count) END,sum(b.vector_calls)
 FROM topic_maintenance_batches b CROSS JOIN LATERAL (
 SELECT count(*) calls,COALESCE(sum(reported_input),0) input,COALESCE(sum(reported_output),0) output,
 count(*) FILTER(WHERE reconciled_at IS NOT NULL AND COALESCE(reported_input,0)=0 AND COALESCE(reported_output,0)=0 AND COALESCE(reported_total,0)=0) missing
 FROM topic_maintenance_attempts a WHERE NOT a.canceled_before_dispatch AND a.batch_id=b.batch_id
 ) a WHERE `+key+`=ANY(?::uuid[]) GROUP BY 1,2 ORDER BY 1,2`, pq.Array(ids)).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var stage topic.StageUsage
		if err := rows.Scan(&id, &stage.Stage, &stage.Calls, &stage.Input, &stage.Output, &stage.Missing, &stage.Logical, &stage.Skipped, &stage.Held, &stage.Failed, &stage.VectorCalls); err != nil {
			return nil, err
		}
		usage[id] = append(usage[id], stage)
	}
	return usage, rows.Err()
}

// Aggregate before the mutable queue can move on to a new run. Regeneration,
// verification and transport retries share one logical participant.
func recordDisposition(tx *gorm.DB, c topic.MaintenanceClaim) error {
	if c.Dispositions != nil && len(*c.Dispositions) > 0 {
		if err := readDispositionCalls(tx, c); err != nil {
			return err
		}
	}
	return recordBatchCounts(tx, []string{c.ID}, []int64{int64(len(c.Subjects) + len(c.Sources))})
}

func recordBatchCounts(tx *gorm.DB, ids []string, sizes []int64) error {
	return tx.Exec(`WITH metrics AS (
 SELECT b.batch_id,claimed.items,(SELECT count(DISTINCT participant) FROM jsonb_array_elements(b.vector_exchanges) x(call)
 CROSS JOIN LATERAL jsonb_array_elements_text(x.call->'participants') p(participant))+(SELECT count(DISTINCT ref) FROM topic_maintenance_attempts a CROSS JOIN LATERAL unnest(a.participants) ref WHERE NOT a.canceled_before_dispatch AND a.batch_id=b.batch_id AND ref<>'') AS logical,
 (SELECT count(*) FROM topic_maintenance_work w WHERE w.batch_id=b.batch_id AND state='waiting') held,
 (SELECT count(*) FROM topic_maintenance_work w WHERE w.batch_id=b.batch_id AND state='failed')+
 (SELECT count(*) FROM topic_maintenance_sources s WHERE s.team_id=b.team_id AND s.shared_space_id=b.shared_space_id AND s.space_generation=b.space_generation
 AND s.source_id IN (SELECT item->>'id' FROM jsonb_array_elements(b.sources) item)
 AND ((s.assignment_batch_id=b.batch_id AND s.status='failed') OR (s.equivalence_batch_id=b.batch_id AND s.equivalence_status='failed'))) failed
 FROM topic_maintenance_batches b JOIN unnest(?::uuid[],?::bigint[]) claimed(id,items) ON claimed.id=b.batch_id)
 UPDATE topic_maintenance_batches b SET logical_count=m.logical,skipped_count=greatest(0,m.items-m.logical),held_count=m.held,failed_count=m.failed
 FROM metrics m WHERE b.batch_id=m.batch_id`, pq.Array(ids), pq.Array(sizes)).Error
}

// A reported usage figure belongs to a whole exchange. Only count that
// exchange for participants actually sent, without allocating tokens to items.
func readDispositionCalls(tx *gorm.DB, c topic.MaintenanceClaim) error {
	items := *c.Dispositions
	ids := make([]string, len(items))
	for i := range items {
		ids[i] = items[i].ID
	}
	query := `SELECT ref.ordinal,count(a.attempt),
 COALESCE(bool_and(coalesce(a.reported_input,0)+coalesce(a.reported_output,0)+coalesce(a.reported_total,0)>0),false),
 count(a.attempt) FILTER(WHERE a.participants IS NULL)
 FROM topic_maintenance_batches b CROSS JOIN unnest(?::text[]) WITH ORDINALITY ref(id,ordinal)
 LEFT JOIN topic_maintenance_attempts a ON NOT a.canceled_before_dispatch AND a.batch_id=b.batch_id AND (a.participants IS NULL OR ref.id=ANY(a.participants))
 WHERE b.batch_id=?::uuid GROUP BY ref.ordinal`
	if c.Kind == "topic_embedding" {
		query = `SELECT ref.ordinal,count(x.call),coalesce(bool_and(x.call->'input' IS NOT NULL),false),0
 FROM topic_maintenance_batches b CROSS JOIN unnest(?::text[]) WITH ORDINALITY ref(id,ordinal)
 LEFT JOIN LATERAL jsonb_array_elements(b.vector_exchanges) x(call) ON jsonb_exists(x.call->'participants',ref.id)
 WHERE b.batch_id=?::uuid GROUP BY ref.ordinal`
	}
	rows, err := tx.Raw(query, pq.Array(ids), c.ID).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var index, calls, unknown int
		var usage bool
		if err := rows.Scan(&index, &calls, &usage, &unknown); err != nil {
			return err
		}
		d := &items[index-1]
		d.Calls, d.UsageAvailable = calls, usage
		if d.Dispatch == "" {
			d.Dispatch = "none"
			if calls > unknown {
				d.Dispatch = "attempted"
				d.Attempts = 1
			} else if unknown > 0 {
				d.Dispatch = "uncertain"
			}
		}
	}
	return rows.Err()
}
