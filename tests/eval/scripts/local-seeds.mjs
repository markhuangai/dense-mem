import { topicContinuation, topicLabels, topicPreparation, topicLabel } from "./seed-topics.mjs";
import fs from "node:fs";
import { pinParents, verifySmoke, checkParentRelease } from "./heading-backfill.mjs";
import { preparationLabels, verifiedPreparation } from "./seed-headings.mjs";
import { guardSeedVerification } from "./heading-admission.mjs";
import { migrationHistory, verifyHistory, verifyImport } from "./refresh-seeds.mjs";
import path from "node:path";
import { randomBytes } from "node:crypto";
import { setTimeout as delay } from "node:timers/promises";
import { spawnSync } from "node:child_process";
import { isDeepStrictEqual, parseArgs } from "node:util";
import { fileURLToPath } from "node:url";
import { configuration, resolveEvaluationImage, requireEvaluationImportSupport, sha256 } from "../../../.github/scripts/evaluation-policy.mjs";
import { seedBuildRequest, seedBuildVersion, requireLocalVersion, resolveSeedBuildSource, resolveLocalSeedSource, seedReference, resolveSeedImage, dumpSeed, sealSeed, buildBootableSeed, publishSeed, lockLocalSeedFile, verifySeedCredentialExclusions, verifySeedFiles, hashFile, postgresImage } from "../../../.github/scripts/evaluation-seeds.mjs";
import { setup, cleanup, diagnostics, docker, location, runBinary, seedSecrets, saveRuntimeJSON as save } from "./workflow.mjs";

const read = (file) => JSON.parse(fs.readFileSync(file, "utf8"));
const notice = () => `# Public evaluation seed\n\nSource: osunlp/HippoRAG_2 at 5ec05b38deecc3318bb432c69865959c56058990.\n\n${fs.readFileSync("tests/eval/source_locks/hipporag_2.json", "utf8")}\n\nHotpotQA attribution: https://github.com/hotpotqa/hotpot (CC BY-SA 4.0).\nMuSiQue attribution: https://github.com/StonyBrookNLP/musique (CC BY 4.0).\nOther dataset-specific upstream attribution and licensing limitations are recorded above.\nThe application Apache-2.0 license is not asserted for these corpora.\n`;
const localSettings = ["DENSE_MEM_EVAL_API_KEY", "DENSE_MEM_EVAL_EMBED_API_KEY", "DENSE_MEM_EVAL_VERIFIER_URL", "DENSE_MEM_EVAL_TEAM_API_KEY", "DENSE_MEM_EVAL_DATABASE_PASSWORD"];

export function localSeedRequest(args, registry) {
  const { values } = parseArgs({ args, options: { pr: { type: "string" }, "prepare-topics": { type: "boolean" }, "backfill-headings": { type: "boolean" },
    "parent-release": { type: "string" }, "promote-after-smoke": { type: "string" }, dataset: { type: "string" }, workers: { type: "string" }, "skip-ai-security-check": { type: "boolean" }, resume: { type: "string" } } });
  if (values.resume !== undefined) {
    const smoke = values["promote-after-smoke"];
    if (smoke !== undefined && !/^[1-9][0-9]*$/.test(smoke)) throw new Error("Seed publication requires the smoke run ID");
    if (!/^local-[a-f0-9]{32}$/.test(values.resume) || Object.keys(values).length !== (smoke ? 2 : 1)) throw new Error("Seed build --resume requires only the saved local build ID");
    return { resume: values.resume, ...(smoke ? { smoke } : {}) };
  }
  const pr = values.pr === undefined ? undefined : Number(values.pr);
  if (pr !== undefined && (!/^[1-9][0-9]*$/.test(values.pr) || !Number.isSafeInteger(pr))) throw new Error("Seed build --pr must be a valid pull request number");
  if (values["promote-after-smoke"] !== undefined) throw new Error("Seed publication requires the staged build ID");
  if (values["prepare-topics"]) {
    if (!pr || values["parent-release"] !== "v2.9.9" || Object.keys(values).some(key => !["prepare-topics", "pr", "parent-release", "workers"].includes(key))) throw new Error("Seed build for Topic preparation requires --pr and --parent-release v2.9.9");
    const { dataset, workers } = seedBuildRequest(registry, "all", values.workers ?? "64");
    if (workers > 64 || workers % 4 !== 0) throw new Error("Seed build for Topic preparation requires --workers to be a multiple of four between 4 and 64");
    return { topics: true, pr, parentRelease: "v2.9.9", dataset, workers, skipAISecurityReview: false };
  }
  if (values["backfill-headings"] || values["parent-release"] !== undefined) {
    if (!values["backfill-headings"] || !/^v[0-9]+\.[0-9]+\.[0-9]+$/.test(values["parent-release"]) ||
        values.workers !== undefined || values.dataset !== undefined || values["skip-ai-security-check"]) {
      throw new Error("Seed build heading backfill requires --parent-release and all datasets without import options");
    }
    return { pr, parentRelease: values["parent-release"], dataset: seedBuildRequest(registry, "all", 20).dataset,
      workers: 0, skipAISecurityReview: false };
  }
  return { pr, ...seedBuildRequest(registry, values.dataset ?? "all", values.workers ?? 20), skipAISecurityReview: values["skip-ai-security-check"] ?? false };
}

export function lockSeedBuild(directory) {
  return lockLocalSeedFile(path.join(directory, "build.lock"), "Seed build is already running");
}

