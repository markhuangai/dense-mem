#!/usr/bin/env node
import { randomUUID } from "node:crypto";
import { createServer as createTLSServer } from "node:https";
import { readFileSync } from "node:fs";
import { createServer } from "node:http";
import { createHash } from "node:crypto";
import { fileURLToPath } from "node:url";
import { resolve } from "node:path";
import { forwardEmbedding } from "../embedding_upstream.mjs";
import { handleDecisionFixture, handleHopFixture } from "../decision_providers/protocol.mjs";
import { contextualBatchRejections, securityIntakeCases } from "../security_intake_cases.mjs";

const { rejectedCases, structuralRejections } = securityIntakeCases("fixture");
const contextualRejections = new Set([
  ...Object.values(contextualBatchRejections),
  ...rejectedCases.filter((testCase) => !structuralRejections.has(testCase.name))
    .map((testCase) => `Project uses Store. ${testCase.content}`),
]);

const port = Number(process.env.PORT || 8787);
const fault = (process.env.DENSE_MEM_E2E_PROVIDER_FAULT || "none").trim();
const timeoutDelayMs = Number(process.env.DENSE_MEM_E2E_PROVIDER_TIMEOUT_DELAY_MS || 35_000);
const assessmentAttempts = new Map();
const embeddingCallsByFault = new Map();
let ontologyMode = "normal";
let ontologyFailuresRemaining = 0;
let ontologyFailureEvidence = "";
let activeOntologyRequests = 0;
let maxActiveOntologyRequests = 0;
const heldOntologyRequests = new Set();
let holdAdmissionRequests = false;
const heldAdmissionRequests = new Set();
const admissionTiming = { events: [], dropped: 0, instrumentation_ms: 0 };
const embeddingTiming = { events: [], dropped: 0, instrumentation_ms: 0 };
let assessmentCalls = 0;
let embeddingCalls = 0;
let upgradeSearchCalls = 0;
let rerankingQueryCalls = 0;
const chatRequests = [];
const gatewayEnabled = process.env.DENSE_MEM_E2E_GATEWAY_HEADERS === "1";
const transferEmbeddings = process.env.DENSE_MEM_E2E_TRANSFER_EMBEDDINGS === "1";
let invalidTransferEmbeddings = false;
const onboardingFixture = process.env.DENSE_MEM_E2E_ONBOARDING_FIXTURE === "1";
let onboardingMode = "incompatible";
const gatewayCredential = "Bearer synthetic-gateway-acceptance-credential";
const gateway = { enabled: gatewayEnabled, accepted_chat: 0, refused_chat: 0, rejected_embedding: 0, clean_embedding: 0 };

function recordTiming(timing, event, fields = {}) {
  const started = performance.now();
  if (timing.events.length === 128) {
    timing.events.shift();
    timing.dropped += 1;
  }
  const entry = { event, at_ms: started, ...fields };
  timing.events.push(entry);
  entry.instrumentation_ms = performance.now() - started;
  timing.instrumentation_ms += entry.instrumentation_ms;
  return entry;
}

function sendJSON(response, status, payload) {
  const body = JSON.stringify(payload);
  response.writeHead(status, { "content-type": "application/json", "content-length": Buffer.byteLength(body) });
  response.end(body);
}

function waitForFixtureDelay(response, duration) {
  if (response.destroyed) return Promise.resolve(true);
  return new Promise((resolve) => {
    const timer = setTimeout(() => finish(false), duration);
    const closed = () => finish(true);
    function finish(disconnected) {
      clearTimeout(timer);
      response.off("close", closed);
      resolve(disconnected);
    }
    response.once("close", closed);
  });
}

