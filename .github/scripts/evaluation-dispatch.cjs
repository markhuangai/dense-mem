"use strict";

const { isDeepStrictEqual } = require("node:util");
const imagePolicy = require("./image-release-policy.cjs");

const { requireDispatchAdmins } = require("./dispatch-admin.cjs");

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

async function splitAttemptJobs(github, repository, published, attempt) {
  let total;
  const jobs = await github.paginate(github.rest.actions.listJobsForWorkflowRunAttempt, {
    ...repository, run_id: published.id, attempt_number: attempt, per_page: 20,
  }, ({ data }) => {
    if (!Number.isSafeInteger(data.total_count) || (total !== undefined && total !== data.total_count)) {
      throw new Error(`Missing or changed split validation job count for run ${published.id} attempt ${attempt}`);
    }
    total = data.total_count;
    return data;
  });
  if (!jobs.length || jobs.length !== total || new Set(jobs.map(job => job.id)).size !== total ||
      jobs.some(job => !Number.isSafeInteger(job.id) || job.id < 1 || job.run_id !== published.id ||
        job.head_sha !== published.head_sha || job.run_attempt !== attempt)) {
    throw new Error(`Incomplete or inconsistent split validation jobs for run ${published.id} attempt ${attempt}`);
  }
  return jobs;
}

// A selective retry can create a new job record after the original execution has already finished.
function copiedPublisher(original, copy) {
  return original && original.name === copy.name && original.status === copy.status && original.conclusion === copy.conclusion &&
    Number.isSafeInteger(original.runner_id) && original.runner_id > 0 && original.runner_id === copy.runner_id &&
    Date.parse(original.started_at) <= Date.parse(original.completed_at) && Date.parse(original.completed_at) < Date.parse(copy.created_at) &&
    original.started_at === copy.started_at && original.completed_at === copy.completed_at &&
    Array.isArray(original.steps) && original.steps.length > 0 && isDeepStrictEqual(original.steps, copy.steps);
}

async function validatedSplitJobs({ github, repository, statuses, receipt, published }) {
  const latest = name => statuses.filter(status => status.context === name).sort((a, b) => b.id - a.id)[0];
  const preview = latest("PR test image policy");
  const e2e = latest("Production image E2E");
  if (preview?.creator?.login !== "github-actions[bot]" || e2e?.creator?.login !== "github-actions[bot]" ||
      e2e.state !== "success" || e2e.target_url !== receipt.targetUrl || !(e2e.id > preview.id)) {
    throw new Error("Split requires a successful full production-image E2E status from the current preview publisher");
  }

  // A successful validation retry can reuse the same published digest, but not an older E2E proof.
  const { data: validation } = await github.rest.actions.getWorkflowRun({ ...repository, run_id: published.id });
  if (validation.id !== published.id || validation.head_sha !== published.head_sha || validation.path !== published.path ||
      validation.event !== published.event || validation.display_title !== published.display_title ||
      !Number.isSafeInteger(validation.run_attempt) || validation.run_attempt < published.run_attempt ||
      validation.status !== "completed" || validation.conclusion !== "success") {
    throw new Error("Split requires completed full production-image E2E validation for this PR head");
  }
  const { jobsAcrossAttempts } = require("./prerelease-history.cjs");
  const publisherNames = imagePolicy.previewJobNames("Publish trusted preview");
  let publisher;
  const jobs = await jobsAcrossAttempts(async attempt => {
    if (attempt < published.run_attempt) return [];
    const rows = await splitAttemptJobs(github, repository, published, attempt);
    const publishers = rows.filter(job => publisherNames.includes(job.name));
    if (attempt === published.run_attempt) {
      [publisher] = publishers;
    } else if (publishers.length === 1 && copiedPublisher(publisher, publishers[0])) {
      return rows.filter(job => job !== publishers[0]);
    }
    return rows;
  }, validation.run_attempt);
  const aggregate = "Run production-image E2E / Aggregate production E2E results";
  for (const name of ["Run production-image E2E / Authorize and resolve production image", aggregate, "Report production-image E2E"]) {
    if (!imagePolicy.successfulPreviewJob(jobs, name, validation.run_attempt)) {
      throw new Error(`Split requires full production-image E2E for the published image: ${name}`);
    }
  }
  const report = jobs.find(job => job.name === aggregate || job.name === "Validate approved PR / " + aggregate);
  if (report?.steps?.filter(step => step.name === "Require exact successful scenario and database membership" &&
      step.conclusion === "success").length !== 1) {
    throw new Error("Split requires full production-image E2E scenario and database membership");
  }
  return jobs;
}

