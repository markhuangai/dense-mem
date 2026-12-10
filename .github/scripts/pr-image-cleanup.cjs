"use strict";

const fs = require("node:fs");
const { performance } = require("node:perf_hooks");
const { setTimeout: delay } = require("node:timers/promises");
const {
  compareContainsMain,
  previewImageName,
  productionImageName,
  selectMergedPull,
} = require("./image-release-policy.cjs");
const {
  PREVIEW_LABELS,
  RegistryClient,
  TEST_TAG_PATTERN,
  isAttestationOrEmpty,
  labelsPreviewPr,
  mapWithConcurrency,
  testPrFromTag,
} = require("./oci-registry-client.cjs");

const COMMIT_SHA = /^[0-9a-f]{40}$/;
const PRERELEASE_TAG_PATTERN = /^v[0-9]+\.[0-9]+\.[0-9]+-rc\.[0-9]+$/;
const RELEASE_WORKFLOW = ".github/workflows/release-rc.yml";
const CONFIRMED_NO_RELEASE_STEP = "Record confirmed no-release decision";
const DEFAULT_BATCH_LIMIT = 200;
const TARGET_CONCURRENCY = 8;
const DEFAULT_PREVIEW_QUIESCE_POLL_MILLISECONDS = 60_000;
const DEFAULT_PREVIEW_QUIESCE_MAX_POLL_MILLISECONDS = 300_000;
const DEFAULT_PREVIEW_QUIESCE_MAX_WAIT_MILLISECONDS = 90 * 60 * 1_000;
const ACTIVE_RUN_STATUSES = Object.freeze(["queued", "in_progress", "waiting", "requested", "pending"]);
const PREVIEW_PUBLICATION_JOB_NAMES = Object.freeze(["Build untrusted preview", "Publish trusted preview"]);

function createLogger(sink = (line) => console.error(line)) {
  return (level, event, fields = {}) => {
    if (typeof sink !== "function") return;
    sink(`[pr-image-cleanup] ${JSON.stringify({ level, event, ...fields })}`);
  };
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
  return (versions || []).some((version) =>
    version.imageRevision === mergeCommitSha &&
    (version.tags || []).some((tag) => PRERELEASE_TAG_PATTERN.test(tag)),
  );
}

function matchingReleasedImageTag(versions, mergeCommitSha) {
  for (const version of versions || []) {
    if (version.imageRevision !== mergeCommitSha) continue;
    const tag = (version.tags || []).find((candidate) => PRERELEASE_TAG_PATTERN.test(candidate));
    if (tag) return tag;
  }
  return null;
}

