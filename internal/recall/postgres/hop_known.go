package postgres

import (
	"context"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"gorm.io/gorm"
)

// ResolveHopKnownEvidence normalizes original caller handles within the same authorized
// short read used for final selection. No previous lookup's exclusion list is reused.
func (r *Store) ResolveHopKnownEvidence(ctx context.Context, team, space string, handles []string) ([]string, error) {
	var ids []string
	err := r.withTeamTx(ctx, team, func(tx *gorm.DB) error {
		var err error
		ids, err = storage.ResolveMemoryHandlesTx(ctx, tx, team, "evidence_fragments", handles, space)
		return err
	})
	return ids, err
}
