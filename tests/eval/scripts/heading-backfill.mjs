import fs from "node:fs";
import path from "node:path";
import { isDeepStrictEqual } from "node:util";
import { preparationLabel, verifiedPreparation } from "./seed-headings.mjs";
import { extractSeed, hashFile, verifySeedFiles, currentSeedVersion, seedBuildVersion, resolveSeedImage, seedReference } from "../../../.github/scripts/evaluation-seeds.mjs";
import { jobsAcrossAttempts } from "../../../.github/scripts/prerelease-history.cjs";
import { seedGitHubPages } from "../../../.github/scripts/seed-validation.mjs";
import { releaseIdentity } from "../../../.github/scripts/seed-refresh.mjs";
import { docker as localDocker } from "./workflow.mjs";

const repo = "/repos/markhuangai/dense-mem";
const imagePattern = /^ghcr\.io\/markhuangai\/dense-mem-eval-postgres@sha256:[0-9a-f]{64}$/;

export function checkParentRelease(source, release, selected) {
  if (release.tag_name !== selected || release.draft || release.prerelease || !release.published_at || source.baseRelease !== selected) {
    throw new Error("Seed build requires the requested stable parent to be the current publisher release");
  }
  return seedBuildVersion(selected, new Date(release.published_at));
}

// Resolve the complete batch before any provider work. Never recapture latest
// as a predecessor at the end of a long build or on a partial promotion.
export async function pinParents(github, request, source, version, saved, { directory, id, rows, registryHash, docker = localDocker }) {
  const get = async endpoint => (await github.request("GET " + repo + endpoint)).data;
  const release = await get("/releases/latest");
  const dated = checkParentRelease(source, release, request.parentRelease);
  if (version.split("-")[0] <= dated.split("-")[0]) throw new Error("Seed build requires a newer timestamp");
  let batch;
  const parents = {};
  for (const dataset of request.dataset) {
    const image = await resolveSeedImage(seedReference(dataset, dated), {});
    const latest = await resolveSeedImage(seedReference(dataset), {});
    const staged = saved?.staged?.[dataset];
    if (staged && (staged.previous !== image || staged.dataset !== dataset || staged.version !== version ||
        !imagePattern.test(staged.image) || staged.image !== await resolveSeedImage(seedReference(dataset, version), {}))) {
      throw new Error("Seed build staged candidate changed for " + dataset);
    }
    if (!image || (latest !== image && (!staged || latest !== staged.image)) ||
        (saved && saved.heading_parents?.[dataset]?.image !== image) ||
        await currentSeedVersion(github, dataset, image) !== dated) {
      throw new Error("Seed build parent is missing, ambiguous or changed for " + dataset);
    }
    if (!saved && await resolveSeedImage(seedReference(dataset, version), {})) throw new Error("Seed build dated tag already exists");
    docker(["pull", "--quiet", "--platform=linux/amd64", image], { timeout: 20 * 60_000 });
    const labels = JSON.parse(docker(["image", "inspect", image]))[0].Config.Labels;
    const lineage = JSON.parse(labels["io.dense-mem.eval.refresh"]);
    batch ??= lineage;
    const history = JSON.parse(labels["io.dense-mem.eval.history"]);
    if (!isDeepStrictEqual(batch, lineage) || labels["io.dense-mem.eval.dataset"] !== dataset ||
        labels["io.dense-mem.eval.seed-format"] !== "postgres-v2" || !imagePattern.test(batch.parents?.[dataset]?.image) ||
        labels["io.dense-mem.eval.parent"] !== batch.parents[dataset].image || !Number.isSafeInteger(history?.version) ||
        batch.release?.id !== release.id || batch.release?.version !== dated || !Number.isSafeInteger(batch.release?.run)) {
      throw new Error("Seed build parent does not belong to the stable batch for " + dataset);
    }
    const extracted = fs.mkdtempSync(path.join(directory, "parent-"));
    try {
      extractSeed(docker, image, extracted, "seed-parent-" + id + "-" + dataset, id, { bootable: true });
      const seed = await verifySeedFiles(extracted, dataset, registryHash, rows[dataset], { bootable: true });
      if (seed.schema_version !== history.version) throw new Error("Seed build parent schema changed for " + dataset);
      const imported = Object.hasOwn(labels, preparationLabel)
        ? verifiedPreparation(labels, seed, "remember.heading.v1").original_import
        : { source_revision: seed.source_revision, base_release: seed.base_release };
      if (request.topics && (!labels[preparationLabel] || labels["io.dense-mem.eval.topics"] !== undefined)) throw new Error("Expected a heading-only parent");
      parents[dataset] = { ...(request.topics && { heading: labels[preparationLabel] }), image, version: dated, history, imported, notice: await hashFile(path.join(extracted, "NOTICE.md")) };
    } finally {
      fs.rmSync(extracted, { recursive: true });
    }
  }
  const run = await get("/actions/runs/" + batch.release.run);
  const jobs = await jobsAcrossAttempts(attempt => seedGitHubPages(github,
    repo + "/actions/runs/" + run.id + "/attempts/" + attempt + "/jobs", "jobs"), run.run_attempt);
  const identity = releaseIdentity(run, jobs, run.run_attempt);
  if (!isDeepStrictEqual(batch.release, { ...identity, id: release.id, version: dated }) ||
      (await get("/commits/tags/" + request.parentRelease)).sha !== identity.source ||
      (saved && !isDeepStrictEqual(saved.heading_parents, parents))) throw new Error("Seed build stable release provenance changed");
  return parents;
}

