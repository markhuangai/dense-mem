"use strict";

const fs = require("node:fs");
const { execFileSync } = require("node:child_process");
const { performance } = require("node:perf_hooks");
const { setTimeout: delay } = require("node:timers/promises");
const { compareContainsMain, selectMergedPull } = require("./image-release-policy.cjs");

const COMMIT_SHA = /^[0-9a-f]{40}$/;
const TEST_TAG_PATTERN = /^test-([1-9][0-9]*)$/;
const PRERELEASE_TAG_PATTERN = /^v[0-9]+\.[0-9]+\.[0-9]+-rc\.[0-9]+$/;
const PREVIEW_LABELS = Object.freeze([
  "io.dense-mem.preview.pr",
  "io.dense-mem.preview.head",
  "io.dense-mem.preview.main",
  "io.dense-mem.preview.run-id",
  "io.dense-mem.preview.run-attempt",
]);
const RELEASE_WORKFLOW = ".github/workflows/release-rc.yml";
const CONFIRMED_NO_RELEASE_STEP = "Record confirmed no-release decision";
const DEFAULT_BATCH_LIMIT = 200;
const TARGET_CONCURRENCY = 8;
const DEFAULT_PREVIEW_QUIESCE_POLL_MILLISECONDS = 60_000;
const DEFAULT_PREVIEW_QUIESCE_MAX_POLL_MILLISECONDS = 300_000;
const DEFAULT_PREVIEW_QUIESCE_MAX_WAIT_MILLISECONDS = 90 * 60 * 1_000;
const ACTIVE_RUN_STATUSES = Object.freeze(["queued", "in_progress", "waiting", "requested", "pending"]);
const PREVIEW_PUBLICATION_JOB_NAMES = Object.freeze(["Build untrusted preview", "Publish trusted preview"]);

function testPrFromTag(tag) {
  const match = TEST_TAG_PATTERN.exec(tag || "");
  return match ? Number(match[1]) : null;
}

function isTestTag(tag) {
  return testPrFromTag(tag) !== null;
}

function selectedTestTags(tags, eligiblePrs, targetPr) {
  const selected = [];
  for (const tag of tags || []) {
    const pr = testPrFromTag(tag);
    if (pr !== null && (targetPr === null ? eligiblePrs.has(pr) : pr === targetPr)) {
      selected.push(tag);
    }
  }
  return selected;
}

function labelsPreviewPr(labels) {
  const value = labels?.["io.dense-mem.preview.pr"];
  const pr = testPrFromTag(`test-${value}`);
  if (pr === null) return null;
  for (const label of PREVIEW_LABELS) {
    if (typeof labels[label] !== "string" || labels[label].trim() === "") return null;
  }
  return pr;
}

function normalizeVersion(version) {
  const digest = version.digest || version.name;
  if (typeof version.id !== "number" || !/^sha256:[0-9a-f]{64}$/.test(digest || "")) {
    throw new Error("package version has an invalid id or digest");
  }
  return {
    id: version.id,
    digest,
    tags: [...new Set(version.tags || version.metadata?.container?.tags || [])].sort(),
    previewPr: version.previewPr ?? labelsPreviewPr(version.labels),
    imageRevision: version.imageRevision ?? null,
    children: [...new Set(version.children || [])],
  };
}

function releaseTargetSha(run, repository = run?.repository?.full_name) {
  if (!repository || run?.path !== RELEASE_WORKFLOW || run.event !== "workflow_run" ||
      run.head_branch !== "main" || run.repository?.full_name !== repository ||
      run.head_repository?.full_name !== repository) return null;
  const match = /^Release prerelease: ([0-9a-f]{40})$/.exec(run.display_title || "");
  return match && match[0] === run.display_title ? match[1] : null;
}

function previewRunForPull(run, pullNumber) {
  const title = run?.display_title || run?.displayTitle;
  return title === `PR test image: PR #${pullNumber}`;
}

function isActivePreviewStatus(status) {
  return ACTIVE_RUN_STATUSES.includes(status);
}

async function previewPublicationIsActive(api, run) {
  if (!isActivePreviewStatus(run.status)) return false;
  const jobs = await api.jobs(run.id);
  if (jobs.some((job) => PREVIEW_PUBLICATION_JOB_NAMES.includes(job.name) && isActivePreviewStatus(job.status))) {
    return true;
  }
  const publish = jobs.find((job) => job.name === "Publish trusted preview");
  if (publish?.status === "completed") return false;
  const build = jobs.find((job) => job.name === "Build untrusted preview");
  if (build?.status === "completed" && build.conclusion !== "success") return false;
  return true;
}

function releaseOutcome({ run, jobs, mergeCommitSha }) {
  if (!run || releaseTargetSha(run) !== mergeCommitSha || run.conclusion !== "success") {
    return { eligible: false, reason: "the prerelease workflow did not complete successfully for the merge" };
  }
  const classifier = (jobs || []).find((job) => job.name === "Classify release changes");
  if (!classifier || classifier.conclusion !== "success") {
    return { eligible: false, reason: "the release classifier did not complete successfully" };
  }
  const publicationNames = new Set([
    "Publish prerelease image / Build and push prerelease image",
    "Promote preview image",
  ]);
  const publicationJobs = (jobs || []).filter((job) => publicationNames.has(job.name));
  if (publicationJobs.some((job) => ["failure", "cancelled", "timed_out", "action_required"].includes(job.conclusion))) {
    return { eligible: false, reason: "a prerelease publication job failed" };
  }
  const noRelease = (jobs || []).find((job) => job.name === "No prerelease required");
  if (publicationJobs.some((job) => job.conclusion === "success") && noRelease?.conclusion === "success") {
    return { eligible: false, reason: "release workflow reported both publication and no-release decisions" };
  }
  if (publicationJobs.some((job) => job.conclusion === "success")) {
    return { eligible: true, reason: "prerelease publication completed" };
  }
  if (noRelease?.conclusion === "success") {
    const prepare = jobs.find((job) => job.name === "Prepare prerelease");
    if (prepare?.conclusion === "skipped" || noRelease.steps?.some(
      (step) => step.name === CONFIRMED_NO_RELEASE_STEP && step.conclusion === "success",
    )) {
      return { eligible: true, reason: "the workflow confirmed no prerelease was required" };
    }
    return { eligible: false, reason: "the historical no-release decision may reflect an advance of main" };
  }
  return { eligible: false, reason: "the release workflow has no complete publication decision" };
}

