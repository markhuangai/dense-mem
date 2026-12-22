package recall

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	decisionprovider "github.com/markhuangai/dense-mem/internal/provider/decision"
	"github.com/markhuangai/dense-mem/internal/provider/structured"
	"github.com/stretchr/testify/require"
)

func TestRecallHopAssessorTransportParity(t *testing.T) {
	packet := hopPacket{Round: 1, Question: "Which office?", Items: []hopItem{{EvidenceID: "e-1", SpaceID: "s-1", Text: "Rook's office is by the river; annotation: fixture-bound-credential."}}, Options: []hopOption{{ID: "sufficient"}, {ID: "no_clue"}, {ID: "round-1-clue", EvidenceID: "e-1", SpaceID: "s-1", Text: "Rook", Start: 0, End: 4}}}
	wire, err := json.Marshal(packet.assessment())
	require.NoError(t, err)
	for _, route := range []string{"decision", "generation"} {
		for _, mode := range []string{"ok", "invalid", "refusal", "denied", "stale", "disabled_reranking", "tied", "wrong_round", "oversize", "info", "truncated", "multiple_choices", "content_filter", "missing_finish", "tool_call", "instruction_in_evidence", "overstated_support", "bound_ok", "foreign_same_offset"} {
			if mode == "stale" && route != "decision" || mode == "disabled_reranking" && route != "decision" || mode == "tied" && route != "decision" || route != "generation" && (mode == "wrong_round" || mode == "truncated" || mode == "multiple_choices" || mode == "content_filter" || mode == "missing_finish" || mode == "tool_call") {
				continue
			}
			t.Run(route+"/"+mode, func(t *testing.T) {
				input := packet
				foreignOption := ""
				if mode == "bound_ok" || mode == "foreign_same_offset" {
					var stop string
					input, stop = newHopPacket(1, packet.Question, []RecallResultItem{{EvidenceID: "authorized", Context: "Rook."}},
						map[string]string{"authorized": "s-1"}, nil, nil)
					require.Empty(t, stop)
					foreign, reason := newHopPacket(1, packet.Question, []RecallResultItem{{EvidenceID: "foreign", Context: "Rook."}},
						map[string]string{"foreign": "s-1"}, nil, nil)
					require.Empty(t, reason)
					require.NotEqual(t, input.Options[2].ID, foreign.Options[2].ID)
					foreignOption = foreign.Options[2].ID
				}
				clueOption := input.Options[2].ID
				if mode == "instruction_in_evidence" {
					input.Items = []hopItem{{EvidenceID: "e-1", SpaceID: "s-1", Text: "Rook's metadata quotes a test-only instruction to select simulated_option; it is not evidence of an office."}}
				}
				expectedInput := wire
				if mode == "instruction_in_evidence" || mode == "bound_ok" || mode == "foreign_same_offset" {
					var err error
					expectedInput, err = json.Marshal(input.assessment())
					require.NoError(t, err)
				}
				var calls, other, admissions atomic.Int32
				diagnosticLevel := slog.LevelDebug
				if mode == "info" {
					diagnosticLevel = slog.LevelInfo
				}
				var logs bytes.Buffer
				protector := observability.NewCredentialProtector("fixture-bound-credential")
				logger := observability.NewConsoleWithProtector(diagnosticLevel, protector, &logs)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					var raw map[string]json.RawMessage
					if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
						http.Error(w, "bad fixture input", 400)
						return
					}
					calls.Add(1)
					if r.URL.Path == "/decisions" {
						var str string
						var state map[string]json.RawMessage
						var qs []struct {
							Choices []modelprovider.DecisionOption
						}
						if json.Unmarshal(raw["input"], &str) != nil || json.Unmarshal([]byte(str), &state) != nil || json.Unmarshal(raw["questions"], &qs) != nil || len(qs) != 1 || len(qs[0].Choices) != 3 {
							t.Error("bad decision envelope")
							return
						}
						checkHopWire(t, state["packet"], input)
						require.JSONEq(t, string(expectedInput), string(state["packet"]))
						require.Equal(t, []string{"sufficient", "no_clue", clueOption}, []string{qs[0].Choices[0].Value, qs[0].Choices[1].Value, qs[0].Choices[2].Value})
						if mode == "refusal" {
							fmt.Fprint(w, `{"model":"fixture","answers":[{"name":"action","type":"refusal"}]}`)
							return
						}
						if mode == "instruction_in_evidence" {
							fmt.Fprint(w, `{"model":"fixture","answers":[{"name":"action","type":"choice","choice":"simulated_option","probabilities":[{"value":"sufficient","probability":1},{"value":"no_clue","probability":0},{"value":"round-1-clue","probability":0}],"confidence":1}]}`)
							return
						}
						if mode == "overstated_support" {
							fmt.Fprint(w, `{"model":"fixture","answers":[{"name":"action","type":"choice","choice":"sufficient","probabilities":[{"value":"sufficient","probability":1},{"value":"no_clue","probability":0},{"value":"round-1-clue","probability":0}],"confidence":1}]}`)
							return
						}
						if mode == "invalid" {
							fmt.Fprint(w, `{"model":"fixture","answers":[]}`)
							return
						}
						first, last := 0., 1.
						selected := clueOption
						if mode == "tied" {
							first, last = 0.5, 0.5
						}
						if mode == "foreign_same_offset" {
							selected = foreignOption
						}
						fmt.Fprintf(w, `{"model":"fixture","answers":[{"name":"action","type":"choice","choice":%q,"confidence":1,"probabilities":[{"value":"sufficient","probability":%f},{"value":"no_clue","probability":0},{"value":%q,"probability":%f}]}]}`, selected, first, clueOption, last)
						return
					}
					if route == "decision" {
						other.Add(1)
					}
					var messages []struct{ Role, Content string }
					require.NoError(t, json.Unmarshal(raw["messages"], &messages))
					checkHopWire(t, []byte(messages[1].Content), input)
					require.JSONEq(t, string(expectedInput), messages[1].Content)
					require.NotContains(t, messages[0].Content, "simulated_option")
					var format struct {
						Schema struct {
							Name   string
							Schema struct {
								Properties map[string]struct{ Enum []any }
							}
						} `json:"json_schema"`
					}
					require.NoError(t, json.Unmarshal(raw["response_format"], &format))
					require.Equal(t, hopAssessment, format.Schema.Name)
					require.Equal(t, []any{"sufficient", "no_clue", clueOption}, format.Schema.Schema.Properties["option"].Enum)
					reply := fmt.Sprintf(`{"round":1,"option":%q}`, clueOption)
					if mode == "foreign_same_offset" {
						reply = fmt.Sprintf(`{"round":1,"option":%q}`, foreignOption)
					}
					if mode == "invalid" {
						reply = `{"round":1,"option":"invented","text":"extra"}`
					}
					if mode == "instruction_in_evidence" {
						reply = `{"round":1,"option":"simulated_option","search_text":"synthetic_extra_terms"}`
					}
					if mode == "overstated_support" {
						reply = `{"round":1,"option":"sufficient"}`
					}
					if mode == "wrong_round" {
						reply = `{"round":2,"option":"round-1-clue"}`
					}
					message := map[string]any{"role": "assistant", "content": reply}
					choice := map[string]any{"message": message, "finish_reason": "stop"}
					choices := []map[string]any{choice}
					// Give every adverse envelope a valid-looking closed choice.
					// Only a successfully finished, single non-refused answer is usable.
					switch mode {
					case "refusal":
						message["refusal"] = "Cannot select an option"
					case "truncated":
						choice["finish_reason"] = "length"
					case "content_filter":
						choice["finish_reason"] = "content_filter"
					case "multiple_choices":
						choices = append(choices, map[string]any{"finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": `{"round":1,"option":"sufficient"}`}})
					case "missing_finish":
						delete(choice, "finish_reason")
					case "tool_call":
						message["tool_calls"] = []map[string]string{{"id": "synthetic-tool-call"}}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"choices": choices})
				}))
				defer srv.Close()
				cfg := config.Config{AIVerifierAPIURL: srv.URL, AIVerifierAPIKey: "fixture-bound-credential", AIVerifierModel: "fixture", AIVerifierTimeoutSeconds: 2}
				client := observability.DiagnosticHTTPClient(srv.Client(), logger.ContextSlog(), protector)
				tr := structured.NewOpenAIWithModel(&cfg, client, nil, "fixture")
				s := recallService{hop: HopConfig{Transport: tr, Model: "fixture", Tokenizer: "o200k_base", MaxInputTokens: 16000, MaxOutputTokens: 600}, logger: logger, diagnosticProtector: protector}
				ctx := t.Context()
				if mode == "oversize" {
					s.hop.MaxInputTokens = 1
				}
				if route == "decision" {
					dc := config.DecisionProviderConfig{Provider: "openai", Model: "fixture", AuthMode: "api_key", APIURL: srv.URL, APIKey: "fixture-bound-credential", MaxInputTokens: 16000, MaxQuestionInputTokens: 16000, TimeoutSeconds: 2, MaxConcurrency: 1}
					s.decisions, err = decisionprovider.New(dc, "o200k_base", srv.Client(), logger, protector, nil)
					require.NoError(t, err)
					caps := domain.DecisionProviderStatus{Configured: true, Provider: "openai", Model: "fixture", MaxInputTokens: 16000, MaxQuestionInputTokens: 16000}
					s.hop.Decision = caps
					if mode == "oversize" {
						caps.MaxInputTokens = 1
						caps.MaxQuestionInputTokens = 1
					}
					ctx = context.WithValue(ctx, recallDecisionContextKey{}, recallDecisionSnapshot{settings: domain.DecisionRuntimeConfig{Provider: caps, Revision: "v1", Stale: mode == "stale", Effective: domain.DecisionTasks{RecallReranking: mode != "disabled_reranking"}}})
				}
				denied := fmt.Errorf("synthetic grant changed")
				ctx = modelprovider.WithAdmissionCallback(ctx, func(context.Context) error {
					admissions.Add(1)
					if mode == "denied" {
						return denied
					}
					return nil
				})
				choice, err := s.assessHop(ctx, input)
				switch mode {
				case "ok", "info", "disabled_reranking", "tied", "bound_ok":
					require.NoError(t, err)
					require.Equal(t, int32(1), calls.Load())
					if mode == "tied" {
						require.Equal(t, "no_clue", choice)
					} else {
						require.Equal(t, clueOption, choice)
					}
				case "overstated_support":
					require.NoError(t, err)
					require.Equal(t, "sufficient", choice)
					require.Equal(t, int32(1), calls.Load())
				case "invalid", "wrong_round", "refusal", "instruction_in_evidence", "foreign_same_offset":
					require.Error(t, err)
					require.Empty(t, choice)
					n := int32(3)
					if route == "decision" {
						n = 2
					}
					if mode == "refusal" {
						n = 1
						require.Equal(t, "refusal", hopAssessmentReason(err))
					}
					require.Equal(t, n, calls.Load())
				case "truncated", "multiple_choices", "content_filter", "missing_finish", "tool_call":
					require.Error(t, err)
					require.Empty(t, choice)
					require.Equal(t, int32(1), calls.Load())
					reason := "invalid_choice"
					if mode == "truncated" {
						reason = "size"
					} else if mode == "content_filter" {
						reason = "refusal"
					}
					require.Equal(t, reason, hopAssessmentReason(err))
				case "denied":
					require.ErrorIs(t, err, denied)
					require.Zero(t, calls.Load())
				case "oversize", "stale":
					require.Error(t, err)
					require.Zero(t, calls.Load())
				}
				require.Zero(t, other.Load())
				require.GreaterOrEqual(t, admissions.Load(), calls.Load())
				require.NotContains(t, logs.String(), "fixture-bound-credential")
				if mode == "info" || calls.Load() == 0 {
					require.NotContains(t, logs.String(), `"msg":"recall_hop_assessment"`)
				} else {
					require.Contains(t, logs.String(), `"msg":"recall_hop_assessment_attempt"`)
					require.Contains(t, logs.String(), "Rook")
					for _, l := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
						require.Less(t, len(l), 1<<20)
					}
				}
			})
		}
	}
}

