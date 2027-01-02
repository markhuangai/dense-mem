package assessment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/markhuangai/dense-mem/internal/assessor"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/stretchr/testify/require"
)

type fixtureTransport func(context.Context, modelprovider.StructuredRequest) (modelprovider.StructuredResult, error)

func TestEquivalenceProviderIdentityPreservesBaseFraming(t *testing.T) {
	provider := NewProvider(nil, "fixture-model", assessor.DefaultSemanticAssessmentLimits(), 65536)
	require.Equal(t, "sha256:f8116de7f4cdefaff7292c073fc4be35a8cb6a141f28c88d2030cee206ae3511", provider.Identity())
}

func TestOrganizationExplicitContextWindow(t *testing.T) {
	request, response := assessmentFixture()
	limits := assessor.DefaultSemanticAssessmentLimits()
	limits.MaxOutputTokens = 512
	limits.MaxInputTokens = 16000
	valid, err := json.Marshal(response)
	require.NoError(t, err)
	calls := 0
	transport := fixtureTransport(func(_ context.Context, req modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		calls++
		input, err := NewProvider(nil, "model", limits, 300000).messageTokens(req.Messages, req.Schema)
		require.NoError(t, err)
		require.LessOrEqual(t, input+req.MaxOutputTokens, req.MaxInputTokens+req.MaxOutputTokens)
		return modelprovider.StructuredResult{Content: string(valid)}, nil
	})
	probe := NewProvider(transport, "model", limits, 300000)
	measured, err := probe.Measure(request)
	require.NoError(t, err)
	headroom := limits.MaxInputTokens - assessor.SemanticAssessmentConversationInputLimit(limits)
	capacity := measured + headroom + limits.MaxOutputTokens
	for _, contextWindow := range []int{0, -1, 1, limits.MaxOutputTokens, 1000000001} {
		provider := NewProvider(transport, "model", limits, contextWindow)
		_, attempts, err := provider.Assess(context.Background(), request)
		require.ErrorIs(t, err, contract.ErrConfiguration)
		require.Empty(t, attempts)
	}
	require.Zero(t, calls)
	provider := NewProvider(transport, "model", limits, capacity)
	require.NoError(t, provider.ConfigurationError())
	require.Equal(t, measured, provider.MaxInitialInputTokens())
	_, attempts, err := provider.Assess(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, attempts, 1)
	require.Equal(t, 1, calls)
	provider = NewProvider(transport, "model", limits, capacity-1)
	_, attempts, err = provider.Assess(context.Background(), request)
	require.Error(t, err)
	require.Empty(t, attempts)
	require.Equal(t, 1, calls)
	require.NotEqual(t, probe.Identity(), provider.Identity())
	inputOnly, err := modelprovider.CountTokens(request.Items[0].Text+request.Items[1].Text, limits.Tokenizer)
	require.NoError(t, err)
	require.Greater(t, measured, inputOnly, "complete schema and message framing must be counted")
}

func (f fixtureTransport) Complete(ctx context.Context, request modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
	return f(ctx, request)
}

func TestOrganizationValidResponseOutputLimits(t *testing.T) {
	request, response := assessmentFixture()
	require.NoError(t, Validate(request, response))
	encoded, err := json.Marshal(response)
	require.NoError(t, err)
	limits := assessor.DefaultSemanticAssessmentLimits()
	measured, err := modelprovider.CountTokens(string(encoded), limits.Tokenizer)
	require.NoError(t, err)
	for _, testCase := range []struct {
		name     string
		maximum  int
		reported int
		fail     bool
	}{
		{"exact_fit", measured, measured, false},
		{"measured_overflow", measured - 1, 0, true},
		{"reported_overflow", measured, measured + 1, true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			limits.MaxOutputTokens = testCase.maximum
			calls := 0
			provider := NewProvider(fixtureTransport(func(_ context.Context, outbound modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
				calls++
				require.Equal(t, testCase.maximum, outbound.MaxOutputTokens)
				return modelprovider.StructuredResult{Content: string(encoded), CompletionTokens: testCase.reported}, nil
			}), "model", limits, 300000)
			require.NoError(t, provider.ConfigurationError())
			result, attempts, err := provider.Assess(context.Background(), request)
			if testCase.fail {
				require.ErrorIs(t, err, modelprovider.ErrVerifierMalformedResponse)
				require.Empty(t, result.Items)
				require.Len(t, attempts, 3)
				require.Equal(t, 3, calls)
				for _, attempt := range attempts {
					require.Equal(t, "response_invalid", attempt.FailureCode)
				}
			} else {
				require.NoError(t, err)
				require.Equal(t, response, result)
				require.Len(t, attempts, 1)
				require.Equal(t, 1, calls)
			}
		})
	}
}

