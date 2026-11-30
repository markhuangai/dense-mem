package postgres

import (
	"context"
	"database/sql"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	operationscontract "github.com/markhuangai/dense-mem/internal/operations/contract"
)

func newOperationsMockDB(t *testing.T) (*sql.DB, sqlmock.Sqlmock, *gorm.DB) {
	t.Helper()
	sqlDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	db, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: sqlDB}), &gorm.Config{})
	require.NoError(t, err)
	return sqlDB, mock, db
}

type passthroughRLS struct{}

func (passthroughRLS) WithTeamTx(_ context.Context, db *gorm.DB, _ string, fn func(*gorm.DB) error) error {
	return fn(db)
}

func (passthroughRLS) WithTeamProfileTx(_ context.Context, db *gorm.DB, _, _ string, fn func(*gorm.DB) error) error {
	return fn(db)
}

func (passthroughRLS) WithSystemTx(_ context.Context, db *gorm.DB, fn func(*gorm.DB) error) error {
	return fn(db)
}

func (passthroughRLS) WithTeamReadOnlyRepeatableTx(_ context.Context, db *gorm.DB, _ string, fn func(*gorm.DB) error) error {
	return fn(db)
}

func (passthroughRLS) WithTeamProfileReadOnlyRepeatableTx(_ context.Context, db *gorm.DB, _, _ string, fn func(*gorm.DB) error) error {
	return fn(db)
}

func (passthroughRLS) WithSystemReadOnlyRepeatableTx(_ context.Context, db *gorm.DB, fn func(*gorm.DB) error) error {
	return fn(db)
}

// TestOperationalTelemetryUnpivotsWindowColumns reads one row per outcome
// with a column per window and emits only windows with attempts.
func TestOperationalTelemetryUnpivotsWindowColumns(t *testing.T) {
	sqlDB, mock, db := newOperationsMockDB(t)
	defer sqlDB.Close()
	columns := append([]string{"outcome"}, operationalTelemetryWindowKeys...)
	mock.ExpectQuery(`SELECT attempt\.outcome, count\(\*\) FILTER`).WillReturnRows(sqlmock.NewRows(columns).
		AddRow("completed", 1.0, 1.0, 2.0, 2.0, 3.0, 3.0, 4.0).
		AddRow("failed", 0.0, 0.0, 0.0, 0.0, 0.0, 1.0, 1.0))
	snapshot, err := NewTelemetryLifecycleRepository(db, passthroughRLS{}).ReadOperationalTelemetry(context.Background())
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
	require.Equal(t, []operationscontract.WindowedTelemetryCount{
		{Window: "15m", Kind: "completed", Count: 1}, {Window: "30m", Kind: "completed", Count: 1},
		{Window: "1h", Kind: "completed", Count: 2}, {Window: "12h", Kind: "completed", Count: 2},
		{Window: "1d", Kind: "completed", Count: 3}, {Window: "7d", Kind: "completed", Count: 3},
		{Window: "30d", Kind: "completed", Count: 4},
		{Window: "7d", Kind: "failed", Count: 1}, {Window: "30d", Kind: "failed", Count: 1},
	}, snapshot.RememberAttempts)
}
