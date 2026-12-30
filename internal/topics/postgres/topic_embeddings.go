package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"math"
	"sort"
	"time"

	"github.com/lib/pq"
	semantic "github.com/markhuangai/dense-mem/internal/semanticwrite/contract"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"gorm.io/gorm"
)

// Preview, selection and coverage use the same current vector and hold.
// A gap can be unclaimed, active or failed. Only an unclaimed gap or a
// due failure belongs in an automatic batch.
const topicVectorRows = ` FROM topics t
 JOIN embedding_contracts ec ON ec.lifecycle_state='active' AND ec.distance_metric='cosine'
 AND EXISTS(SELECT FROM search_index_generations g WHERE g.embedding_contract_id=ec.embedding_contract_id AND g.activation_state='active')
 LEFT JOIN topic_embeddings e ON (e.team_id,e.shared_space_id,e.space_generation,e.topic_id,e.topic_version,e.embedding_contract_id)=
 (t.team_id,t.shared_space_id,t.space_generation,t.topic_id,t.definition_version,ec.embedding_contract_id)
 LEFT JOIN topic_maintenance_work w ON e.topic_id IS NULL AND w.stage='topic_embedding'
 AND (w.team_id,w.shared_space_id,w.space_generation,w.topic_id,w.topic_version,w.contract_id)=
 (t.team_id,t.shared_space_id,t.space_generation,t.topic_id,t.definition_version,ec.embedding_contract_id)`

const vectorReady = `(w.topic_id IS NULL OR ` + workDue + `)`

func (s *Store) ReadTopicEmbeddingBatch(ctx context.Context, turn topic.MaintenanceTurn) (*topic.TopicEmbeddingBatch, error) {
	if err := requireAutomatic(ctx); err != nil {
		return nil, err
	}
	var batch topic.TopicEmbeddingBatch
	err := s.withScope(ctx, turn.TeamID, true, func(tx *gorm.DB, fence scope) error {
		if fence.SpaceID != turn.SpaceID || fence.Generation != turn.Generation {
			return topic.ErrLeaseLost
		}
		if err := checkMaintenanceTurn(tx, turn); err != nil {
			return err
		}
		err := tx.Raw(`SELECT contract.model,contract.dimensions,contract.embedding_contract_id::text,
			generation.search_index_generation_id::text,generation.generation
			FROM search_index_generations AS generation JOIN embedding_contracts AS contract
			ON contract.embedding_contract_id=generation.embedding_contract_id AND contract.dimensions=generation.embedding_dimensions
			WHERE contract.lifecycle_state='active' AND generation.activation_state='active' AND contract.distance_metric='cosine'
			ORDER BY contract.version DESC,generation.generation DESC LIMIT 1`).Row().Scan(
			&batch.Fence.Model, &batch.Fence.Dimensions, &batch.Fence.EmbeddingContractID,
			&batch.Fence.SearchGenerationID, &batch.Fence.SearchGenerationVersion)
		if errors.Is(err, sql.ErrNoRows) {
			return topic.ErrConfiguration
		}
		if err != nil {
			return err
		}
		rows, err := tx.Raw(`SELECT t.topic_id::text,t.definition_version,
			concat_ws(' ',t.topic_key,t.label,t.description,array_to_string(t.aliases,' '))`+topicVectorRows+`
			WHERE t.team_id=?::uuid AND t.shared_space_id=?::uuid AND t.space_generation=? AND NOT t.retired
			AND ec.embedding_contract_id=?::uuid AND e.topic_id IS NULL
			AND CASE WHEN ?='' THEN `+vectorReady+` ELSE w.state='failed' AND w.run_id=NULLIF(?,'')::uuid END
			ORDER BY t.topic_id LIMIT 256`, fence.TeamID, fence.SpaceID, fence.Generation,
			batch.Fence.EmbeddingContractID, turn.RetryRunID, turn.RetryRunID).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item topic.TopicEmbeddingCandidate
			if err := rows.Scan(&item.ID, &item.Version, &item.Text); err != nil {
				return err
			}
			batch.Topics = append(batch.Topics, item)
		}
		return rows.Err()
	})
	if err != nil || len(batch.Topics) == 0 {
		return nil, err
	}
	return &batch, nil
}

