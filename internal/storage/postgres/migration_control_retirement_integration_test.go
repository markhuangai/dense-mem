//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const (
	migrationControlRetirementBaseVersion        int64 = 20260913010001
	migrationControlRetirementPredecessorVersion int64 = 20260913020001
	migrationControlRetirementVersion            int64 = 20260917010001
)

var migrationControlRetirementTables = []string{
	"v2_migration_runs",
	"v2_migration_corpus_items",
	"v2_migration_source_maps",
	"v2_migration_checkpoints",
	"v2_migration_errors",
	"v2_migration_exclusions",
	"v2_migration_gate_results",
	"v2_migration_operator_actions",
}

func TestMigrationControlRetirementRejectsHiddenLineageColumnWithNOBYPASSRLS(t *testing.T) {
	ctx := context.Background()
	sqlDB, cleanup := openMigrationSQLDB(t, ctx)
	defer cleanup()

	runGooseUpTo(t, ctx, sqlDB, migrationControlRetirementPredecessorVersion)
	seedMigrationControlRetirementFixture(t, ctx, sqlDB)
	require.NoError(t, execPostgresTxMode(ctx, sqlDB, "migration", func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `ALTER TABLE public.knowledge_ingests ADD COLUMN migration_run_id uuid`)
		return err
	}))

	roleName := "dense_mem_migration_control_retirement_hidden_column_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quotedRole := quoteMigrationIdentifier(roleName)
	if _, err := sqlDB.ExecContext(ctx, "CREATE ROLE "+quotedRole+" NOLOGIN NOSUPERUSER NOBYPASSRLS"); err != nil {
		if isPostgresInsufficientPrivilege(err) {
			t.Skipf("migration retirement hidden-column RLS test requires role administration: %v", err)
		}
		require.NoError(t, err)
	}
	defer func() {
		_, _ = sqlDB.ExecContext(ctx, "RESET ROLE")
		_, _ = sqlDB.ExecContext(ctx, "REASSIGN OWNED BY "+quotedRole+" TO CURRENT_USER")
		_, _ = sqlDB.ExecContext(ctx, "DROP OWNED BY "+quotedRole)
		_, _ = sqlDB.ExecContext(ctx, "DROP ROLE IF EXISTS "+quotedRole)
	}()

	for _, statement := range []string{
		"GRANT USAGE, CREATE ON SCHEMA public TO " + quotedRole,
		"ALTER TABLE public.goose_db_version OWNER TO " + quotedRole,
		"ALTER TABLE public.v2_compatibility_markers OWNER TO " + quotedRole,
	} {
		require.NoError(t, func() error {
			_, err := sqlDB.ExecContext(ctx, statement)
			return err
		}(), statement)
	}
	for _, table := range migrationControlRetirementTables {
		require.NoError(t, func() error {
			_, err := sqlDB.ExecContext(ctx, "ALTER TABLE public."+table+" OWNER TO "+quotedRole)
			return err
		}(), table)
	}

	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	_, err := sqlDB.ExecContext(ctx, "SET ROLE "+quotedRole)
	require.NoError(t, err)
	err = migrationUpTo(ctx, sqlDB, migrationControlRetirementVersion)
	_, resetErr := sqlDB.ExecContext(ctx, "RESET ROLE")
	require.NoError(t, resetErr)

	require.Error(t, err)
	require.Contains(t, err.Error(), "knowledge_ingests.migration_run_id is still present")
	require.False(t, migrationControlRetirementApplied(t, ctx, sqlDB))
	for _, table := range migrationControlRetirementTables {
		require.True(t, tableExists(t, ctx, sqlDB, table), "%s must remain after a hidden-column rejection", table)
	}
}

