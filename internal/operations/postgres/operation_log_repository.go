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
	"github.com/lib/pq"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	operationscontract "github.com/markhuangai/dense-mem/internal/operations/contract"
	"github.com/markhuangai/dense-mem/internal/storage/postgres"
)

type OperationLogRepository = operationscontract.OperationLogRepository

type OperationLogRepositoryImpl struct {
	filterTrials bool
	db           *gorm.DB
	rls          postgres.RLSHelper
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

// FilterErasedTrials is selected at demo composition only. A late record must
// not reject the rest of a mixed batch, including unscoped operational logs.
func (r *OperationLogRepositoryImpl) FilterErasedTrials() { r.filterTrials = true }

func (r *OperationLogRepositoryImpl) AppendBatch(ctx context.Context, logs []domain.OperationLog) error {
	if len(logs) == 0 {
		return nil
	}
	batch := operationLogBatch{}
	for _, entry := range logs {
		attrs, err := json.Marshal(nonNilMap(entry.Attrs))
		if err != nil {
			return fmt.Errorf("failed to append operation logs: %w", err)
		}
		batch.ids = append(batch.ids, operationLogID(entry.ID).String())
		batch.timestamps = append(batch.timestamps, entry.Timestamp.UTC().Format(time.RFC3339Nano))
		batch.severities = append(batch.severities, operationscontract.NormalizeOperationLogSeverity(entry.Severity))
		batch.ranks = append(batch.ranks, int64(entry.SeverityRank))
		batch.messages = append(batch.messages, entry.Message)
		batch.sources = append(batch.sources, entry.Source)
		batch.teams = append(batch.teams, uuidPtrText(entry.TeamID))
		batch.profiles = append(batch.profiles, uuidPtrText(entry.ProfileID))
		batch.correlations = append(batch.correlations, entry.CorrelationID)
		batch.errors = append(batch.errors, entry.Error)
		batch.attrs = append(batch.attrs, string(attrs))
	}
	// One statement per batch; an empty team or profile is NULL.
	var lock, filter string
	if r.filterTrials {
		// FOR KEY SHARE conflicts with the purge's explicit FOR UPDATE. If a
		// flush waits for that commit, it reads the new completed_at value.
		lock = `WITH locked_trials AS MATERIALIZED (
   SELECT team_id,completed_at FROM demo_trials
    WHERE team_id=ANY(array_remove($7::text[],'')::uuid[])
    ORDER BY team_id FOR KEY SHARE
  ) `
		filter = ` WHERE NOT EXISTS (SELECT FROM locked_trials d
     WHERE d.team_id=NULLIF(entry.team_id,'')::uuid AND d.completed_at IS NOT NULL) `
	}
	err := r.withSystemTx(ctx, func(tx *gorm.DB) error {
		return tx.Exec(lock+`
   INSERT INTO operation_logs (
    id,
				timestamp, severity, severity_rank, message, source,
				team_id, profile_id, correlation_id, error, attrs
			)
			SELECT entry.id::uuid,
				entry.timestamp::timestamptz, entry.severity, entry.severity_rank, entry.message, entry.source,
				NULLIF(entry.team_id, '')::uuid, NULLIF(entry.profile_id, '')::uuid, entry.correlation_id, entry.error, entry.attrs::jsonb
			FROM unnest($1::text[], $2::text[], $3::text[], $4::int[], $5::text[], $6::text[],
				$7::text[], $8::text[], $9::text[], $10::text[], $11::text[])
				AS entry(id, timestamp, severity, severity_rank, message, source, team_id, profile_id, correlation_id, error, attrs)`+filter+`
			ON CONFLICT (id, timestamp) DO NOTHING
		`, pq.Array(batch.ids), pq.Array(batch.timestamps), pq.Array(batch.severities), pq.Array(batch.ranks),
			pq.Array(batch.messages), pq.Array(batch.sources), pq.Array(batch.teams), pq.Array(batch.profiles),
			pq.Array(batch.correlations), pq.Array(batch.errors), pq.Array(batch.attrs)).Error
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

func (r *OperationLogRepositoryImpl) MaintainOperationLogPartitions(ctx context.Context, days int, maxBytes int64) (operationscontract.OperationLogPartitionMaintenanceResult, error) {
	var result operationscontract.OperationLogPartitionMaintenanceResult
	err := r.withSystemTx(ctx, func(tx *gorm.DB) error {
		return tx.Raw("SELECT * FROM public.dense_mem_maintain_operation_log_partitions(?, ?)", days, maxBytes).Row().Scan(
			&result.LockAcquired, &result.CreatedPartitions, &result.DroppedExpiredPartitions, &result.DroppedBudgetPartitions,
			&result.PrunedDefaultRows, &result.PrunedBoundaryRows, &result.ReclaimedBytes, &result.TotalBytes,
			&result.ActiveDayBytes, &result.DefaultBytes, &result.DefaultNonempty, &result.DefaultConflictDays, &result.RetentionPending,
		)
	})
	return result, err
}

func (r *OperationLogRepositoryImpl) MeasureOperationLogStorage(ctx context.Context) (operationscontract.OperationLogStorageUsage, error) {
	var usage operationscontract.OperationLogStorageUsage
	err := r.withSystemTx(ctx, func(tx *gorm.DB) error {
		return tx.Raw("SELECT * FROM public.dense_mem_measure_operation_log_storage()").Row().Scan(
			&usage.TotalBytes, &usage.ActiveDayBytes, &usage.DefaultBytes, &usage.DefaultNonempty,
		)
	})
	return usage, err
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
	if filter.Message != "" {
		term := "lower(" + bind(filter.Message) + "::text)"
		predicates = append(predicates, "(strpos(lower(message), "+term+") > 0 OR strpos(lower(error), "+term+") > 0)")
	}
	if teamID := uuidPtrValue(filter.TeamID); teamID != nil {
		predicates = append(predicates, "team_id = "+bind(teamID)+"::uuid")
	}
	if len(filter.CorrelationID) >= 1 && len(filter.CorrelationID) <= 128 {
		predicates = append(predicates, "octet_length(correlation_id) BETWEEN 1 AND 128")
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

// operationLogBatch holds AppendBatch's columns for one unnest insert.
type operationLogBatch struct {
	ids, timestamps, severities, messages, sources []string
	teams, profiles, correlations, errors, attrs   []string
	ranks                                          []int64
}

func uuidPtrText(id *uuid.UUID) string {
	if id == nil || *id == uuid.Nil {
		return ""
	}
	return id.String()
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
