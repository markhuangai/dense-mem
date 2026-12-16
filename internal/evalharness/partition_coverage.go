package evalharness

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"unicode/utf8"

	"github.com/markhuangai/dense-mem/internal/modelprovider"
)

type PartitionIndex struct {
	seed        *RetrievalSeed
	occurrences map[string][]ImportedPartition
}

func NewPartitionIndex(seed *RetrievalSeed) (*PartitionIndex, error) {
	items := make([]CorpusItem, 0, len(seed.Corpus))
	for _, item := range seed.Corpus {
		items = append(items, item)
	}
	if err := ValidateMappings(items, seed.Mapping, seed.Canonical); err != nil {
		return nil, err
	}
	index := &PartitionIndex{seed: seed, occurrences: map[string][]ImportedPartition{}}
	for _, parts := range seed.Mapping.Partitions {
		for _, p := range parts {
			index.occurrences[p.EvidenceID] = append(index.occurrences[p.EvidenceID], p)
		}
	}
	return index, nil
}

type packetCost struct{ Bytes, Tokens int }

func measurePacket(hits []ReplayHit) (packetCost, error) {
	if hits == nil {
		hits = []ReplayHit{}
	}
	data, err := json.Marshal(hits)
	if err != nil {
		return packetCost{}, err
	}
	tokens, err := modelprovider.CountTokens(string(data), "o200k_base")
	return packetCost{len(data), tokens}, err
}

type PartitionReceipt struct{ Run, Pass, Capture, Recall string }
type partitionPosition struct {
	Source string
	ImportedPartition
}
type packingStep struct {
	Source           string
	Anchor, Neighbor string
	Occurrence       ImportedPartition
	Removed          []int
	Cost             packetCost
	Outcome          string
}

func (idx *PartitionIndex) pack(ctx context.Context, original []ReplayHit, limit packetCost, multiple bool) ([]ReplayHit, []packingStep, error) {
	ranks := map[string]int{}
	for i, h := range original {
		ranks[h.ID] = i + 1
	}
	hits := slices.Clone(original)
	var steps []packingStep
	for i, anchor := range original {
		if !slices.Contains(hits, anchor) {
			continue
		}
		parts := idx.occurrences[anchor.ID]
		if len(parts) != 1 {
			steps = append(steps, packingStep{Anchor: anchor.ID, Source: idx.seed.Canonical[anchor.ID].SourceID, Outcome: "ambiguous_anchor"})
			continue
		}
		p := parts[0]
		source := idx.seed.Canonical[anchor.ID].SourceID
		siblings := idx.seed.Mapping.Partitions[source]
		for _, j := range []int{p.PartitionIndex - 1, p.PartitionIndex + 1} {
			if j < 0 || j >= len(siblings) {
				continue
			}
			neighbor := siblings[j]
			id := neighbor.EvidenceID
			if _, seen := ranks[id]; seen {
				continue
			}
			step := packingStep{Anchor: anchor.ID, Source: source, Neighbor: id, Occurrence: neighbor, Outcome: "no_later_slot"}
			if len(idx.occurrences[id]) != 1 || neighbor.SourceItemID != p.SourceItemID || idx.seed.Canonical[id].SourceID != source {
				step.Outcome = "ambiguous_neighbor"
				steps = append(steps, step)
				continue
			}
			trial := slices.Clone(hits)
			for k := len(trial) - 1; k >= 0; k-- {
				if err := ctx.Err(); err != nil {
					return nil, nil, err
				}
				rank := ranks[trial[k].ID]
				if rank <= i+1 {
					continue
				}
				step.Removed = append(step.Removed, rank)
				trial = slices.Delete(trial, k, k+1)
				candidate := slices.Insert(slices.Clone(trial), k, ReplayHit{id, idx.seed.Canonical[id].Content})
				cost, err := measurePacket(candidate)
				if err != nil {
					return nil, nil, err
				}
				step.Cost = cost
				if cost.Bytes <= limit.Bytes && cost.Tokens <= limit.Tokens {
					hits = candidate
					ranks[id] = 0
					step.Outcome = "inserted"
					break
				}
				step.Outcome = "budget_rollback"
				if !multiple {
					break
				}
			}
			steps = append(steps, step)
		}
	}
	return hits, steps, nil
}

