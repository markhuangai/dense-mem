import { requireAdmins } from "./dispatch-admin.cjs";
import fs from "node:fs";
import path from "node:path";
import { createHash } from "node:crypto";
import { spawnSync } from "node:child_process";
import { userInfo } from "node:os";
import { fileURLToPath } from "node:url";
import { ownedResource, registryMatrix, resolveImportWorkers } from "./evaluation-policy.mjs";
import imagePolicy from "./image-release-policy.cjs";
import { RegistryClient } from "./oci-registry-client.cjs";
import { seedGitHubPages, seedValidationState } from "./seed-validation.mjs";

export const seedRepository = "ghcr.io/markhuangai/dense-mem-eval-postgres";
export const postgresImage = "pgvector/pgvector:0.8.2-pg18-trixie";
const bootableSeedVersion = 2;
const postgresVolume = "/var/lib/postgresql";
const archiveInPostgres = "/tmp/evaluation-seed.dump";
const localImageID = /^sha256:[a-f0-9]{64}$/;
export const excludedSeedData = ["operation_logs", "remember_attempt_diagnostics", "remember_invocation_diagnostics", "remember_failure_artifacts"];
const digest = /^[0-9a-f]{64}$/;
const release = /^v\d+\.\d+\.\d+(?:-rc\.\d+)?$/;
const version = /^\d{8}T\d{9}Z-v\d+\.\d+\.\d+(?:-rc\.\d+)?$/;
const read = (file) => JSON.parse(fs.readFileSync(file, "utf8"));
const save = (file, value) => fs.writeFileSync(file, JSON.stringify(value, null, 2) + "\n", { mode: 0o600 });
const seedVerificationError = (code, message) => Object.assign(new Error(message), { code });

export function seedVerificationReason(error) {
  const code = error?.code;
  if (code === "ontology_preparation_present" || (typeof code === "string" && code.startsWith("seed_"))) return code;
  if (code === "ENOENT") return "seed_file_missing";
  return error instanceof SyntaxError ? "seed_metadata_invalid_json" : "seed_verification_failed";
}

export function seedBuildRequest(registry, dataset, workers) {
  const allowed = registryMatrix(registry).dataset;
  if (dataset !== "all" && !allowed.includes(dataset)) throw new Error("Invalid public seed dataset");
  return { dataset: dataset === "all" ? allowed : [dataset], workers: resolveImportWorkers(String(workers)) };
}

const repository = "markhuangai/dense-mem", base = `/repos/${repository}`;

async function seedBuildIdentity(github, pullNumber, checkoutRevision, dispatchActor, topicParent) {
  if ((pullNumber !== undefined && (!Number.isSafeInteger(pullNumber) || pullNumber < 1)) || !/^[0-9a-f]{40}$/.test(checkoutRevision)) throw new Error("Seed source requires an exact checkout revision and a valid PR number when supplied");
  const get = async (endpoint) => (await github.request(`GET ${base}/${endpoint}`)).data;
  const actor = dispatchActor !== undefined ? { login: dispatchActor } : (await github.request("GET /user")).data;
  await requireAdmins({ builder: actor?.login }, login => get(`collaborators/${encodeURIComponent(login)}/permission`), {
    repo: { owner: "markhuangai", repo: "dense-mem" }, actor: actor?.login, ref: checkoutRevision,
    eventName: dispatchActor === undefined ? "local_build" : "workflow_dispatch",
    runId: process.env.GITHUB_RUN_ID, runAttempt: process.env.GITHUB_RUN_ATTEMPT || 1,
  });
  const main = (await get("branches/main")).commit.sha;
  const released = pullNumber === undefined;
  let pull, baseRelease, releaseRevision;
  if (released) {
    if (checkoutRevision !== main) throw new Error("Seed checkout without --pr must match current main");
  } else {
    pull = await get(`pulls/${pullNumber}`);
    if (pull.number !== pullNumber || pull.state !== "open" || pull.draft || pull.base.ref !== "main" || pull.head.sha !== checkoutRevision || pull.head.repo?.full_name !== repository || pull.user.login.toLowerCase() !== actor.login.toLowerCase()) throw new Error("Seed checkout must match the actor's own current open same-repository PR head");
    if (pull.base.sha !== main) throw new Error("Seed PR image must be based on current main");
  }
  // Topic preparation inherits its parent's stable tag even when the same
  // main commit gains another prerelease during a long build.
  let candidates;
  if (topicParent !== undefined) {
    if (!pull || dispatchActor !== undefined || topicParent !== "v2.9.9") throw new Error("Invalid local Topic parent");
    const stable = await get("releases/latest");
    if (stable.tag_name !== topicParent || stable.prerelease || stable.draft || !stable.published_at) throw new Error("Topic parent release superseded");
    candidates = [stable];
  } else {
    candidates = (await seedGitHubPages(github, `${base}/releases`)).filter(item => !item.draft && release.test(item.tag_name));
  }
  for (const candidate of candidates) {
    let object = (await get(`git/ref/tags/${candidate.tag_name}`)).object;
    while (object.type === "tag") object = (await get(`git/tags/${object.sha}`)).object;
    const comparison = await get(`compare/${object.sha}...${main}`);
    if (["identical", "ahead"].includes(comparison.status)) {
      baseRelease = candidate.tag_name;
      releaseRevision = object.sha;
      break;
    }
  }
  if (!baseRelease) throw new Error("Current main has no reachable published release");
  return { main, pull, actor, baseRelease, releaseRevision };
}

