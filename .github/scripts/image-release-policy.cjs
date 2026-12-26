"use strict";

const PREVIEW_LABEL = "deploy-test-image";
const POLICY_STATUS_CONTEXT = "PR test image policy";
const TRUSTED_LABEL_PERMISSIONS = new Set(["admin"]);
const PRODUCTION_E2E_ACTOR = "Z-M-Huang";
const REPOSITORY_PATTERN = /^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/;
const TAG_PATTERN = /^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$/;
const PREVIEW_TAG_PATTERN = /^test-[1-9][0-9]*$/;
const DIGEST_PATTERN = /^sha256:[0-9a-f]{64}$/;

function validationLane(runNumber) {
  if (!/^[1-9][0-9]*$/.test(String(runNumber)) || !Number.isSafeInteger(Number(runNumber))) {
    throw new Error("validation requires a trusted workflow run number");
  }
  return Number(runNumber) % 2;
}

function previewJobNames(name) {
  return [name, `Validate approved PR / ${name}`];
}

function successfulPreviewJob(jobs, name, expectedAttempt) {
  const matches = jobs.filter(job => previewJobNames(name).includes(job.name));
  return matches.length === 1 && matches[0].status === "completed" && matches[0].conclusion === "success" &&
    Number.isSafeInteger(matches[0].run_attempt) && matches[0].run_attempt > 0 &&
    Number.isSafeInteger(Number(expectedAttempt)) && matches[0].run_attempt <= Number(expectedAttempt);
}

async function publishOwnedStatus({ github, context, status, pendingOnly = false }) {
  const { owner, repo } = context.repo;
  const statuses = await github.paginate(github.rest.repos.listCommitStatusesForRef, {
    owner, repo, ref: status.sha, per_page: 100,
  });
  const latest = statuses.filter(value => value.context === status.context).sort((a, b) => b.id - a.id)[0];
  const url = `${context.serverUrl}/${owner}/${repo}/actions/runs/${context.runId}`;
  if (latest?.creator?.login !== "github-actions[bot]" || latest.target_url !== url ||
      (pendingOnly && latest.state !== "pending")) return false;
  await github.rest.repos.createCommitStatus({ owner, repo, ...status });
  return true;
}

async function admitValidation({ github, context, core, head, repository, base, runCI, reviewGatedCI }) {
  const { loggedGate } = require('./workflow-events.cjs');
  const observed = { head_repository: repository, head, approved_base: base };
  return loggedGate({ context, core, name: 'validation_admission', fields: observed, operation: async log => {
    if (context.eventName !== 'pull_request_target' || !/^[0-9a-f]{40}$/.test(base)) throw new Error('validation requires the trusted PR controller');
    const permissionFor = async username => {
      try { return (await github.rest.repos.getCollaboratorPermissionLevel({ ...context.repo, username })).data.permission; }
      catch (error) { if (error.status === 404) return 'none'; throw error; }
    };
    const { data: run } = await github.rest.actions.getWorkflowRun({ ...context.repo, run_id: context.runId });
    if (run.path !== '.github/workflows/pr-test-image.yml' || run.event !== 'pull_request_target' ||
        !Number.isFinite(Date.parse(run.created_at))) throw new Error('queued controller identity or creation time is unavailable');
    observed.queue_ms = Math.max(0, Date.now() - Date.parse(run.created_at));
    observed.lane = validationLane(context.runNumber ?? process.env.GITHUB_RUN_NUMBER);
    const actorPermission = await permissionFor(context.actor);
    const authorPermission = await permissionFor(context.payload.pull_request?.user?.login);
    observed.actor_permission = actorPermission;
    const decision = await resolvePreviewAttempt({ github, context, actorPermission, authorPermission, reviewGatedCI });
    observed.current_head = decision.headSha || context.payload.pull_request?.head?.sha;
    if (decision.mode !== 'attempt' || decision.headSha !== head || decision.headRepository !== repository ||
        (reviewGatedCI && decision.runCI !== runCI)) throw new Error('queued approval no longer matches the PR');
    const { data: main } = await github.rest.repos.getBranch({ ...context.repo, branch: 'main' });
    observed.current_main = main.commit.sha;
    const { data: comparison } = await github.rest.repos.compareCommitsWithBasehead({ ...context.repo, basehead: `${main.commit.sha}...${head}` });
    if (!compareContainsMain(comparison.status)) throw new Error('update the queued PR with current main');
    const statuses = await github.paginate(github.rest.repos.listCommitStatusesForRef, { ...context.repo, ref: head, per_page: 100 });
    const url = `${context.serverUrl}/${context.repo.owner}/${context.repo.repo}/actions/runs/${context.runId}`;
    for (const name of [POLICY_STATUS_CONTEXT, 'Production image E2E', ...(runCI ? ['Repository CI'] : [])]) {
      const latest = statuses.filter(status => status.context === name).sort((a, b) => b.id - a.id)[0];
      if (latest?.creator?.login !== 'github-actions[bot]' || latest.target_url !== url) throw new Error(`queued request no longer owns ${name}`);
      const updated = await publishOwnedStatus({ github, context, status: { sha: head, context: name, state: 'pending',
        description: 'Approved full validation is running.', target_url: url } });
      if (!updated) throw new Error(`queued request no longer owns ${name}`);
    }
    log('validation_admitted', { ...observed, reason: 'approved_current_head', outcome: 'running' });
    return main.commit.sha;
  } });
}

