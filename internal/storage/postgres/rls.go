package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	knowledgecontract "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

// RLSHelper is the companion interface for the RLS helper struct.
// Consumers and tests depend on this abstraction rather than the concrete struct.
type RLSHelper interface {
	WithTeamTx(ctx context.Context, db *gorm.DB, teamID string, fn func(tx *gorm.DB) error) error
	WithTeamProfileTx(ctx context.Context, db *gorm.DB, teamID string, profileID string, fn func(tx *gorm.DB) error) error
	WithSystemTx(ctx context.Context, db *gorm.DB, fn func(tx *gorm.DB) error) error
	WithTeamReadOnlyRepeatableTx(ctx context.Context, db *gorm.DB, teamID string, fn func(tx *gorm.DB) error) error
	WithTeamProfileReadOnlyRepeatableTx(ctx context.Context, db *gorm.DB, teamID string, profileID string, fn func(tx *gorm.DB) error) error
	WithSystemReadOnlyRepeatableTx(ctx context.Context, db *gorm.DB, fn func(tx *gorm.DB) error) error
}

// RLS provides helper methods for executing transactions with Row Level Security
// session variables set via SET LOCAL (transaction-scoped).
type RLS struct{}

// Ensure RLS implements RLSHelper interface
var _ RLSHelper = (*RLS)(nil)

// NewRLS creates a new RLS helper instance.
func NewRLS() *RLS {
	return &RLS{}
}

// WithTeamTx executes fn inside a transaction with team session variables set.
func (r *RLS) WithTeamTx(ctx context.Context, db *gorm.DB, teamID string, fn func(tx *gorm.DB) error) error {
	if err := validateRLSTeam("team", teamID); err != nil {
		return err
	}
	ctx = withRLSScope(ctx, teamID)
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		setupCtx, setup := observability.StartReadStage(ctx, "", observability.ReadStageTransactionSetup)
		setupTx := tx
		if setup.Active() {
			setupTx = tx.WithContext(setupCtx)
		}
		setupErr := setRLSContext(setupTx, teamRLSSettings(ctx, teamID)...)
		setup.Finish(setupErr, 0)
		if setupErr != nil {
			return setupErr
		}
		return fn(tx)
	})
}

// WithTeamProfileTx executes fn inside one authenticated team/owner
// transaction. semantic tables use this for owner-scoped mutations where
// same-team read visibility must not imply mutation authority.
func (r *RLS) WithTeamProfileTx(ctx context.Context, db *gorm.DB, teamID string, profileID string, fn func(tx *gorm.DB) error) error {
	if err := validateRLSTeam("profile", teamID); err != nil {
		return err
	}
	ctx = withRLSScope(ctx, teamID)
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := setRLSContext(tx, profileRLSSettings(ctx, teamID, profileID)...); err != nil {
			return err
		}
		return fn(tx)
	})
}

// WithSystemTx executes fn inside a transaction with internal/system session
// variables set via set_config. The session variables are scoped to the
// transaction (is_local=true) so they cannot bleed into subsequent queries on a
// pooled connection.
func (r *RLS) WithSystemTx(ctx context.Context, db *gorm.DB, fn func(tx *gorm.DB) error) error {
	return withSystemTx(ctx, db, fn)
}

// WithSystemReadCommittedTx lets a system worker observe protections committed
// between transaction setup and its acquisition of the relevant row locks.
func WithSystemReadCommittedTx(ctx context.Context, db *gorm.DB, fn func(tx *gorm.DB) error) error {
	return withSystemTx(ctx, db, fn, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
}

func withSystemTx(ctx context.Context, db *gorm.DB, fn func(tx *gorm.DB) error, opts ...*sql.TxOptions) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		setupCtx, setup := observability.StartReadStage(ctx, "", observability.ReadStageTransactionSetup)
		setupTx := tx
		if setup.Active() {
			setupTx = tx.WithContext(setupCtx)
		}
		setupErr := setRLSContext(setupTx, systemRLSSettings...)
		setup.Finish(setupErr, 0)
		if setupErr != nil {
			return setupErr
		}
		return fn(tx)
	}, opts...)
}

