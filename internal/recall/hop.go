package recall

import (
	"context"
	"errors"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

func hopProjectionUnhealthy(state string) bool {
	return state != "" && state != string(domain.SearchProjectionCurrent)
}
func hopResultDegraded(r *RecallResult) bool {
	return len(r.Degradations) > 0 || hopProjectionUnhealthy(r.SearchState)
}

func skipHop(req RecallRequest, r *RecallResult) string {
	switch {
	case req.Limit == 1:
		return "limit_one"
	case req.Query == "":
		return "topic_only"
	case hopResultDegraded(r):
		return "initial_degraded"
	case len(r.Results) == 0:
		return "empty"
	}
	return ""
}

// All assessments, retries and target searches inherit this single deadline.
func hopDeadline(ctx context.Context, verifier time.Duration) (context.Context, context.CancelFunc) {
	if verifier <= 0 || verifier > time.Minute {
		verifier = time.Minute
	}
	return context.WithTimeout(ctx, verifier)
}

func sameHopBasis(a, b *hopFresh) bool {
	first := a.result.Results[:min(len(a.result.Results), maxHopItems)]
	other := b.result.Results[:min(len(b.result.Results), maxHopItems)]
	if len(first) != len(other) {
		return false
	}
	for i, v := range first {
		w := other[i]
		if v.EvidenceID != w.EvidenceID || v.Context != w.Context || v.ContextTruncated != w.ContextTruncated || a.spaces[v.EvidenceID] != b.spaces[w.EvidenceID] {
			return false
		}
	}
	return true
}

func hopRequiredFailure(ctx context.Context, err error) (reason, disposition string) {
	switch {
	case errors.Is(err, requestctx.ErrRecallReadDenied), errors.Is(err, errMissingHopScope):
		return "scope_denied", "rejected"
	case errors.Is(ctx.Err(), context.Canceled):
		return "outer_cancellation", "canceled"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "outer_deadline", "timed_out"
	case errors.Is(err, requestctx.ErrRecallReadRecheck):
		return "authorization_unavailable", "failed_closed"
	default:
		return "required_search_failed", "failed_closed"
	}
}

// Both native deadlines and the structured transport's typed timeout can
// report the shared budget expiring. A shorter provider timeout while that
// context remains live is a provider failure, not budget exhaustion.
func hopChildExpired(outer, child context.Context, err error) bool {
	return outer.Err() == nil && errors.Is(child.Err(), context.DeadlineExceeded) &&
		!errors.Is(err, requestctx.ErrRecallReadDenied) && !errors.Is(err, requestctx.ErrRecallReadRecheck) &&
		!errors.Is(err, errMissingHopScope) &&
		(errors.Is(err, context.DeadlineExceeded) || errors.Is(err, modelprovider.ErrVerifierTimeout))
}

func (s *recallService) finishHop(ctx context.Context, h *hopRun, initial *RecallResult) (out *RecallResult, err error) {
	initial.RecallID = h.recallID
	reason := skipHop(h.request, initial)
	var degradation string
	defer func() {
		h.stop, h.degradation = reason, degradation
		if err == nil && degradation != "" {
			out.Degradations = append(out.Degradations, RecallDegradationResult{Frontier: "evidence", Optional: true, Code: "recall_hop_" + degradation, Message: "Optional evidence-led Recall stopped; only revalidated evidence was retained."})
			out.Degradation = &out.Degradations[0]
		}
	}()
	if e := h.recheckRequest(ctx); e != nil {
		return nil, e
	}
	if s.hopLogger(ctx) != nil {
		s.logHopRanking(ctx, h, "initial", "", initial, h.existingSpaces(), h.initialReceipt(s.expansionEnabled))
	}
	if reason != "" {
		// Skipping assessments does not skip the required final read. Initial
		// reranking may already have waited, so no pre-wait result, conflict or
		// Decision stage is authoritative. Reuse the bounded original order;
		// never make another provider call to fill a vacated slot.
		h.useInitialShortlists()
		f, e := s.refreshHop(ctx, h, true, hopOrderOnly)
		if e != nil {
			return nil, e
		}
		f.result.RankingMethod = initial.RankingMethod
		degradations := slices.Clone(initial.Degradations)
		for _, d := range f.result.Degradations {
			if !slices.Contains(degradations, d) {
				degradations = append(degradations, d)
			}
		}
		f.result.Degradations = degradations
		if len(degradations) > 0 {
			f.result.Degradation = &f.result.Degradations[0]
		}
		h.fresh = f
		return f.result, nil
	}
	optional, cancel := hopDeadline(ctx, s.hop.Timeout)
	defer cancel()
	used := map[string]bool{}
	seenQueries := map[string]bool{normalizedHopQuery(h.request.Query): true}
	for round := 1; round <= maxHopRounds; round++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if optional.Err() != nil {
			reason, degradation = "deadline", "provider_timeout"
			break
		}
		fresh, e := s.refreshHop(optional, h, false, hopOrderOnly)
		if e != nil {
			if hopChildExpired(ctx, optional, e) {
				reason, degradation = "deadline", "provider_timeout"
				break
			}
			return nil, e
		}
		if h.observeProjectionStop("pre_assessment", fresh.result) != nil {
			reason, degradation = "search_degraded", "search_degraded"
			break
		}
		exclusions := make(map[string]int, len(h.spaces))
		for space := range h.spaces {
			exclusions[space] = len(h.seen(space))
		}
		p, skip := newHopPacket(round, h.request.Query, fresh.result.Results, fresh.spaces, used, seenQueries, exclusions)
		if skip != "" {
			reason = skip
			// Exact already-authorized basis for a server-side stop. Unlike
			// a provider choice, this neither counts nor emits an assessment.
			s.logHopRanking(optional, h, "pre_assessment_stop", skip, fresh.result, fresh.spaces, fresh)
			break
		}
		h.round = round
		s.logHopRanking(optional, h, "assessment", "", fresh.result, fresh.spaces, fresh)
		assessmentCtx := context.WithValue(optional, hopTraceKey{}, hopTrace{h, round, h.lookup})
		admission := &hopAdmission{}
		verifyPacket := func(c context.Context) error {
			f, e := s.refreshHop(c, h, false, hopNoReceipt)
			if e != nil {
				return e
			}
			// Admission must preserve the actual first-ten order, including
			// unassessed clipped slots, not merely retain some packet IDs.
			if !sameHopBasis(fresh, f) {
				return errStaleHopEvidence
			}
			for _, item := range p.Items {
				if f.parent[item.EvidenceID] != item {
					return errStaleHopEvidence
				}
			}
			return h.observeProjectionStop("assessment_recheck", f.result)
		}
		choice, e := s.assessHop(admission.in(assessmentCtx, verifyPacket), p)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if admittedErr := admission.failure(); admittedErr != nil {
			e = admittedErr
		}
		if e != nil {
			switch {
			case hopChildExpired(ctx, optional, e):
				reason, degradation = "deadline", "provider_timeout"
			case errors.Is(e, errRerankProof), errors.Is(e, errRerankDepth), errors.Is(e, requestctx.ErrRecallReadRecheck), errors.Is(e, errHopSearch), errors.Is(e, errMissingHopScope):
				return nil, e
			case errors.Is(e, errHopProjectionDegraded):
				reason, degradation = "search_degraded", "search_degraded"
			case errors.Is(e, errStaleHopEvidence):
				reason = "stale_evidence"
			case errors.Is(e, context.Canceled):
				return nil, e
			default:
				reason, degradation = "assessment_unavailable", hopAssessmentReason(e)
			}
			break
		}
		if e = verifyPacket(optional); e != nil {
			if hopChildExpired(ctx, optional, e) {
				reason, degradation = "deadline", "provider_timeout"
				break
			}
			if errors.Is(e, errHopProjectionDegraded) {
				reason, degradation = "search_degraded", "search_degraded"
				break
			}
			if errors.Is(e, errStaleHopEvidence) {
				reason = "stale_evidence"
				break
			}
			return nil, e
		}
		if choice == "sufficient" || choice == "no_clue" {
			reason = choice
			break
		}
		opt, ok := p.clue(choice)
		if !ok {
			reason, degradation = "assessment_unavailable", "invalid_choice"
			break
		}
		parent := fresh.parent[opt.EvidenceID]
		if parent.SpaceID != opt.SpaceID || opt.Start < 0 || opt.End < opt.Start || opt.End > utf8.RuneCountInString(parent.Text) || string([]rune(parent.Text)[opt.Start:opt.End]) != opt.Text {
			reason = "stale_evidence"
			break
		}
		query := h.request.Query + " " + opt.Text
		used[normalizedHopQuery(opt.Text)] = true
		seenQueries[normalizedHopQuery(query)] = true
		b := h.spaces[parent.SpaceID]
		target := h.request
		target.Query = query
		target.KnownEvidenceIDs = h.seen(parent.SpaceID)
		exec := recallExecutionRequest{RecallRequest: target, organizationReady: h.settingsFrozen, organizationEnabled: h.organization, organizationConfigDegraded: h.organizationDegraded}
		if s.profile.Relax() {
			exec.textPlan = planText(query)
		}
		checkParent := func(c context.Context) error {
			f, e := s.refreshHop(c, h, false, hopNoReceipt)
			if e != nil {
				return e
			}
			if f.parent[parent.EvidenceID] != parent {
				return errStaleHopEvidence
			}
			return h.observeProjectionStop("pre_target_search", f.result)
		}
		h.attemptedLookups++
		attempt := h.attemptedLookups
		searchCtx := context.WithValue(withRecallBranch(optional, b.branch), hopTraceKey{}, hopTrace{h, round, attempt})
		guard := &hopAdmission{}
		searchCtx = guard.in(searchCtx, checkParent)
		requestctx.ReportProgress(searchCtx, requestctx.ProgressUpdate{Stage: "recall_hop_search"})
		startSearch := time.Now()
		stage := observability.StartMCPStage(searchCtx, "hop_search")
		searched, searchErr := s.recallWithExecution(searchCtx, exec)
		if admittedErr := guard.failure(); admittedErr != nil {
			searchErr = admittedErr
		}
		stage.Finish(searchErr)
		var after *hopFresh
		originalLists := len(b.lists)
		if searchErr == nil && ctx.Err() == nil {
			b.lists = append(b.lists, hopList{lookup: attempt, parent: &parent, hits: slices.Clone(searched.Results), searchState: searched.SearchState})
			after, searchErr = s.refreshObservedHop(optional, h, false)
			if searchErr == nil && after.parent[parent.EvidenceID] != parent {
				searchErr = errStaleHopEvidence
			}
		}
		if ctx.Err() != nil || searchErr != nil {
			// A raw packet can already exist, but a lookup that never returned an
			// authorized refreshed ranking cannot contribute votes or coverage.
			b.lists = b.lists[:originalLists]
			switch {
			case errors.Is(searchErr, requestctx.ErrRecallReadDenied), errors.Is(searchErr, errMissingHopScope):
				s.logHopLookupTerminal(searchCtx, h, parent.SpaceID, target, false, "scope_denied")
				return nil, searchErr
			case errors.Is(searchErr, errRerankDepth), errors.Is(searchErr, errRerankProof), errors.Is(searchErr, requestctx.ErrRecallReadRecheck):
				s.logHopLookupTerminal(searchCtx, h, parent.SpaceID, target, false, "search_unavailable")
				return nil, searchErr
			case ctx.Err() != nil:
				s.logHopLookupTerminal(searchCtx, h, parent.SpaceID, target, false, "canceled")
				return nil, ctx.Err()
			case hopChildExpired(ctx, optional, searchErr):
				s.logHopLookupTerminal(searchCtx, h, parent.SpaceID, target, false, "deadline")
				reason, degradation = "deadline", "provider_timeout"
			case errors.Is(searchErr, errStaleHopRerank):
				s.logHopLookupTerminal(searchCtx, h, parent.SpaceID, target, false, "stale_target")
				reason = "stale_evidence"
			case errors.Is(searchErr, errStaleHopEvidence):
				s.logHopLookupTerminal(searchCtx, h, parent.SpaceID, target, false, "stale_parent")
				reason = "stale_evidence"
			case errors.Is(searchErr, errHopProjectionDegraded):
				s.logHopLookupTerminal(searchCtx, h, parent.SpaceID, target, false, "search_unavailable")
				reason, degradation = "search_degraded", "search_degraded"
			case errors.Is(searchErr, context.Canceled):
				s.logHopLookupTerminal(searchCtx, h, parent.SpaceID, target, false, "canceled")
				return nil, searchErr
			case errors.Is(searchErr, errHopPrivateShortlist):
				s.logHopLookupTerminal(searchCtx, h, parent.SpaceID, target, false, "search_unavailable")
				if !h.optionalPrivateShortlist(b.branch) {
					return nil, errors.Join(errHopSearch, searchErr)
				}
				reason, degradation = "search_degraded", "search_degraded"
			case b.branch.Kind == domain.MemorySpacePrivate && len(h.spaces) > 1 && !errors.Is(searchErr, errHopSearch):
				s.logHopLookupTerminal(searchCtx, h, parent.SpaceID, target, false, "search_unavailable")
				reason, degradation = "search_degraded", "search_degraded"
			default:
				s.logHopLookupTerminal(searchCtx, h, parent.SpaceID, target, false, "search_unavailable")
				return nil, searchErr
			}
			break
		}
		h.lookup = attempt
		if measure := measuredRerank(searchCtx); measure != nil {
			if e := measure.completeLookup(searchCtx, s, target.Limit, searched); e != nil {
				return nil, e
			}
		}
		s.logHopSearch(searchCtx, h, opt, target, fresh.result, after.result, searched, time.Since(startSearch))
		s.logHopRanking(searchCtx, h, "lookup", "", after.result, after.spaces, after)
		if hopResultDegraded(searched) || hopResultDegraded(after.result) {
			s.logHopLookupTerminal(searchCtx, h, parent.SpaceID, target, true, "search_degraded")
			reason, degradation = "search_degraded", "search_degraded"
			break
		}
		hasNew := false
		for _, item := range searched.Results {
			if after.eligible[item.EvidenceID] && !slices.Contains(target.KnownEvidenceIDs, item.EvidenceID) {
				hasNew = true
				break
			}
		}
		if !hasNew {
			disposition := "no_progress"
			if len(searched.Results) == 0 {
				disposition = "no_result"
			}
			s.logHopLookupTerminal(searchCtx, h, parent.SpaceID, target, true, disposition)
			reason = "no_progress"
			break
		}
		s.logHopLookupTerminal(searchCtx, h, parent.SpaceID, target, true, "completed")
		reason = "exhausted"
	}
	var finalFresh *hopFresh
	if optional.Err() == nil && s.hopLogger(ctx) != nil && !s.expansionEnabled {
		finalFresh, err = s.refreshObservedHop(optional, h, true)
		if err != nil && !hopChildExpired(ctx, optional, err) {
			return nil, err
		}
	}
	if finalFresh == nil {
		// Required selection and authorization continue on the original
		// request, not the expired optional deadline. No candidate proof
		// read runs here or can delay the required selection.
		finalFresh, err = s.refreshHop(ctx, h, true, hopOrderOnly)
		if err != nil {
			return nil, err
		}
	}
	finalFresh.result.RankingMethod = initial.RankingMethod
	h.fresh = finalFresh
	return finalFresh.result, nil
}