function isPreviewTag(tag) {
  return typeof tag === "string" && PREVIEW_TAG_PATTERN.test(tag);
}

function productionImageName(repository) {
  if (typeof repository !== "string" || repository.trim() !== repository || !REPOSITORY_PATTERN.test(repository)) {
    throw new Error("the image repository is invalid");
  }
  return `ghcr.io/${repository.toLowerCase()}`;
}

function previewImageName(repository) {
  return `${productionImageName(repository)}-preview`;
}

function formatPreviewReceipt(receipt, targetUrl) {
  if (receipt.version !== 1 || !Number.isSafeInteger(receipt.pr_number) || receipt.pr_number < 1 ||
      !/^[0-9a-f]{40}$/.test(receipt.source_sha || "") ||
      !/^[0-9a-f]{40}$/.test(receipt.trusted_revision || "") ||
      !/^[1-9][0-9]*$/.test(String(receipt.run_id)) || !/^[1-9][0-9]*$/.test(String(receipt.run_attempt)) ||
      !/^ghcr\.io\/[a-z0-9._/-]+(?:\:[A-Za-z0-9._-]+)?@sha256:[0-9a-f]{64}$/.test(receipt.image || "")) {
    throw new Error("invalid versioned preview receipt");
  }
  return `Published test image \`${receipt.image}\` for \`${receipt.source_sha}\`.\n\n${targetUrl}/attempts/${receipt.run_attempt}\n\n<!-- dense-mem-preview-v1\n${JSON.stringify(receipt)}\n-->`;
}

function selectPreviewReceipt({ status, ...source }) {
  const matches = matchingPreviewReceipts(source, receipt =>
    String(receipt.run_id) === status.runId && String(receipt.run_attempt) === status.runAttempt
      ? status.targetUrl : null);
  if (matches.length !== 1) throw new Error("the current-attempt preview receipt is missing or ambiguous; request a fresh preview");
  return matches[0];
}

// Multiple publications can share a head and base. The local builder
// matches these authenticated receipts against the live preview image.
function localSeedPreviewReceipts({ comments, pull, repository }) {
  return matchingPreviewReceipts({ comments, pull, repository }, receipt =>
    receipt.trusted_revision === pull.base.sha
      ? `https://github.com/${repository}/actions/runs/${receipt.run_id}` : null);
}

function matchingPreviewReceipts({ comments, pull, repository }, targetFor) {
  const matches = [];
  for (const comment of comments) {
    if (comment.user?.login !== "github-actions[bot]") continue;
    const marker = /<!-- dense-mem-preview-v1\r?\n([^\r\n]{1,4096})\r?\n-->/.exec(String(comment.body || ""));
    if (!marker) continue;
    let receipt;
    try { receipt = JSON.parse(marker[1]); } catch { continue; }
    if (receipt === null || typeof receipt !== "object" || Array.isArray(receipt)) continue;
    const imageDecision = validatePinnedProductionImageReference(receipt.image, repository);
    if (receipt.version !== 1 || receipt.pr_number !== pull.number || receipt.source_sha !== pull.head.sha ||
        !/^[1-9][0-9]*$/.test(String(receipt.run_id)) || !/^[1-9][0-9]*$/.test(String(receipt.run_attempt)) ||
        !/^[0-9a-f]{40}$/.test(receipt.trusted_revision || "") || !imageDecision.valid) continue;
    const suffix = receipt.image.slice(imageDecision.repository.length);
    if (suffix.startsWith(":")) {
      const tag = suffix.slice(1, suffix.indexOf("@"));
      if (tag !== `test-${pull.number}`) continue;
    }
    const target = targetFor(receipt);
    if (!target || String(comment.body).trim() !== formatPreviewReceipt(receipt, target)) continue;
    matches.push(receipt);
  }
  return matches;
}

