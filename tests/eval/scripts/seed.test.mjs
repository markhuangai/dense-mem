import { sha256 } from "../../../.github/scripts/evaluation-policy.mjs";
import { hotpotPilot, pilotProof } from "./hotpotqa-pilot.mjs";
import pilot from "../../../internal/evalharness/hotpotqa_pilot.json" with { type: "json" };
import { topicContinuation, topicLabels, topicPreparation, topicLabel } from "./seed-topics.mjs";
import { authorizeTopicParent, dispatchRequest, freezeBatch, promoteAliases } from "../../../.github/scripts/seed-refresh.mjs";
import { preparationLabel, preparationLabels, verifiedPreparation } from "./seed-headings.mjs";
import { checkParentRelease } from "./heading-backfill.mjs";
import { refreshLabels } from "./refresh-seeds.mjs";
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { spawnSync } from "node:child_process";
import test from "node:test";
import imagePolicy from "../../../.github/scripts/image-release-policy.cjs";
import { RegistryClient } from "../../../.github/scripts/oci-registry-client.cjs";
import { seedGitHubPages } from "../../../.github/scripts/seed-validation.mjs";
import { seedRepository, requireLocalVersion, seedBuildRequest, seedReference, seedBuildVersion, seedMetadata, seedVerificationReason, verifySeedFiles, sealSeed, hashFile, resolveSeedBuildSource, requireSeedBuildValidation, remainingSeedRestoreEntries, resolveSeedImage, publishSeed } from "../../../.github/scripts/evaluation-seeds.mjs";
import { bootstrapMigration, location, runBinary, setup, topicGenerationSettings, topicLogOptions } from "./workflow.mjs";
import { preparePrivateTopicDataset, checkpointAdvice, saveTopicStage, verifyStagedDataset, hasPendingCheckpoint, prepareTopicBatch, findPromotionRun, promotionReceipt, recordDispatch, promotionDispatch, checkPublicationRun, localSeedRequest, localSeedSource, lockSeedBuild, savedSeedRequest, verifiedSeedExport } from "./local-seeds.mjs";
import { readWorkflow, workflowJob } from "../../uat/workflow_helpers.mjs";

const registry = JSON.parse(fs.readFileSync(new URL("../datasets.json", import.meta.url)));
const registryHash = "a".repeat(64);

test("the experimental HotpotQA pin admits only the two manual quick-100 settings", () => {
  const env = {
    GITHUB_ACTIONS: "true", RUNNER_ENVIRONMENT: "github-hosted", GITHUB_RUN_ATTEMPT: "1", GITHUB_RUN_ID: "42",
    GITHUB_SHA: "a".repeat(40), GITHUB_EVENT_NAME: "workflow_dispatch", GITHUB_REPOSITORY: "markhuangai/dense-mem",
    GITHUB_REF: "refs/heads/eval/hotpotqa-quick100-pilot", EVAL_SOURCE_REVISION: "a".repeat(40),
    EVAL_MODE: "live", EVAL_PHASE: "answers", EVAL_SCORING_SET: "quick-100", EVAL_READER_MODE: "single",
    EVAL_MULTI_HOP: "true", EVAL_DECISION_PROVIDER: "absent", EVAL_ANSWER_WORKERS: "4", EVAL_HEADING_POLICY: "remember.heading.v1",
    EVAL_IMAGE: pilot.application, EVAL_IMAGE_REVISION: pilot.application_revision, EVAL_SEED_VERSION: pilot.tag,
    EVAL_DATASET_SELECTION: JSON.stringify({ hotpotqa: true, musique: false, "2wikimultihopqa": false, nq_rear: false, popqa: false }),
  };
  for (const EVAL_TOPICS_ENABLED of ["true", "false"]) {
    const job = { ...env, EVAL_TOPICS_ENABLED };
    assert.deepEqual(hotpotPilot(job, registry), { reference: seedRepository + ":" + pilot.tag, image: pilot.seed_image });
    assert.equal(hotpotPilot({ ...job, EVAL_SEED_VERSION: "latest" }, registry), undefined);
    for (const [key, value] of Object.entries({
      GITHUB_ACTIONS: "false", GITHUB_RUN_ATTEMPT: "2", GITHUB_REF: "refs/heads/main", GITHUB_EVENT_NAME: "pull_request",
      EVAL_MODE: "fixtures", EVAL_SCORING_SET: "smoke-10", EVAL_PHASE: "retrieval", EVAL_MULTI_HOP: "false",
      EVAL_READER_MODE: "single+multiple", EVAL_DECISION_PROVIDER: "configured", EVAL_ANSWER_WORKERS: "5",
      EVAL_IMAGE: "other", EVAL_IMAGE_REVISION: "c".repeat(40), EVAL_DATASET_SELECTION: '{"hotpotqa":true,"popqa":true}',
    })) assert.throws(() => hotpotPilot({ ...job, [key]: value }, registry));
  }
});

test("pilot proof is unique to the frozen snapshot and cannot certify an ordinary seed", () => {
  const b = pilot.binding;
  const seed = { dataset: b.dataset, source_revision: b.source_revision, registry_sha256: b.registry_sha256, dump_sha256: b.dump_sha256 };
  const proof = (image = pilot.seed_image, metadata = seed, receipt = b, heading = b.heading_sha256, notice = b.proof.notice_sha256) =>
    pilotProof(image, metadata, receipt, heading, notice);
  assert.deepEqual(proof(), b.proof);
  assert.throws(() => proof(b.parent));
  for (const field of Object.keys(seed)) assert.throws(() => proof(undefined, { ...seed, [field]: "changed" }));
  for (const field of Object.keys(b.proof)) {
    assert.throws(() => proof(undefined, seed, { ...b, proof: { ...b.proof, [field]: "changed" } }));
  }
  assert.throws(() => proof(undefined, seed, b, "changed"));
  assert.throws(() => proof(undefined, seed, b, b.heading_sha256, "changed"));
  assert.throws(() => seedReference("hotpotqa", pilot.tag));
  const labels = { [topicLabel]: JSON.stringify(b), [preparationLabel]: "{}" };
  for (const enabled of [true, false]) {
    assert.throws(() => topicPreparation(labels, seed, {}, enabled, b.proof.notice_sha256), /inconsistent/);
  }
});

test("seed preparation selects complete registered packs and validates worker capacity", () => {
  assert.deepEqual(seedBuildRequest(registry, "all", 20), { dataset: registry.datasets.map((row) => row.id), workers: 20 });
  for (const dataset of registry.datasets) assert.deepEqual(seedBuildRequest(registry, dataset.id, 30), { dataset: [dataset.id], workers: 30 });
  for (const workers of [0, -1, 101, 1.5, "20\n", "invalid"]) assert.throws(() => seedBuildRequest(registry, "all", workers));
  for (const dataset of ["fixtures", "replay", "qasper", "hotpotqa:subset", "bootstrap"]) assert.throws(() => seedBuildRequest(registry, dataset, 20));
});

test("seed tags use UTC timestamps and main release names without a separate version counter", () => {
  const selected = seedBuildVersion("v2.8.1-rc.5", new Date("2026-11-16T15:00:01.234Z"));
  assert.equal(selected, "20261116T150001234Z-v2.8.1-rc.5");
  assert.equal(seedReference("hotpotqa", selected), `ghcr.io/markhuangai/dense-mem-eval-postgres:hotpotqa-${selected}`);
  assert.equal(seedReference("musique"), "ghcr.io/markhuangai/dense-mem-eval-postgres:musique-latest");
  for (const value of ["v1", "main", "v2.8.1-rc.5\n", "pr777"]) assert.throws(() => seedBuildVersion(value));
  for (const value of ["latest\n", "other:tag", "https://example.test", "20261116-v1"]) assert.throws(() => seedReference("hotpotqa", value));
});

test("seed registry resolves image manifests and published indexes without treating indexes as missing", async (t) => {
  const reference = seedReference("bootstrap", seedBuildVersion("v2.8.1-rc.5", new Date("2026-11-17T04:26:41.183Z")));
  let mediaType, status = 200, hash = `sha256:${"a".repeat(64)}`;
  t.mock.method(globalThis, "fetch", async (url, options) => {
    if (new URL(url).pathname === "/token") return Response.json({ token: "registry-test-token" });
    assert.equal(options.method, "HEAD");
    if (!options.headers.Accept.split(/,\s*/).includes(mediaType)) return new Response(null, { status: 404 });
    return new Response(null, { status, headers: { "Content-Type": mediaType, "Docker-Content-Digest": hash } });
  });
  for (mediaType of ["application/vnd.oci.image.index.v1+json", "application/vnd.docker.distribution.manifest.list.v2+json", "application/vnd.oci.image.manifest.v1+json", "application/vnd.docker.distribution.manifest.v2+json"]) {
    assert.equal(await resolveSeedImage(reference, {}), `ghcr.io/markhuangai/dense-mem-eval-postgres@${hash}`);
  }
  status = 404;
  assert.equal(await resolveSeedImage(reference, {}), null);
  status = 403;
  await assert.rejects(resolveSeedImage(reference, {}), /could not be resolved/);
  status = 200; hash = "invalid";
  await assert.rejects(resolveSeedImage(reference, {}), /could not be resolved/);
});

