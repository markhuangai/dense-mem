import { readSharedRegressions, readWorkflow, sharedRegressionsCommand, workflowJob } from "./workflow_helpers.mjs";
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { createHash } from "node:crypto";
import { createServer } from "node:http";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import policy from "../../.github/scripts/pr-image-cleanup.cjs";
import { EMPTY_CONFIG_MEDIA_TYPE, RegistryClient } from "../../.github/scripts/oci-registry-client.cjs";
import "./github_cleanup_api.test.mjs";

const execFileAsync = promisify(execFile);
const cleanupScriptPath = fileURLToPath(new URL("../../.github/scripts/pr-image-cleanup.cjs", import.meta.url));

const digest = (character) => {
  const seed = character.charCodeAt(0).toString(16);
  return `sha256:${(seed + seed[seed.length - 1].repeat(64)).slice(0, 64)}`;
};

const repository = "markhuangai/dense-mem";
const releasePath = ".github/workflows/release-rc.yml";
const requestPath = ".github/workflows/pr-image-cleanup-request.yml";

function releaseRun(mergeSha, fields = {}) {
  const title = `Release prerelease: ${mergeSha}`;
  const source = { id: 123, full_name: repository };
  return {
    id: 7,
    name: title,
    display_title: title,
    path: releasePath,
    repository: source,
    head_repository: source,
    head_branch: "main",
    head_sha: "f".repeat(40),
    event: "workflow_run",
    run_attempt: 1,
    status: "completed",
    conclusion: "success",
    ...fields,
  };
}

function mergedPull(number, sha, mergedAt = "2026-11-28T03:08:07Z") {
  return {
    number, state: "closed", merged_at: mergedAt, merge_commit_sha: sha,
    base: { ref: "main", repo: { full_name: repository } },
  };
}

test("preview tags and ownership labels are strict", () => {
  assert.equal(policy.testPrFromTag("test-42"), 42);
  assert.equal(policy.testPrFromTag("test-0"), null);
  assert.equal(policy.testPrFromTag("test-42-extra"), null);
  assert.equal(policy.labelsPreviewPr({
    "io.dense-mem.preview.pr": "42",
    "io.dense-mem.preview.head": "a".repeat(40),
    "io.dense-mem.preview.main": "b".repeat(40),
    "io.dense-mem.preview.run-id": "123",
    "io.dense-mem.preview.run-attempt": "1",
  }), 42);
  assert.equal(policy.labelsPreviewPr({ "io.dense-mem.preview.pr": "42" }), null);
});

test("package version identity validation fails closed", () => {
  assert.throws(
    () => policy.normalizeVersion({ id: "42", name: digest("a") }),
    /package version has an invalid id or digest/,
  );
  assert.throws(
    () => policy.normalizeVersion({ id: 42, name: "not-a-digest" }),
    /package version has an invalid id or digest/,
  );
});

test("closed unmerged PRs are eligible while merged PRs wait for an explicit release result", () => {
  const closed = { state: "closed", merged_at: null };
  assert.deepEqual(policy.cleanupEligibility({ pull: closed, release: null }), {
    eligible: true,
    reason: "closed without merge",
  });

  const merged = {
    state: "closed",
    merged_at: "2026-09-20T10:00:00Z",
    merge_commit_sha: "a".repeat(40),
  };
  assert.match(policy.cleanupEligibility({ pull: merged, release: null }).reason, /waiting/);
  const run = releaseRun(merged.merge_commit_sha);
  const jobs = [
    { name: "Classify release changes", conclusion: "success" },
    { name: "Prepare prerelease", conclusion: "success" },
    { name: "Promote preview image", conclusion: "success" },
  ];
  assert.deepEqual(policy.releaseOutcome({ run, jobs, mergeCommitSha: merged.merge_commit_sha }), {
    eligible: true,
    reason: "prerelease publication completed",
  });
  assert.equal(policy.releaseTargetSha(run), merged.merge_commit_sha);
  for (const fields of [
    { path: requestPath }, { head_branch: "another-branch" }, { event: "workflow_dispatch" },
    { head_repository: { full_name: "fork/dense-mem" } }, { display_title: `${run.display_title} (rerun)` },
  ]) {
    assert.equal(policy.releaseTargetSha({ ...run, ...fields }, repository), null);
  }
  assert.equal(policy.cleanupEligibility({ pull: merged, release: { run, jobs } }).eligible, true);
  assert.deepEqual(policy.cleanupEligibility({
    pull: merged,
    release: { run: { ...run, conclusion: "failure" }, jobs: [] },
    releasedImage: true,
  }), {
    eligible: true,
    reason: "verified prerelease image metadata",
  });
});

test("released image metadata permits cleanup when the release receipt is not available", () => {
  const pull = {
    state: "closed",
    merged_at: "2026-09-20T10:00:00Z",
    merge_commit_sha: "a".repeat(40),
  };
  assert.deepEqual(policy.cleanupEligibility({ pull, release: null, releasedImage: true }), {
    eligible: true,
    reason: "verified prerelease image metadata",
  });
  assert.deepEqual(policy.cleanupEligibility({ pull, release: null, allowLegacy: true }), {
    eligible: true,
    reason: "explicit legacy cleanup override",
  });
  assert.equal(policy.cleanupEligibility({
    pull,
    release: {
      run: releaseRun(pull.merge_commit_sha, { conclusion: "failure" }),
      jobs: [],
    },
    allowLegacy: true,
  }).eligible, false);
});

test("released-image detection requires a matching revision and prerelease tag", () => {
  const revision = "a".repeat(40);
  assert.equal(policy.hasReleasedImage([
    { imageRevision: revision, tags: ["v2.6.4-rc.1"] },
  ], revision), true);
  assert.equal(policy.hasReleasedImage([
    { imageRevision: "b".repeat(40), tags: ["v2.6.4-rc.1"] },
  ], revision), false);
  assert.equal(policy.hasReleasedImage([
    { imageRevision: revision, tags: ["v2.6.4"] },
  ], revision), false);
});

test("cleanup target resolution is fenced to the intended trigger", async () => {
  const pull = { number: 42, state: "closed", merged_at: null };
  const api = {
    pull: async (number) => number === 42 ? pull : null,
  };
  const direct = await policy.resolveTargets(api, { pull_request: { number: 42 } }, [], {
    GITHUB_EVENT_NAME: "pull_request_target",
  });
  assert.deepEqual(direct.map(({ number }) => number), [42]);

  const mergeSha = "c".repeat(40);
  const run = releaseRun(mergeSha);
  const merged = mergedPull(42, mergeSha);
  const workflowApi = {
    repository,
    associatedPulls: async () => [merged],
    pull: async () => merged,
    commit: async () => ({ sha: mergeSha, parents: [] }),
    jobs: async () => [],
  };
  const workflow = await policy.resolveTargets(workflowApi, { workflow_run: run }, [], {
    GITHUB_EVENT_NAME: "workflow_run",
  });
  assert.deepEqual(workflow.map(({ number }) => number), [42]);
  assert.equal(workflow[0].release.run, run);

  for (const associatedPulls of [[], [merged, { ...merged, number: 43 }]]) {
    const ambiguous = await policy.resolveTargets({
      ...workflowApi,
      associatedPulls: async () => associatedPulls,
    }, { workflow_run: run }, [], { GITHUB_EVENT_NAME: "workflow_run" });
    assert.deepEqual(ambiguous, []);
  }

  await assert.rejects(
    policy.resolveTargets(api, {}, [], { CLEANUP_PR_NUMBER: "not-a-number" }),
    /CLEANUP_PR_NUMBER must be a positive integer/,
  );

  const manualRelease = releaseRun(mergeSha, { id: 8 });
  const manual = await policy.resolveTargets({
    ...workflowApi,
    releaseRuns: async () => [manualRelease],
    jobs: async () => [],
  }, {}, [], { CLEANUP_PR_NUMBER: "42" });
  assert.deepEqual(manual.map(({ number }) => number), [42]);
  assert.equal(manual[0].release.run, manualRelease);

  const sweep = await policy.resolveTargets({
    pull: async (number) => number === 44 ? null : { ...pull, number },
    releaseRuns: async () => [],
  }, {}, [
    { tags: ["test-42"], previewPr: null },
    { tags: [], previewPr: 43 },
    { tags: ["test-44"], previewPr: null },
  ], { GITHUB_EVENT_NAME: "workflow_run", CLEANUP_MANUAL_SWEEP: "true" });
  assert.deepEqual(sweep.map(({ number, pull: resolved }) => [number, Boolean(resolved)]), [
    [42, true],
    [43, true],
    [44, false],
  ]);
});

test("cleanup revalidation rejects a reopened PR and an incomplete release", () => {
  assert.throws(
    () => policy.validateCleanupState({ pull: { state: "open", merged_at: null }, release: null }),
    /pull request changed state before cleanup/,
  );
  const pull = {
    state: "closed",
    merged_at: "2026-09-20T10:00:00Z",
    merge_commit_sha: "b".repeat(40),
  };
  assert.throws(
    () => policy.validateCleanupState({
      pull,
      release: {
        run: releaseRun(pull.merge_commit_sha, { conclusion: "failure" }),
        jobs: [],
      },
    }),
    /cleanup eligibility changed before deletion/,
  );
  const eligible = policy.validateCleanupState({
    pull: {
      state: "closed",
      merged_at: "2026-09-20T10:00:00Z",
      merge_commit_sha: "e".repeat(40),
    },
    release: {
      run: releaseRun("e".repeat(40)),
      jobs: [
        { name: "Classify release changes", conclusion: "success" },
        { name: "Promote preview image", conclusion: "success" },
      ],
    },
  });
  assert.deepEqual(eligible, { eligible: true, reason: "prerelease publication completed" });
});

