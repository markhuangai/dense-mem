package postgres

import (
	"database/sql"
	"encoding/json"
	"github.com/lib/pq"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"gorm.io/gorm"
	"time"
)

// The same predicate gates selection before LIMIT and admission under the
// team lock. Unknown history and uncertain dispatch never retry on a timer.
const workDue = workDueBy + `statement_timestamp())`
const workDueBy = `(w.state='failed' AND NOT w.historical AND w.attempts<3 AND w.next_at<=`

const placementParent = `(SELECT concat_ws(':',parent.topic_id,parent.material_definition_version,parent.retired)
 FROM topics q JOIN topics parent ON
 (parent.team_id,parent.shared_space_id,parent.space_generation,parent.topic_id)=(q.team_id,q.shared_space_id,q.space_generation,q.parent_topic_id)
 WHERE (q.team_id,q.shared_space_id,q.space_generation,q.topic_id)=(w.team_id,w.shared_space_id,w.space_generation,w.topic_id))`

// Snapshot only the edges examined for a rejected placement. The path
// includes the first edge beyond MaxParentDepth, just like the cycle check.
const conflictPath = `ARRAY(WITH RECURSIVE path(id,depth) AS (
 SELECT rejected.parent_topic_id,1
 UNION ALL
 SELECT ancestor.parent_topic_id,path.depth+1 FROM path JOIN topics ancestor ON
 (ancestor.team_id,ancestor.shared_space_id,ancestor.space_generation,ancestor.topic_id)=
 (rejected.team_id,rejected.shared_space_id,rejected.space_generation,path.id)
 WHERE NOT ancestor.retired AND path.depth<32)
 SELECT id FROM path WHERE id IS NOT NULL ORDER BY depth)`

// A rejected candidate may differ from the currently installed parent.
const sameParent = `(w.parent_identity IS NOT DISTINCT FROM ` + placementParent + `
 AND (w.conflict_parent IS NULL OR EXISTS(SELECT FROM topics rejected WHERE
 (rejected.team_id,rejected.shared_space_id,rejected.space_generation,rejected.topic_id)=
 (w.team_id,w.shared_space_id,w.space_generation,w.conflict_parent)
 AND NOT rejected.retired AND rejected.material_definition_version=w.conflict_version
 AND w.conflict_path=` + conflictPath + `)))`

const placementWork = ` FROM topic_maintenance_work w WHERE
 (w.team_id,w.shared_space_id,w.space_generation,w.topic_id)=(work.team_id,work.shared_space_id,work.space_generation,work.topic_id)
 AND w.stage='community' AND w.topic_version=current.material_definition_version AND ` + sameParent

