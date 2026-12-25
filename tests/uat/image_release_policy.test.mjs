import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { chmod, mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { join } from "node:path";
import { tmpdir } from "node:os";
import { test } from "node:test";
import { promisify } from "node:util";
import { fileURLToPath } from "node:url";
import policy from "../../.github/scripts/image-release-policy.cjs";
import { readPreviewWorkflow, actionStep, actionSteps, jobScripts, parseWorkflow, readSharedRegressions, readWorkflow, runStep, sharedRegressionsCommand, stringifyWorkflow, workflowJob } from "./workflow_helpers.mjs";

const {
  compareContainsMain,
  decideAutomaticPreview,
  decideLabelApproval,
  decidePreviewEvent,
  decideRcPreview,
  isPreviewTag,
  parseSuccessfulPolicyStatus,
  previewImageName,
  productionImageName,
  resolvePreviewAttempt,
  selectMergedPull,
  validatePinnedProductionImageReference,
  validateProductionImageReference,
} = policy;
const execFileAsync = promisify(execFile);
const ociImageScript = fileURLToPath(new URL("../../.github/scripts/oci-image.sh", import.meta.url));

const baseEvent = {
  action: "synchronize",
  eventLabel: "",
  hasPreviewLabel: false,
  triggerHeadMatches: true,
  actorPermission: "none",
  pullRequestAuthor: "other",
  pullRequestAuthorPermission: "none",
  pullRequestState: "open",
  pullRequestBase: "main",
};

test("automatic preview builds require the owner and repository-admin permission", () => {
  const input = {
    pullRequestAuthor: "Z-M-Huang",
    pullRequestAuthorPermission: "admin",
    pullRequestState: "open",
    pullRequestBase: "main",
  };
  assert.deepEqual(decideAutomaticPreview(input), {
    authorized: true,
    reason: "owner_admin_pr",
  });
  for (const [label, overrides, reason] of [
    ["author", { pullRequestAuthor: "other" }, "automatic preview builds are restricted to the owner admin PR"],
    ["permission", { pullRequestAuthorPermission: "write" }, "automatic preview builds are restricted to the owner admin PR"],
    ["state", { pullRequestState: "closed" }, "the pull request is not open against main"],
    ["base", { pullRequestBase: "release" }, "the pull request is not open against main"],
  ]) {
    assert.deepEqual(
      decideAutomaticPreview({ ...input, ...overrides }),
      { authorized: false, reason },
      `${label} must be rejected`,
    );
  }
});

test("deploy-test-image approval is one-shot and admin-only", () => {
  const input = {
    eventLabel: "deploy-test-image",
    actorPermission: "admin",
    pullRequestState: "open",
    pullRequestBase: "main",
  };
  assert.deepEqual(decideLabelApproval(input), {
    authorized: true,
    reason: "admin_label",
  });
  for (const [label, overrides, reason] of [
    ["label", { eventLabel: "documentation" }, "irrelevant_label"],
    ["permission", { actorPermission: "maintain" }, "deploy-test-image approval requires a repository admin"],
    ["state", { pullRequestState: "closed" }, "the pull request is not open against main"],
    ["base", { pullRequestBase: "release" }, "the pull request is not open against main"],
  ]) {
    assert.deepEqual(
      decideLabelApproval({ ...input, ...overrides }),
      { authorized: false, reason },
      `${label} must be rejected`,
    );
  }
});

test("production image reference validation accepts production and preview repositories strictly", () => {
  const digest = `sha256:${"a".repeat(64)}`;
  assert.equal(productionImageName("markhuangai/dense-mem"), "ghcr.io/markhuangai/dense-mem");
  assert.equal(previewImageName("markhuangai/dense-mem"), "ghcr.io/markhuangai/dense-mem-preview");
  assert.equal(isPreviewTag("test-42"), true);
  assert.equal(isPreviewTag("test-0"), false);
  assert.equal(isPreviewTag("v2.8.1"), false);
  for (const suffix of ["", `@${digest}`]) {
    for (const [repository, prefix] of [["dense-mem", "v"], ["dense-mem-preview", "test-"]]) {
      const image = `ghcr.io/markhuangai/${repository}:${prefix.padEnd(128, "1")}`;
      assert.equal(validateProductionImageReference(image + suffix, "markhuangai/dense-mem").valid, true);
      assert.deepEqual(validateProductionImageReference(image + "1" + suffix, "markhuangai/dense-mem"),
        { valid: false, reason: "the image tag is invalid" });
    }
  }
  assert.deepEqual(
    validateProductionImageReference("ghcr.io/markhuangai/dense-mem:v2.8.1", "markhuangai/dense-mem"),
    {
      valid: true,
      repository: "ghcr.io/markhuangai/dense-mem",
      reference: "ghcr.io/markhuangai/dense-mem:v2.8.1",
    },
  );
  for (const image of [
    "ghcr.io/markhuangai/dense-mem-preview:test-42",
    `ghcr.io/markhuangai/dense-mem-preview:test-42@${digest}`,
    `ghcr.io/markhuangai/dense-mem-preview@${digest}`,
  ]) {
    assert.deepEqual(
      validateProductionImageReference(image, "markhuangai/dense-mem"),
      { valid: true, repository: "ghcr.io/markhuangai/dense-mem-preview", reference: image },
    );
  }
  for (const [image, reason] of [
    ["", "the image reference is empty or contains whitespace"],
    ["ghcr.io/other/project:v2.6.1", "the image is outside the Dense-Mem GHCR repository"],
    ["ghcr.io/markhuangai/dense-mem-e2e:run-1-1", "the image is outside the Dense-Mem GHCR repository"],
    ["ghcr.io/markhuangai/dense-mem-eval-postgres:hotpotqa-latest", "the image is outside the Dense-Mem GHCR repository"],
    ["ghcr.io/markhuangai/dense-mem:bad tag", "the image tag is invalid"],
    ["ghcr.io/markhuangai/dense-mem-preview:latest", "the image tag is invalid"],
    ["ghcr.io/markhuangai/dense-mem-preview:v2.8.1", "the image tag is invalid"],
    ["ghcr.io/markhuangai/dense-mem-preview:test-0", "the image tag is invalid"],
    ["ghcr.io/markhuangai/dense-mem-preview:test-42-extra", "the image tag is invalid"],
    ["ghcr.io/markhuangai/dense-mem@sha256:not-a-digest", "the image digest is invalid"],
    ["ghcr.io/markhuangai/dense-mem-preview@sha256:not-a-digest", "the image digest is invalid"],
  ]) {
    assert.deepEqual(
      validateProductionImageReference(image, "markhuangai/dense-mem"),
      { valid: false, reason },
      `expected ${image} to fail with ${reason}`,
    );
  }
});

test("production E2E image handoff requires a digest-pinned reference", () => {
  const digest = `sha256:${"a".repeat(64)}`;
  assert.deepEqual(
    validatePinnedProductionImageReference(
      "ghcr.io/markhuangai/dense-mem-preview:test-42",
      "markhuangai/dense-mem",
    ),
    { valid: false, reason: "the E2E image must be pinned by digest" },
  );
  assert.deepEqual(
    validatePinnedProductionImageReference(
      `ghcr.io/markhuangai/dense-mem-preview:test-42@${digest}`,
      "markhuangai/dense-mem",
    ),
    {
      valid: true,
      repository: "ghcr.io/markhuangai/dense-mem-preview",
      reference: `ghcr.io/markhuangai/dense-mem-preview:test-42@${digest}`,
    },
  );
  assert.deepEqual(
    validatePinnedProductionImageReference(
      `ghcr.io/markhuangai/dense-mem:test-42@${digest}`,
      "markhuangai/dense-mem",
    ),
    {
      valid: true,
      repository: "ghcr.io/markhuangai/dense-mem",
      reference: `ghcr.io/markhuangai/dense-mem:test-42@${digest}`,
    },
  );
});

test("automatic preview authorization rejects every authorization boundary", () => {
  const input = {
    pullRequestAuthor: "Z-M-Huang",
    pullRequestAuthorPermission: "admin",
    pullRequestState: "open",
    pullRequestBase: "main",
  };
  for (const [label, overrides, reason] of [
    ["PR image", { pullRequestAuthor: "other" }, "automatic preview builds are restricted to the owner admin PR"],
    ["PR permission", { pullRequestAuthorPermission: "write" }, "automatic preview builds are restricted to the owner admin PR"],
    ["PR state", { pullRequestState: "closed" }, "the pull request is not open against main"],
    ["PR base", { pullRequestBase: "feature" }, "the pull request is not open against main"],
  ]) {
    assert.deepEqual(
      decideAutomaticPreview({ ...input, ...overrides }),
      { authorized: false, reason },
      `${label} must be rejected`,
    );
  }
});

function assertHostedJob(workflow, name) {
  assert.equal(workflowJob(workflow, name)["runs-on"], "ubuntu-latest", name + " must use a GitHub-hosted runner");
}

function assertQemuBeforeBuildx(workflow, name) {
  const job = workflowJob(workflow, name);
  const qemu = actionStep(job, "docker/setup-qemu-action");
  const buildx = actionStep(job, "docker/setup-buildx-action");
  assert.ok(job.steps.indexOf(qemu) < job.steps.indexOf(buildx), name + " must configure QEMU before Buildx");
  assert.equal(qemu.with.platforms, "arm64");
}

function assertPythonMatrix(job, supportedVersions) {
  const matrix = job.strategy.matrix;
  assert.ok(supportedVersions.length > 0);
  assert.deepEqual(new Set(matrix.python.map(String)), new Set(supportedVersions));
  assert.deepEqual(matrix.sdk, ["latest"]);
  assert.deepEqual(matrix.exclude ?? [], []);
  const minimum = matrix.include.filter((row) => row.sdk === "minimum");
  assert.equal(minimum.length, 1);
  assert.ok(supportedVersions.includes(String(minimum[0].python)));
}

function assertSharedCI(shared, supportedVersions, regressions, local) {
  assert.deepEqual(new Set(Object.keys(shared.jobs)), new Set(["npm-audit", "postgres-migrations", "quality", "go-tests", "coverage-plan", "coverage", "postgres-source", "coverage-proof", "coverage-merge", "python", "result"]));
  assert.equal(Number(shared.env.COVERAGE_THRESHOLD), 90);
  for (const job of Object.values(shared.jobs)) {
    for (const scope of [job, ...(job.steps ?? [])]) assert.ok(!Object.hasOwn(scope.env ?? {}, "COVERAGE_THRESHOLD"));
  }
  for (const name of ["npm-audit", "postgres-migrations", "quality", "go-tests", "coverage-plan", "python"]) {
    assertHostedJob(shared, name);
    assert.equal(shared.jobs[name].needs, undefined, name + " must be independent");
  }
  const audit = jobScripts(shared.jobs["npm-audit"]);
  assert.doesNotMatch(audit, /npm ci/);
  assert.equal(audit.trim(), "node scripts/npm-vulnerability-scan.mjs");

  const quality = shared.jobs.quality;
  for (const command of [
    "npm ci --prefix .lint", "npm ci --prefix packages/mcp-proxy", "npm run --prefix .lint lint:lines",
    "npm run test:coverage --prefix packages/mcp-proxy", sharedRegressionsCommand,
    "bash scripts/test-evaluation.sh --policy-only", "node --test tests/eval/scripts/seed_publication_registry.test.mjs",
  ]) runStep(quality, command);
  assert.ok(local.split("\n").includes(sharedRegressionsCommand));
  assert.ok(local.split("\n").includes("bash scripts/test-evaluation.sh --policy-only"));
  for (const suite of ["coverage_policy", "development_e2e", "e2e_scenario_registry", "github_cleanup_api", "pr_image_cleanup",
    "image_release_policy", "oci_registry_client", "prerelease_version", "go_vulnerability_scan_policy",
    "pr_validation_policy", "npm_vulnerability_scan_policy", "decision_providers/deployment", "topic_semantic_diagnostics"]) {
    assert.ok(regressions.includes("tests/uat/" + suite + ".test.mjs"), suite);
  }
  for (const command of ["scripts/go-packages.sh", "go test -timeout=", "scripts/static-analysis.sh", "scripts/go-vulnerability-scan.sh"]) {
    runStep(shared.jobs["go-tests"], command);
  }
  const merge = shared.jobs["coverage-merge"];
  assertHostedJob(shared,"coverage");
  assert.equal(shared.jobs.coverage.needs,"coverage-plan");
  runStep(merge, "scripts/coverage-report.sh --merge-planned");
  assertHostedJob(shared, "coverage-merge");
  assert.deepEqual(shared.jobs["coverage-proof"].needs, ["coverage-plan","coverage","postgres-source"]);
  assert.deepEqual(merge.needs, ["coverage-plan","coverage","coverage-proof"]);
  const migrations = shared.jobs["postgres-migrations"];
  runStep(migrations, 'scripts/check-postgres-migrations.sh "${{ inputs.migration-base-ref }}"');
  assert.doesNotMatch(jobScripts(migrations), /go test|coverage-report\.sh/);
  assert.doesNotMatch(jobScripts(quality), /go test|coverage-report\.sh|audit_with_retry|npm-vulnerability-scan\.mjs|check-postgres-migrations\.sh/);
  const input = shared.on.workflow_call.inputs["migration-base-ref"];
  assert.equal(input.required, false);
  assert.equal(input.type, "string");
  assert.equal(input.default, "origin/main");
  const python = shared.jobs.python;
  const command = runStep(python, "packages/python/scripts/matrix.sh").run;
  assert.ok(command.includes('"$RUNNER_TEMP/python-matrix"'));
  assert.ok(command.includes("${{ matrix.python }}"));
  assert.ok(command.includes("${{ matrix.sdk }}"));
  assertPythonMatrix(python, supportedVersions);
}

test("low-trust preview builds do not export an Actions cache", async () => {
  const workflow = await readPreviewWorkflow();
  assert.ok(Object.hasOwn(workflow.on, "pull_request_target"));
  for (const job of Object.values(workflow.jobs)) {
    for (const step of job.steps ?? []) assert.equal(step.with?.["cache-to"], undefined);
    assert.doesNotMatch(jobScripts(job), /--cache-to/);
  }
});

test("shared CI partitions slow gates independently of YAML layout and setup versions", async () => {
  const [shared, pullRequest, push, regressions, local] = await Promise.all([
    readWorkflow("ci-shared.yml"), readWorkflow("ci-pr.yml"), readWorkflow("ci-push.yml"),
    readSharedRegressions(), readFile(new URL("../../scripts/ci-check.sh", import.meta.url), "utf8"),
  ]);
  const { stdout } = await execFileAsync("python3", ["-c",
    "import json,sys,tomllib; print(json.dumps(tomllib.load(open(sys.argv[1], 'rb'))['project']['classifiers']))",
    fileURLToPath(new URL("../../packages/python/pyproject.toml", import.meta.url)),
  ]);
  const supported = JSON.parse(stdout).filter((value) => /^Programming Language :: Python :: \d+\.\d+$/.test(value))
    .map((value) => value.split(" :: ").at(-1));
  assertSharedCI(shared, supported, regressions, local);
  const upgraded = structuredClone(shared);
  for (const job of Object.values(upgraded.jobs)) {
    for (const step of job.steps ?? []) {
      step.name = "Renamed CI step";
      if (step.uses) step.uses = step.uses.split("@")[0] + "@v99";
      if (step.with?.["go-version"]) step.with["go-version"] = "1.27.1";
      if (step.with?.["node-version"]) step.with["node-version"] = "26";
    }
  }
  assertSharedCI(parseWorkflow(stringifyWorkflow(upgraded, { indent: 4, sortKeys: true, forceQuotes: true })), supported, regressions, local);
  for (const mutate of [
    (w) => { delete w.jobs["go-tests"]; },
    (w) => { w.jobs.quality.steps = w.jobs.quality.steps.filter((step) => !step.run?.includes(sharedRegressionsCommand)); },
    (w) => { w.jobs.python.strategy.matrix.python.pop(); },
    (w) => { w.jobs.python.strategy.matrix.python.push("9.99"); },
    (w) => { w.jobs.python.strategy.matrix.include = []; },
  ]) {
    const invalid = structuredClone(shared);
    mutate(invalid);
    assert.throws(() => assertSharedCI(invalid, supported, regressions, local));
  }
  const future = structuredClone(shared.jobs.python);
  future.strategy.matrix.python.push("3.15");
  future.strategy.matrix.include[0].python = "3.15";
  assertPythonMatrix(future, [...supported, "3.15"]);
  assert.equal(pullRequest.name, "CI Pull Request");
  assert.equal(push.name, "CI Push");
  for (const workflow of [pullRequest, push]) {
    assert.equal(workflow.jobs.ci.name, "CI");
    assert.equal(workflow.jobs.ci.uses, "./.github/workflows/ci-shared.yml");
  }
  assert.equal(push.jobs.ci.with["migration-base-ref"], "${{ github.event.before }}");
});

test("non-E2E image and release jobs use GitHub-hosted runners", async () => {
  const [preview, prereleaseImage, prerelease, release, startPrerelease] =
    await Promise.all([
      readPreviewWorkflow(),
      readWorkflow("publish-image.yml"),
      readWorkflow("release-rc.yml"),
      readWorkflow("release.yml"),
      readWorkflow("start-prerelease.yml"),
    ]);

  for (const name of ["resolve", "build", "publish", "report", "report-e2e", "resolve-failure"]) {
    assertHostedJob(preview, name);
  }
  assertHostedJob(prereleaseImage, "publish");
  for (const name of [
    "classify-release",
    "prepare-prerelease",
    "verify-demo",
    "publish-candidates",
    "complete",
  ]) {
    assertHostedJob(prerelease, name);
  }
  for (const name of ["prepare-release", "create-release-tag", "promote-images", "create-github-release"]) {
    assertHostedJob(release, name);
  }
  assertHostedJob(startPrerelease, "start-prerelease");

  assertQemuBeforeBuildx(preview, "build");
  assertQemuBeforeBuildx(prereleaseImage, "publish");
  const upgraded = structuredClone(prereleaseImage);
  for (const step of upgraded.jobs.publish.steps) {
    step.name = "Renamed image step";
    if (step.uses) step.uses = step.uses.split("@")[0] + "@v99";
  }
  assertQemuBeforeBuildx(parseWorkflow(stringifyWorkflow(upgraded, { indent: 4, sortKeys: true })), "publish");
  upgraded.jobs.publish.steps.reverse();
  assert.throws(() => assertQemuBeforeBuildx(upgraded, "publish"));
});

test("publisher and helper jobs preserve their effective token permissions", async () => {
  const registryWrite = { contents: "read", packages: "write" };
  const previewRead = { actions: "read", contents: "read", packages: "read", "pull-requests": "read", statuses: "read" };
  for (const [filename, permissions] of [
    ["publish-image.yml", { publish: registryWrite }],
    ["pr-validation.yml", {
      build: { contents: "read" },
      publish: { ...registryWrite, "pull-requests": "write", statuses: "write" },
    }],
    ["pr-image-cleanup.yml", { cleanup: { ...registryWrite, actions: "read", "pull-requests": "read" } }],
    ["development-e2e-cleanup.yml", { cleanup: { ...registryWrite, actions: "read" } }],
    ["release-rc.yml", {
      "prepare-prerelease": { actions: "read", contents: "write", "pull-requests": "read", "security-events": "read" },
      "publish-candidates": { actions: "read", contents: "read", packages: "write" },
      "complete": { contents: "write" },
    }],
    ["start-prerelease.yml", { "start-prerelease": { actions: "read", contents: "write" } }],
    ["development-e2e.yml", { build: registryWrite, postgres: { contents: "read" } }],
    ["production-e2e-scenario.yml", { scenario: { contents: "read", packages: "read", actions: "read" } }],
  ]) {
    const workflow = await readWorkflow(filename);
    for (const [id, expected] of Object.entries(permissions)) {
      assert.deepEqual(workflowJob(workflow, id).permissions ?? workflow.permissions, expected, `${filename} ${id}`);
    }
  }
});

test("the shared publisher maps both image variants and supports a historical tag", async (t) => {
  const directory = await mkdtemp(join(tmpdir(), "dense-mem-image-variants-"));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const workflow = await readWorkflow("publish-image.yml");
  const release = await readWorkflow("release-rc.yml");
  const dispatch = workflow.on.workflow_dispatch.inputs.variant;
  const callable = workflow.on.workflow_call.inputs.variant;
  assert.deepEqual(dispatch.options, ["production", "demo"]);
  assert.equal(dispatch.default, "production");
  assert.equal(callable.default, "production");
  const publish = workflowJob(workflow, "publish");
  const validate = runStep(publish, 'case "${INPUT_VARIANT}"');
  const checkout = actionStep(publish, "actions/checkout");
  assert.equal(publish.steps.indexOf(validate), 0);
  assert.equal(checkout.with.ref, "refs/tags/${{ steps.version.outputs.tag }}");
  assert.ok(publish.steps.indexOf(checkout) < publish.steps.indexOf(runStep(publish, "docker login")));
  const build = actionStep(publish, "docker/build-push-action");
  const meta = actionStep(publish, "docker/metadata-action");
  assert.equal(build.with.platforms, "linux/amd64,linux/arm64/v8");
  assert.equal(build.with.tags, "${{ steps.meta.outputs.tags }}");
  assert.equal(build.with.labels, "${{ steps.meta.outputs.labels }}");

  const tag = "v1.0.0-rc.0";
  const githubOutput = join(directory, "output");
  const validateInputs = (variant, inputTag, output = githubOutput) => execFileAsync("bash", ["-c", validate.run], {
    cwd: directory,
    env: { ...process.env, INPUT_VARIANT: variant, INPUT_TAG: inputTag, GITHUB_REF_NAME: tag, GITHUB_OUTPUT: output },
  });
  for (const [jobId, variant, imageTag, dockerfile, target, cacheScope, displayName] of [
    ["build-production", "production", tag, "./Dockerfile", "production", "dense-mem-release", "Build and push prerelease image"],
    ["build-demo", "demo", `demo-${tag}`, "./Dockerfile.demo", "", "dense-mem-demo", "Build and push demo image"],
  ]) {
    const caller = workflowJob(release, jobId);
    assert.equal(caller.uses, "./.github/workflows/publish-image.yml");
    assert.equal(caller.with.variant ?? callable.default, variant);

    await writeFile(githubOutput, "");
    const { stdout } = await validateInputs(variant, variant === "demo" ? tag : "");
    assert.match(stdout, new RegExp(`Preparing ${variant} image`));
    const outputs = Object.fromEntries((await readFile(githubOutput, "utf8")).trim().split("\n").map((line) => line.split("=")));
    const resolve = (value) => value.replace(/\$\{\{ steps\.version\.outputs\.(\w+) \}\}/g, (_, key) => outputs[key]);
    assert.equal(resolve(checkout.with.ref), `refs/tags/${tag}`);
    assert.equal(resolve(meta.with.tags).trim(), `type=raw,value=${imageTag}`);
    assert.equal(resolve(build.with.file), dockerfile);
    assert.equal(resolve(build.with.target), target);
    assert.match(resolve(build.with["build-args"]), new RegExp(`^IMAGE_VERSION=${imageTag}$`, "m"));
    assert.equal(resolve(build.with["cache-from"]), `type=gha,scope=${cacheScope}`);
    assert.equal(resolve(build.with["cache-to"]), `type=gha,mode=max,scope=${cacheScope}`);

    const nameExpression = publish.name.slice(4, -3);
    const jobName = new Function("inputs", `return (${nameExpression});`)({ variant });
    assert.equal(jobName, displayName);
  }

  const rejectedOutput = join(directory, "rejected");
  await assert.rejects(validateInputs("unknown", tag, rejectedOutput), { stdout: /Invalid prerelease image variant/ });
  await assert.rejects(validateInputs("production", `${tag}\nversion=latest`, rejectedOutput), { stdout: /only builds prerelease tags/ });
  await assert.rejects(readFile(rejectedOutput), { code: "ENOENT" });
});

test("the regctl installer rejects corrupt bytes before publishing the binary or its config", async (t) => {
  const directory = await mkdtemp(join(tmpdir(), "dense-mem-regctl-checksum-"));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const binary = join(directory, "regctl");
  const config = join(directory, "regctl.json");
  const githubEnv = join(directory, "env");
  const installer = fileURLToPath(new URL("../../.github/scripts/install-regctl.sh", import.meta.url));
  const curl = join(directory, "curl");
  await writeFile(curl, '#!/usr/bin/env bash\nprintf "corrupt download" > "$3"\n');
  await chmod(curl, 0o700);
  await assert.rejects(execFileAsync("bash", [installer, binary, config], {
    env: { ...process.env, GITHUB_ENV: githubEnv, PATH: `${directory}:${process.env.PATH}` },
  }), { stderr: /regctl v[\d.]+ linux-amd64 SHA-256 verification failed/ });
  for (const path of [binary, config, githubEnv]) await assert.rejects(readFile(path), { code: "ENOENT" });
});

test("PR preview workflow gates owner/admin and one-shot approval before digest handoff", async () => {
  const workflow = await readPreviewWorkflow();
  assert.deepEqual(new Set(workflow.on.pull_request_target.types), new Set(["opened", "synchronize", "reopened", "labeled"]));
  assert.equal(workflow.concurrency.group, "pr-test-image-${{ github.event.pull_request.number }}");
  assert.equal(workflow.concurrency["cancel-in-progress"], "${{ github.event.action == 'synchronize' }}");
  const scripts = Object.values(workflow.jobs).map(jobScripts).join("\n");
  assert.match(scripts, /authorPermission: process\.env\.AUTHOR_PERMISSION/);
  assert.match(scripts, /removeLabel/);
  assert.match(JSON.stringify(workflow), /Production image E2E/);
  assert.match(scripts, /digest="\$\(\.github\/scripts\/oci-image\.sh publish-preview/);
  const build = jobScripts(workflowJob(workflow, "build"));
  assert.match(build, /name=dense-mem-preview:test-\$\{PR_NUMBER\}/);
  const publish = jobScripts(workflowJob(workflow, "publish"));
  assert.match(publish, /image="ghcr\.io\/\$\{GITHUB_REPOSITORY,,\}-preview:test-\$\{PR_NUMBER\}"/);
  assert.match(publish, /pull\.state !== "open"/);
  assert.match(publish, /pull\.base\.ref !== "main"/);
  assert.match(publish, /pull\.head\.sha !== process\.env\.EXPECTED_HEAD/);
  assert.match(scripts, /printf 'image=%s@%s\\n'/);

  const release = await readWorkflow("release-rc.yml");
  const publishCandidates = jobScripts(workflowJob(release, "publish-candidates"));
  assert.match(publishCandidates, /oci-image\.sh publish-candidate/);
  assert.equal(release.jobs["resolve-production-source"], undefined);
  assert.equal(release.jobs["promote-preview-image"], undefined);
  const productionE2E = workflowJob(workflow, "production-e2e");
  assert.equal(productionE2E.with.image, "${{ needs.publish.outputs.image }}");
  assert.equal(productionE2E.with.test_repository, undefined);
  assert.equal(productionE2E.with.test_revision, undefined);
  for (const obsolete of ["pull_request_author", "preview_run_id", "preview_run_attempt", "caller_workflow"]) {
    assert.doesNotMatch(JSON.stringify(workflow), new RegExp(obsolete));
  }
});

test("preview reporting comments only on successful publication and reports E2E by status", async () => {
  const workflow = await readPreviewWorkflow();
  const report = jobScripts(workflowJob(workflow, "report"));
  const reportE2E = jobScripts(workflowJob(workflow, "report-e2e"));
  const resolveFailure = jobScripts(workflowJob(workflow, "resolve-failure"));
  const statusCall = reportE2E.indexOf("policy.publishOwnedStatus");
  const statusGuard = reportE2E.indexOf("if (imagePublished)");

  assert.match(reportE2E, /const imagePublished = process\.env\.IMAGE_PUBLISHED === "true"/);
  assert.ok(statusCall !== -1);
  assert.equal(statusGuard, -1);
  assert.equal((report.match(/policy\.publishOwnedStatus/g) || []).length, 1);
  assert.match(report, /const succeeded = process\.env\.BUILD_RESULT === "success" &&\s+process\.env\.PUBLISH_RESULT === "success"/);
  assert.match(report, /state: succeeded \? "success" : "failure"/);
  assert.match(report, /context: process\.env\.POLICY_STATUS_CONTEXT/);
  assert.equal((reportE2E.match(/policy\.publishOwnedStatus/g) || []).length, 2);
  assert.match(reportE2E, /const succeeded = imagePublished && \(sameRepository/);
  assert.match(reportE2E, /state: succeeded \? "success" : "failure"/);
  assert.match(reportE2E, /context: process\.env\.E2E_STATUS_CONTEXT/);
  assert.equal((resolveFailure.match(/policy\.publishOwnedStatus/g) || []).length, 1);
  assert.match(resolveFailure, /state: "failure"/);
  assert.match(resolveFailure, /for \(const contextName of \[/);
  assert.doesNotMatch(reportE2E, /github\.rest\.issues\.createComment/);
  assert.doesNotMatch(resolveFailure, /github\.rest\.issues\.createComment/);
  assert.equal((Object.values(workflow.jobs).map(jobScripts).join("\n").match(/github\.rest\.issues\.createComment/g) || []).length, 1);
  const successStart = report.indexOf("if (succeeded) {");
  const successEnd = report.indexOf("\n}\n", successStart);
  assert.ok(successStart !== -1 && successEnd > successStart);
  const successBlock = report.slice(successStart, successEnd);
  assert.match(successBlock, /github\.rest\.issues\.createComment/);
  assert.doesNotMatch(report.slice(0, successStart), /github\.rest\.issues\.createComment/);
  assert.doesNotMatch(report.slice(successEnd), /github\.rest\.issues\.createComment/);
  assert.doesNotMatch(report, /Test image attempt failed/);
});

test("preview OCI cleanup is fenced to the current run and nonblocking", async () => {
  const workflow = await readPreviewWorkflow();
  const reportJob = workflowJob(workflow, "report");
  const report = jobScripts(reportJob);
  const cleanup = reportJob.steps.filter((step) => step.with?.script?.includes("github.rest.actions.deleteArtifact"));
  assert.equal(cleanup.length, 1);

  assert.equal(reportJob.permissions.actions, "write");
  assert.equal(cleanup[0].if, "always()");
  assert.equal(cleanup[0]["continue-on-error"], true);
  assert.deepEqual(new Set(reportJob.needs), new Set(["admit", "build", "publish"]));
  assert.doesNotMatch(report, /production-e2e/);
  assert.match(report, /preview-oci-\$\{process\.env\.EXPECTED_HEAD\}-\$\{process\.env\.RUN_ATTEMPT\}/);
  assert.match(report, /listWorkflowRunArtifacts/);
  assert.match(report, /run_id: context\.runId/);
  assert.match(report, /matches = artifacts\.filter\(\(\{ name \}\) => name === artifactName\)/);
  const ambiguityGuard = report.indexOf("if (matches.length !== 1)");
  const ambiguityEnd = report.indexOf("\n  }\n", ambiguityGuard);
  const deleteCall = report.indexOf("github.rest.actions.deleteArtifact");
  assert.ok(ambiguityGuard !== -1 && ambiguityEnd > ambiguityGuard && ambiguityEnd < deleteCall);
  assert.equal((report.match(/github\.rest\.actions\.deleteArtifact/g) || []).length, 1);
  const runIdLookup = report.indexOf("run_id: context.runId");
  const exactNameFilter = report.indexOf("matches = artifacts.filter");
  assert.ok(runIdLookup !== -1 && exactNameFilter > runIdLookup && deleteCall > exactNameFilter);
  const ambiguityBlock = report.slice(ambiguityGuard, ambiguityEnd);
  assert.match(ambiguityBlock, /core\.warning/);
  assert.match(ambiguityBlock, /return;/);
  assert.doesNotMatch(ambiguityBlock, /deleteArtifact/);
  assert.match(report, /Skipping OCI handoff cleanup: found \$\{matches\.length\} artifacts named \$\{artifactName\}\./);
  assert.match(report, /deleteArtifact/);
  assert.match(report, /artifact_id: matches\[0\]\.id/);
  assert.match(report, /OCI handoff artifact cleanup failed/);
  assert.equal(Number(actionStep(workflow.jobs.build, "actions/upload-artifact").with["retention-days"]), 1);
});

test("OCI promotion avoids jq 1.6 reserved variable names", async () => {
  const script = await readFile(
    new URL("../../.github/scripts/oci-image.sh", import.meta.url),
    "utf8",
  );

  assert.doesNotMatch(script, /\bas \$label\b/);
});

test("OCI preview helpers preserve the manifest digest output contract", async () => {
  const directory = await mkdtemp(join(tmpdir(), "dense-mem-oci-validate-"));
  const regctl = join(directory, "regctl");
  const digest = `sha256:${"a".repeat(64)}`;
  const headRevision = "b".repeat(40);
  const mainRevision = "c".repeat(40);
  const index = JSON.stringify({
    mediaType: "application/vnd.oci.image.index.v1+json",
    manifests: [
      { platform: { os: "linux", architecture: "amd64" }, digest },
      { platform: { os: "linux", architecture: "arm64" }, digest },
    ],
  });
  const labels = JSON.stringify({
    config: {
      Labels: {
        "org.opencontainers.image.version": "test-42",
        "org.opencontainers.image.revision": headRevision,
        "org.opencontainers.image.variant": "production",
        "io.dense-mem.preview.pr": "42",
        "io.dense-mem.preview.head": headRevision,
        "io.dense-mem.preview.main": mainRevision,
        "io.dense-mem.preview.run-id": "123",
        "io.dense-mem.preview.run-attempt": "1",
      },
    },
  });
  await writeFile(regctl, `#!/usr/bin/env bash
set -eo pipefail
if [[ "$1" == "manifest" && "$2" == "head" ]]; then
  if [[ "$STUB_REGCTL_HEAD_FAILURE" == "1" ]]; then
    printf '%s\n' 'stub manifest head failure' >&2
    exit 1
  fi
  if [[ "$3" == ghcr.io/* && -n "\${STUB_REGCTL_HEAD_FAILURE_STATE:-}" ]]; then
    count=0
    if [[ -f "$STUB_REGCTL_HEAD_FAILURE_STATE" ]]; then
      count="$(cat "$STUB_REGCTL_HEAD_FAILURE_STATE")"
    fi
    count=$((count + 1))
    printf '%s\n' "$count" > "$STUB_REGCTL_HEAD_FAILURE_STATE"
    if [[ "$count" == "1" ]]; then
      printf '%s\n' 'stub transient manifest head failure' >&2
      exit 1
    fi
  fi
  if [[ "$3" == ghcr.io/* && -n "\${STUB_REGCTL_HEAD_STATE:-}" ]]; then
    count=0
    if [[ -f "$STUB_REGCTL_HEAD_STATE" ]]; then
      count="$(cat "$STUB_REGCTL_HEAD_STATE")"
    fi
    count=$((count + 1))
    printf '%s\n' "$count" > "$STUB_REGCTL_HEAD_STATE"
    if [[ "$count" == "1" ]]; then
      printf '%s\n' "sha256:${"d".repeat(64)}"
      exit 0
    fi
  fi
  printf '%s\n' "$STUB_REGCTL_DIGEST"
  exit 0
fi
if [[ "$1" == "manifest" && "$2" == "get" ]]; then
  cat <<'JSON'
${index}
JSON
  exit 0
fi
if [[ "$1" == "image" && "$2" == "inspect" ]]; then
  cat <<'JSON'
${labels}
JSON
  exit 0
fi
if [[ "$1" == "image" && "$2" == "copy" ]]; then
  if [[ "$STUB_REGCTL_COPY_FAILURE" == "1" ]]; then
    printf '%s\n' 'stub image copy failure' >&2
    exit 1
  fi
  printf '%s\n' "$5"
  exit 0
fi
exit 2
`);
  await chmod(regctl, 0o755);

  const invoke = async (args, extraEnvironment = {}) => {
    try {
      const result = await execFileAsync(
        "bash",
        [ociImageScript, ...args],
        {
          env: {
            ...process.env,
            REGCTL_BIN: regctl,
            STUB_REGCTL_COPY_FAILURE: "0",
            STUB_REGCTL_DIGEST: digest,
            STUB_REGCTL_HEAD_FAILURE: "0",
            ...extraEnvironment,
          },
        },
      );
      return { status: 0, ...result };
    } catch (error) {
      return {
        status: error.code ?? 1,
        stdout: error.stdout ?? "",
        stderr: error.stderr ?? "",
      };
    }
  };

  try {
    const validateArgs = [
      "validate-preview",
      "ghcr.io/markhuangai/dense-mem-preview:test-42",
      "42",
      headRevision,
      mainRevision,
      "123",
      "1",
    ];
    assert.equal((await invoke(validateArgs)).status, 0);
    const invalidDigest = await invoke(validateArgs, { STUB_REGCTL_DIGEST: "sha256:not-a-digest" });
    assert.notEqual(invalidDigest.status, 0);
    assert.match(invalidDigest.stderr, /invalid manifest digest/);
    const unavailable = await invoke(validateArgs, { STUB_REGCTL_HEAD_FAILURE: "1" });
    assert.notEqual(unavailable.status, 0);

    const publishArgs = [
      "publish-preview",
      join(directory, "layout"),
      "ghcr.io/markhuangai/dense-mem-preview:test-42",
      "42",
      headRevision,
      mainRevision,
      "123",
      "1",
    ];
    const published = await invoke(publishArgs);
    assert.equal(published.status, 0);
    assert.equal(published.stdout, `${digest}\n`);

    const eventualHeadState = join(directory, "eventual-head-state");
    const eventuallyPublished = await invoke(publishArgs, { STUB_REGCTL_HEAD_STATE: eventualHeadState });
    assert.equal(eventuallyPublished.status, 0);
    assert.equal(eventuallyPublished.stdout, `${digest}\n`);
    assert.equal(await readFile(eventualHeadState, "utf8"), "2\n");

    const transientHeadFailureState = join(directory, "transient-head-failure-state");
    const publishedAfterTransientHeadFailure = await invoke(publishArgs, {
      STUB_REGCTL_HEAD_FAILURE_STATE: transientHeadFailureState,
    });
    assert.equal(publishedAfterTransientHeadFailure.status, 0);
    assert.equal(publishedAfterTransientHeadFailure.stdout, `${digest}\n`);
    assert.equal(await readFile(transientHeadFailureState, "utf8"), "2\n");

    const copyFailure = await invoke(publishArgs, { STUB_REGCTL_COPY_FAILURE: "1" });
    assert.notEqual(copyFailure.status, 0);
    assert.match(copyFailure.stderr, /stub image copy failure/);
  } finally {
    await rm(directory, { recursive: true, force: true });
  }
});

test("prerelease publication waits for the staging migration rehearsal", async () => {
  const [releaseWorkflow, rehearsalWorkflow, pushWorkflow] = await Promise.all([
    readWorkflow("release-rc.yml"), readWorkflow("staging-migration-rehearsal.yml"), readWorkflow("ci-push.yml"),
  ]);
  const classifier = workflowJob(releaseWorkflow, "classify-release");
  const rehearsalCall = workflowJob(releaseWorkflow, "staging-migration-rehearsal");
  const authorize = workflowJob(rehearsalWorkflow, "authorize");
  const rehearsal = workflowJob(rehearsalWorkflow, "staging-migration-rehearsal");
  const prepare = workflowJob(releaseWorkflow, "prepare-prerelease");
  assert.equal(pushWorkflow.on.push["paths-ignore"], undefined);
  assert.equal(classifier["runs-on"], "ubuntu-latest");
  const checkout = actionSteps(classifier, "actions/checkout")[0];
  assert.equal(Number(checkout.with["fetch-depth"]), 0);
  assert.equal(String(checkout.with["persist-credentials"]), "false");
  assert.equal(checkout.with.ref, "${{ github.event.workflow_run.head_sha }}");
  const classifierScript = jobScripts(classifier);
  assert.match(classifierScript, /prerelease-version\.sh.*should-release.*source, baseline\.source/);
  assert.match(classifierScript, /\+refs\/heads\/main:refs\/remotes\/origin\/main/);
  assert.match(classifierScript, /setOutput\('is_latest_main', String\(current\)\)/);
  assert.equal(classifier.outputs.is_latest_main, "${{ steps.policy.outputs.is_latest_main }}");
  assert.deepEqual([rehearsalCall.needs].flat(), ["classify-release"]);
  assert.match(rehearsalCall.if, /needs\.classify-release\.outputs\.should_release == 'true'/);
  assert.match(jobScripts(classifier), /stale_main_head/);
  assert.equal(rehearsalCall.uses, "./.github/workflows/staging-migration-rehearsal.yml");
  assert.equal(rehearsalCall.with.revision, "${{ github.event.workflow_run.head_sha }}");
  assert.equal(rehearsalCall.secrets, undefined);
  assert.doesNotMatch(JSON.stringify(rehearsalCall), /PGVECTOR_STAGE_DSN|sync\.sh|rehearsal-db\.sh|go test/);
  assert.equal(authorize["runs-on"], "ubuntu-latest");
  assert.equal(authorize["timeout-minutes"], 5);
  assert.deepEqual(authorize.permissions, { contents: "read" });
  assert.deepEqual([rehearsal.needs].flat(), ["authorize"]);
  assert.deepEqual(new Set(rehearsal["runs-on"]), new Set(["home-server", "bash", "non-root"]));
  assert.equal(rehearsal["timeout-minutes"], 95);
  assert.equal(rehearsal.environment, "staging-migration");
  const rehearsalCheckout = actionStep(rehearsal, "actions/checkout");
  assert.equal(String(rehearsalCheckout.with["persist-credentials"]), "false");
  assert.equal(rehearsalCheckout["timeout-minutes"], 2);
  const rehearsalGo = actionStep(rehearsal, "actions/setup-go");
  assert.equal(rehearsalGo.with.cache, false);
  assert.equal(rehearsalGo["timeout-minutes"], 5);
  const execution = runStep(rehearsal, "go test -tags=staging_rehearsal");
  assert.equal(execution.env.EXPECTED_REVISION, "${{ needs.authorize.outputs.revision }}");
  assert.equal(execution.env.DENSE_MEM_STAGE_POSTGRES_DSN, undefined);
  assert.doesNotMatch(JSON.stringify(rehearsal), /PGVECTOR_STAGE_DSN|DENSE_MEM_STAGE_POSTGRES_HOST|DENSE_MEM_STAGE_POSTGRES_PORT/);
  const script = jobScripts(rehearsal);
  assert.match(script, /"\$\{HOME\}\/dense-mem-stage\/rehearsal-db\.sh"/);
  assert.doesNotMatch(script, /sync\.sh|flock|rehearsal-pending/);
  assert.match(script, /checked_out_revision="\$\(git rev-parse HEAD\)"/);
  assert.match(script, /timeout --signal=TERM --kill-after=60s 85m "\$\{rehearsal_script\}" -- \\/);
  assert.doesNotMatch(JSON.stringify(rehearsal), /\b(?:docker|testcontainers)\b/i);
  assert.match(script, /go test -tags=staging_rehearsal \.\/cmd\/internal\/migrationapp[\s\S]*-timeout=40m/);
  assert.ok(script.indexOf("timeout --signal=TERM") < script.indexOf("go test -tags=staging_rehearsal"));
  assert.ok(prepare.needs.includes("staging-migration-rehearsal"));
  assert.equal(prepare.if, undefined);
  assert.ok(workflowJob(releaseWorkflow, "publish-candidates").needs.includes("prepare-prerelease"));

});

test("ephemeral rehearsal step delegates to rehearsal-db.sh and emits revision only on success", async () => {
  const workflow = await readWorkflow("staging-migration-rehearsal.yml");
  const step = runStep(workflowJob(workflow, "staging-migration-rehearsal"), "go test -tags=staging_rehearsal");
  const directory = await mkdtemp(join(tmpdir(), "dense-mem-rehearsal-step-"));
  const expectedSha = "a".repeat(40);
  try {
    const home = join(directory, "home");
    const stage = join(home, "dense-mem-stage");
    const bin = join(directory, "bin");
    const output = join(directory, "output");
    const recordedArgs = join(home, "rehearsal-arguments");
    await mkdir(stage, { recursive: true });
    await mkdir(bin);
    await writeFile(join(stage, "rehearsal-db.sh"), `#!/usr/bin/env bash
printf '%s\\n' "$*" > "$HOME/rehearsal-arguments"
if [[ "\${STUB_EMIT_PASS:-1}" == "1" && "\${STUB_REHEARSAL_STATUS}" == "0" ]]; then
  printf '%s\\n' '--- PASS: TestStagingMigrationRehearsal (0.01s)'
fi
exit "$STUB_REHEARSAL_STATUS"
`);
    await writeFile(join(bin, "git"), `#!/usr/bin/env bash
printf '%s\\n' "\${STUB_GIT_HEAD:-${expectedSha}}"
`);
    for (const file of [join(stage, "rehearsal-db.sh"), join(bin, "git")]) await chmod(file, 0o755);

    const rehearse = async (status, extraEnv = {}) => {
      await writeFile(output, "");
      await rm(recordedArgs, { force: true });
      try {
        await execFileAsync("bash", ["-c", step.run], {
          env: {
            ...process.env,
            EXPECTED_REVISION: expectedSha,
            GITHUB_OUTPUT: output,
            GITHUB_REPOSITORY: "markhuangai/dense-mem",
            GITHUB_RUN_ID: "1",
            GITHUB_SERVER_URL: "https://github.com",
            GITHUB_STEP_SUMMARY: join(directory, "summary"),
            HOME: home,
            PATH: `${bin}:${process.env.PATH}`,
            STUB_REHEARSAL_STATUS: status,
            ...extraEnv,
          },
        });
        return 0;
      } catch (error) {
        return error.code;
      }
    };

    assert.equal(await rehearse("0", { EXPECTED_REVISION: "not-a-sha" }), 1);
    await assert.rejects(readFile(recordedArgs), { code: "ENOENT" });
    assert.equal(await readFile(output, "utf8"), "");

    assert.equal(await rehearse("0", { STUB_GIT_HEAD: "b".repeat(40) }), 1);
    await assert.rejects(readFile(recordedArgs), { code: "ENOENT" });
    assert.equal(await readFile(output, "utf8"), "");

    assert.equal(await rehearse("1"), 1);
    assert.equal(
      await readFile(recordedArgs, "utf8"),
      "-- go test -tags=staging_rehearsal ./cmd/internal/migrationapp -v -run ^TestStagingMigrationRehearsal$ -count=1 -timeout=40m\n",
    );
    assert.equal(await readFile(output, "utf8"), "");

    assert.equal(await rehearse("0", { STUB_EMIT_PASS: "0" }), 1);
    assert.equal(await readFile(output, "utf8"), "");

    assert.equal(await rehearse("0"), 0);
    assert.equal(
      await readFile(recordedArgs, "utf8"),
      "-- go test -tags=staging_rehearsal ./cmd/internal/migrationapp -v -run ^TestStagingMigrationRehearsal$ -count=1 -timeout=40m\n",
    );
    assert.equal(await readFile(output, "utf8"), `revision=${expectedSha}\n`);
  } finally {
    await rm(directory, { recursive: true, force: true });
  }
});

test("staging migration rehearsal authorize job enforces actor, ref, event, and same-repository commit checks", async () => {
  const workflow = await readWorkflow("staging-migration-rehearsal.yml");
  const authorize = workflowJob(workflow, "authorize");
  const script = actionStep(authorize, "actions/github-script").with.script;
  const AsyncFunction = Object.getPrototypeOf(async function () {}).constructor;
  const runAuthorize = new AsyncFunction("github", "context", "core", "process", script);

  const mainSha = "1".repeat(40);
  const ancestorSha = "2".repeat(40);
  const branchSha = "3".repeat(40);
  const lightTagSha = "4".repeat(40);
  const annotatedTagObjSha = "5".repeat(40);
  const annotatedTagCommitSha = "6".repeat(40);
  const forkSha = "7".repeat(40);

  const notFound = () => Object.assign(new Error("Not Found"), { status: 404 });

  const cutover = "71ff70d3c6c9f60d86250e7c1968d4066b9564f7";
  const createGithubMock = (ancestry) => ({
    rest: {
      repos: {
        compareCommitsWithBasehead: async ({ basehead }) => {
          if (basehead === `main...${cutover}`) return { data: { status: "behind" } };
          if (basehead.startsWith(`${cutover}...`)) {
            if (ancestry === "unavailable") throw notFound();
            if (basehead === `${cutover}...${cutover}`) return { data: { status: "identical" } };
            return { data: { status: ancestry } };
          }
          if (basehead === `main...${mainSha}`) return { data: { status: "identical" } };
          if (basehead === `main...${ancestorSha}`) return { data: { status: "behind" } };
          if (basehead === `main...${branchSha}`) return { data: { status: "ahead" } };
          if (basehead === `main...${forkSha}`) return { data: { status: "ahead" } };
          throw notFound();
        },
        listBranchesForHeadCommit: async ({ commit_sha }) => {
          if (commit_sha === branchSha) return { data: [{ name: "feat/migration" }] };
          if (commit_sha === forkSha) return { data: [] };
          return { data: [] };
        },
      },
      git: {
        getRef: async ({ ref }) => {
          if (ref === "heads/feat/migration") {
            return { data: { ref: "refs/heads/feat/migration", object: { type: "commit", sha: branchSha } } };
          }
          if (ref === "heads/prefix") {
            return {
              data: [
                { ref: "refs/heads/prefix-1", object: { type: "commit", sha: branchSha } },
                { ref: "refs/heads/prefix-2", object: { type: "commit", sha: ancestorSha } },
              ],
            };
          }
          if (ref === "tags/v2.9.0") {
            return { data: { ref: "refs/tags/v2.9.0", object: { type: "commit", sha: lightTagSha } } };
          }
          if (ref === "tags/v2.9.1-annotated") {
            return { data: { ref: "refs/tags/v2.9.1-annotated", object: { type: "tag", sha: annotatedTagObjSha } } };
          }
          throw notFound();
        },
        getTag: async ({ tag_sha }) => {
          if (tag_sha === annotatedTagObjSha) {
            return { data: { object: { type: "commit", sha: annotatedTagCommitSha } } };
          }
          throw notFound();
        },
      },
    },
  });

  const invoke = async ({
    eventName = "workflow_dispatch",
    workflowName = "Staging migration rehearsal",
    actor = "Z-M-Huang",
    triggeringActor = "Z-M-Huang",
    dispatchRef = "refs/heads/main",
    requested = "",
    sha = mainSha,
    ancestry = "ahead",
  } = {}) => {
    const outputs = {};
    const errors = [];
    const infos = [];
    let failed = null;
    const core = {
      setOutput: (k, v) => { outputs[k] = v; },
      setFailed: (msg) => { failed = msg; },
      error: (msg) => { errors.push(msg); },
      info: (msg) => { infos.push(msg); },
    };
    await runAuthorize(
      createGithubMock(ancestry),
      { eventName, workflow: workflowName, actor, sha, repo: { owner: "markhuangai", repo: "dense-mem" } },
      core,
      {
        env: {
          DISPATCH_REF: dispatchRef,
          REQUESTED_REVISION: requested,
          TRIGGERING_ACTOR: triggeringActor,
        },
      },
    );
    return { outputs, errors, infos, failed };
  };

  for (const [label, params, expectedReason] of [
    ["non-owner actor", { actor: "contributor" }, /Only Z-M-Huang/],
    ["non-owner triggering_actor", { triggeringActor: "contributor" }, /Only Z-M-Huang/],
    ["non-main dispatch ref", { dispatchRef: "refs/heads/feat/migration" }, /refs\/heads\/main/],
    ["pull request ref", { requested: "refs/pull/42/head" }, /disallowed reference syntax/],
    ["range metacharacter", { requested: "main..HEAD" }, /disallowed reference syntax/],
    ["tilde metacharacter", { requested: "main~1" }, /disallowed reference syntax/],
    ["caret metacharacter", { requested: "main^" }, /disallowed reference syntax/],
    ["whitespace in revision", { requested: "feat/migration --upload-pack=x" }, /disallowed reference syntax/],
    ["control character in revision", { requested: "main\n" }, /disallowed reference syntax/],
    ["prefix array from getRef", { requested: "prefix" }, /did not resolve/],
    ["fork-only SHA ahead of main", { requested: forkSha }, /not proven to belong to this repository/],
    ["unexpected event", { eventName: "pull_request", requested: mainSha }, /Unsupported workflow event/],
    ["unexpected workflow_run caller", { eventName: "workflow_run", workflowName: "Other workflow", requested: mainSha }, /Unsupported workflow event/],
    ["release-rc non-40-hex revision", { eventName: "workflow_run", workflowName: "Release prerelease", actor: "dependabot[bot]", triggeringActor: "dependabot[bot]", requested: "main" }, /40-character commit SHA/],
    ["release-rc fork SHA", { eventName: "workflow_run", workflowName: "Release prerelease", actor: "contributor", triggeringActor: "contributor", requested: forkSha }, /not proven to belong to this repository/],
  ]) {
    const res = await invoke(params);
    assert.equal(res.outputs.revision, undefined, `${label} must not emit revision`);
    assert.match(res.failed ?? "", expectedReason, `${label} must fail closed`);
    assert.match(res.errors[0] ?? "", /event=.*workflow=.*actor=.*ref=.*revision_class=.*result=rejected reason=/, `${label} must log structured rejection`);
  }

  for (const [label, params, expectedSha] of [
    ["cutover itself is eligible", { requested: cutover }, cutover],
    ["default empty dispatch resolves main SHA", { requested: "" }, mainSha],
    ["short branch resolves exact commit", { requested: "feat/migration" }, branchSha],
    ["full refs/heads/ branch resolves exact commit", { requested: "refs/heads/feat/migration" }, branchSha],
    ["lightweight tag resolves exact commit", { requested: "v2.9.0" }, lightTagSha],
    ["annotated tag peels to commit", { requested: "refs/tags/v2.9.1-annotated" }, annotatedTagCommitSha],
    ["main ancestor SHA accepted", { requested: ancestorSha }, ancestorSha],
    ["same-repo branch head SHA accepted", { requested: branchSha }, branchSha],
    ["release-rc workflow_run accepts non-owner actor with same-repo SHA", { eventName: "workflow_run", workflowName: "Release prerelease", actor: "contributor", triggeringActor: "contributor", dispatchRef: "refs/heads/main", requested: ancestorSha }, ancestorSha],
  ]) {
    const res = await invoke(params);
    assert.equal(res.failed, null, `${label} must succeed: ${res.failed}`);
    assert.equal(res.outputs.revision, expectedSha, `${label} resolved SHA`);
    assert.match(res.infos[0] ?? "", /result=authorized/, `${label} must log structured authorization`);
    if (expectedSha === cutover) continue;
    for (const ancestry of ["behind", "diverged", null, "unavailable"]) {
      const rejected = await invoke({ ...params, ancestry });
      assert.equal(rejected.outputs.revision, undefined, label);
      assert.match(rejected.failed, /ephemeral rehearsal/, label);
      assert.ok(rejected.failed.includes(expectedSha) && rejected.failed.includes(cutover), label);
    }
  }
});

test("staging migration rehearsal supports manual and reusable execution", async () => {
  const workflow = await readWorkflow("staging-migration-rehearsal.yml");
  const rehearsal = workflowJob(workflow, "staging-migration-rehearsal");
  for (const event of ["workflow_dispatch", "workflow_call"]) {
    assert.ok(Object.hasOwn(workflow.on, event));
  }
  assert.equal(workflow.on.workflow_dispatch.inputs.revision.required, false);
  assert.equal(workflow.on.workflow_dispatch.inputs.revision.type, "string");
  assert.equal(workflow.on.workflow_call.inputs.revision.required, true);
  assert.equal(workflow.on.workflow_call.inputs.revision.type, "string");
  assert.match(workflow.on.workflow_call.inputs.revision.description, /commit SHA/i);
  assert.doesNotMatch(workflow.on.workflow_call.inputs.revision.description, /branch|tag/i);
  assert.doesNotMatch(JSON.stringify(workflow), /prepare-prerelease|publish-image/);
  for (const scope of [workflow, ...Object.values(workflow.jobs)]) {
    assert.notEqual(scope.permissions?.contents, "write");
  }
  assert.equal(actionStep(rehearsal, "actions/checkout").with.ref, "${{ needs.authorize.outputs.revision }}");
});

function assertStagingPolicy(workflow) {
  const authorize = workflowJob(workflow, "authorize");
  const deploy = workflowJob(workflow, "deploy-staging");
  assert.deepEqual(Object.keys(workflow.on), ["workflow_dispatch"]);
  assert.equal(workflow.on.workflow_dispatch.inputs.tag.required, true);
  assert.equal(workflow.on.workflow_dispatch.inputs.tag.type, "string");
  assert.equal(authorize["runs-on"], "ubuntu-latest");
  const script = jobScripts(authorize);
  assert.match(script, /const actor = "Z-M-Huang"/);
  assert.match(script, /context\.actor !== actor/);
  assert.match(script, /process\.env\.TRIGGERING_ACTOR !== actor/);
  assert.match(script, /refs\/heads\/main/);
  assert.match(script, /refs\/pull\/\$\{preview\[1\]\}\/head/);
  assert.match(script, /core\.setOutput\("revision", revision\)/);
  assert.match(script, /core\.setOutput\("tag", tag\)/);
  actionSteps(deploy, "actions/checkout");
  assert.doesNotMatch(JSON.stringify(workflow), /image-release-policy/);
  assert.deepEqual([deploy.needs].flat(), ["authorize"]);
  assert.ok(!Object.values(workflow.jobs).some((job) => job.uses === "./.github/workflows/staging-migration-rehearsal.yml"));
  assert.deepEqual(new Set(deploy["runs-on"]), new Set(["home-server", "bash", "non-root"]));
  assert.equal(deploy.environment, "staging-migration");
}

test("staging deployment is owner-gated and manual-only across checkout upgrades", async () => {
  const workflow = await readWorkflow("deploy-stage.yml");
  assertStagingPolicy(workflow);
  const upgraded = structuredClone(workflow);
  for (const step of upgraded.jobs["deploy-staging"].steps) {
    step.name = "Renamed deployment step";
    if (step.uses) step.uses = step.uses.split("@")[0] + "@v99";
  }
  assertStagingPolicy(parseWorkflow(stringifyWorkflow(upgraded, { indent: 4, sortKeys: true, forceQuotes: true })));
  const invalid = structuredClone(workflow);
  invalid.on.push = { branches: ["main"] };
  assert.throws(() => assertStagingPolicy(invalid));
});

test("staging deployment shares source verification and pinned healthy startup", async () => {
  const [workflow, helper, imagePolicy] = await Promise.all([
    readWorkflow("deploy-stage.yml"),
    readFile(new URL("../../.github/scripts/deploy-staging-image.sh", import.meta.url), "utf8"),
    readFile(new URL("../../.github/scripts/staging-image.sh", import.meta.url), "utf8"),
  ]);
  const deployJob = workflowJob(workflow, "deploy-staging");
  const deploy = jobScripts(deployJob);
  assert.equal(workflow.permissions.packages, "read");
  for (const scope of [workflow, ...Object.values(workflow.jobs)]) {
    for (const permission of ["actions", "pull-requests", "statuses"]) assert.equal(scope.permissions?.[permission], undefined);
  }
  assert.deepEqual([deployJob.needs].flat(), ["authorize"]);
  assert.equal(runStep(deployJob, "docker login").env.DENSE_MEM_STAGE_POSTGRES_DSN, "${{ secrets.PGVECTOR_STAGE_DSN }}");
  assert.match(deploy, /git -C \.staging-image-source rev-parse HEAD/);
  assert.match(deploy, /deploy-staging-copy\.sh/);
  assert.doesNotMatch(Object.values(workflow.jobs).map(jobScripts).join("\n"), /go test/);
  assert.match(deploy, /deployment_script="\$\{HOME\}\/dense-mem-stage\/deploy-staging-copy\.sh"/);
  assert.doesNotMatch(deploy, /stop-staging-server\.sh/);
  assert.match(deploy, /Install the host-only staging deployment script before deploying/);
  assert.match(deploy, /exec "\$\{deployment_script\}"/);
  assert.match(helper, /source .*staging-image\.sh/);
  assert.match(helper, /migration-rehearsal\.lock/);
  assert.match(helper, /flock --wait 600 9/);
  assert.match(imagePolicy, /org\.opencontainers\.image\.revision/);
  assert.match(imagePolicy, /org\.opencontainers\.image\.variant/);
  assert.match(imagePolicy, /docker pull "\$image"/);
  assert.match(imagePolicy, /export DENSE_MEM_IMAGE="\$\{image_tag\}@\$\{image_digest\}"/);
  assert.match(helper, /docker compose up -d --pull always --no-deps --wait --wait-timeout 3000 server/);
  assert.doesNotMatch(helper, /docker compose logs/);
});

test("manual staging deployment budget leaves time for image transfer and failure cleanup", async () => {
  const helper = await readFile(new URL("../../.github/scripts/deploy-staging-image.sh", import.meta.url), "utf8");
  const lockWait = Number(helper.match(/flock --wait (\d+) 9/)[1]);
  const startupWait = Number(helper.match(/--wait-timeout (\d+) server/)[1]);
  const cleanupWait = Number(helper.match(/docker compose stop --timeout (\d+) server/)[1]);
  const cleanupDeadline = helper.match(/timeout --signal=TERM --kill-after=(\d+)s (\d+)s docker compose stop --timeout \d+ server/);
  assert.ok(cleanupDeadline, "cleanup must have its own bounded process group");
  const cleanupGraceSeconds = Number(cleanupDeadline[1]);
  const cleanupSeconds = Number(cleanupDeadline[2]);
  assert.ok(cleanupSeconds > cleanupWait, "cleanup must retain the configured container stop wait");
  const job = "deploy-staging";
  const workflow = await readWorkflow("deploy-stage.yml");
  const definition = workflowJob(workflow, job);
  const execution = runStep(definition, "docker login");
  const source = execution.run;
  const deadline = source.match(/timeout --signal=TERM --kill-after=(\d+)s --verbose (\d+)m bash -euo pipefail <<'DEPLOY'/);
  assert.ok(deadline, `${job} must bound the entire login and deployment operation`);
  const graceSeconds = Number(deadline[1]);
  const operationSeconds = Number(deadline[2]) * 60;
  const preparation = definition.steps.slice(0, definition.steps.indexOf(execution));
  const setupGo = actionStep(definition, "actions/setup-go");
  assert.equal(setupGo.with.cache, false, "staging Go setup must disable the post-job cache save");
  for (const step of [...actionSteps(definition, "actions/checkout"), setupGo]) {
    assert.ok(preparation.includes(step), "checkout and Go setup must precede deployment");
  }
  for (const step of preparation) assert.ok(Number(step["timeout-minutes"]) > 0, "preparation must be bounded");
  const preparationSeconds = preparation.reduce((sum, step) => sum + Number(step["timeout-minutes"]) * 60, 0);
  const jobSeconds = Number(definition["timeout-minutes"]) * 60;
  assert.ok(operationSeconds > lockWait + startupWait, `${job} must retain its configured lock and startup waits`);
  assert.ok(graceSeconds > cleanupSeconds + cleanupGraceSeconds, `${job} must allow bounded candidate cleanup before forced termination`);
  assert.ok(jobSeconds > preparationSeconds + operationSeconds + graceSeconds, `${job} must reserve time outside the bounded deployment operation`);
  assert.ok(source.indexOf(deadline[0]) < source.indexOf("docker login"));
  assert.ok(source.indexOf("docker login") < source.indexOf('exec "${deployment_script}"'));
  await execFileAsync("bash", ["-n", "-c", execution.run]);
});

test("owner-admin PR pushes run automatically without an approval label", () => {
  assert.deepEqual(
    decidePreviewEvent({
      ...baseEvent,
      pullRequestAuthor: "Z-M-Huang",
      pullRequestAuthorPermission: "admin",
    }),
    { mode: "attempt", reason: "owner_admin_pr" },
  );
});

test("preview resolver falls back to GraphQL after a too-many-files REST response", async () => {
  const headSHA = "a".repeat(40);
  const error = Object.assign(new Error("Request failed"), {
    status: 422,
    response: { data: { message: "The request could not be processed because too many files changed" } },
  });
  let graphQLCalled = false;
  const resolved = await resolvePreviewAttempt({
    github: {
      rest: { pulls: { get: async () => { throw error; } } },
      graphql: async (_query, variables) => {
        graphQLCalled = true;
        assert.deepEqual(variables, { owner: "markhuangai", repo: "dense-mem", number: 42, labelCursor: null });
        return {
          repository: {
            pullRequest: {
              number: 42,
              state: "OPEN",
              baseRefName: "main",
              headRefOid: headSHA,
              author: { login: "Z-M-Huang" },
              headRepository: { nameWithOwner: "markhuangai/dense-mem" },
              labels: {
                nodes: [{ name: "deploy-test-image" }],
                pageInfo: { hasNextPage: false, endCursor: null },
              },
            },
          },
        };
      },
    },
    context: {
      repo: { owner: "markhuangai", repo: "dense-mem" },
      payload: { action: "synchronize", pull_request: { number: 42, head: { sha: headSHA } } },
    },
    actorPermission: "admin",
    authorPermission: "admin",
  });

  assert.equal(graphQLCalled, true);
  assert.deepEqual(resolved, {
    mode: "attempt",
    reason: "owner_admin_pr",
    removeLabel: true,
    pullNumber: 42,
    headSha: headSHA,
    headRepository: "markhuangai/dense-mem",
  });
});

test("preview resolver follows GraphQL label pages after a too-many-files REST response", async () => {
  const headSHA = "c".repeat(40);
  const error = Object.assign(new Error("Request failed"), {
    status: 422,
    response: { data: { message: "The request could not be processed because too many files changed" } },
  });
  const cursors = [];
  const resolved = await resolvePreviewAttempt({
    github: {
      rest: { pulls: { get: async () => { throw error; } } },
      graphql: async (query, variables) => {
        assert.match(query, /labels\(first: 100, after: \$labelCursor\)/);
        cursors.push(variables.labelCursor);
        const labels = variables.labelCursor === null
          ? {
              nodes: Array.from({ length: 100 }, (_, index) => ({ name: `other-label-${index}` })),
              pageInfo: { hasNextPage: true, endCursor: "labels-page-1" },
            }
          : {
              nodes: [{ name: "deploy-test-image" }],
              pageInfo: { hasNextPage: false, endCursor: null },
            };
        return {
          repository: {
            pullRequest: {
              number: 42,
              state: "OPEN",
              baseRefName: "main",
              headRefOid: headSHA,
              author: { login: "Z-M-Huang" },
              headRepository: { nameWithOwner: "markhuangai/dense-mem" },
              labels,
            },
          },
        };
      },
    },
    context: {
      repo: { owner: "markhuangai", repo: "dense-mem" },
      payload: { action: "synchronize", pull_request: { number: 42, head: { sha: headSHA } } },
    },
    actorPermission: "admin",
    authorPermission: "admin",
  });

  assert.deepEqual(cursors, [null, "labels-page-1"]);
  assert.deepEqual(resolved, {
    mode: "attempt",
    reason: "owner_admin_pr",
    removeLabel: true,
    pullNumber: 42,
    headSha: headSHA,
    headRepository: "markhuangai/dense-mem",
  });
});

test("preview resolver does not mask unrelated pull-request API failures", async () => {
  const error = Object.assign(new Error("service unavailable"), { status: 503 });
  let graphQLCalled = false;

  await assert.rejects(
    resolvePreviewAttempt({
      github: {
        rest: { pulls: { get: async () => { throw error; } } },
        graphql: async () => {
          graphQLCalled = true;
          return null;
        },
      },
      context: {
        repo: { owner: "markhuangai", repo: "dense-mem" },
        payload: { action: "synchronize", pull_request: { number: 42, head: { sha: "b".repeat(40) } } },
      },
      actorPermission: "admin",
      authorPermission: "admin",
    }),
    /service unavailable/,
  );
  assert.equal(graphQLCalled, false);
});

test("non-owner pushes wait for a fresh approval", () => {
  assert.deepEqual(decidePreviewEvent(baseEvent), {
    mode: "skipped",
    reason: "approval_required",
  });
});

test("an admin-applied label starts a preview attempt and is consumed", () => {
  assert.deepEqual(
    decidePreviewEvent({
      ...baseEvent,
      action: "labeled",
      eventLabel: "deploy-test-image",
      actorPermission: "admin",
      hasPreviewLabel: true,
    }),
    { mode: "attempt", reason: "admin_label", removeLabel: true },
  );
});

test("a non-admin label is removed without authorizing a build", () => {
  assert.deepEqual(
    decidePreviewEvent({
      ...baseEvent,
      action: "labeled",
      eventLabel: "deploy-test-image",
      actorPermission: "read",
      hasPreviewLabel: true,
    }),
    {
      mode: "skipped",
      reason: "deploy-test-image approval requires a repository admin",
      removeLabel: true,
    },
  );
});

test("irrelevant label events do not replace an existing policy status", () => {
  assert.deepEqual(
    decidePreviewEvent({
      ...baseEvent,
      action: "labeled",
      eventLabel: "documentation",
    }),
    { mode: "noop", reason: "irrelevant_label" },
  );
});

test("reruns for an obsolete head do not touch the current head", () => {
  assert.deepEqual(
    decidePreviewEvent({ ...baseEvent, triggerHeadMatches: false }),
    { mode: "noop", reason: "stale_event" },
  );
});

test("main containment accepts only ahead or identical comparisons", () => {
  assert.equal(compareContainsMain("ahead"), true);
  assert.equal(compareContainsMain("identical"), true);
  assert.equal(compareContainsMain("behind"), false);
  assert.equal(compareContainsMain("diverged"), false);
});

test("RC selection requires exactly one PR merged as the main commit", () => {
  const pull = {
    number: 42,
    merged_at: "2026-08-12T00:00:00Z",
    merge_commit_sha: "main-sha",
    base: { ref: "main" },
  };
  assert.equal(selectMergedPull([pull], "main-sha").pull, pull);
  assert.equal(selectMergedPull([], "main-sha").pull, null);
  assert.equal(selectMergedPull([pull, { ...pull, number: 43 }], "main-sha").pull, null);
});

test("policy receipts bind the PR, run, attempt, and run URL", () => {
  const receipt = parseSuccessfulPolicyStatus({
    statuses: [
      {
        id: 2,
        context: "PR test image policy",
        state: "success",
        description: "Published test-42 (run 123456, attempt 2).",
        target_url: "https://github.com/markhuangai/dense-mem/actions/runs/123456",
      },
    ],
    pullNumber: 42,
    serverUrl: "https://github.com",
    repository: "markhuangai/dense-mem",
  });

  assert.deepEqual(receipt.status, {
    runId: "123456",
    runAttempt: "2",
    targetUrl: "https://github.com/markhuangai/dense-mem/actions/runs/123456",
  });
});

test("a newer failed policy status invalidates an older success", () => {
  const receipt = parseSuccessfulPolicyStatus({
    statuses: [
      {
        id: 1,
        context: "PR test image policy",
        state: "success",
        description: "Published test-42 (run 123456, attempt 1).",
        target_url: "https://github.com/markhuangai/dense-mem/actions/runs/123456",
      },
      {
        id: 2,
        context: "PR test image policy",
        state: "failure",
        description: "Preview publication failed.",
        target_url: "https://github.com/markhuangai/dense-mem/actions/runs/123457",
      },
    ],
    pullNumber: 42,
    serverUrl: "https://github.com",
    repository: "markhuangai/dense-mem",
  });

  assert.equal(receipt.status, null);
  assert.match(receipt.reason, /failure/);
});

test("policy receipts reject mismatched PRs, run URLs, and descriptions", () => {
  const base = {
    id: 2,
    context: "PR test image policy",
    state: "success",
    description: "Published test-42 (run 123456, attempt 2).",
    target_url: "https://github.com/markhuangai/dense-mem/actions/runs/123456",
  };
  const input = {
    statuses: [base],
    pullNumber: 42,
    serverUrl: "https://github.com",
    repository: "markhuangai/dense-mem",
  };

  assert.equal(
    parseSuccessfulPolicyStatus({
      ...input,
      statuses: [{ ...base, description: base.description.replace("test-42", "test-43") }],
    }).status,
    null,
  );
  assert.match(
    parseSuccessfulPolicyStatus({
      ...input,
      statuses: [{ ...base, target_url: "https://example.invalid/run/123456" }],
    }).reason,
    /run URL is invalid/,
  );
  assert.equal(
    parseSuccessfulPolicyStatus({
      ...input,
      statuses: [{ ...base, description: "Published test-42." }],
    }).status,
    null,
  );
});

test("deleted pull-request repositories retain the event head for later validation", () => {
  const headSha = "a".repeat(40);
  assert.deepEqual(
    policy.resolvePullRequestEvent(
      {
        action: "synchronize",
        pull_request: {
          number: 42,
          head: { sha: headSha, repo: null },
          base: { repo: { full_name: "markhuangai/dense-mem" } },
        },
      },
      "write",
    ),
    {
      action: "synchronize",
      eventLabel: "",
      triggerHead: headSha,
      pullNumber: 42,
      actorPermission: "write",
    },
  );
});

test("RC reuse API policy requires the trusted preview run", () => {
  const pull = { number: 42 };
  const policyStatus = { runId: "123456", runAttempt: "2" };
  const workflowRun = {
    id: 123456,
    run_attempt: 2,
    event: "pull_request_target",
    conclusion: "success",
    path: ".github/workflows/pr-test-image.yml",
    display_title: "PR test image: PR #42",
  };
  const input = {
    pull,
    policyStatus,
    workflowRun,
  };

  assert.deepEqual(decideRcPreview(input), { eligible: true, reason: "" });
  assert.equal(
    decideRcPreview({
      ...input,
      workflowRun: { ...workflowRun, conclusion: "failure" },
    }).eligible,
    false,
  );
});

test("stable seed refresh requires trusted successful promotion and release even if Python publishing fails", async () => {
  const { releaseIdentity, dispatchRequest } = await import("../../.github/scripts/seed-refresh.mjs");
  const repository = { full_name: "markhuangai/dense-mem" };
  const run = { id: 51, status: "completed", conclusion: "failure", repository, head_repository: repository, event: "workflow_dispatch",
    path: ".github/workflows/release.yml", head_branch: "main", run_attempt: 2 };
  const source = "b".repeat(40), digest = "sha256:" + "d".repeat(64);
  const jobs = ["Promote release and demo images", "Create GitHub Release v2.9.6 " + source + " " + digest, "Verify changed Python stable release"]
    .map((name, i) => ({ name, status: "completed", conclusion: i === 2 ? "failure" : "success" }));
  assert.deepEqual(releaseIdentity(run, jobs, 2), { run: 51, source, tag: "v2.9.6", image: "ghcr.io/markhuangai/dense-mem@" + digest });
  for (const change of [{ head_branch: "other" }, { head_repository: {} }, { path: "release.yml" }, { run_attempt: 3 }, { event: "push" }]) {
    assert.throws(() => releaseIdentity({ ...run, ...change }, jobs, 2));
  }
  for (const invalid of [jobs.slice(1), jobs.slice(0, 1), [...jobs, jobs[1]], [jobs[0], { ...jobs[1], conclusion: "failure" }],
    [jobs[0], { ...jobs[1], name: jobs[1].name.replace("v2.9.6", "v2.9.6-rc.1") }]]) assert.throws(() => releaseIdentity(run, invalid, 2));
  assert.deepEqual(dispatchRequest({ release_run: "51" }), { run: 51 });
  assert.throws(() => dispatchRequest({ candidate: "{}", release_run: "51" }));
  const candidate = { dataset: "popqa", version: "20261116T150001234Z-v2.9.6", image: "ghcr.io/markhuangai/dense-mem-eval-postgres@" + digest,
    config: digest, checkout: source, previous: null, pr: null };
  const request_id = "d".repeat(64);
  assert.throws(() => dispatchRequest({ release_run: "51", request_id }));
  for (const id of ["", "unknown", undefined]) assert.throws(() => dispatchRequest({ candidate: JSON.stringify(candidate), request_id: id }));
  const local = changes => dispatchRequest({ candidate: JSON.stringify({ ...candidate, ...changes }), request_id });
  assert.deepEqual(local({}), { local: candidate });
  for (const invalid of [{ dataset: "bootstrap" }, { version: "latest" }, { image: digest }, { previous: "latest" }, { checkout: "main" }]) assert.throws(() => local(invalid));
  const workflow = await readWorkflow("refresh-evaluation-seeds.yml");
  assert.deepEqual(workflow.on.workflow_run, { workflows: ["Release"], types: ["completed"], branches: ["main"] });
  assert.equal(workflow.permissions.packages, "read");
  for (const name of ["admit", "migrate", "publish"]) assertHostedJob(workflow, name);
  assert.equal(workflow.jobs.publish.permissions.packages, "write");
  assert.equal(workflow.jobs.publish.concurrency.queue, "max");
  assert.equal(workflow.jobs.publish.concurrency["cancel-in-progress"], false);
  const stable = await readWorkflow("release.yml");
  for (const job of ["promote-images", "create-github-release"]) {
    assert.deepEqual(stable.jobs[job].concurrency, workflow.jobs.publish.concurrency);
  }
  assert.equal(workflow.jobs.migrate.name, "Migrate ${{ matrix.dataset }} ${{ needs.admit.outputs.fingerprint }}");
  assert.match(workflow.jobs.publish.if, /needs.migrate.result == 'success'/);
  assert.deepEqual(workflow.jobs.publish.needs, ["admit", "migrate"]);
  assert.match((await readWorkflow("release.yml")).jobs["create-github-release"].name, /needs.promote-images.outputs.digest/);
});