function normalizeLabelName(label) {
  return typeof label === "string" ? label : label?.name;
}

function hasLabel(labels, name) {
  return labels.some((label) => normalizeLabelName(label) === name);
}

function validateProductionImageReference(image, repository) {
  if (typeof repository !== "string" || repository.trim() !== repository || !REPOSITORY_PATTERN.test(repository)) {
    return { valid: false, reason: "the image repository is invalid" };
  }
  const production = `ghcr.io/${repository.toLowerCase()}`;
  const preview = `${production}-preview`;
  if (typeof image !== "string" || image.trim() !== image || image.length === 0) {
    return { valid: false, reason: "the image reference is empty or contains whitespace" };
  }
  const isPreview = image.startsWith(`${preview}:`) || image.startsWith(`${preview}@`);
  const isProduction = image.startsWith(`${production}:`) || image.startsWith(`${production}@`);
  if (!isPreview && !isProduction) {
    return { valid: false, reason: "the image is outside the Dense-Mem GHCR repository" };
  }
  const expected = isPreview ? preview : production;
  if (image.startsWith(`${expected}:`)) {
    const taggedReference = image.slice(expected.length + 1);
    const at = taggedReference.indexOf("@");
    const tag = at === -1 ? taggedReference : taggedReference.slice(0, at);
    if (!TAG_PATTERN.test(tag) || (isPreview && !PREVIEW_TAG_PATTERN.test(tag))) {
      return { valid: false, reason: "the image tag is invalid" };
    }
    if (at !== -1 && !DIGEST_PATTERN.test(taggedReference.slice(at + 1))) {
      return { valid: false, reason: "the image digest is invalid" };
    }
  } else if (image.startsWith(`${expected}@`) && !DIGEST_PATTERN.test(image.slice(expected.length + 1))) {
    return { valid: false, reason: "the image digest is invalid" };
  }
  return { valid: true, repository: expected, reference: image };
}

function decideAutomaticPreview({
  pullRequestAuthor,
  pullRequestAuthorPermission,
  pullRequestState,
  pullRequestBase,
}) {
  if (pullRequestState !== "open" || pullRequestBase !== "main") {
    return { authorized: false, reason: "the pull request is not open against main" };
  }
  if (
    pullRequestAuthor !== PRODUCTION_E2E_ACTOR ||
    pullRequestAuthorPermission !== "admin"
  ) {
    return {
      authorized: false,
      reason: "automatic preview builds are restricted to the owner admin PR",
    };
  }
  return { authorized: true, reason: "owner_admin_pr" };
}

function decideLabelApproval({
  eventLabel,
  actorPermission,
  pullRequestState,
  pullRequestBase,
}) {
  if (eventLabel !== PREVIEW_LABEL) {
    return { authorized: false, reason: "irrelevant_label" };
  }
  if (pullRequestState !== "open" || pullRequestBase !== "main") {
    return { authorized: false, reason: "the pull request is not open against main" };
  }
  if (!TRUSTED_LABEL_PERMISSIONS.has(actorPermission)) {
    return {
      authorized: false,
      reason: "deploy-test-image approval requires a repository admin",
    };
  }
  return { authorized: true, reason: "admin_label" };
}

function validatePinnedProductionImageReference(image, repository) {
  const decision = validateProductionImageReference(image, repository);
  if (!decision.valid) return decision;
  if (!image.includes("@")) {
    return { valid: false, reason: "the E2E image must be pinned by digest" };
  }
  return decision;
}

