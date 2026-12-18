package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	h "github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/recall"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
	"github.com/stretchr/testify/require"
)

func TestSplitEvaluationReadOnlyBinding(t *testing.T) {
	dir := t.TempDir()
	profile := filepath.Join(dir, "profile.json")
	m := h.Manifest{TrialIdentity: h.TrialIdentity{RecallTrial: "split", ReaderPolicy: "single", ManifestHash: strings.Repeat("f", 64)}, RunID: "42-hotpotqa-off-single", Mode: "fixtures", OutputDir: filepath.Join(dir, "public"), Model: "fixture", EmbeddingModel: "text-embedding-3-small", EmbeddingDimensions: 1536}
	require.NoError(t, os.WriteFile(profile, []byte(`{"profile":"","run_id":"42-hotpotqa-off-single","recall_trial":"split","reader_policy":"single","manifest_sha256":"`+m.ManifestHash+`"}`), 0600))
	var server runtimeContainer
	require.NoError(t, json.Unmarshal([]byte(`{"Mounts":[{"Type":"bind","Destination":"/run/dense-mem-recall.json","RW":false}]}`), &server))
	server.Mounts[0].Source = profile
	server.Config.Env = []string{
		"DENSE_MEM_EVAL_RECALL_RUN=" + m.RunID, "RECALL_EXPANSION_ENABLED=false", "LOG_LEVEL=debug",
		"AI_VERIFIER_MODEL=fixture", "AI_API_EMBEDDING_MODEL=text-embedding-3-small", "AI_API_EMBEDDING_DIMENSIONS=1536",
		"AI_API_URL=http://fixture-provider:8787/v1", "AI_VERIFIER_API_URL=http://fixture-provider:8787/v1",
	}
	require.NoError(t, validateSplitRuntime(m, os.Getenv, server))
	server.Mounts[0].RW = true
	require.Error(t, validateSplitRuntime(m, os.Getenv, server))
	server.Mounts[0].RW = false
	m.ReaderPolicy = "multi_turn"
	require.Error(t, validateSplitRuntime(m, os.Getenv, server))
	m.ReaderPolicy = "single"
	server.Config.Env[1] = "RECALL_EXPANSION_ENABLED=true"
	require.Error(t, validateSplitRuntime(m, os.Getenv, server))
}