function cleanupEligibility({ pull, release, releasedImage = false, supersedingPull = null, allowLegacy = false }) {
  if (!pull || String(pull.state).toLowerCase() !== "closed") {
    return { eligible: false, reason: "the pull request is not closed" };
  }
  if (!pull.merged_at) {
    return { eligible: true, reason: "closed without merge" };
  }
  if (!COMMIT_SHA.test(pull.merge_commit_sha || "")) {
    return { eligible: false, reason: "the merged pull request has no valid merge commit" };
  }
  const outcome = release ? releaseOutcome({
    run: release.run,
    jobs: release.jobs,
    mergeCommitSha: pull.merge_commit_sha,
  }) : { eligible: false, reason: "waiting for the prerelease workflow" };
  if (outcome.eligible) return outcome;
  if (releasedImage) {
    return { eligible: true, reason: "verified prerelease image metadata" };
  }
  if (supersedingPull) {
    return { eligible: true, reason: "superseded by a later pull request merged into main" };
  }
  if (!release && allowLegacy) {
    return { eligible: true, reason: "explicit legacy cleanup override" };
  }
  return outcome;
}

function hasReleasedImage(versions, mergeCommitSha) {
  return versions.some((version) =>
    version.imageRevision === mergeCommitSha &&
    (version.tags || []).some((tag) => PRERELEASE_TAG_PATTERN.test(tag)),
  );
}

function reachableFrom(versions, roots) {
  const byDigest = new Map(versions.map((version) => [version.digest, version]));
  const reachable = new Set();
  const queue = [...roots];
  while (queue.length > 0) {
    const digest = queue.shift();
    if (reachable.has(digest)) continue;
    reachable.add(digest);
    const version = byDigest.get(digest);
    for (const child of version?.children || []) {
      if (!reachable.has(child)) queue.push(child);
    }
  }
  return reachable;
}

function postOrder(versions, rootDigest) {
  const byDigest = new Map(versions.map((version) => [version.digest, version]));
  const visited = new Set();
  const ordered = [];
  const visit = (digest) => {
    if (visited.has(digest)) return;
    visited.add(digest);
    for (const child of byDigest.get(digest)?.children || []) visit(child);
    ordered.push(digest);
  };
  visit(rootDigest);
  return ordered;
}

function buildDetachedDeletionPlan({ versions, detachedDigest, selectedTags = [] }) {
  const normalized = versions.map(normalizeVersion);
  const byDigest = new Map(normalized.map((version) => [version.digest, version]));
  const detached = byDigest.get(detachedDigest);
  if (!detached) {
    return {
      actions: [],
      blocked: [{ digest: detachedDigest, reason: "detached manifest is absent from package versions" }],
      protectedDigests: [],
      cost: 0,
    };
  }

  const detachedSubtree = reachableFrom(normalized, [detachedDigest]);
  const externalRoots = normalized.filter((version) => !detachedSubtree.has(version.digest));
  const retainedRoots = normalized.filter((version) => version.digest !== detachedDigest && detachedSubtree.has(version.digest) &&
    version.tags.some((tag) => !isTestTag(tag) || !selectedTags.includes(tag)));
  const protectedDigests = reachableFrom(normalized, [
    ...externalRoots.map((version) => version.digest),
    ...retainedRoots.map((version) => version.digest),
  ]);
  if (protectedDigests.has(detachedDigest)) {
    return {
      actions: [],
      blocked: [{ digest: detachedDigest, reason: "detached manifest is referenced by a retained manifest graph" }],
      protectedDigests: [...protectedDigests],
      cost: 0,
    };
  }
  const blocked = [];
  const actions = [];
  for (const digest of postOrder(normalized, detachedDigest).reverse()) {
    const version = byDigest.get(digest);
    if (!version) {
      blocked.push({ digest, reason: "generated manifest is absent from package versions" });
      continue;
    }
    if (protectedDigests.has(digest)) continue;
    if (digest === detachedDigest) {
      const unexpectedTags = version.tags.filter((tag) => !selectedTags.includes(tag));
      if (unexpectedTags.length > 0) {
        blocked.push({ digest, reason: "detached manifest has a retained tag" });
        continue;
      }
    } else if (version.tags.length > 0) {
      blocked.push({ digest, reason: "generated manifest has a retained tag" });
      continue;
    }
    actions.push({
      type: "delete",
      versionId: version.id,
      digest: version.digest,
      tags: digest === detachedDigest ? [...selectedTags] : [],
    });
  }
  return { actions, blocked, protectedDigests: [...protectedDigests], cost: actions.length };
}

function validateCleanupState(target) {
  if (String(target.pull?.state).toLowerCase() !== "closed") {
    throw new Error("pull request changed state before cleanup");
  }
  const eligibility = cleanupEligibility(target);
  if (!eligibility.eligible) {
    throw new Error(`cleanup eligibility changed before deletion: ${eligibility.reason}`);
  }
  return eligibility;
}

function deletionCost(versions, actions) {
  return actions.reduce((total, action) => {
    if (action.type !== "detach") return total + 1;
    return total + action.tags.length * reachableFrom(versions, [action.digest]).size;
  }, 0);
}

