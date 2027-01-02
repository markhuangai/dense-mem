package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
	group "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"gorm.io/gorm"
)

var maintenanceSourceKinds = []group.SourceKind{group.EvidenceSource}

func (s *Store) DiscoverMaintenance(ctx context.Context, turn group.MaintenanceTurn, limit int) (result group.MaintenanceDiscoveryResult, err error) {
	started := time.Now()
	defer func() { result.Duration = time.Since(started) }()
	if limit < 1 || limit > group.MaintenancePageSize {
		return result, group.ErrInvalid
	}
	ctx, err = maintenanceReadScope(ctx, turn.SpaceID, turn.Generation)
	if err != nil {
		return result, err
	}
	stats := newMaintenanceDiscoveryStats()
	ctx = context.WithValue(ctx, maintenanceDiscoveryStatsKey{}, stats)
	err = s.withScope(ctx, turn.TeamID, false, func(tx *gorm.DB, fence scope) error {
		if fence.SpaceID != turn.SpaceID || fence.Generation != turn.Generation {
			return group.ErrLeaseLost
		}
		if err := checkMaintenanceTurn(tx, turn); err != nil {
			return err
		}
		var kind int
		var cursor string
		var due bool
		if err := tx.Raw(`SELECT discovery_kind,discovery_cursor,next_discovery_at<=clock_timestamp() FROM equivalence_maintenance_teams WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND lease_token=?::uuid FOR UPDATE`, fence.TeamID, fence.SpaceID, fence.Generation, turn.LeaseToken).Row().Scan(&kind, &cursor, &due); err != nil {
			return err
		}
		if due && kind >= len(maintenanceSourceKinds) {
			kind, cursor = 0, ""
		}
		if kind < len(maintenanceSourceKinds) {
			handles, err := maintenanceSourcePage(tx, fence, maintenanceSourceKinds[kind], cursor, limit+1)
			if err != nil {
				return err
			}
			more := len(handles) > limit
			if more {
				handles = handles[:limit]
			}
			known, err := knownMaintenanceSources(tx, fence, handles)
			if err != nil {
				return err
			}
			for _, handle := range handles {
				if err := refreshDiscoveredSource(tx, fence, handle, known[handle.ID]); err != nil {
					return err
				}
				stats.counts.InitialSources++
				cursor = handle.ID
			}
			if !more {
				kind++
				cursor = ""
			}
			if err := tx.Exec(`UPDATE equivalence_maintenance_teams SET discovery_kind=?,discovery_cursor=?,
				next_discovery_at=CASE WHEN ?<1 THEN next_discovery_at ELSE
				clock_timestamp()+COALESCE((SELECT (policy->>'cadence_hours')::int FROM equivalence_maintenance_windows AS win
				JOIN equivalence_maintenance_runs AS run ON run.window_id=win.window_id WHERE run.run_id=?::uuid),12)*interval '1 hour' END
				WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND lease_token=?::uuid`, kind, cursor, kind, turn.RunID, fence.TeamID, fence.SpaceID, fence.Generation, turn.LeaseToken).Error; err != nil {
				return err
			}
		}
		stats.markerExpansion = true
		return expandMaintenanceMarkers(tx, fence, limit)
	})
	result.Attempted = stats.counts
	if err == nil {
		result.Committed, result.Counts = true, stats.counts
	}
	return result, err
}

func maintenanceSourcePage(tx *gorm.DB, fence scope, kind group.SourceKind, cursor string, limit int) ([]group.SourceHandle, error) {
	if kind != group.EvidenceSource {
		return nil, group.ErrInvalid
	}
	query := maintenanceEvidencePageSQL
	rows, err := tx.Raw(query, fence.TeamID, fence.SpaceID, fence.Generation, cursor, limit).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []group.SourceHandle{}
	for rows.Next() {
		handle := group.SourceHandle{Kind: kind}
		if err := rows.Scan(&handle.ID, &handle.Version); err != nil {
			return nil, err
		}
		result = append(result, handle)
	}
	return result, rows.Err()
}

func knownMaintenanceSources(tx *gorm.DB, fence scope, handles []group.SourceHandle) (map[string]int64, error) {
	known := make(map[string]int64, len(handles))
	if len(handles) == 0 {
		return known, nil
	}
	ids := make([]string, 0, len(handles))
	for _, handle := range handles {
		ids = append(ids, handle.ID)
	}
	rows, err := tx.Raw(`SELECT source_id,source_version FROM equivalence_maintenance_sources
		WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND source_kind='evidence' AND fingerprint<>'' AND source_id=ANY(?::text[])`,
		fence.TeamID, fence.SpaceID, fence.Generation, pq.Array(ids)).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var version int64
		if err := rows.Scan(&id, &version); err != nil {
			return nil, err
		}
		known[id] = version
	}
	return known, rows.Err()
}

func refreshDiscoveredSource(tx *gorm.DB, fence scope, handle group.SourceHandle, version int64) error {
	if version == handle.Version {
		return nil
	}
	return refreshSourceSnapshot(tx, fence, handle)
}