// LockTeamInSystemTx uses the trusted team selected by a system transaction.
// PostgreSQL checks UPDATE visibility for FOR SHARE. Restore the empty
// WithSystemTx identity before the caller continues, even on a skipped row.
// The result distinguishes active teams from retained inactive parents.
func LockTeamInSystemTx(tx *gorm.DB, teamID string, skipLocked bool) (bool, error) {
	if err := validateRLSTeam("team", teamID); err != nil {
		return false, err
	}
	if err := tx.Exec("SELECT set_config('app.current_team_id',?,true)", teamID).Error; err != nil {
		return false, err
	}
	query := "SELECT deleted_at IS NULL FROM teams WHERE id=? FOR SHARE"
	if skipLocked {
		query += " SKIP LOCKED"
	}
	var active bool
	err := tx.Raw(query, teamID).Row().Scan(&active)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if restore := tx.Exec("SELECT set_config('app.current_team_id','',true)").Error; restore != nil {
		return false, restore
	}
	return active, err
}

// WithSystemModeInTx temporarily clears the profile scope on the caller's
// transaction, then restores the supplied IDs in profile mode.
func WithSystemModeInTx(
	ctx context.Context,
	tx *gorm.DB,
	teamID string,
	profileID string,
	fn func(systemTx *gorm.DB) error,
) error {
	if err := validateRLSTeam("profile", teamID); err != nil {
		return err
	}
	// app.allowed_space_ids is deliberately left in place: system mode ignores
	// it, and resetProfileModeInTx restores the caller's profile scope.
	if err := setRLSContext(tx.WithContext(ctx),
		rlsSetting{"app.current_team_id", ""},
		rlsSetting{"app.current_profile_id", ""},
		rlsSetting{"app.tx_mode", "system"},
	); err != nil {
		return err
	}
	fnErr := fn(tx)
	resetErr := resetProfileModeInTx(ctx, tx, teamID, profileID)
	if fnErr != nil {
		return fnErr
	}
	return resetErr
}

func resetProfileModeInTx(ctx context.Context, tx *gorm.DB, teamID, profileID string) error {
	return setRLSContext(tx.WithContext(ctx),
		rlsSetting{"app.current_team_id", teamID},
		rlsSetting{"app.current_profile_id", profileID},
		rlsSetting{"app.tx_mode", "profile"},
	)
}

// WithTeamReadOnlyRepeatableTx executes a bounded read model query against one
// team in a repeatable-read, read-only transaction. The transaction-local RLS
// settings are installed before any application table is read.
func (r *RLS) WithTeamReadOnlyRepeatableTx(ctx context.Context, db *gorm.DB, teamID string, fn func(tx *gorm.DB) error) error {
	if err := validateRLSTeam("team", teamID); err != nil {
		return err
	}
	ctx = withRLSScope(ctx, teamID)
	return r.withReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
		if err := setRLSContext(tx, teamRLSSettings(ctx, teamID)...); err != nil {
			return err
		}
		return fn(tx)
	})
}

// WithTeamProfileReadOnlyRepeatableTx executes an owner-scoped read model query
// in a repeatable-read, read-only transaction with both RLS identities set.
func (r *RLS) WithTeamProfileReadOnlyRepeatableTx(ctx context.Context, db *gorm.DB, teamID, profileID string, fn func(tx *gorm.DB) error) error {
	if err := validateRLSTeam("profile", teamID); err != nil {
		return err
	}
	ctx = withRLSScope(ctx, teamID)
	return r.withReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
		if err := setRLSContext(tx, profileRLSSettings(ctx, teamID, profileID)...); err != nil {
			return err
		}
		return fn(tx)
	})
}

// WithSystemReadOnlyRepeatableTx executes a bounded system read model query in
// a repeatable-read, read-only transaction.
func (r *RLS) WithSystemReadOnlyRepeatableTx(ctx context.Context, db *gorm.DB, fn func(tx *gorm.DB) error) error {
	return r.withReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
		if err := setRLSContext(tx, systemRLSSettings...); err != nil {
			return err
		}
		return fn(tx)
	})
}

// ErrInvalidRLSTeam reports a team or profile transaction requested without a
// valid team ID. It is returned before any SQL runs: the RLS policies resolve
// the caller's spaces from app.current_team_id, so an empty team would only
// produce empty results instead of a visible failure.
var ErrInvalidRLSTeam = errors.New("rls: team and profile transactions require a valid team ID")

func validateRLSTeam(mode, teamID string) error {
	if parsed, err := uuid.Parse(teamID); err != nil || parsed == uuid.Nil {
		return fmt.Errorf("%w: mode=%s reason=missing_team", ErrInvalidRLSTeam, mode)
	}
	return nil
}

