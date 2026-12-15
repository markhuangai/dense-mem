import assert from "node:assert/strict";
import { once } from "node:events";
import { createServer } from "node:http";
import test from "node:test";
import { assertIdlePostHeartbeat, assertRecallHeartbeatTiming, httpJSON } from "./mcp_heartbeat.mjs";

function recallTiming(disconnect, embeddingEnd, joinDuration = 2) {
  const outcome = disconnect ? "cancellation" : "success";
  return {
    application_outcome: disconnect ? "cancelled" : "success",
    elapsed_us: 25,
    intervals: [
      { stage: "provider_wait", offset_us: 2, duration_us: 1 },
      { stage: "provider_attempt", offset_us: 3, duration_us: embeddingEnd - 4 },
      { stage: "lexical", offset_us: 1, duration_us: 6 },
      { stage: "lexical", offset_us: 8, duration_us: 12 },
      { stage: "query_embedding", offset_us: 1, duration_us: embeddingEnd - 1, outcome },
      { stage: "join", offset_us: 20, duration_us: joinDuration, outcome },
    ],
  };
}

test("Recall heartbeat accepts either completion order and independently rounded ends", () => {
  for (const disconnect of [false, true]) {
    assertRecallHeartbeatTiming(recallTiming(disconnect, 18, 0), disconnect);
    assertRecallHeartbeatTiming(recallTiming(disconnect, 21), disconnect);
    assertRecallHeartbeatTiming(recallTiming(disconnect, 23), disconnect);
    assert.throws(() => assertRecallHeartbeatTiming(recallTiming(disconnect, 24), disconnect), /embedding finished after join/);
  }
});

test("Recall heartbeat enforces all lexical reads, root containment and required stages", () => {
  const lateRead = recallTiming(false, 18);
  lateRead.intervals.findLast(interval => interval.stage === "lexical").duration_us++;
  assert.throws(() => assertRecallHeartbeatTiming(lateRead, false), /lexical read finished after join/);
  const escaped = recallTiming(false, 23);
  escaped.elapsed_us = 22;
  assert.throws(() => assertRecallHeartbeatTiming(escaped, false), /query_embedding outside Recall root/);
  for (const stage of ["lexical", "query_embedding", "join", "provider_wait", "provider_attempt"]) {
    const timing = recallTiming(false, 18);
    timing.intervals = timing.intervals.filter(interval => interval.stage !== stage);
    assert.throws(() => assertRecallHeartbeatTiming(timing, false), /missing Recall stage/);
  }
});

test("Recall heartbeat rejects downstream work or a successful join after cancellation", () => {
  for (const stage of ["candidate_fetch", "rerank", "space_merge", "related_topics", "feedback_snapshot"]) {
    const timing = recallTiming(true, 18);
    timing.intervals.push({ stage, offset_us: 23, duration_us: 1 });
    assert.throws(() => assertRecallHeartbeatTiming(timing, true), /cancelled join reached/);
  }
  const timing = recallTiming(true, 18);
  timing.intervals.find(interval => interval.stage === "join").outcome = "success";
  assert.throws(() => assertRecallHeartbeatTiming(timing, true), assert.AssertionError);
});

for (const [stall, expected, releases] of [
  ["health headers", /initial health/, 0],
  ["hold body", /at hold/, 1],
  ["reset body", /reset health/, 1],
  ["stream", /at heartbeat/, 1],
  ["release", /at release/, 2],
  ["logs", /operation log/, 1],
  ["cleanup", /cleanup failed/, 1],
  ["both", /at hold.*cleanup failed/, 1],
]) {
  test(`idle POST bounds ${stall} and restores the fixture`, { timeout: 5000 }, async (t) => {
    let holds = 0;
    let resets = 0;
    let correlation;
    const server = createServer(async (request, response) => {
      const json = (value) => response.end(JSON.stringify(value));
      if (request.url === "/health") {
        if (stall === "health headers") return;
        if (holds && stall === "reset body") return response.write("{");
        return json({ held_admission_requests: correlation ? 1 : 0,
          admission_timing: { events: correlation ? [{ event: "held" }] : [] } });
      }
      if (request.url === "/admission-fixture") {
        let data = "";
        for await (const chunk of request) data += chunk;
        if (JSON.parse(data).mode === "hold") {
          holds++;
          if (stall === "hold body" || stall === "both") return response.write("{");
        } else {
          resets++;
          if (stall === "cleanup" || stall === "both" || (stall === "release" && resets === 1)) return;
        }
        return json({});
      }
      if (request.url === "/mcp") {
        correlation = request.headers["x-correlation-id"];
        request.resume();
        response.writeHead(200, { "content-type": "text/event-stream" });
        return response.write(stall === "stream" ? ":" : ":\n\n");
      }
      if (stall === "logs") return response.write("{");
      return json({ data: [
        { correlation_id: correlation, message: "mcp_tool_outcome", attrs: { application_outcome: "cancelled" } },
        { correlation_id: correlation, message: "http_request", attrs: { delivery_stage: "disconnect_observed" } },
      ] });
    });
    server.listen(0, "127.0.0.1");
    await once(server, "listening");
    t.after(() => { server.close(); server.closeAllConnections(); });
    const url = `http://127.0.0.1:${server.address().port}`;
    const fixture = { userURL: url, providerURL: url, apiKey: "fixture", markerFrom: new Date().toISOString(),
      controlJSON: (path, options) => httpJSON(url + path, options) };
    const started = performance.now();
    await assert.rejects(assertIdlePostHeartbeat(fixture, stall !== "release", { timeoutMS: 500, cleanupMS: 250 }), (error) => {
      assert.match(error.message, expected);
      if (stall === "both") assert.equal(error.errors.length, 2);
      return true;
    });
    assert.ok(performance.now() - started < 2500);
    assert.equal(resets, releases);
  });
}
