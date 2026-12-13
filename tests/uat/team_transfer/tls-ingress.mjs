import { createServer as createHTTPS } from "node:https";
import { createServer as createHTTP, request as httpRequest } from "node:http";
import { readFileSync } from "node:fs";

const maximum = 1 << 20;
const counters = { requests: 0, full_replies: 0, held: false, dropped: 0, completed: 0, unavailable: 0, lost: 0 };
let failure = "";
let armed = false;
let heldResponse;

const ingress = createHTTPS({ cert: readFileSync("/transfer/server.pem"), key: readFileSync("/transfer/server.key") }, (request, response) => {
  if (request.method !== "POST" || request.url !== "/source-prefix/instance-transfer/v1") {
    response.writeHead(404, { "cache-control": "no-store" }); response.end(); return;
  }
  counters.requests += 1;
  const sequence = counters.requests;
  if (failure === "/offline") {
    counters.unavailable += 1;
    request.resume();
    response.writeHead(503, { "cache-control": "no-store" }).end();
    return;
  }
  const upstream = httpRequest({ hostname: "server", port: 8080, method: "POST", path: "/instance-transfer/v1", timeout: 25000,
    headers: { "content-type": "application/json", "accept": "application/json" } }, (reply) => {
    const chunks = []; let size = 0;
    reply.on("data", (chunk) => { size += chunk.length; if (size > maximum) { upstream.destroy(); response.destroy(); } else chunks.push(chunk); });
    reply.on("error", () => response.destroy());
    reply.on("end", () => {
      const body = Buffer.concat(chunks);
      const headers = { "cache-control": "no-store", "content-type": "application/json", "content-length": body.length };
      for (const name of ["x-ratelimit-limit", "x-ratelimit-remaining", "x-ratelimit-reset", "retry-after"]) if (reply.headers[name]) headers[name] = reply.headers[name];
      response.writeHead(reply.statusCode, headers);
      if (body.length >= 500000) counters.full_replies += 1;
      if (failure === "/lose" && reply.statusCode === 200 && body.length) {
        counters.lost += 1;
        response.write(body.subarray(0, Math.ceil(body.length / 2)), () => response.destroy());
      } else if (armed && body.length >= 500000 && counters.full_replies === 2) {
        armed = false; counters.held = true; heldResponse = response;
        response.write(body.subarray(0, Math.floor(body.length / 2)));
        process.stdout.write(JSON.stringify({ event: "transfer_fixture_reply_held", sequence, bytes: body.length }) + "\n");
      } else {
        response.end(body); counters.completed += 1;
        process.stdout.write(JSON.stringify({ event: "transfer_fixture_reply_completed", sequence, bytes: body.length, status: reply.statusCode }) + "\n");
      }
    });
  });
  let received = 0;
  request.on("data", (chunk) => { received += chunk.length; if (received > maximum) { upstream.destroy(); response.destroy(); } });
  request.on("aborted", () => upstream.destroy());
  upstream.on("timeout", () => upstream.destroy());
  upstream.on("error", () => { if (!response.headersSent) response.writeHead(502, { "cache-control": "no-store" }); response.end(); });
  request.pipe(upstream);
});
ingress.requestTimeout = 30000;
ingress.headersTimeout = 10000;
ingress.listen(443, "0.0.0.0");

createHTTP((request, response) => {
  if (request.method === "POST" && ["/offline", "/lose", "/online"].includes(request.url)) {
    if (heldResponse || armed) { response.writeHead(409); response.end(); return; }
    failure = request.url === "/online" ? "" : request.url;
  } else if (request.method === "POST" && request.url === "/arm") {
    if (heldResponse) { response.writeHead(409); response.end(); return; }
    counters.full_replies = 0; armed = true;
  } else if (request.method === "POST" && request.url === "/drop") {
    if (!heldResponse) { response.writeHead(409); response.end(); return; }
    heldResponse.destroy(); heldResponse = undefined; counters.held = false; counters.dropped += 1;
  } else if (request.method !== "GET" || request.url !== "/state") {
    response.writeHead(404); response.end(); return;
  }
  response.writeHead(200, { "content-type": "application/json", "cache-control": "no-store" }); response.end(JSON.stringify(counters));
}).listen(9080, "127.0.0.1");