export function savedSeedRequest(receipt, id, registry, registryHash) {
  if (receipt?.private_local_build || receipt?.transition_sha256 !== undefined || receipt?.publication_authorized === false) {
    throw new Error("Seed build is private and cannot stage or request promotion");
  }
  if (receipt?.variant !== undefined || receipt?.parents !== undefined) {
    throw new Error("Checkpoint belongs to retired ontology preparation");
  }
  const backfill = [2, 3].includes(receipt?.resume_version);
  if ((!backfill && receipt?.resume_version !== 1) || receipt.build_id !== id || receipt.registry_sha256 !== registryHash ||
      (receipt.pr !== null && (!Number.isSafeInteger(receipt.pr) || receipt.pr < 1)) ||
      !Array.isArray(receipt.datasets) || typeof receipt.skip_ai_security_review !== "boolean") {
    throw new Error("Seed build checkpoint is missing or incompatible with the current registry");
  }
  seedReference("bootstrap", receipt.version);
  if (backfill) {
    const args = [receipt.resume_version === 3 ? "--prepare-topics" : "--backfill-headings", "--parent-release", receipt.parent_release];
    if (receipt.resume_version === 3) args.push("--workers", String(receipt.workers));
    if (receipt.pr) args.push("--pr", String(receipt.pr));
    const request = localSeedRequest(args, registry);
    if (receipt.workers !== request.workers || receipt.skip_ai_security_review || receipt.bootstrap_image ||
        !isDeepStrictEqual(request.dataset, receipt.datasets) || !receipt.version.endsWith("-" + request.parentRelease) ||
        request.dataset.some(id => !receipt.heading_parents?.[id]?.image)) throw new Error("Seed build heading checkpoint is invalid");
    return request;
  }
  if (receipt.heading_parents || receipt.parent_release || receipt.staged) throw new Error("Seed build checkpoint kind changed");
  const { dataset, workers } = seedBuildRequest(registry, receipt.datasets.length === 1 ? receipt.datasets[0] : "all", receipt.workers);
  if (!isDeepStrictEqual(dataset, receipt.datasets)) throw new Error("Seed build checkpoint dataset selection is invalid");
  return { pr: receipt.pr ?? undefined, dataset, workers, skipAISecurityReview: receipt.skip_ai_security_review };
}

function command(binary, args, input) {
  const result = spawnSync(binary, args, { input, encoding: "utf8", timeout: 60_000, maxBuffer: 16 << 20 });
  if (result.status !== 0) throw new Error(`${binary} seed preflight failed`);
  return result.stdout.trim();
}

const github = { request: async (route, query = {}) => {
  return { data: JSON.parse(command("gh", ["api", "--hostname", "github.com", "--method", "GET", route.replace(/^GET /, ""), ...Object.entries(query).flatMap(([k, v]) => ["-f", `${k}=${v}`])])) };
} };

function buildRunner(directory, sourceRevision) {
  const version = /^toolchain go(\d+\.\d+\.\d+)$/m.exec(fs.readFileSync("go.mod", "utf8"))?.[1];
  if (!version) throw new Error("Go toolchain pin is unavailable");
  const archive = path.join(directory, "source.tar");
  command("git", ["archive", "--format=tar", `--output=${archive}`, sourceRevision]);
  const uid = `${process.getuid()}:${process.getgid()}`;
  docker(["run", "--rm", "--user", uid, "--platform=linux/amd64", "--env", "GOTOOLCHAIN=local", "--env", "GOCACHE=/tmp/build-cache", "--env", "GOPATH=/tmp/go", "--env", "CGO_ENABLED=0",
    "--mount", `type=bind,source=${archive},target=/source.tar,readonly`, "--mount", `type=bind,source=${directory},target=/build`, `golang:${version}-bookworm`, "sh", "-ec",
    "mkdir /tmp/source; tar -xf /source.tar -C /tmp/source; cd /tmp/source; go build -trimpath -o /build/eval-runner ./cmd/eval-runner"], { timeout: 20 * 60_000 });
  fs.unlinkSync(archive);
  return path.join(directory, "eval-runner");
}

async function roundTrip(runtime, env, operation, signal, { intakeProof, dataDirectory, resumable = false, bootableImage = "", history, continuation } = {}) {
  const key = runtime.state.environment.EVAL_API_KEY;
  const secrets = seedSecrets(runtime.state);
  const verificationEnv = resumable ? { ...env, EVAL_LOCAL_SEED_ID: `local-${sha256(env.EVAL_LOCAL_SEED_ID + ":verify").slice(0, 32)}` } : env;
  await cleanup(env, { retainVolume: resumable });
  signal.throwIfAborted();
  const verify = async () => {
    const beforeStartup = history ? postgres => verifyHistory(history, migrationHistory(postgres)) : undefined;
    const restored = await setup(verificationEnv, { operation, beforeStartup, seedDirectory: bootableImage ? undefined : runtime.seedDir, seedImage: bootableImage, apiKey: key, signal, intakeProof, dataDirectory, continuation });
    if (!bootableImage) await verifySeedCredentialExclusions(docker, `densemem-eval-${restored.paths.runID}-postgres`, runtime.seedDir, secrets);
    await runBinary(operation, restored, verificationEnv, signal);
    if (history) {
      verifyHistory(history, migrationHistory("densemem-eval-" + restored.paths.runID + "-postgres"));
      const expected = read(path.join(runtime.seedDir, "seed.json"));
      const actual = read(path.join(restored.seedDir, "seed.json"));
      if (!isDeepStrictEqual({ ...expected, version: 2 }, actual) ||
          await hashFile(path.join(runtime.seedDir, "NOTICE.md")) !== await hashFile(path.join(restored.seedDir, "NOTICE.md"))) {
        throw new Error("Seed build cold restore provenance changed");
      }
    }
  };
  if (resumable) {
    await cleanup(verificationEnv);
    await withOwnedRuntime(verificationEnv, verify);
  } else await verify();
}

