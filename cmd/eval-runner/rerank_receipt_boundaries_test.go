package main

import (
	"maps"
	"slices"
	"testing"

	h "github.com/markhuangai/dense-mem/internal/evalharness"
	w "github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"github.com/stretchr/testify/require"
)

// These are synthetic omissions or incompatible stage observations, not raw
// provider payloads. Start each case from the same real, correctly joined
// Recall. A different failed guard must never be reported as comparable.
type rerankReceiptWitness struct {
	req    *replayRequest
	cell   rerankCall
	call   h.MemoryCall
	timing h.CallTiming
}

func (v *rerankReceiptWitness) alterFirstPacket(change func(*rerankPacket)) {
	ref := v.cell.lookups[0].Branches[0].CaptureID
	id := v.cell.orders[ref].CandidateCaptureID
	p := v.cell.packets[id]
	change(&p)
	v.cell.packets[id] = p
}

func (v *rerankReceiptWitness) alterFirstOrder(change func(*w.OrderReceipt)) {
	ref := v.cell.lookups[0].Branches[0].CaptureID
	o := v.cell.orders[ref]
	change(&o)
	v.cell.orders[ref] = o
}

func (v *rerankReceiptWitness) alterFinalRank(change func(*hopRank)) {
	rank := *v.req.Hop.final
	change(&rank)
	v.req.Hop.final = &rank
}