func (s *Store) ClaimTopicEmbeddings(ctx context.Context, turn topic.MaintenanceTurn, window string, now time.Time, batch *topic.TopicEmbeddingBatch) (bool, error) {
	c := &topic.MaintenanceClaim{ID: uuid.NewString(), Kind: "topic_embedding", VectorGenerationID: batch.Fence.SearchGenerationID, WindowID: window, TeamID: turn.TeamID, SpaceID: turn.SpaceID, Generation: turn.Generation, LeaseToken: turn.LeaseToken, LeaseUntil: turn.LeaseUntil, Sources: []topic.SourceHandle{}, Revisions: map[string]int64{}}
	for _, item := range batch.Topics {
		c.Subjects = append(c.Subjects, topic.MaintenanceSubject{ID: item.ID, Version: item.Version, Contract: batch.Fence.EmbeddingContractID})
		c.Revisions[item.ID] = item.Version
	}
	var err error
	batch.Claim, err = s.admitMaintenanceBatch(ctx, turn, c, nil, now)
	return batch.Claim != nil, err
}

func (s *Store) CompleteTopicEmbeddingBatch(ctx context.Context, turn topic.MaintenanceTurn, batch topic.TopicEmbeddingBatch, result semantic.Result) (int, error) {
	if err := requireAutomatic(ctx); err != nil {
		return 0, err
	}
	if len(batch.Topics) == 0 || len(batch.Topics) > 256 || result.Fence != batch.Fence || result.Model != batch.Fence.Model || len(result.Embeddings) != len(batch.Topics) {
		return 0, topic.ErrInvalid
	}
	type vector struct {
		item topic.TopicEmbeddingCandidate
		data []float32
	}
	vectors := make([]vector, 0, len(batch.Topics))
	seen := map[string]bool{}
	for i, item := range batch.Topics {
		identity := fmt.Sprintf("%s@%d", item.ID, item.Version)
		if seen[item.ID] || result.Embeddings[i].DocumentHash != identity || len(result.Embeddings[i].Vector) != batch.Fence.Dimensions {
			return 0, topic.ErrInvalid
		}
		seen[item.ID] = true
		for _, value := range result.Embeddings[i].Vector {
			if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
				return 0, topic.ErrInvalid
			}
		}
		vectors = append(vectors, vector{item: item, data: result.Embeddings[i].Vector})
	}
	sort.Slice(vectors, func(i, j int) bool { return vectors[i].item.ID < vectors[j].item.ID })
	count := 0
	err := s.withMaintenanceTeam(ctx, turn.TeamID, func(tx *gorm.DB) error {
		paused, err := maintenanceStateShared(tx)
		if err != nil {
			return err
		}
		if paused && batch.Claim == nil {
			return topic.ErrMaintenancePaused
		}
		enabled, err := maintenanceEnabled(tx)
		if err != nil {
			return err
		}
		if !enabled && batch.Claim == nil {
			return topic.ErrMaintenanceDisabled
		}
		fence, err := sharedScope(ctx, tx, turn.TeamID)
		if err != nil {
			return err
		}
		if fence.SpaceID != turn.SpaceID || fence.Generation != turn.Generation {
			return topic.ErrLeaseLost
		}
		var valid bool
		if batch.Claim != nil {
			if err := maintenancePublicationFence(topic.WithMaintenanceClaim(ctx, *batch.Claim), tx, fence); err != nil {
				return err
			}
			if err := lockMaintenanceProgressTeam(tx, fence); err != nil {
				return err
			}
		} else {
			err = tx.Raw(`SELECT lease_until>clock_timestamp() FROM topic_maintenance_teams
			WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND lease_token=?::uuid FOR NO KEY UPDATE`,
				turn.TeamID, turn.SpaceID, turn.Generation, turn.LeaseToken).Row().Scan(&valid)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && !valid) {
				return topic.ErrLeaseLost
			}
			if err != nil {
				return err
			}
		}
		err = tx.Raw(`SELECT true FROM memory_spaces WHERE team_id=?::uuid AND id=?::uuid
			AND generation=? AND kind='team_shared' AND lifecycle_state='active' FOR SHARE`,
			fence.TeamID, fence.SpaceID, fence.Generation).Row().Scan(&valid)
		if errors.Is(err, sql.ErrNoRows) {
			return topic.ErrLeaseLost
		}
		if err != nil {
			return err
		}
		err = tx.Raw(`SELECT true FROM search_index_generations AS generation JOIN embedding_contracts AS contract
			ON contract.embedding_contract_id=generation.embedding_contract_id AND contract.dimensions=generation.embedding_dimensions
			WHERE contract.embedding_contract_id=?::uuid AND contract.model=? AND contract.dimensions=? AND contract.lifecycle_state='active'
			AND generation.search_index_generation_id=?::uuid AND generation.generation=? AND generation.activation_state='active'
			FOR SHARE OF generation,contract`,
			batch.Fence.EmbeddingContractID, batch.Fence.Model, batch.Fence.Dimensions,
			batch.Fence.SearchGenerationID, batch.Fence.SearchGenerationVersion).Row().Scan(&valid)
		if errors.Is(err, sql.ErrNoRows) {
			return topic.ErrSourceStale
		}
		if err != nil {
			return err
		}
		for _, item := range vectors {
			var current int64
			err = tx.Raw(`SELECT definition_version FROM topics WHERE team_id=?::uuid AND shared_space_id=?::uuid
				AND space_generation=? AND topic_id=?::uuid AND NOT retired FOR SHARE`, fence.TeamID, fence.SpaceID, fence.Generation, item.item.ID).Row().Scan(&current)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && current != item.item.Version) {
				continue
			}
			if err != nil {
				return err
			}
			updated := tx.Exec(`INSERT INTO topic_embeddings(team_id,shared_space_id,space_generation,topic_id,topic_version,embedding_contract_id,embedding_dimensions,embedding)
				VALUES(?::uuid,?::uuid,?,?::uuid,?,?::uuid,?,(?::real[])::vector)
				ON CONFLICT(team_id,shared_space_id,space_generation,topic_id,embedding_contract_id) DO UPDATE
				SET consolidation_pending=CASE WHEN topic_embeddings.topic_version<>EXCLUDED.topic_version THEN true ELSE topic_embeddings.consolidation_pending END,
				consolidation_batch_id=CASE WHEN topic_embeddings.topic_version<>EXCLUDED.topic_version THEN NULL ELSE topic_embeddings.consolidation_batch_id END,
				consolidation_lease_until=CASE WHEN topic_embeddings.topic_version<>EXCLUDED.topic_version THEN NULL ELSE topic_embeddings.consolidation_lease_until END,
				topic_version=EXCLUDED.topic_version,embedding_dimensions=EXCLUDED.embedding_dimensions,embedding=EXCLUDED.embedding,updated_at=clock_timestamp()
				WHERE topic_embeddings.topic_version<=EXCLUDED.topic_version`, fence.TeamID, fence.SpaceID, fence.Generation,
				item.item.ID, item.item.Version, batch.Fence.EmbeddingContractID, batch.Fence.Dimensions, pq.Array(item.data))
			if updated.Error != nil {
				return updated.Error
			}
			count += int(updated.RowsAffected)
		}
		// A sibling may already have marked this run incomplete. A live,
		// admitted batch can still drain within the original window.
		// The run row is locked after the team, Topic and embedding rows, in
		// the order finalization uses, so the two cannot deadlock.
		err = tx.Raw(`SELECT true FROM topic_maintenance_runs AS run JOIN topic_maintenance_windows AS maintenance_window USING(window_id)
			WHERE run.run_id=?::uuid AND (run.status IN ('pending','running') OR (? AND run.status='incomplete'))
            AND maintenance_window.ends_at>clock_timestamp()
			FOR SHARE OF run,maintenance_window`, turn.RunID, batch.Claim != nil).Row().Scan(&valid)
		if errors.Is(err, sql.ErrNoRows) {
			return topic.ErrWindowClosed
		}
		if err != nil {
			return err
		}
		if batch.Claim != nil {
			if err := tx.Exec(`DELETE FROM topic_maintenance_work WHERE batch_id=?::uuid AND state='active'`, batch.Claim.ID).Error; err != nil {
				return err
			}
		} else if err := checkMaintenanceTurn(tx, turn); err != nil {
			return err
		}
		if count > 0 {
			return recordTeamMaintenanceProgress(tx, fence.TeamID, fence.SpaceID, fence.Generation)
		}
		return nil
	})
	if err != nil {
		// The transaction rolled back, so none of the counted rows committed.
		return 0, err
	}
	return count, nil
}