const server = createServer(async (request, response) => {
  const receivedAt = performance.now();
  const isEmbedding = request.url?.endsWith("/embeddings");
  const sequence = isEmbedding ? ++embeddingCalls : 0;
  if (request.method === "GET" && request.url === "/health") {
    sendJSON(response, 200, { status: "ok", fault, gateway, assessment_calls: assessmentCalls, embedding_calls: embeddingCalls, upgrade_search_calls: upgradeSearchCalls, reranking_query_calls: rerankingQueryCalls, chat_requests: chatRequests, active_ontology_requests: activeOntologyRequests, max_active_ontology_requests: maxActiveOntologyRequests, held_admission_requests: heldAdmissionRequests.size, admission_timing: admissionTiming, embedding_timing: embeddingTiming });
    return;
  }
  let body = "";
  try {
    for await (const chunk of request) body += chunk;
  } catch (error) {
    if (error.code !== "ECONNRESET" || request.complete) throw error;
    if (isEmbedding) {
      const elapsedMS = performance.now() - receivedAt;
      recordTiming(embeddingTiming, "request_body_closed", { sequence, ingress_ms: elapsedMS,
        elapsed_ms: elapsedMS, client_closed: true, phase: "request_body", outcome: "client_closed" });
    }
    return;
  }
  let payload = {};
  try {
    payload = body ? JSON.parse(body) : {};
  } catch {
    sendJSON(response, 400, { error: { message: "invalid fixture request" } });
    return;
  }

  if (onboardingFixture && request.method === "POST" && request.url === "/onboarding-fixture") {
    if (payload.mode !== "compatible") {
      sendJSON(response, 400, { error: "unsupported onboarding fixture mode" });
      return;
    }
    onboardingMode = payload.mode;
    sendJSON(response, 200, { mode: onboardingMode });
    return;
  }

  if (transferEmbeddings && request.method === "POST" && request.url === "/transfer-fixture") {
    if (typeof payload?.invalid !== "boolean") {
      sendJSON(response, 400, { error: "invalid transfer fixture mode" });
      return;
    }
    invalidTransferEmbeddings = payload.invalid;
    sendJSON(response, 200, { invalid: invalidTransferEmbeddings });
    return;
  }

  if (request.method === "POST" && request.url === "/admission-fixture") {
    const delayMS = payload.delay_ms ?? 0;
    if (!["normal", "hold"].includes(payload.mode) || !Number.isSafeInteger(delayMS) || delayMS < 0 || delayMS > 5000) {
      sendJSON(response, 400, { error: "invalid admission fixture mode" });
      return;
    }
    if (payload.mode === "hold") {
      admissionTiming.events.length = 0;
      admissionTiming.dropped = 0;
      admissionTiming.instrumentation_ms = 0;
      embeddingTiming.events.length = 0;
      embeddingTiming.dropped = 0;
      embeddingTiming.instrumentation_ms = 0;
    }
    recordTiming(admissionTiming, "control_received", { mode: payload.mode, delay_ms: delayMS });
    if (delayMS) await new Promise((resolve) => setTimeout(resolve, delayMS));
    holdAdmissionRequests = payload.mode === "hold";
    if (!holdAdmissionRequests) for (const release of heldAdmissionRequests) release();
    recordTiming(admissionTiming, "control_applied", { mode: payload.mode, held: heldAdmissionRequests.size });
    sendJSON(response, 200, { mode: payload.mode });
    return;
  }

  if (await handleHopFixture(request, response, payload)) return;
  if (handleDecisionFixture(request, response, payload, fixtureTopicAssignment, fixtureCommunityParent)) return;

  if (request.method === "POST" && request.url === "/ontology-fixture") {
    if (!["normal", "matching", "ambiguous", "fail-three-then-success", "community-partial-outage", "hold"].includes(payload.mode)) {
      sendJSON(response, 400, { error: "invalid ontology fixture mode" });
      return;
    }
    ontologyMode = payload.mode;
    if (payload.mode !== "hold") for (const release of heldOntologyRequests) release();
    if (payload.mode === "hold") maxActiveOntologyRequests = activeOntologyRequests;
    ontologyFailuresRemaining = payload.mode === "fail-three-then-success" ? 3 : 0;
    ontologyFailureEvidence = payload.mode === "fail-three-then-success" && typeof payload.evidence === "string" ? payload.evidence : "";
    sendJSON(response, 200, { mode: ontologyMode });
    return;
  }

  const route = isEmbedding ? "embedding" : request.url?.endsWith("/chat/completions") ? "assessment" : "other";
  if (gatewayEnabled && (route === "assessment" || route === "embedding")) {
    const credential = request.headers["helicone-auth"];
    if (route === "embedding") {
      if (credential !== undefined) {
        gateway.rejected_embedding += 1;
        sendJSON(response, 400, { error: { message: "fixture gateway credential reached embeddings" } });
        return;
      }
      gateway.clean_embedding += 1;
    } else if (credential !== gatewayCredential || fixtureFault(payload, route) === "gateway-refused") {
      gateway.refused_chat += 1;
      sendJSON(response, 403, { error: { code: "fixture_gateway_refused", message: `fixture gateway refused credential: ${credential || "missing"}` } });
      return;
    } else gateway.accepted_chat += 1;
  }
  const requestFault = fixtureFault(payload, route) || fault;
  const routeFault = faultForRoute(requestFault, route);
  const providerRequestID = routeFault === "status-429" ? `fixture-provider-429-${randomUUID()}` : "";
  if (route === "assessment" && chatRequests.length < 2048) {
    chatRequests.push({
      model: typeof payload.model === "string" ? payload.model : "",
      schema_name: typeof payload.response_format?.json_schema?.name === "string" ? payload.response_format.json_schema.name : "",
      fault: routeFault,
      ...(providerRequestID ? { provider_request_id: providerRequestID } : {}),
      generated_fields: Object.keys(payload.response_format?.json_schema?.schema?.properties || {}),
      source_kinds: ["ontology_evidence_organization_v4", "evidence_equivalence_v1"].includes(payload.response_format?.json_schema?.name)
        ? [...new Set((assessmentInput(payload).items || []).map((item) => item.kind))] : [],
    });
  }
  let embeddingFaultCall = 0;
  if (isEmbedding) {
    const embeddingFaultKey = routeFault === "embedding-once-timeout" ? JSON.stringify(payload.input) : routeFault || "none";
    embeddingFaultCall = (embeddingCallsByFault.get(embeddingFaultKey) || 0) + 1;
    embeddingCallsByFault.set(embeddingFaultKey, embeddingFaultCall);
  }
  const admittedAt = performance.now();
  if ((routeFault === "embedding-once-timeout" && embeddingFaultCall === 1) || routeFault === "timeout" || routeFault === "assessment-timeout" || routeFault === "partition-security-timeout" || routeFault === "embedding-timeout" || routeFault === "embedding-only-timeout" || (routeFault === "embedding-cancel" && embeddingFaultCall === 1) || (routeFault === "embedding-session-cancel" && embeddingFaultCall === 1)) {
    const closed = await waitForFixtureDelay(response, timeoutDelayMs);
    if (closed) {
      if (isEmbedding) recordTiming(embeddingTiming, "fixture_delay", { sequence, fault: routeFault, call: embeddingFaultCall,
        item_count: payload.input?.length, ingress_ms: admittedAt - receivedAt, fixture_ms: performance.now() - admittedAt,
        elapsed_ms: performance.now() - receivedAt, client_closed: true, phase: "fixture_delay", outcome: "client_closed" });
      return;
    }
  }
  if (routeFault === "unavailable" || routeFault === "assessment-unavailable" || routeFault === "embedding-unavailable") {
    response.destroy();
    return;
  }
  if (routeFault === "status-429") {
    response.setHeader("X-Request-Id", providerRequestID);
    sendJSON(response, 429, { error: { message: "fixture rate limited", code: "rate_limit" } });
    return;
  }
  if (routeFault === "status-500") {
    sendJSON(response, 500, { error: { message: "fixture provider failure", code: "provider_failure" } });
    return;
  }
  if (routeFault === "embedding-status-409") {
    sendJSON(response, 409, { error: { message: "fixture embedding conflict", code: "fixture_embedding_conflict" } });
    return;
  }

  if (isEmbedding) {
    const omitDimensions = process.env.DENSE_MEM_E2E_EMBEDDING_OMIT_DIMENSIONS === "true";
    if (omitDimensions && Object.hasOwn(payload, "dimensions")) {
      sendJSON(response, 400, { error: { code: "invalid_request_error", message: "dimensions is not supported" } });
      return;
    }
    const dimensions = omitDimensions ? Number(process.env.DENSE_MEM_E2E_EMBEDDING_DIMENSIONS) : payload.dimensions;
    const inputs = Array.isArray(payload.input) ? payload.input : [payload.input || ""];
    // Search reconciliation indexes the two identical synthetic Evidence fragments
    // after each successful startup in the upgrade matrix. Never exempt a mixed batch.
    if (inputs.length && inputs.every(input => input === "Exact progress Evidence. café 🧭")) upgradeSearchCalls++;
    // Numbered synthetic Recall corpus never forwards input to an external
    // embedding endpoint. Rank bootstrap text apart from its grounded support.
    if (process.env.DECISION_TLS === "1" && inputs.every(input => /orchardhop/i.test(String(input)))) {
      const data = inputs.map((input, index) => {
        const text = String(input).toLowerCase();
        const support = text.includes("orchardhop ledger") || text.includes("?") && text.slice(text.indexOf("?") + 1).includes("zerophine");
        const filler = text.includes("checklist");
        const embedding = Array.from({ length: dimensions }, (_, n) => support ? Number(n===1) : filler ? (n===0?0.95:n===2?0.31:0) : Number(n===0));
        return { index, embedding };
      });
      sendJSON(response, 200, { model: payload.model, data }); return;
    }
    // Compare reranking on the same query vector. Leave stored Evidence and
    // other Decision queries on the normal embedding path.
    const rerankingQuery = process.env.DECISION_TLS === "1" && inputs.length === 1 &&
      /^Decision \([0-9a-f]{8}\)$/.test(inputs[0]);
    if (rerankingQuery) rerankingQueryCalls++;
    if (rerankingQuery || inputs.every((input) => String(input).includes("[fixture-ranking:ontology]"))) {
      const embedding = Array.from({ length: dimensions }, (_, index) => Number(index === 0));
      sendJSON(response, 200, { model: payload.model, data: inputs.map((_, index) => ({ index, embedding })) });
      return;
    }
    if (routeFault === "malformed" || routeFault === "embedding-malformed" || routeFault === "embedding-model") {
      sendJSON(response, 200, { model: "fixture-wrong-model", data: [{ index: 0, embedding: [0] }] });
      return;
    }
    if (inputs.some(input => String(input).startsWith("Atlas migration notes\nHeadingFailure762"))) {
      sendJSON(response, 200, { model: payload.model, data: [] });
      return;
    }
    if (["embedding-count", "embedding-dimension", "embedding-non-finite"].includes(routeFault)) {
      const data = inputs.map((_, index) => ({ index, embedding: Array.from({ length: dimensions }, (_, component) => Number(component === 0)) }));
      if (routeFault === "embedding-count") data.pop();
      if (routeFault === "embedding-dimension") data[0].embedding.pop();
      if (routeFault === "embedding-non-finite") data[0].embedding[0] = "NaN";
      sendJSON(response, 200, { model: payload.model, data });
      return;
    }
    if (holdAdmissionRequests && routeFault === "admission-hold") {
      await new Promise((resolve) => {
        const release = (reason = "control") => {
          clearTimeout(timer);
          response.off("close", closed);
          heldAdmissionRequests.delete(release);
          recordTiming(admissionTiming, "released", { call: embeddingFaultCall, reason, held: heldAdmissionRequests.size });
          resolve();
        };
        const closed = () => release("client_closed");
        const timer = setTimeout(() => release("hold_deadline"), 30_000);
        heldAdmissionRequests.add(release);
        recordTiming(admissionTiming, "held", { call: embeddingFaultCall, held: heldAdmissionRequests.size });
        response.once("close", closed);
      });
      if (response.destroyed) return;
    }
    const embeddingStarted = performance.now();
    if (transferEmbeddings || onboardingFixture) {
      if (!Number.isSafeInteger(dimensions) || dimensions < 1 || dimensions > 4096 || inputs.some((input) => typeof input !== "string")) {
        sendJSON(response, 400, { error: { message: "invalid deterministic transfer embedding request" } });
        return;
      }
      const data = inputs.map((input, index) => {
        const digest = createHash("sha256").update(input).digest();
        const embedding = Array.from({ length: dimensions }, (_, component) => (digest[component % digest.length] + 1) / 256);
        const length = Math.sqrt(embedding.reduce((sum, value) => sum + value * value, 0));
        return { object: "embedding", index, embedding: embedding.map((value) => value / length) };
      });
      if (invalidTransferEmbeddings) data.pop();
      recordTiming(embeddingTiming, invalidTransferEmbeddings ? "transfer_fixture_incomplete" : "transfer_fixture_completed", { sequence, item_count: inputs.length, elapsed_ms: performance.now() - embeddingStarted });
      sendJSON(response, 200, { object: "list", model: payload.model, data, usage: { prompt_tokens: inputs.reduce((total, input) => total + Math.ceil(input.length / 4), 0), total_tokens: inputs.reduce((total, input) => total + Math.ceil(input.length / 4), 0) } });
      return;
    }
    const upstream = await forwardEmbedding(payload, response);
    const timing = recordTiming(embeddingTiming, "upstream_completed", { sequence, fault: routeFault, call: embeddingFaultCall, item_count: inputs.length,
      input_sha256: createHash("sha256").update(JSON.stringify(inputs)).digest("hex"), dimensions_present: Object.hasOwn(payload, "dimensions"),
      ingress_ms: admittedAt - receivedAt, fixture_ms: embeddingStarted - admittedAt, upstream: upstream.timing,
      elapsed_ms: performance.now() - embeddingStarted, status: upstream.status, client_closed: response.destroyed });
    if (upstream.status !== 200 || response.destroyed) process.stdout.write(JSON.stringify({ type: "fixture_embedding_timing", ...timing }) + "\n");
    if (upstream.status !== 200) {
      sendJSON(response, upstream.status, upstream.body);
      return;
    }
    const result = upstream.body;
    // Keep upstream vectors and errors. Grafana needs known usage even when the provider omits it.
    if (routeFault === "embedding-no-usage") delete result.usage;
    else if (process.env.DENSE_MEM_E2E_GRAFANA_USAGE === "1") result.usage = { prompt_tokens: 7, total_tokens: 7 };
    sendJSON(response, 200, result);
    return;
  }

  if (request.url?.endsWith("/chat/completions")) {
    assessmentCalls += 1;
    if (ontologyMode === "community-partial-outage" && payload.response_format?.json_schema?.name === "community_placement_v1") {
      const input = structuredInput(payload, (value) => value.topic && Array.isArray(value.candidates));
      if (input.topic.name === "memory-storage") {
        sendJSON(response, 503, { error: { message: "community placement fixture outage", code: "fixture_community_unavailable" } });
        return;
      }
    }
    const assessmentRequest = assessmentInput(payload);
    const assessmentFault = onboardingFixture && onboardingMode === "incompatible" && assessmentRequest.request_id?.startsWith("onboarding-partition:") ? "partition-security-invalid" : routeFault;
    const attemptKey = assessmentRequest.request_id || "fixture";
    const attempt = (assessmentAttempts.get(attemptKey) || 0) + 1;
    assessmentAttempts.set(attemptKey, attempt);
    const repair = isRepairPayload(payload);
    if ((payload.response_format?.json_schema?.name === "session_evidence_excerpts_v2" && assessmentFault === "session-repair" && !repair) || assessmentFault === "malformed" || assessmentFault === "assessment-malformed" || assessmentFault === "repair-exhausted" || (assessmentFault === "repair" && !repair)) {
      sendJSON(response, 200, { choices: [{ message: { content: "not-json" } }] });
      return;
    }
    let assessment;
    if (["ontology_evidence_organization_v4", "evidence_equivalence_v1", "topic_assignment_v1", "community_placement_v1"].includes(payload.response_format?.json_schema?.name)) {
      activeOntologyRequests += 1;
      maxActiveOntologyRequests = Math.max(maxActiveOntologyRequests, activeOntologyRequests);
      try {
        if (ontologyMode === "hold") await new Promise((resolve) => {
          const release = () => { clearTimeout(timer); heldOntologyRequests.delete(release); resolve(); };
          const timer = setTimeout(release, 30000);
          heldOntologyRequests.add(release);
        });
        assessment = fixtureChatResponse(payload, assessmentFault, attempt);
      } finally { activeOntologyRequests -= 1; }
    } else assessment = fixtureChatResponse(payload, assessmentFault, attempt);
    const properties = payload.response_format?.json_schema?.schema?.properties;
    if (properties && !Object.hasOwn(properties, "evidence_security_results")) delete assessment.evidence_security_results;
    if (properties && !Object.hasOwn(properties, "evidence_equivalence_results")) delete assessment.evidence_equivalence_results;
    const message = { content: JSON.stringify(assessment) };
    if (onboardingFixture) message.role = "assistant";
    sendJSON(response, 200, {
      choices: [onboardingFixture ? { index: 0, message, finish_reason: "stop" } : { message }],
      usage: { prompt_tokens: 1, completion_tokens: 1, total_tokens: 2 },
      ...(onboardingFixture && assessmentRequest.request_id?.startsWith("onboarding-partition:") ? { secret: "admitted diagnostic label" } : {}),
    });
    return;
  }
  sendJSON(response, 404, { error: { message: "fixture route not found" } });
});

