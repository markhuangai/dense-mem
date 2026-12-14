package main

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/markhuangai/dense-mem/internal/evalharness"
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
	collect   bool
	counts    map[string]int64
	requests  map[string]string
	responses map[string][]float32
}

func (s *searchLogs) timing(ctx context.Context, c *evalharness.Capture, event, line string) error {
	switch event {
	case "recall_timing", "recall_overlap", "recall_embedding_time", "recall_ranking", "recall_decision_time", "recall_decision_route":
	default:
		return nil
	}
	var route struct {
		Reason   string `json:"reason"`
		Revision string `json:"settings_revision"`
		Provider string `json:"provider"`
		Model    string `json:"configured_model"`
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
		return c.EmitContext(ctx, event, map[string]string{"reason": route.Reason, "settings_sha256": hashBytes([]byte(route.Revision)), "provider_sha256": hashBytes([]byte(route.Provider)), "model_sha256": hashBytes([]byte(route.Model))})
	}
	var row struct {
		Queue    int64            `json:"queue_us"`
		Stages   map[string]int64 `json:"stages_us"`
		Count    int              `json:"statements"`
		Time     int64            `json:"elapsed_us"`
		Join     int64            `json:"join_us"`
		Lexical  int64            `json:"lexical_us"`
		Promoted int              `json:"promoted"`
		Strict   int              `json:"strict"`
		Text     int              `json:"text"`
		Vector   int              `json:"vector"`
		Overlap  bool             `json:"overlap"`
	}
	if err := json.Unmarshal([]byte(line), &row); err != nil {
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
	if s.collect {
		if s.requests == nil {
			s.requests = map[string]string{}
			s.responses = map[string][]float32{}
		}
		switch direction {
		case "request":
			var r struct {
				Model      string
				Input      []string
				Dimensions int
			}
			if json.Unmarshal(body, &r) != nil || r.Model != "text-embedding-3-small" || r.Dimensions != 1536 || len(r.Input) != 1 || s.requests[id] != "" {
				return errors.New("unexpected retrieval request contract")
			}
			s.requests[id] = hashBytes([]byte(r.Input[0]))
		case "response":
			var r struct {
				Data []struct {
					Index     *int
					Embedding []float32
				}
			}
			if json.Unmarshal(body, &r) == nil && len(r.Data) > 0 {
				if len(r.Data) != 1 || r.Data[0].Index == nil || *r.Data[0].Index != 0 || len(r.Data[0].Embedding) != 1536 || s.responses[id] != nil {
					return errors.New("unexpected retrieval response contract")
				}
				s.responses[id] = r.Data[0].Embedding
			}
		}
	}
	var elapsed, status int64
	if raw := meta["elapsed_ms"]; raw != nil {
		if err := json.Unmarshal(raw, &elapsed); err != nil {
			return errors.New("invalid embedding duration")
		}
	}
	if raw := meta["status_code"]; raw != nil {
		if err := json.Unmarshal(raw, &status); err != nil {
			return errors.New("invalid embedding status")
		}
	}
	if direction == "response" {
		if s.counts == nil {
			s.counts = map[string]int64{}
		}
		s.counts["http_us"] += 1000 * elapsed
		s.counts["attempts"]++
	}
	return c.EmitContext(ctx, "retrieval_exchange", map[string]any{"exchange_sha256": hashBytes([]byte(id)), "body_sha256": hashBytes(body), "elapsed_ms": elapsed, "status": status, "response": direction == "response"})
}

func (s *searchLogs) freeze(m evalharness.Manifest, questions []evalharness.Question) error {
	expected := map[string]bool{}
	for _, q := range questions {
		expected[hashBytes([]byte(strings.TrimSpace(q.Query)))] = true
	}
	if len(s.responses) != len(questions) {
		return errors.New("missing successful embedding captures")
	}
	vectors := map[string][]float32{}
	for id, v := range s.responses {
		key := s.requests[id]
		if !expected[key] || len(v) != m.EmbeddingDimensions || (vectors[key] != nil && !slices.Equal(vectors[key], v)) {
			return errors.New("embedding does not match frozen question and contract")
		}
		norm := 0.0
		for _, x := range v {
			norm += float64(x) * float64(x)
		}
		if norm == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
			return errors.New("invalid frozen embedding")
		}
		vectors[key] = v
	}
	if len(vectors) != len(expected) || len(vectors) == 0 {
		return errors.New("incomplete per-question embedding capture")
	}
	if m.Pass != "b-live-1" {
		return nil
	}
	path := filepath.Join(filepath.Dir(m.OutputDir), "vectors.json")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(f).Encode(map[string]any{"run_id": m.RunID, "model": m.EmbeddingModel, "dimensions": m.EmbeddingDimensions, "seed": m.SeedImage, "source": m.SourceRevision, "registry": m.RegistryHash, "vectors": vectors})
	return errors.Join(err, f.Close())
}
