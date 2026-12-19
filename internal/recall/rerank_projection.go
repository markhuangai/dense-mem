package recall

import (
	"context"
	"github.com/google/uuid"
	"log/slog"
	"slices"

	"github.com/markhuangai/dense-mem/internal/domain"
	wire "github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
)

// MergeRerankOrders projects the two observed per-space orders through the
// shipping merge, independently assigning each slot rank in each projection.
// No provider, database, feedback, text hydration, or shadow retrieval.
func MergeRerankOrders(orders []wire.OrderReceipt, limit int) (before, after []wire.EvidenceRank, err error) {
	if limit <= 0 || limit > maxRecallResultLimit || len(orders) == 0 {
		return nil, nil, errRerankProof
	}
	type key struct{ kind, id string }
	rows := map[key]wire.EvidenceRank{}
	project := func(post bool) ([]wire.EvidenceRank, error) {
		branches := make([]*RecallResult, 0, len(orders))
		seenSpace := map[string]bool{}
		for _, o := range orders {
			if seenSpace[o.SpaceID] || o.SpaceID == "" || !domain.MemorySpaceKind(o.SpaceKind).Valid() || len(o.Before) != len(o.After) || len(o.Before) > maxRecallResultLimit || o.Status == wire.OrderFailed {
				return nil, errRerankProof
			}
			seenSpace[o.SpaceID] = true
			switch o.Status {
			case wire.OrderScored:
				if len(o.Before) == 0 {
					return nil, errRerankProof
				}
			case wire.OrderDegraded, wire.OrderSkipped:
				for i, c := range o.Before {
					if c.EvidenceID != o.After[i] {
						return nil, errRerankProof
					}
				}
			default:
				return nil, errRerankProof
			}
			ids := make([]string, len(o.Before))
			valid := map[string]bool{}
			for i, c := range o.Before {
				if len(c.SHA256) != 64 || c.EvidenceID == "" || c.Rank != i+1 || valid[c.EvidenceID] {
					return nil, errRerankProof
				}
				k := key{o.SpaceKind, c.EvidenceID}
				if v, ok := rows[k]; ok && (v.SpaceID != o.SpaceID || v.SHA256 != c.SHA256 || v.Truncated != c.Truncated) {
					return nil, errRerankProof
				}
				rows[k] = wire.EvidenceRank{SpaceID: o.SpaceID, EvidenceID: c.EvidenceID, SHA256: c.SHA256, Truncated: c.Truncated}
				valid[c.EvidenceID] = true
				ids[i] = c.EvidenceID
			}
			if post {
				ids = o.After
			}
			branch := &RecallResult{Results: make([]RecallResultItem, 0, len(ids))}
			for i, id := range ids {
				if !valid[id] {
					return nil, errRerankProof
				}
				delete(valid, id)
				branch.Results = append(branch.Results, RecallResultItem{EvidenceID: id, SpaceKind: o.SpaceKind, Rank: i + 1})
			}
			branches = append(branches, branch)
		}
		merged := mergeRecallHitsWithID(branches, limit, "")
		out := make([]wire.EvidenceRank, 0, len(merged.Results))
		for _, r := range merged.Results {
			row := rows[key{r.SpaceKind, r.EvidenceID}]
			row.Rank = r.Rank
			out = append(out, row)
		}
		return out, nil
	}
	before, err = project(false)
	if err != nil {
		return nil, nil, err
	}
	after, err = project(true)
	return before, after, err
}

func (m *measuredRerankCall) completeLookup(ctx context.Context, s *recallService, limit int, actual *RecallResult) error {
	l := m.lookup(ctx)
	if actual == nil {
		return errRerankProof
	}
	// At target search the already authorized single target has its own
	// lookup. Do not substitute a final hop union for the branch result.
	spaces := m.spaces
	if l.Lookup > 0 {
		space, ok := recallBranchFromContext(ctx)
		if !ok || !slices.Contains(m.spaces, space) {
			return errRerankProof
		}
		spaces = []domain.MemorySpaceAccess{space}
	}
	receipt := wire.LookupReceipt{LookupScope: l, Version: wire.ReceiptVersion, Limit: limit, Branches: []wire.BranchCapture{}}
	orders := make([]wire.OrderReceipt, 0, len(spaces))
	for _, sp := range spaces {
		b := m.branches[l.Lookup][branchID(sp)]
		// A failed optional scope/target is not fabricated as an empty verified
		// branch. The real result can fall back, but this projection is unavailable.
		if b == nil || !b.sealed || b.order.Status == wire.OrderFailed {
			return nil
		}
		orders = append(orders, b.order)
		receipt.Branches = append(receipt.Branches, wire.BranchCapture{SpaceID: branchID(sp), CaptureID: b.capture})
	}
	var err error
	receipt.Before, receipt.After, err = MergeRerankOrders(orders, limit)
	if err != nil {
		return err
	}
	if len(receipt.After) != len(actual.Results) {
		return errRerankProof
	}
	for i, hit := range actual.Results {
		got := receipt.After[i]
		space := slices.IndexFunc(spaces, func(sp domain.MemorySpaceAccess) bool { return branchID(sp) == got.SpaceID })
		if space < 0 || hit.SpaceKind != branchKind(spaces[space]) || hit.EvidenceID != got.EvidenceID || hit.Rank != got.Rank || hashHopText(hit.Context) != got.SHA256 || hit.ContextTruncated != got.Truncated {
			return errRerankProof
		}
	}
	var attrs []slog.Attr
	if l.Lookup == 0 {
		attrs = append(attrs, slog.Int64("first_lookup_us", m.firstLookupUS))
	}
	logRerankBody(ctx, s.logger, s.diagnosticProtector, wire.LookupEvent, uuid.NewString(), receipt, l.CallScope, "", attrs...)
	return nil
}
