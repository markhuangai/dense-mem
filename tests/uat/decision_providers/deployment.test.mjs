import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { test } from "node:test";
import { mkdtempSync, readFileSync, writeFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, relative, resolve } from "node:path";

for (const [variant, service] of [["base", "server"], ["expert", "server"], ["demo", "demo"]]) {
  for (const mode of ["inline", "file", "missing", "conflict", "managed_identity"]) {
    test(`${variant} deployment renders ${mode} provider credential sources`, () => {
      const env = {
        PATH: process.env.PATH,
        AI_DECISION_PROVIDER: "microsoft", AI_DECISION_MODEL: "fixture-deployment",
        AI_DECISION_AUTH_MODE: mode === "managed_identity" ? mode : "api_key",
        AI_DECISION_API_URL: mode === "managed_identity" ? "https://test.services.ai.azure.com/providers/microsoft/v1" : "https://gateway.example.com:8443/foundry/v1",
        POSTGRES_PASSWORD: "synthetic-database", CONTROL_PORTAL_TOKEN: "synthetic-control", AI_VERIFIER_MODEL: "fixture",
      };
      for (const field of ["AI_API_KEY", "AI_VERIFIER_API_KEY", "AI_DECISION_API_KEY"]) {
        env[field] = ["inline", "conflict"].includes(mode) ? `synthetic-${field}` : "";
        env[`${field}_FILE`] = ["file", "conflict"].includes(mode) ? `/run/secrets/${field}` : "";
      }
      const result = spawnSync("docker", ["compose", "--env-file", "/dev/null", "-f", `examples/docker-compose.${variant}.yml`, "config", "--format", "json"], { env, encoding: "utf8" });
      assert.equal(result.status, 0, "Compose must defer credential source validation to the application");
      const configured = JSON.parse(result.stdout).services[service].environment;
      for (const field of ["AI_DECISION_AUTH_MODE", "AI_DECISION_PROVIDER", "AI_DECISION_API_URL"]) assert.equal(configured[field], env[field]);
      for (const field of ["AI_API_KEY", "AI_VERIFIER_API_KEY", "AI_DECISION_API_KEY"]) {
        assert.equal(configured[field], env[field]);
        assert.equal(configured[`${field}_FILE`], env[`${field}_FILE`]);
      }
    });
  }
}

for (const variant of ["base", "config-v2"]) {
  test(`${variant} deployment accepts an explicit operator secret override`, () => {
    const directory = mkdtempSync(join(tmpdir(), "dense-mem-secret-compose-"));
    try {
      const credential = join(directory, "credential");
      const override = join(directory, "override.yml");
      writeFileSync(credential, "synthetic-mounted-key\n", { mode: 0o444 });
      const readme = readFileSync("examples/README.md", "utf8");
      const snippet = /```yaml\n([\s\S]*?)\n```/.exec(readme.split("## Provider and local-model setup")[1])?.[1];
      assert(snippet?.includes("file: ./private/model-api-key"), "documented provider secret override must exist");
      const credentialRelativePath = relative(resolve("examples"), credential);
      writeFileSync(override, snippet.replace("./private/model-api-key", JSON.stringify(credentialRelativePath)));
      const env = { PATH: process.env.PATH, POSTGRES_PASSWORD: "synthetic-database", DENSE_MEM_IMAGE: "dense-mem:fixture" };
      if (variant === "base") {
        Object.assign(env, { CONTROL_PORTAL_TOKEN: "synthetic-control", AI_VERIFIER_MODEL: "fixture", AI_API_KEY_FILE: "/run/secrets/model_api_key" });
      }
      const result = spawnSync("docker", ["compose", "--env-file", "/dev/null", "-f", `examples/docker-compose.${variant}.yml`, "-f", override, "config", "--format", "json"], { env, encoding: "utf8" });
      assert.equal(result.status, 0, "explicit secret override must render");
      const configured = JSON.parse(result.stdout);
      const server = configured.services.server.environment;
      assert(!server.AI_API_KEY);
      if (variant === "base") {
        assert.equal(server.AI_API_KEY_FILE, "/run/secrets/model_api_key");
      } else {
        assert.equal(server.DENSE_MEM_CONFIG_FILE, "/etc/dense-mem/config.yaml");
        assert(readme.includes("`ai.embedding.api_key_file` to `/run/secrets/model_api_key`"));
      }
      assert(configured.services.server.secrets.some((secret) => secret.source === "model_api_key"));
      assert.equal(configured.secrets.model_api_key.file, credential);
      assert(!result.stdout.includes("synthetic-mounted-key"));
    } finally {
      rmSync(directory, { recursive: true, force: true });
    }
  });
}

