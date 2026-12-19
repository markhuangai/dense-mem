package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
)

var stageName = regexp.MustCompile(`^(evidence_recall|search_contract|search_readiness|full_text_search|vector_search)\.(total|contract|readiness|full_text|vector|expansion|fusion|hydration|selection|conflicts|search_state|transaction_setup)\.(success|error|cancellation|deadline_exceeded)$`)

func (s *searchLogs) diagnostic(ctx context.Context, c *evalharness.Capture, level, line string) error {
	reason := "runtime_warning"
	switch level {
	case "unstructured":
		reason = "unstructured_startup"
	case "ERROR":
		reason = "runtime_error"
	case "FATAL":
		reason = "startup_failure"
	}
	return c.EmitContext(ctx, "retrieval_diagnostic", map[string]any{"reason": reason, "bytes": len(line), "record_sha256": hashBytes([]byte(line))})
}

type searchLogKey struct{}
type searchLogs struct {
	scope                 evalharness.Scope
	wires                 map[string]string
	answers               bool
	split                 bool
	rerank                bool
	hop                   bool
	hopWires              map[string]hopWireAttempt
	hopChoices            map[string]hopWireReply
	hopHTTP               map[string]map[string]hopHTTPReceipt
	capture               *evalharness.Capture
	calls                 map[string]*callRecords
	preserved             map[string]*callRecords
	rerankEmbeddingWire   map[string]*rerankEmbeddingWire
	rerankQueryProof      map[string]map[string]bool
	rerankPendingUsage    map[string]map[string]evalharness.UsageTotals
	rerankCensusPublished bool
	replay                *retrievalReplay
	collect               bool
	pass                  string
	counts                map[string]int64
	requests              map[string]string
	responses             map[string][]float32
}

func (s *searchLogs) timing(ctx context.Context, c *evalharness.Capture, event, line string) error {
	switch event {
	case "eval_sql_intervals", "mcp_tool_timing":
		return s.captureTiming(ctx, c, event, []byte(line))
	case "recall_selected", "recall_timing", "recall_overlap", "recall_embedding_time", "recall_ranking", "recall_decision_time", "recall_decision_route":
	default:
		return nil
	}
	var route struct {
		Correlation string `json:"correlation_id"`
		Reason      string `json:"reason"`
		Revision    string `json:"settings_revision"`
		Provider    string `json:"provider"`
		Model       string `json:"configured_model"`
	}
	if event == "recall_decision_route" {
		if err := json.Unmarshal([]byte(line), &route); err != nil {
			return errors.New("invalid retrieval routing")
		}
		switch route.Reason {
		case "provider_absent", "task_disabled", "provider_enabled":
		default:
			return errors.New("unknown retrieval route")
		}
		receipt := map[string]string{"reason": route.Reason, "settings_sha256": hashBytes([]byte(route.Revision)), "provider_sha256": hashBytes([]byte(route.Provider)), "model_sha256": hashBytes([]byte(route.Model))}
		if s.split {
			id, err := uuid.Parse(route.Correlation)
			if err != nil || id == uuid.Nil || id.String() != route.Correlation {
				return errors.New("invalid split routing correlation")
			}
			receipt["correlation_sha256"] = hashBytes([]byte(route.Correlation))
		}
		return c.EmitContext(ctx, event, receipt)
	}
	type timingRow struct {
		Correlation string           `json:"correlation_id,omitempty"`
		Recall      string           `json:"recall_id,omitempty"`
		Space       string           `json:"space_id,omitempty"`
		Capture     string           `json:"diagnostic_capture_id,omitempty"`
		Selected    []string         `json:"evidence_ids,omitempty"`
		Skip        bool             `json:"skip_refinement"`
		Plan        json.RawMessage  `json:"plan,omitempty"`
		Limit       int              `json:"limit,omitempty"`
		Generation  int64            `json:"generation,omitempty"`
		Index       string           `json:"index_id,omitempty"`
		Queue       int64            `json:"queue_us"`
		Stages      map[string]int64 `json:"stages_us"`
		Count       int              `json:"statements"`
		Time        int64            `json:"elapsed_us"`
		Join        int64            `json:"join_us"`
		Lexical     int64            `json:"lexical_us"`
		Promoted    int              `json:"promoted"`
		Strict      int              `json:"strict"`
		Text        int              `json:"text"`
		Vector      int              `json:"vector"`
		Overlap     bool             `json:"overlap"`
	}
	var row timingRow
	if event == "recall_overlap" {
		// Overlap logs the search index ID as generation, while ranking logs the numeric branch generation.
		overlap := struct {
			*timingRow
			IndexID string `json:"generation"`
		}{timingRow: &row}
		if err := json.Unmarshal([]byte(line), &overlap); err != nil {
			return errors.New("invalid retrieval stage timing")
		}
		row.Index = overlap.IndexID
	} else if err := json.Unmarshal([]byte(line), &row); err != nil {
		return errors.New("invalid retrieval stage timing")
	}
	if s.counts == nil {
		s.counts = map[string]int64{}
	}
	s.counts[event]++
	s.counts["sql_statements"] += int64(row.Count)
	s.counts["promoted"] += int64(row.Promoted)
	s.counts["relaxed"] += int64(row.Text - row.Strict)
	s.counts["queue_us"] += row.Queue
	s.counts["lexical_us"] += row.Lexical
	s.counts["join_us"] += row.Join
	s.counts[event+"_us"] += row.Time
	for key, elapsed := range row.Stages {
		if !stageName.MatchString(key) || elapsed < 0 {
			return errors.New("unclassified read stage")
		}
		s.counts[key+"_us"] += elapsed
	}
	return c.EmitContext(ctx, event, row)
}