func reserveWork(tx *gorm.DB, turn topic.MaintenanceTurn, c *topic.MaintenanceClaim) error {
	if len(c.Subjects) == 0 {
		return nil
	}
	input, err := json.Marshal(c.Subjects)
	if err != nil {
		return err
	}
	// Lock matching holds in key order. Only an exact match can supply a
	// retry, a resumed proposal or a snapshot for unstarted-work recovery.
	// A live claim, even for an older version, must never be overwritten.
	var previous pq.StringArray
	err = tx.Raw(`WITH subjects AS (
 SELECT n,(item->>'ID')::uuid AS id,(item->>'Version')::bigint AS version,
 NULLIF(item->>'Peer','')::uuid AS peer,NULLIF((item->>'PeerVersion')::bigint,0) AS peer_version,
 NULLIF(item->>'Contract','')::uuid AS contract,(item->>'Resume')::boolean AS resume
 FROM jsonb_array_elements(?::jsonb) WITH ORDINALITY AS items(item,n)
), holds AS MATERIALIZED (
 SELECT s.n,w AS prior,CASE WHEN ?<>'' THEN w.state='failed' AND w.run_id=NULLIF(?,'')::uuid
 WHEN s.resume THEN w.state='waiting' ELSE `+workDue+` END AS ready
 FROM subjects s JOIN topic_maintenance_work w ON w.topic_id=s.id AND w.topic_version=s.version
 AND w.peer_id IS NOT DISTINCT FROM s.peer AND w.peer_version IS NOT DISTINCT FROM s.peer_version
 AND w.contract_id IS NOT DISTINCT FROM s.contract
 WHERE w.team_id=?::uuid AND w.shared_space_id=?::uuid AND w.space_generation=? AND w.stage=?
 AND (w.stage<>'community' OR `+sameParent+`)
 ORDER BY w.topic_id,w.peer_id FOR UPDATE OF w
), reserved AS (
 INSERT INTO topic_maintenance_work AS work(team_id,shared_space_id,space_generation,stage,
 topic_id,topic_version,peer_id,peer_version,contract_id,state,attempts,run_id,batch_id,dispatch,previous,historical,dependencies)
 SELECT ?::uuid,?::uuid,?,?,s.id,s.version,s.peer,s.peer_version,s.contract,'active',
 CASE WHEN ? THEN 0 ELSE COALESCE((h.prior).attempts,0) END,?::uuid,?::uuid,'none',
 to_jsonb(h.prior)-'previous',COALESCE((h.prior).historical,false),
 CASE WHEN s.resume THEN (h.prior).dependencies ELSE '{}'::uuid[] END
 FROM subjects s LEFT JOIN holds h USING(n)
 WHERE h.ready OR (h.n IS NULL AND NOT s.resume AND ?='')
 ORDER BY s.id,s.peer
 ON CONFLICT(team_id,shared_space_id,space_generation,stage,topic_id,peer_id) DO UPDATE SET
 previous=excluded.previous,historical=excluded.historical,topic_version=excluded.topic_version,
 peer_version=excluded.peer_version,contract_id=excluded.contract_id,state='active',reason=NULL,conflict_parent=NULL,
 attempts=excluded.attempts,run_id=excluded.run_id,batch_id=excluded.batch_id,next_at=NULL,
 updated_at=clock_timestamp(),dispatch='none',dependencies=excluded.dependencies
 WHERE work.state<>'active'
 RETURNING topic_id,peer_id,COALESCE(previous->>'state','pending') AS prior_state
)
 SELECT array_agg(r.prior_state ORDER BY s.n) FROM reserved r JOIN subjects s
 ON s.id=r.topic_id AND s.peer IS NOT DISTINCT FROM r.peer_id`,
		string(input), turn.RetryRunID, turn.RetryRunID, c.TeamID, c.SpaceID, c.Generation, c.Kind,
		c.TeamID, c.SpaceID, c.Generation, c.Kind, turn.RetryRunID != "", c.RunID, c.ID, turn.RetryRunID).Row().Scan(&previous)
	if err != nil {
		return err
	}
	if len(previous) != len(c.Subjects) {
		return topic.ErrSourceStale
	}
	for i := range c.Subjects {
		c.Subjects[i].Previous = previous[i]
	}
	// Selection runs outside this transaction. Recheck the live endpoints,
	// vector gap or outstanding pair before committing any reservation.
	if c.Kind == "topic_embedding" || c.Kind == "consolidation" {
		var count int
		if err := tx.Raw(`SELECT count(*)`+currentWork+` AND w.state='active' AND w.batch_id=?::uuid
 AND (w.stage<>'topic_embedding' OR EXISTS(SELECT FROM search_index_generations g WHERE g.embedding_contract_id=w.contract_id
 AND g.search_index_generation_id=NULLIF(?,'')::uuid AND g.activation_state='active'))`, c.ID, c.VectorGenerationID).Row().Scan(&count); err != nil {
			return err
		}
		if count != len(c.Subjects) {
			return topic.ErrSourceStale
		}
	}
	if c.Kind == "community" {
		return tx.Exec(`UPDATE topic_maintenance_work w SET parent_identity=`+placementParent+` WHERE w.batch_id=?::uuid AND state='active'`, c.ID).Error
	}
	return nil
}