async function checkReleasedImage({
  api,
  releaseRegistry,
  versions = [],
  mergeCommitSha,
  inventoryIsReleasePackage = false,
}) {
  if (!COMMIT_SHA.test(mergeCommitSha || "")) {
    return { releasedImage: false, releasedImageTag: null };
  }
  if (inventoryIsReleasePackage) {
    const inventoryTag = matchingReleasedImageTag(versions, mergeCommitSha);
    if (inventoryTag) {
      return { releasedImage: true, releasedImageTag: inventoryTag };
    }
  }
  if (!releaseRegistry || typeof api?.tags !== "function") {
    return { releasedImage: false, releasedImageTag: null };
  }
  const tags = await api.tags();
  const candidates = (tags || []).filter((tag) =>
    PRERELEASE_TAG_PATTERN.test(tag?.name || "") && tag?.commit?.sha === mergeCommitSha,
  );
  for (const candidate of candidates) {
    let digest;
    try {
      digest = await releaseRegistry.head(`${releaseRegistry.image}:${candidate.name}`);
    } catch (error) {
      if (error.status === 404) continue;
      throw error;
    }
    let manifest;
    try {
      manifest = await releaseRegistry.manifest(`${releaseRegistry.image}@${digest}`);
    } catch (error) {
      if (error.status === 404) continue;
      throw error;
    }
    if (Array.isArray(manifest?.manifests) && manifest.manifests.length > 0) {
      const candidateChildren = manifest.manifests.filter((child) =>
        child?.digest && !isAttestationOrEmpty(null, child),
      );
      if (candidateChildren.length === 0) continue;
      let missing = false;
      const childResults = await mapWithConcurrency(candidateChildren, 4, async (child) => {
        try {
          const childManifest = await releaseRegistry.manifest(`${releaseRegistry.image}@${child.digest}`);
          if (isAttestationOrEmpty(childManifest, child)) return { ignored: true };
          const labels = await releaseRegistry.labels(`${releaseRegistry.image}@${child.digest}`, undefined, { descriptor: child });
          return { ignored: false, revision: labels?.["org.opencontainers.image.revision"] || null };
        } catch (error) {
          if (error.status === 404) {
            missing = true;
            return null;
          }
          throw error;
        }
      });
      if (missing) continue;
      const platformResults = childResults.filter((entry) => entry && !entry.ignored);
      if (platformResults.length > 0 && platformResults.every((entry) => entry.revision === mergeCommitSha)) {
        return { releasedImage: true, releasedImageTag: candidate.name };
      }
      continue;
    }
    let labels;
    try {
      labels = await releaseRegistry.labels(`${releaseRegistry.image}@${digest}`);
    } catch (error) {
      if (error.status === 404) continue;
      throw error;
    }
    if (labels?.["org.opencontainers.image.revision"] === mergeCommitSha) {
      return { releasedImage: true, releasedImageTag: candidate.name };
    }
  }
  return { releasedImage: false, releasedImageTag: null };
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

function sortDeletesParentsFirst(normalized, deleteActions) {
  if (deleteActions.length <= 1) return [...deleteActions];
  const byDigest = new Map(normalized.map((version) => [version.digest, version]));
  const actionByDigest = new Map(deleteActions.map((action) => [action.digest, action]));
  const inDegree = new Map(deleteActions.map((action) => [action.digest, 0]));
  const childrenInSet = new Map(deleteActions.map((action) => [action.digest, []]));

  for (const action of deleteActions) {
    const version = byDigest.get(action.digest);
    for (const childDigest of version?.children || []) {
      if (childDigest === action.digest || !actionByDigest.has(childDigest)) continue;
      childrenInSet.get(action.digest).push(childDigest);
      inDegree.set(childDigest, inDegree.get(childDigest) + 1);
    }
  }

  const compareReady = (leftDigest, rightDigest) => {
    const leftHasChildren = childrenInSet.get(leftDigest).length > 0 ? 1 : 0;
    const rightHasChildren = childrenInSet.get(rightDigest).length > 0 ? 1 : 0;
    if (leftHasChildren !== rightHasChildren) return rightHasChildren - leftHasChildren;
    const leftTagged = (byDigest.get(leftDigest)?.tags?.length || 0) > 0 ? 1 : 0;
    const rightTagged = (byDigest.get(rightDigest)?.tags?.length || 0) > 0 ? 1 : 0;
    if (leftTagged !== rightTagged) return rightTagged - leftTagged;
    return actionByDigest.get(leftDigest).versionId - actionByDigest.get(rightDigest).versionId;
  };

  const ready = [...inDegree.entries()]
    .filter(([, degree]) => degree === 0)
    .map(([digest]) => digest)
    .sort(compareReady);
  const ordered = [];
  const emitted = new Set();

  while (ready.length > 0) {
    const digest = ready.shift();
    if (emitted.has(digest)) continue;
    emitted.add(digest);
    ordered.push(actionByDigest.get(digest));
    for (const childDigest of childrenInSet.get(digest)) {
      const remaining = inDegree.get(childDigest) - 1;
      inDegree.set(childDigest, remaining);
      if (remaining === 0) ready.push(childDigest);
    }
    ready.sort(compareReady);
  }

  for (const action of deleteActions) {
    if (!emitted.has(action.digest)) ordered.push(action);
  }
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

function buildDeletionPlan({
  versions,
  eligiblePrs = new Set(),
  targetPr = null,
  maxActions = DEFAULT_BATCH_LIMIT,
  retainFinalVersion = false,
}) {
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

  const detachActions = uniqueActions.filter(({ type }) => type === "detach");
  const deleteActions = sortDeletesParentsFirst(
    normalized,
    uniqueActions.filter(({ type }) => type === "delete"),
  );

  let retainedFinalVersion = null;
  if (retainFinalVersion && blocked.length === 0 && detachActions.length === 0 &&
      deleteActions.length === normalized.length && deleteActions.length >= 1) {
    const held = deleteActions.pop();
    retainedFinalVersion = {
      versionId: held.versionId,
      digest: held.digest,
      reason: "final package version retained",
    };
  }

  const orderedActions = [...detachActions, ...deleteActions];
  const cost = deletionCost(normalized, orderedActions);
  if (cost > maxActions) {
    return {
      actions: [],
      blocked: [{ reason: `deletion set contains ${cost} versions; batch limit is ${maxActions}` }],
      protectedDigests: [...protectedDigests],
      cost,
      retainedFinalVersion: null,
    };
  }
  return { actions: orderedActions, blocked, protectedDigests: [...protectedDigests], cost, retainedFinalVersion };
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
    retainedFinalVersion: plan.retainedFinalVersion || null,
  });
}

