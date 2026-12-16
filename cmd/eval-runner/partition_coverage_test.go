package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	h "github.com/markhuangai/dense-mem/internal/evalharness"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/recall"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
	"github.com/stretchr/testify/require"
)

func syntheticSeed(items []h.CorpusItem, split int) *h.RetrievalSeed {
	seed := &h.RetrievalSeed{Scope: h.Scope{SpaceID: "shared", Generation: 1}, Identity: "verified", Corpus: map[string]h.CorpusItem{}, Canonical: map[string]h.CanonicalEvidence{}, Mapping: h.KnowledgeMapping{Partitions: map[string][]h.ImportedPartition{}}}
	for i, item := range items {
		source := item.SourceDocID
		seed.Corpus[source] = item
		text := []rune(item.Content)
		ends := []int{len(text)}
		if i == 0 && split > 0 {
			ends = []int{split, len(text)}
		}
		start := 0
		itemID := uuid.NewString()
		for j, end := range ends {
			id := fmt.Sprintf("00000000-0000-4000-8000-%012d", 10*i+j+1)
			body := string(text[start:end])
			seed.Canonical[id] = h.CanonicalEvidence{SourceID: source, Content: body}
			seed.Mapping.Partitions[source] = append(seed.Mapping.Partitions[source], h.ImportedPartition{EvidenceID: id, SourceItemID: itemID, OccurrenceID: uuid.NewString(), PartitionIndex: j, SpanStart: start, SpanEnd: end, ContentHash: knowledge.EvidenceContentHash(body)})
			start = end
		}
	}
	return seed
}

func syntheticPass(t *testing.T, root, pass string, seed *h.RetrievalSeed, questions []h.Question, facts map[string][]h.SupportFact, packets []replayPacket, emit func(string, any) error) (map[string]int64, error) {
	t.Helper()
	run := "1-hotpotqa-off-" + pass
	m := h.Manifest{Pass: pass, Dataset: "hotpotqa", Phase: "retrieval", Mode: "live", RunID: run, OutputDir: filepath.Join(root, "dense-mem-eval-"+run, "public")}
	require.NoError(t, os.MkdirAll(m.OutputDir, 0700))
	r := newRetrievalReplay(m, questions)
	dir, _ := r.base()
	require.NoError(t, os.MkdirAll(dir, 0700))
	r.seed = seed
	r.successful = len(questions)
	r.facts = facts
	r.vectors = map[string]string{}
	report := h.NewReport(m, len(seed.Corpus), len(questions))
	report.RetrievalCounters = map[string]int64{}
	report.Identity.CanonicalHash = "canonical"
	for i, q := range questions {
		corr := "corr-" + q.ID
		rid := "recall-" + q.ID
		p := packets[i]
		p.Capture, p.Query, p.Space, p.Generation, p.IndexID, p.IndexGeneration, p.Limit = "cap-"+q.ID, q.Query, "shared", 1, "index", 1, 10
		p.Expected = map[string]int64{"shared": 1}
		p.VectorRun = true
		p.TextRun = true
		p.Hydrated = map[string]string{}
		for _, id := range p.Pool {
			p.Hydrated[id] = hashBytes([]byte(seed.Canonical[id].Content))
		}
		order, err := recall.ReplayRanking(p, mapFromSeed(seed), 1, false)
		require.NoError(t, err)
		p.Fused, p.Order, p.Selected, p.Scores = order.Fused, order.Refined, order.Selected, order.Scores
		hits := []h.ReplayHit{}
		for _, id := range p.Selected {
			hits = append(hits, h.ReplayHit{ID: id, Context: seed.Canonical[id].Content})
		}
		initial, err := json.Marshal(map[string]any{"question_id": q.ID, "condition": "off", "call": h.MemoryCall{Tool: "recall_memory", Result: map[string]any{"recall_id": rid, "results": hits}}})
		require.NoError(t, err)
		require.NoError(t, r.Initial(initial))
		r.vectors[hashBytes([]byte(q.Query))] = "frozen"
		r.correlations[rid] = corr
		r.requests[corr] = &replayRequest{Summaries: map[string]rankingSummary{"shared": {p.Capture, p.Strict, 1, "index", 1}}, Spaces: map[string]replayPacket{"shared": p}, Selected: p.Selected}
		score, err := seed.ScoreReplay(q, hits)
		require.NoError(t, err)
		score.Completed = true
		score.Policy = "retrieval"
		report.Scores = append(report.Scores, score)
		report.Searches = append(report.Searches, h.SearchObservation{ID: q.ID, Digest: score.InitialDigest, Completed: true, R1: score.Recall1, R5: score.Recall5, R10: score.Recall10, Coverage: score.InitialTextCoverage})
	}
	if err := r.Finish(t.Context(), seed.Scope, seed.Canonical, report, emit); err != nil {
		return report.RetrievalCounters, err
	}
	report.Complete = true
	report.ModelVerified = true
	report.CaptureComplete = true
	for file, value := range map[string]any{"scores.json": report, "cleanup.json": map[string]any{"run_id": run, "complete": true}} {
		data, err := json.Marshal(value)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(m.OutputDir, file), data, 0600))
	}
	return report.RetrievalCounters, nil
}

