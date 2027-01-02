//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	operationscontract "github.com/markhuangai/dense-mem/internal/operations/contract"
)

const operationLogInvocationColumnIndex = "operation_logs_team_invocation_id_timestamp_idx"

func TestOperationLogRepositoryInvocationLookupUsesIdentityIndex(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx := context.Background()
	teamID, otherTeamID, profileID, otherProfileID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	invocationID := uuid.NewString()
	otherInvocationID := uuid.NewString()
	const retainedRows = 1_000_000
	// Keep the current UTC partition dense even when this test runs just after
	// midnight, when a small sequential scan would otherwise be cheaper.
	anchor := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)

	require.NoError(t, rls.WithSystemTx(ctx, appDB, func(tx *gorm.DB) error {
		return tx.Exec(`
			INSERT INTO operation_logs (
				timestamp, severity, severity_rank, message, source, team_id, profile_id, attrs
			)
			SELECT
				$5::timestamptz - (series * interval '1 second'), 'INFO', 20, 'retained operation log', 'test', $1::uuid, $2::uuid,
				CASE WHEN series <= 3
				     THEN jsonb_build_object('invocation_id', $3::text)
				     ELSE '{}'::jsonb
				END
			FROM generate_series(1, $4::int) AS series
		`, teamID, profileID, invocationID, retainedRows, anchor).Error
	}))
	require.NoError(t, rls.WithSystemTx(ctx, appDB, func(tx *gorm.DB) error {
		return tx.Exec(`
			INSERT INTO operation_logs (
				timestamp, severity, severity_rank, message, source, team_id, profile_id, attrs
			) VALUES
				($7::timestamptz, 'INFO', 20, 'other team invocation', 'test', $1::uuid, $2::uuid, jsonb_build_object('invocation_id', $4::text)),
				($7::timestamptz, 'INFO', 20, 'same team other profile', 'test', $3::uuid, $5::uuid, jsonb_build_object('invocation_id', $4::text)),
				($7::timestamptz, 'INFO', 20, 'same team other invocation', 'test', $3::uuid, $2::uuid, jsonb_build_object('invocation_id', $6::text))
		`, otherTeamID, profileID, teamID, invocationID, otherProfileID, otherInvocationID, anchor).Error
	}))

	repo := NewOperationLogRepository(appDB, rls)
	page, err := repo.List(ctx, domain.OperationLogFilter{
		TeamID:       &teamID,
		InvocationID: invocationID,
		Limit:        2,
		Offset:       1,
	})
	require.NoError(t, err)
	require.EqualValues(t, 4, page.Total)
	require.Len(t, page.Items, 2)
	for _, item := range page.Items {
		require.NotNil(t, item.TeamID)
		require.Equal(t, teamID, *item.TeamID)
		require.Equal(t, invocationID, item.Attrs["invocation_id"])
	}

	adminSQL, err := adminDB.DB()
	require.NoError(t, err)
	appSQL, err := appDB.DB()
	require.NoError(t, err)
	_, err = adminSQL.ExecContext(ctx, `VACUUM ANALYZE operation_logs`)
	require.NoError(t, err)
	require.NoError(t, dropOperationLogInvocationIndex(ctx, adminSQL))
	for _, countQuery := range []bool{false, true} {
		for _, planCacheMode := range []string{"force_custom_plan", "force_generic_plan"} {
			for _, scale := range []int{100_000, retainedRows} {
				plan := explainOperationLogInvocationLookup(t, ctx, appSQL, teamID, invocationID, anchor.Add(-time.Duration(scale)*time.Second), planCacheMode, countQuery)
				require.NotContains(t, plan.indexConditions, operationLogInvocationColumnIndex, "count=%t mode=%s scale=%d", countQuery, planCacheMode, scale)
				require.Greater(t, plan.rowsRemoved, float64(scale/2), "count=%t mode=%s scale=%d: %+v", countQuery, planCacheMode, scale, plan)
			}
		}
	}

	require.NoError(t, createOperationLogInvocationIndex(ctx, adminSQL))
	for _, countQuery := range []bool{false, true} {
		for _, planCacheMode := range []string{"force_custom_plan", "force_generic_plan"} {
			for _, scale := range []int{100_000, retainedRows} {
				plan := explainOperationLogInvocationLookup(t, ctx, appSQL, teamID, invocationID, anchor.Add(-time.Duration(scale)*time.Second), planCacheMode, countQuery)
				condition := plan.indexConditions[operationLogInvocationColumnIndex]
				require.Contains(t, condition, "team_id =", "count=%t mode=%s scale=%d", countQuery, planCacheMode, scale)
				require.Contains(t, condition, "invocation_id =", "count=%t mode=%s scale=%d", countQuery, planCacheMode, scale)
				require.Less(t, plan.rowsRemoved, float64(10), "count=%t mode=%s scale=%d: %+v", countQuery, planCacheMode, scale, plan)
			}
		}
	}
}

