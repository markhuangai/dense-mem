package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	h "github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
)

func hopIntegrityJSON(t *testing.T, v any) []byte {
	t.Helper()
	body, err := json.Marshal(v)
	require.NoError(t, err)
	return body
}

func TestRecallHopReceiptIntakeKeepsOneRequestIdentity(t *testing.T) {
	newReplay := func(strategy string) *retrievalReplay {
		return newRetrievalReplay(h.Manifest{TrialIdentity: h.TrialIdentity{RecallTrial: "hop"}, Strategy: strategy}, nil)
	}
	zero, one := 0, 1
	x := replayLogIdentity{Operation: uuid.NewString(), Correlation: uuid.NewString(), Recall: "rec_fixture",
		Round: &zero, Lookup: &zero, Space: "shared", Capture: "fixture-capture", Strict: &zero, Generation: 1, Index: "fixture-index", IndexGeneration: 1}
	r := newReplay("generation_hop")
	req := &replayRequest{}
	stop := hopStop{Reason: "empty", Recall: x.Recall, Rounds: &zero, Lookups: &zero, Attempted: &zero}
	send := func(id replayLogIdentity, event string, v any, body []byte) error {
		return r.observeHop(req, id, event, hopIntegrityJSON(t, v), body)
	}

	identity := x
	identity.Correlation = "not-a-correlation-id"
	require.ErrorContains(t, send(identity, "recall_hop_finished", stop, nil), "invalid_hop_diagnostic_identity")
	identity = x
	identity.Operation = ""
	require.ErrorContains(t, r.observeHop(&replayRequest{}, identity, "recall_hop_finished", hopIntegrityJSON(t, stop), nil), "invalid_hop_diagnostic_identity")
	require.ErrorContains(t, send(x, "recall_hop_finished", hopStop{Reason: "empty"}, nil), "invalid_hop_terminal_receipt")

	summary := map[string]any{"relaxed_weight": 1, "weight_reason": "no_usable_vector", "text_hit_count": 0, "vector_hit_count": 0, "limit": 10, "candidate_limit": 60}
	identity = x
	identity.Capture = ""
	require.ErrorContains(t, send(identity, "recall_ranking", summary, nil), "invalid_hop_diagnostic_identity")
	require.NoError(t, send(x, "recall_ranking", summary, nil))
	require.ErrorContains(t, send(x, "recall_ranking", summary, nil), "duplicate_or_missing_hop_ranking_summary")
	other := x
	other.Space, other.Capture = "private", "private-summary"
	summary["weight_reason"] = "usable_vector"
	require.ErrorContains(t, send(other, "recall_ranking", summary, nil), "invalid_hop_summary_vote")
	summary["weight_reason"], summary["text_hit_count"] = "no_usable_vector", 61
	require.ErrorContains(t, send(other, "recall_ranking", summary, nil), "invalid_hop_ranking_summary")

	target := x
	target.Round, target.Lookup = &one, &one
	terminal := hopLookupTerminal{Version: 1, Space: target.Space, QueryHash: strings.Repeat("a", 64), KnownHash: strings.Repeat("b", 64), FilterHash: strings.Repeat("c", 64)}
	require.ErrorContains(t, send(target, "recall_hop_lookup_terminal", terminal, nil), "invalid_hop_lookup_terminal")
	complete := true
	terminal.Completed, terminal.Disposition = &complete, "completed"
	require.NoError(t, send(target, "recall_hop_lookup_terminal", terminal, nil))
	require.ErrorContains(t, send(target, "recall_hop_lookup_terminal", terminal, nil), "invalid_hop_lookup_terminal")

	require.NoError(t, send(x, "recall_hop_finished", stop, nil))
	require.ErrorContains(t, send(x, "recall_hop_finished", stop, nil), "invalid_hop_terminal_receipt")
	identity = x
	identity.Correlation = uuid.NewString()
	require.ErrorContains(t, r.observeHop(&replayRequest{}, identity, "recall_hop_finished", hopIntegrityJSON(t, stop), nil), "invalid_hop_diagnostic_identity", "one operation cannot migrate to a different Recall call")
	identity = x
	identity.Recall = "rec_other"
	require.ErrorContains(t, send(identity, "recall_hop_finished", stop, nil), "invalid_hop_diagnostic_identity")

	control, ordinary := newReplay("ordinary"), &replayRequest{}
	x.Operation = ""
	require.ErrorContains(t, control.observeHop(ordinary, x, "recall_ranking", nil, nil), "invalid_hop_diagnostic_identity")
	require.ErrorContains(t, control.observeHop(ordinary, x, "recall_hop_finished", hopIntegrityJSON(t, stop), nil), "ordinary_recall_did_not_attest_hops_off")
	stop.Reason = "off"
	require.NoError(t, control.observeHop(ordinary, x, "recall_hop_finished", hopIntegrityJSON(t, stop), nil))
	require.ErrorContains(t, control.observeHop(ordinary, x, "recall_hop_finished", hopIntegrityJSON(t, stop), nil), "invalid_hop_diagnostic_identity")
}

