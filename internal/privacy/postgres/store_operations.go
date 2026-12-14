package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

func (r *PrivateMemoryRepositoryImpl) GetOwnerOperation(ctx context.Context, teamID, operationID uuid.UUID, identityID, credentialID *uuid.UUID) (*domain.PrivateMemoryErasureOperation, error) {
	if teamID == uuid.Nil || operationID == uuid.Nil || (identityID == nil && credentialID == nil) {
		return nil, nil
	}
	var operation *domain.PrivateMemoryErasureOperation
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		query := privateMemoryOperationSelect + ` WHERE id = $1 AND team_id = $2 AND false`
		args := []any{operationID, teamID}
		if identityID != nil {
			query = privateMemoryOperationSelect + `
				WHERE operation.id = $1
				  AND operation.team_id = $2
				  AND (
					EXISTS (
						SELECT 1 FROM memory_spaces AS space
						WHERE space.id = operation.space_id
						  AND space.team_id = operation.team_id
						  AND space.owner_membership_id IN (SELECT id FROM team_memberships WHERE team_id = operation.team_id AND actor_identity_id = $3)
					)
					OR EXISTS (
						SELECT 1 FROM credentials AS credential
						WHERE credential.id = operation.target_credential_id
						  AND credential.team_id = operation.team_id
						  AND credential.owner_identity_id = $3
					)
				  )
			`
			args = append(args, *identityID)
		} else if credentialID != nil {
			query = privateMemoryOperationSelect + `
				WHERE operation.id = $1
				  AND operation.team_id = $2
				  AND (
					operation.target_credential_id = $3
					OR EXISTS (
						SELECT 1 FROM memory_spaces AS space
						WHERE space.id = operation.space_id
						  AND space.team_id = operation.team_id
						  AND space.owner_membership_id IN (SELECT membership.id FROM team_memberships AS membership JOIN credentials AS credential ON credential.team_id = membership.team_id AND credential.actor_identity_id = membership.actor_identity_id WHERE credential.id = $3 AND credential.team_id = operation.team_id)
					)
				  )
			`
			args = append(args, *credentialID)
		}
		var err error
		operation, err = scanPrivateMemoryOperation(tx.WithContext(ctx).Raw(query, args...).Row())
		if errors.Is(err, sql.ErrNoRows) {
			operation = nil
			return nil
		}
		return err
	})
	return operation, wrapPrivateMemoryError("get owner operation", err)
}

func (r *PrivateMemoryRepositoryImpl) GetOperation(ctx context.Context, operationID uuid.UUID) (*domain.PrivateMemoryErasureOperation, error) {
	var operation *domain.PrivateMemoryErasureOperation
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		var err error
		operation, err = scanPrivateMemoryOperation(tx.WithContext(ctx).Raw(privateMemoryOperationSelect+` WHERE id = $1`, operationID).Row())
		if errors.Is(err, sql.ErrNoRows) {
			operation = nil
			return nil
		}
		return err
	})
	return operation, wrapPrivateMemoryError("get operation", err)
}

func (r *PrivateMemoryRepositoryImpl) ListOperations(ctx context.Context, limit, offset int) ([]domain.PrivateMemoryErasureOperation, error) {
	limit, offset = privateMemoryPage(limit, offset)
	operations := make([]domain.PrivateMemoryErasureOperation, 0)
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		rows, err := tx.WithContext(ctx).Raw(privateMemoryOperationSelect+`
			ORDER BY requested_at DESC, id DESC
			LIMIT $1 OFFSET $2
		`, limit, offset).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			operation, err := scanPrivateMemoryOperation(rows)
			if err != nil {
				return err
			}
			operations = append(operations, *operation)
		}
		return rows.Err()
	})
	return operations, wrapPrivateMemoryError("list operations", err)
}

func (r *PrivateMemoryRepositoryImpl) ListSpaces(ctx context.Context, limit, offset int) ([]domain.PrivateMemorySpaceMetadata, error) {
	limit, offset = privateMemoryPage(limit, offset)
	items := make([]domain.PrivateMemorySpaceMetadata, 0)
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		rows, err := tx.WithContext(ctx).Raw(`
			SELECT space.id, space.team_id, space.kind, space.owner_membership_id,
			       space.generation, space.lifecycle_state, space.private_content_at, space.sealed_at,
			       space.retired_at, space.created_at, space.updated_at,
			       hold.id, hold.reason_code, hold.actor_class, hold.placed_at
			FROM memory_spaces AS space
			LEFT JOIN private_memory_legal_holds AS hold
			  ON hold.space_id = space.id AND hold.released_at IS NULL
			WHERE space.kind = 'private'
			ORDER BY space.updated_at DESC, space.id DESC
			LIMIT $1 OFFSET $2
		`, limit, offset).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			space := domain.MemorySpace{}
			var holdID, holdReason, holdActor sql.NullString
			var holdPlaced sql.NullTime
			if err := rows.Scan(
				&space.ID, &space.TeamID, &space.Kind, &space.OwnerMembershipID,
				&space.Generation, &space.LifecycleState, &space.PrivateContentAt, &space.SealedAt,
				&space.RetiredAt, &space.CreatedAt, &space.UpdatedAt,
				&holdID, &holdReason, &holdActor, &holdPlaced,
			); err != nil {
				return err
			}
			item := domain.PrivateMemorySpaceMetadata{Space: space}
			if holdID.Valid {
				id, err := uuid.Parse(holdID.String)
				if err != nil {
					return err
				}
				item.ActiveHold = &domain.PrivateMemoryLegalHold{
					ID: id, TeamID: space.TeamID, SpaceID: space.ID, ReasonCode: holdReason.String,
					ActorClass: holdActor.String, PlacedAt: holdPlaced.Time.UTC(),
				}
			}
			items = append(items, item)
		}
		return rows.Err()
	})
	return items, wrapPrivateMemoryError("list spaces", err)
}

