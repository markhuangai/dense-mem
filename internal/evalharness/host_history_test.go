package evalharness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/stretchr/testify/require"
)

func TestReaderHistoryWire(t *testing.T) {
	for _, turns := range []int{1, 2, 8} {
		t.Run(fmt.Sprint(turns), func(t *testing.T) {
			t.Parallel()
			q, o, _, _, _ := scoringFixture()
			id := fmt.Sprintf("early-%d", turns)
			o.Initial.Result["results"] = []any{map[string]any{"evidence_id": id, "context": "Early quote", "equivalent_evidence_ids": []any{"hidden"}}}
			policy := "multi_turn"
			if turns == 1 {
				policy = "single"
			}
			var logs bytes.Buffer
			capture := newRunnerCaptureFixture(&logs, id)
			memory := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Params struct {
						Name      string
						Arguments map[string]any
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				args := request.Params.Arguments
				result := map[string]any{"results": []any{}}
				if request.Params.Name == "trace_memory" {
					if args["evidence_id"] != id {
						t.Error("different trace")
					}
					result = map[string]any{"evidence": map[string]any{"evidence_id": id, "content": "Early quote"}, "occurrences": []any{map[string]any{"evidence_id": "trace", "content": "extra"}}}
				} else {
					if fmt.Sprint(args["known_evidence_ids"]) != "["+id+" trace]" || args["limit"] != float64(10) || args["topic_limit"] != float64(3) {
						t.Error("wrong follow-up scope")
					}
				}
				if err := json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"structuredContent": result}}); err != nil {
					t.Error(err)
				}
			}))
			defer memory.Close()
			var wire [][]byte
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				wire = append(wire, data)
				action := hostAction{Action: "answer", Answer: "Postgres", Citations: []Citation{{EvidenceID: id, Quote: "Early quote"}}}
				if len(wire) < turns {
					action = hostAction{Action: "recall", Query: "more", Citations: []Citation{}}
					if len(wire) == 1 {
						action = hostAction{Action: "trace", EvidenceID: id, Citations: []Citation{}}
					}
				}
				data, err = json.Marshal(action)
				if err != nil {
					t.Error(err)
					return
				}
				if err := json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": string(data)}, "finish_reason": "stop"}}}); err != nil {
					t.Error(err)
				}
			}))
			client := &HTTPClient{BaseURL: memory.URL, APIKey: "fixture", Client: memory.Client(), Capture: capture}
			result := RunHost(t.Context(), client, AnswerTransport{URL: upstream.URL, Client: upstream.Client(), Capture: capture}, Manifest{RunID: id, Model: "fixture", ContextWindowTokens: 300000}, HostQuestion{q.ID, q.Query}, o.Initial, policy, "off")
			upstream.Close()
			require.Empty(t, result.Error)
			require.Len(t, result.Calls, turns)
			require.Len(t, wire, turns)
			require.Equal(t, id, result.Citations[0].EvidenceID)
			total, oldTotal := 0, 0
			for i, body := range wire {
				var raw map[string]any
				require.NoError(t, json.Unmarshal(body, &raw))
				messages := raw["messages"].([]any)
				require.Len(t, messages, 2*(i+1))
				actions := []string{"answer", "recall", "topic", "trace"}
				if policy == "single" || i == 7 {
					actions = []string{"answer"}
				}
				request := modelprovider.StructuredRequest{Model: "fixture", SchemaName: "public_rag_answer_v1", Schema: hostSchema(actions)}
				old := request
				var cumulative []json.RawMessage
				entries := 0
				for j, entry := range messages {
					m := entry.(map[string]any)
					msg := modelprovider.Message{Role: m["role"].(string), Content: m["content"].(string)}
					request.Messages = append(request.Messages, msg)
					if msg.Role == "user" {
						var data map[string]json.RawMessage
						require.NoError(t, json.Unmarshal([]byte(msg.Content), &data))
						var calls []json.RawMessage
						require.NoError(t, json.Unmarshal(data["memory_calls"], &calls))
						require.Len(t, calls, 1)
						require.Equal(t, fmt.Sprint(7-j/2), string(data["remaining_memory_calls"]))
						expected, err := readerMessage(q.Query, policy, result.Calls[:j/2+1])
						require.NoError(t, err)
						require.Equal(t, string(expected), msg.Content)
						cumulative = append(cumulative, calls...)
						data["memory_calls"], err = json.Marshal(cumulative)
						require.NoError(t, err)
						entries += len(cumulative)
						encoded, err := json.Marshal(data)
						require.NoError(t, err)
						msg.Content = string(encoded)
						m["content"] = msg.Content
					}
					old.Messages = append(old.Messages, msg)
				}
				total += len(cumulative)
				oldTotal += entries
				require.Len(t, cumulative, i+1)
				require.Equal(t, (i+1)*(i+2)/2, entries)
				control, err := json.Marshal(raw)
				require.NoError(t, err)
				count, err := modelprovider.CountStructuredRequestTokens(request, "o200k_base")
				require.NoError(t, err)
				prior, err := modelprovider.CountStructuredRequestTokens(old, "o200k_base")
				require.NoError(t, err)
				tokens, err := modelprovider.CountTokens(string(body), "o200k_base")
				require.NoError(t, err)
				before, err := modelprovider.CountTokens(string(control), "o200k_base")
				require.NoError(t, err)
				if i == 0 {
					require.Equal(t, control, body)
					require.Equal(t, prior, count)
				} else {
					require.Less(t, count, prior)
					require.Less(t, tokens, before)
					require.Less(t, len(body), len(control))
				}
				t.Logf("turn=%d entries=%d/%d structured_tokens=%d/%d wire_tokens=%d/%d wire_bytes=%d/%d", i+1, len(cumulative), entries, count, prior, tokens, before, len(body), len(control))
			}
			if turns == 8 {
				require.Equal(t, 36, total)
				require.Equal(t, 120, oldTotal)
			}
			require.Contains(t, logs.String(), historyPolicy)
			require.Contains(t, logs.String(), followupPolicy)
			observed := 0
			for _, event := range capturedEvents(t, logs.Bytes()) {
				if event.Kind != "answer_wire_request" {
					continue
				}
				var value struct{ Body json.RawMessage }
				require.NoError(t, json.Unmarshal(event.Payload, &value))
				require.JSONEq(t, string(wire[observed]), string(value.Body))
				observed++
			}
			require.Equal(t, turns, observed)
		})
	}
}