export async function withOwnedRuntime(env, action, { resumable = false } = {}) {
  let failed = false;
  try {
    return await action();
  } catch (error) {
    failed = true;
    try {
      const paths = location(env);
      if (fs.existsSync(paths.stateFile) && read(paths.stateFile).runID === paths.runID) {
        save(path.join(paths.directory, "seed-failure.log"), { message: error.message, diagnostic: error.diagnostic });
        await diagnostics(env);
      }
    } catch { process.stderr.write("Protected failure capture is incomplete; private evidence was retained where available.\n"); }
    throw error;
  } finally {
    try {
      const paths = location(env);
      const retainVolume = failed && resumable && hasPendingCheckpoint(paths);
      await cleanup(env, { retainVolume });
      if (retainVolume) process.stdout.write(checkpointAdvice(paths) + "\n");
    } catch (error) {
      if (!failed) throw error;
      process.stderr.write("Owned seed runtime cleanup was incomplete. Private runtime receipt retained.\n");
    }
  }
}

const verifiedExportFile = (paths) => path.join(paths.directory, "verified-export.json");

export function hasPendingCheckpoint(paths) {
  return fs.existsSync(paths.checkpointFile) && !fs.existsSync(verifiedExportFile(paths));
}

export function checkpointAdvice(paths) {
  if (read(paths.checkpointFile).operation !== "prepare-topics") return `Resume the saved seed build with --resume ${paths.seedBuildID}.`;
  const capture = fs.existsSync(path.join(paths.directory, "topic-capture.json"))
    ? "Prior work must pass capture verification."
    : "The capture receipt is missing. A checkpoint with previous batches cannot resume without it.";
  return `Retained the ${paths.dataset} Topic checkpoint for ${paths.seedBuildID}. ${capture} Review any terminal failures before authorizing recovery.`;
}

export async function verifiedSeedExport(paths, build, prepare) {
  const verified = verifiedExportFile(paths);
  const { dataset } = paths;
  if (fs.existsSync(verified)) {
    const saved = read(verified);
    if (!/^seed-export-[A-Za-z0-9]{6}$/.test(saved.directory) || saved.version !== build.version) throw new Error("Seed build verified export receipt is invalid");
    const directory = path.join(paths.directory, saved.directory);
    const seed = await verifySeedFiles(directory, dataset, build.registry_sha256, dataset === "bootstrap" ? 0 : build.rows[dataset]);
    if (await hashFile(path.join(directory, "seed.json")) !== saved.metadata_sha256) throw new Error("Seed build verified export metadata changed");
    if (dataset !== "bootstrap" && !/^sha256:[a-f0-9]{64}$/.test(saved.bootable_image || "")) throw new Error("Seed build has no verified bootable image receipt");
    return { directory, seed, bootableImage: saved.bootable_image, previousLatest: saved.previous_latest, reused: true };
  }
  fs.mkdirSync(paths.directory, { recursive: true, mode: 0o700 });
  const directory = fs.mkdtempSync(path.join(paths.directory, "seed-export-"));
  const { seed, bootableImage } = await prepare(directory);
  if (dataset !== "bootstrap" && !/^sha256:[a-f0-9]{64}$/.test(bootableImage || "")) throw new Error("Seed build has no verified bootable image receipt");
  const previousLatest = dataset === "bootstrap" ? null : build.heading_parents?.[dataset]?.image ?? await resolveSeedImage(seedReference(dataset), {});
  save(verified, { directory: path.basename(directory), version: build.version, metadata_sha256: await hashFile(path.join(directory, "seed.json")), bootable_image: bootableImage, previous_latest: previousLatest });
  return { directory, seed, bootableImage, previousLatest, reused: false };
}

async function bootstrap(env, build, signal, beforePublication) {
  return withOwnedRuntime(env, async () => {
    await cleanup(env);
    const paths = location(env);
    const existing = build.bootstrap_image || (!fs.existsSync(verifiedExportFile(paths)) && await resolveSeedImage(seedReference("bootstrap"), {}));
    signal.throwIfAborted();
    if (existing) {
      const runtime = await setup(env, { operation: "bootstrap", seedImage: existing, signal });
      await runBinary("bootstrap", runtime, env, signal);
      return existing;
    }
    const { directory, previousLatest, reused } = await verifiedSeedExport(paths, build, async (exportDirectory) => {
      const runtime = await setup(env, { operation: "bootstrap", seedImage: "", signal, exportDirectory });
      await runBinary("bootstrap", runtime, env, signal);
      const scope = read(path.join(runtime.seedDir, "scope.json"));
      const container = `densemem-eval-${runtime.paths.runID}-postgres`;
      const schema = Number(docker(["exec", container, "psql", "--username=densemem", "--dbname=densemem", "--tuples-only", "--no-align", "--command", "SELECT COALESCE(max(version_id),0) FROM (SELECT DISTINCT ON (version_id) version_id,is_applied FROM goose_db_version ORDER BY version_id,id DESC) latest WHERE is_applied"]));
      save(path.join(runtime.seedDir, "seed.json"), { version: 1, dataset: "bootstrap", registry_sha256: runtime.manifest.registry_sha256, base_release: runtime.manifest.base_release, source_revision: env.EVAL_SOURCE_REVISION, scope, corpus_rows: 0, canonical_sha256: "", search_sha256: "", mapping_sha256: "", dump_sha256: "", dump_bytes: 0, schema_version: schema, postgres_image: postgresImage, model: runtime.manifest.model, context_window_tokens: runtime.manifest.context_window_tokens, embedding_model: "text-embedding-3-small", embedding_dimensions: 1536, import_workers: runtime.manifest.import_workers, elapsed_ms: 0 });
      dumpSeed(docker, container, runtime.seedDir);
      const seed = await sealSeed(runtime.seedDir);
      await roundTrip(runtime, env, "bootstrap", signal);
      fs.writeFileSync(path.join(runtime.seedDir, "NOTICE.md"), notice());
      return { seed };
    });
    if (reused) {
      const runtime = await setup(env, { operation: "bootstrap", seedImage: "", seedDirectory: directory, signal });
      await runBinary("bootstrap", runtime, env, signal);
    }
    return publishSeed(docker, directory, "bootstrap", build.version, {}, beforePublication, { runID: paths.runID, previousLatest }, { github });
  });
}

