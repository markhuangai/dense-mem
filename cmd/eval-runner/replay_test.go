package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	h "github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/observability"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
	"github.com/stretchr/testify/require"
)

type cancelReplayWriter struct {
	bytes.Buffer
	cancel context.CancelFunc
}

func (w *cancelReplayWriter) Write(b []byte) (int, error) {
	if w.cancel != nil && bytes.Contains(b, []byte(`"kind":"retrieval_replay_comparison"`)) && bytes.Contains(b, []byte(`"question_id":"q6"`)) {
		w.cancel()
	}
	return w.Buffer.Write(b)
}

func TestRetrievalReplayFixedPair(t *testing.T) {
	root := t.TempDir()
	scope := h.Scope{TeamID: uuid.NewString(), OwnerID: uuid.NewString(), CredentialID: uuid.NewString(), SpaceID: uuid.NewString(), Generation: 1}
	private := uuid.NewString()
	manifest := func(pass string) h.Manifest {
		id := "42-hotpotqa-off-" + pass
		return h.Manifest{Pass: pass, Phase: "retrieval", RunID: id, Dataset: "hotpotqa", SeedImage: "seed", RegistryHash: "registry", SourceRevision: "revision", EmbeddingModel: "text-embedding-3-small", EmbeddingDimensions: 1536, OutputDir: filepath.Join(root, "dense-mem-eval-"+id, "public")}
	}
	base := manifest("b-live-1")
	require.NoError(t, os.MkdirAll(filepath.Dir(base.OutputDir), 0700))
	v := make([]float32, 1536)
	v[0] = 0.125
	key := hashBytes([]byte("same query"))
	require.NoError(t, publishVectors(base, map[string][]float32{key: v}))
	questions := make([]h.Question, 7)
	for i := range questions {
		questions[i] = h.Question{ID: fmt.Sprint("q", i), Query: "same query", GoldSources: []string{"source"}}
	}
	canonical := map[string]h.CanonicalEvidence{}
	for _, id := range []string{"a", "b", "c", "d"} {
		canonical[id] = h.CanonicalEvidence{SourceID: "source", Content: "passage"}
	}
	run := func(pass, variant string) (string, error) {
		m := manifest(pass)
		replay := newRetrievalReplay(m, questions)
		var raw bytes.Buffer
		var out cancelReplayWriter
		preserve, cancel := context.WithCancel(t.Context())
		defer cancel()
		if variant == "deadline" {
			out.cancel = cancel
		}
		protector := observability.NewCredentialProtector("secret-replay-canary")
		logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &out)
		c := h.NewConsoleCapture(&out, logger.ContextSlog(), protector, m.RunID)
		c.Replay = replay
		c.BeginCapture(func() {})
		s := &searchLogs{collect: true, pass: pass, replay: replay}
		ctx := context.WithValue(t.Context(), searchLogKey{}, s)
		report := h.NewReport(m, 1, 7)
		report.Identity.CanonicalHash = "canonical"
		report.RetrievalCounters = map[string]int64{}
		replay.seed = &h.RetrievalSeed{Identity: "verified", Scope: scope, Corpus: map[string]h.CorpusItem{"source": {Content: "passage"}}, Mapping: h.KnowledgeMapping{Partitions: map[string][]h.ImportedPartition{"source": {{EvidenceID: "a", SpanEnd: 7}}}}, Canonical: canonical}
		wire := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &raw).ContextSlog()
		var selections []func()
		for i, q := range questions {
			ids := []string{"a", "b", "c"}
			text := "passage\n"
			if variant == "drift" {
				switch i {
				case 0:
					ids[1] = "d"
				case 1:
					ids[1], ids[2] = ids[2], ids[1]
				case 2:
					text = "changed"
				}
			}
			var rows []any
			var ordered [][]string
			for j, id := range ids {
				content := "passage"
				if j == 1 {
					content = text
				}
				rows = append(rows, map[string]any{"evidence_id": id, "context": content})
				ordered = append(ordered, []string{"source", id, strings.TrimSpace(content)})
			}
			recall := uuid.NewString()
			call := h.MemoryCall{Tool: "recall_memory", Result: map[string]any{"recall_id": recall, "results": rows}, ElapsedMS: float64(i)}
			if variant == "failed" && i == 0 {
				call.Error = "recall unavailable"
				call.Result = nil
				require.NoError(t, c.Emit("initial_recall", map[string]any{"question_id": q.ID, "condition": "off", "call": call}))
				continue
			}
			if strings.HasSuffix(pass, "2") {
				call.ElapsedMS += 42
			}
			require.NoError(t, c.Emit("initial_recall", map[string]any{"question_id": q.ID, "condition": "off", "call": call}))
			obs := h.Observation{QuestionID: q.ID, Condition: "off", Initial: call}
			for _, policy := range []string{"single", "multi_turn"} {
				obs.Hosts = append(obs.Hosts, h.HostResult{Policy: policy, Calls: []h.MemoryCall{call}})
			}
			scores, err := h.ScoreObservation(q, obs, map[string]h.CorpusItem{"source": {Content: "passage"}}, h.KnowledgeMapping{Partitions: map[string][]h.ImportedPartition{"source": {{EvidenceID: "a", SpanEnd: 7}}}}, canonical)
			require.NoError(t, err)
			score := scores[0]
			score.Policy = "retrieval"
			digest, err := replayHash(ordered)
			require.NoError(t, err)
			require.Equal(t, digest, score.InitialDigest)
			require.Equal(t, []float64{1, 1, 1, 1}, []float64{score.Recall1, score.Recall5, score.Recall10, score.InitialTextCoverage})
			report.Scores = append(report.Scores, score)
			corr := uuid.NewString()
			if i == 6 {
				corr = "secret-replay-canary"
			}
			if variant == "stale" && i == 0 {
				recall = "stale"
			}
			log := wire.With("team_id", scope.TeamID, "profile_id", scope.OwnerID, "credential_id", scope.CredentialID, "correlation_id", corr)
			selections = append(selections, func() { log.Debug("recall_selected", "recall_id", recall, "evidence_ids", ids) })
			for j, space := range []string{private, scope.SpaceID} {
				strict := j
				if variant == "strict" {
					strict = 1 - j
				}
				capture := uuid.NewString()
				summary := func() {
					log.Debug("recall_ranking", "strict", strict, "space_id", space, "diagnostic_capture_id", capture, "generation", 1, "index_id", "index", "index_generation", 1)
				}
				if j == 1 {
					summary()
				}
				if variant == "mixed" && j == 1 {
					capture = uuid.NewString()
				}
				if variant == "missing" && i == 0 && j == 1 {
					continue
				}
				hit := search.SearchHit{SourceID: []string{"a", "b"}[j], TextRank: 1, Distance: 0.5}
				if variant == "drift" && i == 3 && j == 0 {
					hit.Distance += 1e-12
				}
				packet := replayPacket{Query: q.Query, TextRun: true, VectorRun: true, Strict: strict, Generation: 1, IndexID: "index", IndexGeneration: 1, Space: space, Capture: capture, Expected: map[string]int64{private: 1, scope.SpaceID: 1}, Text: []search.SearchHit{{SourceID: []string{"a", "b"}[j], TextRank: 1}}, Vector: []search.SearchHit{hit}, Order: []string{"a", "b", "c"}, Selected: ids[:1]}
				if j == 1 {
					packet.Selected = []string{"b", "c", "d"}
				}
				if variant == "drift" && i == 4 && j == 1 {
					packet.Order = []string{"c", "a", "b"}
				}
				body, err := json.Marshal(packet)
				require.NoError(t, err)
				observability.LogDiagnosticBody(ctx, log, protector, "recall_ranked_candidates", body, maxReplayPacket, slog.String("space_id", space), slog.String("diagnostic_capture_id", capture))
				if j == 0 {
					summary()
				}
			}
		}
		for i := len(selections) - 1; i >= 0; i-- {
			selections[i]()
		}
		n := 8
		if variant == "extra" {
			n++
		}
		for i := range n {
			id := uuid.NewString()
			status := 200
			if i == 0 {
				status = 503
			}
			vector := append([]float32{}, v...)
			if variant == "vector" {
				vector[0]++
			}
			body, err := json.Marshal(map[string]any{"data": []any{map[string]any{"index": 0, "embedding": vector}}})
			require.NoError(t, err)
			for direction, payload := range map[string][]byte{"request": []byte(`{"model":"text-embedding-3-small","dimensions":1536,"input":["same query"]}`), "response": body} {
				observability.LogDiagnosticBody(ctx, wire, protector, "ai_exchange_payload", payload, maxReplayPacket, slog.String("exchange_id", id), slog.String("direction", direction), slog.Int("status_code", status))
			}
		}
		err := logReader(ctx, &raw, c, map[string]h.UsageTotals{})
		if err == nil {
			err = s.freeze(ctx, c, m, questions)
		}
		if variant == "interrupted" {
			c.RecordRuntimeLogFailure(h.CaptureFailure{Kind: "original", Reason: "interrupted"})
		}
		drain := c.DrainCapture(preserve, scope, canonical, report, err == nil && variant != "interrupted")
		if variant == "interrupted" {
			require.Equal(t, "original", c.FirstFailure().Kind)
			require.Contains(t, out.String(), "incomplete_capture_no_comparison")
		}
		if variant == "failed" {
			require.Equal(t, "invalid_initial_join", c.FirstFailure().Reason)
			require.Equal(t, 7, strings.Count(out.String(), `"kind":"initial_recall"`))
			require.NotContains(t, out.String(), "retrieval_replay_comparison")
		}
		if variant == "no-reference" {
			require.Equal(t, "retrieval_replay", c.FirstFailure().Kind)
			require.Equal(t, "comparison_unavailable", c.FirstFailure().Reason)
		}
		if err != nil {
			return out.String(), err
		}
		return out.String(), drain
	}
	_, failed := run("l-fixed-1", "failed")
	require.ErrorContains(t, failed, "incomplete replay capture")
	expired, err := run("l-fixed-1", "deadline")
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 7, strings.Count(expired, `"kind":"retrieval_replay_comparison"`))
	require.NoFileExists(t, filepath.Join(filepath.Dir(base.OutputDir), "replay-l-fixed-1.json"))
	_, interrupted := run("l-fixed-1", "interrupted")
	require.NoError(t, interrupted)
	require.NoFileExists(t, filepath.Join(filepath.Dir(base.OutputDir), "replay-l-fixed-1.json"))
	_, missing := run("overlap-fixed-1", "no-reference")
	require.ErrorContains(t, missing, "missing_comparison_reference")
	for _, pass := range []string{"default-fixed-1", "default-fixed-2", "l-fixed-1", "overlap-fixed-1", "overlap-fixed-2"} {
		out, err := run(pass, "")
		require.NoError(t, err)
		require.Equal(t, 7, strings.Count(out, `"kind":"retrieval_replay_comparison"`))
		require.NotContains(t, out, "retrieval_replay_divergence")
		require.Equal(t, 14, strings.Count(out, `"kind":"retrieval_replay_candidates"`))
		require.Contains(t, out, `"space_id":"`+private+`"`)

		require.NotContains(t, out, "secret-replay-canary")
		if strings.HasPrefix(pass, "overlap") {
			require.Contains(t, out, "l-fixed-1")
		}
	}
	strictOut, strictErr := run("default-fixed-2", "strict")
	require.NoError(t, strictErr)
	require.Contains(t, strictOut, "strict_prefix")
	require.Contains(t, strictOut, "retrieval_stage_summary")
	require.NotContains(t, strictOut, "retrieval_replay_divergence")
	file := filepath.Join(filepath.Dir(base.OutputDir), "replay-default-fixed-1.json")
	stat, err := os.Stat(file)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), stat.Mode().Perm())
	body, err := os.ReadFile(file)
	require.NoError(t, err)
	require.NotContains(t, string(body), "passage")
	require.NotContains(t, string(body), "same query")
	out, err := run("default-fixed-2", "drift")
	require.NoError(t, err)
	require.Equal(t, 3, strings.Count(out, `"kind":"retrieval_replay_divergence"`))
	require.NotContains(t, out, "secret-replay-canary")
	seen := map[string]int{}
	packets := map[string]map[string]replayPacket{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		var record struct {
			Level, Kind string
			Payload     struct {
				Question    string `json:"question_id"`
				Correlation string `json:"correlation_id"`
				Space       string `json:"space_id"`
				Packet      replayPacket
				Difference  replayDifference `json:"first_difference"`
				Parity      bool
			}
		}
		require.NoError(t, json.Unmarshal([]byte(line), &record))
		switch record.Kind {
		case "retrieval_replay_candidates":
			require.Equal(t, "DEBUG", record.Level)
			if packets[record.Payload.Correlation] == nil {
				packets[record.Payload.Correlation] = map[string]replayPacket{}
			}
			packets[record.Payload.Correlation][record.Payload.Space] = record.Payload.Packet
			continue
		case "retrieval_replay_comparison":
			pair := packets[record.Payload.Correlation]
			require.Len(t, pair, 2)
			require.Equal(t, "a", pair[private].Text[0].SourceID)
			require.Equal(t, "b", pair[scope.SpaceID].Vector[0].SourceID)
			require.Equal(t, []string{"a"}, pair[private].Selected)
			require.Equal(t, []string{"a", "b", "c"}, pair[private].Order)
			require.Equal(t, "DEBUG", record.Level)
		case "retrieval_replay_divergence":
			require.Equal(t, "ERROR", record.Level)
			require.False(t, record.Payload.Parity)
		default:
			continue
		}
		q := record.Payload.Question
		seen[q]++
		if change := map[string]string{"q0": "membership", "q1": "permutation", "q2": "text"}[q]; change != "" {
			require.Equal(t, "delivered", record.Payload.Difference.Stage)
			require.Equal(t, change, record.Payload.Difference.Change)
			require.Equal(t, 2, record.Payload.Difference.Rank)
		}
	}
	require.Equal(t, map[string]int{"q0": 2, "q1": 2, "q2": 2, "q3": 1, "q4": 1, "q5": 1, "q6": 1}, seen)
	for _, signal := range []string{"membership", "permutation", "context_sha256", "Distance", `"Stage":"order"`, `"upstream_only":true`} {
		require.Contains(t, out, signal)
	}
	for variant, reason := range map[string]string{"mixed": "mixed_ranking_pair", "stale": "missing_or_stale_join", "missing": "missing_or_stale_join", "extra": "extra_success", "vector": "frozen_vector_mismatch"} {
		_, err := run("default-fixed-2", variant)
		require.ErrorContains(t, err, reason)
	}
	require.NoError(t, os.WriteFile(file, []byte("{}"), 0600))
	_, err = run("default-fixed-2", "")
	require.ErrorContains(t, err, "stale_comparison_reference")
}

func TestRetrievalReplayConcurrentDuplicate(t *testing.T) {
	r := newRetrievalReplay(h.Manifest{}, []h.Question{{ID: "q"}})
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for range 2 {
		wg.Go(func() {
			results <- r.Initial([]byte(`{"question_id":"q","condition":"off","call":{"tool":"recall_memory","result":{"recall_id":"id","results":[]}}}`))
		})
	}
	wg.Wait()
	require.NotEqual(t, <-results == nil, <-results == nil)
}
