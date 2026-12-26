//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

const (
	statementScopedSpacePoliciesPreviousVersion int64 = 20261129010000
	statementScopedSpacePoliciesVersion         int64 = 20261129020000
)

var statementScopedSpaceHelpers = []string{
	"dense_mem_team_shared_space(uuid)",
	"dense_mem_active_space_generation(uuid,uuid)",
	"dense_mem_team_shared_generation(uuid)",
}

type spacePolicyDefinition struct {
	Table      string
	Name       string
	Command    string
	Permissive string
	Roles      string
	Qual       sql.NullString
	Check      sql.NullString
}

func loadSpacePolicyDefinitions(t *testing.T, ctx context.Context, db *sql.DB) map[string]spacePolicyDefinition {
	t.Helper()
	rows, err := db.QueryContext(ctx, `SELECT tablename, policyname, cmd, permissive, roles::text, qual, with_check
		FROM pg_policies WHERE schemaname = 'public' ORDER BY tablename, policyname`)
	require.NoError(t, err)
	defer rows.Close()
	definitions := map[string]spacePolicyDefinition{}
	for rows.Next() {
		var definition spacePolicyDefinition
		require.NoError(t, rows.Scan(&definition.Table, &definition.Name, &definition.Command, &definition.Permissive,
			&definition.Roles, &definition.Qual, &definition.Check))
		definitions[definition.Table+"."+definition.Name] = definition
	}
	require.NoError(t, rows.Err())
	return definitions
}

type spacePolicyFixture struct {
	teamA, teamB                                      string
	profileA1, profileA2, profileB1                   string
	sharedA, sharedB                                  string
	privateA1, privateA2, sealedA, archiveA, retiredA string
	privateB1                                         string
}

