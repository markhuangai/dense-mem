// Package postgres implements audit persistence and RLS transaction mechanics.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/audit/contract"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

// Store is the PostgreSQL implementation of the audit persistence port.
type Store struct {
	db  *gorm.DB
	rls storagepostgres.RLSHelper
}

var _ contract.Store = (*Store)(nil)

// NewStore constructs an audit PostgreSQL adapter. Callers may provide the
// shared RLS helper explicitly; the live composition uses the default helper.
func NewStore(db *gorm.DB, helpers ...storagepostgres.RLSHelper) *Store {
	rls := storagepostgres.RLSHelper(storagepostgres.NewRLS())
	if len(helpers) > 0 {
		rls = helpers[0]
	}
	return &Store{db: db, rls: rls}
}

// Append inserts one already-redacted audit entry. Credential memory-space
// inference remains inside this transaction so the audit row cannot cross teams.
func (s *Store) Append(ctx context.Context, entry contract.Entry) error {
	if s == nil || s.db == nil {
		return errors.New("audit: database is required")
	}

	insert := func(tx *gorm.DB) error {
		memorySpaceID := entry.MemorySpaceID
		if memorySpaceID == nil && entry.CredentialMemorySpaceLookup != nil {
			lookup := entry.CredentialMemorySpaceLookup
			var candidate sql.NullString
			lookupErr := tx.WithContext(ctx).Raw(`
					SELECT space.id::text
					FROM credentials credential
					JOIN team_memberships membership ON membership.team_id=credential.team_id AND membership.actor_identity_id=credential.actor_identity_id
					JOIN memory_spaces space ON space.team_id=membership.team_id AND space.owner_membership_id=membership.id
					WHERE credential.id=$1 AND credential.team_id=$2 AND space.kind='private' AND NOT space.migration_archive
					ORDER BY space.created_at DESC,space.id LIMIT 1
				`, lookup.CredentialID, lookup.TeamID).Row().Scan(&candidate)
			if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
				return lookupErr
			}
			if candidate.Valid && strings.TrimSpace(candidate.String) != "" {
				memorySpaceID = &candidate.String
			}
		}

		entry.MemorySpaceID = memorySpaceID
		return storagepostgres.InsertAuditEntryTx(ctx, tx, entry)
	}

	if s.rls != nil {
		return s.rls.WithSystemTx(ctx, s.db, insert)
	}
	return insert(s.db.WithContext(ctx))
}

// Use one visibility predicate and a single repeatable-read snapshot, including
// for an offset beyond the last entry. A concurrent sweep cannot change the total.
const visibleAudit = `FROM audit_log AS audit
			WHERE audit.team_id = $1
			  AND (
				  audit.memory_space_id IS NULL
				  OR EXISTS (
					  SELECT 1
					  FROM memory_spaces AS space
					  WHERE space.id = audit.memory_space_id
					    AND space.team_id = audit.team_id
					    AND space.lifecycle_state = 'active'
				  )
			  )`

// List returns active-space-visible audit entries and the matching total count.
func (s *Store) List(ctx context.Context, teamID string, limit, offset int) ([]contract.Entry, int, error) {
	if s == nil || s.db == nil {
		return nil, 0, errors.New("audit: database is required")
	}

	entries := make([]contract.Entry, 0)
	var total int
	query := func(tx *gorm.DB) error {
		if err := tx.WithContext(ctx).Raw("SELECT COUNT(*) "+visibleAudit, teamID).Row().Scan(&total); err != nil {
			return fmt.Errorf("failed to count audit log entries: %w", err)
		}
		rows, err := tx.WithContext(ctx).Raw(`
			SELECT id, team_id, timestamp, operation, entity_type, entity_id,
			       before_payload, after_payload, actor_profile_id, actor_role,
			       client_ip, correlation_id, metadata, memory_space_id::text
			`+visibleAudit+`
            ORDER BY audit.timestamp DESC, audit.id DESC
			LIMIT $2 OFFSET $3
		`, teamID, limit, offset).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var entry contract.Entry
			var profileID, actorKeyID, clientIP, memorySpaceID sql.NullString
			if err := rows.Scan(
				&entry.ID, &profileID, &entry.Timestamp, &entry.Operation,
				&entry.EntityType, &entry.EntityID, &entry.BeforePayload,
				&entry.AfterPayload, &actorKeyID, &entry.ActorRole, &clientIP,
				&entry.CorrelationID, &entry.Metadata, &memorySpaceID,
			); err != nil {
				return err
			}
			if profileID.Valid {
				entry.ProfileID = &profileID.String
			}
			if actorKeyID.Valid {
				entry.ActorKeyID = &actorKeyID.String
			}
			if clientIP.Valid {
				entry.ClientIP = clientIP.String
			}
			if memorySpaceID.Valid {
				entry.MemorySpaceID = &memorySpaceID.String
			}
			entries = append(entries, entry)
		}
		return rows.Err()
	}

	var err error
	if s.rls != nil {
		err = s.rls.WithTeamReadOnlyRepeatableTx(ctx, s.db, teamID, query)
	} else {
		err = query(s.db.WithContext(ctx))
	}
	if err != nil {
		return nil, 0, err
	}
	return entries, total, nil
}
