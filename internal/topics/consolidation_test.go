package topics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	contract "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
)

// Fixed IDs keep every pair ordered left<right, as the PostgreSQL store requires.
const (
	consolidationS  = "10000000-0000-4000-8000-000000000001"
	consolidationC  = "10000000-0000-4000-8000-000000000002"
	consolidationX2 = "10000000-0000-4000-8000-000000000003"
	consolidationM  = "10000000-0000-4000-8000-000000000004"
	consolidationX  = "10000000-0000-4000-8000-000000000005"
	consolidationY  = "10000000-0000-4000-8000-000000000006"
	consolidationZ  = "10000000-0000-4000-8000-000000000007"
)

// Distinct claimed versions prove that pair events carry the versions the batch claimed.
var consolidationVersions = map[string]int64{
	consolidationS: 4, consolidationC: 1, consolidationX2: 2, consolidationM: 3,
	consolidationX: 5, consolidationY: 1, consolidationZ: 6,
}

func consolidationPair(left, right string) contract.TopicConsolidationPair {
	return contract.TopicConsolidationPair{
		Left:       contract.CommunityCandidate{ID: left, Version: consolidationVersions[left], Name: "left " + left},
		Right:      contract.CommunityCandidate{ID: right, Version: consolidationVersions[right], Name: "right " + right},
		Similarity: .97,
	}
}

type consolidationStoreCall struct {
	Left, Right string
	Merge       bool
}

type scriptedPairResult struct {
	result contract.TopicConsolidationResult
	err    error
}

// scriptedConsolidationRepo answers each store call from a script, as the PostgreSQL store would.
type scriptedConsolidationRepo struct {
	contract.TopicConsolidationRepository
	t      *testing.T
	script map[consolidationStoreCall]scriptedPairResult
	mu     sync.Mutex
	calls  []consolidationStoreCall
}

func (r *scriptedConsolidationRepo) CompleteTopicConsolidationPair(_ context.Context, _ contract.MaintenanceClaim, pair contract.TopicConsolidationPair, merge bool) (contract.TopicConsolidationResult, error) {
	call := consolidationStoreCall{Left: pair.Left.ID, Right: pair.Right.ID, Merge: merge}
	r.mu.Lock()
	r.calls = append(r.calls, call)
	r.mu.Unlock()
	scripted, ok := r.script[call]
	if !ok {
		r.t.Errorf("unexpected store call %+v", call)
		return contract.TopicConsolidationResult{}, errors.New("unexpected store call")
	}
	return scripted.result, scripted.err
}

func consolidationDecisions(equivalent ...string) (testDecisions, testDecisionSettings) {
	decisions := testDecisions(func(_ context.Context, request modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
		answers := make(map[string]modelprovider.DecisionAnswer, len(request.Groups))
		for _, group := range request.Groups {
			probability := .02
			if slices.Contains(equivalent, group.Reference) {
				probability = .99
			}
			answers[group.Questions[0].Name] = modelprovider.DecisionAnswer{Type: modelprovider.DecisionPredicate, Probability: &probability}
		}
		return modelprovider.DecisionResult{Answers: answers}, nil
	})
	return decisions, testDecisionSettings{Revision: "fixture-policy", Effective: domain.DecisionTasks{TopicAssignment: true}}
}

type maintenanceLogHarness struct {
	console *bytes.Buffer
	sink    *captureLogSink
	maint   *equivalenceMaintenanceRepo
	claim   contract.MaintenanceClaim
	err     error
}