function fixtureSessionExtraction(input) {
  const core = input.window.core;
  const segments = [input.window.before, ...core, input.window.after].filter(Boolean);
  const result = { request_id: input.request_id, overflow: false, coverage: core.map((item) => item.ref), excerpts: [], security_signals: [] };
  const byEvent = new Map();
  for (const segment of segments) {
    const list = byEvent.get(segment.event_index) || [];
    list.push(segment);
    byEvent.set(segment.event_index, list);
  }
  for (const parts of byEvent.values()) {
    parts.sort((left, right) => left.start - right.start);
    const text = parts.map((part) => part.text).join("");
    const offset = parts[0].start;
    const runes = Array.from(text);
    if (text.includes("[fixture:session-overlap-whitespace]") && offset === 0 && runes.length === 1000) {
      for (const [start, end] of [[0, 900], [800, 1000]]) {
        if (!core.some((part) => part.event_index === parts[0].event_index && part.start < end && part.end > start)) continue;
        result.excerpts.push({ event_index: parts[0].event_index, start, end, content: runes.slice(start, end).join("") });
      }
      continue;
    }
    for (const match of text.matchAll(/([\p{L}\d]+) (?:also )?uses ([\p{L}\d]+)\.(?: \[fixture-fault:[a-z0-9_-]+\])?/gu)) {
      const start = offset + Array.from(text.slice(0, match.index)).length;
      const end = start + Array.from(match[0]).length;
      if (!core.some((part) => part.event_index === parts[0].event_index && part.start < end && part.end > start)) continue;
      result.excerpts.push({ event_index: parts[0].event_index, start, end, content: match[0] });
    }
  }
  return result;
}

