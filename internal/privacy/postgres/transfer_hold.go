package postgres

import (
	"context"
	"database/sql"
	"errors"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func lockTransferLegalHoldTx(ctx context.Context, tx *gorm.DB, space uuid.UUID, action string) error {
	var team uuid.UUID
	if err := tx.Raw("SELECT team_id FROM memory_spaces WHERE id=? AND kind='private'", space).Row().Scan(&team); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPrivateMemoryNotFound
		}
		return err
	}
	if _, err := lockPrivateMemoryLineageTx(ctx, tx, team, space, nil, defaultErasureLockTimeout); err != nil {
		return err
	}
	if action == "hold" {
		var frozen bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM team_transfer_privacy_operations intent
			JOIN team_transfer_privacy_hold_spaces affected ON affected.operation_id=intent.id
			WHERE intent.phase IN ('prepared','purging','pending_peer') AND affected.space_id IN (
				SELECT space_id FROM dense_mem_private_lineage_spaces(?)))`, space).Row().Scan(&frozen); err != nil {
			return err
		}
		if frozen {
			return ErrPrivateMemoryHoldConflict
		}
	}
	return tx.Exec(`SELECT set_config('app.private_memory_requested_space_id',?,true),set_config('app.private_memory_action',?,true)`, space.String(), action).Error
}