func (s *searchLogs) exchange(ctx context.Context, c *evalharness.Capture, id, direction string, meta map[string]json.RawMessage, body []byte) error {
	var elapsed, status int64
	if raw := meta["elapsed_ms"]; raw != nil {
		if err := json.Unmarshal(raw, &elapsed); err != nil || elapsed < 0 {
			return retrievalMismatch(c, "invalid_duration")
		}
	}
	if raw := meta["status_code"]; raw != nil {
		if err := json.Unmarshal(raw, &status); err != nil || status < 100 || status > 599 {
			return retrievalMismatch(c, "invalid_status")
		}
	}
	if direction == "response" {
		if s.counts == nil {
			s.counts = map[string]int64{}
		}
		s.counts["http_us"] += 1000 * elapsed
		s.counts["attempts"]++
	}
	if err := c.EmitContext(ctx, "retrieval_exchange", map[string]any{"pass": s.pass, "exchange_sha256": hashBytes([]byte(id)), "body_sha256": hashBytes(body), "elapsed_ms": elapsed, "status": status, "response": direction == "response", "transport_error": direction == "transport_error"}); err != nil || !s.collect {
		return err
	}
	if s.requests == nil {
		s.requests = map[string]string{}
		s.responses = map[string][]float32{}
	}
	switch direction {
	case "request":
		if _, seen := s.requests[id]; seen {
			return retrievalMismatch(c, "duplicate_request")
		}
		var r struct {
			Model      string
			Input      []string
			Dimensions int
		}
		if jsonstrict.RejectDuplicateFields(body) != nil || json.Unmarshal(body, &r) != nil || r.Model != "text-embedding-3-small" || r.Dimensions != 1536 || len(r.Input) != 1 || strings.TrimSpace(r.Input[0]) == "" {
			return retrievalMismatch(c, "invalid_request")
		}
		s.requests[id] = hashBytes([]byte(strings.TrimSpace(r.Input[0])))
	case "response":
		if _, seen := s.responses[id]; seen {
			return retrievalMismatch(c, "duplicate_response")
		}
		if status == 0 && string(meta["transport_capture_state"]) != `"no_response"` {
			return retrievalMismatch(c, "missing_status")
		}
		if status != 200 {
			s.responses[id] = nil
			return nil
		}
		var r struct {
			Model json.RawMessage
			Data  []struct {
				Index     *int
				Embedding json.RawMessage
			}
		}
		if jsonstrict.RejectDuplicateFields(body) != nil || json.Unmarshal(body, &r) != nil || len(r.Data) != 1 || r.Data[0].Index == nil || *r.Data[0].Index != 0 || (r.Model != nil && string(r.Model) != `"text-embedding-3-small"`) {
			return retrievalMismatch(c, "invalid_response")
		}
		var v []float32
		raw := r.Data[0].Embedding
		if bytes.Contains(raw, []byte("null")) || json.Unmarshal(raw, &v) != nil || len(v) != 1536 {
			return retrievalMismatch(c, "invalid_vector")
		}
		norm := 0.0
		for _, x := range v {
			norm += float64(x) * float64(x)
		}
		if norm == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
			return retrievalMismatch(c, "invalid_norm")
		}
		s.responses[id] = v
	case "transport_error":
		// The no-response record already accounts for the failed attempt.
	default:
		return retrievalMismatch(c, "invalid_direction")
	}
	return nil
}

