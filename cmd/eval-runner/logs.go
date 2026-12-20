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
	if search, _ := ctx.Value(searchLogKey{}).(*searchLogs); search != nil && search.hop {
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

func logReader(ctx context.Context, reader io.Reader, capture *evalharness.Capture, usage map[string]evalharness.UsageTotals) (captureErr error) {
	search, _ := ctx.Value(searchLogKey{}).(*searchLogs)
	timings := search
	if timings == nil {
		timings = &searchLogs{}
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	type captured struct {
		Count           int
		Seen            map[int]bool
		Parts           []string
		Hash            string
		Bytes           int
		First           evalharness.CaptureFailure
		WireCorrelation string
	}
	groups := map[string]*captured{}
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
	decisions := map[string]evalharness.UsageTotals{}
	discardRepair := func(e *exchange) {
		repairBytes -= len(e.Choice.repairText)
		e.Choice.repairText = ""
	}
	badWireCalls := map[string]bool{}
	if timings.hop {
		defer func() {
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
			failure.Reason = reason
			capture.RecordRuntimeLogFailure(failure)
			payloadErr = fmt.Errorf("%s (%s at server log record %d)", message, reason, failure.Sequence)
		}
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
		}
		if json.Unmarshal([]byte(line), &record) != nil {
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
		if capture != nil && capture.InitialRecalls != nil && record.Message == "recall_hop_finished" {
			var f struct {
				Recall    string `json:"recall_id"`
				Reason    string `json:"reason"`
				Operation string `json:"hop_operation"`
				Attempts  *int   `json:"attempted_lookups"`
			}
			if json.Unmarshal([]byte(line), &f) == nil && f.Attempts != nil && (f.Reason == "off" || f.Operation != "") {
				if h := capture.InitialRecalls[f.Recall]; h != nil {
					h.Finish(f.Reason == "off", *f.Attempts)
				}
			}
		}
		wire := record.Message == "ai_exchange_payload"
		reject := func(f evalharness.CaptureFailure, reason, message string) {
			if timings.hop && wire && timingCorrelation(record.Correlation) != "" && len(badWireCalls) < maxTimingCalls {
				badWireCalls[record.Correlation] = true
			}
			rejectPayload(f, reason, message)
		}
		hopRecord := timings.hop && strings.HasPrefix(record.Message, "recall_hop_")
		if hopRecord && jsonstrict.RejectDuplicateFields([]byte(line)) != nil {
			reject(failure, "ambiguous_hop_record", "required hop diagnostic fields are ambiguous")
			continue
		}
		if wire {
			failure.Kind = "ai_exchange_payload"
			if exchange, err := uuid.Parse(record.Exchange); err == nil && !timings.hop {
				failure.ExchangeID = exchange.String()
			}
		}
		decision := record.Message == "decision.exchange.completed" && timings.answers && !timings.split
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
		if timings.replay != nil && (record.Message == "recall_decision_order" || record.Message == "recall_selected" || record.Message == "recall_ranking" ||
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
			if timings.hop && len(groups) >= 256 {
				reject(failure, "chunk_group_budget_exceeded", "too many incomplete protected groups")
				continue
			}
			group = &captured{Count: chunk.Count, Seen: map[int]bool{}, Parts: make([]string, chunk.Count), Hash: chunk.SHA256, First: failure}
			if wire {
				group.WireCorrelation = timingCorrelation(record.Correlation)
			}
			groups[key] = group
		}
		if len(chunk.Body) > 2048 || chunk.Count != group.Count || chunk.Index < 0 || chunk.Index >= chunk.Count || group.Seen[chunk.Index] {
			reject(failure, "inconsistent_chunks", "runtime payload chunks are inconsistent")
			continue
		}
		if group.Bytes+len(chunk.Body) > modelprovider.MaxProviderDiagnosticBodyBytes ||
			timings.hop && chunkBytes+len(chunk.Body) > 128<<20 {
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
			if record.ProtectedBytes != nil && *record.ProtectedBytes != len(body) || timings.split && record.ProtectedBytes == nil && (wire || record.Message == "recall_ranked_candidates" || hopRecord) {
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
			if !wire {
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
				if json.Unmarshal(body, &response) == nil {
					item.Usage = response.Usage
				}
			}
			if item.Request && item.Response && item.Phase != "recall_assessment" {
				discardRepair(item)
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
	maps.Copy(usage, decisions)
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
		total := usage[item.Phase]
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
		usage[item.Phase] = total
	}
	if timings.hop {
		return nil
	}
	return timings.joinTimings(ctx, capture)
}

type decisionAttempt struct {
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
	Space     string `json:"space_id"`
	ID        string `json:"evidence_id"`
	Hash      string `json:"sha256"`
	Rank      int    `json:"rank"`
	Truncated bool   `json:"truncated"`
}

type hopProjectionStop struct {
	Phase          string `json:"phase"`
	Round          *int   `json:"round"`
	Lookup         *int   `json:"lookup"`
	SearchState    string `json:"search_state"`
	SearchDegraded *bool  `json:"search_degraded"`
}

type hopRank struct {
	Version        int                `json:"version"`
	Operation      string             `json:"operation_id"`
	Recall         string             `json:"recall_id"`
	Phase          string             `json:"phase"`
	Round          *int               `json:"round"`
	Lookup         *int               `json:"lookup"`
	Attempted      *int               `json:"attempted_lookups"`
	InitialUS      *int64             `json:"initial_us"`
	SearchState    string             `json:"search_state"`
	SearchDegraded *bool              `json:"search_degraded"`
	ProjectionStop *hopProjectionStop `json:"projection_stop,omitempty"`
	Items          []hopItem          `json:"items"`
	Reason         string             `json:"reason"`
	UnionVerified  *bool              `json:"candidate_union_verified"`
	Candidates     []string           `json:"candidate_ids"`
	Limit          int                `json:"limit"`
	Spaces         []hopRankSpace     `json:"spaces"`
}

type hopRankSpace struct {
	Space               string          `json:"space_id"`
	Kind                string          `json:"space_kind"`
	Lookups             []hopRankLookup `json:"lookups"`
	Selected            []hopItem       `json:"selected"`
	UnionProof          *bool           `json:"candidate_union_verified"`
	Candidates          []string        `json:"candidate_ids"`
	SearchState         string          `json:"search_state"`
	RetainedSearchState string          `json:"retained_search_state"`
}

type hopRankLookup struct {
	Lookup      *int      `json:"lookup"`
	Eligible    []hopItem `json:"eligible_ranks"`
	SearchState string    `json:"search_state"`
}

// Only the new lookup's eligible ranks belong to this measurement. Items
// contains the fused result, which can include hits from earlier lookups.
func measureInitialLookup(c *evalharness.Capture, body []byte) {
	var r hopRank
	if json.Unmarshal(body, &r) != nil || r.Version != 1 || r.Phase != "lookup" || r.Lookup == nil {
		return
	}
	h := c.InitialRecalls[r.Recall]
	if h == nil {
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
