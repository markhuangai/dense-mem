package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/recall"
	"github.com/markhuangai/dense-mem/internal/service/generation"
	"github.com/stretchr/testify/require"
)

func transcriptFixtureConfig(model string) recall.HopConfig {
	return recall.HopConfig{Model: model, Tokenizer: hopTrialTokenizer, MaxInputTokens: config.HopEvaluationInputTokens,
		MaxOutputTokens: hopTrialOutputTokens, DisableTemperature: true}
}

func transcriptFixtureRequest(t *testing.T, model string, input []byte, round int, options []string) modelprovider.StructuredRequest {
	t.Helper()
	return recall.HopGenerationRequest(transcriptFixtureConfig(model), input, round, options)
}

func transcriptFixtureChoiceRepair(t *testing.T, request *modelprovider.StructuredRequest, physical string) {
	t.Helper()
	tokens, err := modelprovider.CountTokens(physical, hopTrialTokenizer)
	require.NoError(t, err)
	require.NoError(t, generation.AppendRepair(request, physical, tokens, recall.HopInvalidChoice().Errors, recall.HopGenerationCorrection))
}

type recordedHopTransport struct {
	replies  []modelprovider.StructuredResult
	requests []modelprovider.StructuredRequest
}

func (f *recordedHopTransport) Complete(_ context.Context, r modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
	f.requests = append(f.requests, r)
	return f.replies[len(f.requests)-1], nil
}

func physicalHopReply(t *testing.T, content, finish, refusal string, reported int) hopWireReply {
	t.Helper()
	body, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"finish_reason": finish,
		"message": map[string]string{"role": "assistant", "content": content, "refusal": refusal}}},
		"usage": map[string]int{"completion_tokens": reported}})
	require.NoError(t, err)
	return readWireChoice(200, "captured", body)
}