function assertPlanUnchanged(expected, actual) {
  if (planSignature(expected) !== planSignature(actual)) {
    throw new Error("cleanup plan changed before deletion");
  }
}

class GitHubApi {
  constructor({ apiUrl, token, repository, requestTimeoutMilliseconds = 30_000, logger = null }) {
    this.apiUrl = apiUrl.replace(/\/$/, "");
    this.token = token;
    this.repository = repository;
    this.releaseRunsPromise = null;
    this.tagsPromise = null;
    this.requestTimeoutMilliseconds = requestTimeoutMilliseconds;
    this.logger = logger;
    this.diagnostics = { requests: 0, retries: 0, rateLimitErrors: 0 };
  }

  async request(path, options = {}) {
    const method = (options.method || "GET").toUpperCase();
    const attempts = ["GET", "DELETE"].includes(method) ? 3 : 1;
    const transientCodes = new Set([
      "ECONNRESET", "ECONNREFUSED", "ETIMEDOUT", "EAI_AGAIN", "ENETUNREACH", "EPIPE",
      "UND_ERR_SOCKET", "UND_ERR_CONNECT_TIMEOUT", "UND_ERR_HEADERS_TIMEOUT", "UND_ERR_BODY_TIMEOUT", "TIMEOUT",
    ]);
    for (let attempt = 1; attempt <= attempts; attempt += 1) {
      this.diagnostics.requests += 1;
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
          if (response.status === 429) this.diagnostics.rateLimitErrors += 1;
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
        if (retryAfter !== null && retryAfter > 30_000) {
          error.message += "; Retry-After exceeds the 30-second retry limit";
          throw error;
        }
        if (!transient || options.signal?.aborted || attempt === attempts) throw error;
        const milliseconds = Math.max(1_000 * attempt, retryAfter || 0);
        this.diagnostics.retries += 1;
        if (typeof this.logger === "function") {
          this.logger("WARN", "retry", {
            component: "github_api",
            operation: "api_request",
            method,
            target: path.split("?")[0],
            status: status ?? null,
            ociErrorCode: null,
            transportCode: transport,
            attempt,
            maxAttempts: attempts,
            retryAfterMs: retryAfter,
            backoffMs: milliseconds,
          });
        } else {
          console.error(`${error.message}; retrying in ${milliseconds}ms`);
        }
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

  tags() {
    if (!this.tagsPromise) {
      this.tagsPromise = this.paged(`/repos/${this.repository}/tags`);
    }
    return this.tagsPromise;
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
  if (numbers.length === 0) return { polls: 0, waited: false };
  const deadline = now() + maxWaitMilliseconds;
  let waitDelay = Math.min(pollMilliseconds, maxPollMilliseconds);
  let waited = false;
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
      return { polls: attempt + 1, waited };
    }
    if (maxPolls !== null && attempt + 1 >= maxPolls) {
      throw new Error(`preview publication is still active for pull requests: ${numbers.join(", ")}`);
    }
    const remaining = deadline - now();
    if (remaining <= 0) {
      throw new Error(`preview publication is still active for pull requests: ${numbers.join(", ")}`);
    }
    waited = true;
    await sleep(Math.min(waitDelay, remaining));
    waitDelay = Math.min(waitDelay * 2, maxPollMilliseconds);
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

function resolvePackageMode(environment = process.env) {
  const raw = environment.CLEANUP_PACKAGE_MODE ?? "";
  if (raw === "") return "preview";
  if (raw !== "preview" && raw !== "legacy") {
    throw new Error("CLEANUP_PACKAGE_MODE must be preview or legacy");
  }
  if (raw === "legacy" && !isManualRequest(environment)) {
    throw new Error("legacy package cleanup requires a manual cleanup request");
  }
  return raw;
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

async function tryResolveSingleTargetBeforeInventory(api, event, environment) {
  const eventName = environment.GITHUB_EVENT_NAME;
  const manual = isManualRequest(environment);
  if (environment.CLEANUP_PR_NUMBER) {
    return {
      isSingleTarget: true,
      scoped: !manual && eventName !== "schedule",
      targets: await resolveTargets(api, event, [], environment),
    };
  }
  if (eventName === "workflow_run" && !manual) {
    return {
      isSingleTarget: true,
      scoped: true,
      targets: await resolveTargets(api, event, [], environment),
    };
  }
  if (eventName === "pull_request_target") {
    const number = event.pull_request?.number;
    const pull = await pullForNumber(api, number);
    if (isMainMerge(pull, api.repository) && await mainContainsMerge(api, pull)) {
      return { isSingleTarget: false, mergedPull: pull };
    }
    const release = await releaseForPull(api, pull);
    return {
      isSingleTarget: true,
      scoped: true,
      targets: [{ number, pull, release, supersedingPull: null }],
    };
  }
  return { isSingleTarget: false, mergedPull: null };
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

async function readVersions(api, registry, packageName, { skipProtectedConfig = false, allowInitialNotFound = false } = {}) {
  let rawVersions;
  try {
    rawVersions = await api.versions(packageName);
  } catch (error) {
    if (allowInitialNotFound && error.status === 404) {
      return { packageAbsent: true, versions: [] };
    }
    throw error;
  }
  const versions = rawVersions.map(normalizeVersion);
  await registry.scanVersions(versions, versions, { skipProtectedConfig });
  return { packageAbsent: false, versions };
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
    return null;
  } catch (error) {
    if (error.status === 404) {
      completed.push({ ...action, alreadyDeleted: true });
      return null;
    }
    if (error.status === 400) {
      const liveVersions = (await api.versions(packageName)).map(normalizeVersion);
      if (liveVersions.length === 1 && liveVersions[0].id === action.versionId) {
        return {
          retainedFinalVersion: {
            versionId: action.versionId,
            digest: action.digest,
            reason: "final package version retained",
          },
          trigger: "delete_400_verified",
          remainingPackageVersions: liveVersions.length,
        };
      }
    }
    throw error;
  }
}

async function executePlan({ api, registry, packageName, versions, result, skipProtectedConfig = false }) {
  for (const action of result.actions.filter(({ type }) => type === "detach")) {
    const version = versions.find(({ id }) => id === action.versionId);
    const retainedTags = version.tags.filter((tag) => !action.tags.includes(tag));
    const detachedLimit = reachableFrom(versions, [action.digest]).size;
    for (const tag of action.tags) {
      if (await registry.head(`${registry.image}:${tag}`) !== action.digest) {
        throw new Error(`cleanup tag ${tag} changed before detaching`);
      }
      const detachedDigest = await registry.detachTag(action.digest, tag, `${result.pr}-${Date.now()}`);
      const { versions: refreshed } = await readVersions(api, registry, packageName, { skipProtectedConfig });
      const detachedPlan = buildDetachedDeletionPlan({ versions: refreshed, detachedDigest, selectedTags: [tag] });
      if (detachedPlan.blocked.length > 0) {
        throw new Error(`detached manifest graph is unsafe to delete: ${JSON.stringify(detachedPlan.blocked)}`);
      }
      if (detachedPlan.cost > detachedLimit) {
        throw new Error(`detached manifest graph for ${tag} contains ${detachedPlan.cost} versions; reserved ${detachedLimit}`);
      }
      for (const generated of detachedPlan.actions) {
        const raceRetained = await deleteVersion(
          api,
          packageName,
          { ...generated, type: "detach", tag, generated: true },
          result.completed,
        );
        if (raceRetained) {
          for (const retainedTag of retainedTags) {
            if (await registry.head(`${registry.image}:${retainedTag}`) !== action.digest) {
              throw new Error(`retained tag ${retainedTag} no longer points to ${action.digest} after detaching`);
            }
          }
          return raceRetained;
        }
      }
    }
    for (const tag of retainedTags) {
      if (await registry.head(`${registry.image}:${tag}`) !== action.digest) {
        throw new Error(`retained tag ${tag} no longer points to ${action.digest} after detaching`);
      }
    }
  }
  for (const action of result.actions.filter(({ type }) => type === "delete")) {
    const raceRetained = await deleteVersion(api, packageName, action, result.completed);
    if (raceRetained) return raceRetained;
  }
  return null;
}

async function evaluateEligibility({
  api,
  releaseRegistry,
  target,
  versions,
  allowLegacy,
  inventoryIsReleasePackage = false,
}) {
  const preliminary = cleanupEligibility({ ...target, allowLegacy, releasedImage: false });
  if (preliminary.eligible || !target.pull?.merged_at) {
    return { eligibility: preliminary, releasedImage: false, releasedImageTag: null };
  }
  const checked = await checkReleasedImage({
    api,
    releaseRegistry,
    versions,
    mergeCommitSha: target.pull.merge_commit_sha,
    inventoryIsReleasePackage,
  });
  return {
    eligibility: cleanupEligibility({ ...target, allowLegacy, releasedImage: checked.releasedImage }),
    releasedImage: checked.releasedImage,
    releasedImageTag: checked.releasedImageTag,
  };
}

async function cleanupImages({
  api,
  registry,
  releaseRegistry = null,
  packageName,
  packageMode = null,
  event = {},
  environment = process.env,
  summaries = [],
  logger = null,
  state = null,
}) {
  const emit = typeof logger === "function" ? logger : () => {};
  const resolvedMode = packageMode || resolvePackageMode(environment);
  const dryRun = environment.CLEANUP_DRY_RUN === "true";
  const manual = isManualRequest(environment);
  const allowLegacy = manual && environment.CLEANUP_ALLOW_LEGACY === "true" && Boolean(environment.CLEANUP_PR_NUMBER);
  const maxActions = Number(environment.CLEANUP_BATCH_LIMIT || DEFAULT_BATCH_LIMIT);
  if (!Number.isSafeInteger(maxActions) || maxActions < 1) throw new Error("CLEANUP_BATCH_LIMIT must be a positive integer");
  const skipProtectedConfig = resolvedMode === "legacy";
  const effectiveReleaseRegistry = releaseRegistry || (resolvedMode === "legacy" ? registry : null);

  const timingsMs = { total: 0, initialInventory: 0, resolveTargets: 0, quiescenceWait: 0, execution: 0 };
  const finalVersionRetentions = [];
  const runStarted = performance.now();
  const recordState = (patch) => {
    if (state && typeof state === "object") Object.assign(state, patch);
  };
  recordState({
    packageMode: resolvedMode,
    targetPackage: packageName,
    packageAbsent: false,
    timingsMs,
    finalVersionRetentions,
    currentPhase: "resolve_targets",
  });

  const recordRetention = ({ pr, retainedFinalVersion, trigger, remainingPackageVersions }) => {
    finalVersionRetentions.push({
      pr,
      versionId: retainedFinalVersion.versionId,
      digest: retainedFinalVersion.digest,
      trigger,
    });
    emit("INFO", "final_version_retained", {
      package: packageName,
      pr,
      versionId: retainedFinalVersion.versionId,
      digest: retainedFinalVersion.digest,
      remainingPackageVersions,
      trigger,
    });
  };

  let versions = [];
  let targets = [];
  let scoped = false;

  const resolveStarted = performance.now();
  const preResolved = await tryResolveSingleTargetBeforeInventory(api, event, environment);
  if (preResolved.isSingleTarget) {
    targets = preResolved.targets;
    scoped = preResolved.scoped;
    timingsMs.resolveTargets = Math.round(performance.now() - resolveStarted);
    emit("INFO", "phase_complete", {
      phase: "resolve_targets",
      durationMs: timingsMs.resolveTargets,
      versionsCount: 0,
      packageAbsent: false,
      targetCount: targets.length,
      polls: 0,
      waited: false,
    });
    if (targets.length === 0) {
      timingsMs.total = Math.round(performance.now() - runStarted);
      return summaries;
    }
    const single = targets[0];
    const initialEval = await evaluateEligibility({
      api,
      releaseRegistry: effectiveReleaseRegistry,
      target: single,
      versions: [],
      allowLegacy,
      inventoryIsReleasePackage: resolvedMode === "legacy",
    });
    if (!initialEval.eligibility.eligible) {
      const result = {
        ...targetSummary(single),
        status: single.pull ? "retained" : "skipped",
        reason: single.pull ? initialEval.eligibility.reason : "pull request not found",
      };
      summaries.push(result);
      timingsMs.total = Math.round(performance.now() - runStarted);
      return summaries;
    }
    if (!dryRun && scoped && single.pull?.state === "closed") {
      recordState({ currentPhase: "quiescence_wait" });
      const quiesceStarted = performance.now();
      const quiescence = await waitForPreviewQuiescence(api, [single.number]);
      timingsMs.quiescenceWait = Math.round(performance.now() - quiesceStarted);
      emit("INFO", "phase_complete", {
        phase: "quiescence_wait",
        durationMs: timingsMs.quiescenceWait,
        versionsCount: 0,
        packageAbsent: false,
        targetCount: 1,
        polls: quiescence.polls,
        waited: quiescence.waited,
      });
    }
    recordState({ currentPhase: "initial_inventory" });
    const invStarted = performance.now();
    const read = await readVersions(api, registry, packageName, { skipProtectedConfig, allowInitialNotFound: true });
    timingsMs.initialInventory = Math.round(performance.now() - invStarted);
    emit("INFO", "phase_complete", {
      phase: "initial_inventory",
      durationMs: timingsMs.initialInventory,
      versionsCount: read.versions.length,
      packageAbsent: read.packageAbsent,
      targetCount: targets.length,
      polls: 0,
      waited: false,
    });
    if (read.packageAbsent) {
      recordState({ packageAbsent: true });
      timingsMs.total = Math.round(performance.now() - runStarted);
      return summaries;
    }
    versions = read.versions;
  } else {
    recordState({ currentPhase: "initial_inventory" });
    const invStarted = performance.now();
    const read = await readVersions(api, registry, packageName, { skipProtectedConfig, allowInitialNotFound: true });
    timingsMs.initialInventory = Math.round(performance.now() - invStarted);
    emit("INFO", "phase_complete", {
      phase: "initial_inventory",
      durationMs: timingsMs.initialInventory,
      versionsCount: read.versions.length,
      packageAbsent: read.packageAbsent,
      targetCount: 0,
      polls: 0,
      waited: false,
    });
    if (read.packageAbsent) {
      recordState({ packageAbsent: true });
      timingsMs.total = Math.round(performance.now() - runStarted);
      return summaries;
    }
    versions = read.versions;
    recordState({ currentPhase: "resolve_targets" });
    const targetsStarted = performance.now();
    targets = await inventoryTargets(api, versions, preResolved.mergedPull);
    timingsMs.resolveTargets = Math.round(performance.now() - targetsStarted);
    emit("INFO", "phase_complete", {
      phase: "resolve_targets",
      durationMs: timingsMs.resolveTargets,
      versionsCount: versions.length,
      packageAbsent: false,
      targetCount: targets.length,
      polls: 0,
      waited: false,
    });
    scoped = targets.length === 1 && environment.GITHUB_EVENT_NAME !== "schedule" && !manual;
    if (!dryRun && scoped && targets[0].pull?.state === "closed") {
      recordState({ currentPhase: "quiescence_wait" });
      const quiesceStarted = performance.now();
      const quiescence = await waitForPreviewQuiescence(api, [targets[0].number]);
      timingsMs.quiescenceWait = Math.round(performance.now() - quiesceStarted);
      emit("INFO", "phase_complete", {
        phase: "quiescence_wait",
        durationMs: timingsMs.quiescenceWait,
        versionsCount: versions.length,
        packageAbsent: false,
        targetCount: 1,
        polls: quiescence.polls,
        waited: quiescence.waited,
      });
      ({ versions } = await readVersions(api, registry, packageName, { skipProtectedConfig, allowInitialNotFound: false }));
    }
  }

  recordState({ currentPhase: "target_execution" });
  const execStarted = performance.now();

  const prepared = [];
  for (const target of targets) {
    const evaluated = await evaluateEligibility({
      api,
      releaseRegistry: effectiveReleaseRegistry,
      target,
      versions,
      allowLegacy,
      inventoryIsReleasePackage: resolvedMode === "legacy",
    });
    const plan = evaluated.eligibility.eligible
      ? buildDeletionPlan({ versions, targetPr: target.number, maxActions, retainFinalVersion: true })
      : null;
    prepared.push({
      target,
      eligibility: evaluated.eligibility,
      releasedImageTag: evaluated.releasedImageTag,
      plan,
    });
  }
  const batch = manual ? aggregateBatch({ plans: prepared.map(({ plan }) => plan), maxActions }) : null;

  let remaining = maxActions;
  for (const { target, eligibility, releasedImageTag, plan } of prepared) {
    const result = {
      ...targetSummary(target),
      ...(releasedImageTag ? { releasedImageTag } : {}),
      status: "retained",
      reason: eligibility.reason,
    };
    summaries.push(result);
    if (!target.pull) {
      Object.assign(result, { status: "skipped", reason: "pull request not found" });
    }
    if (!plan) continue;
    Object.assign(result, { actions: plan.actions, blocked: plan.blocked });
    if (plan.retainedFinalVersion) result.retainedFinalVersion = plan.retainedFinalVersion;
    if (plan.blocked.length > 0) {
      Object.assign(result, { status: "blocked", reason: plan.blocked[0].reason });
      continue;
    }
    if (batch && !batch.allowed) {
      Object.assign(result, { status: "blocked", reason: `manual batch contains ${batch.total} versions; batch limit is ${maxActions}` });
      continue;
    }
    if (!plan.actions.length) {
      if (plan.retainedFinalVersion) {
        Object.assign(result, {
          status: "retained",
          reason: "final package version retained",
          retainedFinalVersion: plan.retainedFinalVersion,
          completed: [],
        });
        recordRetention({
          pr: target.number,
          retainedFinalVersion: plan.retainedFinalVersion,
          trigger: "proactive_plan",
          remainingPackageVersions: versions.length,
        });
      } else {
        Object.assign(result, { status: dryRun ? "dry_run" : "cleaned", completed: [] });
      }
      continue;
    }

    try {
      let currentTarget = target;
      let currentVersions = versions;
      let currentPlan = plan;
      if (!dryRun && plan.cost <= remaining) {
        ({ versions: currentVersions } = await readVersions(api, registry, packageName, { skipProtectedConfig, allowInitialNotFound: false }));
        currentTarget = await refreshTarget(api, target);
        const refreshedEval = await evaluateEligibility({
          api,
          releaseRegistry: effectiveReleaseRegistry,
          target: currentTarget,
          versions: currentVersions,
          allowLegacy,
          inventoryIsReleasePackage: resolvedMode === "legacy",
        });
        const currentEligibility = validateCleanupState({
          ...currentTarget,
          allowLegacy,
          releasedImage: refreshedEval.releasedImage,
        });
        currentPlan = buildDeletionPlan({ versions: currentVersions, targetPr: target.number, maxActions, retainFinalVersion: true });
        if (scoped) assertPlanUnchanged(plan, currentPlan);
        Object.assign(result, targetSummary(currentTarget), {
          ...(refreshedEval.releasedImageTag ? { releasedImageTag: refreshedEval.releasedImageTag } : {}),
          reason: currentEligibility.reason,
          actions: currentPlan.actions,
          blocked: currentPlan.blocked,
        });
        if (currentPlan.retainedFinalVersion) result.retainedFinalVersion = currentPlan.retainedFinalVersion;
        else delete result.retainedFinalVersion;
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
      if (!currentPlan.actions.length) {
        if (currentPlan.retainedFinalVersion) {
          Object.assign(result, {
            status: "retained",
            reason: "final package version retained",
            retainedFinalVersion: currentPlan.retainedFinalVersion,
            completed: [],
          });
          recordRetention({
            pr: target.number,
            retainedFinalVersion: currentPlan.retainedFinalVersion,
            trigger: "proactive_plan",
            remainingPackageVersions: currentVersions.length,
          });
        } else {
          Object.assign(result, { status: dryRun ? "dry_run" : "cleaned", completed: [] });
        }
        continue;
      }
      const activity = currentPlan.actions.length > 0 ? await blockingActivity(api, currentTarget) : null;
      if (activity) {
        Object.assign(result, { status: "deferred", ...activity });
        continue;
      }
      if (!dryRun) {
        result.completed = [];
        const raceRetained = await executePlan({
          api,
          registry,
          packageName,
          versions: currentVersions,
          result,
          skipProtectedConfig,
        });
        const retained = raceRetained?.retainedFinalVersion || currentPlan.retainedFinalVersion || null;
        if (retained) {
          result.retainedFinalVersion = retained;
          result.status = result.completed.length > 0 ? "partially_cleaned" : "retained";
          result.reason = "final package version retained";
          recordRetention({
            pr: target.number,
            retainedFinalVersion: retained,
            trigger: raceRetained ? raceRetained.trigger : "proactive_plan",
            remainingPackageVersions: raceRetained ? raceRetained.remainingPackageVersions : 1,
          });
        } else {
          result.status = "cleaned";
        }
      } else {
        result.status = "dry_run";
      }
      remaining -= currentPlan.cost;
    } catch (error) {
      Object.assign(result, { status: "failed", error: error.message });
      throw error;
    }
  }

  timingsMs.execution = Math.round(performance.now() - execStarted);
  timingsMs.total = Math.round(performance.now() - runStarted);
  emit("INFO", "phase_complete", {
    phase: "target_execution",
    durationMs: timingsMs.execution,
    versionsCount: versions.length,
    packageAbsent: false,
    targetCount: targets.length,
    polls: 0,
    waited: false,
  });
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
  const releasePackageName = repository?.split("/")[1]?.toLowerCase();
  if (!repository || !token || !releasePackageName) {
    throw new Error("GITHUB_REPOSITORY, GITHUB_TOKEN, and a repository package are required");
  }
  const logger = createLogger();
  const packageMode = resolvePackageMode(process.env);
  const targetPackageName = packageMode === "legacy" ? releasePackageName : `${releasePackageName}-preview`;
  const targetImage = packageMode === "legacy" ? productionImageName(repository) : previewImageName(repository);
  const releaseImage = productionImageName(repository);
  const username = process.env.GITHUB_ACTOR || "";
  const api = new GitHubApi({ apiUrl: process.env.GITHUB_API_URL || "https://api.github.com", token, repository, logger });
  const registry = new RegistryClient({ image: targetImage, username, token, logger });
  const releaseRegistry = packageMode === "legacy"
    ? registry
    : new RegistryClient({ image: releaseImage, username, token, logger });
  const summaries = [];
  const state = {
    packageMode,
    targetPackage: targetPackageName,
    releasePackage: releasePackageName,
    packageAbsent: false,
    timingsMs: { total: 0, initialInventory: 0, resolveTargets: 0, quiescenceWait: 0, execution: 0 },
    finalVersionRetentions: [],
    currentPhase: "run_start",
  };
  logger("INFO", "run_start", {
    eventName: process.env.GITHUB_EVENT_NAME || "",
    runId: process.env.GITHUB_RUN_ID || "",
    runAttempt: process.env.GITHUB_RUN_ATTEMPT || "",
    packageMode,
    targetPackage: targetPackageName,
    releasePackage: releasePackageName,
    dryRun: process.env.CLEANUP_DRY_RUN === "true",
    batchLimit: Number(process.env.CLEANUP_BATCH_LIMIT || DEFAULT_BATCH_LIMIT),
    targetPr: process.env.CLEANUP_PR_NUMBER ? Number(process.env.CLEANUP_PR_NUMBER) : null,
  });
  try {
    await cleanupImages({
      api,
      registry,
      releaseRegistry,
      packageName: targetPackageName,
      packageMode,
      event: eventPayload(),
      summaries,
      logger,
      state,
    });
  } catch (error) {
    logger("ERROR", "run_failed", {
      message: error.message,
      phase: state.currentPhase,
      status: error.status ?? null,
      transportCode: error.transport_code ?? null,
      ociErrorCode: error.oci_error_code ?? null,
    });
    throw error;
  } finally {
    const ociDiagnostics = { ...registry.diagnostics };
    if (releaseRegistry !== registry) {
      for (const [key, value] of Object.entries(releaseRegistry.diagnostics)) {
        ociDiagnostics[key] = (ociDiagnostics[key] || 0) + value;
      }
    }
    outputSummary({
      event: process.env.GITHUB_EVENT_NAME,
      runId: process.env.GITHUB_RUN_ID,
      runAttempt: process.env.GITHUB_RUN_ATTEMPT,
      dryRun: process.env.CLEANUP_DRY_RUN === "true",
      batchLimit: Number(process.env.CLEANUP_BATCH_LIMIT || DEFAULT_BATCH_LIMIT),
      packageMode: state.packageMode,
      targetPackage: state.targetPackage,
      releasePackage: state.releasePackage,
      packageAbsent: state.packageAbsent,
      timingsMs: state.timingsMs,
      diagnostics: {
        githubApi: { ...api.diagnostics },
        ociRegistry: ociDiagnostics,
        finalVersionRetentions: state.finalVersionRetentions,
      },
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
  checkReleasedImage,
  cleanupEligibility,
  cleanupImages,
  createLogger,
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
  resolvePackageMode,
  resolveTargets,
  selectedTestTags,
  testPrFromTag,
  validateCleanupState,
  waitForPreviewQuiescence,
};