test("seed publication protects dated tags and verifies each push and alias digest", async (t) => {
  const selected = seedBuildVersion("v2.8.1-rc.5", new Date("2026-11-17T04:26:41.183Z"));
  const dated = seedReference("bootstrap", selected);
  const latest = seedReference("bootstrap");
  const digest = `sha256:${"a".repeat(64)}`;
  const collision = ["resolve:dated"];
  const validationAfterBuild = [...collision, "build", "validate"];
  const validationBeforeAlias = [...validationAfterBuild, "push:dated", "resolve:dated", "resolve:latest", "tag:latest", "validate"];
  const published = [...validationBeforeAlias, "push:latest", "resolve:latest"];
  for (const scenario of [
    { name: "existing dated tag", existing: true, error: /already exists/, expected: collision },
    { name: "validation changes during build", rejectGate: 1, error: /stale validation/, expected: validationAfterBuild },
    { name: "validation changes after dated publication", rejectGate: 2, error: /stale validation/, expected: validationBeforeAlias },
    { name: "alias digest differs", aliasDigest: `sha256:${"b".repeat(64)}`, error: /latest alias differs/, expected: published },
    { name: "both tags resolve to the verified digest", expected: published },
  ]) {
    await t.test(scenario.name, async (t) => {
      const directory = fs.mkdtempSync(path.join(os.tmpdir(), "seed-publish-"));
      t.after(() => fs.rmSync(directory, { recursive: true }));
      for (const file of ["database.dump", "seed.json", "mapping.json", "NOTICE.md"]) fs.writeFileSync(path.join(directory, file), "{}");
      const events = [];
      const manifests = new Map(scenario.existing ? [[dated, digest]] : []);
      const label = (ref) => ref === dated ? "dated" : "latest";
      t.mock.method(globalThis, "fetch", async (url, options) => {
        const route = new URL(url).pathname;
        if (route === "/token") return Response.json({ token: "registry-test-token" });
        assert.equal(options.method, "HEAD");
        const ref = [dated, latest].find((item) => route.endsWith("/manifests/" + item.split(":").at(-1)));
        assert(ref, "only the tested dataset tags may be resolved");
        events.push("resolve:" + label(ref));
        const hash = manifests.get(ref);
        return hash ? new Response(null, { headers: { "Docker-Content-Digest": hash } }) : new Response(null, { status: 404 });
      });
      const docker = (args) => {
        if (args[0] === "build") { events.push("build"); return; }
        const ref = args.at(-1);
        assert([dated, latest].includes(ref));
        events.push(args[0] + ":" + label(ref));
        if (args[0] === "push") manifests.set(ref, ref === latest ? (scenario.aliasDigest || digest) : digest);
      };
      let gateCalls = 0;
      const validate = async () => {
        events.push("validate");
        if (++gateCalls === scenario.rejectGate) throw new Error("stale validation");
      };
      const result = publishSeed(docker, directory, "bootstrap", selected, {}, validate, undefined, { publisherDirectory: path.join(directory, "locks") });
      if (scenario.error) await assert.rejects(result, scenario.error);
      else assert.equal(await result, dated.split(":")[0] + "@" + digest);
      assert.deepEqual(events, scenario.expected);
    });
  }
});

test("local seed arguments default to every dataset with twenty workers", () => {
  const all = registry.datasets.map(({ id }) => id);
  assert.deepEqual(localSeedRequest([], registry), { pr: undefined, dataset: all, workers: 20, skipAISecurityReview: false });
  assert.deepEqual(localSeedRequest(["--pr", "777"], registry), { pr: 777, dataset: all, workers: 20, skipAISecurityReview: false });
  assert.deepEqual(localSeedRequest(["--pr", "777", "--dataset", "hotpotqa", "--workers", "40", "--skip-ai-security-check"], registry), { pr: 777, dataset: ["hotpotqa"], workers: 40, skipAISecurityReview: true });
  for (const args of [["--pr", "0"], ["--pr", "1.5"], ["--pr", "9007199254740992"], ["--workers", "0"], ["--workers", "101"], ["--dataset", "fixtures"], ["--mode", "live"]]) {
    assert.throws(() => localSeedRequest(args, registry));
  }
});

test("resume restores the original seed build settings and locks its local directory", (t) => {
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), "seed-build-lock-"));
  t.after(() => fs.rmSync(directory, { recursive: true }));
  const id = `local-${"a".repeat(32)}`;
  const registryHash = "b".repeat(64);
  const version = seedBuildVersion("v2.8.1-rc.5");
  const receipt = { resume_version: 1, build_id: id, registry_sha256: registryHash, pr: 777, version: version,
    workers: 20, datasets: ["hotpotqa"], skip_ai_security_review: true };
  assert.deepEqual(localSeedRequest(["--resume", id], registry), { resume: id });
  for (const args of [["--resume", "../seed"], ["--resume", id, "--workers", "5"], ["--resume", id, "--dataset", "musique"]]) {
    assert.throws(() => localSeedRequest(args, registry), /saved local build ID/);
  }
  assert.deepEqual(savedSeedRequest(receipt, id, registry, registryHash), {
    pr: 777, dataset: ["hotpotqa"], workers: 20, skipAISecurityReview: true,
  });
  assert.throws(() => savedSeedRequest({ ...receipt, variant: "ontology-on" }, id, registry, registryHash), /retired ontology preparation/);
  assert.throws(() => savedSeedRequest(receipt, id, registry, "c".repeat(64)), /incompatible/);
  assert.throws(() => savedSeedRequest({ ...receipt, datasets: ["hotpotqa", "musique"] }, id, registry, registryHash), /selection is invalid/);
  const unlock = lockSeedBuild(directory);
  try { assert.throws(() => lockSeedBuild(directory), /already running/); }
  finally { unlock(); }
  lockSeedBuild(directory)();

  const paths = { directory, checkpointFile: path.join(directory, "import-checkpoint.json"), dataset: "hotpotqa", seedBuildID: id };
  fs.writeFileSync(paths.checkpointFile, '{"operation":"backfill-headings"}');
  assert.ok(checkpointAdvice(paths).includes(`--resume ${id}`));
  fs.writeFileSync(paths.checkpointFile, '{"operation":"prepare-topics"}');
  assert.match(checkpointAdvice(paths), /hotpotqa.*receipt is missing/);
  assert.doesNotMatch(checkpointAdvice(paths), /--resume/);
  fs.writeFileSync(path.join(directory, "topic-capture.json"), "{}");
  assert.match(checkpointAdvice(paths), /must pass capture verification.*terminal failures/);
});

test("seed publication resume checks the verified image identity before updating latest", async (t) => {
  const version = seedBuildVersion("v2.8.1-rc.5");
  const repository = seedReference("bootstrap").split(":")[0];
  const pinned = `${repository}@sha256:${"a".repeat(64)}`;
  const previous = `${repository}@sha256:${"b".repeat(64)}`;
  const bootableImage = `sha256:${"d".repeat(64)}`;
  for (const scenario of [
    { name: "dated push succeeded and latest still points to the prior image", alias: previous, push: true },
    { name: "both pushes already succeeded", alias: pinned, push: false },
    { name: "dated image conflict", alias: previous, changed: true, error: /differs from the verified local image/ },
    { name: "older build verified after a newer alias already existed", alias: previous, later: true, error: /newer or equal generation/ },
    { name: "latest generation metadata is ambiguous", alias: previous, ambiguous: true, error: /ambiguous dated generation/ },
    { name: "a newer alias appeared", alias: `${repository}@sha256:${"c".repeat(64)}`, error: /alias changed/ },
    { name: "first bootstrap dated tag exists before its alias", dataset: "bootstrap", alias: null, push: true },
  ]) {
    await t.test(scenario.name, async (t) => {
      const dataset = scenario.dataset ?? "hotpotqa", bootstrap = dataset === "bootstrap";
      const dated = seedReference(dataset, version), latest = seedReference(dataset);
      const previousLatest = bootstrap ? null : previous;
      const files = ["database.dump", "seed.json", "NOTICE.md", ...(bootstrap ? [] : ["mapping.json"])];
      const runID = `local-${"a".repeat(32)}-${dataset}`;
      const directory = fs.mkdtempSync(path.join(os.tmpdir(), "seed-publish-resume-"));
      t.after(() => fs.rmSync(directory, { recursive: true }));
      for (const file of files) fs.writeFileSync(path.join(directory, file), "{}");
      let currentAlias = scenario.alias, gated = false;
      const mutations = [];
      t.mock.method(globalThis, "fetch", async (url) => {
        const route = new URL(url).pathname;
        if (route === "/token") return Response.json({ token: "registry-test-token" });
        const image = route.endsWith(dated.split(":").at(-1)) ? pinned : currentAlias;
        return image ? new Response(null, { headers: { "Docker-Content-Digest": image.split("@")[1] } }) : new Response(null, { status: 404 });
      });
      const docker = (args) => {
        switch (args[0]) {
          case "image":
            assert.equal(args.at(-1), pinned);
            return JSON.stringify([{ Id: scenario.changed ? `sha256:${"e".repeat(64)}` : bootableImage, Os: "linux", Architecture: "amd64", Config: { Labels: { "io.dense-mem.eval.seed-format": "postgres-v2" } } }]);
          case "create": assert.ok(args.includes(pinned)); return;
          case "container": return JSON.stringify([{ Id: "owned", Config: { Labels: { "io.dense-mem.eval.run": runID } } }]);
          case "cp":
            for (const file of files) fs.copyFileSync(path.join(directory, file), path.join(args.at(-1), file));
            return;
          case "tag": mutations.push(args); return;
          case "push": assert(gated); mutations.push(args); currentAlias = pinned; return;
          default: assert.fail(`unexpected Docker operation ${args[0]}`);
        }
      };
      const prior = seedBuildVersion("v2.8.1", new Date(scenario.later ? "2099-01-01" : "2025-01-01"));
      const tags = [dataset + "-latest", dataset + "-" + prior];
      if (scenario.ambiguous) tags.push(dataset + "-" + version);
      const github = { request: async () => ({ data: [{ name: previous.split("@")[1], metadata: { container: { tags } } }] }) };
      const result = publishSeed(docker, directory, dataset, version, {}, async () => { gated = true; }, { runID, previousLatest, bootableImage }, {
        github, publisherDirectory: path.join(directory, "locks"),
        promote: async candidate => {
          assert.ok(gated);
          assert.deepEqual(candidate, { dataset, version, previous: previousLatest, image: pinned, config: bootableImage });
          currentAlias = candidate.image;
        },
      });
      if (scenario.error) await assert.rejects(result, scenario.error);
      else assert.equal(await result, pinned);
      assert.deepEqual(mutations, bootstrap && scenario.push ? [["tag", pinned, latest], ["push", "--quiet", latest]] : []);
    });
  }
});

test("only fresh logical bootstraps in the v2 upgrade range use the pinned v2.9.9 installer", () => {
  const state = { runID: "local-test", network: "isolated" };
  const stage = (schema_version, checkpoint = null, dataset = "bootstrap") =>
    bootstrapMigration({ dataset, schema_version }, checkpoint, state, "postgres.env");
  const migration = stage(20261114010000); // published bootstrap
  assert.deepEqual(migration.slice(-3), [
    "ghcr.io/markhuangai/dense-mem@sha256:4b7f78b3907edba340b86f0e9580049dac0462dafa6f006dbd2cfb5695c7497f",
    "/app/server", "private-memory-migrate"]);
  assert.deepEqual(stage(20261110010000), migration);
  assert.equal(stage(20261114010000, { volume: "resumed" }), null);
  assert.equal(stage(20261114010000, null, "popqa"), null);
  for (const version of [20261108010000, 20261223120001, 20261226010001]) assert.equal(stage(version), null);
});