test("release failure and incomplete no-release decisions retain the preview", () => {
  const sha = "c".repeat(40);
  const run = releaseRun(sha);
  const classifier = { name: "Classify release changes", conclusion: "success" };
  const noRelease = { name: "No prerelease required", conclusion: "success" };
  const prepared = { name: "Prepare prerelease", conclusion: "success" };
  assert.equal(policy.releaseOutcome({
    run: { ...run, conclusion: "failure" },
    jobs: [classifier],
    mergeCommitSha: sha,
  }).eligible, false);
  assert.deepEqual(policy.releaseOutcome({
    run,
    jobs: [{ name: "Classify release changes", conclusion: "failure" }],
    mergeCommitSha: sha,
  }), {
    eligible: false,
    reason: "the release classifier did not complete successfully",
  });
  assert.deepEqual(policy.releaseOutcome({
    run,
    jobs: [classifier, { name: "Promote preview image", conclusion: "failure" }],
    mergeCommitSha: sha,
  }), {
    eligible: false,
    reason: "a prerelease publication job failed",
  });
  assert.equal(policy.releaseOutcome({
    run,
    jobs: [classifier, { ...prepared, conclusion: "skipped" }, noRelease],
    mergeCommitSha: sha,
  }).eligible, true);
  assert.equal(policy.releaseOutcome({
    run,
    jobs: [classifier, prepared, noRelease],
    mergeCommitSha: sha,
  }).eligible, false);
  assert.equal(policy.releaseOutcome({
    run,
    jobs: [classifier, prepared, { ...noRelease, steps: [
      { name: "Record confirmed no-release decision", conclusion: "success" },
    ] }],
    mergeCommitSha: sha,
  }).eligible, true);
  assert.deepEqual(policy.releaseOutcome({
    run,
    jobs: [classifier, { name: "Promote preview image", conclusion: "success" }, { name: "No prerelease required", conclusion: "success" }],
    mergeCommitSha: sha,
  }), {
    eligible: false,
    reason: "release workflow reported both publication and no-release decisions",
  });
});

test("deletion planning removes preview roots and owned untagged children", () => {
  const versions = [
    { id: 1, name: digest("a"), tags: ["test-42"], children: [digest("b")] },
    { id: 2, name: digest("b"), tags: [], previewPr: 42, children: [] },
    { id: 3, name: digest("c"), tags: ["v2.6.4-rc.9"], children: [digest("d")] },
    { id: 4, name: digest("d"), tags: [], previewPr: null, children: [] },
  ];
  const plan = policy.buildDeletionPlan({ versions, eligiblePrs: new Set([42]), targetPr: 42 });
  assert.deepEqual(plan.actions.map(({ type, versionId }) => [type, versionId]), [["delete", 1], ["delete", 2]]);
  assert.deepEqual(plan.blocked, []);
  assert.ok(plan.protectedDigests.includes(digest("c")));
  assert.ok(plan.protectedDigests.includes(digest("d")));
});

test("orphaned preview manifests and stable roots are handled by the complete graph", () => {
  const versions = [
    { id: 5, name: digest("k"), tags: ["test-42"], children: [digest("m")] },
    { id: 6, name: digest("m"), tags: [], previewPr: 42, children: [] },
    { id: 7, name: digest("n"), tags: [], previewPr: 42, children: [] },
    { id: 8, name: digest("o"), tags: ["latest"], children: [digest("m")] },
  ];
  const plan = policy.buildDeletionPlan({ versions, eligiblePrs: new Set([42]), targetPr: 42 });
  assert.deepEqual(plan.actions.map(({ type, versionId }) => [type, versionId]), [["delete", 5], ["delete", 7]]);
  assert.ok(plan.protectedDigests.includes(digest("o")));
  assert.ok(plan.protectedDigests.includes(digest("m")));
});

test("foreign ownership blocks an otherwise deletable preview graph", () => {
  const plan = policy.buildDeletionPlan({
    versions: [
      { id: 9, name: digest("p"), tags: ["test-42"], children: [digest("q")] },
      { id: 10, name: digest("q"), tags: [], previewPr: 43, children: [] },
    ],
    eligiblePrs: new Set([42]),
    targetPr: 42,
  });
  assert.deepEqual(plan.actions, [{ type: "delete", versionId: 9, digest: digest("p"), tags: ["test-42"] }]);
  assert.deepEqual(plan.blocked, [{ digest: digest("q"), reason: "untagged manifest child is missing or owned by another pull request" }]);
});

test("a refreshed retained tag changes the plan and must prevent deletion", () => {
  const original = [
    { id: 13, name: digest("r"), tags: ["test-42"], children: [digest("s")] },
    { id: 14, name: digest("s"), tags: [], previewPr: 42, children: [] },
  ];
  const before = policy.buildDeletionPlan({ versions: original, eligiblePrs: new Set([42]), targetPr: 42 });
  const changed = policy.buildDeletionPlan({
    versions: original.map((version) => version.id === 13 ? { ...version, tags: ["latest", "test-42"] } : version),
    eligiblePrs: new Set([42]),
    targetPr: 42,
  });
  assert.deepEqual(before.actions.map(({ type, versionId }) => [type, versionId]), [["delete", 13], ["delete", 14]]);
  assert.deepEqual(changed.actions.map(({ type, versionId }) => [type, versionId]), [["detach", 13]]);
});

test("shared test and release tags detach only the selected test alias", () => {
  const versions = [
    { id: 11, name: digest("e"), tags: ["test-42", "v2.6.4-rc.9"], children: [digest("f")] },
    { id: 12, name: digest("f"), tags: [], previewPr: 42, children: [] },
  ];
  const plan = policy.buildDeletionPlan({ versions, eligiblePrs: new Set([42]), targetPr: 42 });
  assert.deepEqual(plan.actions, [{
    type: "detach",
    versionId: 11,
    digest: digest("e"),
    tags: ["test-42"],
  }]);
});

test("detached cleanup deletes generated descendants but protects retained graphs", () => {
  const sourceRoot = digest("s");
  const sourceChild = digest("t");
  const detachedRoot = digest("u");
  const detachedChild = digest("v");
  const detachedGrandchild = digest("w");
  const externalRoot = digest("q");
  const plan = policy.buildDetachedDeletionPlan({
    versions: [
      { id: 51, name: sourceRoot, tags: ["v2.6.4-rc.9"], children: [sourceChild] },
      { id: 52, name: sourceChild, tags: [], children: [] },
      { id: 53, name: detachedRoot, tags: ["test-42"], children: [detachedChild] },
      { id: 54, name: detachedChild, tags: [], children: [detachedGrandchild] },
      { id: 55, name: detachedGrandchild, tags: [], children: [] },
      { id: 56, name: externalRoot, tags: [], children: [detachedChild] },
    ],
    detachedDigest: detachedRoot,
    selectedTags: ["test-42"],
  });
  assert.deepEqual(plan.actions.map(({ versionId }) => versionId), [53]);
  assert.deepEqual(plan.blocked, []);
  assert.ok(plan.protectedDigests.includes(sourceRoot));
  assert.ok(plan.protectedDigests.includes(sourceChild));
  assert.ok(plan.protectedDigests.includes(externalRoot));
  assert.ok(plan.protectedDigests.includes(detachedChild));

  const ordered = policy.buildDetachedDeletionPlan({
    versions: [
      { id: 53, name: detachedRoot, tags: ["test-42"], children: [detachedChild] },
      { id: 54, name: detachedChild, tags: [], children: [detachedGrandchild] },
      { id: 55, name: detachedGrandchild, tags: [], children: [] },
    ],
    detachedDigest: detachedRoot,
    selectedTags: ["test-42"],
  });
  assert.deepEqual(ordered.actions.map(({ versionId }) => versionId), [53, 54, 55]);
});

test("detached cleanup blocks retained tags and plan drift", () => {
  const root = digest("1");
  const child = digest("2");
  const retainedRoot = policy.buildDetachedDeletionPlan({
    versions: [
      { id: 71, name: root, tags: ["test-42", "latest"], children: [child] },
      { id: 72, name: child, tags: [], children: [] },
    ],
    detachedDigest: root,
    selectedTags: ["test-42"],
  });
  assert.deepEqual(retainedRoot.blocked, [{ digest: root, reason: "detached manifest has a retained tag" }]);

  const retainedChild = policy.buildDetachedDeletionPlan({
    versions: [
      { id: 73, name: root, tags: ["test-42"], children: [child] },
      { id: 74, name: child, tags: ["test-42"], children: [] },
    ],
    detachedDigest: root,
    selectedTags: ["test-42"],
  });
  assert.deepEqual(retainedChild.blocked, [{ digest: child, reason: "generated manifest has a retained tag" }]);

  const before = policy.buildDeletionPlan({
    versions: [{ id: 75, name: root, tags: ["test-42"], children: [] }],
    eligiblePrs: new Set([42]),
    targetPr: 42,
  });
  const changed = policy.buildDeletionPlan({
    versions: [{ id: 75, name: root, tags: ["latest", "test-42"], children: [] }],
    eligiblePrs: new Set([42]),
    targetPr: 42,
  });
  assert.throws(() => policy.assertPlanUnchanged(before, changed), /cleanup plan changed before deletion/);
});