func (r *PrivateMemoryRepositoryImpl) PlaceLegalHold(ctx context.Context, spaceID uuid.UUID, reasonCode string) (*domain.PrivateMemoryLegalHold, bool, error) {
	reasonCode = strings.TrimSpace(reasonCode)
	if spaceID == uuid.Nil || reasonCode == "" {
		return nil, false, ErrPrivateMemoryNotFound
	}
	var hold *domain.PrivateMemoryLegalHold
	created := false
	now := r.currentTime()
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := lockTransferLegalHoldTx(ctx, tx, spaceID, "hold"); err != nil {
			return err
		}
		space, err := privateMemorySpaceByIDTx(ctx, tx, spaceID)
		if err != nil {
			return err
		}
		existing, err := activePrivateMemoryLegalHoldTx(ctx, tx, spaceID, true)
		if err != nil {
			return err
		}
		if existing != nil {
			if existing.ReasonCode != reasonCode {
				return ErrPrivateMemoryHoldConflict
			}
			hold = existing
			return nil
		}
		hold = &domain.PrivateMemoryLegalHold{
			ID: uuid.New(), TeamID: space.TeamID, SpaceID: space.ID, ReasonCode: reasonCode,
			ActorClass: string(domain.PrivateMemoryActorControl), PlacedAt: now,
		}
		if err := tx.WithContext(ctx).Exec(`
			INSERT INTO private_memory_legal_holds (id, team_id, space_id, reason_code, actor_class, placed_at)
			VALUES ($1, $2, $3, $4, 'control', $5)
		`, hold.ID, hold.TeamID, hold.SpaceID, hold.ReasonCode, hold.PlacedAt).Error; err != nil {
			return err
		}
		if err := storagepostgres.SetRememberAttemptDiagnosticHoldStateTx(ctx, tx, space.ID, true); err != nil {
			return err
		}
		created = true
		return nil
	})
	return hold, created, wrapPrivateMemoryError("place legal hold", err)
}

func (r *PrivateMemoryRepositoryImpl) ReleaseLegalHold(ctx context.Context, spaceID uuid.UUID) (*domain.PrivateMemoryLegalHold, bool, error) {
	if spaceID == uuid.Nil {
		return nil, false, ErrPrivateMemoryNotFound
	}
	var hold *domain.PrivateMemoryLegalHold
	released := false
	now := r.currentTime()
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := lockTransferLegalHoldTx(ctx, tx, spaceID, "release_hold"); err != nil {
			return err
		}
		if _, err := privateMemorySpaceByIDTx(ctx, tx, spaceID); err != nil {
			return err
		}
		var err error
		hold, err = activePrivateMemoryLegalHoldTx(ctx, tx, spaceID, true)
		if err != nil || hold == nil {
			return err
		}
		result := tx.WithContext(ctx).Exec(`
			UPDATE private_memory_legal_holds
			SET released_at = $1
			WHERE id = $2 AND released_at IS NULL
		`, now, hold.ID)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 1 {
			if err := storagepostgres.SetRememberAttemptDiagnosticHoldStateTx(ctx, tx, spaceID, false); err != nil {
				return err
			}
			hold.ReleasedAt = &now
			released = true
		}
		return nil
	})
	return hold, released, wrapPrivateMemoryError("release legal hold", err)
}

func privateMemorySpaceByIDTx(ctx context.Context, tx *gorm.DB, spaceID uuid.UUID) (*domain.MemorySpace, error) {
	space, err := scanPrivateMemorySpace(tx.WithContext(ctx).Raw(`
		SELECT id, team_id, kind, owner_membership_id,
		       generation, lifecycle_state, private_content_at, sealed_at, retired_at, created_at, updated_at
		FROM memory_spaces
		WHERE id = $1 AND kind = 'private'
		FOR UPDATE
	`, spaceID).Row())
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrPrivateMemoryNotFound
	}
	return space, err
}