func TestRecallHopAssessmentReceiptsDoNotAdmitAmbiguousAttempt(t *testing.T) {
	r := newRetrievalReplay(h.Manifest{TrialIdentity: h.TrialIdentity{RecallTrial: "hop"}, Strategy: "generation_hop", Model: "fixture"}, nil)
	zero := 0
	attempt := hopAttempt{Operation: uuid.NewString(), Recall: "rec_fixture", Assessment: uuid.NewString(), Exchange: uuid.NewString(),
		Route: "generation", Model: "fixture", Attempt: 1, Round: 1, Lookup: &zero, Outcome: "validated", Selected: "sufficient"}
	packet := hopAssessmentPacket{Round: 1, Question: "Where?", Items: []hopAssessmentItem{{ID: "record", Space: "shared", Text: "Harbor"}},
		Options: []hopClue{{Option: "sufficient"}, {Option: "no_clue"}, {Option: "record-span", ID: "record", Space: "shared", Text: "Harbor", End: 6}}}
	body := hopIntegrityJSON(t, packet)
	attempt.InputHash = hashBytes(body)
	a := hopIntegrityJSON(t, attempt)
	req := &replayRequest{}
	const marker = "recall_hop_assessment_attempt"
	const content = "recall_hop_assessment"
	require.NoError(t, r.observeHopAttempt(req, marker, a, nil))
	require.NoError(t, r.observeHopAttempt(req, content, a, body))
	require.Empty(t, req.Hop.attempts[attempt.Exchange].packet.Items, "the receipt keeps choice proofs, not raw evidence text")
	require.ErrorContains(t, r.observeHopAttempt(req, marker, a, nil), "invalid_hop_assessment_receipt")
	require.ErrorContains(t, r.observeHopAttempt(req, content, a, body), "invalid_hop_assessment_receipt")
	other := attempt
	other.Recall = "rec_other"
	require.ErrorContains(t, r.observeHopAttempt(req, marker, hopIntegrityJSON(t, other), nil), "invalid_hop_assessment_receipt")
	other = attempt
	other.Attempt = 2
	require.ErrorContains(t, r.observeHopAttempt(req, marker, hopIntegrityJSON(t, other), nil), "invalid_hop_assessment_receipt", "attempt numbers cannot change within an exchange")
	for _, tc := range []struct {
		name   string
		change func(*hopAttempt, *hopAssessmentPacket)
	}{
		{"wrong outcome", func(a *hopAttempt, _ *hopAssessmentPacket) { a.Outcome = "invalid" }},
		{"no grounded choices", func(_ *hopAttempt, p *hopAssessmentPacket) { p.Options = p.Options[:2] }},
		{"duplicate grounded choice", func(_ *hopAttempt, p *hopAssessmentPacket) { p.Options[2].Option = "no_clue" }},
		{"selected choice not on this packet", func(a *hopAttempt, _ *hopAssessmentPacket) { a.Selected = "different-option" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry, packet := attempt, packet
			packet.Options = append([]hopClue(nil), packet.Options...)
			tc.change(&entry, &packet)
			wire := hopIntegrityJSON(t, packet)
			entry.InputHash = hashBytes(wire)
			err := r.observeHopAttempt(&replayRequest{}, content, hopIntegrityJSON(t, entry), wire)
			require.ErrorContains(t, err, "invalid_hop_assessment_receipt")
		})
	}
}

