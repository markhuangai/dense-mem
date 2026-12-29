package contract

import (
	"context"
	"time"
)

// RetentionCursor advances by rows examined, including protected rows.
// It is a scheduling hint, never authority to delete.
type RetentionCursor struct {
	Timestamp time.Time
	ID        string
	Until     time.Time // Exclusive scan bound for this sweep.
	Limit     int       // Reduced page size after a timeout. Zero uses the default.
}

type RetentionBatch struct {
	Next                   RetentionCursor
	Scanned, Deleted, Days int
	Cutoff                 time.Time
	Revision               time.Time
	Stage                  string
	Busy                   bool
}

type RetentionStore interface {
	PruneAuditBatch(context.Context, RetentionCursor) (RetentionBatch, error)
}
