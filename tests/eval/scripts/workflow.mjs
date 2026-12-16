import fs from "node:fs";
import path from "node:path";
import { randomBytes } from "node:crypto";
import { execFile, spawn, spawnSync } from "node:child_process";
import { setTimeout as delay } from "node:timers/promises";
import { fileURLToPath } from "node:url";
import { isDeepStrictEqual } from "node:util";
import { buildBootableSeed, extractSeed, verifySeedFiles, restoreSeed, dumpSeed, sealSeed, verifySeedCredentialExclusions, seedReference, resolveSeedImage, seedVerificationReason, postgresImage } from "../../../.github/scripts/evaluation-seeds.mjs";
import { campaignLog, verifyCampaignImage, requireRunner, configuration, resolveAnswerWorkers, resolveImportWorkers, requireEvaluationImportSupport, registryMatrix, evaluationDatasets, sha256, aggregate, aggregateRetrieval, retrievalPasses, ownedResource } from "../../../.github/scripts/evaluation-policy.mjs";
import imagePolicy from "../../../.github/scripts/image-release-policy.cjs";
import { evaluationSummary } from "./report.mjs";
import { campaignCleanup, campaignIdentity, campaignSeed, campaignSettings, checkPins } from "./campaign.mjs";
import { aggregateCampaignStage } from "./campaign-report.mjs";

const label = "io.dense-mem.eval.run";
const secret = () => randomBytes(32).toString("base64url");
const read = (file) => JSON.parse(fs.readFileSync(file, "utf8"));
export function saveRuntimeJSON(file, value) {
  const temporary = `${file}.${randomBytes(8).toString("hex")}.tmp`;
  try {
    fs.writeFileSync(temporary, `${JSON.stringify(value, null, 2)}\n`, { mode: 0o600, flag: "wx", flush: true });
    fs.renameSync(temporary, file);
    const directory = fs.openSync(path.dirname(file), "r");
    try { fs.fsyncSync(directory); } finally { fs.closeSync(directory); }
  } finally { fs.rmSync(temporary, { force: true }); }
}
const save = saveRuntimeJSON;

export function docker(args, options = {}) {
  const result = spawnSync("docker", args, { encoding: "utf8", timeout: 300_000, maxBuffer: 64 << 20, ...options });
  if (result.status !== 0) {
    const error = new Error(`Docker operation ${args[0]} failed`);
    Object.defineProperty(error, "diagnostic", { value: result.stderr || result.error?.message || `exit=${result.status} signal=${result.signal}` });
    throw error;
  }
  return (result.stdout || "").trim();
}

function runCommand(file, args, { input, forwardOutput, ...options } = {}) {
  return new Promise((resolve, reject) => {
    let inputFailure;
    const child = execFile(file, args, { encoding: "utf8", maxBuffer: 64 << 20, ...options }, (error, stdout, stderr) => {
      if (forwardOutput) {
        if (stdout) process.stdout.write(stdout);
        if (stderr) process.stderr.write(stderr);
      }
      if (error || inputFailure) reject(error || inputFailure);
      else resolve({ stdout, stderr });
    });
    child.stdin.on("error", (error) => {
      inputFailure = error;
      child.kill();
    });
    child.stdin.end(input);
  });
}

async function dockerAsync(args, options) {
  const output = await runCommand("docker", args, options);
  return output.stdout.trim();
}

export function startupTimings(logs, readyAt) {
  let start, end;
  for (const line of logs.split("\n")) {
    const index = line.indexOf("{");
    if (index < 0) continue;
    let event;
    try { event = JSON.parse(line.slice(index)); } catch { continue; }
    const observed = Date.parse(event.time);
    if (!Number.isFinite(observed)) continue;
    if (event.msg === "running postgres migrations") start = observed;
    if (event.msg === "postgres migrations completed") end = observed;
  }
  if (!Number.isFinite(start) || !Number.isFinite(end) || end < start || readyAt < end) throw new Error("Runner migration or readiness timing is unavailable");
  return { migration: end - start, readiness: readyAt - end };
}

export function mask(value, env = process.env) {
  if (!value || /[\r\n]/.test(value)) throw new Error("Invalid private runtime configuration");
  if (env.GITHUB_ACTIONS === "true" && !env.EVAL_LOCAL_SEED_ID) process.stdout.write(`::add-mask::${value}\n`);
}

export function location(env, scoring = false) {
  const dataset = env.EVAL_DATASET;
  if (!/^[a-z0-9_]+$/.test(dataset || "")) throw new Error("Invalid dataset job identity");
  const seedBuildID = env.EVAL_LOCAL_SEED_ID;
  if (seedBuildID && (env.GITHUB_ACTIONS === "true" || !/^local-[a-f0-9]{32}$/.test(seedBuildID) || !path.isAbsolute(env.EVAL_LOCAL_SEED_ROOT || ""))) throw new Error("Invalid local seed runtime identity");
  const condition = scoring ? "off" : "";
  const pass = env.EVAL_RETRIEVAL_PASS || "";
  if (pass && (!scoring || seedBuildID || env.EVAL_PHASE !== "retrieval" || !retrievalPasses.includes(pass))) throw new Error("Invalid retrieval pass identity");
  const runID = `${seedBuildID || env.GITHUB_RUN_ID}-${dataset}${condition ? "-" + condition : ""}${pass ? "-" + pass : ""}`;
  const directory = path.join(seedBuildID ? env.EVAL_LOCAL_SEED_ROOT : env.RUNNER_TEMP, `dense-mem-eval-${runID}`);
  return { dataset, condition, runID, directory, seedBuildID, stateFile: path.join(directory, "runtime.json"), manifestFile: path.join(directory, "manifest.json"),
    checkpointFile: path.join(directory, "import-checkpoint.json") };
}

export function privateEnvironment(state, env) {
  const environment = { ...env, ...state.environment };
  delete environment.GH_TOKEN;
  delete environment.GITHUB_TOKEN;
  return environment;
}

export function seedSecrets(state) {
  return ["EVAL_DATABASE_PASSWORD", "EVAL_API_KEY", "EVAL_CONTROL_TOKEN", "DENSE_MEM_EVAL_API_KEY", "DENSE_MEM_EVAL_EMBED_API_KEY", "DENSE_MEM_EVAL_VERIFIER_URL", "DENSE_MEM_EVAL_EMBED_URL"].map((name) => state.environment[name]).filter(Boolean);
}