// Resolve source and image identity only. The hosted publisher independently
// checks validation for any request to move a dataset alias.
export async function resolveLocalSeedSource(github, pullNumber, checkoutRevision, topicParent) {
  const { pull, actor, baseRelease, releaseRevision } = await seedBuildIdentity(github, pullNumber, checkoutRevision, undefined, topicParent);
  const source = { dispatcher: actor.login, checkoutRevision, baseRelease, releaseRevision };
  const receipts = pull ? imagePolicy.localSeedPreviewReceipts({
    comments: await seedGitHubPages(github, `${base}/issues/${pull.number}/comments`), pull, repository,
  }) : [];
  if (pull && !receipts.length) throw new Error("the current-attempt preview receipt is missing");
  // Pre-cutover previews used the production package. Never fall back to
  // that package if a current preview has been published in the new one.
  const previewRepo = imagePolicy.previewImageName(repository);
  const name = receipts.some(r => r.image.startsWith(previewRepo)) ? previewRepo : imagePolicy.productionImageName(repository);
  const registry = new RegistryClient({ image: name });
  const tag = pull ? `test-${pull.number}` : baseRelease;
  const digest = await registry.head(`${name}:${tag}`);
  const image = `${name}@${digest}`;
  if (!pull) return { ...source, sourceRevision: releaseRevision, image };
  const labels = await registry.labels(image, "linux/amd64");
  const matches = receipts.filter(r =>
    String(r.run_id) === labels["io.dense-mem.preview.run-id"] &&
    String(r.run_attempt) === labels["io.dense-mem.preview.run-attempt"]);
  if (matches.length !== 1 || ![image, `${name}:${tag}@${digest}`].includes(matches[0].image)) {
    throw new Error("the current-attempt preview receipt is missing, ambiguous or differs from the published image");
  }
  return { ...source, sourceRevision: pull.head.sha, image, preview: matches[0] };
}

export async function resolveSeedBuildSource(github, pullNumber, checkoutRevision, dispatchActor, topicParent, { freshPilot = false } = {}) {
  if (freshPilot && (!pullNumber || dispatchActor !== undefined || topicParent !== "v2.9.9")) throw new Error("Early pilot requires a local Topic PR build");
  const { main, pull: requested, actor, baseRelease, releaseRevision } = await seedBuildIdentity(github, pullNumber, checkoutRevision, dispatchActor, topicParent);
  const get = async (endpoint) => (await github.request(`GET ${base}/${endpoint}`)).data;
  const released = pullNumber === undefined;
  let pull = requested;
  if (released) {
    const associated = await seedGitHubPages(github, `${base}/commits/${releaseRevision}/pulls`);
    const selected = imagePolicy.selectMergedPull(associated, releaseRevision);
    if (!selected.pull) throw new Error("Seed release has no unique tested merged PR");
    pull = await get(`pulls/${selected.pull.number}`);
  }
  const preview = await validatedSeedPreview(github, pull, main, released ? releaseRevision : undefined, freshPilot);
  const { sourceRevision, validation, image: pinned } = preview;
  const image = released ? `${imagePolicy.productionImageName(repository)}:${baseRelease}` : pinned;
  return { image, dispatcher: actor.login, sourceRevision: released ? releaseRevision : sourceRevision, checkoutRevision, baseRelease, validation };
}

