package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"

	"github.com/google/uuid"
	"github.com/lib/pq"
	assignment "github.com/markhuangai/dense-mem/internal/topics/assignment"
	organization "github.com/markhuangai/dense-mem/internal/topics/contract"
	"gorm.io/gorm"
)

func (s *Store) ReadAssignmentCandidates(ctx context.Context, input assignment.Scope, slice assignment.Slice) (assignment.Candidates, error) {
	var candidates assignment.Candidates
	if slice.PriorInputHash != "" {
		var err error
		ctx, err = assignmentReadScope(ctx, input.SpaceID, input.Generation)
		if err != nil {
			return candidates, assignment.ErrStale
		}
	}
	err := s.withScope(ctx, input.TeamID, true, func(tx *gorm.DB, fence scope) error {
		if fence.SpaceID != input.SpaceID || fence.Generation != input.Generation {
			return assignment.ErrStale
		}
		var forced []string
		if slice.EvidenceID != "" {
			changed, retired, err := touchedAssignmentTopics(tx, fence, slice.EvidenceID, slice.SourceFingerprint)
			if err != nil {
				return err
			}
			if slice.PriorInputHash != "" && slice.SourceFingerprint != "" && len(changed) == 0 && len(retired) == 0 {
				candidates.Current, err = s.currentAssignment(tx, fence, slice, false)
				if err != nil || candidates.Current {
					return err
				}
				// A legacy empty outcome can still be proved by recomputing the original request hash.
				legacy, err := s.currentAssignment(tx, fence, slice, true)
				if err != nil {
					return err
				}
				candidates.NeedsRepair = !legacy
			}
			forced = changed
			candidates.NeedsRepair = candidates.NeedsRepair || len(changed) > 0 || len(retired) > 0
		}
		views, stats, err := s.assignmentCandidates(tx, fence, slice, forced)
		if err != nil {
			return err
		}
		candidates.VectorCount = stats.VectorCount
		candidates.FullTextCount = stats.FullTextCount
		candidates.UnembeddedTopicCount = stats.UnembeddedTopicCount
		candidates.ForcedRepairCount = len(forced)
		candidates.EmbeddingContractID = stats.EmbeddingContractID
		candidates.VectorUnavailable = stats.VectorUnavailable
		for _, v := range views {
			d := v.Definition
			candidates.Topics = append(candidates.Topics, assignment.Topic{ID: v.ID, Version: v.Version, Label: d.Label, Description: d.Description, Aliases: append([]string{d.Key}, d.Aliases...)})
		}
		return nil
	})
	return candidates, err
}

