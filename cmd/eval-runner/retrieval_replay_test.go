package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	h "github.com/markhuangai/dense-mem/internal/evalharness"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/recall"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
	"github.com/stretchr/testify/require"
)

func TestRetrievalStageReconciliation(t *testing.T) {
	q := h.Question{ID: "id", GoldSources: []string{"miss", "lost", "kept", "recovered", "known", "low"}}
	r := newRetrievalReplay(h.Manifest{}, []h.Question{q})
	seed := &h.RetrievalSeed{Scope: h.Scope{SpaceID: "s"}, Corpus: map[string]h.CorpusItem{}, Canonical: map[string]h.CanonicalEvidence{}}
	r.seed = seed
	for _, s := range q.GoldSources {
		seed.Corpus[s] = h.CorpusItem{SourceDocID: s, Content: s}
	}
	p := replayPacket{Space: "s", VectorRun: true, Hydrated: map[string]string{}}
	for i := range 12 {
		id := fmt.Sprint(i)
		source := "kept"
		if i == 9 {
			source = "lost"
		} else if i == 10 {
			source = "recovered"
		} else if i == 11 {
			source = "low"
		}
		seed.Canonical[id] = h.CanonicalEvidence{SourceID: source, Content: source}
		p.Vector = append(p.Vector, search.SearchHit{SourceKind: "evidence", SourceID: id})
		p.Pool = append(p.Pool, id)
		p.Hydrated[id] = hashBytes([]byte(source))
	}
	order, err := recall.ReplayRanking(p, mapFromSeed(seed), 1, false)
	require.NoError(t, err)
	p.Fused = order.Fused
	seed.Canonical["excluded"] = h.CanonicalEvidence{SourceID: "known", Content: "already delivered"}
	p.Known = []string{"excluded"}
	p.Vector = append(p.Vector, search.SearchHit{SourceKind: "evidence", SourceID: "excluded"})
	p.Order = append([]string{}, p.Pool...)
	p.Order[9], p.Order[10] = p.Order[10], p.Order[9]
	p.Selected = p.Order[:10]
	row := replayRow{Spaces: map[string]replayPacket{"s": p}}
	var in replayInitial
	require.NoError(t, json.Unmarshal([]byte(`{"Call":{"Result":{"Results":[{"evidence_id":"0","Context":"kept"},{"evidence_id":"10","Context":"recovered"}]}}}`), &in))
	r.initial[q.ID] = in
	score, err := seed.ScoreReplay(q, []h.ReplayHit{{ID: "0", Context: "kept"}, {ID: "10", Context: "recovered"}})
	require.NoError(t, err)
	counts := map[string]int64{}
	emit := func(kind string, v any) error { require.Equal(t, "retrieval_stage_summary", kind); return nil }
	require.NoError(t, r.diagnose(score, &row, counts, emit))
	for name, n := range map[string]int64{"miss.union": 1, "miss.refined10": 1, "miss.known": 1, "miss.hydrated10": 1, "hydrated10.lost": 2, "refined10.gained": 1, "refined10.lost": 1, "displaced50": 2, "fused10.duplicates": 8, "vector.covered": 5, "merged.covered": 2, "fused50.covered": 4} {
		require.Equal(t, n, counts["stage_v1."+name], name)
	}
	require.NotContains(t, counts, "stage_v1.strict.available")
	t.Run("stage_availability", func(t *testing.T) {
		empty := replayPacket{Space: "private", TextRun: true, CandidateLimit: 1}
		check := func(want int64) {
			stats := map[string]int64{}
			testRow := replayRow{Spaces: map[string]replayPacket{"s": p, "private": empty}}
			require.NoError(t, r.diagnose(score, &testRow, stats, emit))
			require.EqualValues(t, 1, stats["stage_v1.private.strict.available"])
			require.Equal(t, want, stats["stage_v1.private.relaxed.available"])
			require.Equal(t, want, stats["stage_v1.relaxed.available"])
			require.Zero(t, stats["stage_v1.private.relaxed.slots"])
			for _, stage := range []string{"hydrated", "hydrated10", "refined", "refined10", "selected"} {
				require.NotContains(t, stats, "stage_v1.private."+stage+".available")
				require.EqualValues(t, 1, stats["stage_v1."+stage+".available"])
			}
		}
		check(0)
		empty.Plan.Pairs = []string{"ada lovelace"}
		check(1)
		empty.Text = []search.SearchHit{{SourceID: "excluded", SourceKind: "evidence"}}
		empty.Known = []string{"excluded"}
		empty.Strict = 1
		check(0)
	})
	for _, omitted := range []string{"9", "1"} {
		t.Run("hydration_"+omitted, func(t *testing.T) {
			branch := p
			branch.SkipRefinement = true
			branch.Order = slices.Clone(p.Pool)
			branch.Hydrated = maps.Clone(p.Hydrated)
			delete(branch.Hydrated, omitted)
			branch.Omitted = []string{omitted}
			branch.Selected = slices.DeleteFunc(slices.Clone(p.Pool), func(id string) bool { return id == omitted })[:10]
			testRow := replayRow{Spaces: map[string]replayPacket{"s": branch, "private": {Space: "private", Known: p.Known}}}
			stats := map[string]int64{}
			require.NoError(t, r.diagnose(score, &testRow, stats, emit))
			for _, prefix := range []string{"stage_v1.", "stage_v1.shared."} {
				require.NotContains(t, stats, prefix+"refined.available")
				require.NotContains(t, stats, prefix+"refined10.available")
				require.EqualValues(t, 1, stats[prefix+"selected.available"])
				require.Zero(t, stats[prefix+"selected.gained"])
				require.Zero(t, stats[prefix+"selected.lost"])
			}
			require.Zero(t, stats["stage_v1.refined10.gained"])
			require.Zero(t, stats["stage_v1.refined10.lost"])
			require.Zero(t, stats["stage_v1.private.miss.known"])
			require.EqualValues(t, len(q.GoldSources), stats["stage_v1.private.miss.union"])
			require.EqualValues(t, 1, stats["stage_v1.shared.miss.known"])
			if omitted == "9" {
				require.EqualValues(t, 1, stats["stage_v1.miss.hydrated"])
			} else {
				require.Zero(t, stats["stage_v1.miss.hydrated"])
			}
		})
	}
	t.Run("group_suppression", func(t *testing.T) {
		branch := p
		branch.Groups = []topic.RecallEvidenceGroup{{ID: "group", Members: []string{"9", "excluded"}}}
		branch.Suppressed = []string{"9"}
		branch.Order = slices.Clone(p.Pool)
		branch.Selected = append(slices.Clone(branch.Order[:9]), "10")
		stats := map[string]int64{}
		require.NoError(t, r.diagnose(score, &replayRow{Spaces: map[string]replayPacket{"s": branch}}, stats, emit))
		require.EqualValues(t, 2, stats["stage_v1.miss.known"])
		require.Zero(t, stats["stage_v1.miss.selected"])
	})
	score.Recall5 = 0
	require.ErrorContains(t, r.diagnose(score, &row, counts, emit), "score_divergence")
	score.Recall5 = 2.0 / 6
	delete(seed.Canonical, "9")
	require.ErrorContains(t, r.diagnose(score, &row, counts, emit), "unmapped_stage_hit")
}
func mapFromSeed(seed *h.RetrievalSeed) map[string]string {
	result := map[string]string{}
	for id, v := range seed.Canonical {
		result[id] = v.Content
	}
	return result
}
func TestWeightReplayFixedControls(t *testing.T) {
	root := t.TempDir()
	id := uuid.NewString()
	q := h.Question{ID: "hotpotqa:0", Query: "Ada", GoldSources: []string{"doc"}}
	seed := &h.RetrievalSeed{Identity: "seed", Scope: h.Scope{SpaceID: "shared", Generation: 1}, Corpus: map[string]h.CorpusItem{"doc": {SourceDocID: "doc", Content: "Ada"}}, Canonical: map[string]h.CanonicalEvidence{id: {SourceID: "doc", Content: "Ada"}}, Mapping: h.KnowledgeMapping{Partitions: map[string][]h.ImportedPartition{"doc": {{EvidenceID: id, SourceItemID: uuid.NewString(), OccurrenceID: uuid.NewString(), SpanEnd: 3, ContentHash: knowledge.EvidenceContentHash("Ada")}}}}}
	score, err := seed.ScoreReplay(q, []h.ReplayHit{{ID: id, Context: "Ada"}})
	require.NoError(t, err)
	score.Completed = true
	score.Policy = "retrieval"
	var events []string
	emit := func(k string, v any) error {
		events = append(events, k)
		payload := v.(map[string]any)
		if payload["gate"] == "unmatched_control" {
			events = append(events, "unmatched_control")
		}
		if k == "partition_coverage" {
			for _, field := range []string{"run_id", "pass", "seed", "scope", "diagnostic_capture_id", "recall_id", "question_id"} {
				require.NotEmpty(t, payload[field], field)
			}
			data, err := json.Marshal(payload)
			require.NoError(t, err)
			require.Contains(t, string(data), `"Source":"doc"`)
			require.NotContains(t, string(data), "Ada")
		}
		if k == "retrieval_weight_replay" && payload["gate"] == "unsupported_branch" {
			events = append(events, "withheld")
		}
		return nil
	}
	execute := func(pass, variant string) error {
		run := "1-hotpotqa-off-" + pass
		m := h.Manifest{Pass: pass, Dataset: "hotpotqa", Phase: "retrieval", Mode: "live", RunID: run, OutputDir: filepath.Join(root, "dense-mem-eval-"+run, "public")}
		if variant == "campaign" {
			m.CampaignStage, m.CampaignPins, m.PR = "retrieval", strings.Repeat("a", 64), "7"
		}
		require.NoError(t, os.MkdirAll(m.OutputDir, 0700))
		other := q
		other.ID = "hotpotqa:1"
		other.Query = " Ada "
		r := newRetrievalReplay(m, []h.Question{q, other})
		r.seed = seed
		r.successful = 2
		r.vectors = map[string]string{hashBytes([]byte(q.Query)): "frozen"}
		if variant == "fingerprint" || variant == "duplicate_unmatched" {
			r.vectors[hashBytes([]byte(q.Query))] = "other"
		}
		var initial replayInitial
		require.NoError(t, json.Unmarshal([]byte(fmt.Sprintf(`{"Call":{"Result":{"recall_id":"r","Results":[{"evidence_id":"%s","Context":"Ada"}]}}}`, id)), &initial))

		p := replayPacket{Query: q.Query, Space: "shared", Generation: 1, IndexID: "index", IndexGeneration: 1, Expected: map[string]int64{"shared": 1}, Capture: "capture", Limit: 10, VectorRun: true, Vector: []search.SearchHit{{SourceID: id, SourceKind: "evidence"}}, Pool: []string{id}, Hydrated: map[string]string{id: hashBytes([]byte("Ada"))}}
		for i, question := range []h.Question{q, other} {
			branch := p
			branch.Hydrated = map[string]string{id: hashBytes([]byte("Ada"))}
			corr := "c" + fmt.Sprint(i)
			call := initial
			call.Call.Result.ID = "r" + fmt.Sprint(i)
			r.initial[question.ID] = call
			r.correlations[call.Call.Result.ID] = corr
			branch.Capture = corr
			if (i == 1) != (variant == "swap") {
				branch.TextRun = true
				branch.Text = branch.Vector
			}
			order, err := recall.ReplayRanking(branch, mapFromSeed(seed), 1, false)
			require.NoError(t, err)
			branch.Fused, branch.Order, branch.Selected, branch.Scores = order.Fused, order.Refined, order.Selected, order.Scores
			switch variant {
			case "score":
				branch.Scores[0]++
			case "context":
				branch.Hydrated[id] = "mismatch"
			case "unsupported":
				branch.Filtered = true
			}
			r.requests[corr] = &replayRequest{Summaries: map[string]rankingSummary{"shared": {corr, 0, 1, "index", 1}}, Spaces: map[string]replayPacket{"shared": branch}, Selected: []string{id}}
		}
		report := h.NewReport(m, 1, 2)
		report.Identity.CanonicalHash = "canonical"
		second := score
		second.QuestionID = other.ID
		report.Scores = []h.CaseScore{score, second}
		report.RetrievalCounters = map[string]int64{}
		if err := r.Finish(t.Context(), seed.Scope, seed.Canonical, report, emit); err != nil {
			if variant == "fingerprint" {
				require.EqualValues(t, 2, report.RetrievalCounters["weight_v1.cal.missing"]+report.RetrievalCounters["weight_v1.confirm.missing"])
			}
			return err
		}
		if strings.HasPrefix(pass, "default") {
			require.EqualValues(t, 2, report.RetrievalCounters["partition_v1.questions"])
			require.EqualValues(t, 2, report.RetrievalCounters["partition_v1.multiple.all.unchanged"])
			for _, suffix := range []string{"groups", "size.2", "n2"} {
				cal := report.RetrievalCounters["weight_v1.cal.default."+suffix]
				confirm := report.RetrievalCounters["weight_v1.confirm.default."+suffix]
				require.Zero(t, cal*confirm)
				want := 1
				if suffix == "n2" {
					want = 4
				}
				require.EqualValues(t, want, cal+confirm)
			}
		}
		report.Complete = true
		report.CaptureComplete = true
		report.ModelVerified = true
		report.Searches = []h.SearchObservation{{ID: q.ID, Digest: score.InitialDigest, Completed: true, R1: 1, R5: 1, R10: 1, Coverage: 1}}
		duplicate := report.Searches[0]
		duplicate.ID = other.ID
		report.Searches = append(report.Searches, duplicate)
		cleanup := map[string]any{"run_id": run, "complete": true}
		if variant == "campaign" {
			cleanup["identity"] = report.Identity
		}
		for file, v := range map[string]any{"scores.json": report, "cleanup.json": cleanup} {
			data, err := json.Marshal(v)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(m.OutputDir, file), data, 0600))
		}
		return nil
	}
	require.NoError(t, os.MkdirAll(filepath.Join(root, "dense-mem-eval-1-hotpotqa-off-b-live-1"), 0700))
	for _, n := range []string{"1", "2"} {
		for _, name := range []string{"b", "l", "default"} {
			require.NoError(t, execute(name+"-fixed-"+n, ""))
		}
	}
	require.Equal(t, 28, strings.Count(strings.Join(events, ","), "retrieval_weight_replay"))
	require.ErrorContains(t, execute("default-fixed-2", "score"), "full_weight_divergence")
	require.ErrorContains(t, execute("default-fixed-2", "context"), "arm_repeat_mismatch")
	require.ErrorContains(t, execute("default-fixed-2", "swap"), "arm_repeat_mismatch")
	require.ErrorContains(t, execute("default-fixed-2", "unsupported"), "arm_repeat_mismatch")
	require.ErrorContains(t, execute("default-fixed-2", "fingerprint"), "arm_repeat_mismatch")
	require.Contains(t, events, "unmatched_control")
	require.Contains(t, events, "withheld")
	require.Contains(t, events, "retrieval_replay_divergence")
	for _, name := range []string{"b", "l"} {
		dir := filepath.Join(root, "dense-mem-eval-1-hotpotqa-off-"+name+"-fixed-2", "public")
		for _, file := range []string{"cleanup.json", "scores.json"} {
			path := filepath.Join(dir, file)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			if file == "scores.json" {
				var stale h.Report
				require.NoError(t, json.Unmarshal(data, &stale))
				stale.Searches[1] = stale.Searches[0]
				repeated, err := json.Marshal(stale)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, repeated, 0600))
				require.ErrorContains(t, execute("default-fixed-2", "duplicate_unmatched"), "control_score_drift")
				require.NoError(t, json.Unmarshal(data, &stale))
				stale.Searches[0].R5 = 0
				encoded, err := json.Marshal(stale)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, encoded, 0600))
				require.ErrorContains(t, execute("default-fixed-2", ""), "control_score_drift")
			}
			require.NoError(t, os.Rename(path, path+".saved"))
			require.ErrorContains(t, execute("default-fixed-2", ""), "missing_control_report")
			require.NoError(t, os.WriteFile(path, []byte("{}"), 0600))
			require.ErrorContains(t, execute("default-fixed-2", ""), "invalid_control_report")
			require.NoError(t, os.WriteFile(path, data, 0600))
		}
	}

	root = t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "dense-mem-eval-1-hotpotqa-off-b-live-1"), 0700))
	for _, name := range []string{"b", "l", "default"} {
		require.NoError(t, execute(name+"-fixed-1", "campaign"))
	}
	dir := filepath.Join(root, "dense-mem-eval-1-hotpotqa-off-b-fixed-1", "public")
	var report h.Report
	data, err := os.ReadFile(filepath.Join(dir, "scores.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &report))
	report.Identity.CampaignStage = "previous_prompt"
	swapped, err := json.Marshal(map[string]any{"run_id": report.Identity.RunID, "complete": true, "identity": report.Identity})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cleanup.json"), swapped, 0600))
	require.ErrorContains(t, execute("default-fixed-1", "campaign"), "invalid_control_cleanup")
}

func TestWeightReplayCancellation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "owned")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, publishReplay(ctx, path, replayReference{}), context.Canceled)
	_, err := os.Lstat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, os.WriteFile(path, []byte("untouched"), 0600))
	require.True(t, errors.Is(publishReplay(t.Context(), path, replayReference{}), os.ErrExist))
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "untouched", string(body))
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 1)
}
