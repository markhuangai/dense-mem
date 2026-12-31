"use strict";

const { requireAdmins } = require("./dispatch-admin.cjs");
const { GitHubApi } = require("./pr-image-cleanup.cjs");

const WORKFLOW_PATH = ".github/workflows/development-e2e.yml";
const SHA_PATTERN = /^[0-9a-f]{40}$/;
const RUN_TAG_PATTERN = /^run-([1-9][0-9]*)-([1-9][0-9]*)$/;

function imageName(repository) {
  if (!/^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(repository || "")) {
    throw new Error("invalid development repository");
  }
  return `ghcr.io/${repository.toLowerCase()}-e2e`;
}

function runTag(runId, runAttempt) {
  const tag = `run-${runId}-${runAttempt}`;
  if (!RUN_TAG_PATTERN.test(tag) || !Number.isSafeInteger(Number(runId)) || !Number.isSafeInteger(Number(runAttempt))) {
    throw new Error("invalid development run identity");
  }
  return tag;
}

async function authorizeDevelopmentExecution({ api, repository, ref, actor, triggeringActor, runAttempt }) {
  if (ref !== "refs/heads/main") throw new Error("dispatch the trusted development workflow from main");
  const [owner, repo] = repository.split("/");
  await requireAdmins({ initiator: actor, trigger: triggeringActor },
    username => api.request(`/repos/${repository}/collaborators/${encodeURIComponent(username)}/permission`),
    { repo: { owner, repo }, actor, ref, runAttempt, runId: process.env.GITHUB_RUN_ID, eventName: "workflow_dispatch" });
  if (String(runAttempt) !== "1") throw new Error("start a fresh development dispatch; job reruns cannot reuse cleaned images or cached authorization");
}

function authorizeDevelopmentJob(context, env) {
  const repository = `${context.repo.owner}/${context.repo.repo}`;
  return authorizeDevelopmentExecution({
    api: new GitHubApi({ apiUrl: env.GITHUB_API_URL, token: env.GITHUB_TOKEN, repository }),
    repository,
    ref: context.ref,
    actor: context.actor,
    triggeringActor: env.TRIGGERING_ACTOR,
    runAttempt: env.GITHUB_RUN_ATTEMPT,
  });
}