func activePrivateMemoryLegalHoldTx(ctx context.Context, tx *gorm.DB, spaceID uuid.UUID, lock bool) (*domain.PrivateMemoryLegalHold, error) {
	query := `
		SELECT id, team_id, space_id, reason_code, actor_class, placed_at, released_at
		FROM private_memory_legal_holds
		WHERE space_id = $1 AND released_at IS NULL
	`
	if lock {
		query += " FOR UPDATE"
	}
	hold := &domain.PrivateMemoryLegalHold{}
	err := tx.WithContext(ctx).Raw(query, spaceID).Row().Scan(
		&hold.ID, &hold.TeamID, &hold.SpaceID, &hold.ReasonCode, &hold.ActorClass, &hold.PlacedAt, &hold.ReleasedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return hold, err
}

func ensureNoPrivateMemoryLegalHoldTx(ctx context.Context, tx *gorm.DB, spaceID uuid.UUID, legacy ...*uuid.UUID) error {
	var source any
	if len(legacy) > 0 {
		source = legacy[0]
	}
	var held bool
	if err := tx.WithContext(ctx).Raw(`SELECT dense_mem_private_space_held(?,?)`, spaceID, source).Row().Scan(&held); err != nil {
		return err
	}
	if held {
		return ErrPrivateMemoryLegalHold
	}
	return nil
}

func (r *PrivateMemoryRepositoryImpl) RunRetention(ctx context.Context, input PrivateMemoryRetentionRequest) (*domain.PrivateMemoryRetentionRun, bool, error) {
	if input.RetentionDays <= 0 {
		return nil, false, ErrPrivateMemoryRetentionDisabled
	}
	if input.ActorClass != domain.PrivateMemoryActorControl && input.ActorClass != domain.PrivateMemoryActorRetention {
		return nil, false, fmt.Errorf("%w: invalid retention actor", ErrPrivateMemoryNotFound)
	}
	if len(input.IdempotencyScopeHash) != 64 || len(input.RequestHash) != 64 {
		return nil, false, ErrPrivateMemoryIdempotency
	}
	batchSize := input.BatchSize
	if batchSize <= 0 || batchSize > maximumPrivateRetentionBatch {
		batchSize = defaultPrivateRetentionBatch
	}
	now := input.Now.UTC()
	if now.IsZero() {
		now = r.currentTime()
	}
	cutoff := now.AddDate(0, 0, -input.RetentionDays)
	var run *domain.PrivateMemoryRetentionRun
	created := false
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := lockPrivateMemoryIdempotencyScopeTx(ctx, tx, input.IdempotencyScopeHash); err != nil {
			return err
		}
		var storedRequestHash string
		existing := &domain.PrivateMemoryRetentionRun{}
		err := tx.WithContext(ctx).Raw(`
			SELECT id, actor_class, cutoff, retention_days, queued_count, status, started_at, completed_at, request_hash
			FROM private_memory_retention_runs
			WHERE idempotency_scope_hash = $1
			FOR UPDATE
		`, input.IdempotencyScopeHash).Row().Scan(
			&existing.ID, &existing.ActorClass, &existing.Cutoff, &existing.RetentionDays,
			&existing.QueuedCount, &existing.Status, &existing.StartedAt, &existing.CompletedAt, &storedRequestHash,
		)
		if err == nil {
			if storedRequestHash != input.RequestHash {
				return ErrPrivateMemoryIdempotency
			}
			run = existing
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := backfillPrivateContentAgeTx(ctx, tx, privateContentAgeBackfillBatch); err != nil {
			return err
		}

		rows, err := tx.WithContext(ctx).Raw(`
			SELECT space.id, space.team_id, space.kind, space.owner_membership_id,
			       space.generation, space.lifecycle_state, space.private_content_at, space.sealed_at,
			       space.retired_at, space.created_at, space.updated_at
			FROM memory_spaces AS space
			WHERE space.kind = 'private' AND NOT space.migration_archive
			  AND dense_mem_team_transfer_available(space.team_id)
			  AND space.lifecycle_state = 'active'
			  AND space.private_content_at IS NOT NULL
			  AND space.private_content_at < $1
			  AND NOT dense_mem_private_space_held(space.id)
			  AND NOT EXISTS (
				SELECT 1 FROM private_memory_erasure_operations AS operation
				WHERE operation.space_id = space.id AND operation.status IN ('queued', 'processing')
			  )
			ORDER BY space.private_content_at, space.id
			LIMIT $2
			FOR UPDATE OF space SKIP LOCKED
		`, cutoff, batchSize).Rows()
		if err != nil {
			return err
		}
		spaces := make([]domain.MemorySpace, 0, batchSize)
		for rows.Next() {
			space, err := scanPrivateMemorySpace(rows)
			if err != nil {
				_ = rows.Close()
				return err
			}
			spaces = append(spaces, *space)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}

		completedAt := now
		run = &domain.PrivateMemoryRetentionRun{
			ID: uuid.New(), ActorClass: input.ActorClass, Cutoff: cutoff, RetentionDays: input.RetentionDays,
			QueuedCount: len(spaces), Status: "completed", StartedAt: now, CompletedAt: &completedAt,
		}
		if err := tx.WithContext(ctx).Exec(`
			INSERT INTO private_memory_retention_runs (
				id, actor_class, idempotency_scope_hash, request_hash, cutoff, retention_days,
				queued_count, status, started_at, completed_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, 'completed', $8, $8)
		`, run.ID, run.ActorClass, input.IdempotencyScopeHash, input.RequestHash,
			run.Cutoff, run.RetentionDays, run.QueuedCount, now).Error; err != nil {
			return err
		}

		for index := range spaces {
			space := spaces[index]
			scopeHash := privacycontract.Hash("retention-operation", run.ID.String(), space.ID.String())
			requestHash := privacycontract.Hash(string(domain.PrivateMemoryRetentionPurge), space.ID.String(), fmt.Sprint(space.Generation))
			if _, err := queuePrivateMemorySpaceTx(ctx, tx, &space, queuePrivateMemoryInput{
				Action: domain.PrivateMemoryRetentionPurge, ActorClass: domain.PrivateMemoryActorRetention,
				ReasonCode: "retention_expired", IdempotencyScopeHash: scopeHash, RequestHash: requestHash,
			}); err != nil {
				return err
			}
		}
		created = true
		return nil
	})
	return run, created, wrapPrivateMemoryError("run retention", err)
}