function buildDeletionPlan({ versions, eligiblePrs = new Set(), targetPr = null, maxActions = DEFAULT_BATCH_LIMIT }) {
  const normalized = versions.map(normalizeVersion);
  const byDigest = new Map(normalized.map((version) => [version.digest, version]));
  const selectedByDigest = new Map();
  const selectedOrphanDigests = new Set();
  const protectedRoots = [];

  for (const version of normalized) {
    const selected = selectedTestTags(version.tags, eligiblePrs, targetPr);
    if (selected.length > 0) selectedByDigest.set(version.digest, selected);
    const ownedOrphan = version.tags.length === 0 && version.previewPr !== null && version.previewPr !== undefined &&
      (targetPr === null ? eligiblePrs.has(version.previewPr) : version.previewPr === targetPr);
    if (ownedOrphan) selectedOrphanDigests.add(version.digest);
    const retained = version.tags.some((tag) => !isTestTag(tag)) ||
      version.tags.some((tag) => isTestTag(tag) && !selected.includes(tag));
    if (retained) protectedRoots.push(version.digest);
  }

  const protectedDigests = reachableFrom(normalized, protectedRoots);
  const actions = [];
  const actionDigests = new Set();
  const blocked = [];

  for (const version of normalized) {
    const selected = selectedByDigest.get(version.digest) || [];
    if (selected.length === 0 && !selectedOrphanDigests.has(version.digest)) continue;
    if (protectedDigests.has(version.digest)) {
      if (selected.length > 0) actions.push({ type: "detach", versionId: version.id, digest: version.digest, tags: selected });
      continue;
    }
    if (selected.length === 0) {
      actions.push({ type: "delete", versionId: version.id, digest: version.digest, tags: [] });
      actionDigests.add(version.digest);
      continue;
    }
    const allTagsSelected = version.tags.every((tag) => selected.includes(tag));
    if (!allTagsSelected) {
      actions.push({ type: "detach", versionId: version.id, digest: version.digest, tags: selected });
      continue;
    }
    actions.push({ type: "delete", versionId: version.id, digest: version.digest, tags: selected });
    actionDigests.add(version.digest);
  }

  function addOrphanedChildren(digest) {
    const version = byDigest.get(digest);
    for (const childDigest of version?.children || []) {
      if (protectedDigests.has(childDigest) || actionDigests.has(childDigest)) continue;
      const child = byDigest.get(childDigest);
      if (!child) {
        blocked.push({ digest: childDigest, reason: "manifest child is absent from package versions" });
        continue;
      }
      if (child.tags.length > 0) {
        blocked.push({ digest: childDigest, reason: "manifest child has a retained tag" });
        continue;
      }
      const ownedByTarget = targetPr === null ? eligiblePrs.has(child.previewPr) : child.previewPr === targetPr;
      if (!ownedByTarget) {
        blocked.push({ digest: childDigest, reason: "untagged manifest child is missing or owned by another pull request" });
        continue;
      }
      actions.push({ type: "delete", versionId: child.id, digest: child.digest, tags: [] });
      actionDigests.add(child.digest);
      addOrphanedChildren(childDigest);
    }
  }

  for (const action of actions.filter(({ type }) => type === "delete")) {
    addOrphanedChildren(action.digest);
  }

  const uniqueActions = [];
  const actionKeys = new Set();
  for (const action of actions) {
    const key = `${action.type}:${action.versionId}:${action.tags?.join(",") || ""}`;
    if (!actionKeys.has(key)) {
      actionKeys.add(key);
      uniqueActions.push(action);
    }
  }
  const cost = deletionCost(normalized, uniqueActions);
  if (cost > maxActions) {
    return {
      actions: [],
      blocked: [{ reason: `deletion set contains ${cost} versions; batch limit is ${maxActions}` }],
      protectedDigests: [...protectedDigests],
      cost,
    };
  }
  return { actions: uniqueActions, blocked, protectedDigests: [...protectedDigests], cost };
}

function aggregateBatch({ plans, maxActions = DEFAULT_BATCH_LIMIT }) {
  const total = plans.reduce((sum, plan) => {
    if (!plan || (plan.blocked || []).length > 0) return sum;
    return sum + (plan.cost ?? plan.actions?.length ?? 0);
  }, 0);
  return { total, allowed: total <= maxActions };
}

function planSignature(plan) {
  return JSON.stringify({
    actions: [...(plan.actions || [])].map(({ type, versionId, digest, tags }) => ({ type, versionId, digest, tags })).sort((left, right) => JSON.stringify(left).localeCompare(JSON.stringify(right))),
    blocked: [...(plan.blocked || [])].sort((left, right) => JSON.stringify(left).localeCompare(JSON.stringify(right))),
  });
}

function assertPlanUnchanged(expected, actual) {
  if (planSignature(expected) !== planSignature(actual)) {
    throw new Error("cleanup plan changed before deletion");
  }
}

async function mapWithConcurrency(values, concurrency, mapper) {
  const results = new Array(values.length);
  let next = 0;
  const worker = async () => {
    while (next < values.length) {
      const index = next;
      next += 1;
      results[index] = await mapper(values[index], index);
    }
  };
  await Promise.all(Array.from({ length: Math.min(concurrency, values.length) }, worker));
  return results;
}

class GitHubApi {
  constructor({ apiUrl, token, repository, requestTimeoutMilliseconds = 30_000 }) {
    this.apiUrl = apiUrl.replace(/\/$/, "");
    this.token = token;
    this.repository = repository;
    this.releaseRunsPromise = null;
    this.requestTimeoutMilliseconds = requestTimeoutMilliseconds;
  }