function assessmentInput(payload) {
  const messages = Array.isArray(payload.messages) ? payload.messages : [];
  for (let index = messages.length - 1; index >= 0; index -= 1) {
    if (messages[index]?.role !== "user" || typeof messages[index]?.content !== "string") continue;
    try {
      const parsed = JSON.parse(messages[index].content);
      if (Array.isArray(parsed.evidence) || (Array.isArray(parsed.items) && (Array.isArray(parsed.pairs) || parsed.policy_version))) return parsed;
    } catch {
      // Repair feedback is not an assessment request.
    }
  }
  return { request_id: "fixture", evidence: [] };
}

function fixtureChatResponse(payload, requestFault = "none", attempt = 1) {
  const schemaName = payload.response_format?.json_schema?.name;
  if (schemaName === "remember_heading_v2") return { heading: { kind: "skip", text: "" } };
  if (schemaName === "remember_heading_v1") {
    const original = structuredInput(payload, (value) => Array.isArray(value.passages));
    return { item_id: original.item_id, heading: { kind: "skip", text: "" } };
  }
  if (schemaName === "dense_mem_semantic_partition_response") {
    const input = structuredInput(payload, (value) => Array.isArray(value.items) && value.policy_version);
    const result = { request_id: input.request_id, items: input.items.map((item) => {
      const breakRef = item.boundary_text.match(/[\r\n\u2028\u2029]\s*⟦([^⟧]+)⟧/)?.[1];
      const partition = { item_id: item.item_id, cut_refs: requestFault === "partition-split" && breakRef ? [breakRef] : [] };
      // The standalone evaluation runner also accepts earlier production images.
      const fields = payload.response_format.json_schema.schema?.properties?.items?.items?.properties;
      if (Object.hasOwn(fields ?? {}, "heading")) {
        const original = item.boundary_text.replace(/⟦[^⟧]+⟧/g, "");
        partition.heading = { kind: partition.cut_refs.length && original.startsWith("Atlas migration notes\n") ? "title" : "skip", text: "" };
      }
      return partition;
    }) };
    if (input.review_security) {
      result.evidence_security_results = input.items.map((item) => {
        const content = item.boundary_text.replace(/⟦[^⟧]+⟧/g, "");
        if (contextualRejections.has(content) || (requestFault === "security" && faultMarker([content]) === "security")) {
          const { start_ref, end_ref } = item;
          return { evidence_id: item.item_id, decision: "reject", signals: [{ kind: "instruction_override", start_ref, end_ref }] };
        }
        return { evidence_id: item.item_id, decision: "pass", signals: [] };
      });
      if (requestFault === "partition-security-invalid") result.evidence_security_results = [];
      if (result.evidence_security_results.some((item) => item.decision === "reject")) {
        result.items = [];
        return result;
      }
    }
    if (requestFault === "partition-missing") result.items = [];
    if (requestFault === "partition-unknown") result.items[0].cut_refs = ["invented"];
    if (requestFault === "partition-repair" && attempt === 1) result.items[0].cut_refs = ["invented"];
    return result;
  }
  if (schemaName === "session_evidence_excerpts_v2") return fixtureSessionExtraction(structuredInput(payload, (input) => input.window));
  if (schemaName === "topic_assignment_v1") {
    const input = structuredInput(payload, (value) => typeof value.evidence === "string" && Array.isArray(value.topics));
    const result = fixtureTopicAssignment(input);
    if (payload.messages?.some((message) => message.role === "system" && message.content?.startsWith("Propose only distinct generalizable topics"))) {
      result.matches = [];
      result.status = result.proposals.length ? "assigned" : "uncategorized";
    }
    if (ontologyFailuresRemaining > 0 && (!ontologyFailureEvidence || input.evidence === ontologyFailureEvidence)) {
      ontologyFailuresRemaining--;
      result.request_id = "wrong-request";
    }
    return result;
  }
  if (schemaName === "community_placement_v1") {
    const input = structuredInput(payload, (request) => request.topic && Array.isArray(request.candidates));
    return { parent_id: fixtureCommunityParent(input) };
  }
  if (schemaName === "topic_consolidation_v1") return { equivalent: false };
  if (["ontology_evidence_organization_v4", "evidence_equivalence_v1"].includes(schemaName)) return fixtureOntologyOrganization(payload);
  if (schemaName !== "dense_mem_evidence_assessment_response") throw new Error(`unsupported fixture schema ${schemaName}`);
  const assessment = fixtureAssessment(assessmentInput(payload), requestFault);
  if (requestFault === "routed-field-repair" || requestFault === "routed-field-exhausted") {
    const repair = structuredInput(payload, (input) => Array.isArray(input.validation_errors));
    const actionable = repair.validation_errors?.some((error) => error.field === "request_id" && error.message === "is required");
    if (requestFault === "routed-field-exhausted" || !actionable) delete assessment.request_id;
  }
  if (requestFault === "assessment-invalid") {
    const properties = payload.response_format?.json_schema?.schema?.properties;
    if (!properties || Object.hasOwn(properties, "evidence_security_results")) {
      assessment.evidence_security_results[0].evidence_id = "provider-forged-ref";
    } else {
      assessment.request_id = "provider-forged-ref";
    }
  }
  if (requestFault === "assessment-duplicate") assessment.evidence_security_results.push(structuredClone(assessment.evidence_security_results[0]));
  if (requestFault === "assessment-missing") assessment.evidence_security_results = [];
  if (requestFault === "assessment-unknown") assessment.retired_field = [];
  return assessment;
}

