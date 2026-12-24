package topics

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
)

type communityCacheSource struct {
	modelprovider.DecisionSettings
	reads int
}

func (s *communityCacheSource) ReadPromptCache(context.Context) modelprovider.PromptCache {
	s.reads++
	return modelprovider.PromptCache{Verified: true, Enabled: s.reads == 1}
}

type communityTestTransport struct {
	cache  []bool
	bodies []string
	calls  int
}

func (p *communityTestTransport) Complete(ctx context.Context, request modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
	p.cache = append(p.cache, modelprovider.CachePolicy(ctx).Enabled)
	response := p.bodies[p.calls]
	p.calls++
	return modelprovider.StructuredResult{Content: response}, nil
}

func TestCommunityPlacementAcceptsOnlySuppliedParent(t *testing.T) {
	parent := "1590f5eb-d4de-4794-8042-dfd4207b84f1"
	transport := &communityTestTransport{bodies: []string{
		`{"parent_id":"0feb8b44-b851-4535-9d7e-40d014743fee"}`,
		`{"parent_id":"` + parent + `"}`,
	}}
	source := &communityCacheSource{}
	service := CommunityAssessor{Settings: source, Transport: transport, Limits: assessor.SemanticAssessmentLimits{}}
	outcome, err := service.Assess(context.Background(), uuid.NewString(), contract.CommunityInput{
		Topic:      contract.CommunityCandidate{ID: uuid.NewString(), Version: 1, Name: "Rollback drills"},
		Candidates: []contract.CommunityCandidate{{ID: parent, Version: 1, Name: "Release readiness"}},
	}, "fixture")
	require.NoError(t, err)
	require.Equal(t, "placed", outcome.Status)
	require.Equal(t, parent, outcome.ParentID)
	require.Equal(t, 2, transport.calls)
	require.Equal(t, 1, source.reads)
	require.Equal(t, []bool{true, true}, transport.cache)
}

func TestCommunityPlacementWithoutCandidatesIsStandalone(t *testing.T) {
	service := CommunityAssessor{}
	outcome, err := service.Assess(context.Background(), uuid.NewString(), contract.CommunityInput{
		Topic: contract.CommunityCandidate{ID: uuid.NewString(), Version: 1, Name: "Rollback drills"},
	}, "fixture")
	require.NoError(t, err)
	require.Equal(t, "standalone", outcome.Status)
	require.NotEmpty(t, outcome.InputHash)
}

func TestCommunityBatchUsesOneValidatedDecision(t *testing.T) {
	parents := []string{uuid.NewString(), uuid.NewString()}
	inputs := make([]contract.CommunityInput, len(parents))
	for i := range inputs {
		inputs[i] = contract.CommunityInput{Topic: contract.CommunityCandidate{ID: uuid.NewString(), Version: 1, Name: "Specific"},
			Candidates: []contract.CommunityCandidate{{ID: parents[i], Version: 1, Name: "Broader"}}}
	}
	calls := 0
	complete := true
	service := CommunityAssessor{Settings: communityDecisionFixture{}, Decisions: testDecisions(func(_ context.Context, request modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
		calls++
		require.Len(t, request.Groups, 2)
		confidence := .9
		answers := map[string]modelprovider.DecisionAnswer{
			"parent_0": {Type: modelprovider.DecisionChoice, Choice: parents[0], Confidence: &confidence, Probabilities: map[string]float64{"standalone": .2, parents[0]: .8}},
		}
		if complete {
			answers["parent_1"] = modelprovider.DecisionAnswer{Type: modelprovider.DecisionChoice, Choice: parents[1], Confidence: &confidence, Probabilities: map[string]float64{"standalone": .201, parents[1]: .799}}
		}
		return modelprovider.DecisionResult{Answers: answers}, nil
	})}
	outcomes, failures, err := service.AssessBatch(t.Context(), uuid.NewString(), inputs, "fixture")
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.NoError(t, failures[0])
	require.NoError(t, failures[1])
	require.Equal(t, parents[0], outcomes[0].ParentID)
	require.Equal(t, "standalone", outcomes[1].Status)

	complete = false
	outcomes, failures, err = service.AssessBatch(t.Context(), uuid.NewString(), inputs, "fixture")
	require.NoError(t, err)
	require.Error(t, failures[0])
	require.Error(t, failures[1])
	require.Empty(t, outcomes[0].ParentID)
	require.Empty(t, outcomes[1].ParentID)
}

