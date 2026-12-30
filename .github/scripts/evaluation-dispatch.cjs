"use strict";

const { isDeepStrictEqual } = require("node:util");
const imagePolicy = require("./image-release-policy.cjs");

const { requireDispatchAdmins } = require("./dispatch-admin.cjs");

function scoringSelection(readerMode = "single", multiHop = "true", decisionProvider = "default") {
  if (!["default", "absent", "configured"].includes(decisionProvider)) throw new Error("Invalid decision_provider");
  if (!["single", "single+multiple"].includes(readerMode)) throw new Error("Invalid reader_mode");
  if (!["true", "false", true, false].includes(multiHop)) throw new Error("Invalid multi_hop");
  return { decision_provider: decisionProvider, reader_mode: readerMode, multi_hop: multiHop === true || multiHop === "true" };
}

// Keep archived
// results and synthetic fixtures readable regardless of their reader mix.
function liveScoringSelection(readerMode, multiHop, decisionProvider) {
  const selection = scoringSelection(readerMode, multiHop, decisionProvider);
  if (selection.multi_hop && selection.reader_mode === "single+multiple") {
    throw new Error("Live scoring with Decisions and multi-hop requires reader_mode=single. Set multi_hop=false to use both readers.");
  }
  return selection;
}

function scoringSet(value = "full", live, controls) {
  if (!["full", "quick-100", "smoke-10"].includes(value)) throw new Error("Invalid scoring_set");
  if (value === "smoke-10" && (!live || controls.reader_mode !== "single" ||
      controls.decision_provider !== "configured" || !controls.multi_hop)) {
    throw new Error("Smoke requires live single-turn, configured Decisions and multi-hop");
  }
  if (!live && value !== "full") throw new Error("Fixtures require scoring_set=full");
  return value;
}

function topicBaseline(value, live, set, controls, workers) {
  if (value === undefined || value === false || value === "false") return false;
  if ((value !== true && value !== "true") || !live || set !== "quick-100" || controls.reader_mode !== "single" ||
      controls.decision_provider !== "configured" || !controls.multi_hop || ![undefined, "", "4"].includes(workers)) {
    throw new Error("Topic comparison requires live quick-100, single reader, configured Decisions, multi-hop and four workers");
  }
  return true;
}

function imageReference(image, repository) {
  let reference = image;
  if (typeof image === "string" && typeof repository === "string" && !image.includes("/") && image.trim() === image && image.length > 0) {
    const tag = image.includes("@") ? image.slice(0, image.indexOf("@")) : image;
    const repoName = imagePolicy.isPreviewTag(tag)
      ? imagePolicy.previewImageName(repository)
      : imagePolicy.productionImageName(repository);
    reference = image.startsWith("@") ? `${repoName}${image}` : `${repoName}:${image}`;
  }
  const decision = imagePolicy.validateProductionImageReference(reference, repository);
  if (!decision.valid) throw new Error(decision.reason);
  return reference;
}

// A selective retry can create a new job record after the original execution has already finished.
function copiedPublisher(original, copy) {
  return original && original.name === copy.name && original.status === copy.status && original.conclusion === copy.conclusion &&
    Number.isSafeInteger(original.runner_id) && original.runner_id > 0 && original.runner_id === copy.runner_id &&
    Date.parse(original.started_at) <= Date.parse(original.completed_at) && Date.parse(original.completed_at) < Date.parse(copy.created_at) &&
    original.started_at === copy.started_at && original.completed_at === copy.completed_at &&
    Array.isArray(original.steps) && original.steps.length > 0 && isDeepStrictEqual(original.steps, copy.steps);
}

async function evaluationSource(github, context) {
  const { owner, repo } = context.repo;
  const pulls = await github.paginate(github.rest.pulls.list, {
    owner, repo, state: "open", base: "main", head: owner + ":" + context.ref.slice("refs/heads/".length), per_page: 100,
  });
  const [pull] = pulls;
  if (pulls.length !== 1 || !Number.isSafeInteger(pull.number) || pull.number < 1 ||
      pull.state !== "open" || pull.draft !== false || pull.base.ref !== "main" ||
      pull.user.login.toLowerCase() !== context.actor.toLowerCase() ||
      pull.head.repo?.full_name?.toLowerCase() !== (owner + "/" + repo).toLowerCase() ||
      pull.base.repo?.full_name?.toLowerCase() !== (owner + "/" + repo).toLowerCase() ||
      context.ref !== "refs/heads/" + pull.head.ref || context.sha !== pull.head.sha ||
      !/^[0-9a-f]{40}$/.test(pull.base.sha)) {
    throw new Error("Select the current branch of your own open same-repository PR");
  }
  return pull;
}