type operationLogExplainPlan struct {
	relations       []string
	indexConditions map[string]string
	indexOnly       bool
	rowsRemoved     float64
}

func explainOperationLogInvocationLookup(t *testing.T, ctx context.Context, db *sql.DB, teamID uuid.UUID, invocationID string, from time.Time, planCacheMode string, countQuery bool) operationLogExplainPlan {
	t.Helper()
	return explainOperationLogFilter(t, ctx, db, domain.OperationLogFilter{
		TeamID:       &teamID,
		InvocationID: invocationID,
		From:         &from,
		Limit:        100,
	}, planCacheMode, countQuery)
}

func explainOperationLogFilter(t *testing.T, ctx context.Context, db *sql.DB, filter domain.OperationLogFilter, planCacheMode string, countQuery bool) operationLogExplainPlan {
	t.Helper()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer tx.Rollback()

	filter = operationscontract.NormalizeOperationLogFilter(filter)
	where, args := buildOperationLogWhere(filter)
	query := operationLogCountQuery + where
	if !countQuery {
		query = operationLogPageQuery(where, filter, len(args))
		args = append(args, filter.Limit, filter.Offset)
	}
	const statementName = "operation_log_filtered"
	_, err = tx.ExecContext(ctx, `SELECT set_config('app.tx_mode', 'system', true), set_config('plan_cache_mode', $1, true)`, planCacheMode)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `PREPARE `+statementName+` AS `+query)
	require.NoError(t, err)
	defer func() { _, _ = tx.ExecContext(ctx, `DEALLOCATE `+statementName) }()

	var values []string
	for _, arg := range args {
		switch value := arg.(type) {
		case string:
			values = append(values, pq.QuoteLiteral(value))
		case time.Time:
			values = append(values, pq.QuoteLiteral(value.UTC().Format(time.RFC3339Nano)))
		case int:
			values = append(values, strconv.Itoa(value))
		default:
			t.Fatalf("unexpected operation log fixture parameter type %T", arg)
		}
	}
	explain := `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE ` + statementName
	if len(values) > 0 {
		explain += `(` + strings.Join(values, ", ") + `)`
	}
	var raw []byte
	require.NoError(t, tx.QueryRowContext(ctx, explain).Scan(&raw))
	var documents []map[string]any
	require.NoError(t, json.Unmarshal(raw, &documents))
	rows, err := tx.QueryContext(ctx, `SELECT child.relname, parent.relname FROM pg_inherits
		JOIN pg_class child ON child.oid=inhrelid JOIN pg_class parent ON parent.oid=inhparent
		WHERE parent.relkind='I'`)
	require.NoError(t, err)
	parentIndexes := make(map[string]string)
	for rows.Next() {
		var child, parent string
		require.NoError(t, rows.Scan(&child, &parent))
		parentIndexes[child] = parent
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	result := operationLogExplainPlan{indexConditions: make(map[string]string)}
	var visit func(map[string]any)
	visit = func(node map[string]any) {
		if name, ok := node["Relation Name"].(string); ok {
			result.relations = append(result.relations, name)
		}
		if node["Node Type"] == "Index Only Scan" {
			result.indexOnly = true
		}
		if name, ok := node["Index Name"].(string); ok {
			if parent, ok := parentIndexes[name]; ok {
				name = parent
			}
			condition, _ := node["Index Cond"].(string)
			if previous, exists := result.indexConditions[name]; !exists || condition != "" {
				result.indexConditions[name] = strings.TrimSpace(previous + " " + condition)
			}
		}
		if removed, ok := node["Rows Removed by Filter"].(float64); ok {
			loops, _ := node["Actual Loops"].(float64)
			result.rowsRemoved += removed * loops
		}
		if plans, ok := node["Plans"].([]any); ok {
			for _, child := range plans {
				if childNode, ok := child.(map[string]any); ok {
					visit(childNode)
				}
			}
		}
	}
	visit(documents[0]["Plan"].(map[string]any))
	return result
}