func TestReaderHistoryExclusions(t *testing.T) {
	for _, mode := range []string{"empty", "repeat", "overflow", "oversize", "repair"} {
		t.Run(mode, func(t *testing.T) {
			_, o, _, _, _ := scoringFixture()
			if mode == "empty" {
				o.Initial.Result["results"] = []any{map[string]any{"evidence_id": "no-context"}}
			}
			if mode == "overflow" {
				var rows []any
				for i := range 201 {
					rows = append(rows, map[string]any{"evidence_id": fmt.Sprint(i), "context": "seen"})
				}
				o.Initial.Result["results"] = rows
			}
			var logs bytes.Buffer
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				if mode == "empty" && bytes.Contains(body, []byte("known_evidence_ids")) {
					t.Error("empty exclusions sent")
				}
				rows := []any{}
				if mode == "repeat" {
					rows = append(rows, map[string]any{"evidence_id": testEvidenceA1})
				}
				if err := json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"structuredContent": map[string]any{"results": rows}}}); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			transport := scriptedAnswer(func(_ context.Context, req modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
				calls++
				if mode == "repair" && calls == 1 {
					return modelprovider.StructuredResult{Content: "{}"}, nil
				}
				turn := calls
				if mode == "repair" {
					turn--
					if turn == 1 {
						require.Len(t, req.Messages, 3)
						require.Contains(t, req.Messages[2].Content, "replacement object")
					}
				}
				action := hostAction{Action: "recall", Query: "more", Citations: []Citation{}}
				if turn > 1 {
					action.Action = "answer"
					action.Query = ""
					action.Answer = "ok"
					require.Len(t, req.Messages, 4)
				}
				body, err := json.Marshal(action)
				return modelprovider.StructuredResult{Content: string(body)}, err
			})
			m := Manifest{Model: "fixture", ContextWindowTokens: 100000}
			if mode == "oversize" {
				m.ContextWindowTokens = 8192
			}
			result := RunHost(t.Context(), &HTTPClient{BaseURL: server.URL, APIKey: "fixture", Capture: captureFixture(&logs)}, transport, m, HostQuestion{"id", "question"}, o.Initial, "multi_turn", "off")
			switch mode {
			case "overflow":
				require.Contains(t, result.Error, "200")
				require.Len(t, result.Calls, 1)
			case "repeat":
				require.Contains(t, result.Error, "excluded")
				require.Equal(t, 1, calls)
				require.Len(t, result.Calls, 2)
				require.NotEmpty(t, result.Calls[1].Error)
				require.NotEmpty(t, result.Calls[1].Result)
				require.Contains(t, logs.String(), "host_memory")
			case "oversize":
				require.Equal(t, 0, calls)
				require.Contains(t, result.Error, "context window")
				require.Contains(t, logs.String(), "headroom")
			default:
				require.Empty(t, result.Error)
				require.Len(t, result.Calls, 2)
			}
		})
	}
}

