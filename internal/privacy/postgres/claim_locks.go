package postgres

import (
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"gorm.io/gorm"
)

// Queueing and team deletion take this lock before any team or space lock.
// Renewals cannot take it: the worker must keep its lease during a long purge.
func lockPrivacyTeam(tx *gorm.DB, team uuid.UUID) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?::text,573))", team.String()).Error
}

// Lock the team before its claim, in the same order as local deletion.
// The operation ID alone never establishes the worker's authority.
func lockClaimTeam(tx *gorm.DB, operation uuid.UUID) error {
	var team uuid.UUID
	row := tx.Raw("SELECT team_id FROM private_memory_erasure_operations WHERE id=?", operation).Row()
	if err := row.Scan(&team); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPrivateMemoryClaimLost
		}
		return err
	}
	if _, err := storagepostgres.LockTeamInSystemTx(tx, team.String(), false); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPrivateMemoryClaimLost
		}
		return err
	}
	return nil
}

const claimPageSize = 8

type claimCandidate struct {
	ID, TeamID  uuid.UUID
	RequestedAt time.Time
}

// Use the same eligibility predicate at discovery and claim.
func eligibleClaimPage(tx *gorm.DB, now time.Time, after *claimCandidate) ([]claimCandidate, error) {
	var cursor *time.Time
	var id uuid.UUID
	if after != nil {
		cursor = &after.RequestedAt
		id = after.ID
	}
	var page []claimCandidate
	err := tx.Raw(`SELECT id,team_id,requested_at FROM private_memory_erasure_operations
 WHERE ($2::timestamptz IS NULL OR (requested_at,id)>($2,$3::uuid))
 AND ((status='processing' AND lease_until<$1 AND attempt_count >= $4)
 OR (`+claimEligible+`))
 ORDER BY requested_at,id LIMIT $5`, now, cursor, id, privacycontract.MaximumAttempts, claimPageSize).Scan(&page).Error
	return page, err
}

// Keep team lock order independent of request age, and restrict the final
// operation selection to the page even if a team has multiple requests.
func lockClaimPage(tx *gorm.DB, page []claimCandidate) (pq.StringArray, pq.StringArray, error) {
	var candidates, ids, locked pq.StringArray
	for _, item := range page {
		candidates = append(candidates, item.TeamID.String())
		ids = append(ids, item.ID.String())
	}
	slices.Sort(candidates)
	for _, team := range slices.Compact(candidates) {
		_, err := storagepostgres.LockTeamInSystemTx(tx, team, true)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		locked = append(locked, team)
	}
	return locked, ids, nil
}

// Both retention passes use one sorted set of privacy locks. A team being
// deleted or erased is skipped until a later run.
func retentionTeams(tx *gorm.DB, cutoff time.Time, limit int) (pq.StringArray, error) {
	var teams pq.StringArray
	err := tx.Raw(`WITH candidates AS MATERIALIZED (
 (SELECT team_id FROM memory_spaces s WHERE kind='private' AND NOT migration_archive
 AND lifecycle_state='active' AND private_content_at < ?
 AND NOT EXISTS(SELECT FROM private_memory_erasure_operations o WHERE o.space_id=s.id AND o.status IN ('queued','processing'))
 ORDER BY private_content_at,id LIMIT ?)
 UNION
 (SELECT team_id FROM memory_spaces s WHERE kind='private' AND NOT migration_archive
 AND private_content_at IS NULL
 AND (EXISTS(SELECT FROM knowledge_ingests i WHERE i.team_id=s.team_id AND i.space_id=s.id)
 OR EXISTS(SELECT FROM session_events e WHERE e.team_id=s.team_id AND e.space_id=s.id))
 ORDER BY id LIMIT ?)
 ), ordered AS MATERIALIZED (SELECT team_id FROM candidates ORDER BY team_id)
 SELECT ARRAY(SELECT team_id::text FROM ordered WHERE pg_try_advisory_xact_lock(hashtextextended(team_id::text,573)))`,
		cutoff, limit, privateContentAgeBackfillBatch).Row().Scan(&teams)
	return teams, err
}