test("bootstrap export resume reuses only a verified, intact dump", async (t) => {
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), "bootstrap-export-resume-"));
  t.after(() => fs.rmSync(directory, { recursive: true }));
  const paths = { directory, dataset: "bootstrap" };
  const build = { version: seedBuildVersion("v2.8.1-rc.5"), registry_sha256: registryHash };
  let failedExport;
  await assert.rejects(verifiedSeedExport(paths, build, async (exportDirectory) => {
    failedExport = exportDirectory;
    fs.writeFileSync(path.join(exportDirectory, "database.dump"), "incomplete export", { flag: "wx" });
    throw new Error("restore verification did not complete");
  }), /restore verification did not complete/);
  const prepared = await verifiedSeedExport(paths, build, async (exportDirectory) => {
    assert.notEqual(exportDirectory, failedExport);
    fs.writeFileSync(path.join(exportDirectory, "database.dump"), "verified synthetic bootstrap", { flag: "wx" });
    fs.writeFileSync(path.join(exportDirectory, "seed.json"), JSON.stringify({
      version: 1, dataset: "bootstrap", registry_sha256: registryHash, base_release: "v2.8.1-rc.5",
      source_revision: "a".repeat(40), postgres_image: "pgvector/pgvector:0.8.2-pg18-trixie", embedding_model: "text-embedding-3-small",
      embedding_dimensions: 1536, schema_version: 20261114010000, corpus_rows: 0,
      scope: { team_id: "11111111-1111-4111-8111-111111111111", credential_id: "22222222-2222-4222-8222-222222222222",
        owner_id: "22222222-2222-4222-8222-222222222222", space_id: "33333333-3333-4333-8333-333333333333", generation: 1 },
    }));
    return { seed: await sealSeed(exportDirectory) };
  });
  const prepareAgain = () => assert.fail("verified bootstrap must be reused");
  assert.equal(prepared.previousLatest, null);
  assert.deepEqual(await verifiedSeedExport(paths, build, prepareAgain), { ...prepared, reused: true });
  fs.appendFileSync(path.join(prepared.directory, "database.dump"), "changed");
  await assert.rejects(verifiedSeedExport(paths, build, prepareAgain), /checksum or size/);
});

test("public seed preparation and scored runs have separate runtime entry points", async () => {
  const hosted = { GITHUB_ACTIONS: "true", RUNNER_ENVIRONMENT: "github-hosted", GITHUB_RUN_ID: "42", GITHUB_RUN_ATTEMPT: "1", EVAL_MODE: "live", EVAL_DATASET: "hotpotqa", RUNNER_TEMP: "/tmp" };
  const result = spawnSync(process.execPath, ["tests/eval/scripts/local-seeds.mjs"], { env: { ...process.env, ...hosted }, encoding: "utf8", timeout: 10_000 });
  assert.equal(result.status, 1);
  assert.match(result.stderr, /requires a local Linux amd64 Docker host/);
  assert.equal(fs.existsSync(".github/workflows/build-evaluation-seeds.yml"), false);
  for (const operation of ["prepare", "bootstrap", "verify-seed"]) {
    await assert.rejects(setup(hosted, { operation }), /only scoring and synthetic fixture preparation/);
  }
  const local = { EVAL_MODE: "live", EVAL_DATASET: "hotpotqa", EVAL_LOCAL_SEED_ID: `local-${"a".repeat(32)}`, EVAL_LOCAL_SEED_ROOT: "/tmp" };
  assert.equal(location(local).runID, `local-${"a".repeat(32)}-hotpotqa`);
  await assert.rejects(setup(local), /only public seed preparation and restore verification/);
  await assert.rejects(setup({ ...local, GITHUB_ACTIONS: "true" }, { operation: "prepare" }), /Invalid local seed runtime identity/);
});

function seedGitHubFixture({ legacyPreviewReceipt = false } = {}) {
  const repository = "markhuangai/dense-mem", source = "b".repeat(40), main = "c".repeat(40);
  const target = `https://github.com/${repository}/actions/runs/100`;
  const digest = `sha256:${"a".repeat(64)}`;
  const pull = { number: 42, state: "open", draft: false, base: { ref: "main", sha: main }, user: { login: "Z-M-Huang" }, head: { sha: source, repo: { full_name: repository } } };
  const status = (id, context) => ({ id, context, state: "success", creator: { login: "github-actions[bot]" }, target_url: target });
  const statuses = [
    { ...status(2, "PR test image policy"), description: "Published test-42 (run 100, attempt 1)." },
    status(3, "Production image E2E"),
    status(4, "Repository CI"),
  ];
  const latest = { id: 100, head_sha: source, run_attempt: 2, event: "pull_request_target", path: ".github/workflows/pr-test-image.yml", display_title: "PR test image: PR #42", status: "completed", conclusion: "success" };
  const published = { ...latest, run_attempt: 1, conclusion: "failure" };
  const jobs = { jobs: [{ id: 1000, name: "Publish trusted preview", status: "completed", conclusion: "success", run_attempt: 1 }] };
  const previewRepo = legacyPreviewReceipt ? `ghcr.io/${repository}` : `ghcr.io/${repository}-preview`;
  const receipt = { version: 1, pr_number: 42, source_sha: source, image: `${previewRepo}:test-42@${digest}`, run_id: "100", run_attempt: "1", trusted_revision: main };
  const comments = [{ user: { login: "github-actions[bot]" }, body: imagePolicy.formatPreviewReceipt(receipt, target) }];
  const checks = { check_runs: ["CodeQL", "CodeQL analysis"].map((name, id) => ({ id, name, head_sha: source, status: "completed", conclusion: "success", app: { slug: name === "CodeQL" ? "github-advanced-security" : "github-actions" } })) };
  const permission = { permission: "admin" };
  const mainCI = { id: 300, run_attempt: 1, head_sha: main, path: ".github/workflows/ci-push.yml", event: "push", status: "completed", conclusion: "success" };
  const routes = new Map([
    ["user", pull.user],
    ["collaborators/Z-M-Huang/permission", permission],
    ["branches/main", { commit: { sha: main } }],
    ["pulls/42", pull],
    ["releases", [{ tag_name: "v2.8.1-rc.5", draft: false }]],
    ["git/ref/tags/v2.8.1-rc.5", { object: { type: "commit", sha: main } }],
    [`compare/${main}...${main}`, { status: "identical" }],
    [`commits/${main}/pulls`, [pull]],
    [`commits/${source}/statuses`, statuses],
    [`commits/${source}/check-runs`, checks],
    ["actions/runs/100", latest],
    ["actions/runs/100/attempts/1", published],
    ["actions/runs/100/attempts/1/jobs", jobs],
    ["actions/runs/100/attempts/2/jobs", { jobs: [] }],
    ["issues/42/comments", comments],
    ["actions/workflows/ci-push.yml/runs", { workflow_runs: [mainCI] }],
    ["actions/runs/300/attempts/1/jobs", { jobs: [] }],
  ]);
  const github = { request: async (route, { page, per_page } = {}) => {
    const endpoint = route.replace(new RegExp(`^GET /(?:repos/${repository}/)?`), "");
    assert.ok(routes.has(endpoint), `Unexpected API route ${route}`);
    const data = routes.get(endpoint);
    if (endpoint.endsWith("/jobs")) {
      assert.equal(per_page, 25);
      const start = (page - 1) * per_page;
      return { data: { total_count: data.jobs.length, jobs: data.jobs.slice(start, start + per_page) } };
    }
    if (page !== undefined) assert.equal(per_page, 100);
    return { data };
  } };
  return { github, routes, repository, source, main, digest, pull, statuses, latest, published, checks, permission, mainCI, jobs };
}

