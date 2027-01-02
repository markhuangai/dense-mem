package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"sort"

	"github.com/lib/pq"
	group "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"gorm.io/gorm"
)

type recallReadCache struct {
	pool     gorm.ConnPool
	team     string
	fence    *scope
	sources  map[group.SourceHandle]group.SourceSnapshot
	groups   map[string]group.RecordView
	groupIDs map[string]bool
}

// NewRecallReader keeps reused reads inside the caller's single authoritative transaction.
func (s *Store) NewRecallReader() func(context.Context, *gorm.DB, string, group.RecallReadInput) (group.RecallOrganization, error) {
	reader := *s
	return func(ctx context.Context, tx *gorm.DB, team string, input group.RecallReadInput) (group.RecallOrganization, error) {
		if tx != nil {
			if _, transactional := tx.Statement.ConnPool.(gorm.TxCommitter); transactional {
				if reader.recallCache == nil || reader.recallCache.pool != tx.Statement.ConnPool || reader.recallCache.team != team {
					reader.recallCache = &recallReadCache{pool: tx.Statement.ConnPool, team: team, sources: map[group.SourceHandle]group.SourceSnapshot{}, groups: map[string]group.RecordView{}, groupIDs: map[string]bool{}}
				}
			} else {
				reader.recallCache = nil
			}
		}
		return reader.ReadRecall(ctx, tx, team, input)
	}
}

func (c *recallReadCache) readSources(tx *gorm.DB, fence scope, handles []group.SourceHandle) (map[group.SourceHandle]group.SourceSnapshot, error) {
	missing := []group.SourceHandle{}
	for _, handle := range handles {
		if _, exists := c.sources[handle]; !exists {
			missing = append(missing, handle)
		}
	}
	if len(missing) > 0 {
		loaded, err := readSources(tx, fence, missing)
		if err != nil {
			return nil, err
		}
		for handle, snapshot := range loaded {
			c.sources[handle] = snapshot
		}
		for _, handle := range missing {
			if _, exists := c.sources[handle]; !exists {
				c.sources[handle] = group.SourceSnapshot{SourceHandle: handle, TeamID: fence.TeamID, SpaceID: fence.SpaceID, Generation: fence.Generation}
			}
		}
	}
	if len(c.sources) > group.MaxDependencyRecords {
		return nil, group.ErrContextBound
	}
	return c.sources, nil
}

// ReadRecall uses Recall's transaction so organization and hydrated sources share its visibility snapshot.
func (s *Store) ReadRecall(ctx context.Context, tx *gorm.DB, teamID string, input group.RecallReadInput) (group.RecallOrganization, error) {
	result := group.RecallOrganization{}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if tx == nil || len(input.EvidenceIDs) > group.MaxDependencyRecords {
		return result, group.ErrInvalid
	}
	var fence scope
	var err error
	if s.recallCache != nil && s.recallCache.fence != nil {
		fence = *s.recallCache.fence
		err = authorizeSharedScope(ctx, fence)
	} else {
		fence, err = sharedScope(ctx, tx, teamID)
		if err == nil && s.recallCache != nil {
			s.recallCache.fence = &fence
		}
	}
	if err != nil {
		return result, err
	}
	if fence.TeamID != teamID {
		return result, group.ErrUnauthorized
	}
	if input.SpaceID != "" && input.SpaceID != fence.SpaceID {
		return result, group.ErrUnauthorized
	}
	if len(input.EvidenceIDs) > 0 {
		return s.readRecallGroups(tx, fence, input)
	}
	return result, nil
}

func (s *Store) readRecallGroups(tx *gorm.DB, fence scope, input group.RecallReadInput) (group.RecallOrganization, error) {
	result := group.RecallOrganization{}
	requested := map[string]bool{}
	missing := []string{}
	for _, id := range input.EvidenceIDs {
		if err := group.ValidateSourceHandle(group.SourceHandle{Kind: group.EvidenceSource, ID: id, Version: 1}); err != nil {
			return result, err
		}
		requested[id] = true
		if s.recallCache == nil || !s.recallCache.groupIDs[id] {
			missing = append(missing, id)
		}
	}
	var views []group.RecordView
	if len(missing) > 0 {
		records, err := recallRecords(tx, fence, `head.kind='evidence_group' AND EXISTS (
        SELECT 1 FROM evidence_equivalences AS peer
        WHERE (peer.team_id,peer.shared_space_id,peer.space_generation,peer.record_id,peer.version)=
            (head.team_id,head.shared_space_id,head.space_generation,head.record_id,head.version)
        AND NOT peer.retired AND peer.members && ?::uuid[])`, []any{pq.Array(missing)}, group.MaxPageSize)
		if err != nil {
			return result, err
		}
		views, err = s.currentViews(tx, fence, records)
		if err != nil {
			return result, err
		}
		if s.recallCache != nil {
			if err := s.recallCache.cacheGroups(views, missing); err != nil {
				return result, err
			}
		}
	}
	if s.recallCache != nil {
		views = nil
		for _, view := range s.recallCache.groups {
			for _, member := range view.Group.Members {
				if requested[member.ID] {
					views = append(views, view)
					break
				}
			}
		}
		sort.Slice(views, func(i, j int) bool { return views[i].ID < views[j].ID })
	}
	for _, view := range views {
		if !view.Current {
			result.Degradation = "equivalence_stale"
			continue
		}
		group := group.RecallEvidenceGroup{ID: view.ID}
		for _, member := range view.Group.Members {
			group.Members = append(group.Members, member.ID)
		}
		sort.Strings(group.Members)
		result.Groups = append(result.Groups, group)
	}
	return result, nil
}

func (c *recallReadCache) cacheGroups(views []group.RecordView, ids []string) error {
	for _, view := range views {
		if view.Kind == group.EvidenceGroup {
			c.groups[view.ID] = view
		}
	}
	if len(c.groups) > group.MaxPageSize {
		return group.ErrContextBound
	}
	for _, id := range ids {
		c.groupIDs[id] = true
	}
	return nil
}

// Keep revision lookups correlated so sparse table statistics cannot turn them into scope-wide body scans.
const recallRevisionJoinSQL = `JOIN LATERAL (
	SELECT revision.body FROM equivalence_revision_records AS revision
	WHERE revision.team_id=head.team_id AND revision.shared_space_id=head.shared_space_id
	AND revision.space_generation=head.space_generation AND revision.record_id=head.record_id AND revision.version=head.version
	LIMIT 1
) AS revision ON TRUE`

func recallRecords(tx *gorm.DB, fence scope, predicate string, args []any, limit int) ([]group.Record, error) {
	parameters := append([]any{fence.TeamID, fence.SpaceID, fence.Generation}, args...)
	parameters = append(parameters, limit+1)
	rows, err := tx.Raw(`SELECT revision.body FROM equivalence_record_heads AS head
		`+recallRevisionJoinSQL+`
		WHERE head.team_id=?::uuid AND head.shared_space_id=?::uuid AND head.space_generation=?
		AND NOT head.retired AND `+predicate+` ORDER BY head.record_id LIMIT ?`, parameters...).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []group.Record{}
	decoder := newStoredRecordDecoder()
	for rows.Next() {
		var body sql.RawBytes
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		record, err := decoder.decode(body)
		if err != nil {
			return nil, err
		}
		result = append(result, record)
	}
	if len(result) > limit {
		return nil, fmt.Errorf("%w: recall organization records", group.ErrContextBound)
	}
	return result, rows.Err()
}