type rlsScopeKey struct{}

// rlsScope is the team and authorized-space count of a team or profile
// transaction, carried in its context for RLS denial diagnostics.
type rlsScope struct {
	teamID        string
	allowedSpaces int
}

func withRLSScope(ctx context.Context, teamID string) context.Context {
	allowed, _ := allowedSpaceSettings(ctx)
	count := 0
	if allowed != "" {
		count = strings.Count(allowed, ",") + 1
	}
	return context.WithValue(ctx, rlsScopeKey{}, rlsScope{teamID: teamID, allowedSpaces: count})
}

func rlsScopeFromContext(ctx context.Context) (rlsScope, bool) {
	if ctx == nil {
		return rlsScope{}, false
	}
	scope, ok := ctx.Value(rlsScopeKey{}).(rlsScope)
	return scope, ok
}

type rlsSetting struct {
	name  string
	value string
}

var systemRLSSettings = []rlsSetting{
	{"app.current_team_id", ""},
	{"app.current_profile_id", ""},
	{"app.allowed_space_ids", ""},
	{"app.tx_mode", "system"},
	{"app.role", "admin"},
}

// setRLSContext installs transaction-local RLS settings in one statement.
// Setting names are fixed by this package; values are bound parameters.
func setRLSContext(tx *gorm.DB, settings ...rlsSetting) error {
	calls := make([]string, len(settings))
	args := make([]any, len(settings))
	for index, setting := range settings {
		calls[index] = "set_config('" + setting.name + "', ?, true)"
		args[index] = setting.value
	}
	if err := tx.Exec("SELECT "+strings.Join(calls, ", "), args...).Error; err != nil {
		return fmt.Errorf("failed to set RLS context: %w", err)
	}
	return nil
}

// teamRLSSettings keeps the legacy behavior of mirroring the team ID into
// app.current_profile_id for team-mode transactions.
func teamRLSSettings(ctx context.Context, teamID string) []rlsSetting {
	allowed, owner := allowedSpaceSettings(ctx)
	return []rlsSetting{
		{"app.current_team_id", teamID},
		{"app.current_profile_id", teamID},
		{"app.allowed_space_ids", allowed},
		{"app.memory_owner_id", owner},
		{"app.tx_mode", "team"},
	}
}

func profileRLSSettings(ctx context.Context, teamID, profileID string) []rlsSetting {
	allowed, owner := allowedSpaceSettings(ctx)
	return []rlsSetting{
		{"app.current_team_id", teamID},
		{"app.current_profile_id", profileID},
		{"app.allowed_space_ids", allowed},
		{"app.memory_owner_id", owner},
		{"app.tx_mode", "profile"},
	}
}

// allowedSpaceSettings returns the comma-separated authorized space IDs and
// the memory owner ID carried by the request context.
func allowedSpaceSettings(ctx context.Context) (string, string) {
	actor, ok := requestctx.ActorFromContext(ctx)
	ownerID := ""
	if ok && actor.OwnerID != uuid.Nil {
		ownerID = actor.OwnerID.String()
	}
	spaces := requestctx.AllowedSpacesFromContext(ctx)
	if ok {
		spaces = append(spaces, actor.AllowedSpaces...)
	}
	ids := make([]string, 0, len(spaces))
	seen := make(map[uuid.UUID]struct{}, len(spaces))
	for _, space := range spaces {
		if space.ID != uuid.Nil {
			if _, exists := seen[space.ID]; exists {
				continue
			}
			seen[space.ID] = struct{}{}
			ids = append(ids, space.ID.String())
		}
	}
	return strings.Join(ids, ","), ownerID
}

func (r *RLS) withReadOnlyRepeatableTx(ctx context.Context, db *gorm.DB, fn func(tx *gorm.DB) error) error {
	tx := db.WithContext(ctx).Begin(&sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if tx.Error != nil {
		return tx.Error
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit().Error
}

var ErrTeamInactive = knowledgecontract.ErrTeamInactive

func EnsureActiveTeamForMutation(ctx context.Context, tx *gorm.DB, teamID string) error {
	if tx == nil {
		return errors.New("team mutation: transaction is required")
	}
	row := tx.WithContext(ctx).Raw(`
		SELECT id::text
		FROM teams
		WHERE id = ?::uuid
		  AND status = 'active'
		  AND deleted_at IS NULL
		FOR SHARE
	`, teamID).Row()
	var id string
	if err := row.Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrTeamInactive
		}
		return err
	}
	return nil
}