func TestOrganizationContextWindowIncludesRegenerationHistory(t *testing.T) {
	request, response := assessmentFixture()
	valid, err := json.Marshal(response)
	require.NoError(t, err)
	limits := assessor.DefaultSemanticAssessmentLimits()
	limits.MaxOutputTokens = 1024
	measurement, err := NewProvider(nil, "model", limits, 300000).Measure(request)
	require.NoError(t, err)
	headroom := limits.MaxInputTokens - assessor.SemanticAssessmentConversationInputLimit(limits)
	capacity := measurement + headroom + limits.MaxOutputTokens
	for _, overflow := range []bool{false, true} {
		calls := 0
		provider := NewProvider(fixtureTransport(func(_ context.Context, req modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
			calls++
			tokens, err := NewProvider(nil, "model", limits, 300000).messageTokens(req.Messages, req.Schema)
			require.NoError(t, err)
			require.LessOrEqual(t, tokens+req.MaxOutputTokens, capacity)
			var original Request
			require.NoError(t, json.Unmarshal([]byte(req.Messages[1].Content), &original))
			require.Equal(t, request, original)
			if overflow {
				for index := 2; index < len(req.Messages); index += 2 {
					require.Equal(t, "assistant", req.Messages[index].Role)
					require.Contains(t, req.Messages[index].Content, "exceeded the repair history budget")
					var feedback correctionFeedback
					require.NoError(t, json.Unmarshal([]byte(req.Messages[index+1].Content), &feedback))
					require.Equal(t, "output_tokens", feedback.ValidationErrors[0].Field)
				}
				return modelprovider.StructuredResult{Content: strings.Repeat("invalid ", capacity)}, nil
			}
			if calls < 3 {
				return modelprovider.StructuredResult{Content: "{}"}, nil
			}
			return modelprovider.StructuredResult{Content: string(valid)}, nil
		}), "model", limits, capacity)
		result, attempts, err := provider.Assess(context.Background(), request)
		if overflow {
			var malformed *modelprovider.MalformedResponseError
			require.ErrorAs(t, err, &malformed)
			require.Equal(t, "malformed_exhausted", malformed.FailureClass)
			require.Equal(t, 3, calls)
			require.Len(t, attempts, 3)
			require.Empty(t, result.Items)
		} else {
			require.NoError(t, err)
			require.Equal(t, response, result)
			require.Equal(t, 3, calls)
			require.Len(t, attempts, 3)
			require.Greater(t, attempts[2].EstimatedInputTokens, attempts[0].EstimatedInputTokens)
		}
	}
}

func assessmentFixture() (Request, Response) {
	request := Request{RequestID: "request", Items: []Item{{Ref: "a", Kind: contract.EvidenceSource, Text: "Atlas stores data in PostgreSQL."}, {Ref: "b", Kind: contract.EvidenceSource, Text: "PostgreSQL is Atlas's data store."}}, Pairs: []Pair{{Ref: "pair", LeftRef: "a", RightRef: "b"}}}
	response := Response{RequestID: request.RequestID, Definitions: []struct{}{}, Items: []struct{}{}, Equivalence: []Equivalence{{Ref: "pair", Relation: "equivalent"}}}
	return request, response
}

