package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	"github.com/markhuangai/dense-mem/internal/recall"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	h "github.com/markhuangai/dense-mem/internal/evalharness"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
)

type sourceSet map[string]bool

func hitIDs(hits []search.SearchHit) []string {
	ids := make([]string, len(hits))
	for i, v := range hits {
		ids[i] = v.SourceID
	}
	return ids
}
func (r *retrievalReplay) diagnose(score h.CaseScore, row *replayRow, counts map[string]int64, emit func(string, any) error) error {
	q := r.questions[score.QuestionID]
	gold := sourceSet{}
	for _, id := range q.GoldSources {
		gold[id] = true
	}
	var final []h.ReplayHit
	for _, v := range r.initial[q.ID].Call.Result.Results {
		final = append(final, h.ReplayHit{ID: v.ID, Context: v.Context})
	}
	actual, err := r.seed.ScoreReplay(q, final)
	if err != nil || actual.InitialDigest != score.InitialDigest || metrics(actual) != metrics(score) {
		return errors.New("source_score_divergence")
	}
	stages := map[string]sourceSet{}
	numeric := map[string]int64{}
	add := func(name string, ids []string) error {
		set := sourceSet{}
		for _, id := range ids {
			source := r.seed.Canonical[id].SourceID
			if source == "" {
				return errors.New("unmapped_stage_hit")
			}
			if set[source] {
				numeric[name+".duplicates"]++
			}
			set[source] = true
		}
		for source := range set {
			if !gold[source] {
				delete(set, source)
			}
		}
		stages[name] = set
		numeric[name+".available"]++
		numeric[name+".slots"] += int64(len(ids))
		numeric[name+".covered"] += int64(len(set))
		numeric[name+".gold"] += int64(len(gold))
		return nil
	}
	global := map[string][]string{}
	control := map[string]any{}
	var delivered []string
	for _, hit := range final {
		delivered = append(delivered, hit.ID)
	}
	for space, p := range row.Spaces {
		prefix := "private."
		if space == r.seed.Scope.SpaceID {
			prefix = "shared."
		}
		strict := p.Text[:p.Strict]
		control[space] = []any{p.Generation, p.IndexID, p.IndexGeneration, hitIDs(strict), hitIDs(p.Vector)}
		channels := map[string][]string{}
		if p.TextRun {
			channels["strict"] = hitIDs(strict)
			// PostgreSQL skips the relaxed query without pairs or when strict hits fill the pool.
			if len(p.Plan.Pairs) > 0 && p.Strict < p.CandidateLimit {
				channels["relaxed"] = hitIDs(p.Text[p.Strict:])
			}
		}
		if p.VectorRun {
			channels["vector"] = hitIDs(p.Vector)
		}
		if p.OrganizationRun {
			channels["organization"] = hitIDs(p.Organization)
		}
		if p.ExpansionRun {
			channels["expansion"] = hitIDs(p.Expansion)
		}
		union := map[string]bool{}
		for name, ids := range channels {
			for _, id := range ids {
				union[id] = true
			}
			global[name] = append(global[name], ids...)
		}
		channels["union"] = slices.Sorted(maps.Keys(union))
		var fused, hydrated, refined []string
		for _, c := range p.Fused {
			fused = append(fused, c.ID)
		}
		for _, id := range p.Pool {
			if _, ok := p.Hydrated[id]; ok {
				hydrated = append(hydrated, id)
			} else if !slices.Contains(p.Omitted, id) {
				return errors.New("missing_hydration_receipt")
			}
		}
		for _, id := range p.Order {
			if _, ok := p.Hydrated[id]; ok {
				refined = append(refined, id)
			}
		}
		for id := range p.Hydrated {
			if !slices.Contains(p.Pool, id) {
				return errors.New("unbound_hydration")
			}
		}
		for _, group := range p.Groups {
			if err := add(prefix+"group", group.Members); err != nil {
				return err
			}
		}
		for _, k := range []int{1, 5, 10, 20, 50} {
			channels[fmt.Sprintf("fused%d", k)] = fused[:min(k, len(fused))]
		}
		channels["fused"] = fused
		if len(p.Pool) > 0 {
			channels["pool"], channels["hydrated"], channels["selected"] = p.Pool, hydrated, p.Selected
			channels["omitted"], channels["suppressed"] = p.Omitted, p.Suppressed
			channels["hydrated10"] = hydrated[:min(10, len(hydrated))]
			if !p.SkipRefinement {
				channels["refined"] = refined
				channels["refined10"] = refined[:min(10, len(refined))]
			}
		}
		for _, id := range p.Known {
			if union[id] {
				channels["known"] = append(channels["known"], id)
			}
		}
		if p.DecisionOrder != nil {
			channels["decision"] = p.DecisionOrder
		}
		var merged []string
		for _, id := range delivered {
			if slices.Contains(p.Selected, id) {
				merged = append(merged, id)
			}
		}
		channels["merged"] = merged
		for name, ids := range channels {
			if err := add(prefix+name, ids); err != nil {
				return err
			}
			if !slices.Contains([]string{"vector", "strict", "relaxed", "organization", "expansion"}, name) {
				global[name] = append(global[name], ids...)
			}
		}
	}
	for name, ids := range global {
		if err := add(name, ids); err != nil {
			return err
		}
	}
	if !slices.Equal(slices.Sorted(slices.Values(global["merged"])), slices.Sorted(slices.Values(delivered))) {
		return errors.New("unattributed_final_hit")
	}
	for _, prefix := range []string{"", "shared.", "private."} {
		if stages[prefix+"union"] == nil {
			continue
		}
		boundaries := []string{"union", "fused", "pool", "hydrated", "hydrated10"}
		if stages[prefix+"refined10"] != nil {
			boundaries = append(boundaries, "refined10")
		}
		boundaries = append(boundaries, "selected", "merged")
		if stages[prefix+"decision"] != nil {
			boundaries = slices.Insert(boundaries, len(boundaries)-1, "decision")
		}
		for source := range gold {
			last := -1
			for i, name := range boundaries {
				present := stages[prefix+name][source]
				if present {
					last = i
				}
				if i > 0 {
					previous := stages[prefix+boundaries[i-1]][source]
					if previous && !present {
						numeric[prefix+name+".lost"]++
					}
					if !previous && present {
						numeric[prefix+name+".gained"]++
					}
				}
			}
			if last < len(boundaries)-1 {
				reason := boundaries[last+1]
				if (last == 0 && stages[prefix+"known"][source]) || (reason == "selected" && stages[prefix+"suppressed"][source]) {
					reason = "known"
				}
				numeric[prefix+"miss."+reason]++
				if stages[prefix+"fused50"][source] {
					numeric[prefix+"displaced50"]++
				}
			}
		}
	}
	numeric["questions"] = 1
	numeric["incomplete_passages"] = int64(len(gold)) - credit(score.InitialTextCoverage, len(gold))
	for k, v := range numeric {
		counts["stage_v1."+k] += v
	}
	key := hashBytes([]byte(strings.TrimSpace(q.Query)))
	row.Control, err = replayHash([]any{q.ID, key, slices.Sorted(maps.Keys(gold)), r.vectors[key], control})
	if err != nil {
		return err
	}
	return emit("retrieval_stage_summary", map[string]any{"question_id": q.ID, "pass": r.manifest.Pass, "correlation_id": row.Correlation, "recall_id": r.initial[q.ID].Call.Result.ID, "stages": numeric})
}

