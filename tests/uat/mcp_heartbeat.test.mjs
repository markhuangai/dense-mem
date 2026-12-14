import assert from "node:assert/strict";
import { once } from "node:events";
import { createServer } from "node:http";
import test from "node:test";
import { assertIdlePostHeartbeat, httpJSON } from "./mcp_heartbeat.mjs";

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
