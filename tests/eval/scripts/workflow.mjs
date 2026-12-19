import fs from "node:fs";
import path from "node:path";
import { randomBytes } from "node:crypto";
import { execFile, spawn, spawnSync } from "node:child_process";
import { setTimeout as delay } from "node:timers/promises";
import { fileURLToPath } from "node:url";
import { isDeepStrictEqual } from "node:util";
import { buildBootableSeed, extractSeed, verifySeedFiles, restoreSeed, dumpSeed, sealSeed, verifySeedCredentialExclusions, seedReference, resolveSeedImage, seedVerificationReason, seedRepository, postgresImage } from "../../../.github/scripts/evaluation-seeds.mjs";
import { requireRunner, configuration, resolveAnswerWorkers, resolveImportWorkers, requireEvaluationImportSupport, registryMatrix, evaluationDatasets, sha256, aggregate, aggregateSplit, splitManifest, retrievalPasses, ownedResource } from "../../../.github/scripts/evaluation-policy.mjs";
import imagePolicy from "../../../.github/scripts/image-release-policy.cjs";
import { summarizeWeightReplay } from "./weight_replay.mjs";
import { evaluationSummary } from "./report.mjs";
import { EvaluationFailure, currentRerankJobs, isProtectedTrial } from "./rerank-job.mjs";
import { aggregateRerank } from "./rerank-aggregate.mjs";

const label = "io.dense-mem.eval.run";

export function dedicatedDecisionKey(env) {
  const key = env.DENSE_MEM_EVAL_DECISION_API_KEY;
  if (!key || key !== key.trim() || /[\r\n\0]/.test(key) ||
      [env.DENSE_MEM_EVAL_API_KEY, env.DENSE_MEM_EVAL_EMBED_API_KEY, env.DENSE_MEM_EVAL_TEAM_API_KEY,
       env.DENSE_MEM_EVAL_DATABASE_PASSWORD, env.GITHUB_TOKEN, env.GH_TOKEN].some(value => value && value.trim() === key)) {
    throw new EvaluationFailure("credential_admission", "Runner requires a separate dedicated Decision credential");
  }
  return key;
}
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

// A hop packet and provider exchange may contain private text after credential protection.
function ownedProtectedRoot(paths, env) {
  const dir = fs.lstatSync(paths.directory);
  const root = fs.realpathSync(paths.directory);
  if (!dir.isDirectory() || (dir.mode & 0o077) || dir.uid !== process.getuid() ||
      root !== path.join(fs.realpathSync(env.RUNNER_TEMP), `dense-mem-eval-${paths.runID}`)) {
    throw new Error("Runner private console directory is not owned");
  }
  return root;
}

function runnerOptions(paths, env) {
  if (!isProtectedTrial(env.EVAL_RECALL_TRIAL)) return { options: { stdio: "inherit", env }, close() {} };
  ownedProtectedRoot(paths, env);
  const target = path.join(paths.directory, "protected-console.log");
  const fd = fs.openSync(target, fs.constants.O_CREAT | fs.constants.O_WRONLY | fs.constants.O_APPEND | fs.constants.O_NOFOLLOW, 0o600);
  const stat = fs.fstatSync(fd);
  if (!stat.isFile() || (stat.mode & 0o777) !== 0o600 || stat.uid !== process.getuid() || stat.nlink !== 1) {
    fs.closeSync(fd);
    throw new Error("Runner private console is not protected");
  }
  return { options: { stdio: ["ignore", fd, fd], env: { ...env, EVAL_PRIVATE_CONSOLE: target } }, close: () => fs.closeSync(fd) };
}

function verifyRunnerOperation(operation, paths, env) {
  const sink = runnerOptions(paths, env);
  try {
    const child = spawnSync(env.EVAL_RUNNER_BINARY, [operation, paths.manifestFile], { ...sink.options, timeout: 60_000 });
    if (child.status !== 0) throw new Error(operation === "validate" ? "Source validation failed before runtime allocation" : "Runner recovery failed; verify the protected receipt");
  } finally { sink.close(); }
}

const rerankPublicationDirectory = "verified-public";
const maximumRerankScores = 64 * 1024 * 1024;

function existingOwnedDirectory(directory, root, required = false) {
  const info = fs.lstatSync(directory, { throwIfNoEntry: false });
  if (!info && !required) return null;
  if (!info?.isDirectory() || (info.mode & 0o777) !== 0o700 || info.uid !== process.getuid() ||
      fs.realpathSync(directory) !== path.join(root, path.basename(directory)))
    throw new Error("Runner protected report directory is not owned");
  return directory;
}

function ownedReportStat(file, maximum, required = false) {
  const info = fs.lstatSync(file, { throwIfNoEntry: false });
  if (!info && !required) return null;
  if (!info?.isFile() || (info.mode & 0o777) !== 0o600 || info.uid !== process.getuid() || info.nlink !== 1 ||
      info.size < 2 || info.size > maximum) throw new Error("Runner protected report file is not owned or bounded");
  return info;
}

function rerankPublicationFile(paths, env, filename) {
  const root = ownedProtectedRoot(paths, env);
  const directory = existingOwnedDirectory(path.join(root, rerankPublicationDirectory), root, true);
  const file = path.join(directory, filename);
  const expected = ownedReportStat(file, filename === "scores.json" ? maximumRerankScores : 4096, true);
  const fd = fs.openSync(file, fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW | fs.constants.O_NONBLOCK);
  try {
    const actual = fs.fstatSync(fd);
    const same = st => st.isFile() && st.mode === expected.mode && st.uid === expected.uid && st.nlink === 1 &&
      st.ino === expected.ino && st.dev === expected.dev && st.size === expected.size && st.ctimeMs === expected.ctimeMs;
    if (!same(actual)) throw new Error("Runner protected report ownership changed");
    const bytes = Buffer.alloc(actual.size);
    for (let offset = 0; offset < bytes.length;) {
      const n = fs.readSync(fd, bytes, offset, bytes.length - offset, offset);
      if (n <= 0) throw new Error("Runner protected report changed during verification");
      offset += n;
    }
    if (!same(fs.fstatSync(fd))) throw new Error("Runner protected report changed during verification");
    return { bytes, file, directory };
  } finally { fs.closeSync(fd); }
}