func retrievalMismatch(c *evalharness.Capture, reason string) error {
	c.RecordRuntimeLogFailure(evalharness.CaptureFailure{Kind: "retrieval_embedding", Reason: reason})
	return errors.New("retrieval embedding: " + reason)
}

func (s *searchLogs) freeze(ctx context.Context, c *evalharness.Capture, m evalharness.Manifest, questions []evalharness.Question) error {
	expected := map[string]int{}
	for _, q := range questions {
		expected[hashBytes([]byte(strings.TrimSpace(q.Query)))]++
	}
	observed := map[string]int{}
	vectors := map[string][]float32{}
	varying := map[string]bool{}
	successful, failed := 0, 0
	unknown := false
	for id, v := range s.responses {
		key, paired := s.requests[id]
		if !paired {
			return retrievalMismatch(c, "missing_request")
		}
		if expected[key] == 0 {
			unknown = true
		}
		if v == nil {
			failed++
			continue
		}
		if len(v) != m.EmbeddingDimensions {
			return retrievalMismatch(c, "invalid_dimensions")
		}
		successful++
		observed[key]++
		if vectors[key] == nil {
			vectors[key] = v
		} else if !slices.Equal(vectors[key], v) {
			varying[key] = true
		}
	}
	reason := ""
	switch {
	case len(s.requests) != len(s.responses):
		reason = "missing_response"
	case unknown:
		reason = "unknown_input"
	case successful == 0 || successful < len(questions):
		reason = "missing_success"
	case successful > len(questions):
		reason = "extra_success"
	case !maps.Equal(expected, observed):
		reason = "wrong_multiplicity"
	case len(varying) > 0 && m.Pass == "b-live-1":
		reason = "ambiguous_freeze"
	case len(varying) > 0 && !strings.Contains(m.Pass, "-live-"):
		reason = "inconsistent_replay"
	}
	if err := c.EmitContext(ctx, "retrieval_validation", map[string]any{
		"pass": m.Pass, "expected": len(questions), "observed": successful, "expected_keys": len(expected),
		"observed_keys": len(observed), "failed_attempts": failed, "varying_keys": len(varying), "reason": reason,
		"model": m.EmbeddingModel, "dimensions": m.EmbeddingDimensions,
	}); err != nil {
		return err
	}
	if reason != "" {
		return retrievalMismatch(c, reason)
	}
	if s.replay != nil {
		if strings.Contains(m.Pass, "-fixed-") {
			if err := s.replay.checkVectors(vectors); err != nil {
				return retrievalMismatch(c, err.Error())
			}
			s.replay.vectors = map[string]string{}
			for key, v := range vectors {
				digest, err := replayHash(v)
				if err != nil {
					return err
				}
				s.replay.vectors[key] = digest
			}
		}
		s.replay.failures = failed
		s.replay.successful = successful
	}
	if m.Pass != "b-live-1" {
		return nil
	}
	return publishVectors(m, vectors)
}

func publishVectors(m evalharness.Manifest, vectors map[string][]float32) (err error) {
	dir := filepath.Dir(m.OutputDir)
	f, err := os.CreateTemp(dir, ".vectors-*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.Remove(f.Name())) }()
	err = json.NewEncoder(f).Encode(map[string]any{"run_id": m.RunID, "model": m.EmbeddingModel, "dimensions": m.EmbeddingDimensions, "seed": m.SeedImage, "source": m.SourceRevision, "registry": m.RegistryHash, "vectors": vectors})
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	// Link only the complete file, without replacing a previously frozen replay source.
	return os.Link(f.Name(), filepath.Join(dir, "vectors.json"))
}