// DiscardAdvisoryLockConnection marks a connection bad so a session-bound
// PostgreSQL advisory lock cannot return to the pool accidentally.
func DiscardAdvisoryLockConnection(lockConn *sql.Conn) error {
	if lockConn == nil {
		return nil
	}
	err := lockConn.Raw(func(any) error { return driver.ErrBadConn })
	if errors.Is(err, driver.ErrBadConn) || errors.Is(err, sql.ErrConnDone) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("advisory lock discard: %w", err)
	}
	return errors.New("advisory lock discard: connection was not discarded")
}

// WithEvidenceReadTx is restricted to Recall, inventory and Trace. The extra
// ID is installed only within this read-only transaction. The callback gets
// the unchanged caller context and no authority to create a writable scope.
func WithEvidenceReadTx(ctx context.Context, rls RLSHelper, db *gorm.DB, teamID string, fn func(*gorm.DB) error) error {
	actor, ok := requestctx.ActorFromContext(ctx)
	if !ok || actor.OwnerID == uuid.Nil {
		return rls.WithTeamReadOnlyRepeatableTx(ctx, db, teamID, fn)
	}
	if actor.TeamID.String() != teamID {
		return requestctx.ErrRecallReadDenied
	}
	extra, delegated := actor.DelegatedSpace()
	if !delegated {
		return rls.WithTeamProfileReadOnlyRepeatableTx(ctx, db, teamID, actor.OwnerID.String(), fn)
	}
	if !requestctx.AuthenticationVerifiedFromContext(ctx) {
		return requestctx.ErrRecallReadDenied
	}
	return rls.WithTeamProfileReadOnlyRepeatableTx(ctx, db, teamID, actor.OwnerID.String(), func(tx *gorm.DB) error {
		var allowed bool
		// Check the immutable key and exact employee binding before widening
		// the read; the current generation is checked in this same snapshot.
		if err := tx.Raw(`SELECT EXISTS(SELECT FROM credentials c
           JOIN team_memberships m ON m.team_id=c.team_id AND m.id=c.owner_membership_id
              AND m.actor_identity_id=c.owner_identity_id
           WHERE c.team_id=$1 AND c.id=$2 AND c.actor_identity_id=$3 AND c.key_revision=$4
             AND c.management_class='personal' AND c.read_owner_notes AND c.read_revision=$5
             AND m.id=$6 AND m.status='active' AND m.ended_at IS NULL AND NOT m.transfer_access_denied
             AND m.sso_entitlement_status='active' AND c.status='active' AND c.revoked_at IS NULL
             AND (c.expires_at IS NULL OR c.expires_at>clock_timestamp()))`,
			actor.TeamID, *actor.CredentialID, actor.IdentityID, actor.KeyRevision, actor.ReadRevision, actor.OwnerRead.MembershipID).Row().Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return requestctx.ErrRecallReadDenied
		}
		ids := make([]string, 0, len(actor.AllowedSpaces)+1)
		for _, s := range actor.ReadableSpaces() {
			ids = append(ids, s.ID.String())
		}
		if err := setRLSContext(tx, rlsSetting{"app.allowed_space_ids", strings.Join(ids, ",")}); err != nil {
			return err
		}
		if err := tx.Raw(`SELECT EXISTS(SELECT FROM memory_spaces WHERE team_id=$1 AND id=$2
          AND owner_membership_id=$3 AND generation=$4 AND kind='private' AND lifecycle_state='active')`,
			actor.TeamID, extra.ID, actor.OwnerRead.MembershipID, extra.Generation).Row().Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return requestctx.ErrRecallReadDenied
		}
		return fn(tx)
	})
}

// LockCredentialRevocationTeamTx permits only security changes during a
// source pause. The transfer guard invalidates the old snapshot on revoke.
func LockCredentialRevocationTeamTx(ctx context.Context, tx *gorm.DB, team uuid.UUID) (bool, error) {
	var paused bool
	err := tx.WithContext(ctx).Raw(`SELECT status='archived' FROM teams WHERE id=? AND deleted_at IS NULL
 AND (status='active' OR (status='archived' AND dense_mem_team_transfer_revocation_allowed(id))) FOR SHARE`, team).Row().Scan(&paused)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrTeamInactive
	}
	if err != nil {
		return false, err
	}
	return paused, tx.Exec("SELECT set_config('app.transfer_security_action','revoke_credential',true)").Error
}