export async function prepareSeedExport(env, signal, options) {
  const runtime = await setup(env, { ...options, operation: "prepare", signal });
  await runBinary("prepare", runtime, env, signal);
  const postgres = `densemem-eval-${runtime.paths.runID}-postgres`;
  dumpSeed(docker, postgres, runtime.seedDir);
  const seed = await sealSeed(runtime.seedDir);
  fs.writeFileSync(path.join(runtime.seedDir, "NOTICE.md"), notice());
  const labels = runtime.manifest.heading_policy ? headingLabels(runtime, seed) : {};
  const bootableImage = options.intakeProof ? "" : await buildBootableSeed(docker, postgres, runtime.seedDir, seedSecrets(runtime.state), labels);
  await roundTrip(runtime, env, "verify-seed", signal, { ...options, bootableImage });
  return { runtime, seed, bootableImage };
}

function headingLabels(runtime, seed, parent, original) {
  const manifest = runtime.manifest;
  const measured = read(path.join(manifest.output_dir, "heading-preparation.json"));
  const worker = { revision: manifest.source_revision, image: manifest.image, model: manifest.model };
  return preparationLabels(seed, measured, worker, parent, original);
}

async function backfillSeedExport(env, signal, options, parent, continuation) {
  const topics = Boolean(parent.heading);
  const operation = topics ? "prepare-topics" : "backfill-headings";
  const runtime = await setup(env, { ...options, operation, signal,
    beforeStartup: pg => {
      if (topics && hasPendingCheckpoint(location(env))) migrationHistory(pg, parent.history);
      else verifyHistory(parent.history, migrationHistory(pg));
    } });
  const { manifest, seedDir, paths } = runtime;
  const pg = "densemem-eval-" + paths.runID + "-postgres";
  const original = read(path.join(seedDir, "seed.json"));
  if (original.schema_version !== parent.history.version || manifest.seed_image !== parent.image ||
      await hashFile(path.join(seedDir, "NOTICE.md")) !== parent.notice) throw new Error("Seed build parent schema, notice or digest changed");
  await runBinary(operation, runtime, env, signal);
  // The runner has drained the owned server. The logical archive excludes
  // cluster roles and privileges. Remove disposable trigger definitions too.
  guardSeedVerification(docker, pg, true);
  const history = migrationHistory(pg, topics ? parent.history : undefined);
  if (!topics) verifyHistory(parent.history, history);
  const file = path.join(seedDir, "seed.json");
  save(file, topics ? { ...original, version: 1, schema_version: history.version } : { ...original, version: 1, source_revision: manifest.source_revision, base_release: manifest.base_release });
  dumpSeed(docker, pg, seedDir, { peer: true });
  const seed = await sealSeed(seedDir);
  const imported = parent.imported;
  const labels = topics ? topicLabels(seed, parent, manifest, read(path.join(manifest.output_dir, "topic-preparation.json")), continuation) :
    headingLabels(runtime, seed, parent.image, imported);
  const receipt = verifiedPreparation(labels, seed, manifest.heading_policy);
  if (topics) verifyImport(original, { ...seed, version: original.version });
  else verifyImport({ ...original, source_revision: imported.source_revision, base_release: imported.base_release },
    { ...seed, version: original.version, ...receipt.original_import });
  const bootableImage = await buildBootableSeed(docker, pg, seedDir, seedSecrets(runtime.state), labels);
  await roundTrip(runtime, env, "verify-seed", signal, { ...options, bootableImage, history, continuation });
  return { seed, bootableImage };
}

export function verifyStagedDataset(receipt, build, dataset, published) {
  const parent = build.heading_parents?.[dataset];
  if (!published || receipt.image !== published || receipt.version !== build.version ||
      receipt.dataset !== dataset || receipt.source_revision !== build.source_revision) {
    throw new Error("Seed build completed dataset receipt differs from its dated image");
  }
  if (parent && (receipt.previous !== parent.image || (build.staged[dataset] && !isDeepStrictEqual(receipt, build.staged[dataset])))) {
    throw new Error("Seed build staged predecessor or receipt changed");
  }
}

export function saveTopicStage(file, candidate, image, build) {
  const receipt = { ...candidate, image, source_revision: build.source_revision };
  verifyStagedDataset(receipt, build, candidate.dataset, image);
  save(file, receipt);
  return receipt;
}

// The private controller owns the stopped copy, independent source verification
// and authorization. This entry point only prepares and verifies local images.
export async function preparePrivateTopicDataset(env, build, signal) {
  const paths = location(env);
  const directory = path.dirname(paths.directory);
  if (build.private_local_build !== true || build.publication_authorized !== false || build.build_id !== paths.seedBuildID ||
      build.image !== env.EVAL_IMAGE || build.source_revision !== env.EVAL_SOURCE_REVISION ||
      !build.heading_parents?.[paths.dataset]?.heading || fs.existsSync(path.join(directory, "source.json"))) {
    throw new Error("Expected a private Topic build");
  }
  const transition = fs.readFileSync(path.join(directory, "transition.json"));
  if (sha256(transition) !== build.transition_sha256) throw new Error("Private Topic transition changed");
  const continuation = paths.dataset === "hotpotqa" ? topicContinuation({
    transition, build, dataset: paths.dataset,
    previous: fs.readFileSync(path.join(directory, "predecessor-import-checkpoint.json")),
    current: read(paths.checkpointFile),
    priorCapture: fs.readFileSync(path.join(directory, "predecessor-topic-capture.json")),
    capture: read(path.join(paths.directory, "topic-capture.json")),
  }) : undefined;
  return buildDataset(env, build, signal, () => { throw new Error("Private Topic publication refused"); }, false, true, continuation);
}