func TestOrganizationEquivalenceRejectsInconsistentChains(t *testing.T) {
	request, response := assessmentFixture()
	request.Items = append(request.Items, Item{Ref: "c", Kind: contract.EvidenceSource})
	request.Pairs = append(request.Pairs, Pair{Ref: "bc", LeftRef: "b", RightRef: "c"}, Pair{Ref: "ac", LeftRef: "a", RightRef: "c"})
	response.Equivalence = append(response.Equivalence, Equivalence{Ref: "bc", Relation: "equivalent"}, Equivalence{Ref: "ac", Relation: "distinct"})
	err := Validate(request, response)
	require.ErrorContains(t, err, "not transitive")
	requireValidation(t, err, "validate", "equivalence_transitivity", "equivalence")

	request.Pairs[0].RequiredRelation = "equivalent"
	response.Equivalence = response.Equivalence[1:]
	err = ValidateModelResponse(request, response)
	requireValidation(t, err, "validate", "equivalence_transitivity", "equivalence")
}

func TestOrganizationProviderFailuresBudgetsAndCancellation(t *testing.T) {
	request, _ := assessmentFixture()
	limits := assessor.DefaultSemanticAssessmentLimits()
	calls := 0
	transport := fixtureTransport(func(ctx context.Context, req modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		calls++
		return modelprovider.StructuredResult{}, &modelprovider.ProviderError{Provider: "fixture", Message: "failed"}
	})
	provider := NewProvider(transport, "model", limits, 300000)
	_, attempts, err := provider.Assess(context.Background(), request)
	require.ErrorIs(t, err, modelprovider.ErrVerifierProvider)
	require.Len(t, attempts, 1)
	require.Equal(t, 1, calls)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = provider.Assess(cancelled, request)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, calls)
	limits.MaxInputTokens = 1
	provider = NewProvider(transport, "model", limits, 300000)
	_, _, err = provider.Assess(context.Background(), request)
	require.ErrorIs(t, err, contract.ErrConfiguration)
	require.Equal(t, 1, calls)
	limits = assessor.DefaultSemanticAssessmentLimits()
	limits.Tokenizer = "unknown"
	provider = NewProvider(transport, "model", limits, 300000)
	_, _, err = provider.Assess(context.Background(), request)
	require.Error(t, err)
	require.Equal(t, 1, calls)
	limits = assessor.DefaultSemanticAssessmentLimits()
	provider = NewProvider(nil, "model", limits, 300000)
	_, _, err = provider.Assess(context.Background(), request)
	require.ErrorIs(t, err, modelprovider.ErrVerifierProvider)
	provider = NewProvider(fixtureTransport(func(context.Context, modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		return modelprovider.StructuredResult{Content: "{}", PromptTokens: limits.MaxInputTokens + 1}, nil
	}), "model", limits, 300000)
	_, attempts, err = provider.Assess(context.Background(), request)
	require.True(t, errors.Is(err, modelprovider.ErrVerifierMalformedResponse))
	require.Len(t, attempts, 1)
}

func TestOrganizationPairCoverageIncludesNegativeAndLockedDecisions(t *testing.T) {
	request, response := assessmentFixture()
	for _, decisions := range [][]Equivalence{{}, {{Ref: "pair", Relation: "distinct"}, {Ref: "pair", Relation: "distinct"}}} {
		response.Equivalence = decisions
		require.ErrorContains(t, Validate(request, response), "exactly one decision per requested pair ref")
	}
	for _, relation := range []string{"distinct", "ambiguous", "equivalent"} {
		response.Equivalence = []Equivalence{{Ref: "pair", Relation: relation}}
		require.NoError(t, Validate(request, response))
		if relation != "ambiguous" {
			request.Pairs[0].RequiredRelation = relation
			require.NoError(t, Validate(request, response))
			response.Equivalence[0].Relation = "ambiguous"
			require.ErrorContains(t, Validate(request, response), "fixed relationship")
			request.Pairs[0].RequiredRelation = ""
		}
	}
	request.Pairs = []Pair{}
	response.Equivalence = []Equivalence{}
	require.NoError(t, Validate(request, response))
	response.Equivalence = []Equivalence{{Ref: "pair", Relation: "distinct"}}
	require.ErrorContains(t, Validate(request, response), "outside the requested pair allowlist")
}

