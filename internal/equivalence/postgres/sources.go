package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"

	"github.com/lib/pq"
	group "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"gorm.io/gorm"
)

func (s *Store) ReadSources(ctx context.Context, teamID string, handles []group.SourceHandle) ([]group.SourceSnapshot, error) {
	if len(handles) == 0 || len(handles) > group.MaxMembers {
		return nil, fmt.Errorf("%w: source batch bounds", group.ErrInvalid)
	}
	var result []group.SourceSnapshot
	err := s.withScope(ctx, teamID, true, func(tx *gorm.DB, fence scope) error {
		valid := handles
		var invalid error
		for index, handle := range handles {
			if invalid = group.ValidateSourceHandle(handle); invalid != nil {
				valid = handles[:index]
				break
			}
		}
		snapshots, err := readSources(tx, fence, valid)
		if err != nil {
			return err
		}
		seen := make(map[group.SourceHandle]bool, len(snapshots))
		for _, handle := range valid {
			snapshot, found := snapshots[handle]
			if !found || !snapshot.Eligible || snapshot.SourceHandle != handle {
				return group.ErrSourceStale
			}
			if seen[handle] {
				snapshot.State = maps.Clone(snapshot.State)
			}
			seen[handle] = true
			result = append(result, snapshot)
		}
		return invalid
	})
	return result, err
}

func readSource(tx *gorm.DB, fence scope, handle group.SourceHandle) (group.SourceSnapshot, error) {
	snapshots, err := readSources(tx, fence, []group.SourceHandle{handle})
	if err != nil {
		return group.SourceSnapshot{}, err
	}
	snapshot, found := snapshots[handle]
	if !found {
		snapshot = group.SourceSnapshot{SourceHandle: handle, TeamID: fence.TeamID, SpaceID: fence.SpaceID, Generation: fence.Generation}
	}
	if !snapshot.Eligible || snapshot.SourceHandle != handle {
		return snapshot, group.ErrSourceStale
	}
	return snapshot, nil
}

func readSources(tx *gorm.DB, fence scope, handles []group.SourceHandle) (map[group.SourceHandle]group.SourceSnapshot, error) {
	if len(handles) > group.MaxDependencyRecords {
		return nil, group.ErrContextBound
	}
	byKind := map[group.SourceKind][]group.SourceHandle{}
	for _, handle := range handles {
		if err := group.ValidateSourceHandle(handle); err != nil {
			return nil, err
		}
		byKind[handle.Kind] = append(byKind[handle.Kind], handle)
	}
	result := map[group.SourceHandle]group.SourceSnapshot{}
	for _, kind := range []group.SourceKind{group.EvidenceSource} {
		batch := byKind[kind]
		if len(batch) == 0 {
			continue
		}
		ids := make([]string, len(batch))
		for i, handle := range batch {
			ids[i] = handle.ID
		}
		query := evidenceSourceSQL
		args := []any{fence.TeamID, fence.SpaceID, fence.Generation, pq.Array(ids)}
		rows, err := tx.Raw(query, args...).Rows()
		if err != nil {
			return nil, fmt.Errorf("equivalence: read scoped sources: %w", err)
		}
		for rows.Next() {
			snapshot := group.SourceSnapshot{TeamID: fence.TeamID, SpaceID: fence.SpaceID, Generation: fence.Generation, Eligible: true}
			snapshot.Kind = kind
			var state sql.RawBytes
			if err := rows.Scan(&snapshot.ID, &snapshot.Version, &snapshot.OwnerID, &state, &snapshot.MeaningKey); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if err := json.Unmarshal(state, &snapshot.State); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("equivalence: decode source state: %w", err)
			}
			result[snapshot.SourceHandle] = snapshot
		}
		err = rows.Err()
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

func sourceSnapshots(tx *gorm.DB, fence scope, records []group.Record) (map[string]group.SourceSnapshot, error) {
	result := map[string]group.SourceSnapshot{}
	for _, record := range records {
		if record.Retired {
			continue
		}
		for _, dependency := range record.Sources {
			key := group.SourceKey(dependency.SourceHandle)
			if previous, exists := result[key]; exists {
				if previous.SourceHandle != dependency.SourceHandle {
					return nil, group.ErrSourceStale
				}
				continue
			}
			snapshot, err := readSource(tx, fence, dependency.SourceHandle)
			if err != nil {
				return nil, err
			}
			result[key] = snapshot
		}
	}
	return result, nil
}
