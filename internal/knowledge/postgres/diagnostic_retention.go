package postgres

import (
	"context"
	"fmt"

	"github.com/lib/pq"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"gorm.io/gorm"
)

func (r *Store) purgeExpiredPrivateDiagnostics(ctx context.Context, table string, batchSize int) (int, error) {
	idColumn := "diagnostic_id"
	rowLockClause := ""
	switch table {
	case "remember_attempt_diagnostics":
		rowLockClause = " FOR UPDATE SKIP LOCKED"
	case "session_submission_diagnostics":
	case "remember_invocation_diagnostics":
		idColumn = "invocation_id"
	case "remember_failure_artifacts":
		idColumn = "artifact_id"
	default:
		return 0, fmt.Errorf("unknown diagnostic retention table %q", table)
	}
	var deleted int64
	err := r.withSystemTx(ctx, func(tx *gorm.DB) error {
		// Take the transfer guard's team locks before lineage or diagnostic
		// locks, even for an invocation that failed before selecting a space.
		var teams pq.StringArray
		var after *string
		for len(teams) == 0 {
			var page []string
			if err := tx.Raw(`SELECT DISTINCT team_id FROM `+pq.QuoteIdentifier(table)+`
 WHERE expires_at<=clock_timestamp() AND dense_mem_team_transfer_available(team_id)
 AND ($1::uuid IS NULL OR team_id>$1) ORDER BY team_id LIMIT $2`, after, batchSize).Scan(&page).Error; err != nil {
				return err
			}
			if len(page) == 0 {
				return nil
			}
			var err error
			teams, err = storage.LockSystemWriteTeams(tx, page, storage.TeamWriteOptions{IncludeInactive: true, SkipLocked: true})
			if err != nil || len(teams) == 0 && len(page) < batchSize {
				return err
			}
			after = &page[len(page)-1]
		}
		var spaces pq.StringArray
		if err := tx.Raw(`SELECT COALESCE(array_agg(space_id::text),ARRAY[]::text[]) FROM (
    SELECT DISTINCT space_id FROM `+pq.QuoteIdentifier(table)+` WHERE team_id=ANY(?::uuid[]) AND space_id IS NOT NULL AND expires_at<=clock_timestamp() AND dense_mem_team_transfer_available(team_id)
     ORDER BY space_id LIMIT ?
  ) candidates`, teams, batchSize).Row().Scan(&spaces); err != nil {
			return err
		}
		// Pre-entry recovery also runs expiry. Until the deletion migration
		// commits, every nonlegacy destination still requires a live lock.
		var installed bool
		if err := tx.Raw("SELECT to_regclass('public.retired_memory_spaces') IS NOT NULL").Row().Scan(&installed); err != nil {
			return err
		}
		required := "NOT related.legacy_source"
		if installed {
			// An absent search copy can still point to a retired key space.
			// Only a receipt for the same team explains that missing space.
			required += ` AND NOT EXISTS(
        SELECT FROM retired_memory_spaces r JOIN memory_spaces current_space USING(team_id)
        WHERE current_space.id=source.id AND r.space_id=related.space_id)`
		}
		if err := tx.Raw(`WITH lineage AS MATERIALIZED (
    SELECT source.id, related.space_id FROM unnest(?::uuid[]) source(id)
    CROSS JOIN LATERAL dense_mem_private_lineage_spaces(source.id) related
    WHERE EXISTS(SELECT FROM memory_spaces s WHERE s.id=related.space_id)
       OR (`+required+`)
  ), locked AS MATERIALIZED (
    SELECT id FROM memory_spaces WHERE id IN (SELECT space_id FROM lineage)
    ORDER BY id FOR KEY SHARE SKIP LOCKED
  ) SELECT COALESCE(array_agg(source.id::text),ARRAY[]::text[]) FROM unnest(?::uuid[]) source(id)
    WHERE NOT EXISTS (SELECT 1 FROM lineage WHERE lineage.id=source.id
      AND NOT EXISTS (SELECT 1 FROM locked WHERE locked.id=lineage.space_id))`, pq.Array(spaces), pq.Array(spaces)).Row().Scan(&spaces); err != nil {
			return err
		}
		if err := tx.Exec(`SELECT set_config('app.remember_attempt_diagnostic_purge','true',true),set_config('app.remember_failure_artifact_purge','true',true),set_config('app.session_diagnostic_purge','true',true)`).Error; err != nil {
			return err
		}
		result := tx.Exec(`WITH candidates AS (
    SELECT team_id,space_id,`+pq.QuoteIdentifier(idColumn)+` AS id FROM `+pq.QuoteIdentifier(table)+`
    WHERE team_id=ANY(?::uuid[]) AND (space_id IS NULL OR space_id=ANY(?::uuid[])) AND expires_at<=clock_timestamp() AND dense_mem_team_transfer_available(team_id)
    ORDER BY expires_at,team_id,`+pq.QuoteIdentifier(idColumn)+` LIMIT ?`+rowLockClause+`
  ) DELETE FROM `+pq.QuoteIdentifier(table)+` diagnostic USING candidates
   WHERE diagnostic.team_id=candidates.team_id AND diagnostic.space_id IS NOT DISTINCT FROM candidates.space_id AND diagnostic.`+pq.QuoteIdentifier(idColumn)+`=candidates.id`, teams, pq.Array(spaces), batchSize)
		deleted = result.RowsAffected
		return result.Error
	})
	if err != nil {
		return 0, fmt.Errorf("purge %s: %w", table, err)
	}
	return int(deleted), nil
}