for (const [variant, service] of [["base", "server"], ["expert", "server"], ["demo", "demo"]]) {
  for (const [provider, url, model] of [
    ["microsoft", "https://test.services.ai.azure.com/providers/microsoft/v1", "deployment-one"],
    ["openai", "https://api.openai.com/v1", "gpt-6-luna"],
    ["typesafe", "https://api.typesafe.ai/v1", "jev-1.16.0"],
    ["gemini", "https://generativelanguage.googleapis.com/v1beta", "gemini-decision-2"],
  ]) {
    test(`${variant} deployment forwards independent ${provider} decision configuration`, () => {
      const expected = {
        AI_DECISION_PROVIDER: provider,
        AI_DECISION_API_URL: url,
        AI_DECISION_API_KEY: "decision-deployment-fixture",
        AI_DECISION_MODEL: model,
        AI_DECISION_MAX_INPUT_TOKENS: "64000",
        AI_DECISION_MAX_QUESTION_INPUT_TOKENS: "32000",
        AI_DECISION_TIMEOUT_SECONDS: "10",
        AI_DECISION_MAX_CONCURRENCY: "4",
        AI_DECISION_LONG_CONTEXT_ENABLED: "false",
      };
      const env = { ...process.env, RECALL_MULTI_HOP_ENABLED: "true", POSTGRES_PASSWORD: "database-deployment-fixture", CONTROL_PORTAL_TOKEN: "control-deployment-fixture", AI_API_KEY: "generative-deployment-fixture", AI_VERIFIER_MODEL: "gpt-4o-mini", ...expected };
      const render = () => {
        const result = spawnSync("docker", ["compose", "-f", `examples/docker-compose.${variant}.yml`, "config", "--format", "json"], { env, encoding: "utf8" });
        assert.equal(result.status, 0, "deployment configuration must render");
        return JSON.parse(result.stdout).services[service].environment;
      };
      const configured = render();
      assert(!Object.hasOwn(configured, "RECALL_MULTI_HOP_ENABLED"), "retired flag must not be forwarded");
      for (const [key, value] of Object.entries(expected)) assert.equal(configured[key], value, key);
      assert.notEqual(configured.AI_DECISION_API_KEY, configured.AI_API_KEY);
      env.AI_DECISION_API_URL = `https://gateway.example.com:9443/path/${provider}`;
      for (const file of [false, true]) {
        env.AI_DECISION_API_KEY = file ? "" : expected.AI_DECISION_API_KEY;
        env.AI_DECISION_API_KEY_FILE = file ? "/run/secrets/proxy" : "";
        const gateway = render();
        for (const field of ["AI_DECISION_API_URL", "AI_DECISION_API_KEY", "AI_DECISION_API_KEY_FILE"]) assert.equal(gateway[field], env[field]);
      }
      env.AI_DECISION_PROVIDER = "";
      delete env.RECALL_MULTI_HOP_ENABLED;
      const restored=render();
      assert.equal(restored.AI_DECISION_PROVIDER, "disabled");
      assert(!Object.hasOwn(restored, "RECALL_MULTI_HOP_ENABLED"));
    });
  }
}

