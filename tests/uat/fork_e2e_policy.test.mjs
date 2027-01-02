import assert from "node:assert/strict";
import { access, mkdtemp, readFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { spawnSync } from "node:child_process";
import { test } from "node:test";
import policy from "../../.github/scripts/fork-e2e-policy.cjs";
import { actionSteps, readWorkflow, runStep, workflowJob } from "./workflow_helpers.mjs";

const registry = JSON.parse(await readFile(new URL("../../scripts/e2e-scenarios.json", import.meta.url), "utf8"));
const scenarios = registry.scenarios.map((entry) => entry.name);
const approved = { version: 1, pr_number: 42, source_sha: "a".repeat(40), source_repository: "contributor/dense-mem",
  image: `ghcr.io/markhuangai/dense-mem-preview:test-42@sha256:${"b".repeat(64)}`, trusted_revision: "c".repeat(40),
  run_id: "100", run_attempt: "2", approved_at: "2026-10-01T00:00:00Z" };
const run = { id: 200, run_attempt: 1, repository: { full_name: approved.source_repository }, head_sha: approved.source_sha,
  event: "workflow_dispatch", path: policy.REQUEST_WORKFLOW, status: "completed", conclusion: "success",
  run_started_at: "2026-10-01T00:01:00Z", referenced_workflows: [{ path: `${policy.SIGNER_WORKFLOW}@${approved.trusted_revision}`, sha: approved.trusted_revision }] };
const successfulJobs = names => names.map((name) => ({ name: `Contributor E2E / ${name}`, conclusion: "success",
  steps: name.startsWith("Fork PostgreSQL ") ? [{name:"Run real PostgreSQL precheck shard and cleanup",conclusion:"success"}] : name.startsWith("Fork scenario ") ? ["Run scenario", "Stop scenario stack"].map((name) => ({ name, conclusion: "success" })) : [] }));

const jobs = successfulJobs(policy.requiredForkJobs(scenarios));

test("fork receipt accepts the full job name declared by the reusable workflow", async () => {
  const workflow = await readFile(new URL("../../.github/workflows/production-e2e-scenario.yml", import.meta.url), "utf8");
  const caller = await readFile(new URL("../../.github/workflows/fork-e2e.yml", import.meta.url), "utf8");
  const fullName = workflow.match(/inputs\.scenario == 'full' && '([^']+)'/)[1];
  const prefix = caller.match(/receipt_job_prefix: "([^"]+)"/)[1];
  const declared = `${prefix}${fullName}`;
  assert.ok(policy.requiredForkJobs(["full"]).includes(declared));
  const completed = jobs.filter(job=>!job.name.includes("Fork scenario "));
  completed.push({ name: `Contributor E2E / ${declared}`, conclusion: "success", steps: ["Run scenario", "Stop scenario stack"].map((name) => ({ name, conclusion: "success" })) });
  policy.requireCompleteForkJobs(completed, ["full"]);
  assert.throws(() => policy.requireCompleteForkJobs(completed.map((job) => job.name.endsWith(declared) ? { ...job, name: "Fork scenario dreaming_telemetry_portal" } : job), ["full"]), /required fork job/);
});

test("fork prechecks overlay the approved harness before bootstrap or controller execution", async () => {
  const workflow = await readWorkflow("fork-e2e.yml");
  function assertTrustedPreparation(job) {
    const [source, harness] = actionSteps(job, "actions/checkout");
    assert.deepEqual(source.with, {
      repository: "${{ needs.authorize.outputs.source_repository }}",
      ref: "${{ inputs.source_sha }}",
      "persist-credentials": false,
    });
    assert.deepEqual(harness.with, {
      repository: "markhuangai/dense-mem",
      ref: "${{ inputs.trusted_revision }}",
      "persist-credentials": false,
      path: ".ci-harness",
    });
    const prepare = runStep(job, "node .ci-harness/.github/scripts/fork-e2e-workspace.cjs");
    const bootstrap = runStep(job, "bash scripts/e2e-ci-bootstrap.sh");
    const controller = runStep(job, "scripts/e2e-host-controller.sh");
    const order = [source, harness, prepare, bootstrap, controller].map((step) => job.steps.indexOf(step));
    assert.deepEqual(order, order.toSorted((left, right) => left - right));
  }
  for (const id of ["rootless", "database"]) {
    const job = workflowJob(workflow, id);
    assertTrustedPreparation(job);
    const invalid = structuredClone(job);
    const bootstrap = runStep(invalid, "bash scripts/e2e-ci-bootstrap.sh");
    invalid.steps.splice(invalid.steps.indexOf(bootstrap), 1);
    invalid.steps.unshift(bootstrap);
    assert.throws(() => assertTrustedPreparation(invalid));
    assert.deepEqual(job.permissions ?? workflow.permissions, { actions: "read", contents: "read", packages: "read" });
  }
  assert.deepEqual(workflowJob(workflow, "sign").permissions, {
    actions: "read", contents: "read", "id-token": "write", attestations: "write", "artifact-metadata": "write",
  });
});

