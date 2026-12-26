"use strict";

const { execFileSync } = require("node:child_process");
const { isDeepStrictEqual } = require("node:util");
const { setTimeout: delay } = require("node:timers/promises");
const SHA = /^[0-9a-f]{40}$/;
const RC = /^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-rc\.(0|[1-9][0-9]*)$/;
const RELEASE_WORKFLOW = ".github/workflows/release-rc.yml";
const PUBLISHER_PREFIX = "Publish complete prerelease ";
const SKIPPED_PUBLISHER_NAME = PUBLISHER_PREFIX + "${{ needs.classify-release.outputs.tag }}";

function git(...args) {
  return execFileSync("git", args, { encoding: "utf8", maxBuffer: 32 << 20 }).trim();
}

function releaseTargetSha(run, repository = run?.repository?.full_name) {
  if (!repository || run?.path !== RELEASE_WORKFLOW || run.event !== "workflow_run" ||
      run.head_branch !== "main" || run.repository?.full_name !== repository ||
      run.head_repository?.full_name !== repository) return null;
  return /^Release prerelease: ([0-9a-f]{40})$/.exec(run.display_title || "")?.[1] || null;
}

function oneSuccess(jobs, name) {
  const found = jobs.filter(job => job.name === name);
  return found.length === 1 && found[0].status === "completed" && found[0].conclusion === "success";
}

// Restart pagination for the affected attempt. Never combine partial reads.
async function retryJobPages(load, wait = delay) {
  for (let read = 1; ; read++) {
    try {
      return await load();
    } catch (error) {
      if (read >= 3 || ![500, 502, 503, 504].includes(error?.status)) throw error;
      await wait(1_000 * read);
    }
  }
}

async function attemptJobs(github, repository, runId, number, wait) {
  const params = { ...repository, run_id: runId, attempt_number: number, per_page: 30 };
  return retryJobPages(() => github.paginate(github.rest.actions.listJobsForWorkflowRunAttempt, params), wait);
}

async function jobsThroughAttempt(github, repository, runId, attempt, wait = delay) {
  return jobsAcrossAttempts(number => attemptJobs(github, repository, runId, number, wait), attempt);
}

// Both production readers must validate every page before merging producers.
// Older release discovery also reads jobs without a recorded producer.
async function executions(github, context, runId, attempt, wait = delay) {
  return jobsAcrossAttempts(async number => {
    let jobs;
    try {
      jobs = await attemptJobs(github, context.repo, runId, number, wait);
    } catch (cause) {
      const status = Number.isInteger(cause?.status) ? ` (HTTP ${cause.status})` : "";
      throw new Error(`job history unavailable for run ${runId} attempt ${number}${status}`, { cause });
    }
    for (const job of jobs) {
      if (job.run_id !== runId || !Number.isSafeInteger(job.run_attempt) || job.run_attempt < 1 || job.run_attempt > number) {
        throw new Error(`invalid job identity for run ${runId} attempt ${number}`);
      }
    }
    return jobs;
  }, attempt);
}

async function jobsAcrossAttempts(loadAttempt, attempt) {
  const byName = new Map();
  for (let number = 1; number <= attempt; number++) {
    const jobs = await loadAttempt(number);
    for (const job of jobs) {
      const producer = job.run_attempt || number;
      if (producer > attempt) throw new Error("job producer is outside the release attempt");
      const previous = byName.get(job.name);
      if (previous && previous.producer < producer && jobs.filter(j=>j.name===job.name).length===1 &&
          previous.jobs.some(original => require("./evaluation-dispatch.cjs").copiedPublisher(original, job))) continue;
      if (!previous || previous.producer < producer) byName.set(job.name, { producer, jobs: [job] });
      else if (previous.producer === producer && !previous.jobs.some(value => value.id && value.id === job.id)) {
        previous.jobs.push(job);
      }
    }
  }
  return [...byName.values()].flatMap(value => value.jobs);
}

function isPublicationJob(job) {
  return job.name.startsWith(PUBLISHER_PREFIX);
}