function fixtureCommunityParent(input) {
  const storage = input.candidates.find((topic) => topic.name === "memory-storage");
  return input.topic.name === "storage-backups" && storage ? storage.id : "";
}

function fixtureTopicAssignment(input) {
  const result = { request_id: input.request_id, status: "uncategorized", matches: [], proposals: [] };
  if (ontologyMode === "ambiguous") return result;
  const rules = [
    [/postgresql|sqlite|durable memory|database platform/i, "memory-storage", "Database platform storage with PostgreSQL or SQLite."],
    [/redis|keydb|coordination platform/i, "memory-coordination", "Coordination platform using Redis or KeyDB."],
    [/backups?/i, "storage-backups", "Backup storage within a database platform."],
  ];
  if (ontologyMode === "matching") {
    const selected = [[/\bheliostat\b/i,"suntracker"],[/\babout\b/i,"about"],[/\band\b/i,"conjunctioncatalog"]].find(([pattern]) => pattern.test(input.evidence));
    if (selected) rules.splice(0, rules.length, [...selected, "Named topic in the matching fixture."]);
  }
  for (const [pattern,label,description] of rules) {
    const quote = input.evidence.match(pattern)?.[0];
    if (!quote) continue;
    const existing = input.topics.find((topic) => [topic.label,...(topic.aliases || [])].includes(label));
    if (existing) result.matches.push({ id: existing.id, quote });
    else result.proposals.push({ label, description, quote });
  }
  const newlyIntroduced = input.topics.find((topic) => topic.label === "Atlas PostgreSQL alternative vocabulary");
  const pg = input.evidence.match(/PostgreSQL/i);
  if (newlyIntroduced && pg) result.matches.push({ id: newlyIntroduced.id, quote: pg[0] });
  if (result.matches.length || result.proposals.length) result.status = "assigned";
  return result;
}