function rerankRecoveryEnvironment(env) {
  // Recovery and publication receive only job/source/seed identity. The
  // scoring model, Control Portal and database credential variables cannot
  // cross this process boundary, even when an ancestor accidentally has them.
  const keys = ["PATH", "RUNNER_TEMP", "RUNNER_ENVIRONMENT", "GITHUB_ACTIONS", "GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT",
    "GITHUB_SHA", "GITHUB_REF", "GITHUB_WORKFLOW_SHA", "GITHUB_REPOSITORY", "EVAL_RUNNER_BINARY", "EVAL_MODEL_DEADLINE_EPOCH",
    "EVAL_BASE_REVISION", "EVAL_SOURCE_REVISION", "EVAL_IMAGE", "EVAL_SOURCE_REPOSITORY", "EVAL_PR_NUMBER", "EVAL_RECALL_TRIAL",
    "EVAL_TRIAL_STRATEGY", "EVAL_READER_POLICY", "EVAL_DATASET", "EVAL_MODE", "EVAL_PHASE", "EVAL_RETRIEVAL_PASS",
    "EVAL_MANIFEST_SHA256", "EVAL_SEED_VERSION", "EVAL_SEED_IMAGE", "EVAL_ANSWER_WORKERS", "EVAL_TRIAL_MANIFEST",
    "EVAL_PINNED_SEEDS", "EVAL_RERANK_JOB_BINDING"];
  return Object.fromEntries(keys.filter(key => env[key] !== undefined).map(key => [key, env[key]]));
}

function recoverRerankPublication(paths, env) {
  if (!fs.lstatSync(paths.directory, { throwIfNoEntry: false })) return;
  const root = ownedProtectedRoot(paths, env);
  const output = existingOwnedDirectory(path.join(root, "public"), root);
  const checkpoint = existingOwnedDirectory(path.join(root, "score-checkpoint"), root);
  const scores = output && ownedReportStat(path.join(output, "scores.json"), 128 * 1024 * 1024);
  const header = checkpoint && ownedReportStat(path.join(checkpoint, "verified-seed.json"), 128 * 1024 * 1024);
  if (!scores && !header) return;
  ownedReportStat(paths.manifestFile, 64 * 1024, true);
  if (fs.lstatSync(path.join(root, rerankPublicationDirectory), { throwIfNoEntry: false }) || !env.GITHUB_OUTPUT)
    throw new Error("Runner rerank publication staging is not fresh");
  // Always validate or recover the existing payload with the typed Go
  // runner before considering the separate sanitized staging file.
  verifyRunnerOperation("recover", paths, rerankRecoveryEnvironment(env));
  const final = rerankPublicationFile(paths, env, "scores.json");
  fs.appendFileSync(env.GITHUB_OUTPUT, "scores_sha256=" + sha256(final.bytes) + "\n");
}

function verifiedRerankScore(paths, env) {
  const score = rerankPublicationFile(paths, env, "scores.json");
  if (!/^[0-9a-f]{64}$/.test(env.EVAL_VERIFIED_SCORES_SHA256 || "") || sha256(score.bytes) !== env.EVAL_VERIFIED_SCORES_SHA256)
    throw new Error("Runner verified rerank scores changed before publication");
  return score;
}

function rerankCleanupReceipt(paths, env) {
  return { run_id: paths.runID, complete: true, version: 2, run_attempt: Number(env.GITHUB_RUN_ATTEMPT),
    rerank_binding: JSON.parse(env.EVAL_RERANK_JOB_BINDING), manifest_sha256: env.EVAL_MANIFEST_SHA256,
    scores_sha256: env.EVAL_VERIFIED_SCORES_SHA256 };
}

function verifyRerankPublication(paths, env) {
  const scores = verifiedRerankScore(paths, env);
  const receipt = rerankPublicationFile(paths, env, "cleanup.json");
  if (!env.GITHUB_OUTPUT || !isDeepStrictEqual(JSON.parse(receipt.bytes), rerankCleanupReceipt(paths, env)) ||
      !isDeepStrictEqual(fs.readdirSync(scores.directory).sort(), ["cleanup.json", "scores.json"]))
    throw new Error("Runner rerank cleanup did not prove the exact sanitized artifact pair");
  fs.chmodSync(scores.file, 0o400);
  fs.chmodSync(receipt.file, 0o400);
  fs.chmodSync(scores.directory, 0o500);
  fs.appendFileSync(env.GITHUB_OUTPUT, "ready=true\n");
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
  if (!value || /[\r\n]/.test(value)) throw new EvaluationFailure("configuration", "Invalid private runtime configuration");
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
  const reader = env.EVAL_READER_POLICY || "";
  if ((reader || env.EVAL_RECALL_TRIAL) && (!scoring || pass || seedBuildID || env.EVAL_PHASE !== "answers" ||
      !["split", "hop", "rerank"].includes(env.EVAL_RECALL_TRIAL) || !["single", "multi_turn"].includes(reader))) throw new Error("Invalid split reader identity");
  const runID = `${seedBuildID || env.GITHUB_RUN_ID}-${dataset}${condition ? "-" + condition : ""}${pass ? "-" + pass : ""}${reader ? "-" + reader : ""}`;
  const directory = path.join(seedBuildID ? env.EVAL_LOCAL_SEED_ROOT : env.RUNNER_TEMP, `dense-mem-eval-${runID}`);
  return { dataset, condition, runID, directory, seedBuildID, stateFile: path.join(directory, "runtime.json"), manifestFile: path.join(directory, "manifest.json"),
    checkpointFile: path.join(directory, "import-checkpoint.json") };
}

