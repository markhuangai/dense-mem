package main

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
	"strings"

	"github.com/markhuangai/dense-mem/internal/jsonstrict"
)

type rerankEmbeddingWire struct {
	correlation                                 string
	queryDigest, responseState, physicalOutcome string
	requestStatus, responseStatus               int
	request, response, usable, unauthenticated  bool
	matchedHTTP                                 bool
}

// Only a wire exchange plus its independently authenticated enclosing
// query-embedding interval can prove the vector channel. The vector is
// transient here; retain only the admitted-query digest and availability.
func (s *searchLogs) observeRerankEmbedding(line, body []byte, id, dir, state string, status int) {
	var scope replayLogIdentity
	if dir == "transport_error" || s.replay == nil || s.replay.manifest.EmbeddingDimensions <= 0 || timingCorrelation(id) == "" ||
		json.Unmarshal(line, &scope) != nil || timingCorrelation(scope.Correlation) == "" {
		return
	}
	if s.rerankEmbeddingWire == nil {
		s.rerankEmbeddingWire = map[string]*rerankEmbeddingWire{}
	}
	b := s.rerankEmbeddingWire[id]
	if b == nil {
		b = &rerankEmbeddingWire{correlation: scope.Correlation}
		s.rerankEmbeddingWire[id] = b
	}
	b.unauthenticated = b.unauthenticated || b.correlation != scope.Correlation ||
		scope.Team == "" || scope.Team != s.scope.TeamID || scope.Owner == "" || scope.Owner != s.scope.OwnerID ||
		scope.Credential == "" || scope.Credential != s.scope.CredentialID || jsonstrict.RejectDuplicateFields(line) != nil
	switch dir {
	case "request":
		if b.request {
			b.unauthenticated = true
		}
		b.request, b.requestStatus = true, status
		if state != "captured" {
			return
		}
		var req struct {
			Model      string          `json:"model"`
			Input      []string        `json:"input"`
			Dimensions json.RawMessage `json:"dimensions,omitempty"`
		}
		m := s.replay.manifest
		if jsonstrict.Decode(bytes.NewReader(body), &req, 16<<20) == nil && req.Model == m.EmbeddingModel &&
			len(req.Input) == 1 && req.Input[0] != "" && req.Input[0] == strings.TrimSpace(req.Input[0]) &&
			(req.Dimensions == nil || string(req.Dimensions) == strconv.Itoa(m.EmbeddingDimensions)) {
			b.queryDigest = hashBytes([]byte(req.Input[0]))
		}
	case "response":
		if b.response {
			b.unauthenticated = true
		}
		b.response, b.responseState, b.responseStatus = true, state, status
		switch {
		case state == "captured" && status >= 200 && status < 300:
			b.physicalOutcome = "success"
		case state == "captured" && status >= 100 && status <= 599 ||
			state == "no_response" && (status == 0 || status >= 100 && status <= 599):
			b.physicalOutcome = "error"
		}
		if state != "captured" || status != 200 || jsonstrict.RejectDuplicateFields(body) != nil {
			return
		}
		var reply struct {
			Data []struct {
				Index  json.RawMessage   `json:"index"`
				Vector []json.RawMessage `json:"embedding"`
			} `json:"data"`
		}
		if json.Unmarshal(body, &reply) != nil || len(reply.Data) != 1 || len(reply.Data[0].Vector) != s.replay.manifest.EmbeddingDimensions ||
			reply.Data[0].Index != nil && string(reply.Data[0].Index) != "null" && string(reply.Data[0].Index) != "0" {
			return
		}
		norm := float64(0)
		for _, raw := range reply.Data[0].Vector {
			var x float32
			if len(raw) == 0 || bytes.Equal(raw, []byte("null")) || json.Unmarshal(raw, &x) != nil {
				return
			}
			norm += float64(x) * float64(x)
		}
		b.usable = norm > 0 && !math.IsInf(norm, 0) && !math.IsNaN(norm)
	}
}

func (p *callRecords) matchRerankEmbedding(span stageInterval, spans []stageInterval) bool {
	b := p.embeddingWires[span.Exchange]
	if b == nil || b.unauthenticated || b.correlation != p.identity.Correlation || !b.request || !b.response ||
		b.queryDigest == "" || p.decision != nil && !b.matchedHTTP {
		return false
	}
	if span.Outcome != "success" || !b.usable {
		return true // physical failed work, not evidence for a vector channel
	}
	parents := 0
	for _, parent := range spans {
		if parent.Stage == "query_embedding" && parent.Outcome == "success" && parent.Offset >= 0 && parent.Duration >= 0 &&
			parent.Offset <= span.Offset && parent.Offset+parent.Duration+1 >= span.Offset+span.Duration {
			parents++
		}
	}
	if parents != 1 || p.provenQueries[b.queryDigest] {
		return false
	}
	if p.provenQueries == nil {
		p.provenQueries = map[string]bool{}
	}
	p.provenQueries[b.queryDigest] = true
	return true
}

func (s *searchLogs) rerankChannelsBound(correlation, query string, text, vector, organization bool) bool {
	if query == "" {
		return !text && !vector && organization && len(s.rerankQueryProof[correlation]) == 0
	}
	return text && vector && !organization && s.rerankQueryProof[correlation][hashBytes([]byte(query))]
}