export function checkSmokeReport(report, run, build) {
  if (run.path !== ".github/workflows/run-evaluation.yml" || run.event !== "workflow_dispatch" ||
      run.run_attempt !== 1 || run.status !== "completed" || run.conclusion !== "success" ||
      run.head_sha !== build.checkout_revision || run.actor?.login !== build.dispatcher ||
      run.head_repository?.full_name !== "markhuangai/dense-mem" || String(run.id) !== String(report.workflow_run_id) ||
      report.condition !== (build.topics ? "enabled" : "off") || report.scoring_method !== "shared" || report.answer_workers !== 4 ||
      (build.pr && report.requested_image !== "test-" + build.pr) ||
      report.scoring_set !== "smoke-10" || report.smoke !== true || report.full_public_campaign !== false || report.complete !== true ||
      report.source_revision !== build.checkout_revision || report.image !== build.image || report.image_revision !== build.source_revision ||
      report.seed_version !== build.version || report.decision_provider !== (build.topics ? "absent" : "configured") || report.reader_mode !== "single" ||
      report.multi_hop !== true || report.expected_answers !== build.datasets.length * 10 || report.completed_answers !== report.expected_answers ||
      report.datasets?.length !== build.datasets.length) throw new Error("Seed publication requires a successful matching live smoke");
  for (const dataset of build.datasets) {
    const row = report.datasets.find(entry => entry.dataset === dataset);
    const staged = build.staged?.[dataset];
    if (!staged || !imagePattern.test(staged.image) || !row?.complete || row.owned_cleanup !== true ||
        row.expected !== 10 || row.completed !== 10 || row.identity?.scoring_set !== "smoke-10" || row.identity.seed_image !== staged.image ||
        row.identity.condition !== report.condition || row.identity.decision_provider !== report.decision_provider ||
        row.identity.run_id !== `${run.id}-${dataset}-${report.condition}` || row.identity.reader_mode !== "single" ||
        row.identity.smoke !== true || row.identity.multi_hop !== true || row.server_settings?.multi_hop !== true ||
        (build.topics && (!staged.topics || !isDeepStrictEqual(row.prepared_topics, staged.topics) ||
          row.server_settings?.decision_route !== "absent" || row.server_settings.recall_reranking !== false ||
          row.server_settings.decision_configured !== false ||
          row.server_usage?.recall_reranking?.attempts || row.server_usage?.recall_evidence_assessment?.attempts)) ||
        !isDeepStrictEqual(row.headings, staged.headings) || !/^[a-f0-9]{64}$/.test(row.headings?.digest)) {
      throw new Error("Seed publication smoke differs from staged " + dataset);
    }
  }
}

export async function verifySmoke(github, command, directory, build, id) {
  const { data: run } = await github.request("GET " + repo + "/actions/runs/" + id);
  if (String(run.id) !== id || run.head_sha !== build.checkout_revision || run.conclusion !== "success") throw new Error("Seed publication smoke run is missing or unsuccessful");
  const folder = fs.mkdtempSync(path.join(directory, "smoke-"));
  command("gh", ["run", "download", id, "--repo", "markhuangai/dense-mem", "--name", "evaluation-smoke-comparison", "--dir", folder]);
  const report = JSON.parse(fs.readFileSync(path.join(folder, "comparison.json"), "utf8"));
  checkSmokeReport(report, run, build);
}