func TestMigrationControlRetirementDropsOnlyApprovedTablesAndPreservesMarker(t *testing.T) {
	ctx := context.Background()
	sqlDB, cleanup := openMigrationSQLDB(t, ctx)
	defer cleanup()

	runGooseUpTo(t, ctx, sqlDB, migrationControlRetirementBaseVersion)
	seedMigrationControlRetirementFixture(t, ctx, sqlDB)
	retainedTeamID, _ := insertMigrationTeamProfile(t, ctx, sqlDB)
	migrator := NewLegacyMigratorWithDB(sqlDB)
	assertFeatureFences := func(want bool) {
		for _, table := range migrationControlRetirementTables {
			var fenced bool
			require.NoError(t, sqlDB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_trigger WHERE tgrelid=to_regclass($1) AND tgname='feature_storage_write_gate')`, table).Scan(&fenced))
			require.Equal(t, want, fenced, table)
		}
	}
	require.NoError(t, migrator.PrepareFeatureStorageMigration(ctx))
	assertFeatureFences(true)
	require.NoError(t, migrator.RunUp(ctx))
	assertFeatureFences(false)
	beforeCounts := migrationControlRetirementTableCounts(t, ctx, sqlDB)
	for _, table := range migrationControlRetirementTables {
		want := int64(1)
		if table == "v2_migration_gate_results" {
			want = 5
		}
		require.Equal(t, want, beforeCounts[table], "%s should contain the fixture row(s)", table)
	}
	markerBefore := migrationControlRetirementAllMarkerSnapshot(t, ctx, sqlDB)
	retainedDataBefore := migrationControlRetirementRetainedDataSnapshot(t, ctx, sqlDB)
	retainedTeamNameBefore := migrationControlRetirementTeamName(t, ctx, sqlDB, retainedTeamID)
	ownedObjectsBefore := migrationControlRetirementOwnedObjectCounts(t, ctx, sqlDB)

	require.NoError(t, migrator.RunMigrationControlRetirement(ctx))

	for _, table := range migrationControlRetirementTables {
		require.False(t, tableExists(t, ctx, sqlDB, table), "%s must be retired", table)
	}
	require.True(t, tableExists(t, ctx, sqlDB, "v2_compatibility_markers"))
	require.True(t, tableExists(t, ctx, sqlDB, "teams"))
	require.True(t, tableExists(t, ctx, sqlDB, "evidence_fragments"))
	require.Equal(t, markerBefore, migrationControlRetirementAllMarkerSnapshot(t, ctx, sqlDB))
	require.Equal(t, retainedDataBefore, migrationControlRetirementRetainedDataSnapshot(t, ctx, sqlDB))
	require.Equal(t, retainedTeamNameBefore, migrationControlRetirementTeamName(t, ctx, sqlDB, retainedTeamID))

	ownedObjectsAfter := migrationControlRetirementOwnedObjectCounts(t, ctx, sqlDB)
	for name, count := range ownedObjectsBefore {
		if name != "sequences" {
			require.NotZero(t, count, "%s should have table-owned objects in the fixture schema", name)
		}
		require.Zero(t, ownedObjectsAfter[name], "%s should be removed with its retired table", name)
	}
	require.True(t, migrationControlRetirementApplied(t, ctx, sqlDB))

	err := migrationDown(ctx, sqlDB)
	require.Error(t, err)
	require.Contains(t, err.Error(), "20260917010001 is irreversible")
	require.True(t, migrationControlRetirementApplied(t, ctx, sqlDB))
}

func TestMigrationControlRetirementRejectsUnexpectedDependenciesAndRollsBack(t *testing.T) {
	tests := []struct {
		name    string
		install func(context.Context, *sql.DB) error
		remove  func(context.Context, *sql.DB) error
		needle  string
	}{
		{
			name: "foreign key",
			install: func(ctx context.Context, db *sql.DB) error {
				return execPostgresTxMode(ctx, db, "migration", func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `
						CREATE TABLE public.migration_retirement_unexpected_fk (
							id uuid PRIMARY KEY,
							run_id uuid REFERENCES public.v2_migration_runs(run_id)
						)
					`)
					return err
				})
			},
			remove: func(ctx context.Context, db *sql.DB) error {
				return execPostgresTxMode(ctx, db, "migration", func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS public.migration_retirement_unexpected_fk`)
					return err
				})
			},
			needle: "unexpected cross-boundary foreign keys",
		},
		{
			name: "view",
			install: func(ctx context.Context, db *sql.DB) error {
				return execPostgresTxMode(ctx, db, "migration", func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `
						CREATE VIEW public.migration_retirement_unexpected_view AS
						SELECT run_id FROM public.v2_migration_runs
					`)
					return err
				})
			},
			remove: func(ctx context.Context, db *sql.DB) error {
				return execPostgresTxMode(ctx, db, "migration", func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `DROP VIEW IF EXISTS public.migration_retirement_unexpected_view`)
					return err
				})
			},
			needle: "unexpected dependency on retired tables",
		},
		{
			name: "function",
			install: func(ctx context.Context, db *sql.DB) error {
				return execPostgresTxMode(ctx, db, "migration", func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `
						CREATE FUNCTION public.migration_retirement_unexpected_function()
						RETURNS bigint
						LANGUAGE sql
						AS $$ SELECT count(*) FROM public.v2_migration_runs $$
					`)
					return err
				})
			},
			remove: func(ctx context.Context, db *sql.DB) error {
				return execPostgresTxMode(ctx, db, "migration", func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `DROP FUNCTION IF EXISTS public.migration_retirement_unexpected_function()`)
					return err
				})
			},
			needle: "unexpected retained definition references",
		},
		{
			name: "trigger",
			install: func(ctx context.Context, db *sql.DB) error {
				return execPostgresTxMode(ctx, db, "migration", func(tx *sql.Tx) error {
					if _, err := tx.ExecContext(ctx, `
						CREATE FUNCTION public.migration_retirement_unexpected_trigger_function()
						RETURNS trigger
						LANGUAGE plpgsql
						AS $$ BEGIN PERFORM count(*) FROM public.v2_migration_runs; RETURN NEW; END $$
					`); err != nil {
						return err
					}
					_, err := tx.ExecContext(ctx, `
						CREATE TRIGGER migration_retirement_unexpected_trigger
						AFTER INSERT ON public.teams
						FOR EACH ROW EXECUTE FUNCTION public.migration_retirement_unexpected_trigger_function()
					`)
					return err
				})
			},
			remove: func(ctx context.Context, db *sql.DB) error {
				return execPostgresTxMode(ctx, db, "migration", func(tx *sql.Tx) error {
					if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS migration_retirement_unexpected_trigger ON public.teams`); err != nil {
						return err
					}
					_, err := tx.ExecContext(ctx, `DROP FUNCTION IF EXISTS public.migration_retirement_unexpected_trigger_function()`)
					return err
				})
			},
			needle: "unexpected retained definition references",
		},
		{
			name: "owned trigger",
			install: func(ctx context.Context, db *sql.DB) error {
				return execPostgresTxMode(ctx, db, "migration", func(tx *sql.Tx) error {
					if _, err := tx.ExecContext(ctx, `
						CREATE FUNCTION public.migration_retirement_unexpected_owned_trigger_function()
						RETURNS trigger
						LANGUAGE plpgsql
						AS $$ BEGIN RETURN NEW; END $$
					`); err != nil {
						return err
					}
					_, err := tx.ExecContext(ctx, `
						CREATE TRIGGER migration_retirement_unexpected_owned_trigger
						AFTER INSERT ON public.v2_migration_runs
						FOR EACH ROW EXECUTE FUNCTION public.migration_retirement_unexpected_owned_trigger_function()
					`)
					return err
				})
			},
			remove: func(ctx context.Context, db *sql.DB) error {
				return execPostgresTxMode(ctx, db, "migration", func(tx *sql.Tx) error {
					if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS migration_retirement_unexpected_owned_trigger ON public.v2_migration_runs`); err != nil {
						return err
					}
					_, err := tx.ExecContext(ctx, `DROP FUNCTION IF EXISTS public.migration_retirement_unexpected_owned_trigger_function()`)
					return err
				})
			},
			needle: "unexpected trigger owned by a retired table",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			sqlDB, cleanup := openMigrationSQLDB(t, ctx)
			runGooseUpTo(t, ctx, sqlDB, migrationControlRetirementBaseVersion)
			seedMigrationControlRetirementFixture(t, ctx, sqlDB)
			require.NoError(t, tt.install(ctx, sqlDB))
			t.Cleanup(cleanup)
			t.Cleanup(func() {
				require.NoError(t, tt.remove(ctx, sqlDB))
			})

			err := migrationUpTo(ctx, sqlDB, migrationControlRetirementVersion)
			require.Error(t, err)
			require.Contains(t, err.Error(), tt.needle)
			require.False(t, migrationControlRetirementApplied(t, ctx, sqlDB))
			require.True(t, tableExists(t, ctx, sqlDB, "v2_migration_runs"))
		})
	}
}

