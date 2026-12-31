//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestFeatureStoragePostgresLargeRetainedRows(t *testing.T) {
	t.Run("resume", func(t *testing.T) {
		db, dsn, fixture := featureStorageFixture(t, 3)
		invocation := uuid.NewString()
		require.NoError(t, execPostgresTxMode(context.Background(), db, "system", func(tx *sql.Tx) error {
			_, err := tx.Exec(`INSERT INTO remember_invocation_diagnostics(team_id,invocation_id,owner_profile_id,provider_exchanges,expires_at)
				 SELECT $1::uuid,$2::uuid,$3::uuid,jsonb_agg(jsonb_build_object('sequence_no',n,'kind','provider_exchange','component','provider',
				 'response_body',repeat('🧭',(63*1024*1024)/16),'outcome','captured','capture_state','captured') ORDER BY n),now()+interval '1 day'
				 FROM generate_series(1,4) n`, fixture.team, invocation, fixture.owner)
			return err
		}))
		historyHash := func(omit string) string {
			t.Helper()
			var fingerprint string
			require.NoError(t, execPostgresTxMode(context.Background(), db, "system", func(tx *sql.Tx) error {
				return tx.QueryRow(`SELECT encode(sha256(convert_to((to_jsonb(history) - $3::text)::text,'UTF8')),'hex')
					 FROM remember_invocation_diagnostics history WHERE team_id=$1::uuid AND invocation_id=$2::uuid`, fixture.team, invocation, omit).Scan(&fingerprint)
			}))
			return fingerprint
		}
		before, evidence := historyHash("uses_attempt_capture"), featureStorageSnapshot(t, db, "evidence_fragments")
		ctx := t.Context()
		require.NoError(t, RunV2SQLFixture(ctx, db, dsn, "interrupt-large-row"))
		var offset, rows int64
		require.NoError(t, execPostgresTxMode(context.Background(), db, "system", func(tx *sql.Tx) error {
			return tx.QueryRow(`SELECT (cursor->>2)::bigint,row_count FROM data_migration_checkpoints
					 WHERE migration_version=$1 AND phase='snapshot' AND work_unit='remember_invocation_diagnostics'`, FeatureStorageDataVersion).Scan(&offset, &rows)
		}))
		require.EqualValues(t, 8<<20, offset)
		require.Zero(t, rows)
		require.ErrorIs(t, NewMigratorWithDB(db).RunUp(ctx), ErrInvalidMigrationState)
		require.NoError(t, RunV2SQLFixture(ctx, db, dsn, "checkpoint"))
		require.Equal(t, before, historyHash("uses_attempt_capture"))
		var complete int
		var usesAttemptCapture bool
		require.NoError(t, execPostgresTxMode(context.Background(), db, "system", func(tx *sql.Tx) error {
			if err := tx.QueryRow(`SELECT uses_attempt_capture FROM remember_invocation_diagnostics
					 WHERE team_id=$1::uuid AND invocation_id=$2::uuid`, fixture.team, invocation).Scan(&usesAttemptCapture); err != nil {
				return err
			}
			if err := tx.QueryRow(`SELECT count(*) FROM data_migration_checkpoints WHERE migration_version=$1
					 AND phase IN ('snapshot','verify') AND work_unit='remember_invocation_diagnostics' AND row_count=1 AND batch_count>2 AND complete`, FeatureStorageDataVersion).Scan(&complete); err != nil {
				return err
			}
			return VerifyV3Lineage(t.Context(), tx, domain.V3Upgrade)
		}))
		require.False(t, usesAttemptCapture)
		require.Equal(t, 2, complete)
		// V3 retires the hold flag. Compare every other column, including
		// the attempt-capture flag added by the release.
		checkpoint := historyHash("retained_by_legal_hold")
		require.NoError(t, NewMigratorWithDB(db).RunUp(ctx))
		require.NoError(t, ValidateStartupMigrationState(ctx, db, MigrationsDir()))
		require.False(t, columnExists(t, ctx, db, "remember_invocation_diagnostics", "retained_by_legal_hold"))
		require.Equal(t, checkpoint, historyHash("retained_by_legal_hold"))
		require.Equal(t, evidence, featureStorageSnapshot(t, db, "evidence_fragments"))
	})
}