function decidePreviewEvent({
  action,
  eventLabel,
  hasPreviewLabel,
  triggerHeadMatches,
  actorPermission,
  pullRequestAuthor,
  pullRequestAuthorPermission,
  pullRequestState,
  pullRequestBase,
  reviewGatedCI = false,
}) {
  if (!triggerHeadMatches) {
    return { mode: "noop", reason: "stale_event" };
  }

  if (action === "labeled" && eventLabel !== PREVIEW_LABEL) {
    return { mode: "noop", reason: "irrelevant_label" };
  }
  const automatic = decideAutomaticPreview({
    pullRequestAuthor,
    pullRequestAuthorPermission,
    pullRequestState,
    pullRequestBase,
  });
  if (!reviewGatedCI && automatic.authorized && ["opened", "reopened", "synchronize", "labeled"].includes(action)) {
    return {
      mode: "attempt",
      reason: automatic.reason,
      ...(hasPreviewLabel ? { removeLabel: true } : {}),
    };
  }

  if (action === "labeled") {
    const approval = decideLabelApproval({
      eventLabel,
      actorPermission,
      pullRequestState,
      pullRequestBase,
    });
    if (approval.authorized) {
      return { mode: "attempt", reason: approval.reason, removeLabel: true };
    }
    return {
      mode: "skipped",
      reason: approval.reason,
      ...(hasPreviewLabel ? { removeLabel: true } : {}),
    };
  }

  if (["opened", "reopened", "synchronize"].includes(action)) {
    return {
      mode: "skipped",
      reason: "approval_required",
      ...(hasPreviewLabel ? { removeLabel: true } : {}),
    };
  }

  return { mode: "noop", reason: "unsupported_action" };
}

function compareContainsMain(compareStatus) {
  return compareStatus === "ahead" || compareStatus === "identical";
}

function runsAutomaticRepositoryCI(pull, repository) {
  if (!pull.head?.repo?.full_name) {
    throw new Error("The pull request head repository is unavailable.");
  }
  if (!pull.user?.login) {
    throw new Error("The pull request author is unavailable.");
  }
  return pull.head.repo.full_name === repository && pull.user.login !== PRODUCTION_E2E_ACTOR;
}

function selectMergedPull(pulls, mainCommit) {
  const matches = pulls.filter(
    (pull) =>
      pull.merged_at !== null &&
      pull.base?.ref === "main" &&
      pull.merge_commit_sha === mainCommit,
  );

  if (matches.length !== 1) {
    return {
      pull: null,
      reason:
        matches.length === 0
          ? "no merged pull request is associated with the main commit"
          : "multiple merged pull requests are associated with the main commit",
    };
  }

  return { pull: matches[0], reason: "" };
}

function parseSuccessfulPolicyStatus({
  statuses,
  pullNumber,
  serverUrl,
  repository,
}) {
  const latest = [...statuses]
    .filter((status) => status.context === POLICY_STATUS_CONTEXT)
    .sort((left, right) => right.id - left.id)[0];

  if (!latest) {
    return { status: null, reason: "the final PR head has no preview policy status" };
  }
  if (latest.state !== "success") {
    return {
      status: null,
      reason: `the latest preview policy status is ${latest.state}`,
    };
  }

  const match = /^Published test-([1-9][0-9]*) \(run ([1-9][0-9]*), attempt ([1-9][0-9]*)\)\.$/.exec(
    latest.description || "",
  );
  if (!match || Number(match[1]) !== pullNumber) {
    return { status: null, reason: "the preview policy status receipt is invalid" };
  }

  const runId = match[2];
  const runAttempt = match[3];
  const expectedUrl = `${serverUrl}/${repository}/actions/runs/${runId}`;
  if (latest.target_url !== expectedUrl) {
    return { status: null, reason: "the preview policy status run URL is invalid" };
  }

  return {
    status: {
      runId,
      runAttempt,
      targetUrl: expectedUrl,
    },
    reason: "",
  };
}

