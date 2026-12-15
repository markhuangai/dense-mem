package observability

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"
)

const maxMCPIntervals = 64
const mcpStages = "decode validation invoke encode decision_policy query_embedding lexical join candidate_fetch rerank space_merge related_topics feedback_snapshot lock_wait replay_lookup partition duplicate_preparation assessment embedding topic_preparation commit failure_record session_staging extraction checkpoint page_read trace_read retraction feedback_write feedback_batch provider_wait provider_attempt backoff"
const mcpOutcomes = "success cancelled rpc_error tool_error missing_result"

type MCPObserver struct {
	tools   []string
	metrics *PrometheusMetrics
	exports *OTLP
}

func NewMCPObserver(tools []string, metrics DiscoverabilityMetrics, exports *OTLP) *MCPObserver {
	m, _ := metrics.(*PrometheusMetrics)
	return &MCPObserver{tools: slices.Clone(tools), metrics: m, exports: exports}
}

type mcpTimingKey struct{}

// MCPCall collects completed intervals shared by concurrent branches of one dispatch.
type MCPCall struct {
	observer  *MCPObserver
	logger    *slog.Logger
	tool      string
	start     time.Time
	detail    bool
	mu        sync.Mutex
	intervals []mcpInterval
	omitted   int
	closed    bool
}

type mcpInterval struct {
	Stage      string `json:"stage"`
	Outcome    string `json:"outcome"`
	Offset     int64  `json:"offset_us"`
	Duration   int64  `json:"duration_us"`
	start, end time.Time
}

func (o *MCPObserver) Start(ctx context.Context, tool string, start time.Time, logger *slog.Logger) (context.Context, *MCPCall) {
	if o == nil || !slices.Contains(o.tools, tool) {
		return ctx, nil
	}
	detail := logger != nil && logger.Enabled(ctx, slog.LevelDebug) || o.exports != nil && o.exports.tracer != nil
	if !detail && o.metrics == nil {
		return ctx, nil
	}
	call := &MCPCall{observer: o, logger: logger, tool: tool, start: start, detail: detail}
	return context.WithValue(ctx, mcpTimingKey{}, call), call
}

type MCPStage struct {
	call  *MCPCall
	name  string
	start time.Time
}

func StartMCPStage(ctx context.Context, name string) MCPStage {
	if ctx == nil {
		return MCPStage{}
	}
	c, _ := ctx.Value(mcpTimingKey{}).(*MCPCall)
	if c == nil || exportAllowed(name, mcpStages) == "other" {
		return MCPStage{}
	}
	if c.logger != nil && c.logger.Enabled(ctx, LevelTrace) {
		c.logger.Log(WithSinkSuppressed(ctx), LevelTrace, "mcp_stage_started", "tool", c.tool, "stage", name)
	}
	return MCPStage{call: c, name: name, start: time.Now()}
}

func RecordMCPStage(ctx context.Context, name string, start time.Time, err error) {
	if ctx == nil {
		return
	}
	c, _ := ctx.Value(mcpTimingKey{}).(*MCPCall)
	if c == nil || exportAllowed(name, mcpStages) == "other" {
		return
	}
	MCPStage{call: c, name: name, start: start}.Finish(err)
}

func (s MCPStage) Finish(err error) {
	if s.call != nil {
		s.End(string(readOutcome(err)))
	}
}

func (s MCPStage) End(outcome string) {
	if s.call == nil {
		return
	}
	end := time.Now()
	outcome = exportAllowed(outcome, "success error cancellation deadline_exceeded degraded partial")
	if m := s.call.observer.metrics; m != nil {
		m.operational.mcpStageDuration.WithLabelValues(s.call.tool, s.name, outcome).Observe(end.Sub(s.start).Seconds())
	}
	s.call.record(s.name, outcome, s.start, end)
}

func (c *MCPCall) record(name, outcome string, start, end time.Time) {
	if c == nil || !c.detail {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if len(c.intervals) == maxMCPIntervals {
		c.omitted++
		return
	}
	c.intervals = append(c.intervals, mcpInterval{Stage: name, Outcome: outcome, Offset: start.Sub(c.start).Microseconds(), Duration: end.Sub(start).Microseconds(), start: start, end: end})
}

func (c *MCPCall) Finish(ctx context.Context, end time.Time, outcome string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	intervals, omitted := c.intervals, c.omitted
	c.mu.Unlock()
	elapsed := end.Sub(c.start)
	outcome = exportAllowed(outcome, mcpOutcomes)
	if m := c.observer.metrics; m != nil {
		m.operational.mcpToolDuration.WithLabelValues(c.tool, outcome).Observe(elapsed.Seconds())
	}
	traceID := c.observer.exports.exportCall(c.tool, outcome, c.start, end, intervals, omitted)
	if c.logger != nil && c.logger.Enabled(ctx, slog.LevelDebug) {
		details := make([]map[string]any, 0, len(intervals))
		for _, v := range intervals {
			details = append(details, map[string]any{"stage": v.Stage, "outcome": v.Outcome, "offset_us": v.Offset, "duration_us": v.Duration})
		}
		attrs := []slog.Attr{slog.String("tool", c.tool), slog.String("application_outcome", outcome), slog.Int64("elapsed_us", elapsed.Microseconds()), slog.Any("intervals", details), slog.Int("omitted", omitted)}
		if traceID != "" {
			attrs = append(attrs, slog.String("trace_id", traceID))
		}
		c.logger.LogAttrs(WithSinkSuppressed(context.WithoutCancel(ctx)), slog.LevelDebug, "mcp_tool_timing", attrs...)
	}
}