func backfillPrivateContentAgeTx(ctx context.Context, tx *gorm.DB, batchSize int) error {
	return tx.WithContext(ctx).Exec(`
		WITH candidate AS (
			SELECT space.id, space.team_id
			FROM memory_spaces AS space
			WHERE space.kind = 'private' AND NOT space.migration_archive
			  AND dense_mem_team_transfer_available(space.team_id)
			  AND space.private_content_at IS NULL
			  AND (EXISTS (
				SELECT 1 FROM knowledge_ingests AS ingest
				WHERE ingest.team_id = space.team_id AND ingest.space_id = space.id
			  ) OR EXISTS (
				SELECT 1 FROM session_events AS event
				WHERE event.team_id = space.team_id AND event.space_id = space.id
			  ))
			ORDER BY space.id
			LIMIT $1
			FOR UPDATE OF space SKIP LOCKED
		), latest AS (
			SELECT candidate.id, GREATEST(
				(SELECT MAX(ingest.created_at) FROM knowledge_ingests AS ingest
				 WHERE ingest.team_id = candidate.team_id AND ingest.space_id = candidate.id),
				(SELECT MAX(event.created_at) FROM session_events AS event
				 WHERE event.team_id = candidate.team_id AND event.space_id = candidate.id)
			) AS private_content_at
			FROM candidate
		)
		UPDATE memory_spaces AS space
		SET private_content_at = latest.private_content_at
		FROM latest
		WHERE space.id = latest.id AND space.private_content_at IS NULL
	`, batchSize).Error
}

func (r *PrivateMemoryRepositoryImpl) ListRetentionRuns(ctx context.Context, limit, offset int) ([]domain.PrivateMemoryRetentionRun, error) {
	limit, offset = privateMemoryPage(limit, offset)
	runs := make([]domain.PrivateMemoryRetentionRun, 0)
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		rows, err := tx.WithContext(ctx).Raw(`
			SELECT id, actor_class, cutoff, retention_days, queued_count, status, started_at, completed_at
			FROM private_memory_retention_runs
			ORDER BY started_at DESC, id DESC
			LIMIT $1 OFFSET $2
		`, limit, offset).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var run domain.PrivateMemoryRetentionRun
			if err := rows.Scan(&run.ID, &run.ActorClass, &run.Cutoff, &run.RetentionDays,
				&run.QueuedCount, &run.Status, &run.StartedAt, &run.CompletedAt); err != nil {
				return err
			}
			runs = append(runs, run)
		}
		return rows.Err()
	})
	return runs, wrapPrivateMemoryError("list retention runs", err)
}