function decideRcPreview({ pull, policyStatus, workflowRun }) {
  if (!pull) {
    return { eligible: false, reason: "no unique merged pull request" };
  }
  if (!policyStatus) {
    return { eligible: false, reason: "the final PR head has no valid preview receipt" };
  }
  if (
    !workflowRun ||
    workflowRun.id !== Number(policyStatus.runId) ||
    workflowRun.run_attempt !== Number(policyStatus.runAttempt) ||
    workflowRun.event !== "pull_request_target" ||
    workflowRun.conclusion !== "success" ||
    workflowRun.path !== ".github/workflows/pr-test-image.yml" ||
    workflowRun.display_title !== `PR test image: PR #${pull.number}`
  ) {
    return { eligible: false, reason: "the preview workflow run receipt is invalid" };
  }
  return { eligible: true, reason: "" };
}

function resolvePullRequestEvent(payload, actorPermission) {
  const pull = payload.pull_request;
  if (!pull || !Number.isSafeInteger(pull.number)) {
    throw new Error("The event payload has no valid pull request.");
  }

  const triggerHead = pull.head?.sha;
  if (typeof triggerHead !== "string" || !/^[0-9a-f]{40}$/.test(triggerHead)) {
    throw new Error("The event payload has no valid PR head SHA.");
  }

  return {
    action: payload.action,
    eventLabel: payload.label?.name || "",
    triggerHead,
    pullNumber: pull.number,
    actorPermission,
  };
}

function isTooManyFilesPullError(error) {
  if (error?.status !== 422) return false;
  const message = `${error.message || ""} ${error.response?.data?.message || ""}`;
  return /too many files changed/i.test(message);
}

function graphQLPullRequest(pull, labels = pull?.labels?.nodes || []) {
  if (!pull) {
    throw new Error("Could not resolve the current pull request.");
  }
  return {
    number: pull.number,
    state: String(pull.state || "").toLowerCase(),
    base: { ref: pull.baseRefName || "", sha: pull.baseRefOid || "" },
    labels: labels.map(({ name }) => name),
    user: { login: pull.author?.login || "" },
    head: {
      sha: pull.headRefOid || "",
      repo: pull.headRepository ? { full_name: pull.headRepository.nameWithOwner || "" } : null,
    },
  };
}

async function loadPullRequest({ github, owner, repo, pullNumber }) {
  try {
    const { data: pull } = await github.rest.pulls.get({
      owner,
      repo,
      pull_number: pullNumber,
    });
    return pull;
  } catch (error) {
    if (!isTooManyFilesPullError(error)) throw error;
  }

  const labels = [];
  const seenCursors = new Set();
  let cursor = null;
  let pull;
  for (;;) {
    const data = await github.graphql(
      `query PullRequest($owner: String!, $repo: String!, $number: Int!, $labelCursor: String) {
        repository(owner: $owner, name: $repo) {
          pullRequest(number: $number) {
            number
            state
            baseRefName
            baseRefOid
            headRefOid
            author { login }
            headRepository { nameWithOwner }
            labels(first: 100, after: $labelCursor) {
              nodes { name }
              pageInfo { hasNextPage endCursor }
            }
          }
        }
      }`,
      { owner, repo, number: pullNumber, labelCursor: cursor },
    );
    pull = data.repository?.pullRequest;
    if (!pull) {
      throw new Error("Could not resolve the current pull request.");
    }
    const labelPage = pull.labels;
    labels.push(...(labelPage?.nodes || []));
    if (!labelPage?.pageInfo?.hasNextPage) break;
    const nextCursor = labelPage.pageInfo.endCursor;
    if (typeof nextCursor !== "string" || nextCursor === "" || seenCursors.has(nextCursor)) {
      throw new Error("Could not paginate pull request labels.");
    }
    seenCursors.add(nextCursor);
    cursor = nextCursor;
  }
  return graphQLPullRequest(pull, labels);
}

async function resolvePreviewAttempt({
  github,
  context,
  actorPermission,
  authorPermission,
  reviewGatedCI = false,
}) {
  const event = resolvePullRequestEvent(context.payload, actorPermission);
  const pull = await loadPullRequest({
    github,
    owner: context.repo.owner,
    repo: context.repo.repo,
    pullNumber: event.pullNumber,
  });

  if (pull.state !== "open" || pull.base.ref !== "main") {
    return { mode: "noop", reason: "pull_request_not_open_for_main" };
  }

  const hasPreviewLabel = hasLabel(pull.labels, PREVIEW_LABEL);
  const decision = decidePreviewEvent({
    ...event,
    hasPreviewLabel,
    pullRequestAuthor: pull.user?.login || "",
    pullRequestAuthorPermission: authorPermission,
    pullRequestState: pull.state,
    pullRequestBase: pull.base.ref,
    triggerHeadMatches: pull.head.sha === event.triggerHead,
    reviewGatedCI,
  });

  return {
    ...decision,
    pullNumber: pull.number,
    headSha: pull.head.sha,
    headRepository: pull.head.repo?.full_name || "",
    ...(reviewGatedCI && decision.mode !== "noop" ? {
      runCI: !runsAutomaticRepositoryCI(pull, `${context.repo.owner}/${context.repo.repo}`),
    } : {}),
  };
}

