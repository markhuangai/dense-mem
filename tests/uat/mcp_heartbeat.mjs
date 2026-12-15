import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import { setTimeout as delay } from "node:timers/promises";

export async function assertIdlePostHeartbeat({ providerURL, userURL, apiKey, controlJSON, markerFrom }, disconnect,
  { tool = "remember", timeoutMS = 25_000, cleanupMS = 5_000 } = {}) {
  const correlationID = randomUUID();
  const id = `heartbeat-${randomUUID()}`;
  const signal = AbortSignal.timeout(timeoutMS);
  const controller = new AbortController();
  let stage = "initial health";
  let holdAttempted = false;
  let failure;
  let reader;
  const healthCheck = () => httpJSON(`${providerURL}/health`, { signal });
  const fixtureMode = (mode, requestSignal = signal) => httpJSON(`${providerURL}/admission-fixture`, {
    method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ mode }), signal: requestSignal,
  });
  const started = performance.now();
  try {
    const beforeHold = await healthCheck();
    assert.equal(beforeHold.held_admission_requests, 0, "no previous provider operation may still be held");
    stage = "hold";
    holdAttempted = true;
    await fixtureMode("hold");
    stage = "reset health";
    const reset = await healthCheck();
    assert.equal(reset.held_admission_requests, 0);
    assert(!reset.admission_timing.events.some((event) => event.event === "held"), "hold control must reset stale admission proof");
    stage = "provider admission";
    const pending = fetch(`${userURL}/mcp`, {
      method: "POST",
      signal: AbortSignal.any([signal, controller.signal]),
      headers: { Authorization: `Bearer ${apiKey}`, Accept: "text/event-stream", "Content-Type": "application/json",
        "MCP-Protocol-Version": "2026-07-28", "Mcp-Method": "tools/call", "Mcp-Name": tool, "X-Correlation-ID": correlationID },
      body: JSON.stringify({ jsonrpc: "2.0", id, method: "tools/call", params: { name: tool, arguments: tool === "recall_memory" ? {
        query: "Dense Memory [fixture-fault:admission-hold]", limit: 3,
      } : {
        target_space: "team_shared", idempotency_key: id,
        evidence: [{ content: `Dense-Mem keeps exact Evidence in PostgreSQL. [fixture:heartbeat-${id}] [fixture-fault:admission-hold]`,
          source_type: "manual", force_insert: true }],
      }, _meta: { "io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientCapabilities": {} } } }),
    });
    pending.catch(() => {});
    const observedBy = Date.now() + 10_000;
    let held = false;
    while (!held && Date.now() < observedBy) {
      const health = await healthCheck();
      held = health.held_admission_requests === 1 && health.admission_timing?.events?.some((event) => event.event === "held");
      if (!held) await delay(50, undefined, { signal });
    }
    assert(held, "the real provider operation must be held before reading its idle POST");
    const stillHeld = await healthCheck();
    assert.equal(stillHeld.held_admission_requests, 1, "the provider latch must remain held until the comment is read");
    assert(!stillHeld.admission_timing.events.some((event) => event.event === "released"), "the provider must not fail open on its hold deadline");
    stage = "heartbeat";
    const response = await pending;
    assert.equal(response.status, 200);
    assert.match(response.headers.get("content-type"), /^text\/event-stream/);
    reader = response.body.getReader();
    const readFrame = streamFrames(reader);
    assert.equal(await readFrame(), ":", "idle authenticated POST must flush a complete SDK comment without a progress token");
    const afterComment = await healthCheck();
    assert.equal(afterComment.held_admission_requests, 1);
    assert(!afterComment.admission_timing.events.some((event) => event.event === "released"), "heartbeat must precede provider release");
    if (disconnect) {
      controller.abort();
      reader.releaseLock();
      reader = undefined;
    } else {
      stage = "release";
      await fixtureMode("normal");
      stage = "terminal";
      let terminal;
      for (;;) {
        const frame = await readFrame();
        if (frame === undefined) break;
        if (frame === ":") continue;
        assert.equal(terminal, undefined, "POST must have a single terminal event");
        assert.match(frame, /^event: message\ndata: /);
        terminal = JSON.parse(frame.slice("event: message\ndata: ".length));
        assert.equal(terminal.id, id);
        assert.equal(terminal.error, undefined);
        assert.equal(terminal.result.isError || false, false);
        if (tool === "recall_memory") assert(Array.isArray(terminal.result.structuredContent.results));
        else assert.equal(terminal.result.structuredContent.processing_state, "completed");
      }
      assert(terminal, "heartbeat cannot acknowledge success before the terminal result");
    }
    stage = "operation log";
    const expected = disconnect ? "cancelled" : "success";
    for (let attempt = 0; attempt < 40; attempt += 1) {
      const page = await controlJSON(`/logs?limit=500&sort=timestamp&direction=desc&from=${encodeURIComponent(markerFrom)}`, { method: "GET", signal });
      const rows = (Array.isArray(page.data) ? page.data : []).filter((row) => rowCorrelationID(row) === correlationID);
      const outcome = rows.find((row) => row.message === "mcp_tool_outcome" && row.attrs?.application_outcome === expected);
      const disconnected = rows.some((row) => row.message === "http_request" && row.attrs?.delivery_stage === "disconnect_observed");
      if (outcome && (!disconnect || disconnected)) {
        if (tool === "recall_memory" && (await healthCheck()).held_admission_requests !== 0) {
          await delay(100, undefined, { signal });
          continue;
        }
        console.log(JSON.stringify({ tool, idle_post_heartbeat: true, correlation_id: correlationID, application_outcome: expected }));
        return correlationID;
      }
      await delay(250, undefined, { signal });
    }
    throw new Error(`idle POST lacked correlated protected ${expected} outcome`);
  } catch (cause) {
    const elapsed = Math.round(performance.now() - started);
    failure = new Error(`heartbeat ${correlationID} failed at ${stage} (${elapsed}/${timeoutMS} ms)`, { cause });
    throw failure;
  } finally {
    controller.abort();
    reader?.releaseLock();
    if (holdAttempted) {
      try {
        await fixtureMode("normal", AbortSignal.timeout(cleanupMS));
      } catch (cause) {
        const cleanup = new Error(`heartbeat ${correlationID} cleanup failed (limit ${cleanupMS} ms)`, { cause });
        if (failure) throw new AggregateError([failure, cleanup], `${failure.message}, ${cleanup.message}`);
        throw cleanup;
      }
    }
  }
}