func TestSplitEvaluationAuthorizedPostStopJoin(t *testing.T) {
	for _, variant := range []string{"ok", "matched", "bad_vote", "bad_order", "bad_context", "duplicate_vector", "mismatched_scope", "stale_recall", "missing_packet", "wrong_candidate", "wrong_selection", "duplicate_initial", "missing_decision", "oversized_projection", "sink_failure"} {
		t.Run(variant, func(t *testing.T) {
			m := h.Manifest{TrialIdentity: h.TrialIdentity{RecallTrial: "split", ReaderPolicy: "single"}, RunID: "42-hotpotqa-off-single", Phase: "answers", Dataset: "hotpotqa", Condition: "off"}
			q := h.Question{ID: "hotpotqa:0", Query: "raw-question-content-canary", GoldSources: []string{"gold-a", "gold-b"}}
			questions := []h.Question{q}
			if variant == "matched" {
				questions[0].Query = "Ada Lovelace biography"
				q = questions[0]
				second := q
				second.ID, second.Query = "hotpotqa:1", "  "+q.Query+" "
				questions = append(questions, second)
			}
			r := newRetrievalReplay(m, questions)
			scope := h.Scope{TeamID: "private-team-canary", OwnerID: "private-owner-canary", SpaceID: "private-space-canary", CredentialID: "private-credential-canary", Generation: 1}
			canonical := map[string]h.CanonicalEvidence{"a": {SourceID: "gold-a", Content: "one"}, "b": {SourceID: "gold-b", Content: "two"}}
			r.seed = &h.RetrievalSeed{Scope: scope, Canonical: canonical,
				Corpus:  map[string]h.CorpusItem{"gold-a": {Content: "one"}, "gold-b": {Content: "two"}},
				Mapping: h.KnowledgeMapping{Partitions: map[string][]h.ImportedPartition{"gold-a": {{EvidenceID: "a", SpanEnd: 3}}, "gold-b": {{EvidenceID: "b", SpanEnd: 3}}}}}
			hits := []h.ReplayHit{{ID: "a", Context: "one"}}
			controlled := variant == "matched" || variant == "bad_vote" || variant == "bad_order" || variant == "bad_context" || variant == "duplicate_vector"
			if variant == "matched" {
				canonical["c"] = h.CanonicalEvidence{SourceID: "duplicate", Content: "one"}
				canonical["b"] = h.CanonicalEvidence{SourceID: "gold-b", Content: "Ada Lovelace."}
				for _, id := range []string{"b", "c"} {
					item := canonical[id]
					r.seed.Corpus[item.SourceID] = h.CorpusItem{Content: item.Content}
					r.seed.Mapping.Partitions[item.SourceID] = []h.ImportedPartition{{EvidenceID: id, SpanEnd: len(item.Content)}}
					hits = append(hits, h.ReplayHit{ID: id, Context: item.Content})
				}
			} else if controlled {
				hits = append(hits, h.ReplayHit{ID: "b", Context: "two"})
			}
			score, err := r.seed.ScoreReplay(q, hits)
			require.NoError(t, err)
			id := uuid.NewString()
			call := h.MemoryCall{Tool: "recall_memory", CorrelationID: id}
			score.Policy, score.MemoryCalls, score.Completed = "single", 1, true
			score.TrialObservation = &h.Observation{QuestionID: q.ID, Initial: call, Hosts: []h.HostResult{{Policy: "single", Calls: []h.MemoryCall{call}}}}
			report := h.NewReport(m, len(r.seed.Corpus), len(questions))
			report.Identity.CanonicalHash, report.Identity.MappingHash = strings.Repeat("a", 64), strings.Repeat("b", 64)
			report.Scores = []h.CaseScore{score}
			encode := func(v any) []byte { data, e := json.Marshal(v); require.NoError(t, e); return data }
			initial := encode(map[string]any{"question_id": q.ID, "condition": "off", "correlation_id": id, "call": map[string]any{"tool": call.Tool, "result": map[string]any{"recall_id": "initial", "results": hits}}})
			require.NoError(t, r.Initial(initial))
			if variant == "duplicate_initial" {
				require.Error(t, r.Initial(initial))
				return
			}
			logs := searchLogs{calls: map[string]*callRecords{id: {measured: &h.CallTiming{Tool: call.Tool, Successful: true, Statements: 1}}}}
			r.trialLogs = &logs
			header := map[string]any{"team_id": scope.TeamID, "profile_id": scope.OwnerID, "credential_id": scope.CredentialID, "correlation_id": uuid.NewString(), "recall_id": "followup", "evidence_ids": []string{"b"}}
			require.NoError(t, r.observe("recall_selected", encode(header), nil))
			require.Empty(t, r.requests)
			header["correlation_id"], header["recall_id"], header["evidence_ids"] = id, "initial", []string{"a"}
			if controlled {
				var selected []string
				for _, hit := range hits {
					selected = append(selected, hit.ID)
				}
				header["evidence_ids"] = selected
			}
			if variant == "mismatched_scope" {
				header["profile_id"] = "other"
			}
			if variant == "stale_recall" {
				header["recall_id"] = "different"
			}
			if variant == "wrong_selection" {
				header["evidence_ids"] = []string{"b"}
			}
			require.NoError(t, r.observe("recall_selected", encode(header), nil))
			header["space_id"], header["diagnostic_capture_id"], header["strict"], header["generation"], header["index_id"], header["index_generation"] = scope.SpaceID, "capture-canary", 1, 1, "private-index-canary", 1
			packet := replayPacket{
				Query: q.Query, TextRun: true, VectorRun: true, Generation: 1, IndexID: "private-index-canary", IndexGeneration: 1,
				Space: scope.SpaceID, Capture: "capture-canary", Expected: map[string]int64{scope.SpaceID: 1},
				Strict: 1, Limit: 2, CandidateLimit: rc.MaxRecallCandidateCount, Decision: true,
				Text:   []search.SearchHit{{SourceID: "a", SearchDocumentID: "https://wire-id-canary.example/private"}},
				Vector: []search.SearchHit{{SourceID: "b"}}, Pool: []string{"b", "a"}, Order: []string{"a", "b"}, Selected: []string{"a", "b"}, Scores: []float64{.04, .02},
			}
			count := 140 // force the actual protected console to chunk the projection
			if variant == "oversized_projection" {
				count = rc.MaxRecallCandidateCount
			}
			for i := 0; i < count; i++ {
				evidence := fmt.Sprintf("private-evidence-canary-%03d", i)
				canonical[evidence] = h.CanonicalEvidence{SourceID: "non-gold"}
				packet.Text = append(packet.Text, search.SearchHit{SourceID: evidence})
			}
			if controlled {
				packet.Decision = false
				packet.Limit = 10
				packet.Strict = 0
				header["strict"] = 0
				packet.Text = []search.SearchHit{{SourceKind: "evidence", SourceID: "b"}}
				packet.Vector = []search.SearchHit{{SourceKind: "evidence", SourceID: "a"}}
				packet.Pool = []string{"a", "b"}
				packet.RelaxedWeight, packet.WeightReason = recall.RelaxedTextWeight, "usable_vector"
				if variant == "matched" {
					packet.Plan.Phrases = []string{"ada lovelace"}
					packet.Text = append(packet.Text, search.SearchHit{SourceKind: "evidence", SourceID: "c"})
					packet.Pool = append(packet.Pool, "c")
				}
				text := map[string]string{}
				packet.Hydrated = map[string]string{}
				for _, key := range packet.Pool {
					text[key] = canonical[key].Content
					packet.Hydrated[key] = hashBytes([]byte(text[key]))
				}
				order, err := recall.ReplayRanking(packet, text, packet.RelaxedWeight, false)
				require.NoError(t, err)
				packet.Fused, packet.Order, packet.Selected, packet.Scores = order.Fused, order.Refined, order.Selected, order.Scores
				switch variant {
				case "bad_vote":
					packet.RelaxedWeight = 1
				case "bad_order":
					packet.Order = []string{"b", "a"}
				case "bad_context":
					packet.Hydrated["a"] = packet.Hydrated["b"]
				case "duplicate_vector":
					packet.Vector = append(packet.Vector, packet.Vector[0])
				}
			} else if variant != "missing_decision" {
				header["evidence_ids"] = []string{"a"}
				require.NoError(t, r.observe("recall_decision_order", encode(header), nil))
			}
			if variant == "wrong_candidate" {
				packet.Text = nil
				packet.Strict = 0
				header["strict"] = 0
			}
			require.NoError(t, r.observe("recall_ranking", encode(header), nil))
			if variant != "missing_packet" {
				var payload map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(encode(packet), &payload))
				if !controlled {
					payload["Fused"] = json.RawMessage(`[{"ID":"b","Score":0.02},{"ID":"a","Score":0.04}]`)
				}
				require.NoError(t, r.observe("recall_ranked_candidates", encode(header), encode(payload)))
			}
			if variant == "matched" {
				second := questions[1]
				secondID := uuid.NewString()
				secondCall := h.MemoryCall{Tool: call.Tool, CorrelationID: secondID}
				secondScore, err := r.seed.ScoreReplay(second, hits)
				require.NoError(t, err)
				secondScore.Policy, secondScore.MemoryCalls, secondScore.Completed = "single", 1, true
				secondScore.TrialObservation = &h.Observation{QuestionID: second.ID, Initial: secondCall, Hosts: []h.HostResult{{Policy: "single", Calls: []h.MemoryCall{secondCall}}}}
				report.Scores = append(report.Scores, secondScore)
				logs.calls[secondID] = &callRecords{measured: &h.CallTiming{Tool: call.Tool, Successful: true, Statements: 1}}
				require.NoError(t, r.Initial(encode(map[string]any{"question_id": second.ID, "condition": "off", "correlation_id": secondID, "call": map[string]any{"tool": call.Tool, "result": map[string]any{"recall_id": "second", "results": hits}}})))
				packet.Capture = "second-capture"
				header["correlation_id"], header["recall_id"], header["diagnostic_capture_id"] = secondID, "second", packet.Capture
				require.NoError(t, r.observe("recall_selected", encode(header), nil))
				require.NoError(t, r.observe("recall_ranking", encode(header), nil))
				require.NoError(t, r.observe("recall_ranked_candidates", encode(header), encode(packet)))
			}
			var console bytes.Buffer
			var sink io.Writer = &console
			if variant == "sink_failure" {
				sink = io.MultiWriter(&console, splitRankingBrokenSink{})
			}
			protector := h.NewRunnerCredentialProtector("provider-key-console-canary")
			capture := h.NewConsoleCapture(sink, nil, protector, m.RunID)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			capture.Replay = r
			capture.BeginCapture(cancel)
			collector := searchLogs{split: true}
			if variant != "sink_failure" {
				require.NoError(t, collector.timing(ctx, capture, "recall_decision_route", string(encode(map[string]string{
					"correlation_id": id, "reason": "provider_enabled", "configured_model": "provider-key-console-canary",
				}))))
			}
			err = capture.DrainCapture(ctx, scope, canonical, report, true)
			if variant == "matched" {
				require.NoError(t, err)
				got := report.Scores[0].WeightReplay
				require.Len(t, got.Arms, 4)
				require.True(t, got.RareName)
				require.Equal(t, 1, got.QueryGroup)
				require.Equal(t, got.QueryGroup, report.Scores[1].WeightReplay.QueryGroup)
				require.Equal(t, got.Arms, report.Scores[1].WeightReplay.Arms)
				require.Equal(t, []uint32{3}, got.Arms["zero"].Returned)
				require.Equal(t, []uint32{1}, got.Arms["removed"].Returned)
				require.Contains(t, console.String(), "retrieval_weight_replay")
				require.NotContains(t, console.String(), "gold-a")
				return
			}
			if variant != "ok" {
				if controlled {
					require.Contains(t, console.String(), "retrieval_replay_divergence")
				}
				require.Error(t, err)
				require.Nil(t, report.Scores[0].Membership)
				require.NotContains(t, console.String(), "split_capture_verified")
				return
			}
			require.NoError(t, err)
			got := report.Scores[0]
			require.Equal(t, "reranking", got.WeightReplay.Excluded)
			require.Equal(t, []uint32{3}, got.Membership.CandidateUnion)
			require.Equal(t, []uint32{1}, got.Membership.Returned)
			require.Nil(t, got.TrialObservation)
			require.NotContains(t, string(encode(got)), id)
			require.NotContains(t, string(encode(got)), "gold-a")
			require.NotContains(t, string(encode(got)), "evidence_sha256")
			for _, value := range []string{id, q.Query, scope.TeamID, scope.OwnerID, scope.SpaceID, scope.CredentialID, "capture-canary", "private-index-canary", "wire-id-canary", "private-evidence-canary", "provider-key-console-canary"} {
				require.NotContains(t, console.String(), value)
			}
			receipt := readSplitRankingConsole(t, console.Bytes(), m.RunID, id)
			require.Equal(t, 1, receipt.Version)
			require.Equal(t, q.ID, receipt.QuestionID)
			require.Equal(t, m.Dataset, receipt.Dataset)
			require.Equal(t, m.ReaderPolicy, receipt.ReaderPolicy)
			require.Equal(t, hashBytes([]byte(scope.SpaceID)), receipt.SpaceHash)
			require.Equal(t, hashBytes([]byte("capture-canary")), receipt.CaptureHash)
			require.Equal(t, hashBytes([]byte("initial")), receipt.RecallHash)
			require.Equal(t, []int{0}, receipt.Strict)
			require.Equal(t, []int{141}, receipt.Vector)
			require.Equal(t, hashBytes([]byte("private-evidence-canary-000")), receipt.EvidenceSHA256[1])
			require.Equal(t, []int{141, 0}, receipt.Fused)
			require.Equal(t, []float64{.02, .04}, receipt.FusedScores)
			require.Equal(t, []int{141, 0}, receipt.Pool)
			require.Equal(t, []int{0, 141}, receipt.Refined)
			require.Equal(t, []int{0, 141}, receipt.Selected)
			require.Equal(t, []int{0}, receipt.Decision)
			require.Equal(t, []int{0}, receipt.Returned)
			require.Equal(t, []int{1}, receipt.ReturnedSlots)
		})
	}
}

