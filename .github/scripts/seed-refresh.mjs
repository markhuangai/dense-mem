import { execFileSync } from "node:child_process";
import { seedGitHubPages } from "./seed-validation.mjs";
import { topicPreparation, topicLabel } from "../../tests/eval/scripts/seed-topics.mjs";
import { checkSmokeReport } from "../../tests/eval/scripts/heading-backfill.mjs";
import fs from "node:fs";
import path from "node:path";
import { isDeepStrictEqual } from "node:util";
import { RegistryClient } from "./oci-registry-client.cjs";
import { oneSuccess, jobsThroughAttempt } from "./prerelease-history.cjs";
import { workflowEvents } from "./workflow-events.cjs";
import { registryMatrix, requireRunner, resolveEvaluationImage, sha256 } from "./evaluation-policy.mjs";
import { validatedSeedPreview, currentSeedVersion, extractSeed, hashFile, requireLocalVersion, resolveSeedBuildSource, seedBuildVersion, seedReference, seedRepository, verifySeedFiles } from "./evaluation-seeds.mjs";
import { docker } from "../../tests/eval/scripts/workflow.mjs";
import { preparationLabel, verifiedPreparation } from "../../tests/eval/scripts/seed-headings.mjs";
import { refreshLabels, saveCandidate } from "../../tests/eval/scripts/refresh-seeds.mjs";

const repo = "markhuangai/dense-mem";
const production = "ghcr.io/" + repo;
const pinned = /^ghcr\.io\/markhuangai\/dense-mem-eval-postgres@sha256:[0-9a-f]{64}$/;
const configID = /^sha256:[0-9a-f]{64}$/;
const registryBytes = fs.readFileSync(new URL("../../tests/eval/datasets.json", import.meta.url));
const registry = JSON.parse(registryBytes);
export const datasets = registryMatrix(registry).dataset;
const read = file => JSON.parse(fs.readFileSync(file, "utf8"));
const same = (expected, observed, reason) => {
  if (!isDeepStrictEqual(expected, observed)) throw new Error(reason + " " + JSON.stringify({ expected, observed }));
};

export function releaseIdentity(run, jobs, attempt) {
  // Older releases used the combined promotion job. A mixed history is ambiguous.
  const promotions = jobs.filter(job => job.name === "Promote release image" || job.name === "Promote release and demo images");
  if (run.repository?.full_name !== repo || run.head_repository?.full_name !== repo ||
      run.head_branch !== "main" || run.path !== ".github/workflows/release.yml" || run.event !== "workflow_dispatch" ||
      run.status !== "completed" || run.run_attempt !== attempt ||
      promotions.length !== 1 || !oneSuccess(promotions, promotions[0].name)) {
    throw new Error("Untrusted, stale or incomplete release promotion");
  }
  const published = jobs.filter(job => job.name.startsWith("Create GitHub Release "));
  const match = /^Create GitHub Release (v\d+\.\d+\.\d+) ([a-f0-9]{40}) (sha256:[a-f0-9]{64})$/.exec(published[0]?.name);
  if (published.length !== 1 || !match || !oneSuccess(jobs, published[0].name)) throw new Error("Missing successful stable GitHub Release");
  return { tag: match[1], source: match[2], image: production + "@" + match[3], run: run.id };
}

export function dispatchRequest(inputs) {
  const { release_run, candidate, request_id } = inputs;
  if (release_run && !candidate && !request_id && /^[1-9]\d*$/.test(release_run) && Number.isSafeInteger(Number(release_run))) return { run: Number(release_run) };
  if (release_run || !candidate || !/^[0-9a-f]{64}$/.test(request_id || "")) throw new Error("Select exactly one seed publication operation");
  const local = JSON.parse(candidate);
  if (local.operation === "topics") {
    if (!Number.isSafeInteger(local.pr) || local.pr < 1 || !/^[a-f0-9]{40}$/.test(local.checkout) ||
        !/^[1-9]\d*$/.test(local.smoke) || !local.version?.endsWith("-v2.9.9") ||
        !Array.isArray(local.candidates) || local.candidates.length !== datasets.length ||
        datasets.some(dataset => !local.candidates.some(c => c.dataset === dataset && pinned.test(c.image) &&
          pinned.test(c.previous) && configID.test(c.config) && c.image !== c.previous))) throw new Error("Invalid Topic promotion batch");
    seedReference("hotpotqa", local.version);
    return { topics: local };
  }
  if (!datasets.includes(local.dataset) || !local.version || local.version === "latest" || !pinned.test(local.image) ||
      (local.previous !== null && !pinned.test(local.previous)) || !configID.test(local.config) ||
      !/^[0-9a-f]{40}$/.test(local.checkout) || (local.pr !== null && (!Number.isSafeInteger(local.pr) || local.pr < 1))) {
    throw new Error("Invalid local seed candidate");
  }
  seedReference(local.dataset, local.version);
  return { local };
}

