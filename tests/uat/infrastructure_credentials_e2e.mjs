#!/usr/bin/env node

import { spawnSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import { proveComposeStopGrace } from "./compose_stop_grace.mjs";
import { verifyYAMLConfiguration } from "./yaml_configuration.mjs";
import { verifyProviderKeyFiles } from "./provider_key_files.mjs";

proveComposeStopGrace();

const project = requiredEnv("DENSE_MEM_E2E_COMPOSE_PROJECT");
const composeFile = requiredEnv("DENSE_MEM_E2E_COMPOSE_FILE");
const result = spawnSync("docker", ["compose", "-p", project, "-f", composeFile, "config", "--format", "json"], { encoding: "utf8" });
if (result.status !== 0) throw new Error("docker compose config failed");
const config = JSON.parse(result.stdout);
const services = config.services ?? {};
const serialized = JSON.stringify(config);
if (serialized.includes("/var/run/docker.sock") || serialized.includes("docker.sock")) {
  throw new Error("compose configuration mounts the Docker socket");
}
const redisHealthcheck = JSON.stringify(services.redis?.healthcheck?.test ?? []);
if (!redisHealthcheck.includes("REDISCLI_AUTH") || !redisHealthcheck.includes("redis-cli")) {
  throw new Error("Redis healthcheck does not authenticate through REDISCLI_AUTH");
}
const container = spawnSync("docker", ["compose", "-p", project, "-f", composeFile, "ps", "-q", "server"], { encoding: "utf8" });
if (container.status !== 0 || !container.stdout.trim()) throw new Error("server container is not running");
const inspect = spawnSync("docker", ["inspect", "--format", "{{json .Config.Entrypoint}}", container.stdout.trim()], { encoding: "utf8" });
if (inspect.status !== 0 || !inspect.stdout.includes("docker-entrypoint.sh")) {
  throw new Error("server does not use the exec-only Docker entrypoint");
}

const connection = proveMountedPostgresDSN(container.stdout.trim());
await verifyYAMLConfiguration(project, container.stdout.trim(), connection);
const providerFiles = await verifyProviderKeyFiles(project, container.stdout.trim());

console.log(JSON.stringify({
  status: "ok",
  docker_socket_mount_absent: true,
  redis_healthcheck_authenticated: true,
  exec_entrypoint_configured: true,
  postgres_dsn_file_connected: true,
  postgres_dsn_file_missing_rejected: true,
  postgres_dsn_file_cleanup_complete: true,
  yaml_configuration_verified: true,
  ...providerFiles,
  example_stop_grace_verified: true,
}, null, 2));

function proveMountedPostgresDSN(serverContainer) {
  const image = docker(["inspect", "--format", "{{.Image}}", serverContainer], "resolve production image").stdout.trim();
  const network = requiredEnv("DENSE_MEM_E2E_NETWORK");
  const connection = new URL("postgres://postgres/");
  connection.hostname = requiredEnv("DENSE_MEM_E2E_POSTGRES_HOST");
  connection.port = requiredEnv("DENSE_MEM_E2E_POSTGRES_PORT");
  connection.username = requiredEnv("DENSE_MEM_E2E_POSTGRES_USER");
  const password = requiredEnv("DENSE_MEM_E2E_POSTGRES_PASSWORD");
  connection.password = password;
  connection.pathname = `/${encodeURIComponent(requiredEnv("DENSE_MEM_E2E_POSTGRES_DB"))}`;
  connection.searchParams.set("sslmode", "disable");
  connection.searchParams.set("connect_timeout", "5");
  const dsn = connection.toString();
  const prefix = `${project}-dsn-file-${randomUUID()}`;
  const volume = `${prefix}-secret`;
  const containers = [];
  docker(["volume", "create", "--label", `com.docker.compose.project=${project}`, volume], "create secret volume");
  try {
    const writer = `${prefix}-writer`;
    containers.push(writer);
    // stdin crosses the runner/host boundary without a host bind path or inspectable secret environment.
    docker(["run", "--name", writer, "--network", "none", "--user", "0", "-i",
      "--mount", `type=volume,source=${volume},target=/run/dsn-secret`,
      "--entrypoint", "/bin/sh", image, "-ec",
      "umask 077; cat > /run/dsn-secret/connection; chown densemem:densemem /run/dsn-secret/connection; chmod 0400 /run/dsn-secret/connection"],
    "populate secret volume", `${dsn}\n`);

    const runPreflight = (suffix, path) => {
      const name = `${prefix}-${suffix}`;
      containers.push(name);
      const result = spawnSync("docker", ["run", "--name", name, "--network", network,
        "--mount", `type=volume,source=${volume},target=/run/dsn-secret,readonly`,
        "-e", `POSTGRES_DSN_FILE=${path}`, "-e", "POSTGRES_DSN=", "-e", "POSTGRES_HOST=",
        "-e", "POSTGRES_USER=", "-e", "POSTGRES_PASSWORD=", "-e", "POSTGRES_DB=",
        "-e", "POSTGRES_MIGRATION_TIMEOUT_SECONDS=15",
        image, "/app/server", "private-memory-preflight"], commandOptions());
      if (result.error || result.signal || result.status === null) throw new Error("DSN file preflight did not terminate normally");
      const output = `${result.stdout}${result.stderr}`;
      for (const secret of [dsn, password, encodeURIComponent(password)]) {
        if (output.includes(secret)) throw new Error("DSN file preflight exposed a protected fixture value");
      }
      return result;
    };
    const positive = runPreflight("positive", "/run/dsn-secret/connection");
    if (positive.status !== 0) throw new Error("mounted DSN production preflight failed");
    let report;
    try { report = JSON.parse(positive.stdout); } catch { throw new Error("mounted DSN preflight returned no database report"); }
    if (report.planner_version !== "private-memory.v2.7.0.1" || !Array.isArray(report.tables) || !Array.isArray(report.blockers) || report.blockers.length !== 0) {
      throw new Error("mounted DSN preflight did not prove a successful database inspection");
    }
    const adverse = runPreflight("missing", "/run/dsn-secret/missing");
    if (adverse.status === 0 || adverse.stdout.trim() !== "" ||
        !adverse.stderr.includes("config validation error for POSTGRES_DSN_FILE: connection file is unavailable") ||
        adverse.stderr.includes("/run/dsn-secret")) {
      throw new Error("missing DSN file did not stop with the bounded configuration reason");
    }
  } finally {
    let cleanupFailed = false;
    for (const name of containers.reverse()) {
      const result = spawnSync("docker", ["rm", "--force", name], commandOptions());
      if (result.status !== 0) cleanupFailed = true;
    }
    const removed = spawnSync("docker", ["volume", "rm", volume], commandOptions());
    if (removed.status !== 0) cleanupFailed = true;
    if (cleanupFailed) throw new Error("DSN file fixture cleanup failed");
  }
  return dsn;
}

function commandOptions(input) { return { encoding: "utf8", timeout: 30_000, maxBuffer: 1024 * 1024, input }; }
function docker(args, operation, input) {
  const result = spawnSync("docker", args, commandOptions(input));
  if (result.status !== 0 || result.error || result.signal) throw new Error(`Docker failed to ${operation}; output suppressed`);
  return result;
}

function requiredEnv(name) { const value = process.env[name]; if (!value) throw new Error(`${name} is required`); return value; }
