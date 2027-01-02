package postgres

import (
	"database/sql"
	"errors"

	group "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"gorm.io/gorm"
)

type maintenanceMarker struct {
	AnchorKind, AnchorID, TargetKind, TargetID, Cursor string
	Sequence                                           int64
}

func maintenanceMarkerWindow(tx *gorm.DB, fence scope, limit int) ([]maintenanceMarker, error) {
	rows, err := tx.Raw(`SELECT anchor_kind,anchor_id,target_kind,target_id,marker_sequence,cursor FROM equivalence_maintenance_markers
	 WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? ORDER BY marker_sequence LIMIT ?`, fence.TeamID, fence.SpaceID, fence.Generation, limit).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var markers []maintenanceMarker
	for rows.Next() {
		var marker maintenanceMarker
		if err := rows.Scan(&marker.AnchorKind, &marker.AnchorID, &marker.TargetKind, &marker.TargetID, &marker.Sequence, &marker.Cursor); err != nil {
			return nil, err
		}
		markers = append(markers, marker)
	}
	return markers, rows.Err()
}

func claimMaintenanceMarker(tx *gorm.DB, fence scope, marker maintenanceMarker) (bool, error) {
	var claimed bool
	err := tx.Raw(`SELECT true FROM equivalence_maintenance_markers WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=?
	 AND anchor_kind=? AND anchor_id=? AND marker_sequence=? AND cursor=? FOR UPDATE SKIP LOCKED`, fence.TeamID, fence.SpaceID, fence.Generation,
		marker.AnchorKind, marker.AnchorID, marker.Sequence, marker.Cursor).Row().Scan(&claimed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return claimed, err
}

func expandMaintenanceMarkers(tx *gorm.DB, fence scope, limit int) error {
	markers, err := maintenanceMarkerWindow(tx, fence, group.MaintenancePageSize)
	if err != nil {
		return err
	}
	remaining := limit
	for _, marker := range markers {
		if remaining == 0 {
			break
		}
		claimed, err := claimMaintenanceMarker(tx, fence, marker)
		if err != nil || !claimed {
			return err
		}
		if marker.TargetKind == "team" || marker.TargetKind == "space" {
			if err := tx.Exec(`UPDATE equivalence_maintenance_teams SET discovery_kind=0,discovery_cursor='' WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=?`, fence.TeamID, fence.SpaceID, fence.Generation).Error; err != nil {
				return err
			}
			if err := deleteMaintenanceMarker(tx, fence, marker); err != nil {
				return err
			}
			remaining--
			continue
		}
		handles, err := maintenanceMarkerSources(tx, fence, marker, remaining+1)
		if err != nil {
			return err
		}
		recordMaintenanceMatches(tx.Statement.Context, len(handles))
		more := len(handles) > remaining
		if more {
			handles = handles[:remaining]
		}
		cursor := marker.Cursor
		for _, handle := range handles {
			if err := refreshSourceSnapshot(tx, fence, handle); err != nil {
				return err
			}
			recordMaintenanceSource(tx.Statement.Context, handle)
			cursor = group.SourceKey(handle)
			remaining--
		}
		if more {
			return advanceMaintenanceMarker(tx, fence, marker, cursor)
		}
		if err := deleteMaintenanceMarker(tx, fence, marker); err != nil {
			return err
		}
		if len(handles) == 0 {
			remaining--
		}
	}
	return nil
}

func advanceMaintenanceMarker(tx *gorm.DB, fence scope, marker maintenanceMarker, cursor string) error {
	return tx.Exec(`UPDATE equivalence_maintenance_markers SET cursor=? WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=?
	 AND anchor_kind=? AND anchor_id=? AND marker_sequence=? AND cursor=?`, cursor, fence.TeamID, fence.SpaceID, fence.Generation,
		marker.AnchorKind, marker.AnchorID, marker.Sequence, marker.Cursor).Error
}

func deleteMaintenanceMarker(tx *gorm.DB, fence scope, marker maintenanceMarker) error {
	deleted := tx.Exec(`DELETE FROM equivalence_maintenance_markers WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND anchor_kind=? AND anchor_id=? AND marker_sequence=?`, fence.TeamID, fence.SpaceID, fence.Generation, marker.AnchorKind, marker.AnchorID, marker.Sequence)
	if stats := discoveryStats(tx.Statement.Context); stats != nil && deleted.Error == nil {
		stats.counts.CompletedMarkers += int(deleted.RowsAffected)
	}
	return deleted.Error
}