export async function validatedSeedPreview(github, pull, main, releaseRevision, freshPilot = false) {
  const released = Boolean(releaseRevision);
  const get = async endpoint => (await github.request(`GET ${base}/${endpoint}`)).data;
  const sourceRevision = pull.head.sha;
  const statuses = await seedGitHubPages(github, `${base}/commits/${sourceRevision}/statuses`);
  const receipt = imagePolicy.parseSuccessfulPolicyStatus({ statuses, pullNumber: pull.number, serverUrl: "https://github.com", repository });
  if (!receipt.status) throw new Error("Seed building requires a successful trusted preview receipt");
  const run = await get(`actions/runs/${receipt.status.runId}`);
  const published = await get(`actions/runs/${receipt.status.runId}/attempts/${receipt.status.runAttempt}`);
  if (run.head_sha !== sourceRevision || published.head_sha !== sourceRevision || published.id !== run.id || published.run_attempt !== Number(receipt.status.runAttempt) || run.run_attempt < published.run_attempt || run.event !== "pull_request_target" || run.path !== ".github/workflows/pr-test-image.yml") throw new Error("Seed building requires a valid trusted publisher workflow receipt");
  const jobs = await seedGitHubPages(github, `${base}/actions/runs/${run.id}/attempts/${published.run_attempt}/jobs`, "jobs");
  if (!imagePolicy.successfulPreviewJob(jobs, "Publish trusted preview", receipt.status.runAttempt)) throw new Error("Seed building requires successful trusted preview publication");
  const comments = await seedGitHubPages(github, `${base}/issues/${pull.number}/comments`);
  const preview = imagePolicy.selectPreviewReceipt({ comments, pull, status: receipt.status, repository });
  if (!released && preview.trusted_revision !== main) throw new Error("Seed PR image must be validated against current main");
  const validation = { source_revision: sourceRevision, pull_number: pull.number, actor: pull.user.login, run_id: run.id, publisher_attempt: published.run_attempt, validation_attempt: run.run_attempt, ...(released ? { main_revision: main, release_revision: releaseRevision } : {}) };
  if (freshPilot && !released && run.status === "in_progress" && run.run_attempt === published.run_attempt) {
    // The fresh HotpotQA pilot may overlap this preview's CI and E2E.
    // Still check every job, trusted status, CodeQL result and head binding.
    await seedValidationState(github, validation);
  } else {
    await requireSeedBuildValidation(github, validation);
  }
  const validatedPreview = imagePolicy.validatePinnedProductionImageReference(preview.image, repository);
  if (!validatedPreview.valid) throw new Error(validatedPreview.reason);
  return { image: `${validatedPreview.repository}@${preview.image.split("@")[1]}`, validation, sourceRevision };
}

export async function requireSeedBuildValidation(github, validation) {
  if (await seedValidationState(github, validation) !== "success") throw new Error("Seed building requires passing current-head CI/E2E");
}

export function seedReference(dataset, selected = "latest") {
  if (!/^(bootstrap|hotpotqa|musique|2wikimultihopqa|nq_rear|popqa)$/.test(dataset) || (selected !== "latest" && !version.test(selected))) throw new Error("Invalid seed version or dataset");
  return `${seedRepository}:${dataset}-${selected}`;
}

export function seedBuildVersion(baseRelease, now = new Date()) {
  if (!release.test(baseRelease) || !Number.isFinite(now.getTime())) throw new Error("Invalid main release or seed creation date");
  return now.toISOString().replace(/[-:.]/g, "") + "-" + baseRelease;
}

export function requireLocalVersion(version, release) {
  if (version === seedBuildVersion(release.tag_name, new Date(release.published_at))) {
    throw new Error("Seed build version reserved for stable release");
  }
}