test("registry scanning records OCI children and propagates preview ownership", async () => {
  const labels = {
    "io.dense-mem.preview.pr": "42",
    "io.dense-mem.preview.head": "a".repeat(40),
    "io.dense-mem.preview.main": "b".repeat(40),
    "io.dense-mem.preview.run-id": "123",
    "io.dense-mem.preview.run-attempt": "1",
    "org.opencontainers.image.revision": "c".repeat(40),
  };
  const sha = (bytes) => `sha256:${createHash("sha256").update(bytes).digest("hex")}`;
  const configBytes = Buffer.from(JSON.stringify({ config: { Labels: labels } }), "utf8");
  const configDigest = sha(configBytes);
  const childBytes = Buffer.from(JSON.stringify({
    schemaVersion: 2,
    mediaType: "application/vnd.oci.image.manifest.v1+json",
    config: { mediaType: "application/vnd.oci.image.config.v1+json", digest: configDigest, size: configBytes.length },
    layers: [],
  }), "utf8");
  const child = sha(childBytes);
  const rootBytes = Buffer.from(JSON.stringify({
    schemaVersion: 2,
    mediaType: "application/vnd.oci.image.index.v1+json",
    manifests: [{ digest: child, mediaType: "application/vnd.oci.image.manifest.v1+json", platform: { os: "linux", architecture: "amd64" } }],
  }), "utf8");
  const root = sha(rootBytes);

  const registry = new RegistryClient({
    image: "ghcr.io/example/image",
    fetchImpl: async (url) => {
      if (url.endsWith(`/manifests/${root}`)) {
        return new Response(rootBytes, { status: 200, headers: { "Docker-Content-Digest": root } });
      }
      if (url.endsWith(`/manifests/${child}`)) {
        return new Response(childBytes, { status: 200, headers: { "Docker-Content-Digest": child } });
      }
      if (url.endsWith(`/blobs/${configDigest}`)) {
        return new Response(configBytes, { status: 200 });
      }
      throw new Error(`unexpected registry URL: ${url}`);
    },
  });
  const versions = [
    { id: 61, digest: root, tags: ["test-42"] },
    { id: 62, digest: child, tags: [] },
  ];
  await registry.scanVersions(versions);
  assert.deepEqual(versions[0].children, [child]);
  assert.equal(versions[1].previewPr, 42);
  assert.equal(versions[0].previewPr, 42);
  assert.equal(versions[0].imageRevision, labels["org.opencontainers.image.revision"]);
});

test("release history pagination is shared across a cleanup invocation", async () => {
  const api = new policy.GitHubApi({ apiUrl: "https://api.github.com", token: "test", repository: "markhuangai/dense-mem" });
  let calls = 0;
  api.paged = async () => {
    calls += 1;
    return [];
  };
  await Promise.all([api.releaseRuns(), api.releaseRuns(), api.releaseRuns()]);
  assert.equal(calls, 1);
});

test("release target resolution skips failed reruns in favor of a complete receipt", async () => {
  const mergeCommitSha = "d".repeat(40);
  const failedRerun = releaseRun(mergeCommitSha, {
    id: 12,
    conclusion: "failure",
  });
  const successfulNoRelease = releaseRun(mergeCommitSha, {
    id: 11,
    run_attempt: 2,
  });
  const api = {
    repository,
    releaseRuns: async () => [failedRerun, successfulNoRelease],
    jobs: async (runId, attempt) => {
      assert.equal(runId, successfulNoRelease.id);
      assert.equal(attempt, 2);
      return [
        { name: "Classify release changes", conclusion: "success" },
        { name: "Prepare prerelease", conclusion: "skipped" },
        { name: "No prerelease required", conclusion: "success" },
      ];
    },
  };
  const receipt = await policy.releaseForPull(api, {
    merged_at: "2026-09-20T10:00:00Z",
    merge_commit_sha: mergeCommitSha,
  });
  assert.equal(receipt.run.id, successfulNoRelease.id);
});

test("detached manifests retain synthetic preview ownership for retry discovery", async () => {
  const source = digest("a");
  const detached = digest("b");
  const calls = [];
  const registry = new RegistryClient({
    image: "ghcr.io/example/image",
    fetchImpl: async (_url, init) => {
      assert.equal(init.method, "HEAD");
      return new Response(null, { status: 200, headers: { "Docker-Content-Digest": detached } });
    },
  });
  registry.runRegctl = async (args) => {
    calls.push(args);
    return "";
  };
  assert.equal(await registry.detachTag(source, "test-42", "42-123"), detached);
  const mod = calls.find((args) => args[0] === "image");
  assert.deepEqual(mod.slice(-12), [
    "--label", "io.dense-mem.preview.pr=42",
    "--label", "io.dense-mem.preview.head=cleanup-42-123",
    "--label", "io.dense-mem.preview.main=cleanup-42-123",
    "--label", "io.dense-mem.preview.run-id=42-123",
    "--label", "io.dense-mem.preview.run-attempt=1",
    "--label", "org.opencontainers.image.version=cleanup-42-123",
  ]);

  await assert.rejects(
    registry.detachTag(source, "latest", "42-124"),
    /cannot detach a non-preview tag/,
  );
  const unchanged = new RegistryClient({
    image: "ghcr.io/example/image",
    fetchImpl: async () => new Response(null, { status: 200, headers: { "Docker-Content-Digest": source } }),
  });
  unchanged.runRegctl = async () => "";
  await assert.rejects(
    unchanged.detachTag(source, "test-42", "42-125"),
    /did not create a new manifest/,
  );
});

test("preview run polling paginates only active workflow statuses", async () => {
  const api = new policy.GitHubApi({ apiUrl: "https://api.github.com", token: "test", repository: "markhuangai/dense-mem" });
  const paths = [];
  api.paged = async (path) => {
    paths.push(path);
    const status = new URL(`https://api.github.com${path}`).searchParams.get("status");
    return [{ id: status, status }];
  };
  const runs = await api.previewRuns();
  assert.deepEqual(paths.map((path) => new URL(`https://api.github.com${path}`).searchParams.get("status")).sort(), [
    "in_progress", "pending", "queued", "requested", "waiting",
  ].sort());
  assert.equal(runs.length, 5);
});

test("manual target fanout stays within its concurrency bound", async () => {
  let active = 0;
  let peak = 0;
  await policy.mapWithConcurrency(Array.from({ length: 20 }, (_, index) => index), 3, async () => {
    active += 1;
    peak = Math.max(peak, active);
    await new Promise((resolve) => setTimeout(resolve, 1));
    active -= 1;
  });
  assert.equal(peak, 3);
});

test("cleanup waits for active preview publication before rescanning", async () => {
  let reads = 0;
  let jobs = 0;
  const sleeps = [];
  await policy.waitForPreviewQuiescence({
    previewRuns: async () => {
      reads += 1;
      return [{ id: 7, display_title: "PR test image: PR #42", status: "in_progress" }];
    },
    jobs: async () => [{
      name: "Publish trusted preview",
      status: reads === 1 ? "in_progress" : "completed",
      conclusion: reads === 1 ? null : "success",
    }],
  }, [42], { maxPolls: 3, pollMilliseconds: 0, sleep: async (milliseconds) => { sleeps.push(milliseconds); } });
  assert.equal(reads, 2);
  assert.deepEqual(sleeps, [0]);
});

test("cleanup does not wait for production E2E after publication", async () => {
  let jobs = 0;
  await policy.waitForPreviewQuiescence({
    previewRuns: async () => [{ id: 8, display_title: "PR test image: PR #42", status: "in_progress" }],
    jobs: async () => {
      jobs += 1;
      return [
        { name: "Build untrusted preview", status: "completed", conclusion: "success" },
        { name: "Publish trusted preview", status: "completed", conclusion: "success" },
        { name: "Run production-image E2E", status: "in_progress" },
      ];
    },
  }, [42], { maxPolls: 3, pollMilliseconds: 0 });
  assert.equal(jobs, 1);
});

test("cleanup does not wait after a failed preview build", async () => {
  let sleeps = 0;
  await policy.waitForPreviewQuiescence({
    previewRuns: async () => [{ id: 10, display_title: "PR test image: PR #42", status: "in_progress" }],
    jobs: async () => [{ name: "Build untrusted preview", status: "completed", conclusion: "failure" }],
  }, [42], { maxPolls: 3, pollMilliseconds: 0, sleep: async () => { sleeps += 1; } });
  assert.equal(sleeps, 0);
});

test("preview quiescence backs off to a five-minute polling cap", async () => {
  let reads = 0;
  let clock = 0;
  const delays = [];
  await assert.rejects(
    policy.waitForPreviewQuiescence({
      previewRuns: async () => {
        reads += 1;
        return [{ id: 9, display_title: "PR test image: PR #42", status: "in_progress" }];
      },
      jobs: async () => [
        { name: "Build untrusted preview", status: "in_progress" },
        { name: "Publish trusted preview", status: "queued" },
      ],
    }, [42], {
      sleep: async (milliseconds) => { delays.push(milliseconds); clock += milliseconds; },
      now: () => clock,
    }),
    /preview publication is still active for pull requests: 42/,
  );
  assert.equal(reads, 20);
  assert.deepEqual(delays, [60_000, 120_000, 240_000, ...Array(16).fill(300_000), 180_000]);
});

test("preview quiescence deadline includes API time and fails closed", async () => {
  let clock = 0;
  let reads = 0;
  await assert.rejects(
    policy.waitForPreviewQuiescence({
      previewRuns: async () => {
        reads += 1;
        clock = 101;
        return [{ id: 11, display_title: "PR test image: PR #42", status: "in_progress" }];
      },
      jobs: async () => [],
    }, [42], {
      maxPolls: 20,
      maxWaitMilliseconds: 100,
      now: () => clock,
      sleep: async () => {},
    }),
    /preview publication is still active for pull requests: 42/,
  );
  assert.equal(reads, 1);
});