function withoutCI(f) {
  for (const key of f.routes.keys()) {
    if (/^(actions|commits)\//.test(key)) f.routes.delete(key);
  }
  return f;
}

function workerRegistry(t) {
  const worker = { digest: "sha256:" + "a".repeat(64), run: "100", attempt: "1", reads: [] };
  t.mock.method(RegistryClient.prototype, "head", async function (tag) {
    assert.ok(tag.startsWith(this.image + ":"));
    worker.reads.push(tag);
    return worker.digest;
  });
  t.mock.method(RegistryClient.prototype, "labels", async function (image, platform) {
    assert.equal(image, this.image + "@" + worker.digest);
    assert.equal(platform, "linux/amd64");
    return { "io.dense-mem.preview.run-id": worker.run, "io.dense-mem.preview.run-attempt": worker.attempt };
  });
  return worker;
}

test("local preparation and resume pin the PR worker without reading CI results", async (t) => {
  const worker = workerRegistry(t);
  for (const legacyPreviewReceipt of [false, true]) {
    const f = withoutCI(seedGitHubFixture({ legacyPreviewReceipt }));
    const select = expected => localSeedSource(f.github, 42, f.source, expected);
    const chosen = await select();
    const repo = f.repository + (legacyPreviewReceipt ? "" : "-preview");
    assert.equal(worker.reads.at(-1), `ghcr.io/${repo}:test-42`);
    assert.equal(chosen.image, `ghcr.io/${repo}@${f.digest}`);
    assert.equal(chosen.sourceRevision, f.source);
    assert.equal(chosen.preview.trusted_revision, f.main);
    assert.deepEqual(await select(JSON.parse(JSON.stringify(chosen))), chosen);
    const comments = f.routes.get("issues/42/comments");
    const [original] = comments;
    comments.push(original);
    await assert.rejects(select(), /ambiguous/);
    comments.pop();
    const changed = { ...chosen.preview, image: chosen.preview.image.replace(f.digest, "sha256:" + "e".repeat(64)) };
    comments[0] = { ...original, body: imagePolicy.formatPreviewReceipt(changed, `https://github.com/${f.repository}/actions/runs/100`) };
    await assert.rejects(select(chosen), /preview receipt/);
    comments.push(original);
    await assert.rejects(select(), /ambiguous/);
    comments.pop();
    comments[0] = { ...original, user: { login: "untrusted" } };
    await assert.rejects(select(), /preview receipt/);
    comments.length = 0;
    await assert.rejects(select(), /preview receipt/);
  }
});

test("Topic worker identity follows the stable parent across new prereleases", async t => {
  workerRegistry(t);
  const f = seedGitHubFixture();
  const tag = "v2.9.9";
  const stable = { tag_name: tag, published_at: "2026-12-01T00:00:00Z" };
  const release = "e".repeat(40);
  f.routes.set("releases/latest", stable);
  f.routes.set("releases", [stable]);
  f.routes.set("git/ref/tags/" + tag, { object: { type: "commit", sha: release } });
  f.routes.set(`compare/${release}...${f.main}`, { status: "ahead" });
  const select = expected => localSeedSource(f.github, 42, f.source, expected, tag);
  const pinned = await select();
  assert.equal(pinned.releaseRevision, release);
  f.routes.get("releases").unshift({ tag_name: "v2.9.10-rc.18", prerelease: true });
  f.routes.set("git/ref/tags/v2.9.10-rc.18", { object: { type: "commit", sha: f.main } });
  assert.deepEqual(await select(pinned), pinned);
  assert.equal((await resolveSeedBuildSource(f.github, 42, f.source, undefined, tag)).baseRelease, tag);
  // Only the initial local pilot may overlap validation of the same
  // published preview. Pending work cannot authorize staging or siblings.
  const pilot = () => resolveSeedBuildSource(f.github, 42, f.source, undefined, tag, { freshPilot: true });
  const latest = { ...f.latest };
  Object.assign(f.latest, { status: "in_progress", run_attempt: 1, conclusion: null });
  f.statuses[1].state = "pending";
  assert.equal((await pilot()).image, pinned.image);
  await assert.rejects(resolveSeedBuildSource(f.github, 42, f.source, undefined, tag), /passing current-head/);
  await assert.rejects(resolveSeedBuildSource(f.github, 42, f.source, "publisher", tag, { freshPilot: true }), /local Topic PR/);
  f.jobs.jobs.push({ id: 1001, conclusion: "failure" });
  await assert.rejects(pilot(), /job failed/);
  f.jobs.jobs.pop();
  f.checks.check_runs[0].conclusion = "failure";
  await assert.rejects(pilot(), /CodeQL/);
  f.checks.check_runs[0].conclusion = "success";
  f.statuses[1].state = "success";
  Object.assign(f.latest, latest);
  const heading = await localSeedSource(f.github, 42, f.source);
  assert.throws(() => checkParentRelease(heading, stable, tag), /current publisher release/);
  const started = [], uploads = [];
  await assert.rejects(prepareTopicBatch(registry.datasets.map(row => row.id), async dataset => {
    started.push(dataset);
    f.routes.get("git/ref/tags/" + tag).object.sha = f.main;
  }, new AbortController().signal, () => select(pinned), dataset => uploads.push(dataset)), /source or worker changed/);
  assert.deepEqual(started, ["hotpotqa"]);
  assert.deepEqual(uploads, []);
  await assert.rejects(select(pinned), /source or worker changed/);
  f.routes.set("releases/latest", { ...stable, tag_name: "v2.9.10" });
  await assert.rejects(select(pinned), /superseded/);
});

test("repeated preview publications use the live digest and producer without changing a saved worker", async (t) => {
  const worker = workerRegistry(t);
  const f = withoutCI(seedGitHubFixture());
  const select = expected => localSeedSource(f.github, 42, f.source, expected);
  const original = await select();
  const comments = f.routes.get("issues/42/comments");
  const republish = (run, attempt, digest) => {
    const receipt = { ...original.preview, run_id: run, run_attempt: attempt, image: original.preview.image.replace(f.digest, digest) };
    comments.push({ user: comments[0].user, body: imagePolicy.formatPreviewReceipt(receipt, `https://github.com/${f.repository}/actions/runs/${run}`) });
    Object.assign(worker, { run, attempt, digest });
    return receipt;
  };
  const retry = republish("100", "2", "sha256:" + "e".repeat(64));
  assert.deepEqual((await select()).preview, retry);
  await assert.rejects(select(original), /source or worker changed/);
  const latest = republish("101", "1", "sha256:" + "f".repeat(64));
  comments.reverse();
  const saved = await select();
  assert.deepEqual(saved.preview, latest);
  assert.deepEqual(await select(saved), saved);
  worker.attempt = "2";
  await assert.rejects(select(), /preview receipt/);
  worker.attempt = "1";
  worker.run = "102";
  await assert.rejects(select(), /preview receipt/);
});

test("local preparation still rejects changes to ownership, checkout or trusted base", async (t) => {
  workerRegistry(t);
  const f = withoutCI(seedGitHubFixture());
  const select = () => localSeedSource(f.github, 42, f.source);
  await assert.rejects(localSeedSource(f.github, 42, f.main), /own current open/);
  f.permission.permission = "write";
  await assert.rejects(select(), /repository admin/);
  f.permission.permission = "admin";
  for (const change of [{ state: "closed" }, { draft: true }, { user: { login: "another" } },
    { head: { sha: f.source, repo: { full_name: "another/fork" } } }]) {
    f.routes.set("pulls/42", { ...f.pull, ...change });
    await assert.rejects(select(), /own current open/);
  }
  f.routes.set("pulls/42", f.pull);
  f.pull.base.sha = "d".repeat(40);
  await assert.rejects(select(), /current main/);
  f.routes.get("branches/main").commit.sha = f.pull.base.sha;
  f.routes.set(`compare/${f.main}...${f.pull.base.sha}`, { status: "ahead" });
  await assert.rejects(select(), /preview receipt/);
});

test("local main preparation pins the reachable release without PR or CI lookups", async (t) => {
  const worker = workerRegistry(t);
  const f = withoutCI(seedGitHubFixture());
  f.routes.delete("pulls/42");
  f.routes.delete("issues/42/comments");
  const select = expected => localSeedSource(f.github, undefined, f.main, expected);
  const chosen = await select();
  assert.equal(worker.reads.at(-1), `ghcr.io/${f.repository}:v2.8.1-rc.5`);
  assert.equal(chosen.image, `ghcr.io/${f.repository}@${worker.digest}`);
  assert.equal(chosen.sourceRevision, f.main);
  assert.deepEqual(await select(chosen), chosen);
  worker.digest = "sha256:" + "e".repeat(64);
  await assert.rejects(select(chosen), /source or worker changed/);
  worker.digest = f.digest;
  await assert.rejects(localSeedSource(f.github, undefined, f.source), /current main/);
  const moved = "d".repeat(40);
  f.routes.get("git/ref/tags/v2.8.1-rc.5").object.sha = moved;
  f.routes.set(`compare/${moved}...${f.main}`, { status: "ahead" });
  await assert.rejects(select(chosen), /source or worker changed/);
  f.routes.set(`compare/${moved}...${f.main}`, { status: "diverged" });
  await assert.rejects(select(), /no reachable published release/);
});

test("only the queued publisher requires successful PR checks before alias promotion", async (t) => {
  workerRegistry(t);
  const f = seedGitHubFixture();
  f.latest.conclusion = "failure";
  f.statuses[2].state = "failure";
  const source = await localSeedSource(f.github, 42, f.source);
  assert.equal(source.sourceRevision, f.source);
  await assert.rejects(resolveSeedBuildSource(f.github, 42, f.source, f.pull.user.login), /validation failed/);
  f.latest.conclusion = "success";
  await assert.rejects(resolveSeedBuildSource(f.github, 42, f.source, f.pull.user.login), /status is missing, stale or failed/);
});

test("seed validation checks later pages of both the publisher and the successful retry", async () => {
  const f = seedGitHubFixture();
  const resolve = () => resolveSeedBuildSource(f.github, 42, f.source);
  const passing = (length) => Array.from({ length }, (_, id) => ({ id: id + 1, name: "CI", status: "completed", conclusion: "success" }));
  const published = f.jobs.jobs;
  const publisher = published[0];
  published.unshift(...passing(25));
  const retry = passing(78);
  f.routes.set("actions/runs/100/attempts/2/jobs", { jobs: retry });
  assert.equal((await resolve()).validation.validation_attempt, 2);
  retry[77].conclusion = "failure";
  await assert.rejects(resolve(), /job failed or was cancelled/);
  retry[77].conclusion = "success";
  published[0] = { ...publisher, id: 1 };
  await assert.rejects(resolve(), /trusted preview publication/);
});

test("seed job pagination rejects partial results and preserves exact page boundaries", async () => {
  const jobs = Array.from({ length: 25 }, (_, i) => ({ id: i + 1 }));
  const list = (total, last) => seedGitHubPages({ async request(_route, { per_page, page }) {
    assert.equal(per_page, 25);
    if (page === 1) return { data: { total_count: total, jobs } };
    assert.equal(page, 2);
    if (last instanceof Error) throw last;
    return { data: last };
  } }, "/attempts/2/jobs", "jobs");
  assert.deepEqual(await list(25), jobs);
  const final = { id: 26 };
  assert.deepEqual(await list(26, { total_count: 26, jobs: [final] }), [...jobs, final]);
  await assert.rejects(list(26, new Error("HTTP 502")), /HTTP 502/);
  for (const last of [{ total_count: 26, jobs: [] }, { total_count: 25, jobs: [] }, { total_count: 26 }, { jobs: [final] }]) {
    await assert.rejects(list(26, last), /Incomplete GitHub Actions job listing/);
  }
  for (const job of [jobs[0], {}]) {
    await assert.rejects(list(26, { total_count: 26, jobs: [job] }), /Missing or duplicate GitHub Actions job ID/);
  }
});

test("queued seed publication requires current-head checks and a verified publisher attempt", async () => {
  const f = seedGitHubFixture();
  const resolve = () => resolveSeedBuildSource(f.github, 42, f.source);
  const source = await resolve();
  assert.equal(source.image, `ghcr.io/${f.repository}-preview@${f.digest}`);
  assert.equal(source.sourceRevision, f.source);
  assert.equal(source.baseRelease, "v2.8.1-rc.5");
  assert.equal(source.validation.publisher_attempt, 1);
  assert.equal(source.validation.validation_attempt, 2);

  const legacy = seedGitHubFixture({ legacyPreviewReceipt: true });
  const legacySource = await resolveSeedBuildSource(legacy.github, 42, legacy.source);
  assert.equal(legacySource.image, `ghcr.io/${legacy.repository}@${legacy.digest}`);

  f.permission.permission = "write";
  await assert.rejects(resolve(), /repository admin/);
  f.permission.permission = "admin";
  await assert.rejects(resolveSeedBuildSource(f.github, 42, f.main), /own current open/);

  f.latest.status = "in_progress";
  f.latest.conclusion = null;
  f.statuses[1].state = "pending";
  await assert.rejects(resolve(), /passing current-head CI\/E2E/);
  await assert.rejects(requireSeedBuildValidation(f.github, source.validation), /passing current-head CI\/E2E/);
  f.latest.status = "completed";
  f.latest.conclusion = "success";
  f.statuses[1].state = "success";

  f.checks.check_runs[0].conclusion = "failure";
  await assert.rejects(resolve(), /current-head CodeQL/);
  f.checks.check_runs[0].conclusion = "success";
  f.published.head_sha = f.main;
  await assert.rejects(resolve(), /publisher workflow receipt/);
  f.published.head_sha = f.source;
  f.pull.head.sha = "d".repeat(40);
  await assert.rejects(requireSeedBuildValidation(f.github, source.validation), /PR head or ownership changed/);
});

test("queued publication for a release requires main and merge-source validation", async () => {
  for (const legacyPreviewReceipt of [false, true]) {
    const f = seedGitHubFixture({ legacyPreviewReceipt });
    Object.assign(f.pull, { state: "closed", merged: true, merged_at: "2026-11-17T12:00:00Z", merge_commit_sha: f.main });
    const source = await resolveSeedBuildSource(f.github, undefined, f.main);
    assert.equal(source.image, `ghcr.io/${f.repository}:v2.8.1-rc.5`);
    assert.equal(source.sourceRevision, f.main);
    assert.equal(source.validation.source_revision, f.source);
    await assert.rejects(resolveSeedBuildSource(f.github, undefined, f.source), /must match current main/);
    f.mainCI.conclusion = "failure";
    await assert.rejects(requireSeedBuildValidation(f.github, source.validation), /validation failed/);
    f.mainCI.conclusion = "success";
    f.pull.merge_commit_sha = "d".repeat(40);
    await assert.rejects(requireSeedBuildValidation(f.github, source.validation), /PR head or ownership changed/);
  }
});

test("seed checks bind public source counts, scope and real file checksums", async (t) => {
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), "seed-check-"));
  t.after(() => fs.rmSync(directory, { recursive: true }));
  fs.writeFileSync(path.join(directory, "database.dump"), "synthetic binary checksum fixture");
  fs.writeFileSync(path.join(directory, "mapping.json"), "{}\n");
  const metadata = { version: 1, dataset: "hotpotqa", registry_sha256: registryHash, base_release: "v2.8.1-rc.5", source_revision: "b".repeat(40), postgres_image: "pgvector/pgvector:0.8.2-pg18-trixie", embedding_model: "text-embedding-3-small", embedding_dimensions: 1536, schema_version: 20261114010000, corpus_rows: 9811, canonical_sha256: "c".repeat(64), search_sha256: "d".repeat(64), mapping_sha256: await hashFile(path.join(directory, "mapping.json")), scope: { team_id: "11111111-1111-4111-8111-111111111111", credential_id: "22222222-2222-4222-8222-222222222222", owner_id: "22222222-2222-4222-8222-222222222222", space_id: "33333333-3333-4333-8333-333333333333", generation: 1 } };
  fs.writeFileSync(path.join(directory, "seed.json"), JSON.stringify(metadata));
  const sealed = await sealSeed(directory);
  assert.deepEqual(await verifySeedFiles(directory, "hotpotqa", registryHash, 9811), sealed);
  const proof = { ...sealed, intake_proof: true, ai_security_review: "skipped", corpus_rows: 20 };
  fs.writeFileSync(path.join(directory, "seed.json"), JSON.stringify(proof));
  assert.deepEqual(await verifySeedFiles(directory, "hotpotqa", registryHash, 20, { intakeProof: true }), proof);
  await assert.rejects(verifySeedFiles(directory, "hotpotqa", registryHash, 20), /export kind/);
  await assert.rejects(publishSeed(() => assert.fail("Docker spent work on a private proof"), directory, "hotpotqa", "latest", {}, async () => {}), /proof exports cannot be published/);
  fs.writeFileSync(path.join(directory, "seed.json"), JSON.stringify(sealed));
  for (const changed of [{ ...sealed, dataset: "musique" }, { ...sealed, corpus_rows: 9810 }, { ...sealed, embedding_dimensions: 1024 }, { ...sealed, dump_sha256: "" }]) assert.throws(() => seedMetadata(changed, "hotpotqa", registryHash, 9811));
  fs.appendFileSync(path.join(directory, "database.dump"), "corruption");
  await assert.rejects(verifySeedFiles(directory, "hotpotqa", registryHash, 9811), /checksum or size/);
  await assert.rejects(verifySeedFiles(directory, "hotpotqa", registryHash, 9811, { bootable: true }), /requires a bootable PostgreSQL seed/);
  fs.unlinkSync(path.join(directory, "database.dump"));
  const bootable = { ...sealed, version: 2 };
  fs.writeFileSync(path.join(directory, "seed.json"), JSON.stringify(bootable));
  assert.deepEqual(await verifySeedFiles(directory, "hotpotqa", registryHash, 9811, { bootable: true }), bootable);
  const diagnostic = {};
  const otherRegistry = "7".repeat(64);
  fs.writeFileSync(path.join(directory, "seed.json"), JSON.stringify({ ...bootable, registry_sha256: otherRegistry }));
  await assert.rejects(verifySeedFiles(directory, "hotpotqa", registryHash, 9811, { bootable: true, diagnostic }),
    (error) => seedVerificationReason(error) === "seed_identity_incompatible");
  assert.equal(diagnostic.observed_registry_sha256, otherRegistry);
  fs.writeFileSync(path.join(directory, "seed.json"), JSON.stringify({ ...bootable, ontology_preparation: null }));
  await assert.rejects(verifySeedFiles(directory, "hotpotqa", registryHash, 9811, { bootable: true }), { code: "ontology_preparation_present" });
  fs.writeFileSync(path.join(directory, "seed.json"), JSON.stringify(bootable));
  fs.appendFileSync(path.join(directory, "mapping.json"), "corrupted mapping");
  await assert.rejects(verifySeedFiles(directory, "hotpotqa", registryHash, 9811, { bootable: true, diagnostic }),
    (error) => seedVerificationReason(error) === "seed_mapping_checksum_mismatch");
  assert.equal(diagnostic.expected_mapping_sha256, bootable.mapping_sha256);
  assert.equal(diagnostic.observed_mapping_sha256, await hashFile(path.join(directory, "mapping.json")));
});