export function seedMetadata(metadata, dataset, registryHash, corpusRows, { bootable = false } = {}) {
  if (Object.hasOwn(metadata, "ontology_preparation")) {
    throw seedVerificationError("ontology_preparation_present", "Public seed contains retired ontology preparation metadata");
  }
  if (metadata.version !== (bootable ? bootableSeedVersion : 1)) {
    throw seedVerificationError("seed_format_incompatible", bootable ? "Evaluation requires a bootable PostgreSQL seed image; rebuild this dataset seed" : "Incompatible logical seed export version");
  }
  if (metadata.dataset !== dataset || metadata.registry_sha256 !== registryHash || metadata.corpus_rows !== corpusRows) {
    throw seedVerificationError("seed_identity_incompatible", "Seed metadata is incompatible with the public dataset");
  }
  if (!release.test(metadata.base_release) || !/^[0-9a-f]{40}$/.test(metadata.source_revision || "") || metadata.postgres_image !== postgresImage || metadata.embedding_model !== "text-embedding-3-small" || metadata.embedding_dimensions !== 1536 || !digest.test(metadata.dump_sha256 || "") || !Number.isSafeInteger(metadata.dump_bytes) || metadata.dump_bytes < 1 || !Number.isSafeInteger(metadata.schema_version) || metadata.schema_version < 1) {
    throw seedVerificationError("seed_runtime_incompatible", "Seed metadata is incompatible with the runtime");
  }
  const scope = metadata.scope;
  for (const key of ["team_id", "credential_id", "owner_id", "space_id"]) {
    if (!/^[0-9a-f-]{36}$/.test(scope?.[key] || "")) throw seedVerificationError("seed_scope_incomplete", "Seed scope is incomplete");
  }
  if (!Number.isSafeInteger(scope.generation) || scope.generation < 1) throw seedVerificationError("seed_generation_invalid", "Seed generation is invalid");
  if (dataset !== "bootstrap" && (!digest.test(metadata.canonical_sha256 || "") || !digest.test(metadata.mapping_sha256 || "") || !digest.test(metadata.search_sha256 || ""))) {
    throw seedVerificationError("seed_fingerprint_missing", "Seed canonical, search or mapping digest is missing");
  }
  return metadata;
}

export async function hashFile(file) {
  const hash = createHash("sha256");
  for await (const chunk of fs.createReadStream(file)) hash.update(chunk);
  return hash.digest("hex");
}

function loadSeedImage(docker, image, { bootable = false, allowLocal = false } = {}) {
  const local = allowLocal && localImageID.test(image);
  if (!local && !new RegExp(`^${seedRepository.replaceAll(".", "\\.")}@sha256:[0-9a-f]{64}$`).test(image)) throw new Error("Immutable seed image is required");
  const inspect = () => JSON.parse(docker(["image", "inspect", image]))[0];
  let info;
  try {
    info = inspect();
  } catch (error) {
    if (local) throw error;
    docker(["pull", "--quiet", "--platform=linux/amd64", image]);
    info = inspect();
  }
  if (bootable && (info.Os !== "linux" || info.Architecture !== "amd64" || info.Config?.Labels?.["io.dense-mem.eval.seed-format"] !== "postgres-v2")) {
    throw new Error("Evaluation requires a Linux amd64 bootable PostgreSQL seed image; rebuild this dataset seed");
  }
  return info.Id;
}

export function extractSeed(docker, image, directory, container, runID, options) {
  loadSeedImage(docker, image, options);
  fs.mkdirSync(directory, { recursive: true, mode: 0o700 });
  docker(["create", "--name", container, "--label", `io.dense-mem.eval.run=${runID}`, "--mount", `type=volume,destination=${postgresVolume},volume-nocopy`, image, "/unused"]);
  try { docker(["cp", `${container}:/seed/.`, directory]); }
  finally {
    const actual = JSON.parse(docker(["container", "inspect", container]))[0];
    ownedResource({ Labels: actual.Config.Labels }, runID);
    docker(["container", "rm", "--volumes", actual.Id]);
  }
}