test("telemetry overlays only publish metrics and leave Prometheus independent", () => {
  const retired = { TELEMETRY_PROMETHEUS_URL: "http://unused.invalid", TELEMETRY_PROMETHEUS_JOB: "old", TELEMETRY_QUERY_TIMEOUT_SECONDS: "invalid" };
  const env = { PATH: process.env.PATH, POSTGRES_PASSWORD: "fixture-database", CONTROL_PORTAL_TOKEN: "fixture-control",
    AI_VERIFIER_MODEL: "fixture", AI_API_KEY: "fixture-model", TELEMETRY_SCRAPE_TOKEN: "fixture-scrape", ...retired };
  for (const variant of ["base", "expert", "demo"]) {
    const service = variant === "demo" ? "demo" : "server";
    const overlay = variant === "demo" ? "demo.telemetry" : "telemetry";
    for (const layers of [[variant], [variant, overlay]]) {
      const result = spawnSync("docker", ["compose", "--env-file", "/dev/null",
        ...layers.flatMap((name) => ["-f", `examples/docker-compose.${name}.yml`]), "config", "--format", "json"],
      { env, encoding: "utf8" });
      assert.equal(result.status, 0, `render ${layers.join(" + ")}`);
      const services = JSON.parse(result.stdout).services;
      const app = services[service];
      for (const key of Object.keys(retired)) assert(!Object.hasOwn(app.environment, key), key);
      if (layers.length > 1) {
        assert(services.prometheus);
        assert(!app.depends_on?.prometheus);
        assert.equal(app.environment.TELEMETRY_ENABLED, "true");
        assert.equal(app.environment.TELEMETRY_SCRAPE_TOKEN, env.TELEMETRY_SCRAPE_TOKEN);
      }
    }
  }
});

test("YAML Compose and base override mount a private file without creating it", () => {
  const env = { PATH: process.env.PATH, DENSE_MEM_IMAGE: "dense-mem:fixture", POSTGRES_PASSWORD: "synthetic-db" };
  const render = (variant, input) => {
    const result = spawnSync("docker", ["compose", "--env-file", "/dev/null", "-f",
      `examples/docker-compose.${variant}.yml`, ...(input ? ["-f", "-"] : []), "config", "--format", "json"],
    { env, encoding: "utf8", input, timeout: 30000 });
    assert.equal(result.status, 0, "offline render failed");
    const { server, postgres } = JSON.parse(result.stdout).services;
    const target = "/etc/dense-mem/config.yaml";
    assert.equal(server.environment.DENSE_MEM_CONFIG_FILE, target);
    const mount = server.volumes.find((v) => v.target === target);
    assert.equal(mount.source, resolve("examples/config.yaml"));
    assert.equal(mount.type, "bind");
    assert.equal(mount.read_only, true);
    assert(!mount.bind?.create_host_path);
    assert(server.ports.length === 2 && server.ports.every((port) => port.host_ip === "127.0.0.1"));
    assert(server.environment.POSTGRES_PASSWORD === postgres.environment.POSTGRES_PASSWORD);
    assert.equal(server.image, env.DENSE_MEM_IMAGE);
    return server.environment;
  };
  const initial = render("config-v2");
  assert(!initial.CONTROL_PORTAL_TOKEN && !initial.AI_API_KEY && !initial.AI_VERIFIER_MODEL);
  env.CONTROL_PORTAL_TOKEN = "synthetic-control";
  env.AI_API_KEY = "synthetic-key";
  env.AI_VERIFIER_MODEL = "fallback";
  assert.deepEqual(render("config-v2"), initial);
  const override = `services:
  server:
    environment:
      DENSE_MEM_CONFIG_FILE: /etc/dense-mem/config.yaml
    volumes:
      - type: bind
        source: ./config.yaml
        target: /etc/dense-mem/config.yaml
        read_only: true
        bind:
          create_host_path: false`;
  assert.equal(render("base", override).AI_VERIFIER_MODEL, env.AI_VERIFIER_MODEL);
  for (const file of [".gitignore", ".dockerignore"]) {
    const lines = readFileSync(file, "utf8").split("\n");
    assert(lines.includes("/config.yaml") && lines.includes("/examples/config.yaml"));
  }
});
