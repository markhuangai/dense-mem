package postgres

import (
	"context"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/access/contract"

	"github.com/markhuangai/dense-mem/internal/domain"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

type userPortalSessionRepository struct {
	db  *gorm.DB
	rls storagepostgres.RLSHelper
}

func NewUserPortalSessionRepository(db *gorm.DB, rls storagepostgres.RLSHelper) *userPortalSessionRepository {
	return &userPortalSessionRepository{db: db, rls: rls}
}

func (r *userPortalSessionRepository) CreateSession(ctx context.Context, session *domain.UserPortalSession) error {
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		result := tx.Exec(`
            INSERT INTO public.user_portal_sessions (
                session_hash, key_id, csrf_hash, expires_at, created_at, key_revision
            ) SELECT $1, id, $3, $4, $5, key_revision FROM public.credentials
              WHERE id=$2 AND kind='api_key' AND status='active' AND revoked_at IS NULL
                AND key_revision=$6 AND (expires_at IS NULL OR expires_at>clock_timestamp())
              FOR SHARE
        `, session.SessionHash, session.CredentialID, session.CSRFHash, session.ExpiresAt, session.CreatedAt, session.KeyRevision)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return contract.ErrPortalSessionStale
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to create user portal session: %w", err)
	}
	return nil
}

func (r *userPortalSessionRepository) GetSession(ctx context.Context, sessionHash string) (*domain.UserPortalSession, error) {
	var session *domain.UserPortalSession
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		rows, err := tx.Raw(`
			SELECT session_hash, key_id, csrf_hash, expires_at, created_at, key_revision
			FROM public.user_portal_sessions
			WHERE session_hash = $1
			  AND expires_at > NOW()
		`, sessionHash).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		if !rows.Next() {
			return rows.Err()
		}

		var scanned domain.UserPortalSession
		if err := rows.Scan(&scanned.SessionHash, &scanned.CredentialID, &scanned.CSRFHash, &scanned.ExpiresAt, &scanned.CreatedAt, &scanned.KeyRevision); err != nil {
			return err
		}
		session = &scanned
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get user portal session: %w", err)
	}
	return session, nil
}

func (r *userPortalSessionRepository) DeleteSession(ctx context.Context, sessionHash string) error {
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		return tx.Exec(`
			DELETE FROM public.user_portal_sessions
			WHERE session_hash = $1
		`, sessionHash).Error
	})
	if err != nil {
		return fmt.Errorf("failed to delete user portal session: %w", err)
	}
	return nil
}

func (r *userPortalSessionRepository) DeleteExpiredSessions(ctx context.Context, now time.Time) error {
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		return tx.Exec(`
			DELETE FROM public.user_portal_sessions
			WHERE expires_at <= $1
		`, now).Error
	})
	if err != nil {
		return fmt.Errorf("failed to delete expired user portal sessions: %w", err)
	}
	return nil
}