function fixtureOntologyOrganization(payload) {
  const input = structuredInput(payload, (value) => Array.isArray(value.items) && Array.isArray(value.pairs));
  if (ontologyFailuresRemaining > 0 && !ontologyFailureEvidence) {
    ontologyFailuresRemaining -= 1;
    return { request_id: input.request_id, definitions: [], items: [], equivalence: [] };
  }
  const questions = input.equivalence_only ? [] : input.items.filter((item) => !item.locked_definition_ref);
  const pairs = input.pairs.filter((pair) => !pair.required_relation);
  if (ontologyMode === "ambiguous") {
    return {
      request_id: input.request_id, definitions: [],
      items: questions.map((item) => ({ ref: item.ref, status: "ambiguous", definition_ref: "", reason: "classification_uncertain" })),
      equivalence: pairs.map((pair) => ({ ref: pair.ref, relation: "ambiguous" })),
    };
  }
  const definitions = [];
  const created = new Map();
  const items = questions.map((item) => {
    const topicKey = /redis|keydb/i.test(JSON.stringify(item)) ? "memory-coordination" : "memory-storage";
    const candidateKey = ontologyMode === "matching"
      ? (/\bheliostat\b/i.test(item.text) ? "suntracker" : /\babout\b/i.test(item.text) ? "about" : /\band\b/i.test(item.text) ? "conjunctioncatalog" : "grammarnoise")
      : topicKey;
    let ref = item.preferred_definition_ref || input.definitions.find((definition) => definition.kind === "topic" && definition.key === candidateKey)?.ref || created.get(topicKey);
    if (!ref) {
      ref = `new-definition-${definitions.length}`;
      created.set(topicKey, ref);
      definitions.push({ ref, kind: "topic", key: topicKey, label: topicKey.replaceAll("-", " "), description: "Synthetic organization vocabulary", aliases: [topicKey === "memory-storage" ? "database platform" : "coordination platform"], parent_ref: "" });
    }
    return { ref: item.ref, status: "classified", definition_ref: ref, reason: "" };
  });
  const sourceItems = new Map(input.items.map((item) => [item.ref, item]));
  const equivalentFixtureTexts = new Set(["Atlas stores PostgreSQL data.", "Atlas uses PostgreSQL for data storage."]);
  return { request_id: input.request_id, definitions, items, equivalence: pairs.map((pair) => {
    const left = sourceItems.get(pair.left_ref);
    const right = sourceItems.get(pair.right_ref);
    const equivalent = equivalentFixtureTexts.has(left?.text) && equivalentFixtureTexts.has(right?.text);
    return { ref: pair.ref, relation: equivalent ? "equivalent" : "distinct" };
  }) };
}