export async function verifySeedFiles(directory, dataset, registryHash, corpusRows, { intakeProof = false, bootable = false, diagnostic } = {}) {
  const observed = read(path.join(directory, "seed.json"));
  if (diagnostic) Object.assign(diagnostic, {
    observed_registry_sha256: typeof observed?.registry_sha256 === "string" && digest.test(observed.registry_sha256) ? observed.registry_sha256 : undefined,
    observed_rows: Number.isSafeInteger(observed?.corpus_rows) ? observed.corpus_rows : undefined,
    seed_source_revision: typeof observed?.source_revision === "string" && /^[0-9a-f]{40}$/.test(observed.source_revision) ? observed.source_revision : undefined,
    observed_seed_version: Number.isSafeInteger(observed?.version) ? observed.version : undefined,
  });
  const metadata = seedMetadata(observed, dataset, registryHash, corpusRows, { bootable });
  if ((metadata.intake_proof ?? false) !== intakeProof || (intakeProof && metadata.ai_security_review !== "skipped")) {
    throw seedVerificationError("seed_admission_incompatible", "Seed export kind or admission policy differs from the requested operation");
  }
  if (!bootable) {
    const dump = path.join(directory, "database.dump");
    const observedSHA = await hashFile(dump);
    const observedBytes = fs.statSync(dump).size;
    if (observedSHA !== metadata.dump_sha256 || observedBytes !== metadata.dump_bytes) {
      if (diagnostic) Object.assign(diagnostic, { expected_dump_sha256: metadata.dump_sha256, observed_dump_sha256: observedSHA,
        expected_dump_bytes: metadata.dump_bytes, observed_dump_bytes: observedBytes });
      throw seedVerificationError("seed_dump_checksum_mismatch", "Seed dump checksum or size differs");
    }
  }
  if (dataset !== "bootstrap") {
    const observedSHA = await hashFile(path.join(directory, "mapping.json"));
    if (observedSHA !== metadata.mapping_sha256) {
      if (diagnostic) Object.assign(diagnostic, { expected_mapping_sha256: metadata.mapping_sha256, observed_mapping_sha256: observedSHA });
      throw seedVerificationError("seed_mapping_checksum_mismatch", "Seed mapping checksum differs");
    }
  }
  return metadata;
}

export function remainingSeedRestoreEntries(toc) {
  let spaces = 0;
  const remaining = toc.split("\n").map((line) => {
    if (!/^\d+;\s+\d+\s+\d+\s+TABLE DATA public memory_spaces(?:\s|$)/.test(line)) return line;
    spaces++;
    return `;${line}`;
  });
  if (spaces !== 1) throw new Error("Seed archive must contain exactly one memory_spaces data entry");
  return remaining.join("\n");
}

const restoreCommand = ["pg_restore", "--username=densemem", "--dbname=densemem", "--no-owner", "--no-privileges", "--exit-on-error", "--jobs=2"];

function restoreSteps(list, archive) {
  return [
    ["schema restore", ["--section=pre-data", "--clean", "--if-exists", archive]],
    ["memory space restore", ["--data-only", "--schema=public", "--table=memory_spaces", archive]],
    ["remaining data and index restore", ["--section=data", "--section=post-data", `--use-list=${list}`, archive]],
  ];
}

export function restoreSeed(docker, postgres, directory) {
  let phase = "archive inspection";
  try {
    docker(["cp", path.join(directory, "database.dump"), `${postgres}:${archiveInPostgres}`]);
    const remaining = remainingSeedRestoreEntries(docker(["exec", postgres, "pg_restore", "--list", archiveInPostgres]));
    const list = path.join(directory, "restore.list");
    fs.writeFileSync(list, remaining, { mode: 0o600 });
    const remoteList = "/tmp/evaluation-seed-restore.list";
    docker(["cp", list, `${postgres}:${remoteList}`]);
    for (const [step, args] of restoreSteps(remoteList, archiveInPostgres)) {
      phase = step;
      docker(["exec", postgres, ...restoreCommand, ...args], { timeout: 20 * 60_000 });
    }
  } catch (error) { preservePostgresFailure(directory, phase, error); throw error; }
}

export function dumpSeed(docker, postgres, directory, { peer = false } = {}) {
  fs.mkdirSync(directory, { recursive: true, mode: 0o700 });
  const fd = fs.openSync(path.join(directory, "database.dump"), "wx", 0o600);
  try { docker(["exec", ...(peer ? ["--user", "postgres"] : []), postgres, "pg_dump", "--username=densemem", "--dbname=densemem", "--format=custom", "--no-owner", "--no-privileges", ...excludedSeedData.map((table) => `--exclude-table-data-and-children=public.${table}`)], { stdio: ["ignore", fd, "pipe"], timeout: 20 * 60_000 }); }
  catch (error) { preservePostgresFailure(directory, "dump", error); throw error; }
  finally { fs.closeSync(fd); }
}

function preservePostgresFailure(directory, operation, error) {
  fs.writeFileSync(path.join(directory, "postgres-failure.log"), `PostgreSQL ${operation} failed\n${error.diagnostic || error.message}\n`, { mode: 0o600 });
}