async function buildDataset(env, build, signal, beforePublication, skipAISecurityReview, prepareOnly = false, continuation) {
  const paths = location(env);
  const version = build.version;
  const dataset = paths.dataset;
  const parent = build.heading_parents?.[dataset];
  const finished = path.join(paths.directory, parent ? "public/seed-staged.json" : "public/seed-build.json");
  if (build.private_local_build && (!prepareOnly || fs.existsSync(finished) || (dataset === "hotpotqa" && !continuation))) {
    throw new Error("Private Topic build cannot be staged");
  }
  if (fs.existsSync(finished)) {
    const receipt = read(finished);
    const published = await resolveSeedImage(seedReference(dataset, version), {});
    verifyStagedDataset(receipt, build, dataset, published);
    await cleanup(env);
    process.stdout.write(`${JSON.stringify({ event: parent ? "seed_already_staged" : "seed_already_published", ...receipt })}\n`);
    return receipt;
  }
  return withOwnedRuntime(env, async () => {
    const checkpoint = hasPendingCheckpoint(paths);
    await cleanup(env, { retainVolume: checkpoint });
    const { directory, seed, bootableImage, previousLatest } = await verifiedSeedExport(paths, build, async exportDirectory => {
      const options = { skipAISecurityReview, resumable: true, exportDirectory, dataDirectory: path.join(paths.directory, "data") };
      if (parent?.heading && !prepareOnly) throw new Error("Missing cold restore receipt before Topic staging");
      if (parent?.heading) options.topicWorkers = build.workers;
      return parent ? backfillSeedExport(env, signal, options, parent, continuation) : prepareSeedExport(env, signal, options);
    });
    if (parent?.heading) {
      const labels = JSON.parse(docker(["image", "inspect", bootableImage]))[0].Config.Labels;
      const headings = verifiedPreparation(labels, seed, "remember.heading.v1").proof;
      const topics = topicPreparation(labels, seed, headings, true, parent.notice, continuation);
      const lineage = JSON.parse(labels[topicLabel]);
      if (previousLatest !== parent.image || lineage.parent !== parent.image || lineage.worker.revision !== build.source_revision ||
          lineage.worker.image !== build.image || labels["io.dense-mem.eval.headings"] !== parent.heading ||
          parent.notice !== await hashFile(path.join(directory, "NOTICE.md"))) throw new Error("Topic build provenance changed");
      const candidate = { dataset, version, previous: previousLatest, config: bootableImage, topics, headings };
      if (prepareOnly) return candidate;
      const image = await publishSeed(docker, directory, dataset, version, {}, beforePublication,
        { runID: paths.runID, previousLatest, bootableImage }, { github, stageOnly: true });
      return saveTopicStage(finished, candidate, image, build);
    }
    if (seed.source_revision !== build.source_revision || seed.base_release !== env.EVAL_BASE_RELEASE ||
        (parent ? previousLatest !== parent.image : seed.import_workers !== build.workers || (seed.ai_security_review === "skipped") !== skipAISecurityReview)) throw new Error("Seed build verified export differs from the pinned build settings");
    const preparation = parent && verifiedPreparation(JSON.parse(docker(["image", "inspect", bootableImage]))[0].Config.Labels, seed, "remember.heading.v1");
    if (parent && (preparation.parent !== parent.image || preparation.worker.image !== build.image ||
        !isDeepStrictEqual(preparation.original_import, parent.imported) || parent.notice !== await hashFile(path.join(directory, "NOTICE.md")))) throw new Error("Seed build preparation identity changed");
    const image = await publishSeed(docker, directory, dataset, version, {}, beforePublication, { runID: paths.runID, previousLatest, bootableImage }, {
      github, stageOnly: Boolean(parent), promote: candidate => requestPromotion(paths, build, candidate, signal),
    });
    const receipt = { ...(parent ? { previous: parent.image, config: bootableImage, headings: preparation.proof } : {}), dataset, image, version, corpus_rows: seed.corpus_rows, canonical_sha256: seed.canonical_sha256, workers: seed.import_workers, dump_bytes: seed.dump_bytes, preparation_ms: seed.elapsed_ms, base_release: seed.base_release, source_revision: seed.source_revision, ai_security_review: seed.ai_security_review || "ordinary" };
    save(finished, receipt);
    process.stdout.write(`${JSON.stringify({ event: parent ? "seed_staged" : "seed_published", ...receipt })}\n`);
    return receipt;
  }, { resumable: true });
}

export function localSeedEnvironment(settings, workers) {
  if (settings.GITHUB_ACTIONS === "true" || process.platform !== "linux" || process.arch !== "x64") throw new Error("Public seed creation requires a local Linux amd64 Docker host");
  const missing = localSettings.filter((name) => !settings[name]);
  if (missing.length) throw new Error(`Missing local seed settings: ${missing.join(", ")}`);
  if (localSettings.some((name) => /[\r\n]/.test(settings[name]))) throw new Error("Invalid private runtime configuration");
  const env = { ...settings, EVAL_MODE: "live", DENSE_MEM_EVAL_MODEL: "dense-mem-testing", DENSE_MEM_EVAL_CONTEXT_WINDOW_TOKENS: "500000", DENSE_MEM_EVAL_EMBED_URL: "https://api.openai.com/v1", WORKFLOW_EMBEDDING_MODEL: "text-embedding-3-small", WORKFLOW_EMBEDDING_DIMENSIONS: "1536", DENSE_MEM_EVAL_IMPORT_WORKERS: String(workers) };
  delete env.DENSE_MEM_EVAL_DECISION_API_KEY;
  configuration(env, { allowHTTPVerifier: true });
  return env;
}