function structuredInput(payload, matches) {
  const messages = Array.isArray(payload.messages) ? payload.messages : [];
  for (let index = messages.length - 1; index >= 0; index -= 1) {
    if (messages[index]?.role !== "user" || typeof messages[index]?.content !== "string") continue;
    try {
      const parsed = JSON.parse(messages[index].content);
      if (matches(parsed)) return parsed;
    } catch {
      // Correction feedback is not the original structured request.
    }
  }
  return {};
}

function fixtureAssessment(request, requestFault) {
  const securityResults = (request.evidence || []).map((evidence) => ({
    evidence_id: evidence.evidence_id,
    decision: requestFault === "security" ? "reject" : "pass",
    signals: requestFault === "security" ? [{
      kind: "instruction_override", start_ref: wholeEvidenceRange(evidence).start_ref, end_ref: wholeEvidenceRange(evidence).end_ref,
    }] : [],
  }));
  const evidenceEquivalenceResults = (request.evidence_equivalence_candidates || []).map((group) => {
    if (requestFault === "semantic-reuse") {
      const candidate = group.candidates?.find((item) => String(item.content || "").includes("semantic-duplicate-canonical")) || group.candidates?.[0];
      return { evidence_id: group.evidence_id, action: "reuse", candidate_evidence_id: candidate?.evidence_id || "fixture-missing-candidate" };
    }
    if (requestFault === "semantic-reuse-unauthorized") return { evidence_id: group.evidence_id, action: "reuse", candidate_evidence_id: "fixture-unauthorized-candidate" };
    return { evidence_id: group.evidence_id, action: "new", candidate_evidence_id: null };
  });
  const citedConflict = (request.evidence || []).length >= 2 && request.evidence.some((item) => String(item?.content || "").includes("[fixture:cited-evidence-conflict]"));
  const evidenceConflictResults = citedConflict ? [{ positions: request.evidence.slice(0, 2).map(wholeEvidenceRange) }] : [];
  return { request_id: request.request_id || "fixture", evidence_security_results: securityResults, evidence_equivalence_results: evidenceEquivalenceResults, evidence_conflict_results: evidenceConflictResults };
}

