"use strict";

const { execFileSync } = require("node:child_process");
const { requireMainPush, jobsThroughAttempt, oneSuccess } = require("./prerelease-history.cjs");

const sha = /^[0-9a-f]{40}$/;
const git = (...args) => execFileSync("git", args, { encoding: "utf8" }).trim();
const pageSize = 100;
const maxPages = 10;

async function requireTip({ github, context, log }) {
  const { data: branch } = await github.rest.repos.getBranch({ ...context.repo, branch: "main" });
  const tip = branch.commit.sha;
  if (!sha.test(tip) || !sha.test(context.sha)) throw Error("invalid main revision");
  if (tip === context.sha) {
    log("main_current", { source: tip });
    return;
  }
  // A reservation is recovered through the original release, which separately
  // checks both successful attempts against the same frozen PostgreSQL plan.
  if (Number(context.runAttempt) > 1) {
    const tags = await github.paginate(github.rest.repos.listTags, { ...context.repo, per_page: 100 });
    const reserved = tags.filter(tag => tag.commit.sha === context.sha && /^v\d+\.\d+\.\d+-rc\.\d+$/.test(tag.name));
    if (reserved.length === 1) {
      log("main_reserved_retry", { source: context.sha, tip, tag: reserved[0].name });
      return;
    }
  }
  const { data } = await github.rest.actions.listWorkflowRuns({
    ...context.repo, workflow_id: "ci-push.yml", branch: "main", event: "push", head_sha: tip, per_page: 1,
  });
  const current = data.workflow_runs[0];
  const state = current?.conclusion || current?.status || "missing";
  const url = context.serverUrl + "/" + context.repo.owner + "/" + context.repo.repo +
    "/actions/" + (current ? "runs/" + current.id : "workflows/ci-push.yml");
  const action = state === "cancelled" ? "Confirm main still matches and use Re-run all jobs on the current CI Push." :
    "Check CI Push for the current revision before release.";
  log("main_superseded", { source: context.sha, tip, state, url, action });
  // A successful exit with the entire CI job skipped triggers release classification.
  throw Error("Superseded by main " + tip + " (" + state + ") " + url + ". " + action);
}

async function publishedBaseline(github, repository, ancestors) {
  const published = new Set();
  for (let page = 1; page <= maxPages; page++) {
    const { data } = await github.rest.repos.listReleases({ ...repository, per_page: pageSize, page });
    for (const release of data) {
      if (!release.prerelease || release.draft || !release.published_at ||
          !/^v\d+\.\d+\.\d+-rc\.\d+$/.test(release.tag_name)) continue;
      const source = git("rev-parse", "--verify", "refs/tags/" + release.tag_name + "^{commit}");
      if (ancestors.includes(source)) published.add(source);
    }
    if (data.length < pageSize) {
      const source = ancestors.find(rev => published.has(rev));
      if (!source) throw Error("no verified published migration baseline on main");
      return source;
    }
  }
  throw Error("incomplete release history for migration baseline");
}

// Only use the last successful main boundary for the net history check. Do not
// require a broken intermediate revision to work before accepting its repair.
async function migrationBaseline({ github, context, log }) {
  const before = context.payload.before;
  if (!sha.test(before) || git("rev-parse", "HEAD") !== context.sha ||
      !git("rev-list", "--first-parent", "HEAD^1").split("\n").includes(before)) {
    throw Error("previous main is not a first-parent ancestor");
  }
  const ancestors = git("rev-list", "--first-parent", before).split("\n");
  const { actions } = github.rest;
  const { data: workflow } = await actions.getWorkflow({ ...context.repo, workflow_id: "ci-push.yml" });
  const found = new Map();
  const observed = new Set();
  for (let page = 1; page <= maxPages; page++) {
    const { data } = await actions.listWorkflowRuns({ ...context.repo, workflow_id: workflow.id,
      branch: "main", event: "push", per_page: pageSize, page });
    for (const run of data.workflow_runs) {
      if (!ancestors.includes(run.head_sha)) continue;
      observed.add(run.head_sha);
      if (run.conclusion !== "success") continue;
      const prior = found.get(run.head_sha);
      if (prior && prior.id !== run.id) throw Error("ambiguous main migration baseline");
      found.set(run.head_sha, run);
    }
    const first = ancestors.find(rev => found.has(rev) || !observed.has(rev));
    if (found.has(first) || data.workflow_runs.length < pageSize) break;
    if (page === maxPages) throw Error("incomplete main run history for migration baseline");
  }
  const source = ancestors.find(rev => found.has(rev));
  if (!source) {
    const published = await publishedBaseline(github, context.repo, ancestors);
    log("migration_baseline", { before, source: published, origin: "published_prerelease" });
    return published;
  }
  const listed = found.get(source);
  const { data: latest } = await actions.getWorkflowRun({ ...context.repo, run_id: listed.id });
  requireMainPush({ repository: context.repo, upstream: latest, source });
  if (latest.id !== listed.id || latest.workflow_id !== workflow.id || latest.run_attempt !== listed.run_attempt ||
      !Number.isSafeInteger(latest.run_attempt) || latest.run_attempt < 1) throw Error("stale main CI attempt");
  const jobs = await jobsThroughAttempt(github, context.repo, latest.id, latest.run_attempt);
  if (!oneSuccess(jobs, "CI / Aggregate repository CI") || !oneSuccess(jobs, "CI / PostgreSQL migration history")) {
    throw Error("missing successful main migration validation");
  }
  log("migration_baseline", { before, source, run_id: latest.id, attempt: latest.run_attempt, origin: "ci_push" });
  return source;
}

module.exports = { migrationBaseline, requireTip };
