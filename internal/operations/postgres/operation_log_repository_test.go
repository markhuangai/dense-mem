package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	operationscontract "github.com/markhuangai/dense-mem/internal/operations/contract"
)

func TestScanOperationLogRejectsMalformedAttrsJSON(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()

	rows := sqlmock.NewRows([]string{
		"id",
		"timestamp",
		"severity",
		"severity_rank",
		"message",
		"source",
		"team_id",
		"profile_id",
		"correlation_id",
		"error",
		"attrs",
	}).AddRow(
		uuid.New().String(),
		time.Date(2026, 6, 14, 12, 0, 0, 0, time.UTC),
		"INFO",
		20,
		"message",
		"source",
		nil,
		nil,
		"corr-1",
		"",
		[]byte("{bad-json"),
	)
	mock.ExpectQuery("SELECT").WillReturnRows(rows)

	sqlRows, err := db.QueryContext(context.Background(), "SELECT")
	require.NoError(t, err)
	defer sqlRows.Close()
	require.True(t, sqlRows.Next())

	_, err = scanOperationLog(sqlRows)
	require.ErrorContains(t, err, "invalid operation_logs.attrs JSON")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestScanOperationLogRejectsMalformedID(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()

	rows := sqlmock.NewRows([]string{
		"id",
		"timestamp",
		"severity",
		"severity_rank",
		"message",
		"source",
		"team_id",
		"profile_id",
		"correlation_id",
		"error",
		"attrs",
	}).AddRow(
		"not-a-uuid",
		time.Date(2026, 6, 14, 12, 0, 0, 0, time.UTC),
		"INFO",
		20,
		"message",
		"source",
		nil,
		nil,
		"corr-1",
		"",
		[]byte("{}"),
	)
	mock.ExpectQuery("SELECT").WillReturnRows(rows)

	sqlRows, err := db.QueryContext(context.Background(), "SELECT")
	require.NoError(t, err)
	defer sqlRows.Close()
	require.True(t, sqlRows.Next())

	_, err = scanOperationLog(sqlRows)
	require.ErrorContains(t, err, "invalid operation_logs.id UUID")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestOperationLogRepositoryAppendsListsAndPrunes(t *testing.T) {
	sqlDB, mock, db := newOperationsMockDB(t)
	defer sqlDB.Close()

	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	teamID := uuid.New()
	profileID := uuid.New()
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO operation_logs")).WithArgs(
		sqlmock.AnyArg(), `{"2026-09-01T12:00:00Z"}`, `{"WARN"}`, `{30}`, `{"warning"}`, `{"test"}`,
		`{"`+teamID.String()+`"}`, `{"`+profileID.String()+`"}`, `{"corr"}`, `{""}`, `{"{}"}`,
	).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(`^SELECT count\(\*\) FROM operation_logs$`).WithoutArgs().WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))
	mock.ExpectQuery(`^SELECT id::text,.*FROM operation_logs ORDER BY timestamp DESC, operation_logs\.id DESC LIMIT \$1 OFFSET \$2$`).WithArgs(1, 0).WillReturnRows(sqlmock.NewRows([]string{
		"id", "timestamp", "severity", "severity_rank", "message", "source", "team_id", "profile_id", "correlation_id", "error", "attrs",
	}).AddRow(uuid.New().String(), now, "WARN", 30, "warning", "test", teamID.String(), profileID.String(), "corr", "", []byte(`{"reference_type":"test"}`)))
	mock.ExpectExec(regexp.QuoteMeta("DELETE FROM operation_logs WHERE timestamp < $1")).WithArgs(now).WillReturnResult(sqlmock.NewResult(0, 1))

	repo := NewOperationLogRepository(db, passthroughRLS{})
	require.NoError(t, repo.AppendBatch(context.Background(), []domain.OperationLog{{
		Timestamp: now, Severity: "WARN", SeverityRank: 30, Message: "warning", Source: "test",
		TeamID: &teamID, ProfileID: &profileID, CorrelationID: "corr", Attrs: map[string]any{},
	}}))
	page, err := repo.List(context.Background(), domain.OperationLogFilter{Limit: 1})
	require.NoError(t, err)
	require.EqualValues(t, 1, page.Total)
	require.Len(t, page.Items, 1)
	require.Equal(t, "warning", page.Items[0].Message)
	_, err = repo.PruneBefore(context.Background(), now)
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestOperationLogRepositoryAppendBatchEncodesOneStatement pins the single
// unnest insert: every column is one array argument, empty team and profile
// identities are encoded for NULLIF, and attributes keep their JSON text.
func TestOperationLogRepositoryAppendBatchEncodesOneStatement(t *testing.T) {
	sqlDB, mock, db := newOperationsMockDB(t)
	defer sqlDB.Close()
	first, second, teamID := uuid.New(), uuid.New(), uuid.New()
	now := time.Date(2026, 11, 29, 12, 0, 0, 123456000, time.FixedZone("offset", 3600))
	mock.ExpectExec(`INSERT INTO operation_logs \(.*\)\s+SELECT .*NULLIF\(entry\.team_id, ''\)::uuid.*FROM unnest\(.*ON CONFLICT \(id, timestamp\) DO NOTHING`).WithArgs(
		`{"`+first.String()+`","`+second.String()+`"}`,
		`{"2026-11-29T11:00:00.123456Z","2026-11-29T11:00:00.123456Z"}`,
		`{"INFO","ERROR"}`, `{20,50}`, `{"started","failed"}`, `{"worker",""}`,
		`{"`+teamID.String()+`",""}`, `{"",""}`, `{"corr-1",""}`, `{"","boom"}`,
		`{"{\"note\":\"say \\\"hi\\\"\"}","{}"}`,
	).WillReturnResult(sqlmock.NewResult(0, 2))
	repo := NewOperationLogRepository(db, passthroughRLS{})
	require.NoError(t, repo.AppendBatch(context.Background(), []domain.OperationLog{
		{ID: first, Timestamp: now, Severity: "info", SeverityRank: 20, Message: "started", Source: "worker", TeamID: &teamID, CorrelationID: "corr-1", Attrs: map[string]any{"note": `say "hi"`}},
		{ID: second, Timestamp: now, Severity: "error", SeverityRank: 50, Message: "failed", ProfileID: &uuid.Nil, Error: "boom"},
	}))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestOperationLogRepositoryAppliesRememberIdentityFilters(t *testing.T) {
	sqlDB, mock, db := newOperationsMockDB(t)
	defer sqlDB.Close()
	retryable := true
	filter := domain.OperationLogFilter{
		CorrelationID: "corr-1", InvocationID: "invocation-1", RequestHash: "hash-1", AttemptID: "attempt-1",
		Classification: "replay", Retryable: &retryable, Limit: 7, Offset: 14,
	}
	args := []driver.Value{"corr-1", "invocation-1", "hash-1", "attempt-1", "replay", "true"}
	where := " WHERE octet_length(correlation_id) BETWEEN 1 AND 128 AND correlation_id = $1 AND invocation_id = $2 AND attrs ->> 'request_hash' = $3" +
		" AND (attrs ->> 'submission_id' = $4 OR attrs ->> 'attempt_id' = $4 OR attrs ->> 'canonical_attempt_id' = $4)" +
		" AND attrs ->> 'classification' = $5 AND attrs ->> 'retryable' = $6"
	filterPattern := "^" + regexp.QuoteMeta("SELECT count(*) FROM operation_logs"+where) + "$"
	mock.ExpectQuery(filterPattern).WithArgs(args...).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	rowsPattern := `^SELECT id::text,.*` + regexp.QuoteMeta("FROM operation_logs"+where+" ORDER BY timestamp DESC, operation_logs.id DESC LIMIT $7 OFFSET $8") + "$"
	mock.ExpectQuery(rowsPattern).WithArgs(append(args, driver.Value(7), driver.Value(14))...).WillReturnRows(sqlmock.NewRows([]string{
		"id", "timestamp", "severity", "severity_rank", "message", "source", "team_id", "profile_id", "correlation_id", "error", "attrs",
	}))

	page, err := NewOperationLogRepository(db, passthroughRLS{}).List(context.Background(), filter)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	require.Zero(t, page.Total)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestOperationLogRepositoryUsesDirectTeamInvocationPredicates(t *testing.T) {
	teamID := uuid.New()
	filter := operationscontract.NormalizeOperationLogFilter(domain.OperationLogFilter{
		TeamID:       &teamID,
		InvocationID: "invocation-1",
		Limit:        10,
	})

	where, args := buildOperationLogWhere(filter)
	require.Equal(t, " WHERE team_id = $1::uuid AND invocation_id = $2", where)
	require.Equal(t, []any{teamID.String(), filter.InvocationID}, args)
}

func TestOperationLogRepositoryBindsOnlySelectedFilters(t *testing.T) {
	where, bound := buildOperationLogWhere(domain.OperationLogFilter{Event: "exact", Message: "%_'"})
	require.Contains(t, where, "message = $1 AND (strpos(lower(message), lower($2::text)) > 0 OR strpos(lower(error), lower($2::text)) > 0)")
	require.Len(t, bound, 2)
	require.Equal(t, "%_'", bound[1])

	for _, severity := range []string{"TRACE", "DEBUG", "INFO", "WARN", "ERROR", "FATAL"} {
		where, args := buildOperationLogWhere(domain.OperationLogFilter{Severity: severity})
		require.Equal(t, " WHERE severity = '"+severity+"'", where)
		require.Empty(t, args)
	}
	for _, test := range []struct {
		name   string
		filter domain.OperationLogFilter
		where  string
		args   []driver.Value
	}{
		{
			name: "only severity", filter: domain.OperationLogFilter{Severity: " fatal "},
			where: " WHERE severity = 'FATAL'",
		},
		{
			name: "mixed severity and reference", filter: domain.OperationLogFilter{Severity: "error", ReferenceID: "ref"},
			where: " WHERE severity = 'ERROR' AND reference_id = $1", args: []driver.Value{"ref"},
		},
		{
			name: "bound fallback severity", filter: domain.OperationLogFilter{Severity: "ext'ended"},
			where: " WHERE severity = $1", args: []driver.Value{"EXT'ENDED"},
		},
		{
			name: "only reference ID", filter: domain.OperationLogFilter{ReferenceID: "ref"},
			where: " WHERE reference_id = $1", args: []driver.Value{"ref"},
		},
		{
			name: "both reference keys", filter: domain.OperationLogFilter{ReferenceType: "equivalence_run", ReferenceID: "fixture?'reference"},
			where: " WHERE reference_type = $1 AND reference_id = $2",
			args:  []driver.Value{"equivalence_run", "fixture?'reference"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			sqlDB, mock, db := newOperationsMockDB(t)
			defer sqlDB.Close()

			mock.ExpectQuery("^" + regexp.QuoteMeta("SELECT count(*) FROM operation_logs"+test.where) + "$").
				WithArgs(test.args...).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(5)))
			filterCount := len(test.args)
			pageEnd := fmt.Sprintf(" ORDER BY timestamp DESC, operation_logs.id DESC LIMIT $%d OFFSET $%d", filterCount+1, filterCount+2)
			mock.ExpectQuery(`^SELECT id::text,.*` + regexp.QuoteMeta("FROM operation_logs"+test.where+pageEnd) + "$").
				WithArgs(append(test.args, 3, 1)...).WillReturnRows(sqlmock.NewRows([]string{
				"id", "timestamp", "severity", "severity_rank", "message", "source", "team_id", "profile_id", "correlation_id", "error", "attrs",
			}))
			test.filter.Limit, test.filter.Offset = 3, 1
			page, err := NewOperationLogRepository(db, passthroughRLS{}).List(t.Context(), test.filter)
			require.NoError(t, err)
			require.EqualValues(t, 5, page.Total)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestOperationLogRepositoryHelpersNormalizeFiltersAndValues(t *testing.T) {
	from := time.Date(2026, 9, 1, 12, 0, 0, 0, time.FixedZone("offset", 2*60*60))
	to := from.Add(time.Hour)
	teamID := uuid.New()
	normalized := operationscontract.NormalizeOperationLogFilter(domain.OperationLogFilter{
		Limit:         999,
		Offset:        -1,
		Sort:          " SEVERITY ",
		Direction:     " ASC ",
		Severity:      " warn ",
		Event:         " event ",
		ReferenceType: " type ",
		ReferenceID:   " id ",
		TeamID:        &teamID,
		From:          &from,
		To:            &to,
	})
	require.Equal(t, 500, normalized.Limit)
	require.Equal(t, 0, normalized.Offset)
	require.Equal(t, "severity", normalized.Sort)
	require.Equal(t, "asc", normalized.Direction)
	require.Equal(t, "WARN", normalized.Severity)
	require.Equal(t, "event", normalized.Event)
	require.Equal(t, "type", normalized.ReferenceType)
	require.Equal(t, "id", normalized.ReferenceID)
	require.Equal(t, from.UTC(), *normalized.From)
	require.Equal(t, to.UTC(), *normalized.To)
	require.Equal(t, "ORDER BY severity_rank ASC, timestamp DESC, operation_logs.id DESC", operationLogOrderClause(normalized))

	defaults := operationscontract.NormalizeOperationLogFilter(domain.OperationLogFilter{Limit: 0, Sort: "other", Direction: "other"})
	require.Equal(t, 100, defaults.Limit)
	require.Equal(t, "timestamp", defaults.Sort)
	require.Equal(t, "desc", defaults.Direction)
	require.Equal(t, "ORDER BY timestamp DESC, operation_logs.id DESC", operationLogOrderClause(defaults))
	require.Equal(t, "INFO", operationscontract.NormalizeOperationLogSeverity(" "))
	require.Equal(t, "ERROR", operationscontract.NormalizeOperationLogSeverity(" error "))
	require.Equal(t, map[string]any{}, nonNilMap(nil))
	require.Nil(t, timePtrValue(nil))
	require.Equal(t, from.UTC(), timePtrValue(&from))
	require.Nil(t, parseNullableUUID(sql.NullString{}))
	require.Nil(t, parseNullableUUID(sql.NullString{Valid: true, String: "not-a-uuid"}))
	require.NotNil(t, parseNullableUUID(sql.NullString{Valid: true, String: teamID.String()}))
}

func TestOperationLogRepositoryReportsWriteAndPruneErrors(t *testing.T) {
	sqlDB, mock, db := newOperationsMockDB(t)
	defer sqlDB.Close()
	repo := NewOperationLogRepository(db, passthroughRLS{})
	entry := domain.OperationLog{Timestamp: time.Now().UTC(), Severity: "INFO", Message: "failed"}
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO operation_logs")).WillReturnError(errors.New("insert failed"))
	require.ErrorContains(t, repo.AppendBatch(context.Background(), []domain.OperationLog{entry}), "failed to append operation logs")
	mock.ExpectExec(regexp.QuoteMeta("DELETE FROM operation_logs WHERE timestamp < $1")).WillReturnError(errors.New("delete failed"))
	_, err := repo.PruneBefore(context.Background(), entry.Timestamp)
	require.ErrorContains(t, err, "failed to prune operation logs")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestOperationLogRepositoryReportsListQueryErrors(t *testing.T) {
	sqlDB, mock, db := newOperationsMockDB(t)
	defer sqlDB.Close()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT count(*)")).WillReturnError(errors.New("count failed"))

	_, err := NewOperationLogRepository(db, passthroughRLS{}).List(context.Background(), domain.OperationLogFilter{})
	require.ErrorContains(t, err, "failed to list operation logs")
	require.ErrorContains(t, err, "count failed")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestOperationLogRepositoryHandlesEmptyBatchAndNoRLS(t *testing.T) {
	sqlDB, mock, db := newOperationsMockDB(t)
	defer sqlDB.Close()
	repo := NewOperationLogRepository(db, nil)
	require.NoError(t, repo.AppendBatch(context.Background(), nil))
	mock.ExpectBegin()
	mock.ExpectCommit()
	called := false
	require.NoError(t, repo.withSystemTx(context.Background(), func(tx *gorm.DB) error {
		called = tx != nil
		return nil
	}))
	require.True(t, called)
	require.NoError(t, mock.ExpectationsWereMet())
}