export async function main(args, settings = process.env) {
  const registryBytes = fs.readFileSync("tests/eval/datasets.json");
  const registry = JSON.parse(registryBytes);
  const registryHash = sha256(registryBytes);
  const selected = localSeedRequest(args, registry);
  const id = selected.resume ?? `local-${randomBytes(16).toString("hex")}`;
  const root = path.resolve("tmp/eval-seeds");
  const directory = path.join(root, id);
  if (selected.resume) {
    const info = fs.lstatSync(directory, { throwIfNoEntry: false });
    if (!info?.isDirectory() || info.uid !== process.getuid() || (info.mode & 0o077) !== 0) throw new Error("Seed build checkpoint directory is missing or is not private");
  } else {
    fs.mkdirSync(root, { recursive: true, mode: 0o700 });
    fs.mkdirSync(directory, { mode: 0o700 });
  }
  const unlock = lockSeedBuild(directory);
  try {
    const receipt = path.join(directory, "source.json");
    if (["private-local.json", "transition.json"].some(name => fs.existsSync(path.join(directory, name)))) {
      throw new Error("Seed build is private and cannot stage or request promotion");
    }
    if (selected.resume && !fs.existsSync(receipt)) throw new Error("Seed build checkpoint has no source receipt");
    const saved = selected.resume ? read(receipt) : null;
    const request = selected.resume ? savedSeedRequest(saved, id, registry, registryHash) : selected;
    const rows = Object.fromEntries(registry.datasets.map((dataset) => [dataset.id, dataset.corpus.rows]));
    if (selected.smoke && !request.parentRelease) throw new Error("Seed publication requires a staged heading build");
    return await runSeedBuild({ id, directory, request, registryHash, rows, saved, receipt, smoke: selected.smoke }, settings);
  } finally { unlock(); }
}

export async function localSeedSource(client, pr, revision, expected, topicParent) {
  const current = await resolveLocalSeedSource(client, pr, revision, topicParent);
  if (expected && !isDeepStrictEqual(current, expected)) throw new Error("Seed build source or worker changed");
  return current;
}

export async function prepareTopicBatch(datasets, prepare, signal, validate, stage) {
  if (datasets.length !== 5 || new Set(datasets).size !== 5 || !datasets.includes("hotpotqa")) throw new Error("Missing Topic pilot or sibling");
  // Only the operator can stop the whole build. Keep the lock until each
  // dataset has saved its verified export or preserved its own checkpoint.
  for (const group of [["hotpotqa"], datasets.filter(id => id !== "hotpotqa")]) {
    signal.throwIfAborted();
    // The pilot can take hours. Recheck the worker and every parent before
    // admitting either group to paid preparation.
    await validate(group.length === 1 ? "hotpotqa" : "parallel");
    signal.throwIfAborted();
    const results = await Promise.allSettled(group.map(async id => prepare(id)));
    signal.throwIfAborted();
    const failed = results.flatMap((result, i) => result.status === "rejected" ? [group[i]] : []);
    if (failed.length) {
      throw new AggregateError(results.filter(r => r.status === "rejected").map(r => r.reason),
        "Seed build failed for " + failed.join(", ") + ". Inspect the private diagnostics before resuming. No new uploads started.");
    }
  }
  for (const dataset of datasets) {
    signal.throwIfAborted();
    await stage(dataset);
  }
}