// seedSpacePolicyFixture creates teams A and B with team-shared spaces at
// different generations and private spaces in every lifecycle state the
// policies distinguish.
func seedSpacePolicyFixture(t *testing.T, ctx context.Context, db *sql.DB) spacePolicyFixture {
	t.Helper()
	var fixture spacePolicyFixture
	fixture.teamA, fixture.profileA1 = insertMigrationTeamProfile(t, ctx, db)
	fixture.teamB, fixture.profileB1 = insertMigrationTeamProfile(t, ctx, db)
	fixture.profileA2 = uuid.NewString()
	profileA3, profileA4, profileA5 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	require.NoError(t, execMigrationFixtureTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		for _, profile := range []string{fixture.profileA2, profileA3, profileA4, profileA5} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO actor_identities (id, kind, team_id, display_name)
				VALUES ($1::uuid, 'api_client', $2::uuid, $3)`, profile, fixture.teamA, "space-policy-"+profile); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO team_memberships (actor_identity_id, team_id, status, maximum_grants)
				VALUES ($1::uuid, $2::uuid, 'active', ARRAY['read','write']::text[])`, profile, fixture.teamA); err != nil {
				return err
			}
		}
		membership := func(profile string) (string, error) {
			var id string
			err := tx.QueryRowContext(ctx, `SELECT id::text FROM team_memberships WHERE actor_identity_id = $1::uuid`, profile).Scan(&id)
			return id, err
		}
		insertPrivate := func(team, profile, lifecycle string, archive bool, generation int64) (string, error) {
			owner, err := membership(profile)
			if err != nil {
				return "", err
			}
			// Active memberships receive a private space automatically; reuse it
			// and move it into the lifecycle state under test.
			var id string
			err = tx.QueryRowContext(ctx, `SELECT id::text FROM memory_spaces
				WHERE team_id = $1::uuid AND owner_membership_id = $2::uuid AND kind = 'private'`, team, owner).Scan(&id)
			if err == sql.ErrNoRows {
				err = tx.QueryRowContext(ctx, `INSERT INTO memory_spaces (team_id, kind, owner_membership_id)
					VALUES ($1::uuid, 'private', $2::uuid) RETURNING id::text`, team, owner).Scan(&id)
			}
			if err != nil {
				return "", err
			}
			_, err = tx.ExecContext(ctx, `UPDATE memory_spaces SET lifecycle_state = $2, migration_archive = $3, generation = $4,
					sealed_at = CASE WHEN $2 IN ('sealed','retired') THEN now() END, retired_at = CASE WHEN $2 = 'retired' THEN now() END
				WHERE id = $1::uuid`, id, lifecycle, archive, generation)
			return id, err
		}
		var err error
		if fixture.privateA1, err = insertPrivate(fixture.teamA, fixture.profileA1, "active", false, 1); err != nil {
			return err
		}
		if fixture.privateA2, err = insertPrivate(fixture.teamA, fixture.profileA2, "active", false, 3); err != nil {
			return err
		}
		if fixture.sealedA, err = insertPrivate(fixture.teamA, profileA3, "sealed", false, 2); err != nil {
			return err
		}
		if fixture.archiveA, err = insertPrivate(fixture.teamA, profileA4, "sealed", true, 1); err != nil {
			return err
		}
		if fixture.retiredA, err = insertPrivate(fixture.teamA, profileA5, "retired", false, 1); err != nil {
			return err
		}
		if fixture.privateB1, err = insertPrivate(fixture.teamB, fixture.profileB1, "active", false, 1); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `UPDATE memory_spaces SET generation = 2 WHERE team_id = $1::uuid AND kind = 'team_shared'
			RETURNING id::text`, fixture.teamA).Scan(&fixture.sharedA); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT id::text FROM memory_spaces WHERE team_id = $1::uuid AND kind = 'team_shared'`,
			fixture.teamB).Scan(&fixture.sharedB)
	}))
	return fixture
}

type spacePolicySession struct {
	name                                                         string
	mode, team, profile, allowed, erasureSpace, erasureOperation string
}

func (f spacePolicyFixture) sessions() []spacePolicySession {
	allowedA1 := strings.Join([]string{f.sharedA, f.privateA1}, ",")
	return []spacePolicySession{
		{name: "system", mode: "system"},
		{name: "migration", mode: "migration"},
		{name: "system erasure marker", mode: "system", erasureSpace: f.sealedA, erasureOperation: uuid.NewString()},
		{name: "team A", mode: "team", team: f.teamA, allowed: f.sharedA},
		{name: "profile A1", mode: "profile", team: f.teamA, profile: f.profileA1, allowed: allowedA1},
		{name: "profile A2", mode: "profile", team: f.teamA, profile: f.profileA2, allowed: strings.Join([]string{f.sharedA, f.privateA2}, ",")},
		{name: "profile A1 injected foreign spaces", mode: "profile", team: f.teamA, profile: f.profileA1,
			allowed: strings.Join([]string{allowedA1, f.privateB1, f.sharedB, f.sealedA, f.archiveA}, ",")},
		{name: "team B", mode: "team", team: f.teamB, allowed: f.sharedB},
		{name: "profile B1", mode: "profile", team: f.teamB, profile: f.profileB1, allowed: strings.Join([]string{f.sharedB, f.privateB1}, ",")},
		{name: "team mode without team", mode: "team"},
		{name: "profile mode without team", mode: "profile", profile: f.profileA1, allowed: allowedA1},
		{name: "unknown mode", mode: ""},
	}
}

func (f spacePolicyFixture) grid(columns map[string]bool) []map[string]any {
	values := map[string][]any{
		"team_id":          {f.teamA, f.teamB},
		"space_generation": {1, 2, 3, 4},
		"owner_profile_id": {f.profileA1, f.profileA2, f.profileB1},
		"status":           {"open", "resolved", "dismissed", "other"},
		"expires_at":       {time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), time.Now().Add(time.Hour).UTC().Format(time.RFC3339)},
	}
	spaces := []any{f.sharedA, f.privateA1, f.privateA2, f.sealedA, f.archiveA, f.retiredA, f.sharedB, f.privateB1, uuid.NewString(), nil}
	keys := []string{}
	for _, key := range []string{"team_id", "space_generation", "owner_profile_id", "status", "expires_at"} {
		if columns[key] {
			keys = append(keys, key)
		}
	}
	spaceColumns := []string{}
	for _, column := range []string{"space_id", "shared_space_id"} {
		if columns[column] {
			spaceColumns = append(spaceColumns, column)
		}
	}
	rows := []map[string]any{{}}
	if len(spaceColumns) > 0 {
		next := []map[string]any{}
		for _, space := range spaces {
			row := map[string]any{}
			for _, column := range spaceColumns {
				row[column] = space
			}
			next = append(next, row)
		}
		rows = next
	}
	for _, key := range keys {
		next := []map[string]any{}
		for _, row := range rows {
			for _, value := range values[key] {
				copied := map[string]any{key: value}
				for k, v := range row {
					copied[k] = v
				}
				next = append(next, copied)
			}
		}
		rows = next
	}
	return rows
}

// combinedSpacePolicyExpression mirrors PostgreSQL's policy combination for one
// command component: permissive expressions are ORed, restrictive expressions
// are ANDed, and a component without permissive policies denies every row.
func combinedSpacePolicyExpression(policies []spacePolicyDefinition, command string, check bool) string {
	var permissive, restrictive []string
	for _, policy := range policies {
		if policy.Command != command && policy.Command != "ALL" {
			continue
		}
		expression := policy.Qual
		if check && policy.Check.Valid {
			expression = policy.Check
		}
		text := "true"
		if expression.Valid {
			text = expression.String
		}
		if policy.Permissive == "PERMISSIVE" {
			permissive = append(permissive, "("+text+")")
		} else {
			restrictive = append(restrictive, "("+text+")")
		}
	}
	if len(permissive) == 0 {
		return "false"
	}
	combined := "(" + strings.Join(permissive, " OR ") + ")"
	for _, expression := range restrictive {
		combined += " AND " + expression
	}
	return combined
}

type spacePolicyComponent struct {
	name    string
	command string
	check   bool
}

var spacePolicyComponents = []spacePolicyComponent{
	{name: "select", command: "SELECT"},
	{name: "insert check", command: "INSERT", check: true},
	{name: "update using", command: "UPDATE"},
	{name: "update check", command: "UPDATE", check: true},
	{name: "delete using", command: "DELETE"},
}

func createSpacePolicyProbeRole(t *testing.T, ctx context.Context, db *sql.DB, prefix string) string {
	t.Helper()
	role := prefix + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	_, err := db.ExecContext(ctx, `CREATE ROLE `+role+` NOSUPERUSER NOBYPASSRLS NOLOGIN;
		GRANT USAGE ON SCHEMA public TO `+role+`;
		GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO `+role+`;
		GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public TO `+role)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = db.ExecContext(cleanupCtx, `DROP OWNED BY `+role+`; DROP ROLE IF EXISTS `+role)
	})
	return role
}

func applySpacePolicySession(ctx context.Context, tx *sql.Tx, role string, session spacePolicySession) error {
	if _, err := tx.ExecContext(ctx, `SET LOCAL ROLE `+role); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `SELECT set_config('app.tx_mode', $1, true), set_config('app.current_team_id', $2, true),
		set_config('app.current_profile_id', $3, true), set_config('app.allowed_space_ids', $4, true),
		set_config('app.private_erasure_space_id', $5, true), set_config('app.private_erasure_operation_id', $6, true)`,
		session.mode, session.team, session.profile, session.allowed, session.erasureSpace, session.erasureOperation)
	return err
}

func tableColumnSet(t *testing.T, ctx context.Context, db *sql.DB, table string) map[string]bool {
	t.Helper()
	rows, err := db.QueryContext(ctx, `SELECT column_name FROM information_schema.columns WHERE table_schema = 'public' AND table_name = $1`, table)
	require.NoError(t, err)
	defer rows.Close()
	columns := map[string]bool{}
	for rows.Next() {
		var column string
		require.NoError(t, rows.Scan(&column))
		columns[column] = true
	}
	require.NoError(t, rows.Err())
	return columns
}

// TestStatementScopedSpacePoliciesPreserveVisibility is an exact oracle for
// migration 20261129020000. For every table whose policies changed, it
// evaluates the combined pre-migration and post-migration policy predicate for
// SELECT, INSERT, UPDATE and DELETE over a grid of synthetic rows and session
// contexts, as a NOBYPASSRLS role so the new memory_spaces subqueries run under
// the caller's RLS. The two predicates must agree on every cell.
func TestStatementScopedSpacePoliciesPreserveVisibility(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()
	db, cleanup := openMigrationSQLDB(t, ctx)
	defer cleanup()
	require.NoError(t, NewLegacyMigratorWithDB(db).RunUpTo(ctx, statementScopedSpacePoliciesPreviousVersion))
	before := loadSpacePolicyDefinitions(t, ctx, db)
	fixture := seedSpacePolicyFixture(t, ctx, db)
	require.NoError(t, NewLegacyMigratorWithDB(db).RunUpTo(ctx, statementScopedSpacePoliciesVersion))
	after := loadSpacePolicyDefinitions(t, ctx, db)

	require.Equal(t, len(before), len(after), "policy count must not change")
	changedTables := map[string]bool{}
	for key, old := range before {
		updated, ok := after[key]
		require.True(t, ok, "policy %s disappeared", key)
		require.Equal(t, old.Command, updated.Command, key)
		require.Equal(t, old.Permissive, updated.Permissive, key)
		require.Equal(t, old.Roles, updated.Roles, key)
		if old.Qual != updated.Qual || old.Check != updated.Check {
			changedTables[old.Table] = true
		}
	}
	require.Len(t, changedTables, 44, "every helper-based policy table must be rewritten")

	tables := make([]string, 0, len(changedTables))
	for table := range changedTables {
		tables = append(tables, table)
	}
	sort.Strings(tables)
	policiesFor := func(definitions map[string]spacePolicyDefinition, table string) []spacePolicyDefinition {
		var result []spacePolicyDefinition
		for _, definition := range definitions {
			if definition.Table == table {
				result = append(result, definition)
			}
		}
		sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
		return result
	}

	// allowHelperRaise accepts one known pre-migration difference: when the
	// helpers are owned by a role subject to RLS, dense_mem_team_shared_space
	// cannot see another team's shared space and raises. The operation is
	// refused either way; the rewritten policy denies the same cell instead of
	// raising (issue #874, approved behavior change).
	run := func(t *testing.T, role string, allowHelperRaise bool) {
		allowedCells, deniedCells, raisedCells := 0, 0, 0
		for _, table := range tables {
			cells := fixture.grid(tableColumnSet(t, ctx, db, table))
			grid, err := json.Marshal(cells)
			require.NoError(t, err)
			oldPolicies, newPolicies := policiesFor(before, table), policiesFor(after, table)
			from := fmt.Sprintf(`FROM (SELECT (jsonb_populate_record(NULL::public.%[1]s, cell.value)).* FROM jsonb_array_elements($1::jsonb) AS cell) AS %[1]s`,
				pq.QuoteIdentifier(table))
			for _, session := range fixture.sessions() {
				tx, err := db.BeginTx(ctx, nil)
				require.NoError(t, err)
				require.NoError(t, applySpacePolicySession(ctx, tx, role, session))
				for _, component := range spacePolicyComponents {
					label := fmt.Sprintf("%s / %s / %s", table, session.name, component.name)
					oldExpression := combinedSpacePolicyExpression(oldPolicies, component.command, component.check)
					newExpression := combinedSpacePolicyExpression(newPolicies, component.command, component.check)
					_, err := tx.ExecContext(ctx, `SAVEPOINT oracle_component`)
					require.NoError(t, err)
					var differing, allowed, total int
					err = tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT count(*) FILTER (WHERE coalesce((%s), false) IS DISTINCT FROM coalesce((%s), false)),
							count(*) FILTER (WHERE coalesce((%[2]s), false)), count(*) %s`, oldExpression, newExpression, from),
						string(grid)).Scan(&differing, &allowed, &total)
					if err != nil {
						require.True(t, allowHelperRaise, "%s: %v", label, err)
						require.ErrorContains(t, err, "team shared memory space is not initialized", label)
						_, err = tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT oracle_component`)
						require.NoError(t, err)
						differing, allowed, total = 0, 0, 0
						for _, cell := range cells {
							single, err := json.Marshal([]map[string]any{cell})
							require.NoError(t, err)
							var newAllowed bool
							require.NoError(t, tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT coalesce((%s), false) %s`, newExpression, from),
								string(single)).Scan(&newAllowed), label)
							_, err = tx.ExecContext(ctx, `SAVEPOINT oracle_cell`)
							require.NoError(t, err)
							var oldAllowed bool
							oldErr := tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT coalesce((%s), false) %s`, oldExpression, from),
								string(single)).Scan(&oldAllowed)
							if oldErr != nil {
								require.ErrorContains(t, oldErr, "team shared memory space is not initialized", label)
								_, err = tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT oracle_cell`)
								require.NoError(t, err)
								require.False(t, newAllowed, "%s: a cell the old helper refused must stay denied: %v", label, cell)
								raisedCells++
							} else if oldAllowed != newAllowed {
								differing++
							}
							if newAllowed {
								allowed++
							}
							total++
						}
					}
					require.Zero(t, differing, "%s: old and new policies disagree", label)
					allowedCells += allowed
					deniedCells += total - allowed
				}
				require.NoError(t, tx.Rollback())
			}
		}
		require.Positive(t, allowedCells, "the grid must exercise allowed rows")
		require.Positive(t, deniedCells, "the grid must exercise denied rows")
		if allowHelperRaise {
			t.Logf("cells refused by a raising pre-migration helper: %d", raisedCells)
		}
	}

	t.Run("helpers owned by migration role", func(t *testing.T) {
		run(t, createSpacePolicyProbeRole(t, ctx, db, "space_policy_probe"), false)
	})
	t.Run("helpers owned by NOSUPERUSER role", func(t *testing.T) {
		owner := createSpacePolicyProbeRole(t, ctx, db, "space_policy_owner")
		for _, helper := range statementScopedSpaceHelpers {
			_, err := db.ExecContext(ctx, `ALTER FUNCTION `+helper+` OWNER TO `+owner)
			require.NoError(t, err)
		}
		run(t, createSpacePolicyProbeRole(t, ctx, db, "space_policy_probe"), true)
	})
	assertRLSDenialDiagnostics(t, ctx, db, createSpacePolicyProbeRole(t, ctx, db, "space_denial_probe"), fixture)
}

