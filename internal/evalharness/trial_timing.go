package evalharness

import (
	"errors"
	"math"
	"sort"
	"time"

	"github.com/markhuangai/dense-mem/internal/observability"
)

// TrialTiming is numeric only. The question, policy and checkpoint bind the
// ordered calls; their correlation and exchange IDs stay in protected logs.
type TrialTiming struct {
	Version int          `json:"version"`
	Calls   []CallTiming `json:"calls"`
	ReaderWaitTiming
}

type ReaderWaitTiming struct {
	HTTPUS    int64 `json:"reader_http_us"`
	QueueUS   int64 `json:"reader_queue_us"`
	BackoffUS int64 `json:"reader_backoff_us"`
	Attempts  int   `json:"reader_attempts"`
	Retries   int   `json:"reader_retries"`
	Timeouts  int   `json:"reader_timeouts"`
}

func (r *ReaderWaitTiming) observeHTTP(d time.Duration) {
	if r != nil {
		r.Attempts++
		r.HTTPUS += d.Microseconds()
	}
}

type CallTiming struct {
	Tool             string `json:"tool"`
	Successful       bool   `json:"successful"`
	ClientUS         int64  `json:"client_us"`
	ServerUS         int64  `json:"server_us"`
	SQLOnly          int64  `json:"sql_only_us"`
	ProviderOnly     int64  `json:"provider_only_us"`
	Overlap          int64  `json:"overlap_us"`
	Application      int64  `json:"application_us"`
	Queue            int64  `json:"queue_us"`
	Backoff          int64  `json:"backoff_us"`
	Residual         int64  `json:"residual_us"`
	Statements       int    `json:"statements"`
	ProviderAttempts int    `json:"provider_attempts"`
	Embedding        int64  `json:"embedding_http_us"`
	Assessment       int64  `json:"assessment_http_us"`
	Rerank           int64  `json:"rerank_http_us"`
	Fusion           int64  `json:"fusion_us"`
	Selection        int64  `json:"selection_us"`
	Merge            int64  `json:"space_merge_us"`
}

func (t *TrialTiming) Validate(score CaseScore) error {
	if t == nil || t.Version != 1 && t.Version != 2 || len(t.Calls) < 1 || len(t.Calls) > 8 || len(t.Calls) != score.MemoryCalls || t.Attempts != score.ProviderCalls ||
		t.Attempts < 0 || t.Retries < 0 || t.Timeouts < 0 || t.Timeouts > t.Attempts || t.Retries > t.Attempts ||
		t.HTTPUS < 0 || t.BackoffUS < 0 || t.QueueUS < 0 || t.HTTPUS > int64(score.ElapsedMS*1000) || t.BackoffUS > int64(score.ElapsedMS*1000)-t.HTTPUS || t.QueueUS > int64(score.ElapsedMS*1000)-t.HTTPUS-t.BackoffUS {
		return errors.New("split reader timing unavailable or inconsistent")
	}
	for i, c := range t.Calls {
		maxSQL := observability.MaxSQLIntervals
		maxPhysical := 64
		if t.Version == 2 && c.Tool == "recall_memory" {
			maxSQL = observability.MaxRecallHopSQLIntervals
			maxPhysical = observability.MaxRecallHopIntervals
		}
		if score.TrialOutcome != nil && score.TrialOutcome.Version == 1 && score.Policy == "single" && i == 0 && c.Tool == "recall_memory" {
			maxSQL = observability.MaxRecallHopSQLIntervals
		}
		if t.Version == 2 && c.Tool == "trace_memory" && (c.Rerank != 0 || c.Assessment != 0) {
			return errors.New("unexpected Decision time in Trace")
		}
		if c.Tool != "recall_memory" && (i == 0 || c.Tool != "trace_memory") || c.ClientUS < 0 || c.ServerUS < 0 || c.ServerUS > (6*time.Hour).Microseconds() ||
			i == 0 && math.Abs(float64(c.ClientUS)-score.InitialMS*1000) > 1 ||
			c.Statements < 0 || c.Statements > maxSQL || c.ProviderAttempts < 0 || c.ProviderAttempts > maxPhysical ||
			c.Successful && c.Statements == 0 {
			return errors.New("invalid split call identity or incomplete measurement")
		}
		remaining := c.ServerUS
		for _, d := range []int64{c.SQLOnly, c.ProviderOnly, c.Overlap, c.Application, c.Queue, c.Backoff, c.Residual} {
			if d < 0 || d > remaining {
				return errors.New("invalid split elapsed time partition")
			}
			remaining -= d
		}
		if remaining != 0 || c.Embedding < 0 || c.Assessment < 0 || c.Rerank < 0 || c.Embedding > c.ServerUS || c.Assessment > c.ServerUS || c.Rerank > c.ServerUS ||
			c.Fusion < 0 || c.Selection < 0 || c.Merge < 0 || c.Fusion > c.ServerUS || c.Selection > c.ServerUS || c.Merge > c.ServerUS ||
			c.ProviderOnly+c.Overlap > c.Embedding+c.Assessment+c.Rerank || max(c.Embedding, c.Assessment, c.Rerank) > c.ProviderOnly+c.Overlap ||
			c.ProviderAttempts == 0 && c.Embedding+c.Assessment+c.Rerank != 0 || c.Statements == 0 && c.SQLOnly+c.Overlap != 0 {
			return errors.New("inconsistent split stage timing")
		}
	}
	return nil
}