func finishWork(tx *gorm.DB, c topic.MaintenanceClaim, failure string, now time.Time) error {
	if c.LimitFailures != nil {
		data, err := json.Marshal(c.LimitFailures)
		if err != nil {
			return err
		}
		if err = tx.Exec(`UPDATE topic_maintenance_batches SET limit_failure=?::jsonb WHERE batch_id=?::uuid`, string(data), c.ID).Error; err != nil {
			return err
		}
	}
	if c.Kind == "topic_embedding" {
		var started bool
		if err := tx.Raw(`SELECT vector_calls>0 FROM topic_maintenance_batches WHERE batch_id=?::uuid`, c.ID).Row().Scan(&started); err != nil {
			return err
		}
		// A transient capacity wait can expire before the first admission.
		// Keep permanent configuration failures visible even with no calls.
		c.ReleaseUnstarted = c.ReleaseUnstarted || started || c.Failures[""].Transient
	}
	switch failure {
	case "maintenance_paused", "maintenance_disabled", "window_closed", "request_cancelled", "lease_lost":
		c.ReleaseUnstarted = true
	}
	if c.ReleaseUnstarted {
		if err := releaseUnstarted(tx, []string{c.ID}); err != nil {
			return err
		}
	}
	for _, item := range c.Subjects {
		key := item.ID
		if item.Peer != "" {
			key += ":" + item.Peer
		}
		f, ok := c.Failures[key]
		if !ok {
			f = c.Failures[""]
		}
		if f.Reason == "" {
			f.Reason = failure
		}
		// An alias-only edit rotates the queue lease without replacing the
		// failed input. Do not discard a charged retry with that lease.
		if c.Kind == "community" && item.Previous == "failed" && (f.Reason == "stale_input" || f.Reason == "source_stale") {
			var unchanged bool
			if err := tx.Raw(`SELECT EXISTS(SELECT 1`+currentWork+`
              AND w.batch_id=?::uuid AND w.topic_id=?::uuid AND w.state='active' AND w.dispatch='attempted')`, c.ID, item.ID).Row().Scan(&unchanged); err != nil {
				return err
			}
			if unchanged {
				f = topic.WorkFailure{Reason: "publication_unconfirmed"}
			}
		}
		if f.Reason == "merged_in_batch" || f.Reason == "stale_input" || f.Reason == "source_stale" {
			if err := tx.Exec(`DELETE FROM topic_maintenance_work WHERE batch_id=?::uuid AND topic_id=?::uuid AND peer_id IS NOT DISTINCT FROM NULLIF(?,'')::uuid AND state='active'`, c.ID, item.ID, item.Peer).Error; err != nil {
				return err
			}
			continue
		}
		if f.Reason == "" {
			f.Reason = "publication_unconfirmed"
		}
		d := topic.WorkDisposition{ID: key, Previous: item.Previous, Revision: item.Version, State: "failed", Reason: f.Reason}
		var parent, version, path any
		if f.Conflict != nil {
			parent, version, path = f.Conflict.ParentID, f.Conflict.MaterialVersion, pq.Array(f.Conflict.Path)
		}
		if err := tx.Raw(`UPDATE topic_maintenance_work AS w SET state='failed',reason=?,conflict_parent=?::uuid,
 conflict_version=?,conflict_path=?::uuid[],updated_at=?,previous=NULL,next_at=CASE WHEN NOT historical AND dispatch='attempted' THEN CASE attempts WHEN 1 THEN ?::timestamptz WHEN 2 THEN ?::timestamptz END END
    WHERE batch_id=?::uuid AND state='active' AND topic_id=?::uuid AND peer_id IS NOT DISTINCT FROM NULLIF(?,'')::uuid RETURNING attempts,dispatch,next_at`,
			f.Reason, parent, version, path, now, f.Next(c.Kind, 1, now), f.Next(c.Kind, 2, now), c.ID, item.ID, item.Peer).Row().Scan(&d.Attempts, &d.Dispatch, &d.NextAt); err != nil {
			if err == sql.ErrNoRows {
				continue
			}
			return err
		}
		if c.Dispositions != nil {
			*c.Dispositions = append(*c.Dispositions, d)
		}
	}
	return nil
}

