package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"strings"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
)

func ownedRuntimeContainer(ctx context.Context, runID string) (id string, running bool, err error) {
	container := os.Getenv("EVAL_SERVER_CONTAINER")
	if container != "densemem-eval-"+runID+"-server" {
		return "", false, errors.New("server log collection identity mismatch")
	}
	inspection := exec.CommandContext(ctx, "docker", "container", "inspect", "--format", `{{.Id}} {{.State.Running}} {{index .Config.Labels "io.dense-mem.eval.run"}}`, container)
	data, err := inspection.Output()
	fields := strings.Fields(string(data))
	if err != nil || len(fields) != 3 || fields[2] != runID || (fields[1] != "true" && fields[1] != "false") {
		return "", false, errors.New("server log ownership cannot be verified")
	}
	if id, err := hex.DecodeString(fields[0]); err != nil || len(id) != sha256.Size {
		return "", false, errors.New("server container ID is invalid")
	}
	return fields[0], fields[1] == "true", nil
}

func stopRuntime(ctx context.Context, runID string, cutoff bool) error {
	id, running, err := ownedRuntimeContainer(ctx, runID)
	if err != nil || !running {
		return err
	}
	if !cutoff {
		if err := exec.CommandContext(ctx, "docker", "container", "stop", "--signal=SIGTERM", "--timeout=60", id).Run(); err != nil {
			// The workflow can finish stopping this same container on a simultaneous parent signal.
			current, active, inspectErr := ownedRuntimeContainer(ctx, runID)
			if inspectErr != nil || current != id || active {
				return errors.Join(errors.New("owned evaluation server stop failed"), inspectErr)
			}
		}
	}
	// The workflow owns the immediate stop at cutoff. Wait for the same container's terminal state.
	if err := exec.CommandContext(ctx, "docker", "container", "wait", id).Run(); err != nil {
		return errors.New("owned evaluation server exit could not be confirmed")
	}
	return nil
}

type boundedRuntimeLog struct {
	writer   io.Writer
	left     int64
	exceeded bool
}

func (w *boundedRuntimeLog) Write(p []byte) (int, error) {
	if int64(len(p)) > w.left {
		w.exceeded = true
		return 0, errors.New("private evaluation console exceeds capture budget")
	}
	n, err := w.writer.Write(p)
	w.left -= int64(n)
	return n, err
}

func runtimeLogCommand(ctx context.Context, runID string, requireExited bool) (*exec.Cmd, error) {
	id, running, err := ownedRuntimeContainer(ctx, runID)
	if err != nil {
		return nil, err
	}
	if requireExited && running {
		return nil, errors.New("owned evaluation server is still running")
	}
	return exec.CommandContext(ctx, "docker", "container", "logs", id), nil
}

// The stopped Topic server can have several GiB of private logs. Stream
// them once without duplicating the entire capture on the runner's disk.
func preparationLogs(ctx context.Context, runID string, capture *evalharness.Capture, usage map[string]evalharness.UsageTotals) error {
	command, err := runtimeLogCommand(ctx, runID, true)
	if err != nil {
		return err
	}
	pipe, err := command.StdoutPipe()
	if err != nil {
		return err
	}
	command.Stderr = command.Stdout
	if err := command.Start(); err != nil {
		return err
	}
	readErr := readRuntimeLogs(ctx, pipe, capture, usage, true)
	// A rejected record may stop the reader before Docker finishes writing.
	_ = pipe.Close()
	if command.Wait() != nil {
		return errors.Join(readErr, errors.New("server log collection failed"))
	}
	return readErr
}

func runtimeLogs(ctx context.Context, runID string, capture *evalharness.Capture, usage map[string]evalharness.UsageTotals, requireUsage, requireExited bool) error {
	command, err := runtimeLogCommand(ctx, runID, requireExited)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp("", "evaluation-server-*.log")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	command.Stdout, command.Stderr = file, file
	err = command.Run()
	if err != nil {
		return errors.New("server log collection failed")
	}
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := logReader(ctx, file, capture, usage); err != nil {
		return err
	}
	if requireUsage && len(usage) == 0 {
		return errors.New("required runtime provider exchanges are missing")
	}
	return nil
}

func logFile(ctx context.Context, path string, capture *evalharness.Capture) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	return logReader(ctx, file, capture, map[string]evalharness.UsageTotals{})
}

func recallDiagnostic(message string) bool {
	switch message {
	case "recall_hop_assessment_attempt", "recall_hop_finished", "recall_hop_assessment", "recall_hop_search", "recall_hop_ranking", "recall_ranked_candidates", "recall_decision_order", "decision.task.started", "decision.task.completed", "decision.reranking.selected", "decision.exchange.payload":
		return true
	}
	return strings.HasPrefix(message, "structured_ai.")
}
func headingEvent(message string) bool {
	switch message {
	case "heading_pass_started", "heading_pass_completed", "heading_attempt",
		"heading_link_planned", "heading_link_excluded", "heading_publication",
		"heading_publication_committed", "recall_heading_candidate", "remember_heading_decision":
		return true
	}
	return false
}

