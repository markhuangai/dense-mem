// The native job proof mirrors internal/recall/contract/rerankwire.
// This module does not receive model credentials.
const digits = /^[1-9][0-9]*$/;
const revision = /^[0-9a-f]{40}$/;
const repository = "markhuangai/dense-mem";
const runPath = ".github/workflows/run-evaluation.yml";
const cellPrefix = "Public RAG evaluation / Evaluate ";

export const isProtectedTrial = value => value === "hop" || value === "rerank";

export async function currentRerankJobs(env, get, cells, scoring = false) {
  const id = env.GITHUB_RUN_ID, head = env.EVAL_SOURCE_REVISION, ref = env.GITHUB_REF;
  if (!digits.test(id || "") || env.GITHUB_RUN_ATTEMPT !== "1" ||
      env.GITHUB_ACTIONS !== "true" || env.RUNNER_ENVIRONMENT !== "github-hosted" ||
      !/^refs\/heads\/\S+$/.test(ref || "") || ref === "refs/heads/main" ||
      !revision.test(head || "") || head !== env.GITHUB_WORKFLOW_SHA || head !== env.GITHUB_SHA ||
      !env.GITHUB_ACTOR || !env.GITHUB_TRIGGERING_ACTOR ||
      env.GITHUB_WORKFLOW_REF !== repository + "/" + runPath + "@" + ref)
    throw new Error("Runner rerank workflow identity is invalid");
  // Trust metadata of the actual native run, not a supplied PR, job or runner ID.
  const run = await get("actions/runs/" + id);
  if (String(run?.id) !== id || run.run_attempt !== 1 || run.head_sha !== head ||
      "refs/heads/" + run.head_branch !== ref || run.event !== "workflow_dispatch" ||
      run.path !== runPath || run.status !== "in_progress" || run.repository?.full_name?.toLowerCase() !== repository ||
      run.head_repository?.full_name?.toLowerCase() !== repository || run.actor?.login?.toLowerCase() !== env.GITHUB_ACTOR.toLowerCase() ||
      run.triggering_actor?.login?.toLowerCase() !== env.GITHUB_TRIGGERING_ACTOR.toLowerCase())
    throw new Error("Runner rerank dispatch metadata differs from this workflow");
  const jobs = [];
  let total = null;
  for (let page = 1; ; page++) {
    const report = await get("actions/runs/" + id + "/attempts/1/jobs?per_page=100&page=" + page);
    if (!Number.isSafeInteger(report?.total_count) || report.total_count < 1 || report.total_count > 1000 ||
        (total !== null && report.total_count !== total) || !Array.isArray(report.jobs) || !report.jobs.length ||
        report.jobs.length > 100 || page > 10)
      throw new Error("Runner rerank job inventory is missing or ambiguous");
    total = report.total_count;
    jobs.push(...report.jobs);
    if (jobs.length >= total) break;
  }
  if (jobs.length !== total || jobs.some(job => !Number.isSafeInteger(job?.id) || job.id < 1 ||
      typeof job.name !== "string" || String(job.run_id) !== id || job.run_attempt !== 1 || job.head_sha !== head) ||
      new Set(jobs.map(job => job.id)).size !== total)
    throw new Error("Runner rerank job inventory differs from this attempt");
  const gates = (env.EVAL_HOP_GATE || "").split(":");
  if (gates.length !== 3 || !gates.every(value => digits.test(value)) || new Set(gates).size !== 3)
    throw new Error("Runner rerank status IDs are missing or duplicated");
  const [preview,e2e,ci] = gates;
  if (!scoring && jobs.filter(j => j.name.startsWith(cellPrefix)).length !== cells.length)
    throw new Error("Runner rerank attempt includes unexpected evaluation cells");
  const bindings = {};
  for (const { dataset, reader_policy: reader } of cells) {
    const matches = jobs.filter(j => j.name === cellPrefix + dataset + " ontology off " + reader);
    if (matches.length !== 1) throw new Error("Runner rerank cell is missing or duplicated");
    const [job] = matches;
    const native = Array.isArray(job.labels) && job.labels.includes("ubuntu-latest") &&
      !job.labels.some(label => String(label).toLowerCase() === "self-hosted");
    const key = dataset + "/" + reader;
    if (!native || (scoring && (env.GITHUB_JOB !== "datasets" || !env.RUNNER_NAME || job.status !== "in_progress" ||
        job.runner_name !== env.RUNNER_NAME || !Number.isSafeInteger(job.runner_id) || job.runner_id <= 0)) ||
        (!scoring && job.status !== "completed")) throw new Error("Runner rerank cell ownership is not verified");
    if (scoring && jobs.filter(j => j.status === "in_progress" && j.runner_name === env.RUNNER_NAME && j.runner_id === job.runner_id).length !== 1)
      throw new Error("Runner rerank runner is not bound to a unique active job");
    bindings[key] = {version:3, workflow_run_id:id, run_attempt:1, job_id:String(job.id), workflow_sha:head,
      head_ref:ref, preview_status_id:preview, production_e2e_status_id:e2e, repository_ci_status_id:ci};
  }
  return bindings;
}