async function resolveDevelopmentRequest({ api, repository, ref, actor, triggeringActor, sourceRef, runId, runAttempt }) {
  const image = `${imageName(repository)}:${runTag(runId, runAttempt)}`;
  await authorizeDevelopmentExecution({ api, repository, ref, actor, triggeringActor, runAttempt });
  if (typeof sourceRef !== "string" || !sourceRef || sourceRef !== sourceRef.trim() || /[\s\x00-\x1f\x7f]/.test(sourceRef)) {
    throw new Error("source_ref must be a pushed branch or full commit SHA");
  }
  let sourceRevision;
  if (SHA_PATTERN.test(sourceRef)) {
    sourceRevision = (await api.request(`/repos/${repository}/commits/${sourceRef}`)).sha;
  } else {
    const branch = sourceRef.startsWith("refs/heads/") ? sourceRef.slice(11) : sourceRef;
    if (!branch || branch.startsWith("refs/") || /[~^:?*\[\\]|\.\.|@\{/.test(branch)) {
      throw new Error("source_ref must name a same-repository branch");
    }
    const reference = await api.request(`/repos/${repository}/git/ref/heads/${encodeURIComponent(branch)}`);
    if (reference.object?.type !== "commit") throw new Error("source_ref did not resolve to a branch commit");
    sourceRevision = reference.object.sha;
  }
  if (!SHA_PATTERN.test(sourceRevision || "")) throw new Error("source_ref returned an invalid commit SHA");
  return { source_revision: sourceRevision, source_repository: repository, image };
}

function selection(value) {
  if (typeof value !== "string") throw new Error("test selection must be text");
  if (value.trim() === "") return [];
  const names = value.split(",").map((name) => name.trim());
  if (names.some((name) => !name) || new Set(names).size !== names.length || (names.includes("all") && names.length !== 1)) {
    throw new Error("test selection contains empty, duplicate, or mixed all entries");
  }
  return names;
}

async function selectDevelopmentTests(registry, scenarios, integration, root = process.cwd()) {
  const { matrixFor } = await import("../../scripts/e2e-scenario-registry.mjs");
  const available = matrixFor(registry, "all").include;
  const names = selection(scenarios);
  const selectors = selection(integration).sort();
  const unknown = names.filter((name) => name !== "all" && !available.some((row) => row.name === name));
  if (unknown.length) throw new Error(`unknown development scenarios: ${unknown.join(", ")}`);
  const pg = selectors.length ? require("../../scripts/postgres-shards.cjs").manualPlan(root, "development", selectors) : null;
  if (names.length === 0 && selectors.length === 0) throw new Error("select at least one E2E scenario or integration test");
  return {
    scenario_matrix: { include: available.filter((row) => names.includes("all") || names.includes(row.name)) },
    postgres_matrix: pg?.matrix || { include: [] },
    selectors,
    count: pg?.plan.rows.length || 0,
    has_scenarios: names.length > 0,
    has_postgres: selectors.length > 0,
  };
}

function assertDevelopmentImage({ labels, repository, sourceRevision, runId, runAttempt }) {
  const expected = {
    "org.opencontainers.image.variant": "production",
    "org.opencontainers.image.source": `https://github.com/${repository}`,
    "org.opencontainers.image.revision": sourceRevision,
    "org.opencontainers.image.version": runTag(runId, runAttempt),
    "io.dense-mem.e2e.repository": repository,
    "io.dense-mem.e2e.run-id": String(runId),
    "io.dense-mem.e2e.run-attempt": String(runAttempt),
  };
  if (!SHA_PATTERN.test(sourceRevision || "")) throw new Error("development image has an invalid source revision");
  if (Object.entries(expected).some(([key, value]) => labels?.[key] !== value)) {
    throw new Error("development image labels do not match its production source and run identity");
  }
}

function assertTrustedDevelopmentRun(run, repository) {
  imageName(repository);
  if (run?.path !== WORKFLOW_PATH || run.event !== "workflow_dispatch" || run.head_branch !== "main" ||
      run.repository?.full_name !== repository || !SHA_PATTERN.test(run.head_sha || "")) {
    throw new Error("cleanup requires a trusted main development workflow run in this repository");
  }
  runTag(run.id, run.run_attempt);
}

// The report checkout has only .github/scripts. Consume the names issued by
// trusted selection rather than reconstructing them from the tested checkout.
async function integrationReport(github, context, expected, wait) {
  const { attemptJobs } = require("./prerelease-history.cjs");
  const attempt = Number(context.runAttempt);
  const names = new Set(expected.map(worker => worker.name));
  const groups = new Map();
  let jobs = [], error;
  try {
    jobs = await attemptJobs(github, context.repo, context.runId, attempt, wait);
  } catch (cause) {
    error = new Error("Development job history unavailable. Inspect this run before a fresh dispatch.", { cause });
  }
  const observed = jobs.filter(job => job.name.startsWith("Development integration · "));
  if (!expected.length || names.size !== expected.length || observed.some(job => !names.has(job.name))) {
    error ??= new Error("unexpected or ambiguous Development integration jobs");
  }
  for (const worker of expected) {
    const group = groups.get(worker.group) ?? { count: 0, outcomes: new Set(), links: [] };
    groups.set(worker.group, group);
    group.count += worker.count;
    const matching = observed.filter(job => job.name === worker.name);
    const job = matching[0];
    let outcome = "incomplete";
    if (names.size === expected.length && matching.length === 1 && job.run_id === context.runId && job.run_attempt === attempt) {
      if (Number.isSafeInteger(job.id)) {
        const url = `${context.serverUrl}/${context.repo.owner}/${context.repo.repo}/actions/runs/${context.runId}/job/${job.id}`;
        group.links.push(`<a href="${url}">${job.id}</a>`);
      }
      const steps = job.steps?.filter(step => step.name === "Run integration tests and cleanup") ?? [];
      if (job.status === "completed" && job.conclusion === "success" && steps.length === 1 &&
          steps[0].status === "completed" && steps[0].conclusion === "success") {
        outcome = "passed";
      } else if (["failure", "cancelled", "timed_out"].includes(job.conclusion)) {
        outcome = job.conclusion;
      }
    }
    group.outcomes.add(outcome);
    if (outcome !== "passed") error ??= new Error("missing or unsuccessful Development integration execution or cleanup. Inspect the affected jobs before a fresh dispatch.");
  }
  const rows = Array.from(groups, ([name, group]) => {
    if (group.outcomes.size > 1) group.outcomes.delete("passed");
    return [name, String(group.count), [...group.outcomes].join(", "), group.links.join(" ") || "—"];
  });
  return { rows, error };
}

function assertDevelopmentResults({ authorize, build, scenarios, postgres, hasScenarios, hasPostgres }) {
  if (authorize !== "success" || build !== "success" ||
      (hasScenarios && scenarios !== "success") || (hasPostgres && postgres !== "success")) {
    throw new Error("development validation did not pass every selected test group");
  }
}

module.exports = {
  WORKFLOW_PATH, SHA_PATTERN, RUN_TAG_PATTERN, imageName, runTag,
  authorizeDevelopmentExecution, authorizeDevelopmentJob, resolveDevelopmentRequest, selectDevelopmentTests,
  assertDevelopmentImage, assertTrustedDevelopmentRun, integrationReport, assertDevelopmentResults,
};