// Vector transports have no generation budget or output token estimate.
// Count admissions before dispatch and only add observed input on response.
func (s *Store) RecordVectorUsage(ctx context.Context, c topic.MaintenanceClaim, tokens int64) error {
	// Missing or zero usage leaves the admitted call in the unavailable count.
	if tokens <= 0 {
		return nil
	}
	if c.Kind != "topic_embedding" {
		return topic.ErrInvalid
	}
	return s.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		locked, err := storage.LockSystemWriteTeams(tx, []string{c.TeamID}, storage.TeamWriteOptions{})
		if err != nil {
			return err
		}
		if len(locked) == 0 {
			// A callback may finish after local deletion. Consume just the
			// pending report under its original lease, never reopen the batch.
			report := tx.Exec(`UPDATE topic_maintenance_batches b
 SET vector_input=vector_input+?,vector_reports=vector_reports+1,vector_exchanges='[]'
 FROM retired_memory_spaces r WHERE b.batch_id=? AND b.team_id=? AND b.batch_kind='topic_embedding'
 AND b.run_id=? AND b.window_id=? AND b.lease_token=? AND b.lease_until>clock_timestamp()
 AND b.shared_space_id IS NULL AND b.status='lost' AND b.space_generation=?
 AND r.team_id=b.team_id AND r.space_id=? AND r.owner_membership_id IS NULL AND r.generation=b.space_generation
 AND b.vector_exchanges='[{"pending":true}]'::jsonb AND b.vector_calls>b.vector_reports
 AND dense_mem_team_transfer_available(b.team_id)`, tokens, c.ID, c.TeamID, c.RunID, c.WindowID, c.LeaseToken, c.Generation, c.SpaceID)
			if report.Error != nil {
				return report.Error
			}
			if report.RowsAffected != 1 {
				return topic.ErrLeaseLost
			}
			return nil
		}
		if err := maintenancePublicationFence(topic.WithMaintenanceClaim(ctx, c), tx, scope{TeamID: c.TeamID, SpaceID: c.SpaceID, Generation: c.Generation}); err != nil {
			return err
		}
		// The transport runs chunks and retries serially. Its response callback
		// runs before the next admission, including for a retried chunk.
		updated := tx.Exec(`UPDATE topic_maintenance_batches SET vector_input=vector_input+?,vector_reports=vector_reports+1,
 vector_exchanges=jsonb_set(vector_exchanges,'{-1,input}',to_jsonb(?::bigint))
 WHERE batch_id=?::uuid AND vector_calls>0 AND vector_exchanges->-1->'input' IS NULL`, tokens, tokens, c.ID)
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return topic.ErrAccounting
		}
		return nil
	})
}