async function request(github, context) {
  requireRunner();
  if (process.env.GITHUB_REPOSITORY !== repo || context.ref !== "refs/heads/main") throw new Error("Only trusted main may publish");
  if (context.eventName === "workflow_run") {
    const run = context.payload.workflow_run;
    return { run: run.id, attempt: run.run_attempt };
  }
  if (context.eventName !== "workflow_dispatch") throw new Error("Unsupported seed request");
  return dispatchRequest(context.payload.inputs);
}

async function stableRelease(github, context, selection) {
  const { data: run } = await github.rest.actions.getWorkflowRun({ ...context.repo, run_id: selection.run });
  const jobs = await jobsThroughAttempt(github, context.repo, run.id, run.run_attempt);
  const identity = releaseIdentity(run, jobs, selection.attempt ?? run.run_attempt);
  const { data: release } = await github.rest.repos.getLatestRelease(context.repo);
  if (release.tag_name !== identity.tag || release.draft || release.prerelease || !release.published_at) throw new Error("Release is unpublished or superseded");
  const { data: commit } = await github.rest.repos.getCommit({ ...context.repo, ref: "tags/" + identity.tag });
  same(identity.source, commit.sha, "Stable tag moved");
  const { data: comparison } = await github.rest.repos.compareCommitsWithBasehead({ ...context.repo, basehead: identity.source + "...main" });
  if (!["ahead", "identical"].includes(comparison.status)) throw new Error("Release source is outside main");
  const app = new RegistryClient({ image: production });
  for (const tag of [identity.tag, "latest"]) same(identity.image, production + "@" + await app.head(production + ":" + tag), "Promotion changed at " + tag);
  docker(["pull", "--quiet", "--platform=linux/amd64", identity.image]);
  const image = resolveEvaluationImage(identity.image, repo, JSON.parse(docker(["image", "inspect", identity.image]))[0]);
  same(identity.source, image.revision, "Release image revision differs");
  return { ...identity, id: release.id, version: seedBuildVersion(identity.tag, new Date(release.published_at)) };
}

const ref = (client, dataset, version) => seedReference(dataset, version).replace(seedRepository, client.image);
async function resolve(client, dataset, version) {
  try { return seedRepository + "@" + await client.head(ref(client, dataset, version)); }
  catch (error) { if (error.status === 404) return null; throw error; }
}

export function verifyAdmission(batch, jobs) {
  const fingerprint = sha256(JSON.stringify(batch));
  const expected = new Set(datasets.map(dataset => "Migrate " + dataset + " " + fingerprint));
  const migrations = jobs.filter(job => job.name.startsWith("Migrate "));
  if (!migrations.length || migrations.some(job => !expected.has(job.name))) {
    throw new Error("Missing or changed original seed admission");
  }
}

async function checkPriorAdmission(github, context, batch) {
  const runs = await github.paginate(github.rest.actions.listWorkflowRuns, {
    ...context.repo, workflow_id: "refresh-evaluation-seeds.yml", branch: "main", per_page: 100,
  });
  const prior = runs.filter(run => run.display_title === "Seed publication " + batch.release.run &&
    run.run_number < Number(process.env.GITHUB_RUN_NUMBER));
  for (const run of prior) {
    if (run.repository?.full_name !== repo || run.head_repository?.full_name !== repo ||
        run.path !== ".github/workflows/refresh-evaluation-seeds.yml" || run.status !== "completed") {
      throw new Error("Untrusted or incomplete original seed refresh");
    }
    const jobs = await jobsThroughAttempt(github, context.repo, run.id, 1);
    if (!oneSuccess(jobs, "admit")) continue;
    if (run.conclusion === "cancelled" && !jobs.some(job => job.name.startsWith("Migrate "))) continue;
    verifyAdmission(batch, jobs);
  }
}

