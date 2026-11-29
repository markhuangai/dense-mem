package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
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