// runMaintenanceBatch drives the real service with a real root logger and passes the
// returned error through the real scheduler logging path, as production does.
func runMaintenanceBatch(t *testing.T, level slog.Level, secret string, deps MaintenanceDependencies, work maintenanceWork) *maintenanceLogHarness {
	t.Helper()
	h := &maintenanceLogHarness{console: &bytes.Buffer{}, sink: &captureLogSink{}, maint: &equivalenceMaintenanceRepo{}}
	var secrets []string
	if secret != "" {
		secrets = append(secrets, secret)
	}
	protector := observability.NewCredentialProtector(secrets...)
	root := observability.NewConsoleWithProtector(level, protector, h.console)
	require.NoError(t, root.AttachSink(h.sink))
	deps.Repository = h.maint
	deps.DefaultModel = "fixture-model"
	deps.ProviderTimeout = 5 * time.Second
	deps.Logger = root.ContextSlog()
	deps.Diagnostics = MaintenanceDiagnostics(h.sink, protector, root.ContextSlog())
	service := NewMaintenanceService(deps)
	work.claim.ID, work.claim.RunID, work.claim.WindowID = uuid.NewString(), uuid.NewString(), uuid.NewString()
	work.claim.TeamID, work.claim.SpaceID, work.claim.Generation = uuid.NewString(), uuid.NewString(), 1
	work.claim.LeaseUntil = time.Now().UTC().Add(time.Minute)
	work.policy = domain.TopicMaintenanceConfig{Model: "fixture-model", ContextWindowTokens: 300000}
	h.claim = work.claim
	h.err = service.executeBatch(t.Context(), work)
	NewMaintenanceScheduler(service, root.ContextSlog()).logTurnFailure(t.Context(), h.err)
	return h
}

func (h *maintenanceLogHarness) events(t *testing.T) []map[string]any {
	t.Helper()
	var events []map[string]any
	for line := range bytes.SplitSeq(bytes.TrimSpace(h.console.Bytes()), []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var fields map[string]any
		require.NoError(t, json.Unmarshal(line, &fields))
		events = append(events, fields)
	}
	return events
}

func eventsNamed(events []map[string]any, name string) []map[string]any {
	var matched []map[string]any
	for _, event := range events {
		if event["msg"] == name {
			matched = append(matched, event)
		}
	}
	return matched
}

func (h *maintenanceLogHarness) requireCorrelation(t *testing.T, event map[string]any) {
	t.Helper()
	require.Equal(t, h.claim.TeamID, event["team_id"])
	require.Equal(t, h.claim.RunID, event["run_id"])
	require.Equal(t, h.claim.ID, event["batch_id"])
}

func (h *maintenanceLogHarness) requireNoFailureSignals(t *testing.T) {
	t.Helper()
	require.Empty(t, h.maint.completedCode)
	require.Empty(t, h.maint.recordedCode, "an item outcome must not record a run failure")
	for _, event := range h.events(t) {
		require.NotEqual(t, "ERROR", event["level"], "unexpected ERROR line %v", event)
		require.NotEqual(t, "topic maintenance failed", event["msg"])
	}
	for _, record := range h.sink.records {
		require.False(t, strings.HasPrefix(record.Message, "topic_failure_"), "unexpected failure capture %s", record.Message)
	}
}

func (h *maintenanceLogHarness) requireSchedulerFailure(t *testing.T, code, stage string) {
	t.Helper()
	failed := eventsNamed(h.events(t), "topic maintenance failed")
	require.Len(t, failed, 1)
	require.Equal(t, "ERROR", failed[0]["level"])
	require.Equal(t, code, failed[0]["error_code"])
	require.Equal(t, stage, failed[0]["stage"])
	h.requireCorrelation(t, failed[0])
}

func (h *maintenanceLogHarness) requireFailureCapture(t *testing.T, stage string) {
	t.Helper()
	captured := false
	for _, record := range h.sink.records {
		if record.Message == "topic_failure_capture" {
			captured = true
			require.Equal(t, stage, record.Attrs["stage"])
			require.Equal(t, h.claim.RunID, record.Attrs["reference_id"])
		}
	}
	require.True(t, captured, "a genuine failure must capture diagnostics")
}

func requirePairEvent(t *testing.T, event map[string]any, left, right string) {
	t.Helper()
	require.Equal(t, left, event["left_topic_id"])
	require.Equal(t, right, event["right_topic_id"])
	require.EqualValues(t, consolidationVersions[left], event["left_topic_version"])
	require.EqualValues(t, consolidationVersions[right], event["right_topic_version"])
}