export async function freezeBatch(github, client, release) {
  const existing = {};
  let parents;
  for (const dataset of datasets) {
    const image = existing[dataset] = await resolve(client, dataset, release.version);
    if (!image) continue;
    const labels = await client.labels(image.replace(seedRepository, client.image), "linux/amd64");
    const prior = JSON.parse(labels["io.dense-mem.eval.refresh"]);
    parents ??= prior.parents;
    same({ release, parents }, prior, "Dated seed belongs to another batch");
    same(dataset, labels["io.dense-mem.eval.dataset"], "Dated seed dataset differs");
  }
  const recovered = Boolean(parents);
  const topicGenerations = new Set();
  parents ??= {};
  for (const dataset of datasets) {
    const latest = await resolve(client, dataset);
    if (!latest) throw new Error("Missing seed " + dataset);
    const image = recovered ? parents[dataset]?.image : latest;
    if (!pinned.test(image) || (latest !== image && latest !== existing[dataset])) throw new Error("Seed predecessor changed for " + dataset);
    const version = await currentSeedVersion(github, dataset, image);
    if (!version || version.split("-")[0] >= release.version.split("-")[0]) throw new Error("Missing, ambiguous or newer parent for " + dataset);
    same(image, await resolve(client, dataset, version), "Prior dated tag moved for " + dataset);
    const labels = await client.labels(image.replace(seedRepository, client.image), "linux/amd64");
    topicGenerations.add(labels[topicLabel] === undefined ? null : version);
    if (topicGenerations.size > 1) throw new Error("Incomplete Topic alias batch");
    if (recovered) same({ image, version }, parents[dataset], "Original seed identity changed");
    else parents[dataset] = { image, version };
  }
  return { batch: { release, parents }, existing };
}

export async function promoteAliases(client, github, candidates, log, topicRelease) {
  const pending = new Set(candidates.map(item => item.dataset));
  const changed = [], held = [];
  async function check(item) {
    const { dataset, version, image, previous } = item;
    same(image, await resolve(client, dataset, version), "Dated target changed for " + dataset);
    const latest = await resolve(client, dataset);
    if (latest === image) return false;
    same(previous, latest, "Latest predecessor changed for " + dataset);
    if (latest) {
      const generation = await currentSeedVersion(github, dataset, latest);
      if (!generation || generation.split("-")[0] >= version.split("-")[0]) throw new Error("Ambiguous or newer alias for " + dataset);
    }
    return true;
  }
  try {
    for (const candidate of candidates) await check(candidate);
    for (const item of candidates) {
      const { dataset, image } = item;
      if (await check(item)) {
        // Stable publication can advance independently of main during smoke
        // and image verification. Only an already started batch may continue.
        if (topicRelease) {
          const get = async endpoint => (await github.request("GET /repos/" + repo + endpoint)).data;
          const current = await authorizeTopicParent(get, client, { version: item.version, candidates });
          same([topicRelease.id, topicRelease.tag_name, topicRelease.published_at],
            [current.id, current.tag_name, current.published_at], "Topic parent release changed before publication");
        }
        await client.runRegctl(["image", "copy", image.replace(seedRepository, client.image), ref(client, dataset)]);
        same(image, await resolve(client, dataset), "Latest readback failed for " + dataset);
        changed.push(dataset);
      } else held.push(dataset);
      pending.delete(dataset);
      log("seed_alias_verified", { ...item, held: held.includes(dataset) });
    }
    for (const { dataset, version, image } of candidates) {
      for (const tag of [version, "latest"]) same(image, await resolve(client, dataset, tag), "Final digest mismatch for " + dataset + "-" + tag);
    }
  } finally {
    log("seed_alias_progress", { pending: [...pending], changed, held });
  }
}

