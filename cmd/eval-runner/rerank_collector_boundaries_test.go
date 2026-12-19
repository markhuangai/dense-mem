package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/google/uuid"
	h "github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/observability"
	decision "github.com/markhuangai/dense-mem/internal/provider/decision"
	w "github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"github.com/stretchr/testify/require"
)

func TestRerankCollectorRequiresEveryParentBeforeAdmittingAReceipt(t *testing.T) {
	assertRerankReplayCellWithProbe(t, w.StrategyDecisionHop, "single",
		func(r *retrievalReplay, q h.Question, call h.MemoryCall, _ h.CallTiming, _ []byte) {
			corr := call.CorrelationID
			original := r.rerank.cells[corr]
			route := *original.route
			lookup, target := original.lookups[0], original.lookups[1]
			order := original.orders[lookup.Branches[0].CaptureID]
			slc := func() *retrievalReplay {
				fork := newRetrievalReplay(r.manifest, []h.Question{q})
				fork.seed, fork.rerank.ownedSettings = r.seed, r.rerank.ownedSettings
				c := *original
				c.orders, c.packets = maps.Clone(c.orders), maps.Clone(c.packets)
				c.lookups, c.summaries, c.fetch = maps.Clone(c.lookups), maps.Clone(c.summaries), maps.Clone(c.fetch)
				c.tasks = map[string][]*certifiedExchange{}
				fork.rerank.cells[corr] = &c
				return fork
			}
			header := func(space string) map[string]any {
				return map[string]any{
					"correlation_id": corr, "recall_id": route.RecallID, "operation_id": route.OperationID,
					"team_id": route.TeamID, "profile_id": route.ProfileID, "credential_id": route.CredentialID,
					"diagnostic_capture_id": uuid.NewString(), "space_id": space, "decision_receipt_version": w.ReceiptVersion,
				}
			}
			for _, tc := range []struct {
				name, event string
				body        any
				prepare     func(*retrievalReplay, *rerankCall, map[string]any)
			}{
				{"wrong outer profile", w.RouteEvent, route, func(_ *retrievalReplay, _ *rerankCall, fields map[string]any) { fields["profile_id"] = "" }},
				{"route already closed", w.RouteEvent, route, func(_ *retrievalReplay, _ *rerankCall, _ map[string]any) {}},
				{"capture already owned", w.OrderEvent, order, func(f *retrievalReplay, _ *rerankCall, fields map[string]any) {
					f.captures[fields["diagnostic_capture_id"].(string)] = true
				}},
				{"missing ranking packet", w.OrderEvent, order, func(_ *retrievalReplay, c *rerankCall, _ map[string]any) {
					delete(c.packets, order.CandidateCaptureID)
				}},
				{"missing actual channel fetch", w.OrderEvent, order, func(_ *retrievalReplay, c *rerankCall, _ map[string]any) {
					delete(c.fetch, order.CandidateCaptureID)
				}},
				{"duplicate initial lookup", w.LookupEvent, lookup, func(_ *retrievalReplay, _ *rerankCall, _ map[string]any) {}},
				{"lookup lacks an admitted branch", w.LookupEvent, lookup, func(_ *retrievalReplay, c *rerankCall, _ map[string]any) {
					delete(c.lookups, 0)
					delete(c.orders, lookup.Branches[0].CaptureID)
				}},
				{"initial lookup duration is unknown", w.LookupEvent, lookup, func(_ *retrievalReplay, c *rerankCall, _ map[string]any) {
					delete(c.lookups, 0)
				}},
				{"target cannot supply the first lookup duration", w.LookupEvent, target, func(_ *retrievalReplay, c *rerankCall, fields map[string]any) {
					delete(c.lookups, 1)
					fields["first_lookup_us"] = 0
				}},
				{"selected slate did not include evidence IDs", "recall_selected", nil, func(_ *retrievalReplay, _ *rerankCall, _ map[string]any) {}},
				{"ranking header cannot repeat an existing packet", "recall_ranking", nil, func(_ *retrievalReplay, _ *rerankCall, fields map[string]any) {
					fields["diagnostic_capture_id"] = order.CandidateCaptureID
				}},
				{"ranking header has no strict inventory", "recall_ranking", nil, func(_ *retrievalReplay, _ *rerankCall, _ map[string]any) {}},
				{"ranking packet must carry its measured lookup", "recall_ranked_candidates", map[string]any{}, func(_ *retrievalReplay, _ *rerankCall, _ map[string]any) {}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					f := slc()
					fields := header(order.SpaceID)
					tc.prepare(f, f.rerank.cells[corr], fields)
					var body []byte
					if tc.body != nil {
						body = encodeRerankFixture(t, tc.body)
					}
					require.ErrorIs(t, f.observeRerank(tc.event, encodeRerankFixture(t, fields), body), errDecisionProof)
				})
			}

			witness := original.tasks[order.TaskID][0].receipt
			preadmission := witness
			preadmission.Admitted, preadmission.Dispatched, preadmission.Batch, preadmission.Attempt = false, false, 0, 0
			preadmission.ExchangeID, preadmission.Status, preadmission.ElapsedUS, preadmission.ResolvedModel = "", 0, 0, ""
			preadmission.Groups, preadmission.Usage = nil, nil
			preadmission.RequestPresent, preadmission.ResponsePresent, preadmission.RequestSHA256, preadmission.ResponseSHA256 = false, false, "", ""
			preadmission.Outcome, preadmission.Reason = "not_dispatched", "deadline"
			preadmission.CaptureState, preadmission.CaptureReason = "unavailable", "deadline"
			makeCompletion := func(receipt w.ExchangeReceipt) map[string]any {
				fields := header(order.SpaceID)
				fields["task_id"], fields["exchange_id"], fields["decision_receipt"] = receipt.TaskID, receipt.ExchangeID, receipt
				return fields
			}
			t.Run("cancel before packing is a logical task without HTTP", func(t *testing.T) {
				f := slc()
				require.NoError(t, f.decisionComplete(encodeRerankFixture(t, makeCompletion(preadmission))))
				terminal := decision.EvaluationTaskTerminal{Task: preadmission.Task, AttemptLimit: decision.EvaluationDecisionAttemptLimit(),
					ElapsedUS: 10, Outcome: "failed", Reason: "deadline"}
				fields := header(order.SpaceID)
				fields["task_id"], fields["decision_task_terminal"] = terminal.TaskID, terminal
				bad := terminal
				bad.BatchCount, bad.StartedWaves, bad.ReceiptCount = 1, 1, 1
				fields["decision_task_terminal"] = bad
				require.ErrorIs(t, f.decisionTaskCompleted(encodeRerankFixture(t, fields)), errDecisionProof)
				fields["decision_task_terminal"] = terminal
				require.NoError(t, f.decisionTaskCompleted(encodeRerankFixture(t, fields)))
				require.ErrorIs(t, f.decisionTaskCompleted(encodeRerankFixture(t, fields)), errDecisionProof)
				clock := stageInterval{Stage: "decision_task", Outcome: "deadline_exceeded", Duration: terminal.ElapsedUS, DecisionTaskSHA256: decision.EvaluationDecisionTaskBinding(terminal.Task)}
				require.True(t, f.rerank.matchTaskClock(corr, clock))
				rows := f.rerank.cells[corr].tasks[terminal.TaskID]
				_, counters, err := verifyDecisionTask(rows, terminal.TaskID, preadmission.LookupScope, w.PhaseRerank,
					preadmission.SpaceID, preadmission.SpaceKind, preadmission.SpaceGeneration, terminal.SettingsRevision)
				require.NoError(t, err)
				require.Equal(t, 1, counters.Tasks)
				require.Equal(t, 1, counters.NotDispatched)
				require.Equal(t, 1, counters.Failed)
				require.Zero(t, counters.Requests+counters.Batches+counters.InputReports+counters.OutputReports)
				require.Empty(t, f.rerank.wire)
			})
			for _, sample := range []struct {
				name   string
				mutate func(*retrievalReplay, map[string]any, *w.ExchangeReceipt)
				fatal  bool
			}{
				{"physical completion missing outer scope", func(_ *retrievalReplay, fields map[string]any, _ *w.ExchangeReceipt) { fields["profile_id"] = "" }, true},
				{"completion cannot include a second logical terminal", func(_ *retrievalReplay, fields map[string]any, _ *w.ExchangeReceipt) {
					fields["decision_task_terminal"] = struct{}{}
				}, false},
				{"unbound completion lacks a route", func(f *retrievalReplay, _ map[string]any, _ *w.ExchangeReceipt) { f.rerank.cells[corr].route = nil }, false},
				{"physical completion has an impossible batch", func(_ *retrievalReplay, _ map[string]any, receipt *w.ExchangeReceipt) { receipt.Attempt = 100 }, false},
				{"physical completion has no admission", func(_ *retrievalReplay, _ map[string]any, receipt *w.ExchangeReceipt) { receipt.Admitted = false }, false},
				{"nontransport receipt cannot claim an exchange", func(_ *retrievalReplay, _ map[string]any, receipt *w.ExchangeReceipt) { receipt.Dispatched = false }, false},
				{"physical completion reports a different pinned model", func(_ *retrievalReplay, _ map[string]any, receipt *w.ExchangeReceipt) {
					receipt.RequestedModel = "synthetic-other"
				}, false},
			} {
				t.Run(sample.name, func(t *testing.T) {
					f, receipt := slc(), witness
					fields := makeCompletion(receipt)
					sample.mutate(f, fields, &receipt)
					fields["decision_receipt"] = receipt
					err := f.decisionComplete(encodeRerankFixture(t, fields))
					if sample.fatal {
						require.ErrorIs(t, err, errDecisionExchangeCustody)
					} else {
						require.ErrorIs(t, err, errDecisionProof)
					}
					require.Empty(t, f.rerank.wire)
					require.Equal(t, sample.fatal, f.rerank.custodyFailed)
				})
			}
		})
}

