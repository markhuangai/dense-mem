package recall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	decisionprovider "github.com/markhuangai/dense-mem/internal/provider/decision"
	"github.com/markhuangai/dense-mem/internal/provider/structured"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/stretchr/testify/require"
)

type hopDeadlineRoundTrip func(*http.Request) (*http.Response, error)

func (f hopDeadlineRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type hopDeadlineProvider struct {
	modelprovider.StructuredTransport
	lastError error
}

func (p *hopDeadlineProvider) Complete(c context.Context, r modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
	result, err := p.StructuredTransport.Complete(c, r)
	p.lastError = err
	return result, err
}

func TestRecallHopDistinguishesSharedAndProviderDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		childBudget, clientTimeout time.Duration
		cancelParent               bool
		event, reason              string
	}{
		{"shared budget", time.Second, 0, false, "recall_hop_finished", "deadline"},
		{"shorter HTTP timeout", 3 * time.Second, 20 * time.Millisecond, false, "recall_hop_finished", "assessment_unavailable"},
		{"parent cancellation", 3 * time.Second, 0, true, "recall_hop_failed", "outer_cancellation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Warm the local tokenizer before starting either timeout.
			_, err := modelprovider.CountTokens("synthetic", "o200k_base")
			require.NoError(t, err)
			outer, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			var calls atomic.Int32
			client := &http.Client{Timeout: tc.clientTimeout, Transport: hopDeadlineRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				if tc.cancelParent {
					cancel()
				}
				<-r.Context().Done()
				return nil, r.Context().Err()
			})}
			cfg := config.Config{AIVerifierAPIURL: "https://fixture.invalid", AIVerifierAPIKey: "synthetic-key", AIVerifierModel: "fixture"}
			provider := &hopDeadlineProvider{StructuredTransport: structured.NewOpenAIWithModel(&cfg, client, nil, "fixture")}
			space := hopFixtureSpace(domain.MemorySpaceTeamShared)
			ctx := hopFixtureContext(outer, hopFixtureActor(space), nil)
			hit := hopFixtureHit("Harbor")
			store := &hopPolicyStore{q: "where", base: map[string][]rc.RecallEvidenceHit{space.ID.String(): {hit}}}
			var logs bytes.Buffer
			protector := observability.NewCredentialProtector()
			s := NewRecallService(RecallDependencies{Search: store, DisableQueryEmbedding: true,
				Logger: observability.NewConsoleWithProtector(slog.LevelInfo, protector, &logs), DiagnosticProtector: protector,
				Hop: HopConfig{ReadEnabled: readHopFixture(true), Timeout: tc.childBudget, Transport: provider, Model: "fixture", Tokenizer: "o200k_base", MaxInputTokens: 16000, MaxOutputTokens: 256},
			})
			zero := 0
			out, err := s.Recall(ctx, RecallRequest{Query: store.q, Limit: 10, TopicLimit: &zero})
			require.Equal(t, int32(1), calls.Load())
			require.ErrorIs(t, provider.lastError, modelprovider.ErrVerifierTimeout)
			require.NotErrorIs(t, provider.lastError, context.DeadlineExceeded)
			if tc.cancelParent {
				require.ErrorIs(t, err, context.Canceled)
				require.Nil(t, out)
			} else {
				require.NoError(t, err)
				require.Equal(t, []string{hit.EvidenceID}, recallResultEvidenceIDs(out.Results))
				require.NotNil(t, out.Degradation)
				require.Equal(t, "recall_hop_provider_timeout", out.Degradation.Code)
			}
			finished := 0
			for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
				var logged struct {
					Message string `json:"msg"`
					Reason  string `json:"reason"`
					Lookups int    `json:"attempted_lookups"`
				}
				require.NoError(t, json.Unmarshal(line, &logged))
				if logged.Message == tc.event {
					require.Equal(t, tc.reason, logged.Reason)
					require.Zero(t, logged.Lookups)
					finished++
				}
			}
			require.Equal(t, 1, finished)
		})
	}
}

func TestRecallHopExpiredChildNeverMasksAuthorizationError(t *testing.T) {
	outer := t.Context()
	child, cancel := context.WithDeadline(outer, time.Now().Add(-time.Second))
	defer cancel()
	timeout := &modelprovider.TimeoutError{Provider: "fixture"}
	require.True(t, hopChildExpired(outer, child, timeout))
	require.False(t, hopChildExpired(outer, child, errors.Join(requestctx.ErrRecallReadDenied, timeout)))
	require.False(t, hopChildExpired(outer, child, errors.Join(requestctx.ErrRecallReadRecheck, timeout)))
}