export function serverEnvironment(configured, environment) {
  return {
    LOG_LEVEL: "debug", HTTP_ADDR: ":8080", CONTROL_HTTP_ADDR: ":8090", CONTROL_PORTAL_TOKEN: environment.EVAL_CONTROL_TOKEN,
    POSTGRES_USER: "densemem", POSTGRES_DB: "densemem", POSTGRES_PASSWORD: environment.EVAL_DATABASE_PASSWORD, POSTGRES_HOST: "postgres", POSTGRES_PORT: "5432", POSTGRES_SSLMODE: "disable", POSTGRES_MAX_OPEN_CONNS: String(databaseCapacity(configured.importWorkers).application), POSTGRES_MAX_IDLE_CONNS: "10", ...(configured.importWorkers ? { POSTGRES_ADVISORY_LOCK_CONCURRENCY: String(configured.importWorkers) } : {}),
    RATE_LIMIT_PER_MINUTE: "200000",
    AI_API_URL: configured.embedding, AI_API_KEY: environment.DENSE_MEM_EVAL_EMBED_API_KEY, AI_API_EMBEDDING_MODEL: "text-embedding-3-small", AI_API_EMBEDDING_DIMENSIONS: "1536", AI_API_EMBEDDING_MAX_CONCURRENCY: "2", AI_API_EMBEDDING_MAX_BATCH_ITEMS: "100",
    AI_VERIFIER_API_URL: configured.verifier, AI_VERIFIER_API_KEY: environment.DENSE_MEM_EVAL_API_KEY, AI_VERIFIER_MODEL: configured.model, AI_REMEMBER_MODEL: configured.model, AI_VERIFIER_DISABLE_TEMPERATURE: "true", AI_VERIFIER_MAX_CONCURRENCY: String(Math.max(4, configured.importWorkers || 0)), AI_VERIFIER_MAX_INPUT_TOKENS: String(configured.context - 8192), AI_VERIFIER_MAX_OUTPUT_TOKENS: "8192", AI_VERIFIER_MAX_CANDIDATE_CONTEXT_TOKENS: String(Math.min(50000, Math.floor((configured.context - 8192) / 2))), AI_VERIFIER_TIMEOUT_SECONDS: "300",
    REDIS_ADDR: "", DISTRIBUTED_COORDINATION_REQUIRED: "false", TELEMETRY_ENABLED: "false", OTLP_ENABLED: "false",
  };
}

export function databaseCapacity(workers = 0) {
  const application = Math.max(25, 2 * workers + 10);
  // Separate operation-log and observer pools use two connections each; reserve ten for administration.
  return { application, postgres: Math.max(100, application + 14) };
}

export async function downloadSources(registry, dataset, directory, signal) {
  fs.mkdirSync(directory, { recursive: true, mode: 0o700 });
  for (const source of [dataset.corpus, dataset.questions]) {
    signal?.throwIfAborted();
    const existing = path.join(directory, source.path);
    if (fs.existsSync(existing)) { const bytes = fs.readFileSync(existing); if (sha256(bytes) !== source.sha256 || JSON.parse(bytes).length !== source.rows) throw new Error("Public source cache differs from its lock"); continue; }
    const response = await fetch(`${registry.base_url}/${registry.revision}/${source.path}`, { signal: AbortSignal.any([AbortSignal.timeout(120_000), ...(signal ? [signal] : [])]) });
    if (!response.ok) throw new Error(`Public source download failed with HTTP ${response.status}`);
    const bytes = Buffer.from(await response.arrayBuffer());
    if (sha256(bytes) !== source.sha256 || JSON.parse(bytes).length !== source.rows) throw new Error("Public source count or digest mismatch");
    fs.writeFileSync(path.join(directory, source.path), bytes, { flag: "wx", mode: 0o600 });
  }
}

export async function control(state, method, endpoint, body, signal) {
  const timeout = AbortSignal.timeout(30_000);
  const response = await fetch(`${state.environment.EVAL_CONTROL_URL}/control/api${endpoint}`, {
    method, headers: { Authorization: `Bearer ${state.environment.EVAL_CONTROL_TOKEN}`, "Content-Type": "application/json" }, body: body ? JSON.stringify(body) : undefined,
    signal: signal ? AbortSignal.any([signal, timeout]) : timeout,
  });
  if (!response.ok) throw new Error(`Control operation failed with HTTP ${response.status}`);
  return (await response.json()).data;
}

function port(container, internal) {
  const address = docker(["port", container, `${internal}/tcp`]);
  const match = address.match(/^127\.0\.0\.1:(\d+)$/);
  if (!match) throw new Error("Runner port binding is invalid");
  return Number(match[1]);
}