test("fork receipt binds approved source, image, preview attempt, workflow revision, run, and complete results", () => {
  policy.requireForkRun(run, approved);
  policy.requireCompleteForkJobs(jobs, scenarios);
  const receipt = policy.successReceipt(approved, run, scenarios);
  assert.equal(receipt.source_sha, approved.source_sha);
  assert.equal(receipt.image, approved.image);
  assert.equal(receipt.preview_run_attempt, "2");
  assert.equal(receipt.fork_run_id, "200");
  assert.equal(receipt.trusted_revision, approved.trusted_revision);
  assert.equal(receipt.version,2);
  assert.match(receipt.postgres_plan,/^[0-9a-f]{64}$/);
  assert.equal(receipt.postgres_prechecks.length,jobs.filter(j=>j.name.includes("Fork PostgreSQL")).length);
  assert.throws(()=>policy.requireCompleteForkJobs([...jobs,{name:"Fork PostgreSQL precheck shard 999",conclusion:"success"}],scenarios));
  assert.throws(()=>policy.requireCompleteForkJobs(jobs.map(j=>j.name.includes("Fork PostgreSQL")?{...j,steps:[]}:j),scenarios));
  assert.equal(receipt.scenarios.length, scenarios.length);
  assert.ok(receipt.scenarios.every((entry) => entry.result === "success" && entry.cleanup === "success"));
});

test("a fake green fork workflow, wrong source, stale attempt, and changed signer revision fail closed", () => {
  for (const changes of [{ referenced_workflows: [] }, { head_sha: "d".repeat(40) }, { conclusion: "failure" },
    { repository: { full_name: "attacker/dense-mem" } }, { event: "push" }, { path: ".github/workflows/fake-green.yml" },
    { run_started_at: "2026-09-30T23:59:59Z" }, { run_attempt: 0 },
    { referenced_workflows: [{ path: `${policy.SIGNER_WORKFLOW}@main`, sha: "d".repeat(40) }] }]) {
    assert.throws(() => policy.requireForkRun({ ...run, ...changes }, approved));
  }
});

test("every scenario, PostgreSQL shard, rootless precheck, and signer job is mandatory", () => {
  for (let index = 0; index < jobs.length; index += 1) {
    assert.throws(() => policy.requireCompleteForkJobs(jobs.filter((_, value) => value !== index), scenarios), /required fork job/);
    for (const conclusion of ["failure", "skipped", "cancelled", null]) {
      assert.throws(() => policy.requireCompleteForkJobs(jobs.map((job, value) => value === index ? { ...job, conclusion } : job), scenarios));
    }
  }
  assert.throws(() => policy.requireCompleteForkJobs([...jobs, jobs[0]], scenarios), /ambiguous/);
  const seventh = jobs.find((job) => job.name.endsWith("Fork PostgreSQL precheck shard 6"));
  assert(seventh);
  assert.throws(() => policy.requireCompleteForkJobs([...jobs, seventh], scenarios), /ambiguous/);
  const legacyReceipt = policy.successReceipt(approved, run, scenarios);
  legacyReceipt.postgres_prechecks.pop();
  assert.notEqual(policy.receiptBytes(legacyReceipt), policy.receiptBytes(policy.successReceipt(approved, run, scenarios)));
  assert.notEqual(policy.receiptBytes(policy.successReceipt(approved, run, scenarios.slice(1))), policy.receiptBytes(policy.successReceipt(approved, run, scenarios)));
  assert.throws(() => policy.successReceipt(approved, run, [...scenarios.slice(1), scenarios[1]]), /unique trusted scenario names/);
});

