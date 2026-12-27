"use strict";

const { files, readArtifact } = require("./postgres-matrix.cjs");
const { executions, oneSuccess, requireMainPush } = require("./prerelease-history.cjs");

const environments = [["3.11","latest"],["3.12","latest"],["3.13","latest"],["3.14","latest"],["3.12","minimum"]];
const suites = ["installed","adk","langchain","langchain-full"];
const positive = n => Number.isSafeInteger(n) && n > 0;

function checkedProof(data, source, run, attempt, python, sdk) {
  if (data.schema !== 1 || data.source !== source || data.python !== python || data.sdk !== sdk ||
      data.run !== String(run) || data.attempt !== String(attempt) || !positive(data.total) ||
      !positive(data.covered) || data.covered > data.total) throw Error("conflicting Python suite identity");
  const proof = { source, python, sdk, run, attempt, suites: {} };
  for (const suite of suites) {
    const value = data.suites?.[suite];
    if (value === undefined) continue;
    if (value.passed !== true || !/^[a-f0-9]{64}$/.test(value.inputs)) throw Error("invalid Python suite result");
    proof.suites[suite] = { passed: true, inputs: value.inputs };
  }
  return proof;
}

// Network/retention gaps cost a local rerun of the suite. An artifact present
// under the right name with different bytes or identity is a release failure.
async function lookup({ github, context, source, log }) {
  if (!/^[0-9a-f]{40}$/.test(source)) throw Error("invalid Python release source");
  const actions = github.rest.actions;
  const fallback = reason => {
    log("python_evidence_unavailable", { source, reason, action: "run installed tests" });
    return {};
  };
  const unavailable = error => [403,404,410,429,500,502,503,504].includes(error?.status ?? error?.cause?.status);
  try {
    const { data } = await actions.listWorkflowRuns({ ...context.repo, workflow_id: "ci-push.yml",
      head_sha: source, branch: "main", event: "push", per_page: 2 });
    if (data.workflow_runs.length !== 1) return fallback("missing or ambiguous main run");
    const run = data.workflow_runs[0];
    if (run.status !== "completed" || run.conclusion !== "success") return fallback("main did not pass");
    requireMainPush({ repository: context.repo, upstream: run, source });
    if (!positive(run.id) || !positive(run.run_attempt)) throw Error("invalid main run identity");
    const jobs = await executions(github, context, run.id, run.run_attempt);
    if (!oneSuccess(jobs,"CI / Aggregate repository CI")) return fallback("missing main aggregate");
    const artifacts = await files(github, context, run.id);
    const results = {};
    for (const [python,sdk] of environments) {
      const name = "CI / Python " + python + " (" + sdk + ")";
      if (!oneSuccess(jobs,name)) continue;
      const job = jobs.find(value=>value.name===name);
      if (!oneSuccess(job.steps || [],"Validate installed Python package") ||
          !oneSuccess(job.steps || [],"Retain verified Python suite evidence")) continue;
      const key = python + "-" + sdk;
      const label = "python-proof-" + key + "-" + job.run_attempt;
      const found = artifacts.filter(a=>a.name===label);
      if (found.length > 1) throw Error("ambiguous Python proof for " + key);
      if (!found.length || found[0].expired) continue;
      let raw;
      try {
        raw = await readArtifact(github, context, found[0], "proof.json", run.id);
      } catch (error) {
        if (unavailable(error)) continue;
        throw error;
      }
      results[key] = checkedProof(raw, source, run.id, job.run_attempt, python, sdk);
      log("python_evidence", { source, run_id: run.id, attempt: job.run_attempt, job: job.id,
        environment: key, artifact: found[0].id, digest: found[0].digest });
    }
    const { data: latest } = await actions.getWorkflowRun({ ...context.repo, run_id: run.id });
    if (latest.run_attempt !== run.run_attempt || latest.conclusion !== "success")
      return fallback("superseded main run");
    requireMainPush({ repository: context.repo, upstream: latest, source });
    if (latest.id !== run.id || latest.workflow_id !== run.workflow_id) throw Error("main run changed");
    return results;
  } catch (error) {
    if (unavailable(error)) return fallback("Actions history unavailable");
    throw error;
  }
}

// This is the current reservation policy. Historical publication discovery
// continues to use the successful final publisher from its own workflow.
async function verifyRelease({ github, context, jobs, python }) {
  const prefix = "Verify changed Python prerelease / ";
  const success = name => {
    if (!oneSuccess(jobs,prefix+name)) throw Error("Python execution is missing or failed: "+name);
    return jobs.find(job=>job.name===prefix+name).run_attempt;
  };
  const decision = success("Resolve Python release source");
  const build = success("Build stamped Python distributions");
  const producer = success("Verify Python release artifacts");
  if (decision!==Number(python.decision_attempt) || build!==Number(python.package_attempt) ||
      producer!==Number(python.producer_attempt) || build<decision || producer<build ||
      !/^[0-9a-f]{64}$/.test(python.pair) || !positive(Number(python.package_id)))
    throw Error("Python package or producer attempt is stale");
  const artifacts = await files(github,context,context.runId);
  function current(name) {
    const matching = artifacts.filter(item=>item.name===name);
    const artifact = matching[0];
    if (matching.length!==1 || artifact.expired || artifact.workflow_run?.id!==context.runId)
      throw Error("missing or ambiguous Python distribution artifact " + name);
    return artifact;
  }
  for (const [version,sdk] of environments) {
    const attempt = success("Verify stamped Python "+version+" ("+sdk+")");
    if (attempt<build || attempt>producer) throw Error("stamped Python case is stale");
    current(["python-install",python.package_id,python.pair,version,sdk,attempt].join("-"));
  }
  for (const [type,attempt,id,hash] of [
    ["package",build,python.package_id,python.package_hash],
    ["release",producer,python.artifact_id,python.artifact_hash],
  ]) {
    const name = "python-"+type+"-";
    const pattern = new RegExp("^"+name+"([1-9][0-9]*)$");
    if (artifacts.some(a=>Number(pattern.exec(a.name)?.[1] || 0)>attempt))
      throw Error("newer Python artifact supersedes the verified distribution");
    const artifact = current(name+attempt);
    if (artifact.id!==Number(id) || !/^sha256:[a-f0-9]{64}$/.test(hash) || artifact.digest!==hash)
      throw Error("Python distribution artifact identity differs");
  }
}

module.exports = { lookup, environments, verifyRelease };