export async function setup(env, options = {}) {
  const operation = options.operation || "run";
  const paths = location(env, operation === "run");
  const fixture = env.EVAL_MODE === "fixtures";
  const pass = env.EVAL_RETRIEVAL_PASS;
  const fixed = pass?.includes("-fixed-");
  const profile = pass?.split("-")[0];
  const preparing = operation === "prepare" || operation === "bootstrap";
  const { signal, intakeProof = false, skipAISecurityReview = false, resumable = false } = options;
  const seedImage = options.seedImage ?? env.EVAL_SEED_IMAGE ?? "";
  const bootable = !preparing && !intakeProof;
  const seedOptions = { intakeProof: intakeProof && !preparing, bootable, allowLocal: fixture || operation === "verify-seed" };
  signal?.throwIfAborted();
  if (paths.seedBuildID && (env.EVAL_MODE !== "live" || (!preparing && operation !== "verify-seed"))) throw new Error("Local runtime permits only public seed preparation and restore verification");
  const refreshing = !paths.seedBuildID && operation === "verify-seed" && seedImage && env.EVAL_REFRESH_IMAGE === seedImage &&
    (fixture || (env.EVAL_MODE === "live" && env.GITHUB_WORKFLOW_REF === "markhuangai/dense-mem/.github/workflows/refresh-evaluation-seeds.yml@refs/heads/main"));
  if (!paths.seedBuildID) {
    requireRunner(env);
    if (!refreshing && operation !== "run" && !(fixture && operation === "prepare")) throw new Error("Hosted runtime permits only scoring and synthetic fixture preparation");
  }
  if (intakeProof && (!paths.seedBuildID || !options.dataDirectory || (operation !== "prepare" && operation !== "verify-seed"))) throw new Error("Intake proof requires a local seed runtime and frozen public inputs");
  if (skipAISecurityReview && (!paths.seedBuildID || operation !== "prepare" || !seedImage)) throw new Error("AI security review can only be skipped during local preparation from a public bootstrap");
  if (resumable && (!paths.seedBuildID || operation !== "prepare" || intakeProof || !seedImage)) throw new Error("Only local public seed preparation supports checkpoints");
  if (bootable && !seedImage) throw new Error("Evaluation requires a bootable PostgreSQL seed image");
  const checkpoint = resumable && fs.existsSync(paths.checkpointFile) ? read(paths.checkpointFile) : null;
  const campaign = env.EVAL_CAMPAIGN_STAGE;
  const pins = campaign && campaignSettings(env, operation);
  if (campaign === "retrieval") {
    // Retrieval never calls the answer provider. The runtime still requires a configured transport.
    env = { ...env, DENSE_MEM_EVAL_API_KEY: secret(), DENSE_MEM_EVAL_VERIFIER_URL: "https://127.0.0.1:1/v1" };
  }
  const configured = refreshing ? {
    model: fixture ? "fixture" : "dense-mem-testing", context: fixture ? 300_000 : 500_000,
    verifier: "https://127.0.0.1:1/v1", embedding: "https://127.0.0.1:1/v1",
  } : fixture ? { model: "fixture", context: 300_000, verifier: "", embedding: "" } : configuration(env, { allowHTTPVerifier: Boolean(paths.seedBuildID) });
  configured.importWorkers = preparing ? resolveImportWorkers(env.DENSE_MEM_EVAL_IMPORT_WORKERS) : 0;
  const validImage = intakeProof
    ? /^sha256:[a-f0-9]{64}$/.test(env.EVAL_IMAGE || "")
    : imagePolicy.validatePinnedProductionImageReference(env.EVAL_IMAGE || "", "markhuangai/dense-mem").valid;
  if (!/^[a-f0-9]{40}$/.test(env.EVAL_SOURCE_REVISION || "") || !validImage) throw new Error("Immutable runner source and image are required");
  if (!intakeProof && !paths.seedBuildID) docker(["pull", "--quiet", env.EVAL_IMAGE]);
  if (preparing && !fixture) requireEvaluationImportSupport(JSON.parse(docker(["image", "inspect", env.EVAL_IMAGE]))[0], { skipAISecurityReview });
  fs.mkdirSync(paths.directory, { recursive: true, mode: 0o700 });
  const registryPath = fixture ? "tests/eval/fixtures/datasets.json" : "tests/eval/datasets.json";
  const registryBytes = fs.readFileSync(registryPath);
  const registry = JSON.parse(registryBytes);
  registryMatrix(registry);
  const dataset = registry.datasets.find((row) => row.id === paths.dataset);
  if (!dataset && operation !== "bootstrap") throw new Error("Dataset is not registered");
  const dataDir = options.dataDirectory || path.join(paths.directory, "data");
  const outputDir = path.join(paths.directory, "public");
  const seedDir = options.seedDirectory || options.exportDirectory || path.join(paths.directory, "seed");
  fs.mkdirSync(outputDir, { mode: 0o700, recursive: true });
  fs.mkdirSync(seedDir, { mode: 0o700, recursive: true });
  const deadline = new Date(Number(env.EVAL_MODEL_DEADLINE_EPOCH) * 1000);
  if (!Number.isFinite(deadline.getTime()) || deadline <= new Date() || deadline > Date.now() + 330 * 60_000) throw new Error("Runner model deadline is invalid");
  const manifest = { version: 1, run_id: paths.runID, workflow_run_id: paths.seedBuildID ? "" : env.GITHUB_RUN_ID, seed_build_id: paths.seedBuildID, source_revision: env.EVAL_SOURCE_REVISION, image: env.EVAL_IMAGE, registry_sha256: sha256(registryBytes), dataset: paths.dataset, mode: env.EVAL_MODE, operation, model: configured.model, embedding_model: "text-embedding-3-small", embedding_dimensions: 1536, context_window_tokens: configured.context, import_workers: configured.importWorkers, base_release: env.EVAL_BASE_RELEASE || (fixture ? "v0.0.0" : ""), seed_image: seedImage, seed_dir: seedDir, model_deadline: deadline.toISOString(), data_dir: dataDir, output_dir: outputDir, timings_ms: {}, intake_proof: intakeProof, skip_ai_security_review: skipAISecurityReview };
  if (!paths.seedBuildID) {
    manifest.pr_number = env.EVAL_PR_NUMBER || "";
    if (operation === "run") {
      manifest.evaluation_phase = env.EVAL_PHASE || "answers";
      if (pass) manifest.retrieval_pass = pass;
    }
  }
  if (campaign) {
    manifest.campaign_stage = campaign;
    manifest.campaign_pins_sha256 = sha256(env.EVAL_CAMPAIGN_PINS);
  }
  if (checkpoint) manifest.resume_scope = checkpoint.scope;
  if (paths.condition) manifest.condition = paths.condition;
  if (operation === "run") manifest.answer_workers = resolveAnswerWorkers(env.EVAL_ANSWER_WORKERS);
  save(paths.manifestFile, manifest);
  const prefix = `densemem-eval-${paths.runID}`;
  const state = { runID: paths.runID, source: env.EVAL_SOURCE_REVISION, image: env.EVAL_IMAGE, network: `${prefix}-network`, volume: `${prefix}-postgres`, containers: [`${prefix}-server`, `${prefix}-postgres`, `${prefix}-seed`, ...(fixture || fixed ? [`${prefix}-provider`] : [])], environment: {} };
  if (campaign) state.campaign = campaignIdentity(env, paths.runID, seedImage);
  const password = fixture || refreshing ? secret() : env.DENSE_MEM_EVAL_DATABASE_PASSWORD;
  const apiKey = options.apiKey || (fixture ? secret() : env.DENSE_MEM_EVAL_TEAM_API_KEY);
  const controlToken = secret();
  for (const value of [password, apiKey, controlToken]) mask(value, env);
  state.environment = { EVAL_DATABASE_PASSWORD: password, EVAL_CONTROL_TOKEN: controlToken, EVAL_API_KEY: apiKey, EVAL_SERVER_CONTAINER: `${prefix}-server`, DENSE_MEM_EVAL_API_KEY: fixture || refreshing || pass ? secret() : env.DENSE_MEM_EVAL_API_KEY, DENSE_MEM_EVAL_EMBED_API_KEY: fixture || refreshing || fixed ? secret() : env.DENSE_MEM_EVAL_EMBED_API_KEY };
  for (const key of ["DENSE_MEM_EVAL_API_KEY", "DENSE_MEM_EVAL_EMBED_API_KEY"]) mask(state.environment[key], env);
  save(paths.stateFile, state);
  let seed;
  const inputSeedDir = preparing && !options.seedDirectory ? path.join(paths.directory, "bootstrap") : seedDir;
  if (manifest.seed_image) {
    const started = Date.now();
    extractSeed(docker, manifest.seed_image, inputSeedDir, `${prefix}-seed`, paths.runID, seedOptions);
    manifest.timings_ms.seed_pull = Date.now() - started;
  }
  if (manifest.seed_image || options.seedDirectory) {
    const expectedRows = preparing ? 0 : seedOptions.intakeProof ? 20 : dataset.corpus.rows;
    const diagnostic = { run_id: paths.runID, dataset: paths.dataset, seed_image: seedImage,
      expected_registry_sha256: manifest.registry_sha256, expected_rows: expectedRows };
    const started = Date.now();
    try {
      seed = await verifySeedFiles(inputSeedDir, preparing ? "bootstrap" : paths.dataset, manifest.registry_sha256, expectedRows, { ...seedOptions, diagnostic });
      if (campaign && !fixture && !isDeepStrictEqual(pins[paths.dataset], campaignSeed(seedImage, seed, env.EVAL_SEED_VERSION))) {
        throw Object.assign(new Error("Campaign seed content differs from pins"), { code: "seed_campaign_drift" });
      }
    } catch (error) {
      const reason = seedVerificationReason(error);
      process.stderr.write(`${JSON.stringify({ level: "ERROR", event: "eval_seed_restore_failed", ...diagnostic, reason, elapsed_ms: Date.now() - started })}\n`);
      throw error;
    }
  }
  if ((!preparing || intakeProof || skipAISecurityReview) && !seed) throw new Error("Runner evaluation requires a verified seed");
  const checkpointIdentity = { version: 1, run_id: paths.runID, volume: state.volume, source_revision: manifest.source_revision, image: manifest.image, registry_sha256: manifest.registry_sha256,
    bootstrap_image: seedImage, scope: seed?.scope, skip_ai_security_review: skipAISecurityReview };
  if (checkpoint && !isDeepStrictEqual(checkpoint, checkpointIdentity)) throw new Error("Seed checkpoint identity differs from the pinned build and bootstrap");
  if (intakeProof) manifest.base_release = seed.base_release;
  if (skipAISecurityReview) save(path.join(paths.directory, "seed-admission-scope.json"), seed.scope);
  if (operation !== "bootstrap") {
    if (fixture) { fs.mkdirSync(dataDir, { mode: 0o700, recursive: true }); for (const source of [dataset.corpus, dataset.questions]) fs.copyFileSync(path.join("tests/eval/fixtures", source.path), path.join(dataDir, source.path)); }
    else {
      if (pass && pass !== "b-live-1") {
        const original = location({ ...env, EVAL_RETRIEVAL_PASS: "b-live-1" }, true);
        fs.mkdirSync(dataDir, { recursive: true, mode: 0o700 });
        for (const source of [dataset.corpus, dataset.questions]) {
          fs.linkSync(path.join(original.directory, "data", source.path), path.join(dataDir, source.path));
        }
      }
      await downloadSources(registry, dataset, dataDir, signal);
    }
    save(paths.manifestFile, manifest);
    const validation = spawnSync(env.EVAL_RUNNER_BINARY, ["validate", paths.manifestFile], { stdio: "inherit", env: privateEnvironment(state, env) });
    if (validation.status !== 0) throw new Error("Source validation failed before runtime allocation");
  }
  signal?.throwIfAborted();
  if (checkpoint) ownedResource(JSON.parse(docker(["volume", "inspect", state.volume]))[0], paths.runID);
  docker(["network", "create", "--label", `${label}=${paths.runID}`, state.network]);
  if (!checkpoint) docker(["volume", "create", "--label", `${label}=${paths.runID}`, state.volume]);
  const pgEnv = path.join(paths.directory, "postgres.env");
  fs.writeFileSync(pgEnv, `POSTGRES_USER=densemem\nPOSTGRES_DB=densemem\nPOSTGRES_PASSWORD=${password}\n`, { mode: 0o600 });
  const pgStarted = Date.now();
  docker(["run", "--detach", "--name", `${prefix}-postgres`, "--label", `${label}=${paths.runID}`, "--network", state.network, "--network-alias", "postgres", "--publish", "127.0.0.1::5432", "--env-file", pgEnv, "--mount", `type=volume,source=${state.volume},target=/var/lib/postgresql`, bootable ? seedImage : postgresImage, "postgres", "-c", `max_connections=${databaseCapacity(configured.importWorkers).postgres}`]);
  const pgDeadline = Date.now() + 120_000;
  while (spawnSync("docker", ["exec", `${prefix}-postgres`, "pg_isready", "--host=127.0.0.1", "-U", "densemem"], { stdio: "ignore", timeout: 5000 }).status !== 0) { if (Date.now() >= pgDeadline) throw new Error("Runner PostgreSQL readiness timed out"); await delay(1000, undefined, { signal }); }
  manifest.timings_ms.postgres_startup = Date.now() - pgStarted;
  if (seed && !bootable && !checkpoint) {
    const started = Date.now(); restoreSeed(docker, `${prefix}-postgres`, inputSeedDir); manifest.timings_ms.restore = Date.now() - started;
    await verifySeedCredentialExclusions(docker, `${prefix}-postgres`, inputSeedDir, [password, controlToken, apiKey, state.environment.DENSE_MEM_EVAL_API_KEY, state.environment.DENSE_MEM_EVAL_EMBED_API_KEY]);
  }
  if (seed) Object.assign(state.environment, { EVAL_TEAM_ID: seed.scope.team_id, EVAL_CREDENTIAL_ID: seed.scope.credential_id });
  if (refreshing) options.beforeStartup?.(prefix + "-postgres");
  let serverVerifier = configured.verifier; let serverEmbedding = configured.embedding;
  if (!refreshing && (fixture || fixed)) {
    const mount = [];
    if (fixed) {
      const source = location({ ...env, EVAL_RETRIEVAL_PASS: "b-live-1" }, true);
      const file = path.join(source.directory, "vectors.json");
      const frozen = read(file);
      if (frozen.run_id !== source.runID || frozen.source !== manifest.source_revision || frozen.registry !== manifest.registry_sha256 ||
          frozen.seed !== seedImage || frozen.model !== manifest.embedding_model || frozen.dimensions !== manifest.embedding_dimensions) throw new Error("Frozen vector identity mismatch");
      const inputs = read(path.join(dataDir, dataset.questions.path));
      if (inputs.length !== dataset.questions.rows || inputs.some(row => {
        const vector = frozen.vectors?.[sha256(Buffer.from(row.question.trim()))];
        return !Array.isArray(vector) || vector.length !== frozen.dimensions || !vector.every(Number.isFinite) || !vector.some(x => x !== 0);
      })) throw new Error("Missing or invalid fixed query embedding");
      mount.push("--env", "FIXED_VECTORS=1", "--mount", `type=bind,source=${file},target=/vectors.json,readonly`);
    }
    docker(["run", "--detach", "--name", `${prefix}-provider`, "--label", `${label}=${paths.runID}`, "--network", state.network, "--network-alias", "fixture-provider", "--publish", "127.0.0.1::8787", "--mount", `type=bind,source=${env.GITHUB_WORKSPACE},target=/workspace,readonly`, ...mount, "--workdir", "/workspace", "node:24-bookworm-slim", "node", "tests/eval/scripts/fixture-provider.mjs"]);
    serverVerifier = serverEmbedding = "http://fixture-provider:8787/v1";
    configured.verifier = configured.embedding = `http://127.0.0.1:${port(`${prefix}-provider`, 8787)}/v1`;
  }
  const serverEnv = serverEnvironment({ ...configured, verifier: serverVerifier, embedding: serverEmbedding }, state.environment);
  const admissionMount = [];
  if (profile && profile !== "default") {
    const binding = path.join(paths.directory, "profile.json");
    fs.writeFileSync(binding, JSON.stringify({ run_id: paths.runID, profile }), { flag: "wx", mode: 0o444 });
    admissionMount.push("--mount", `type=bind,source=${binding},target=/run/dense-mem-recall.json,readonly`);
    serverEnv.DENSE_MEM_EVAL_RECALL_RUN = paths.runID;
    serverEnv.RECALL_EXPANSION_ENABLED = String(["legacy", "e", "le", "ler"].includes(profile));
  }
  if (skipAISecurityReview) {
    serverEnv.DANGEROUSLY_SKIP_AI_SECURITY_CHECK = "true";
    admissionMount.push("--mount", "type=bind,source=" + path.join(paths.directory, "seed-admission.json") + ",target=/run/dense-mem-seed-admission.json,readonly");
  }
  for (const value of [serverVerifier, serverEmbedding, configured.verifier, configured.embedding]) mask(value, env);
  const serverFile = path.join(paths.directory, "server.env");
  fs.writeFileSync(serverFile, Object.entries(serverEnv).map(([key, value]) => `${key}=${value}`).join("\n") + "\n", { mode: 0o600 });
  Object.assign(state.environment, { DENSE_MEM_EVAL_VERIFIER_URL: configured.verifier, DENSE_MEM_EVAL_EMBED_URL: configured.embedding, AI_VERIFIER_API_URL: serverVerifier, AI_API_URL: serverEmbedding });
  save(paths.stateFile, state);
  signal?.throwIfAborted();
  docker(["run", "--detach", "--name", `${prefix}-server`, "--label", `${label}=${paths.runID}`, "--network", state.network, "--publish", "127.0.0.1::8080", "--publish", "127.0.0.1::8090", "--env-file", serverFile, ...admissionMount, env.EVAL_IMAGE]);
  Object.assign(state.environment, { EVAL_MCP_URL: `http://127.0.0.1:${port(`${prefix}-server`, 8080)}`, EVAL_CONTROL_URL: `http://127.0.0.1:${port(`${prefix}-server`, 8090)}`, EVAL_DATABASE_URL: `postgres://densemem:${encodeURIComponent(password)}@127.0.0.1:${port(`${prefix}-postgres`, 5432)}/densemem?sslmode=disable` });
  mask(state.environment.EVAL_DATABASE_URL, env); save(paths.stateFile, state);
  const startupDeadline = Date.now() + 300_000;
  for (;;) { try { const response = await fetch(`${state.environment.EVAL_MCP_URL}/health`, { signal: AbortSignal.timeout(5000) }); if (response.ok) break; } catch { /* Readiness is bounded by the startup deadline. */ } if (Date.now() >= startupDeadline) throw new Error("Production instance readiness timed out"); await delay(1000, undefined, { signal }); }
  signal?.throwIfAborted();
  const startupLogs = spawnSync("docker", ["logs", `${prefix}-server`], { encoding: "utf8", maxBuffer: 64 << 20 });
  if (startupLogs.status !== 0) throw new Error("Runner startup timing capture failed");
  Object.assign(manifest.timings_ms, startupTimings(startupLogs.stdout + startupLogs.stderr, Date.now()));
  if (!seed) {
    const team = await control(state, "POST", "/teams", { name: "public-rag-evaluation" });
    state.environment.EVAL_TEAM_ID = team.id;
    save(paths.stateFile, state);
    if (operation !== "bootstrap") {
      const credential = await control(state, "POST", `/teams/${team.id}/credentials`, { name: "evaluation runner", role: "manager", scopes: ["read", "write"] });
      mask(credential.api_key, env);
      Object.assign(state.environment, { EVAL_CREDENTIAL_ID: credential.credential.id, EVAL_API_KEY: credential.api_key });
    }
  }
  if (operation === "bootstrap" || (preparing && !seed)) {
    const layout = docker(["exec", `${prefix}-postgres`, "psql", "-U", "densemem", "-d", "densemem", "-XAtc",
      "SELECT to_regclass('public.topic_maintenance_batches') IS NOT NULL, to_regclass('public.ontology_maintenance_batches') IS NOT NULL"]).trim();
    if (layout !== "t|f" && layout !== "f|t") throw new Error("Evaluation runtime maintenance layout is incompatible");
    const legacy = layout === "f|t";
    const settingPrefix = legacy ? "ONTOLOGY_MAINTENANCE" : "TOPIC_MAINTENANCE";
    const values = { ENABLED: "false", MODEL: configured.model, MAX_CONCURRENCY: "4", TEAM_MAX_CONCURRENCY: "4", CONTEXT_WINDOW_TOKENS: String(configured.context) };
    await control(state, "PATCH", legacy ? "/config/ontology-maintenance" : "/config/topic-maintenance", {
      items: Object.entries(values).map(([key, value]) => ({ key: `${settingPrefix}_${key}`, value })),
    });
    await control(state, "POST", legacy ? "/ontology/pause" : "/topic-maintenance/pause", { operation_key: `pause-${paths.runID}` });
  }
  save(paths.stateFile, state); save(paths.manifestFile, manifest);
  if (resumable && !checkpoint) save(paths.checkpointFile, checkpointIdentity);
  return { paths, state, manifest, seedDir };
}

