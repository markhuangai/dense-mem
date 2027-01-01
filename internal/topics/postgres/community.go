package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/topics/assignment"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"gorm.io/gorm"
)

const placementAvailable = `work.ready_at IS NOT NULL AND (work.lease_until IS NULL OR work.lease_until<=statement_timestamp()) AND NOT EXISTS(
	SELECT 1 FROM topic_maintenance_batches AS batch WHERE batch.team_id=work.team_id
	AND batch.shared_space_id=work.shared_space_id AND batch.space_generation=work.space_generation
	AND batch.community_topic_id=work.topic_id AND batch.status='running' AND batch.lease_until>statement_timestamp()
)`

// Only a current hold delays retries. A changed rejected parent must not
// inherit a second, independent delay from the discovery queue.
const communityWorkReady = placementAvailable + ` AND work.ready_at<=statement_timestamp() AND NOT EXISTS(SELECT 1` + placementWork + ` AND NOT COALESCE(` + workDue + `,false))`

func communitySelection(run string) string {
	if run == "" {
		return communityWorkReady
	}
	return placementAvailable + ` AND EXISTS(SELECT 1` + placementWork + ` AND w.state='failed' AND w.run_id=?::uuid)`
}
func communityArgs(f scope, run string) []any {
	args := []any{f.TeamID, f.SpaceID, f.Generation}
	if run != "" {
		args = append(args, run)
	}
	return args
}

const communityEligible = `(current.manager_authored OR (SELECT count(*) FROM (
	SELECT 1 FROM topic_memberships AS member
	JOIN evidence_fragments AS fragment ON
	(fragment.team_id,fragment.space_id,fragment.space_generation,fragment.fragment_id)=
	(member.team_id,member.shared_space_id,member.space_generation,member.evidence_id)
	JOIN LATERAL (SELECT ingest.status,ingest.source_summary,ingest.metadata FROM knowledge_ingests AS ingest
		WHERE ingest.team_id=fragment.team_id AND ingest.ingest_id=fragment.ingest_id LIMIT 1) AS ingest ON TRUE
	LEFT JOIN evidence_sources AS source ON source.team_id=fragment.team_id AND source.source_id=fragment.source_id
	WHERE
	(member.team_id,member.shared_space_id,member.space_generation,member.topic_id)=
	(current.team_id,current.shared_space_id,current.space_generation,current.topic_id)
	AND NOT member.retired AND ` + eligibleEvidenceSQL + ` LIMIT 2) AS active_members)>=2)`

// Current queue identity is authoritative. A prior failure on a replaced
// parent cannot override the new placement request.
const latestCommunityOutcome = `LEFT JOIN LATERAL (
 SELECT CASE WHEN EXISTS(SELECT 1` + placementWork + ` AND w.state='failed') THEN 'failed' ELSE 'pending' END AS status
 FROM topic_maintenance_community_work work
 WHERE (work.team_id,work.shared_space_id,work.space_generation,work.topic_id,work.topic_version)=
 (current.team_id,current.shared_space_id,current.space_generation,current.topic_id,current.definition_version)
 AND work.ready_at IS NOT NULL
 ) AS latest ON true`