func (r *PrivateMemoryRepositoryImpl) ClaimNext(ctx context.Context, workerID string, lease time.Duration) (*domain.PrivateMemoryErasureOperation, error) {
	workerID = strings.TrimSpace(workerID)
	if workerID == "" {
		return nil, fmt.Errorf("private memory worker ID is required")
	}
	if lease <= 0 {
		lease = defaultPrivateMemoryLease
	}
	now := r.currentTime()
	leaseUntil := now.Add(lease)
	var operation *domain.PrivateMemoryErasureOperation
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		// A running ExecuteClaim holds its claim row FOR KEY SHARE, which a
		// plain UPDATE would not wait for; exhausted claims are therefore
		// selected FOR UPDATE SKIP LOCKED, like candidates, so a live run is
		// never failed underneath its worker.
		row := tx.WithContext(ctx).Raw(`
			WITH exhausted_candidates AS (
				SELECT id
				FROM private_memory_erasure_operations
				WHERE status = 'processing' AND lease_until < $1 AND attempt_count >= $4
				FOR UPDATE SKIP LOCKED
			), exhausted AS (
				UPDATE private_memory_erasure_operations AS operation
				SET status = 'failed', worker_id = '', lease_until = NULL,
				    next_attempt_at = NULL, last_error_code = 'worker_lease_expired',
				    completed_at = COALESCE(operation.completed_at, $1), updated_at = $1
				FROM exhausted_candidates
				WHERE operation.id = exhausted_candidates.id
				RETURNING operation.id
			), candidate AS (
				SELECT id
				FROM private_memory_erasure_operations
				WHERE ((status = 'queued' AND (next_attempt_at IS NULL OR next_attempt_at <= $1))
				   OR (status = 'processing' AND lease_until < $1))
				  AND attempt_count < $4
				  AND NOT dense_mem_private_space_held(space_id,legacy_source_space_id)
				  AND NOT EXISTS(SELECT 1 FROM team_transfer_privacy_operations transfer_privacy
				      WHERE transfer_privacy.local_operation_id=private_memory_erasure_operations.id
				      AND (transfer_privacy.phase<>'purging' OR transfer_privacy.local_receipt<>''
				        OR COALESCE((transfer_privacy.body->>'claim_fence')::bigint,0)<>private_memory_erasure_operations.fence+1
				        OR COALESCE((transfer_privacy.body->>'claim_authorized_until')::timestamptz,'-infinity'::timestamptz)<=clock_timestamp()))
				ORDER BY requested_at, id
				LIMIT 1
				FOR UPDATE SKIP LOCKED
			), claimed AS (
				UPDATE private_memory_erasure_operations AS operation
				SET status = 'processing',
				    attempt_count = operation.attempt_count + 1,
				    fence = operation.fence + 1,
				    worker_id = $2,
				    lease_until = $3,
				    next_attempt_at = NULL,
				    last_error_code = '',
				    started_at = COALESCE(operation.started_at, $1),
				    updated_at = $1
				FROM candidate
				WHERE operation.id = candidate.id
				RETURNING operation.*
			)
			SELECT id, team_id, space_id::text, space_kind, target_credential_id::text,
			       action, actor_class, reason_code, target_generation, retire_space,
			       status, manifest_position, deleted_counts, attempt_count, fence,
			       worker_id, lease_until, next_attempt_at, last_error_code, requested_at, started_at,
			       completed_at, updated_at, legacy_source_space_id
			FROM claimed
		`, now, workerID, leaseUntil, privacycontract.MaximumAttempts).Row()
		var err error
		operation, err = scanPrivateMemoryOperation(row)
		if errors.Is(err, sql.ErrNoRows) {
			operation = nil
			return nil
		}
		return err
	})
	return operation, wrapPrivateMemoryError("claim erasure", err)
}