test("attestation verification constrains signer, source, repository, and hosted runner identity", () => {
  const args = policy.attestationArguments("receipt.json", "bundles.jsonl", approved);
  assert.equal(args[args.indexOf("--signer-workflow") + 1], policy.SIGNER_WORKFLOW);
  assert.equal(args[args.indexOf("--signer-digest") + 1], approved.trusted_revision);
  assert.equal(args[args.indexOf("--source-digest") + 1], approved.source_sha);
  assert.equal(args[args.indexOf("--repo") + 1], approved.source_repository);
  assert.ok(args.includes("--deny-self-hosted-runners"));
});

test("scenario cleanup must pass before signing and upstream acceptance, even when the job is green", () => {
  for (const name of ["Run scenario", "Stop scenario stack"]) {
    for (const conclusion of ["skipped", "failure", "cancelled", null]) {
      const adverse = jobs.map((job) => ({ ...job, steps: job.steps.map((step) => step.name === name ? { ...step, conclusion } : step) }));
      assert.throws(() => policy.requireCompleteForkJobs(adverse, scenarios, { includeSigner: false }), /execution or cleanup/);
      assert.throws(() => policy.requireCompleteForkJobs(adverse, scenarios), /execution or cleanup/);
    }
    const absent = jobs.map((job) => ({ ...job, steps: job.steps.filter((step) => step.name !== name) }));
    assert.throws(() => policy.requireCompleteForkJobs(absent, scenarios), /execution or cleanup/);
  }
  policy.requireCompleteForkJobs(jobs.filter((job) => !job.name.endsWith("Sign fork E2E receipt")), scenarios, { includeSigner: false });
});

test("missing contributor credentials or account configuration cannot prepare fork E2E", async (t) => {
  for (const missing of ["CLOUDFLARE_API_TOKEN", "CLOUDFLARE_ACCOUNT_ID"]) {
    const directory = await mkdtemp(join(tmpdir(), "dense-mem-fork-credentials-"));
    t.after(() => rm(directory, { recursive: true, force: true }));
    const env = { ...process.env, RUNNER_TEMP: directory, GITHUB_ENV: join(directory, "github-env"),
      DOCKER_HOST: "unix:///tmp/docker.sock", CLOUDFLARE_ACCOUNT_ID: "a".repeat(32), CLOUDFLARE_API_TOKEN: "contributor-fixture-token" };
    delete env[missing];
    const result = spawnSync("bash", [new URL("../../scripts/e2e-ci-bootstrap.sh", import.meta.url).pathname], { env, encoding: "utf8", timeout: 10000 });
    assert.ifError(result.error);
    assert.notEqual(result.status, 0);
    assert.match(result.stderr, /Cloudflare account, token, or rootless Docker socket is unavailable/);
    assert.doesNotMatch(result.stdout + result.stderr, /contributor-fixture-token/);
    await assert.rejects(access(join(directory, "dense-mem-ci/.env")), { code: "ENOENT" });
    await assert.rejects(access(join(directory, "github-env")), { code: "ENOENT" });
  }
});

test("the actual scenario workflow fails without a stack and gates cleanup before signing", async () => {
  const scenario = await readFile(new URL("../../.github/workflows/production-e2e-scenario.yml", import.meta.url), "utf8");
  const runSection = scenario.split("      - name: Run scenario\n")[1].split("      - name: Stop scenario stack\n")[0];
  const shell = runSection.split("        run: |\n")[1].split("\n").map((line) => line.startsWith("          ") ? line.slice(10) : line).join("\n");
  const result = spawnSync("bash", ["-c", shell], { env: { ...process.env, PROJECT: "", SCENARIO: "fixture" }, encoding: "utf8", timeout: 10000 });
  assert.ifError(result.error);
  assert.equal(result.status, 1);
  assert.match(result.stdout, /scenario setup did not produce a Compose project/);
  assert.match(scenario.split("      - name: Stop scenario stack\n")[1], /if: always\(\) && steps\.stack\.outputs\.project != ''/);
  const workflow = await readFile(new URL("../../.github/workflows/fork-e2e.yml", import.meta.url), "utf8");
  const signer = workflow.split("  sign:\n")[1];
  assert.match(signer, /needs: \[authorize, rootless, database, scenarios\]/);
  assert.match(signer, /needs\.rootless\.result == 'success' && needs\.database\.result == 'success' && needs\.scenarios\.result == 'success'/);
  assert.ok(signer.indexOf("policy.requireCompleteForkJobs(") < signer.indexOf("policy.successReceipt("));
});