func (r *retrievalReplay) referenceIdentity(prior string, report h.Report) (string, error) {
	_, id := r.base()
	m := r.manifest
	return replayHash([]any{id, prior, r.seed.Identity, m.Image, m.Dataset, m.SeedImage, m.SourceRevision, m.RegistryHash, m.EmbeddingModel, m.EmbeddingDimensions, report.Identity.CanonicalHash, r.seed.Scope})
}

func readReference(path, identity string, n int) (replayReference, error) {
	var ref replayReference
	info, err := os.Lstat(path)
	if err != nil {
		return ref, errors.New("missing_comparison_reference")
	}
	if !info.Mode().IsRegular() || info.Size() > 256<<20 {
		return ref, errors.New("invalid_reference_file")
	}
	body, err := os.ReadFile(path)
	if err != nil || jsonstrict.RejectDuplicateFields(body) != nil || json.Unmarshal(body, &ref) != nil || ref.Identity != identity || len(ref.Rows) != n {
		return ref, errors.New("stale_comparison_reference")
	}
	digest, err := replayHash([]any{ref.Identity, ref.Rows, ref.Second})
	if err != nil || digest != ref.Digest {
		return ref, errors.New("corrupt_comparison_reference")
	}
	return ref, nil
}

func (r *retrievalReplay) controls(name string, report h.Report, rows map[string]replayRow) (map[string][6]float64, error) {
	dir, id := r.base()
	prior := name + "-fixed-1"
	identity, err := r.referenceIdentity(prior, report)
	if err != nil {
		return nil, err
	}
	ref, err := readReference(filepath.Join(dir, "replay-"+prior+".json"), identity, len(rows))
	if err != nil {
		return nil, err
	}
	pass := name + strings.TrimPrefix(r.manifest.Pass, "default")
	run := strings.TrimSuffix(id, "b-live-1") + pass
	root := filepath.Join(filepath.Dir(dir), "dense-mem-eval-"+run, "public")
	var receipt struct {
		Run      string `json:"run_id"`
		Complete bool
		Identity h.Reproducibility `json:"identity"`
	}
	var scores h.Report
	for file, target := range map[string]any{"cleanup.json": &receipt, "scores.json": &scores} {
		data, err := os.ReadFile(filepath.Join(root, file))
		if err != nil || jsonstrict.RejectDuplicateFields(data) != nil || json.Unmarshal(data, target) != nil {
			return nil, errors.New("missing_control_report")
		}
	}
	expected := report.Identity
	expected.Pass, expected.RunID = pass, run
	if expected.CampaignStage != "" && receipt.Identity != expected {
		return nil, errors.New("invalid_control_cleanup")
	}
	if scores.Identity != expected || !scores.Complete || !scores.CaptureComplete || !scores.ModelVerified || scores.CaptureFailure != nil || receipt.Run != run || !receipt.Complete || len(scores.Searches) != len(rows) {
		return nil, errors.New("invalid_control_report")
	}
	result := map[string][6]float64{}
	seen := make(map[string]bool, len(rows))
	for _, s := range scores.Searches {
		first, ok := ref.Rows[s.ID]
		current, present := rows[s.ID]
		if !ok || !present || seen[s.ID] || !s.Completed || s.Degraded || first.Initial != s.Digest || first.Metrics != [4]float64{s.R1, s.R5, s.R10, s.Coverage} {
			return nil, errors.New("control_score_drift")
		}
		seen[s.ID] = true
		if first.Control != current.Control || strings.HasSuffix(pass, "2") && ref.Second[s.ID] != current.Control {
			continue
		}
		result[s.ID] = [6]float64{s.R1, s.R5, s.R10, binaryCredit(s.R5 == 1), binaryCredit(s.R10 == 1), s.Coverage}
	}
	return result, nil
}
func binaryCredit(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
func credit(v float64, n int) int64 { return int64(math.Round(v * float64(n))) }
func metrics(s h.CaseScore) [6]float64 {
	return [6]float64{s.Recall1, s.Recall5, s.Recall10, binaryCredit(s.AllSupport5), binaryCredit(s.AllSupport), s.InitialTextCoverage}
}

type weightArm struct {
	name   string
	weight float64
	remove bool
}

func weightArms(strict int) []weightArm {
	return []weightArm{{"default", 1, false}, {"removed", 0, true}, {"conditional", 1, strict >= 3}, {"zero", 0, false}, {"w16", 1.0 / 16, false}, {"w8", 1.0 / 8, false}, {"w4", 0.25, false}}
}

func (r *retrievalReplay) screen(ctx context.Context, report h.Report, rows map[string]replayRow, emit func(string, any) error) error {
	m := r.manifest
	if m.Mode != "live" || (m.Pass != "default-fixed-1" && m.Pass != "default-fixed-2") {
		return nil
	}
	index, err := h.NewPartitionIndex(r.seed)
	if err != nil {
		return err
	}
	counts := report.RetrievalCounters
	public := slices.Contains([]string{"hotpotqa", "musique", "2wikimultihopqa"}, m.Dataset)
	controls := map[string]map[string][6]float64{}
	if public {
		for _, name := range []string{"b", "l"} {
			controls[name], err = r.controls(name, report, rows)
			if err != nil {
				if e := emit("retrieval_replay_divergence", map[string]any{"stage": name, "expected": "verified fixed control", "observed": err.Error(), "action": "inspect prior pass identity, scores and cleanup"}); e != nil {
					return e
				}
				return err
			}
		}
	}
	groups := map[string]map[string][]float64{}
	for _, score := range report.Scores {
		if err := ctx.Err(); err != nil {
			return err
		}
		q := r.questions[score.QuestionID]
		row := rows[q.ID]
		p := row.Spaces[r.seed.Scope.SpaceID]
		var original []h.ReplayHit
		for _, v := range r.initial[q.ID].Call.Result.Results {
			original = append(original, h.ReplayHit{ID: v.ID, Context: v.Context})
		}
		if err := index.Compare(ctx, h.PartitionReceipt{Run: m.RunID, Pass: m.Pass, Capture: p.Capture, Recall: r.initial[q.ID].Call.Result.ID}, q, r.facts[q.ID], original, counts, emit); err != nil {
			return err
		}
		if !public {
			continue
		}
		group := sha256.Sum256([]byte(strings.TrimSpace(q.Query)))
		split := []string{"cal", "confirm"}[group[0]&1]
		key := fmt.Sprintf("%x", group)
		prefix := "weight_v1." + split + "."
		counts[prefix+"questions"]++
		reason := ""
		for space, branch := range row.Spaces {
			if space != p.Space && len(branch.Fused) > 0 {
				reason = "multiple_spaces"
			}
			if branch.Filtered || branch.ExpansionEnabled || branch.OrganizationEnabled || branch.Decision || branch.Degraded || len(branch.Groups) > 0 {
				reason = "unsupported_branch"
			}
		}
		if score.Degraded || p.SkipRefinement || p.Limit != 10 || len(p.Omitted) > 0 {
			reason = "incomplete_default"
		}
		values := map[string][6]float64{}
		for name, control := range controls {
			v, ok := control[q.ID]
			if !ok {
				reason = "unmatched_control"
			}
			values[name] = v
		}
		text := map[string]string{}
		for id, digest := range p.Hydrated {
			text[id] = r.seed.Canonical[id].Content
			if digest != hashBytes([]byte(text[id])) {
				reason = "context_drift"
			}
		}
		for _, v := range original {
			if text[v.ID] != v.Context {
				reason = "delivered_context_drift"
			}
		}
		if reason != "" {
			counts[prefix+"missing"]++
			if err := emit("retrieval_weight_replay", map[string]any{"policy": "weight_v1", "question_id": q.ID, "gate": reason}); err != nil {
				return err
			}
			continue
		}
		fingerprints := map[string]string{}
		for _, arm := range weightArms(p.Strict) {
			if len(p.Vector) == 0 && !arm.remove {
				arm.weight = 1
			}
			order, err := recall.ReplayRanking(p, text, arm.weight, arm.remove)
			if err != nil {
				return err
			}
			var hits []h.ReplayHit
			for _, id := range order.Selected {
				hits = append(hits, h.ReplayHit{ID: id, Context: text[id]})
			}
			scored, err := r.seed.ScoreReplay(q, hits)
			if err != nil {
				return err
			}
			values[arm.name] = metrics(scored)
			fingerprints[arm.name], err = replayHash([]any{order, scored.InitialDigest, values[arm.name]})
			if err != nil {
				return err
			}
			if arm.name == "default" {
				for _, check := range []struct {
					name      string
					want, got any
					ok        bool
				}{
					{"fusion", p.Fused, order.Fused, slices.Equal(p.Fused, order.Fused)},
					{"refinement", p.Order, order.Refined, slices.Equal(p.Order, order.Refined)},
					{"selection", p.Selected, order.Selected, slices.Equal(p.Selected, order.Selected) && slices.Equal(p.Scores, order.Scores)},
					{"contexts", score.InitialDigest, scored.InitialDigest, slices.Equal(original, hits) && score.InitialDigest == scored.InitialDigest},
					{"metrics", metrics(score), metrics(scored), metrics(score) == metrics(scored)},
				} {
					if !check.ok {
						if err := emit("retrieval_replay_divergence", map[string]any{"question_id": q.ID, "stage": check.name, "expected": check.want, "observed": check.got, "action": "verify captured ranking inputs before replay"}); err != nil {
							return err
						}
						return errors.New("full_weight_divergence")
					}
				}
				counts[prefix+"parity"]++
			}
			if err := emit("retrieval_weight_replay", map[string]any{"policy": "weight_v1", "question_id": q.ID, "correlation_id": row.Correlation, "group": key, "split": split, "arm": arm.name, "weight": arm.weight, "remove": arm.remove, "gate": "matched", "original": p.Order, "order": order, "digest": scored.InitialDigest, "metrics": metrics(scored), "delta_r5": scored.Recall5 - score.Recall5}); err != nil {
				return err
			}
		}
		row.Arms, err = replayHash([]any{fingerprints, values})
		if err != nil {
			return err
		}
		rows[q.ID] = row
		recordWeights(counts, groups, prefix, key, len(slices.Compact(slices.Sorted(slices.Values(q.GoldSources)))), values)
	}
	for prefix, buckets := range groups {
		for _, deltas := range buckets {
			sum := 0.0
			for _, d := range deltas {
				sum += d
			}
			counts[prefix+"groups"]++
			counts[fmt.Sprintf("%ssize.%d", prefix, len(deltas))]++
			counts[prefix+"sum2"] += int64(math.Round(sum * sum * 1e9))
			counts[prefix+"sum_n"] += int64(math.Round(sum * float64(len(deltas)) * 1e9))
			counts[prefix+"n2"] += int64(len(deltas) * len(deltas))
		}
	}
	return nil
}

func recordWeights(c map[string]int64, groups map[string]map[string][]float64, prefix, key string, n int, values map[string][6]float64) {
	for name, v := range values {
		base := prefix + name + "."
		denom := fmt.Sprintf("%sd%d.", base, n)
		c[denom+"count"]++
		for i, m := range []string{"r1", "r5", "r10", "all5", "all10", "text"} {
			c[denom+m] += credit(v[i], n)
		}
		d := v[1] - values["default"][1]
		switch {
		case d > 0:
			c[base+"wins"]++
		case d < 0:
			c[base+"losses"]++
		default:
			c[base+"ties"]++
		}
		if groups[base] == nil {
			groups[base] = map[string][]float64{}
		}
		groups[base][key] = append(groups[base][key], d)
	}
}