// Accepted memberships and their dependencies establish freshness independently
// of shortlist order. A legacy empty outcome has no membership proving its source.
func (s *Store) currentAssignment(tx *gorm.DB, fence scope, slice assignment.Slice, matchingHash bool) (bool, error) {
	var ids pq.StringArray
	var fingerprint, status, hash string
	row := tx.Raw(`SELECT topic_ids,COALESCE(source_fingerprint,''),status,input_hash FROM topic_assignment_outcomes
        WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND evidence_id=?::uuid
        ORDER BY created_at DESC,outcome_id LIMIT 1`, fence.TeamID, fence.SpaceID, fence.Generation, slice.EvidenceID).Row()
	if err := row.Scan(&ids, &fingerprint, &status, &hash); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if hash != slice.PriorInputHash || fingerprint != "" && fingerprint != slice.SourceFingerprint {
		return false, nil
	}
	memberships, err := assignmentMemberships(tx, fence, slice.EvidenceID)
	if err != nil {
		return false, err
	}
	active := make([]organization.Record, 0, len(ids))
	for _, record := range memberships {
		if !record.Retired {
			active = append(active, record)
		}
	}
	// Resolve only membership retirements published by an automatic merge.
	// Both the original outcome and these publications survive team transfer.
	resolved := make(map[string]bool, len(ids))
	for _, id := range ids {
		for hops := 0; memberships[id].Retired; hops++ {
			old := memberships[id]
			if hops >= len(memberships) || len(old.Sources) != 1 || old.Sources[0].Fingerprint != slice.SourceFingerprint {
				return false, nil
			}
			// mergeTopicPair publishes the survivor and loser first, in that
			// order, with every retired membership in the same transaction.
			var survivor string
			err := tx.Raw(`SELECT p.result->'records'->0->>'id'
                FROM topic_record_revisions r JOIN topic_publications p USING(team_id,shared_space_id,space_generation,publication_id)
                WHERE (r.team_id,r.shared_space_id,r.space_generation,r.record_id,r.version)=(?::uuid,?::uuid,?,?::uuid,?)
                AND p.origin='automatic' AND p.reason='Consolidate equivalent Topics'
                AND p.result->'records'->1->>'id'=?`, fence.TeamID, fence.SpaceID, fence.Generation, old.ID, old.Version, id).Row().Scan(&survivor)
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			id = survivor
		}
		resolved[id] = true
	}
	if len(active) != len(resolved) {
		return false, nil
	}
	if len(ids) == 0 {
		return (fingerprint != "" || matchingHash) && (status == "uncategorized" || status == "ambiguous"), nil
	}
	if status != "assigned" {
		return false, nil
	}
	for id := range resolved {
		record, ok := memberships[id]
		if !ok || record.Retired || len(record.Sources) != 1 || record.Sources[0].Fingerprint != slice.SourceFingerprint {
			return false, nil
		}
	}
	views, err := s.organizationViews(tx, fence, active)
	if err != nil {
		return false, err
	}
	for _, view := range views {
		if !view.Current {
			return false, nil
		}
	}
	return len(views) == len(resolved), nil
}

// A linked definition can fall out of lexical search after a rename. Include its current
// revision when either the definition or the Evidence changed since the membership was accepted.
func touchedAssignmentTopics(tx *gorm.DB, fence scope, evidenceID, fingerprint string) ([]string, map[string]bool, error) {
	rows, err := tx.Raw(`SELECT target.topic_id::text,target.retired
		FROM topic_memberships AS membership
		JOIN topics AS target USING(team_id,shared_space_id,space_generation,topic_id)
		WHERE membership.team_id=?::uuid AND membership.shared_space_id=?::uuid AND membership.space_generation=?
		  AND membership.evidence_id=?::uuid AND NOT membership.retired
		  AND (target.retired OR membership.topic_version<target.material_definition_version OR membership.source_fingerprint<>?)
		ORDER BY target.topic_id LIMIT ?`, fence.TeamID, fence.SpaceID, fence.Generation, evidenceID, fingerprint, organization.MaxDependencyRecords+1).Rows()
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var changed []string
	retired := map[string]bool{}
	for rows.Next() {
		var id string
		var isRetired bool
		if err := rows.Scan(&id, &isRetired); err != nil {
			return nil, nil, err
		}
		if isRetired {
			retired[id] = true
		} else {
			changed = append(changed, id)
		}
		if len(changed) > assignment.MaxTopics || len(changed)+len(retired) > organization.MaxDependencyRecords {
			return nil, nil, organization.ErrContextBound
		}
	}
	return changed, retired, rows.Err()
}