func TestRecallHopPhysicalGenerationTranscript(t *testing.T) {
	const valid = `{"round":1,"option":"no_clue"}`
	packet := hopAssessmentPacket{Round: 1, Question: "Where?", Options: []hopClue{{Option: "sufficient"}, {Option: "no_clue"}, {Option: "grounded-span"}}}
	input, err := json.Marshal(packet)
	require.NoError(t, err)
	ids := []string{"sufficient", "no_clue", "grounded-span"}
	invalid := modelprovider.StructuredResult{Content: "  first malformed output  \n"}
	second := modelprovider.StructuredResult{Content: `{"round":7, "option":"no_clue"}`}
	ok := modelprovider.StructuredResult{Content: valid}

	for _, tc := range []struct {
		name     string
		replies  []modelprovider.StructuredResult
		tight    bool
		wantKept bool
	}{
		{"ordered_multiple_repairs", []modelprovider.StructuredResult{invalid, second, ok}, false, true},
		{"reported_overrun_keeps_short_content", []modelprovider.StructuredResult{{Content: valid, CompletionTokens: hopTrialOutputTokens + 1}, ok}, false, true},
		{"local_output_overrun_omits_content", []modelprovider.StructuredResult{{Content: strings.Repeat(" test", hopTrialOutputTokens+30)}, ok}, false, false},
		{"input_budget_compacts_history", []modelprovider.StructuredResult{{Content: strings.Repeat(" missing 731", 900)}, ok}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := transcriptFixtureConfig("dense-mem-testing")
			request := recall.HopGenerationRequest(cfg, input, packet.Round, ids)
			if tc.tight {
				base, err := modelprovider.CountStructuredRequestTokens(request, cfg.Tokenizer)
				require.NoError(t, err)
				cfg.MaxInputTokens = base + 180
				request.MaxInputTokens = cfg.MaxInputTokens
			}
			transport := &recordedHopTransport{replies: tc.replies}
			// Real generation decides whether to retry, what correction to append, and which history fits.
			result, err := (generation.Service[string]{Transport: transport}).Run(t.Context(), generation.Task[string]{
				ID: uuid.NewString(), Capability: request.SchemaName, Tokenizer: cfg.Tokenizer, Request: request, Correction: recall.HopGenerationCorrection,
				Validate: func(_ context.Context, body []byte) (string, error) {
					if string(body) != valid {
						return "", recall.HopInvalidChoice()
					}
					return "no_clue", nil
				},
			})
			require.NoError(t, err)
			require.Equal(t, "no_clue", result.Value)
			require.Len(t, transport.requests, len(tc.replies))
			require.Equal(t, tc.wantKept, transport.requests[1].Messages[2].Content == tc.replies[0].Content)

			check := func(at int, mutate func(*modelprovider.StructuredRequest), editWire func([]byte) []byte) bool {
				var turns [modelprovider.StructuredResponseLimit]hopTranscriptTurn
				for i, req := range transport.requests {
					req.Messages = slices.Clone(req.Messages)
					if at == i && mutate != nil {
						mutate(&req)
					}
					body, err := modelprovider.MarshalStructuredRequest(req)
					require.NoError(t, err)
					if at == i && editWire != nil {
						body = editWire(body)
					}
					header, err := json.Marshal(map[string]any{"operation_id": uuid.NewString(), "assessment_id": uuid.NewString(),
						"exchange_id": uuid.NewString(), "attempt": i + 1, "correlation_id": uuid.NewString(), "transport_capture_state": "captured"})
					require.NoError(t, err)
					wire, err := readHopWire(header, body)
					require.NoError(t, err)
					physical := tc.replies[i]
					reply := physicalHopReply(t, physical.Content, "stop", "", physical.CompletionTokens)
					outcome, selected := "invalid", ""
					if i == len(tc.replies)-1 {
						outcome, selected = "validated", "no_clue"
					}
					require.True(t, assessWireVerdict(hopAttempt{Round: 1, Outcome: outcome, Selected: selected}, &packet, reply, hopHTTPReceipt{Delivered: true}, cfg.MaxInputTokens))
					turns[i] = hopTranscriptTurn{wire.requestHash, reply, outcome == "invalid"}
				}
				return verifyHopTranscript(cfg, input, &packet, turns)
			}

			require.True(t, check(-1, nil, nil))
			require.False(t, check(0, func(r *modelprovider.StructuredRequest) {
				r.Messages[0].Content = "Return only a closed assessment option."
			}, nil))
			require.False(t, check(1, func(r *modelprovider.StructuredRequest) { r.Model += "-other" }, nil))
			require.False(t, check(1, func(r *modelprovider.StructuredRequest) { r.Temperature = modelprovider.StructuredTemperature(false) }, nil))
			require.False(t, check(1, nil, func(body []byte) []byte { return append([]byte(`{"temperature":null,`), body[1:]...) }))
			require.False(t, check(1, func(r *modelprovider.StructuredRequest) { r.Messages[3].Content = "Repeat with a legal option." }, nil))
			require.False(t, check(1, func(r *modelprovider.StructuredRequest) {
				r.Messages[2].Content = "an unrelated prior assistant response"
			}, nil))
			if len(tc.replies) == 3 {
				require.False(t, check(2, func(r *modelprovider.StructuredRequest) { r.Messages[2], r.Messages[4] = r.Messages[4], r.Messages[2] }, nil))
			}
			if !tc.wantKept {
				require.False(t, check(1, func(r *modelprovider.StructuredRequest) { r.Messages[2].Content = tc.replies[0].Content }, nil))
			} else {
				unrelated := request
				require.NoError(t, generation.AppendRepair(&unrelated, "", cfg.MaxOutputTokens+1, recall.HopInvalidChoice().Errors, recall.HopGenerationCorrection))
				require.False(t, check(1, func(r *modelprovider.StructuredRequest) { r.Messages[2].Content = unrelated.Messages[2].Content }, nil))
			}
		})
	}
}

func TestRecallHopPhysicalFailureBindsPublicDegradation(t *testing.T) {
	for _, tc := range []struct{ name, content, finish, refusal, reason string }{
		{"refusal", "ignored", "stop", "declined", "refusal"},
		{"filter", "", "content_filter", "", "refusal"},
		{"length", "partial", "length", "", "size"},
		{"no usable content", "  ", "stop", "", "invalid_choice"},
		{"wrong finish", "ignored", "tool_calls", "", "invalid_choice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := physicalHopReply(t, tc.content, tc.finish, tc.refusal, 0)
			packet := &hopAssessmentPacket{}
			a := hopAttempt{Attempt: 1, Round: 1, Outcome: "failed"}
			require.True(t, assessWireVerdict(a, packet, reply, hopHTTPReceipt{}, config.HopEvaluationInputTokens))
			for _, reason := range []string{"provider_timeout", "assessment_unavailable", "invalid_choice", "refusal", "size"} {
				actual := []hopMCPDegradation{{Code: "recall_hop_" + reason, Optional: true, Frontier: "evidence"}}
				require.Equal(t, reason == tc.reason, hopAssessmentCauseMatches(a, reply, hopHTTPReceipt{}, config.HopEvaluationInputTokens, "assessment_unavailable", actual))
			}
			require.False(t, hopAssessmentCauseMatches(a, reply, hopHTTPReceipt{}, config.HopEvaluationInputTokens, "deadline", []hopMCPDegradation{{Code: "recall_hop_provider_timeout"}}))
			a.Outcome = "invalid"
			require.False(t, assessWireVerdict(a, packet, reply, hopHTTPReceipt{Delivered: true}, config.HopEvaluationInputTokens), "transport failure is not a repairable schema rejection")
		})
	}
}