func TestRerankDecisionDispositionsKeepPhysicalEvidenceAndLogicalAnswerSeparate(t *testing.T) {
	for _, tc := range []struct {
		state, reason, phase, disposition, outcome string
		status                                     int
		ok                                         bool
	}{
		{"captured", "malformed_response", w.PhaseRerank, observability.DecisionHTTPComplete, "success", 200, true},
		{"captured", "malformed_response", w.PhaseRerank, observability.DecisionHTTPNoResponse, "error", 200, false},
		{"no_response", "transport", w.PhaseAssessment, observability.DecisionHTTPNoResponse, "error", 0, true},
		{"no_response", "transport", w.PhaseAssessment, observability.DecisionHTTPComplete, "success", 0, false},
		{"interrupted", "deadline", w.PhaseAssessment, observability.DecisionHTTPBodyInterrupted, "deadline_exceeded", 200, true},
		{"interrupted", "deadline", w.PhaseAssessment, observability.DecisionHTTPComplete, "error", 200, false},
		{"unavailable", "response_too_large", w.PhaseAssessment, observability.DecisionHTTPBodyLimit, "error", 200, true},
		{"unavailable", "response_too_large", w.PhaseAssessment, observability.DecisionHTTPComplete, "error", 200, false},
		{"unknown", "transport", w.PhaseAssessment, observability.DecisionHTTPNoResponse, "error", 0, false},
	} {
		receipt := w.ExchangeReceipt{CaptureState: tc.state, Reason: tc.reason, Status: tc.status, Outcome: "failed"}
		receipt.Phase = tc.phase
		if tc.state == "unavailable" {
			receipt.CaptureReason = "body_limit"
		}
		span := stageInterval{Outcome: tc.outcome, DecisionHTTP: &observability.DecisionHTTPProof{Disposition: tc.disposition}}
		require.Equal(t, tc.ok, matchingDecisionDisposition(receipt, span), "%s %s", tc.state, tc.disposition)
	}
	receipt := w.ExchangeReceipt{CaptureState: "captured", Status: 503, Outcome: "validated"}
	span := stageInterval{Outcome: "error", DecisionHTTP: &observability.DecisionHTTPProof{Disposition: observability.DecisionHTTPComplete}}
	require.False(t, matchingDecisionDisposition(receipt, span), "a successful typed decision cannot be supplied by a physical HTTP failure")
}