export async function cleanup(env, { retainVolume = false, scoring = false } = {}) {
  const paths = location(env, scoring);
  if (retainVolume && (!paths.seedBuildID || !fs.existsSync(paths.checkpointFile))) throw new Error("Retaining a volume requires its local seed checkpoint");
  if (!fs.existsSync(paths.stateFile)) { process.stdout.write("No evaluation runtime was allocated.\n"); return; }
  const state = read(paths.stateFile);
  if (state.runID !== paths.runID || (env.EVAL_CAMPAIGN_STAGE &&
      !isDeepStrictEqual(state.campaign, campaignIdentity(env, paths.runID, env.EVAL_MODE === "live" ? env.EVAL_SEED_IMAGE : state.campaign?.seed_image)))) {
    throw new Error("Runtime cleanup receipt does not belong to this job");
  }
  if (retainVolume) {
    const checkpoint = read(paths.checkpointFile);
    if (checkpoint.run_id !== paths.runID || checkpoint.volume !== state.volume || state.volume !== `densemem-eval-${paths.runID}-postgres`) throw new Error("Checkpoint volume ownership differs from this dataset job");
    ownedResource(JSON.parse(docker(["volume", "inspect", state.volume]))[0], paths.runID);
  }
  for (const name of state.containers) {
    const listed = docker(["container", "ls", "--all", "--filter", `name=^${name}$`, "--format", "{{.ID}}"]);
    if (!listed) continue;
    const actual = JSON.parse(docker(["container", "inspect", name]))[0];
    ownedResource({ Labels: actual.Config.Labels }, paths.runID);
    if (actual.State.Running) docker(["container", "stop", "--signal=SIGTERM", "--timeout=60", actual.Id], { timeout: 120_000 });
    docker(["container", "rm", "--volumes", actual.Id]);
  }
  for (const [kind, name] of [["volume", state.volume], ["network", state.network]]) {
    if (kind === "volume" && retainVolume) continue;
    if (!docker([kind, "ls", "--filter", `label=${label}=${paths.runID}`, "--format", "{{.Name}}"]).split("\n").includes(name)) {
      if (docker([kind, "ls", "--format", "{{.Name}}"]).split("\n").includes(name)) throw new Error("Recorded cleanup resource changed ownership");
      continue;
    }
    ownedResource(JSON.parse(docker([kind, "inspect", name]))[0], paths.runID);
    docker([kind, "rm", name]);
  }
  if (docker(["container", "ls", "--all", "--filter", `label=${label}=${paths.runID}`, "--quiet"])) throw new Error("Owned runtime cleanup is incomplete");
  for (const kind of ["volume", "network"]) {
    const owned = docker([kind, "ls", "--filter", `label=${label}=${paths.runID}`, "--format", "{{.Name}}"]).split("\n").filter(Boolean);
    if (owned.some((name) => kind !== "volume" || !retainVolume || name !== state.volume)) throw new Error("Owned storage or network cleanup is incomplete");
  }
  for (const file of ["server.env", "postgres.env"]) { const target = path.join(paths.directory, file); if (fs.existsSync(target)) fs.unlinkSync(target); }
  recordCleanup(env, paths, state);
  const storage = retainVolume ? "PostgreSQL checkpoint retained" : "borrowed images retained";
  process.stdout.write(`Evaluation runtime ${paths.runID} removed; ${storage}.\n`);
}

