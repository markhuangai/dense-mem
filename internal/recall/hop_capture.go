package recall

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
)

func (h *hopRun) summary(reason string) []observability.LogAttr {
	attrs := []observability.LogAttr{observability.String("hop_operation", h.id), observability.String("recall_id", h.recallID), observability.String("reason", reason), observability.Int("rounds", h.round), observability.Int("lookups", h.lookup), observability.Int("attempted_lookups", h.attemptedLookups)}
	return attrs
}
func hopScopeAttrs(ctx context.Context, space string) []slog.Attr {
	t, ok := ctx.Value(hopTraceKey{}).(hopTrace)
	if !ok {
		return nil
	}
	h := t.run
	out := []slog.Attr{slog.String("hop_operation", h.id), slog.String("recall_id", h.recallID), slog.Int("hop_round", t.round), slog.Int("hop_lookup", t.lookup), slog.String("team_id", h.actor.TeamID.String()), slog.String("owner_profile_id", h.actor.OwnerID.String()), slog.String("profile_id", h.actor.OwnerID.String())}
	if h.actor.CredentialID != nil {
		out = append(out, slog.String("credential_id", h.actor.CredentialID.String()))
	}
	if space != "" {
		out = append(out, slog.String("space_id", space))
	}
	return out
}

func appendHopAttrs(ctx context.Context) []any {
	var out []any
	for _, a := range hopScopeAttrs(ctx, "") {
		out = append(out, a)
	}
	return out
}
func (s *recallService) hopLogger(ctx context.Context) *slog.Logger {
	r, ok := s.logger.(interface{ ContextSlog() *slog.Logger })
	if !ok || r.ContextSlog() == nil || !r.ContextSlog().Enabled(ctx, slog.LevelDebug) {
		return nil
	}
	return r.ContextSlog()
}
func (s *recallService) hopBody(ctx context.Context, logger *slog.Logger, event, space string, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		s.logTopics(ctx, slog.LevelWarn, "diagnostic_body_unavailable", []observability.LogAttr{observability.String("reason_code", "diagnostic_encoding_failed")})
		return
	}
	attrs := append(hopScopeAttrs(ctx, space), slog.String("diagnostic_capture_id", uuid.NewString()))
	observability.LogDiagnosticBody(ctx, logger, s.diagnosticProtector, event, data, modelprovider.MaxProviderDiagnosticBodyBytes, attrs...)
}

type hopRank struct {
	SpaceID    string `json:"space_id"`
	EvidenceID string `json:"evidence_id"`
	SHA256     string `json:"sha256"`
	Rank       int    `json:"rank"`
	Truncated  bool   `json:"truncated"`
}

type hopLookupOrder struct {
	Lookup        int       `json:"lookup"`
	EligibleRanks []hopRank `json:"eligible_ranks"`
	SearchState   string    `json:"search_state"`
}

type hopSpaceOrder struct {
	SpaceID             string           `json:"space_id"`
	SpaceKind           string           `json:"space_kind"`
	SearchState         string           `json:"search_state"`
	RetainedSearchState string           `json:"retained_search_state"`
	Lookups             []hopLookupOrder `json:"lookups"`
	Selected            []hopRank        `json:"selected"`
}

func newHopSpaceOrder(id, kind string) hopSpaceOrder {
	return hopSpaceOrder{SpaceID: id, SpaceKind: kind, SearchState: "unavailable", RetainedSearchState: "unavailable", Lookups: []hopLookupOrder{}, Selected: []hopRank{}}
}
func commitHopRank(space string, r RecallResultItem) hopRank {
	return hopRank{space, r.EvidenceID, hashHopText(r.Context), r.Rank, r.ContextTruncated}
}
func commitHopRanks(space string, r []RecallResultItem) []hopRank {
	committed := make([]hopRank, 0, len(r))
	for _, hit := range r {
		committed = append(committed, commitHopRank(space, hit))
	}
	return committed
}
func (h *hopRun) initialReceipt() *hopFresh {
	f := &hopFresh{order: []hopSpaceOrder{}}
	for _, id := range h.orderedSpaces() {
		b := h.spaces[id]
		o := newHopSpaceOrder(id, branchKind(b.branch))
		o.Selected = commitHopRanks(id, b.initial.Results)
		o.SearchState = closedHopSearchState(b.initial.SearchState)
		o.Lookups = append(o.Lookups, hopLookupOrder{Lookup: 0, EligibleRanks: o.Selected, SearchState: o.SearchState})
		f.order = append(f.order, o)
	}
	return f
}