func TestCommunityPlacementRejectsWindowWithoutProviderInputCapacity(t *testing.T) {
	service := CommunityAssessor{contextWindow: 1}
	input := contract.CommunityInput{
		Topic:      contract.CommunityCandidate{ID: uuid.NewString(), Version: 1, Name: "Rollback drills"},
		Candidates: []contract.CommunityCandidate{{ID: uuid.NewString(), Version: 1, Name: "Release readiness"}},
	}
	outcome, err := service.Assess(t.Context(), uuid.NewString(), input, "fixture")
	require.ErrorIs(t, err, contract.ErrConfiguration)
	require.Empty(t, outcome.ParentID)
}

type communityDecisionFixture struct {
	answer modelprovider.DecisionAnswer
	err    error
}

func (f communityDecisionFixture) DecisionRuntimeConfig(context.Context) (domain.DecisionRuntimeConfig, error) {
	return domain.DecisionRuntimeConfig{Revision: "fixture-policy", Effective: domain.DecisionTasks{CommunityPlacement: true}}, nil
}

func (f communityDecisionFixture) Decide(context.Context, modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
	return modelprovider.DecisionResult{Answers: map[string]modelprovider.DecisionAnswer{"parent": f.answer}}, f.err
}

func TestCommunityPlacementDecisionUsesAuthoritativeThreshold(t *testing.T) {
	parent := uuid.NewString()
	input := contract.CommunityInput{
		Topic:      contract.CommunityCandidate{ID: uuid.NewString(), Version: 1, Name: "Rollback drills"},
		Candidates: []contract.CommunityCandidate{{ID: parent, Version: 1, Name: "Release readiness"}},
	}
	unavailable := errors.New("decision provider unavailable")
	for _, tc := range []struct {
		name, choice, method, status, expectedParent string
		parentProbability                            float64
		err                                          error
	}{
		{name: "clear parent", choice: parent, parentProbability: .999, method: "decision", status: "placed", expectedParent: parent},
		{name: "clear standalone", choice: "standalone", parentProbability: .001, method: "decision", status: "standalone"},
		{name: "threshold parent", choice: parent, parentProbability: .8, method: "decision", status: "placed", expectedParent: parent},
		{name: "below threshold", choice: parent, parentProbability: .799, method: "decision", status: "standalone"},
		{name: "budget", err: modelprovider.ErrDecisionInputBudgetExceeded},
		{name: "outage", err: unavailable},
		{name: "invalid parent", choice: "foreign", parentProbability: .999},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			teamID := uuid.NewString()
			ctx := observability.WithExchangeScope(t.Context(), observability.ExchangeScope{TeamID: teamID})
			confidence := 1.0
			provider := communityDecisionFixture{err: tc.err, answer: modelprovider.DecisionAnswer{
				Type: modelprovider.DecisionChoice, Choice: tc.choice, Confidence: &confidence,
				Probabilities: map[string]float64{parent: tc.parentProbability, "standalone": 1 - tc.parentProbability},
			}}
			generation := &communityTestTransport{bodies: []string{"{\"parent_id\":\"\"}"}}
			service := CommunityAssessor{Decisions: provider, Settings: provider, Transport: generation, Logger: logger, contextWindow: 1}
			outcome, err := service.Assess(ctx, uuid.NewString(), input, "fixture")
			if tc.method == "" {
				require.ErrorContains(t, err, "community placement decision")
				if tc.err != nil {
					require.ErrorIs(t, err, tc.err)
				}
				if errors.Is(tc.err, modelprovider.ErrDecisionInputBudgetExceeded) {
					require.Contains(t, logs.String(), `"reason_code":"decision_input_budget_exceeded"`)
					require.Contains(t, logs.String(), `"generation_triggered":false`)
					require.Contains(t, logs.String(), `"team_id":"`+teamID+`"`)
				}
				require.Zero(t, generation.calls)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.method, outcome.Method)
			require.Equal(t, tc.status, outcome.Status)
			require.Equal(t, tc.expectedParent, outcome.ParentID)
			require.Equal(t, tc.method == "generation", generation.calls == 1)
			require.Contains(t, logs.String(), `"team_id":"`+teamID+`"`)
			require.Contains(t, logs.String(), `"policy_mode":"authoritative_closed_set"`)
			require.Contains(t, logs.String(), `"threshold":0.8`)
			require.Contains(t, logs.String(), `"choice":"`+tc.choice+`"`)
			require.Contains(t, logs.String(), fmt.Sprintf(`"winner_probability":%s`, strconv.FormatFloat(map[string]float64{parent: tc.parentProbability, "standalone": 1 - tc.parentProbability}[tc.choice], 'f', -1, 64)))
			require.Contains(t, logs.String(), `"generation_triggered":false`)
		})
	}
}