func (r *PrivateMemoryRepositoryImpl) ExecuteClaim(ctx context.Context, operationID uuid.UUID, workerID string, fence int64, observe privacycontract.ErasureProgressObserver) (*domain.PrivateMemoryErasureOperation, error) {
	ordered, lineage, err := r.preparedManifest(ctx)
	if err != nil {
		return nil, err
	}
	var completed *domain.PrivateMemoryErasureOperation
	err = r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		operation, err := scanPrivateMemoryOperation(tx.WithContext(ctx).Raw(privateMemoryOperationSelect+`
			WHERE id = $1
		`, operationID).Row())
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrPrivateMemoryClaimLost
			}
			return err
		}
		if operation.Status != domain.PrivateMemoryErasureProcessing || operation.WorkerID != workerID || operation.Fence != fence {
			return ErrPrivateMemoryClaimLost
		}
		if operation.SpaceID == nil || operation.SpaceKind == nil || operation.TargetGeneration == nil {
			return ErrPrivateMemoryManifest
		}

		destinations, err := lockPrivateMemoryLineageTx(ctx, tx, operation.TeamID, *operation.SpaceID, operation.LegacySourceSpaceID, r.erasureLockTimeout)
		if err != nil {
			return err
		}
		// Match queuePrivateMemorySpaceTx's space-before-operation order to avoid a worker/retirement deadlock.
		space, err := privateMemorySpaceByIDTx(ctx, tx, *operation.SpaceID)
		if err != nil {
			return err
		}
		// KEY SHARE still excludes ClaimNext and ReleaseClaim, which lock the
		// row FOR UPDATE, but lets RenewClaim extend the lease while the run is
		// in progress.
		operation, err = scanPrivateMemoryOperation(tx.WithContext(ctx).Raw(privateMemoryOperationSelect+`
			WHERE id = $1
			FOR KEY SHARE
		`, operationID).Row())
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrPrivateMemoryClaimLost
			}
			return err
		}
		if operation.Status != domain.PrivateMemoryErasureProcessing || operation.WorkerID != workerID || operation.Fence != fence {
			return ErrPrivateMemoryClaimLost
		}
		if operation.SpaceID == nil || operation.SpaceKind == nil || operation.TargetGeneration == nil {
			return ErrPrivateMemoryManifest
		}
		if space.TeamID != operation.TeamID || space.Kind != *operation.SpaceKind ||
			space.LifecycleState != domain.MemorySpaceSealed || space.Generation != *operation.TargetGeneration+1 {
			return ErrPrivateMemoryClaimLost
		}
		transferScope, err := transferCanonicalClaimTx(tx, operation)
		if err != nil {
			return err
		}
		if err := ensureNoPrivateMemoryLegalHoldTx(ctx, tx, space.ID, operation.LegacySourceSpaceID); err != nil {
			return err
		}
		if operation.RetireSpace {
			if operation.TargetCredentialID == nil {
				return ErrPrivateMemoryManifest
			}
			var disabled bool
			err := tx.WithContext(ctx).Raw(`
				SELECT status = 'disabled'
				FROM credentials
				WHERE id = $1 AND team_id = $2
			`, *operation.TargetCredentialID, operation.TeamID).Row().Scan(&disabled)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				return ErrPrivateMemoryClaimLost
			case err != nil:
				return err
			case !disabled:
				return ErrPrivateMemoryClaimLost
			}
		}

		// Both markers let the private_memory_held_deletion trigger skip its
		// per-row lineage work for this processing operation's own rows.
		if err := tx.WithContext(ctx).Exec(`SELECT set_config('app.private_erasure_space_id', $1, true), set_config('app.private_erasure_operation_id', $2, true)`,
			space.ID.String(), operation.ID.String()).Error; err != nil {
			return err
		}
		if err := tx.WithContext(ctx).Exec(`SET CONSTRAINTS ALL DEFERRED`).Error; err != nil {
			return err
		}
		counts, err := purgePrivateMemoryLineageTx(ctx, tx, space, operation.LegacySourceSpaceID, destinations, ordered, lineage, observe)
		if err != nil {
			return err
		}
		for _, table := range ordered {
			query, err := privateMemoryManifestDeleteQuery(table)
			if err != nil {
				return err
			}
			started := time.Now()
			result := tx.WithContext(ctx).Exec(query, space.ID)
			if result.Error != nil {
				return fmt.Errorf("delete %s: %w", table, result.Error)
			}
			counts[table] += result.RowsAffected
			reportErasureProgress(observe, privacycontract.ErasureProgress{Step: privacycontract.ErasureStepTablePurged, Phase: "manifest", Table: table, Rows: result.RowsAffected, Elapsed: time.Since(started)})
		}
		for _, table := range ordered {
			query, err := privateMemoryManifestCountQuery(table)
			if err != nil {
				return err
			}
			var remaining int64
			if err := tx.WithContext(ctx).Raw(query, space.ID).Row().Scan(&remaining); err != nil {
				return fmt.Errorf("verify %s: %w", table, err)
			}
			if remaining != 0 {
				return fmt.Errorf("%w: %s retained %d rows", ErrPrivateMemoryManifest, table, remaining)
			}
		}

		if transferScope != nil {
			var rows int64
			if err := tx.Raw("SELECT count(*) FROM private_memory_purge_rows").Row().Scan(&rows); err != nil {
				return err
			}
			if _, err := disposeTransferPrivacyCopiesTx(ctx, tx, *transferScope, rows); err != nil {
				return err
			}
			countsJSON, err := json.Marshal(counts)
			if err != nil {
				return err
			}
			result := tx.Exec(`UPDATE private_memory_erasure_operations SET status='queued',manifest_position=?,deleted_counts=?::jsonb,
				worker_id='',lease_until=NULL,next_attempt_at=NULL,last_error_code='transfer_peer_pending',updated_at=clock_timestamp()
				WHERE id=? AND status='processing' AND worker_id=? AND fence=? AND lease_until>clock_timestamp()`, len(ordered), string(countsJSON), operation.ID, workerID, fence)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return ErrPrivateMemoryClaimLost
			}
			completed, err = scanPrivateMemoryOperation(tx.Raw(privateMemoryOperationSelect+" WHERE id=?", operation.ID).Row())
			return err
		}
		now := r.currentTime()
		lifecycle := domain.MemorySpaceActive
		var retiredAt any
		var sealedAt any
		if operation.RetireSpace {
			lifecycle = domain.MemorySpaceRetired
			retiredAt = now
			sealedAt = now
		}
		spaceResult := tx.WithContext(ctx).Exec(`
			UPDATE memory_spaces
			SET lifecycle_state = $1,
			    private_content_at = NULL,
			    sealed_at = $2,
			    retired_at = $3,
			    updated_at = $4
			WHERE id = $5
			  AND team_id = $6
			  AND generation = $7
			  AND lifecycle_state = 'sealed'
		`, lifecycle, sealedAt, retiredAt, now, space.ID, space.TeamID, space.Generation)
		if spaceResult.Error != nil {
			return spaceResult.Error
		}
		if spaceResult.RowsAffected != 1 {
			return ErrPrivateMemoryClaimLost
		}
		countsJSON, err := json.Marshal(counts)
		if err != nil {
			return err
		}
		reportErasureProgress(observe, privacycontract.ErasureProgress{Step: privacycontract.ErasureStepFinalizing})
		result := tx.WithContext(ctx).Exec(`
			UPDATE private_memory_erasure_operations
			SET status = 'completed',
			    manifest_position = $1,
			    deleted_counts = $2::jsonb,
			    worker_id = '',
			    lease_until = NULL,
			    next_attempt_at = NULL,
			    last_error_code = '',
			    completed_at = $3,
			    updated_at = $3
			WHERE id = $4 AND status = 'processing' AND worker_id = $5 AND fence = $6
		`, len(ordered), string(countsJSON), now, operation.ID, workerID, fence)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrPrivateMemoryClaimLost
		}
		if err := tx.WithContext(ctx).Exec(`SELECT set_config('app.private_erasure_space_id', '', true)`).Error; err != nil {
			return err
		}
		completed, err = scanPrivateMemoryOperation(tx.WithContext(ctx).Raw(privateMemoryOperationSelect+` WHERE id = $1`, operation.ID).Row())
		return err
	})
	return completed, wrapPrivateMemoryError("execute erasure", privateMemoryLockTimeoutError(err))
}

