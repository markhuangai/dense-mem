package postgres

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

func TestWithTeamTxRejectsInvalidTeam(t *testing.T) {
	ctx := context.Background()
	rls := NewRLS()
	called := false
	fn := func(*gorm.DB) error {
		called = true
		return nil
	}
	profileID := uuid.NewString()
	for _, teamID := range []string{"", "not-a-uuid", uuid.Nil.String(), " " + uuid.NewString()} {
		for name, run := range map[string]func() error{
			"team":              func() error { return rls.WithTeamTx(ctx, nil, teamID, fn) },
			"profile":           func() error { return rls.WithTeamProfileTx(ctx, nil, teamID, profileID, fn) },
			"team read-only":    func() error { return rls.WithTeamReadOnlyRepeatableTx(ctx, nil, teamID, fn) },
			"profile read-only": func() error { return rls.WithTeamProfileReadOnlyRepeatableTx(ctx, nil, teamID, profileID, fn) },
			"system mode in tx": func() error { return WithSystemModeInTx(ctx, nil, teamID, profileID, fn) },
		} {
			err := run()
			require.True(t, errors.Is(err, ErrInvalidRLSTeam), "%s %q: %v", name, teamID, err)
			require.ErrorContains(t, err, "reason=missing_team")
		}
	}
	require.False(t, called, "no transaction body may run without a valid team")
	require.NoError(t, validateRLSTeam("team", uuid.NewString()))
}

// TestRLSStatementBuilder covers the settings each transaction mode installs,
// the normalization of authorized spaces, and the single set_config statement
// that installs them with bound values.
func TestRLSStatementBuilder(t *testing.T) {
	teamID, profileID, ownerID := uuid.NewString(), uuid.NewString(), uuid.New()
	first, second := uuid.New(), uuid.New()
	ctx := requestctx.WithAllowedSpaces(context.Background(), []domain.MemorySpaceAccess{{ID: first}, {ID: uuid.Nil}, {ID: second}})
	ctx = requestctx.WithActor(ctx, requestctx.Actor{OwnerID: ownerID, AllowedSpaces: []domain.MemorySpaceAccess{{ID: second}, {ID: first}}})
	allowed := first.String() + "," + second.String()

	require.Equal(t, []rlsSetting{
		{"app.current_team_id", teamID}, {"app.current_profile_id", teamID}, {"app.allowed_space_ids", allowed},
		{"app.memory_owner_id", ownerID.String()}, {"app.tx_mode", "team"},
	}, teamRLSSettings(ctx, teamID), "team mode mirrors the team into the profile setting")
	require.Equal(t, []rlsSetting{
		{"app.current_team_id", teamID}, {"app.current_profile_id", profileID}, {"app.allowed_space_ids", allowed},
		{"app.memory_owner_id", ownerID.String()}, {"app.tx_mode", "profile"},
	}, profileRLSSettings(ctx, teamID, profileID))
	empty, owner := allowedSpaceSettings(context.Background())
	require.Empty(t, empty)
	require.Empty(t, owner)
	require.Equal(t, []rlsSetting{
		{"app.current_team_id", ""}, {"app.current_profile_id", ""}, {"app.allowed_space_ids", ""},
		{"app.tx_mode", "system"}, {"app.role", "admin"},
	}, systemRLSSettings)

	sqlDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() {
		mock.ExpectClose()
		require.NoError(t, sqlDB.Close())
	})
	db, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: sqlDB}), &gorm.Config{})
	require.NoError(t, err)
	mock.ExpectExec(regexp.QuoteMeta(`SELECT set_config('app.current_team_id', $1, true), set_config('app.current_profile_id', $2, true), set_config('app.allowed_space_ids', $3, true), set_config('app.memory_owner_id', $4, true), set_config('app.tx_mode', $5, true)`)).
		WithArgs(teamID, profileID, allowed, ownerID.String(), "profile").WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, setRLSContext(db, profileRLSSettings(ctx, teamID, profileID)...))
	mock.ExpectExec(regexp.QuoteMeta(`SELECT set_config('app.tx_mode', $1, true)`)).WithArgs("system").
		WillReturnError(errors.New("connection reset"))
	require.ErrorContains(t, setRLSContext(db, rlsSetting{"app.tx_mode", "system"}), "failed to set RLS context")
	require.NoError(t, mock.ExpectationsWereMet())
}
