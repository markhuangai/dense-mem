import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import { mkdtemp, writeFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";

export async function verifyProviderKeyFiles(project, sourceID) {
  const source = JSON.parse(docker(["inspect", sourceID]))[0];
  assert.equal(source.Config.Labels["com.docker.compose.project"], project);
  const network = process.env.DENSE_MEM_E2E_NETWORK;
  assert(network && Object.hasOwn(source.NetworkSettings.Networks, network), "use only the disposable test network");
  const directory = await mkdtemp(join(tmpdir(), "dense-mem-provider-keys-"));
  const name = `${project.slice(0, 30)}-provider-files-${randomUUID().slice(0, 8)}`;
  const negativeName = `${name}-negative`;
  const keys = ["embedding", "verifier", "decision"].map((role) => `synthetic-file-${role}-${randomUUID()}`);
  let child = "";
  let negative = "";
  try {
    const requiredSourceFields = new Set([
      "POSTGRES_DSN", "POSTGRES_HOST", "POSTGRES_PORT", "POSTGRES_USER",
      "POSTGRES_PASSWORD", "POSTGRES_DB", "POSTGRES_SSLMODE",
      "AI_API_EMBEDDING_MODEL", "AI_API_EMBEDDING_DIMENSIONS",
    ]);
    const environment = new Map(source.Config.Env.flatMap((entry) => {
      const index = entry.indexOf("=");
      const field = entry.slice(0, index);
      return requiredSourceFields.has(field) ? [[field, entry.slice(index + 1)]] : [];
    }));
    assert(environment.get("POSTGRES_DSN") || environment.get("POSTGRES_HOST"), "disposable database configuration is required");
    assert(environment.get("AI_API_EMBEDDING_MODEL") && environment.get("AI_API_EMBEDDING_DIMENSIONS"), "preserve the disposable database embedding contract");
    environment.set("CONTROL_PORTAL_TOKEN", `synthetic-control-${randomUUID()}`);
    environment.set("TELEMETRY_ENABLED", "false");
    environment.set("REDIS_ADDR", "");
    environment.set("DISTRIBUTED_COORDINATION_REQUIRED", "false");
    environment.set("AI_VERIFIER_MODEL", "fixture");
    const fields = ["AI_API_KEY", "AI_VERIFIER_API_KEY", "AI_DECISION_API_KEY"];
    for (const field of fields) {
      environment.set(field, "");
      environment.set(`${field}_FILE`, `/tmp/${field}`);
    }
    // Readiness needs deployment dependencies only; model traffic stays on this disposable child's closed loopback port.
    const fixtureURL = "http://127.0.0.1:1/v1";
    environment.set("AI_API_URL", fixtureURL);
    environment.set("AI_VERIFIER_API_URL", fixtureURL);
    environment.set("AI_DECISION_API_URL", fixtureURL);
    environment.set("AI_DECISION_PROVIDER", "openai");
    environment.set("AI_DECISION_MODEL", "fixture");
    environment.set("AI_DECISION_MAX_INPUT_TOKENS", "32000");
    environment.set("AI_DECISION_MAX_QUESTION_INPUT_TOKENS", "32000");
    environment.set("AI_DECISION_LONG_CONTEXT_ENABLED", "false");
    const labels = Object.entries(source.Config.Labels).filter(([key]) => key.startsWith("io.dense-mem.ci."));
    labels.push(["com.docker.compose.project", project], ["com.docker.compose.service", "provider-file-probe"], ["com.docker.compose.oneoff", "True"]);
    child = docker(["create", "--name", name, "--network", network,
      ...labels.flatMap(([key, value]) => ["--label", `${key}=${value}`]),
      ...Array.from(environment, ([key, value]) => ["--env", `${key}=${value}`]).flat(),
      source.Image, ...(source.Config.Cmd || [])]).trim();
    assert.match(child, /^[a-f0-9]{64}$/);
    for (const [index, field] of fields.entries()) {
      const path = join(directory, field);
      await writeFile(path, `${keys[index]}\n`, { mode: 0o444 });
      docker(["cp", path, `${child}:/tmp/${field}`]);
    }
    docker(["start", child]);
    const deadline = Date.now() + 90_000;
    let ready = false;
    while (Date.now() < deadline) {
      const state = JSON.parse(docker(["inspect", "--format", "{{json .State}}", child]));
      assert(state.Running, "file-only production server must stay running");
      try {
        const response = await fetch(`http://${name}:8080/ready`, { signal: AbortSignal.timeout(2000) });
        if (response.ok) { ready = true; break; }
      } catch { /* Startup is bounded by the deadline and process-state check. */ }
      await new Promise((resolve) => setTimeout(resolve, 500));
    }
    assert(ready, "file-only production server must become ready");
    assertProviderStartupOutputProtected(["logs", child], keys);

    const badPath = "/unmounted/synthetic-private-path";
    const badKey = "synthetic-conflicting-private-key";
    negative = docker(["create", "--name", negativeName, "--network", "none",
      ...labels.flatMap(([key, value]) => ["--label", `${key}=${value}`]),
      "--env", "POSTGRES_DSN=postgres://fixture:fixture@invalid/fixture?sslmode=disable",
      "--env", "CONTROL_PORTAL_TOKEN=synthetic-control",
      "--env", `AI_API_KEY=${badKey}`, "--env", `AI_API_KEY_FILE=${badPath}`, source.Image]).trim();
    assert.match(negative, /^[a-f0-9]{64}$/);
    const rejected = spawnSync("docker", ["start", "--attach", negative],
    { encoding: "utf8", timeout: 30_000, maxBuffer: 1024 * 1024 });
    assert(!rejected.error, "negative startup must terminate within the bound");
    const rejectedState = JSON.parse(docker(["inspect", "--format", "{{json .State}}", negative]));
    assert.equal(rejectedState.Running, false);
    assert.notEqual(rejectedState.ExitCode, 0, "conflicting sources must fail startup");
    const output = `${rejected.stdout}\n${rejected.stderr}`;
    assert(output.includes("AI_API_KEY_FILE") && output.includes("choose one credential source"), "startup must identify the typed field and corrective action");
    assert(!output.includes(badPath) && !output.includes(badKey), "startup rejection must omit paths and values");
    return { provider_file_only_ready: true, provider_file_conflict_rejected: true, provider_startup_output_protected: true };
  } finally {
    if (negative) {
      const owned = JSON.parse(docker(["inspect", negative]))[0];
      assert.equal(owned.Name, `/${negativeName}`);
      assert.equal(owned.Config.Labels["com.docker.compose.project"], project);
      docker(["rm", "--force", negative]);
    }
    if (child) {
      const owned = JSON.parse(docker(["inspect", child]))[0];
      assert.equal(owned.Name, `/${name}`);
      assert.equal(owned.Config.Labels["com.docker.compose.project"], project);
      docker(["rm", "--force", child]);
    }
    await rm(directory, { recursive: true, force: true });
  }
}

export function assertProviderStartupOutputProtected(args, keys, command = "docker") {
  const logs = providerKeyFileCommand(command, args, true);
  for (const key of keys) assert(!logs.includes(key), "startup must protect resolved file credentials");
}

export function providerKeyFileCommand(command, args, includeStderr = false) {
  const result = spawnSync(command, args, { encoding: "utf8", timeout: 30_000, maxBuffer: 4 * 1024 * 1024 });
  assert(!result.error && result.status === 0, "provider credential test container operation failed");
  return includeStderr ? `${result.stdout}\n${result.stderr}` : result.stdout;
}

function docker(args) {
  return providerKeyFileCommand("docker", args);
}
