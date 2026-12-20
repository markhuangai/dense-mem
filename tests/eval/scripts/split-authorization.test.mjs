import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import dispatch from "../../../.github/scripts/evaluation-dispatch.cjs";
import { sha256, splitManifest } from "../../../.github/scripts/evaluation-policy.mjs";
import { seedRepository } from "../../../.github/scripts/evaluation-seeds.mjs";
import { readWorkflow, runStep } from "../../uat/workflow_helpers.mjs";
import { currentRerankJobs } from "./rerank-job.mjs";
import { main, requireCurrentSplitSource } from "./workflow.mjs";

const repository = "markhuangai/dense-mem";
const head = "b".repeat(40);
const base = "c".repeat(40);
const image = `ghcr.io/${repository}-preview:test-42@sha256:${"a".repeat(64)}`;
const pull = { number: 42, state: "open", draft: false, user: { login: "owner" },
  base: { ref: "main", sha: base, repo: { full_name: repository } },
  head: { ref: "feature", sha: head, repo: { full_name: repository } } };

test("standalone evaluation pins any supported image without consulting PR validation", async t => {
  const context = { repo: { owner: "markhuangai", repo: "dense-mem" }, eventName: "workflow_dispatch",
    ref: "refs/heads/feature", sha: head, runAttempt: 1, actor: "owner" };
  const manual = await readWorkflow("run-evaluation.yml");
  const request = manual.jobs.authorize.steps.find(step => step.id === "request");
  const execute = new (Object.getPrototypeOf(async () => {}).constructor)("github", "context", "core", "require", "process", request.with.script);
  const run = async (tag, source = context, pulls = [pull]) => {
    const github = { paginate: (fn, args) => fn(args), rest: {
      pulls: { list: args => {
        assert.equal(args.head, "markhuangai:feature");
        assert.equal(args.base, "main");
        return pulls;
      } },
      repos: { getCollaboratorPermissionLevel: () => ({ data: { permission: "admin" } }),
        listCommitStatusesForRef: () => assert.fail("Unexpected PR validation lookup") },
    } };
    const outputs = {};
    await execute(github, source, { setOutput: (key, value) => { outputs[key] = value; } }, () => dispatch,
      { env: { TRIGGERING_ACTOR: "owner", INPUT_MODE: "live", INPUT_IMAGE: tag } });
    return outputs;
  };
  const accepted = await run("test-42");
  assert.deepEqual(accepted, { pr_number: "42", benchmark_base: base, source_revision: head, image: image.split("@")[0] });
  for (const pulls of [[], [pull,pull], [{...pull, draft:true}], [{...pull, user:{login:"other"}}],
    [{...pull, head:{...pull.head, sha:base}}], [{...pull, head:{...pull.head, repo:{full_name:"other/fork"}}}]])
    await assert.rejects(run("v2.9.7", context, pulls), /own open/);
  for (const inputs of [{recall_trial:""}, {recall_trial:"rerank"}, {end_campaign:"true"}, {evaluation_phase:"retrieval"}])
    await assert.rejects(run("test-42", {...context, payload:{inputs}}), /retired/);
  await assert.rejects(run("ghcr.io/other/image:v1"), /outside/);
  assert.equal(manual.jobs.authorize.permissions.statuses, undefined);
  assert.equal(manual.jobs.evaluation.with.eligibility_gate, undefined);
  assert.equal(manual.jobs.authorize.outputs.evaluation_policy, "${{ steps.image.outputs.evaluation_policy }}");
  assert.equal(manual.jobs.evaluation.with.image, "${{ needs.authorize.outputs.image }}");
  const step = runStep(manual.jobs.authorize, "docker pull");
  const policy = /^node --input-type=module <<'NODE'\n([\s\S]*?)^NODE$/m.exec(step.run)?.[1];
  assert.ok(policy);
  const dir = mkdtempSync(join(tmpdir(), "eval-dispatch-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const env = { RUNNER_TEMP: dir, GITHUB_REPOSITORY: repository, GITHUB_SHA: head,
    GITHUB_OUTPUT: join(dir, "output"), GITHUB_STEP_SUMMARY: join(dir, "summary") };
  const canonical = `ghcr.io/${repository}-preview@${image.split("@")[1]}`;
  const release = `ghcr.io/${repository}@${image.split("@")[1]}`;
  const resolve = (pin, { mode = "live", workers = "", number = "42", revision = head, digests = [canonical], labels = {} } = {}) => {
    const metadata = { Os: "linux", Architecture: "amd64", RepoDigests: digests, Config: { Labels: {
      "org.opencontainers.image.variant": "production", "org.opencontainers.image.source": `https://github.com/${repository}`,
      "org.opencontainers.image.revision": revision, "io.dense-mem.preview.pr": number,
      "io.dense-mem.preview.head": revision, "io.dense-mem.preview.main": base, ...labels,
    } } };
    writeFileSync(join(dir, "evaluation-image.json"), JSON.stringify([metadata]));
    writeFileSync(env.GITHUB_OUTPUT, "");
    const result = spawnSync(process.execPath, ["--input-type=module"], {
      input: policy, encoding: "utf8", cwd: new URL("../../../", import.meta.url),
      env: { ...env, INPUT_MODE: mode, INPUT_ANSWER_WORKERS: workers, PR_NUMBER: pin.pr_number, BASE_SHA: pin.benchmark_base, REQUESTED_IMAGE: pin.image },
    });
    assert.ifError(result.error);
    return { ...result, output: Object.fromEntries(readFileSync(env.GITHUB_OUTPUT, "utf8").trim().split("\n").filter(Boolean).map(line => line.split("="))) };
  };
  const split = resolve(accepted);
  assert.equal(split.status, 0, split.stderr);
  assert.deepEqual(split.output, {image, evaluation_policy:"rerank", answer_workers:"6", image_revision:head});
  for (const tag of [image, canonical]) assert.deepEqual(resolve(await run(tag)).output, split.output);
  const moved = canonical.replace(/a{64}$/, "d".repeat(64));
  assert.notEqual(resolve(accepted, {digests:[moved]}).output.image, split.output.image);
  assert.equal(split.output.image, image);
  for (const ref of [context.ref, "refs/heads/main"]) {
    const source = {...context,ref};
    for (const tag of ["v2.9.7", "v2.9.7-rc.7", release, "test-43"]) {
      const preview = tag === "test-43";
      const target = preview ? canonical : release;
      const result = resolve(await run(tag,source), {number:"43", revision:base, digests:[target]});
      assert.equal(result.status, 0, result.stderr);
      assert.deepEqual(result.output,{image:target, evaluation_policy:"", answer_workers:"4",image_revision:base});
    }
  }
  assert.equal(resolve(await run("test-42", {...context,ref:"refs/heads/main"})).output.image,canonical);
  assert.equal(resolve(accepted, {mode:"fixtures"}).output.image,canonical);
  for (const result of [resolve(await run(image), {digests:[moved]}), resolve(accepted,{digests:[]}),
    resolve(accepted,{digests:[canonical,moved]}), resolve(accepted,{workers:"4"}), resolve(accepted,{number:"43"}),
    resolve(accepted,{labels:{"io.dense-mem.preview.main":head}}), resolve(accepted,{labels:{"io.dense-mem.preview.head":base}})]) {
    assert.equal(result.status, 1);
    assert.deepEqual(result.output,{});
  }

  await t.test("the pinned preview drives the independent matrix", async () => {
    const { datasets } = JSON.parse(readFileSync(new URL("../datasets.json", import.meta.url)));
    writeFileSync(env.GITHUB_OUTPUT, "");
    await main("matrix", { ...env, GITHUB_ACTIONS: "true", RUNNER_ENVIRONMENT: "github-hosted", GITHUB_RUN_ID: "43",
      GITHUB_RUN_ATTEMPT: "1", GITHUB_EVENT_NAME: context.eventName, GITHUB_REF: context.ref, GITHUB_WORKFLOW_SHA: context.sha,
      GITHUB_WORKFLOW_REF: `${repository}/.github/workflows/run-evaluation.yml@${context.ref}`,
      EVAL_MODE: "live", EVAL_PHASE: "answers", EVAL_RECALL_TRIAL: "rerank", EVAL_ANSWER_WORKERS: "",
      EVAL_SOURCE_REPOSITORY: repository, EVAL_PR_NUMBER: accepted.pr_number, EVAL_BASE_REVISION: accepted.benchmark_base,
      EVAL_SOURCE_REVISION: accepted.source_revision, EVAL_SEED_VERSION: "20261217T022244000Z-v2.9.6",
      EVAL_IMAGE: split.output.image, EVAL_IMAGE_REVISION: split.output.image_revision });
    const matrix = /^matrix=(.*)$/m.exec(readFileSync(env.GITHUB_OUTPUT, "utf8"))?.[1];
    assert.deepEqual(JSON.parse(matrix).include, splitManifest(datasets, "rerank").cells);
  });
});

test("split cell authorization precedes credential handoff and rejects a changed PR before scoring", async t => {
  const job = (await readWorkflow("evaluation.yml")).jobs.datasets;
  const gate = runStep(job, "workflow.mjs authorize-cell");
  const score = runStep(job, "workflow.mjs run");
  assert.equal(gate.if, "inputs.evaluation_policy == 'rerank'");
  assert.equal(job.steps.indexOf(gate) + 1, job.steps.indexOf(score));
  for (const suffix of ["DECISION_API_KEY", "API_KEY", "EMBED_API_KEY", "TEAM_API_KEY", "DATABASE_PASSWORD", "VERIFIER_URL", "EMBED_URL"]) {
    const key = "DENSE_MEM_EVAL_" + suffix;
    assert.equal(job.env[key], undefined);
    assert.deepEqual(job.steps.filter(step => step.env?.[key]), [score]);
  }

  const { datasets } = JSON.parse(readFileSync(new URL("../datasets.json", import.meta.url)));
  const wire = JSON.stringify(splitManifest(datasets, "rerank"));
  const pins = Object.fromEntries(datasets.map(({ id }) => [id, { image: `${seedRepository}@sha256:${"d".repeat(64)}`,
    canonical_sha256: "1".repeat(64), mapping_sha256: "2".repeat(64) }]));
  const env = { GITHUB_ACTIONS: "true", RUNNER_ENVIRONMENT: "github-hosted", GITHUB_RUN_ID: "43", GITHUB_RUN_ATTEMPT: "1",
    GITHUB_ACTOR: "owner", GITHUB_TOKEN: "synthetic", GITHUB_REPOSITORY: repository, GITHUB_EVENT_NAME: "workflow_dispatch",
    GITHUB_REF: "refs/heads/feature", GITHUB_SHA: head, GITHUB_WORKFLOW_SHA: head,
    GITHUB_WORKFLOW_REF: `${repository}/.github/workflows/run-evaluation.yml@refs/heads/feature`,
    EVAL_MODE: "live", EVAL_PHASE: "answers", EVAL_RECALL_TRIAL: "rerank", EVAL_SOURCE_REPOSITORY: repository,
    EVAL_PR_NUMBER: "42", EVAL_IMAGE_REVISION: head, EVAL_IMAGE: image, EVAL_SOURCE_REVISION: head, EVAL_BASE_REVISION: base,
    EVAL_SEED_VERSION: "20261217T022244000Z-v2.9.6", EVAL_ANSWER_WORKERS: "6", EVAL_DATASET: "hotpotqa", EVAL_READER_POLICY: "single",
    EVAL_TRIAL_MANIFEST: wire, EVAL_MANIFEST_SHA256: sha256(wire), EVAL_PINNED_SEEDS: JSON.stringify(pins), EVAL_SEED_IMAGE: pins.hotpotqa.image };
  assert.match(score.if, /steps\.current_cell\.outcome == 'success'/);
  assert.match(score.env.DENSE_MEM_EVAL_DECISION_API_KEY, /steps\.current_cell\.outcome == 'success'/);
  const dir = mkdtempSync(join(tmpdir(), "rerank-cell-"));
  t.after(() => rmSync(dir, { force: true, recursive: true }));
  Object.assign(env, { GITHUB_JOB: "datasets", RUNNER_NAME: "native", GITHUB_TRIGGERING_ACTOR: "second",
    GITHUB_ENV: join(dir,"action.env"), EVAL_TRIAL_STRATEGY: "decision_hop" });
  let current = pull, queued = true;
  t.mock.method(globalThis, "fetch", async url => {
    if (url.includes("/permission")) return Response.json({ permission: "admin" });
    assert.ok(!url.includes("/status?"));
    if (url.includes("/attempts/")) return Response.json({ total_count: 1, jobs: [hostedJob("hotpotqa","single",12)] });
    if (url.endsWith("/actions/runs/43")) return Response.json(queued ? {...hostedRun(),status:"queued",conclusion:null} : hostedRun());
    if (url.endsWith("/pulls/42")) return Response.json(current);
    const isMain = url.endsWith("/main");
    return Response.json({ ref: isMain ? "refs/heads/main" : env.GITHUB_REF, object: { sha: isMain ? base : head } });
  });
  for (const workers of ["", "4", "10"]) {
    await assert.rejects(main("authorize-cell", { ...env, EVAL_ANSWER_WORKERS: workers }), /six workers/);
  }
  await main("authorize-cell", env);
  const binding = JSON.parse(readFileSync(env.GITHUB_ENV,"utf8").split("=")[1]);
  assert.equal(binding.job_id, "12");
  queued = false;
  await requireCurrentSplitSource({ ...env, EVAL_RERANK_JOB_BINDING: JSON.stringify(binding) });
  await assert.rejects(requireCurrentSplitSource({ ...env, EVAL_RERANK_JOB_BINDING: JSON.stringify({...binding, job_id:"13"}) }), /binding changed/);
  const sentinel = "private-diagnostic-canary";
  const transport = `globalThis.fetch = async url => {
    if (process.env.TEST_LOOKUP_FAILURE) throw new Error("https://private.invalid/" + process.env.GITHUB_TOKEN);
    if (url.includes("/permission")) return Response.json({permission:"admin"});
    if (url.includes("/attempts/")) return Response.json({total_count:1,jobs:[${JSON.stringify(hostedJob("hotpotqa","single",12))}]});
    if (url.endsWith("/actions/runs/43")) return Response.json(${JSON.stringify(hostedRun())});
    if (url.endsWith("/pulls/42")) return Response.json(${JSON.stringify(pull)});
    const main = url.endsWith("/main");
    return Response.json({ref:main?"refs/heads/main":process.env.GITHUB_REF,object:{sha:main?process.env.EVAL_BASE_REVISION:process.env.GITHUB_SHA}});
  };`;
  const cli = (mode, extra) => spawnSync(process.execPath, ["--import", "data:text/javascript," + encodeURIComponent(transport),
    "tests/eval/scripts/workflow.mjs", mode], { encoding:"utf8", env:{ ...env, RUNNER_TEMP:dir, PATH:dir, GITHUB_TOKEN:sentinel, ...extra } });
  const ok = cli("authorize-cell",{});
  assert.equal(ok.status,0,ok.stderr);
  const bound = {EVAL_RERANK_JOB_BINDING:JSON.stringify(binding)};
  const configured = {...bound, DENSE_MEM_EVAL_DECISION_API_KEY:"separate-"+sentinel,
    DENSE_MEM_EVAL_MODEL:"dense-mem-testing", DENSE_MEM_EVAL_CONTEXT_WINDOW_TOKENS:"500000",
    DENSE_MEM_EVAL_VERIFIER_URL:"https://private.invalid/v1", DENSE_MEM_EVAL_EMBED_URL:"https://api.openai.com/v1",
    DENSE_MEM_EVAL_EMBED_API_KEY:"embedding-"+sentinel, DENSE_MEM_EVAL_API_KEY:"api-"+sentinel,
    DENSE_MEM_EVAL_TEAM_API_KEY:"team-"+sentinel, DENSE_MEM_EVAL_DATABASE_PASSWORD:"database-"+sentinel,
    WORKFLOW_EMBEDDING_MODEL:"text-embedding-3-small",WORKFLOW_EMBEDDING_DIMENSIONS:"1536",
    EVAL_MODEL_DEADLINE_EPOCH:String(Math.floor(Date.now()/1000)+120)};
  const failure = (reason, extra, mode = "run") => {
    const result = cli(mode,extra);
    assert.equal(result.status,1);
    const event = JSON.parse(result.stderr);
    assert.equal(event.event,"evaluation_failed");
    assert.equal(event.level,"ERROR");
    assert.equal(event.reason,reason);
    assert.equal(event.stage,mode);
    assert.equal(event.dataset,"hotpotqa");
    assert.equal(event.reader,"single");
    assert.equal(event.run_id,"43");
    if (mode === "run") assert.equal(event.job_id,"12");
    assert.ok(event.elapsed_ms >= 0);
    for (const value of [sentinel,Buffer.from(sentinel).toString("base64"),"private.invalid",dir,"Error:","sha256:"])
      assert.ok(!result.stderr.includes(value));
  };
  failure("github_lookup",{TEST_LOOKUP_FAILURE:"1"},"authorize-cell");
  failure("credential_admission",bound);
  failure("credential_admission",{...configured,DENSE_MEM_EVAL_DECISION_API_KEY:""});
  failure("configuration",{...bound,DENSE_MEM_EVAL_DECISION_API_KEY:sentinel+"-other"});
  failure("image_pull",configured);
  failure("image_pull",{...configured,DENSE_MEM_EVAL_DECISION_API_KEY:configured.DENSE_MEM_EVAL_EMBED_API_KEY});
  writeFileSync(join(dir,"docker"),'#!/bin/sh\n[ "$1" = pull ]\n',{mode:0o700});
  const blocked = join(dir,"blocked");
  writeFileSync(blocked,sentinel);
  failure("workspace",{...configured,RUNNER_TEMP:blocked});
  failure("deadline",{...configured,EVAL_MODEL_DEADLINE_EPOCH:"0"});
  for (const [file,reason] of [["manifest.json","manifest_write"],["runtime.json","state_write"]]) {
    const root = mkdtempSync(join(dir,"write-"));
    mkdirSync(join(root,"dense-mem-eval-43-hotpotqa-off-single",file),{recursive:true});
    failure(reason,{...configured,RUNNER_TEMP:root});
  }
  failure("protected_failure",{...configured,EVAL_PINNED_SEEDS:sentinel});
  current = { ...pull, state: "closed" };
  await assert.rejects(main("authorize-cell", env), /no longer authorized/);
  await assert.rejects(main("authorize-cell", { ...env, GITHUB_RUN_ATTEMPT: "2" }), /fresh/);
});

function hostedRun() {
  return { id: 43, run_attempt: 1, event: "workflow_dispatch", head_sha: head, head_branch: "feature",
    path: ".github/workflows/run-evaluation.yml", status: "in_progress", repository: { full_name: repository },
    head_repository: { full_name: repository }, actor: { login: "owner" }, triggering_actor: { login: "second" } };
}

function hostedJob(dataset, reader, id) {
  return { id, run_id: 43, head_sha: head, run_attempt: 1, name: "Public RAG evaluation / Evaluate " + dataset + " ontology off " + reader,
    status: "in_progress", labels: ["ubuntu-latest"], runner_id: 54, runner_name: "native" };
}

test("native job identities cannot be copied across queue, attempts or workflows", async () => {
  const cell = { dataset: "musique", reader_policy: "single" }, run = hostedRun(), job = hostedJob(cell.dataset, cell.reader_policy,88);
  const env = { GITHUB_RUN_ID: "43", GITHUB_SHA: head, GITHUB_WORKFLOW_SHA: head, EVAL_SOURCE_REVISION: head, GITHUB_REF: "refs/heads/feature",
    GITHUB_WORKFLOW_REF: repository+"/.github/workflows/run-evaluation.yml@refs/heads/feature", GITHUB_RUN_ATTEMPT: "1", GITHUB_JOB: "datasets",
    GITHUB_ACTIONS: "true", RUNNER_ENVIRONMENT: "github-hosted", RUNNER_NAME: "native", GITHUB_ACTOR: "owner", GITHUB_TRIGGERING_ACTOR: "second" };
  const bind = (run,rows,extra={},scoring=true) => currentRerankJobs({ ...env, ...extra },
    async k => k.includes("/attempts/") ? { total_count: rows.length, jobs: rows } : run, [cell], scoring);
  const binding = (await bind(run,[job]))["musique/single"];
  assert.deepEqual(binding, { version: 4, workflow_run_id: "43", job_id: "88", run_attempt: 1, workflow_sha: head, head_ref: env.GITHUB_REF });
  const queued = {...run, status:"queued", conclusion:null};
  const waiting = {...hostedJob("popqa","multi_turn",89), status:"queued", runner_id:null};
  assert.deepEqual((await bind(queued,[job,waiting]))["musique/single"], binding);
  for (const bad of [{...queued,conclusion:undefined},{...queued,conclusion:"cancelled"},{...run,status:"completed"},{...run,status:"waiting"}])
    await assert.rejects(bind(bad,[job]));
  await assert.rejects(bind(queued,[{...job,status:"completed"}],{},false));
  await assert.rejects(bind(queued,[{...job,runner_name:"wrong"}]));
  await assert.rejects(bind(queued,[{...job,status:"queued"}]));
  for (const diff of [{id:44}, {run_attempt:2}, {head_branch:"other"}, {head_sha:"a".repeat(40)}, {head_repository:{full_name:"fork/x"}},
    {actor:{login:"other"}}, {triggering_actor:{login:"other"}}, {event:"push"}, {path:"other.yml"}])
      await assert.rejects(bind({...run,...diff},[job]));
  for (const diff of [{run_id:42}, {run_attempt:2}, {runner_id:null}, {runner_name:"other"}, {name:"Unknown"}, {status:"queued"}, {labels:["self-hosted","ubuntu-latest"]}])
    await assert.rejects(bind(run,[{...job,...diff}]));
  for (const diff of [{GITHUB_JOB:"aggregate"}, {GITHUB_RUN_ATTEMPT:"2"}, {RUNNER_NAME:""}, {RUNNER_ENVIRONMENT:"self-hosted"}])
    await assert.rejects(bind(run,[job],diff));
  await assert.rejects(bind(run,[job,{...job,id:89}]));
  await assert.rejects(bind(run,[job,{...job,id:89,name:"decoy"}]), /unique active job/);
  assert.equal((await bind(run,[{...job,status:"completed"}],{},false))["musique/single"].job_id, "88");
  await assert.rejects(bind(run,[{...job,status:"completed"},{...hostedJob("bad","single",99),status:"completed"}],{},false));
});
