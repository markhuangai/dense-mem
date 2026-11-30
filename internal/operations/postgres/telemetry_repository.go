package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"gorm.io/gorm"

	operationscontract "github.com/markhuangai/dense-mem/internal/operations/contract"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

type OperationalTelemetrySnapshot = operationscontract.OperationalTelemetrySnapshot

const operationalTelemetryWindowCTE = `window_bounds(window_key, starts_at) AS (
	VALUES
		('15m', now() - interval '15 minutes'),
		('30m', now() - interval '30 minutes'),
		('1h', now() - interval '1 hour'),
		('12h', now() - interval '12 hours'),
		('1d', now() - interval '1 day'),
		('7d', now() - interval '7 days'),
		('30d', now() - interval '30 days')
)`

const operationalTelemetryActiveSpacesCTE = `active_semantic_spaces AS MATERIALIZED (
	SELECT team_id, id AS space_id, generation
	FROM memory_spaces
	WHERE lifecycle_state = 'active'
)`

const operationalTelemetryWindowedCTEs = operationalTelemetryWindowCTE + `,
window_floor AS MATERIALIZED (
	SELECT min(starts_at) AS starts_at
	FROM window_bounds
), ` + operationalTelemetryActiveSpacesCTE

const operationalTelemetryRecentRememberAttemptsCTE = `recent_remember_attempts AS MATERIALIZED (
	SELECT team_id, space_id, space_generation, outcome, created_at
	FROM remember_attempts
	WHERE created_at >= (SELECT starts_at FROM window_floor)
)`

// operationalTelemetryWindowKeys are window_bounds' keys in column order.
var operationalTelemetryWindowKeys = []string{"15m", "30m", "1h", "12h", "1d", "7d", "30d"}

var operationalTelemetryRememberAttemptsQuery = func() string {
	columns := make([]string, len(operationalTelemetryWindowKeys))
	for index, key := range operationalTelemetryWindowKeys {
		columns[index] = fmt.Sprintf(`count(*) FILTER (WHERE attempt.created_at>=(SELECT starts_at FROM window_bounds WHERE window_key='%s'))::double precision`, key)
	}
	return `WITH ` + operationalTelemetryWindowedCTEs + `, ` + operationalTelemetryRecentRememberAttemptsCTE + `
		SELECT attempt.outcome, ` + strings.Join(columns, ", ") + `
		FROM recent_remember_attempts AS attempt
		JOIN active_semantic_spaces AS active_space ON active_space.team_id=attempt.team_id
		AND active_space.space_id=attempt.space_id AND active_space.generation=attempt.space_generation
		GROUP BY attempt.outcome`
}()

type TelemetryLifecycleRepository struct {
	db  *gorm.DB
	rls storagepostgres.RLSHelper
}

func NewTelemetryLifecycleRepository(db *gorm.DB, rls storagepostgres.RLSHelper) *TelemetryLifecycleRepository {
	return &TelemetryLifecycleRepository{db: db, rls: rls}
}

var _ operationscontract.OperationalTelemetryReader = (*TelemetryLifecycleRepository)(nil)

func (r *TelemetryLifecycleRepository) ReadOperationalTelemetry(ctx context.Context) (snapshot operationscontract.OperationalTelemetrySnapshot, err error) {
	if r == nil || r.db == nil || r.rls == nil {
		return snapshot, fmt.Errorf("operational telemetry reader is unavailable")
	}
	snapshot.RememberAttempts = []operationscontract.WindowedTelemetryCount{}

	// One pass counts every window with FILTER; the rows are unpivoted into
	// the same (window, outcome) counts the windowed cross join produced.
	read := func(tx *gorm.DB) error {
		return scanOperationalTelemetryRows(ctx, tx, operationalTelemetryRememberAttemptsQuery, func(rows *sql.Rows) error {
			var outcome string
			counts := make([]float64, len(operationalTelemetryWindowKeys))
			targets := []any{&outcome}
			for index := range counts {
				targets = append(targets, &counts[index])
			}
			if err := rows.Scan(targets...); err != nil {
				return err
			}
			for index, count := range counts {
				if count > 0 {
					snapshot.RememberAttempts = append(snapshot.RememberAttempts, operationscontract.WindowedTelemetryCount{
						Window: operationalTelemetryWindowKeys[index], Kind: outcome, Count: count})
				}
			}
			return nil
		})
	}

	err = r.rls.WithSystemReadOnlyRepeatableTx(ctx, r.db, read)
	return snapshot, err
}

func scanOperationalTelemetryRows(ctx context.Context, tx *gorm.DB, query string, scan func(*sql.Rows) error) error {
	rows, err := tx.WithContext(ctx).Raw(query).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
