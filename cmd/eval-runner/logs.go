package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	w "github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"io"
	"os"
	"os/exec"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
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

const maxHopRuntimeLogBytes = 2 << 30

type boundedRuntimeLog struct {
	writer   io.Writer
	left     int64
	exceeded bool
}

func (w *boundedRuntimeLog) Write(p []byte) (int, error) {
	if int64(len(p)) > w.left {
		w.exceeded = true
		return 0, errors.New("owned hop runtime log exceeds capture budget")
	}
	n, err := w.writer.Write(p)
	w.left -= int64(n)
	return n, err
}

func runtimeLogs(ctx context.Context, runID string, capture *evalharness.Capture, usage map[string]evalharness.UsageTotals, requireUsage, requireExited bool) error {
	id, running, err := ownedRuntimeContainer(ctx, runID)
	if err != nil {
		return err
	}
	if requireExited && running {
		return errors.New("owned evaluation server is still running")
	}
	file, err := os.CreateTemp("", "evaluation-server-*.log")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	command := exec.CommandContext(ctx, "docker", "container", "logs", id)
	var output io.Writer = file
	if search, _ := ctx.Value(searchLogKey{}).(*searchLogs); search != nil && (search.hop || search.rerank) {
		output = &boundedRuntimeLog{writer: file, left: maxHopRuntimeLogBytes}
	}
	command.Stdout, command.Stderr = output, output
	err = command.Run()
	if bounded, ok := output.(*boundedRuntimeLog); ok && bounded.exceeded {
		capture.RecordRuntimeLogFailure(evalharness.CaptureFailure{Kind: "hop_runtime_log", Reason: "log_bytes_exceeded"})
		return errors.New("owned hop runtime log exceeds capture budget")
	}
	if err != nil {
		return errors.New("server log collection failed")
	}
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := logReader(ctx, file, capture, usage); err != nil {
		return err
	}
	timings, _ := ctx.Value(searchLogKey{}).(*searchLogs)
	if requireUsage && len(usage) == 0 && (timings == nil || !timings.privateRerankTransportAvailable()) {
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

func logReader(ctx context.Context, reader io.Reader, capture *evalharness.Capture, usage map[string]evalharness.UsageTotals) (captureErr error) {
	search, _ := ctx.Value(searchLogKey{}).(*searchLogs)
	timings := search
	if timings == nil {
		timings = &searchLogs{}
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	type captured struct {
		OriginalBytes               int
		Count                       int
		Seen                        map[int]bool
		Parts                       []string
		Hash                        string
		Bytes                       int
		First                       evalharness.CaptureFailure
		WireCorrelation             string
		WireExchange, WireDirection string
	}
	groups := map[string]*captured{}
	wireHeaders := map[string]*rerankWireHeader{}
	var rerankGaps map[string]rerankWireLoss
	var embeddingClocks map[string]rerankEmbeddingClock
	var chunkBytes, repairBytes int
	type exchange struct {
		Phase    string
		Request  bool
		Response bool
		First    evalharness.CaptureFailure
		Choice   hopWireReply
		terminal bool
		Usage    *struct {
			Input  *int64 `json:"prompt_tokens"`
			Output *int64 `json:"completion_tokens"`
			Total  *int64 `json:"total_tokens"`
		}
	}
	exchanges := map[string]*exchange{}
	discardRepair := func(e *exchange) {
		repairBytes -= len(e.Choice.repairText)
		e.Choice.repairText = ""
	}
	clockCustodyChecked, clockCustodyFailed := false, false
	decisionCustodyFailed := func() bool {
		return timings.replay != nil && timings.replay.rerank != nil && timings.replay.rerank.custodyFailed
	}
	checkClockCustody := func() error {
		clockCustodyChecked = true
		if err := timings.checkRerankTransportCustody(wireHeaders); err != nil {
			clockCustodyFailed = true
			timings.preserved = nil
			if timings.replay != nil && timings.replay.rerank != nil {
				err = errors.Join(err, timings.replay.rerank.failExchangeCustody())
			}
			capture.RecordRuntimeLogFailure(evalharness.CaptureFailure{Kind: "eval_call_timing", Reason: "ambiguous_decision_clock_custody"})
			return err
		}
		return nil
	}
	badWireCalls := map[string]bool{}
	if timings.hop || timings.rerank {
		defer func() {
			if timings.rerank {
				// A separate capture failure must not bypass a positive
				// clock conflict already observed in exact envelopes.
				if !clockCustodyChecked && !decisionCustodyFailed() {
					captureErr = errors.Join(captureErr, checkClockCustody())
				}
				for _, p := range timings.calls {
					if p != nil {
						p.rerankClock = nil
					}
				}
				if clockCustodyFailed || decisionCustodyFailed() {
					return
				}
			}
			for _, g := range groups {
				if g.WireCorrelation != "" {
					badWireCalls[g.WireCorrelation] = true
				}
			}
			// A valid interval alone cannot attest a partially captured HTTP attempt.
			for id, call := range timings.wires {
				e := exchanges[id]
				if badWireCalls[call] || e == nil || !e.Request || !e.Response {
					delete(timings.wires, id)
				}
			}
			captureErr = errors.Join(captureErr, timings.joinTimings(ctx, capture))
		}()
	}
	finished := map[string]bool{}
	var payloadErr error
	rejectPayload := func(failure evalharness.CaptureFailure, reason, message string) {
		if payloadErr == nil {
			if timings.hop || timings.rerank {
				failure.ExchangeID = ""
			}
			failure.Reason = reason
			capture.RecordRuntimeLogFailure(failure)
			payloadErr = fmt.Errorf("%s (%s at server log record %d)", message, reason, failure.Sequence)
		}
	}
	markUnavailable := func(c *rerankCall, reason string, sequence int) {
		if !c.unavailable && capture != nil && capture.Logger != nil {
			capture.Logger.WarnContext(ctx, "eval_rerank_rejected", "run_id", capture.RunID, "server_record", sequence, "reason", reason)
		}
		c.unavailable = true
	}
	lineNumber := 0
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
			Level          string                             `json:"level"`
			Message        string                             `json:"msg"`
			Exchange       string                             `json:"exchange_id"`
			Direction      string                             `json:"direction"`
			Correlation    string                             `json:"correlation_id"`
			ProtectedBytes *int                               `json:"protected_bytes"`
			TransportState string                             `json:"transport_capture_state"`
			Status         int                                `json:"status_code"`
			Chunk          *observability.DiagnosticBodyChunk `json:"payload_chunk"`
			CaptureState   string                             `json:"capture_state"`
			Version        int                                `json:"decision_receipt_version"`
		}
		if json.Unmarshal([]byte(line), &record) != nil {
			if timings.rerank && record.Message == w.DecisionExchangeEvent {
				err := timings.replay.rerank.failExchangeCustody()
				rejectPayload(evalharness.CaptureFailure{Kind: "runtime_log", Sequence: lineNumber}, "ambiguous_decision_exchange_custody", "physical Decision completion identity is not unique and authenticated")
				return errors.Join(payloadErr, err)
			}
			if timings.rerank && record.Message == "ai_exchange_payload" {
				rejectPayload(evalharness.CaptureFailure{Kind: "ai_exchange_payload", Sequence: lineNumber}, "malformed_exchange_header", "runtime exchange identity is malformed")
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
		failure := evalharness.CaptureFailure{Kind: "runtime_log", Sequence: lineNumber}
		wire := record.Message == "ai_exchange_payload"
		reject := func(f evalharness.CaptureFailure, reason, message string) {
			if timings.rerank && timingCorrelation(record.Correlation) != "" && (strings.HasPrefix(record.Message, "decision.exchange.") || strings.HasPrefix(record.Message, "decision.task.") || strings.HasPrefix(record.Message, "recall_")) {
				if c, e := timings.replay.cell(record.Correlation); e == nil {
					markUnavailable(c, reason, f.Sequence)
					return
				}
			}
			if timings.hop && wire && timingCorrelation(record.Correlation) != "" && len(badWireCalls) < maxTimingCalls {
				badWireCalls[record.Correlation] = true
			}
			rejectPayload(f, reason, message)
		}
		typed := timings.rerank && (record.Message == w.RouteEvent || record.Message == w.OrderEvent && record.Chunk != nil || record.Message == w.LookupEvent)
		physical := timings.rerank && record.Message == w.DecisionPayloadEvent
		if timings.rerank && record.Message == "decision.task.completed" && record.Version == w.ReceiptVersion {
			if err := timings.replay.decisionTaskCompleted([]byte(line)); err != nil {
				reject(failure, "invalid_decision_task", "invalid or unavailable Decision task terminal")
			}
			continue
		}
		if timings.rerank && record.Message == w.DecisionExchangeEvent {
			if e := timings.replay.decisionComplete([]byte(line)); errors.Is(e, errDecisionExchangeCustody) {
				rejectPayload(failure, "ambiguous_decision_exchange_custody", "physical Decision completion identity is not unique and authenticated")
				return errors.Join(payloadErr, e)
			} else if e != nil {
				reject(failure, "invalid_decision_exchange", "invalid or unavailable physical Decision proof")
			}
			continue
		}
		hopRecord := (timings.hop || timings.rerank) && strings.HasPrefix(record.Message, "recall_hop_")
		if (hopRecord || typed || physical) && jsonstrict.RejectDuplicateFields([]byte(line)) != nil {
			reject(failure, "ambiguous_hop_record", "required hop diagnostic fields are ambiguous")
			continue
		}
		if wire {
			failure.Kind = "ai_exchange_payload"
			if exchange, err := uuid.Parse(record.Exchange); err == nil && !timings.hop && !timings.rerank {
				failure.ExchangeID = exchange.String()
			}
		}
		var wireDirection *rerankWireDirection
		if wire && timings.rerank {
			var err error
			wireDirection, err = timings.admitRerankWireHeader(wireHeaders, []byte(line), record.Exchange, record.Correlation, record.Direction, record.Chunk)
			if err != nil {
				rejectPayload(failure, "unowned_or_ambiguous_rerank_wire", "runtime exchange identity is not independently scoped")
				continue
			}
		}
		knownResponseLoss := func() bool {
			if wireDirection == nil || record.Direction != "response" || !wireDirection.markLoss(record.Chunk) {
				return false
			}
			wireDirection.transportFailed = record.TransportState == "interrupted" || record.TransportState == "unavailable"
			return true
		}
		if record.CaptureState == "unavailable" || record.CaptureState == "formatting_failed" || record.CaptureState == "interrupted" {
			if knownResponseLoss() {
				continue
			}
			reject(failure, "runtime_"+record.CaptureState, "required runtime payload capture is incomplete")
			continue
		}
		chunk := record.Chunk
		if chunk != nil && chunk.State != "captured" {
			reason := observability.CredentialProtectionUnavailableReason(chunk.Reason)
			code := reason.Code()
			if chunk.State == "unavailable" && code != "available" && code != "unknown" && knownResponseLoss() {
				continue
			}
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
			if knownResponseLoss() {
				continue
			}
			reject(failure, "runtime_transport_"+record.TransportState, "required runtime payload capture is unavailable or interrupted")
			continue
		}
		if !typed && timings.replay != nil && (record.Message == "recall_decision_order" || record.Message == "recall_selected" || record.Message == "recall_ranking" ||
			hopRecord && (record.Message == "recall_hop_finished" || record.Message == "recall_hop_assessment_attempt" || record.Message == "recall_hop_lookup_terminal")) {
			if err := timings.replay.observe(record.Message, []byte(line), nil); err != nil {
				reject(failure, err.Error(), "invalid replay request")
				continue
			}
		}
		if timings.hop && timings.replay != nil && record.Message == "recall_hop_assessment_attempt" {
			var a hopAttempt
			if json.Unmarshal([]byte(line), &a) == nil && (a.Outcome != "invalid" || a.Attempt == modelprovider.StructuredResponseLimit) {
				e := exchanges[a.Exchange]
				if e == nil {
					e = &exchange{First: failure}
					exchanges[a.Exchange] = e
				}
				e.terminal = true
				discardRepair(e)
			}
		}
		if !typed && !physical {
			if err := timings.timing(ctx, capture, record.Message, line); err != nil {
				return err
			}
		}
		if search != nil && !search.answers {
			switch level := strings.ToUpper(record.Level); level {
			case "WARN", "ERROR", "FATAL":
				if err := search.diagnostic(ctx, capture, level, line); err != nil {
					return err
				}
			}
		} else {
			switch strings.ToUpper(record.Level) {
			case "WARN", "ERROR", "FATAL":
				if err := capture.EmitContext(ctx, "runtime_log", map[string]string{"line": line}); err != nil {
					return errors.Join(payloadErr, err)
				}
			}
		}
		if chunk == nil {
			if wireDirection != nil {
				rejectPayload(failure, "missing_rerank_wire_body", "runtime exchange did not declare capture loss or supply a protected body")
			}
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
			if (timings.hop || timings.rerank) && len(groups)+timings.pendingDecisionGroups() >= 256 {
				reject(failure, "chunk_group_budget_exceeded", "too many incomplete protected groups")
				continue
			}
			group = &captured{OriginalBytes: chunk.OriginalBytes, Count: chunk.Count, Seen: map[int]bool{}, Parts: make([]string, chunk.Count), Hash: chunk.SHA256, First: failure}
			if wire || timings.rerank && (typed || physical || hopRecord || record.Message == "recall_ranked_candidates") {
				group.WireCorrelation = timingCorrelation(record.Correlation)
			}
			if wire {
				group.WireExchange, group.WireDirection = record.Exchange, record.Direction
			}
			groups[key] = group
		}
		strictChunks := timings.rerank && (wire || typed || physical || hopRecord || record.Message == "recall_ranked_candidates")
		if strictChunks && (chunk.OriginalBytes < 0 || chunk.OriginalBytes > modelprovider.MaxProviderDiagnosticBodyBytes || chunk.OriginalBytes != group.OriginalBytes || chunk.State != "captured" || chunk.Reason != 0 || chunk.ReasonCode != "" || chunk.Limit != 0 || chunk.LimitUnit != "") || len(chunk.Body) > 2048 || chunk.Count != group.Count || chunk.Index < 0 || chunk.Index >= chunk.Count || group.Seen[chunk.Index] {
			reject(failure, "inconsistent_chunks", "runtime payload chunks are inconsistent")
			continue
		}
		if group.Bytes+len(chunk.Body) > modelprovider.MaxProviderDiagnosticBodyBytes ||
			(timings.hop || timings.rerank) && chunkBytes+timings.pendingDecisionBytes()+len(chunk.Body) > 128<<20 {
			reject(failure, "body_bytes_exceeded", "runtime payload exceeds capture bounds")
			chunkBytes -= group.Bytes
			delete(groups, key)
			continue
		}
		group.Bytes += len(chunk.Body)
		chunkBytes += len(chunk.Body)
		group.Seen[chunk.Index] = true
		group.Parts[chunk.Index] = chunk.Body
		if len(group.Seen) == group.Count {
			body := []byte(strings.Join(group.Parts, ""))
			chunkBytes -= group.Bytes
			if record.ProtectedBytes != nil && *record.ProtectedBytes != len(body) || timings.split && record.ProtectedBytes == nil && (wire || physical || typed || record.Message == "recall_ranked_candidates" || hopRecord) {
				reject(failure, "chunk_length_mismatch", "runtime payload length mismatch")
				delete(groups, key)
				continue
			}
			if strictChunks && (group.OriginalBytes != len(body) || !exactChunkLayout(group.Parts, body)) {
				reject(failure, "chunk_layout_mismatch", "invalid protected chunk boundaries")
				delete(groups, key)
				continue
			}
			if hashBytes(body) != group.Hash {
				reject(failure, "chunk_hash_mismatch", "runtime payload hash mismatch")
				delete(groups, key)
				continue
			}
			delete(groups, key)
			if physical {
				if e := timings.replay.decisionPayload([]byte(line), body); e != nil {
					reject(failure, "invalid_decision_direction", "invalid physical Decision payload")
				}
				finished[key] = true
				continue
			}
			if !wire {
				if typed {
					if e := timings.replay.observe(record.Message, []byte(line), body); e != nil {
						reject(failure, "invalid_rerank_receipt", "invalid bound ranking receipt")
					}
					continue
				}
				if timings.replay != nil && (record.Message == "recall_ranked_candidates" || hopRecord &&
					(record.Message == "recall_hop_ranking" || record.Message == "recall_hop_search" || record.Message == "recall_hop_assessment")) {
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
			if timings.split {
				if timings.wires == nil {
					timings.wires = map[string]string{}
				}
				if prev, seen := timings.wires[record.Exchange]; seen && prev != record.Correlation || !seen && len(timings.wires) >= 8*1000*64 {
					if timings.hop {
						badWireCalls[prev], badWireCalls[record.Correlation] = true, true
					}
					reject(failure, "mixed_exchange_scope", "runtime exchange correlation mismatch or limit")
					continue
				}
				timings.wires[record.Exchange] = record.Correlation
			}
			if timings.rerank {
				timings.observeRerankEmbedding([]byte(line), body, record.Exchange, record.Direction, record.TransportState, record.Status)
			}
			if search != nil && !search.answers {
				if err := search.exchange(ctx, capture, record.Exchange, record.Direction, identity, body); err != nil {
					return err
				}
			} else if err := capture.EmitContext(ctx, kind, map[string]any{"identity": identity, "body": string(body)}); err != nil {
				return errors.Join(payloadErr, err)
			}
			item := exchanges[record.Exchange]
			if item == nil {
				item = &exchange{First: failure}
				exchanges[record.Exchange] = item
			}
			if (record.Direction == "request" && item.Request) || (record.Direction == "response" && item.Response) {
				if timings.hop {
					badWireCalls[record.Correlation] = true
				}
				reject(failure, "duplicate_exchange_direction", "runtime exchange direction duplicated")
				continue
			}
			if record.Direction == "request" {
				item.Request = true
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
					switch name {
					case "dense_mem_semantic_partition_response":
						item.Phase = "intake_partition"
					case "dense_mem_evidence_assessment_response":
						item.Phase = "intake_assessment"
					case "recall_evidence_assessment":
						item.Phase = "recall_assessment"
						if timings.hop {
							proof, err := readHopWire([]byte(line), body)
							if err != nil || len(timings.hopWires) >= 6000 {
								reject(failure, "invalid_hop_assessment_wire", "required assessment transport receipt is incomplete")
								continue
							}
							if timings.hopWires == nil {
								timings.hopWires = map[string]hopWireAttempt{}
							}
							timings.hopWires[record.Exchange] = proof
						}
					case "ontology_evidence_organization_v3", "ontology_evidence_organization_v4":
						item.Phase = "ontology"
					default:
						if request.Input != nil {
							item.Phase = "embedding"
						} else {
							item.Phase = "other"
						}
					}
				}
			}
			if record.Direction == "response" {
				item.Response = true
				if timings.hop {
					if wire, ok := hopPhysicalIdentity([]byte(line)); ok {
						item.Choice = readWireChoice(record.Status, record.TransportState, body)
						item.Choice.identity = wire.hopWireIdentity
					}
					if item.terminal || item.Request && item.Phase != "recall_assessment" {
						item.Choice.repairText = ""
					}
					if len(item.Choice.repairText) > (64<<20)-repairBytes {
						item.Choice.repairText = ""
						reject(failure, "hop_repair_history_limit", "protected assessment repair history exceeds capture bounds")
						continue
					}
					repairBytes += len(item.Choice.repairText)
				}
				var response struct {
					Usage *struct {
						Input  *int64 `json:"prompt_tokens"`
						Output *int64 `json:"completion_tokens"`
						Total  *int64 `json:"total_tokens"`
					} `json:"usage"`
				}
				if json.Unmarshal(body, &response) == nil && (!timings.rerank || jsonstrict.RejectDuplicateFields(body) == nil) {
					item.Usage = response.Usage
				}
			}
			if item.Request && item.Response && item.Phase != "recall_assessment" {
				discardRepair(item)
			}
			finished[key] = true
		}
	}
	if timings.rerank {
		if err := checkClockCustody(); err != nil {
			return errors.Join(payloadErr, err)
		}
	}
	if timings.rerank && payloadErr == nil && scanner.Err() == nil && ctx.Err() == nil {
		embeddingClocks = timings.indexRerankEmbeddingClocks(wireHeaders)
		gaps := map[string]rerankWireLoss{}
		for id, header := range wireHeaders {
			e, b := exchanges[id], timings.rerankEmbeddingWire[id]
			if e != nil && e.Request && !e.Response && e.Phase == "embedding" && b != nil && b.request &&
				!b.response && !b.unauthenticated && b.queryDigest != "" && b.correlation == header.correlation {
				d := header.directions["response"]
				gaps[id] = rerankWireLoss{correlation: header.correlation, transportFailed: d != nil && d.transportFailed}
			} else if d := header.directions["response"]; d != nil && d.lost {
				return errors.New("unattributed rerank response capture loss")
			}
		}
		if !matchRerankWireLosses(gaps, embeddingClocks) {
			return errors.New("unattributed or ambiguous rerank embedding exchange loss")
		}
		for key, group := range groups {
			if loss, ok := gaps[group.WireExchange]; ok {
				if loss.correlation != group.WireCorrelation || group.WireDirection != "response" {
					return errors.New("unattributed rerank payload chunk group")
				}
				delete(groups, key)
			}
		}
		for id := range gaps {
			delete(exchanges, id)
			delete(timings.wires, id)
			delete(timings.rerankEmbeddingWire, id)
		}
		rerankGaps = gaps
	}
	if timings.rerank {
		for id, o := range timings.replay.rerank.pending {
			c, e := timings.replay.cell(o.call)
			if e != nil {
				return errors.New("unattributed incomplete physical capture")
			}
			markUnavailable(c, "incomplete_decision_exchange", 0)
			delete(timings.replay.rerank.pending, id)
		}
		timings.replay.rerank.bytes = 0
		for id, g := range groups {
			// Generic HTTP is local only after exact typed embedding pairing.
			// Other partial/rival HTTP records remain fatal below.
			if g.WireExchange == "" && g.WireCorrelation != "" {
				c, e := timings.replay.cell(g.WireCorrelation)
				if e != nil {
					return errors.New("unattributed incomplete chunk group")
				}
				markUnavailable(c, "incomplete_chunk_group", g.First.Sequence)
				delete(groups, id)
			}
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
	var incomplete evalharness.CaptureFailure
	for _, group := range groups {
		if incomplete.Sequence == 0 || group.First.Sequence < incomplete.Sequence {
			incomplete = group.First
		}
	}
	if incomplete.Sequence != 0 {
		rejectPayload(incomplete, "missing_chunks", "runtime payload chunks are incomplete")
		return payloadErr
	}
	for _, item := range exchanges {
		if (!item.Request || !item.Response) && (incomplete.Sequence == 0 || item.First.Sequence < incomplete.Sequence) {
			incomplete = item.First
		}
	}
	if incomplete.Sequence != 0 {
		rejectPayload(incomplete, "incomplete_exchange", "runtime provider exchange is incomplete")
		return payloadErr
	}
	if len(rerankGaps) != 0 {
		// The verified Decision HTTP intervals survive outside ranking and
		// whole-call latency. They are not published until the SDK roster
		// is reconciled below in the stopped replay.
		if err := timings.keepRerankDecisionHTTP(rerankGaps, wireHeaders); err != nil {
			return err
		}
		for _, loss := range rerankGaps {
			if err := timings.unavailableTiming(ctx, capture, loss.correlation, "embedding_response_unavailable"); err != nil {
				return err
			}
			// The unique scoped actual HTTP interval and protected request
			// establish one attempt, not a reply or any response usage.
			// Keep it private until the committed SDK roster is verified.
			dst := timings.privateRerankUsage(loss.correlation)
			dst["embedding"] = sumMatchedUsage(dst["embedding"], evalharness.UsageTotals{Attempts: 1, Unavailable: 1})
		}
	}
	for id, item := range exchanges {
		if timings.hop && item.Phase == "recall_assessment" {
			if timings.hopChoices == nil {
				timings.hopChoices = map[string]hopWireReply{}
			}
			timings.hopChoices[id] = item.Choice
		}
		if item.Phase == "" {
			item.Phase = "other"
		}
		destination := usage
		if timings.rerank {
			header := wireHeaders[id]
			if header == nil {
				return errDecisionProof
			}
			// A complete body is private evidence, never a physical request
			// count by itself. Only the independently clocked embedding is
			// eligible; it is still held back until the SDK roster matches.
			wire := timings.rerankEmbeddingWire[id]
			if item.Phase != "embedding" || !embeddingClocks[id].admitsComplete(header, wire) {
				continue
			}
			wire.matchedHTTP = true
			destination = timings.privateRerankUsage(header.correlation)
		}
		total := destination[item.Phase]
		total.Attempts++
		if item.Usage == nil {
			total.Unavailable++
		} else {
			measured := item.Usage
			if measured.Input != nil {
				total.Input += *measured.Input
				if timings.split {
					total.InputAttempts++
				}
			}
			if measured.Output != nil {
				total.Output += *measured.Output
				if timings.split {
					total.OutputAttempts++
				}
			}
			if measured.Total != nil {
				total.Total += *measured.Total
				if timings.split {
					total.TotalAttempts++
				}
			}
			if measured.Input == nil || measured.Output == nil || measured.Total == nil || *measured.Input+*measured.Output != *measured.Total {
				total.Partial++
			} else {
				total.Available++
			}
		}
		destination[item.Phase] = total
	}
	if timings.hop || timings.rerank {
		return nil
	}
	return timings.joinTimings(ctx, capture)
}

func hashBytes(data []byte) string { hash := sha256.Sum256(data); return hex.EncodeToString(hash[:]) }

// Verify the actual UTF-8-safe 2048-byte chunk layout, not merely its aggregate checksum.
func exactChunkLayout(parts []string, body []byte) bool {
	if len(parts) == 0 || !utf8.Valid(body) {
		return false
	}
	if len(body) == 0 {
		return len(parts) == 1 && parts[0] == ""
	}
	for _, part := range parts {
		if len(body) == 0 {
			return false
		}
		n := min(2048, len(body))
		for n < len(body) && !utf8.RuneStart(body[n]) {
			n--
		}
		if n == 0 || len(part) != n {
			return false
		}
		body = body[n:]
	}
	return len(body) == 0
}