test("live evaluation pins every seed before allocating provider-backed jobs", async () => {
  const workflow = await readWorkflow("evaluation.yml");
  const registryJob = workflowJob(workflow, "registry");
  assert.ok(registryJob.steps.some((step) => step.run === "node tests/eval/scripts/workflow.mjs pin-seeds"));
  const datasets = workflowJob(workflow, "datasets");
  assert.equal(datasets.needs, "registry");
  assert.match(datasets.env.EVAL_SEED_IMAGE, /needs\.registry\.outputs\.seed_images/);
  assert.equal(datasets.env.DENSE_MEM_EVAL_IMPORT_WORKERS, undefined);
});

test("staged seed restore consumes space rows once and preserves all other data and post-data entries", () => {
  const entries = ["; Archive created by pg_dump", "42; 0 123 TABLE DATA public teams densemem", "43; 0 124 TABLE DATA public memory_spaces densemem", "44; 0 125 TABLE DATA public topic_maintenance_markers densemem", "45; 1259 126 INDEX public memory_spaces_team_shared_unique densemem", "46; 2606 127 FK CONSTRAINT public memory_spaces team_fk densemem", ""];
  const remaining = remainingSeedRestoreEntries(entries.join("\n")).split("\n");
  assert.equal(remaining[2], `;${entries[2]}`);
  assert.deepEqual(remaining.filter((_, index) => index !== 2), entries.filter((_, index) => index !== 2));
  for (const invalid of ["", entries.filter((_, index) => index !== 2).join("\n"), [...entries, entries[2]].join("\n")]) assert.throws(() => remainingSeedRestoreEntries(invalid), /exactly one memory_spaces/);
});

test('seed preview receipts accept the exact queued-workflow publisher and reject ambiguous producer paths', async () => {
  const f = seedGitHubFixture();
  f.jobs.jobs[0].name = 'Validate approved PR / Publish trusted preview';
  const source = await resolveSeedBuildSource(f.github, 42, f.source);
  assert.equal(source.sourceRevision, f.source);
  f.jobs.jobs.push({ ...f.jobs.jobs[0], id: 1001, name: 'Publish trusted preview' });
  await assert.rejects(resolveSeedBuildSource(f.github, 42, f.source), /trusted preview publication/);
});

test("a local receipt requires its own fresh main publisher run", () => {
  const run = { id: 19, event: "workflow_dispatch", path: ".github/workflows/refresh-evaluation-seeds.yml", head_branch: "main",
    run_attempt: 1, actor: { login: "owner" }, display_title: "Seed publication abc", status: "completed", conclusion: "success" };
  const check = changes => checkPublicationRun({ ...run, ...changes }, 19, "abc", "owner");
  assert.equal(check({}), true);
  assert.equal(check({ status: "in_progress" }), false);
  const resume = changes => checkPublicationRun({ ...run, ...changes }, 19, "abc", "owner", true);
  assert.equal(resume({ status: "in_progress", conclusion: null }), false);
  assert.equal(resume({}), true);
  for (const conclusion of ["failure", "cancelled", "timed_out"]) assert.equal(resume({ conclusion }), "retry");
  assert.throws(() => resume({ id: 20, conclusion: "failure" }), /identity/);
  assert.throws(() => resume({ conclusion: "skipped" }), /failed/);
  for (const invalid of [{ id: 20 }, { run_attempt: 2 }, { display_title: "other" }, { actor: {} }, { head_branch: "pr" }, { conclusion: "failure" }]) assert.throws(() => check(invalid));
});

