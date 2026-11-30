package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/markhuangai/dense-mem/internal/observability"
)

const (
	slowQuerySummaryWindow = time.Minute
	// slowQuerySummaryFingerprints bounds the statements summarized per
	// window; later statements are counted under slowQueryUntracked.
	slowQuerySummaryFingerprints = 256
	slowQueryUntracked           = "untracked"
	// slowQuerySummarySQLBytes keeps a summary record under the 16 KiB
	// operation-log metadata bound.
	slowQuerySummarySQLBytes = 12 * 1024
	slowQuerySummaryTick     = 15 * time.Second
)

// sqlFingerprint identifies a parameterized statement in slow-query events.
func sqlFingerprint(query string) string {
	sum := sha256.Sum256([]byte(query))
	return hex.EncodeToString(sum[:8])
}

type slowQueryEntry struct {
	sql        string
	count      int
	total, max time.Duration
}

// slowQuerySummarizer aggregates slow statements per fingerprint so the
// persisted operation log receives one WARN slow_postgres_query_summary per
// fingerprint per window instead of one record per statement.
type slowQuerySummarizer struct {
	logger observability.ContextLogProvider
	now    func() time.Time

	mu      sync.Mutex
	start   time.Time
	entries map[string]*slowQueryEntry
}

func newSlowQuerySummarizer(logger observability.ContextLogProvider) *slowQuerySummarizer {
	return &slowQuerySummarizer{logger: logger, now: time.Now, entries: map[string]*slowQueryEntry{}}
}

type slowQuerySummary struct {
	fingerprint string
	entry       slowQueryEntry
}

func (s *slowQuerySummarizer) record(query, fingerprint string, duration time.Duration) {
	s.mu.Lock()
	now := s.now()
	var closed []slowQuerySummary
	var closedStart time.Time
	if !s.start.IsZero() && !now.Before(s.start.Add(slowQuerySummaryWindow)) {
		closed, closedStart = s.takeLocked(), s.start
	}
	if s.start.IsZero() {
		s.start = now
	}
	entry := s.entries[fingerprint]
	if entry == nil {
		if len(s.entries) >= slowQuerySummaryFingerprints {
			fingerprint, query = slowQueryUntracked, ""
			entry = s.entries[fingerprint]
		}
		if entry == nil {
			entry = &slowQueryEntry{sql: query}
			s.entries[fingerprint] = entry
		}
	}
	entry.count++
	entry.total += duration
	entry.max = max(entry.max, duration)
	s.mu.Unlock()
	s.emit(context.Background(), closed, closedStart, slowQuerySummaryWindow)
}

// takeLocked removes the window's summaries and closes the window.
func (s *slowQuerySummarizer) takeLocked() []slowQuerySummary {
	summaries := make([]slowQuerySummary, 0, len(s.entries))
	for fingerprint, entry := range s.entries {
		summaries = append(summaries, slowQuerySummary{fingerprint: fingerprint, entry: *entry})
	}
	s.entries = map[string]*slowQueryEntry{}
	s.start = time.Time{}
	return summaries
}

// flush emits the current window once. With closedOnly it emits only a window
// that has already ended.
func (s *slowQuerySummarizer) flush(ctx context.Context, closedOnly bool) {
	s.mu.Lock()
	if s.start.IsZero() || closedOnly && s.now().Before(s.start.Add(slowQuerySummaryWindow)) {
		s.mu.Unlock()
		return
	}
	start := s.start
	length := min(s.now().Sub(start), slowQuerySummaryWindow)
	summaries := s.takeLocked()
	s.mu.Unlock()
	s.emit(ctx, summaries, start, length)
}

func (s *slowQuerySummarizer) emit(ctx context.Context, summaries []slowQuerySummary, start time.Time, length time.Duration) {
	ctx = context.WithoutCancel(ctx)
	seconds := max(int(length.Round(time.Second)/time.Second), 1)
	for _, summary := range summaries {
		sql, truncated := boundedSQLPrefix(summary.entry.sql, slowQuerySummarySQLBytes)
		s.logger.LogContext(ctx, slogLevelWarn, "slow_postgres_query_summary",
			observability.String("sql_fingerprint", summary.fingerprint),
			observability.String("sql", sql),
			observability.Int("sql_bytes", len(summary.entry.sql)),
			observability.Bool("sql_truncated", truncated),
			observability.Int("count", summary.entry.count),
			observability.Int("total_duration_ms", int(summary.entry.total/time.Millisecond)),
			observability.Int("max_duration_ms", int(summary.entry.max/time.Millisecond)),
			observability.String("window_start", start.UTC().Format(time.RFC3339)),
			observability.Int("window_seconds", seconds),
		)
	}
}

// boundedSQLPrefix returns at most limit bytes of sql without splitting a
// UTF-8 character.
func boundedSQLPrefix(sql string, limit int) (string, bool) {
	if len(sql) <= limit {
		return sql, false
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(sql[cut]) {
		cut--
	}
	return sql[:cut], true
}

func (d *DB) slowQuerySummaries() *slowQuerySummarizer {
	if d == nil || d.db == nil {
		return nil
	}
	if logger, ok := d.db.Config.Logger.(*sanitizingGORMLogger); ok {
		return logger.summaries
	}
	return nil
}

// RunSlowQuerySummaries emits each closed slow-query summary window until ctx
// ends. The returned channel closes when it stops.
func (d *DB) RunSlowQuerySummaries(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	summaries := d.slowQuerySummaries()
	go func() {
		defer close(done)
		if summaries == nil {
			return
		}
		ticker := time.NewTicker(slowQuerySummaryTick)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				summaries.flush(ctx, true)
			}
		}
	}()
	return done
}

// FlushSlowQuerySummaries emits the open slow-query summary window, if any.
func (d *DB) FlushSlowQuerySummaries(ctx context.Context) error {
	if summaries := d.slowQuerySummaries(); summaries != nil {
		summaries.flush(ctx, false)
	}
	return nil
}