// PublishAssignmentsTx shares the caller's authenticated transaction with its Evidence writes.
func (s *Store) PublishAssignmentsTx(ctx context.Context, tx *gorm.DB, input assignment.Scope, items []assignment.Publication) error {
	if len(items) == 0 {
		return nil
	}
	if tx == nil || len(items) > 100 {
		return organization.ErrInvalid
	}
	if _, err := uuid.Parse(input.OperationID); err != nil {
		return organization.ErrInvalid
	}
	fence, err := sharedScope(ctx, tx, input.TeamID)
	if err != nil {
		return err
	}
	if fence.SpaceID != input.SpaceID || fence.Generation != input.Generation {
		return assignment.ErrStale
	}
	var ids []string
	var proposalNames []string
	var topicIDs []string
	for _, item := range items {
		if item.Outcome.Unchanged {
			continue
		}
		ids = append(ids, item.EvidenceID)
		for _, match := range item.Outcome.Matches {
			topicIDs = append(topicIDs, match.ID)
		}
		for _, reviewed := range item.Outcome.Reviewed {
			topicIDs = append(topicIDs, reviewed.ID)
		}
		for _, proposal := range item.Outcome.Proposals {
			name := organization.NormalizeName(proposal.Label)
			proposalNames = append(proposalNames, name)
			topicIDs = append(topicIDs, organization.OrganizationRecordID(fence.TeamID, organization.Topic, name))
		}
	}
	if err := lockTopicNames(tx, fence, proposalNames); err != nil {
		return err
	}
	if len(topicIDs) > 0 || len(proposalNames) > 0 {
		const targetScope = `target.team_id=?::uuid AND target.shared_space_id=?::uuid AND target.space_generation=?`
		query := `SELECT target.topic_id::text FROM topics AS target
			WHERE ` + targetScope + ` AND target.topic_id=ANY(?::uuid[])
			ORDER BY target.topic_id FOR SHARE OF target`
		args := []any{fence.TeamID, fence.SpaceID, fence.Generation, pq.Array(topicIDs)}
		if len(proposalNames) > 0 {
			query = `WITH matched AS (
				SELECT target.topic_id FROM topics AS target WHERE ` + targetScope + ` AND target.topic_id=ANY(?::uuid[])
				UNION
				SELECT head.record_id FROM topic_record_heads AS head
				WHERE head.team_id=?::uuid AND head.shared_space_id=?::uuid AND head.space_generation=?
				AND head.kind='topic' AND NOT head.retired AND head.names && ?::text[]
			)
			SELECT target.topic_id::text FROM topics AS target JOIN matched USING (topic_id)
			WHERE ` + targetScope + ` ORDER BY target.topic_id FOR SHARE OF target`
			args = append(args, fence.TeamID, fence.SpaceID, fence.Generation, pq.Array(proposalNames), fence.TeamID, fence.SpaceID, fence.Generation)
		}
		if err := tx.Exec(query, args...).Error; err != nil {
			return err
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended(?::text,25022))`, fence.SpaceID+":"+id).Error; err != nil {
			return err
		}
	}
	for _, item := range items {
		if item.Outcome.Unchanged {
			continue
		}
		if err = s.publishAssignment(tx, fence, input.OperationID, item); err != nil {
			if errors.Is(err, organization.ErrSourceStale) || errors.Is(err, organization.ErrConflict) {
				return fmt.Errorf("%w: %w", assignment.ErrStale, err)
			}
			return err
		}
	}
	return nil
}

func (s *Store) publishAssignment(tx *gorm.DB, fence scope, operationID string, item assignment.Publication) error {
	handle := organization.SourceHandle{Kind: organization.EvidenceSource, ID: item.EvidenceID, Version: 1}
	source, err := readSource(tx, fence, handle)
	if err != nil {
		return err
	}
	if source.State["content"] != item.Outcome.Text {
		return assignment.ErrStale
	}
	fingerprint, err := organization.SourceFingerprint(source)
	if err != nil {
		return err
	}
	if item.ExpectedFingerprint != "" && fingerprint != item.ExpectedFingerprint {
		return assignment.ErrStale
	}
	dep := organization.SourceDependency{SourceHandle: handle, Fingerprint: fingerprint}
	targets, changes, err := s.assignmentDefinitions(tx, fence, item.Outcome, dep)
	if err != nil {
		return err
	}
	for _, change := range changes {
		if change.Record.Definition.ParentID == "" {
			continue
		}
		// The definition write can restore its declared parent. Other hierarchy writers take the catalog lock before locking names or rows.
		locked, err := tryLockOrganizationCatalog(tx, fence)
		if err != nil {
			return err
		}
		if !locked {
			return fmt.Errorf("%w: topic hierarchy is being updated", assignment.ErrStale)
		}
		break
	}
	memberships, err := assignmentMemberships(tx, fence, handle.ID)
	if err != nil {
		return err
	}
	for _, target := range targets {
		previous, found := memberships[target.ID]
		if found && !previous.Retired && len(previous.Sources) == 1 && previous.Sources[0] == dep && len(previous.Dependencies) == 1 && previous.Dependencies[0] == target {
			continue
		}
		id := previous.ID
		if !found {
			id = organization.OrganizationRecordID(fence.TeamID, organization.AssignmentKind, organization.SourceKey(handle)+":"+target.ID)
			// A missing relational membership can still have an accepted
			// revision. Repair it at the next version, never by replaying v1.
			if item.ExpectedFingerprint != "" {
				heads, err := loadHeads(tx, fence, []string{id}, nil)
				if err != nil {
					return err
				}
				previous = heads[id]
			}
		}
		record := organization.Record{Kind: organization.AssignmentKind, ID: id, Assignment: &organization.Assignment{Source: handle, DefinitionID: target.ID}, Sources: []organization.SourceDependency{dep}, Dependencies: []organization.RevisionRef{target}}
		changes = append(changes, organization.Change{ExpectedVersion: previous.Version, Record: record})
	}
	currentIDs := map[string]bool{}
	for _, ref := range targets {
		currentIDs[ref.ID] = true
	}
	reviewed := map[string]bool{}
	for _, candidate := range item.Outcome.Reviewed {
		reviewed[candidate.ID] = true
	}
	var remaining []organization.Record
	for topicID, record := range memberships {
		if !record.Retired && !currentIDs[topicID] {
			remaining = append(remaining, record)
		}
	}
	views, err := s.organizationViews(tx, fence, remaining)
	if err != nil {
		return err
	}
	var retiredTopics map[string]bool
	repairTopics := map[string]bool{}
	if len(remaining) > 0 && item.ExpectedFingerprint != "" {
		var changedTopics []string
		changedTopics, retiredTopics, err = touchedAssignmentTopics(tx, fence, handle.ID, fingerprint)
		if err != nil {
			return err
		}
		for _, id := range changedTopics {
			repairTopics[id] = true
		}
	}
	for _, view := range views {
		topicID := view.Assignment.DefinitionID
		if view.Current && !repairTopics[topicID] {
			currentIDs[topicID] = true
		} else if (reviewed[topicID] || retiredTopics[topicID]) && item.ExpectedFingerprint != "" {
			record := view.Record
			record.Retired = true
			changes = append(changes, organization.Change{ExpectedVersion: view.Version, Record: record})
		}
	}
	if len(changes) > 0 {
		sort.Slice(changes, func(i, j int) bool { return changes[i].Record.ID < changes[j].Record.ID })
		publication := organization.Publication{OperationKey: "assign:" + operationID + ":" + item.EvidenceID, Reason: "Direct Topic reassessment retires stale reviewed memberships and memberships whose Topic was retired", Changes: changes}
		if err := organization.ValidatePublication(publication); err != nil {
			return err
		}
		hash, err := organization.RequestHash(publication, "automatic", "")
		if err != nil {
			return err
		}
		if _, err = s.writePublication(tx, fence, publication, "automatic", "", hash, "", false, nil); err != nil {
			return err
		}
	}
	ids := make([]string, 0, len(currentIDs))
	for id := range currentIDs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	status := "uncategorized"
	if len(ids) > 0 {
		status = "assigned"
	}
	return tx.Exec(`INSERT INTO topic_assignment_outcomes(team_id,shared_space_id,space_generation,evidence_id,input_hash,method,status,topic_ids,operation_id,source_fingerprint)
		VALUES (?::uuid,?::uuid,?,?::uuid,?,?,?,?::uuid[],?::uuid,?)`, fence.TeamID, fence.SpaceID, fence.Generation, item.EvidenceID, item.Outcome.InputHash, item.Outcome.Method, status, pq.Array(ids), operationID, fingerprint).Error
}

func assignmentMemberships(tx *gorm.DB, fence scope, id string) (map[string]organization.Record, error) {
	rows, err := tx.Raw(`SELECT revision.body FROM topic_memberships AS head JOIN topic_revision_records AS revision USING(team_id,shared_space_id,space_generation,record_id,version)
		WHERE head.team_id=?::uuid AND head.shared_space_id=?::uuid AND head.space_generation=? AND head.evidence_id=?::uuid
		ORDER BY head.retired DESC,head.version,head.record_id LIMIT ?`, fence.TeamID, fence.SpaceID, fence.Generation, id, organization.MaxDependencyRecords+1).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]organization.Record{}
	count := 0
	for rows.Next() {
		count++
		if count > organization.MaxDependencyRecords {
			return nil, organization.ErrContextBound
		}
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		record, err := decodeRecord(raw)
		if err != nil {
			return nil, err
		}
		if record.Assignment == nil {
			return nil, organization.ErrInvalid
		}
		result[record.Assignment.DefinitionID] = record
	}
	return result, rows.Err()
}

func (s *Store) assignmentDefinitions(tx *gorm.DB, fence scope, outcome assignment.Outcome, source organization.SourceDependency) ([]organization.RevisionRef, []organization.Change, error) {
	ids := make([]string, 0, len(outcome.Matches)+len(outcome.Proposals))
	names := make([]string, 0, len(outcome.Proposals))
	for _, match := range outcome.Matches {
		ids = append(ids, match.ID)
	}
	for _, t := range outcome.Reviewed {
		ids = append(ids, t.ID)
	}
	for _, p := range outcome.Proposals {
		name := organization.NormalizeName(p.Label)
		ids = append(ids, organization.OrganizationRecordID(fence.TeamID, organization.Topic, name))
		names = append(names, name)
	}
	if len(ids) == 0 {
		return nil, nil, nil
	}
	heads, err := loadHeads(tx, fence, ids, names)
	if err != nil {
		return nil, nil, err
	}
	records := make([]organization.Record, 0, len(heads))
	for _, r := range heads {
		if r.Kind == organization.Topic {
			records = append(records, r)
		}
	}
	views, err := s.organizationViews(tx, fence, records)
	if err != nil {
		return nil, nil, err
	}
	byID := map[string]organization.RecordView{}
	byName := map[string]organization.RecordView{}
	for _, view := range views {
		byID[view.ID] = view
		for _, name := range organization.DefinitionNames(view.Record) {
			byName[name] = view
		}
	}
	for _, reviewed := range outcome.Reviewed {
		v := byID[reviewed.ID]
		if v.Retired || v.Version != reviewed.Version {
			return nil, nil, assignment.ErrStale
		}
	}
	targets := map[string]int64{}
	for _, m := range outcome.Matches {
		v := byID[m.ID]
		if !v.Current || v.Version != m.Version {
			return nil, nil, assignment.ErrStale
		}
		targets[m.ID] = m.Version
	}
	var changes []organization.Change
	for _, p := range outcome.Proposals {
		name := organization.NormalizeName(p.Label)
		if view, ok := byName[name]; ok {
			if !view.Current {
				if view.StaleReason != "source_changed" {
					return nil, nil, assignment.ErrStale
				}
				if _, already := targets[view.ID]; !already {
					record := view.Record
					record.Sources = []organization.SourceDependency{source}
					changes = append(changes, organization.Change{ExpectedVersion: view.Version, Record: record})
					targets[view.ID] = view.Version + 1
				}
				continue
			}
			targets[view.ID] = view.Version
			continue
		}
		id := organization.OrganizationRecordID(fence.TeamID, organization.Topic, name)
		if _, exists := heads[id]; exists {
			// A released name must not overwrite the history at its original ID.
			id = uuid.NewString()
		}
		topic := organization.Record{ID: id, Kind: organization.Topic, Definition: &organization.Definition{Key: name, Label: p.Label, Description: p.Description}}
		changes = append(changes, organization.Change{Record: topic})
		targets[id] = 1
	}
	refs := make([]organization.RevisionRef, 0, len(targets))
	for id, version := range targets {
		refs = append(refs, organization.RevisionRef{ID: id, Version: version})
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].ID < refs[j].ID })
	return refs, changes, nil
}