func (s *Store) ClaimCommunities(ctx context.Context, turn topic.MaintenanceTurn, windowID string, now time.Time) ([]topic.CommunityInput, *topic.MaintenanceClaim, error) {
	if err := requireAutomatic(ctx); err != nil {
		return nil, nil, err
	}
	claim := &topic.MaintenanceClaim{ID: uuid.NewString(), Kind: "community", WindowID: windowID, TeamID: turn.TeamID,
		SpaceID: turn.SpaceID, Generation: turn.Generation, LeaseToken: turn.LeaseToken, LeaseUntil: turn.LeaseUntil,
		Sources: []topic.SourceHandle{}, Revisions: map[string]int64{}}
	var inputs []topic.CommunityInput
	var workIDs []string
	err := s.withScope(ctx, turn.TeamID, true, func(tx *gorm.DB, fence scope) error {
		if fence.SpaceID != turn.SpaceID || fence.Generation != turn.Generation {
			return topic.ErrLeaseLost
		}
		if err := checkMaintenanceTurn(tx, turn); err != nil {
			return err
		}
		rows, err := tx.Raw(`SELECT revision.body,work.work_id::text,COALESCE(current.parent_topic_id::text,'')
			FROM topic_maintenance_community_work AS work JOIN topics AS current
			USING(team_id,shared_space_id,space_generation,topic_id)
			JOIN topic_revision_records AS revision ON
			(revision.team_id,revision.shared_space_id,revision.space_generation,revision.record_id,revision.version)=
			(current.team_id,current.shared_space_id,current.space_generation,current.topic_id,current.definition_version)
			WHERE work.team_id=?::uuid AND work.shared_space_id=?::uuid AND work.space_generation=?
			AND work.topic_version=current.definition_version AND NOT current.retired AND `+communityEligible+` AND `+communitySelection(turn.RetryRunID)+`
			ORDER BY work.ready_at,work.topic_id LIMIT 20`, communityArgs(fence, turn.RetryRunID)...).Rows()
		if err != nil {
			return err
		}
		for rows.Next() {
			var body []byte
			var workID, parent string
			if err := rows.Scan(&body, &workID, &parent); err != nil {
				rows.Close()
				return err
			}
			record, err := decodeRecord(body)
			if err != nil {
				rows.Close()
				return err
			}
			inputs = append(inputs, topic.CommunityInput{Topic: communityCandidate(record), Current: parent, WorkID: workID})
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		if len(inputs) == 0 {
			return nil
		}
		workIDs = make([]string, 0, len(inputs))
		for index := range inputs {
			input := &inputs[index]
			var vector, vectorContract string
			err := tx.Raw(`SELECT embedding.embedding::text,embedding.embedding_contract_id::text FROM topic_embeddings AS embedding
				JOIN embedding_contracts AS contract ON contract.embedding_contract_id=embedding.embedding_contract_id
				WHERE embedding.team_id=?::uuid AND embedding.shared_space_id=?::uuid AND embedding.space_generation=?
				AND embedding.topic_id=?::uuid AND embedding.topic_version=? AND contract.lifecycle_state='active' LIMIT 1`,
				fence.TeamID, fence.SpaceID, fence.Generation, input.Topic.ID, input.Topic.Version).Row().Scan(&vector, &vectorContract)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			var forced []string
			if input.Current != "" {
				forced = []string{input.Current}
			}
			views, _, err := s.assignmentCandidatesWithVector(tx, fence, assignment.Slice{Text: input.Topic.Name + " " + input.Topic.Description}, forced, vectorContract, vector)
			if err != nil {
				return err
			}
			if err := prepareCommunityCandidates(tx, fence, input, views); err != nil {
				return err
			}
			claim.Revisions[input.Topic.ID] = input.Topic.Version
			workIDs = append(workIDs, input.WorkID)
		}
		return nil
	})
	if err != nil || len(inputs) == 0 {
		return nil, nil, err
	}
	admitted := false
	err = s.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		var err error
		admitted, err = admitMaintenanceBatchTx(ctx, tx, turn, claim, nil, now)
		if err != nil || !admitted {
			return err
		}
		updated := tx.Exec(`WITH available AS MATERIALIZED (
			SELECT work.work_id FROM topic_maintenance_community_work AS work JOIN topics AS current
			USING(team_id,shared_space_id,space_generation,topic_id)
			WHERE work.team_id=?::uuid AND work.shared_space_id=?::uuid AND work.space_generation=? AND work.work_id=ANY(?::uuid[])
			AND work.topic_version=current.definition_version AND NOT current.retired AND `+communityEligible+` AND `+placementAvailable+`
			ORDER BY work.topic_id FOR NO KEY UPDATE OF work SKIP LOCKED
		)
		UPDATE topic_maintenance_community_work AS work SET lease_batch_id=?::uuid,lease_until=?
		FROM available WHERE work.team_id=?::uuid AND work.shared_space_id=?::uuid AND work.space_generation=? AND work.work_id=available.work_id`,
			claim.TeamID, claim.SpaceID, claim.Generation, pq.Array(workIDs), claim.ID, claim.LeaseUntil, claim.TeamID, claim.SpaceID, claim.Generation)
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != int64(len(workIDs)) {
			return topic.ErrSourceStale
		}
		return nil
	})
	if err != nil || !admitted {
		return nil, nil, err
	}
	return inputs, claim, nil
}