// The console writes the top-level msg before its attributes. A damaged
// payload can make the rest of the record undecodable, even as raw JSON.
func isTopicFailurePayload(line string) bool {
	decoder := json.NewDecoder(strings.NewReader(line))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return false
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return false
		}
		if key == "msg" {
			var name string
			return decoder.Decode(&name) == nil && name == "topic_failure_payload"
		}
		var skip json.RawMessage
		if err := decoder.Decode(&skip); err != nil {
			return false
		}
	}
	return false
}

func logReader(ctx context.Context, reader io.Reader, capture *evalharness.Capture, usage map[string]evalharness.UsageTotals) error {
	return readRuntimeLogs(ctx, reader, capture, usage, false)
}

func readRuntimeLogs(ctx context.Context, reader io.Reader, capture *evalharness.Capture, usage map[string]evalharness.UsageTotals, requireStartup bool) error {
	var topics *evalharness.TopicReport
	if capture != nil {
		topics = capture.Topics
	}
	search, _ := ctx.Value(searchLogKey{}).(*searchLogs)
	timings := search
	if timings == nil {
		timings = &searchLogs{}
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	type captured struct {
		Count         int
		Seen          map[int]bool
		Parts         []string
		Hash          string
		Bytes         int
		OriginalBytes int
		First         evalharness.CaptureFailure
	}
	groups := map[string]*captured{}
	type exchange struct {
		dispatch    evalharness.Dispatch
		Correlation string
		Failed      bool
		Phase       string
		Request     bool
		Response    bool
		First       evalharness.CaptureFailure
		Usage       *struct {
			Input  *int64 `json:"prompt_tokens"`
			Output *int64 `json:"completion_tokens"`
			Total  *int64 `json:"total_tokens"`
		}
	}
	exchanges := map[string]*exchange{}
	var wireOrder []string
	decisions := map[string]evalharness.UsageTotals{}
	// Non-Recall Decisions can reuse operation and batch numbers. Retain every
	// completion, including identical retries, within its protected log stream.
	type decisionKey struct {
		operation, workload, exchange, correlation string
		batch, attempt                             int
	}
	type payloads struct {
		requests  []string
		responses []evalharness.Dispatch
		ambiguous bool
	}
	bodies := map[decisionKey]*payloads{}
	type decisionJoin struct {
		first                                   evalharness.CaptureFailure
		correlation, operation, workload, space string
		batch, attempt, lookup                  int
		request, response, completion           bool
	}
	joins := map[string]*decisionJoin{}
	finished := map[string]bool{}
	var payloadErr error
	reject := func(failure evalharness.CaptureFailure, reason, message string) {
		if payloadErr == nil {
			failure.Reason = reason
			capture.RecordRuntimeLogFailure(failure)
			payloadErr = fmt.Errorf("%s (%s at server log record %d)", message, reason, failure.Sequence)
		}
	}
	lineNumber := 0
	sawStartup := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !scanner.Scan() {
			break
		}
		lineNumber++
		line := scanner.Text()
		var record struct {
			Invocation     string                             `json:"invocation_id"`
			Assessment     string                             `json:"assessment_id"`
			BatchID        string                             `json:"batch_id"`
			Attempt        int                                `json:"attempt"`
			Level          string                             `json:"level"`
			Message        string                             `json:"msg"`
			Operation      string                             `json:"operation_id"`
			Exchange       string                             `json:"exchange_id"`
			Direction      string                             `json:"direction"`
			Correlation    string                             `json:"correlation_id"`
			ProtectedBytes *int                               `json:"protected_bytes"`
			TransportState string                             `json:"transport_capture_state"`
			Status         int                                `json:"status_code"`
			Chunk          *observability.DiagnosticBodyChunk `json:"payload_chunk"`
			CaptureState   string                             `json:"capture_state"`
		}
		failure := evalharness.CaptureFailure{Kind: "runtime_log", Sequence: lineNumber}
		if json.Unmarshal([]byte(line), &record) != nil {
			if isTopicFailurePayload(line) {
				reject(failure, "invalid_payload_chunk", "malformed Topic failure payload")
				continue
			}
			if search != nil && !search.answers {
				if err := search.diagnostic(ctx, capture, "unstructured", line); err != nil {
					return err
				}
				continue
			}
			if err := capture.EmitContext(ctx, "runtime_log", map[string]string{"line": line}); err != nil {
				return errors.Join(payloadErr, err)
			}
			continue
		}
		if record.Message == "running postgres migrations" {
			sawStartup = true
		}
		packed := record.Message == "topic_failure_payload"
		if packed && record.Chunk == nil {
			reject(failure, "invalid_payload_chunk", "missing Topic failure payload")
			continue
		}
		if capture != nil && capture.InitialRecalls != nil && record.Message == "recall_hop_finished" {
			var f struct {
				Recall    string `json:"recall_id"`
				Reason    string `json:"reason"`
				Operation string `json:"hop_operation"`
				Attempts  *int   `json:"attempted_lookups"`
			}
			if json.Unmarshal([]byte(line), &f) == nil && f.Attempts != nil && (f.Reason == "off" || f.Reason == "recall_hop_settings_unavailable" || f.Operation != "") {
				if h := capture.InitialRecalls[f.Recall]; h != nil {
					h.Finish(f.Reason == "off", *f.Attempts)
					stage := evalharness.StageObservation{Stage: "hop_finished", Reason: "other", Lookup: *f.Attempts}
					// Use the terminal reason, not the separate provider degradation code.
					switch f.Reason {
					case "off", "limit_one", "topic_only", "empty", "sufficient", "no_clue", "query_limit", "exclusion_limit", "exhausted", "no_progress", "stale_evidence":
						stage.Reason = f.Reason
					case "initial_degraded", "deadline", "assessment_unavailable", "search_degraded", "recall_hop_settings_unavailable":
						stage.Reason, stage.Failed = f.Reason, true
					}
					if f.Operation != "" {
						stage.Operation = hashBytes([]byte(f.Operation))
					}
					capture.RecordStage(timingCorrelation(record.Correlation), stage)
				}
			}
		}
		if record.Message == "recall_hop_assessment_attempt" {
			var hop struct {
				Route, Outcome  string
				Lookup, Attempt int
			}
			if err := json.Unmarshal([]byte(line), &hop); err != nil || (timings.decisionProvider == "configured" && hop.Route != "decision") || (timings.decisionProvider == "absent" && hop.Route != "generation") {
				return errors.New("observed hop route differs from requested Decision API setting")
			}
			if (hop.Route == "decision" || hop.Route == "generation") && record.Exchange != "" && record.Operation != "" {
				capture.RecordStage(timingCorrelation(record.Correlation), evalharness.StageObservation{Stage: "hop_assessment", Route: hop.Route, Attempt: hop.Attempt, Lookup: hop.Lookup, Exchange: hashBytes([]byte(record.Exchange)), Operation: hashBytes([]byte(record.Operation)), Failed: hop.Outcome != "validated"})
			}
		}
		wire := record.Message == "ai_exchange_payload"
		if wire {
			failure.Kind = "ai_exchange_payload"
			if exchange, err := uuid.Parse(record.Exchange); err == nil {
				failure.ExchangeID = exchange.String()
			}
		}
		decision := record.Message == "decision.exchange.completed" && timings.answers
		var join *decisionJoin
		if timings.answers && record.Exchange != "" && (decision || record.Message == "decision.exchange.payload") && record.CaptureState != "unavailable" {
			var a decisionAttempt
			if json.Unmarshal([]byte(line), &a) != nil {
				reject(failure, "invalid_decision_identity", "invalid Decision exchange")
				continue
			}
			if a.Workload == "recall_reranking" || a.Workload == "recall_evidence_assessment" {
				join = joins[record.Exchange]
				if join == nil {
					join = &decisionJoin{first: failure, correlation: record.Correlation, operation: record.Operation, workload: a.Workload, batch: a.Batch, attempt: a.Attempt, lookup: a.Lookup, space: a.Space}
					joins[record.Exchange] = join
				} else if join.correlation != record.Correlation || join.operation != record.Operation || join.workload != a.Workload || join.batch != a.Batch || join.attempt != a.Attempt || join.lookup != a.Lookup || join.space != a.Space {
					reject(failure, "decision_identity_mismatch", "mismatched Decision exchange")
					continue
				}
				if decision {
					if join.completion {
						reject(failure, "duplicate_decision_completion", "duplicate Decision completion")
						continue
					}
					join.completion = true
				}
			}
		}
		if decision {
			var attempt decisionAttempt
			if json.Unmarshal([]byte(line), &attempt) != nil || attempt.Diagnostics == nil || attempt.Workload == "" {
				reject(failure, "invalid_decision_completion", "runtime Decision completion is malformed")
				continue
			}
			if err := capture.EmitContext(ctx, "runtime_log", map[string]string{"line": line}); err != nil {
				return errors.Join(payloadErr, err)
			}
			if attempt.Diagnostics.HTTPMS == nil && attempt.CaptureReason == "not_admitted" && record.CaptureState == "unavailable" {
				continue
			}
			attempt.record(decisions)
			if topics != nil {
				key := decisionKey{record.Operation, attempt.Workload, record.Exchange, record.Correlation, attempt.Batch, attempt.Attempt}
				d := evalharness.Dispatch{}
				// A failed admission may still log both bodies. Consume them
				// before deciding whether a physical request took place.
				if q := bodies[key]; q != nil {
					if len(q.responses) > 0 {
						d = q.responses[0]
						q.responses = q.responses[1:]
					} else {
						d.Ambiguous = true
					}
					if len(q.requests) > 0 {
						d.RequestHash = q.requests[0]
						q.requests = q.requests[1:]
					} else {
						d.Ambiguous = true
					}
					d.Ambiguous = d.Ambiguous || q.ambiguous
					if len(q.requests)+len(q.responses) == 0 {
						delete(bodies, key)
					}
				} else {
					d.Ambiguous = true
				}
				if attempt.Diagnostics.HTTPMS != nil {
					if d.Ambiguous {
						d.CostUSD, d.Cached, d.Input, d.Output, d.Total = nil, nil, nil, nil, nil
					}
					if d.Input == nil && d.Output == nil && attempt.Usage != nil {
						d.Input = new(int64(attempt.Usage.InputTokens))
						d.Output = new(int64(attempt.Usage.OutputTokens))
					}
					d.Batch, d.Operation, d.Correlation = record.BatchID, record.Operation, record.Correlation
					d.Exchange, d.Invocation, d.Attempt = record.Exchange, record.Invocation, attempt.Attempt
					d.Stage = decisionStage(attempt.Workload)
					d.Continuation = attempt.Batch > 1
					if !d.Continuation {
						d.Participants = attempt.Groups
					}
					d.Failed = attempt.Status < 200 || attempt.Status >= 300 || attempt.Reason != ""
					d.Timeout = timeoutStatus(attempt.Status) || attempt.Reason == "deadline"
					d.Regenerated = attempt.Attempt > 1 && !topics.Background(d.Batch, d.Operation)
					topics.Observe(d)
				}
			}
			if attempt.Workload == "recall_reranking" || attempt.Workload == "recall_evidence_assessment" {
				stage := evalharness.StageObservation{Lookup: attempt.Lookup, Stage: attempt.Workload, Route: "decision", Batch: attempt.Batch, Attempt: attempt.Attempt, Failed: attempt.Status < 200 || attempt.Status >= 300 || attempt.Reason != "" || record.Level == "ERROR"}
				if attempt.Space != "" {
					stage.Space = hashBytes([]byte(attempt.Space))
				}
				if record.Exchange == "" {
					stage.Reason = "exchange_unavailable"
				}
				if stage.Failed {
					stage.Reason = "provider_failure"
					switch attempt.Reason {
					case "malformed_response", "deadline", "canceled", "not_admitted":
						stage.Reason = attempt.Reason
					}
				}
				if ms := attempt.Diagnostics.HTTPMS; ms != nil && *ms >= 0 && *ms <= 86400000 {
					stage.ElapsedUS = new(*ms * 1000)
				}
				if record.Operation != "" {
					stage.Operation = hashBytes([]byte(record.Operation))
				}
				if record.Exchange != "" {
					stage.Exchange = hashBytes([]byte(record.Exchange))
				}
				if attempt.Usage != nil {
					stage.Input = &attempt.Usage.InputTokens
					stage.Output = &attempt.Usage.OutputTokens
				}
				capture.RecordStage(timingCorrelation(record.Correlation), stage)
			}
		}
		if record.CaptureState == "unavailable" || record.CaptureState == "formatting_failed" || record.CaptureState == "interrupted" {
			reject(failure, "runtime_"+record.CaptureState, "required runtime payload capture is incomplete")
			continue
		}
		chunk := record.Chunk
		if chunk != nil && chunk.State != "captured" {
			reason := observability.CredentialProtectionUnavailableReason(chunk.Reason)
			code := reason.Code()
			if code == "available" || code == "unknown" {
				code = "runtime_payload_unavailable"
			} else {
				failure.Protection = reason.CaptureReason(modelprovider.MaxProviderDiagnosticBodyBytes)
			}
			failure.Bytes = chunk.OriginalBytes
			reject(failure, code, "required runtime payload capture is unavailable")
			continue
		}
		if record.TransportState == "interrupted" || record.TransportState == "unavailable" {
			reject(failure, "runtime_transport_"+record.TransportState, "required runtime payload capture is unavailable or interrupted")
			continue
		}
		if timings.replay != nil && (record.Message == "recall_decision_order" || record.Message == "recall_selected" || record.Message == "recall_ranking") {
			if err := timings.replay.observe(record.Message, []byte(line), nil); err != nil {
				reject(failure, err.Error(), "invalid replay request")
				continue
			}
		}
		if err := timings.timing(ctx, capture, record.Message, line); err != nil {
			return err
		}
		if search != nil && !search.answers {
			switch level := strings.ToUpper(record.Level); level {
			case "WARN", "ERROR", "FATAL":
				if err := search.diagnostic(ctx, capture, level, line); err != nil {
					return err
				}
			}
		} else if !decision {
			switch strings.ToUpper(record.Level) {
			case "INFO", "DEBUG":
				if chunk == nil && (record.Message == "topic_seed_generation_rate" || headingEvent(record.Message) || timings.answers && recallDiagnostic(record.Message)) {
					if err := capture.EmitContext(ctx, "runtime_log", map[string]string{"line": line}); err != nil {
						return errors.Join(payloadErr, err)
					}
				}
			case "WARN", "ERROR", "FATAL":
				if err := capture.EmitContext(ctx, "runtime_log", map[string]string{"line": line}); err != nil {
					return errors.Join(payloadErr, err)
				}
			}
		}
		if chunk == nil {
			continue
		}
		if chunk.Count < 1 || chunk.Count > modelprovider.MaxProviderDiagnosticBodyBytes/1024+1 {
			reject(failure, "chunk_count_exceeded", "runtime payload chunk count exceeds capture bounds")
			continue
		}
		var identity map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &identity); err != nil {
			reject(failure, "invalid_chunk_identity", "runtime payload identity is malformed")
			continue
		}
		limit := 2048
		if packed {
			// Maintenance packs already protected bytes. Index zero and an
			// empty body are valid, but their fields must still be present.
			var required struct {
				Index         *int    `json:"index"`
				Body          *string `json:"body"`
				OriginalBytes *int    `json:"original_bytes"`
			}
			if json.Unmarshal(identity["payload_chunk"], &required) != nil || required.Index == nil || required.Body == nil || required.OriginalBytes == nil || chunk.OriginalBytes < 0 {
				reject(failure, "invalid_payload_chunk", "incomplete Topic failure payload")
				continue
			}
			limit = observability.MaxOperationMetadataBytes
		}
		for _, key := range []string{"time", "level", "payload_chunk"} {
			delete(identity, key)
		}
		encoded, err := json.Marshal(identity)
		if err != nil {
			return err
		}
		key := hashBytes(encoded) + ":" + chunk.SHA256
		if record.Exchange != "" && finished[key] {
			reject(failure, "duplicate_chunk", "runtime payload chunk duplicated")
			continue
		}
		group := groups[key]
		if group == nil {
			group = &captured{Count: chunk.Count, Seen: map[int]bool{}, Parts: make([]string, chunk.Count), Hash: chunk.SHA256, OriginalBytes: chunk.OriginalBytes, First: failure}
			groups[key] = group
		}
		if packed && chunk.OriginalBytes != group.OriginalBytes {
			reject(failure, "chunk_length_mismatch", "inconsistent Topic failure payload lengths")
			continue
		}
		if len(chunk.Body) > limit || chunk.Count != group.Count || chunk.Index < 0 || chunk.Index >= chunk.Count || group.Seen[chunk.Index] {
			reject(failure, "inconsistent_chunks", "runtime payload chunks are inconsistent")
			continue
		}
		if group.Bytes+len(chunk.Body) > modelprovider.MaxProviderDiagnosticBodyBytes {
			reject(failure, "body_bytes_exceeded", "runtime payload exceeds capture bounds")
			delete(groups, key)
			continue
		}
		group.Bytes += len(chunk.Body)
		group.Seen[chunk.Index] = true
		group.Parts[chunk.Index] = chunk.Body
		if len(group.Seen) == group.Count {
			body := []byte(strings.Join(group.Parts, ""))
			if (record.ProtectedBytes != nil && *record.ProtectedBytes != len(body)) || (packed && group.OriginalBytes != len(body)) {
				reject(failure, "chunk_length_mismatch", "runtime payload length mismatch")
				delete(groups, key)
				continue
			}
			if hashBytes(body) != group.Hash {
				reject(failure, "chunk_hash_mismatch", "runtime payload hash mismatch")
				delete(groups, key)
				continue
			}
			delete(groups, key)
			if join != nil {
				switch {
				case record.Direction == "request" && !join.request:
					join.request = true
				case record.Direction == "response" && !join.response:
					join.response = true
				default:
					reject(failure, "duplicate_exchange_direction", "invalid Decision direction")
					continue
				}
				finished[key] = true
			}
			if !wire {
				if topics != nil {
					if record.Message == "decision.exchange.payload" {
						var a decisionAttempt
						if err := json.Unmarshal([]byte(line), &a); err != nil {
							return err
						}
						key := decisionKey{record.Operation, a.Workload, record.Exchange, record.Correlation, a.Batch, a.Attempt}
						q := bodies[key]
						if q == nil {
							q = &payloads{}
							bodies[key] = q
						}
						switch record.Direction {
						case "request":
							q.requests = append(q.requests, hashBytes(body))
						case "response":
							q.responses = append(q.responses, reportedUsage(body))
						}
						if len(q.requests) > 1 || len(q.responses) > 1 {
							q.ambiguous = true
						}
					}
					if record.Message == "recall_ranked_candidates" {
						topics.ObserveRanking(record.Correlation, body)
					}
					if topics.Background(record.BatchID, record.Operation) && record.Message == "decision.exchange.payload" {
						continue
					}
				}
				// Forward only complete, verified payloads to the protected answer log.
				if search == nil || search.answers {
					if timings.answers && recallDiagnostic(record.Message) {
						if err := capture.EmitContext(ctx, "runtime_recall", map[string]any{"identity": identity, "body": string(body)}); err != nil {
							return errors.Join(payloadErr, err)
						}
					}
					switch record.Message {
					case "heading_source", "heading_embedding_inputs", "heading_request", "heading_response", "remember_heading_request", "remember_heading_response":
						if err := capture.EmitContext(ctx, "runtime_heading", map[string]any{"identity": identity, "body": string(body)}); err != nil {
							return errors.Join(payloadErr, err)
						}
					}
				}
				if capture != nil && capture.InitialRecalls != nil && capture.ExpansionEnabled == nil && record.Message == "recall_ranked_candidates" {
					var packet struct {
						TextRun          bool
						ExpansionEnabled *bool
					}
					if json.Unmarshal(body, &packet) == nil && packet.TextRun {
						capture.ExpansionEnabled = packet.ExpansionEnabled
					}
				}
				if capture != nil && capture.InitialRecalls != nil && record.Message == "recall_hop_ranking" {
					measureInitialLookup(capture, body)
				}
				if timings.replay != nil && record.Message == "recall_ranked_candidates" {
					if err := timings.replay.observe(record.Message, []byte(line), body); err != nil {
						reject(failure, err.Error(), "invalid replay packet")
					}
				}
				continue
			}
			if record.Exchange == "" {
				reject(failure, "missing_exchange_id", "runtime provider exchange identity is missing")
				continue
			}
			kind := "runtime_wire_exchange"
			if record.Direction == "transport_error" {
				kind = "runtime_transport_failure"
			}
			if search != nil && !search.answers {
				if err := search.exchange(ctx, capture, record.Exchange, record.Direction, identity, body); err != nil {
					return err
				}
			} else if !topics.Background(record.BatchID, record.Operation) {
				if err := capture.EmitContext(ctx, kind, map[string]any{"identity": identity, "body": string(body)}); err != nil {
					return errors.Join(payloadErr, err)
				}
			}
			item := exchanges[record.Exchange]
			if item == nil {
				item = &exchange{First: failure, Correlation: record.Correlation}
				exchanges[record.Exchange] = item
				wireOrder = append(wireOrder, record.Exchange)
			}
			if item.Correlation != record.Correlation {
				reject(failure, "exchange_identity_mismatch", "mismatched exchange correlation")
				continue
			}
			if (record.Direction == "request" && item.Request) || (record.Direction == "response" && item.Response) {
				reject(failure, "duplicate_exchange_direction", "runtime exchange direction duplicated")
				continue
			}
			if record.Direction == "transport_error" {
				item.Failed = true
				if topics != nil {
					reason := strings.ToLower(string(body))
					item.dispatch.Timeout = item.dispatch.Timeout || strings.Contains(reason, "deadline exceeded") ||
						strings.Contains(reason, "client.timeout") || strings.Contains(reason, "i/o timeout") ||
						strings.Contains(reason, "timeout awaiting response headers")
				}
			}
			if record.Direction == "request" {
				item.Request = true
				item.dispatch.Operation, item.dispatch.Batch = record.Operation, record.BatchID
				item.dispatch.Attempt, item.dispatch.Assessment = record.Attempt, record.Assessment
				item.dispatch.Invocation, item.dispatch.Exchange = record.Invocation, record.Exchange
				if topics != nil {
					item.dispatch.RequestHash = hashBytes(body)
				}
				item.dispatch.Regenerated = record.Attempt > 1 && !topics.Background(record.BatchID, record.Operation)
				var request struct {
					Input json.RawMessage `json:"input"`
					Text  struct {
						Format struct {
							Name string `json:"name"`
						} `json:"format"`
					} `json:"text"`
					Format struct {
						Schema struct {
							Name string `json:"name"`
						} `json:"json_schema"`
					} `json:"response_format"`
				}
				if json.Unmarshal(body, &request) == nil {
					name := request.Format.Schema.Name
					if name == "" {
						name = request.Text.Format.Name
					}
					if topics != nil {
						item.dispatch.Participants = 1
						if len(request.Input) > 0 && request.Input[0] == '[' {
							var inputs []json.RawMessage
							if json.Unmarshal(request.Input, &inputs) == nil {
								item.dispatch.Participants = int64(len(inputs))
							}
						}
					}
					switch name {
					case "topic_assignment_v1":
						if topics != nil {
							item.Phase = "foreground_assignment"
						} else {
							item.Phase = "other"
						}
					case "remember_heading_v1", "remember_heading_v2":
						item.Phase = "heading_assessment"
					case "dense_mem_semantic_partition_response":
						item.Phase = "intake_partition"
					case "dense_mem_evidence_assessment_response":
						item.Phase = "intake_assessment"
					case "recall_evidence_assessment":
						item.Phase = "recall_assessment"
					case "ontology_evidence_organization_v3", "ontology_evidence_organization_v4":
						item.Phase = "ontology"
					default:
						if record.Operation == "heading_embedding" {
							item.Phase = "heading_embedding"
						} else if request.Input != nil {
							item.Phase = "embedding"
						} else {
							item.Phase = "other"
						}
					}
				}
			}
			if record.Direction == "response" {
				item.Response = true
				if topics != nil {
					u := reportedUsage(body)
					item.dispatch.Input, item.dispatch.Output, item.dispatch.Total, item.dispatch.Cached = u.Input, u.Output, u.Total, u.Cached
					item.dispatch.CostUSD = u.CostUSD
					item.dispatch.Timeout = item.dispatch.Timeout || timeoutStatus(record.Status)
					item.dispatch.UnknownTimeout = record.TransportState == "no_response"
				}
				item.Failed = item.Failed || record.Status < 200 || record.Status >= 300 || record.TransportState == "no_response"
				var response struct {
					Usage *struct {
						Input  *int64 `json:"prompt_tokens"`
						Output *int64 `json:"completion_tokens"`
						Total  *int64 `json:"total_tokens"`
					} `json:"usage"`
				}
				if json.Unmarshal(body, &response) == nil {
					item.Usage = response.Usage
				}
			}
			finished[key] = true
		}
	}
	if err := scanner.Err(); err != nil {
		return errors.Join(payloadErr, errors.New("runtime log line exceeded capture bounds or read failed"))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if payloadErr != nil {
		return payloadErr
	}
	// Setup already observed this marker before any provider work. A
	// rotated suffix can still contain perfectly paired exchanges.
	if requireStartup && !sawStartup {
		return errors.New("missing Topic server startup log, check Docker log retention and free space")
	}
	var incomplete evalharness.CaptureFailure
	for _, group := range groups {
		if incomplete.Sequence == 0 || group.First.Sequence < incomplete.Sequence {
			incomplete = group.First
		}
	}
	if incomplete.Sequence != 0 {
		reject(incomplete, "missing_chunks", "runtime payload chunks are incomplete")
		return payloadErr
	}
	for _, j := range joins {
		if (!j.request || !j.response || !j.completion) && (incomplete.Sequence == 0 || j.first.Sequence < incomplete.Sequence) {
			incomplete = j.first
		}
	}
	for _, item := range exchanges {
		if (!item.Request || !item.Response) && (incomplete.Sequence == 0 || item.First.Sequence < incomplete.Sequence) {
			incomplete = item.First
		}
	}
	if incomplete.Sequence != 0 {
		reject(incomplete, "incomplete_exchange", "runtime provider exchange is incomplete")
		return payloadErr
	}
	maps.Copy(usage, decisions)
	for key, q := range bodies {
		topics.UnmatchedPayloads(key.operation, int64(max(len(q.requests), len(q.responses))))
	}
	type embeddingKey struct{ correlation, invocation, stage, hash string }
	failedEmbeddings := map[embeddingKey]bool{}
	for _, id := range wireOrder {
		item := exchanges[id]
		if timings.answers && (item.Phase == "embedding" || item.Phase == "recall_assessment") {
			stage := evalharness.StageObservation{Stage: item.Phase, Exchange: hashBytes([]byte(id)), Failed: item.Failed}
			if item.Usage != nil {
				if n := item.Usage.Input; n != nil && *n >= 0 {
					stage.Input = new(int(*n))
				}
				if n := item.Usage.Output; n != nil && *n >= 0 {
					stage.Output = new(int(*n))
				}
			}
			capture.RecordStage(timingCorrelation(item.Correlation), stage)
		}
		if item.Phase == "" {
			item.Phase = "other"
		}
		item.dispatch.Stage, item.dispatch.Correlation, item.dispatch.Failed = item.Phase, item.Correlation, item.Failed
		if topics != nil && (item.Phase == "embedding" || item.Phase == "heading_embedding") && !topics.Background(item.dispatch.Batch, item.dispatch.Operation) {
			key := embeddingKey{item.Correlation, item.dispatch.Invocation, item.Phase, item.dispatch.RequestHash}
			if key.correlation != "" || key.invocation != "" {
				item.dispatch.Retry = failedEmbeddings[key]
				failedEmbeddings[key] = item.Failed
			}
			if err := capture.EmitContext(ctx, "topic_embedding_dispatch", map[string]any{
				"stage": item.Phase, "correlation_id": item.Correlation, "invocation_id": item.dispatch.Invocation,
				"exchange_id": id, "retry": item.dispatch.Retry, "failed": item.Failed, "missing_usage": item.Usage == nil,
				"items": item.dispatch.Participants, "timeout": item.dispatch.Timeout,
			}); err != nil {
				return err
			}
		}
		topics.Observe(item.dispatch)
		total := usage[item.Phase]
		total.Attempts++
		if item.Usage == nil {
			total.Unavailable++
		} else {
			measured := item.Usage
			if measured.Input != nil {
				total.Input += *measured.Input
			}
			if measured.Output != nil {
				total.Output += *measured.Output
			}
			if measured.Total != nil {
				total.Total += *measured.Total
			}
			if measured.Input == nil || measured.Output == nil || measured.Total == nil || *measured.Input+*measured.Output != *measured.Total {
				total.Partial++
			} else {
				total.Available++
			}
		}
		usage[item.Phase] = total
	}
	return timings.joinTimings(ctx, capture)
}