test("main publication binds the dispatching admin separately from the release PR author", async t => {
  const f = seedGitHubFixture();
  Object.assign(f.pull, { state: "closed", merged: true, merged_at: "2026-11-17T12:00:00Z", merge_commit_sha: f.main });
  f.routes.delete("user");
  f.routes.set("collaborators/publisher/permission", { permission: "admin" });
  const source = await resolveSeedBuildSource(f.github, undefined, f.main, "publisher");
  assert.equal(source.dispatcher, "publisher");
  assert.equal(source.validation.actor, f.pull.user.login);
  const release = { tag_name: "v2.9.5", published_at: "2026-11-16T15:00:01Z" };
  const reserved = seedBuildVersion(release.tag_name, new Date(release.published_at));
  assert.throws(() => requireLocalVersion(reserved, release), /reserved/);
  requireLocalVersion(seedBuildVersion(release.tag_name, new Date("2026-11-16T15:00:01.001Z")), release);
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), "promotion-"));
  t.after(() => fs.rmSync(directory, { recursive: true }));
  const file = path.join(directory, "promotion.json");
  const requestID = "d".repeat(64);
  const candidate = { dataset: "musique", checkout: f.main };
  assert.deepEqual(promotionDispatch(candidate, requestID), { ref: "main", inputs: { candidate: JSON.stringify(candidate), request_id: requestID } });
  assert.throws(() => recordDispatch(file, { requestID }, {}), /no run identity/);
  assert.equal(recordDispatch(file, { requestID }, { workflow_run_id: 73 }), 73);
  assert.deepEqual(JSON.parse(fs.readFileSync(file)), { requestID, id: 73 });
  const retry = promotionReceipt(requestID, [73]);
  assert.notEqual(retry.requestID, requestID);
  assert.notEqual(retry.requestID, promotionReceipt(requestID, [73, 74]).requestID);
  assert.notEqual(retry.requestID, promotionReceipt("e".repeat(64), [73]).requestID);
  assert.equal(recordDispatch(file, retry, { workflow_run_id: 74 }), 74);
  assert.deepEqual(JSON.parse(fs.readFileSync(file)), { requestID: retry.requestID, failed: [73], id: 74 });
  assert.equal(fs.statSync(file).mode & 0o777, 0o600);
});

test("resume can rejoin exactly one queued publication after losing the dispatch response", () => {
  const id = "b".repeat(64);
  const run = { id: 123, display_title: "Seed publication " + id };
  const other = { id: 100, display_title: "Seed publication " + "a".repeat(64) };
  assert.throws(() => findPromotionRun([other], id), /ambiguous/);
  assert.throws(() => findPromotionRun([run, other, { ...run, id: 124 }], id), /ambiguous/);
  assert.equal(findPromotionRun([other, run], id), run.id);
});

test("prepared seed labels preserve the original import through stable migrations and reject drift", () => {
  const policy = "remember.heading.v1";
  const worker = { revision: "1".repeat(40), image: "ghcr.io/markhuangai/dense-mem-preview@sha256:" + "a".repeat(64), model: "dense-mem-testing" };
  const seed = { dataset: "popqa", source_revision: worker.revision, base_release: "v2.9.8", corpus_rows: 50, registry_sha256: registryHash,
    canonical_sha256: "b".repeat(64), mapping_sha256: "c".repeat(64), search_sha256: "d".repeat(64), embedding_model: "text-embedding-3-small", embedding_dimensions: 1536 };
  const original = { source_revision: "3".repeat(40), base_release: "v2.9.3-rc.2" };
  const parent = "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + "e".repeat(64);
  const proof = { policy, digest: "f".repeat(64), titles: 10, generated: 1, skipped: 1, vectors: 22,
    embedding_contract_sha256: "4".repeat(64), search_generation_sha256: "7".repeat(64) };
  const labels = preparationLabels(seed, { ...proof, storage_bytes: 100, assessments: 20 }, worker, parent, original);
  const read = (labels, change) => verifiedPreparation(labels, { ...seed, ...change }, policy);
  const verified = read(labels);
  assert.deepEqual(verified.proof, proof);
  assert.equal(verified.eligible, 12);
  assert.deepEqual(verified.original_import, original);
  const batch = { parents: { popqa: { image: parent } } };
  const refreshed = refreshLabels(batch, "popqa", { version: 13 }, labels[preparationLabel]);
  assert.deepEqual(read(refreshed, { schema_version: 13 }), verified);
  assert.deepEqual(read(preparationLabels(seed, proof, worker)).original_import, { source_revision: worker.revision, base_release: seed.base_release });
  for (const change of [{ dataset: "nq_rear" }, { search_sha256: "0".repeat(64) }, { source_revision: original.source_revision },
    { mapping_sha256: "" }, { canonical_sha256: "" }, { embedding_dimensions: 768 }, { corpus_rows: 11 }]) assert.throws(() => read(labels, change));
  for (const raw of [undefined, "{", "x".repeat(4100)]) assert.throws(() => read({ [preparationLabel]: raw }), { code: "seed_heading_proof_incompatible" });
  for (const mutate of [r => r.version++, r => r.eligible++, r => r.parent = "latest", r => r.original_import = null, r => r.worker.image = "test-42",
    r => r.proof.input_tokens = 9, r => r.proof.vectors = 0, r => r.proof.digest = "x", r => r.proof.policy = "other", r => delete r.proof.search_generation_sha256]) {
    const copy = structuredClone(verified);
    mutate(copy);
    assert.throws(() => read({ [preparationLabel]: JSON.stringify(copy) }));
  }
});

