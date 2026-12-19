package recall

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
)

var errHopPrivateShortlist = errors.New("recall: optional private target shortlist unavailable")

// Only a real admitted private target with an originally healthy shared
// branch can abandon its optional shortlist. The parent admission and the
// required final refresh independently recheck both live scopes.
func (h *hopRun) optionalPrivateShortlist(space domain.MemorySpaceAccess) bool {
	private := h.spaces[branchID(space)]
	if space.Kind != domain.MemorySpacePrivate || private == nil || private.branch != space {
		return false
	}
	for _, b := range h.spaces {
		if b.branch.Kind == domain.MemorySpaceTeamShared && b.initial != nil && !hopResultDegraded(b.initial) {
			return true
		}
	}
	return false
}

// Only a known scope-local proof statement inside the authorized snapshot
// can be optional. No fallback for transaction setup/commit, global contract
// failures or SQL authorization/connection/cancellation failures.
func hopShortlistProofError(ctx context.Context, err error, optionalPrivate bool) error {
	if errors.Is(err, requestctx.ErrRecallReadRecheck) || errors.Is(err, errMissingHopScope) || errors.Is(err, errStaleHopEvidence) {
		return err
	}
	if errors.Is(err, topic.ErrUnauthorized) {
		return errors.Join(errMissingHopScope, err)
	}
	if interrupted := ctx.Err(); interrupted != nil && errors.Is(err, interrupted) {
		return interrupted
	}
	if !optionalPrivate || ctx.Err() != nil || errors.Is(err, errHopSearch) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, sql.ErrConnDone) || errors.Is(err, driver.ErrBadConn) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errors.Join(errHopSearch, err)
	}
	var state interface{ SQLState() string }
	if errors.As(err, &state) {
		code := state.SQLState()
		if code == "42501" || code == "P0001" || strings.HasPrefix(code, "08") || strings.HasPrefix(code, "28") ||
			strings.HasPrefix(code, "53") || strings.HasPrefix(code, "57") || strings.HasPrefix(code, "58") || strings.HasPrefix(code, "XX") {
			return errors.Join(errHopSearch, err)
		}
	}
	// Retain the safe classification, not a DB payload or retry instruction.
	return errHopPrivateShortlist
}