type communityItemCall struct {
	TopicID, ParentID, Status, Failure string
	Conflict                           *contract.CommunityConflict
}

// scriptedCommunityBatchRepo implements the batch interface, so stage 3 uses placeCommunityBatch.
type scriptedCommunityBatchRepo struct {
	contract.CommunityRepository
	respond func(communityItemCall) error
	calls   []communityItemCall
}

func (r *scriptedCommunityBatchRepo) ClaimCommunities(context.Context, contract.MaintenanceTurn, string, time.Time) ([]contract.CommunityInput, *contract.MaintenanceClaim, error) {
	return nil, nil, nil
}

func (r *scriptedCommunityBatchRepo) CompleteCommunityItem(_ context.Context, claim contract.MaintenanceClaim, input contract.CommunityInput, outcome contract.CommunityOutcome, failure string, _ time.Time) error {
	call := communityItemCall{TopicID: input.Topic.ID, ParentID: outcome.ParentID, Status: outcome.Status, Failure: failure, Conflict: claim.Failures[input.Topic.ID].Conflict}
	r.calls = append(r.calls, call)
	return r.respond(call)
}

func TestCommunityBatchHierarchyConflictIsItemOutcome(t *testing.T) {
	conflicted, sibling := uuid.NewString(), uuid.NewString()
	conflictedParent, siblingParent := uuid.NewString(), uuid.NewString()
	inputs := []contract.CommunityInput{
		{Topic: contract.CommunityCandidate{ID: conflicted, Version: 2, Name: "Database backup"}, Candidates: []contract.CommunityCandidate{{ID: conflictedParent, Version: 3, Name: "Database"}}},
		{Topic: contract.CommunityCandidate{ID: sibling, Version: 1, Name: "Log retention"}, Candidates: []contract.CommunityCandidate{{ID: siblingParent, Version: 1, Name: "Archiving"}}},
	}
	parents := []string{conflictedParent, siblingParent}
	rejected := &contract.CommunityConflict{ParentID: conflictedParent, MaterialVersion: 2, Path: []string{uuid.NewString(), conflicted}}
	placement := CommunityAssessor{Settings: communityDecisionFixture{}, Decisions: testDecisions(func(_ context.Context, request modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
		confidence := .9
		answers := make(map[string]modelprovider.DecisionAnswer, len(parents))
		for i, parent := range parents {
			answers[fmt.Sprintf("parent_%d", i)] = modelprovider.DecisionAnswer{Type: modelprovider.DecisionChoice, Choice: parent, Confidence: &confidence,
				Probabilities: map[string]float64{"standalone": .1, parent: .9}}
		}
		return modelprovider.DecisionResult{Answers: answers}, nil
	})}
	run := func(t *testing.T, repersistErr, siblingErr error) (*maintenanceLogHarness, *scriptedCommunityBatchRepo) {
		t.Helper()
		repository := &scriptedCommunityBatchRepo{respond: func(call communityItemCall) error {
			switch {
			case call.TopicID == conflicted && call.ParentID != "":
				return fmt.Errorf("placement: %w", rejected)
			case call.TopicID == conflicted:
				return repersistErr
			default:
				return siblingErr
			}
		}}
		h := runMaintenanceBatch(t, slog.LevelInfo, "", MaintenanceDependencies{Communities: repository, Placement: placement},
			maintenanceWork{claim: contract.MaintenanceClaim{Kind: "community"}, communities: inputs})
		require.Equal(t, []communityItemCall{
			{TopicID: conflicted, ParentID: conflictedParent, Status: "placed"},
			{TopicID: conflicted, Status: "failed", Failure: "community_hierarchy_conflict", Conflict: rejected},
			{TopicID: sibling, ParentID: siblingParent, Status: "placed"},
		}, repository.calls)
		return h, repository
	}
	requireRejectedConflict := func(t *testing.T, events []map[string]any) {
		t.Helper()
		var rejected map[string]any
		for _, event := range eventsNamed(events, "community_placement.item_rejected") {
			if event["topic_id"] == conflicted {
				rejected = event
			}
		}
		require.NotNil(t, rejected)
		require.Equal(t, "WARN", rejected["level"])
		require.Equal(t, conflictedParent, rejected["proposed_parent_topic_id"])
		require.EqualValues(t, 3, rejected["proposed_parent_topic_version"])
		require.Empty(t, rejected["parent_topic_id"])
		require.Equal(t, "decision", rejected["method"])
		require.NotEmpty(t, rejected["error"])
	}
	requireBatch := func(t *testing.T, events []map[string]any, level, failure string, committed, rejected int) {
		t.Helper()
		batches := eventsNamed(events, "community_placement.batch_completed")
		require.Len(t, batches, 1)
		require.Equal(t, level, batches[0]["level"])
		require.Equal(t, failure, batches[0]["failure_code"])
		require.EqualValues(t, committed, batches[0]["committed_count"])
		require.EqualValues(t, rejected, batches[0]["rejected_count"])
	}

	h, _ := run(t, nil, nil)
	require.NoError(t, h.err)
	h.requireNoFailureSignals(t)
	events := h.events(t)
	requireRejectedConflict(t, events)
	require.Equal(t, "community_hierarchy_conflict", eventsNamed(events, "community_placement.item_rejected")[0]["reason"])
	var outcome map[string]any
	for _, event := range eventsNamed(events, "community_placement.outcome") {
		if event["topic_id"] == conflicted {
			outcome = event
		}
	}
	require.NotNil(t, outcome)
	require.Equal(t, "WARN", outcome["level"])
	require.Equal(t, "failed", outcome["status"])
	require.Equal(t, conflictedParent, outcome["proposed_parent_topic_id"])
	requireBatch(t, events, "INFO", "", 1, 1)

	t.Run("failed re-persist remains a batch failure", func(t *testing.T) {
		h, _ := run(t, contract.ErrSourceStale, nil)
		require.ErrorIs(t, h.err, contract.ErrConflict)
		require.Equal(t, "conflict", h.maint.completedCode)
		require.Equal(t, "conflict", h.maint.recordedCode)
		events := h.events(t)
		requireRejectedConflict(t, events)
		requireBatch(t, events, "WARN", "conflict", 1, 0)
		h.requireSchedulerFailure(t, "conflict", "community_placement")
	})

	t.Run("persisted conflict with a stale sibling records stale input", func(t *testing.T) {
		stale := errors.Join(contract.ErrSourceStale, contract.PublicationVersionRejection("community_endpoint_version", sibling, 1, 2))
		h, _ := run(t, nil, stale)
		require.ErrorIs(t, h.err, contract.ErrSourceStale)
		require.Equal(t, "stale_input", h.maint.completedCode)
		require.Equal(t, "stale_input", h.maint.recordedCode)
		events := h.events(t)
		requireRejectedConflict(t, events)
		requireBatch(t, events, "WARN", "stale_input", 0, 1)
		// The endpoint-version rejection wraps ErrConflict, which the scheduler code checks first.
		h.requireSchedulerFailure(t, "conflict", "community_placement")
	})
}