func TestRerankEmbeddingNeedsUsableBodyAndUniqueOwningQueryClock(t *testing.T) {
	const query = "synthetic bounded retrieval question"
	scope := h.Scope{TeamID: "synthetic-team", OwnerID: "synthetic-owner", CredentialID: "synthetic-actor"}
	corr, exchange := uuid.NewString(), uuid.NewString()
	header := encodeRerankFixture(t, replayLogIdentity{Team: scope.TeamID, Owner: scope.OwnerID, Credential: scope.CredentialID, Correlation: corr})
	request := []byte(`{"model":"synthetic-embedding","input":["synthetic bounded retrieval question"],"dimensions":2}`)
	goodReply := `{"data":[{"index":0,"embedding":[1,0]}]}`
	for _, tc := range []struct {
		name, reqState, response string
		status                   int
		caseDuplicate, enclosed  bool
		physical, vector         bool
	}{
		{"valid response in one query interval", "captured", goodReply, 200, false, true, true, true},
		{"valid response without an enclosing query", "captured", goodReply, 200, false, false, false, false},
		{"captured HTTP failure with no vector", "captured", `{"error":"temporarily unavailable"}`, 503, false, true, true, false},
		{"body without a known originating query", "unavailable", goodReply, 200, false, true, false, false},
		{"the two request observations do not make two attempts", "captured", goodReply, 200, true, true, false, false},
		{"a null vector slot is not a measured zero", "captured", `{"data":[{"index":0,"embedding":[null,1]}]}`, 200, false, true, true, false},
		{"another response ordinal is not this vector", "captured", `{"data":[{"index":1,"embedding":[1,0]}]}`, 200, false, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &searchLogs{rerank: true, scope: scope, replay: &retrievalReplay{manifest: h.Manifest{EmbeddingModel: "synthetic-embedding", EmbeddingDimensions: 2}, rerank: newRerankReplay()}}
			l.observeRerankEmbedding(header, request, exchange, "request", tc.reqState, tc.status)
			if tc.caseDuplicate {
				l.observeRerankEmbedding(header, request, exchange, "request", tc.reqState, tc.status)
			}
			l.observeRerankEmbedding(header, []byte(tc.response), exchange, "response", "captured", tc.status)
			wire := l.rerankEmbeddingWire[exchange]
			require.NotNil(t, wire)
			require.True(t, wire.response)
			if tc.status != 200 {
				require.Equal(t, "error", wire.physicalOutcome)
			}
			span := stageInterval{Stage: "embedding_http", Exchange: exchange, Offset: 20, Duration: 20, Outcome: wire.physicalOutcome}
			stages := []stageInterval{span}
			if tc.enclosed {
				stages = append(stages, stageInterval{Stage: "query_embedding", Outcome: "success", Offset: 10, Duration: 60})
			}
			id := callIdentity{Version: 1, Clock: "server_monotonic", Tool: "recall_memory", Correlation: corr, Team: scope.TeamID, Profile: scope.OwnerID, Credential: scope.CredentialID}
			witness := &timingRecord{callIdentity: id, Count: len(stages), Elapsed: 100, Intervals: stages}
			p := &callRecords{identity: id, mcp: witness, rerankClock: witness, decision: l.replay.rerank, embeddingWires: l.rerankEmbeddingWire}
			l.calls = map[string]*callRecords{corr: p}
			actor := &rerankWireHeader{correlation: corr, directions: map[string]*rerankWireDirection{}}
			clock := l.indexRerankEmbeddingClocks(map[string]*rerankWireHeader{exchange: actor})[exchange]
			wire.matchedHTTP = clock.admitsComplete(actor, wire)
			require.Equal(t, tc.physical, wire.matchedHTTP)
			require.Equal(t, tc.physical, p.matchRerankEmbedding(span, stages))
			l.rerankQueryProof = map[string]map[string]bool{corr: p.provenQueries}
			require.Equal(t, tc.vector, l.rerankChannelsBound(corr, query, true, true, false))
			if tc.vector {
				require.False(t, p.matchRerankEmbedding(span, stages), "reusing one measured query cannot attest a second lookup")
			}
		})
	}
}