test("approval requires a current open public fork with the exact PR head", () => {
  const pull = { state: "open", draft: false, base: { ref: "main", repo: { full_name: policy.UPSTREAM } },
    head: { sha: approved.source_sha, repo: { full_name: approved.source_repository, private: false } } };
  policy.requireForkPull(pull, approved.source_sha);
  for (const changes of [{ state: "closed" }, { draft: true }, { base: { ref: "release" } },
    { head: { sha: "d".repeat(40), repo: pull.head.repo } },
    { head: { ...pull.head, repo: { ...pull.head.repo, private: true } } }]) {
    assert.throws(() => policy.requireForkPull({ ...pull, ...changes }, approved.source_sha));
  }
});

test("the trusted registry can grow without changing receipt policy and every added job and cleanup remains required", () => {
  const extended = [...scenarios, "additional_approved_scenario"];
  const extendedJobs = policy.requiredForkJobs(extended).map((name) => ({ name, conclusion: "success",
    steps: name.startsWith("Fork PostgreSQL ") ? [{name:"Run real PostgreSQL precheck shard and cleanup",conclusion:"success"}] : name.startsWith("Fork scenario ") ? ["Run scenario", "Stop scenario stack"].map((name) => ({ name, conclusion: "success" })) : [] }));
  policy.requireCompleteForkJobs(extendedJobs, extended);
  const receipt = policy.successReceipt(approved, run, extended);
  assert.deepEqual(receipt.scenarios.map((entry) => entry.name), extended);
  assert.notEqual(policy.receiptBytes(receipt), policy.receiptBytes(policy.successReceipt(approved, run, scenarios)));
  const added = extendedJobs.find((job) => job.name === "Fork scenario additional_approved_scenario");
  assert.throws(() => policy.requireCompleteForkJobs(jobs, extended), /required fork job/);
  assert.throws(() => policy.requireCompleteForkJobs([...extendedJobs, added], extended), /ambiguous/);
  for (const conclusion of ["failure", "skipped", "cancelled", null]) {
    assert.throws(() => policy.requireCompleteForkJobs(extendedJobs.map((job) => job === added ? { ...job, conclusion } : job), extended));
    assert.throws(() => policy.requireCompleteForkJobs(extendedJobs.map((job) => job === added ? { ...job, steps: [{ name: "Run scenario", conclusion: "success" }, { name: "Stop scenario stack", conclusion }] } : job), extended));
  }
  assert.throws(() => policy.successReceipt(approved, run, []), /unique trusted scenario names/);
});

test('fork approval accepts the exact queued publisher path with completed producer attempts', async () => {
  const previewPolicy = await import('../../.github/scripts/image-release-policy.cjs');
  const pull = { number: 42, state: 'open', draft: false, base: { ref: 'main', repo: { full_name: 'markhuangai/dense-mem' } },
    head: { sha: approved.source_sha, repo: { full_name: approved.source_repository, private: false } } };
  const target = 'https://github.com/markhuangai/dense-mem/actions/runs/100';
  let publisherJobs = ['Publish trusted preview', 'Report preview attempt'].map(name => ({ name: 'Validate approved PR / ' + name,
    status: 'completed', conclusion: 'success', run_attempt: 2 }));
  const github = { rest: { pulls: { get: async () => ({ data: pull }) }, repos: { listCommitStatusesForRef: 'statuses' },
    actions: { getWorkflowRun: async () => ({ data: { id: 100, event: 'pull_request_target', path: '.github/workflows/pr-test-image.yml', run_attempt: 2, display_title: 'PR test image: PR #42' } }) },
    issues: { listComments: 'comments' } }, paginate: async endpoint => endpoint === 'statuses' ? [{ id: 1, context: 'PR test image policy', state: 'success',
      creator: { login: 'github-actions[bot]' }, description: 'Published test-42 (run 100, attempt 2).', target_url: target, created_at: approved.approved_at }] : endpoint === 'comments' ? [{
        user: { login: 'github-actions[bot]' }, body: previewPolicy.formatPreviewReceipt(approved, target),
      }] : publisherJobs };
  const result = await policy.approvedForkPreview({ github, pullNumber: 42, sourceSha: approved.source_sha, runId: 100, runAttempt: 2 });
  assert.equal(result.source_sha, approved.source_sha);
  publisherJobs.push({ ...publisherJobs[0], name: 'Publish trusted preview' });
  await assert.rejects(policy.approvedForkPreview({ github, pullNumber: 42, sourceSha: approved.source_sha, runId: 100, runAttempt: 2 }), /trusted preview job/);
});