func TestOrganizationPairCoverageRegenerationAcceptsCompleteNegativeResults(t *testing.T) {
	request, response := assessmentFixture()
	request.Items[1].Text = "Atlas stores data in Redis."
	response.Equivalence[0].Relation = "distinct"
	missing := response
	missing.Equivalence = []Equivalence{}
	coverageError := Validate(request, missing)
	require.Error(t, coverageError)
	calls := 0
	provider := NewProvider(fixtureTransport(func(_ context.Context, req modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		calls++
		result := missing
		if calls == 2 {
			var correction correctionFeedback
			require.Len(t, req.Messages, 4)
			require.NoError(t, json.Unmarshal([]byte(req.Messages[3].Content), &correction))
			requireCorrectionErrors(t, coverageError, correction.ValidationErrors)
			result = response
		}
		encoded, err := json.Marshal(result)
		require.NoError(t, err)
		return modelprovider.StructuredResult{Content: string(encoded)}, nil
	}), "model", assessor.DefaultSemanticAssessmentLimits(), 300000)
	result, attempts, err := provider.Assess(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, response, result)
	require.Equal(t, 2, calls)
	require.Len(t, attempts, 2)
	require.Equal(t, "response_invalid", attempts[0].FailureCode)
	require.Empty(t, attempts[1].FailureCode)
	require.Greater(t, attempts[1].EstimatedInputTokens, attempts[0].EstimatedInputTokens)
}