func TestRerankTransportCensusPublishesOnlyTheClaimedRosterOnce(t *testing.T) {
	corr := uuid.NewString()
	scoped := map[string]string{corr: "recall_memory"}
	replay := &retrievalReplay{rerank: newRerankReplay()}
	logs := &searchLogs{replay: replay}
	require.False(t, logs.privateRerankTransportAvailable(), "legacy receipts do not lift a rerank fallback")
	logs.rerank = true
	require.False(t, logs.privateRerankTransportAvailable(), "unused provider state is not proof of any attempt")
	logs.privateRerankUsage(corr)["embedding"] = h.UsageTotals{Attempts: 1, Unavailable: 1}
	require.True(t, logs.privateRerankTransportAvailable(), "an owned physical attempt can be retained without measured tokens")
	published := map[string]h.UsageTotals{}
	require.ErrorIs(t, logs.publishRerankCensus(replay.rerank, published, nil), errDecisionProof)
	require.Empty(t, published, "unclaimed transport stays private")
	require.ErrorIs(t, logs.publishRerankCensus(replay.rerank, nil, scoped), errDecisionProof)
	already := map[string]h.UsageTotals{"embedding": {Attempts: 8}}
	require.ErrorIs(t, logs.publishRerankCensus(replay.rerank, already, scoped), errDecisionProof)
	require.Equal(t, 8, already["embedding"].Attempts, "the new roster must not overwrite a competing report")
	logs.privateRerankUsage(corr)["decision_rerank"] = h.UsageTotals{Attempts: 1}
	require.ErrorIs(t, logs.publishRerankCensus(replay.rerank, published, scoped), errDecisionProof)
	require.Empty(t, published, "generic usage cannot substitute for typed Decision receipts")
	delete(logs.privateRerankUsage(corr), "decision_rerank")
	require.NoError(t, logs.publishRerankCensus(replay.rerank, published, scoped))
	require.Equal(t, 1, published["embedding"].Attempts)
	require.Zero(t, published["embedding"].InputAttempts)
	require.False(t, logs.privateRerankTransportAvailable())
	require.ErrorIs(t, logs.publishRerankCensus(replay.rerank, published, scoped), errDecisionProof)
	require.Equal(t, 1, published["embedding"].Attempts)
}