func refreshSourceSnapshot(tx *gorm.DB, fence scope, handle group.SourceHandle) error {
	snapshot, err := readSource(tx, fence, handle)
	if err != nil && !errors.Is(err, group.ErrSourceStale) {
		return err
	}
	fingerprint, err := group.SourceFingerprint(snapshot)
	if err != nil {
		return err
	}
	equivalenceStatus := "pending"
	if !snapshot.Eligible {
		equivalenceStatus = "unavailable"
	}
	// An imported completion hint only applies to the matching Evidence version.
	write := tx.Exec(`INSERT INTO equivalence_maintenance_sources AS old
 (team_id,shared_space_id,space_generation,source_kind,source_id,source_version,fingerprint,meaning_key,eligible,equivalence_status,equivalence_fingerprint)
 VALUES(?::uuid,?::uuid,?,?,?,?,?,?,?,?,?)
 ON CONFLICT(team_id,shared_space_id,space_generation,source_kind,source_id) DO UPDATE SET
 source_version=EXCLUDED.source_version,fingerprint=EXCLUDED.fingerprint,meaning_key=EXCLUDED.meaning_key,eligible=EXCLUDED.eligible,
 equivalence_status=CASE WHEN old.fingerprint='' AND EXCLUDED.eligible AND old.equivalence_status='failed' THEN 'failed'
 WHEN old.fingerprint='' AND EXCLUDED.eligible AND NOT old.eligible AND old.equivalence_status='uninitialized'
 AND old.equivalence_fingerprint=EXCLUDED.fingerprint THEN 'completed'
 ELSE EXCLUDED.equivalence_status END,
 equivalence_fingerprint=EXCLUDED.equivalence_fingerprint,
 equivalence_last_run_id=CASE WHEN old.fingerprint='' AND EXCLUDED.eligible AND old.equivalence_status='failed' THEN old.equivalence_last_run_id END,
 equivalence_reason=CASE WHEN old.fingerprint='' AND EXCLUDED.eligible AND old.equivalence_status='failed' THEN old.equivalence_reason END,
 equivalence_batch_id=CASE WHEN old.fingerprint='' AND EXCLUDED.eligible AND old.equivalence_status='failed' THEN old.equivalence_batch_id END,
 revision=old.revision+1,pending_at=CASE WHEN old.equivalence_status='pending' THEN old.pending_at ELSE clock_timestamp() END,
 updated_at=clock_timestamp() WHERE old.fingerprint<>EXCLUDED.fingerprint`,
		fence.TeamID, fence.SpaceID, fence.Generation, handle.Kind, handle.ID, handle.Version, fingerprint, snapshot.MeaningKey, snapshot.Eligible, equivalenceStatus, fingerprint)
	if write.Error == nil && write.RowsAffected > 0 && equivalenceStatus == "pending" {
		if stats := discoveryStats(tx.Statement.Context); stats != nil && stats.markerExpansion {
			stats.counts.Requeues++
		}
	}
	return write.Error
}

func latestMaintenanceHandle(handle group.SourceHandle) (group.SourceHandle, error) {
	if handle.Kind != group.EvidenceSource {
		return handle, group.ErrInvalid
	}
	return handle, nil
}

func maintenanceMarkerSources(tx *gorm.DB, fence scope, marker maintenanceMarker, limit int) ([]group.SourceHandle, error) {
	result := []group.SourceHandle{}
	appendRows := func(query string, args ...any) error {
		rows, err := tx.Raw(query, args...).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var handle group.SourceHandle
			if err := rows.Scan(&handle.Kind, &handle.ID, &handle.Version); err != nil {
				return err
			}
			result = append(result, handle)
		}
		return rows.Err()
	}
	direct := group.SourceHandle{ID: marker.TargetID, Version: 1}
	switch marker.TargetKind {
	case "evidence":
		direct.Kind = group.EvidenceSource
	case "source", "ingest":
	default:
		return nil, fmt.Errorf("%w: unknown invalidation kind", group.ErrInvalid)
	}
	if direct.Kind != "" && group.SourceKey(direct) > marker.Cursor {
		latest, err := latestMaintenanceHandle(direct)
		if err != nil {
			return nil, err
		}
		result = append(result, latest)
	}
	if len(result) == limit || marker.TargetKind == "evidence" {
		return result, nil
	}
	cursorKind, cursorID, _ := strings.Cut(marker.Cursor, ":")
	if marker.TargetKind == "source" || marker.TargetKind == "ingest" {
		if cursorKind <= "evidence" {
			after := "00000000-0000-0000-0000-000000000000"
			if cursorKind == "evidence" {
				after = cursorID
			}
			column := "source_id"
			if marker.TargetKind == "ingest" {
				column = "ingest_id"
			}
			err := appendRows(`SELECT 'evidence',fragment_id::text AS id,1::bigint FROM evidence_fragments WHERE team_id=?::uuid AND space_id=?::uuid AND space_generation=? AND `+column+`=?::uuid AND fragment_id>?::uuid ORDER BY fragment_id LIMIT ?`, fence.TeamID, fence.SpaceID, fence.Generation, marker.TargetID, after, limit-len(result))
			if err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}