async function authorizeLocal(github, context, client, local) {
  const source = await resolveSeedBuildSource(github, local.pr ?? undefined, local.checkout, context.actor);
  const { dataset, version, image, config } = local;
  if (!version.endsWith("-" + source.baseRelease)) throw new Error("Local base release changed");
  const { data: release } = await github.rest.repos.getReleaseByTag({ ...context.repo, tag: source.baseRelease });
  requireLocalVersion(version, release);
  same(image, await resolve(client, dataset, version), "Local candidate digest changed");
  const directory = fs.mkdtempSync(path.join(process.env.RUNNER_TEMP, "local-seed-"));
  const run = process.env.GITHUB_RUN_ID;
  try {
    extractSeed(docker, image, directory, "local-candidate-" + run, run, { bootable: true });
    same(config, docker(["image", "inspect", "--format", "{{.Id}}", image]), "Local candidate image differs");
    const rows = registry.datasets.find(entry => entry.id === dataset).corpus.rows;
    const metadata = await verifySeedFiles(directory, dataset, sha256(registryBytes), rows, { bootable: true });
    same(source.sourceRevision, metadata.source_revision, "Local seed source changed");
    same(source.baseRelease, metadata.base_release, "Local seed release changed");
  } finally { fs.rmSync(directory, { recursive: true }); }
}

async function publishBatch(github, context, selection, client, expected, log) {
  const release = await stableRelease(github, context, selection);
  const current = await freezeBatch(github, client, release);
  same(expected, current, "Seed inputs changed while waiting to publish");
  const { batch, existing } = current;
  const candidates = [];
  const archive = dataset => path.join(process.env.RUNNER_TEMP, "verified", dataset, "image.tar");
  for (const dataset of datasets) {
    const receipt = read(path.join(path.dirname(archive(dataset)), "receipt.json"));
    const { run, attempt, image, history, checksum } = receipt;
    same([batch, dataset, existing[dataset], process.env.GITHUB_RUN_ID, process.env.GITHUB_RUN_ATTEMPT],
      [receipt.batch, receipt.dataset, receipt.existing, run, attempt], "Mismatched verification receipt");
    if (!configID.test(image)) throw new Error("Missing verified image ID");
    if (!existing[dataset]) {
      same(checksum, await hashFile(archive(dataset)), "Archive checksum differs");
      docker(["load", "--quiet", "--input", archive(dataset)], { timeout: 20 * 60_000 });
      const loaded = JSON.parse(docker(["image", "inspect", image]))[0];
      same(image, loaded.Id, "Unverified seed image");
      same(receipt.topics, loaded.Config.Labels[topicLabel], "Unexpected Topic preparation");
      same(receipt.preparation, loaded.Config.Labels[preparationLabel], "Unexpected heading preparation");
      for (const [key, value] of Object.entries(refreshLabels(batch, dataset, history))) same(value, loaded.Config.Labels[key], "Unexpected seed label " + key);
      fs.unlinkSync(archive(dataset));
    }
    candidates.push({ dataset, version: release.version, previous: batch.parents[dataset].image, image: existing[dataset], config: image });
  }
  for (const item of candidates) {
    const { dataset, version, config } = item;
    if (!item.image) {
      same(null, await resolve(client, dataset, version), "Dated target already exists");
      const tagged = seedReference(dataset, version);
      docker(["tag", config, tagged]);
      docker(["push", "--quiet", tagged], { timeout: 20 * 60_000 });
      item.image = await resolve(client, dataset, version);
    }
    if (!item.image) throw new Error("Missing dated seed after upload");
    docker(["pull", "--quiet", "--platform=linux/amd64", item.image]);
    same(config, docker(["image", "inspect", "--format", "{{.Id}}", item.image]), "Dated image differs from verification");
    log("dated_seed_verified", item);
  }
  same(release, await stableRelease(github, context, selection), "Release changed before alias publication");
  await promoteAliases(client, github, candidates, log);
}