function publicationTag(jobs) {
  // A skipped attempt can keep the literal workflow expression. It still
  // identifies modern history, but is not a second publisher on a rerun.
  const final = jobs.filter(job => isPublicationJob(job) &&
    !(job.name === SKIPPED_PUBLISHER_NAME && job.status === "completed" && job.conclusion === "skipped"));
  if (final.length > 1) throw new Error("ambiguous final prerelease jobs");
  if (!final.length || final[0].conclusion !== "success") return null;
  const tag = final[0].name.slice(PUBLISHER_PREFIX.length);
  if (!RC.test(tag) || final[0].status !== "completed") throw new Error("invalid final publication identity");
  return tag;
}

function legacyPublication(jobs) {
  const required = ["Classify release changes", "Prepare prerelease",
    "Rehearse migrations on staging data / Authorize rehearsal revision",
    "Rehearse migrations on staging data / Rehearse migrations on staging data",
    "Publish demo image / Build and push demo image",
    "Verify changed Python prerelease / Verify Python release artifacts"];
  if (!required.every(name => oneSuccess(jobs, name))) return false;
  const production = ["Publish prerelease image / Build and push prerelease image", "Promote preview image"];
  if (production.filter(name => oneSuccess(jobs, name)).length !== 1) return false;
  if (oneSuccess(jobs, "No prerelease required")) return false;
  if (oneSuccess(jobs, "Publish changed Python prerelease")) return true;
  const python = jobs.find(job => job.name === required.at(-1));
  const decision = python.steps?.find(step => step.name === "Verify selected source and detect unpublished package changes");
  const matrix = python.steps?.find(step => step.name === "Check Python version and SDK matrix");
  const publish = jobs.find(job => job.name === "Publish changed Python prerelease");
  return decision?.conclusion === "success" && matrix?.conclusion === "skipped" && publish?.conclusion === "skipped";
}

async function successfulPublication({ github, repository, run, releases, log = () => {} }) {
  const source = releaseTargetSha(run, `${repository.owner}/${repository.repo}`);
  if (!source) return null;
  if (!Number.isSafeInteger(run.run_attempt) || run.run_attempt < 1) throw new Error("invalid release attempt");
  for (let attempt = run.run_attempt; attempt >= 1; attempt--) {
    const { data: execution } = await github.rest.actions.getWorkflowRunAttempt({ ...repository,
      run_id: run.id, attempt_number: attempt });
    if (execution.status !== "completed" || execution.conclusion !== "success") {
      log({ event: "prerelease_history_excluded", run_id: run.id, attempt, source, reason: execution.conclusion || execution.status });
      continue;
    }
    const jobs = await jobsThroughAttempt(github, repository, run.id, attempt);
    const modern = jobs.some(isPublicationJob);
    let tag = publicationTag(jobs);
    if (!modern && legacyPublication(jobs)) {
      const possible = releases.filter(release => release.prerelease && !release.draft && RC.test(release.tag_name) &&
        Date.parse(release.published_at) >= Date.parse(run.created_at || execution.created_at || jobs.find(job => job.name === "Prepare prerelease")?.started_at) &&
        Date.parse(release.published_at) <= Date.parse(execution.updated_at) &&
        git("rev-parse", `${release.tag_name}^{commit}`) === source);
      if (possible.length !== 1) throw new Error(`legacy publication ${run.id}/${attempt} has no unique tag`);
      tag = possible[0].tag_name;
    }
    if (!tag) continue;
    const found = releases.filter(release => release.tag_name === tag && release.prerelease && !release.draft);
    if (found.length !== 1 || git("rev-parse", `${tag}^{commit}`) !== source) {
      throw new Error(`published prerelease ${tag} has no matching source and public release`);
    }
    const receipt = { tag, source, run_id: run.id, attempt, release_id: found[0].id };
    log({ event: "prerelease_history_success", ...receipt });
    return receipt;
  }
  return null;
}