func TestRerankCandidatePacketProvesItsBoundedChannelsAndSeed(t *testing.T) {
	assertRerankReplayCellWithProbe(t, w.StrategyDecisionHop, "single",
		func(r *retrievalReplay, _ h.Question, call h.MemoryCall, _ h.CallTiming, records []byte) {
			c := r.rerank.cells[call.CorrelationID]
			order := c.orders[c.lookups[0].Branches[0].CaptureID]
			var header decisionLogHeader
			var body []string
			seen := map[int]bool{}
			scan := json.NewDecoder(bytes.NewReader(records))
			for scan.More() {
				var raw json.RawMessage
				require.NoError(t, scan.Decode(&raw))
				var row struct {
					Message     string                             `json:"msg"`
					Capture     string                             `json:"diagnostic_capture_id"`
					Correlation string                             `json:"correlation_id"`
					Part        *observability.DiagnosticBodyChunk `json:"payload_chunk"`
				}
				require.NoError(t, json.Unmarshal(raw, &row))
				if row.Message != "recall_ranked_candidates" || row.Capture != order.CandidateCaptureID || row.Correlation != call.CorrelationID {
					continue
				}
				require.NotNil(t, row.Part)
				if body == nil {
					require.NoError(t, json.Unmarshal(raw, &header))
					body = make([]string, row.Part.Count)
				}
				require.Equal(t, len(body), row.Part.Count)
				require.GreaterOrEqual(t, row.Part.Index, 0)
				require.Less(t, row.Part.Index, len(body))
				require.False(t, seen[row.Part.Index])
				seen[row.Part.Index], body[row.Part.Index] = true, row.Part.Body
			}
			require.NotEmpty(t, body)
			require.Len(t, seen, len(body))
			exact := []byte(strings.Join(body, ""))
			verified, err := r.verifyRerankPacket(header, exact)
			require.NoError(t, err)
			require.NotEmpty(t, verified.hydrated)
			require.True(t, verified.textRun && verified.vectorRun)
			require.True(t, (&searchLogs{rerank: true, replay: r}).privateRerankTransportAvailable(), "an exact Decision clock can stand independently of the embedding tally")
			for _, tc := range []struct {
				name  string
				alter func(*replayPacket)
			}{
				{"no stage inventory", func(p *replayPacket) { p.RerankStages = nil }},
				{"lexical search silently missing", func(p *replayPacket) { p.TextRun = false }},
				{"self-consistent but unpinned seed generation", func(p *replayPacket) { p.Generation++; p.Expected[p.Space] = p.Generation }},
				{"lexical results exceed the admitted read budget", func(p *replayPacket) {
					for len(p.Text) <= p.CandidateLimit {
						p.Text = append(p.Text, p.Text[0])
					}
				}},
				{"same lexical entry claimed twice", func(p *replayPacket) { p.Text = append(p.Text, p.Text[0]) }},
				{"fusion claims a candidate absent from both channels", func(p *replayPacket) { p.Pool[0] = uuid.NewString() }},
				{"known evidence is not in the admitted corpus", func(p *replayPacket) { p.Known = []string{uuid.NewString()} }},
				{"hydrated bytes do not match the admitted corpus", func(p *replayPacket) { p.Hydrated[p.Selected[0]] = hashBytes([]byte("different synthetic passage")) }},
				{"candidate scores do not replay the captured fusion", func(p *replayPacket) { p.Scores[0]++ }},
				{"pre-grouping positions do not replay", func(p *replayPacket) { p.RerankStages.BeforeGrouping = []string{} }},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var packet replayPacket
					require.NoError(t, json.Unmarshal(exact, &packet))
					tc.alter(&packet)
					_, err := r.verifyRerankPacket(header, encodeRerankFixture(t, packet))
					require.ErrorIs(t, err, errDecisionProof)
				})
			}
		})
}