func TestStatementScopedSpacePoliciesDownRestoresCatalog(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	db, cleanup := openMigrationSQLDB(t, ctx)
	defer cleanup()
	require.NoError(t, NewLegacyMigratorWithDB(db).RunUpTo(ctx, statementScopedSpacePoliciesPreviousVersion))
	before := loadSpacePolicyDefinitions(t, ctx, db)
	require.NoError(t, NewLegacyMigratorWithDB(db).RunUpTo(ctx, statementScopedSpacePoliciesVersion))
	var remaining int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM pg_policies WHERE schemaname = 'public'
		AND policyname <> 'private_memory_generation_rebase'
		AND concat(qual, ' ', with_check) ~ 'dense_mem_(team_shared_space|active_space_generation|team_shared_generation)\('`).Scan(&remaining))
	require.Zero(t, remaining)
	require.NoError(t, runtimeMigrationDownTo(ctx, db, statementScopedSpacePoliciesPreviousVersion))
	require.Equal(t, before, loadSpacePolicyDefinitions(t, ctx, db))

	_, err := db.ExecContext(ctx, `ALTER POLICY topic_shared ON topic_maintenance_teams USING (false)`)
	require.NoError(t, err)
	require.ErrorContains(t, NewLegacyMigratorWithDB(db).RunUpTo(ctx, statementScopedSpacePoliciesVersion), "unexpected policy definitions")
}

// TestStatementScopedSpacePoliciesConcurrentGenerationBump verifies that the
// once-per-statement space lookup follows statement snapshots: a READ COMMITTED
// reader stops seeing a row as soon as a concurrent generation bump commits,
// while a REPEATABLE READ reader keeps its snapshot.
func TestStatementScopedSpacePoliciesConcurrentGenerationBump(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	db, cleanup := openMigrationSQLDB(t, ctx)
	defer cleanup()
	require.NoError(t, NewLegacyMigratorWithDB(db).RunUpTo(ctx, statementScopedSpacePoliciesVersion))
	fixture := seedSpacePolicyFixture(t, ctx, db)
	require.NoError(t, execMigrationFixtureTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO topic_maintenance_teams (team_id, shared_space_id, space_generation) VALUES ($1::uuid, $2::uuid, 2)`,
			fixture.teamA, fixture.sharedA)
		return err
	}))
	role := createSpacePolicyProbeRole(t, ctx, db, "space_policy_probe")
	session := spacePolicySession{name: "team A", mode: "team", team: fixture.teamA, allowed: fixture.sharedA}
	visible := func(tx *sql.Tx) int {
		var count int
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM topic_maintenance_teams WHERE team_id = $1::uuid`, fixture.teamA).Scan(&count))
		return count
	}
	readCommitted, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	require.NoError(t, err)
	defer readCommitted.Rollback()
	require.NoError(t, applySpacePolicySession(ctx, readCommitted, role, session))
	repeatableRead, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	require.NoError(t, err)
	defer repeatableRead.Rollback()
	require.NoError(t, applySpacePolicySession(ctx, repeatableRead, role, session))
	require.Equal(t, 1, visible(readCommitted))
	require.Equal(t, 1, visible(repeatableRead))

	require.NoError(t, execMigrationFixtureTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE memory_spaces SET generation = generation + 1 WHERE id = $1::uuid`, fixture.sharedA)
		return err
	}))
	require.Zero(t, visible(readCommitted), "a committed generation bump must hide stale rows from the next statement")
	require.Equal(t, 1, visible(repeatableRead), "a repeatable-read snapshot must keep its generation")
}