func (s *Store) ClaimCommunity(ctx context.Context, turn topic.MaintenanceTurn, windowID string, now time.Time) (*topic.CommunityInput, *topic.MaintenanceClaim, error) {
	var input *topic.CommunityInput
	err := s.withScope(ctx, turn.TeamID, true, func(tx *gorm.DB, fence scope) error {
		if fence.SpaceID != turn.SpaceID || fence.Generation != turn.Generation {
			return topic.ErrLeaseLost
		}
		if err := checkMaintenanceTurn(tx, turn); err != nil {
			return err
		}
		var body []byte
		var workID, priorParent string
		err := tx.Raw(`WITH candidate AS MATERIALIZED (
			SELECT work.* FROM topic_maintenance_community_work AS work JOIN topics AS current
			USING(team_id,shared_space_id,space_generation,topic_id)
			WHERE work.team_id=?::uuid AND work.shared_space_id=?::uuid AND work.space_generation=?
			AND NOT current.retired AND `+communityEligible+` AND `+communitySelection(turn.RetryRunID)+` ORDER BY work.ready_at,work.topic_id LIMIT 1
		)
		SELECT revision.body,candidate.work_id::text,COALESCE(current.parent_topic_id::text,'')
		FROM candidate
		JOIN topics AS current ON
			(current.team_id,current.shared_space_id,current.space_generation,current.topic_id,current.definition_version)=
			(candidate.team_id,candidate.shared_space_id,candidate.space_generation,candidate.topic_id,candidate.topic_version)
			AND NOT current.retired
		JOIN topic_record_heads AS head ON
			(head.team_id,head.shared_space_id,head.space_generation,head.record_id,head.version)=
			(candidate.team_id,candidate.shared_space_id,candidate.space_generation,candidate.topic_id,candidate.topic_version)
			AND head.kind='topic' AND NOT head.retired
		LEFT JOIN topic_revision_records AS revision
			ON (revision.team_id,revision.shared_space_id,revision.space_generation,revision.record_id,revision.version)=
			   (head.team_id,head.shared_space_id,head.space_generation,head.record_id,head.version)`,
			communityArgs(fence, turn.RetryRunID)...).Row().Scan(&body, &workID, &priorParent)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		record, err := decodeRecord(body)
		if err != nil {
			return err
		}
		input = &topic.CommunityInput{Topic: communityCandidate(record), Current: priorParent, WorkID: workID}
		text := record.Definition.Label + " " + record.Definition.Description
		words := []topic.SourceSnapshot{{State: map[string]string{"content": text}}}
		var forced []string
		if input.Current != "" {
			forced = []string{input.Current}
		}
		candidates, err := s.organizationVocabulary(tx, fence, words, forced)
		if err != nil {
			return err
		}
		return prepareCommunityCandidates(tx, fence, input, candidates)
	})
	if err != nil || input == nil {
		return nil, nil, err
	}
	claim := &topic.MaintenanceClaim{ID: uuid.NewString(), WindowID: windowID, TeamID: turn.TeamID,
		SpaceID: turn.SpaceID, Generation: turn.Generation, LeaseToken: turn.LeaseToken, LeaseUntil: turn.LeaseUntil,
		Sources: []topic.SourceHandle{}, Revisions: map[string]int64{input.Topic.ID: input.Topic.Version}}
	claim, err = s.admitMaintenanceBatch(ctx, turn, claim, input, now)
	if err != nil || claim == nil {
		return nil, nil, err
	}
	return input, claim, nil
}

func communityCandidate(record topic.Record) topic.CommunityCandidate {
	return topic.CommunityCandidate{ID: record.ID, Version: record.Version, Name: record.Definition.Label, Description: record.Definition.Description}
}