// Retain the exact three trusted head statuses so queued cells cannot inherit a re-published image or a withdrawn gate.
async function verifiedHopGate({ github, context, statuses, pull, published, jobs }) {
  const names = ["PR test image policy", "Production image E2E", "Repository CI"];
  const gates = names.map(name => statuses.filter(r => r.context === name).sort((a,b) => b.id-a.id)[0]);
  if (gates.some(g => !Number.isSafeInteger(g?.id) || g.id < 1 || g.creator?.login !== "github-actions[bot]" || g.state !== "success"))
    throw new Error("Hop requires current successful trusted publication, E2E and Repository CI");
  const target = context.serverUrl + "/" + context.repo.owner + "/" + context.repo.repo + "/actions/runs/";
  const ci = gates[2], id = ci.target_url?.startsWith(target) ? ci.target_url.slice(target.length) : "";
  if (!/^[1-9][0-9]*$/.test(id) || !Number.isSafeInteger(Number(id))) throw new Error("Hop Repository CI target is invalid");
  const samePublisher = Number(id) === published.id;
  let attempts = jobs;
  if (!samePublisher) {
    const {data: run} = await github.rest.actions.getWorkflowRun({...context.repo, run_id:Number(id)});
    if (run.id !== Number(id) || run.head_sha !== pull.head.sha || run.path !== ".github/workflows/ci-pr.yml" ||
        !["pull_request", "pull_request_target"].includes(run.event) || run.status !== "completed" || run.conclusion !== "success" ||
        !Number.isSafeInteger(run.run_attempt) || run.run_attempt < 1) throw new Error("Hop Repository CI run is not trusted for this head");
    const { jobsAcrossAttempts } = require("./prerelease-history.cjs");
    attempts = await jobsAcrossAttempts(attempt => splitAttemptJobs(github, context.repo, run, attempt), run.run_attempt);
  }
  const aggregate = samePublisher ? "Validate approved PR / CI / Aggregate repository CI" : "CI / Aggregate repository CI";
  const match = attempts.filter(job => job.name === aggregate);
  if (match.length !== 1 || match[0].conclusion !== "success" || match[0].status !== "completed")
    throw new Error("Hop Repository CI aggregate is missing or unsuccessful");
  const ids = gates.map(g => g.id);
  if (new Set(ids).size !== 3) throw new Error("Trusted status identities are ambiguous");
  return ids.join(":");
}

async function authorizeDispatch({ github, context, triggeringActor, image, mode, prNumber, recallTrial = "" }) {
  if (context.eventName !== "workflow_dispatch" || !context.ref.startsWith("refs/heads/")) {
    throw new Error("Select a branch for manual dispatch");
  }
  const standalone = prNumber === undefined;
  if (recallTrial !== "" || Object.hasOwn(context.payload?.inputs || {}, "recall_trial")) {
    throw new Error("The public recall_trial selector is retired. Submit a new request without it.");
  }
  const rerank = standalone && mode === "live" && context.ref !== "refs/heads/main";
  if (mode !== "live" && mode !== "fixtures" && (standalone || mode !== "none")) {
    throw new Error("invalid evaluation mode");
  }
  if (mode !== "none" && Number(context.runAttempt) !== 1) throw new Error("Evaluation requires a fresh workflow dispatch");
  const submitted = context.payload?.inputs;
  if ((submitted?.evaluation_phase && submitted.evaluation_phase !== "answers") || String(submitted?.end_campaign) === "true") {
    throw new Error("Evaluation phases and campaigns are retired. Submit a fresh request without those inputs.");
  }
  await requireDispatchAdmins(github, context, triggeringActor);

  const { owner, repo } = context.repo;
  const repository = `${owner}/${repo}`;
  if (standalone) {
    image = imageReference(image, repository);
    if (context.ref === "refs/heads/main") return { image };
    const prefix = `${imagePolicy.previewImageName(repository)}:test-`;
    if (!image.startsWith(prefix)) {
      throw new Error("A PR branch requires its matching test-<PR> preview");
    }
    prNumber = Number(image.slice(prefix.length).split("@")[0]);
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
  const jobs = rerank
    ? await validatedSplitJobs({ github, repository: context.repo, statuses, receipt: receipt.status, published })
    : await github.paginate(github.rest.actions.listJobsForWorkflowRunAttempt, { ...run, per_page: 20 });
  if (!imagePolicy.successfulPreviewJob(jobs, "Publish trusted preview", receipt.status.runAttempt)) {
    throw new Error("the trusted preview publish job did not pass");
  }
  const comments = await github.paginate(github.rest.issues.listComments, { owner, repo, issue_number: prNumber, per_page: 100 });
  const preview = imagePolicy.selectPreviewReceipt({ comments, pull, status: receipt.status, repository });
  if (preview.trusted_revision !== pull.base.sha || !preview.image.startsWith(`${imagePolicy.previewImageName(repository)}:test-${prNumber}@`) ||
      (standalone && image.includes("@") && image !== preview.image)) {
    throw new Error("The preview differs from the requested digest or trusted base");
  }
  const eligibilityGate = rerank ? await verifiedHopGate({ github, context, statuses, pull, published, jobs }) : "";
  return { pull, image: preview.image, ...(rerank ? { evaluationPolicy: "rerank", eligibilityGate } : {}) };
}

module.exports = { authorizeDispatch, imageReference, requireDispatchAdmins };
