package postgres

import (
	"github.com/lib/pq"
	group "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"gorm.io/gorm"
)

func writeRelationalRecord(tx *gorm.DB, fence scope, record group.Record) error {
	key := []any{fence.TeamID, fence.SpaceID, fence.Generation, record.ID, record.Version, record.Retired}
	if record.Kind != group.EvidenceGroup || record.Group == nil {
		return group.ErrInvalid
	}
	members := make([]string, len(record.Group.Members))
	for i, member := range record.Group.Members {
		members[i] = member.ID
	}
	write := tx.Exec(`INSERT INTO evidence_equivalences(team_id,shared_space_id,space_generation,record_id,version,retired,members)
			VALUES (?::uuid,?::uuid,?,?::uuid,?,?,?::uuid[])
			ON CONFLICT(team_id,shared_space_id,space_generation,record_id) DO UPDATE SET
				version=excluded.version,retired=excluded.retired,members=excluded.members
			WHERE evidence_equivalences.version=?`, append(key, pq.Array(members), record.Version-1)...)
	if write.Error != nil {
		return write.Error
	}
	if write.RowsAffected != 1 {
		return group.ErrConflict
	}
	return nil
}