export function privateEnvironment(state, env) {
  const environment = { ...env, ...state.environment };
  delete environment.GH_TOKEN;
  delete environment.GITHUB_TOKEN;
  delete environment.DENSE_MEM_EVAL_DECISION_API_KEY;
  delete environment.EVAL_DECISION_KEY_SHA256;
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

function startupStep(reason, operation) {
  try {
    return operation();
  } catch (error) {
    throw new EvaluationFailure(reason, error.message);
  }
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
  if (env.EVAL_RECALL_TRIAL === "rerank") {
    if (operation !== "run" || paths.seedBuildID || fixture) throw new Error("Runner cannot bind a Decision credential on this route");
    await requireCurrentSplitSource(env);
    dedicatedDecisionKey(env);
  } else if (env.DENSE_MEM_EVAL_DECISION_API_KEY) throw new Error("Runner rejected a Decision credential outside an authorized cell");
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
  const configured = refreshing ? {
    model: fixture ? "fixture" : "dense-mem-testing", context: fixture ? 300_000 : 500_000,
    verifier: "https://127.0.0.1:1/v1", embedding: "https://127.0.0.1:1/v1",
  } : fixture ? { model: "fixture", context: 300_000, verifier: "", embedding: "" } : startupStep("configuration", () => configuration(env, { allowHTTPVerifier: Boolean(paths.seedBuildID) }));
  configured.importWorkers = preparing ? resolveImportWorkers(env.DENSE_MEM_EVAL_IMPORT_WORKERS) : 0;
  const validImage = intakeProof
    ? /^sha256:[a-f0-9]{64}$/.test(env.EVAL_IMAGE || "")
    : imagePolicy.validatePinnedProductionImageReference(env.EVAL_IMAGE || "", "markhuangai/dense-mem").valid;
  if (!/^[a-f0-9]{40}$/.test(env.EVAL_SOURCE_REVISION || "") || !validImage) throw new Error("Immutable runner source and image are required");
  if (!intakeProof && !paths.seedBuildID) startupStep("image_pull", () => docker(["pull", "--quiet", env.EVAL_IMAGE]));
  if (preparing && !fixture) requireEvaluationImportSupport(JSON.parse(docker(["image", "inspect", env.EVAL_IMAGE]))[0], { skipAISecurityReview });
  startupStep("workspace", () => fs.mkdirSync(paths.directory, { recursive: true, mode: 0o700 }));
  const registryPath = fixture ? "tests/eval/fixtures/datasets.json" : "tests/eval/datasets.json";
  const registryBytes = fs.readFileSync(registryPath);
  const registry = JSON.parse(registryBytes);
  registryMatrix(registry);
  const dataset = registry.datasets.find((row) => row.id === paths.dataset);
  if (!dataset && operation !== "bootstrap") throw new Error("Dataset is not registered");
  const dataDir = options.dataDirectory || path.join(paths.directory, "data");
  const outputDir = path.join(paths.directory, "public");
  const seedDir = options.seedDirectory || options.exportDirectory || path.join(paths.directory, "seed");
  startupStep("workspace", () => fs.mkdirSync(outputDir, { mode: 0o700, recursive: true }));
  startupStep("workspace", () => fs.mkdirSync(seedDir, { mode: 0o700, recursive: true }));
  const deadline = new Date(Number(env.EVAL_MODEL_DEADLINE_EPOCH) * 1000);
  if (!Number.isFinite(deadline.getTime()) || deadline <= new Date() || deadline > Date.now() + 330 * 60_000) throw new EvaluationFailure("deadline", "Runner model deadline is invalid");
  const manifest = { version: 1, run_id: paths.runID, workflow_run_id: paths.seedBuildID ? "" : env.GITHUB_RUN_ID, seed_build_id: paths.seedBuildID, source_revision: env.EVAL_SOURCE_REVISION, image: env.EVAL_IMAGE, registry_sha256: sha256(registryBytes), dataset: paths.dataset, mode: env.EVAL_MODE, operation, model: configured.model, embedding_model: "text-embedding-3-small", embedding_dimensions: 1536, context_window_tokens: configured.context, import_workers: configured.importWorkers, base_release: env.EVAL_BASE_RELEASE || (fixture ? "v0.0.0" : ""), seed_image: seedImage, seed_dir: seedDir, model_deadline: deadline.toISOString(), data_dir: dataDir, output_dir: outputDir, timings_ms: {}, intake_proof: intakeProof, skip_ai_security_review: skipAISecurityReview };
  if (!paths.seedBuildID) {
    manifest.pr_number = env.EVAL_PR_NUMBER || "";
    if (operation === "run") {
      manifest.evaluation_phase = env.EVAL_PHASE || "answers";
      if (pass) manifest.retrieval_pass = pass;
    }
  }
  if (env.EVAL_RECALL_TRIAL) {
    if (!fixture) requireSplitRequest(env, registry, "run");
    const expected = JSON.stringify(splitManifest(registry.datasets, env.EVAL_RECALL_TRIAL));
    if (env.EVAL_TRIAL_MANIFEST !== expected || env.EVAL_MANIFEST_SHA256 !== sha256(expected)) {
      throw new EvaluationFailure("matrix_manifest", "Dataset split manifest mismatch");
    }
    Object.assign(manifest, { version: env.EVAL_RECALL_TRIAL === "rerank" ? 4 : env.EVAL_RECALL_TRIAL === "hop" ? 3 : 2, recall_trial: env.EVAL_RECALL_TRIAL, reader_policy: env.EVAL_READER_POLICY,
      ...(env.EVAL_RECALL_TRIAL === "rerank" ? { rerank_binding: JSON.parse(env.EVAL_RERANK_JOB_BINDING) } : {}),
      ...(isProtectedTrial(env.EVAL_RECALL_TRIAL) ? { retrieval_strategy: env.EVAL_TRIAL_STRATEGY,
        hop_mapping_sha256: JSON.parse(env.EVAL_PINNED_SEEDS)[paths.dataset].mapping_sha256,
        hop_canonical_sha256: JSON.parse(env.EVAL_PINNED_SEEDS)[paths.dataset].canonical_sha256 } : {}),
      base_revision: env.EVAL_BASE_REVISION, source_repository: env.EVAL_SOURCE_REPOSITORY,
      seed_version: env.EVAL_SEED_VERSION, run_attempt: Number(env.GITHUB_RUN_ATTEMPT), manifest_sha256: env.EVAL_MANIFEST_SHA256 });
  }
  if (checkpoint) manifest.resume_scope = checkpoint.scope;
  if (paths.condition) manifest.condition = paths.condition;
  if (operation === "run") manifest.answer_workers = resolveAnswerWorkers(env.EVAL_ANSWER_WORKERS);
  startupStep("manifest_write", () => save(paths.manifestFile, manifest));
  const prefix = `densemem-eval-${paths.runID}`;
  const state = { runID: paths.runID, source: env.EVAL_SOURCE_REVISION, image: env.EVAL_IMAGE, network: `${prefix}-network`, volume: `${prefix}-postgres`, containers: [`${prefix}-server`, `${prefix}-postgres`, `${prefix}-seed`, ...(fixture || fixed ? [`${prefix}-provider`] : [])], environment: {} };
  const password = fixture || refreshing ? secret() : env.DENSE_MEM_EVAL_DATABASE_PASSWORD;
  const apiKey = options.apiKey || (fixture ? secret() : env.DENSE_MEM_EVAL_TEAM_API_KEY);
  const controlToken = secret();
  for (const value of [password, apiKey, controlToken]) mask(value, env);
  state.environment = { EVAL_DATABASE_PASSWORD: password, EVAL_CONTROL_TOKEN: controlToken, EVAL_API_KEY: apiKey, EVAL_SERVER_CONTAINER: `${prefix}-server`, DENSE_MEM_EVAL_API_KEY: fixture || refreshing || pass ? secret() : env.DENSE_MEM_EVAL_API_KEY, DENSE_MEM_EVAL_EMBED_API_KEY: fixture || refreshing || fixed ? secret() : env.DENSE_MEM_EVAL_EMBED_API_KEY };
  for (const key of ["DENSE_MEM_EVAL_API_KEY", "DENSE_MEM_EVAL_EMBED_API_KEY"]) mask(state.environment[key], env);
  startupStep("state_write", () => save(paths.stateFile, state));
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
      if (manifest.recall_trial && !fixture) {
        const pin = JSON.parse(env.EVAL_PINNED_SEEDS)[paths.dataset];
        if (pin.image !== seedImage || pin.canonical_sha256 !== seed.canonical_sha256 || pin.mapping_sha256 !== seed.mapping_sha256) {
          throw new Error("Dataset seed metadata differs from the pinned source");
        }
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
    if (isProtectedTrial(env.EVAL_RECALL_TRIAL)) verifyRunnerOperation("validate", paths, privateEnvironment(state, env));
    else {
      const validation = spawnSync(env.EVAL_RUNNER_BINARY, ["validate", paths.manifestFile], { stdio: "inherit", env: privateEnvironment(state, env) });
      if (validation.status !== 0) throw new Error("Source validation failed before runtime allocation");
    }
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
  if (manifest.recall_trial || (profile && profile !== "default")) {
    const binding = path.join(paths.directory, "profile.json");
    const job = manifest.recall_trial
      ? { run_id: paths.runID, profile: "", recall_trial: manifest.recall_trial, reader_policy: manifest.reader_policy,
          ...(manifest.recall_trial === "rerank" ? { rerank_binding: manifest.rerank_binding } : {}), ...(isProtectedTrial(manifest.recall_trial) ? {
          strategy: manifest.retrieval_strategy, dataset: manifest.dataset, pr_number: manifest.pr_number,
          source_revision: manifest.source_revision, base_revision: manifest.base_revision, image: manifest.image,
          registry_sha256: manifest.registry_sha256, seed_version: manifest.seed_version, seed_image: manifest.seed_image,
          mapping_sha256: manifest.hop_mapping_sha256, canonical_sha256: manifest.hop_canonical_sha256 } : {}), manifest_sha256: manifest.manifest_sha256 }
      : { run_id: paths.runID, profile };
    fs.writeFileSync(binding, JSON.stringify(job), { flag: "wx", mode: 0o444 });
    admissionMount.push("--mount", `type=bind,source=${binding},target=/run/dense-mem-recall.json,readonly`);
    serverEnv.DENSE_MEM_EVAL_RECALL_RUN = paths.runID;
    serverEnv.RECALL_EXPANSION_ENABLED = String(["legacy", "e", "le", "ler"].includes(profile));
    if (isProtectedTrial(manifest.recall_trial)) {
      if (manifest.recall_trial === "rerank") {
        // Fresh private host directory: the scoring process publishes a single
        // non-secret control receipt after both verified readbacks. The server
        // cannot write or choose its source and there is no public endpoint.
        const settingsMount = path.join(paths.directory, "rerank-admission");
        fs.mkdirSync(settingsMount, { mode: 0o755 });
        fs.chmodSync(settingsMount, 0o755);
        admissionMount.push("--mount", "type=bind,source=" + settingsMount + ",target=/run/dense-mem-rerank-admission,readonly");
        // Write only to the owned, mode-0600 environment file for the server.
        // Do not copy the key to process state, runtime receipts or manifests.
        Object.assign(serverEnv, {
          AI_DECISION_PROVIDER: "openai", AI_DECISION_API_URL: "https://api.openai.com/v1",
          AI_DECISION_API_KEY: dedicatedDecisionKey(env), AI_DECISION_MODEL: "gpt-6-luna",
          AI_DECISION_MAX_INPUT_TOKENS: "32000", AI_DECISION_MAX_QUESTION_INPUT_TOKENS: "32000",
          AI_DECISION_TIMEOUT_SECONDS: "10", AI_DECISION_MAX_CONCURRENCY: "4",
        });
      } else serverEnv.AI_DECISION_PROVIDER = "disabled";
      serverEnv.AI_VERIFIER_TOKENIZER = "o200k_base";
      serverEnv.DENSE_MEM_EVAL_BINDING_SHA256 = sha256(JSON.stringify(job));
    }
  }
  if (skipAISecurityReview) {
    serverEnv.DANGEROUSLY_SKIP_AI_SECURITY_CHECK = "true";
    admissionMount.push("--mount", "type=bind,source=" + path.join(paths.directory, "seed-admission.json") + ",target=/run/dense-mem-seed-admission.json,readonly");
  }
  for (const value of [serverVerifier, serverEmbedding, configured.verifier, configured.embedding]) mask(value, env);
  if (manifest.recall_trial && !fixture) await requireCurrentSplitSource(env);
  const serverFile = path.join(paths.directory, "server.env");
  fs.writeFileSync(serverFile, Object.entries(serverEnv).map(([key, value]) => `${key}=${value}`).join("\n") + "\n", { mode: 0o600 });
  Object.assign(state.environment, { DENSE_MEM_EVAL_VERIFIER_URL: configured.verifier, DENSE_MEM_EVAL_EMBED_URL: configured.embedding, AI_VERIFIER_API_URL: serverVerifier, AI_API_URL: serverEmbedding });
  save(paths.stateFile, state);
  signal?.throwIfAborted();
  try {
    docker(["run", "--detach", "--name", `${prefix}-server`, "--label", `${label}=${paths.runID}`, "--network", state.network, "--publish", "127.0.0.1::8080", "--publish", "127.0.0.1::8090", "--env-file", serverFile, ...admissionMount, env.EVAL_IMAGE]);
  } finally {
    if (manifest.recall_trial === "rerank") fs.unlinkSync(serverFile);
  }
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
  if (state.runID !== paths.runID) throw new Error("Runtime cleanup receipt does not belong to this job");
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
  const rerank = env.EVAL_RECALL_TRIAL === "rerank";
  if (rerank) {
    // Teardown is still required when verification failed. No receipt is
    // written unless it can prove the very bytes allowed into publication.
    delete state.environment; save(paths.stateFile, state);
    if (env.EVAL_VERIFIED_SCORES_SHA256) {
      const { directory } = verifiedRerankScore(paths, env);
      fs.writeFileSync(path.join(directory, "cleanup.json"), JSON.stringify(rerankCleanupReceipt(paths, env)) + "\n", { mode: 0o600, flag: "wx" });
    }
  } else {
    if (paths.condition && (env.EVAL_RETRIEVAL_PASS || fs.existsSync(path.join(paths.directory, "public", "scores.json")))) {
      const receipt = { run_id: paths.runID, complete: true };
      if (env.EVAL_RECALL_TRIAL) {
        Object.assign(receipt, { version: 1, run_attempt: Number(env.GITHUB_RUN_ATTEMPT), manifest_sha256: env.EVAL_MANIFEST_SHA256,
          scores_sha256: sha256(fs.readFileSync(path.join(paths.directory, "public", "scores.json"))) });
      }
      save(path.join(paths.directory, "public", "cleanup.json"), receipt);
    }
    delete state.environment; save(paths.stateFile, state);
  }
  const storage = retainVolume ? "PostgreSQL checkpoint retained" : "borrowed images retained";
  process.stdout.write(`Evaluation runtime ${paths.runID} removed; ${storage}.\n`);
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
    if (isProtectedTrial(env.EVAL_RECALL_TRIAL)) verifyRunnerOperation("validate", paths, environment);
    else await runCommand(env.EVAL_RUNNER_BINARY, ["validate", paths.manifestFile], { env: environment, forwardOutput: true });
  }
  return files.length !== 0;
}

function requireSplitRequest(env, registry, mode) {
  const datasets = evaluationDatasets(registry, env.EVAL_DATASET_SELECTION);
  const manifest = splitManifest(datasets, env.EVAL_RECALL_TRIAL);
  const expected = JSON.stringify(manifest);
  const repository = "markhuangai/dense-mem";
  if (!["split", "hop", "rerank"].includes(env.EVAL_RECALL_TRIAL) || env.EVAL_MODE !== "live" || env.EVAL_PHASE !== "answers" ||
      (env.EVAL_ANSWER_WORKERS || (mode === "matrix" && env.EVAL_RECALL_TRIAL === "rerank" ? "6" : "")) !== "6" || env.GITHUB_EVENT_NAME !== "workflow_dispatch" ||
      env.EVAL_SOURCE_REPOSITORY !== repository || env.GITHUB_REPOSITORY !== repository ||
      !env.GITHUB_REF?.startsWith("refs/heads/") || env.GITHUB_REF === "refs/heads/main" ||
      env.GITHUB_WORKFLOW_REF !== `${repository}/.github/workflows/run-evaluation.yml@${env.GITHUB_REF}` ||
      !/^[0-9a-f]{40}$/.test(env.EVAL_SOURCE_REVISION) || env.GITHUB_SHA !== env.EVAL_SOURCE_REVISION ||
      env.GITHUB_WORKFLOW_SHA !== env.EVAL_SOURCE_REVISION || !/^[0-9a-f]{40}$/.test(env.EVAL_BASE_REVISION) ||
      !/^[1-9][0-9]*$/.test(env.EVAL_PR_NUMBER) ||
      !env.EVAL_IMAGE?.startsWith(`ghcr.io/${repository}-preview:test-${env.EVAL_PR_NUMBER}@sha256:`) ||
      !imagePolicy.validatePinnedProductionImageReference(env.EVAL_IMAGE, repository).valid ||
      !env.EVAL_SEED_VERSION || env.EVAL_SEED_VERSION === "latest" ||
      datasets.length !== 5 || registry.datasets.length !== 5 ||
      datasets.some(dataset => dataset.questions.rows !== 1000 || dataset.adapter !== dataset.id || dataset.id === "bootstrap")) {
    throw new EvaluationFailure("matrix_inputs", "Dataset split trial requires the verified live PR, all five locked datasets, six workers and one dated seed");
  }
  for (const { id } of datasets) seedReference(id, env.EVAL_SEED_VERSION);
  if (mode !== "matrix" && (env.EVAL_TRIAL_MANIFEST !== expected || env.EVAL_MANIFEST_SHA256 !== sha256(expected))) {
    throw new EvaluationFailure("matrix_manifest", "Dataset split manifest mismatch");
  }
  if (["matrix", "pin-seeds", "aggregate"].includes(mode)) {
    if (env.EVAL_READER_POLICY || env.EVAL_DATASET || env.EVAL_TRIAL_STRATEGY) throw new Error("Unexpected split cell selector");
  } else if (!manifest.cells.some(cell => cell.dataset === env.EVAL_DATASET && cell.reader_policy === env.EVAL_READER_POLICY &&
      (isProtectedTrial(env.EVAL_RECALL_TRIAL) ? cell.strategy === env.EVAL_TRIAL_STRATEGY : !env.EVAL_TRIAL_STRATEGY))) {
    throw new Error("Dataset reader not in the split manifest");
  }
  if (["authorize-cell", "run", "recover", "verify-publication"].includes(mode)) {
    const pins = JSON.parse(env.EVAL_PINNED_SEEDS || "{}");
    if (!pins || Object.keys(pins).length !== datasets.length || !datasets.every(({ id }) => {
      const pin = pins[id];
      return pin?.image?.startsWith(seedRepository + "@sha256:") && /^[0-9a-f]{64}$/.test(pin.image.split(":").at(-1)) &&
        /^[0-9a-f]{64}$/.test(pin.mapping_sha256) && /^[0-9a-f]{64}$/.test(pin.canonical_sha256);
    }) || env.EVAL_SEED_IMAGE !== pins[env.EVAL_DATASET].image) throw new EvaluationFailure("seed_identity", "Dataset split seed pins are incomplete or differ from the selected job");
  }
  return manifest;
}

function githubReader(env) {
  if (!env.GITHUB_TOKEN) throw new Error("Runner read-only GitHub token unavailable");
  const repository = "markhuangai/dense-mem";
  return async endpoint => {
    try {
      const response = await fetch(`https://api.github.com/repos/${repository}/${endpoint}`, {
        headers: { authorization: `Bearer ${env.GITHUB_TOKEN}` }, redirect: "error", signal: AbortSignal.timeout(30000),
      });
      if (!response.ok) throw new Error("GitHub metadata unavailable");
      return await response.json();
    } catch {
      throw new EvaluationFailure("github_lookup", "Runner GitHub metadata unavailable");
    }
  };
}

// A queued matrix cell may start hours after dispatch. A PR can change without either ref moving.
export async function requireCurrentSplitSource(env, { issueBinding = false } = {}) {
  requireRunner(env);
  if (!env.GITHUB_TOKEN || !env.GITHUB_ACTOR || !/^[1-9][0-9]*$/.test(env.EVAL_PR_NUMBER)) {
    throw new EvaluationFailure("source_context", "Runner split source recheck unavailable");
  }
  const repository = "markhuangai/dense-mem";
  const get = githubReader(env);
  if (isProtectedTrial(env.EVAL_RECALL_TRIAL)) {
    const actors = new Set([env.GITHUB_ACTOR, env.GITHUB_TRIGGERING_ACTOR]);
    for (const actor of actors) {
      if (!actor || actor !== actor.trim() ||
          (await get(`collaborators/${encodeURIComponent(actor)}/permission`))?.permission !== "admin") {
        throw new EvaluationFailure("administrator", "Runner hop dispatch administrator permission lost or unavailable");
      }
    }
  }
  for (const [ref, revision] of [[env.GITHUB_REF, env.EVAL_SOURCE_REVISION], ["refs/heads/main", env.EVAL_BASE_REVISION]]) {
    const name = ref.slice("refs/".length).split("/").map(encodeURIComponent).join("/");
    const current = await get(`git/ref/${name}`);
    if (current?.ref !== ref || current.object?.sha !== revision) throw new EvaluationFailure("source_changed", "Runner split source or base is stale; validate a fresh PR head");
  }
  const pull = await get(`pulls/${env.EVAL_PR_NUMBER}`);
  if (String(pull?.number) !== env.EVAL_PR_NUMBER || pull.state !== "open" || pull.draft !== false ||
      pull.user?.login?.toLowerCase() !== env.GITHUB_ACTOR.toLowerCase() ||
      pull.head?.repo?.full_name?.toLowerCase() !== repository || pull.base?.repo?.full_name?.toLowerCase() !== repository ||
      `refs/heads/${pull.head.ref}` !== env.GITHUB_REF || pull.head.sha !== env.EVAL_SOURCE_REVISION ||
      pull.base.ref !== "main" || pull.base.sha !== env.EVAL_BASE_REVISION) {
    throw new EvaluationFailure("pr_changed", "Runner split pull request is no longer authorized; dispatch again from a verified own PR");
  }
  if (env.EVAL_RECALL_TRIAL === "rerank") {
    const cell = { dataset: env.EVAL_DATASET, reader_policy: env.EVAL_READER_POLICY };
    const jobs = await currentRerankJobs(env, get, [cell], true);
    const binding = jobs[cell.dataset + "/" + cell.reader_policy];
    if (issueBinding) return binding;
    if (!isDeepStrictEqual(binding, JSON.parse(env.EVAL_RERANK_JOB_BINDING || "null")))
      throw new EvaluationFailure("binding_changed", "Runner rerank job binding changed since credential admission");
  }
}

// Old schemas are available only to the credential-free receipt reader.
// There is no hosted dispatch or provider path from this function.
export function readArchivedTrial(env) {
  if (!["split","hop"].includes(env.EVAL_RECALL_TRIAL) ||
      Object.entries(env).some(([key,value]) => value && (key.endsWith("_API_KEY") ||
        ["GITHUB_TOKEN","GH_TOKEN","EVAL_CONTROL_TOKEN","DENSE_MEM_EVAL_DATABASE_PASSWORD"].includes(key)))) {
    throw new Error("Archive reader accepts only credential-free historical reports");
  }
  return workflowMain("aggregate", env, undefined, true);
}

export function main(mode, env = process.env, signal) {
  return workflowMain(mode, env, signal, false);
}

async function workflowMain(mode, env, signal, archive) {
  // The designated secret belongs in the approved scoring server only.
  if (env === process.env && env.DENSE_MEM_EVAL_DECISION_API_KEY) {
    env = { ...env };
    delete process.env.DENSE_MEM_EVAL_DECISION_API_KEY;
  }
  requireRunner(env);
  if (!["live", "fixtures"].includes(env.EVAL_MODE)) throw new Error("Invalid evaluation mode");
  const live = env.EVAL_MODE === "live";
  if (!archive && (env.EVAL_RECALL_TRIAL === "split" || env.EVAL_RECALL_TRIAL === "hop"))
    throw new Error("Runner requires a new dispatch with the derived policy; historical protocols are read-only");
  if (!archive && live && env.GITHUB_EVENT_NAME === "workflow_dispatch" && env.GITHUB_REF?.startsWith("refs/heads/") &&
      env.GITHUB_WORKFLOW_REF === "markhuangai/dense-mem/.github/workflows/run-evaluation.yml@" + env.GITHUB_REF) {
    const expected = env.EVAL_PR_NUMBER && env.GITHUB_REF !== "refs/heads/main" ? "rerank" : "";
    if (expected && env.EVAL_IMAGE_REVISION !== env.GITHUB_SHA)
      throw new EvaluationFailure("image_revision", "Runner rerank image revision differs from the workflow");
    if ((env.EVAL_RECALL_TRIAL || "") !== expected) throw new Error("Runner requires the derived policy of this workflow and branch");
  }
  if (env.DENSE_MEM_EVAL_DECISION_API_KEY && !(env.EVAL_RECALL_TRIAL === "rerank" && mode === "run"))
    throw new Error("Runner rejected a Decision credential outside scoring");
  if ((env.EVAL_PHASE && env.EVAL_PHASE !== "answers") || env.EVAL_RETRIEVAL_PASS || env.EVAL_CAMPAIGN_STAGE || env.EVAL_CAMPAIGN_PINS) {
    throw new Error("The evaluation workflow only supports current answers");
  }
  const registryPath = live ? "tests/eval/datasets.json" : "tests/eval/fixtures/datasets.json";
  const selection = live ? env.EVAL_DATASET_SELECTION : undefined;
  const trial = env.EVAL_RECALL_TRIAL ? requireSplitRequest(env, read(registryPath), mode) : null;
  if (env.EVAL_RECALL_TRIAL !== "rerank" && env.EVAL_RERANK_JOB_BINDING)
    throw new Error("Runner rejected rerank metadata on a different protocol");
  if (!trial && (env.EVAL_READER_POLICY || env.EVAL_TRIAL_STRATEGY || env.EVAL_TRIAL_MANIFEST || env.EVAL_MANIFEST_SHA256)) {
    throw new Error("Unexpected split identity on a shared evaluation");
  }
  if (mode === "authorize-cell") {
    if (trial?.recall_trial !== "rerank" || env.EVAL_RERANK_JOB_BINDING || !env.GITHUB_ENV)
      throw new EvaluationFailure("cell_binding", "Runner cannot issue a new cell binding");
    const binding = await requireCurrentSplitSource(env, { issueBinding: true });
    fs.appendFileSync(env.GITHUB_ENV, "EVAL_RERANK_JOB_BINDING=" + JSON.stringify(binding) + "\n");
    return;
  }
  if (mode === "matrix") {
    const workers = resolveAnswerWorkers(env.EVAL_ANSWER_WORKERS || (trial?.recall_trial === "rerank" ? "6" : "4"));
    const datasets = evaluationDatasets(read(registryPath), selection);
    const matrix = { include: trial ? trial.cells : datasets.map(({ id }) => ({ dataset: id })) };
    if (trial) {
      const manifest = JSON.stringify(trial);
      fs.appendFileSync(env.GITHUB_OUTPUT, `trial_manifest=${manifest}\nmanifest_sha256=${sha256(manifest)}\n`);
    }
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
    const resolved = trial && JSON.parse(env.EVAL_RESOLVED_SEEDS || "{}");
    for (const { id, corpus } of evaluationDatasets(registry, selection)) {
      const reference = seedReference(id, env.EVAL_SEED_VERSION || "latest");
      const name = `seed-pin-${env.GITHUB_RUN_ID}-${id}-off`;
      const directory = path.join(env.RUNNER_TEMP, name);
      const details = { run_id: env.GITHUB_RUN_ID, dataset: id, condition: "off", reference,
        source_revision: env.EVAL_SOURCE_REVISION, image: env.EVAL_IMAGE, expected_registry_sha256: registryHash, expected_rows: corpus.rows };
      const started = Date.now();
      let failure = "registry_lookup_failed";
      try {
        const image = trial ? resolved[id] : await resolveSeedImage(reference, env);
        if (trial && (typeof image !== "string" || !image.startsWith(seedRepository + "@sha256:") ||
            !/^[0-9a-f]{64}$/.test(image.slice((seedRepository + "@sha256:").length))))
          throw new Error("Invalid resolved seed digest");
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
        images[id] = trial ? { image, mapping_sha256: seed.mapping_sha256, canonical_sha256: seed.canonical_sha256 } : { image };
        process.stdout.write(`${JSON.stringify({ level: "INFO", event: "eval_seed_pinned", ...details, elapsed_ms: Date.now() - started })}\n`);
      } catch (error) {
        if (failure === "seed_verification_failed") failure = seedVerificationReason(error);
        images[id] = { failure };
        process.stderr.write(`${JSON.stringify({ level: "ERROR", event: "eval_seed_pin_failed", ...details, reason: failure, elapsed_ms: Date.now() - started })}\n`);
      } finally {
        fs.rmSync(directory, { recursive: true, force: true });
      }
    }
    if (trial && Object.values(images).some(pin => pin.failure)) throw new EvaluationFailure("seed_verification", "Incomplete verified rerank seeds");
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
  if (mode === "verify-publication") {
    if (trial?.recall_trial !== "rerank") throw new Error("Runner publication check requires a protected rerank cell");
    return verifyRerankPublication(location(env, true), env);
  }
  if (mode === "recover") {
    const paths = location(env, true);
    if (trial?.recall_trial === "rerank") return recoverRerankPublication(paths, env);
    if (!fs.existsSync(path.join(paths.directory, "score-checkpoint", "verified-seed.json")) ||
        fs.existsSync(path.join(paths.directory, "public", "scores.json"))) return;
    if (isProtectedTrial(env.EVAL_RECALL_TRIAL)) verifyRunnerOperation("recover", paths, privateEnvironment({ environment: {} }, env));
    else await runCommand(env.EVAL_RUNNER_BINARY, ["recover", paths.manifestFile], { env: privateEnvironment({ environment: {} }, env), forwardOutput: true, timeout: 60_000 });
    return;
  }
  if (mode === "aggregate") {
    const registry = read(registryPath);
    const datasets = evaluationDatasets(registry, selection);
    const root = path.join(env.RUNNER_TEMP, "evaluation-reports");
    const downloaded = env.EVAL_DOWNLOAD_OUTCOME === "success";
    const reports = [];
    const failures = [];
    const rerank = trial?.recall_trial === "rerank";
    const expectedFolders = new Set(trial?.cells.map(({ dataset, reader_policy }) => "evaluation-" + dataset + "-off-" + reader_policy));
    // Enumerate only the allowed artifact depth on the current route; unknown
    // nested contents are not traversed or opened.
    const listNumeric = () => {
      const entries = fs.readdirSync(root, { withFileTypes: true });
      if (entries.length > expectedFolders.size) failures.push("unexpected numeric artifact count");
      return entries.filter(entry => {
        if (entry.isDirectory() && expectedFolders.has(entry.name)) return true;
        failures.push("unexpected numeric artifact entry");
        return false;
      }).flatMap(({ name }) => {
        const entries = fs.readdirSync(path.join(root, name), { withFileTypes: true });
        if (entries.some(entry => !entry.isFile() || !["scores.json","cleanup.json"].includes(entry.name)))
          failures.push("unexpected numeric artifact contents");
        return [name, ...entries.filter(entry => entry.isFile() && ["scores.json","cleanup.json"].includes(entry.name))
          .map(entry => path.join(name,entry.name))];
      });
    };
    const files = downloaded && fs.existsSync(root) ? rerank ? listNumeric() : fs.readdirSync(root, { recursive: true }) : [];
    if (trial) {
      const expected = new Set(trial.cells.flatMap(({ dataset, reader_policy }) => {
        const name = `evaluation-${dataset}-off-${reader_policy}`;
        return [name, path.join(name, "scores.json"), path.join(name, "cleanup.json")];
      }));
      if (files.length !== expected.size || !files.every(file => expected.has(file))) failures.push("unexpected or missing split artifacts");
    }
    let remainingBytes = 512 * 1024 * 1024;
    const readArtifact = (file, limit) => {
      if (rerank) {
        const stat = fs.lstatSync(file);
        if (!stat.isFile() || stat.nlink !== 1 || stat.size < 2 || stat.size > limit || stat.size > remainingBytes ||
            fs.realpathSync(file) !== path.join(fs.realpathSync(root), path.relative(root, file))) throw new Error("unexpected numeric artifact");
        remainingBytes -= stat.size;
      }
      return fs.readFileSync(file);
    };
    for (const file of files) {
      if (path.basename(file) !== "scores.json") continue;
      let report, scoresHash, cleanupHash;
      try {
        const bytes = readArtifact(path.join(root, file), 64 * 1024 * 1024);
        report = JSON.parse(bytes);
        if (trial) scoresHash = sha256(bytes);
      } catch {
        process.stderr.write("One numeric evaluation report could not be read. Its dataset remains incomplete.\n");
        continue;
      }
      let clean;
      try {
        const receipt = path.join(root, path.dirname(file), "cleanup.json");
        if (fs.existsSync(receipt)) {
          const bytes = readArtifact(receipt, 4096);
          clean = JSON.parse(bytes);
          if (trial) cleanupHash = sha256(bytes);
        }
      } catch {
        process.stderr.write("One evaluation cleanup receipt could not be read. Its scores remain available.\n");
      }
      const owned = clean?.complete === true && clean.run_id === report?.identity?.run_id;
      if (trial) {
        const name = `evaluation-${report?.identity?.dataset}-off-${report?.identity?.reader_policy}`;
        const verified = owned && path.dirname(file) === name && clean.version === (rerank ? 2 : 1) &&
          (rerank ? Object.keys(clean).length === 7 && clean.rerank_binding && isDeepStrictEqual(clean.rerank_binding, report.identity.rerank_binding)
            : !Object.hasOwn(clean, "rerank_binding")) && clean.run_attempt === 1 &&
          clean.manifest_sha256 === env.EVAL_MANIFEST_SHA256 && clean.scores_sha256 === scoresHash;
        const transferMismatch = path.dirname(file) !== name || (clean != null && !verified);
        reports.push({ ...report, scores_sha256: scoresHash, cleanup_sha256: cleanupHash, owned_cleanup: verified, transfer_mismatch: transferMismatch });
      } else reports.push({ ...report, owned_cleanup: owned });
    }
    const source = env.EVAL_SOURCE_REVISION;
    const image = env.EVAL_IMAGE;
    const workers = resolveAnswerWorkers(env.EVAL_ANSWER_WORKERS);
    let jobs = {};
    if (rerank) {
      try { jobs = await currentRerankJobs(env, githubReader(env), trial.cells); }
      catch { failures.push("current hosted job binding inventory unavailable"); }
    }
    const summarize = rerank ? aggregateRerank : trial ? aggregateSplit : aggregate;
    const report = summarize({ ...registry, datasets }, reports, {
      jobs, trial: trial?.recall_trial, repository: env.EVAL_SOURCE_REPOSITORY, base: env.EVAL_BASE_REVISION, seedVersion: env.EVAL_SEED_VERSION, manifestHash: env.EVAL_MANIFEST_SHA256,
      runID: env.GITHUB_RUN_ID, source, image, pr: env.EVAL_PR_NUMBER,
      registryHash: sha256(fs.readFileSync(registryPath)), answerWorkers: workers,
      pins: live ? JSON.parse(env.EVAL_PINNED_SEEDS || "{}") ?? {} : undefined,
    });
    if (!downloaded) failures.push("numeric artifact download did not succeed");
    if (env.EVAL_DATASET_RESULT !== "success") failures.push("dataset jobs did not succeed");
    if (failures.length) {
      report.complete = false;
      report.failure = [...failures, report.failure].filter(Boolean).join(", ");
    }
    if (!archive && env.EVAL_IMAGE_REVISION) {
      report.image_revision = env.EVAL_IMAGE_REVISION;
      report.requested_image = env.EVAL_REQUESTED_IMAGE;
      report.scoring_method = live ? rerank ? "rerank" : "shared" : "fixtures";
    }
    report.full_public_campaign = !trial && live && datasets.length === registry.datasets.length;
    if (trial) {
      if (rerank) report.rerank_complete = report.complete;
      else if (trial.recall_trial === "hop") report.hop_complete = report.complete;
      else report.split_complete = report.complete;
      for (const row of trial.recall_trial === "split" ? report.datasets : []) {
        const cell = row.cells.find(c => c.reader_policy === "single" && c.complete);
        if (!cell) continue;
        const source = reports.find(r => r.identity === cell.identity);
        cell.weight_replay = summarizeWeightReplay(source.scores);
      }
    }
    console.info("evaluation_results", JSON.stringify({ run_id: env.GITHUB_RUN_ID, attempt: env.GITHUB_RUN_ATTEMPT,
      download: env.EVAL_DOWNLOAD_OUTCOME, dataset_jobs: env.EVAL_DATASET_RESULT, complete: report.complete,
      completed: report.completed_answers, expected: report.expected_answers,
      datasets: report.datasets.map(row => ({ id: row.dataset, complete: row.complete, completed: row.completed,
        expected: row.expected, unavailable: Boolean(row.unavailable), cleanup: row.owned_cleanup })) }));
    fs.mkdirSync(path.join(root, "aggregate"), { recursive: true }); save(path.join(root, "aggregate/comparison.json"), report);
    const heading = live ? datasets.map(({ id }) => id).join(", ") : "Synthetic fixtures";
    const markdown = evaluationSummary(report, { heading, source, image, workers });
    fs.appendFileSync(env.GITHUB_STEP_SUMMARY, markdown);
    if (!report.complete) {
      process.exitCode = 1;
    } else if (report.full_public_campaign || report.split_complete || report.hop_complete || report.rerank_complete) {
      const splitReceipt = trial ? { recall_trial: trial.recall_trial, ...(rerank ? { rerank_version: 1, rerank_complete: true } : trial.recall_trial === "hop" ? { hop_version: 1, hop_complete: true } : { split_version: 1, split_complete: true }), full_public_campaign: false,
        run_attempt: report.run_attempt, pr_number: report.pr_number, base_revision: report.base_revision,
        seed_version: report.seed_version, answer_workers: workers,
        cells: report.datasets.flatMap(row => row.cells.map(cell => ({ run_id: cell.identity.run_id, completed: cell.completed,
          scores_sha256: cell.scores_sha256, cleanup_sha256: cell.cleanup_sha256,
          ...(rerank ? { rerank_binding: jobs[row.dataset + "/" + cell.reader_policy] } : {}) }))) } : {};
      const receipt = JSON.stringify({ ...splitReceipt, run_id: env.GITHUB_RUN_ID, source, image, datasets: datasets.length, answers: report.completed_answers, markdown });
      if (Buffer.byteLength(receipt) > 48_000) throw new Error("Public evaluation summary exceeds its output limit");
      fs.appendFileSync(env.GITHUB_OUTPUT, `complete_report=${receipt}\n`);
    }
    return;
  }
  if (mode !== "run") throw new Error("Unsupported workflow operation");
  if (live) {
    const runtime = await setup(env, { signal });
    if (trial) await requireCurrentSplitSource(env);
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
      if (isProtectedTrial(env.EVAL_RECALL_TRIAL)) verifyRunnerOperation("recover", paths, privateEnvironment({ environment: {} }, env));
      else await runCommand(env.EVAL_RUNNER_BINARY, ["recover", paths.manifestFile], { env: privateEnvironment({ environment: {} }, env), forwardOutput: true, timeout: 60_000 });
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
  const execution = privateEnvironment(state, env);
  if (operation === "run" && env.EVAL_RECALL_TRIAL === "rerank") execution.EVAL_DECISION_KEY_SHA256 = sha256(dedicatedDecisionKey(env));
  const sink = runnerOptions(paths, execution);
  let child;
  try { child = spawn(env.EVAL_RUNNER_BINARY, [operation, paths.manifestFile], sink.options); } finally { sink.close(); }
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
        if (!isProtectedTrial(env.EVAL_RECALL_TRIAL) && identity?.run_id === paths.runID && capture_failure) {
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
  const started = Date.now();
  const mode = process.argv[2];
  const run = mode === "run" ? withScoringSignals((signal) => main(mode, process.env, signal)) : main(mode);
  run.catch((error) => {
    if (isProtectedTrial(process.env.EVAL_RECALL_TRIAL)) {
      const env = process.env;
      let job;
      try { job = JSON.parse(env.EVAL_RERANK_JOB_BINDING || "null")?.job_id; } catch { job = undefined; }
      const id = value => /^[1-9][0-9]{0,19}$/.test(value || "") ? value : undefined;
      process.stderr.write(JSON.stringify({
        level: "ERROR", event: "evaluation_failed", run_id: id(env.GITHUB_RUN_ID), attempt: id(env.GITHUB_RUN_ATTEMPT), job_id: id(job),
        stage: ["authorize-cell", "run", "matrix", "pin-seeds", "aggregate", "cleanup", "recover", "verify-publication", "diagnostics"].includes(mode) ? mode : "unknown",
        reason: error instanceof EvaluationFailure ? error.reason : "protected_failure",
        dataset: ["hotpotqa", "musique", "2wikimultihopqa", "nq_rear", "popqa"].includes(env.EVAL_DATASET) ? env.EVAL_DATASET : undefined,
        reader: ["single", "multi_turn"].includes(env.EVAL_READER_POLICY) ? env.EVAL_READER_POLICY : undefined,
        elapsed_ms: Date.now() - started,
      }) + "\n");
      process.exitCode = 1;
      return;
    }
    const message = /^(Missing required Actions setting:|Invalid Actions setting:|Public (?:source|seed)|Runner |Immutable |Dataset |Source validation|Production instance)/.test(error.message) ? error.message : "Evaluation workflow operation failed; inspect protected run logs.";
    process.stderr.write(`${message}\n`); process.exitCode = 1;
  });
}