func TestRecallHopRerankAdmissionHonorsDecisionBudget(t *testing.T) {
	_, err := modelprovider.CountTokens("synthetic", "o200k_base")
	require.NoError(t, err)
	for _, tc := range []struct {
		name    string
		lookup  int
		failure error
	}{
		{"initial deadline", 0, nil},
		{"target parent deadline", 1, nil},
		{"target shortlist deadline", 1, nil},
		{"required shortlist read failed", 1, errHopSearch},
		{"target revoked on refresh", 1, requestctx.ErrRecallReadDenied},
		{"confirmed denial at deadline", 0, requestctx.ErrRecallReadDenied},
		{"independent authenticator timeout", 0, requestctx.ErrRecallReadRecheck},
		{"HTTP timeout after admission", 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp := hopFixtureSpace(domain.MemorySpaceTeamShared)
			actor := hopFixtureActor(sp)
			root, target := hopFixtureHit("Harbor"), hopFixtureHit("Citrine")
			store := &hopPolicyStore{q: "where", base: map[string][]rc.RecallEvidenceHit{sp.ID.String(): {root}}, next: map[string][]rc.RecallEvidenceHit{sp.ID.String(): {target}}}
			var inside, returned, entered, refreshed bool
			var rankDeadline time.Time
			gate := func(c context.Context) error {
				d, ok := c.Deadline()
				if !ok || !d.Before(rankDeadline) {
					return errors.New("parent admission lost the shorter Decision deadline")
				}
				entered = true
				switch tc.name {
				case "required shortlist read failed":
					return errors.New("required shared evidence read unavailable")
				case "independent authenticator timeout":
					return context.DeadlineExceeded // its own transport, not c
				case "HTTP timeout after admission":
					return nil
				}
				<-c.Done()
				if tc.name == "confirmed denial at deadline" {
					return errors.Join(requestctx.ErrRecallReadDenied, c.Err())
				}
				return c.Err()
			}
			outer, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			ctx := hopFixtureContext(outer, actor, func(c context.Context) (requestctx.Actor, error) {
				if inside && tc.lookup == 0 {
					if e := gate(c); e != nil {
						return requestctx.Actor{}, e
					}
				}
				if returned && !refreshed {
					d, ok := c.Deadline()
					refreshed = ok && d.Equal(rankDeadline) && c.Err() == nil
					if tc.name == "target revoked on refresh" {
						return requestctx.Actor{}, requestctx.ErrRecallReadDenied
					}
				}
				return actor, nil
			})
			// Only the parent proof hydrates the original clue during the target rerank.
			store.probe = func(c context.Context, ids []string) error {
				id := root.EvidenceID
				if tc.name == "target shortlist deadline" || tc.name == "required shortlist read failed" {
					id = target.EvidenceID
				}
				if inside && tc.lookup > 0 && slices.Contains(ids, id) {
					return gate(c)
				}
				return nil
			}
			var dispatches atomic.Int32
			client := &http.Client{Timeout: 30 * time.Millisecond, Transport: hopDeadlineRoundTrip(func(r *http.Request) (*http.Response, error) {
				dispatches.Add(1)
				<-r.Context().Done()
				return nil, r.Context().Err()
			})}
			protector := observability.NewCredentialProtector()
			cfg := config.DecisionProviderConfig{Provider: "openai", Model: "fixture", APIURL: "https://fixture.invalid", APIKey: "synthetic-key", MaxInputTokens: 16000, MaxQuestionInputTokens: 16000, TimeoutSeconds: 1, MaxConcurrency: 1}
			actual, err := decisionprovider.New(cfg, "o200k_base", client, observability.NewConsoleWithProtector(slog.LevelError, protector, io.Discard), protector, nil)
			require.NoError(t, err)
			p := hopPolicyDecision(func(c context.Context, r modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
				if r.Workload == "recall_reranking" && c.Value(hopTraceKey{}).(hopTrace).lookup == tc.lookup {
					rankDeadline, _ = c.Deadline()
					inside = true
					result, callErr := actual.Decide(c, r)
					inside, returned = false, true
					return result, callErr
				}
				if e := modelprovider.NotifyAdmission(c); e != nil {
					return modelprovider.DecisionResult{}, e
				}
				if r.Workload == hopAssessment {
					return hopFixtureChoice(r, "Harbor")
				}
				return modelprovider.DecisionResult{Answers: map[string]modelprovider.DecisionAnswer{"evidence_0": scoreAnswer(3)}}, nil
			})
			s := NewRecallService(RecallDependencies{Search: store, DisableQueryEmbedding: true, Decisions: p, DecisionSettings: hopPolicySettings{rerank: true}, Hop: HopConfig{ReadEnabled: readHopFixture(true), Timeout: 8 * time.Second}})
			zero := 0
			result, err := s.Recall(ctx, RecallRequest{Query: "where", Limit: 10, TopicLimit: &zero})
			require.True(t, entered, "the selected admission proof must run inside the Decision budget")
			require.NoError(t, outer.Err())
			if tc.name == "HTTP timeout after admission" {
				require.Equal(t, int32(1), dispatches.Load())
			} else {
				require.Zero(t, dispatches.Load())
			}
			require.Equal(t, tc.failure == nil || tc.name == "target revoked on refresh", refreshed)
			if tc.failure != nil {
				require.ErrorIs(t, err, tc.failure)
				require.Nil(t, result)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, result.Degradation)
			if tc.lookup == 0 {
				require.Equal(t, []string{root.EvidenceID}, recallResultEvidenceIDs(result.Results))
				require.Equal(t, "decision_reranking_unavailable", result.Degradation.Code)
			} else {
				require.Equal(t, []string{root.EvidenceID, target.EvidenceID}, recallResultEvidenceIDs(result.Results))
				require.Equal(t, "recall_hop_search_degraded", result.Degradation.Code)
			}
		})
	}
}