type SuccessfulTimings struct {
	Version         string            `json:"version"`
	InitialSearch   *LatencyQuantiles `json:"initial_search,omitempty"`
	ReturnedRecall  *LatencyQuantiles `json:"returned_recall,omitempty"`
	TimeToAnswer    *LatencyQuantiles `json:"time_to_answer,omitempty"`
	TimeToFailure   *LatencyQuantiles `json:"time_to_failure,omitempty"`
	FailedAnswers   int               `json:"failed_answers,omitempty"`
	TimedOutAnswers int               `json:"timed_out_answers,omitempty"`
	ReaderTimeouts  int               `json:"reader_timeouts,omitempty"`
}
type LatencyQuantiles struct {
	P50 float64 `json:"p50_ms"`
	P95 float64 `json:"p95_ms"`
	P99 float64 `json:"p99_ms"`
}

func nearestRankTimes(values []float64) *LatencyQuantiles {
	if len(values) == 0 {
		return nil
	}
	sort.Float64s(values)
	quantile := func(p int) float64 { return values[(len(values)*p-1)/100] }
	return &LatencyQuantiles{P50: quantile(50), P95: quantile(95), P99: quantile(99)}
}

// A non-current required search can have no public degradation code.
// Keep its measured timing and true answer outcome, but not as a healthy
// returned-Recall sample.
func (s CaseScore) hasDegradedInitialHopSearch() bool {
	return s.Hop != nil && s.Hop.StopReason == "initial_degraded"
}

func successfulTimings(scores []CaseScore) *SuccessfulTimings {
	var search, returned, answer, failed []float64
	version := "split-timing-v1"
	var timedOutAnswers, readerTimeouts int
	for _, s := range scores {
		if s.Timing.Validate(s) != nil {
			continue
		}
		first := s.Timing.Calls[0]
		initialSearchUS := first.ServerUS
		if s.Rerank != nil && s.Rerank.InitialSearchUS != nil {
			initialSearchUS = *s.Rerank.InitialSearchUS
		}
		if s.Hop != nil {
			initialSearchUS = s.Hop.InitialSearchUS
		}
		if first.Successful && !s.hasDegradedInitialHopSearch() && (!s.Degraded || s.hasAttestedOptionalHopDegradation() || s.Rerank != nil && s.Rerank.OptionalFallbackOnly) {
			if s.Rerank != nil && s.Rerank.InitialSearchUS != nil || s.Timing.Version == 1 && (s.TrialOutcome == nil || s.Policy == "multi_turn" || s.Hop != nil) {
				search = append(search, float64(initialSearchUS)/1000)
			}
			returned = append(returned, s.InitialMS)
		}
		if s.Completed {
			answer = append(answer, s.FullMS)
		}
		if s.TrialOutcome != nil {
			if s.Timing.Version == 2 {
				version = "rerank-timing-v1"
			} else if version != "rerank-timing-v1" {
				version = "hop-timing-v1"
			}
			readerTimeouts += s.Timing.Timeouts
			if !s.Completed {
				failed = append(failed, s.FullMS)
				if s.TrialOutcome.ReaderTimedOut {
					timedOutAnswers++
				}
			}
		}
	}
	return &SuccessfulTimings{Version: version, InitialSearch: nearestRankTimes(search), ReturnedRecall: nearestRankTimes(returned), TimeToAnswer: nearestRankTimes(answer), TimeToFailure: nearestRankTimes(failed), FailedAnswers: len(failed), TimedOutAnswers: timedOutAnswers, ReaderTimeouts: readerTimeouts}
}
