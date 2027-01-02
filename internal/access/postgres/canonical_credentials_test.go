package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	accesspostgres "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
)

func TestLookupCanonicalCredentialScansRateLimitBeforeRole(t *testing.T) {
	db, mock := newAccessSQLMockDB(t)

	id := uuid.New()
	actorID := uuid.New()
	membershipID := uuid.New()
	ownerID := uuid.New()
	teamID := uuid.New()
	sharedSpaceID := uuid.New()
	privateSpaceID := uuid.New()
	rows := sqlmock.NewRows([]string{
		"id", "actor_identity_id", "membership_id", "owner_id", "team_id", "team_name",
		"key_hash", "key_prefix", "key_suffix", "name", "scopes", "effective_memory_grants", "rate_limit", "role",
		"last_used_at", "expires_at", "created_at", "revoked_at", "owner_identity_id",
		"sso_provider_id", "sso_subject", "sso_email", "sso_group_id", "sso_entitlement_status",
		"sso_last_entitlement_checked_at", "sso_last_login_at", "management_class", "key_revision", "read_revision", "read_owner_notes", "owner_membership_id", "read_space_id", "read_generation", "memory_space_id",
		"memory_space_generation", "team_shared_space_id", "team_shared_space_generation",
	}).AddRow(
		id.String(), actorID.String(), membershipID.String(), ownerID.String(), teamID.String(), "Project",
		"hash", "dm_test_key", "suffix", "key", "{read,write}", "{read,write}", 23, "manager",
		nil, nil, time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC), nil, "",
		"", "", "", "", "", nil, nil, "team", int64(1), int64(1), false, "", "", int64(0), privateSpaceID.String(), int64(1), sharedSpaceID.String(), int64(1),
	)
	mock.ExpectQuery("SELECT").WithArgs("dm_test_key").WillReturnRows(rows)

	repo := accesspostgres.NewCredentialRepository(db, accessPassthroughRLS{}, nil)
	key, err := repo.GetActiveByPrefix(context.Background(), "dm_test_key")
	require.NoError(t, err)
	require.Equal(t, id, key.ID)
	require.Equal(t, actorID, key.ActorIdentityID)
	require.Equal(t, membershipID, key.MembershipID)
	require.Equal(t, ownerID, key.OwnerID)
	require.Equal(t, teamID, key.TeamID)
	require.Equal(t, "manager", key.Role)
	require.Equal(t, 23, key.RateLimit)
	require.Equal(t, []string{"read", "write"}, key.Scopes)
	require.Equal(t, privateSpaceID, key.MemorySpaceID)
	require.Equal(t, domain.MemoryAccess{Private: domain.MemoryPermission{Read: true, Write: true}, TeamShared: domain.MemoryPermission{Read: true, Write: true}}, key.MemoryCapabilities())
	require.Equal(t, sharedSpaceID, key.TeamSharedSpaceID)
	require.EqualValues(t, 1, key.MemorySpaceGeneration)
	require.EqualValues(t, 1, key.TeamSharedSpaceGeneration)
	require.NoError(t, mock.ExpectationsWereMet())
}
