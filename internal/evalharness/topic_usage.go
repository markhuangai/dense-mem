package evalharness

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
)

type TopicUsage struct {
	UnknownTimeouts int64    `json:"unknown_timeouts,omitempty"`
	CostUSD         *float64 `json:"reported_cost_usd"`
	Priced          int64    `json:"priced_requests"`
	Logical         int64    `json:"logical"`
	Skipped         int64    `json:"skipped"`
	UnknownBatches  int64    `json:"unknown_batches"`
	Requests        int64    `json:"requests"`
	Retries         int64    `json:"retries"`
	Regenerations   int64    `json:"regenerations"`
	Failures        int64    `json:"failed_requests"`
	Timeouts        int64    `json:"timeouts"`
	Input           int64    `json:"reported_input"`
	Output          int64    `json:"reported_output"`
	Cached          int64    `json:"reported_cached"`
	CacheReports    int64    `json:"cached_reports"`
	Unknown         int64    `json:"unknown"`
	Partial         int64    `json:"partial"`
	Unreconciled    int64    `json:"unreconciled"`
	Unmatched       int64    `json:"unmatched_requests"`
}

// These identities are private to a single batch. Vector exchange IDs are
// generated independently from HTTP log IDs, so match on request bytes.
type topicReceipt struct {
	Assessment   string
	Attempt      int
	Exchange     string
	Participants []string
	Identity     struct {
		Hash string `json:"request_hash"`
	} `json:"request_identity"`
	Input, Output int64
	matched       bool
}
type topicBatch struct {
	ledgerHash string
	stage      *TopicUsage
	receipts   []topicReceipt
}

func (b *topicBatch) match(d Dispatch) bool {
	if d.RequestHash == "" || d.Ambiguous {
		b.stage.Unmatched++
		return false
	}
	var match *topicReceipt
	for i := range b.receipts {
		r := &b.receipts[i]
		if r.matched || r.Identity.Hash != d.RequestHash || len(r.Participants) == 0 {
			continue
		}
		if r.Exchange == "" && (r.Assessment == "" || d.Assessment != "" && r.Assessment != d.Assessment || d.Attempt > 0 && d.Attempt != r.Attempt) {
			continue
		}
		if match != nil {
			// Vector retries and outer equivalence retries are serial. The
			// latter restart at attempt one with a new assessment ID that
			// is absent from the Decision log. Consume in admission order.
			vectors := r.Exchange != "" && match.Exchange != ""
			equivalence := d.Stage == "evidence_equivalence" && d.Assessment == "" &&
				r.Exchange == "" && match.Exchange == "" && r.Assessment != match.Assessment
			if (vectors || equivalence) && slices.Equal(r.Participants, match.Participants) {
				continue
			}
			b.stage.Unmatched++
			return false
		}
		match = r
	}
	if match == nil {
		b.stage.Unmatched++
		return false
	}
	match.matched = true
	var in, out int64
	if d.Input != nil {
		in = *d.Input
	}
	if d.Output != nil {
		out = *d.Output
	}
	if match.Input != in || match.Output != out {
		b.stage.Unreconciled++
	}
	return true
}

