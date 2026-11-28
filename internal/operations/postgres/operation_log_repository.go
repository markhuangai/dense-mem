package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	operationscontract "github.com/markhuangai/dense-mem/internal/operations/contract"
	"github.com/markhuangai/dense-mem/internal/storage/postgres"
)

type OperationLogRepository = operationscontract.OperationLogRepository

type OperationLogRepositoryImpl struct {
	db  *gorm.DB
	rls postgres.RLSHelper
}

var errOperationLogProbeRollback = errors.New("operation log readiness probe rollback")

const operationLogCountQuery = `SELECT count(*) FROM operation_logs`

// ProbeOperationLogSink exercises the operation_logs write path and always
// rolls back the synthetic row, so trigger and permission failures remain
// visible without adding an INFO record to the control-panel store.
func (r *OperationLogRepositoryImpl) ProbeOperationLogSink(ctx context.Context) error {
	probeID := uuid.New()
	err := r.withSystemTx(observability.WithSinkSuppressed(ctx), func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO operation_logs (
				id, timestamp, severity, severity_rank, message, source, attrs
			) VALUES ($1, $2, 'INFO', 20, 'operation log sink readiness probe', 'readiness', $3::jsonb)
		`, probeID, time.Now().UTC(), `{"event":"operation_log_sink_readiness_probe"}`).Error; err != nil {
			return err
		}
		return errOperationLogProbeRollback
	})
	if errors.Is(err, errOperationLogProbeRollback) {
		return nil
	}
	return err
}

var _ OperationLogRepository = (*OperationLogRepositoryImpl)(nil)

func NewOperationLogRepository(db *gorm.DB, rls postgres.RLSHelper) *OperationLogRepositoryImpl {
	return &OperationLogRepositoryImpl{db: db, rls: rls}
}

func (r *OperationLogRepositoryImpl) AppendBatch(ctx context.Context, logs []domain.OperationLog) error {
	if len(logs) == 0 {
		return nil
	}
	err := r.withSystemTx(ctx, func(tx *gorm.DB) error {
		for _, entry := range logs {
			attrs, err := json.Marshal(nonNilMap(entry.Attrs))
			if err != nil {
				return err
			}
			if err := tx.Exec(`
				INSERT INTO operation_logs (
					id,
					timestamp, severity, severity_rank, message, source,
					team_id, profile_id, correlation_id, error, attrs
				) VALUES (
					$1, $2, $3, $4, $5, $6,
					$7, $8, $9, $10, $11::jsonb
				)
				ON CONFLICT (id) DO NOTHING
			`,
				operationLogID(entry.ID),
				entry.Timestamp.UTC(),
				operationscontract.NormalizeOperationLogSeverity(entry.Severity),
				entry.SeverityRank,
				entry.Message,
				entry.Source,
				uuidPtrValue(entry.TeamID),
				uuidPtrValue(entry.ProfileID),
				entry.CorrelationID,
				entry.Error,
				string(attrs),
			).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to append operation logs: %w", err)
	}
	return nil
}

func (r *OperationLogRepositoryImpl) List(ctx context.Context, filter domain.OperationLogFilter) (*domain.OperationLogPage, error) {
	normalized := operationscontract.NormalizeOperationLogFilter(filter)
	var page domain.OperationLogPage
	where, args := buildOperationLogWhere(normalized)

	err := r.withSystemTx(ctx, func(tx *gorm.DB) error {
		var total int64
		if err := operationLogRaw(tx, operationLogCountQuery+where, args).Scan(&total).Error; err != nil {
			return err
		}
		page.Total = total

		query := operationLogPageQuery(where, normalized, len(args))
		rows, err := operationLogRaw(tx, query, append(args, normalized.Limit, normalized.Offset)).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()

		items := make([]domain.OperationLog, 0)
		for rows.Next() {
			entry, err := scanOperationLog(rows)
			if err != nil {
				return err
			}
			items = append(items, entry)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		page.Items = items
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list operation logs: %w", err)
	}
	return &page, nil
}

func (r *OperationLogRepositoryImpl) PruneBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	var deleted int64
	err := r.withSystemTx(ctx, func(tx *gorm.DB) error {
		result := tx.Exec("DELETE FROM operation_logs WHERE timestamp < $1", cutoff.UTC())
		deleted = result.RowsAffected
		return result.Error
	})
	if err != nil {
		return 0, fmt.Errorf("failed to prune operation logs: %w", err)
	}
	return deleted, nil
}

func (r *OperationLogRepositoryImpl) withSystemTx(ctx context.Context, fn func(tx *gorm.DB) error) error {
	ctx = observability.WithSinkSuppressed(ctx)
	if r.rls != nil {
		return r.rls.WithSystemTx(ctx, r.db, fn)
	}
	return r.db.WithContext(ctx).Transaction(fn)
}

func operationLogID(id uuid.UUID) uuid.UUID {
	if id == uuid.Nil {
		return uuid.New()
	}
	return id
}

func operationLogRaw(tx *gorm.DB, query string, args []any) *gorm.DB {
	statement := tx.Raw(query)
	statement.Statement.Vars = args
	return statement
}

func buildOperationLogWhere(filter domain.OperationLogFilter) (string, []any) {
	var predicates []string
	var args []any
	bind := func(value any) string {
		args = append(args, value)
		return "$" + strconv.Itoa(len(args))
	}
	equal := func(column, value string) {
		if value != "" {
			predicates = append(predicates, column+" = "+bind(value))
		}
	}
	switch filter.Severity {
	case "TRACE":
		predicates = append(predicates, "severity = 'TRACE'")
	case "DEBUG":
		predicates = append(predicates, "severity = 'DEBUG'")
	case "INFO":
		predicates = append(predicates, "severity = 'INFO'")
	case "WARN":
		predicates = append(predicates, "severity = 'WARN'")
	case "ERROR":
		predicates = append(predicates, "severity = 'ERROR'")
	case "FATAL":
		predicates = append(predicates, "severity = 'FATAL'")
	default:
		equal("severity", filter.Severity)
	}
	equal("message", filter.Event)
	if teamID := uuidPtrValue(filter.TeamID); teamID != nil {
		predicates = append(predicates, "team_id = "+bind(teamID)+"::uuid")
	}
	equal("correlation_id", filter.CorrelationID)
	equal("invocation_id", filter.InvocationID)
	equal("attrs ->> 'request_hash'", filter.RequestHash)
	if filter.AttemptID != "" {
		placeholder := bind(filter.AttemptID)
		predicates = append(predicates, "(attrs ->> 'submission_id' = "+placeholder+
			" OR attrs ->> 'attempt_id' = "+placeholder+" OR attrs ->> 'canonical_attempt_id' = "+placeholder+")")
	}
	equal("attrs ->> 'classification'", filter.Classification)
	equal("attrs ->> 'retryable'", retryableFilterValue(filter.Retryable))
	equal("reference_type", filter.ReferenceType)
	equal("reference_id", filter.ReferenceID)
	if from := timePtrValue(filter.From); from != nil {
		predicates = append(predicates, "timestamp >= "+bind(from)+"::timestamptz")
	}
	if to := timePtrValue(filter.To); to != nil {
		predicates = append(predicates, "timestamp <= "+bind(to)+"::timestamptz")
	}
	if len(predicates) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(predicates, " AND "), args
}

func retryableFilterValue(value *bool) string {
	if value == nil {
		return ""
	}
	if *value {
		return "true"
	}
	return "false"
}

func operationLogPageQuery(where string, filter domain.OperationLogFilter, filterArgs int) string {
	return fmt.Sprintf(`
		SELECT id::text, timestamp, severity, severity_rank, message, source,
			team_id::text, profile_id::text, correlation_id, error, attrs
		FROM operation_logs%s
		%s LIMIT $%d OFFSET $%d`, where, operationLogOrderClause(filter), filterArgs+1, filterArgs+2)
}

func operationLogOrderClause(filter domain.OperationLogFilter) string {
	direction := "DESC"
	if filter.Direction == "asc" {
		direction = "ASC"
	}
	if filter.Sort == "severity" {
		return "ORDER BY severity_rank " + direction + ", timestamp DESC, operation_logs.id DESC"
	}
	return "ORDER BY timestamp " + direction + ", operation_logs.id " + direction
}

func scanOperationLog(rows *sql.Rows) (domain.OperationLog, error) {
	var (
		entry        domain.OperationLog
		idRaw        string
		teamIDRaw    sql.NullString
		profileIDRaw sql.NullString
		attrsRaw     []byte
	)
	if err := rows.Scan(
		&idRaw,
		&entry.Timestamp,
		&entry.Severity,
		&entry.SeverityRank,
		&entry.Message,
		&entry.Source,
		&teamIDRaw,
		&profileIDRaw,
		&entry.CorrelationID,
		&entry.Error,
		&attrsRaw,
	); err != nil {
		return domain.OperationLog{}, err
	}
	parsedID, err := uuid.Parse(idRaw)
	if err != nil {
		return domain.OperationLog{}, fmt.Errorf("invalid operation_logs.id UUID: %w", err)
	}
	entry.ID = parsedID
	entry.TeamID = parseNullableUUID(teamIDRaw)
	entry.ProfileID = parseNullableUUID(profileIDRaw)
	entry.Attrs = map[string]any{}
	if len(attrsRaw) > 0 {
		if err := json.Unmarshal(attrsRaw, &entry.Attrs); err != nil {
			return domain.OperationLog{}, fmt.Errorf("invalid operation_logs.attrs JSON: %w", err)
		}
	}
	return entry, nil
}

func parseNullableUUID(raw sql.NullString) *uuid.UUID {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil
	}
	parsed, err := uuid.Parse(raw.String)
	if err != nil {
		return nil
	}
	return &parsed
}

func uuidPtrValue(id *uuid.UUID) any {
	if id == nil || *id == uuid.Nil {
		return nil
	}
	return id.String()
}

func timePtrValue(value *time.Time) any {
	if value == nil {
		return nil
	}
	return value.UTC()
}

func nonNilMap(value map[string]any) map[string]any {
	if value == nil {
		return map[string]any{}
	}
	return value
}