  async request(path, options = {}) {
    const method = (options.method || "GET").toUpperCase();
    const attempts = ["GET", "DELETE"].includes(method) ? 3 : 1;
    const transientCodes = new Set([
      "ECONNRESET", "ECONNREFUSED", "ETIMEDOUT", "EAI_AGAIN", "ENETUNREACH", "EPIPE",
      "UND_ERR_SOCKET", "UND_ERR_CONNECT_TIMEOUT", "UND_ERR_HEADERS_TIMEOUT", "UND_ERR_BODY_TIMEOUT", "TIMEOUT",
    ]);
    for (let attempt = 1; attempt <= attempts; attempt += 1) {
      const timeout = AbortSignal.timeout(this.requestTimeoutMilliseconds);
      const signal = options.signal ? AbortSignal.any([options.signal, timeout]) : timeout;
      let retryAfter = null;
      let responseStatus;
      try {
        const response = await fetch(`${this.apiUrl}${path}`, {
          ...options,
          signal,
          headers: {
            Accept: "application/vnd.github+json",
            Authorization: `Bearer ${this.token}`,
            "X-GitHub-Api-Version": "2022-11-28",
            ...(options.headers || {}),
          },
        });
        if (!response.ok) {
          responseStatus = response.status;
          const header = response.headers.get("retry-after");
          if (header !== null) {
            retryAfter = /^\d+(\.\d+)?$/.test(header)
              ? Number(header) * 1_000
              : Math.max(0, Date.parse(header) - Date.now());
            if (Number.isNaN(retryAfter)) retryAfter = null;
          }
          await response.body?.cancel();
          const error = new Error("GitHub API returned a failure status");
          error.status = response.status;
          throw error;
        }
        if (response.status === 204) return null;
        return await response.json();
      } catch (cause) {
        const code = options.signal?.aborted ? "ABORTED"
          : timeout.aborted ? "TIMEOUT" : cause.cause?.code || cause.code;
        const transport = typeof code === "string" && /^[A-Z][A-Z0-9_]{0,63}$/.test(code)
          ? code : "INVALID_RESPONSE";
        const status = responseStatus || cause.status;
        const prefix = status ? `GitHub API ${status}` : "GitHub API transport failure";
        const error = new Error(`${prefix} for ${method} ${path} failed after ${attempt} attempt(s); transport=${transport}`);
        error.status = status;
        error.transport_code = transport;
        error.attempts = attempt;
        const transient = status ? [429, 500, 502, 503, 504].includes(status) : transientCodes.has(transport);
        if (retryAfter > 30_000) {
          error.message += "; Retry-After exceeds the 30-second retry limit";
          throw error;
        }
        if (!transient || options.signal?.aborted || attempt === attempts) throw error;
        const milliseconds = Math.max(1_000 * attempt, retryAfter || 0);
        console.error(`${error.message}; retrying in ${milliseconds}ms`);
        try {
          await delay(milliseconds, undefined, { signal: options.signal });
        } catch {
          const cancelled = new Error(`GitHub API request for ${method} ${path} cancelled during retry delay after ${attempt} attempt(s); transport=ABORTED`);
          cancelled.transport_code = "ABORTED";
          cancelled.attempts = attempt;
          throw cancelled;
        }
      }
    }
  }

  async paged(path, { activeRuns = false } = {}) {
    const values = [];
    for (let page = 1; page <= 100; page += 1) {
      const separator = path.includes("?") ? "&" : "?";
      const response = await this.request(`${path}${separator}per_page=100&page=${page}`);
      if (activeRuns && (!Array.isArray(response?.workflow_runs) ||
          !Number.isSafeInteger(response.total_count) || response.total_count < 0 || response.total_count >= 1_000)) {
        throw new Error(`GitHub API did not return a complete active workflow list for ${path}`);
      }
      const pageValues = Array.isArray(response) ? response : response.workflow_runs || response.versions || response.jobs || response.items || [];
      values.push(...pageValues);
      if (pageValues.length < 100) {
        if (activeRuns && values.length < response.total_count) {
          throw new Error(`GitHub API did not return a complete active workflow list for ${path}`);
        }
        return values;
      }
    }
    throw new Error(`pagination exceeded the 100-page limit for ${path}`);
  }

  pull(number) {
    return this.request(`/repos/${this.repository}/pulls/${number}`);
  }

  commit(revision) {
    return this.request(`/repos/${this.repository}/commits/${revision}`);
  }

  compare(base, head) {
    return this.request(`/repos/${this.repository}/compare/${base}...${head}?per_page=1`);
  }

  async versions(packageName) {
    return this.paged(`/orgs/${this.repository.split("/")[0]}/packages/container/${encodeURIComponent(packageName)}/versions`);
  }

  releaseRuns() {
    if (!this.releaseRunsPromise) {
      this.releaseRunsPromise = this.paged(`/repos/${this.repository}/actions/workflows/release-rc.yml/runs?branch=main&event=workflow_run`);
    }
    return this.releaseRunsPromise;
  }

  async activeWorkflowRuns(path) {
    const pages = await Promise.all(ACTIVE_RUN_STATUSES.map((status) =>
      this.paged(`${path}&status=${status}`, { activeRuns: true }),
    ));
    const runs = new Map();
    for (const page of pages) {
      for (const run of page) runs.set(run.id, run);
    }
    return [...runs.values()];
  }

  previewRuns() {
    return this.activeWorkflowRuns(`/repos/${this.repository}/actions/workflows/pr-test-image.yml/runs?event=pull_request_target`);
  }

  activeReleaseRuns() {
    return this.activeWorkflowRuns(`/repos/${this.repository}/actions/workflows/release-rc.yml/runs?branch=main&event=workflow_run`);
  }

  async jobs(runId, attempt) {
    const scope = attempt === undefined ? "" : `/attempts/${attempt}`;
    return this.paged(`/repos/${this.repository}/actions/runs/${runId}${scope}/jobs`);
  }

  async deleteVersion(packageName, versionId) {
    return this.request(`/orgs/${this.repository.split("/")[0]}/packages/container/${encodeURIComponent(packageName)}/versions/${versionId}`, { method: "DELETE" });
  }

