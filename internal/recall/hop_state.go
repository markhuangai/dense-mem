package recall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

type hopTraceKey struct{}
type hopTrace struct {
	run           *hopRun
	round, lookup int
}
type hopList struct {
	lookup      int
	parent      *hopItem
	hits        []RecallResultItem
	searchState string
}
type hopSpace struct {
	branch                             domain.MemorySpaceAccess
	initial                            *RecallResult
	lists                              []hopList
	organization, organizationDegraded bool
}
type hopRun struct {
	id, recallID                                       string
	actor                                              requestctx.Actor
	request                                            RecallRequest
	start                                              time.Time
	initialTime                                        time.Duration
	spaces                                             map[string]*hopSpace
	pools                                              map[string]map[int]hopPool
	lineages                                           map[string]map[int]*hopLookupLineage
	initialShortlists                                  map[string][]rc.RecallEvidenceHit
	settingsFrozen, organization, organizationDegraded bool
	round, lookup                                      int
	attemptedLookups                                   int
	stop, degradation                                  string
	fresh                                              *hopFresh
	projectionStop                                     *hopProjectionStop
}
type hopPool struct {
	hydrated   map[string]string
	index      string
	generation int
}
type hopFresh struct {
	result            *RecallResult
	spaces            map[string]string
	parent            map[string]hopItem
	activeLookups     map[string][]int
	eligible          map[string]bool
	candidateIDs      []string
	candidateVerified bool
	order             []hopSpaceOrder
	withheldPeers     map[string]map[int]map[string]bool
}

func beginHop(ctx context.Context, a requestctx.Actor, req RecallRequest) (context.Context, *hopRun) {
	observability.EnableRecallHopTiming(ctx)
	h := &hopRun{id: uuid.NewString(), recallID: "rec_" + uuid.NewString(), actor: a, request: req, start: time.Now(), spaces: map[string]*hopSpace{}, pools: map[string]map[int]hopPool{}}
	scope := observability.ExchangeScopeFromContext(ctx)
	scope.TeamID = a.TeamID.String()
	scope.OperationID = h.id
	return context.WithValue(observability.WithExchangeScope(ctx, scope), hopTraceKey{}, hopTrace{run: h}), h
}

func hopAttribution(ctx context.Context) (string, string, int, int) {
	t, ok := ctx.Value(hopTraceKey{}).(hopTrace)
	if !ok {
		return "", "", 0, 0
	}
	return t.run.id, t.run.recallID, t.round, t.lookup
}

// Check the scope before the initial query or its provider dispatch can emit any
// content, and again before returning even when the optional policy was skipped.
func (h *hopRun) recheckRequest(ctx context.Context) error {
	if !requestctx.AuthenticationVerifiedFromContext(ctx) || len(h.actor.AllowedSpaces) == 0 {
		return requestctx.ErrRecallReadDenied
	}
	checked := 0
	for _, space := range h.actor.AllowedSpaces {
		if h.request.TopicIDs != nil && space.Kind != domain.MemorySpaceTeamShared {
			continue
		}
		if space.ID == uuid.Nil || space.Generation <= 0 {
			return requestctx.ErrRecallReadDenied
		}
		if err := requestctx.RecheckRecallRead(ctx, space); err != nil {
			return err
		}
		checked++
	}
	if checked == 0 {
		return ErrTopicUnavailable
	}
	return nil
}

func (h *hopRun) rememberInitial(branch domain.MemorySpaceAccess, req recallExecutionRequest, r *RecallResult) {
	key := branchID(branch)
	h.spaces[key] = &hopSpace{branch: branch, initial: r, lists: []hopList{{hits: slices.Clone(r.Results), searchState: r.SearchState}}, organization: req.organizationEnabled && branch.Kind == domain.MemorySpaceTeamShared, organizationDegraded: req.organizationConfigDegraded}
	h.settingsFrozen, h.organization, h.organizationDegraded = true, req.organizationEnabled, req.organizationConfigDegraded
}