type decisionAttempt struct {
	Groups  int64  `json:"group_count"`
	Lookup  int    `json:"lookup"`
	Space   string `json:"space_id"`
	Status  int    `json:"status"`
	Reason  string `json:"reason_code"`
	Batch   int    `json:"batch"`
	Attempt int    `json:"attempt"`

	Workload      string                         `json:"workload"`
	CaptureReason string                         `json:"capture_reason"`
	Diagnostics   *modelprovider.CallDiagnostics `json:"diagnostics"`
	Usage         *modelprovider.DecisionUsage   `json:"usage"`
}

// Decisions bypass the generic diagnostic transport. Only a dispatched batch has HTTP timing, including on transport failure.
func (a decisionAttempt) record(totals map[string]evalharness.UsageTotals) {
	if a.Diagnostics.HTTPMS == nil {
		return
	}
	total := totals[a.Workload]
	total.Attempts++
	if a.Usage == nil {
		total.Unavailable++
	} else {
		total.Available++
		total.Input += int64(a.Usage.InputTokens)
		total.Output += int64(a.Usage.OutputTokens)
		total.Total = total.Input + total.Output
	}
	totals[a.Workload] = total
}

func hashBytes(data []byte) string { hash := sha256.Sum256(data); return hex.EncodeToString(hash[:]) }

