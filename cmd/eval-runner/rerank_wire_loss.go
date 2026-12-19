package main

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
)

type rerankWireHeader struct {
	correlation string
	directions  map[string]*rerankWireDirection
}

type rerankWireDirection struct {
	fingerprint     string
	lost            bool
	transportFailed bool
	seen            map[int]bool
}

// The independent protected Console actor is authoritative for every present
// direction, including one whose payload never verifies. Do not use a UUID
// alone, or borrow the principal from the other half of an exchange.
func (s *searchLogs) admitRerankWireHeader(headers map[string]*rerankWireHeader, line []byte, id, corr, dir string, chunk *observability.DiagnosticBodyChunk) (*rerankWireDirection, error) {
	var fields map[string]json.RawMessage
	var actor replayLogIdentity
	if timingCorrelation(id) == "" || timingCorrelation(corr) == "" ||
		dir != "request" && dir != "response" && dir != "transport_error" ||
		jsonstrict.RejectDuplicateFields(line) != nil || json.Unmarshal(line, &fields) != nil || json.Unmarshal(line, &actor) != nil ||
		actor.Correlation != corr || actor.Team == "" || actor.Team != s.scope.TeamID || actor.Owner == "" || actor.Owner != s.scope.OwnerID ||
		actor.Credential == "" || actor.Credential != s.scope.CredentialID {
		return nil, errDecisionProof
	}
	for k, raw := range fields {
		switch lower := strings.ToLower(k); lower {
		case "msg", "exchange_id", "correlation_id", "team_id", "profile_id", "credential_id", "direction", "capture_state", "transport_capture_state", "status_code", "protected_bytes", "payload_chunk":
			if k != lower || string(raw) == "null" {
				return nil, errDecisionProof
			}
		}
	}
	if chunk != nil && (chunk.Count < 1 || chunk.Count > modelprovider.MaxProviderDiagnosticBodyBytes/1024+1 ||
		chunk.Index < 0 || chunk.Index >= chunk.Count || len(chunk.Body) > 2048) {
		return nil, errDecisionProof
	}
	for _, k := range []string{"time", "level", "payload_chunk"} {
		delete(fields, k)
	}
	var stamp *observability.DiagnosticBodyChunk
	if chunk != nil {
		copy := *chunk
		copy.Index, copy.Body = 0, ""
		stamp = &copy
	}
	body, err := json.Marshal([]any{fields, stamp})
	if err != nil {
		return nil, errDecisionProof
	}
	fingerprint := hashBytes(body)
	h := headers[id]
	if h == nil {
		if len(headers) >= 8*1000*64 {
			return nil, errDecisionProof
		}
		h = &rerankWireHeader{correlation: corr, directions: map[string]*rerankWireDirection{}}
		headers[id] = h
	} else if h.correlation != corr {
		return nil, errDecisionProof
	}
	d := h.directions[dir]
	if d == nil {
		d = &rerankWireDirection{fingerprint: fingerprint}
		h.directions[dir] = d
	} else if d.fingerprint != fingerprint {
		return nil, errDecisionProof // duplicate/mixed direction, not incomplete capture
	}
	return d, nil
}

func (d *rerankWireDirection) markLoss(chunk *observability.DiagnosticBodyChunk) bool {
	index := 0
	if chunk != nil {
		index = chunk.Index
	}
	if d.seen[index] {
		return false
	}
	if d.seen == nil {
		d.seen = map[int]bool{}
	}
	d.seen[index], d.lost = true, true
	return true
}

// The clock census describes a uniquely matched physical attempt, not the
// whole Recall, query vector or a token charge. A known loss can use this
// same independent transport proof without claiming a response body.
type rerankEmbeddingClock struct {
	correlation   string
	outcome       string
	enclosedQuery bool
}

type rerankWireLoss struct {
	correlation     string
	transportFailed bool
}

// Index before any local gap or whole-call partition retires its MCP clock.
// A second record for the same ID, even in a different call or stage, is a
// rival rather than evidence. Keep an empty entry to remember the conflict.
func (s *searchLogs) indexRerankEmbeddingClocks(headers map[string]*rerankWireHeader) map[string]rerankEmbeddingClock {
	clocks := make(map[string]rerankEmbeddingClock)
	for corr, p := range s.calls {
		if p == nil || p.rerankClock == nil {
			continue
		}
		mcp := p.rerankClock
		owned := !p.unavailable && p.mcp == mcp && s.ownsRerankTiming(corr, p.identity) && mcp.callIdentity == p.identity &&
			mcp.Version == 1 && mcp.Clock == "server_monotonic" && mcp.Count == len(mcp.Intervals) &&
			mcp.Omitted == 0 && mcp.SQLOmitted == 0 && mcp.Elapsed >= 0 && mcp.Elapsed <= (6*time.Hour).Microseconds()
		bounded := func(span stageInterval) bool {
			return span.Offset >= 0 && span.Offset <= mcp.Elapsed && span.Duration >= 0 && span.Duration <= mcp.Elapsed-span.Offset
		}
		var queries []stageInterval
		if owned {
			for _, span := range mcp.Intervals {
				if span.Stage == "query_embedding" && span.Outcome == "success" && span.Exchange == "" &&
					span.DecisionHTTP == nil && span.DecisionTaskSHA256 == "" && bounded(span) {
					queries = append(queries, span)
				}
			}
		}
		for _, span := range mcp.Intervals {
			wire := headers[span.Exchange]
			if wire == nil {
				continue
			}
			_, seen := clocks[span.Exchange]
			clocks[span.Exchange] = rerankEmbeddingClock{}
			if seen || !owned || corr != wire.correlation || timingCorrelation(span.Exchange) == "" ||
				span.Stage != "embedding_http" || span.Outcome != "success" && span.Outcome != "error" ||
				span.DecisionHTTP != nil || span.DecisionTaskSHA256 != "" || !bounded(span) {
				continue
			}
			enclosed := 0
			for _, q := range queries {
				if q.Offset <= span.Offset && q.Offset+q.Duration+1 >= span.Offset+span.Duration {
					enclosed++
				}
			}
			clocks[span.Exchange] = rerankEmbeddingClock{correlation: corr, outcome: span.Outcome, enclosedQuery: enclosed == 1}
		}
	}
	return clocks
}

func (c rerankEmbeddingClock) admitsComplete(h *rerankWireHeader, w *rerankEmbeddingWire) bool {
	return h != nil && w != nil && c.correlation != "" && c.correlation == h.correlation && c.correlation == w.correlation &&
		w.request && w.response && !w.unauthenticated && w.queryDigest != "" && w.requestStatus == w.responseStatus &&
		w.physicalOutcome == c.outcome && (h.directions["transport_error"] == nil || w.responseState == "no_response") &&
		(c.outcome != "success" || !w.usable || c.enclosedQuery)
}

func matchRerankWireLosses(gaps map[string]rerankWireLoss, clocks map[string]rerankEmbeddingClock) bool {
	for id, gap := range gaps {
		c := clocks[id]
		if c.correlation == "" || c.correlation != gap.correlation || gap.transportFailed && c.outcome != "error" {
			return false
		}
	}
	return true
}
