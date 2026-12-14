import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
import { readFile, writeFile } from "node:fs/promises";

const [action, project, helperDir] = process.argv.slice(2);
assert.equal(action, "prepare");
assert.match(project, /^[a-z0-9][a-z0-9_-]+$/);
let input = "";
for await (const chunk of process.stdin) input += chunk;
const base = JSON.parse(input);
const labels = { ...base.services.server.labels, "io.dense-mem.ci.compose-project": project };
const secret = () => randomBytes(32).toString("base64url");
const values = { DENSE_MEM_E2E_TRANSFER_B_CONTROL_TOKEN: secret(), DENSE_MEM_E2E_TRANSFER_B_POSTGRES_PASSWORD: secret(), DENSE_MEM_E2E_TRANSFER_B_BOOTSTRAP_PASSWORD: secret(), DENSE_MEM_E2E_TRANSFER_B_REDIS_PASSWORD: secret() };
const common = {
  AI_API_URL: "http://synchronous-write-provider:8787/v1", AI_API_KEY: "dense-mem-transfer-fixture-provider",
  AI_API_EMBEDDING_MODEL: "dense-mem-transfer-fixture", AI_API_EMBEDDING_DIMENSIONS: "16",
  AI_VERIFIER_API_URL: "http://synchronous-write-provider:8787/v1", AI_VERIFIER_API_KEY: "dense-mem-transfer-fixture-verifier",
  AI_VERIFIER_MODEL: "dense-mem-transfer-fixture-verifier", AI_REMEMBER_MODEL: "dense-mem-transfer-fixture-remember",
  AI_VERIFIER_TIMEOUT_SECONDS: "10", AI_API_EMBEDDING_TIMEOUT_SECONDS: "10", AI_VERIFIER_DISABLE_TEMPERATURE: "true",
  SESSION_INGEST_ENABLED: "true", LOG_LEVEL: "debug", RATE_LIMIT_PER_MINUTE: "1000", TELEMETRY_ENABLED: "false",
  DENSE_MEM_E2E_ENTRA_CLIENT_SECRET: "entra-claims-fixture-secret",
};
const serverB = structuredClone(base.services.server);
serverB.environment = { ...serverB.environment, ...common,
  POSTGRES_HOST: "postgres-b", POSTGRES_USER: "densemem_transfer_b", POSTGRES_PASSWORD: values.DENSE_MEM_E2E_TRANSFER_B_POSTGRES_PASSWORD,
  POSTGRES_DB: "densemem_transfer_b", POSTGRES_DSN: "", POSTGRES_DSN_FILE: "", REDIS_ADDR: "redis-b:6379", REDIS_PASSWORD: values.DENSE_MEM_E2E_TRANSFER_B_REDIS_PASSWORD,
  CONTROL_PORTAL_TOKEN: values.DENSE_MEM_E2E_TRANSFER_B_CONTROL_TOKEN, SSL_CERT_FILE: "/e2e/transfer-ca/bundle.pem",
};
serverB.depends_on = { "postgres-b": { condition: "service_healthy" }, "redis-b": { condition: "service_healthy" } };
serverB.networks = { "transfer-b": {}, "transfer-public": { ipv4_address: "93.184.216.35" } };
serverB.volumes = [{ type: "volume", source: "transfer-ca", target: "/e2e/transfer-ca", read_only: true }];
serverB.labels = labels;
delete serverB.container_name;
delete serverB.ports;
const postgresB = structuredClone(base.services.postgres);
postgresB.environment = { POSTGRES_USER: "densemem_transfer_b_bootstrap", POSTGRES_PASSWORD: values.DENSE_MEM_E2E_TRANSFER_B_BOOTSTRAP_PASSWORD, POSTGRES_DB: "densemem_transfer_b" };
postgresB.healthcheck.test = ["CMD-SHELL", 'pg_isready -U "$POSTGRES_USER" -d "$POSTGRES_DB"'];
postgresB.networks = { "transfer-b": {} };
postgresB.volumes = [{ type: "volume", source: "transfer-postgres-b", target: "/var/lib/postgresql" }];
postgresB.labels = labels;
const redisB = structuredClone(base.services.redis);
redisB.environment = { REDIS_PASSWORD: values.DENSE_MEM_E2E_TRANSFER_B_REDIS_PASSWORD };
redisB.command = ["sh", "-ec", 'exec redis-server --appendonly yes --requirepass "$REDIS_PASSWORD"'];
redisB.healthcheck.test = ["CMD-SHELL", 'REDISCLI_AUTH="$REDIS_PASSWORD" redis-cli ping | grep -q PONG'];
redisB.networks = { "transfer-b": {} };
redisB.volumes = [{ type: "volume", source: "transfer-redis-b", target: "/data" }];
redisB.labels = labels;
const overlay = {
  services: {
    server: { environment: common }, "server-b": serverB, "postgres-b": postgresB, "redis-b": redisB,
    "synchronous-write-provider": { environment: { DENSE_MEM_E2E_TRANSFER_EMBEDDINGS: "1", DENSE_MEM_E2E_EMBEDDING_BASE_URL: "", DENSE_MEM_E2E_EMBEDDING_API_KEY: "", DENSE_MEM_E2E_EMBEDDING_MODEL: common.AI_API_EMBEDDING_MODEL, DENSE_MEM_E2E_EMBEDDING_DIMENSIONS: "16" }, networks: { ci: {}, "transfer-b": {} } },
    "entra-mock": { networks: { ci: {}, "transfer-b": {} } },
    "transfer-ingress": { image: "node:26-alpine", command: ["node", "/transfer/tls-ingress.mjs"], volumes: [{ type: "volume", source: "transfer-ingress-files", target: "/transfer", read_only: true }], networks: { ci: {}, "transfer-public": { ipv4_address: "93.184.216.34", aliases: ["source.transfer.test"] } }, labels },
  },
  volumes: {
    "transfer-postgres-b": { name: `${project}_transfer-postgres-b`, labels }, "transfer-redis-b": { name: `${project}_transfer-redis-b`, labels },
    "transfer-ca": { name: `${project}_transfer-ca`, external: true }, "transfer-ingress-files": { name: `${project}_transfer-ingress-files`, external: true },
  },
  networks: {
    ci: { internal: true }, "transfer-b": { name: `${project}_transfer-b`, internal: true, labels },
    "transfer-public": { name: `${project}_transfer-public`, internal: true, ipam: { config: [{ subnet: "93.184.216.32/29", gateway: "93.184.216.33" }] }, labels },
  },
};
assert.equal(serverB.image, base.services.server.image);
await writeFile(`${helperDir}/team-transfer-compose.json`, JSON.stringify(composeLiterals(overlay)), { mode: 0o600 });
await writeFile(`${helperDir}/team-transfer.env`, Object.entries(values).map(([key, value]) => `${key}=${value}\n`).join(""), { mode: 0o600 });
const oauthCA = await readFile(`${helperDir}/ca.pem`);
const transferCA = await readFile(`${helperDir}/transfer-ca.pem`);
await writeFile(`${helperDir}/transfer-bundle.pem`, Buffer.concat([oauthCA, Buffer.from("\n"), transferCA]), { mode: 0o644 });

function composeLiterals(value) {
  if (typeof value === "string") return value.split("$").join("$$");
  if (Array.isArray(value)) return value.map(composeLiterals);
  if (value && typeof value === "object") return Object.fromEntries(Object.entries(value).map(([key, item]) => [key, composeLiterals(item)]));
  return value;
}