// Every reranker retry must reauthorize the whole outgoing shortlist, not only its clue.
func (r *Retrieval) guardHopRerank(ctx context.Context, in rc.RecallEvidenceInput, ranking *rc.RecallEvidenceResult) (context.Context, *hopAdmission) {
	t, on := ctx.Value(hopTraceKey{}).(hopTrace)
	measure := measuredRerank(ctx)
	if (!on && measure == nil) || ranking == nil {
		return ctx, nil
	}
	// The result itself is subsequently reordered and truncated. Keep an immutable
	// full provider slate for queued retries and the later ordinary final recheck.
	frozenHits := slices.Clone(ranking.Results)
	parent := modelprovider.AdmissionCallbackFromContext(ctx)
	guard := &hopAdmission{}
	return guard.in(modelprovider.WithAdmissionPayloadProtection(ctx), func(attempt context.Context) error {
		if parent != nil {
			if err := parent(attempt); err != nil {
				return err
			}
		}
		if measure != nil {
			if err := measure.readSettings(attempt); err != nil {
				return err
			}
		}
		branch, ok := recallBranchFromContext(ctx)
		team := ""
		if on {
			team = t.run.actor.TeamID.String()
		} else {
			team = measure.scope.TeamID
		}
		if !ok || in.TeamID != team || in.SpaceID == "" || in.SpaceID != branchID(branch) || in.SpaceKind != branchKind(branch) {
			return errMissingHopScope
		}
		if err := requestctx.RecheckRecallRead(attempt, branch); err != nil {
			return err
		}
		contract, err := r.repository.GetActiveSearchContract(attempt)
		if err != nil || contract == nil {
			return errors.Join(errHopSearch, err)
		}
		if measure != nil {
			b := measuredBranch(ctx, in.SpaceID)
			if b == nil || b.order.IndexID != contract.SearchIndexGenerationID || b.order.IndexGeneration != int64(contract.IndexGeneration) {
				return errRerankProof
			}
		}
		var lineage *hopLookupLineage
		if on {
			lineage = t.run.lineages[in.SpaceID][t.lookup]
		}
		ids := lineage.seeds()
		for _, v := range frozenHits {
			ids = append(ids, v.EvidenceID)
			ids = append(ids, v.EquivalentEvidenceIDs...)
			if v.Bridge != nil {
				ids = append(ids, v.Bridge.SeedID)
			}
		}
		read := func(repo rc.SearchRepository, scoped bool) error {
			in := in
			proofError := func(e error) error {
				return hopShortlistProofError(attempt, e, scoped && on && t.lookup > 0 && t.run.optionalPrivateShortlist(branch))
			}
			if err := resolveHopKnown(attempt, repo, &in); err != nil {
				return proofError(err)
			}
			ids := normalizeRecallRequestIDs(ids)
			var fresh map[string]rc.RecallEvidenceHit
			var suppressed map[string]bool
			groups := map[string][]string{}
			if in.OrganizationEnabled {
				organized, ok := repo.(rc.OrganizedSearchRepository)
				if !ok {
					return errStaleHopEvidence
				}
				h, e := organized.HydrateOrganizedEvidence(attempt, in, contract, ids)
				if e != nil {
					return proofError(e)
				}
				if h == nil || h.OrganizationDegradation != "" {
					return errStaleHopEvidence
				}
				fresh = h.Hits
				g, s, _ := eligibleEvidenceGroups(h.Groups, h.Hits, in.KnownEvidenceIDs)
				suppressed = s
				for id, group := range g {
					groups[id] = group.Members
				}
			} else {
				var e error
				fresh, e = repo.HydrateEvidence(attempt, in, contract, ids)
				if e != nil {
					return proofError(e)
				}
			}
			if in.ValidAt != nil || in.KnownAt != nil {
				current := in
				current.ValidAt, current.KnownAt = nil, nil
				live, e := repo.HydrateEvidence(attempt, current, contract, ids)
				if e != nil {
					return proofError(e)
				}
				for id := range fresh {
					if _, ok := live[id]; !ok {
						delete(fresh, id)
					}
				}
			}
			withheld, e := lineage.withheld(attempt, repo, contract, fresh)
			if e != nil {
				return proofError(e)
			}
			for _, v := range frozenHits {
				got, ok := fresh[v.EvidenceID]
				if measure != nil && (got.TeamID != team || got.EvidenceID != v.EvidenceID) {
					return errStaleHopEvidence
				}
				if !ok || withheld[v.EvidenceID] || suppressed[v.EvidenceID] || slices.Contains(in.KnownEvidenceIDs, v.EvidenceID) || got.Context != v.Context || got.Source != v.Source || got.SourceType != v.SourceType || got.ContextTruncated != v.ContextTruncated {
					return errStaleHopEvidence
				}
				for _, id := range v.EquivalentEvidenceIDs {
					if _, ok := fresh[id]; !ok || !slices.Contains(groups[v.EvidenceID], id) {
						return errStaleHopEvidence
					}
				}
				if v.Bridge != nil {
					// Re-prove lineage under this very snapshot, including a Topic name or term.
					bridgeReader, ok := repo.(rc.EvidenceBridgeRepository)
					if !ok {
						return errStaleHopEvidence
					}
					paths, e := bridgeReader.ReadEvidenceBridges(attempt, in, contract, []string{v.Bridge.SeedID})
					if e != nil {
						return proofError(e)
					}
					pathOK := false
					for _, path := range paths {
						if path.SeedID == v.Bridge.SeedID && path.EvidenceID == v.EvidenceID && path.Term == v.Bridge.Term && path.TopicID == v.Bridge.TopicID && path.TopicName == v.Bridge.TopicName && path.Fanout == v.Bridge.Fanout {
							pathOK = true
							break
						}
					}
					if !pathOK {
						return errStaleHopEvidence
					}
					seed, ok := fresh[v.Bridge.SeedID]
					if !ok || (v.Bridge.SeedExcerpt != "" && !strings.Contains(seed.Context, v.Bridge.SeedExcerpt)) {
						return errStaleHopEvidence
					}
				}
			}
			return nil
		}
		if snap, ok := r.repository.(rc.EvidenceSnapshotRepository); ok {
			err = snap.WithEvidenceSnapshot(attempt, in.TeamID, func(repo rc.SearchRepository) error { return read(repo, true) })
		} else {
			err = read(r.repository, false)
		}
		if err != nil {
			if errors.Is(err, errHopPrivateShortlist) {
				// Do not mistake a lost grant discovered after the failed
				// statement for an optional branch backend outcome.
				if e := requestctx.RecheckRecallRead(attempt, branch); e != nil {
					return e
				}
				return errHopPrivateShortlist
			}
			return hopShortlistProofError(attempt, err, false)
		}
		return requestctx.RecheckRecallRead(attempt, branch)
	}), guard
}