export function recordCleanup(env, paths, state) {
  delete state.environment;
  save(paths.stateFile, state);
  const output = path.join(paths.directory, "public");
  if (paths.condition && ((!env.EVAL_CAMPAIGN_STAGE && env.EVAL_RETRIEVAL_PASS) || fs.existsSync(path.join(output, "scores.json")))) {
    const receipt = env.EVAL_CAMPAIGN_STAGE
      ? campaignCleanup(env, state, read(path.join(output, "scores.json")))
      : { run_id: paths.runID, complete: true };
    save(path.join(output, "cleanup.json"), receipt);
  }
}

export async function diagnostics(env, { scoring = false } = {}) {
  const paths = location(env, scoring);
  if (!fs.existsSync(paths.stateFile) || fs.existsSync(path.join(paths.directory, "public/scores.json"))) return;
  const state = read(paths.stateFile);
  if (state.runID !== paths.runID) throw new Error("Startup log ownership mismatch");
  const files = fs.readdirSync(paths.directory, { recursive: true }).filter((file) => ["postgres-failure.log", "seed-failure.log"].includes(path.basename(file))).map((file) => path.join(paths.directory, file));
  const name = "densemem-eval-" + paths.runID + "-server";
  if (await dockerAsync(["container", "ls", "--all", "--filter", "name=^" + name + "$", "--quiet"])) {
    const actual = JSON.parse(await dockerAsync(["container", "inspect", name]))[0];
    ownedResource({ Labels: actual.Config.Labels }, paths.runID);
    const result = await runCommand("docker", ["logs", name]);
    const file = path.join(paths.directory, "server.log");
    fs.writeFileSync(file, result.stdout + result.stderr, { mode: 0o600 });
    files.push(file);
  }
  for (const file of files) {
    const environment = { ...privateEnvironment(state, env), EVAL_SERVER_LOG_FILE: file };
    await runCommand(env.EVAL_RUNNER_BINARY, ["validate", paths.manifestFile], { env: environment, forwardOutput: true });
  }
  return files.length !== 0;
}