async function authorizeDispatch({ github, context, triggeringActor, image, mode, prNumber, recallTrial = "" }) {
  if (context.eventName !== "workflow_dispatch" || !context.ref.startsWith("refs/heads/")) {
    throw new Error("Select a branch for manual dispatch");
  }
  const standalone = prNumber === undefined;
  if (recallTrial !== "" || Object.hasOwn(context.payload?.inputs || {}, "recall_trial")) {
    throw new Error("The public recall_trial selector is retired. Submit a new request without it.");
  }
  if (mode !== "live" && mode !== "fixtures" && (standalone || mode !== "none")) {
    throw new Error("invalid evaluation mode");
  }
  if (mode !== "none" && Number(context.runAttempt) !== 1) throw new Error("Evaluation requires a fresh workflow dispatch");
  const submitted = context.payload?.inputs;
  if (standalone) {
    const select = mode === "live" ? liveScoringSelection : scoringSelection;
    const controls = select(submitted?.reader_mode, submitted?.multi_hop, submitted?.decision_provider);
    if (Object.hasOwn(submitted || {}, "smoke")) throw new Error("The smoke input is retired. Use scoring_set=smoke-10 for a preflight.");
    const set = scoringSet(submitted?.scoring_set, mode === "live", controls);
    topicBaseline(submitted?.topic_baseline, mode === "live", set, controls, submitted?.answer_workers);
  }
  if ((submitted?.evaluation_phase && submitted.evaluation_phase !== "answers") || String(submitted?.end_campaign) === "true") {
    throw new Error("Evaluation phases and campaigns are retired. Submit a fresh request without those inputs.");
  }
  await requireDispatchAdmins(github, context, triggeringActor);

  const { owner, repo } = context.repo;
  const repository = `${owner}/${repo}`;
  if (standalone) {
    image = imageReference(image, repository);
    if (context.ref === "refs/heads/main") return { image };
    return { image, pull: await evaluationSource(github, context) };
  }
  if (!Number.isSafeInteger(prNumber) || prNumber < 1) throw new Error("invalid PR number");
  const { data: pull } = await github.rest.pulls.get({ owner, repo, pull_number: prNumber });
  if (pull.number !== prNumber || pull.state !== "open" || pull.draft || pull.base.ref !== "main" ||
      pull.user.login.toLowerCase() !== context.actor.toLowerCase() ||
      pull.head.repo?.full_name?.toLowerCase() !== repository.toLowerCase() ||
      context.ref !== `refs/heads/${pull.head.ref}` || context.sha !== pull.head.sha) {
    throw new Error("Select the current branch of your own open same-repository PR");
  }

  const statuses = await github.paginate(github.rest.repos.listCommitStatusesForRef, {
    owner, repo, ref: pull.head.sha, per_page: 100,
  });
  const receipt = imagePolicy.parseSuccessfulPolicyStatus({
    statuses, pullNumber: prNumber, serverUrl: context.serverUrl, repository,
  });
  if (!receipt.status) throw new Error(receipt.reason);
  const run = { owner, repo, run_id: Number(receipt.status.runId), attempt_number: Number(receipt.status.runAttempt) };
  const { data: published } = await github.rest.actions.getWorkflowRunAttempt(run);
  if (published.id !== run.run_id || published.run_attempt !== run.attempt_number ||
      published.head_sha !== pull.head.sha || published.event !== "pull_request_target" ||
      published.path !== ".github/workflows/pr-test-image.yml" ||
      published.display_title !== `PR test image: PR #${prNumber}`) {
    throw new Error("the trusted preview workflow receipt is invalid");
  }
  const jobs = await github.paginate(github.rest.actions.listJobsForWorkflowRunAttempt, { ...run, per_page: 20 });
  if (!imagePolicy.successfulPreviewJob(jobs, "Publish trusted preview", receipt.status.runAttempt)) {
    throw new Error("the trusted preview publish job did not pass");
  }
  const comments = await github.paginate(github.rest.issues.listComments, { owner, repo, issue_number: prNumber, per_page: 100 });
  const preview = imagePolicy.selectPreviewReceipt({ comments, pull, status: receipt.status, repository });
  if (preview.trusted_revision !== pull.base.sha || !preview.image.startsWith(`${imagePolicy.previewImageName(repository)}:test-${prNumber}@`)) {
    throw new Error("The preview differs from the requested digest or trusted base");
  }
  return { pull, image: preview.image };
}

module.exports = { topicBaseline, scoringSelection, liveScoringSelection, scoringSet, copiedPublisher, authorizeDispatch, evaluationSource, imageReference, requireDispatchAdmins };