func requireConsolidationCounts(t *testing.T, event map[string]any, merged, recorded, deferred, reassessment, failed, unprocessed int) {
	t.Helper()
	require.EqualValues(t, merged, event["merged_count"])
	require.EqualValues(t, recorded, event["recorded_count"])
	require.EqualValues(t, deferred, event["deferred_count"])
	require.EqualValues(t, reassessment, event["reassessment_pending_count"])
	require.EqualValues(t, failed, event["failed_count"])
	require.EqualValues(t, unprocessed, event["unprocessed_count"])
	require.EqualValues(t, merged+recorded+deferred+reassessment+failed+unprocessed, event["pair_count"])
}

func TestTopicConsolidationDefersPairsTouchingInBatchMerge(t *testing.T) {
	const s, c, x2, m, x, y, z = consolidationS, consolidationC, consolidationX2, consolidationM, consolidationX, consolidationY, consolidationZ
	pairs := []contract.TopicConsolidationPair{
		consolidationPair(s, c), consolidationPair(s, m), consolidationPair(s, x), consolidationPair(x2, m), consolidationPair(y, z),
	}
	t.Run("split decision leaves untouched seeds pending", func(t *testing.T) {
		store := &scriptedConsolidationRepo{t: t}
		_, settings := consolidationDecisions()
		decisions := testDecisions(func(ctx context.Context, request modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
			require.Len(t, request.Groups, 2)
			capture := modelprovider.DecisionAccountingFromContext(ctx)
			receipt := modelprovider.DecisionReceipt{Batch: 1, Attempt: 1, EstimatedInputTokens: 20, References: []string{request.Groups[0].Reference}}
			call, err := capture.BeforeDecisionExchange(ctx, receipt)
			require.NoError(t, err)
			require.NoError(t, modelprovider.NotifyAdmission(call))
			require.NoError(t, capture.AfterDecisionExchange(call, receipt, false))
			return modelprovider.DecisionResult{}, context.DeadlineExceeded
		})
		h := runMaintenanceBatch(t, slog.LevelInfo, "", MaintenanceDependencies{Consolidation: store, Decisions: decisions, DecisionSettings: settings}, maintenanceWork{claim: contract.MaintenanceClaim{Kind: "consolidation", Subjects: []contract.MaintenanceSubject{{ID: s, Peer: c}, {ID: s, Peer: m}}}, pairs: pairs[:2]})
		require.ErrorIs(t, h.err, context.DeadlineExceeded)
		require.Equal(t, []bool{false}, h.maint.finishedSeeds)
		require.Empty(t, store.calls)
	})
	run := func(t *testing.T, level slog.Level) (*maintenanceLogHarness, *scriptedConsolidationRepo) {
		t.Helper()
		store := &scriptedConsolidationRepo{t: t, script: map[consolidationStoreCall]scriptedPairResult{
			// A refused merge still reports the refused pair (postgres/consolidation.go:297); it must not seed deferral.
			{s, c, true}:  {result: contract.TopicConsolidationResult{SurvivorID: s, RetiredID: c}, err: contract.ErrConflict},
			{s, c, false}: {},
			{s, m, true}:  {result: contract.TopicConsolidationResult{SurvivorID: s, RetiredID: m, MovedMemberships: 2, RetiredMemberships: 2}},
			{y, z, false}: {},
		}}
		decisions, settings := consolidationDecisions(s+":"+c, s+":"+m, s+":"+x)
		h := runMaintenanceBatch(t, level, "", MaintenanceDependencies{Consolidation: store, Decisions: decisions, DecisionSettings: settings},
			maintenanceWork{claim: contract.MaintenanceClaim{Kind: "consolidation"}, pairs: pairs})
		require.NoError(t, h.err)
		require.Equal(t, []consolidationStoreCall{{s, c, true}, {s, c, false}, {s, m, true}, {y, z, false}}, store.calls,
			"only pairs untouched by the committed merge reach the store")
		require.Equal(t, []bool{false}, h.maint.finishedSeeds, "deferred seeds must stay pending")
		h.requireNoFailureSignals(t)
		return h, store
	}

	h, _ := run(t, slog.LevelInfo)
	events := h.events(t)
	// Both the refused merge (S,C) and the non-equivalent (Y,Z) log WARN merge_rejected, in pair order.
	rejected := eventsNamed(events, "topic_dedup.merge_rejected")
	require.Len(t, rejected, 2)
	requirePairEvent(t, rejected[0], s, c)
	require.Equal(t, "WARN", rejected[0]["level"])
	require.Equal(t, "merge_bound_or_hierarchy_conflict", rejected[0]["reason"])
	require.Equal(t, s, rejected[0]["survivor_topic_id"], "the refused merge still reports its pair IDs")
	requirePairEvent(t, rejected[1], y, z)
	require.Equal(t, "WARN", rejected[1]["level"])
	require.EqualValues(t, .02, rejected[1]["decision_probability"], "below the merge threshold, so not equivalent")
	require.Empty(t, rejected[1]["reason"])
	committed := eventsNamed(events, "topic_dedup.merge_committed")
	require.Len(t, committed, 1)
	requirePairEvent(t, committed[0], s, m)
	deferred := eventsNamed(events, "topic_dedup.merge_deferred")
	require.Len(t, deferred, 2)
	for i, want := range [][2]string{{s, x}, {x2, m}} {
		line := deferred[i]
		require.Equal(t, "INFO", line["level"])
		h.requireCorrelation(t, line)
		requirePairEvent(t, line, want[0], want[1])
		require.Equal(t, "topic_dedup_merge", line["stage"])
		require.Equal(t, "merged_in_batch", line["reason"])
		require.NotContains(t, line, "error")
		// Reconstruct the superseding merge from the captured lines alone.
		var superseding map[string]any
		for _, merge := range committed {
			if merge["survivor_topic_id"] == line["superseding_survivor_topic_id"] && merge["retired_topic_id"] == line["superseding_retired_topic_id"] {
				superseding = merge
			}
		}
		require.NotNil(t, superseding, "deferred pair %v must name a committed merge", want)
		touched := []any{superseding["survivor_topic_id"], superseding["retired_topic_id"]}
		require.True(t, slices.Contains(touched, line["left_topic_id"]) || slices.Contains(touched, line["right_topic_id"]))
	}
	batches := eventsNamed(events, "topic_dedup.batch_completed")
	require.Len(t, batches, 1)
	require.Equal(t, "INFO", batches[0]["level"])
	require.Empty(t, batches[0]["failure_code"])
	require.Equal(t, true, batches[0]["seeds_pending"])
	requireConsolidationCounts(t, batches[0], 1, 2, 2, 0, 0, 0)
	sinkEvents := map[string]int{}
	for _, record := range h.sink.records {
		if record.Message == "topic_dedup.merge_deferred" || record.Message == "topic_dedup.batch_completed" {
			require.Equal(t, "INFO", record.Severity)
			require.Equal(t, h.claim.TeamID, record.TeamID)
			sinkEvents[record.Message]++
		}
	}
	require.Equal(t, map[string]int{"topic_dedup.merge_deferred": 2, "topic_dedup.batch_completed": 1}, sinkEvents)

	t.Run("WARN threshold omits the deferral diagnosis", func(t *testing.T) {
		h, _ := run(t, slog.LevelWarn)
		events := h.events(t)
		require.Empty(t, eventsNamed(events, "topic_dedup.merge_deferred"), "INFO is the minimum level for this diagnosis")
		require.Empty(t, eventsNamed(events, "topic_dedup.batch_completed"))
	})

	t.Run("membership reassessment does not seed deferral", func(t *testing.T) {
		store := &scriptedConsolidationRepo{t: t, script: map[consolidationStoreCall]scriptedPairResult{
			// The store keeps the survivor but clears the retired Topic (postgres/consolidation.go:489-493).
			{s, m, true}:  {result: contract.TopicConsolidationResult{SurvivorID: s, ReassessmentRequired: true}},
			{s, y, false}: {},
		}}
		decisions, settings := consolidationDecisions(s + ":" + m)
		h := runMaintenanceBatch(t, slog.LevelInfo, "", MaintenanceDependencies{Consolidation: store, Decisions: decisions, DecisionSettings: settings},
			maintenanceWork{claim: contract.MaintenanceClaim{Kind: "consolidation"}, pairs: []contract.TopicConsolidationPair{consolidationPair(s, m), consolidationPair(s, y)}})
		require.NoError(t, h.err)
		require.Equal(t, []consolidationStoreCall{{s, m, true}, {s, y, false}}, store.calls)
		require.Equal(t, []bool{false}, h.maint.finishedSeeds)
		h.requireNoFailureSignals(t)
		events := h.events(t)
		require.Empty(t, eventsNamed(events, "topic_dedup.merge_deferred"))
		batches := eventsNamed(events, "topic_dedup.batch_completed")
		require.Len(t, batches, 1)
		requireConsolidationCounts(t, batches[0], 0, 1, 0, 1, 0, 0)
	})
}