func prepareCommunityCandidates(tx *gorm.DB, fence scope, input *topic.CommunityInput, views []topic.RecordView) error {
	ids := []string{input.Topic.ID}
	for _, view := range views {
		if view.ID != input.Topic.ID && view.Definition != nil {
			ids = append(ids, view.ID)
		}
	}
	versions, err := topicEndpointVersions(tx, fence, ids, false)
	if err != nil {
		return err
	}
	input.EndpointVersions = versions
	// Keep the ranking and any eligible current parent from the shortlist.
	for _, view := range views {
		if view.ID != input.Topic.ID && view.Definition != nil && versions[view.ID] != 0 {
			input.Candidates = append(input.Candidates, communityCandidate(view.Record))
		}
	}
	return nil
}

func (s *Store) CompleteCommunity(ctx context.Context, claim topic.MaintenanceClaim, input topic.CommunityInput, outcome topic.CommunityOutcome, failure string, now time.Time) error {
	return s.completeCommunity(ctx, claim, input, outcome, failure, now, true)
}

func (s *Store) CompleteCommunityItem(ctx context.Context, claim topic.MaintenanceClaim, input topic.CommunityInput, outcome topic.CommunityOutcome, failure string, now time.Time) error {
	return s.completeCommunity(ctx, claim, input, outcome, failure, now, false)
}