func TestPartitionCoverageRunnerJoin(t *testing.T) {
	const dir = "../../tests/eval/fixtures"
	registry, err := h.ReadRegistry(dir + "/datasets.json")
	require.NoError(t, err)
	dataset, err := registry.Dataset("hotpotqa")
	require.NoError(t, err)
	facts := map[string][]h.SupportFact{}
	items, qs, err := h.LoadDatasetWithFacts(dataset, dir, facts)
	require.NoError(t, err)
	seed := syntheticSeed(items, 20)
	var p replayPacket
	for _, item := range items {
		id := seed.Mapping.Partitions[item.SourceDocID][0].EvidenceID
		p.Pool = append(p.Pool, id)
		p.Vector = append(p.Vector, search.SearchHit{SourceID: id, SourceKind: "evidence"})
	}
	root := t.TempDir()
	received := 0
	emit := func(kind string, v any) error {
		if kind != "partition_coverage" {
			return nil
		}
		received++
		event := v.(map[string]any)
		require.Equal(t, "default-fixed-1", event["pass"])
		require.Equal(t, "cap-"+qs[0].ID, event["diagnostic_capture_id"])
		require.Equal(t, "recall-"+qs[0].ID, event["recall_id"])
		require.Equal(t, seed.Scope, event["scope"])
		data, err := json.Marshal(event)
		require.NoError(t, err)
		require.NotContains(t, string(data), "PostgreSQL")
		require.Contains(t, string(data), items[0].SourceDocID)
		return nil
	}
	for _, pass := range []string{"b-fixed-1", "l-fixed-1", "default-fixed-1"} {
		counts, err := syntheticPass(t, root, pass, seed, qs[:1], facts, []replayPacket{p}, emit)
		require.NoError(t, err)
		if pass == "default-fixed-1" {
			require.EqualValues(t, 1, counts["partition_v1.multiple.facts.gained"])
			require.Equal(t, 2, received)
		} else {
			require.NotContains(t, counts, "partition_v1.questions")
			require.Zero(t, received)
		}
	}
	seed.Mapping.Partitions[items[0].SourceDocID][0].SpanEnd++
	_, err = syntheticPass(t, root, "default-fixed-1", seed, qs[:1], facts, []replayPacket{p}, emit)
	require.ErrorContains(t, err, "partition")
}

func TestWeightReplayConditionalThreshold(t *testing.T) {
	var items []h.CorpusItem
	for i := range 6 {
		items = append(items, h.CorpusItem{SourceDocID: fmt.Sprint(i), Content: fmt.Sprintf("Doc %d", i)})
	}
	seed := syntheticSeed(items, 0)
	var base replayPacket
	for _, item := range items {
		id := seed.Mapping.Partitions[item.SourceDocID][0].EvidenceID
		base.Pool = append(base.Pool, id)
		base.Vector = append(base.Vector, search.SearchHit{SourceID: id, SourceKind: "evidence"})
	}
	var qs []h.Question
	var packets []replayPacket
	for i, gold := range []string{"5", "5", "4", "0"} {
		p := base
		p.Strict = 3
		if i == 0 {
			p.Strict = 2
		}
		p.Text = append(p.Vector[:p.Strict:p.Strict], p.Vector[5])
		packets = append(packets, p)
		qs = append(qs, h.Question{ID: fmt.Sprintf("hotpotqa:%d", i), Query: "same", GoldSources: []string{gold}})
	}
	measured := map[string]map[string][6]float64{}
	emit := func(k string, v any) error {
		if k == "retrieval_weight_replay" {
			event := v.(map[string]any)
			id := event["question_id"].(string)
			if measured[id] == nil {
				measured[id] = map[string][6]float64{}
			}
			measured[id][event["arm"].(string)] = event["metrics"].([6]float64)
		}
		return nil
	}
	root := t.TempDir()
	for _, pass := range []string{"b-fixed-1", "l-fixed-1", "default-fixed-1"} {
		counts, err := syntheticPass(t, root, pass, seed, qs, nil, packets, emit)
		require.NoError(t, err)
		if strings.HasPrefix(pass, "default") {
			for _, metric := range []string{"wins", "losses", "ties"} {
				want := 1
				if metric == "ties" {
					want = 2
				}
				require.EqualValues(t, want, counts["weight_v1.cal.conditional."+metric]+counts["weight_v1.confirm.conditional."+metric])
			}
		}
	}
	for i, q := range qs {
		scores := measured[q.ID]
		require.Len(t, scores, 7)
		if i == 0 {
			require.Equal(t, scores["default"], scores["conditional"])
			require.NotEqual(t, scores["removed"], scores["conditional"])
		} else {
			require.Equal(t, scores["removed"], scores["conditional"])
		}
	}
}