func TestTopicConsolidationStaleOutsideInBatchMergeFails(t *testing.T) {
	const s, m, x, y, z = consolidationS, consolidationM, consolidationX, consolidationY, consolidationZ
	const secret = "consolidation-stale-fixture-secret"
	staleErr := fmt.Errorf("%w: revised by a concurrent writer holding %s", contract.ErrSourceStale, secret)
	merged := scriptedPairResult{result: contract.TopicConsolidationResult{SurvivorID: s, RetiredID: m, MovedMemberships: 1}}
	for _, tc := range []struct {
		name       string
		pairs      []contract.TopicConsolidationPair
		equivalent []string
		script     map[consolidationStoreCall]scriptedPairResult
		calls      []consolidationStoreCall
		merged     int
	}{
		{
			name:   "without an earlier merge",
			pairs:  []contract.TopicConsolidationPair{consolidationPair(y, z)},
			script: map[consolidationStoreCall]scriptedPairResult{{y, z, false}: {err: staleErr}},
			calls:  []consolidationStoreCall{{y, z, false}},
		},
		{
			name:       "after an earlier merge",
			pairs:      []contract.TopicConsolidationPair{consolidationPair(s, m), consolidationPair(y, z)},
			equivalent: []string{s + ":" + m},
			script:     map[consolidationStoreCall]scriptedPairResult{{s, m, true}: merged, {y, z, false}: {err: staleErr}},
			calls:      []consolidationStoreCall{{s, m, true}, {y, z, false}},
			merged:     1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &scriptedConsolidationRepo{t: t, script: tc.script}
			decisions, settings := consolidationDecisions(tc.equivalent...)
			h := runMaintenanceBatch(t, slog.LevelInfo, secret, MaintenanceDependencies{Consolidation: store, Decisions: decisions, DecisionSettings: settings},
				maintenanceWork{claim: contract.MaintenanceClaim{Kind: "consolidation"}, pairs: tc.pairs})
			require.ErrorIs(t, h.err, contract.ErrSourceStale)
			require.Equal(t, tc.calls, store.calls, "an unrelated stale pair is never deferred")
			require.Equal(t, []bool{false}, h.maint.finishedSeeds)
			require.Equal(t, "stale_input", h.maint.completedCode)
			require.Equal(t, "stale_input", h.maint.recordedCode)
			events := h.events(t)
			require.Empty(t, eventsNamed(events, "topic_dedup.merge_deferred"))
			rejected := eventsNamed(events, "topic_dedup.merge_rejected")
			require.Len(t, rejected, 1)
			require.Equal(t, "WARN", rejected[0]["level"])
			h.requireCorrelation(t, rejected[0])
			requirePairEvent(t, rejected[0], y, z)
			require.Equal(t, "stale_input", rejected[0]["reason"])
			require.NotEmpty(t, rejected[0]["error"])
			batches := eventsNamed(events, "topic_dedup.batch_completed")
			require.Len(t, batches, 1)
			require.Equal(t, "ERROR", batches[0]["level"])
			require.Equal(t, "stale_input", batches[0]["failure_code"])
			require.Equal(t, true, batches[0]["seeds_pending"])
			requireConsolidationCounts(t, batches[0], tc.merged, 0, 0, 0, 1, 0)
			h.requireSchedulerFailure(t, "stale_input", "topic_consolidation")
			h.requireFailureCapture(t, "topic_consolidation")
			require.NotContains(t, h.console.String(), secret)
			for _, record := range h.sink.records {
				encoded, err := json.Marshal(record)
				require.NoError(t, err)
				require.NotContains(t, string(encoded), secret, "record %s must be redacted", record.Message)
			}
		})
	}

	t.Run("provider failure keeps precedence over deferral", func(t *testing.T) {
		transport := testTransport(func(ctx context.Context, request modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
			var pair contract.TopicConsolidationPair
			if err := json.Unmarshal([]byte(request.Messages[1].Content), &pair); err != nil {
				return modelprovider.StructuredResult{}, err
			}
			switch pair.Left.ID + ":" + pair.Right.ID {
			case s + ":" + m:
				// Production transports report durable admission before returning a success.
				if err := modelprovider.NotifyAdmission(ctx); err != nil {
					return modelprovider.StructuredResult{}, err
				}
				return modelprovider.StructuredResult{Content: `{"equivalent":true}`}, nil
			case s + ":" + x:
				return modelprovider.StructuredResult{}, &modelprovider.ProviderError{Provider: "openai", StatusCode: 504,
					FailureClass: modelprovider.ProviderFailureClassTimeout, Message: "upstream timeout"}
			}
			return modelprovider.StructuredResult{}, fmt.Errorf("unexpected pair %s:%s", pair.Left.ID, pair.Right.ID)
		})
		store := &scriptedConsolidationRepo{t: t, script: map[consolidationStoreCall]scriptedPairResult{{s, m, true}: merged}}
		h := runMaintenanceBatch(t, slog.LevelInfo, "", MaintenanceDependencies{Consolidation: store,
			Placement: CommunityAssessor{Transport: transport, Limits: assessor.DefaultSemanticAssessmentLimits()}},
			maintenanceWork{claim: contract.MaintenanceClaim{Kind: "consolidation"}, pairs: []contract.TopicConsolidationPair{consolidationPair(s, m), consolidationPair(s, x)}})
		var providerErr *modelprovider.ProviderError
		require.ErrorAs(t, h.err, &providerErr)
		require.Equal(t, []consolidationStoreCall{{s, m, true}}, store.calls, "a failed assessment never reaches the store")
		require.Equal(t, "timeout", h.maint.completedCode)
		require.Equal(t, "timeout", h.maint.recordedCode)
		events := h.events(t)
		require.Empty(t, eventsNamed(events, "topic_dedup.merge_deferred"), "provider failures take precedence over deferral")
		rejected := eventsNamed(events, "topic_dedup.merge_rejected")
		require.Len(t, rejected, 1)
		require.Equal(t, "WARN", rejected[0]["level"])
		h.requireCorrelation(t, rejected[0])
		requirePairEvent(t, rejected[0], s, x)
		require.Equal(t, h.claim.SpaceID, rejected[0]["space_id"])
		require.Equal(t, "topic_dedup_merge", rejected[0]["stage"])
		require.Equal(t, "timeout", rejected[0]["reason"])
		require.NotEmpty(t, rejected[0]["error"])
		require.NotContains(t, rejected[0], "equivalent")
		require.NotContains(t, rejected[0], "decision_probability")
		batches := eventsNamed(events, "topic_dedup.batch_completed")
		require.Len(t, batches, 1)
		require.Equal(t, "timeout", batches[0]["failure_code"])
		requireConsolidationCounts(t, batches[0], 1, 0, 0, 0, 1, 0)
		h.requireSchedulerFailure(t, "timeout", "topic_consolidation")
	})
}