func TestOperationLogRepositoryDynamicFiltersUseIndexes(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx := t.Context()
	now := time.Now().UTC()
	teamA, teamB := uuid.New(), uuid.New()
	const retainedRows = 32_768
	require.NoError(t, rls.WithSystemTx(ctx, appDB, func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO operation_logs (timestamp,severity,severity_rank,message,source,team_id,attrs)
			SELECT ?::timestamptz-series*interval '1 second',
				(ARRAY['TRACE','DEBUG','INFO','WARN'])[(series % 4)+1], (series % 4)*10,
				'retained event ' || series % 128, 'fixture',
				('00000000-0000-4000-8000-' || lpad((series % 1024)::text,12,'0'))::uuid,
				jsonb_build_object('detail',repeat(md5(series::text),16)) ||
				CASE WHEN series % 32 = 0 THEN jsonb_build_object('reference_type','other','reference_id',series::text)
				     ELSE '{}'::jsonb END
			FROM generate_series(1,?) AS series`, now, retainedRows).Error
	}))
	repo := NewOperationLogRepository(appDB, rls)
	require.NoError(t, repo.AppendBatch(ctx, []domain.OperationLog{
		{Timestamp: now, TeamID: &teamA, Severity: "ERROR", SeverityRank: 40, Message: "selected event", Error: "Café %_ failure", CorrelationID: "selected-correlation",
			Attrs: map[string]any{"invocation_id": "selected-invocation", "reference_type": "equivalence_run", "reference_id": "selected-ref"}},
		{Timestamp: now.Add(time.Second), TeamID: &teamA, Severity: "WARN", SeverityRank: 30, Message: "other event",
			Attrs: map[string]any{"invocation_id": "selected-invocation"}},
		{Timestamp: now.Add(2 * time.Second), TeamID: &teamA, Severity: "INFO", SeverityRank: 20, Message: "other event",
			Attrs: map[string]any{"invocation_id": "other-invocation"}},
		{Timestamp: now.Add(3 * time.Second), TeamID: &teamB, Severity: "INFO", SeverityRank: 20, Message: "other event",
			Attrs: map[string]any{"invocation_id": "selected-invocation", "reference_type": "other", "reference_id": "selected-ref"}},
		{Timestamp: now, Severity: "INFO", SeverityRank: 20, Message: "tied event", CorrelationID: "selected-correlation"},
	}))
	adminSQL, err := adminDB.DB()
	require.NoError(t, err)
	_, err = adminSQL.ExecContext(ctx, `VACUUM ANALYZE operation_logs`)
	require.NoError(t, err)
	appSQL, err := appDB.DB()
	require.NoError(t, err)

	for _, test := range []struct {
		name, index string
		filter      domain.OperationLogFilter
		total       int64
		selective   []string
	}{
		{"unfiltered", "idx_operation_logs_timestamp", domain.OperationLogFilter{Limit: 10}, retainedRows + 5, nil},
		{"team", "idx_operation_logs_team_timestamp", domain.OperationLogFilter{TeamID: &teamA}, 3, []string{"team_id ="}},
		{"invocation", operationLogInvocationColumnIndex, domain.OperationLogFilter{TeamID: &teamA, InvocationID: "selected-invocation", From: &now}, 2, []string{"team_id =", "invocation_id ="}},
		{"event", "operation_logs_event_timestamp_idx", domain.OperationLogFilter{Event: "selected event"}, 1, []string{"message"}},
		{"correlation", "operation_logs_correlation_timestamp_idx", domain.OperationLogFilter{CorrelationID: "selected-correlation"}, 2, []string{"correlation_id ="}},
		{"reference", "operation_logs_reference_columns_timestamp_idx", domain.OperationLogFilter{ReferenceType: "equivalence_run", ReferenceID: "selected-ref"}, 1, []string{"reference_type =", "reference_id ="}},
		{"severity", "idx_operation_logs_severity_value_timestamp", domain.OperationLogFilter{Severity: "ERROR"}, 1, []string{"severity"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			page, err := repo.List(ctx, test.filter)
			require.NoError(t, err)
			require.Equal(t, test.total, page.Total)
			require.Len(t, page.Items, min(int(test.total), operationscontract.NormalizeOperationLogFilter(test.filter).Limit))
			if test.filter.TeamID != nil {
				for _, item := range page.Items {
					require.Equal(t, test.filter.TeamID, item.TeamID)
				}
			}
			for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
				for _, count := range []bool{false, true} {
					plan := explainOperationLogFilter(t, ctx, appSQL, test.filter, mode, count)
					if test.name == "unfiltered" {
						if count {
							require.True(t, plan.indexOnly, "%s: %+v", mode, plan)
						} else {
							require.Contains(t, plan.indexConditions, test.index, mode)
						}
						require.Zero(t, plan.rowsRemoved, mode)
					} else {
						for _, predicate := range test.selective {
							require.Contains(t, plan.indexConditions[test.index], predicate, "%s count=%t: %+v", mode, count, plan)
						}
						require.Less(t, plan.rowsRemoved, float64(10), "%s count=%t", mode, count)
					}
				}
			}
		})
	}
	longCorrelation := strings.Repeat("long-id-", 30)
	require.NoError(t, repo.AppendBatch(ctx, []domain.OperationLog{{Timestamp: now, Severity: "INFO", Message: "long correlation", CorrelationID: longCorrelation}}))
	for _, tc := range []struct {
		term  string
		team  *uuid.UUID
		total int64
	}{
		{" CAfé %_ ", &teamA, 1}, {"%_", &teamB, 0}, {"_ failure", &teamA, 1}, {"%_", &teamA, 1}, {"OTHER Ev", &teamA, 2}, {"other ev", &teamB, 1}, {"selected-ref", &teamA, 0},
	} {
		page, err := repo.List(ctx, domain.OperationLogFilter{Message: tc.term, TeamID: tc.team, Limit: 1})
		require.NoError(t, err)
		require.Equal(t, tc.total, page.Total, tc.term)
		require.Len(t, page.Items, int(min(tc.total, 1)))
	}
	old := now.Truncate(24 * time.Hour).Add(-12 * time.Hour)
	start, end := old.Add(-time.Second), old.Add(time.Second)
	marker := strings.Repeat("界", 128)
	const shared = "keyword-multiple-owners"
	const literal = `Key\word%_`
	require.NoError(t, repo.AppendBatch(ctx, []domain.OperationLog{
		{Timestamp: old, Message: literal, Severity: "INFO", TeamID: &teamA, CorrelationID: shared},
		{Timestamp: old, Message: "different", Error: literal, Severity: "ERROR", TeamID: &teamB, CorrelationID: shared},
		{Timestamp: old, Message: literal, Error: marker, Severity: "WARN", CorrelationID: shared},
	}))
	scope := domain.OperationLogFilter{Message: `Y\WorD%_`, CorrelationID: shared, From: &start, To: &end, Limit: 1}
	for _, tc := range []struct {
		team  *uuid.UUID
		total int64
	}{{nil, 3}, {&teamA, 1}, {&teamB, 1}} {
		q := scope
		q.TeamID = tc.team
		page, err := repo.List(ctx, q)
		require.NoError(t, err)
		require.Equal(t, tc.total, page.Total)
		require.Len(t, page.Items, 1)
	}
	for _, count := range []bool{true, false} {
		plan := explainOperationLogFilter(t, ctx, appSQL, scope, "force_custom_plan", count)
		require.Len(t, plan.relations, 1, "bounded search should only touch the selected partition")
	}
	scope.Event = literal
	scope.Message = marker
	cancelled, stop := context.WithCancel(ctx)
	stop()
	_, err = repo.List(cancelled, scope)
	require.ErrorIs(t, err, context.Canceled)
	system, err := repo.List(ctx, scope)
	require.NoError(t, err)
	require.Len(t, system.Items, 1)
	require.Nil(t, system.Items[0].TeamID)
	scope.Message = "  "
	scope.Offset = 3
	empty, err := repo.List(ctx, scope)
	require.NoError(t, err)
	require.Empty(t, empty.Items)
	require.EqualValues(t, 2, empty.Total)
	longPage, err := repo.List(ctx, domain.OperationLogFilter{CorrelationID: longCorrelation})
	require.NoError(t, err)
	require.EqualValues(t, 1, longPage.Total)
	require.Equal(t, "long correlation", longPage.Items[0].Message)
	emptyPage, err := repo.List(ctx, domain.OperationLogFilter{CorrelationID: "missing-correlation"})
	require.NoError(t, err)
	require.Zero(t, emptyPage.Total)
	tiedFirst, err := repo.List(ctx, domain.OperationLogFilter{CorrelationID: "selected-correlation", Limit: 1})
	require.NoError(t, err)
	tiedSecond, err := repo.List(ctx, domain.OperationLogFilter{CorrelationID: "selected-correlation", Limit: 1, Offset: 1})
	require.NoError(t, err)
	require.Len(t, tiedFirst.Items, 1)
	require.Len(t, tiedSecond.Items, 1)
	require.Equal(t, tiedFirst.Items[0].Timestamp, tiedSecond.Items[0].Timestamp)
	require.Greater(t, tiedFirst.Items[0].ID.String(), tiedSecond.Items[0].ID.String())
	for _, filter := range []domain.OperationLogFilter{
		{CorrelationID: longCorrelation},
		{CorrelationID: "missing-correlation"},
	} {
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			for _, count := range []bool{false, true} {
				plan := explainOperationLogFilter(t, ctx, appSQL, filter, mode, count)
				t.Logf("correlation length=%d mode=%s count=%t plan=%+v", len(filter.CorrelationID), mode, count, plan)
				if filter.CorrelationID == "missing-correlation" {
					require.Contains(t, plan.indexConditions["operation_logs_correlation_timestamp_idx"], "correlation_id =")
				}
			}
		}
	}
}

func dropOperationLogInvocationIndex(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, "DROP INDEX "+operationLogInvocationColumnIndex)
	return err
}

func createOperationLogInvocationIndex(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `
		CREATE INDEX `+operationLogInvocationColumnIndex+`
		    ON operation_logs(team_id, invocation_id, timestamp DESC, id DESC)
		    WHERE invocation_id IS NOT NULL
	`)
	return err
}

// TestOperationLogRepositoryAppendBatchSingleStatementPreservesRows writes a
// 100-row batch in one statement and reads every column back, including NULL
// identities, a 16 KiB attribute value and the projection columns derived
// from attributes. The same insert outside system mode is rejected.
func TestOperationLogRepositoryAppendBatchSingleStatementPreservesRows(t *testing.T) {
	_, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	repo := NewOperationLogRepository(appDB, rls)
	teamID, profileID := uuid.New(), uuid.New()
	base := time.Date(2026, 11, 29, 12, 0, 0, 123456000, time.UTC)
	large := strings.Repeat("é\"\\", 16*1024/4)
	entries := make([]domain.OperationLog, 100)
	for index := range entries {
		entry := domain.OperationLog{ID: uuid.New(), Timestamp: base.Add(time.Duration(index) * time.Millisecond), Severity: "WARN", SeverityRank: 30,
			Message: "batch row " + strconv.Itoa(index), Source: "batch", CorrelationID: "corr-" + strconv.Itoa(index),
			Attrs: map[string]any{"reference_type": "equivalence_run", "reference_id": "ref-" + strconv.Itoa(index), "invocation_id": "inv-" + strconv.Itoa(index)}}
		if index%2 == 0 {
			entry.TeamID, entry.ProfileID = &teamID, &profileID
		}
		if index == 7 {
			entry.Error, entry.Attrs["payload"] = "boom", large
		}
		entries[index] = entry
	}
	// A retried event inside the same batch is written once.
	require.NoError(t, repo.AppendBatch(ctx, append(entries, entries[3])))
	require.NoError(t, repo.AppendBatch(ctx, entries[:10]))

	type stored struct {
		ID, Severity, Message, Source, CorrelationID, Error, Attrs  string
		SeverityRank                                                int
		Timestamp                                                   time.Time
		TeamID, ProfileID, InvocationID, ReferenceType, ReferenceID *string
	}
	var rows []stored
	require.NoError(t, rls.WithSystemTx(ctx, appDB, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT id::text AS id,severity,message,source,correlation_id,error,attrs::text AS attrs,severity_rank,timestamp,
			team_id::text AS team_id,profile_id::text AS profile_id,invocation_id,reference_type,reference_id
			FROM operation_logs WHERE source='batch' ORDER BY timestamp`).Scan(&rows).Error
	}))
	require.Len(t, rows, len(entries))
	for index, row := range rows {
		entry := entries[index]
		require.Equal(t, entry.ID.String(), row.ID)
		require.True(t, entry.Timestamp.Equal(row.Timestamp), index)
		require.Equal(t, "WARN", row.Severity)
		require.Equal(t, 30, row.SeverityRank)
		require.Equal(t, entry.Message, row.Message)
		require.Equal(t, entry.CorrelationID, row.CorrelationID)
		require.Equal(t, entry.Error, row.Error)
		if index%2 == 0 {
			require.Equal(t, teamID.String(), *row.TeamID)
			require.Equal(t, profileID.String(), *row.ProfileID)
		} else {
			require.Nil(t, row.TeamID)
			require.Nil(t, row.ProfileID)
		}
		var attrs map[string]any
		require.NoError(t, json.Unmarshal([]byte(row.Attrs), &attrs))
		require.Equal(t, entry.Attrs["reference_id"], attrs["reference_id"])
		require.Equal(t, "equivalence_run", *row.ReferenceType)
		require.Equal(t, entry.Attrs["reference_id"], *row.ReferenceID)
		require.Equal(t, entry.Attrs["invocation_id"], *row.InvocationID)
		if index == 7 {
			require.Equal(t, large, attrs["payload"])
		}
	}

	err := rls.WithTeamTx(ctx, appDB, teamID.String(), func(tx *gorm.DB) error {
		return (&OperationLogRepositoryImpl{db: tx, rls: passthroughRLS{}}).AppendBatch(ctx, []domain.OperationLog{{
			ID: uuid.New(), Timestamp: base, Severity: "INFO", Message: "team-mode write", Source: "batch",
		}})
	})
	require.Error(t, err, "operation logs are written only in system mode")
}