// Restore the exact hold (including its original run) if no exchange was admitted.
func releaseUnstarted(tx *gorm.DB, ids []string) error {
	if err := tx.Exec(`DELETE FROM topic_maintenance_work WHERE batch_id=ANY(?::uuid[]) AND state='active' AND dispatch='none' AND previous IS NULL`, pq.Array(ids)).Error; err != nil {
		return err
	}
	return tx.Exec(`WITH saved AS (
 SELECT w.batch_id AS active_batch,jsonb_populate_record(NULL::topic_maintenance_work,w.previous) AS prior
 FROM topic_maintenance_work w WHERE w.batch_id=ANY(?::uuid[]) AND w.state='active' AND w.dispatch='none' AND w.previous IS NOT NULL)
 UPDATE topic_maintenance_work w SET state=(prior).state,dispatch=(prior).dispatch,attempts=(prior).attempts,reason=(prior).reason,
 conflict_parent=(prior).conflict_parent,conflict_version=(prior).conflict_version,conflict_path=(prior).conflict_path,next_at=(prior).next_at,dependencies=(prior).dependencies,updated_at=(prior).updated_at,previous=NULL,
 run_id=(prior).run_id,batch_id=(prior).batch_id FROM saved WHERE w.batch_id=active_batch AND w.topic_id=(prior).topic_id AND w.peer_id IS NOT DISTINCT FROM (prior).peer_id`, pq.Array(ids)).Error
}

func reconcileLostAttempts(tx *gorm.DB, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	// Admission holds the same batch lock. A lost request without a
	// report ends as unavailable usage, never as a fabricated token count.
	return tx.Exec(`UPDATE topic_maintenance_attempts SET reconciled_at=clock_timestamp()
 WHERE batch_id=ANY(?::uuid[]) AND reconciled_at IS NULL`, pq.Array(ids)).Error
}