func TestRecallHopRankProofRejectsInconsistentCutoffAndUnion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*hopRequest, *hopRank)
	}{
		{"valid replay", nil},
		{"wrong result ceiling", func(_ *hopRequest, r *hopRank) { r.Limit = 9 }},
		{"shared branch cannot claim a private identity", func(_ *hopRequest, r *hopRank) { r.Spaces[0].Kind = "private" }},
		{"target without attested search", func(p *hopRequest, _ *hopRank) { p.steps[1].search = nil }},
		{"missing proof for target lookup", func(_ *hopRequest, r *hopRank) { r.Spaces[0].Lookups = r.Spaces[0].Lookups[:1] }},
		{"wrong number selected", func(_ *hopRequest, r *hopRank) { r.Spaces[0].Selected = r.Spaces[0].Selected[:1] }},
		{"stable rank changed", func(_ *hopRequest, r *hopRank) { r.Spaces[0].Selected[0].Rank = 2 }},
		{"unobserved candidate attached", func(_ *hopRequest, r *hopRank) { r.Spaces[0].Candidates = []string{"a", "b", "unobserved"} }},
		{"union drops eligible row", func(_ *hopRequest, r *hopRank) { r.Spaces[0].Candidates = []string{"a"} }},
		{"unverified branch asserts full candidate pool", func(_ *hopRequest, r *hopRank) { v := false; r.Spaces[0].UnionProof = &v }},
		{"aggregate changes verified state", func(_ *hopRequest, r *hopRank) { v := false; r.UnionVerified = &v }},
		{"aggregate adds an unverified row", func(_ *hopRequest, r *hopRank) { r.Candidates = []string{"a", "unobserved"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const space = "shared"
			original, target, yes := 0, 1, true
			a := hopItem{Space: space, ID: "a", Hash: hashBytes([]byte("First row")), Rank: 1}
			b := hopItem{Space: space, ID: "b", Hash: hashBytes([]byte("Second row")), Rank: 1}
			second := b
			second.Rank = 2
			r := &retrievalReplay{seed: &h.RetrievalSeed{Scope: h.Scope{SpaceID: space, Generation: 1}}}
			p := &hopRequest{}
			for i, v := range []hopItem{a, b} {
				p.steps[i].branches = map[string]hopBranch{space: {
					summary:  hopBranchSummary{rankingSummary: rankingSummary{Generation: 1}},
					hydrated: map[string]string{v.ID: v.Hash}, selected: []string{v.ID}, searchState: "current",
				}}
			}
			p.steps[1].search = &hopSearchReceipt{Clue: hopClue{ID: a.ID, Space: space, Text: "First", End: 5}}
			rank := &hopRank{Limit: 10, Lookup: &target, Phase: "final", SearchState: "current",
				UnionVerified: &yes, Candidates: []string{"a", "b"}, Items: []hopItem{a, second},
				Spaces: []hopRankSpace{{Space: space, Kind: "team_shared", SearchState: "current", RetainedSearchState: unavailableHopSearchState,
					Selected: []hopItem{a, second}, UnionProof: &yes, Candidates: []string{"a", "b"},
					Lookups: []hopRankLookup{{Lookup: &original, SearchState: "current", Eligible: []hopItem{a}}, {Lookup: &target, SearchState: "current", Eligible: []hopItem{b}}}}},
			}
			if tc.change != nil {
				tc.change(p, rank)
			}
			union, verified, err := r.proveHopRank(p, rank)
			if tc.change == nil {
				require.NoError(t, err)
				require.True(t, verified)
				require.Equal(t, []string{"a", "b"}, union)
			} else {
				require.ErrorContains(t, err, "incomplete_or_conflicting_hop_order_proof")
				require.False(t, verified)
				require.Empty(t, union)
			}
		})
	}
}

func TestRecallHopPrivateOutageReceiptCannotStandForSharedFailure(t *testing.T) {
	one, zero, yes, no := 1, 0, true, false
	p := &hopRequest{
		stop:  &hopStop{Reason: "search_degraded", Rounds: &one, Lookups: &zero, Attempted: &one},
		final: &hopRank{SearchState: "current", SearchDegraded: &yes, UnionVerified: &no},
	}
	p.steps[0].rank = &hopRank{Items: []hopItem{{ID: "initial"}}, SearchState: "current", SearchDegraded: &no,
		Spaces: []hopRankSpace{{Space: "shared", Kind: "team_shared"}, {Space: "private", Kind: "private"}}}
	p.steps[1].terminal = &hopLookupTerminal{Space: "private", Completed: &no, Disposition: "search_unavailable"}
	degradation := []hopMCPDegradation{{Code: "recall_hop_search_degraded", Optional: true, Frontier: "evidence"}}
	optional, err := verifyHopStop(p, "current", degradation)
	require.NoError(t, err)
	require.True(t, optional)
	p.steps[1].terminal.Space = "shared"
	optional, err = verifyHopStop(p, "current", degradation)
	require.ErrorContains(t, err, "contradictory_hop_stop_state")
	require.False(t, optional)
	p.steps[1].terminal.Space = "private"
	p.steps[0].rank.Spaces = p.steps[0].rank.Spaces[1:]
	optional, err = verifyHopStop(p, "current", degradation)
	require.ErrorContains(t, err, "contradictory_hop_stop_state")
	require.False(t, optional, "an isolated branch alone cannot attest a private fallback")
}

