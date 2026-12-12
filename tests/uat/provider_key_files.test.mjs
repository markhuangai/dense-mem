import assert from "node:assert/strict";
import { test } from "node:test";

import { assertProviderStartupOutputProtected, providerKeyFileCommand } from "./provider_key_files.mjs";

const marker = "synthetic-startup-credential-marker";

for (const stream of ["stdout", "stderr"]) {
  test(`startup credential protection rejects a real child's ${stream} exposure`, () => {
    const args = ["-e", `process.${stream}.write(${JSON.stringify(marker)})`];
    assert.throws(() => assertProviderStartupOutputProtected(args, [marker], process.execPath), {
      message: "startup must protect resolved file credentials",
    });
  });
}

test("startup credential protection accepts safe output on both streams", () => {
  assertProviderStartupOutputProtected(["-e", 'process.stdout.write("safe stdout"); process.stderr.write("safe stderr")'], [marker], process.execPath);
});

test("structured command output excludes stderr", () => {
  const output = providerKeyFileCommand(process.execPath, ["-e", 'process.stdout.write("{}"); process.stderr.write("diagnostic")']);
  assert.deepEqual(JSON.parse(output), {});
});

test("command failure never includes captured output in its exception", () => {
  const args = ["-e", `process.stdout.write(${JSON.stringify(marker)}); process.stderr.write(${JSON.stringify(marker)}); process.exitCode = 1`];
  assert.throws(() => assertProviderStartupOutputProtected(args, [marker], process.execPath), {
    message: "provider credential test container operation failed",
  });
});