// Empty/unknown projections are never presented as known healthy telemetry.
func closedHopSearchState(state string) string {
	switch domain.SearchProjectionState(state) {
	case domain.SearchProjectionCurrent, domain.SearchProjectionPending, domain.SearchProjectionFailed, domain.SearchProjectionNotRequired:
		return state
	default:
		return "unavailable"
	}
}

type hopProjectionStop struct {
	Phase          string `json:"phase"`
	Round          int    `json:"round"`
	Lookup         int    `json:"lookup"`
	SearchState    string `json:"search_state"`
	SearchDegraded bool   `json:"search_degraded"`
}

func (h *hopRun) observeProjectionStop(phase string, r *RecallResult) error {
	if !hopResultDegraded(r) {
		return nil
	}
	h.projectionStop = &hopProjectionStop{Phase: phase, Round: h.round, Lookup: h.lookup, SearchState: closedHopSearchState(r.SearchState), SearchDegraded: len(r.Degradations) > 0}
	return errHopProjectionDegraded
}

type hopRanking struct {
	Version          int                `json:"version"`
	OperationID      string             `json:"operation_id"`
	RecallID         string             `json:"recall_id"`
	Phase            string             `json:"phase"`
	Round            int                `json:"round"`
	Lookup           int                `json:"lookup"`
	AttemptedLookups int                `json:"attempted_lookups"`
	InitialUS        int64              `json:"initial_us"`
	Limit            int                `json:"limit"`
	SearchState      string             `json:"search_state"`
	SearchDegraded   bool               `json:"search_degraded"`
	ProjectionStop   *hopProjectionStop `json:"projection_stop,omitempty"`
	Spaces           []hopSpaceOrder    `json:"spaces"`
	Items            []hopRank          `json:"items"`
	Reason           string             `json:"reason"`
}

func (s *recallService) logHopRanking(ctx context.Context, h *hopRun, phase, reason string, r *RecallResult, spaces map[string]string, f *hopFresh) {
	log := s.hopLogger(ctx)
	if log == nil {
		return
	}
	ctx = context.WithValue(ctx, hopTraceKey{}, hopTrace{h, h.round, h.lookup})
	v := hopRanking{Version: 1, OperationID: h.id, RecallID: h.recallID, Phase: phase, Round: h.round, Lookup: h.lookup, AttemptedLookups: h.attemptedLookups, InitialUS: h.initialTime.Microseconds(), Limit: h.request.Limit, SearchState: closedHopSearchState(r.SearchState), SearchDegraded: len(r.Degradations) > 0, Spaces: []hopSpaceOrder{}, Items: []hopRank{}, Reason: reason}
	if phase == "final" {
		v.ProjectionStop = h.projectionStop
	}
	for _, item := range r.Results[:min(len(r.Results), maxHopItems)] {
		v.Items = append(v.Items, commitHopRank(spaces[item.EvidenceID], item))
	}
	if f != nil && f.order != nil {
		v.Spaces = f.order
	}
	s.hopBody(ctx, log, "recall_hop_ranking", "", v)
}