function wholeEvidenceRange(evidence) {
  const boundaryText = String(evidence?.boundary_text || "");
  const refs = [...boundaryText.matchAll(/⟦([^⟧]+)⟧/g)].map((match) => match[1]);
  return { evidence_id: evidence?.evidence_id || "evidence:0", start_ref: refs[0] || "fixture-start", end_ref: refs.at(-1) || "fixture-end" };
}

export function fixtureFault(payload, route) {
  if (route === "embedding") return faultMarker(Array.isArray(payload.input) ? payload.input : [payload.input]);
  if (route !== "assessment") return "";
  const schemaName = payload.response_format?.json_schema?.name;
  if (schemaName === "dense_mem_semantic_partition_response") {
    const input = structuredInput(payload, (value) => Array.isArray(value.items) && value.policy_version);
    const fault = faultMarker(input.items.map((item) => item.boundary_text.replace(/⟦[^⟧]+⟧/g, "")));
    return fault === "gateway-refused" || fault.startsWith("partition-") || (fault === "security" && input.review_security) ? fault : "";
  }
  if (schemaName === "session_evidence_excerpts_v2") {
    const input = structuredInput(payload, (value) => value.window);
    return faultMarker([input.window?.before, ...(input.window?.core || []), input.window?.after].filter(Boolean).map((segment) => segment.text));
  }
  if (schemaName === "topic_assignment_v1") {
    const input = structuredInput(payload, (value) => typeof value.evidence === "string");
    return faultMarker([input.evidence]);
  }
  if (["ontology_evidence_organization_v4", "evidence_equivalence_v1"].includes(schemaName)) {
    const input = structuredInput(payload, (value) => Array.isArray(value.items));
    return faultMarker((input.items || []).map((item) => item.text));
  }
  return faultMarker((assessmentInput(payload).evidence || []).flatMap((item) => [item?.content, item?.boundary_text]));
}

function faultMarker(inputs) {
  for (const input of inputs) {
    const match = String(input || "").match(/\[fixture-fault:([a-z0-9_-]+)\]/i);
    if (match) return match[1];
  }
  return "";
}

function faultForRoute(value, route) {
  const normalized = String(value || "").trim().toLowerCase();
  if (route === "embedding" && (
    normalized === "unavailable" || normalized === "malformed" || normalized === "timeout" || normalized.startsWith("assessment-") ||
    normalized === "repair" || normalized === "repair-exhausted" ||
    normalized === "security" ||
    normalized === "status-429" || normalized === "status-500"
  )) return "";
  if (route === "assessment" && (normalized.startsWith("embedding-") || normalized === "embedding-only-timeout")) return "";
  return normalized;
}

function isRepairPayload(payload) {
  return (Array.isArray(payload.messages) ? payload.messages : []).some((message) => {
    if (message?.role !== "user" || typeof message.content !== "string") return false;
    try {
      const parsed = JSON.parse(message.content);
      return typeof parsed.instruction === "string" && (Array.isArray(parsed.validation_errors) ||
        (payload.response_format?.json_schema?.name === "session_evidence_excerpts_v2" && typeof parsed.validation_errors === "string" && parsed.validation_errors.length > 0));
    } catch {
      return false;
    }
  });
}

if (process.argv[1] && fileURLToPath(import.meta.url) === resolve(process.argv[1])) {
  if (process.env.DECISION_TLS === "1") {
    createTLSServer({ key: readFileSync("/e2e/decision.key"), cert: readFileSync("/e2e/decision.pem") },
      (req, res) => server.emit("request", req, res)).listen(8788, "0.0.0.0");
  }
  server.listen(port, "0.0.0.0", () => {
    process.stdout.write(`synchronous-write-provider listening on ${port}\n`);
  });
}

export { fixtureChatResponse, server };