async function runSeedBuild({ id, directory, request, registryHash, rows, saved, receipt, smoke }, settings) {
  if (request.topics && smoke) {
    const candidates = request.dataset.map(dataset => {
      const item = saved.staged[dataset];
      if (!item || item.dataset !== dataset || item.previous !== saved.heading_parents[dataset].image) throw new Error("Incomplete Topic batch");
      return { dataset, image: item.image, config: item.config, previous: item.previous };
    });
    await requestPromotion({ directory, runID: id }, saved, { operation: "topics", smoke, version: saved.version, candidates }, new AbortController().signal);
    return candidates;
  }
  const env = localSeedEnvironment(settings, request.topics ? 0 : request.workers);
  const checkout = () => {
    if (command("git", ["status", "--porcelain", "--untracked-files=no"])) throw new Error("Seed building requires a clean tracked checkout");
    return command("git", ["rev-parse", "HEAD"]);
  };
  const topicParent = request.topics ? request.parentRelease : undefined;
  const source = await localSeedSource(github, request.pr, checkout(), saved?.source_identity, topicParent);
  if (!request.parentRelease || smoke) {
    const { data: workflow } = await github.request("GET " + publisher);
    if (workflow.state !== "active" || workflow.path !== ".github/workflows/refresh-evaluation-seeds.yml") throw new Error("Seed publication requires an active main publisher");
  }
  const suffix = source.baseRelease;
  const { data: release } = await github.request("GET " + repository + "/releases/tags/" + suffix);
  const { data: pkg } = await github.request("GET /users/markhuangai/packages/container/dense-mem-eval-postgres");
  if (pkg.visibility !== "public") throw new Error("Seed publication requires a public dense-mem-eval-postgres package");
  try {
    command("docker", ["login", "ghcr.io"]);
  } catch {
    throw new Error("Seed publication requires a working Docker login to ghcr.io with write:packages access");
  }
  docker(["pull", "--quiet", "--platform=linux/amd64", source.image]);
  const inspected = JSON.parse(docker(["image", "inspect", source.image]))[0];
  requireEvaluationImportSupport(inspected, { skipAISecurityReview: request.skipAISecurityReview });
  const image = resolveEvaluationImage(source.preview?.image ?? source.image, "markhuangai/dense-mem", inspected);
  if (image.revision !== source.sourceRevision) throw new Error("Local seed runtime differs from the selected source revision");
  if (saved && (saved.image !== image.image || saved.source_revision !== source.sourceRevision || saved.checkout_revision !== source.checkoutRevision || !saved.version.endsWith("-" + suffix))) {
    throw new Error("Seed build checkpoint source or trusted image changed");
  }
  const version = saved?.version ?? seedBuildVersion(suffix);
  requireLocalVersion(version, release);
  const parents = request.parentRelease ? await pinParents(github, request, source, version, saved, { directory, id, rows, registryHash }) : null;
  const build = { ...(parents ? { resume_version: request.topics ? 3 : 2, heading_parents: parents, parent_release: request.parentRelease, staged: saved?.staged ?? {} } : { resume_version: 1 }), build_id: id, registry_sha256: registryHash, pr: request.pr ?? null, image: image.image,
    source_revision: source.sourceRevision, checkout_revision: source.checkoutRevision, version, source_identity: source, dispatcher: source.dispatcher,
    workers: request.workers, datasets: request.dataset, skip_ai_security_review: request.skipAISecurityReview, bootstrap_image: saved?.bootstrap_image };
  save(receipt, build);
  process.stdout.write(`Seed build receipts: ${path.relative(process.cwd(), directory)}\n`);
  let binary;
  try {
    if (!smoke) binary = buildRunner(directory, source.checkoutRevision);
  } catch (error) {
    save(path.join(directory, "build-failure.json"), { message: error.message, diagnostic: error.diagnostic });
    throw new Error("Could not build the seed helper in Docker. Inspect the private build-failure.json receipt");
  }
  Object.assign(env, { EVAL_LOCAL_SEED_ID: id, EVAL_LOCAL_SEED_ROOT: directory, EVAL_SOURCE_REVISION: source.sourceRevision, EVAL_IMAGE: image.image, EVAL_BASE_RELEASE: suffix, EVAL_RUNNER_BINARY: binary });
  const controller = new AbortController();
  const stop = () => controller.abort();
  for (const signal of ["SIGINT", "SIGTERM"]) process.on(signal, stop);
  const beforePublication = async (phase) => {
    controller.signal.throwIfAborted();
    const current = await localSeedSource(github, request.pr, checkout(), source, topicParent);
    if (request.topics) {
      const validated = await resolveSeedBuildSource(github, request.pr, checkout(), undefined, topicParent,
        { freshPilot: phase === "hotpotqa" && !saved });
      if (validated.image !== source.image || validated.sourceRevision !== source.sourceRevision) throw new Error("Topic worker validation changed");
      const latest = (await github.request("GET " + repository + "/releases/latest")).data;
      checkParentRelease(current, latest, suffix);
      for (const dataset of request.dataset) {
        if (await resolveSeedImage(seedReference(dataset), {}) !== parents[dataset].image) throw new Error("Topic parent changed");
      }
    } else if (parents) checkParentRelease(current, release, request.parentRelease);
    controller.signal.throwIfAborted();
  };
  const datasetEnv = (dataset, seedImage = "") => ({ ...env, EVAL_DATASET: dataset, EVAL_SEED_IMAGE: seedImage, EVAL_MODEL_DEADLINE_EPOCH: String(Math.floor(Date.now() / 1000) + 330 * 60) });
  try {
    if (request.topics) {
      const prepare = async dataset => {
        const parent = parents[dataset];
        const candidate = await buildDataset(datasetEnv(dataset, parent.image), { ...build, rows }, controller.signal, beforePublication, false, true);
        process.stdout.write(JSON.stringify({ event: "topic_seed_verified", dataset, topics: candidate.topics }) + "\n");
      };
      await prepareTopicBatch(request.dataset, prepare, controller.signal, beforePublication, async dataset => {
        await beforePublication();
        build.staged[dataset] = await buildDataset(datasetEnv(dataset, parents[dataset].image), { ...build, rows }, controller.signal, beforePublication, false);
        save(receipt, build);
      });
      return Object.values(build.staged);
    }
    await beforePublication();
    if (parents) {
      if (smoke) {
        await verifySmoke(github, command, directory, build, smoke);
        for (const dataset of request.dataset) {
          const item = build.staged[dataset];
          const { image, config, previous } = item;
          await beforePublication();
          if (item.dataset !== dataset || previous !== parents[dataset].image || item.version !== version ||
              await resolveSeedImage(seedReference(dataset, version), {}) !== image) throw new Error("Seed publication candidate changed");
          await requestPromotion(location(datasetEnv(dataset)), build, { dataset, version, image, config, previous }, controller.signal);
        }
        for (const dataset of request.dataset) {
          for (const tag of [version, "latest"]) {
            if (await resolveSeedImage(seedReference(dataset, tag), {}) !== build.staged[dataset].image) throw new Error("Seed publication readback failed for " + dataset);
          }
        }
        save(path.join(directory, "published.json"), { smoke, version, images: build.staged });
        process.stdout.write(JSON.stringify({ event: "seed_batch_promoted", smoke, version }) + "\n");
      } else {
        for (const dataset of request.dataset) {
          await beforePublication();
          const parent = parents[dataset];
          if (await resolveSeedImage(seedReference(dataset), {}) !== parent.image) throw new Error("Seed build predecessor changed for " + dataset);
          build.staged[dataset] = await buildDataset(datasetEnv(dataset, parent.image), { ...build, rows }, controller.signal, beforePublication, false);
          save(receipt, build);
        }
        process.stdout.write(JSON.stringify({ event: "seed_batch_staged", build_id: id, version }) + "\n");
      }
      return Object.values(build.staged);
    }
    const bootstrapImage = await bootstrap(datasetEnv("bootstrap"), build, controller.signal, beforePublication);
    build.bootstrap_image = bootstrapImage;
    save(receipt, build);
    const receipts = [];
    for (const dataset of request.dataset) {
      await beforePublication();
      receipts.push(await buildDataset(datasetEnv(dataset, bootstrapImage), { ...build, rows }, controller.signal, beforePublication, request.skipAISecurityReview));
    }
    return receipts;
  } finally {
    for (const signal of ["SIGINT", "SIGTERM"]) process.removeListener(signal, stop);
  }
}