export async function main(mode, env = process.env, signal) {
  requireRunner(env);
  if (!["live", "fixtures"].includes(env.EVAL_MODE)) throw new Error("Invalid evaluation mode");
  const live = env.EVAL_MODE === "live";
  const phase = env.EVAL_PHASE || "answers";
  if (env.EVAL_CAMPAIGN_STAGE || env.EVAL_CAMPAIGN_PINS) {
    campaignSettings(env, mode);
    if (mode === "aggregate") {
      const comparison = aggregateCampaignStage(env);
      const dir = path.join(env.RUNNER_TEMP, "evaluation-reports", "aggregate");
      fs.mkdirSync(dir, { recursive: true });
      save(path.join(dir, "comparison.json"), comparison);
      campaignLog(env, "evaluation_phase_finished", { complete: comparison.complete, expected: comparison.expected,
        completed: comparison.completed, failures: comparison.failures, capture: comparison.capture, cleanup: comparison.cleanup,
        elapsed_ms: comparison.elapsed_ms, image: env.EVAL_IMAGE }, comparison.complete ? "INFO" : "ERROR");
      if (!comparison.complete) throw new Error("Campaign stage incomplete");
      fs.appendFileSync(env.GITHUB_OUTPUT, "completed_stage=" + env.EVAL_CAMPAIGN_STAGE + "\n");
      return;
    }
  }
  if (!["answers", "retrieval", "previous_prompt"].includes(phase) ||
      (phase !== "answers" && (!live || !/^[1-9][0-9]*$/.test(env.EVAL_PR_NUMBER || "")))) throw new Error("Invalid PR evaluation phase");
  if (phase === "retrieval" && ["run", "diagnostics", "recover", "cleanup"].includes(mode)) return retrievalCampaign(mode, env, signal);
  const registryPath = live ? "tests/eval/datasets.json" : "tests/eval/fixtures/datasets.json";
  const selection = live ? env.EVAL_DATASET_SELECTION : undefined;
  if (mode === "matrix") {
    const workers = resolveAnswerWorkers(env.EVAL_ANSWER_WORKERS);
    const datasets = evaluationDatasets(read(registryPath), selection);
    const matrix = { include: datasets.map(({ id }) => ({ dataset: id })) };
    const maxParallel = Math.floor(20 / workers);
    fs.appendFileSync(env.GITHUB_OUTPUT, `matrix=${JSON.stringify(matrix)}\nanswer_workers=${workers}\nmax_parallel=${maxParallel}\n`);
    if (env.GITHUB_STEP_SUMMARY) fs.appendFileSync(env.GITHUB_STEP_SUMMARY, `Answer workers per job: ${workers}. Concurrent jobs: up to ${maxParallel}.\n`);
    return;
  }
  if (mode === "pin-seeds" && live) {
    const bytes = fs.readFileSync(registryPath);
    const registry = JSON.parse(bytes);
    const registryHash = sha256(bytes);
    const images = {};
    const campaign = env.EVAL_CAMPAIGN_PREVIEW;
    if (Object.hasOwn(env, "EVAL_CAMPAIGN_PREVIEW")) {
      if (!campaign) throw new Error("Missing campaign image receipt");
      try {
        const receipt = JSON.parse(campaign);
        docker(["pull", "--quiet", "--platform", "linux/amd64", env.EVAL_IMAGE]);
        const inspected = JSON.parse(docker(["image", "inspect", env.EVAL_IMAGE]))[0];
        const resolved = verifyCampaignImage(env, inspected, receipt);
        campaignLog(env, "evaluation_image_verified", { expected: env.EVAL_IMAGE, observed: resolved.image, revision: resolved.revision,
          publisher: receipt.run_id, publisher_attempt: receipt.run_attempt });
      } catch (cause) {
        throw new Error("Campaign preview verification failed", { cause });
      }
    }
    for (const { id, corpus } of evaluationDatasets(registry, selection)) {
      const reference = seedReference(id, env.EVAL_SEED_VERSION || "latest");
      const name = `seed-pin-${env.GITHUB_RUN_ID}-${id}-off`;
      const directory = path.join(env.RUNNER_TEMP, name);
      const details = { run_id: env.GITHUB_RUN_ID, dataset: id, condition: "off", reference,
        source_revision: env.EVAL_SOURCE_REVISION, image: env.EVAL_IMAGE, expected_registry_sha256: registryHash, expected_rows: corpus.rows };
      const started = Date.now();
      let failure = "registry_lookup_failed";
      try {
        const image = await resolveSeedImage(reference, env);
        if (!image) {
          failure = "published_seed_missing";
          throw new Error(failure);
        }
        details.seed_image = image;
        failure = "seed_extraction_failed";
        const bootable = { bootable: true };
        extractSeed(docker, image, directory, name, name, bootable);
        failure = "seed_verification_failed";
        const seed = await verifySeedFiles(directory, id, registryHash, corpus.rows, { ...bootable, diagnostic: details });
        images[id] = campaign ? campaignSeed(image, seed, env.EVAL_SEED_VERSION) : { image };
        process.stdout.write(`${JSON.stringify({ level: "INFO", event: "eval_seed_pinned", ...details, elapsed_ms: Date.now() - started })}\n`);
      } catch (error) {
        if (failure === "seed_verification_failed") failure = seedVerificationReason(error);
        images[id] = { failure };
        process.stderr.write(`${JSON.stringify({ level: "ERROR", event: "eval_seed_pin_failed", ...details, reason: failure, elapsed_ms: Date.now() - started })}\n`);
      } finally {
        fs.rmSync(directory, { recursive: true, force: true });
      }
    }
    if (campaign) {
      checkPins(images, env.EVAL_SEED_VERSION);
      campaignLog(env, "evaluation_seeds_verified", { images, pins_sha256: sha256(JSON.stringify(images)) });
    }
    fs.appendFileSync(env.GITHUB_OUTPUT, `images=${JSON.stringify(images)}\n`);
    return;
  }
  if (mode === "cleanup") {
    try { await cleanup(env, { scoring: true }); }
    finally { if (!live) await cleanup(env); }
    return;
  }
  if (mode === "diagnostics") {
    const scoring = live || fs.existsSync(location(env, true).stateFile);
    return diagnostics(env, { scoring });
  }
  if (mode === "recover") {
    const paths = location(env, true);
    if (!fs.existsSync(path.join(paths.directory, "score-checkpoint", "verified-seed.json")) ||
        fs.existsSync(path.join(paths.directory, "public", "scores.json"))) return;
    await runCommand(env.EVAL_RUNNER_BINARY, ["recover", paths.manifestFile], { env: privateEnvironment({ environment: {} }, env), forwardOutput: true, timeout: 60_000 });
    return;
  }
  if (mode === "aggregate") {
    const registry = read(registryPath);
    const datasets = evaluationDatasets(registry, selection);
    const root = path.join(env.RUNNER_TEMP, "evaluation-reports");
    const reports = [];
    for (const file of fs.existsSync(root) ? fs.readdirSync(root, { recursive: true }) : []) {
      if (path.basename(file) !== "scores.json") continue;
      let report;
      try {
        report = read(path.join(root, file));
      } catch {
        process.stderr.write("One numeric evaluation report could not be read. Its dataset remains incomplete.\n");
        continue;
      }
      let clean;
      try {
        const receipt = path.join(root, path.dirname(file), "cleanup.json");
        if (fs.existsSync(receipt)) clean = read(receipt);
      } catch {
        process.stderr.write("One evaluation cleanup receipt could not be read. Its scores remain available.\n");
      }
      reports.push({ ...report, owned_cleanup: clean?.complete === true && clean.run_id === report?.identity?.run_id });
    }
    const source = env.EVAL_SOURCE_REVISION;
    const image = env.EVAL_IMAGE;
    const workers = resolveAnswerWorkers(env.EVAL_ANSWER_WORKERS);
    if (phase === "retrieval") {
      const comparison = aggregateRetrieval(datasets, reports, { runID: env.GITHUB_RUN_ID, source, image, pr: env.EVAL_PR_NUMBER,
        registryHash: sha256(fs.readFileSync(registryPath)), answerWorkers: workers, pins: JSON.parse(env.EVAL_PINNED_SEEDS) });
      fs.mkdirSync(path.join(root, "aggregate"), { recursive: true });
      save(path.join(root, "aggregate/comparison.json"), comparison);
      fs.appendFileSync(env.GITHUB_STEP_SUMMARY, ["### Initial Recall", "", "|Dataset|Pass|Complete|R@5|R@10|All@10|p50 ms|p95 ms|p99 ms|",
        "|---|---|---|---|---|---|---|---|---|", ...comparison.passes.map(p => [p.dataset, p.pass, p.complete, p.summary?.recall_at_5,
          p.summary?.recall_at_10, p.summary?.all_support_at_10, p.summary?.p50_ms, p.summary?.p95_ms, p.summary?.p99_ms]
          .map(v => typeof v === "number" ? v.toFixed(4) : v ?? "unavailable").join("|")), ""].join("\n"));
      if (!comparison.complete) process.exitCode = 1;
      return;
    }
    const report = { ...aggregate({ ...registry, datasets }, reports, { phase, pr: env.EVAL_PR_NUMBER,
      runID: env.GITHUB_RUN_ID, source, image,
      registryHash: sha256(fs.readFileSync(registryPath)), answerWorkers: workers,
      pins: live ? JSON.parse(env.EVAL_PINNED_SEEDS) : undefined,
    }), full_public_campaign: live && phase === "answers" && datasets.length === registry.datasets.length };
    fs.mkdirSync(path.join(root, "aggregate"), { recursive: true }); save(path.join(root, "aggregate/comparison.json"), report);
    const heading = live ? datasets.map(({ id }) => id).join(", ") : "Synthetic fixtures";
    const markdown = evaluationSummary(report, { heading, source, image, workers });
    fs.appendFileSync(env.GITHUB_STEP_SUMMARY, markdown);
    if (!report.complete) {
      process.exitCode = 1;
    } else if (report.full_public_campaign) {
      const receipt = JSON.stringify({ run_id: env.GITHUB_RUN_ID, source, image, datasets: datasets.length, answers: report.completed_answers, markdown });
      if (Buffer.byteLength(receipt) > 48_000) throw new Error("Public evaluation summary exceeds its output limit");
      fs.appendFileSync(env.GITHUB_OUTPUT, `complete_report=${receipt}\n`);
    }
    return;
  }
  if (mode !== "run") throw new Error("Unsupported workflow operation");
  if (live) {
    const runtime = await setup(env, { signal });
    return runBinary("run", runtime, env, signal);
  }
  const { seedImage, apiKey } = await prepareFixtureSeed(env, signal);
  const runtime = await setup(env, { seedImage, apiKey, signal });
  return runBinary("run", runtime, env, signal);
}

