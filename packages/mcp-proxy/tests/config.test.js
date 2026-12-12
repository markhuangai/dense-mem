import assert from "node:assert/strict";
import { mkdtempSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";

import { ConfigError, parseConfig, parseEnvHeaders, parseHeader } from "../src/config.js";

test("parseConfig defaults URL and builds Authorization from env API key", () => {
  const config = parseConfig([], {
    DENSE_MEM_API_KEY: "dm_live_env",
  });

  assert.equal(config.url, "http://127.0.0.1:8080/mcp");
  assert.deepEqual(config.headers, {
    Authorization: "Bearer dm_live_env",
  });
});

test("parseConfig lets CLI auth override env auth", () => {
  const config = parseConfig(["--api-key", "dm_live_cli"], {
    DENSE_MEM_API_KEY: "dm_live_env",
    DENSE_MEM_MCP_AUTHORIZATION: "Bearer env-auth",
  });

  assert.equal(config.headers.Authorization, "Bearer dm_live_cli");
});

test("parseConfig lets explicit Authorization override API key", () => {
  const config = parseConfig(["--api-key", "dm_live_cli", "--authorization", "Bearer explicit"], {});

  assert.equal(config.headers.Authorization, "Bearer explicit");
});

test("parseConfig lets Authorization header override API key", () => {
  const config = parseConfig(
    ["--api-key", "dm_live_cli", "--header", "Authorization: Bearer header-auth"],
    {},
  );

  assert.equal(config.headers.Authorization, "Bearer header-auth");
});

test("parseConfig merges env JSON and CLI headers", () => {
  const config = parseConfig(["--header", "X-Trace: cli", "--api-key", "dm_live_cli"], {
    DENSE_MEM_MCP_HEADERS: JSON.stringify({
      "X-Trace": "env",
      "X-Other": "kept",
    }),
  });

  assert.deepEqual(config.headers, {
    "X-Trace": "cli",
    "X-Other": "kept",
    Authorization: "Bearer dm_live_cli",
  });
});

test("parseConfig requires authorization", () => {
  assert.throws(() => parseConfig([], {}), ConfigError);
});

test("parseConfig rejects whitespace-only API keys", () => {
  assert.throws(() => parseConfig(["--api-key", "   "], {}), /non-empty/);
  assert.throws(() => parseConfig([], { DENSE_MEM_API_KEY: "   " }), /non-empty/);
});

test("parseConfig rejects header injection", () => {
  assert.throws(
    () => parseConfig(["--header", "Authorization: Bearer ok\nX-Bad: yes"], {}),
    /line breaks/,
  );
});

test("parseConfig rejects non-http URLs", () => {
  assert.throws(
    () => parseConfig(["--url", "file:///tmp/mcp", "--api-key", "dm_live_cli"], {}),
    /http or https/,
  );
});

test("parseHeader accepts values containing colons", () => {
  assert.deepEqual(parseHeader("X-Endpoint: http://127.0.0.1:8080/mcp"), [
    "X-Endpoint",
    "http://127.0.0.1:8080/mcp",
  ]);
});

test("parseEnvHeaders accepts a JSON array of header strings", () => {
  assert.deepEqual(parseEnvHeaders(JSON.stringify(["X-One: 1", "X-Two: 2"])), [
    ["X-One", "1"],
    ["X-Two", "2"],
  ]);
});

function keyFixture(t, content) {
  const dir = mkdtempSync(join(tmpdir(), "dense-mem-key-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const path = join(dir, "key");
  writeFileSync(path, content);
  return { dir, path };
}

test("file key accepts one optional LF or CRLF", (t) => {
  for (const ending of ["", "\n", "\r\n"]) {
    const { path } = keyFixture(t, `dm_live_file${ending}`);
    const env = { DENSE_MEM_API_KEY_FILE: path, DENSE_MEM_API_KEY: "dm_live_literal" };
    assert.equal(parseConfig([], env).headers.Authorization, "Bearer dm_live_file");
    assert.equal(env.DENSE_MEM_API_KEY, "dm_live_literal");
  }
});

test("file key follows mounted symlinks", { skip: process.platform === "win32" }, (t) => {
  const { dir, path } = keyFixture(t, "dm_live_file");
  const link = join(dir, "mounted");
  symlinkSync(path, link);
  assert.equal(parseConfig([], { DENSE_MEM_API_KEY_FILE: link }).headers.Authorization, "Bearer dm_live_file");
});

test("file key occupies only the existing environment raw-key precedence slot", (t) => {
  const { path } = keyFixture(t, "dm_live_file");
  const env = { DENSE_MEM_API_KEY_FILE: path, DENSE_MEM_MCP_HEADERS: '{"Authorization":"Bearer json"}' };
  assert.equal(parseConfig([], env).headers.Authorization, "Bearer dm_live_file");
  assert.equal(parseConfig([], { ...env, DENSE_MEM_MCP_AUTHORIZATION: "Bearer full" }).headers.Authorization, "Bearer full");
  for (const args of [["--api-key", "cli"], ["--header", "Authorization: Bearer cli"], ["--authorization", "Bearer cli"]]) {
    assert.equal(parseConfig(args, env).headers.Authorization, "Bearer cli");
  }
});

test("invalid file settings fail closed with static diagnostics despite alternate auth", (t) => {
  const { dir, path } = keyFixture(t, "initial");
  const invalid = ["", " \t", "secret\n\n", "secret\r", "secret\nother", "secret\r\nother", "x".repeat(16385), "dm_live_hidden\0secret", "dm_live_hidden\u0100", Buffer.from([0xff])];
  for (const content of invalid) {
    writeFileSync(path, content);
    assert.throws(() => parseConfig(["--authorization", "Bearer cli"], {
      DENSE_MEM_API_KEY_FILE: path, DENSE_MEM_API_KEY: "literal",
    }), (error) => error instanceof ConfigError && error.message === "DENSE_MEM_API_KEY_FILE must name a readable regular file containing one non-empty API key line of at most 16 KiB.");
  }
  for (const badPath of [dir, join(dir, "missing")]) {
    assert.throws(() => parseConfig([], { DENSE_MEM_API_KEY_FILE: badPath, DENSE_MEM_API_KEY: "literal" }), ConfigError);
  }
  writeFileSync(path, "x".repeat(16384));
  assert.equal(parseConfig([], { DENSE_MEM_API_KEY_FILE: path }).headers.Authorization.length, 16391);
  assert.equal(parseConfig([], { DENSE_MEM_API_KEY_FILE: "", DENSE_MEM_API_KEY: "literal" }).headers.Authorization, "Bearer literal");
  assert.equal(parseConfig(["--help"], { DENSE_MEM_API_KEY_FILE: dir }).help, true);
});