const repository = "/repos/markhuangai/dense-mem";
const publisher = repository + "/actions/workflows/refresh-evaluation-seeds.yml";

export function checkPublicationRun(run, id, requestID, actor, resume = false) {
  if (!Number.isSafeInteger(id) || id <= 0 || run.id !== id || run.event !== "workflow_dispatch" ||
      run.path !== ".github/workflows/refresh-evaluation-seeds.yml" || run.head_branch !== "main" ||
      run.run_attempt !== 1 || run.actor?.login !== actor || run.display_title !== "Seed publication " + requestID) {
    throw new Error("Seed publication run identity differs from the request");
  }
  if (run.status !== "completed") return false;
  if (resume && ["failure", "cancelled", "timed_out"].includes(run.conclusion)) return "retry";
  if (run.conclusion !== "success") throw new Error("Seed publication run failed, inspect its receipt before recovery");
  return true;
}

export function promotionDispatch(request, requestID) {
  return { ref: "main", inputs: { candidate: JSON.stringify(request), request_id: requestID } };
}

export function promotionReceipt(identity, failed = []) {
  return failed.length ? { requestID: sha256(JSON.stringify([identity, failed])), failed } : { requestID: identity };
}

export function recordDispatch(file, receipt, response) {
  const id = response.workflow_run_id;
  if (!Number.isSafeInteger(id) || id <= 0) throw new Error("Seed publication dispatch returned no run identity");
  save(file, { ...receipt, id });
  return id;
}

export function findPromotionRun(runs, requestID) {
  const matches = runs.filter(run => run.display_title === "Seed publication " + requestID);
  if (matches.length !== 1) throw new Error("Seed publication request is ambiguous, reconcile the dispatch before resuming");
  return matches[0].id;
}

async function requestPromotion(paths, build, candidate, signal) {
  const file = path.join(paths.directory, "promotion.json");
  const request = { ...candidate, checkout: build.checkout_revision, pr: build.pr };
  const actor = build.dispatcher;
  const identity = sha256(actor + paths.runID + JSON.stringify(request));
  const saved = fs.existsSync(file) ? read(file) : null;
  let receipt = promotionReceipt(identity, saved?.failed);
  if (saved && saved.requestID !== receipt.requestID) throw new Error("Seed publication request changed on resume");
  let id = saved?.id;
  if (id) {
    const { data: run } = await github.request("GET " + repository + "/actions/runs/" + id);
    if (checkPublicationRun(run, id, receipt.requestID, actor, true) === "retry") {
      receipt = promotionReceipt(identity, [...(receipt.failed ?? []), id]);
      id = undefined;
    }
  }
  const { requestID } = receipt;
  if (!saved || (saved.id && !id)) {
    signal.throwIfAborted();
    save(file, receipt);
    const body = promotionDispatch(request, requestID);
    const response = command("gh", ["api", "--hostname", "github.com", "--method", "POST", publisher + "/dispatches",
      "-H", "X-GitHub-Api-Version: 2026-03-10", "--input", "-"], JSON.stringify(body));
    id = recordDispatch(file, receipt, JSON.parse(response));
  } else if (!id) {
    const { data } = await github.request("GET " + publisher + "/runs", { event: "workflow_dispatch", branch: "main", actor, per_page: 100 });
    id = recordDispatch(file, receipt, { workflow_run_id: findPromotionRun(data.workflow_runs, requestID) });
  }
  const endpoint = repository + "/actions/runs/" + id;
  process.stdout.write(JSON.stringify({ event: "seed_promotion_requested", dataset: candidate.dataset, run_id: id }) + "\n");
  const deadline = Date.now() + 90 * 60_000;
  while (Date.now() < deadline) {
    signal.throwIfAborted();
    const { data: run } = await github.request("GET " + endpoint);
    if (checkPublicationRun(run, id, requestID, actor) === true) {
      const { data } = await github.request("GET " + endpoint + "/attempts/1/jobs");
      const jobs = data.jobs.filter(job => job.name === "Publish verified evaluation seeds");
      if (jobs.length !== 1 || jobs[0].conclusion !== "success") throw new Error("Seed publication job failed");
      for (const item of candidate.candidates ?? [candidate]) {
        for (const tag of ["latest", candidate.version]) if (await resolveSeedImage(seedReference(item.dataset, tag), {}) !== item.image) {
          throw new Error("Seed publication job or alias readback differs from the request");
        }
      }
      return;
    }
    await delay(10_000, undefined, { signal });
  }
  throw new Error("Seed publication wait expired, resume to reconcile the existing run");
}

if (process.argv[1] && fileURLToPath(import.meta.url) === path.resolve(process.argv[1])) {
  main(process.argv.slice(2)).catch((error) => {
    process.exitCode = 1;
    const message = error.message;
    if (/^(Public seed creation requires|Missing local seed settings:|Seed build |Seed building requires|Seed checkout |Seed PR image must be|the current-attempt preview receipt |Seed publication |Invalid public seed dataset|Invalid Actions setting: DENSE_MEM_EVAL_|Invalid private runtime configuration|Local seed runtime differs|Evaluation requires a production image supporting locked public seed admission|Could not build the seed helper)/.test(message)) process.stderr.write(`${message}\n`);
    else process.stderr.write("Local seed build failed; inspect protected output or private evidence. No automatic rebuild was requested.\n");
  });
}