test("only the matching pre-migration harness can issue a version one receipt",()=>{
  const trustedRevision="ce3dca8b7a7133fcea2a71ae857427be97c9dae9";
  const previous={...approved,trusted_revision:trustedRevision};
  const legacyRun={...run,referenced_workflows:[{...run.referenced_workflows[0],sha:trustedRevision}]};
  const receipt=policy.successReceipt(previous,legacyRun,scenarios);
  assert.equal(receipt.version,1);
  assert.deepEqual(receipt.postgres_prechecks,Array(7).fill("success"));
  const legacyNames = policy.requiredForkJobs(scenarios, trustedRevision);
  const legacy = successfulJobs(legacyNames);
  policy.requireCompleteForkJobs(legacy,scenarios,{trustedRevision});
  // The smaller inventory can fit the same seven shards as the old harness.
  // Check job completeness independently of the signed plan and revision.
  const current = policy.successReceipt(approved,run,scenarios);
  assert.equal(current.version,2);
  assert.match(current.postgres_plan,/^[a-f0-9]{64}$/);
  assert.equal(current.postgres_prechecks.length,jobs.filter(j=>j.name.includes("Fork PostgreSQL")).length);
  const incomplete = jobs.filter(j=>!j.name.endsWith("Fork PostgreSQL precheck shard 0"));
  assert.throws(()=>policy.requireCompleteForkJobs(incomplete,scenarios,{trustedRevision:approved.trusted_revision}));
  if (current.postgres_prechecks.length !== 7) {
    assert.throws(()=>policy.requireCompleteForkJobs(legacy,scenarios,{trustedRevision:approved.trusted_revision}));
  }
  assert.throws(()=>policy.successReceipt(approved,legacyRun,scenarios));
  assert.notEqual(policy.receiptBytes({...receipt,trusted_revision:approved.trusted_revision}),
    policy.receiptBytes(policy.successReceipt(approved,run,scenarios)));
});

test("fork job pagination rejects missing, conflicting, duplicated and foreign pages",async()=>{
  const list=jobs.map((job,i)=>({...job,id:i+1,run_id:run.id,run_attempt:1}));
  assert.ok(list.length>30);
  const read=modify=>policy.forkJobs(approved,run,async route=>{
    const page=Number(new URLSearchParams(route.split("?")[1]).get("page"));
    const result={total_count:list.length,jobs:list.slice((page-1)*30,page*30)};
    if(page===2) modify(result);
    return result;
  });
  assert.deepEqual(await read(()=>{}),list);
  for(const change of [p=>p.jobs.pop(),p=>p.total_count++,p=>p.jobs[0]=list[0],
      p=>p.jobs[0]={...list[30],run_id:0}]) await assert.rejects(read(change));
});

test("public fork job reads restart after a page-two 502 and bound retries", async () => {
  const list = jobs.map((job, i) => ({ ...job, id: i + 1, run_id: run.id, run_attempt: run.run_attempt }));
  const waits = [], pages = [];
  let failures = 1;
  const read = () => policy.forkJobs(approved, run, async route => {
    const page = Number(new URLSearchParams(route.split("?")[1]).get("page"));
    pages.push(page);
    if (page === 2 && failures-- > 0) throw Object.assign(new Error("page two"), { status: 502 });
    return { total_count: list.length, jobs: list.slice((page - 1) * 30, page * 30) };
  }, ms => waits.push(ms));
  assert.deepEqual(await read(), list);
  assert.deepEqual(pages.slice(0, 4), [1, 2, 1, 2]);
  failures = 3;
  await assert.rejects(read(), /page two/);
  assert.deepEqual(waits, [1000, 1000, 2000]);
});