// Remember only the already bounded normal reranking shortlist. It is
// request-local and is not used as a hop clue or ordinary feedback snapshot.
func (h *hopRun) rememberInitialShortlist(space string, ranking []rc.RecallEvidenceHit) {
	if h.initialShortlists == nil {
		h.initialShortlists = map[string][]rc.RecallEvidenceHit{}
	}
	h.initialShortlists[space] = slices.Clone(ranking)
}

func (h *hopRun) useInitialShortlists() {
	for space, hits := range h.initialShortlists {
		b := h.spaces[space]
		if b == nil {
			continue
		}
		selected := make([]RecallResultItem, len(hits))
		for i, hit := range hits {
			selected[i] = recallResultItem(hit)
			selected[i].Rank = i + 1
		}
		b.lists[0].hits = selected
	}
	clear(h.initialShortlists)
}

func (h *hopRun) orderedSpaces() []string {
	keys := make([]string, 0, len(h.spaces))
	for id := range h.spaces {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	return keys
}

func (h *hopRun) existingSpaces() map[string]string {
	out := map[string]string{}
	for _, space := range h.orderedSpaces() {
		for _, list := range h.spaces[space].lists {
			for _, hit := range list.hits {
				out[hit.EvidenceID] = space
			}
		}
	}
	return out
}

func (h *hopRun) readInput(b *hopSpace) rc.RecallEvidenceInput {
	req := h.request
	return rc.RecallEvidenceInput{TeamID: h.actor.TeamID.String(), SpaceID: branchID(b.branch), SpaceKind: branchKind(b.branch), Query: req.Query, ValidAt: req.ValidAt, KnownAt: req.KnownAt, MetadataFilter: req.MetadataFilter, TopicIDs: req.TopicIDs, KnownEvidenceIDs: req.KnownEvidenceIDs, Limit: req.Limit, OrganizationEnabled: b.organization}
}

func (h *hopRun) seen(space string) []string {
	out := slices.Clone(h.request.KnownEvidenceIDs)
	for _, list := range h.spaces[space].lists {
		out = append(out, recallResultEvidenceIDs(list.hits)...)
	}
	return normalizeRecallRequestIDs(out)
}

func hashHopText(text string) string {
	v := sha256.Sum256([]byte(text))
	return hex.EncodeToString(v[:])
}

// A targeted lookup contributes only while its original clue is still present in an earlier valid lookup.
func eligibleHopVotes(space string, lists []hopList, hydrated map[string]rc.RecallEvidenceHit, withheld map[int]map[string]bool, order *hopSpaceOrder) ([]recallCandidate, map[string]hopItem, []int) {
	type vote struct {
		recallCandidate
		first, rank int
	}
	votes := map[string]*vote{}
	parents := map[string]hopItem{}
	valid := []int{}
	for n, l := range lists {
		if l.parent != nil && parents[l.parent.EvidenceID] != *l.parent {
			continue
		}
		valid = append(valid, l.lookup)
		var ranks *[]hopRank
		if order != nil {
			order.Lookups = append(order.Lookups, hopLookupOrder{Lookup: l.lookup, EligibleRanks: []hopRank{}, SearchState: closedHopSearchState(l.searchState)})
			ranks = &order.Lookups[len(order.Lookups)-1].EligibleRanks
		}
		seen := map[string]bool{}
		for _, hit := range l.hits {
			current, ok := hydrated[hit.EvidenceID]
			if !ok || withheld[l.lookup][hit.EvidenceID] || hit.Rank < 1 || current.Context != hit.Context || current.ContextTruncated != hit.ContextTruncated || current.Source != hit.Source || current.SourceType != hit.SourceType || hit.CreatedAt != nil && !current.CreatedAt.Equal(*hit.CreatedAt) || seen[hit.EvidenceID] {
				continue
			}
			seen[hit.EvidenceID] = true
			if ranks != nil {
				*ranks = append(*ranks, commitHopRank(space, hit))
			}
			v := votes[hit.EvidenceID]
			if v == nil {
				v = &vote{recallCandidate: recallCandidate{ID: hit.EvidenceID, SearchState: current.SearchState}, first: n, rank: hit.Rank}
				votes[hit.EvidenceID] = v
			}
			v.Score += 1 / (recallFusionRRFConstant + float64(hit.Rank))
			if !current.ContextTruncated {
				parents[hit.EvidenceID] = hopItem{hit.EvidenceID, space, current.Context}
			}
		}
	}
	full := make([]*vote, 0, len(votes))
	for _, v := range votes {
		full = append(full, v)
	}
	sort.Slice(full, func(i, j int) bool {
		a, b := full[i], full[j]
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if a.first != b.first {
			return a.first < b.first
		}
		if a.rank != b.rank {
			return a.rank < b.rank
		}
		return a.ID < b.ID
	})
	out := make([]recallCandidate, len(full))
	for i, v := range full {
		out[i] = v.recallCandidate
	}
	return out, parents, valid
}

// Previously used occurrences must not reenter through an equivalent or
// conflict when their qualified vote, hydration or supporting path is lost.
func staleHopOnly(lists []hopList, active []int, withheld map[int]map[string]bool, votes []recallCandidate, qualified map[string]rc.RecallEvidenceHit) map[string]bool {
	live := map[string]bool{}
	for _, v := range votes {
		live[v.ID] = true
	}
	stale := map[string]bool{}
	for _, l := range lists {
		inactive := !slices.Contains(active, l.lookup)
		for _, r := range l.hits {
			if !live[r.EvidenceID] {
				stale[r.EvidenceID] = true
			}
			for _, id := range r.EquivalentEvidenceIDs {
				_, stillQualified := qualified[id]
				if !live[id] && (!stillQualified || inactive || withheld[l.lookup][r.EvidenceID]) {
					stale[id] = true
				}
			}
		}
	}
	return stale
}

// Some stores have stable IDs only. PostgreSQL resolves aliases in the current space.
func resolveHopKnown(ctx context.Context, repo rc.SearchRepository, input *rc.RecallEvidenceInput) error {
	if len(input.KnownEvidenceIDs) == 0 {
		return nil
	}
	if r, ok := repo.(interface {
		ResolveHopKnownEvidence(context.Context, string, string, []string) ([]string, error)
	}); ok {
		resolved, err := r.ResolveHopKnownEvidence(ctx, input.TeamID, input.SpaceID, input.KnownEvidenceIDs)
		if err != nil {
			return err
		}
		input.KnownEvidenceIDs = normalizeRecallRequestIDs(append(slices.Clone(input.KnownEvidenceIDs), resolved...))
	}
	return nil
}

var errMissingHopScope = errors.New("recall: original hop space cannot be resolved")
var errStaleHopEvidence = errors.New("recall: authorized hop input changed")
var errStaleHopRerank = fmt.Errorf("%w: targeted reranking shortlist changed", errStaleHopEvidence)
var errHopProjectionDegraded = errors.New("recall: fresh search projection is degraded")
var errHopSearch = errors.New("recall: required hop read failed")

type hopReceiptMode int

const (
	hopNoReceipt hopReceiptMode = iota
	hopOrderOnly
	hopWithCandidates
)

func (s *recallService) refreshHop(ctx context.Context, h *hopRun, final bool, receipt hopReceiptMode) (*hopFresh, error) {
	f := &hopFresh{spaces: map[string]string{}, parent: map[string]hopItem{}, activeLookups: map[string][]int{}, eligible: map[string]bool{}, order: []hopSpaceOrder{}, withheldPeers: map[string]map[int]map[string]bool{}}
	if s.hopLogger(ctx) == nil {
		receipt = hopNoReceipt
	}
	if len(h.spaces) == 0 {
		return nil, errMissingHopScope
	}
	branches := make([]*RecallResult, 0, len(h.spaces))
	contract, err := s.search.GetActiveSearchContract(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errHopSearch, err)
	}
	if contract == nil {
		return nil, errHopSearch
	}
	for _, space := range h.orderedSpaces() {
		b := h.spaces[space]
		if space == "" {
			return nil, errMissingHopScope
		}
		if err := requestctx.RecheckRecallRead(ctx, b.branch); err != nil {
			return nil, err
		}
		var branch *RecallResult
		var parents map[string]hopItem
		var active []int
		var eligible []string
		var order *hopSpaceOrder
		var withheld map[int]map[string]bool
		read := func(repo rc.SearchRepository) error {
			input := h.readInput(b)
			if err := resolveHopKnown(ctx, repo, &input); err != nil {
				return err
			}
			var err error
			ids := []string{}
			for _, l := range b.lists {
				ids = append(ids, recallResultEvidenceIDs(l.hits)...)
				ids = append(ids, h.lineages[space][l.lookup].seeds()...)
			}
			ids = domain.NormalizeReadIDList(ids)
			hyd := &rc.EvidenceHydration{}
			if organized, ok := repo.(rc.OrganizedSearchRepository); ok && input.OrganizationEnabled {
				hyd, err = organized.HydrateOrganizedEvidence(ctx, input, contract, ids)
			} else {
				hyd.Hits, err = repo.HydrateEvidence(ctx, input, contract, ids)
			}
			if err != nil {
				return err
			}
			if hyd == nil {
				return errors.New("recall: missing evidence hydration")
			}
			// Either clock makes this a historical query. Preserve the original
			// qualified data, but never forward it or rank it without a present
			// eligibility check under the same scope and non-temporal filters.
			if input.ValidAt != nil || input.KnownAt != nil {
				current := input
				current.ValidAt, current.KnownAt = nil, nil
				currentHits, readErr := repo.HydrateEvidence(ctx, current, contract, ids)
				if readErr != nil {
					return readErr
				}
				for id := range hyd.Hits {
					if _, ok := currentHits[id]; !ok {
						delete(hyd.Hits, id)
					}
				}
			}
			// A known canonical handle, or a current equivalent of it, cannot
			// cast a vote or admit any lookup derived from it. Keep the original
			// hydration intact so selectRecallEvidence still sees complete groups.
			all := hyd.Hits
			blocked := map[string]bool{}
			for _, id := range input.KnownEvidenceIDs {
				blocked[id] = true
			}
			_, suppressed, _ := eligibleEvidenceGroups(hyd.Groups, all, input.KnownEvidenceIDs)
			if len(blocked)+len(suppressed) > 0 {
				all = maps.Clone(all)
				for id := range blocked {
					delete(all, id)
				}
				for id := range suppressed {
					delete(all, id)
				}
			}
			withheld = map[int]map[string]bool{}
			for _, l := range b.lists {
				noVotes, e := h.lineages[space][l.lookup].withheld(ctx, repo, contract, all)
				if e != nil {
					return e
				}
				if len(noVotes) > 0 {
					withheld[l.lookup] = noVotes
				}
			}
			if receipt != hopNoReceipt {
				o := newHopSpaceOrder(space, branchKind(b.branch))
				order = &o
			}
			var votes []recallCandidate
			votes, parents, active = eligibleHopVotes(space, b.lists, all, withheld, order)
			eligible = recallCandidateIDs(votes)
			stale := staleHopOnly(b.lists, active, withheld, votes, all)
			for id := range stale {
				delete(hyd.Hits, id)
			}
			results, sources, code := selectRecallEvidence(votes, hyd, input)
			// Only an adopted, still-eligible lookup may contribute search
			// health. Fresh retained hit/equivalent projections can worsen it.
			state := ""
			for _, l := range b.lists {
				if slices.Contains(active, l.lookup) {
					state = domain.CombineSearchProjectionStates(state, l.searchState)
				}
			}
			retained := foldRecallProjection("", results)
			state = domain.CombineSearchProjectionStates(state, retained)
			if order != nil {
				order.SearchState = closedHopSearchState(state)
				order.RetainedSearchState = closedHopSearchState(retained)
			}
			rr := &rc.RecallEvidenceResult{TeamID: input.TeamID, SearchState: state, Results: results, Degradations: organizationDegradation("evidence", code)}
			if final && len(sources) > 0 {
				input.RequireCurrentConflictPositions = true
				conflicts, err := repo.LoadRecallConflicts(ctx, input, sources)
				if err != nil {
					return err
				}
				if conflicts == nil {
					return errors.New("recall: missing conflict hydration")
				}
				rr.EvidenceConflicts = conflicts.Evidence
				if err = validateRecallConflictTeams(rr, input.TeamID); err != nil {
					return err
				}
				if len(stale) > 0 {
					rr.EvidenceConflicts = slices.DeleteFunc(slices.Clone(rr.EvidenceConflicts), func(c rc.EvidenceConflictCaseRecord) bool {
						return slices.ContainsFunc(c.Positions, func(p rc.EvidenceConflictPositionRecord) bool { return stale[p.CanonicalEvidenceID] })
					})
				}
			}
			branch = recallResultFromRepository(rr, nil)
			applyRecallSpaceKind(branch, input.SpaceKind)
			if order != nil {
				order.Selected = commitHopRanks(space, branch.Results)
				if receipt == hopWithCandidates {
					order.CandidateIDs, order.CandidateUnionVerified, err = h.proveHopCandidates(ctx, repo, input, contract, active)
					if err != nil {
						return err
					}
				}
			}
			return nil
		}
		err = nil
		if snap, ok := s.search.(rc.EvidenceSnapshotRepository); ok {
			err = snap.WithEvidenceSnapshot(ctx, h.actor.TeamID.String(), read)
		} else {
			err = read(s.search)
		}
		if err != nil {
			if errors.Is(err, requestctx.ErrRecallReadRecheck) || errors.Is(err, errHopCandidateCapture) {
				return nil, err
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if b.branch.Kind != domain.MemorySpacePrivate || len(h.spaces) == 1 {
				return nil, fmt.Errorf("%w: %w", errHopSearch, err)
			}
			branches = append(branches, &RecallResult{Degradations: []RecallDegradationResult{{Frontier: "evidence", Optional: true, Code: "space_branch_unavailable", Message: "authorized memory-space branch was unavailable"}}})
			continue
		}
		if err := requestctx.RecheckRecallRead(ctx, b.branch); err != nil {
			return nil, err
		}
		f.activeLookups[space] = active
		if len(withheld) > 0 {
			f.withheldPeers[space] = withheld
		}
		if order != nil {
			f.order = append(f.order, *order)
		}
		for _, id := range eligible {
			f.eligible[id] = true
		}
		for id, p := range parents {
			f.parent[id] = p
		}
		for _, r := range branch.Results {
			f.spaces[r.EvidenceID] = space
		}
		branches = append(branches, branch)
	}
	if len(branches) == 1 {
		f.result = branches[0]
	} else {
		f.result = mergeRecallHits(branches, h.request.Limit)
	}
	f.result.RecallID = h.recallID
	f.finishUnion(len(h.spaces))
	if final {
		selectRecallConflicts(f.result, branches, nil)
	}
	return f, nil
}

type hopAdmission struct {
	mu  sync.Mutex
	err error
}

func (a *hopAdmission) failure() error { a.mu.Lock(); defer a.mu.Unlock(); return a.err }

func (a *hopAdmission) in(ctx context.Context, check func(context.Context) error) context.Context {
	return modelprovider.WithAdmissionCallback(ctx, func(c context.Context) error {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.err == nil {
			err := check(c)
			// A shorter transport deadline stops dispatch, not the required recheck on the still-live parent.
			if err != nil && hopChildExpired(ctx, c, err) {
				return c.Err()
			}
			a.err = err
		}
		return a.err
	})
}