  async associatedPulls(commit) {
    return this.paged(`/repos/${this.repository}/commits/${commit}/pulls`);
  }
}

class RegistryClient {
  constructor({ image, binary = process.env.REGCTL_BIN || "regctl" }) {
    this.image = image;
    this.binary = binary;
    this.manifestCache = new Map();
    this.inspectCache = new Map();
  }

  run(args) {
    return execFileSync(this.binary, args, { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] }).trim();
  }

  manifest(ref) {
    if (!this.manifestCache.has(ref)) {
      const body = this.run(["manifest", "get", ref, "--format", "raw-body"]);
      this.manifestCache.set(ref, JSON.parse(body));
    }
    return this.manifestCache.get(ref);
  }

  labels(ref, platform) {
    const key = `${ref}|${platform || ""}`;
    if (!this.inspectCache.has(key)) {
      const args = ["image", "inspect", ref];
      if (platform) args.push("--platform", platform);
      args.push("--format", "{{json .}}");
      this.inspectCache.set(key, JSON.parse(this.run(args))?.config?.Labels || {});
    }
    return this.inspectCache.get(key);
  }

  head(ref) {
    return this.run(["manifest", "head", ref]);
  }

  detachTag(digest, tag, suffix) {
    const target = `${this.image}:${tag}`;
    const source = `${this.image}@${digest}`;
    const previewPr = testPrFromTag(tag);
    if (previewPr === null) throw new Error(`cannot detach a non-preview tag: ${tag}`);
    const labels = [
      "--label", `io.dense-mem.preview.pr=${previewPr}`,
      "--label", `io.dense-mem.preview.head=cleanup-${suffix}`,
      "--label", `io.dense-mem.preview.main=cleanup-${suffix}`,
      "--label", `io.dense-mem.preview.run-id=${suffix}`,
      "--label", "io.dense-mem.preview.run-attempt=1",
      "--label", `org.opencontainers.image.version=cleanup-${suffix}`,
    ];
    this.run(["image", "mod", source, "--create", target, ...labels]);
    const newDigest = this.head(target);
    if (!/^sha256:[0-9a-f]{64}$/.test(newDigest) || newDigest === digest) {
      throw new Error(`detaching ${target} did not create a new manifest`);
    }
    return newDigest;
  }

  scanVersions(versions, roots = versions) {
    const byDigest = new Map(versions.map((version) => [version.digest, version]));
    const visited = new Set();
    const scan = (digest, platform) => {
      if (visited.has(digest)) return;
      const version = byDigest.get(digest);
      if (!version) return;
      visited.add(digest);
      const body = this.manifest(`${this.image}@${digest}`);
      version.children = [...new Set((body.manifests || []).map((child) => child.digest).filter(Boolean))];
      if (version.children.length > 0) {
        for (const child of body.manifests || []) {
          const childPlatform = child.platform && child.platform.os && child.platform.architecture
            ? `${child.platform.os}/${child.platform.architecture}`
            : platform;
          scan(child.digest, childPlatform);
        }
        const childVersions = version.children.map((child) => byDigest.get(child)).filter(Boolean);
        const previewOwners = [...new Set(childVersions.map((child) => child.previewPr).filter((value) => value !== null && value !== undefined))];
        const revisions = [...new Set(childVersions.map((child) => child.imageRevision).filter(Boolean))];
        if (previewOwners.length === 1) version.previewPr = version.previewPr ?? previewOwners[0];
        if (revisions.length === 1) version.imageRevision = version.imageRevision ?? revisions[0];
        return;
      }
      const labels = this.labels(`${this.image}@${digest}`, platform);
      version.previewPr = version.previewPr ?? labelsPreviewPr(labels);
      version.imageRevision = version.imageRevision ?? labels["org.opencontainers.image.revision"] ?? null;
    };
    for (const version of roots) scan(version.digest);
    return versions;
  }
}

async function releaseForPull(api, pull) {
  if (!pull?.merged_at) return null;
  const runs = await api.releaseRuns();
  const matching = runs.filter((candidate) => releaseTargetSha(candidate, api.repository) === pull.merge_commit_sha);
  let newestUnresolved = null;
  for (const run of matching) {
    const receipt = await releaseReceipt(api, run);
    if (!newestUnresolved) newestUnresolved = receipt;
    if (releaseOutcome({ ...receipt, mergeCommitSha: pull.merge_commit_sha }).eligible) return receipt;
  }
  return newestUnresolved;
}

async function releaseReceipt(api, run) {
  if (run.conclusion !== "success") return { run, jobs: [] };
  if (!Number.isSafeInteger(run.id) || run.id < 1 || !Number.isSafeInteger(run.run_attempt) || run.run_attempt < 1) {
    throw new Error("prerelease receipt is missing a valid run or attempt");
  }
  return { run, jobs: await api.jobs(run.id, run.run_attempt) };
}

async function pullForNumber(api, number) {
  try {
    return await api.pull(number);
  } catch (error) {
    if (error.status === 404) return null;
    throw error;
  }
}

function isMainMerge(pull, repository) {
  return pull?.state === "closed" && Number.isSafeInteger(pull.number) && pull.number > 0 &&
    Number.isFinite(Date.parse(pull.merged_at)) && COMMIT_SHA.test(pull.merge_commit_sha || "") &&
    pull.base?.ref === "main" && pull.base.repo?.full_name === repository;
}

async function mergedPullAt(api, sha) {
  const pulls = await api.associatedPulls(sha);
  return selectMergedPull(pulls.filter((pull) => isMainMerge(pull, api.repository)), sha).pull;
}