type hopItem struct {
	ID   string `json:"evidence_id"`
	Rank int    `json:"rank"`
}

type hopRank struct {
	Items   []hopItem      `json:"items"`
	Version int            `json:"version"`
	Recall  string         `json:"recall_id"`
	Phase   string         `json:"phase"`
	Lookup  *int           `json:"lookup"`
	Spaces  []hopRankSpace `json:"spaces"`
}

type hopRankSpace struct {
	Lookups []hopRankLookup `json:"lookups"`
}

type hopRankLookup struct {
	Lookup   *int      `json:"lookup"`
	Eligible []hopItem `json:"eligible_ranks"`
}

// Only the new lookup's eligible ranks belong to this measurement. Items
// contains the fused result, which can include hits from earlier lookups.
func measureInitialLookup(c *evalharness.Capture, body []byte) {
	var r hopRank
	if json.Unmarshal(body, &r) != nil || r.Version != 1 || (r.Phase != "lookup" && r.Phase != "final") || r.Lookup == nil {
		return
	}
	h := c.InitialRecalls[r.Recall]
	if h == nil {
		return
	}
	if r.Phase == "final" {
		if r.Items == nil || len(r.Spaces) == 0 {
			return
		}
		var union, returned []string
		for _, space := range r.Spaces {
			for _, lookup := range space.Lookups {
				if lookup.Lookup == nil || lookup.Eligible == nil {
					return
				}
				for _, hit := range lookup.Eligible {
					if hit.Rank < 1 {
						return
					}
					union = append(union, hit.ID)
				}
			}
		}
		for _, hit := range r.Items {
			if hit.Rank != len(returned)+1 {
				return
			}
			returned = append(returned, hit.ID)
		}
		h.MeasureUnion(union, returned, c.HopEvidence)
		return
	}
	var ranks map[int]string
	for _, space := range r.Spaces {
		for _, l := range space.Lookups {
			if l.Lookup == nil || *l.Lookup != *r.Lookup {
				continue
			}
			if ranks != nil || l.Eligible == nil {
				return
			}
			ranks = make(map[int]string)
			for _, item := range l.Eligible {
				if item.ID == "" || ranks[item.Rank] != "" {
					return
				}
				ranks[item.Rank] = item.ID
			}
		}
	}
	h.Measure(*r.Lookup, ranks, c.HopEvidence)
}