func TestRerankPrivateBodyDirectionsCannotReplaceAnExistingPart(t *testing.T) {
	corr, ex, task := uuid.NewString(), uuid.NewString(), uuid.NewString()
	scope := h.Scope{TeamID: "synthetic-team", OwnerID: "synthetic-owner", CredentialID: "synthetic-actor"}
	r := &retrievalReplay{seed: &h.RetrievalSeed{Scope: scope}, rerank: newRerankReplay()}
	l := &searchLogs{rerank: true, scope: scope, replay: r}
	dir := func(d string) map[string]any {
		return map[string]any{"correlation_id": corr, "exchange_id": ex, "diagnostic_capture_id": ex, "task_id": task,
			"team_id": scope.TeamID, "profile_id": scope.OwnerID, "credential_id": scope.CredentialID,
			"direction": d, "decision_receipt_version": w.ReceiptVersion, "decision_binding_sha256": strings.Repeat("a", 64)}
	}
	body := []byte("{}")
	store := func(fields map[string]any) error { return r.decisionPayload(encodeRerankFixture(t, fields), body) }
	require.ErrorIs(t, store(dir("response")), errDecisionProof, "a response cannot fill an unobserved request")
	require.NoError(t, store(dir("request")))
	require.ErrorIs(t, store(dir("request")), errDecisionProof)
	require.ErrorIs(t, store(dir("other")), errDecisionProof)
	bad := dir("response")
	bad["decision_binding_sha256"] = strings.Repeat("b", 64)
	require.ErrorIs(t, store(bad), errDecisionProof)
	bad = dir("response")
	bad["decision_receipt_version"] = 0
	require.ErrorIs(t, store(bad), errDecisionProof)
	require.NoError(t, store(dir("response")))
	require.ErrorIs(t, store(dir("response")), errDecisionProof)
	require.Equal(t, 2*len(body), r.rerank.bytes)
	require.Empty(t, r.rerank.wire, "only a separately bound terminal receipt and clock can attest physical work")

	headers := map[string]*rerankWireHeader{}
	chunk := &observability.DiagnosticBodyChunk{Index: 0, Count: 1, Body: "{}"}
	request := dir("request")
	request["capture_state"] = "unavailable"
	stamp, err := l.admitRerankWireHeader(headers, encodeRerankFixture(t, request), ex, corr, "request", chunk)
	require.NoError(t, err)
	require.True(t, stamp.markLoss(chunk))
	require.False(t, stamp.markLoss(chunk), "repeated loss of the same part is not another observation")
	request["capture_state"] = "captured"
	_, err = l.admitRerankWireHeader(headers, encodeRerankFixture(t, request), ex, corr, "request", chunk)
	require.ErrorIs(t, err, errDecisionProof, "a second incompatible direction invalidates custody")
	request["capture_state"] = nil
	_, err = l.admitRerankWireHeader(headers, encodeRerankFixture(t, request), ex, corr, "request", chunk)
	require.ErrorIs(t, err, errDecisionProof, "null is not an authenticated capture state")
	request["capture_state"] = "captured"
	chunk.Count = 0
	_, err = l.admitRerankWireHeader(headers, encodeRerankFixture(t, request), ex, corr, "request", chunk)
	require.ErrorIs(t, err, errDecisionProof, "an impossible chunk cannot be held as known loss")
	chunk.Count = 1
	request["correlation_id"] = uuid.NewString()
	_, err = l.admitRerankWireHeader(headers, encodeRerankFixture(t, request), ex, request["correlation_id"].(string), "request", chunk)
	require.ErrorIs(t, err, errDecisionProof, "one physical exchange cannot move between observed calls")
}