// RenewClaim extends a processing claim's lease without waiting on the
// running erasure, which holds the claim row FOR KEY SHARE.
func (r *PrivateMemoryRepositoryImpl) RenewClaim(ctx context.Context, operationID uuid.UUID, workerID string, fence int64, lease time.Duration) error {
	if lease <= 0 {
		lease = defaultPrivateMemoryLease
	}
	now := r.currentTime()
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := tx.WithContext(ctx).Exec(`SELECT set_config('lock_timeout', $1, true)`, fmt.Sprintf("%dms", claimRenewalLockTimeout.Milliseconds())).Error; err != nil {
			return err
		}
		result := tx.WithContext(ctx).Exec(`
			UPDATE private_memory_erasure_operations
			SET lease_until = $1, updated_at = $2
			WHERE id = $3 AND status = 'processing' AND worker_id = $4 AND fence = $5
		`, now.Add(lease), now, operationID, workerID, fence)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrPrivateMemoryClaimLost
		}
		return nil
	})
	return wrapPrivateMemoryError("renew erasure claim", privateMemoryLockTimeoutError(err))
}

// privateMemoryLockTimeoutError maps PostgreSQL's lock-not-available error
// (SQLSTATE 55P03), raised by lock_timeout, to a bounded error. It is applied
// to the transaction result so deferred constraint checks at COMMIT map too.
func privateMemoryLockTimeoutError(err error) error {
	var postgresErr *pgconn.PgError
	if errors.As(err, &postgresErr) && postgresErr.Code == "55P03" {
		return ErrPrivateMemoryLockTimeout
	}
	return err
}

func privateMemoryManifestDeleteQuery(table string) (string, error) {
	quoted := pq.QuoteIdentifier(table)
	switch table {
	case "remember_attempt_events", "remember_attempt_diagnostics":
		return fmt.Sprintf(`
			DELETE FROM %s AS row
			USING remember_attempts AS attempt
			WHERE row.team_id = attempt.team_id
			  AND row.attempt_id = attempt.attempt_id
			  AND row.owner_profile_id = attempt.owner_profile_id
			  AND COALESCE(row.space_id,attempt.space_id) = $1`, quoted), nil
	case "semantic_assessments":
		return fmt.Sprintf(`
			DELETE FROM %s AS row
			USING knowledge_ingests AS ingest
			WHERE row.team_id = ingest.team_id
			  AND row.attempt_id = ingest.ingest_id
			  AND row.owner_profile_id = ingest.owner_profile_id
			  AND COALESCE(row.space_id,ingest.space_id) = $1`, quoted), nil
	default:
		return fmt.Sprintf("DELETE FROM %s WHERE space_id = $1", quoted), nil
	}
}

func privateMemoryManifestCountQuery(table string) (string, error) {
	quoted := pq.QuoteIdentifier(table)
	switch table {
	case "remember_attempt_events", "remember_attempt_diagnostics":
		return fmt.Sprintf(`
			SELECT COUNT(*)
			FROM %s AS row
			JOIN remember_attempts AS attempt
			  ON row.team_id = attempt.team_id
			 AND row.attempt_id = attempt.attempt_id
			 AND row.owner_profile_id = attempt.owner_profile_id
			WHERE COALESCE(row.space_id,attempt.space_id) = $1`, quoted), nil
	case "semantic_assessments":
		return fmt.Sprintf(`
			SELECT COUNT(*)
			FROM %s AS row
			JOIN knowledge_ingests AS ingest
			  ON row.team_id = ingest.team_id
			 AND row.attempt_id = ingest.ingest_id
			 AND row.owner_profile_id = ingest.owner_profile_id
			WHERE COALESCE(row.space_id,ingest.space_id) = $1`, quoted), nil
	default:
		return fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE space_id = $1", quoted), nil
	}
}