export async function sealSeed(directory) {
  const metadata = read(path.join(directory, "seed.json"));
  metadata.dump_sha256 = await hashFile(path.join(directory, "database.dump"));
  metadata.dump_bytes = fs.statSync(path.join(directory, "database.dump")).size;
  save(path.join(directory, "seed.json"), metadata);
  return metadata;
}

export async function verifySeedCredentialExclusions(docker, postgres, directory, secrets) {
  const sqlFile = path.join(directory, "verification.sql");
  const fd = fs.openSync(sqlFile, "wx", 0o600);
  try {
    try {
      docker(["cp", path.join(directory, "database.dump"), `${postgres}:${archiveInPostgres}`]);
      docker(["exec", postgres, "pg_restore", "--file=-", archiveInPostgres], { stdio: ["ignore", fd, "pipe"], timeout: 20 * 60_000 });
    }
    catch (error) { preservePostgresFailure(directory, "verification", error); throw error; }
    finally { fs.closeSync(fd); }
    const patterns = [...new Set(secrets.filter(Boolean).flatMap((value) => {
      const base64 = Buffer.from(value).toString("base64");
      const base64url = Buffer.from(value).toString("base64url");
      return [value, base64, base64.replace(/=+$/, ""), base64url, base64url + "=".repeat((4 - base64url.length % 4) % 4), Buffer.from(value).toString("hex"), JSON.stringify(value).slice(1, -1), encodeURIComponent(value)];
    }))].map((value) => Buffer.from(value));
    const overlap = Math.max(1, ...patterns.map((pattern) => pattern.length));
    for (const file of [sqlFile, path.join(directory, "seed.json"), ...(fs.existsSync(path.join(directory, "NOTICE.md")) ? [path.join(directory, "NOTICE.md")] : []), ...(fs.existsSync(path.join(directory, "mapping.json")) ? [path.join(directory, "mapping.json")] : [])]) {
      let tail = Buffer.alloc(0);
      for await (const chunk of fs.createReadStream(file)) {
        const bytes = Buffer.concat([tail, chunk]);
        if (patterns.some((pattern) => bytes.includes(pattern))) throw new Error("Seed export contains protected runtime configuration");
        tail = bytes.subarray(Math.max(0, bytes.length - overlap));
      }
    }
  } finally { fs.unlinkSync(sqlFile); }
}

export async function buildBootableSeed(docker, postgres, directory, secrets, labels = {}) {
  const { dataset, registry_sha256: registryHash, corpus_rows: corpusRows } = read(path.join(directory, "seed.json"));
  if (dataset === "bootstrap") throw new Error("Bootstrap seeds use a logical archive");
  const seed = await verifySeedFiles(directory, dataset, registryHash, corpusRows);
  await verifySeedCredentialExclusions(docker, postgres, directory, secrets);
  const context = fs.mkdtempSync(path.join(directory, "image-"));
  try {
    const restoreList = remainingSeedRestoreEntries(docker(["exec", postgres, "pg_restore", "--list", archiveInPostgres]));
    fs.writeFileSync(path.join(context, "restore.list"), restoreList);
    const commands = restoreSteps("/tmp/restore.list", "/tmp/database.dump").map(([, args]) => [...restoreCommand, ...args].join(" "));
    fs.writeFileSync(path.join(context, "seed-restore.sh"), commands.join("\n") + "\n");
    for (const file of ["database.dump", "mapping.json", "NOTICE.md"]) fs.copyFileSync(path.join(directory, file), path.join(context, file));
    for (const file of ["seed-postgres.Dockerfile", "seed-postgres-entrypoint.sh"]) {
      fs.copyFileSync(fileURLToPath(new URL(`../../tests/eval/scripts/${file}`, import.meta.url)), path.join(context, file));
    }
    save(path.join(context, "seed.json"), { ...seed, version: bootableSeedVersion });
    const image = docker(["build", "--quiet", ...Object.entries(labels).flatMap(([key, value]) => ["--label", key + "=" + value]), "--network=none", "--platform=linux/amd64", "--file", path.join(context, "seed-postgres.Dockerfile"), context], { timeout: 20 * 60_000 });
    if (!localImageID.test(image)) throw new Error("Bootable seed build did not return an immutable Docker image ID");
    return image;
  } catch (error) {
    preservePostgresFailure(directory, "bootable image build", error);
    throw error;
  } finally { fs.rmSync(context, { recursive: true, force: true }); }
}