async function finishPass(mode, env) {
  const paths = location(env, true);
  if (!fs.existsSync(paths.stateFile)) return;
  if (mode === "diagnostics") return fs.existsSync(path.join(paths.directory, "public", "cleanup.json")) ? undefined : diagnostics(env, { scoring: true });
  const output = path.join(paths.directory, "public");
  if (mode === "recover") {
    if (fs.existsSync(path.join(paths.directory, "score-checkpoint/verified-seed.json")) && !fs.existsSync(path.join(output, "scores.json"))) {
      await runCommand(env.EVAL_RUNNER_BINARY, ["recover", paths.manifestFile], { env: privateEnvironment({ environment: {} }, env), forwardOutput: true, timeout: 60_000 });
    }
    return;
  }
  try {
    if (!fs.existsSync(path.join(output, "cleanup.json"))) await cleanup(env, { scoring: true });
  } finally {
    const root = location({ ...env, EVAL_RETRIEVAL_PASS: "" }, true);
    const destination = path.join(root.directory, "public", env.EVAL_RETRIEVAL_PASS);
    fs.mkdirSync(destination, { recursive: true, mode: 0o700 });
    for (const name of ["scores.json", "cleanup.json"]) {
      if (fs.existsSync(path.join(output, name))) save(path.join(destination, name), read(path.join(output, name)));
    }
  }
}