export async function execute({ github, context, core }, stage) {
  const emit = workflowEvents({ context: { ...context, repo: context.repo, runAttempt: process.env.GITHUB_RUN_ATTEMPT }, core });
  const log = (event, fields = {}) => emit(event, { authorization_policy: "stable_release_or_admin_seed_dispatch",
    level: "INFO", stage, dataset: process.env.EVAL_DATASET, time: new Date().toISOString(), ...fields });
  try {
    const client = new RegistryClient({ image: seedRepository, logger: (level, event, fields) => log(event, { ...fields, level }) });
    if (stage === "migrate") {
      const { batch, existing } = JSON.parse(process.env.FROZEN);
      const env = { ...process.env, EVAL_MODE: "live", EVAL_SOURCE_REVISION: batch.release.source, EVAL_IMAGE: batch.release.image,
        EVAL_MODEL_DEADLINE_EPOCH: String(Math.floor(Date.now() / 1000) + 89 * 60) };
      log("seed_migration_started", { release: batch.release, parent: batch.parents[env.EVAL_DATASET] });
      await saveCandidate(env, batch, existing[env.EVAL_DATASET], log);
    } else {
      const selection = await request(github, context);
      if (stage === "admit") {
        if (!selection.local && !selection.topics) {
          const release = await stableRelease(github, context, selection);
          const frozen = await freezeBatch(github, client, release);
          const recovering = Object.values(frozen.existing).some(Boolean);
          if (!recovering) await checkPriorAdmission(github, context, frozen.batch);
          core.setOutput("fingerprint", sha256(JSON.stringify(frozen.batch)));
          log("stable_refresh_admitted", { ...frozen, level: recovering ? "WARN" : "INFO" });
          core.setOutput("frozen", JSON.stringify(frozen));
          core.setOutput("matrix", JSON.stringify({ dataset: datasets }));
        }
        core.setOutput("operation", selection.topics ? "topics" : selection.local ? "local" : "refresh");
      } else if (stage === "publish") {
        if (selection.topics) {
          const { candidates, release } = await authorizeTopics(github, context, client, selection.topics);
          await promoteAliases(client, github, candidates, log, release);
        } else if (selection.local) {
          await authorizeLocal(github, context, client, selection.local);
          await promoteAliases(client, github, [selection.local], log);
        } else await publishBatch(github, context, selection, client, JSON.parse(process.env.FROZEN), log);
      } else throw new Error("Unknown seed stage");
    }
    log("seed_stage_complete", { outcome: "success" });
  } catch (error) {
    log("seed_stage_failed", { level: "ERROR", outcome: "failure", reason: error.message });
    throw error;
  }
}

// Once a promotion has moved an alias, stable refresh must wait for that
// exact batch to finish. A new batch still needs the current stable parent.
export async function authorizeTopicParent(get, client, batch) {
  let continuing = false;
  for (const item of batch.candidates) {
    same(item.image, await resolve(client, item.dataset, batch.version), "Dated Topic candidate moved");
    const latest = await resolve(client, item.dataset);
    if (latest === item.image) continuing = true;
    else same(item.previous, latest, "Latest predecessor changed for " + item.dataset);
  }
  const release = await get(continuing ? "/releases/tags/v2.9.9" : "/releases/latest");
  if (release.tag_name !== "v2.9.9" || release.draft || release.prerelease || !release.published_at) {
    throw new Error("Topic parent release superseded");
  }
  return release;
}