func (s *Store) completeCommunity(ctx context.Context, claim topic.MaintenanceClaim, input topic.CommunityInput, outcome topic.CommunityOutcome, failure string, now time.Time, finalize bool) error {
	// Only the transaction context carries the claim, for lock-wait reports.
	return s.withMaintenanceTeam(topic.WithMaintenanceClaim(ctx, claim), claim.TeamID, func(tx *gorm.DB) error {
		fence, err := sharedScope(ctx, tx, claim.TeamID)
		if err != nil {
			return err
		}
		if fence.SpaceID != claim.SpaceID || fence.Generation != claim.Generation {
			return topic.ErrLeaseLost
		}
		if claim.Revisions[input.Topic.ID] != input.Topic.Version {
			return topic.ErrInvalid
		}
		if err := maintenancePublicationFence(topic.WithMaintenanceClaim(ctx, claim), tx, fence); err != nil {
			return err
		}
		// A finalizing outcome locks the run row last, in completeMaintenanceBatch.
		if err := lockOrganizationCatalog(tx, fence); err != nil {
			return err
		}
		if failure == "" {
			if err := lockMaintenanceProgressTeam(tx, fence); err != nil {
				return err
			}
		}
		ids := []string{input.Topic.ID}
		versions := map[string]int64{input.Topic.ID: input.Topic.Version}
		var parentVersion any
		if outcome.ParentID != "" {
			for _, candidate := range input.Candidates {
				if candidate.ID == outcome.ParentID {
					versions[candidate.ID] = candidate.Version
				}
			}
			if versions[outcome.ParentID] == 0 || outcome.ParentID == input.Topic.ID {
				return topic.ErrInvalid
			}
			parentVersion = versions[outcome.ParentID]
			ids = append(ids, outcome.ParentID)
		}
		current, err := topicEndpointVersions(tx, fence, ids, true)
		if err != nil {
			return err
		}
		for id := range versions {
			expected, ok := input.EndpointVersions[id]
			if !ok || current[id] != expected {
				versionError := topic.PublicationVersionRejection("community_endpoint_version", id, expected, current[id])
				return errors.Join(topic.ErrSourceStale, versionError)
			}
		}
		if outcome.ParentID != "" {
			edge := communityEdge{TopicID: input.Topic.ID, ParentID: outcome.ParentID}
			conflict, err := conflictingCommunityEdge(tx, fence, []communityEdge{edge})
			if err != nil {
				return err
			}
			if conflict != nil {
				rejected := &topic.CommunityConflict{ParentID: conflict.ParentID}
				if err := tx.Raw(`SELECT rejected.material_definition_version,`+conflictPath+`
 FROM topics rejected WHERE (rejected.team_id,rejected.shared_space_id,rejected.space_generation,rejected.topic_id)=
 (?::uuid,?::uuid,?,?::uuid)`, fence.TeamID, fence.SpaceID, fence.Generation, conflict.ParentID).Row().Scan(&rejected.MaterialVersion, pq.Array(&rejected.Path)); err != nil {
					return err
				}
				return rejected
			}
		}
		settled := outcome.Status == "placed" || outcome.Status == "standalone"
		updated := tx.Exec(`UPDATE topic_maintenance_community_work AS work SET
			ready_at=CASE WHEN ? THEN NULL ELSE statement_timestamp() END,
			parent_topic_id=CASE WHEN ? THEN NULLIF(?,'')::uuid ELSE parent_topic_id END,
			parent_topic_version=CASE WHEN ? THEN ?::bigint ELSE parent_topic_version END,lease_batch_id=NULL,lease_until=NULL
			WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=?
			AND topic_id=?::uuid AND topic_version=? AND work_id=?::uuid
			AND EXISTS(SELECT 1 FROM topics current WHERE
 (current.team_id,current.shared_space_id,current.space_generation,current.topic_id)=(work.team_id,work.shared_space_id,work.space_generation,work.topic_id)
 AND NOT current.retired AND `+communityEligible+`)
 AND (? OR (lease_batch_id=?::uuid AND lease_until>clock_timestamp()))`, settled, settled, outcome.ParentID,
			settled, parentVersion, fence.TeamID, fence.SpaceID, fence.Generation, input.Topic.ID, input.Topic.Version, input.WorkID, finalize, claim.ID)
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return topic.ErrSourceStale
		}
		if err := tx.Exec(`INSERT INTO community_placement_outcomes(team_id,shared_space_id,space_generation,topic_id,topic_version,input_hash,method,status,parent_topic_id,parent_topic_version,operation_id)
			VALUES(?::uuid,?::uuid,?,?::uuid,?,?,?,?,NULLIF(?,'')::uuid,?::bigint,?::uuid)`, fence.TeamID, fence.SpaceID, fence.Generation,
			input.Topic.ID, input.Topic.Version, outcome.InputHash, outcome.Method, outcome.Status, outcome.ParentID, parentVersion, claim.ID).Error; err != nil {
			return err
		}
		if settled {
			if err := tx.Exec(`DELETE FROM topic_maintenance_work WHERE batch_id=?::uuid AND topic_id=?::uuid AND state='active'`, claim.ID, input.Topic.ID).Error; err != nil {
				return err
			}
			if err := tx.Exec(`UPDATE topics SET parent_topic_id=NULLIF(?,'')::uuid,placement=?,version=version+1
                WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND topic_id=?::uuid
                AND version=? AND (parent_topic_id,placement) IS DISTINCT FROM (NULLIF(?,'')::uuid,?::text)`,
				outcome.ParentID, outcome.Status, fence.TeamID, fence.SpaceID, fence.Generation, input.Topic.ID,
				input.EndpointVersions[input.Topic.ID], outcome.ParentID, outcome.Status).Error; err != nil {
				return err
			}
		}
		if !settled {
			single := claim
			// Release undispatched siblings only when the entire batch finalizes.
			single.ReleaseUnstarted = false
			single.Subjects = nil
			for i, subject := range claim.Subjects {
				if subject.ID == input.Topic.ID {
					single.Subjects = claim.Subjects[i : i+1]
					break
				}
			}
			if len(single.Subjects) == 0 {
				return topic.ErrSourceStale
			}
			if failure == "" {
				failure = outcome.Status
			}
			if err := finishWork(tx, single, failure, now); err != nil {
				return err
			}
		}
		if finalize {
			phase := "batch_fence"
			if err := completeMaintenanceBatch(tx, claim, topic.OrganizationResult{}, failure, now, &phase); err != nil {
				return err
			}
		}
		if failure == "" {
			return recordTeamMaintenanceProgress(tx, fence.TeamID, fence.SpaceID, fence.Generation)
		}
		return nil
	})
}

type communityEdge struct{ TopicID, ParentID string }

