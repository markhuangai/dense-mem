package recall

import (
	"context"
	"slices"

	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
)

// A peer-only vote depends on the exact seed occurrence and the matching
// term or Topic path in this particular lookup, not only on the readable peer.
// An Evidence independently discovered by the ordinary channels has no such
// requirement, even if it also received an expansion vote.
type hopPeerSource struct {
	path                 rc.EvidenceBridge
	seedSHA              string
	seedSource, seedType string
}

type hopLookupLineage struct {
	input rc.RecallEvidenceInput
	peers map[string]hopPeerSource
}

func (h *hopRun) rememberLineage(space string, lookup int, l *hopLookupLineage) {
	if l == nil || len(l.peers) == 0 {
		delete(h.lineages[space], lookup)
		return
	}
	if h.lineages == nil {
		h.lineages = map[string]map[int]*hopLookupLineage{}
	}
	if h.lineages[space] == nil {
		h.lineages[space] = map[int]*hopLookupLineage{}
	}
	h.lineages[space][lookup] = l
}

func (p *hopLookupLineage) seeds() []string {
	if p == nil {
		return nil
	}
	out := []string{}
	for _, peer := range p.peers {
		if peer.path.SeedID != "" {
			out = append(out, peer.path.SeedID)
		}
	}
	return normalizeRecallRequestIDs(out)
}

func captureHopLineage(ctx context.Context, repo rc.SearchRepository, input rc.RecallEvidenceInput, contract *search.ActiveSearchContract, ordinary map[string]bool, bridges map[string]rc.EvidenceBridge, results []rc.RecallEvidenceHit, hydrated map[string]rc.RecallEvidenceHit) (*hopLookupLineage, error) {
	input.PreparedText, input.PreparedContract, input.QueryEmbedding, input.Probes = nil, nil, nil, nil
	l := &hopLookupLineage{input: input, peers: map[string]hopPeerSource{}}
	for _, hit := range results {
		if ordinary[hit.EvidenceID] {
			continue
		}
		l.peers[hit.EvidenceID] = hopPeerSource{path: bridges[hit.EvidenceID]}
	}
	var missing []string
	for _, id := range l.seeds() {
		if _, ok := hydrated[id]; !ok {
			missing = append(missing, id)
		}
	}
	var seeds map[string]rc.RecallEvidenceHit
	if len(missing) > 0 {
		var err error
		seeds, err = repo.HydrateEvidence(ctx, input, contract, missing)
		if err != nil {
			return nil, err
		}
	}
	for id, peer := range l.peers {
		got, ok := hydrated[peer.path.SeedID]
		if !ok {
			got, ok = seeds[peer.path.SeedID]
		}
		if ok && !got.ContextTruncated {
			peer.seedSHA, peer.seedSource, peer.seedType = hashHopText(got.Context), got.Source, got.SourceType
			l.peers[id] = peer
		}
	}
	return l, nil
}

// Called within the same short scope snapshot as current Evidence eligibility.
// Exact selectors are frozen per lookup; a later query must not supply a fresh
// justification for an older, now-stale vote.
func (l *hopLookupLineage) withheld(ctx context.Context, repo rc.SearchRepository, contract *search.ActiveSearchContract, eligible map[string]rc.RecallEvidenceHit) (map[string]bool, error) {
	if l == nil {
		return nil, nil
	}
	active := []string{}
	for _, peer := range l.peers {
		got, ok := eligible[peer.path.SeedID]
		if ok && !got.ContextTruncated && peer.seedSHA != "" && hashHopText(got.Context) == peer.seedSHA && got.Source == peer.seedSource && got.SourceType == peer.seedType {
			active = append(active, peer.path.SeedID)
		}
	}
	active = normalizeRecallRequestIDs(active)
	var paths []rc.EvidenceBridge
	if reader, ok := repo.(rc.EvidenceBridgeRepository); ok && len(active) > 0 {
		var err error
		paths, err = reader.ReadEvidenceBridges(ctx, l.input, contract, active)
		if err != nil {
			return nil, err
		}
	}
	out := map[string]bool{}
	for id, want := range l.peers {
		got, ok := eligible[want.path.SeedID]
		if !ok || got.ContextTruncated || want.seedSHA == "" || hashHopText(got.Context) != want.seedSHA || got.Source != want.seedSource || got.SourceType != want.seedType ||
			!slices.ContainsFunc(paths, func(p rc.EvidenceBridge) bool {
				return p.EvidenceID == id && p.SeedID == want.path.SeedID && p.Term == want.path.Term && p.TopicID == want.path.TopicID && p.TopicName == want.path.TopicName
			}) {
			out[id] = true
		}
	}
	return out, nil
}