async function resolveRepositoryCI({ github, context }) {
  const event = resolvePullRequestEvent(context.payload);
  const pull = await loadPullRequest({
    github,
    owner: context.repo.owner,
    repo: context.repo.repo,
    pullNumber: event.pullNumber,
  });
  if (pull.state !== "open" || pull.base.ref !== "main" || pull.head.sha !== event.triggerHead) {
    return { shouldRun: false };
  }
  if (!runsAutomaticRepositoryCI(pull, `${context.repo.owner}/${context.repo.repo}`)) {
    return { shouldRun: false };
  }
  if (!/^[0-9a-f]{40}$/.test(pull.base.sha || "")) {
    throw new Error("The pull request base revision is unavailable.");
  }
  return {
    shouldRun: true,
    headSha: pull.head.sha,
    headRepository: pull.head.repo.full_name,
    baseSha: pull.base.sha,
  };
}

async function resolveRcPreview({ github, context, mainCommit }) {
  const pulls = await github.paginate(
    github.rest.repos.listPullRequestsAssociatedWithCommit,
    {
      owner: context.repo.owner,
      repo: context.repo.repo,
      commit_sha: mainCommit,
      per_page: 100,
    },
  );
  const selected = selectMergedPull(pulls, mainCommit);
  if (!selected.pull) {
    return { eligible: false, reason: selected.reason };
  }

  const pull = await loadPullRequest({
    github,
    owner: context.repo.owner,
    repo: context.repo.repo,
    pullNumber: selected.pull.number,
  });
  const statuses = await github.paginate(
    github.rest.repos.listCommitStatusesForRef,
    {
      owner: context.repo.owner,
      repo: context.repo.repo,
      ref: pull.head.sha,
      per_page: 100,
    },
  );
  const receipt = parseSuccessfulPolicyStatus({
    statuses,
    pullNumber: pull.number,
    serverUrl: context.serverUrl,
    repository: `${context.repo.owner}/${context.repo.repo}`,
  });
  if (!receipt.status) {
    return { eligible: false, reason: receipt.reason };
  }

  let workflowRun = null;
  try {
    ({ data: workflowRun } = await github.rest.actions.getWorkflowRun({
      owner: context.repo.owner,
      repo: context.repo.repo,
      run_id: Number(receipt.status.runId),
    }));
  } catch (error) {
    if (error.status !== 404) {
      throw error;
    }
  }

  const workflowValid = decideRcPreview({
    pull,
    policyStatus: receipt.status,
    workflowRun,
  });
  if (!workflowValid.eligible) {
    return workflowValid;
  }

  return {
    eligible: true,
    reason: "",
    pullNumber: pull.number,
    headSha: pull.head.sha,
    runId: receipt.status.runId,
    runAttempt: receipt.status.runAttempt,
  };
}

module.exports = {
	validationLane,
	previewJobNames,
	successfulPreviewJob,
	publishOwnedStatus,
	admitValidation,
	formatPreviewReceipt,
	selectPreviewReceipt,
	localSeedPreviewReceipts,
  POLICY_STATUS_CONTEXT,
  PREVIEW_LABEL,
  isPreviewTag,
  previewImageName,
  productionImageName,
  compareContainsMain,
  decideAutomaticPreview,
  decideLabelApproval,
  decidePreviewEvent,
  decideRcPreview,
  parseSuccessfulPolicyStatus,
  resolvePreviewAttempt,
  resolveRepositoryCI,
  resolvePullRequestEvent,
  resolveRcPreview,
  selectMergedPull,
  runsAutomaticRepositoryCI,
  validatePinnedProductionImageReference,
  validateProductionImageReference,
};