async function latestMergedPull(api) {
  for (let ref = "main"; ref;) {
    const commit = await api.commit(ref);
    if (!COMMIT_SHA.test(commit?.sha || "") || (ref !== "main" && commit.sha !== ref) ||
        !Array.isArray(commit.parents) || (commit.parents.length > 0 && !COMMIT_SHA.test(commit.parents[0]?.sha || ""))) {
      throw new Error(`GitHub API did not return the first-parent history at ${ref}`);
    }
    const pull = await mergedPullAt(api, commit.sha);
    if (pull) return pull;
    ref = commit.parents[0]?.sha;
  }
  return null;
}

async function mainContainsMerge(api, pull) {
  const sha = pull.merge_commit_sha;
  const comparison = await api.compare(sha, "main");
  return compareContainsMain(comparison.status) && comparison.merge_base_commit?.sha === sha;
}

async function supersedingPullFor(api, pull, later) {
  if (!later || !isMainMerge(pull, api.repository) || pull.number === later.number ||
      pull.merge_commit_sha === later.merge_commit_sha || Date.parse(pull.merged_at) > Date.parse(later.merged_at)) {
    return null;
  }
  const comparison = await api.compare(pull.merge_commit_sha, later.merge_commit_sha);
  return comparison.status === "ahead" && comparison.merge_base_commit?.sha === pull.merge_commit_sha ? later : null;
}

async function waitForPreviewQuiescence(api, pullNumbers, {
  maxPolls = null,
  pollMilliseconds = DEFAULT_PREVIEW_QUIESCE_POLL_MILLISECONDS,
  maxPollMilliseconds = DEFAULT_PREVIEW_QUIESCE_MAX_POLL_MILLISECONDS,
  maxWaitMilliseconds = DEFAULT_PREVIEW_QUIESCE_MAX_WAIT_MILLISECONDS,
  sleep = (milliseconds) => new Promise((resolve) => setTimeout(resolve, milliseconds)),
  now = () => performance.now(),
} = {}) {
  const numbers = [...new Set(pullNumbers.filter((number) => Number.isSafeInteger(number) && number > 0))];
  if (numbers.length === 0) return;
  const deadline = now() + maxWaitMilliseconds;
  let delay = Math.min(pollMilliseconds, maxPollMilliseconds);
  for (let attempt = 0; ; attempt += 1) {
    if (now() >= deadline) {
      throw new Error(`preview publication is still active for pull requests: ${numbers.join(", ")}`);
    }
    if (maxPolls !== null && attempt >= maxPolls) {
      throw new Error(`preview publication is still active for pull requests: ${numbers.join(", ")}`);
    }
    const runs = await api.previewRuns();
    if (now() >= deadline) {
      throw new Error(`preview publication is still active for pull requests: ${numbers.join(", ")}`);
    }
    const candidates = runs.filter((run) => numbers.some((number) => previewRunForPull(run, number)) && isActivePreviewStatus(run.status));
    const active = [];
    for (const run of candidates) {
      if (await previewPublicationIsActive(api, run)) active.push(run);
      if (now() >= deadline) {
        throw new Error(`preview publication is still active for pull requests: ${numbers.join(", ")}`);
      }
    }
    if (active.length === 0) {
      if (now() >= deadline) {
        throw new Error(`preview publication is still active for pull requests: ${numbers.join(", ")}`);
      }
      return;
    }
    if (maxPolls !== null && attempt + 1 >= maxPolls) {
      throw new Error(`preview publication is still active for pull requests: ${numbers.join(", ")}`);
    }
    const remaining = deadline - now();
    if (remaining <= 0) {
      throw new Error(`preview publication is still active for pull requests: ${numbers.join(", ")}`);
    }
    await sleep(Math.min(delay, remaining));
    delay = Math.min(delay * 2, maxPollMilliseconds);
  }
}

function eventPayload() {
  const eventPath = process.env.GITHUB_EVENT_PATH;
  if (!eventPath) throw new Error("GITHUB_EVENT_PATH is required");
  return JSON.parse(fs.readFileSync(eventPath, "utf8"));
}

function isManualRequest(environment) {
  return environment.GITHUB_EVENT_NAME === "workflow_dispatch" ||
    (environment.GITHUB_EVENT_NAME === "workflow_run" && environment.CLEANUP_MANUAL_SWEEP === "true");
}

async function inventoryTargets(api, versions, mergedClose = null) {
  const numbers = new Set();
  if (mergedClose) numbers.add(mergedClose.number);
  for (const version of versions) {
    for (const tag of version.tags || []) {
      const number = testPrFromTag(tag);
      if (number !== null) numbers.add(number);
    }
    if (version.previewPr != null) numbers.add(version.previewPr);
  }
  const ordered = [...numbers].sort((left, right) => left - right);
  const pulls = await mapWithConcurrency(ordered, TARGET_CONCURRENCY, (number) =>
    number === mergedClose?.number ? mergedClose : pullForNumber(api, number));
  const later = mergedClose || (pulls.some((pull) => isMainMerge(pull, api.repository)) ? await latestMergedPull(api) : null);
  return mapWithConcurrency(ordered, TARGET_CONCURRENCY, async (number, index) => {
    const pull = pulls[index];
    const [release, supersedingPull] = await Promise.all([
      releaseForPull(api, pull),
      supersedingPullFor(api, pull, later),
    ]);
    return { number, pull, release, supersedingPull };
  });
}