func (s *Store) AdmitVectorExchange(ctx context.Context, c topic.MaintenanceClaim) error {
	if c.Kind != "topic_embedding" {
		return topic.ErrInvalid
	}
	exchange := uuid.NewString()
	prepared := false
	err := s.withMaintenanceTeam(ctx, c.TeamID, func(tx *gorm.DB) error {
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
		if err := maintenancePublicationFence(topic.WithMaintenanceClaim(ctx, c), tx, scope{TeamID: c.TeamID, SpaceID: c.SpaceID, Generation: c.Generation}); err != nil {
			return err
		}
		if len(c.Participants) == 0 {
			for _, item := range c.Subjects {
				c.Participants = append(c.Participants, item.ID)
			}
		}
		identity, err := json.Marshal(c.RequestIdentity)
		if err != nil {
			return err
		}
		updated := tx.Exec(`UPDATE topic_maintenance_batches b SET vector_exchanges=b.vector_exchanges||jsonb_build_object('participants',?::uuid[],'exchange',?::text,'request_identity',?::jsonb),vector_calls=vector_calls+1 WHERE batch_id=?::uuid AND EXISTS(SELECT 1 FROM topic_maintenance_windows win WHERE win.window_id=b.window_id AND win.ends_at>clock_timestamp())`, pq.Array(c.Participants), exchange, string(identity), c.ID)
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return topic.ErrWindowClosed
		}
		err = tx.Exec(`UPDATE topic_maintenance_work SET dispatch='attempted',attempts=attempts+1 WHERE batch_id=?::uuid AND state='active' AND dispatch='none' AND topic_id=ANY(?::uuid[])`, c.ID, pq.Array(c.Participants)).Error
		prepared = err == nil
		return err
	})
	if err == nil {
		err = ctx.Err()
	}
	if err == nil || !prepared {
		return err
	}
	// Only this serial exchange is known not to have reached the transport.
	// A previous chunk or retry can still own the item's logical charge.
	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	refund := s.withMaintenanceTeam(recovery, c.TeamID, func(tx *gorm.DB) error {
		removed := tx.Exec(`UPDATE topic_maintenance_batches SET vector_exchanges=vector_exchanges - (-1),vector_calls=vector_calls-1
          WHERE batch_id=?::uuid AND status='running' AND vector_exchanges->-1->>'exchange'=? AND vector_exchanges->-1->'input' IS NULL`, c.ID, exchange)
		if removed.Error != nil || removed.RowsAffected == 0 {
			return removed.Error
		}
		return tx.Exec(`UPDATE topic_maintenance_work w SET dispatch='none',attempts=attempts-1
          WHERE w.batch_id=?::uuid AND w.state='active' AND w.dispatch='attempted' AND w.topic_id=ANY(?::uuid[])
          AND NOT EXISTS (SELECT FROM topic_maintenance_batches b CROSS JOIN LATERAL jsonb_array_elements(b.vector_exchanges) e
            WHERE b.batch_id=w.batch_id AND e->'participants' @> jsonb_build_array(w.topic_id::text))`, c.ID, pq.Array(c.Participants)).Error
	})
	if refund != nil {
		return errors.Join(err, topic.ErrAccounting, refund)
	}
	return err
}