func migrationControlRetirementRetainedDataSnapshot(t *testing.T, ctx context.Context, db *sql.DB) map[string]int64 {
	t.Helper()
	tables := []string{
		"teams",
		"actor_identities",
		"team_memberships",
		"credentials",
		"ownership_aliases",
		"evidence_fragments",
		"search_documents",
		"operation_logs",
	}
	counts := make(map[string]int64, len(tables))
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		for _, table := range tables {
			var count int64
			if err := tx.QueryRowContext(ctx, fmt.Sprintf("SELECT count(*) FROM public.%s", table)).Scan(&count); err != nil {
				return err
			}
			counts[table] = count
		}
		return nil
	}))
	return counts
}

func migrationControlRetirementTeamName(t *testing.T, ctx context.Context, db *sql.DB, teamID string) string {
	t.Helper()
	var name string
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT name FROM teams WHERE id = $1::uuid`, teamID).Scan(&name)
	}))
	return name
}

func migrationControlRetirementTableCounts(t *testing.T, ctx context.Context, db *sql.DB) map[string]int64 {
	t.Helper()
	counts := make(map[string]int64, len(migrationControlRetirementTables))
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		for _, table := range migrationControlRetirementTables {
			var count int64
			if err := tx.QueryRowContext(ctx, fmt.Sprintf("SELECT count(*) FROM public.%s", table)).Scan(&count); err != nil {
				return err
			}
			counts[table] = count
		}
		return nil
	}))
	return counts
}

func migrationControlRetirementOwnedObjectCounts(t *testing.T, ctx context.Context, db *sql.DB) map[string]int64 {
	t.Helper()
	counts := make(map[string]int64)
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		queries := map[string]string{
			"indexes": `
				SELECT count(*)
				FROM pg_indexes
				WHERE schemaname = 'public' AND tablename = ANY($1::text[])
			`,
			"constraints": `
				SELECT count(*)
				FROM pg_constraint AS constraint_row
				JOIN pg_class AS source_table ON source_table.oid = constraint_row.conrelid
				JOIN pg_namespace AS source_namespace ON source_namespace.oid = source_table.relnamespace
				LEFT JOIN pg_class AS target_table ON target_table.oid = constraint_row.confrelid
				LEFT JOIN pg_namespace AS target_namespace ON target_namespace.oid = target_table.relnamespace
				WHERE source_namespace.nspname = 'public'
				  AND (source_table.relname = ANY($1::text[])
				       OR (target_namespace.nspname = 'public' AND target_table.relname = ANY($1::text[])))
			`,
			"policies": `
				SELECT count(*)
				FROM pg_policies
				WHERE schemaname = 'public' AND tablename = ANY($1::text[])
			`,
			"sequences": `
				SELECT count(*)
				FROM pg_depend AS dependency_row
				JOIN pg_class AS sequence_row ON sequence_row.oid = dependency_row.objid
				JOIN pg_class AS target_table ON target_table.oid = dependency_row.refobjid
				JOIN pg_namespace AS target_namespace ON target_namespace.oid = target_table.relnamespace
				WHERE dependency_row.classid = 'pg_class'::regclass
				  AND dependency_row.refclassid = 'pg_class'::regclass
				  AND sequence_row.relkind = 'S'
				  AND target_namespace.nspname = 'public'
				  AND target_table.relname = ANY($1::text[])
			`,
		}
		for name, query := range queries {
			var count int64
			if err := tx.QueryRowContext(ctx, query, "{"+strings.Join(migrationControlRetirementTables, ",")+"}").Scan(&count); err != nil {
				return err
			}
			counts[name] = count
		}
		return nil
	}))
	return counts
}

func migrationControlRetirementApplied(t *testing.T, ctx context.Context, db *sql.DB) bool {
	t.Helper()
	var applied bool
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM goose_db_version
			WHERE version_id = $1 AND is_applied
		)
	`, migrationControlRetirementVersion).Scan(&applied))
	return applied
}