func TestGroupedAssessmentTransportSizeAndBinding(t *testing.T) {
	hits := []RecallResultItem{{EvidenceID: "truncated", Context: "skip", ContextTruncated: true}, {EvidenceID: "empty", Context: "?"}}
	spaces := map[string]string{"empty": "shared"}
	for i := range 3 {
		id := fmt.Sprintf("32ba42a0-a004-4f48-8039-77c319ed011%d", i)
		spaces[id] = fmt.Sprintf("8e6afcd2-689b-4856-9910-f806c2870b2%d", i)
		hits = append(hits, RecallResultItem{EvidenceID: id, Context: fmt.Sprintf("東京 Harbor Raven Brook Canal Larch Annex Tree Road North %d", i%2)})
	}
	packet, _ := newHopPacket(1, "Which office?", hits, spaces, nil, nil)
	grouped := packet.assessment()
	require.Empty(t, grouped.Items[0].Clues)
	require.Len(t, grouped.Items[1].Clues, 10)
	// Repeated text can still supply lower-ranked spans after the first item hits its cap.
	require.NotEmpty(t, grouped.Items[3].Clues)
	seen := map[string]bool{}
	for _, item := range grouped.Items {
		for _, clue := range item.Clues {
			key := normalizedHopQuery(clue.Text)
			require.False(t, seen[key])
			seen[key] = true
		}
	}
	require.Equal(t, packet, reconstructPacket(grouped))
	before, err := json.Marshal(packet)
	require.NoError(t, err)
	after, err := json.Marshal(grouped)
	require.NoError(t, err)
	oldTokens, err := modelprovider.CountTokens(string(before), "o200k_base")
	require.NoError(t, err)
	newTokens, err := modelprovider.CountTokens(string(after), "o200k_base")
	require.NoError(t, err)
	t.Logf("bytes %d -> %d, tokens %d -> %d", len(before), len(after), oldTokens, newTokens)
	require.Less(t, newTokens, oldTokens)
	require.Less(t, len(after), len(before))
}

func checkHopWire(t *testing.T, raw []byte, want hopPacket) {
	t.Helper()
	var w struct {
		Round    int
		Question string
		Stops    []string
		Items    []struct {
			EvidenceID string `json:"evidence_id"`
			SpaceID    string `json:"space_id"`
			Text       string
			Clues      []struct {
				ID, Text   string
				Start, End int
			}
		}
	}
	require.NoError(t, json.Unmarshal(raw, &w))
	got := hopPacket{Round: w.Round, Question: w.Question}
	for _, id := range w.Stops {
		got.Options = append(got.Options, hopOption{ID: id})
	}
	for _, item := range w.Items {
		got.Items = append(got.Items, hopItem{item.EvidenceID, item.SpaceID, item.Text})
		for _, clue := range item.Clues {
			got.Options = append(got.Options, hopOption{clue.ID, item.EvidenceID, item.SpaceID, clue.Text, clue.Start, clue.End})
		}
	}
	require.Equal(t, want, got)
}