func TestRerankReplayWithholdsInconsistentReceiptPartitions(t *testing.T) {
	assertRerankReplayCellWithProbe(t, w.StrategyDecisionHop, "single",
		func(r *retrievalReplay, q h.Question, actual h.MemoryCall, timing h.CallTiming, _ []byte) {
			orig := r.rerank.cells[actual.CorrelationID]
			captured := r.requests[actual.CorrelationID]
			fresh := func() rerankReceiptWitness {
				v := rerankReceiptWitness{req: cloneRerankRequest(captured), cell: *orig, call: actual, timing: timing}
				v.cell.orders, v.cell.lookups, v.cell.packets, v.cell.tasks = maps.Clone(orig.orders), maps.Clone(orig.lookups), maps.Clone(orig.packets), maps.Clone(orig.tasks)
				v.call.Arguments, v.call.Result = maps.Clone(v.call.Arguments), maps.Clone(v.call.Result)
				v.req.Hop.attempts = maps.Clone(v.req.Hop.attempts)
				return v
			}
			valid := fresh()
			out, union, verified, us, _, err := r.measureRerankCall(q, valid.call, &valid.cell, valid.req, 0, valid.timing)
			require.NoError(t, err)
			require.True(t, verified)
			require.NotEmpty(t, union)
			require.NotNil(t, us)
			require.Len(t, out.Lookups, 2)
			moved := r.prefixRerankCall(q, valid.call, &valid.cell, valid.req, 1, valid.timing)
			require.Empty(t, moved.Lookups, "only the executed first single-reader Recall can contribute a hop prefix")
			require.Zero(t, moved.Reranking.Requests+moved.Assessment.Requests)

			for _, c := range []struct {
				name   string
				mutate func(*rerankReceiptWitness)
				err    error
			}{
				{"missing terminal group", func(v *rerankReceiptWitness) { v.req.Hop.stop = nil }, errDecisionProof},
				{"nonconsecutive lookup ordinals", func(v *rerankReceiptWitness) {
					v.cell.lookups[2] = v.cell.lookups[1]
					delete(v.cell.lookups, 1)
				}, errDecisionProof},
				{"order lacks its protected shortlist", func(v *rerankReceiptWitness) {
					v.alterFirstOrder(func(o *w.OrderReceipt) { o.CandidateCaptureID = "" })
				}, errDecisionProof},
				{"candidate shortlist lacks stage inventory", func(v *rerankReceiptWitness) {
					v.alterFirstPacket(func(p *rerankPacket) { p.branch.rerankStages = nil })
				}, errDecisionProof},
				{"candidate result lacks its channel attempt", func(v *rerankReceiptWitness) {
					v.alterFirstPacket(func(p *rerankPacket) { p.vectorRun = false })
					v.alterFirstOrder(func(o *w.OrderReceipt) { o.VectorReadLimit = 0 })
				}, errRerankProjectionUnavailable},
				{"unhealthy initial candidate result", func(v *rerankReceiptWitness) {
					v.alterFirstPacket(func(p *rerankPacket) { p.branch.degraded = true })
				}, errRerankProjectionUnavailable},
				{"different SDK request budget", func(v *rerankReceiptWitness) {
					v.call.Arguments["limit"] = 9
				}, errDecisionProof},
				{"task cannot prove the complete shortlist", func(v *rerankReceiptWitness) {
					v.alterFirstOrder(func(o *w.OrderReceipt) { delete(v.cell.tasks, o.TaskID) })
				}, errDecisionProof},
				{"logical task absent from all lookups", func(v *rerankReceiptWitness) {
					v.cell.tasks["synthetic-unmatched-task"] = nil
				}, errDecisionProof},
				{"lookups imply a different merge", func(v *rerankReceiptWitness) {
					l := v.cell.lookups[0]
					l.Before = slices.Clone(l.Before)
					l.Before[0].Rank++
					v.cell.lookups[0] = l
				}, errDecisionProof},
				{"unreconciled order outside completed lookups", func(v *rerankReceiptWitness) {
					v.cell.orders["synthetic-unused-order"] = w.OrderReceipt{}
				}, errDecisionProof},
				{"non-list degradation observation", func(v *rerankReceiptWitness) {
					v.call.Result["degradations"] = "unavailable"
				}, errDecisionProof},
				{"unknown projection state", func(v *rerankReceiptWitness) {
					v.call.Result["search_states"] = map[string]any{"evidence": "unknown"}
				}, errDecisionProof},
				{"observed projection remains pending", func(v *rerankReceiptWitness) {
					v.call.Result["search_states"] = map[string]any{"evidence": "pending"}
				}, errRerankProjectionUnavailable},
				{"lookup duration exceeds the actual call", func(v *rerankReceiptWitness) {
					us := v.timing.ServerUS + 1
					v.cell.firstLookupUS = &us
				}, errDecisionProof},
				{"final rank contradicts witnessed stop", func(v *rerankReceiptWitness) {
					v.alterFinalRank(func(p *hopRank) { p.Reason = "no_clue" })
				}, errDecisionProof},
				{"target rank belongs to a different first search", func(v *rerankReceiptWitness) {
					other := *v.req.Hop.steps[1].rank
					us := *other.InitialUS + 1
					other.InitialUS = &us
					v.req.Hop.steps[1].rank = &other
				}, errDecisionProof},
				{"target search proof is absent", func(v *rerankReceiptWitness) {
					v.req.Hop.steps[1].search = nil
				}, errDecisionProof},
				{"assessment result has no matching completion", func(v *rerankReceiptWitness) {
					clear(v.req.Hop.attempts)
				}, errDecisionProof},
				{"missing intermediate assessment basis", func(v *rerankReceiptWitness) {
					v.req.Hop.assessments[1] = nil
				}, errDecisionProof},
				{"candidate source differs from final rank proof", func(v *rerankReceiptWitness) {
					v.alterFinalRank(func(p *hopRank) { p.Candidates = nil })
				}, errDecisionProof},
				{"SDK does not carry exact ranked rows", func(v *rerankReceiptWitness) {
					delete(v.call.Result, "results")
				}, errDecisionProof},
				{"SDK rank is not at its returned position", func(v *rerankReceiptWitness) {
					rows := slices.Clone(v.call.Result["results"].([]map[string]any))
					rows[0] = maps.Clone(rows[0])
					rows[0]["rank"] = 2
					v.call.Result["results"] = rows
				}, errDecisionProof},
				{"unattributed optional degradation", func(v *rerankReceiptWitness) {
					v.call.Result["degradations"] = []map[string]any{{"code": "decision_reranking_unavailable", "optional": true, "frontier": "evidence"}}
				}, errDecisionProof},
			} {
				t.Run(c.name, func(t *testing.T) {
					v := fresh()
					c.mutate(&v)
					out, union, verified, us, optional, err := r.measureRerankCall(q, v.call, &v.cell, v.req, 0, v.timing)
					require.ErrorIs(t, err, c.err)
					require.Empty(t, out.Lookups)
					require.Empty(t, union)
					require.False(t, verified || optional)
					require.Nil(t, us)
				})
			}
		})
}