async function resolveTargets(api, event, versions, environment = process.env) {
  const eventName = environment.GITHUB_EVENT_NAME;
  const requested = environment.CLEANUP_PR_NUMBER;
  if (requested) {
    const number = Number(requested);
    if (!Number.isSafeInteger(number) || number < 1) throw new Error("CLEANUP_PR_NUMBER must be a positive integer");
    const pull = await pullForNumber(api, number);
    const release = await releaseForPull(api, pull);
    const later = isMainMerge(pull, api.repository) ? await latestMergedPull(api) : null;
    return [{ number, pull, release, supersedingPull: await supersedingPullFor(api, pull, later) }];
  }
  if (eventName === "pull_request_target") {
    const number = event.pull_request?.number;
    const pull = await pullForNumber(api, number);
    if (isMainMerge(pull, api.repository) && await mainContainsMerge(api, pull)) {
      return inventoryTargets(api, versions, pull);
    }
    const release = await releaseForPull(api, pull);
    return [{ number, pull, release }];
  }
  if (eventName === "workflow_run" && !isManualRequest(environment)) {
    const targetSha = releaseTargetSha(event.workflow_run, api.repository);
    if (!targetSha) return [];
    const merged = await mergedPullAt(api, targetSha);
    if (!merged) return [];
    const pull = await pullForNumber(api, merged.number);
    const release = await releaseReceipt(api, event.workflow_run);
    const later = isMainMerge(pull, api.repository) ? await latestMergedPull(api) : null;
    return [{ number: merged.number, pull, release, supersedingPull: await supersedingPullFor(api, pull, later) }];
  }
  return inventoryTargets(api, versions);
}

function runSummary(run) {
  return { id: run.id, attempt: run.run_attempt, status: run.status, conclusion: run.conclusion };
}

async function blockingActivity(api, target) {
  try {
    const previewRuns = await api.previewRuns();
    for (const run of previewRuns) {
      if (previewRunForPull(run, target.number)) {
        if (!isActivePreviewStatus(run.status) && run.status !== "completed") {
          return { reason: "preview publisher has no verified workflow status", activeRun: runSummary(run) };
        }
        if (await previewPublicationIsActive(api, run)) {
          return { reason: "preview publication is still active", activeRun: runSummary(run) };
        }
      }
    }
    if (target.pull.merged_at) {
      for (const run of await api.activeReleaseRuns()) {
        const sha = releaseTargetSha(run, api.repository);
        if (!sha || sha === target.pull.merge_commit_sha) {
          return {
            reason: sha ? "prerelease workflow is still active" : "active prerelease run has no verified merge SHA",
            activeRun: runSummary(run),
          };
        }
      }
    }
    return null;
  } catch (error) {
    return { reason: `could not verify workflow activity: ${error.message}` };
  }
}

async function readVersions(api, registry, packageName) {
  const versions = (await api.versions(packageName)).map(normalizeVersion);
  registry.scanVersions(versions);
  return versions;
}

async function refreshTarget(api, target) {
  const pull = await pullForNumber(api, target.number);
  const release = await releaseForPull(api, pull) || target.release;
  const later = target.supersedingPull;
  const supersedingPull = later && await mainContainsMerge(api, later) ? await supersedingPullFor(api, pull, later) : null;
  return { ...target, pull, release, supersedingPull };
}

function targetSummary(target) {
  const release = target.release?.run;
  const later = target.supersedingPull;
  return {
    pr: target.number,
    mergeSha: target.pull?.merged_at ? target.pull.merge_commit_sha : undefined,
    releaseRun: release ? runSummary(release) : undefined,
    supersededBy: later ? { pr: later.number, mergeSha: later.merge_commit_sha } : undefined,
  };
}

async function deleteVersion(api, packageName, action, completed) {
  try {
    await api.deleteVersion(packageName, action.versionId);
    completed.push(action);
  } catch (error) {
    if (error.status !== 404) throw error;
    completed.push({ ...action, alreadyDeleted: true });
  }
}

async function executePlan({ api, registry, packageName, versions, result }) {
  for (const action of result.actions.filter(({ type }) => type === "detach")) {
    const version = versions.find(({ id }) => id === action.versionId);
    const retainedTags = version.tags.filter((tag) => !action.tags.includes(tag));
    const detachedLimit = reachableFrom(versions, [action.digest]).size;
    for (const tag of action.tags) {
      if (registry.head(`${registry.image}:${tag}`) !== action.digest) {
        throw new Error(`cleanup tag ${tag} changed before detaching`);
      }
      const detachedDigest = registry.detachTag(action.digest, tag, `${result.pr}-${Date.now()}`);
      const refreshed = await readVersions(api, registry, packageName);
      const detachedPlan = buildDetachedDeletionPlan({ versions: refreshed, detachedDigest, selectedTags: [tag] });
      if (detachedPlan.blocked.length > 0) {
        throw new Error(`detached manifest graph is unsafe to delete: ${JSON.stringify(detachedPlan.blocked)}`);
      }
      if (detachedPlan.cost > detachedLimit) {
        throw new Error(`detached manifest graph for ${tag} contains ${detachedPlan.cost} versions; reserved ${detachedLimit}`);
      }
      for (const generated of detachedPlan.actions) {
        await deleteVersion(api, packageName, { ...generated, type: "detach", tag, generated: true }, result.completed);
      }
    }
    for (const tag of retainedTags) {
      if (registry.head(`${registry.image}:${tag}`) !== action.digest) {
        throw new Error(`retained tag ${tag} no longer points to ${action.digest} after detaching`);
      }
    }
  }
  for (const action of result.actions.filter(({ type }) => type === "delete")) {
    await deleteVersion(api, packageName, action, result.completed);
  }
}

