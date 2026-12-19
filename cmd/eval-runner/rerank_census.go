package main

import (
	"time"

	h "github.com/markhuangai/dense-mem/internal/evalharness"
	w "github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
)

// The exact same physical exchange or task clock must not appear twice,
// even in a different call, provider phase or an otherwise retired timing
// envelope. A retired interval supplies no affirmative transport proof,
// but its authenticated identity still disqualifies a rival.
func (s *searchLogs) checkRerankTransportCustody(generic map[string]*rerankWireHeader) error {
	decision, tasks := map[string]bool{}, map[string]bool{}
	for _, p := range s.calls {
		if p == nil || p.rerankClock == nil {
			continue
		}
		clock := p.rerankClock
		usable := p.mcp == clock && !p.unavailable
		for _, span := range clock.Intervals {
			switch span.Stage {
			case "assessment_http", "rerank_http":
				id := timingCorrelation(span.Exchange)
				if usable && (p.identity.Tool != "recall_memory" || id == "") {
					return errDecisionProof
				}
				if id != "" {
					if decision[id] || generic[id] != nil {
						return errDecisionProof
					}
					decision[id] = true
				}
			case "decision_task":
				id := span.DecisionTaskSHA256
				if usable && (p.identity.Tool != "recall_memory" || id == "") {
					return errDecisionProof
				}
				if id != "" {
					if tasks[id] {
						return errDecisionProof
					}
					tasks[id] = true
				}
			}
		}
	}
	for _, p := range s.calls {
		if p == nil || p.rerankClock == nil {
			continue
		}
		for _, span := range p.rerankClock.Intervals {
			if decision[span.Exchange] && span.Stage != "assessment_http" && span.Stage != "rerank_http" ||
				tasks[span.DecisionTaskSHA256] && span.Stage != "decision_task" {
				return errDecisionProof
			}
		}
	}
	return nil
}

// A qualified embedding gap invalidates whole-call time, but not independent
// Decision transport. Match only explicit owned intervals, in a separate pass
// that never computes partial call duration or blesses a Decision task/order.
func (s *searchLogs) keepRerankDecisionHTTP(gaps map[string]rerankWireLoss, generic map[string]*rerankWireHeader) error {
	if len(gaps) == 0 {
		return nil
	}
	if s.replay == nil || s.replay.rerank == nil {
		return errDecisionProof
	}
	d := s.replay.rerank
	owners := map[string]bool{}
	for _, g := range gaps {
		owners[g.correlation] = true
	}
	type matched struct {
		row      *certifiedExchange
		span     stageInterval
		position int
	}
	matches := map[string]*matched{}
	for corr := range owners {
		p := s.calls[corr]
		if p == nil || p.mcp == nil || p.mcp != p.rerankClock || p.unavailable || !s.ownsRerankTiming(corr, p.identity) ||
			p.mcp.callIdentity != p.identity || p.mcp.Count != len(p.mcp.Intervals) || p.mcp.Omitted != 0 ||
			p.mcp.SQLOmitted != 0 || p.mcp.Elapsed < 0 || p.mcp.Elapsed > (6*time.Hour).Microseconds() {
			return errDecisionProof
		}
		for _, span := range p.mcp.Intervals {
			var phase string
			switch span.Stage {
			case "rerank_http":
				phase = w.PhaseRerank
			case "assessment_http":
				phase = w.PhaseAssessment
			default:
				continue
			}
			if p.identity.Tool != "recall_memory" || timingCorrelation(span.Exchange) == "" || generic[span.Exchange] != nil ||
				matches[span.Exchange] != nil || span.Offset < 0 || span.Offset > p.mcp.Elapsed ||
				span.Duration < 0 || span.Duration > p.mcp.Elapsed-span.Offset {
				return errDecisionProof
			}
			x := d.unclaimedHTTP(corr, phase, span)
			if x == nil {
				return errDecisionProof
			}
			matches[span.Exchange] = &matched{row: x, span: span}
		}
	}
	if len(matches) == 0 {
		return nil
	}
	// Count rival identities using every exact envelope, including those
	// kept only for negative evidence after unrelated local SQL loss.
	for _, p := range s.calls {
		if p == nil || p.rerankClock == nil {
			continue
		}
		for _, span := range p.rerankClock.Intervals {
			if m := matches[span.Exchange]; m != nil {
				m.position++
				if m.position != 1 {
					return errDecisionProof
				}
			}
		}
	}
	for _, m := range matches {
		m.row.markHTTP(m.span)
	}
	return nil
}

func (s *searchLogs) privateRerankUsage(corr string) map[string]h.UsageTotals {
	if s.rerankPendingUsage == nil {
		s.rerankPendingUsage = map[string]map[string]h.UsageTotals{}
	}
	v := s.rerankPendingUsage[corr]
	if v == nil {
		v = map[string]h.UsageTotals{}
		s.rerankPendingUsage[corr] = v
	}
	return v
}

func (s *searchLogs) privateRerankTransportAvailable() bool {
	if !s.rerank {
		return false
	}
	if len(s.rerankPendingUsage) > 0 {
		return true
	}
	if s.replay != nil && s.replay.rerank != nil {
		for _, x := range s.replay.rerank.wire {
			if x.timed {
				return true
			}
		}
	}
	return false
}

func (d *rerankReplay) ownedDecisionTransport(tools map[string]string) (map[string]h.UsageTotals, error) {
	if d.custodyFailed {
		return nil, errDecisionProof
	}
	out := map[string]h.UsageTotals{}
	for id, x := range d.wire {
		if x == nil || x.receipt.ExchangeID != id || tools[x.receipt.CorrelationID] != "recall_memory" {
			return nil, errDecisionProof
		}
		if x.timed {
			x.countObservedHTTP(out)
		}
	}
	return out, nil
}

func sumMatchedUsage(a h.UsageTotals, b h.UsageTotals) h.UsageTotals {
	a.Attempts += b.Attempts
	a.Available += b.Available
	a.Unavailable += b.Unavailable
	a.Partial += b.Partial
	a.Input += b.Input
	a.Output += b.Output
	a.Total += b.Total
	a.InputAttempts += b.InputAttempts
	a.OutputAttempts += b.OutputAttempts
	a.TotalAttempts += b.TotalAttempts
	return a
}

// Called only after the entire independently observed SDK roster matches the
// committed score roster. This is one publication, not an incremental merge
// from logs: detached, all-or-nothing custody validation prevents leakage
// from unclaimed, contradictory or duplicated calls.
func (s *searchLogs) publishRerankCensus(d *rerankReplay, public map[string]h.UsageTotals, tools map[string]string) error {
	if s.rerankCensusPublished {
		return errDecisionProof
	}
	pending, err := d.ownedDecisionTransport(tools)
	if err != nil {
		return err
	}
	for corr, phases := range s.rerankPendingUsage {
		if tools[corr] == "" {
			return errDecisionProof
		}
		for phase, row := range phases {
			if phase == "decision_rerank" || phase == "decision_assessment" {
				return errDecisionProof
			}
			pending[phase] = sumMatchedUsage(pending[phase], row)
		}
	}
	if public == nil && len(pending) != 0 {
		return errDecisionProof
	}
	for phase := range pending {
		if _, present := public[phase]; present {
			return errDecisionProof
		}
	}
	for phase, row := range pending {
		public[phase] = row
	}
	s.rerankPendingUsage = nil
	s.rerankCensusPublished = true
	return nil
}