func (idx *PartitionIndex) covered(f SupportFact, hits []ReplayHit) bool {
	end := f.Start
	for _, part := range idx.seed.Mapping.Partitions[f.Source] {
		if part.SpanEnd <= end {
			continue
		}
		if part.SpanStart > end || !slices.Contains(hits, ReplayHit{part.EvidenceID, idx.seed.Canonical[part.EvidenceID].Content}) {
			return false
		}
		end = part.SpanEnd
		if end >= f.End {
			return true
		}
	}
	return false
}

func (idx *PartitionIndex) Compare(ctx context.Context, receipt PartitionReceipt, q Question, facts []SupportFact, original []ReplayHit, counters map[string]int64, emit func(string, any) error) error {
	if len(original) > 10 {
		return errors.New("invalid_partition_limit")
	}
	const prefix = "partition_v1."
	counters[prefix+"questions"]++
	seen := map[string]bool{}
	positions := map[string]partitionPosition{}
	unavailable := ""
	for _, h := range original {
		v, ok := idx.seed.Canonical[h.ID]
		if !ok || seen[h.ID] {
			return errors.New("invalid_partition_identity")
		}
		seen[h.ID] = true
		if h.Context != v.Content {
			unavailable = "context_mismatch"
			continue
		}
		if len(idx.occurrences[h.ID]) != 1 {
			unavailable = "ambiguous_occurrence"
			continue
		}
		p := idx.occurrences[h.ID][0]
		positions[h.ID] = partitionPosition{v.SourceID, p}
		boundary := utf8.RuneCountInString(idx.seed.Corpus[v.SourceID].Title) + 1
		kind := "title_body"
		if p.SpanEnd <= boundary {
			kind = "title_only"
		} else if p.SpanStart >= boundary {
			kind = "body_only"
		}
		position := "first"
		if p.PartitionIndex > 0 {
			position = "later"
		}
		counters[prefix+position+"."+kind]++
	}
	limit, err := measurePacket(original)
	if err != nil {
		return err
	}
	baseline, err := idx.seed.ScoreReplay(q, original)
	if err != nil {
		return err
	}
	for _, policy := range []string{"single", "multiple"} {
		base := prefix + policy + "."
		changes := map[string]int64{}
		compare := func(metric string, before, after bool) {
			changes[metric+".total"]++
			if before {
				changes[metric+".before"]++
			}
			if after {
				changes[metric+".after"]++
			}
			switch {
			case before == after:
				changes[metric+".unchanged"]++
			case after:
				changes[metric+".gained"]++
			default:
				changes[metric+".lost"]++
			}
		}
		hits, steps, err := idx.pack(ctx, original, limit, policy == "multiple")
		if err != nil {
			return err
		}
		reason := unavailable
		for _, step := range steps {
			if step.Outcome == "ambiguous_neighbor" {
				reason = step.Outcome
			}
		}
		if reason != "" {
			changes["all.unavailable"]++
			changes["whole.unavailable"] += int64(len(q.GoldSources))
			changes["facts.unavailable"] += int64(max(1, len(facts)))
		} else {
			score, err := idx.seed.ScoreReplay(q, hits)
			if err != nil {
				return err
			}
			compare("all", baseline.AllSupport, score.AllSupport)
			for _, source := range q.GoldSources {
				full := SupportFact{source, 0, utf8.RuneCountInString(idx.seed.Corpus[source].Content)}
				compare("whole", idx.covered(full, original), idx.covered(full, hits))
			}
			if len(facts) == 0 {
				changes["facts.unavailable"]++
			}
			for _, fact := range facts {
				if fact.Source == "" {
					changes["facts.unavailable"]++
					continue
				}
				compare("facts", idx.covered(fact, original), idx.covered(fact, hits))
			}
		}
		for k, n := range changes {
			counters[base+k] += n
		}
		cost, err := measurePacket(hits)
		if err != nil {
			return err
		}
		if err := emit("partition_coverage", map[string]any{"run_id": receipt.Run, "pass": receipt.Pass, "seed": idx.seed.Identity, "scope": idx.seed.Scope, "diagnostic_capture_id": receipt.Capture, "recall_id": receipt.Recall, "question_id": q.ID, "policy": base, "original": positions, "ceiling": limit, "cost": cost, "steps": steps, "changes": changes, "unavailable": reason}); err != nil {
			return err
		}
	}
	return nil
}