func (r *PrivateMemoryRepositoryImpl) ReleaseClaim(ctx context.Context, operationID uuid.UUID, workerID string, fence int64, errorCode string) error {
	errorCode = boundedPrivateMemoryErrorCode(errorCode)
	now := r.currentTime()
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		var attemptCount int
		err := tx.WithContext(ctx).Raw(`
			SELECT attempt_count
			FROM private_memory_erasure_operations
			WHERE id = $1 AND status = 'processing' AND worker_id = $2 AND fence = $3
			FOR UPDATE
		`, operationID, workerID, fence).Row().Scan(&attemptCount)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPrivateMemoryClaimLost
		}
		if err != nil {
			return err
		}

		decision := privacycontract.DecideRetry(attemptCount, now)
		var result *gorm.DB
		if decision.Status == domain.PrivateMemoryErasureFailed {
			result = tx.WithContext(ctx).Exec(`
				UPDATE private_memory_erasure_operations
				SET status = 'failed', worker_id = '', lease_until = NULL,
				    next_attempt_at = NULL, last_error_code = $1,
				    completed_at = COALESCE(completed_at, $2), updated_at = $2
				WHERE id = $3 AND status = 'processing' AND worker_id = $4 AND fence = $5
			`, errorCode, now, operationID, workerID, fence)
		} else {
			retryAt := *decision.NextAttemptAt
			result = tx.WithContext(ctx).Exec(`
				UPDATE private_memory_erasure_operations
				SET status = 'queued', worker_id = '', lease_until = NULL,
				    next_attempt_at = $1, last_error_code = $2, updated_at = $3
				WHERE id = $4 AND status = 'processing' AND worker_id = $5 AND fence = $6
			`, retryAt, errorCode, now, operationID, workerID, fence)
		}
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrPrivateMemoryClaimLost
		}
		return nil
	})
	return wrapPrivateMemoryError("release erasure claim", err)
}

func (r *PrivateMemoryRepositoryImpl) preparedManifest(ctx context.Context) ([]string, map[string]*privateMigrationTable, error) {
	r.manifestMu.RLock()
	ordered := append([]string(nil), r.ordered...)
	lineage := r.lineage
	r.manifestMu.RUnlock()
	if len(ordered) > 0 {
		return ordered, lineage, nil
	}
	if err := r.Prepare(ctx); err != nil {
		return nil, nil, err
	}
	r.manifestMu.RLock()
	defer r.manifestMu.RUnlock()
	return append([]string(nil), r.ordered...), r.lineage, nil
}

func validatePrivateMemoryErasureInput(input PrivateMemoryErasureRequest) error {
	if input.TeamID == uuid.Nil || input.OwnerID == uuid.Nil || strings.TrimSpace(input.ReasonCode) == "" {
		return ErrPrivateMemoryNotFound
	}
	if len(input.IdempotencyScopeHash) != 64 || len(input.RequestHash) != 64 {
		return ErrPrivateMemoryIdempotency
	}
	return nil
}

func isPrivateMemorySpaceKind(kind domain.MemorySpaceKind) bool {
	return kind == domain.MemorySpacePrivate
}

func privateMemoryPage(limit, offset int) (int, int) {
	if limit <= 0 {
		limit = defaultPrivateMemoryListLimit
	}
	if limit > maximumPrivateMemoryListLimit {
		limit = maximumPrivateMemoryListLimit
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

func boundedPrivateMemoryErrorCode(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return "database_operation"
	}
	var builder strings.Builder
	for _, character := range value {
		if (character >= 'a' && character <= 'z') || (character >= '0' && character <= '9') || character == '_' {
			builder.WriteRune(character)
		} else {
			builder.WriteByte('_')
		}
		if builder.Len() == 64 {
			break
		}
	}
	if builder.Len() == 0 {
		return "database_operation"
	}
	return builder.String()
}

func cloneUUIDPtr(value *uuid.UUID) *uuid.UUID {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func wrapPrivateMemoryError(operation string, err error) error {
	if err == nil {
		return nil
	}
	if !isPrivateMemoryBoundedError(err) {
		err = ErrPrivateMemoryInternal
	}
	return fmt.Errorf("private memory %s: %w", operation, err)
}

func isPrivateMemoryBoundedError(err error) bool {
	for _, known := range []error{
		domain.ErrMemoryWriteDenied,
		ErrPrivateMemoryNotFound,
		ErrPrivateMemoryLegalHold,
		ErrPrivateMemoryIdempotency,
		ErrPrivateMemoryOperationConflict,
		ErrPrivateMemoryManifest,
		ErrPrivateMemoryClaimLost,
		ErrPrivateMemoryRetentionDisabled,
		ErrPrivateMemoryHoldConflict,
		ErrPrivateMemoryLockTimeout,
		context.Canceled,
		context.DeadlineExceeded,
	} {
		if errors.Is(err, known) {
			return true
		}
	}
	return false
}