func TestOrganizationFullPairCoverageRepairFitsConversation(t *testing.T) {
	request, response := assessmentFixture()
	request.Items, request.Pairs = nil, nil
	response.Equivalence = nil
	for i := range 20 {
		ref := fmt.Sprintf("s%d", i)
		request.Items = append(request.Items, Item{Ref: ref, Kind: contract.EvidenceSource, Text: fmt.Sprintf("Atlas fact %d.", i), OwnerRef: "owner", Context: map[string]string{}})
	}
	var pairRefs []string
	for left := range request.Items {
		for right := left + 1; right < len(request.Items); right++ {
			ref := fmt.Sprintf("p%d", len(request.Pairs))
			request.Pairs = append(request.Pairs, Pair{Ref: ref, LeftRef: request.Items[left].Ref, RightRef: request.Items[right].Ref})
			response.Equivalence = append(response.Equivalence, Equivalence{Ref: ref, Relation: "distinct"})
			pairRefs = append(pairRefs, ref)
		}
	}
	require.Len(t, request.Pairs, 190)
	require.NoError(t, Validate(request, response))
	original, err := json.Marshal(request)
	require.NoError(t, err)
	valid, err := json.Marshal(response)
	require.NoError(t, err)
	limits := assessor.DefaultSemanticAssessmentLimits()
	outputTokens, err := modelprovider.CountTokens(string(valid), limits.Tokenizer)
	require.NoError(t, err)
	limits.MaxInputTokens, limits.MaxOutputTokens, limits.MaxCandidateContextTokens = 32000, outputTokens+128, 512
	contextWindow := limits.MaxInputTokens + limits.MaxOutputTokens

	for _, mode := range []string{"missing", "duplicate", "unknown"} {
		for _, repair := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/repair=%t", mode, repair), func(t *testing.T) {
				invalid := response
				invalid.Equivalence = append([]Equivalence(nil), response.Equivalence...)
				last := len(invalid.Equivalence) - 1
				switch mode {
				case "missing":
					invalid.Equivalence = []Equivalence{}
				case "duplicate":
					invalid.Equivalence[last] = invalid.Equivalence[0]
				case "unknown":
					invalid.Equivalence[last].Ref = "unexpected-pair"
				}
				bad, marshalErr := json.Marshal(invalid)
				require.NoError(t, marshalErr)
				received, marshalErr := json.Marshal(invalid.Equivalence)
				require.NoError(t, marshalErr)
				calls := 0
				var provider *Provider
				provider = NewProvider(fixtureTransport(func(_ context.Context, outbound modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
					calls++
					require.Len(t, outbound.Messages, 2*calls)
					require.Equal(t, equivalencePrompt, outbound.Messages[0].Content)
					require.Equal(t, string(original), outbound.Messages[1].Content)
					expectedSchema, err := json.Marshal(ResponseSchema(request.RequestID))
					require.NoError(t, err)
					receivedSchema, err := json.Marshal(outbound.Schema)
					require.NoError(t, err)
					require.JSONEq(t, string(expectedSchema), string(receivedSchema))
					inputTokens, countErr := provider.messageTokens(outbound.Messages, outbound.Schema)
					require.NoError(t, countErr)
					require.LessOrEqual(t, inputTokens, outbound.MaxInputTokens)
					require.LessOrEqual(t, inputTokens+outbound.MaxOutputTokens, contextWindow)
					for turn := 1; turn < calls; turn++ {
						require.Equal(t, string(bad), outbound.Messages[2*turn].Content)
					}
					if calls > 1 {
						var feedback correctionFeedback
						require.NoError(t, json.Unmarshal([]byte(outbound.Messages[len(outbound.Messages)-1].Content), &feedback))
						require.LessOrEqual(t, len(feedback.ValidationErrors), 4)
						messages := correctionMessages(feedback)
						require.Equal(t, 1, strings.Count(messages, fmt.Sprintf("%q", pairRefs)))
						require.Equal(t, 1, strings.Count(messages, string(received)))
						if mode != "missing" {
							require.Contains(t, messages, fmt.Sprintf("equivalence[%d].ref", last))
						}
					}
					if repair && calls == 3 {
						return modelprovider.StructuredResult{Content: string(valid)}, nil
					}
					return modelprovider.StructuredResult{Content: string(bad)}, nil
				}), "model", limits, contextWindow)
				require.NoError(t, provider.ConfigurationError())
				result, attempts, assessErr := provider.Assess(context.Background(), request)
				require.Equal(t, 3, calls)
				require.Len(t, attempts, 3)
				if repair {
					require.NoError(t, assessErr)
					require.Equal(t, response, result)
					require.Nil(t, attempts[2].Validation)
				} else {
					var malformed *modelprovider.MalformedResponseError
					require.ErrorAs(t, assessErr, &malformed)
					require.Equal(t, "malformed_exhausted", malformed.FailureClass)
					require.Empty(t, result)
				}
			})
		}
	}
}

type cacheFixtureTransport struct{ fixtureTransport }

func (cacheFixtureTransport) SupportsPromptCache(string) bool { return true }
func TestPromptCacheSizingKeepsEquivalenceIdentity(t *testing.T) {
	req, _ := assessmentFixture()
	p := NewProvider(cacheFixtureTransport{}, "gpt-5.6", assessor.DefaultSemanticAssessmentLimits(), 300000)
	on := p.ForOperation(modelprovider.WithPromptCache(t.Context(), modelprovider.PromptCache{Verified: true, Enabled: true}))
	off := p.ForOperation(modelprovider.WithPromptCache(t.Context(), modelprovider.PromptCache{Verified: true}))
	require.Equal(t, on.Identity(), off.Identity())
	enabled, err := on.Measure(req)
	require.NoError(t, err)
	disabled, err := off.Measure(req)
	require.NoError(t, err)
	require.Greater(t, disabled, enabled)
}