func TestRecallHopTerminalInvalidChoiceBindsActualWireLimit(t *testing.T) {
	tooLong := strings.Repeat("x", 129)
	content := hopIntegrityJSON(t, hopWireChoice{Round: 1, Option: tooLong})
	redacted := physicalHopReply(t, observability.CredentialProtectionRedacted, "stop", "", 2)
	require.False(t, redacted.Captured, "redacted bytes cannot attest exact choices")
	invalidStatus := readWireChoice(0, "captured", []byte("{}"))
	require.False(t, invalidStatus.Captured, "a captured reply needs an HTTP status")
	broken := readWireChoice(200, "captured", []byte("{"))
	require.True(t, broken.Captured)
	require.False(t, broken.Complete)
	require.Equal(t, "invalid_choice", broken.failure)
	for _, tc := range []struct {
		reported int
		reason   string
	}{{15, "invalid_choice"}, {hopTrialOutputTokens + 1, "size"}} {
		reply := physicalHopReply(t, string(content), "stop", "", tc.reported)
		require.True(t, reply.Parsed)
		require.Empty(t, reply.Choice.Option, "retain no unbounded selected ID")
		a := hopAttempt{Attempt: modelprovider.StructuredResponseLimit, Round: 1, Outcome: "invalid"}
		http := hopHTTPReceipt{Delivered: true}
		require.True(t, assessWireVerdict(a, &hopAssessmentPacket{}, reply, http, 10_000))
		for _, reason := range []string{"invalid_choice", "size"} {
			actual := []hopMCPDegradation{{Code: "recall_hop_" + reason, Optional: true, Frontier: "evidence"}}
			require.Equal(t, reason == tc.reason, hopAssessmentCauseMatches(a, reply, http, 10_000, "assessment_unavailable", actual))
		}
	}
}

func TestRecallHopRankingAndSearchReceiptsCannotBeReordered(t *testing.T) {
	r := newRetrievalReplay(h.Manifest{TrialIdentity: h.TrialIdentity{RecallTrial: "hop"}, Strategy: "generation_hop"}, nil)
	zero, one, no := 0, 1, false
	initialUS := int64(50)
	x := replayLogIdentity{Operation: uuid.NewString(), Correlation: uuid.NewString(), Recall: "rec_fixture",
		Round: &zero, Lookup: &zero, Capture: "initial-capture"}
	req := &replayRequest{}
	initial := hopRank{Version: 1, Operation: x.Operation, Recall: x.Recall, Phase: "initial", Round: &zero, Lookup: &zero, Attempted: &zero,
		InitialUS: &initialUS, Limit: 10, SearchState: "current", SearchDegraded: &no, UnionVerified: &no, Candidates: []string{}, Spaces: []hopRankSpace{}, Items: []hopItem{}}
	observe := func(id replayLogIdentity, event string, body any) error {
		return r.observeHop(req, id, event, nil, hopIntegrityJSON(t, body))
	}
	require.NoError(t, observe(x, "recall_hop_ranking", initial))
	require.ErrorContains(t, observe(x, "recall_hop_ranking", initial), "duplicate_hop_rank_packet")
	x.Capture = "duplicate-initial"
	require.ErrorContains(t, observe(x, "recall_hop_ranking", initial), "duplicate_or_unordered_hop_stage")
	x.Capture = "unassessed-final"
	final := initial
	final.Phase, final.Reason = "final", "empty"
	final.ProjectionStop = &hopProjectionStop{Phase: "pre_assessment", Round: &zero, Lookup: &zero, SearchState: "current", SearchDegraded: &no}
	require.ErrorContains(t, observe(x, "recall_hop_ranking", final), "invalid_hop_projection_stop", "a healthy stop cannot carry degraded projection proof")
	final.ProjectionStop = nil
	require.NoError(t, observe(x, "recall_hop_ranking", final))
	x.Capture = "duplicate-final"
	require.ErrorContains(t, observe(x, "recall_hop_ranking", final), "missing_or_ambiguous_hop_final_union")

	r = newRetrievalReplay(h.Manifest{TrialIdentity: h.TrialIdentity{RecallTrial: "hop"}, Strategy: "generation_hop"}, nil)
	req = &replayRequest{}
	lookup := x
	lookup.Round, lookup.Lookup, lookup.Capture = &one, &one, "search-capture"
	search := hopSearchReceipt{
		hopSearch: hopSearch{Round: &one, Lookup: &one, Remaining: &one, TargetState: "current", TargetDegraded: &no},
		Clue:      hopClue{Option: "span", ID: "initial", Space: "shared", Text: "Raven", End: 5},
	}
	unordered := lookup
	unordered.Lookup = &zero
	require.ErrorContains(t, observe(unordered, "recall_hop_search", search), "duplicate_or_unordered_hop_search")
	search.Remaining = &zero
	require.ErrorContains(t, observe(lookup, "recall_hop_search", search), "invalid_hop_search_payload")
	search.Remaining = &one
	require.NoError(t, observe(lookup, "recall_hop_search", search))
	lookup.Capture = "duplicate-search"
	require.ErrorContains(t, observe(lookup, "recall_hop_search", search), "duplicate_or_unordered_hop_search")
}