func topicEndpointVersions(tx *gorm.DB, fence scope, ids []string, lock bool) (map[string]int64, error) {
	query := `SELECT topic_id::text,version FROM topics AS rejected
        WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=?
            AND topic_id=ANY(?::uuid[]) AND NOT retired`
	args := []any{fence.TeamID, fence.SpaceID, fence.Generation, pq.Array(ids)}
	if !lock {
		// The first endpoint is the subject. Omit its descendants in the
		// same snapshot as the versions. Publication still locks both
		// endpoints and checks the current hierarchy for a new cycle.
		query += ` AND NOT (?::uuid=ANY(` + conflictPath + `))`
		args = append(args, ids[0])
	}
	query += ` ORDER BY topic_id`
	if lock {
		query += ` FOR NO KEY UPDATE`
	}
	rows, err := tx.Raw(query, args...).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	versions := make(map[string]int64, len(ids))
	for rows.Next() {
		var id string
		var version int64
		if err := rows.Scan(&id, &version); err != nil {
			return nil, err
		}
		versions[id] = version
	}
	return versions, rows.Err()
}

func conflictingCommunityEdge(tx *gorm.DB, fence scope, edges []communityEdge) (*communityEdge, error) {
	if len(edges) == 0 {
		return nil, nil
	}
	topics := make([]string, 0, len(edges))
	parents := make([]string, 0, len(edges))
	for _, edge := range edges {
		topics = append(topics, edge.TopicID)
		parents = append(parents, edge.ParentID)
	}
	var ordinal int
	err := tx.Raw(`WITH RECURSIVE chain(topic_id,id,ordinal,depth) AS (
		SELECT edge.topic_id,edge.parent_id,edge.ordinal,1
		FROM unnest(?::uuid[],?::uuid[]) WITH ORDINALITY AS edge(topic_id,parent_id,ordinal)
		UNION ALL
        SELECT chain.topic_id,parent.parent_topic_id,chain.ordinal,chain.depth+1
        FROM chain JOIN topics AS parent ON parent.topic_id=chain.id
        WHERE parent.team_id=?::uuid AND parent.shared_space_id=?::uuid AND parent.space_generation=?
          AND NOT parent.retired
		AND chain.depth<=?
	) SELECT COALESCE(min(ordinal),0) FROM chain WHERE id=topic_id OR (id IS NOT NULL AND depth>?)`,
		pq.Array(topics), pq.Array(parents), fence.TeamID, fence.SpaceID, fence.Generation,
		topic.MaxParentDepth, topic.MaxParentDepth).Row().Scan(&ordinal)
	if err != nil || ordinal == 0 {
		return nil, err
	}
	return &edges[ordinal-1], nil
}

func attachCommunityPlacement(tx *gorm.DB, fence scope, views []topic.RecordView) error {
	var ids []string
	positions := make(map[string]int, len(views))
	for i, view := range views {
		if view.Kind == topic.Topic && view.StaleReason != "historical_revision" && !view.Retired {
			ids = append(ids, view.ID)
			positions[view.ID] = i
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := tx.Raw(`SELECT current.topic_id::text,current.version,current.placement,
        COALESCE(current.parent_topic_id::text,''),COALESCE(latest.status,'')
        FROM topics AS current `+latestCommunityOutcome+`
        WHERE current.team_id=?::uuid AND current.shared_space_id=?::uuid AND current.space_generation=?
            AND current.topic_id=ANY(?::uuid[]) AND NOT current.retired`, fence.TeamID, fence.SpaceID, fence.Generation, pq.Array(ids)).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, placement, parent, outcome string
		var version int64
		if err := rows.Scan(&id, &version, &placement, &parent, &outcome); err != nil {
			return err
		}
		index := positions[id]
		view := &views[index]
		view.EditVersion = version
		definition := *view.Definition
		definition.ParentID = parent
		view.Definition = &definition
		if outcome == "failed" || outcome == "ambiguous" {
			view.CommunityPlacement = outcome
		} else if placement != "declared" {
			view.CommunityParentID, view.CommunityPlacement = parent, placement
		}
	}
	return rows.Err()
}
