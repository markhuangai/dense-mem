package domain

import (
	"time"

	"github.com/google/uuid"
)

// OperationLog is one structured application log record persisted for control
// portal inspection.
type OperationLog struct {
	ID            uuid.UUID      `json:"id"`
	Timestamp     time.Time      `json:"timestamp"`
	Severity      string         `json:"severity"`
	SeverityRank  int            `json:"severity_rank"`
	Message       string         `json:"message"`
	Source        string         `json:"source,omitempty"`
	TeamID        *uuid.UUID     `json:"team_id,omitempty"`
	ProfileID     *uuid.UUID     `json:"profile_id,omitempty"`
	CorrelationID string         `json:"correlation_id,omitempty"`
	Error         string         `json:"error,omitempty"`
	Attrs         map[string]any `json:"attrs,omitempty"`
}

// OperationLogFilter controls control-portal log listing.
type OperationLogFilter struct {
	AllowPersisted bool
	Limit          int
	Offset         int
	Severity       string
	Sort           string
	Direction      string
	Event          string
	Message        string
	CorrelationID  string
	InvocationID   string
	RequestHash    string
	AttemptID      string
	Classification string
	Retryable      *bool
	TeamID         *uuid.UUID
	ReferenceType  string
	ReferenceID    string
	From           *time.Time
	To             *time.Time
}

// OperationLogPage is a paginated operation log response.
type OperationLogPage struct {
	Items                    []OperationLog `json:"items"`
	Total                    int64          `json:"total"`
	RecentEventsMayBeMissing bool           `json:"recent_events_may_be_missing,omitempty"`
}