func (s *recallService) logHopSearch(ctx context.Context, h *hopRun, clue hopOption, target RecallRequest, before, after, searched *RecallResult, elapsed time.Duration) {
	log := s.hopLogger(ctx)
	if log == nil {
		return
	}
	old, newIDs := []string{}, []string{}
	for _, v := range before.Results {
		old = append(old, v.EvidenceID)
	}
	for _, v := range after.Results {
		newIDs = append(newIDs, v.EvidenceID)
	}
	recovered, displaced := []string{}, []string{}
	for _, id := range newIDs {
		if !slices.Contains(old, id) {
			recovered = append(recovered, id)
		}
	}
	for _, id := range old {
		if !slices.Contains(newIDs, id) {
			displaced = append(displaced, id)
		}
	}
	end, _ := ctx.Deadline()
	remaining := max(time.Duration(0), time.Until(end))
	s.hopBody(ctx, log, "recall_hop_search", clue.SpaceID, map[string]any{"filter_sha256": h.filterDigest(), "elapsed_us": elapsed.Microseconds(), "remaining_us": remaining.Microseconds(), "space_generation": h.spaces[clue.SpaceID].branch.Generation, "round": h.round, "lookup": h.lookup, "clue": clue, "request": target, "target_search_state": closedHopSearchState(searched.SearchState), "target_degraded": len(searched.Degradations) > 0, "before": old, "after": newIDs, "recovered": recovered, "displaced": displaced, "remaining_lookups": maxHopRounds - h.lookup})
}

func (h *hopRun) filterDigest() string {
	b, _ := json.Marshal([]any{h.request.ValidAt, h.request.KnownAt, h.request.MetadataFilter, h.request.TopicIDs, h.request.KnownEvidenceIDs})
	return hashHopText(string(b))
}

// Every attempted lookup, including one stopped before a search, has exactly
// one closed receipt. Only a completed lookup has search and fused rank bodies.
func (s *recallService) logHopLookupTerminal(ctx context.Context, h *hopRun, space string, request RecallRequest, completed bool, disposition string) {
	logger := s.hopLogger(ctx)
	if logger == nil {
		return
	}
	known, _ := json.Marshal(append([]string{}, request.KnownEvidenceIDs...))
	attrs := append(hopScopeAttrs(ctx, space), slog.Int("version", 1), slog.Bool("completed", completed), slog.String("disposition", disposition),
		slog.String("query_sha256", hashHopText(request.Query)), slog.String("known_evidence_sha256", hashHopText(string(known))), slog.String("filter_sha256", h.filterDigest()))
	logger.LogAttrs(observability.WithSinkSuppressed(ctx), slog.LevelDebug, "recall_hop_lookup_terminal", attrs...)
}

// Only the protected console records stale provenance; public summaries never contain IDs.
func (s *recallService) logHopDiscards(ctx context.Context, h *hopRun, f *hopFresh) {
	log := s.hopLogger(ctx)
	if log == nil {
		return
	}
	for _, space := range h.orderedSpaces() {
		for _, l := range h.spaces[space].lists {
			if peers := f.withheldPeers[space][l.lookup]; len(peers) > 0 {
				ids := make([]string, 0, len(peers))
				for _, hit := range l.hits {
					if peers[hit.EvidenceID] {
						ids = append(ids, hit.EvidenceID)
					}
				}
				trace := context.WithValue(ctx, hopTraceKey{}, hopTrace{h, h.round, l.lookup})
				s.hopBody(trace, log, "recall_hop_discarded", space, map[string]any{"lookup": l.lookup, "reason": "expansion_lineage_no_longer_eligible", "discarded_ids": ids, "final_ids": recallResultEvidenceIDs(f.result.Results)})
			}
			if l.parent == nil || slices.Contains(f.activeLookups[space], l.lookup) {
				continue
			}
			ctx := context.WithValue(ctx, hopTraceKey{}, hopTrace{h, h.round, l.lookup})
			s.hopBody(ctx, log, "recall_hop_discarded", space, map[string]any{"lookup": l.lookup, "parent_evidence_id": l.parent.EvidenceID, "reason": "lineage_no_longer_eligible", "discarded_ids": recallResultEvidenceIDs(l.hits), "final_ids": recallResultEvidenceIDs(f.result.Results)})
		}
	}
}