async function registryManifest(reference, method = "HEAD", env = process.env) {
  const selected = reference.slice(seedRepository.length + 1);
  const headers = { Accept: "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json" };
  const tokenHeaders = {};
  if (env.GITHUB_TOKEN) tokenHeaders.Authorization = `Basic ${Buffer.from(`${env.GITHUB_ACTOR}:${env.GITHUB_TOKEN}`).toString("base64")}`;
  const authorization = await fetch("https://ghcr.io/token?service=ghcr.io&scope=repository:markhuangai/dense-mem-eval-postgres:pull", { headers: tokenHeaders, signal: AbortSignal.timeout(30_000) });
  if (!authorization.ok) throw new Error("Seed registry authorization failed");
  const body = await authorization.json();
  headers.Authorization = `Bearer ${body.token || body.access_token}`;
  return fetch(`https://ghcr.io/v2/markhuangai/dense-mem-eval-postgres/manifests/${selected}`, { method, headers, signal: AbortSignal.timeout(30_000) });
}

export async function resolveSeedImage(reference, env = process.env) {
  if (!reference.startsWith(seedRepository + ":")) throw new Error("Seed repository is invalid");
  const response = await registryManifest(reference, "HEAD", env);
  if (response.status === 404) return null;
  const hash = response.headers.get("docker-content-digest");
  if (!response.ok || !/^sha256:[0-9a-f]{64}$/.test(hash || "")) throw new Error("Seed registry image could not be resolved");
  return `${seedRepository}@${hash}`;
}

export function lockLocalSeedFile(filename, busyMessage) {
  const file = fs.openSync(filename, fs.constants.O_CREAT | fs.constants.O_RDWR | fs.constants.O_NOFOLLOW, 0o600);
  const lock = spawnSync("flock", ["--exclusive", "--nonblock", "--conflict-exit-code", "73", "3"], {
    stdio: ["ignore", "ignore", "ignore", file], timeout: 5000,
  });
  if (lock.status !== 0) {
    fs.closeSync(file);
    throw new Error(lock.status === 73 ? busyMessage : "Seed build lock is unavailable; check flock and the publishing filesystem");
  }
  return () => fs.closeSync(file);
}

const packagePath = "/users/markhuangai/packages/container/dense-mem-eval-postgres";

export async function currentSeedVersion(github, dataset, pinned) {
  const hash = pinned.split("@")[1];
  const versions = await seedGitHubPages(github, packagePath + "/versions");
  const matching = versions.filter(item => item.name === hash);
  if (matching.length !== 1) return null;
  const prefix = dataset + "-";
  const candidates = matching[0].metadata?.container?.tags
    ?.filter(tag => tag.startsWith(prefix) && version.test(tag.slice(prefix.length))) ?? [];
  return candidates.length === 1 ? candidates[0].slice(prefix.length) : null;
}

function publicationConflict(reason, alias, candidate, observed, buildID) {
  return Object.assign(new Error(reason), {
    diagnostic: { event: "seed_publication_conflict", alias, candidate, observed_digest: observed, build_id: buildID, reason },
  });
}

export async function publishSeed(docker, directory, dataset, selected, env, beforePublication, resume, {
  github, promote, stageOnly = false,
  publisherDirectory = path.join(userInfo().homedir, ".local", "state", "dense-mem", "seed-publisher"),
} = {}) {
  const metadata = read(path.join(directory, "seed.json"));
  if (metadata.intake_proof) throw new Error("Intake proof exports cannot be published");
  if (Object.hasOwn(metadata, "ontology_preparation")) throw new Error("Only public ontology-off exports can be published");
  if (typeof beforePublication !== "function") throw new Error("Seed publication requires a fresh validation gate");
  const tagged = seedReference(dataset, selected);
  const alias = seedReference(dataset);
  const conflict = (reason, observed = null) => publicationConflict(reason, alias, tagged, observed, resume?.runID);
  fs.mkdirSync(publisherDirectory, { recursive: true, mode: 0o700 });
  const state = fs.lstatSync(publisherDirectory);
  if (!state.isDirectory() || state.uid !== process.getuid() || (state.mode & 0o077) !== 0) {
    throw conflict("Seed publisher lock directory is not private");
  }
  const lockFile = path.join(publisherDirectory, createHash("sha256").update(alias).digest("hex") + ".lock");
  let unlock;
  try {
    unlock = lockLocalSeedFile(lockFile, "Another build is publishing this seed alias");
  } catch (error) {
    throw conflict(error.message);
  }
  try {
    return await publishLockedSeed(docker, directory, dataset, selected, env, beforePublication, resume, github, promote, tagged, alias, conflict, stageOnly);
  } finally {
    unlock();
  }
}

