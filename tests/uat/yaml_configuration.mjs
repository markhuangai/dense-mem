import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import { setTimeout as delay } from "node:timers/promises";

function docker(args, options = {}) {
  const result = spawnSync("docker", args, { encoding: "utf8", timeout: 30000, maxBuffer: 4 * 1024 * 1024, ...options });
  assert(!result.error && result.status === 0, `YAML probe docker ${args[0]} failed, output suppressed`);
  return result;
}

function parse(text) {
  try { return JSON.parse(text); } catch { throw new Error("expected JSON from YAML probe"); }
}

export async function verifyYAMLConfiguration(project, sourceID, dsn) {
  const source = parse(docker(["inspect", sourceID]).stdout)[0];
  const network = process.env.DENSE_MEM_E2E_NETWORK;
  assert(source.Config.Labels["com.docker.compose.project"] === project);
  assert(network && Object.hasOwn(source.NetworkSettings.Networks, network));
  const lookup = (name) => source.Config.Env.find((entry) => entry.startsWith(name + "="))?.slice(name.length + 1);
  const model = lookup("AI_API_EMBEDDING_MODEL");
  const dimensions = Number(lookup("AI_API_EMBEDDING_DIMENSIONS"));
  assert(model && Number.isInteger(dimensions) && dimensions > 0);
  const prefix = `yaml-${randomUUID()}`;
  const labels = Object.entries(source.Config.Labels).filter(([key]) => key.startsWith("io.dense-mem.ci."));
  labels.push(["com.docker.compose.project", project], ["com.docker.compose.service", "yaml-probe"], ["com.docker.compose.oneoff", "True"]);
  const metadata = labels.flatMap(([key, value]) => ["--label", key + "=" + value]);
  const mount = `type=volume,source=${prefix},target=/run/private`;
  const key = "fixture-key@" + randomUUID();
  const token = "fixture-token-" + randomUUID();
  const old = "old-token-" + randomUUID();
  const api = "http://127.0.0.1:1/v1";
  const secrets = [dsn, decodeURIComponent(new URL(dsn).password), key, token, old, "/run/private"];
  function protectedOutput(result) {
    const output = result.stdout + "\n" + result.stderr;
    for (const secret of secrets) {
      for (const form of [secret, encodeURIComponent(secret), Buffer.from(secret).toString("base64")]) {
        assert(form && !output.includes(form), "private YAML fixture leaked to console");
      }
    }
    return output;
  }
  const complete = {
    POSTGRES_DSN: dsn, CONTROL_PORTAL_TOKEN: old, AI_API_URL: api, AI_API_KEY: key,
    AI_API_EMBEDDING_MODEL: model, AI_API_EMBEDDING_DIMENSIONS: String(dimensions),
    AI_VERIFIER_MODEL: "environment-model", AI_VERIFIER_MAX_CONCURRENCY: "5",
  };
  const yaml = {
    version: 2, logging: { level: "info" }, control: { portal_token: token }, postgres: { dsn },
    ai: { embedding: { api_url: api, api_key: key, model, dimensions }, verifier: { model: "yaml-model", max_concurrency: 3 } },
  };
  const mixed = {
    version: 2, logging: yaml.logging, control: yaml.control,
    ai: { embedding: { api_key_file: "/run/private/key" }, verifier: yaml.ai.verifier },
  };
  const files = {
    key, dsn, literal: JSON.stringify(yaml), mixed: JSON.stringify(mixed),
    preflight: "version: 2\npostgres: {dsn_file: /run/private/dsn, migration_timeout_seconds: 15}",
    retired: 'version: 2\ntelemetry:\n  enabled: false\n  prometheus_url: ""',
    malformed: "version: 2\nai: [" + key,
    invalid: "version: 2\nai: {verifier: {max_concurrency: 0}}",
    conflict: "version: 2\nai: {embedding: {api_key_file: /run/private/key}}",
  };
  docker(["volume", "create", ...metadata, prefix]);
  try {
    for (const [file, content] of Object.entries(files)) {
      docker(["run", "--rm", "--network", "none", "--user", "0", "-i", ...metadata,
        "--mount", mount, "--entrypoint", "/bin/sh", source.Image, "-ec",
        'umask 077; cat > "$1"; chown densemem:densemem "$1"; chmod 0400 "$1"', "writer", "/run/private/" + file],
      { input: content + "\n" });
    }
    async function probe(file, environment, check) {
      const name = prefix + "-" + file;
      assert(name.length <= 63, "child hostname must fit one DNS label");
      const env = { ...environment, DENSE_MEM_CONFIG_FILE: "/run/private/" + file };
      const id = docker(["create", "--name", name, "--network", check ? "none" : network,
        ...metadata, "--mount", mount + ",readonly", ...Object.keys(env).flatMap((k) => ["-e", k]),
        source.Image, "/app/server", ...(file === "preflight" ? ["private-memory-preflight"] : [])],
      { env: { ...process.env, ...env } }).stdout.trim();
      assert(/^[a-f0-9]{64}$/.test(id));
      try {
        docker(["start", id]);
        if (check || file === "preflight") {
          const status = docker(["wait", id]).stdout.trim();
          const logs = docker(["logs", id]);
          protectedOutput(logs);
          if (check) {
            assert(status === "1" && logs.stdout === "", "invalid YAML must stop before database startup");
            const event = parse(logs.stderr);
            assert(event.msg === "config.rejected" && event.level === "FATAL" && event.source === "yaml" &&
              event.field === check[0] && event.reason.includes(check[1]) && event.repair, "wrong YAML rejection");
            if (file === "retired") {
              assert(event.line === 4 && event.column === 3 && event.repair.includes("unknown setting under telemetry"),
                "retired telemetry key was not identified at its source");
            }
          } else {
            const report = parse(logs.stdout);
            assert(status === "0" && report.planner_version === "private-memory.v2.7.0.1" && Array.isArray(report.tables) &&
              report.blockers.length === 0, "YAML DSN file preflight failed");
          }
          return;
        }
        const deadline = Date.now() + 90000;
        let ready = false;
        while (Date.now() < deadline) {
          assert(docker(["inspect", "--format", "{{.State.Running}}", id]).stdout.trim() === "true", "YAML child exited");
          const response = await fetch(`http://${name}:8080/ready`, { signal: AbortSignal.timeout(2000) }).catch(() => null);
          if (response?.ok) { ready = true; break; }
          await delay(500);
        }
        assert(ready, "YAML server failed readiness");
        const pricing = (credential) => fetch(`http://${name}:8090/control/api/config/telemetry-pricing`, {
          headers: { Authorization: "Bearer " + credential }, signal: AbortSignal.timeout(5000), redirect: "error",
        });
        const response = await pricing(token);
        assert(response.ok, "YAML token did not authorize the control read");
        const effective = parse(await response.text()).data.effective;
        assert(effective.embedding_model === model && effective.verifier_model === "yaml-model", "wrong effective models");
        if (file === "mixed") assert([401, 403].includes((await pricing(old)).status), "overridden token still authorized");
        const events = protectedOutput(docker(["logs", id])).split("\n").flatMap((line) => {
          try { return [JSON.parse(line)]; } catch { return []; }
        }).filter((event) => event.msg === "config.resolved");
        assert(events.length === 1 && events[0].verifier_max_concurrency === 3 && events[0].postgres_mode === "dsn");
        if (file === "mixed") {
          assert(events[0].environment_keys.split(",").includes("AI_API_EMBEDDING_MODEL"));
          for (const field of ["AI_VERIFIER_MAX_CONCURRENCY", "CONTROL_PORTAL_TOKEN", "AI_VERIFIER_MODEL"]) {
            assert(events[0].yaml_overrides.split(",").includes(field), "missing YAML precedence evidence");
          }
        }
      } finally {
        docker(["rm", "--force", id]);
      }
    }
    await probe("literal", {});
    const inherited = { ...complete };
    delete inherited.AI_API_KEY;
    await probe("mixed", inherited);
    await probe("preflight", {});
    await probe("missing", complete, ["DENSE_MEM_CONFIG_FILE", "mount a readable"]);
    await probe("retired", complete, ["DENSE_MEM_CONFIG_FILE", "unknown setting under telemetry"]);
    await probe("malformed", complete, ["DENSE_MEM_CONFIG_FILE", "valid YAML"]);
    await probe("invalid", complete, ["AI_VERIFIER_MAX_CONCURRENCY", "greater than 0"]);
    await probe("conflict", complete, ["AI_API_KEY_FILE", "choose one credential source"]);
  } finally {
    docker(["volume", "rm", prefix]);
  }
}
