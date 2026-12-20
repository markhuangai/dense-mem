package main

import (
	"encoding/json"
	"io"
	"os"
	"syscall"
	"time"
)

type evaluationPipe struct{ file *os.File }

func (p evaluationPipe) Write(data []byte) (int, error) {
	if err := p.file.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return 0, err
	}
	return p.file.Write(data)
}

func evaluationConsole() (io.Writer, func(), error) {
	trial := os.Getenv("EVAL_RECALL_TRIAL")
	if trial == "hop" || trial == "rerank" {
		// The launcher reserves descriptor 3 for structured output and isolates panic and subprocess text.
		file, err := os.OpenFile("/proc/self/fd/3", os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return nil, func() {}, err
		}
		return trialConsole{evaluationPipe{file}}, func() { _ = file.Close() }, nil
	}
	info, err := os.Stdout.Stat()
	if err != nil {
		return nil, func() {}, err
	}
	if info.Mode()&os.ModeNamedPipe == 0 {
		return os.Stdout, func() {}, nil
	}
	// Reopen the pipe to make writes pollable without changing the parent's descriptor flags.
	file, err := os.OpenFile("/proc/self/fd/1", os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, func() {}, err
	}
	return evaluationPipe{file}, func() { _ = file.Close() }, nil
}

// Both JSON loggers supply one credential-protected record per write. Only
// measurement fields may leave the runner, even when a provider returns JSON.
type trialConsole struct{ dst io.Writer }

func (c trialConsole) Write(data []byte) (int, error) {
	var record map[string]any
	if err := json.Unmarshal(data, &record); err != nil {
		return 0, err
	}
	out := make(map[string]any)
	for _, key := range []string{"time", "level", "msg", "run_id", "dataset", "sequence", "kind", "question_id", "policy", "reader_policy", "recall_trial", "phase", "check", "protection"} {
		switch v := record[key].(type) {
		case string:
			if len(v) <= 128 {
				out[key] = v
			}
		case float64:
			out[key] = v
		}
	}
	if record["msg"] == "eval_capture_unavailable" || record["msg"] == "eval_rerank_rejected" {
		if reason, ok := record["reason"].(string); ok && len(reason) <= 128 {
			out["reason"] = reason
		}
	}
	measurements(out, record)
	if failure, ok := record["capture_failure"].(map[string]any); ok {
		safe := make(map[string]any)
		for _, key := range []string{"kind", "reason", "check"} {
			if value, ok := failure[key].(string); ok && len(value) <= 128 {
				safe[key] = value
			}
		}
		measurements(safe, failure)
		out["capture_failure"] = safe
	}
	if payload, ok := record["payload"].(map[string]any); ok {
		fields := make(map[string]any)
		measurements(fields, payload)
		for _, k := range []string{"question_id", "condition", "policy", "stage", "unit", "interrupted_stage", "hint_source"} {
			if v, ok := payload[k].(string); ok && len(v) <= 128 {
				fields[k] = v
			}
		}
		switch record["kind"] {
		case "answer_transport_retry":
			fields["reason"], _ = payload["reason"].(string)
		case "eval_rerank_summary":
			for _, key := range []string{"unavailable_reasons", "dispositions"} {
				counts, _ := payload[key].(map[string]any)
				safe := make(map[string]float64)
				for name, v := range counts {
					if count, ok := v.(float64); ok {
						safe[name] = count
					}
				}
				fields[key] = safe
			}
		}
		for _, k := range []string{"identity", "timing", "call", "attempt"} {
			if obj, ok := payload[k].(map[string]any); ok {
				selected := make(map[string]any)
				measurements(selected, obj)
				if len(selected) > 0 {
					fields[k] = selected
				}
			}
		}
		out["payload"] = fields
	}
	if chunk, ok := record["payload_chunk"].(map[string]any); ok {
		if chunk["index"] != float64(0) {
			return len(data), nil
		}
		out["protected_bytes"] = chunk["original_bytes"]
		out["chunks"] = chunk["count"]
	}
	line, err := json.Marshal(out)
	if err != nil {
		return 0, err
	}
	n, err := c.dst.Write(append(line, '\n'))
	if err != nil {
		return 0, err
	}
	if n != len(line)+1 {
		return 0, io.ErrShortWrite
	}
	return len(data), nil
}

func measurements(out, fields map[string]any) {
	for k, v := range fields {
		switch v.(type) {
		case bool, float64:
		default:
			continue
		}
		switch k {
		case "sequence", "total", "completed", "remaining", "failed", "completed_answers", "expected_answers", "complete", "capture_complete", "model_verified_before_cutoff", "answer_workers", "questions", "failed_questions", "unavailable_questions", "partial_proof_questions", "corpus_rows", "bytes", "server_record",
			"attempt", "turn", "number", "call_index", "regeneration", "input_tokens", "output_tokens", "total_tokens", "http_status", "status_code", "network_failure", "retrying", "retry_limit", "retries_remaining", "ignored_header", "elapsed_ms", "wait_ms", "actual_wait_ms", "slot_ms", "timer_ms", "admission_ms", "overhead_ms", "headers_ms", "http_ms", "body_ms",
			"successful", "client_us", "server_us", "sql_only_us", "provider_only_us", "overlap_us", "application_us", "queue_us", "backoff_us", "residual_us", "statements", "provider_attempts", "embedding_http_us", "assessment_http_us", "rerank_http_us", "reader_http_us", "reader_queue_us", "reader_backoff_us", "reader_retries", "reader_timeouts":
			out[k] = v
		}
	}
}
