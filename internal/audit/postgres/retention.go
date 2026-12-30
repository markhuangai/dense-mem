package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/lib/pq"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/audit/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

const auditBatchSize = 128

// Materialize the bounded ID list first. Lock privacy scopes before DELETE takes
// audit row locks. Use RETURNING so only completed, actually removed copies
// close their mapping. The trigger independently enforces the stored deadline.
const deleteAuditPage = `
WITH ready AS MATERIALIZED (
 SELECT id FROM audit_log WHERE id=ANY($1::uuid[])
 AND public.dense_mem_audit_retention_ready(id,team_id,memory_space_id)
 ORDER BY id FOR UPDATE SKIP LOCKED
), removed AS (
 DELETE FROM audit_log a USING ready r
 WHERE a.id=r.id AND a.timestamp < $2
 RETURNING a.id,a.team_id,a.memory_space_id
), closed AS (
 UPDATE private_memory_migration_records m SET purged_at=now()
 FROM removed r WHERE m.source_table='audit_log' AND m.completed AND m.purged_at IS NULL
 AND m.team_id=r.team_id AND m.destination_space_id=r.memory_space_id
 AND m.destination_key=jsonb_build_array(r.id)
)
SELECT count(*) FROM removed`

func (s *Store) PruneAuditBatch(ctx context.Context, after contract.RetentionCursor) (contract.RetentionBatch, error) {
	b := contract.RetentionBatch{Stage: "admission"}
	if s == nil || s.db == nil || s.rls == nil {
		return b, errors.New("audit retention requires system transaction")
	}
	err := storagepostgres.WithSystemReadCommittedTx(ctx, s.db, func(tx *gorm.DB) error {
		conn := tx.Statement.ConnPool
		var acquired bool
		if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('dense-mem.audit-retention',0)),
 set_config('lock_timeout','250ms',true),set_config('statement_timeout','3s',true),set_config('app.audit_retention','on',true)`).Scan(&acquired, new(string), new(string), new(string)); err != nil {
			return err
		}
		if !acquired {
			b.Busy = true
			return nil
		}
		b.Stage = "policy"
		// Serialize with UpdateValues, including the first insert. The second
		// READ COMMITTED statement sees any settings writer we waited for.
		if err := conn.QueryRowContext(ctx, "SELECT updated_at FROM app_config WHERE key=$1 AND value<>'' FOR SHARE", domain.AppConfigUpdateTimeKey).Scan(&b.Revision); err != nil {
			return err
		}
		var stored sql.NullString
		var now time.Time
		if err := conn.QueryRowContext(ctx, "SELECT (SELECT value FROM app_config WHERE key=$1),now()", domain.AppConfigAuditLogRetentionDays).Scan(&stored, &now); err != nil {
			return err
		}
		if stored.Valid {
			days, valid := domain.AuditLogRetentionDays(stored.String)
			if !valid {
				return errors.New("invalid audit retention policy")
			}
			b.Days = days
		} else {
			b.Days = domain.DefaultAuditLogRetentionDays
		}
		b.Cutoff = now.UTC().Add(-time.Duration(b.Days) * 24 * time.Hour)
		b.Stage = "scan"
		ids, err := scanAuditPage(ctx, conn, after, &b)
		if err != nil || len(ids) == 0 {
			return err
		}
		b.Stage = "delete"
		if err := conn.QueryRowContext(ctx, deleteAuditPage, pq.Array(ids), b.Cutoff).Scan(&b.Deleted); err != nil {
			return err
		}
		b.Stage = "commit"
		return nil
	})
	if err != nil {
		b.Deleted = 0
	}
	return b, err
}

func scanAuditPage(ctx context.Context, conn gorm.ConnPool, after contract.RetentionCursor, b *contract.RetentionBatch) ([]string, error) {
	query := "SELECT timestamp,id::text FROM audit_log WHERE timestamp < $1"
	// A moving deadline can keep every page full forever, starving rows
	// skipped at the start. Never extend a sweep or weaken a newer policy.
	until := b.Cutoff
	if !after.Until.IsZero() && after.Until.Before(until) {
		until = after.Until
	}
	limit := after.Limit
	if limit <= 0 || limit > auditBatchSize {
		limit = auditBatchSize
	}
	args := []any{until, limit}
	if after.ID != "" {
		query += " AND (timestamp,id)>($3,$4::uuid)"
		args = append(args, after.Timestamp, after.ID)
	}
	// Qualify id: the projected id is text, the index and cursor use uuid.
	rows, err := conn.QueryContext(ctx, query+" ORDER BY timestamp,audit_log.id LIMIT $2", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	last := contract.RetentionCursor{Until: until, Limit: after.Limit}
	ids := make([]string, 0, limit)
	for rows.Next() {
		if err := rows.Scan(&last.Timestamp, &last.ID); err != nil {
			return nil, err
		}
		ids = append(ids, last.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	b.Scanned = len(ids)
	if len(ids) == limit {
		b.Next = last
	}
	return ids, nil
}