// Validate a merged preview from its immutable publisher receipt. Its mutable
// test tag and the feature branch may both be gone by the time this job runs.
async function authorizeTopics(github, context, client, batch) {
  const get = async endpoint => (await github.request("GET /repos/" + repo + endpoint)).data;
  const pull = await get("/pulls/" + batch.pr);
  const main = (await get("/branches/main")).commit.sha;
  if (!pull.merged || pull.head.sha !== batch.checkout || pull.user.login !== context.actor ||
      pull.base.ref !== "main" || pull.head.repo?.full_name !== repo || !pull.merge_commit_sha) throw new Error("Missing merged Topic builder");
  const merge = pull.merge_commit_sha;
  if (!["ahead", "identical"].includes((await get("/compare/" + merge + "..." + main)).status) ||
      (await get("/git/commits/" + merge)).tree.sha !== (await get("/git/commits/" + batch.checkout)).tree.sha) {
    throw new Error("Merged tree differs from the tested Topic builder");
  }
  const { image } = await validatedSeedPreview(github, pull, main, merge);
  const release = await authorizeTopicParent(get, client, batch);
  const parentVersion = seedBuildVersion(release.tag_name, new Date(release.published_at));
  if (batch.version <= parentVersion) throw new Error("Topic build predates parent");
  const run = await get("/actions/runs/" + batch.smoke);
  if (String(run.id) !== batch.smoke || run.head_sha !== batch.checkout || run.head_branch !== pull.head.ref) throw new Error("Wrong Topic smoke source");
  const artifacts = await seedGitHubPages(github, "/repos/" + repo + "/actions/runs/" + batch.smoke + "/artifacts", "artifacts");
  const matches = artifacts.filter(a => a.name === "evaluation-smoke-comparison");
  if (matches.length !== 1 || matches[0].expired || matches[0].size_in_bytes > 32 << 20) throw new Error("Missing or ambiguous Topic smoke evidence");
  const { data } = await github.rest.actions.downloadArtifact({ ...context.repo, artifact_id: matches[0].id, archive_format: "zip" });
  const zip = Buffer.from(data);
  same(matches[0].digest, "sha256:" + sha256(zip), "Smoke artifact checksum differs");
  const dir = fs.mkdtempSync(path.join(process.env.RUNNER_TEMP, "topic-promotion-"));
  const staged = {};
  try {
    const archive = path.join(dir, "comparison.zip");
    fs.writeFileSync(archive, zip);
    const report = JSON.parse(execFileSync("unzip", ["-p", archive, "comparison.json"], { maxBuffer: 32 << 20 }));
    for (const item of batch.candidates) {
      const { dataset, previous, config } = item;
      same(item.image, await resolve(client, dataset, batch.version), "Dated Topic candidate moved");
      same(previous, await resolve(client, dataset, parentVersion), "Topic predecessor moved");
      const parent = await client.labels(previous.replace(seedRepository, client.image), "linux/amd64");
      const lineage = JSON.parse(parent["io.dense-mem.eval.refresh"]);
      same(release.id, lineage.release.id, "Wrong stable release");
      same(parentVersion, lineage.release.version, "Wrong stable generation");
      same(dataset, parent["io.dense-mem.eval.dataset"], "Wrong predecessor dataset");
      const destination = path.join(dir, dataset);
      fs.mkdirSync(destination);
      const runID = process.env.GITHUB_RUN_ID;
      extractSeed(docker, item.image, destination, "topic-candidate-" + runID + "-" + dataset, runID, { bootable: true });
      const inspected = JSON.parse(docker(["image", "inspect", item.image]))[0];
      same(config, inspected.Id, "Topic config differs");
      const labels = inspected.Config.Labels;
      same(parent[preparationLabel], labels[preparationLabel], "Heading lineage changed");
      const rows = registry.datasets.find(entry => entry.id === dataset).corpus.rows;
      const seed = await verifySeedFiles(destination, dataset, sha256(registryBytes), rows, { bootable: true });
      const headings = verifiedPreparation(labels, seed, "remember.heading.v1").proof;
      const notice = await hashFile(path.join(destination, "NOTICE.md"));
      const topics = topicPreparation(labels, seed, headings, true, notice);
      const parentDir = path.join(dir, "parent-" + dataset);
      extractSeed(docker, previous, parentDir, "topic-parent-" + runID + "-" + dataset, runID, { bootable: true });
      same(await hashFile(path.join(parentDir, "NOTICE.md")), notice, "Topic notice differs from its parent");
      const receipt = JSON.parse(labels[topicLabel]);
      same([previous, batch.checkout, image], [receipt.parent, receipt.worker.revision, receipt.worker.image], "Wrong Topic worker or parent");
      staged[dataset] = { image: item.image, headings, topics };
    }
    checkSmokeReport(report, run, { topics: true, datasets, staged, image, version: batch.version, pr: batch.pr,
      dispatcher: context.actor, checkout_revision: batch.checkout, source_revision: batch.checkout });
    same(main, (await get("/branches/main")).commit.sha, "Main changed during publication");
    const candidates = batch.candidates.map(({ dataset, image, previous, config }) => ({ dataset, image, previous, config, version: batch.version }));
    return { candidates, release };
  } finally {
    fs.rmSync(dir, { recursive: true });
  }
}
