package service

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/observability"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
)

type cleanupFixture struct {
	accessservice.TeamService
	trials                                  []Trial
	listErr, deleteErr, eraseErr, recordErr error
	completed                               bool
	revocations, erasures                   []uuid.UUID
	actorRole, state                        string
	calls                                   int
	cancel                                  context.CancelFunc
}

func (f *cleanupFixture) DueTrials(context.Context, int) ([]Trial, error) {
	f.calls++
	if f.calls == 2 && f.cancel != nil {
		f.cancel()
	}
	return f.trials, f.listErr
}

func (f *cleanupFixture) Delete(_ context.Context, id uuid.UUID, _ *string, actor, _, _ string) error {
	f.revocations = append(f.revocations, id)
	f.actorRole = actor
	return f.deleteErr
}

func (f *cleanupFixture) EraseTrial(_ context.Context, id uuid.UUID) error {
	f.erasures = append(f.erasures, id)
	return f.eraseErr
}

func (f *cleanupFixture) Reschedule(_ context.Context, _ Trial, state, _ string, _ time.Duration) (bool, error) {
	f.state = state
	return f.completed, f.recordErr
}

func TestCleanerPurgesExpiredTeamsAndStopsOnCancellation(t *testing.T) {
	first, revoked, legacy := uuid.New(), uuid.New(), uuid.New()
	f := &cleanupFixture{trials: []Trial{{ID: first}, {ID: revoked, Revoked: true}, {ID: legacy, Legacy: true}}}
	logger := observability.NewConsoleWithHandler(nil)
	c := NewCleaner(f, f, f, logger, 0)
	require.Equal(t, "demo cleanup", c.Name())
	require.Equal(t, 10*time.Minute, c.interval)
	require.NoError(t, c.PurgeExpired(t.Context()))
	require.Equal(t, []uuid.UUID{first, legacy}, f.revocations)
	require.Equal(t, []uuid.UUID{first, revoked}, f.erasures)
	require.Equal(t, "demo_cleanup", f.actorRole)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, c.Run(ctx))
	require.Equal(t, 1, f.calls)
	require.Error(t, (*Cleaner)(nil).Run(ctx))
	require.Error(t, NewCleaner(f, nil, nil, logger, 0).PurgeExpired(ctx))
}

func TestCleanerReportsFailedPassAndKeepsRunning(t *testing.T) {
	fault := errors.New("sensitive error detail")
	for _, test := range []struct {
		name           string
		fixture        cleanupFixture
		wantErr        bool
		state, outcome string
	}{
		{"list", cleanupFixture{listErr: fault}, true, "", "database_error"},
		{"list_timeout", cleanupFixture{listErr: context.DeadlineExceeded}, true, "", "timeout"},
		{"revoke", cleanupFixture{deleteErr: fault}, true, "failed", "revoke_failed"},
		{"purge", cleanupFixture{eraseErr: fault}, true, "failed", "erase_failed"},
		{"hold", cleanupFixture{eraseErr: privacy.ErrPrivateMemoryLegalHold}, false, "held", "recheck_hold"},
		{"other_privacy", cleanupFixture{eraseErr: privacy.ErrPrivateMemoryOperationConflict}, false, "pending", "recheck_privacy"},
		{"timeout", cleanupFixture{eraseErr: context.DeadlineExceeded}, true, "failed", "timeout"},
		{"reconcile_commit", cleanupFixture{eraseErr: fault, completed: true}, false, "failed", "completed"},
		{"status_failure", cleanupFixture{eraseErr: privacy.ErrPrivateMemoryLegalHold, recordErr: fault}, true, "held", "status_unconfirmed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := &test.fixture
			f.trials = []Trial{{ID: uuid.New()}}
			var output bytes.Buffer
			cleaner := NewCleaner(f, f, f, observability.NewConsoleWithHandler(slog.NewJSONHandler(&output, nil)), time.Millisecond)
			err := cleaner.PurgeExpired(t.Context())
			require.Equal(t, test.wantErr, err != nil)
			require.Equal(t, test.state, f.state)
			if f.deleteErr != nil {
				require.Empty(t, f.erasures)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			f.calls, f.cancel = 0, cancel
			require.NoError(t, cleaner.Run(ctx))
			require.Equal(t, 2, f.calls)
			require.Contains(t, output.String(), test.outcome)
			if f.listErr != nil {
				for _, field := range []string{"demo_cleanup_sweep_failed", `"stage":"select"`, `"attempt":1`, `"duration_ms":`, `"next_action":"retry"`} {
					require.Contains(t, output.String(), field)
				}
			}
			require.NotContains(t, output.String(), fault.Error())
		})
	}
}
