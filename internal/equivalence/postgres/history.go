package postgres

import (
	"context"
	"encoding/json"

	group "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"gorm.io/gorm"
)

func (s *Store) History(ctx context.Context, teamID string, after int64, limit int) ([]group.PublicationHistory, error) {
	if after < 0 || limit < 1 || limit > group.MaxPageSize {
		return nil, group.ErrInvalid
	}
	result := []group.PublicationHistory{}
	err := s.withScope(ctx, teamID, true, func(tx *gorm.DB, fence scope) error {
		rows, err := tx.Raw(`SELECT result,origin,COALESCE(actor_id::text,''),reason,created_at
			FROM equivalence_publications WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=?
			AND revision>? ORDER BY revision LIMIT ?`, fence.TeamID, fence.SpaceID, fence.Generation, after, limit).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item group.PublicationHistory
			var encoded []byte
			if err := rows.Scan(&encoded, &item.Origin, &item.ActorID, &item.Reason, &item.CreatedAt); err != nil {
				return err
			}
			if err := json.Unmarshal(encoded, &item.PublicationResult); err != nil {
				return err
			}
			result = append(result, item)
		}
		return rows.Err()
	})
	return result, err
}