// Use the same finalized participant counts as StageUsage. Read each scoped
// batch once, including exchanges that don't have an assessment outcome.
func (n *Native) readBatches(ctx context.Context, t *TopicReport, name string) error {
	tx, err := n.systemTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT b.batch_id::text,b.batch_kind,b.logical_count,b.skipped_count,
 a.calls+b.vector_calls,a.missing+CASE WHEN b.status='running' THEN 0 ELSE b.vector_calls-b.vector_reports END,a.partial,
 a.open+CASE WHEN b.status='running' THEN b.vector_calls-b.vector_reports ELSE 0 END,
 a.input+b.vector_input,a.output, a.regenerations,
 a.rate_retries+b.vector_calls-(SELECT count(DISTINCT x->'participants') FROM jsonb_array_elements(b.vector_exchanges) x),
 b.vector_calls=jsonb_array_length(b.vector_exchanges), b.status='running',coalesce(a.receipts,'[]'::jsonb)||b.vector_exchanges
 FROM topic_maintenance_batches b CROSS JOIN LATERAL (
 SELECT count(*) calls, count(*) FILTER(WHERE reconciled_at IS NULL) AS open,
 count(*) FILTER(WHERE reconciled_at IS NOT NULL AND coalesce(reported_input,0)+coalesce(reported_output,0)+coalesce(reported_total,0)=0) missing,
 count(*) FILTER(WHERE coalesce(reported_input,0)+coalesce(reported_output,0)+coalesce(reported_total,0)>0 AND
 (reported_input IS NULL OR reported_output IS NULL OR reported_total IS NULL OR
 reported_input+reported_output<>reported_total OR
 -- Decisions require both counts and can report zero output. Equivalence
 -- shares screen/verify call kinds with generation, so check its wire policy.
 ((reported_input=0 OR reported_output=0) AND coalesce(call_kind,'') NOT IN ('decision','decision:retry')
 AND coalesce(request_identity->>'policy','') <> 'evidence_equivalence'))) partial,
 coalesce(sum(reported_input),0) input,coalesce(sum(reported_output),0) output,
 count(*) FILTER(WHERE call_kind LIKE '%:regeneration' OR call_kind LIKE '%:retry') regenerations,
 count(*) FILTER(WHERE split_part(call_kind,':',2)='rate_limit_retry') rate_retries,
 jsonb_agg(jsonb_build_object('assessment',assessment_id,'attempt',attempt,'participants',participants,'call_kind',call_kind,
 'request_identity',request_identity,'input',reported_input,'output',reported_output) ORDER BY a.admitted_at,a.assessment_id,a.attempt) receipts
 FROM topic_maintenance_attempts a WHERE a.batch_id=b.batch_id AND NOT canceled_before_dispatch
 ) a WHERE (b.team_id,b.shared_space_id,b.space_generation)=($1::uuid,$2::uuid,$3::bigint)`, n.Scope.TeamID, n.Scope.SpaceID, n.Scope.Generation)
	if err != nil {
		return err
	}
	defer rows.Close()
	phase := t.phase(name)
	phase.Items = 0
	for rows.Next() {
		var id, kind string
		var logical, skipped *int64
		var calls, unknown, partial, open, input, output, regenerated, retries int64
		var consistent, running bool
		var raw []byte
		if err = rows.Scan(&id, &kind, &logical, &skipped, &calls, &unknown, &partial, &open, &input, &output, &regenerated, &retries, &consistent, &running, &raw); err != nil {
			return err
		}
		if t.batches[id] != nil {
			continue
		}
		if !consistent || retries < 0 {
			return errors.New("inconsistent Topic vector accounting")
		}
		u := phase.stage(kind)
		if logical == nil || skipped == nil || running {
			u.UnknownBatches++
		} else {
			u.Logical += *logical
			u.Skipped += *skipped
			phase.Items += *logical + *skipped
		}
		u.Requests += calls
		u.Input += input
		u.Output += output
		u.Unknown += unknown
		u.Partial += partial
		u.Unreconciled += open
		u.Regenerations += regenerated
		u.Retries += retries
		batch := &topicBatch{stage: u, ledgerHash: bytesHash(append([]byte(kind+":"), raw...))}
		if err = json.Unmarshal(raw, &batch.receipts); err != nil || int64(len(batch.receipts)) != calls {
			return errors.New("invalid maintenance exchange identities")
		}
		t.batches[id] = batch
	}
	return rows.Err()
}

func (p *TopicPhase) stage(name string) *TopicUsage {
	if p.Stages[name] == nil {
		p.Stages[name] = &TopicUsage{}
	}
	return p.Stages[name]
}

type Dispatch struct {
	Continuation, UnknownTimeout                  bool
	RequestHash, Assessment, Exchange, Invocation string
	Attempt                                       int
	Participants                                  int64
	Ambiguous                                     bool
	CostUSD                                       *float64
	Correlation, Batch, Operation, Stage          string
	Failed, Timeout, Retry, Regenerated           bool
	Input, Output, Cached, Total                  *int64
}

func (t *TopicReport) Background(batch, operation string) bool {
	return t != nil && (t.batches[batch] != nil || t.batches[operation] != nil)
}

// Bind only the echoed request IDs recorded by this job, including retries.
func (t *TopicReport) BindScoringCalls(initial *InitialMeasurements) {
	if initial == nil {
		return
	}
	if t.calls == nil {
		t.calls = map[string]string{}
	}
	for _, row := range initial.Outcomes {
		for _, attempt := range row.Transport {
			if attempt.Correlation != "" {
				t.calls[attempt.Correlation] = "scoring"
			}
		}
	}
}

func (t *TopicReport) UnmatchedPayloads(operation string, count int64) {
	if b := t.batches[operation]; b != nil {
		b.stage.Unmatched += count
		return
	}
	t.phase("unattributed").stage("decision").Unmatched += count
}

// Wire events cover foreground calls. For maintenance they enrich the
// durable records with failures and nullable cache counts, never a second bill.
func (t *TopicReport) Observe(d Dispatch) {
	if t == nil {
		return
	}
	b := t.batches[d.Batch]
	if b == nil {
		b = t.batches[d.Operation]
	}
	var u *TopicUsage
	if b != nil {
		u = b.stage
		if !b.match(d) {
			return
		}
	} else {
		phase := t.calls[opaqueReference(d.Correlation)]
		if phase == "" || d.Batch != "" {
			phase = "unattributed"
		}
		u = t.phase(phase).stage(d.Stage)
		if phase == "unattributed" || d.Ambiguous {
			u.Unmatched++
		}
		if !d.Continuation && !d.Retry && !d.Regenerated && d.Stage != "foreground_assignment" {
			if d.Participants > 0 {
				u.Logical += d.Participants
			} else {
				u.UnknownBatches++
			}
		}
		u.record(d)
	}
	u.addCost(d.CostUSD)
	if d.Failed {
		u.Failures++
	}
	if d.Timeout {
		u.Timeouts++
	} else if d.UnknownTimeout {
		u.UnknownTimeouts++
	}
	if b == nil && d.Retry {
		u.Retries++
	}
	if b == nil && d.Regenerated {
		u.Regenerations++
	}
	if d.Cached != nil && d.Input != nil && *d.Cached >= 0 && *d.Cached <= *d.Input {
		u.Cached += *d.Cached
		u.CacheReports++
	}
}
func (u *TopicUsage) addCost(cost *float64) {
	if cost == nil || *cost < 0 || math.IsNaN(*cost) || math.IsInf(*cost, 0) {
		return
	}
	if u.CostUSD == nil {
		u.CostUSD = new(float64)
	}
	*u.CostUSD += *cost
	u.Priced++
}

func (u *TopicUsage) record(d Dispatch) {
	u.Requests++
	valid := func(n *int64) bool { return n != nil && *n >= 0 }
	if valid(d.Input) {
		u.Input += *d.Input
	}
	if valid(d.Output) {
		u.Output += *d.Output
	}
	if !valid(d.Input) && !valid(d.Output) && !valid(d.Total) {
		u.Unknown++
		return
	}
	if !valid(d.Input) || (!strings.Contains(d.Stage, "embedding") && !valid(d.Output)) {
		u.Partial++
		return
	}
	total := *d.Input
	if valid(d.Output) {
		total += *d.Output
	}
	if d.Total != nil && *d.Total != total {
		u.Unreconciled++
	}
}

func (t *TopicReport) finish(r *Report) {
	for _, b := range t.batches {
		for _, r := range b.receipts {
			if !r.matched {
				b.stage.Unmatched++
			}
		}
	}
	if t.Probes != nil {
		t.Probes.Remember.summarize()
		t.Probes.Recall.summarize()
		return
	}
	p := t.phase("scoring")
	key := "ontology_off_scoring"
	if r.Identity.Condition == topicEnabled {
		key = "topics_enabled_scoring"
	}
	var completed int64
	for _, score := range r.Scores {
		if score.Completed {
			completed++
		}
		reader := p.stage("reader")
		reader.Logical++
		if len(score.AnswerAttempts) == 0 {
			reader.Skipped++
		}
		for _, a := range score.AnswerAttempts {
			reader.addCost(a.CostUSD)
			if a.Error != "" {
				reader.Failures++
			}
			if a.Timeout {
				reader.Timeouts++
			}
			if a.Retry {
				reader.Retries++
			} else if a.Regeneration > 0 {
				reader.Regenerations++
			}
			if a.UsageState == "unavailable" {
				reader.Requests++
				reader.Unknown++
				continue
			}
			reader.record(Dispatch{Stage: "reader", Input: new(int64(a.Input)), Output: new(int64(a.Output)), Total: new(int64(a.Total))})
			if a.Cached != nil && *a.Cached >= 0 && *a.Cached <= int64(a.Input) {
				reader.Cached += *a.Cached
				reader.CacheReports++
			}
		}
	}
	p.measure(r.Timings[key], completed)
	if r.Initial != nil {
		for _, out := range r.Initial.Outcomes {
			u := p.stage("recall")
			u.Logical++
			if out.Status == "unissued" || out.Status == "missing" {
				u.Skipped++
			}
			for _, a := range out.Transport {
				u.Requests++
				if a.Number > 1 {
					u.Retries++
				}
				if a.Failed {
					u.Failures++
				}
				if a.Timeout {
					u.Timeouts++
				}
			}
		}
	}
}

type ClientLatency struct {
	Count    int      `json:"count"`
	Failures int      `json:"failures"`
	Timeouts int      `json:"timeouts"`
	P50      *float64 `json:"p50_ms"`
	P95      *float64 `json:"p95_ms"`
	samples  []float64
}

func (l *ClientLatency) summarize() {
	slices.Sort(l.samples)
	n := len(l.samples)
	if n > 0 {
		l.P50 = &l.samples[(n-1)/2]
		l.P95 = &l.samples[(95*n-1)/100]
	}
}