func expireWork(tx *gorm.DB, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if err := reconcileLostAttempts(tx, ids); err != nil {
		return err
	}
	if err := releaseUnstarted(tx, ids); err != nil {
		return err
	}
	if err := tx.Exec(`WITH lost AS (
 SELECT b.*,item->>'id' AS evidence_id FROM topic_maintenance_batches b CROSS JOIN LATERAL jsonb_array_elements(b.sources) item
 WHERE b.batch_id=ANY(?::uuid[]) AND b.batch_kind IN ('assignment','equivalence') AND EXISTS(SELECT FROM topic_maintenance_attempts a WHERE NOT a.canceled_before_dispatch AND a.batch_id=b.batch_id AND (a.participants IS NULL OR item->>'id'=ANY(a.participants)))
 )
 UPDATE topic_maintenance_sources SET
 force_reassessment=force_reassessment OR (b.batch_kind='assignment' AND `+assignmentSupportChanged+`),
 assignment_support=CASE WHEN b.batch_kind='assignment' THEN `+assignmentSupport+` ELSE assignment_support END, failure_dependencies=CASE WHEN b.batch_kind='assignment' THEN `+assignmentDependencies+` ELSE failure_dependencies END,
 status=CASE WHEN b.batch_kind='assignment' THEN 'failed' ELSE topic_maintenance_sources.status END,
 reason=CASE WHEN b.batch_kind='assignment' THEN 'lease_lost' ELSE topic_maintenance_sources.reason END,
 assignment_batch_id=CASE WHEN b.batch_kind='assignment' THEN b.batch_id ELSE topic_maintenance_sources.assignment_batch_id END,
 last_run_id=CASE WHEN b.batch_kind='assignment' THEN b.run_id ELSE topic_maintenance_sources.last_run_id END,
 equivalence_status=CASE WHEN b.batch_kind='equivalence' THEN 'failed' ELSE topic_maintenance_sources.equivalence_status END,
 equivalence_reason=CASE WHEN b.batch_kind='equivalence' THEN 'lease_lost' ELSE topic_maintenance_sources.equivalence_reason END,
 equivalence_batch_id=CASE WHEN b.batch_kind='equivalence' THEN b.batch_id ELSE topic_maintenance_sources.equivalence_batch_id END,
 equivalence_last_run_id=CASE WHEN b.batch_kind='equivalence' THEN b.run_id ELSE topic_maintenance_sources.equivalence_last_run_id END,
 updated_at=clock_timestamp() FROM lost b WHERE
 (topic_maintenance_sources.team_id,topic_maintenance_sources.shared_space_id,topic_maintenance_sources.space_generation,topic_maintenance_sources.source_id)=(b.team_id,b.shared_space_id,b.space_generation,b.evidence_id)
 AND topic_maintenance_sources.source_kind='evidence' AND topic_maintenance_sources.eligible AND
 ((b.batch_kind='assignment' AND topic_maintenance_sources.status IN ('pending','failed')
 AND (b.assignment_inputs IS NULL OR b.assignment_inputs->topic_maintenance_sources.source_id=`+assignmentInputs+`)
 AND b.revisions->>('evidence:'||topic_maintenance_sources.source_id)=topic_maintenance_sources.revision::text)
 OR (b.batch_kind='equivalence' AND topic_maintenance_sources.equivalence_status IN ('pending','failed') AND
 CASE WHEN b.equivalence_fingerprints IS NULL THEN b.revisions->>('evidence:'||topic_maintenance_sources.source_id)=topic_maintenance_sources.revision::text
 ELSE b.equivalence_fingerprints->>('evidence:'||topic_maintenance_sources.source_id)=topic_maintenance_sources.fingerprint
 AND topic_maintenance_sources.fingerprint=topic_maintenance_sources.equivalence_fingerprint END))`, pq.Array(ids)).Error; err != nil {
		return err
	}
	return tx.Exec(`UPDATE topic_maintenance_work SET state='failed',reason='lease_lost',previous=NULL,dispatch='uncertain',updated_at=clock_timestamp()
 WHERE state='active' AND batch_id=ANY(?::uuid[])`, pq.Array(ids)).Error
}

// Only unresolved pairs are revisited here. Fresh pairs come from bounded ANN
// seed discovery. Retired endpoints and old embedding contracts do not qualify.
const placementPending = `EXISTS(SELECT 1 FROM topic_maintenance_community_work queue WHERE
 (queue.team_id,queue.shared_space_id,queue.space_generation,queue.topic_id,queue.topic_version)=
 (current.team_id,current.shared_space_id,current.space_generation,current.topic_id,current.definition_version)
 AND queue.ready_at IS NOT NULL)`

const currentWork = ` FROM topic_maintenance_work w JOIN topics current ON
 (current.team_id,current.shared_space_id,current.space_generation,current.topic_id)=(w.team_id,w.shared_space_id,w.space_generation,w.topic_id)
 JOIN teams wt ON wt.id=w.team_id AND wt.status='active' AND wt.deleted_at IS NULL
 JOIN memory_spaces ws ON ws.team_id=w.team_id AND ws.id=w.shared_space_id AND ws.generation=w.space_generation AND ws.lifecycle_state='active' AND ws.kind='team_shared'
 LEFT JOIN topics peer ON (peer.team_id,peer.shared_space_id,peer.space_generation,peer.topic_id,peer.definition_version)=
 (w.team_id,w.shared_space_id,w.space_generation,w.peer_id,w.peer_version) AND NOT peer.retired
 WHERE NOT current.retired AND (
 (w.stage='community' AND current.material_definition_version=w.topic_version AND ` + sameParent + ` AND ` + placementPending + ` AND ` + communityEligible + `)
 OR (current.definition_version=w.topic_version AND EXISTS(SELECT 1 FROM embedding_contracts ec JOIN search_index_generations gen USING(embedding_contract_id)
 WHERE ec.embedding_contract_id=w.contract_id AND ec.lifecycle_state='active' AND gen.activation_state='active')
 AND ((w.stage='topic_embedding' AND NOT EXISTS(SELECT FROM topic_embeddings e WHERE
 (e.team_id,e.shared_space_id,e.space_generation,e.topic_id,e.topic_version,e.embedding_contract_id)=
 (w.team_id,w.shared_space_id,w.space_generation,w.topic_id,w.topic_version,w.contract_id)))
 OR (w.stage='consolidation' AND peer.topic_id IS NOT NULL AND NOT EXISTS(SELECT FROM topic_consolidation_assessments done WHERE
 (done.team_id,done.shared_space_id,done.space_generation,done.left_topic_id,done.left_version,done.right_topic_id,done.right_version,done.embedding_contract_id)=
 (w.team_id,w.shared_space_id,w.space_generation,w.topic_id,w.topic_version,w.peer_id,w.peer_version,w.contract_id))))))`