test("preview quiescence deadline includes job API time", async () => {
  let clock = 0;
  let reads = 0;
  await assert.rejects(
    policy.waitForPreviewQuiescence({
      previewRuns: async () => [{ id: 12, display_title: "PR test image: PR #42", status: "in_progress" }],
      jobs: async () => {
        reads += 1;
        clock = 101;
        return [{ name: "Publish trusted preview", status: "completed", conclusion: "success" }];
      },
    }, [42], {
      maxWaitMilliseconds: 100,
      now: () => clock,
      sleep: async () => {},
    }),
    /preview publication is still active for pull requests: 42/,
  );
  assert.equal(reads, 1);
});

test("preview quiescence fails closed before returning after the deadline", async () => {
  let nowCalls = 0;
  await assert.rejects(
    policy.waitForPreviewQuiescence({
      previewRuns: async () => [{ id: 15, display_title: "PR test image: PR #42", status: "in_progress" }],
      jobs: async () => [{ name: "Publish trusted preview", status: "completed", conclusion: "success" }],
    }, [42], {
      maxWaitMilliseconds: 100,
      now: () => (nowCalls++ >= 4 ? 101 : 0),
      sleep: async () => {},
    }),
    /preview publication is still active for pull requests: 42/,
  );
});

test("preview quiescence observes a newly appearing preview rerun", async () => {
  let reads = 0;
  let jobs = 0;
  await policy.waitForPreviewQuiescence({
    previewRuns: async () => {
      reads += 1;
      if (reads < 3) {
        return [{ id: reads === 1 ? 13 : 14, display_title: "PR test image: PR #42", status: "in_progress" }];
      }
      return [];
    },
    jobs: async () => {
      jobs += 1;
      return [{ name: "Publish trusted preview", status: "in_progress" }];
    },
  }, [42], { maxPolls: 3, pollMilliseconds: 0, sleep: async () => {} });
  assert.equal(reads, 3);
  assert.equal(jobs, 2);
});