test("local heading checkpoints pin all five stable parents independently of the PR worker", async () => {
  const parent = "v2.9.8", id = "local-" + "b".repeat(32);
  const args = ["--backfill-headings", "--pr", "42", "--parent-release", parent];
  const req = localSeedRequest(args, registry);
  assert.equal(req.workers, 0);
  assert.deepEqual(req.dataset, registry.datasets.map(d => d.id));
  const receipt = { resume_version: 2, parent_release: parent, build_id: id, pr: 42, datasets: req.dataset, skip_ai_security_review: false,
    workers: 0, registry_sha256: registryHash, version: seedBuildVersion(parent),
    heading_parents: Object.fromEntries(req.dataset.map(d => [d, { image: "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + "e".repeat(64) }])) };
  assert.deepEqual(savedSeedRequest(receipt, id, registry, registryHash), req);
  for (const delta of [{ resume_version: 1 }, { workers: 4 }, { parent_release: "v2.9.2" }, { heading_parents: {} }, { datasets: req.dataset.slice(1) }]) {
    assert.throws(() => savedSeedRequest({ ...receipt, ...delta }, id, registry, registryHash));
  }
  assert.deepEqual(localSeedRequest(["--resume", id, "--promote-after-smoke", "50"], registry), { resume: id, smoke: "50" });
  for (const extra of [["--workers", "4"], ["--dataset", "all"], ["--skip-ai-security-check"], ["--promote-after-smoke", "50"]]) {
    assert.throws(() => localSeedRequest([...args, ...extra], registry));
  }
  const stable = { tag_name: parent, published_at: "2026-12-25T00:45:25Z" };
  assert.equal(checkParentRelease({ baseRelease: parent }, stable, parent), "20261225T004525000Z-v2.9.8");
  assert.throws(() => checkParentRelease({ baseRelease: "v2.9.9-rc.0" }, stable, parent));
  assert.throws(() => checkParentRelease({ baseRelease: parent }, { ...stable, draft: true }, parent));
  for (const change of [{ EVAL_PHASE: "answers" }, { EVAL_DECISION_PROVIDER: "configured" }, { EVAL_SMOKE: "true" }, { EVAL_SCORING_SET: "quick-100" }]) {
    await assert.rejects(setup({ EVAL_LOCAL_SEED_ID: id, EVAL_LOCAL_SEED_ROOT: os.tmpdir(), EVAL_MODE: "live",
      EVAL_DATASET: "popqa", EVAL_SEED_IMAGE: receipt.heading_parents.popqa.image, ...change }, { operation: "backfill-headings" }), /without scoring/);
  }
});

test("Topic argument errors show safe guidance before a build receipt exists", () => {
  for (const [args, message] of [
    [["--parent-release", "invalid-parent-canary"], "Seed build for Topic preparation requires --pr and --parent-release v2.9.9"],
    [["--parent-release", "v2.9.9", "--workers", "33"], "Seed build for Topic preparation requires --workers to be a multiple of four between 4 and 64"],
  ]) {
    const result = spawnSync(process.execPath, ["tests/eval/scripts/local-seeds.mjs", "--prepare-topics", "--pr", "43", ...args],
      { env: {}, encoding: "utf8", timeout: 10_000 });
    assert.equal(result.status, 1);
    assert.equal(result.stdout, "");
    assert.equal(result.stderr.trim(), message);
  }
});

test("Topic preparation checks space before starting the server and bounds private Docker logs", () => {
  const requiredKiB = 64 * 1024 * 1024;
  const disk = available => `Filesystem 1024-blocks Used Available Capacity Mounted on\noverlay 99999999 2000 ${available} 12% /`;
  for (const output of ["", disk("invalid"), disk(requiredKiB - 1)]) {
    assert.throws(() => topicLogOptions("hotpotqa", output), /64 GiB free/);
  }
  for (const { id } of registry.datasets) {
    assert.deepEqual(topicLogOptions(id, disk(requiredKiB)), ["--log-driver=local", "--log-opt=mode=blocking", "--log-opt=compress=true",
      "--log-opt=max-size=256m", `--log-opt=max-file=${id === "hotpotqa" ? 256 : 64}`]);
  }
});

test("Topic generation workers split evenly and survive checkpoint recovery", () => {
  const args = ["--pr", "43", "--prepare-topics", "--parent-release", "v2.9.9"];
  const id = "local-" + "a".repeat(32);
  const request = localSeedRequest([...args, "--workers", "48"], registry);
  assert.equal(localSeedRequest(args, registry).workers, 64);
  for (const workers of ["0", "3", "33", "68", "4.5"]) {
    assert.throws(() => localSeedRequest([...args, "--workers", workers], registry));
  }
  const receipt = { resume_version: 3, parent_release: "v2.9.9", build_id: id, pr: 43, datasets: request.dataset,
    skip_ai_security_review: false, workers: 48, registry_sha256: registryHash, version: seedBuildVersion("v2.9.9"),
    heading_parents: Object.fromEntries(request.dataset.map(d => [d, { image: "fixture" }])) };
  assert.deepEqual(savedSeedRequest(receipt, id, registry, registryHash), request);
  assert.throws(() => savedSeedRequest({ ...receipt, workers: 3 }, id, registry, registryHash));
  for (const dataset of request.dataset) {
    const paths = location({ EVAL_LOCAL_SEED_ID: id, EVAL_LOCAL_SEED_ROOT: os.tmpdir(), EVAL_DATASET: dataset });
    assert.deepEqual(topicGenerationSettings(paths, request.workers), {
      DENSE_MEM_EVAL_TOPIC_RUN: id + "-" + dataset, AI_VERIFIER_MAX_CONCURRENCY: dataset === "hotpotqa" ? "48" : "12",
    });
  }
  assert.throws(() => topicGenerationSettings({ dataset: "hotpotqa" }, 64));
  const phases = [];
  return assert.rejects(prepareTopicBatch(request.dataset, async id => {
    assert.equal(id, "hotpotqa");
  }, new AbortController().signal, phase => {
    phases.push(phase);
    if (phase === "parallel") throw new Error("CI pending");
  }, () => assert.fail("premature upload")), /CI pending/).then(() => assert.deepEqual(phases, ["hotpotqa", "parallel"]));
});

test("Topic pilot gates four independent builds and reports every failed dataset after all settle", async () => {
  const { dataset } = localSeedRequest(["--pr", "43", "--prepare-topics", "--parent-release", "v2.9.9"], registry);
  assert.throws(() => localSeedRequest(["--prepare-topics", "--parent-release", "v2.9.9"], registry));
  const started = [], verified = [], uploads = [];
  const controller = new AbortController();
  await assert.rejects(prepareTopicBatch(dataset, async id => {
    started.push(id);
    if (id === "hotpotqa") return;
    if (id === "musique" || id === "popqa") throw new Error("private failure " + id);
    await new Promise(resolve => setImmediate(resolve));
    assert.equal(started.length, 5);
    controller.signal.throwIfAborted();
    verified.push(id);
  }, controller.signal, () => {}, id => uploads.push(id)), error => {
    assert(error instanceof AggregateError);
    assert.match(error.message, /musique, popqa/);
    assert.doesNotMatch(error.message, /private failure/);
    assert.deepEqual(error.errors.map(e => e.message), ["private failure musique", "private failure popqa"]);
    return true;
  });
  assert.deepEqual(uploads, []);
  assert.deepEqual(started, dataset);
  assert.deepEqual(verified, ["2wikimultihopqa", "nq_rear"]);
  assert.equal(controller.signal.aborted, false);
  const pilot = [];
  await assert.rejects(prepareTopicBatch(dataset, async id => { pilot.push(id); throw new Error("pilot"); }, controller.signal, () => {}), /hotpotqa/);
  assert.deepEqual(pilot, ["hotpotqa"]);
  await assert.rejects(prepareTopicBatch(dataset, async () => controller.abort(), controller.signal, () => {}, id => uploads.push(id)), { name: "AbortError" });
  assert.deepEqual(uploads, []);
});

test("Topic proof binds original heading bytes and enforces unrounded per-pack membership", () => {
  const seed = { dataset: "hotpotqa", registry_sha256: registryHash, canonical_sha256: registryHash, mapping_sha256: registryHash,
    search_sha256: registryHash, source_revision: "a".repeat(40), base_release: "v2.9.8", schema_version: 20261226010001 };
  const parent = { notice: registryHash, heading: "original", image: "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + registryHash };
  const worker = { source_revision: "b".repeat(40), image: "ghcr.io/markhuangai/dense-mem-preview@sha256:" + registryHash,
    expected_headings: { digest: registryHash }, model: "dense-mem-testing" };
  const proof = { version: 1, notice_sha256: parent.notice, digest: registryHash, policy_sha256: registryHash, eligible: 100, assigned: 98, uncategorized: 2 };
  const labels = topicLabels(seed, parent, worker, proof);
  const verify = (input, data = seed) => topicPreparation(input, data, worker.expected_headings, true, parent.notice);
  assert.throws(() => topicPreparation(labels, seed, worker.expected_headings, true));
  assert.throws(() => topicPreparation(labels, seed, worker.expected_headings, false, "e".repeat(64)));
  assert.deepEqual(verify(labels), proof);
  assert.throws(() => verify({ ...labels, [preparationLabel]: "changed" }));
  assert.throws(() => verify(labels, { ...seed, dataset: "musique" }));
  assert.throws(() => verify(labels, { ...seed, schema_version: 1 }));
  assert.throws(() => verify({}));
  assert.equal(topicPreparation({}, seed, null, false), undefined);
  for (const [eligible, assigned, uncategorized] of [[99, 97, 2], [100, 98, 1], [0, 0, 0]]) {
    const changed = JSON.parse(labels[topicLabel]);
    Object.assign(changed.proof, { eligible, assigned, uncategorized });
    assert.throws(() => topicPreparation({ ...labels, [topicLabel]: JSON.stringify(changed) }, seed, worker.expected_headings, false, parent.notice));
  }
});

test("a private continuation binds both workers and old receipts, never a public Topic proof", async t => {
  const oldID = "local-" + "a".repeat(32), id = "local-" + "b".repeat(32), dataset = "hotpotqa";
  const image = digit => "ghcr.io/markhuangai/dense-mem-preview@sha256:" + digit.repeat(64);
  const from = { revision: "a".repeat(40), image: image("a"), model: "dense-mem-testing" };
  const to = { revision: "b".repeat(40), image: image("b"), model: from.model };
  const parent = { notice: registryHash, heading: "headings", image: "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + registryHash };
  const seed = { dataset, registry_sha256: registryHash, canonical_sha256: registryHash, mapping_sha256: registryHash,
    search_sha256: registryHash, source_revision: "d".repeat(40), base_release: "v2.9.8", schema_version: 20261226010001 };
  const worker = { source_revision: to.revision, image: to.image, model: to.model, expected_headings: { digest: registryHash } };
  const proof = { version: 1, notice_sha256: parent.notice, digest: registryHash, policy_sha256: registryHash, eligible: 100, assigned: 99, uncategorized: 1 };
  const checkpoint = (buildID, w) => ({ version: 3, operation: "prepare-topics", run_id: buildID + "-" + dataset,
    volume: "densemem-eval-" + buildID + "-" + dataset + "-postgres", source_revision: w.revision, image: w.image, model: w.model,
    registry_sha256: registryHash, bootstrap_image: parent.image, scope: { generation: 1 }, topic_workers: 64,
    base_release: "v2.9.9", policy: "remember.heading.v1", skip_ai_security_review: false });
  const previous = JSON.stringify(checkpoint(oldID, from)), current = checkpoint(id, to);
  const priorCapture = JSON.stringify({ first: registryHash }), capture = { first: registryHash, second: "c".repeat(64) };
  const transition = JSON.stringify({ version: 1, dataset, source_build: oldID, destination_build: id, prior_worker: from, current_worker: to,
    prior_batches: 1, previous_checkpoint_sha256: sha256(previous), capture_sha256: sha256(priorCapture), publication_authorized: false });
  const build = { private_local_build: true, publication_authorized: false, transition_sha256: sha256(transition),
    build_id: id, source_revision: to.revision, image: to.image, workers: 64, parent_release: current.base_release,
    registry_sha256: registryHash, heading_parents: { [dataset]: parent } };
  const input = { transition, previous, current, priorCapture, capture, build, dataset };
  const expected = topicContinuation(input);
  const labels = topicLabels(seed, parent, worker, proof, expected);
  const verify = (value, history) => topicPreparation(value, seed, worker.expected_headings, true, parent.notice, history);
  assert.deepEqual(verify(labels, expected), proof);
  const lineage = JSON.parse(labels[topicLabel]);
  assert.deepEqual(lineage.worker, to);
  assert.deepEqual(lineage.private_history.previous, from);
  assert.equal(lineage.private_history.capture_sha256, sha256(priorCapture));
  assert.throws(() => verify(labels), /inconsistent/);
  assert.throws(() => verify(topicLabels(seed, parent, worker, proof), expected), /inconsistent/);
  lineage.private_history.previous = to;
  assert.throws(() => verify({ ...labels, [topicLabel]: JSON.stringify(lineage) }, expected), /inconsistent/);
  for (const change of [
    { capture: {} }, { capture: { first: "b".repeat(64) } }, { priorCapture: JSON.stringify(capture) },
    { transition: transition + " " }, { previous: JSON.stringify(current) }, { build: { ...build, publication_authorized: true } },
    ...[{ scope: { generation: 2 } }, { source_revision: from.revision }, { image: from.image },
      { topic_workers: 32 }, { bootstrap_image: "other" }].map(change => ({ current: { ...current, ...change } })),
  ]) assert.throws(() => topicContinuation({ ...input, ...change }), /frozen checkpoint/);

  const directory = fs.mkdtempSync(path.join(os.tmpdir(), "private-topic-"));
  t.after(() => fs.rmSync(directory, { recursive: true, force: true }));
  const env = { EVAL_LOCAL_SEED_ROOT: directory, EVAL_LOCAL_SEED_ID: id, EVAL_DATASET: dataset,
    EVAL_IMAGE: to.image, EVAL_SOURCE_REVISION: to.revision };
  const paths = location(env);
  fs.mkdirSync(path.join(paths.directory, "public"), { recursive: true });
  fs.writeFileSync(path.join(directory, "transition.json"), transition);
  fs.writeFileSync(path.join(directory, "predecessor-import-checkpoint.json"), previous);
  fs.writeFileSync(path.join(directory, "predecessor-topic-capture.json"), priorCapture);
  fs.writeFileSync(paths.checkpointFile, JSON.stringify(current));
  fs.writeFileSync(path.join(paths.directory, "topic-capture.json"), JSON.stringify(capture));
  fs.writeFileSync(path.join(paths.directory, "public/seed-staged.json"), "{}");
  await assert.rejects(preparePrivateTopicDataset(env, build, t.signal), /cannot be staged/);
  await assert.rejects(setup(env, { operation: "prepare-topics", continuation: expected }), /local verification/);
  assert.throws(() => savedSeedRequest(build, id, registry, registryHash), /cannot stage or request promotion/);

  // A smoke resume can request promotion before the normal worker checks.
  // Exercise the CLI in isolation with no credentials or network tools.
  const work = path.join(directory, "cli"), saved = path.join(work, "tmp/eval-seeds", id);
  fs.mkdirSync(saved, { recursive: true, mode: 0o700 });
  fs.mkdirSync(path.join(work, "tests/eval"), { recursive: true });
  fs.writeFileSync(path.join(work, "tests/eval/datasets.json"), JSON.stringify(registry));
  fs.writeFileSync(path.join(saved, "source.json"), JSON.stringify(build));
  fs.writeFileSync(path.join(saved, "transition.json"), transition);
  const result = spawnSync(process.execPath, [path.resolve("tests/eval/scripts/local-seeds.mjs"),
    "--resume", id, "--promote-after-smoke", "42"], { cwd: work, env: { PATH: process.env.PATH }, encoding: "utf8" });
  assert.equal(result.status, 1);
  assert.match(result.stderr, /private and cannot stage or request promotion/);
  assert.equal(fs.existsSync(path.join(saved, "promotion.json")), false);
});

test("queued Topic requests require one complete batch and a smoke identity", () => {
  const pin = "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:";
  const candidates = registry.datasets.map(({ id }, i) => ({ dataset: id, image: pin + String(i).repeat(64),
    previous: pin + registryHash, config: "sha256:" + registryHash }));
  const batch = { operation: "topics", checkout: "a".repeat(40), pr: 43, smoke: "42", version: seedBuildVersion("v2.9.9"), candidates };
  const parse = changes => dispatchRequest({ candidate: JSON.stringify({ ...batch, ...changes }), request_id: registryHash });
  assert.deepEqual(parse({}), { topics: batch });
  for (const changes of [{ smoke: "" }, { candidates: candidates.slice(1) }, { candidates: candidates.map(() => candidates[0]) },
    { version: seedBuildVersion("v2.9.10") }]) assert.throws(() => parse(changes));
});

test("resume prepares only the failed dataset and reuses all five exports after an interrupted publication", async t => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "topic-stage-"));
  t.after(() => fs.rmSync(root, { recursive: true }));
  const datasets = registry.datasets.map(row => row.id);
  const build = { version: seedBuildVersion("v2.9.9"), registry_sha256: registryHash, source_revision: "c".repeat(40),
    heading_parents: {}, staged: {}, rows: {} };
  const paths = dataset => ({ directory: path.join(root, dataset), dataset, checkpointFile: path.join(root, dataset, "import-checkpoint.json") });
  const verified = new Set();
  const attempts = [];
  const signal = new AbortController().signal;
  for (const dataset of datasets) {
    const job = paths(dataset);
    fs.mkdirSync(job.directory);
    fs.writeFileSync(job.checkpointFile, "{}");
    assert.equal(hasPendingCheckpoint(job), true);
    build.rows[dataset] = 1;
    build.heading_parents[dataset] = { image: "previous-" + dataset };
  }
  const prepare = async dataset => {
    const job = paths(dataset);
    await verifiedSeedExport(job, build, async dir => {
      attempts.push(dataset);
      if (dataset === "musique" && attempts.filter(id => id === dataset).length === 1) throw new Error("cold restore failed");
      fs.writeFileSync(path.join(dir, "database.dump"), dataset);
      fs.writeFileSync(path.join(dir, "mapping.json"), "{}");
      fs.writeFileSync(path.join(dir, "NOTICE.md"), "fixture");
      const id = "11111111-1111-4111-8111-111111111111";
      fs.writeFileSync(path.join(dir, "seed.json"), JSON.stringify({ version: 1, dataset, corpus_rows: 1,
        scope: { team_id: id, credential_id: id, owner_id: id, space_id: id, generation: 1 },
        registry_sha256: registryHash, canonical_sha256: registryHash, search_sha256: registryHash,
        mapping_sha256: await hashFile(path.join(dir, "mapping.json")), base_release: "v2.9.8", source_revision: "d".repeat(40),
        postgres_image: "pgvector/pgvector:0.8.2-pg18-trixie", embedding_model: "text-embedding-3-small",
        embedding_dimensions: 1536, schema_version: 20261226010001 }));
      return { seed: await sealSeed(dir), bootableImage: "sha256:" + registryHash };
    });
    verified.add(dataset);
  };
  let interrupted = false;
  const stage = async dataset => {
    assert.equal(verified.size, 5);
    const job = paths(dataset);
    assert.equal(hasPendingCheckpoint(job), false);
    const file = path.join(job.directory, "seed-staged.json");
    const image = "image-" + dataset;
    if (fs.existsSync(file)) {
      verifyStagedDataset(JSON.parse(fs.readFileSync(file)), build, dataset, image);
      return;
    }
    if (Object.keys(build.staged).length === 2 && !interrupted) {
      interrupted = true;
      throw new Error("interrupted upload");
    }
    const saved = await verifiedSeedExport(job, build, () => assert.fail("unexpected rebuild"));
    build.staged[dataset] = saveTopicStage(file, { dataset, version: build.version, previous: saved.previousLatest,
      config: saved.bootableImage }, image, build);
  };
  const runBatch = () => prepareTopicBatch(datasets, prepare, signal, () => {}, stage);
  await assert.rejects(runBatch(), /musique/);
  assert.deepEqual(build.staged, {});
  assert.equal(verified.size, 4);
  for (const dataset of datasets) assert.equal(hasPendingCheckpoint(paths(dataset)), dataset === "musique");
  verified.clear();
  await assert.rejects(runBatch(), /interrupted upload/);
  verified.clear();
  await runBatch();
  assert.deepEqual(attempts, [...datasets, "musique"]);
  assert.deepEqual(Object.keys(build.staged), datasets);
});

test("a new release holds refresh until an interrupted Topic batch reconciles", async () => {
  const parent = { id: 91, tag_name: "v2.9.9", published_at: "2026-12-01T00:00:00Z" };
  const prior = seedBuildVersion(parent.tag_name, new Date(parent.published_at));
  const version = seedBuildVersion(parent.tag_name, new Date("2026-12-02"));
  const next = { tag_name: "v2.9.10", version: seedBuildVersion("v2.9.10", new Date("2026-12-03")) };
  let current = parent;
  const get = async route => route === "/releases/tags/v2.9.9" ? parent : current;
  const tags = new Map(), versions = [], labels = new Map();
  const candidates = registry.datasets.map(({ id: dataset }, index) => {
    const pin = n => seedRepository + "@sha256:" + n.toString(16).repeat(64);
    const previous = pin(index + 1), image = pin(index + 6);
    tags.set(seedReference(dataset), previous);
    for (const [suffix, target] of [[prior, previous], [version, image]]) {
      tags.set(seedReference(dataset, suffix), target);
      versions.push({ name: target.split("@")[1], metadata: { container: { tags: [dataset + "-" + suffix] } } });
      labels.set(target, suffix === prior ? {} : { [topicLabel]: "{}" });
    }
    return { dataset, previous, version, image };
  });
  const github = { request: async route => ({
    data: route.includes("/releases/") ? await get(route.slice(route.indexOf("/releases/"))) : versions,
  }) };
  let writes = 0;
  const client = {
    image: seedRepository,
    async head(tag) {
      if (!tags.has(tag)) throw Object.assign(new Error("absent"), { status: 404 });
      return tags.get(tag).split("@")[1];
    },
    async labels(pin) { return labels.get(pin); },
    async runRegctl([, , image, tag]) { writes++; tags.set(tag, image); },
  };
  const admit = () => authorizeTopicParent(get, client, { version, candidates });
  current = next;
  await assert.rejects(admit(), /superseded/);
  current = parent;
  const admitted = await admit();
  assert.deepEqual(admitted, parent);
  // A release can be published on unchanged main while the worker verifies
  // the smoke artifact and the ten parent and candidate images.
  for (const changedRelease of [next, { ...parent, id: 92 }]) {
    current = changedRelease;
    await assert.rejects(promoteAliases(client, github, candidates, () => {}, admitted), /superseded|release changed/);
    assert.equal(writes, 0);
    for (const item of candidates) assert.equal(tags.get(seedReference(item.dataset)), item.previous);
  }
  current = parent;
  await assert.rejects(promoteAliases(client, github, candidates, (event, item) => {
    if (event === "seed_alias_verified" && item.dataset === candidates[1].dataset) throw new Error("interrupted");
  }, admitted), /interrupted/);
  current = next;
  await assert.rejects(freezeBatch(github, client, next), /Incomplete Topic alias batch/);
  const last = candidates.at(-1);
  tags.set(seedReference(last.dataset), candidates[0].image);
  await assert.rejects(admit(), /predecessor changed/);
  tags.set(seedReference(last.dataset), last.previous);
  assert.deepEqual(await admit(), parent);
  await promoteAliases(client, github, candidates, () => {}, admitted);
  assert.equal(writes, 5);
  const refreshed = await freezeBatch(github, client, next);
  for (const item of candidates) assert.equal(refreshed.batch.parents[item.dataset].image, item.image);
});

test("a failed Topic runner leaves other runners free to finish and blocks staging", async t => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "topic-runner-"));
  t.after(() => fs.rmSync(root, { recursive: true }));
  const binary = path.join(root, "builder");
  fs.writeFileSync(binary, '#!/bin/sh\n[ "$2" != "$FAILED_PATH" ] || exit 1\necho "$1" > "$2"\n', { mode: 0o700 });
  const signal = new AbortController().signal;
  const failed = Promise.withResolvers();
  const datasets = registry.datasets.map(d => d.id);
  const prepare = async id => {
    const paths = { runID: "fixture", dataset: id, directory: root, manifestFile: path.join(root, id) };
    if (id !== "hotpotqa" && id !== "musique") await failed.promise;
    try {
      await runBinary("prepare-topics", { paths, state: { environment: {} } }, {
        FAILED_PATH: path.join(root, "musique"), EVAL_RUNNER_BINARY: binary,
        EVAL_MODEL_DEADLINE_EPOCH: String(Math.floor(Date.now() / 1000) + 15),
      }, signal);
    } finally {
      if (id === "musique") failed.resolve();
    }
  };
  await assert.rejects(prepareTopicBatch(datasets, prepare, signal, () => {}, () => assert.fail("unexpected upload")), error => {
    assert.match(error.message, /failed for musique\./);
    assert.equal(error.errors.length, 1);
    assert.match(error.errors[0].message, /Runner binary operation failed/);
    return true;
  });
  for (const id of datasets) {
    if (id === "musique") assert.equal(fs.existsSync(path.join(root, id)), false);
    else assert.equal(fs.readFileSync(path.join(root, id), "utf8"), "prepare-topics\n");
  }
});