export async function retrievalCampaign(mode, env, signal) {
  const base = location({ ...env, EVAL_RETRIEVAL_PASS: "b-live-1" }, true);
  const vectorFile = path.join(base.directory, "vectors.json");
  const errors = [];
  try {
    for (const pass of retrievalPasses) {
      const job = { ...env, EVAL_RETRIEVAL_PASS: pass };
      if (mode !== "run") {
        try { await finishPass(mode, job); } catch (error) { errors.push(error); }
        continue;
      }
      signal?.throwIfAborted();
      try {
        const runtime = await setup(job, { signal });
        await runBinary("run", runtime, job, signal);
      } catch (error) {
        if (job.EVAL_CAMPAIGN_STAGE) campaignLog(job, "evaluation_campaign_rejected", {
          reason: Date.now() >= Number(job.EVAL_MODEL_DEADLINE_EPOCH) * 1000 ? "model_deadline" : "retrieval_pass_failed",
          next_action: "inspect protected replay and capture evidence for this pass" }, "ERROR");
        errors.push(error);
        for (const stage of ["diagnostics", "recover"]) {
          try { await finishPass(stage, job); } catch (cause) { errors.push(cause); }
        }
      } finally {
        await finishPass("cleanup", job);
      }
      if (errors.length) break;
    }
    if (errors.length) throw new AggregateError(errors, "Retrieval pass or preservation failed");
  } finally {
    if (mode === "cleanup" || mode === "run") {
      fs.rmSync(vectorFile, { force: true });
      if (fs.existsSync(base.directory)) {
        for (const file of fs.readdirSync(base.directory)) {
          if (/^(?:replay-(?:b|l|default|legacy|e|le|ler)-fixed-1\.json|\.replay-[0-9]+)$/.test(file)) {
            fs.rmSync(path.join(base.directory, file), { force: true });
          }
        }
      }
    }
  }
}

export async function prepareFixtureSeed(env, signal) {
  const prepared = await setup({ ...env, DENSE_MEM_EVAL_IMPORT_WORKERS: "4" }, { operation: "prepare", signal });
  await runBinary("prepare", prepared, env, signal);
  const postgres = `densemem-eval-${prepared.paths.runID}-postgres`;
  dumpSeed(docker, postgres, prepared.seedDir);
  await sealSeed(prepared.seedDir);
  fs.writeFileSync(path.join(prepared.seedDir, "NOTICE.md"), "# Synthetic evaluation seed\n");
  const seedImage = await buildBootableSeed(docker, postgres, prepared.seedDir, seedSecrets(prepared.state));
  const apiKey = prepared.state.environment.EVAL_API_KEY;
  await cleanup(env);
  return { seedImage, apiKey };
}

export async function runBinary(operation, { paths, state }, env = process.env, signal) {
  signal?.throwIfAborted();
  const child = spawn(env.EVAL_RUNNER_BINARY, [operation, paths.manifestFile], { stdio: "inherit", env: privateEnvironment(state, env) });
  let shutdown;
  const stop = (childSignal, cause) => {
    if (shutdown) return;
    child.kill(childSignal);
    process.stdout.write(`${JSON.stringify({ level: "INFO", event: "eval_runner_stop_requested", run_id: paths.runID, dataset: paths.dataset, cause, signal: childSignal })}\n`);
    shutdown = (async () => {
      const name = `densemem-eval-${paths.runID}-server`;
      const deadline = Date.now() + 120_000;
      const actual = JSON.parse(await dockerAsync(["container", "inspect", name], { timeout: 120_000 }))[0];
      ownedResource({ Labels: actual.Config.Labels }, paths.runID);
      if (actual.State.Running) {
        const stopTimeout = operation === "run" || cause === "external_signal" ? "--timeout=0" : "--timeout=-1";
        await dockerAsync(["container", "stop", "--signal=SIGTERM", stopTimeout, actual.Id], { timeout: Math.max(1, deadline - Date.now()) });
      }
      return true;
    })().catch(() => {
      process.stderr.write(`${JSON.stringify({ level: "ERROR", event: "eval_runner_shutdown_failed", run_id: paths.runID, dataset: paths.dataset, cause })}\n`);
      return false;
    });
  };
  const abort = () => stop(signal.reason?.signal === "SIGINT" ? "SIGINT" : "SIGTERM", "external_signal");
  signal?.addEventListener("abort", abort, { once: true });
  const cutoff = setTimeout(() => stop("SIGTERM", "model_deadline"), Math.max(1, Number(env.EVAL_MODEL_DEADLINE_EPOCH) * 1000 - Date.now()));
  try {
    const code = await new Promise((resolve, reject) => { child.once("error", reject); child.once("exit", resolve); });
    clearTimeout(cutoff);
    const stopped = shutdown ? await shutdown : true;
    if (code !== 0 || !stopped) {
      const result = path.join(paths.directory, "public", "scores.json");
      if (operation === "run" && fs.existsSync(result)) {
        const { identity, capture_failure } = read(result);
        if (identity?.run_id === paths.runID && capture_failure) {
          process.stderr.write(`${JSON.stringify({ level: "ERROR", event: "eval_capture_failed", run_id: paths.runID,
            dataset: paths.dataset, capture_failure })}\n`);
        }
      }
      throw new Error("Runner binary operation failed; inspect protected logs");
    }
    signal?.throwIfAborted();
  } finally { clearTimeout(cutoff); signal?.removeEventListener("abort", abort); }
}

export async function withScoringSignals(run) {
  const interrupt = new AbortController();
  const cancel = (signal) => interrupt.abort(Object.assign(new Error("Runner scoring interrupted"), { signal }));
  process.on("SIGINT", cancel);
  process.on("SIGTERM", cancel);
  try {
    return await run(interrupt.signal);
  } finally {
    process.off("SIGINT", cancel);
    process.off("SIGTERM", cancel);
  }
}

if (process.argv[1] && fileURLToPath(import.meta.url) === path.resolve(process.argv[1])) {
  const mode = process.argv[2];
  const run = mode === "run" ? withScoringSignals((signal) => main(mode, process.env, signal)) : main(mode);
  run.catch((error) => {
    if (process.env.EVAL_CAMPAIGN_STAGE || process.env.EVAL_CAMPAIGN_PINS || Object.hasOwn(process.env, "EVAL_CAMPAIGN_PREVIEW")) {
      const reason = /Invalid campaign caller|fresh GitHub-hosted/.test(error.message) ? "invalid_caller" :
        /campaign seed|campaign pins|seed version/.test(error.message) || error instanceof SyntaxError ? "invalid_seed_pins" :
        /Campaign phase|Invalid campaign stage/.test(error.message) ? "invalid_phase_settings" :
        mode === "cleanup" ? "cleanup_failed" : mode === "pin-seeds" ? "image_verification_failed" :
        /deadline/.test(error.message) ? "model_deadline" : "incomplete_stage";
      campaignLog(process.env, "evaluation_campaign_rejected", { operation: mode, reason,
        next_action: "inspect the first failed check and retain the incomplete receipt" }, "ERROR");
    }
    const message = /^(Missing required Actions setting:|Invalid Actions setting:|Public (?:source|seed)|Runner |Immutable |Dataset |Source validation|Production instance)/.test(error.message) ? error.message : "Evaluation workflow operation failed; inspect protected run logs.";
    process.stderr.write(`${message}\n`); process.exitCode = 1;
  });
}