test("preview quiescence fails through the production GitHub API on a polling error", async () => {
  const api = new policy.GitHubApi({ apiUrl: "https://api.github.com", token: "test", repository: "markhuangai/dense-mem" });
  const originalFetch = globalThis.fetch;
  globalThis.fetch = async () => new Response("temporary outage", { status: 503 });
  try {
    await assert.rejects(
      policy.waitForPreviewQuiescence(api, [42], { maxPolls: 1, pollMilliseconds: 0 }),
      /GitHub API 503 for .*pr-test-image\.yml\/runs/,
    );
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("preview quiescence bounds 100 matching runs to 2,100 production API requests", async () => {
  const api = new policy.GitHubApi({ apiUrl: "https://api.github.com", token: "test", repository: "markhuangai/dense-mem" });
  const originalFetch = globalThis.fetch;
  let requests = 0;
  let clock = 0;
  globalThis.fetch = async (url) => {
    requests += 1;
    const parsed = new URL(url);
    if (/\/actions\/runs\/\d+\/jobs$/.test(parsed.pathname)) {
      return new Response(JSON.stringify([{ name: "Publish trusted preview", status: "in_progress" }]), { status: 200 });
    }
    if (parsed.pathname.includes("/actions/workflows/pr-test-image.yml/runs")) {
      const status = parsed.searchParams.get("status");
      const offset = ["queued", "in_progress", "waiting", "requested", "pending"].indexOf(status) * 20;
      const workflow_runs = Array.from({ length: 20 }, (_, index) => ({
        id: 1_000 + offset + index,
        display_title: `PR test image: PR #${(offset + index) % 2 === 0 ? 42 : 43}`,
        status: "in_progress",
      }));
      return Response.json({ total_count: workflow_runs.length, workflow_runs });
    }
    throw new Error(`unexpected request: ${url}`);
  };
  try {
    await assert.rejects(
      policy.waitForPreviewQuiescence(api, [42, 43], {
        now: () => clock,
        sleep: async (milliseconds) => { clock += milliseconds; },
      }),
      /preview publication is still active for pull requests: 42, 43/,
    );
  } finally {
    globalThis.fetch = originalFetch;
  }
  assert.equal(requests, 2_100);
});

test("preview run polling uses production pagination for each active status", async () => {
  const api = new policy.GitHubApi({ apiUrl: "https://api.github.com", token: "test", repository: "markhuangai/dense-mem" });
  const originalFetch = globalThis.fetch;
  const pages = [];
  globalThis.fetch = async (url) => {
    const parsed = new URL(url);
    pages.push(parsed.searchParams.get("status") + ":" + parsed.searchParams.get("page"));
    const page = Number(parsed.searchParams.get("page"));
    const offset = ["queued", "in_progress", "waiting", "requested", "pending"].indexOf(parsed.searchParams.get("status")) * 100;
    const workflow_runs = page === 1
      ? Array.from({ length: 100 }, (_, index) => ({ id: offset + index, status: parsed.searchParams.get("status") }))
      : [];
    return Response.json({ total_count: 100, workflow_runs });
  };
  try {
    const runs = await api.previewRuns();
    assert.equal(runs.length, 500);
  } finally {
    globalThis.fetch = originalFetch;
  }
  assert.equal(pages.length, 10);
  assert.equal(pages.filter((page) => page.endsWith(":2")).length, 5);
});

test("retained tags and unknown untagged children block destructive cleanup", () => {
  const versions = [
    { id: 21, name: digest("g"), tags: ["test-42"], children: [digest("h")] },
    { id: 22, name: digest("h"), tags: [], previewPr: null, children: [] },
  ];
  const plan = policy.buildDeletionPlan({ versions, eligiblePrs: new Set([42]), targetPr: 42 });
  assert.deepEqual(plan.actions, [{ type: "delete", versionId: 21, digest: digest("g"), tags: ["test-42"] }]);
  assert.deepEqual(plan.blocked, [{ digest: digest("h"), reason: "untagged manifest child is missing or owned by another pull request" }]);
});

test("batch limits fail closed", () => {
  const versions = [
    { id: 31, name: digest("i"), tags: ["test-42"], children: [] },
    { id: 32, name: digest("j"), tags: ["test-43"], children: [] },
  ];
  const plan = policy.buildDeletionPlan({ versions, eligiblePrs: new Set([42, 43]), maxActions: 1 });
  assert.deepEqual(plan.actions, []);
  assert.match(plan.blocked[0].reason, /batch limit/);
  assert.deepEqual(policy.aggregateBatch({ plans: [{ actions: [{}, {}] }, { actions: [{}] }], maxActions: 2 }), {
    total: 3,
    allowed: false,
  });
  assert.deepEqual(policy.aggregateBatch({
    plans: [
      { actions: [{}, {}], blocked: [{ reason: "retained child" }], cost: 2 },
      { actions: [{}], blocked: [], cost: 1 },
    ],
    maxActions: 1,
  }), {
    total: 1,
    allowed: true,
  });
});

function cleanupFixture({
  pulls,
  history,
  versions,
  runs = [],
  jobs = [],
  tags = [],
  packageName = "dense-mem-preview",
  packageMode = "preview",
  releaseRegistry = null,
  registry = { scanVersions() {} },
}) {
  const deleted = [];
  let inventoryReads = 0;
  let tagsReads = 0;
  const api = {
    repository,
    pull: async (number) => pulls.find((pull) => pull.number === number),
    releaseRuns: async () => runs,
    tags: async () => {
      tagsReads += 1;
      return tags;
    },
    jobs: async () => jobs,
    versions: async () => {
      inventoryReads += 1;
      return versions.filter(({ id }) => !deleted.includes(id));
    },
    commit: async (ref) => {
      const index = ref === "main" ? 0 : history.indexOf(ref);
      assert.ok(index >= 0, `unexpected history ref ${ref}`);
      return { sha: history[index], parents: history[index + 1] ? [{ sha: history[index + 1] }] : [] };
    },
    associatedPulls: async (sha) => pulls.filter(({ merge_commit_sha }) => merge_commit_sha === sha),
    compare: async (base, head) => {
      const baseIndex = history.indexOf(base);
      const headIndex = head === "main" ? 0 : history.indexOf(head);
      return {
        status: baseIndex < 0 || headIndex < 0 ? "diverged" : baseIndex === headIndex ? "identical" : baseIndex > headIndex ? "ahead" : "behind",
        merge_base_commit: { sha: history[Math.max(baseIndex, headIndex)] },
      };
    },
    previewRuns: async () => [],
    activeReleaseRuns: async () => [],
    deleteVersion: async (name, id) => {
      assert.equal(name, packageName);
      assert.ok(versions.some((version) => version.id === id) && !deleted.includes(id));
      deleted.push(id);
    },
  };
  return {
    api,
    deleted,
    inventoryReads: () => inventoryReads,
    tagsReads: () => tagsReads,
    run: (eventName, event = {}, environment = {}, options = {}) => policy.cleanupImages({
      api,
      registry,
      releaseRegistry,
      packageName,
      packageMode,
      event,
      environment: { GITHUB_EVENT_NAME: eventName, ...environment },
      ...options,
    }),
  };
}

const rehearsalFailureMerge = "0fbc11327b82422de2c3c1b2470c44cee8ddff2f";
const nextFailedMerge = "bf020f5540a45dd54ccd87e8240e95f438268f22";
const interveningPush = "62bd9515f17935f64147dd75645e0f5027663d5d";
const firstFailedPull = mergedPull(855, rehearsalFailureMerge);
const nextFailedPull = mergedPull(857, nextFailedMerge, "2026-11-28T11:18:34Z");

function rehearsalFailures(history, versions) {
  return cleanupFixture({
    history,
    versions,
    pulls: [firstFailedPull, nextFailedPull].filter(({ merge_commit_sha }) => history.includes(merge_commit_sha)),
    runs: [
      releaseRun(rehearsalFailureMerge, { id: 46102965063, conclusion: "failure" }),
      releaseRun(nextFailedMerge, { id: 46141176833, conclusion: "failure" }),
    ],
  });
}

test("the next merged PR retires an older failed preview while keeping its own retry image", async () => {
  const firstVersion = { id: 85, digest: digest("a"), tags: ["test-855"] };
  const secondVersion = { id: 87, digest: digest("b"), tags: ["test-857"] };
  const pending = rehearsalFailures([rehearsalFailureMerge], [firstVersion]);
  const [waiting] = await pending.run("workflow_run", { workflow_run: await pending.api.releaseRuns().then(([run]) => run) });
  assert.equal(waiting.status, "retained");
  assert.deepEqual(pending.deleted, []);

  const superseded = rehearsalFailures([nextFailedMerge, rehearsalFailureMerge], [firstVersion, secondVersion]);
  const [oldResult, newResult] = await superseded.run("pull_request_target", { pull_request: { number: 857 } });
  assert.equal(oldResult.status, "cleaned");
  assert.equal(oldResult.mergeSha, rehearsalFailureMerge);
  assert.deepEqual(oldResult.supersededBy, { pr: 857, mergeSha: nextFailedMerge });
  assert.equal(oldResult.releaseRun.id, 46102965063);
  assert.equal(newResult.status, "retained");
  assert.deepEqual(superseded.deleted, [firstVersion.id]);
});

test("schedule walks past a direct push and requires a newer merged PR even for an old no-release receipt", async () => {
  const versions = [
    { id: 87, digest: digest("a"), tags: ["test-857"] },
    { id: 99, digest: digest("z"), tags: ["v2.8.1"] },
  ];
  const laterSha = "d52267c82c199438068ee0df2dc976b4036e5834";
  const laterPull = mergedPull(861, laterSha, "2026-11-28T20:00:48Z");
  const history = [interveningPush, nextFailedMerge];
  const pulls = [nextFailedPull];
  const fixture = cleanupFixture({
    pulls, history, versions,
    runs: [releaseRun(nextFailedMerge)],
    jobs: [
      { name: "Classify release changes", conclusion: "success" },
      { name: "Prepare prerelease", conclusion: "success" },
      { name: "No prerelease required", conclusion: "success" },
    ],
  });
  const [retained] = await fixture.run("schedule");
  assert.equal(retained.status, "retained");
  assert.match(retained.reason, /advance of main/);
  assert.deepEqual(fixture.deleted, []);

  pulls.push(laterPull);
  history.unshift(laterSha);
  const compare = fixture.api.compare;
  fixture.api.compare = async (base, head) => base === nextFailedMerge
    ? { status: "diverged", merge_base_commit: { sha: nextFailedMerge } } : compare(base, head);
  const [diverged] = await fixture.run("schedule");
  assert.equal(diverged.status, "retained");
  assert.deepEqual(fixture.deleted, []);

  fixture.api.compare = compare;
  const [cleaned] = await fixture.run("schedule");
  assert.equal(cleaned.status, "cleaned");
  assert.deepEqual(cleaned.supersededBy, { pr: 861, mergeSha: laterSha });
  assert.deepEqual(fixture.deleted, [87]);
});

test("fresh activity delays deletion even after an older PR qualifies", async () => {
  for (const consumer of ["publisher", "release", "unknown"]) {
    const fixture = rehearsalFailures([nextFailedMerge, rehearsalFailureMerge], [
      { id: 85, digest: digest("a"), tags: ["test-855"] },
      { id: 99, digest: digest("z"), tags: ["v2.8.1"] },
    ]);
    const activeAttempt = { id: 42, run_attempt: 2, status: "queued", conclusion: null };
    if (consumer === "publisher") {
      fixture.api.previewRuns = async () => {
        assert.ok(fixture.inventoryReads() > 1);
        return [{ ...activeAttempt, display_title: "PR test image: PR #855" }];
      };
    } else {
      fixture.api.activeReleaseRuns = async () => {
        assert.ok(fixture.inventoryReads() > 1);
        if (consumer === "unknown") throw new Error("could not read active workflows");
        return [releaseRun(rehearsalFailureMerge, activeAttempt)];
      };
    }
    const [result] = await fixture.run("schedule");
    assert.equal(result.status, "deferred");
    if (consumer === "unknown") assert.match(result.reason, /could not verify workflow activity/);
    else assert.deepEqual(result.activeRun, { id: 42, attempt: 2, status: "queued", conclusion: null });
    assert.deepEqual(fixture.deleted, []);

    fixture.api.previewRuns = async () => [];
    fixture.api.activeReleaseRuns = async () => [];
    const [resolved] = await fixture.run("schedule");
    assert.equal(resolved.status, "cleaned");
    assert.deepEqual(fixture.deleted, [85]);
  }
});

test("automatic sweeps make progress within the cap while an oversized manual batch stays intact", async () => {
  const versions = [];
  for (const [number, count] of [[10, 199], [11, 2], [12, 1], [13, 201]]) {
    for (let index = 0; index < count; index += 1) {
      const id = versions.length + 1;
      versions.push({
        id, digest: `sha256:${id.toString(16).padStart(64, "0")}`, previewPr: number,
        tags: index === 0 ? [`test-${number}`] : [],
      });
    }
  }
  const pulls = [10, 11, 12, 13, 14].map((number) => mergedPull(number, number.toString(16).repeat(40)));
  const fixture = cleanupFixture({ pulls, history: pulls.map(({ merge_commit_sha }) => merge_commit_sha).reverse(), versions });
  const manual = await fixture.run("workflow_run", {}, { CLEANUP_MANUAL_SWEEP: "true" });
  assert.deepEqual(manual.map(({ status }) => status), ["blocked", "blocked", "blocked", "blocked"]);
  assert.match(manual[0].reason, /manual batch contains 202 versions/);
  assert.deepEqual(fixture.deleted, []);

  const automatic = await fixture.run("schedule");
  assert.deepEqual(automatic.map(({ status }) => status), ["cleaned", "deferred", "cleaned", "blocked"]);
  assert.match(automatic[1].reason, /needs 2 versions; 1 remain/);
  assert.match(automatic[3].reason, /contains 201 versions/);
  assert.deepEqual(fixture.deleted, [...Array.from({ length: 199 }, (_, index) => index + 1), 202]);

  const recovery = await fixture.run("schedule");
  assert.deepEqual(recovery.map(({ status }) => status), ["cleaned", "blocked"]);
  assert.deepEqual(fixture.deleted.slice(200), [200, 201]);
});

function evaluateCondition(value, context) {
  const expression = value.replace(/^\$\{\{\s*|\s*\}\}$/g, "")
    .replace(/needs\.([a-z-]+)(?=\.)/g, 'needs["$1"]');
  return new Function(...Object.keys(context), `return (${expression});`)(...Object.values(context));
}

test("the workflow gate accepts trusted completions and authorizes artifacts only for main dispatches", async () => {
  const workflow = await readWorkflow("pr-image-cleanup.yml");
  assert.deepEqual(workflow.on.workflow_run.branches, ["main"]);
  const cleanup = workflowJob(workflow, "cleanup");
  const getStep = (name) => cleanup.steps.find((step) => step.name === name);
  const run = releaseRun(rehearsalFailureMerge);
  const request = { ...run, path: requestPath, event: "workflow_dispatch", name: "Request PR image cleanup" };
  const context = { github: { event_name: "workflow_run", event: { repository: run.repository } } };
  for (const [upstream, expected] of [
    [run, true], [{ ...run, conclusion: "failure" }, true], [request, true],
    [{ ...request, head_branch: "feature" }, false], [{ ...request, conclusion: "failure" }, false],
    [{ ...request, event: "push" }, false], [{ ...run, path: ".github/workflows/another.yml" }, false],
    [{ ...request, head_repository: { id: 456 } }, false], [{ ...run, repository: { id: 456 } }, false],
  ]) {
    context.github.event.workflow_run = upstream;
    assert.equal(evaluateCondition(cleanup.if, context), expected);
    const env = { MANUAL_REQUEST: String(evaluateCondition(cleanup.env.MANUAL_REQUEST, context)) };
    const download = getStep("Download manual cleanup request");
    const parse = getStep("Resolve manual cleanup request");
    const admin = getStep("Require admin for destructive manual cleanup");
    assert.equal(expected && evaluateCondition(download.if, { env }), upstream === request);
    assert.equal(expected && evaluateCondition(parse.if, { env }), upstream === request);
    for (const dry_run of ["true", "false"]) {
      const steps = { request: { outputs: { dry_run } } };
      assert.equal(expected && evaluateCondition(admin.if, { env, steps }), upstream === request && dry_run === "false");
    }
  }
});

test("the release workflow only confirms an intentional no-release result", async () => {
  const release = await readWorkflow("release-rc.yml");
  const noRelease = workflowJob(release, "no-release");
  assert.equal(noRelease.steps[0].name, "Record confirmed no-release decision");
  for (const [should_release, result, should_publish, tag, expected] of [
    ["false", "skipped", "", "", true],
    ["true", "skipped", "", "", false],
    ["true", "success", "false", "v2.9.1", true],
    ["true", "success", "false", "", false],
    ["true", "failure", "false", "", false],
    ["true", "success", "true", "v2.9.2-rc.1", false],
  ]) {
    const needs = {
      "classify-release": { result: "success", outputs: { should_release } },
      "prepare-prerelease": { result, outputs: { should_publish, tag } },
    };
    assert.equal(evaluateCondition(noRelease.if, { always: () => true, needs }), expected);
  }
});

test("workflow is trusted, event-fenced, dry-run capable, and registered in CI", async () => {
  const [workflow, request, release, ci] = await Promise.all([
    readFile(new URL("../../.github/workflows/pr-image-cleanup.yml", import.meta.url), "utf8"),
    readFile(new URL("../../.github/workflows/pr-image-cleanup-request.yml", import.meta.url), "utf8"),
    readFile(new URL("../../.github/workflows/release-rc.yml", import.meta.url), "utf8"),
    readFile(new URL("../../.github/workflows/ci-shared.yml", import.meta.url), "utf8"),
  ]);
  assert.match(workflow, /pull_request_target:/);
  assert.match(workflow, /types: \[closed\]/);
  assert.match(workflow, /schedule:\n    - cron: "\*\/15 \* \* \* \*"/);
  assert.match(workflow, /workflow_run:/);
  assert.match(workflow, /Request PR image cleanup/);
  assert.match(workflow, /group: pr-test-image-cleanup/);
  assert.match(workflow, /queue: max/);
  assert.doesNotMatch(workflow, /^\s+workflow_dispatch:/m);
  assert.match(request, /workflow_dispatch:/);
  assert.match(request, /default: true/);
  assert.match(request, /allow_legacy:/);
  assert.match(request, /retention-days: 14/);
  assert.doesNotMatch(request, /packages: write/);
  assert.match(workflow, /packages: write/);
  assert.match(workflow, /persist-credentials: false/);
  assert.match(workflow, /ref: main/);
  assert.match(workflow, /ref: \$\{\{ github\.workflow_sha \}\}/);
  assert.match(workflow, /bash \.ci-workflow\/\.github\/scripts\/install-regctl\.sh/);
  assert.match(workflow, /CLEANUP_BATCH_LIMIT: "200"/);
  assert.match(workflow, /CLEANUP_ALLOW_LEGACY/);
  assert.match(workflow, /CLEANUP_PACKAGE_MODE/);
  assert.match(workflow, /actions\/setup-node@v7/);
  assert.match(workflow, /node-version: 24/);
  assert.match(workflow, /package-manager-cache: false/);
  assert.match(workflow, /timeout-minutes: 100/);
  assert.match(workflow, /triggering_actor/);
  assert.match(workflow, /github\.triggering_actor/);
  assert.match(release, /run-name: "Release prerelease: \$\{\{ github\.event\.workflow_run\.head_sha \}\}"/);
  assert.match(release, /name: No prerelease required/);
  assert.match(release, /needs:\n      - classify-release\n      - prepare-prerelease/);
  assert.match(release, /needs\.prepare-prerelease\.outputs\.should_publish == 'false'/);
  assert.ok(ci.includes(sharedRegressionsCommand));
  assert.ok((await readSharedRegressions()).includes("tests/uat/pr_image_cleanup.test.mjs"));
  assert.ok((await readSharedRegressions()).includes("tests/uat/oci_registry_client.test.mjs"));
  assert.match(ci, /node --test tests\/uat\/pr_image_cleanup_registry\.test\.mjs/);

  const parsedRequest = await readWorkflow("pr-image-cleanup-request.yml");
  const pkgInput = parsedRequest.on.workflow_dispatch.inputs.package;
  assert.equal(pkgInput.type, "choice");
  assert.equal(pkgInput.default, "preview");
  assert.equal(pkgInput.required, true);
  assert.deepEqual(pkgInput.options, ["preview", "legacy"]);
});

test("package mode defaults to preview and restricts legacy cleanup to manual requests", () => {
  assert.equal(policy.resolvePackageMode({ GITHUB_EVENT_NAME: "schedule" }), "preview");
  assert.equal(policy.resolvePackageMode({ GITHUB_EVENT_NAME: "schedule", CLEANUP_PACKAGE_MODE: "preview" }), "preview");
  assert.equal(
    policy.resolvePackageMode({ GITHUB_EVENT_NAME: "workflow_run", CLEANUP_MANUAL_SWEEP: "true", CLEANUP_PACKAGE_MODE: "legacy" }),
    "legacy",
  );
  assert.equal(
    policy.resolvePackageMode({ GITHUB_EVENT_NAME: "workflow_dispatch", CLEANUP_PACKAGE_MODE: "legacy" }),
    "legacy",
  );
  for (const env of [
    { GITHUB_EVENT_NAME: "schedule", CLEANUP_PACKAGE_MODE: "legacy" },
    { GITHUB_EVENT_NAME: "pull_request_target", CLEANUP_PACKAGE_MODE: "legacy" },
    { GITHUB_EVENT_NAME: "workflow_run", CLEANUP_PACKAGE_MODE: "legacy" },
  ]) {
    assert.throws(() => policy.resolvePackageMode(env), /legacy package cleanup requires a manual cleanup request/);
  }
  for (const invalid of ["invalid", "all", "false"]) {
    assert.throws(
      () => policy.resolvePackageMode({ GITHUB_EVENT_NAME: "workflow_dispatch", CLEANUP_PACKAGE_MODE: invalid }),
      /CLEANUP_PACKAGE_MODE must be preview or legacy/,
    );
  }
});

test("Resolve manual cleanup request step parses package strictly and rejects non-string JSON values", async (t) => {
  const workflow = await readWorkflow("pr-image-cleanup.yml");
  const cleanup = workflowJob(workflow, "cleanup");
  const step = cleanup.steps.find((candidate) => candidate.name === "Resolve manual cleanup request");
  const dir = await mkdtemp(join(tmpdir(), "dense-mem-cleanup-req-parse-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const requestDir = join(dir, "request");
  await mkdir(requestDir, { recursive: true });
  const requestFile = join(requestDir, "request.json");

  const runParse = async (payload) => {
    await writeFile(requestFile, JSON.stringify(payload));
    const output = join(dir, "output");
    await writeFile(output, "");
    await execFileAsync("bash", ["-euo", "pipefail", "-c", step.run], {
      env: { ...process.env, RUNNER_TEMP: dir, REQUEST_FILE: requestFile, GITHUB_OUTPUT: output },
    });
    return Object.fromEntries(
      (await readFile(output, "utf8")).trim().split("\n").filter(Boolean).map((line) => line.split("=")),
    );
  };

  const missingPackage = await runParse({ dry_run: true, pr_number: "", allow_legacy: false });
  assert.equal(missingPackage.package, "preview");
  const legacyPackage = await runParse({ dry_run: true, pr_number: "", allow_legacy: false, package: "legacy" });
  assert.equal(legacyPackage.package, "legacy");
  for (const bad of [false, null, 123, "dense-mem", "invalid"]) {
    await assert.rejects(
      runParse({ dry_run: true, pr_number: "", allow_legacy: false, package: bad }),
      (error) => error.code !== 0 && /manual cleanup request has an invalid package value/.test(`${error.stdout}${error.stderr}`),
    );
  }
});

test("initial 404 package absence exits cleanly while mid-run refresh 404 fails closed", async () => {
  const notFound = Object.assign(new Error("not found"), { status: 404 });
  const closedUnmerged = { number: 42, state: "closed", merged_at: null };
  for (const [eventName, event] of [
    ["schedule", {}],
    ["pull_request_target", { pull_request: { number: 42 } }],
  ]) {
    const state = {};
    const fixture = cleanupFixture({ pulls: [closedUnmerged], history: [], versions: [] });
    fixture.api.versions = async () => { throw notFound; };
    const result = await fixture.run(eventName, event, {}, { state });
    assert.deepEqual(result, []);
    assert.equal(state.packageAbsent, true);
  }

  // Mid-run pre-delete refresh 404 must fail closed rather than silently succeeding.
  let reads = 0;
  const midRun = cleanupFixture({
    pulls: [closedUnmerged],
    history: [],
    versions: [
      { id: 1, digest: digest("a"), tags: ["test-42"], children: [] },
      { id: 2, digest: digest("b"), tags: ["v2.8.1"], children: [] },
    ],
  });
  const baseVersions = midRun.api.versions;
  midRun.api.versions = async () => {
    reads += 1;
    if (reads >= 2) throw notFound;
    return baseVersions();
  };
  await assert.rejects(midRun.run("schedule"), (error) => error.status === 404);
});

test("topological delete ordering and proactive final-version leaf retention preserve package integrity", async () => {
  const indexDigest = digest("a");
  const amd64Digest = digest("b");
  const arm64Digest = digest("c");
  // Deliberately supply children BEFORE the parent index to prove topological sort.
  const multiArchVersions = [
    { id: 12, digest: arm64Digest, tags: [], previewPr: 42, children: [] },
    { id: 11, digest: amd64Digest, tags: [], previewPr: 42, children: [] },
    { id: 10, digest: indexDigest, tags: ["test-42"], children: [amd64Digest, arm64Digest] },
  ];
  const plan = policy.buildDeletionPlan({
    versions: multiArchVersions,
    targetPr: 42,
    retainFinalVersion: true,
  });
  assert.deepEqual(plan.actions.map(({ versionId }) => versionId), [10, 11], "must delete parent index before child leaf");
  assert.equal(plan.cost, 2);
  assert.deepEqual(plan.retainedFinalVersion, {
    versionId: 12,
    digest: arm64Digest,
    reason: "final package version retained",
  });

  // planSignature detects retainedFinalVersion drift.
  const withoutRetention = policy.buildDeletionPlan({ versions: multiArchVersions, targetPr: 42, retainFinalVersion: false });
  assert.throws(() => policy.assertPlanUnchanged(plan, withoutRetention), /cleanup plan changed before deletion/);

  // Full cleanupImages lifecycle across 3 sweeps: partially_cleaned -> retained (including dryRun) -> cleaned after PR 43 pushes.
  const closedPull = { number: 42, state: "closed", merged_at: null };
  const openPull = { number: 43, state: "open", merged_at: null };
  const versions = multiArchVersions.map((v) => ({ ...v }));
  const logs = [];
  const state1 = {};
  const fixture = cleanupFixture({ pulls: [closedPull, openPull], history: [], versions });
  const logger = policy.createLogger((line) => logs.push(line));

  const [first] = await fixture.run("schedule", {}, {}, { logger, state: state1 });
  assert.equal(first.status, "partially_cleaned");
  assert.equal(first.reason, "final package version retained");
  assert.deepEqual(fixture.deleted, [10, 11]);
  assert.deepEqual(first.retainedFinalVersion, { versionId: 12, digest: arm64Digest, reason: "final package version retained" });
  assert.equal(state1.finalVersionRetentions.length, 1);
  assert.equal(state1.finalVersionRetentions[0].trigger, "proactive_plan");

  // Second sweep (both real and dryRun) reports retained with zero deletes.
  for (const dryRun of ["false", "true"]) {
    const [again] = await fixture.run("schedule", {}, { CLEANUP_DRY_RUN: dryRun }, { logger });
    assert.equal(again.status, "retained");
    assert.equal(again.reason, "final package version retained");
    assert.equal(again.retainedFinalVersion.versionId, 12);
    assert.deepEqual(fixture.deleted, [10, 11]);
  }

  // Once a newer PR pushes a preview, PR 42's retained leaf is deleted cleanly.
  versions.push({ id: 20, digest: digest("d"), tags: ["test-43"], children: [] });
  const [cleanedOld, retainedNew] = await fixture.run("schedule", {}, {}, { logger });
  assert.equal(cleanedOld.pr, 42);
  assert.equal(cleanedOld.status, "cleaned");
  assert.equal(retainedNew.pr, 43);
  assert.equal(retainedNew.status, "retained");
  assert.deepEqual(fixture.deleted, [10, 11, 12]);

  // Degenerate single flat manifest is also retained rather than hitting HTTP 400.
  const flatFixture = cleanupFixture({
    pulls: [closedPull],
    history: [],
    versions: [{ id: 30, digest: digest("e"), tags: ["test-42"], children: [] }],
  });
  const [flatResult] = await flatFixture.run("schedule");
  assert.equal(flatResult.status, "retained");
  assert.equal(flatResult.reason, "final package version retained");
  assert.deepEqual(flatFixture.deleted, []);

  // Structured stderr diagnostics reconstruct the lifecycle without leaking secrets.
  assert.ok(logs.some((line) => line.startsWith("[pr-image-cleanup] ") && line.includes('"event":"final_version_retained"')));
  assert.ok(logs.some((line) => line.startsWith("[pr-image-cleanup] ") && line.includes('"event":"phase_complete"')));
});

test("delete HTTP 400 retains only when live inventory proves the version is the sole remaining version", async () => {
  const closedPull = { number: 42, state: "closed", merged_at: null };
  const badRequest = Object.assign(new Error("cannot delete last version"), { status: 400 });

  // Verified single-version race 400: sibling vanishes concurrently before DELETE.
  const versions = [
    { id: 1, digest: digest("a"), tags: ["test-42"], children: [] },
    { id: 2, digest: digest("b"), tags: ["test-43"], children: [] },
  ];
  const raceFixture = cleanupFixture({
    pulls: [closedPull, { number: 43, state: "open", merged_at: null }],
    history: [],
    versions,
  });
  raceFixture.api.deleteVersion = async () => {
    versions.splice(1, 1); // Concurrent deletion leaves only version 1.
    throw badRequest;
  };
  const state = {};
  const [raceResult] = await raceFixture.run("schedule", {}, {}, { state });
  assert.equal(raceResult.status, "retained");
  assert.equal(raceResult.reason, "final package version retained");
  assert.equal(raceResult.retainedFinalVersion.versionId, 1);
  assert.equal(state.finalVersionRetentions[0].trigger, "delete_400_verified");

  // Unrelated HTTP 400 when multiple versions remain must be rethrown.
  const unrelatedFixture = cleanupFixture({
    pulls: [closedPull, { number: 43, state: "open", merged_at: null }],
    history: [],
    versions: [
      { id: 1, digest: digest("a"), tags: ["test-42"], children: [] },
      { id: 2, digest: digest("b"), tags: ["test-43"], children: [] },
    ],
  });
  unrelatedFixture.api.deleteVersion = async () => { throw badRequest; };
  await assert.rejects(unrelatedFixture.run("schedule"), (error) => error.status === 400);

  // Detach hitting a final-version 400 race must still verify retained tags before returning.
  const sourceDigest = digest("s");
  const detachedDigest = digest("t");
  const detachVersions = [
    { id: 1, digest: sourceDigest, tags: ["test-42", "v2.9.0-rc.1"], children: [] },
  ];
  let detachedCreated = false;
  const detachRace = cleanupFixture({
    pulls: [closedPull],
    history: [],
    versions: detachVersions,
    packageName: "dense-mem",
    packageMode: "legacy",
    registry: {
      image: "ghcr.io/markhuangai/dense-mem",
      scanVersions() {},
      head: async (ref) => {
        if (ref.endsWith(":test-42")) return sourceDigest;
        // Retained tag moved away after detach!
        return detachedCreated ? digest("m") : sourceDigest;
      },
      detachTag: async () => {
        detachedCreated = true;
        detachVersions[0] = { id: 1, digest: sourceDigest, tags: ["v2.9.0-rc.1"], children: [] };
        detachVersions.push({ id: 2, digest: detachedDigest, tags: ["test-42"], children: [] });
        return detachedDigest;
      },
    },
  });
  detachRace.api.deleteVersion = async () => {
    detachVersions.splice(0, 1); // Only detached version 2 remains.
    throw badRequest;
  };
  await assert.rejects(
    detachRace.run("workflow_run", {}, { CLEANUP_MANUAL_SWEEP: "true", CLEANUP_PACKAGE_MODE: "legacy" }),
    /retained tag v2\.9\.0-rc\.1 no longer points to/,
  );
});

test("lazy O(1) checkReleasedImage works for preview and legacy modes and skips when already eligible", async () => {
  const mergeSha = "a".repeat(40);
  const indexDigest = digest("i");
  const amd64Digest = digest("m");
  const arm64Digest = digest("n");
  const attDigest = digest("o");
  const emptyManifestAttDigest = digest("r");

  const makeReleaseRegistry = ({ armRevision = mergeSha, missing = false } = {}) => ({
    image: "ghcr.io/markhuangai/dense-mem",
    head: async () => {
      if (missing) throw Object.assign(new Error("not found"), { status: 404 });
      return indexDigest;
    },
    manifest: async (ref) => {
      if (ref.endsWith(indexDigest)) {
        return {
          manifests: [
            { digest: amd64Digest, platform: { os: "linux", architecture: "amd64" } },
            { digest: arm64Digest, platform: { os: "linux", architecture: "arm64" } },
            { digest: attDigest, annotations: { "vnd.docker.reference.type": "attestation-manifest" } },
            // Child whose empty/attestation marker is declared inside the child manifest rather than the index descriptor.
            { digest: emptyManifestAttDigest, platform: { os: "linux", architecture: "amd64" } },
          ],
        };
      }
      if (ref.endsWith(emptyManifestAttDigest)) {
        return { config: { mediaType: EMPTY_CONFIG_MEDIA_TYPE, digest: digest("z") } };
      }
      if (ref.endsWith(amd64Digest) || ref.endsWith(arm64Digest)) {
        return { config: { mediaType: "application/vnd.oci.image.config.v1+json", digest: digest("z") } };
      }
      throw new Error(`unexpected child manifest lookup ${ref}`);
    },
    labels: async (ref) => {
      if (ref.endsWith(amd64Digest)) return { "org.opencontainers.image.revision": mergeSha };
      if (ref.endsWith(arm64Digest)) return armRevision ? { "org.opencontainers.image.revision": armRevision } : {};
      throw new Error("attestation or empty child must not have labels inspected");
    },
  });

  // Preview mode: failed release run, lazy O(1) check against dense-mem releaseRegistry passes.
  const pull = mergedPull(42, mergeSha);
  const previewFixture = cleanupFixture({
    pulls: [pull],
    history: [mergeSha],
    versions: [
      { id: 1, digest: digest("p"), tags: ["test-42"], children: [] },
      { id: 2, digest: digest("q"), tags: ["test-99"], children: [] },
    ],
    runs: [releaseRun(mergeSha, { conclusion: "failure" })],
    tags: [{ name: "v2.9.0-rc.1", commit: { sha: mergeSha } }],
    releaseRegistry: makeReleaseRegistry(),
  });
  const [previewResult] = await previewFixture.run("schedule");
  assert.equal(previewResult.status, "cleaned");
  assert.equal(previewResult.releasedImageTag, "v2.9.0-rc.1");
  assert.ok(previewFixture.tagsReads() >= 1);

  // Preview mode must never treat a prerelease tag inside dense-mem-preview inventory as production release evidence.
  const roguePreviewTag = cleanupFixture({
    pulls: [pull],
    history: [mergeSha],
    versions: [
      { id: 1, digest: digest("p"), tags: ["test-42"], children: [] },
      { id: 2, digest: digest("q"), tags: ["v2.9.0-rc.1"], imageRevision: mergeSha, children: [] },
    ],
    runs: [releaseRun(mergeSha, { conclusion: "failure" })],
    tags: [],
    releaseRegistry: makeReleaseRegistry({ missing: true }),
  });
  const [rogueRetained] = await roguePreviewTag.run("schedule");
  assert.equal(rogueRetained.status, "retained");
  assert.deepEqual(roguePreviewTag.deleted, []);

  // Legacy mode: releaseRegistry defaults to registry (dense-mem), works even when skipProtectedConfig skipped release labels.
  const legacyFixture = cleanupFixture({
    pulls: [pull],
    history: [mergeSha],
    versions: [
      { id: 1, digest: digest("p"), tags: ["test-42"], children: [] },
      { id: 2, digest: indexDigest, tags: ["v2.9.0-rc.1"], imageRevision: null, children: [] },
    ],
    runs: [releaseRun(mergeSha, { conclusion: "failure" })],
    tags: [{ name: "v2.9.0-rc.1", commit: { sha: mergeSha } }],
    packageName: "dense-mem",
    packageMode: "legacy",
    registry: { ...makeReleaseRegistry(), scanVersions() {} },
  });
  const [legacyResult] = await legacyFixture.run("workflow_run", {}, { CLEANUP_MANUAL_SWEEP: "true", CLEANUP_PACKAGE_MODE: "legacy" });
  assert.equal(legacyResult.status, "cleaned");
  assert.equal(legacyResult.releasedImageTag, "v2.9.0-rc.1");

  // Mismatched platform revision, unlabeled normal platform child, or 404 retains the preview.
  for (const opts of [{ armRevision: "b".repeat(40) }, { armRevision: null }, { missing: true }]) {
    const mismatch = cleanupFixture({
      pulls: [pull],
      history: [mergeSha],
      versions: [
        { id: 1, digest: digest("p"), tags: ["test-42"], children: [] },
        { id: 2, digest: digest("q"), tags: ["test-99"], children: [] },
      ],
      runs: [releaseRun(mergeSha, { conclusion: "failure" })],
      tags: [{ name: "v2.9.0-rc.1", commit: { sha: mergeSha } }],
      releaseRegistry: makeReleaseRegistry(opts),
    });
    const [retained] = await mismatch.run("schedule");
    assert.equal(retained.status, "retained");
    assert.deepEqual(mismatch.deleted, []);
  }

  // Already-eligible PR (successful release outcome) never queries api.tags().
  const alreadyEligible = cleanupFixture({
    pulls: [pull],
    history: [mergeSha],
    versions: [
      { id: 1, digest: digest("p"), tags: ["test-42"], children: [] },
      { id: 2, digest: digest("q"), tags: ["v2.8.1"], children: [] },
    ],
    runs: [releaseRun(mergeSha)],
    jobs: [
      { name: "Classify release changes", conclusion: "success" },
      { name: "Promote preview image", conclusion: "success" },
    ],
    tags: [{ name: "v2.9.0-rc.1", commit: { sha: mergeSha } }],
    releaseRegistry: makeReleaseRegistry(),
  });
  const [fast] = await alreadyEligible.run("schedule");
  assert.equal(fast.status, "cleaned");
  assert.equal(alreadyEligible.tagsReads(), 0, "checkReleasedImage must remain lazy when already eligible");
});

test("single-target triggers exit early with zero OCI reads when ineligible and quiesce before inventory when eligible", async () => {
  const mergeSha = "e".repeat(40);
  const failedRun = releaseRun(mergeSha, { conclusion: "failure" });
  const merged = mergedPull(42, mergeSha);
  let scanCalls = 0;
  const ineligible = cleanupFixture({
    pulls: [merged],
    history: [mergeSha],
    versions: [{ id: 1, digest: digest("a"), tags: ["test-42"], children: [] }],
    runs: [failedRun],
    registry: { scanVersions() { scanCalls += 1; } },
  });
  const [retained] = await ineligible.run("workflow_run", { workflow_run: failedRun });
  assert.equal(retained.status, "retained");
  assert.equal(ineligible.inventoryReads(), 0, "ineligible single-target run must not read package versions");
  assert.equal(scanCalls, 0, "ineligible single-target run must not scan OCI manifests");

  // Eligible unmerged pull_request_target runs quiescence BEFORE initial readVersions.
  const order = [];
  const closedUnmerged = { number: 42, state: "closed", merged_at: null };
  const scopedFixture = cleanupFixture({
    pulls: [closedUnmerged],
    history: [],
    versions: [
      { id: 1, digest: digest("a"), tags: ["test-42"], children: [] },
      { id: 2, digest: digest("b"), tags: ["v2.8.1"], children: [] },
    ],
  });
  const origPreviewRuns = scopedFixture.api.previewRuns;
  const origVersions = scopedFixture.api.versions;
  scopedFixture.api.previewRuns = async () => { order.push("quiesce"); return origPreviewRuns(); };
  scopedFixture.api.versions = async () => { order.push("versions"); return origVersions(); };
  const [cleaned] = await scopedFixture.run("pull_request_target", { pull_request: { number: 42 } });
  assert.equal(cleaned.status, "cleaned");
  assert.equal(order[0], "quiesce", "quiescence must precede initial inventory read for scoped single-target triggers");
  assert.equal(order[1], "versions");
});

test("CLI main() emits contracted stderr/stdout diagnostics on success, retry, and failure without leaking secrets", async (t) => {
  const tokenCanary = "ghs_CLEANUP_CLI_SECRET_CANARY_987654";
  const bodyCanary = "SENSITIVE_UPSTREAM_RESPONSE_BODY_CANARY";
  const dir = await mkdtemp(join(tmpdir(), "dense-mem-cleanup-cli-diag-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const eventPath = join(dir, "event.json");
  const summaryPath = join(dir, "step-summary.md");
  await writeFile(eventPath, "{}");

  let mode = "absent_after_retry";
  let versionRequests = 0;
  const server = createServer((req, res) => {
    const url = new URL(req.url, "http://127.0.0.1");
    if (url.pathname.includes("/packages/container/dense-mem-preview/versions")) {
      versionRequests += 1;
      if (mode === "absent_after_retry") {
        if (versionRequests === 1) {
          res.writeHead(503, { "Content-Type": "text/plain", "Retry-After": "0" });
          res.end(bodyCanary);
          return;
        }
        res.writeHead(404, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ message: bodyCanary }));
        return;
      }
      res.writeHead(403, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ message: bodyCanary }));
      return;
    }
    res.writeHead(404);
    res.end();
  });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  t.after(async () => {
    server.closeAllConnections();
    await new Promise((resolve) => server.close(resolve));
  });

  const cleanEnv = Object.fromEntries(
    Object.entries(process.env).filter(([key]) => !key.startsWith("CLEANUP_")),
  );
  const baseEnv = {
    ...cleanEnv,
    GITHUB_REPOSITORY: repository,
    GITHUB_TOKEN: tokenCanary,
    GITHUB_ACTOR: "Z-M-Huang",
    GITHUB_API_URL: `http://127.0.0.1:${server.address().port}`,
    GITHUB_EVENT_NAME: "schedule",
    GITHUB_EVENT_PATH: eventPath,
    GITHUB_RUN_ID: "9001",
    GITHUB_RUN_ATTEMPT: "1",
    GITHUB_STEP_SUMMARY: summaryPath,
    CLEANUP_DRY_RUN: "false",
    CLEANUP_BATCH_LIMIT: "200",
  };

  // 1. Transient 503 retry followed by initial 404 package absence exits 0 with full structured diagnostics.
  await writeFile(summaryPath, "");
  const ok = await execFileAsync(process.execPath, [cleanupScriptPath], { env: baseEnv });
  const okStderrLines = ok.stderr.trim().split("\n").filter((line) => line.startsWith("[pr-image-cleanup] "));
  const okEvents = okStderrLines.map((line) => JSON.parse(line.slice("[pr-image-cleanup] ".length)));
  assert.ok(okEvents.some((e) => e.event === "run_start" && e.packageMode === "preview" && e.targetPackage === "dense-mem-preview"));
  assert.ok(okEvents.some((e) => e.event === "retry" && e.component === "github_api" && e.status === 503));
  assert.ok(okEvents.some((e) => e.event === "phase_complete" && e.phase === "initial_inventory" && e.packageAbsent === true));
  const okSummary = JSON.parse(ok.stdout);
  assert.equal(okSummary.packageMode, "preview");
  assert.equal(okSummary.targetPackage, "dense-mem-preview");
  assert.equal(okSummary.releasePackage, "dense-mem");
  assert.equal(okSummary.packageAbsent, true);
  assert.equal(okSummary.diagnostics.githubApi.retries, 1);
  assert.equal(typeof okSummary.timingsMs.total, "number");
  assert.equal(typeof okSummary.diagnostics.ociRegistry.tokenExchanges, "number");
  assert.deepEqual(okSummary.diagnostics.finalVersionRetentions, []);
  const okCombined = `${ok.stdout}\n${ok.stderr}\n${await readFile(summaryPath, "utf8")}`;
  assert.doesNotMatch(okCombined, new RegExp(tokenCanary));
  assert.doesNotMatch(okCombined, new RegExp(bodyCanary));
  assert.doesNotMatch(okCombined, /Bearer\s+|Basic\s+/);

  // 2. Non-retryable 403 emits run_failed + outputs summary and leaks neither token nor raw body.
  mode = "forbidden";
  versionRequests = 0;
  await writeFile(summaryPath, "");
  let failure;
  try {
    await execFileAsync(process.execPath, [cleanupScriptPath], { env: baseEnv });
    assert.fail("expected non-zero exit on 403");
  } catch (error) {
    failure = error;
  }
  assert.notEqual(failure.code, 0);
  const failEvents = failure.stderr.trim().split("\n")
    .filter((line) => line.startsWith("[pr-image-cleanup] "))
    .map((line) => JSON.parse(line.slice("[pr-image-cleanup] ".length)));
  assert.ok(failEvents.some((e) => e.event === "run_failed" && e.status === 403 && e.phase === "initial_inventory"));
  const failSummary = JSON.parse(failure.stdout);
  assert.equal(failSummary.packageMode, "preview");
  const failCombined = `${failure.stdout}\n${failure.stderr}\n${await readFile(summaryPath, "utf8")}`;
  assert.doesNotMatch(failCombined, new RegExp(tokenCanary));
  assert.doesNotMatch(failCombined, new RegExp(bodyCanary));
  assert.doesNotMatch(failCombined, /Bearer\s+|Basic\s+/);
});