export function assertRecallHeartbeatTiming(timing, disconnect) {
  const { intervals, elapsed_us } = timing;
  const find = name => intervals.find(interval => interval.stage === name);
  const end = interval => interval.offset_us + interval.duration_us;
  const validTime = value => Number.isSafeInteger(value) && value >= 0;
  assert.equal(timing.application_outcome, disconnect ? "cancelled" : "success");
  assert(validTime(elapsed_us), "invalid Recall elapsed time");
  for (const interval of intervals) {
    assert(validTime(interval.offset_us) && validTime(interval.duration_us) && end(interval) <= elapsed_us,
      `${interval.stage} outside Recall root`);
  }
  const embedding = find("query_embedding"), join = find("join");
  const lexical = intervals.filter(interval => interval.stage === "lexical");
  assert(embedding && join && lexical.length && find("provider_wait") && find("provider_attempt"), "missing Recall stage");
  assert(lexical.every(read => end(read) <= join.offset_us), "lexical read finished after join started");
  // Offsets and durations truncate independently, so two equal end times can differ by one microsecond.
  assert(end(embedding) <= end(join) + 1, "embedding finished after join ended");
  assert.equal(join.outcome, disconnect ? "cancellation" : "success");
  if (disconnect) {
    assert.equal(embedding.outcome, "cancellation");
    for (const stage of ["candidate_fetch", "rerank", "space_merge", "related_topics", "feedback_snapshot"]) {
      assert(!find(stage), `cancelled join reached ${stage}`);
    }
  }
}

export function streamFrames(reader) {
  const decoder = new TextDecoder();
  let buffer = "";
  return async () => {
    for (;;) {
      const delimiter = buffer.indexOf("\n\n");
      if (delimiter >= 0) {
        const frame = buffer.slice(0, delimiter);
        buffer = buffer.slice(delimiter + 2);
        return frame;
      }
      const { value, done } = await reader.read();
      if (done) {
        assert.equal(buffer + decoder.decode(), "", "stream ended mid-frame");
        return undefined;
      }
      buffer += decoder.decode(value, { stream: true });
    }
  };
}

export function rowCorrelationID(row) {
  return row?.correlation_id || row?.attrs?.correlation_id || "";
}

export async function httpJSON(url, options) {
  const response = await fetch(url, options);
  const text = await response.text();
  if (!response.ok) {
    throw new Error(`HTTP ${response.status} ${url}: response body redacted`);
  }
  const contentType = (response.headers.get("content-type") ?? "").split(";", 1)[0].trim().toLowerCase();
  if (contentType === "text/event-stream") {
    const data = text.split(/\r?\n/).find((line) => line.startsWith("data:"));
    if (!data) throw new Error("HTTP event stream omitted its JSON-RPC payload");
    return JSON.parse(data.slice("data:".length).trimStart());
  }
  return text ? JSON.parse(text) : {};
}
