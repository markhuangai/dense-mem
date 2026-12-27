//go:build integration

package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMigrationStartupRejectsIncompleteHistory(t *testing.T) {
	ctx := t.Context()
	db, cleanup := openMigrationSQLDB(t, ctx)
	defer cleanup()
	dir := getMigrationsDir()
	exec := func(stmt string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(ctx, stmt, args...)
		require.NoError(t, err)
	}
	invalid := func(reason string) {
		t.Helper()
		err := ValidateStartupMigrationState(ctx, db, dir)
		require.ErrorIs(t, err, ErrInvalidMigrationState)
		require.ErrorContains(t, err, reason)
	}
	invalid("did not complete")
	runGooseUpTo(t, ctx, db, 2026081001)
	invalid("did not complete")
	// Rename objects only in this disposable database. The original rows and
	// constraints must still admit the upgrade after the catalog is repaired.
	exec("ALTER TABLE goose_db_version RENAME TO saved_history")
	invalid("history are incomplete")
	exec("ALTER TABLE saved_history RENAME TO goose_db_version")
	exec("ALTER TABLE ownership_aliases RENAME TO saved_aliases")
	invalid("partially installed")
	exec("ALTER TABLE saved_aliases RENAME TO ownership_aliases")
	exec("ALTER TABLE identity_compatibility_state RENAME TO saved_receipt")
	invalid("bridge receipt disagree")
	exec("CREATE TABLE identity_compatibility_state (singleton boolean,state text)")
	invalid("bridge state row is missing")
	exec("INSERT INTO identity_compatibility_state VALUES(true,'unknown')")
	invalid("state is not recognized")
	exec("DROP TABLE identity_compatibility_state")
	exec("ALTER TABLE saved_receipt RENAME TO identity_compatibility_state")
	require.NoError(t, NewMigratorWithDB(db).RunUp(ctx))
	require.NoError(t, ValidateStartupMigrationState(ctx, db, dir))
	state, err := ClassifyMigrationState(ctx, db, dir)
	require.NoError(t, err)
	exec("INSERT INTO goose_db_version(version_id,is_applied) VALUES ($1,true)", state.RepositoryLatest+1)
	invalid("newer than this binary")
	exec("DELETE FROM goose_db_version WHERE version_id=$1", state.RepositoryLatest+1)
	exec("ALTER TABLE sso_sessions RENAME COLUMN membership_id TO saved_membership_id")
	invalid("identity cleanup catalog is incomplete")
	exec("ALTER TABLE sso_sessions RENAME COLUMN saved_membership_id TO membership_id")
	exec("ALTER TABLE topics RENAME TO saved_topics")
	invalid("relational Topic migration is incomplete")
	exec("ALTER TABLE saved_topics RENAME TO topics")
	exec("ALTER TABLE v2_compatibility_markers RENAME TO saved_markers")
	exec("CREATE TABLE v2_compatibility_markers AS TABLE saved_markers WITH NO DATA")
	invalid("Evidence-only migration receipt")
	exec("INSERT INTO v2_compatibility_markers SELECT * FROM saved_markers WHERE marker_kind='evidence_only'")
	invalid("feature storage cutover receipt")
	exec("INSERT INTO v2_compatibility_markers SELECT * FROM saved_markers WHERE marker_kind='feature_storage'")
	invalid("topic storage cutover receipt")
	exec("DROP TABLE v2_compatibility_markers")
	exec("ALTER TABLE saved_markers RENAME TO v2_compatibility_markers")
	require.NoError(t, ValidateStartupMigrationState(ctx, db, dir))
	missing := t.TempDir()
	_, err = ClassifyMigrationState(ctx, db, missing)
	require.Error(t, err)
	_, err = latestRuntimeMigrationVersion(missing)
	require.Error(t, err)
	_, err = ClassifyMigrationState(ctx, nil, dir)
	require.Error(t, err)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, ValidateStartupMigrationState(canceled, db, dir), context.Canceled)
}

func TestRelationalPreparationRecovery(t *testing.T) {
	ctx := t.Context()
	db, cleanup := openMigrationSQLDB(t, ctx)
	defer cleanup()
	require.NoError(t, NewMigratorWithDB(db).RunUpTo(ctx, RelationalTopicPrepareVersion-1))
	provider, err := newRuntimeMigrationProvider(getMigrationsDir(), db, true)
	require.NoError(t, err)
	// Exercise the server's classification of a real conflicting lock, without
	// depending on the duration of a polling interval.
	blocker, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer blocker.Rollback()
	_, err = blocker.ExecContext(ctx, "LOCK TABLE teams IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	waiting, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer waiting.Rollback()
	_, busy := waiting.ExecContext(ctx, "LOCK TABLE teams IN ACCESS SHARE MODE NOWAIT")
	require.NoError(t, waiting.Rollback())
	require.True(t, IsLockNotAvailable(busy))
	require.NoError(t, blocker.Rollback())
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, retryRelationalTopicPrepare(canceled, provider, busy), context.Canceled)
	expired, stop := context.WithDeadline(ctx, time.Now().Add(-time.Minute))
	defer stop()
	observed, progress := ObserveMigration(expired, func(MigrationSnapshot) {})
	defer progress.Close()
	err = retryRelationalTopicPrepare(observed, provider, busy)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, err, busy)
	require.Contains(t, MigrationFailureReason(err), "prepare_lock_timeout")
	require.Equal(t, "unconfirmed", progress.Snapshot().TransactionOutcome)
	resumed, tracking := ObserveMigration(ctx, func(MigrationSnapshot) {})
	defer tracking.Close()
	require.NoError(t, retryRelationalTopicPrepare(resumed, provider, busy))
	require.Equal(t, "completed", tracking.Snapshot().State)
	require.NoError(t, NewMigratorWithDB(db).RunUp(ctx))
	require.NoError(t, ValidateStartupMigrationState(ctx, db, getMigrationsDir()))
}