async function lastSuccessfulPrerelease({ github, repository, candidate, log = () => {} }) {
  if (!SHA.test(candidate)) throw new Error("invalid candidate SHA");
  const chain = git("rev-list", "--first-parent", candidate).split("\n");
  const runs = await github.paginate(github.rest.actions.listWorkflowRuns, {
    ...repository, workflow_id: "release-rc.yml", branch: "main", event: "workflow_run", per_page: 100,
  });
  const releases = await github.paginate(github.rest.repos.listReleases, { ...repository, per_page: 100 });
  for (const source of chain) {
    const matches = runs.filter(run => releaseTargetSha(run, `${repository.owner}/${repository.repo}`) === source)
      .sort((a, b) => b.id - a.id);
    for (const run of matches) {
      const receipt = await successfulPublication({ github, repository, run, releases, log });
      if (receipt) return receipt;
    }
  }
  throw new Error("no fully successful automatic prerelease can be proven");
}

function escapeTitle(title) {
  if (typeof title !== "string" || !title.trim() || title.length > 4096) throw new Error("invalid PR title");
  return title.replace(/[\r\n\u2028\u2029]+/g, " ").replace(/&/g, "&amp;")
    .replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/[\\`*_{}\[\]()!|]/g, "\\$&");
}

async function renderNotes({ github, repository, baseline, candidate, tag, log = () => {} }) {
  if (!SHA.test(candidate) || !SHA.test(baseline?.source || "") || !RC.test(baseline.tag) || !RC.test(tag)) {
    throw new Error("invalid changelog range");
  }
  const commits = git("rev-list", "--first-parent", "--reverse", `${baseline.source}..${candidate}`).split("\n").filter(Boolean);
  if (!git("rev-list", "--first-parent", candidate).split("\n").includes(baseline.source)) throw new Error("baseline is not on main ancestry");
  const lines = [], seen = new Set();
  for (const sha of commits) {
    const pulls = await github.paginate(github.rest.repos.listPullRequestsAssociatedWithCommit, {
      ...repository, commit_sha: sha, per_page: 100,
    });
    const merged = pulls.filter(pull => pull.merge_commit_sha === sha && pull.merged_at && pull.base?.ref === "main" &&
      pull.base.repo?.full_name === `${repository.owner}/${repository.repo}`);
    if (merged.length > 1) throw new Error(`ambiguous merged PR for ${sha}`);
    if (!merged.length) continue;
    const pull = merged[0];
    if (!Number.isSafeInteger(pull.number) || pull.number < 1 || seen.has(pull.number) || !Number.isFinite(Date.parse(pull.merged_at))) {
      throw new Error(`invalid merged PR for ${sha}`);
    }
    seen.add(pull.number);
    lines.push(`- [${escapeTitle(pull.title)} (#${pull.number})](https://github.com/${repository.owner}/${repository.repo}/pull/${pull.number})`);
    log({ event: "prerelease_note_entry", source: candidate, merge: sha, pr: pull.number, entry: lines.at(-1) });
  }
  const compare = `https://github.com/${repository.owner}/${repository.repo}/compare/${baseline.tag}...${tag}`;
  const body = [...lines, "", `[Full comparison](${compare})`].join("\n").trim();
  if (Buffer.byteLength(body) > 120000) throw new Error("prerelease notes exceed the bounded publication size");
  log({ event: "prerelease_notes", source: candidate, baseline: baseline.source, baseline_tag: baseline.tag,
    prs: [...seen], compare });
  return body;
}

function requireMainPush({ repository, upstream, source }) {
  if (!SHA.test(source) || upstream?.head_sha !== source || upstream.event !== "push" || upstream.head_branch !== "main" ||
      upstream.status !== "completed" || upstream.conclusion !== "success" ||
      upstream.path !== ".github/workflows/ci-push.yml" || upstream.repository?.full_name !== `${repository.owner}/${repository.repo}` ||
      upstream.head_repository?.full_name !== `${repository.owner}/${repository.repo}`) throw new Error("untrusted main CI trigger");
}

async function verifyMainCI({ github, repository, upstream, source, log = () => {}, recovering = false }) {
  requireMainPush({ repository, upstream, source });
  const { data: workflow } = await github.rest.actions.getWorkflow({ ...repository, workflow_id: "ci-push.yml" });
  const { data: latest } = await github.rest.actions.getWorkflowRun({ ...repository, run_id: upstream.id });
  const original = upstream.run_attempt;
  if (latest.run_attempt !== original && !(recovering && Number.isSafeInteger(original) && original > 0 && latest.run_attempt > original))
    throw Error("superseded main CI attempt");
  const inputs = { github, repository, workflow, runId: upstream.id, source, log };
  const current = await verifyMainAttempt(inputs, latest.run_attempt);
  if (latest.run_attempt === original) return current;

  // The reserved candidate still belongs to the triggering attempt. Revalidate both proofs.
  const frozen = await verifyMainAttempt(inputs, original);
  if (current.ref !== frozen.ref) throw Error("reserved main PostgreSQL plan changed");
  log({ event: "reserved_main_ci_reverified", run: upstream.id, original, latest: latest.run_attempt, source });
  return frozen;
}

async function verifyMainAttempt({ github, repository, workflow, runId, source, log }, attempt) {
  const { data: run } = await github.rest.actions.getWorkflowRunAttempt({ ...repository, run_id: runId, attempt_number: attempt });
  if (run.id !== runId || run.run_attempt !== attempt) throw Error("unexpected main CI attempt");
  if (run.workflow_id !== workflow.id || run.status !== "completed" || run.conclusion !== "success" || run.head_sha !== source) {
    throw new Error("main CI has no exact successful execution");
  }
  const jobs = await jobsThroughAttempt(github, repository, run.id, run.run_attempt);
  if (!oneSuccess(jobs, "CI / Aggregate repository CI")) throw new Error("main CI aggregate is missing or failed");
  const aggregate = jobs.find(job => job.name === "CI / Aggregate repository CI");
  const context = { repo: repository, runId: run.id, runAttempt: run.run_attempt };
  const matrix = require("./postgres-matrix.cjs");
  const artifacts = (await matrix.files(github, context, run.id)).filter(a => a.name === `pg-main-${aggregate.run_attempt}`);
  if (artifacts.length !== 1) throw Error("missing or ambiguous main PostgreSQL proof");
  const proof = await matrix.readArtifact(github, context, artifacts[0], "source.json", run.id);
  if (proof.source !== source || proof.attempt !== aggregate.run_attempt || proof.run !== run.id)
    throw Error("foreign main PostgreSQL proof");
  await matrix.verify({ github, context, lane: "combined", source, ref: proof.ref, merged: proof.merged, log });
  return { ...proof, artifact: artifacts[0].id, digest: artifacts[0].digest };
}

async function authorizeCandidate({ github, context, raw, variant = "production" }) {
  const receipt = JSON.parse(raw);
  const { data: run } = await github.rest.actions.getWorkflowRun({ ...context.repo, run_id: context.runId });
  const source = context.payload.workflow_run?.head_sha;
  if (context.eventName !== "workflow_run" || context.workflow !== "Release prerelease" ||
      run.path !== RELEASE_WORKFLOW || run.event !== "workflow_run" || run.head_branch !== "main" ||
      context.ref !== "refs/heads/main" || receipt.source !== source || !SHA.test(source || "") ||
      receipt.run_id !== String(context.runId) || !/^[1-9][0-9]*$/.test(receipt.run_attempt) ||
      Number(receipt.run_attempt) > run.run_attempt || receipt.variant !== variant || !RC.test(receipt.tag || "") ||
      !/^sha256:[0-9a-f]{64}$/.test(receipt.digest || "") || !/^sha256:[0-9a-f]{64}$/.test(receipt.artifact_hash || "") ||
      !Number.isSafeInteger(receipt.artifact_id) || receipt.artifact_id < 1 ||
      receipt.producer_job !== `Build ${variant} candidate / Build stamped ${variant} candidate` ||
      !Array.isArray(receipt.platforms) || receipt.platforms.length !== 2 ||
      receipt.platforms.map(value => value.platform).sort().join(",") !== "linux/amd64,linux/arm64" ||
      receipt.platforms.some(value => !/^sha256:[0-9a-f]{64}$/.test(value.child) || !/^sha256:[0-9a-f]{64}$/.test(value.config))) {
    throw new Error("candidate is not bound to the trusted automatic release");
  }
  requireMainPush({ repository: context.repo, upstream: context.payload.workflow_run, source });
  const { data: artifact } = await github.rest.actions.getArtifact({ ...context.repo, artifact_id: receipt.artifact_id });
  if (artifact.expired || artifact.workflow_run?.id !== context.runId || artifact.digest !== receipt.artifact_hash ||
      artifact.name !== `rc-${variant}-${source}-${receipt.run_attempt}`) throw new Error("candidate artifact identity differs");
  const jobs = await jobsThroughAttempt(github, context.repo, context.runId, run.run_attempt);
  const producers = jobs.filter(job => job.name === receipt.producer_job);
  if (!oneSuccess(producers, receipt.producer_job) || producers[0].run_attempt !== Number(receipt.run_attempt)) {
    throw new Error("candidate producer has no matching successful latest execution");
  }
  const artifacts = await github.paginate(github.rest.actions.listWorkflowRunArtifacts, { ...context.repo, run_id: context.runId, per_page: 100 });
  const pattern = new RegExp(`^rc-${variant}-${source}-([1-9][0-9]*)$`);
  if (artifacts.some(value => Number(pattern.exec(value.name)?.[1] || 0) > Number(receipt.run_attempt))) {
    throw new Error("a newer candidate artifact supersedes this producer");
  }
  return receipt;
}

async function verifyProductionJobs({ github, context, matrix, postgresCount, minimumAttempt = 1, log = () => {} }) {
  const definitions = JSON.parse(matrix).include;
  if (!Array.isArray(definitions) || !definitions.length || new Set(definitions.map(value => value.name)).size !== definitions.length) {
    throw new Error("production scenario membership is invalid");
  }
  const jobs = await executions(github, context, context.runId, Number(context.runAttempt));
  const prefixes = context.eventName === "workflow_run" ? ["Verify complete production candidate / "] :
    context.eventName === "pull_request_target" ? ["Run production-image E2E / ", "Validate approved PR / Run production-image E2E / "] : [""];
  if (postgresCount !== 0 && (!Number.isInteger(postgresCount) || postgresCount < 7 || postgresCount > 10)) throw Error("invalid production precheck count");
  const phases = ["Authorize and resolve production image", "Rootless controller precheck",
    ...Array.from({ length: postgresCount }, (_, i) => `PostgreSQL precheck shard ${i}`)];
  if (jobs.some(job => !(Number.isSafeInteger(job.run_attempt) && job.run_attempt > 0 && job.run_attempt < minimumAttempt) &&
      prefixes.some(prefix => job.name.startsWith(prefix+"PostgreSQL precheck shard ") &&
      !phases.includes(job.name.slice(prefix.length))))) throw Error("unexpected production precheck shard");
  const scenarios = definitions.map(value => value.name === "full" ? "evidence_telemetry_portal" : value.name);
  for (const name of [...phases, ...scenarios.map(name => `${name} / Run ${name}`)]) {
    const matches = jobs.filter(job => prefixes.some(prefix => job.name === prefix + name));
    const succeeded = matches.length === 1 && oneSuccess(matches, matches[0]?.name);
    const fresh = succeeded && Number.isSafeInteger(matches[0].run_attempt) && matches[0].run_attempt >= minimumAttempt;
    const clean = !name.includes(" / Run ") || (succeeded && ["Run scenario", "Stop scenario stack"].every(step =>
      matches[0].steps?.filter(value => value.name === step && value.conclusion === "success").length === 1));
    log({ event: "production_job_evidence", expected: name, minimum_attempt: minimumAttempt,
      observed: matches.map(job => ({ name: job.name, id: job.id, attempt: job.run_attempt, status: job.status, conclusion: job.conclusion,
        cleanup: job.steps?.find(step => step.name === "Stop scenario stack")?.conclusion })),
      outcome: succeeded && fresh && clean ? "success" : "failure" });
    if (!succeeded) throw new Error(`required production job did not succeed: ${name}`);
    if (!fresh) throw new Error(`production proof predates candidate: ${name}`);
    if (!clean) throw new Error(`required production scenario or cleanup is missing: ${name}`);
  }
}

async function verifyPublicationFence({ github, context, core, source, tag, upstream, production, demo,
  verifiedProduction, verifiedDemo, python, registry, sourceProof, reserved = false }) {
  const { loggedGate } = require("./workflow-events.cjs");
  return loggedGate({ context, core, name: "prerelease_publication_fence", fields: { source, tag }, operation: async log => {
    const current = await verifyMainCI({ github, repository: context.repo, upstream, source, log,
      recovering: reserved && Number(context.runAttempt) > 1 });
    if (!isDeepStrictEqual(current, sourceProof)) throw Error("main PostgreSQL proof changed");
    await verifyMainCodeQL({ github, repository: context.repo, source, log });
    const jobs = await jobsThroughAttempt(github, context.repo, context.runId, Number(context.runAttempt));
    for (const name of ["Classify release changes", "Rehearse migrations on staging data / Authorize rehearsal revision",
      "Rehearse migrations on staging data / Rehearse migrations on staging data", "Verify demo startup and cleanup",
      "Verify complete production candidate / Aggregate production E2E results", "Verify changed Python prerelease / Resolve Python release source",
      "Verify changed Python prerelease / Verify Python release artifacts"]) {
      log({ event: "release_component_evidence", expected: name, observed: jobs.filter(job => job.name === name).map(job => ({
        id: job.id, attempt: job.run_attempt, status: job.status, conclusion: job.conclusion })), source, tag });
      if (!oneSuccess(jobs, name)) throw new Error(`release component is missing or failed: ${name}`);
    }
    const receipts = [];
    for (const [variant, raw, verified] of [["production", production, verifiedProduction], ["demo", demo, verifiedDemo]]) {
      const receipt = await authorizeCandidate({ github, context, raw, variant });
      if (receipt.source !== source || receipt.tag !== tag || !isDeepStrictEqual(receipt, JSON.parse(verified))) {
        throw new Error(`${variant} verification does not identify the current candidate artifact`);
      }
      const name = variant === "demo" ? "Verify demo startup and cleanup" : "Verify complete production candidate / Aggregate production E2E results";
      if (jobs.find(job => job.name === name).run_attempt < Number(receipt.run_attempt)) throw new Error(`${variant} verification predates the build`);
      log({ event: "release_artifact_evidence", source, tag, variant, artifact_id: receipt.artifact_id,
        artifact_hash: receipt.artifact_hash, digest: receipt.digest, producer: receipt.producer_job, producer_attempt: receipt.run_attempt, outcome: "success" });
      receipts.push(receipt);
    }
    await verifyProductionJobs({ github, context, postgresCount: 0, matrix: JSON.stringify({ include: registry.scenarios }),
      minimumAttempt: Number(receipts[0].run_attempt), log });
    if (python.source_sha !== source || !Number.isSafeInteger(Number(python.decision_attempt)) || Number(python.decision_attempt) < 1) {
      throw new Error("Python decision does not match the candidate source");
    }
    if (python.should_publish === "true") {
      for (const [version, sdk] of [["3.11", "latest"], ["3.12", "latest"], ["3.13", "latest"], ["3.14", "latest"], ["3.12", "minimum"]]) {
        const name = `Verify changed Python prerelease / Verify stamped Python ${version} (${sdk})`;
        if (!oneSuccess(jobs, name) || jobs.find(job => job.name === name).run_attempt < Number(python.decision_attempt)) throw new Error(`stamped Python case is missing or stale: ${name}`);
      }
      const producer = jobs.find(job => job.name === "Verify changed Python prerelease / Verify Python release artifacts");
      if (producer.run_attempt !== Number(python.producer_attempt) || producer.run_attempt < Number(python.decision_attempt)) throw new Error("Python artifact producer is stale");
      const { data: artifact } = await github.rest.actions.getArtifact({ ...context.repo, artifact_id: Number(python.artifact_id) });
      if (artifact.expired || artifact.workflow_run?.id !== context.runId || artifact.name !== `python-release-${python.producer_attempt}` ||
          artifact.digest !== python.artifact_hash) throw new Error("Python distribution artifact identity differs");
      const artifacts = await github.paginate(github.rest.actions.listWorkflowRunArtifacts, { ...context.repo, run_id: context.runId, per_page: 100 });
      if (artifacts.some(value => Number(/^python-release-([1-9][0-9]*)$/.exec(value.name)?.[1] || 0) > producer.run_attempt)) throw new Error("newer Python artifact supersedes the verified distribution");
    } else if (python.should_publish !== "false") throw new Error("Python publication decision is unavailable");
    log({ event: "python_release_evidence", source, tag, ...python, outcome: "success" });
  } });
}

async function verifyMainCodeQL({ github, repository, source, wait = delay, attempts = 90, log = () => {} }) {
  for (let remaining = attempts; remaining > 0; remaining--) {
    const runs = await github.paginate(github.rest.actions.listWorkflowRuns, { ...repository,
      workflow_id: "codeql.yml", branch: "main", event: "push", head_sha: source, per_page: 100 });
    const run = runs.sort((a, b) => b.id - a.id)[0];
    if (run && run.status === "completed" && run.conclusion !== "success") throw new Error("main CodeQL failed");
    if (run?.status === "completed" && run.conclusion === "success" && run.head_sha === source && run.path === ".github/workflows/codeql.yml") {
      const jobs = await jobsThroughAttempt(github, repository, run.id, run.run_attempt);
      if (!["CodeQL analysis", "Analyze (actions)", "Analyze (go)", "Analyze (javascript-typescript)"].every(name => oneSuccess(jobs, name))) {
        throw new Error("main CodeQL is missing a required successful analysis");
      }
      const analyses = await github.paginate(github.rest.codeScanning.listRecentAnalyses, {
        ...repository, ref: "refs/heads/main", per_page: 100,
      });
      const valid = ["actions", "go", "javascript-typescript"].every(language => {
        const started = Date.parse(jobs.find(job => job.name === `Analyze (${language})`).started_at);
        if (!Number.isFinite(started)) throw new Error("main CodeQL producer timing is unavailable");
        const matches = analyses.filter(analysis => analysis.commit_sha === source && analysis.category === `/language:${language}` &&
          analysis.analysis_key === ".github/workflows/codeql.yml:analyze" && analysis.ref === "refs/heads/main")
          .sort((left, right) => right.id - left.id);
        if (!matches[0] || !Number.isFinite(Date.parse(matches[0].created_at)) || Date.parse(matches[0].created_at) < started) return false;
        if (matches[0].error) throw new Error(`main CodeQL ${language} processing failed: ${matches[0].error}`);
        return Boolean(matches[0] && Number.isSafeInteger(matches[0].id) && !matches[0].error);
      });
      if (valid) { log({ event: "main_codeql_verified", source, run_id: run.id, attempt: run.run_attempt }); return; }
    }
    log({ event: "main_codeql_pending", source, remaining });
    if (remaining > 1) await wait(10000);
  }
  throw new Error("main CodeQL processed evidence was unavailable within 15 minutes");
}

module.exports = { releaseTargetSha, oneSuccess, isPublicationJob, publicationTag, legacyPublication, successfulPublication,
  lastSuccessfulPrerelease, renderNotes, escapeTitle, verifyMainCI, verifyMainCodeQL, authorizeCandidate, retryJobPages, attemptJobs, jobsThroughAttempt, jobsAcrossAttempts,
  executions, verifyProductionJobs, verifyPublicationFence };