// Evidence may already have a valid membership in the survivor. Only the
// exact stale memberships recorded during the merge can block its resumption.
const repairBlockers = ` FROM topic_memberships m JOIN topic_maintenance_sources src ON
 (src.team_id,src.shared_space_id,src.space_generation,src.source_kind,src.source_id)=
 (m.team_id,m.shared_space_id,m.space_generation,'evidence',m.evidence_id::text)
 WHERE (m.team_id,m.shared_space_id,m.space_generation)=(w.team_id,w.shared_space_id,w.space_generation)
 AND m.record_id=ANY(w.dependencies) AND NOT m.retired AND m.topic_id IN (w.topic_id,w.peer_id)
 AND src.eligible AND src.status IN ('failed','pending','ambiguous')`

const repairReady = `(w.state='waiting' AND NOT EXISTS(SELECT 1` + repairBlockers + `))`

// Only a validated merge stores repair dependencies. Keep that proof
// through failed local publication while the endpoint versions still match.
func pendingPair(tx *gorm.DB, t topic.MaintenanceTurn) ([]topic.TopicConsolidationPair, error) {
	var pairs []topic.TopicConsolidationPair
	rows, err := tx.Raw(`SELECT w.topic_id::text,w.topic_version,current.label,current.description,w.peer_id::text,w.peer_version,peer.label,peer.description,w.contract_id::text,(w.state='waiting' OR cardinality(w.dependencies)>0),
 (SELECT 1-(l.embedding <=> r.embedding) FROM topic_embeddings l JOIN topic_embeddings r USING(team_id,shared_space_id,space_generation,embedding_contract_id)
 WHERE (l.team_id,l.shared_space_id,l.space_generation,l.embedding_contract_id,l.topic_id,l.topic_version,r.topic_id,r.topic_version)=
 (w.team_id,w.shared_space_id,w.space_generation,w.contract_id,w.topic_id,w.topic_version,w.peer_id,w.peer_version))`+currentWork+`
 AND w.stage='consolidation' AND w.team_id=?::uuid AND w.shared_space_id=?::uuid AND w.space_generation=?
 AND (CASE WHEN ?='' THEN `+workDue+` OR `+repairReady+` ELSE w.state='failed' AND w.run_id=NULLIF(?,'')::uuid END)
 ORDER BY w.updated_at,w.topic_id,w.peer_id LIMIT 1`, t.TeamID, t.SpaceID, t.Generation, t.RetryRunID, t.RetryRunID).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p topic.TopicConsolidationPair
		if err := rows.Scan(&p.Left.ID, &p.Left.Version, &p.Left.Name, &p.Left.Description, &p.Right.ID, &p.Right.Version, &p.Right.Name, &p.Right.Description, &p.EmbeddingContractID, &p.Resume, &p.Similarity); err != nil {
			return nil, err
		}
		pairs = append(pairs, p)
	}
	return pairs, rows.Err()
}