async function publishLockedSeed(docker, directory, dataset, selected, env, beforePublication, resume, github, promote, tagged, alias, conflict, stageOnly) {
  const bootable = dataset !== "bootstrap";
  if (bootable && !localImageID.test(resume?.bootableImage || "")) throw new Error("Seed publication requires a verified bootable image");
  const files = ["database.dump", "seed.json", "NOTICE.md"];
  let pinned = await resolveSeedImage(tagged, env);
  let aliasSource = tagged;
  if (pinned) {
    if (!resume || !/^local-[a-f0-9]{32}-[a-z0-9_]+$/.test(resume.runID)) throw new Error("Dated seed image already exists and cannot be overwritten");
    if (!bootable) {
      const existing = fs.mkdtempSync(path.join(directory, "published-"));
      try {
        extractSeed(docker, pinned, existing, `densemem-eval-${resume.runID}-seed`, resume.runID);
        for (const file of files) {
          if (await hashFile(path.join(existing, file)) !== await hashFile(path.join(directory, file))) throw new Error("Dated seed image differs from the verified local export");
        }
      } finally { fs.rmSync(existing, { recursive: true, force: true }); }
    }
    aliasSource = pinned;
  } else {
    if (bootable) {
      loadSeedImage(docker, resume.bootableImage, { bootable, allowLocal: true });
      docker(["tag", resume.bootableImage, tagged]);
    } else {
      const context = fs.mkdtempSync(path.join(directory, "image-"));
      try {
        for (const file of files) fs.copyFileSync(path.join(directory, file), path.join(context, file));
        fs.writeFileSync(path.join(context, "Dockerfile"), `FROM scratch\nLABEL org.opencontainers.image.source="https://github.com/markhuangai/dense-mem"\nCOPY ${files.join(" ")} /seed/\n`);
        docker(["build", "--network=none", "--platform=linux/amd64", "--tag", tagged, context], { timeout: 20 * 60_000 });
      } finally { fs.rmSync(context, { recursive: true, force: true }); }
    }
    await beforePublication();
    if (stageOnly && (await resolveSeedImage(alias, env) !== resume.previousLatest || await resolveSeedImage(tagged, env))) {
      throw conflict("Seed predecessor or dated target changed before staging", await resolveSeedImage(alias, env));
    }
    docker(["push", "--quiet", tagged], { timeout: 20 * 60_000 });
    pinned = await resolveSeedImage(tagged, env);
    if (!pinned) throw new Error("Published seed has no immutable registry digest");
  }
  if (bootable && loadSeedImage(docker, pinned, { bootable }) !== resume.bootableImage) throw new Error("Dated seed image differs from the verified local image");
  const latest = await resolveSeedImage(alias, env);
  if (!bootable && latest === pinned) return pinned;
  if (latest !== pinned && (latest !== (resume?.previousLatest ?? null) || (!bootable && latest))) {
    throw conflict("Seed latest alias changed after the local export was verified", latest);
  }
  if (latest && latest !== pinned) {
    let generation;
    try { generation = (await currentSeedVersion(github, dataset, latest))?.split("-")[0]; }
    catch {
      throw conflict("Seed latest alias generation could not be verified", latest);
    }
    if (!generation) throw conflict("Seed latest alias has an ambiguous dated generation", latest);
    if (generation >= selected.split("-")[0]) throw conflict("Seed latest alias already has a newer or equal generation", latest);
  }
  // A hosted smoke must use the immutable candidate. Keep the predecessor
  // live until the independently requested, checked promotion.
  if (bootable && stageOnly) return pinned;
  if (!bootable) docker(["tag", aliasSource, alias]);
  await beforePublication();
  if (bootable) {
    if (!promote) throw new Error("Seed publication requires a queued publisher");
    await promote({ dataset, version: selected, previous: resume.previousLatest, image: pinned, config: resume.bootableImage });
  } else {
    docker(["push", "--quiet", alias], { timeout: 20 * 60_000 });
  }
  const published = await resolveSeedImage(alias, env);
  if (published !== pinned) throw conflict("Seed latest alias differs from the verified dated image", published);
  return pinned;
}