func TestReaderHistoryIdentity(t *testing.T) {
	m := Manifest{OutputDir: filepath.Join(t.TempDir(), "public"), Condition: "off"}
	r := NewReport(m, 1, 1)
	require.Equal(t, historyPolicy, r.Identity.HistoryPolicy)
	require.Equal(t, followupPolicy, r.Identity.TextFollowupPolicy)
	r.ImportedRows = 1
	r.Identity.CanonicalHash = strings.Repeat("a", 64)
	r.Identity.HistoryPolicy = "other"
	_, err := newScoreCheckpoint(m.OutputDir, r)
	require.NoError(t, err)
	_, _, err = RecoverScores(m, 1, []Question{{ID: "q"}})
	require.ErrorContains(t, err, "different identity")
	legacy := Reproducibility{}
	require.NoError(t, json.Unmarshal([]byte(`{"version":1}`), &legacy))
	require.Empty(t, legacy.HistoryPolicy)
	require.Empty(t, NewReport(Manifest{Phase: "retrieval"}, 1, 1).Identity.TextFollowupPolicy)
}

func TestReaderQualityCombinedHost(t *testing.T) {
	q, o, c, m, k := scoringFixture()
	o.Hosts[1].Calls = append(o.Hosts[1].Calls, qualityTrace(), MemoryCall{Tool: "recall_memory", Result: map[string]any{"results": []any{}}})
	o.Hosts[1].Attempts = []ProviderAttempt{{Number: 1, UsageState: "observed", Input: 80, Output: 20, Total: 100}}
	scores, err := ScoreObservation(q, o, c, m, k)
	require.NoError(t, err)
	row := scores[1]
	require.Equal(t, 1.0, row.EM)
	require.Equal(t, 1.0, row.F1)
	require.Greater(t, row.FinalTextCoverage, row.InitialTextCoverage)
	require.Equal(t, 2, row.ValidCitations)
	require.Equal(t, 100, row.TotalTokens)
	failed := HostResult{Policy: "multi_turn", ElapsedMS: 999, Error: "excluded result", Calls: []MemoryCall{o.Initial, {Tool: "recall_memory", Error: "excluded result", Result: map[string]any{"results": []any{map[string]any{"evidence_id": testEvidenceA1}}}}}, Attempts: []ProviderAttempt{{Number: 1, UsageState: "unavailable"}, {Number: 2, UsageState: "unreconciled"}}}
	empty, repeated, failedCalls := 0, 0, 0
	for _, host := range []HostResult{o.Hosts[1], failed} {
		for i, call := range host.Calls {
			if i == 0 || call.Tool != "recall_memory" {
				continue
			}
			if call.Error != "" {
				failedCalls++
			}
			results := call.Result["results"].([]any)
			if len(results) == 0 && call.Error == "" {
				empty++
			}
			for _, hit := range results {
				if slices.Contains(knownEvidence(host.Calls[:i]), hit.(map[string]any)["evidence_id"].(string)) {
					repeated++
				}
			}
		}
	}
	require.Equal(t, []int{1, 1, 1}, []int{empty, repeated, failedCalls})
	scoreHost := func(host HostResult, id string) CaseScore {
		q.ID = id
		o.QuestionID = id
		o.Hosts[1] = host
		scored, err := ScoreObservation(q, o, c, m, k)
		require.NoError(t, err)
		return scored[1]
	}
	failure := scoreHost(failed, "failed")
	require.False(t, failure.Completed)
	require.Equal(t, 1, failure.UsageUnavailable)
	require.Equal(t, 1, failure.UsageUnreconciled)
	noQuote := HostResult{Policy: "multi_turn", Answer: "Postgres", Calls: []MemoryCall{o.Initial}, Citations: []Citation{{EvidenceID: testEvidenceB, Quote: "undelivered"}}, Attempts: []ProviderAttempt{{Number: 1, UsageState: "observed", Input: 40, Output: 10, Total: 50}}}
	rows := []CaseScore{row, failure, scoreHost(noQuote, "uncited")}
	require.Zero(t, rows[2].ValidCitations)
	var times []float64
	var valid, attempted, uncited, tokens, missing int
	var coverage float64
	for _, s := range rows {
		times = append(times, s.FullMS)
		coverage += s.FinalTextCoverage
		valid += s.ValidCitations
		attempted += s.Citations
		tokens += s.TotalTokens
		missing += s.UsageUnavailable + s.UsageUnreconciled
		if s.AnswerWords > 0 && s.ValidCitations == 0 {
			uncited++
		}
	}
	slices.Sort(times)
	require.Equal(t, 999.0, times[(95*len(times)-1)/100])
	require.Equal(t, 2.0/3, coverage/float64(len(rows)))
	require.Equal(t, 1, uncited)
	ratio := func(sum, n int, available bool) *float64 {
		if n == 0 || !available {
			return nil
		}
		v := float64(sum) / float64(n)
		return &v
	}
	require.Equal(t, 2.0/3, *ratio(valid, attempted, true))
	require.Nil(t, ratio(failure.ValidCitations, failure.Citations, true))
	require.Nil(t, ratio(tokens, len(rows), missing == 0))
	require.Equal(t, 50.0, *ratio(tokens, len(rows), true))
	require.Equal(t, 2, missing)
	require.Equal(t, 150, tokens)
}
