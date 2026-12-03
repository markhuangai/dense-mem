//go:build integration

// Package pgplan captures bound PostgreSQL plans from disposable integration fixtures.
package pgplan

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var CacheModes = []string{"force_custom_plan", "force_generic_plan"}

type Statement struct {
	SQL  string
	Args []any
}

type Recorder struct {
	logger.Interface
	Statements []Statement
}

func NewRecorder() *Recorder {
	return &Recorder{Interface: logger.Discard}
}

func (r *Recorder) ParamsFilter(_ context.Context, query string, args ...any) (string, []any) {
	r.Statements = append(r.Statements, Statement{SQL: query, Args: slices.Clone(args)})
	return query, nil
}

func (*Recorder) Trace(_ context.Context, _ time.Time, statement func() (string, int64), _ error) {
	statement()
}

func (r *Recorder) One(t *testing.T, fragment string) Statement {
	t.Helper()
	var matches []Statement
	for _, statement := range r.Statements {
		if strings.Contains(statement.SQL, fragment) {
			matches = append(matches, statement)
		}
	}
	require.Len(t, matches, 1, "SQL statements matching %s", fragment)
	return matches[0]
}

func Configure(t *testing.T, tx *gorm.DB, bypass bool, cacheMode string) {
	t.Helper()
	var actual bool
	require.NoError(t, tx.Raw("SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user").Scan(&actual).Error)
	require.Equal(t, bypass, actual)
	require.NoError(t, tx.Exec("SELECT set_config('plan_cache_mode', ?, true)", cacheMode).Error)
}

func Environment(t *testing.T, db *gorm.DB) {
	t.Helper()
	var version int
	var vector string
	require.NoError(t, db.Raw("SELECT current_setting('server_version_num')::int, extversion FROM pg_extension WHERE extname = 'vector'").Row().Scan(&version, &vector))
	require.Equal(t, 18, version/10000)
	require.Equal(t, "0.8.2", vector)
	t.Logf("pg18_fixture postgres=%d pgvector=%s", version, vector)
	type operator struct {
		Name      string
		Leakproof bool
	}
	var operators []operator
	require.NoError(t, db.Raw(`SELECT proname AS name, proleakproof AS leakproof FROM pg_proc
		WHERE oid IN ('pg_catalog.ts_match_vq(tsvector,tsquery)'::regprocedure, 'pg_catalog.arrayoverlap(anyarray,anyarray)'::regprocedure)
		ORDER BY proname`).Scan(&operators).Error)
	require.Len(t, operators, 2)
	for _, op := range operators {
		t.Logf("pg18_operator name=%s leakproof=%t", op.Name, op.Leakproof)
	}
}

type Result struct {
	Plan          json.RawMessage `json:"Plan"`
	ExecutionTime float64         `json:"Execution Time"`
}

func Explain(t *testing.T, tx *gorm.DB, statement Statement, repetitions int) []Result {
	t.Helper()
	pool, ctx := tx.Statement.ConnPool, tx.Statement.Context
	const name = "dense_mem_access_path_fixture"
	_, err := pool.ExecContext(ctx, "PREPARE "+name+" AS "+statement.SQL)
	require.NoError(t, err)
	defer func() {
		_, err := pool.ExecContext(ctx, "DEALLOCATE "+name)
		require.NoError(t, err)
	}()
	args := make([]string, 0, len(statement.Args))
	for _, arg := range statement.Args {
		args = append(args, fixtureLiteral(t, arg))
	}
	query := "EXPLAIN (ANALYZE, VERBOSE, BUFFERS, FORMAT JSON) EXECUTE " + name
	if len(args) > 0 {
		query += "(" + strings.Join(args, ",") + ")"
	}
	results := make([]Result, 0, repetitions)
	for range repetitions {
		var raw []byte
		require.NoError(t, pool.QueryRowContext(ctx, query).Scan(&raw))
		var plans []Result
		require.NoError(t, json.Unmarshal(raw, &plans))
		require.Len(t, plans, 1)
		require.NotEmpty(t, plans[0].Plan)
		results = append(results, plans[0])
	}
	return results
}

// EXECUTE accepts SQL literals for PREPARE parameters. All values here come from synthetic fixtures.
func fixtureLiteral(t *testing.T, value any) string {
	t.Helper()
	if valuer, ok := value.(driver.Valuer); ok {
		var err error
		value, err = valuer.Value()
		require.NoError(t, err)
	}
	switch value := value.(type) {
	case nil:
		return "NULL"
	case string:
		return pq.QuoteLiteral(value)
	case int:
		return strconv.Itoa(value)
	case int64:
		return strconv.FormatInt(value, 10)
	case *time.Time:
		if value == nil {
			return "NULL"
		}
		return pq.QuoteLiteral(value.Format(time.RFC3339Nano))
	case time.Time:
		return pq.QuoteLiteral(value.Format(time.RFC3339Nano))
	default:
		t.Fatalf("unexpected plan fixture parameter %T", value)
		return ""
	}
}

func Log(t *testing.T, label string, result Result) {
	t.Helper()
	// Emit each plan line independently so the database runner can stream large plans.
	t.Logf("pg18_plan %s execution_ms=%g", label, result.ExecutionTime)
	for _, line := range strings.Split(string(result.Plan), "\n") {
		t.Logf("pg18_plan %s %s", label, line)
	}
}

func CompareOrder(t *testing.T, label string, exact, candidate []string) {
	t.Helper()
	overlap := 0
	for _, id := range candidate {
		if slices.Contains(exact, id) {
			overlap++
		}
	}
	t.Logf("pg18_shortlist %s overlap=%d/%d order_equal=%t observed_count=%d", label, overlap, len(exact), slices.Equal(exact, candidate), len(candidate))
}

func LogRelationSize(t *testing.T, db *gorm.DB, relation string) {
	t.Helper()
	var bytes int64
	require.NoError(t, db.Raw("SELECT pg_relation_size(?::regclass)", relation).Scan(&bytes).Error)
	t.Logf("pg18_relation %s bytes=%d", relation, bytes)
}
