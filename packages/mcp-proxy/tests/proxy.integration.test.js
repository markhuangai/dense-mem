import assert from "node:assert/strict";
import { spawn, execFileSync } from "node:child_process";
import { mkdtempSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import http from "node:http";
import { fileURLToPath } from "node:url";
import test from "node:test";

import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StdioClientTransport } from "@modelcontextprotocol/sdk/client/stdio.js";

const legacyProtocolVersion = "2025-06-18";

test("proxy forwards stdio MCP requests to Dense-Mem Streamable HTTP", async () => {
  await exerciseProxy({ DENSE_MEM_API_KEY: "dm_live_test" }, "dm_live_test");
});

async function exerciseProxy(env, expectedKey) {
  const requests = [];
  const server = http.createServer(async (req, res) => {
    if (req.method === "GET") {
      res.writeHead(405).end();
      return;
    }

    assert.equal(req.headers.authorization, `Bearer ${expectedKey}`);

    const body = await readBody(req);
    const rpc = JSON.parse(body);
    requests.push(rpc);

    if (!("id" in rpc)) {
      res.writeHead(202).end();
      return;
    }

    const result = resultFor(rpc);

    res.writeHead(200, { "Content-Type": "application/json" });
    res.end(JSON.stringify({ jsonrpc: "2.0", id: rpc.id, result }));
  });

  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  const { port } = server.address();

  const transport = new StdioClientTransport({
    command: process.execPath,
    args: ["bin/dense-mem-mcp-proxy.js"],
    cwd: fileURLToPath(new URL("..", import.meta.url)),
    env: {
      DENSE_MEM_MCP_URL: `http://127.0.0.1:${port}/mcp`,
      ...env,
      ...(process.env.NODE_V8_COVERAGE ? { NODE_V8_COVERAGE: process.env.NODE_V8_COVERAGE } : {}),
    },
    stderr: "pipe",
  });

  let stderr = "";
  transport.stderr?.on("data", (chunk) => {
    stderr += chunk;
  });
  const client = new Client({ name: "dense-mem-proxy-test", version: "0.0.0" });
  const send = transport.send.bind(transport);
  transport.send = (message) => {
    if (message.method === "initialize") {
      message = {
        ...message,
        params: { ...message.params, protocolVersion: legacyProtocolVersion },
      };
    }
    return send(message);
  };

  try {
    await withTimeout(client.connect(transport), 15000, () => stderr);
    const { tools } = await withTimeout(client.listTools(), 15000, () => stderr);
    assert.equal(tools[0].name, "remember");

    assert.deepEqual(requests.map(({ method }) => method), [
      "initialize",
      "notifications/initialized",
      "tools/list",
    ]);
    assert.equal(requests[0].params.protocolVersion, legacyProtocolVersion);
    assert.ok(!stderr.includes(expectedKey));
  } finally {
    await client.close();
    await new Promise((resolve) => server.close(resolve));
  }
}

async function readBody(req) {
  let body = "";
  for await (const chunk of req) {
    body += chunk;
  }
  return body;
}

function resultFor(rpc) {
  if (rpc.method === "tools/list") {
    return {
      tools: [{ name: "remember", description: "Remember", inputSchema: { type: "object" } }],
    };
  }

  return {
    protocolVersion: rpc.params?.protocolVersion ?? "2025-11-25",
    capabilities: { tools: {} },
    serverInfo: { name: "mock-dense-mem", version: "0.0.0" },
  };
}

function withTimeout(promise, timeoutMs, getDiagnostic) {
  let timeout;
  const timeoutPromise = new Promise((_, reject) => {
    timeout = setTimeout(() => {
      reject(new Error(`Timed out waiting for MCP proxy response. stderr: ${getDiagnostic()}`));
    }, timeoutMs);
  });

  return Promise.race([promise, timeoutPromise]).finally(() => clearTimeout(timeout));
}

test("actual stdio CLI reads file key at startup and picks up replacement on restart", async (t) => {
  const dir = mkdtempSync(join(tmpdir(), "dense-mem-wire-key-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const path = join(dir, "key");
  writeFileSync(path, "dm_live_file\r\n");
  let mountedPath = path;
  if (process.platform !== "win32") {
    mountedPath = join(dir, "mounted");
    symlinkSync(path, mountedPath);
  }
  const env = { DENSE_MEM_API_KEY_FILE: mountedPath };
  await exerciseProxy(env, "dm_live_file");
  writeFileSync(path, "dm_live_replaced\n");
  await exerciseProxy(env, "dm_live_replaced");
});

test("actual CLI rejects bad files before any HTTP request without leaking diagnostics", async (t) => {
  const dir = mkdtempSync(join(tmpdir(), "dense-mem-bad-key-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  let requests = 0;
  const server = http.createServer((req, res) => { requests += 1; res.writeHead(500).end(); });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  t.after(() => new Promise((resolve) => server.close(resolve)));
  const path = join(dir, "key");
  const fifo = join(dir, "fifo");
  const invalid = ["", "dm_live_hidden\nextra", "x".repeat(16385), "dm_live_hidden\0secret", "dm_live_hidden\u0100", Buffer.from([0xff])];
  if (process.platform !== "win32") {
    execFileSync("mkfifo", [fifo]);
    invalid.push(null);
  }
  for (const content of invalid) {
    if (content !== null) writeFileSync(path, content);
    const child = spawn(process.execPath, ["bin/dense-mem-mcp-proxy.js"], {
      cwd: fileURLToPath(new URL("..", import.meta.url)),
      env: {
        DENSE_MEM_MCP_URL: `http://127.0.0.1:${server.address().port}/mcp`,
        DENSE_MEM_API_KEY_FILE: content === null ? fifo : path,
        DENSE_MEM_API_KEY: "dm_live_fallback",
        ...(process.env.NODE_V8_COVERAGE ? { NODE_V8_COVERAGE: process.env.NODE_V8_COVERAGE } : {}),
      },
      stdio: ["pipe", "pipe", "pipe"],
    });
    t.after(() => child.kill());
    let stdout = "";
    let stderr = "";
    child.stdout.on("data", (chunk) => { stdout += chunk; });
    child.stderr.on("data", (chunk) => { stderr += chunk; });
    const code = await withTimeout(new Promise((resolve, reject) => {
      child.on("error", reject);
      child.on("close", resolve);
    }), 5000, () => "CLI did not reject invalid file");
    assert.equal(code, 1);
    assert.equal(stdout, "");
    assert.equal(stderr, "Configuration error: DENSE_MEM_API_KEY_FILE must name a readable regular file containing one non-empty API key line of at most 16 KiB.\n");
    assert.equal(requests, 0);
  }
});