type splitRankingBrokenSink struct{}

func (splitRankingBrokenSink) Write([]byte) (int, error) {
	return 0, errors.New("synthetic console write failure")
}

func readSplitRankingConsole(t *testing.T, body []byte, runID, correlation string) splitRankingReceipt {
	t.Helper()
	var size, count, sequence, chunks int
	var digest string
	var joined strings.Builder
	var verified, route bool
	for _, line := range bytes.Split(bytes.TrimSpace(body), []byte("\n")) {
		var record struct {
			RunID    string                            `json:"run_id"`
			Sequence int                               `json:"sequence"`
			Kind     string                            `json:"kind"`
			Level    string                            `json:"level"`
			Payload  json.RawMessage                   `json:"payload"`
			Chunk    observability.DiagnosticBodyChunk `json:"payload_chunk"`
		}
		require.Less(t, len(line), 1<<20)
		require.NoError(t, json.Unmarshal(line, &record))
		require.Equal(t, runID, record.RunID)
		if record.Kind == "retrieval_weight_excluded" {
			require.Equal(t, "WARN", record.Level)
			require.Contains(t, string(record.Payload), "reranking")
			continue
		}
		if record.Kind == "retrieval_weight_coverage" {
			require.Equal(t, "INFO", record.Level)
			require.Contains(t, string(record.Payload), `"excluded":1`)
			continue
		}
		require.Equal(t, "DEBUG", record.Level)
		switch record.Kind {
		case "recall_decision_route":
			var payload map[string]string
			require.NoError(t, json.Unmarshal(record.Payload, &payload))
			require.Equal(t, hashBytes([]byte(correlation)), payload["correlation_sha256"])
			require.Equal(t, "provider_enabled", payload["reason"])
			route = true
		case "split_ranking_verified":
			chunk := record.Chunk
			if chunks == 0 {
				size, count, digest, sequence = chunk.OriginalBytes, chunk.Count, chunk.SHA256, record.Sequence
			}
			require.Equal(t, sequence, record.Sequence)
			require.Equal(t, "captured", chunk.State)
			require.Equal(t, chunks, chunk.Index)
			require.Equal(t, size, chunk.OriginalBytes)
			require.Equal(t, count, chunk.Count)
			require.Equal(t, digest, chunk.SHA256)
			require.LessOrEqual(t, len(chunk.Body), 2048)
			joined.WriteString(chunk.Body)
			chunks++
		case "split_capture_verified":
			require.Greater(t, count, 1)
			require.Equal(t, count, chunks)
			require.Equal(t, size, joined.Len())
			require.Equal(t, digest, hashBytes([]byte(joined.String())))
			require.Greater(t, record.Sequence, sequence)
			verified = true
		default:
			t.Fatalf("unexpected protected event %s", record.Kind)
		}
	}
	require.True(t, verified && route)
	var event h.Event
	require.NoError(t, json.Unmarshal([]byte(joined.String()), &event))
	require.Equal(t, "split_ranking_verified", event.Kind)
	var receipt splitRankingReceipt
	require.NoError(t, json.Unmarshal(event.Payload, &receipt))
	require.Equal(t, hashBytes([]byte(correlation)), receipt.CorrelationHash)
	return receipt
}