// assertRLSDenialDiagnostics runs one adverse cell, a profile-mode insert of
// another owner's Remember attempt as a NOBYPASSRLS role, through GORM and the
// real root logger at INFO, and checks the structured denial fields.
func assertRLSDenialDiagnostics(t *testing.T, ctx context.Context, db *sql.DB, role string, fixture spacePolicyFixture) {
	t.Helper()
	var console strings.Builder
	root := observability.NewConsoleWithProtector(slog.LevelInfo, observability.NewCredentialProtector(), &console)
	sink := &recordingPostgresLogSink{}
	require.NoError(t, root.AttachSink(sink))
	gdb, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: db}), &gorm.Config{Logger: newGORMLoggerWithRoot(root, time.Minute)})
	require.NoError(t, err)
	var generation int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT generation FROM memory_spaces WHERE id = $1::uuid`, fixture.privateA2).Scan(&generation))
	spaceCtx := requestctx.WithAllowedSpaces(ctx, []domain.MemorySpaceAccess{{ID: uuid.MustParse(fixture.sharedA)}, {ID: uuid.MustParse(fixture.privateA1)}})
	err = NewRLS().WithTeamProfileTx(spaceCtx, gdb, fixture.teamA, fixture.profileA1, func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL ROLE " + role).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO remember_attempts (team_id, attempt_id, owner_profile_id, space_id, space_generation, idempotency_key,
			request_hash, contract_version, submission_kind, outcome)
			VALUES (?::uuid, ?::uuid, ?::uuid, ?::uuid, ?, ?, 'denial-hash', ?, 'remember', 'failed')`,
			fixture.teamA, uuid.NewString(), fixture.profileA2, fixture.privateA2, generation, "denial-"+uuid.NewString(), domain.ContractVersion).Error
	})
	require.Error(t, err, "profile A1 must not write a Remember attempt owned by A2")
	var denial *observability.LogRecord
	for index := range sink.records {
		if sink.records[index].Message == "postgres query" && sink.records[index].Attrs["db_sqlstate"] != nil {
			denial = &sink.records[index]
		}
	}
	require.NotNil(t, denial, "the denial must be persisted with its SQLSTATE")
	require.Equal(t, "ERROR", denial.Severity)
	require.Contains(t, []any{"42501", "P0001"}, denial.Attrs["db_sqlstate"])
	require.Equal(t, "remember_attempts", denial.Attrs["table"])
	require.Equal(t, fixture.teamA, denial.Attrs["team_id"])
	require.EqualValues(t, 2, denial.Attrs["allowed_space_count"])
	require.Contains(t, console.String(), `"db_sqlstate":"`)
}
