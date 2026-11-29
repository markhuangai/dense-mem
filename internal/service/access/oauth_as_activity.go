package access

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
)

const (
	// oauthGrantActivityMinInterval coalesces grant last_used_at writes: an
	// active MCP connection causes at most one write per grant per interval.
	oauthGrantActivityMinInterval = time.Minute
	oauthGrantActivityMaxPending  = 4096
)

// oauthGrantActivityStore persists coalesced grant activity.
type oauthGrantActivityStore interface {
	TouchGrantsLastUsed(context.Context, []domain.OAuthGrantActivity) error
}

// OAuthGrantActivityWriter batches oauth_grants.last_used_at updates. The
// request path only records an identifier; it never performs database work.
type OAuthGrantActivityWriter struct {
	store    oauthGrantActivityStore
	logger   observability.LogProvider
	interval time.Duration

	mu      sync.Mutex
	pending map[uuid.UUID]time.Time
	dropped int
	stop    chan struct{}
	done    chan struct{}
	start   sync.Once
	stopOne sync.Once
	started bool
}

func NewOAuthGrantActivityWriter(store interface {
	TouchGrantsLastUsed(context.Context, []domain.OAuthGrantActivity) error
}, logger observability.LogProvider, interval time.Duration) *OAuthGrantActivityWriter {
	if interval < oauthGrantActivityMinInterval {
		interval = oauthGrantActivityMinInterval
	}
	return &OAuthGrantActivityWriter{
		store:    store,
		logger:   logger,
		interval: interval,
		pending:  make(map[uuid.UUID]time.Time),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// RecordGrantUsed records the newest use of a grant. When the bounded queue is
// full, known grants still coalesce and a new grant's event is dropped.
func (w *OAuthGrantActivityWriter) RecordGrantUsed(grantID uuid.UUID, at time.Time) {
	if w == nil || grantID == uuid.Nil || at.IsZero() {
		return
	}
	at = at.UTC()
	w.mu.Lock()
	defer w.mu.Unlock()
	previous, exists := w.pending[grantID]
	switch {
	case exists && !at.After(previous):
	case !exists && len(w.pending) >= oauthGrantActivityMaxPending:
		w.dropped++
	default:
		w.pending[grantID] = at
	}
}

// Start runs the periodic flush loop until ctx ends or Close is called.
func (w *OAuthGrantActivityWriter) Start(ctx context.Context) {
	if w == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	w.start.Do(func() {
		w.mu.Lock()
		w.started = true
		w.mu.Unlock()
		go w.run(ctx)
	})
}

func (w *OAuthGrantActivityWriter) run(ctx context.Context) {
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	defer close(w.done)
	for {
		select {
		case <-ticker.C:
			w.flushAndReport(ctx)
		case <-ctx.Done():
			w.finalFlush()
			return
		case <-w.stop:
			w.finalFlush()
			return
		}
	}
}

func (w *OAuthGrantActivityWriter) finalFlush() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	w.flushAndReport(ctx)
}

// Close stops the flush loop after a final flush. It waits for the loop or ctx.
func (w *OAuthGrantActivityWriter) Close(ctx context.Context) error {
	if w == nil {
		return nil
	}
	w.stopOne.Do(func() { close(w.stop) })
	w.mu.Lock()
	started := w.started
	w.mu.Unlock()
	if !started {
		if ctx == nil {
			ctx = context.Background()
		}
		_, err := w.flush(ctx)
		return err
	}
	if ctx == nil {
		<-w.done
		return nil
	}
	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *OAuthGrantActivityWriter) flushAndReport(ctx context.Context) {
	count, err := w.flush(ctx)
	w.mu.Lock()
	dropped := w.dropped
	w.dropped = 0
	w.mu.Unlock()
	if w.logger == nil {
		return
	}
	if err != nil {
		w.logger.Warn("oauth_grant_activity_flush_failed",
			observability.String("stage", oauthStageBearer),
			oauthReasonAttr("activity_flush_failed"),
			observability.Int("update_count", count),
			observability.String("error", err.Error()))
	}
	if dropped > 0 {
		w.logger.Warn("oauth_grant_activity_dropped",
			observability.String("stage", oauthStageBearer),
			oauthReasonAttr("activity_queue_full"),
			observability.Int("event_count", dropped))
	}
}

func (w *OAuthGrantActivityWriter) flush(ctx context.Context) (int, error) {
	w.mu.Lock()
	updates := make([]domain.OAuthGrantActivity, 0, len(w.pending))
	for id, at := range w.pending {
		updates = append(updates, domain.OAuthGrantActivity{GrantID: id, At: at})
	}
	w.pending = make(map[uuid.UUID]time.Time)
	w.mu.Unlock()
	if len(updates) == 0 || w.store == nil {
		return len(updates), nil
	}
	if err := w.store.TouchGrantsLastUsed(ctx, updates); err != nil {
		w.requeue(updates)
		return len(updates), err
	}
	return len(updates), nil
}

func (w *OAuthGrantActivityWriter) requeue(updates []domain.OAuthGrantActivity) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, update := range updates {
		previous, exists := w.pending[update.GrantID]
		switch {
		case exists && !update.At.After(previous):
		case !exists && len(w.pending) >= oauthGrantActivityMaxPending:
			w.dropped++
		default:
			w.pending[update.GrantID] = update.At
		}
	}
}