async function cleanupImages({ api, registry, packageName, event, environment = process.env, summaries = [] }) {
  const dryRun = environment.CLEANUP_DRY_RUN === "true";
  const manual = isManualRequest(environment);
  const allowLegacy = manual && environment.CLEANUP_ALLOW_LEGACY === "true" && Boolean(environment.CLEANUP_PR_NUMBER);
  const maxActions = Number(environment.CLEANUP_BATCH_LIMIT || DEFAULT_BATCH_LIMIT);
  if (!Number.isSafeInteger(maxActions) || maxActions < 1) throw new Error("CLEANUP_BATCH_LIMIT must be a positive integer");

  let versions = await readVersions(api, registry, packageName);
  const targets = await resolveTargets(api, event, versions, environment);
  const scoped = targets.length === 1 && environment.GITHUB_EVENT_NAME !== "schedule" && !manual;
  if (!dryRun && scoped && targets[0].pull?.state === "closed") {
    await waitForPreviewQuiescence(api, [targets[0].number]);
    versions = await readVersions(api, registry, packageName);
  }

  const eligibilityInput = (target, inventory) => ({
    ...target,
    allowLegacy,
    releasedImage: Boolean(target.pull?.merged_at && hasReleasedImage(inventory, target.pull.merge_commit_sha)),
  });
  const prepared = targets.map((target) => {
    const eligibility = cleanupEligibility(eligibilityInput(target, versions));
    const plan = eligibility.eligible ? buildDeletionPlan({ versions, targetPr: target.number, maxActions }) : null;
    return { target, eligibility, plan };
  });
  const batch = manual ? aggregateBatch({ plans: prepared.map(({ plan }) => plan), maxActions }) : null;

  let remaining = maxActions;
  for (const { target, eligibility, plan } of prepared) {
    const result = { ...targetSummary(target), status: "retained", reason: eligibility.reason };
    summaries.push(result);
    if (!target.pull) {
      Object.assign(result, { status: "skipped", reason: "pull request not found" });
    }
    if (!plan) continue;
    Object.assign(result, { actions: plan.actions, blocked: plan.blocked });
    if (plan.blocked.length > 0) {
      Object.assign(result, { status: "blocked", reason: plan.blocked[0].reason });
      continue;
    }
    if (batch && !batch.allowed) {
      Object.assign(result, { status: "blocked", reason: `manual batch contains ${batch.total} versions; batch limit is ${maxActions}` });
      continue;
    }
    if (!plan.actions.length) {
      Object.assign(result, { status: dryRun ? "dry_run" : "cleaned", completed: [] });
      continue;
    }

    try {
      let currentTarget = target;
      let currentVersions = versions;
      let currentPlan = plan;
      if (!dryRun && plan.cost <= remaining) {
        currentVersions = await readVersions(api, registry, packageName);
        currentTarget = await refreshTarget(api, target);
        const currentEligibility = validateCleanupState(eligibilityInput(currentTarget, currentVersions));
        currentPlan = buildDeletionPlan({ versions: currentVersions, targetPr: target.number, maxActions });
        if (scoped) assertPlanUnchanged(plan, currentPlan);
        Object.assign(result, targetSummary(currentTarget), {
          reason: currentEligibility.reason, actions: currentPlan.actions, blocked: currentPlan.blocked,
        });
      }
      if (currentPlan.blocked.length > 0) {
        Object.assign(result, { status: "blocked", reason: currentPlan.blocked[0].reason });
        continue;
      }
      if (currentPlan.cost > remaining) {
        Object.assign(result, {
          status: manual ? "blocked" : "deferred",
          reason: `pull request needs ${currentPlan.cost} versions; ${remaining} remain in this batch`,
        });
        continue;
      }
      const activity = currentPlan.actions.length > 0 ? await blockingActivity(api, currentTarget) : null;
      if (activity) {
        Object.assign(result, { status: "deferred", ...activity });
        continue;
      }
      if (!dryRun) {
        result.completed = [];
        await executePlan({ api, registry, packageName, versions: currentVersions, result });
      }
      remaining -= currentPlan.cost;
      result.status = dryRun ? "dry_run" : "cleaned";
    } catch (error) {
      Object.assign(result, { status: "failed", error: error.message });
      throw error;
    }
  }
  return summaries;
}

function outputSummary(summary) {
  const rendered = JSON.stringify(summary, null, 2);
  console.log(rendered);
  if (process.env.GITHUB_STEP_SUMMARY) {
    fs.appendFileSync(process.env.GITHUB_STEP_SUMMARY, `### PR image cleanup\n\n\`\`\`json\n${rendered}\n\`\`\`\n`);
  }
}

async function main() {
  const repository = process.env.GITHUB_REPOSITORY;
  const token = process.env.GITHUB_TOKEN;
  const packageName = repository?.split("/")[1]?.toLowerCase();
  if (!repository || !token || !packageName) throw new Error("GITHUB_REPOSITORY, GITHUB_TOKEN, and a repository package are required");
  const api = new GitHubApi({ apiUrl: process.env.GITHUB_API_URL || "https://api.github.com", token, repository });
  const registry = new RegistryClient({ image: `ghcr.io/${repository.toLowerCase()}` });
  const summaries = [];
  try {
    await cleanupImages({ api, registry, packageName, event: eventPayload(), summaries });
  } finally {
    outputSummary({
      event: process.env.GITHUB_EVENT_NAME,
      runId: process.env.GITHUB_RUN_ID,
      runAttempt: process.env.GITHUB_RUN_ATTEMPT,
      dryRun: process.env.CLEANUP_DRY_RUN === "true",
      batchLimit: Number(process.env.CLEANUP_BATCH_LIMIT || DEFAULT_BATCH_LIMIT),
      summaries,
    });
  }
}

if (require.main === module) {
  main().catch((error) => {
    console.error(`PR image cleanup failed: ${error.message}`);
    process.exitCode = 1;
  });
}

module.exports = {
  DEFAULT_BATCH_LIMIT,
  PREVIEW_LABELS,
  TEST_TAG_PATTERN,
  buildDeletionPlan,
  buildDetachedDeletionPlan,
  aggregateBatch,
  assertPlanUnchanged,
  cleanupEligibility,
  cleanupImages,
  GitHubApi,
  hasReleasedImage,
  isTestTag,
  labelsPreviewPr,
  mapWithConcurrency,
  normalizeVersion,
  previewRunForPull,
  releaseForPull,
  releaseOutcome,
  releaseTargetSha,
  resolveTargets,
  selectedTestTags,
  testPrFromTag,
  validateCleanupState,
  waitForPreviewQuiescence,
  RegistryClient,
};
