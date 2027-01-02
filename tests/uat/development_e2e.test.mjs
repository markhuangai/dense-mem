import assert from "node:assert/strict";
import { createServer } from "node:http";
import { execFileSync, spawnSync } from "node:child_process";
import { cp, mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import { join } from "node:path";
import scheduler from "../../scripts/postgres-shards.cjs";
import { test } from "node:test";
import { GitHubApi } from "../../.github/scripts/pr-image-cleanup.cjs";
import admin from "../../.github/scripts/dispatch-admin.cjs";
import policy from "../../.github/scripts/development-e2e-policy.cjs";
import { readRegistry } from "../../scripts/e2e-scenario-registry.mjs";
import { readWorkflow, workflowJob } from "./workflow_helpers.mjs";

const repository = "markhuangai/dense-mem";
const revision = "a".repeat(40);

async function apiFixture(handler, run) {
  const server = createServer((request, response) => {
    const body = handler(request);
    response.writeHead(200, { "Content-Type": "application/json" });
    response.end(JSON.stringify(body));
  });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  try {
    await run(new GitHubApi({ apiUrl: `http://127.0.0.1:${server.address().port}`, token: "fixture", repository }));
  } finally {
    server.closeAllConnections();
    await new Promise((resolve) => server.close(resolve));
  }
}

function request(api, overrides = {}) {
  return { api, repository, ref: "refs/heads/main", actor: "owner", triggeringActor: "owner", sourceRef: "issue/development", runId: 42, runAttempt: 1, ...overrides };
}

test("development request pins a pushed branch once without needing a PR", async () => {
  let resolutions = 0;
  await apiFixture((incoming) => {
    if (incoming.url.endsWith("/permission")) return { permission: "admin" };
    assert.equal(incoming.url, "/repos/markhuangai/dense-mem/git/ref/heads/issue%2Fdevelopment");
    resolutions += 1;
    return { object: { type: "commit", sha: resolutions === 1 ? revision : "b".repeat(40) } };
  }, async (api) => {
    const resolved = await policy.resolveDevelopmentRequest(request(api));
    assert.equal(resolved.source_revision, revision);
    assert.equal(resolved.source_repository, repository);
    assert.equal(resolved.image, "ghcr.io/markhuangai/dense-mem-e2e:run-42-1");
  });
  assert.equal(resolutions, 1);
});

test("development request accepts a full commit and rejects a non-admin rerunner", async () => {
  await apiFixture((incoming) => incoming.url.endsWith("/permission") ? { permission: "admin" } : { sha: revision }, async (api) => {
    assert.equal((await policy.resolveDevelopmentRequest(request(api, { sourceRef: revision }))).source_revision, revision);
    await assert.rejects(policy.resolveDevelopmentRequest(request(api, { ref: "refs/heads/feature" })), /from main/);
  });
  await apiFixture((incoming) => ({ permission: incoming.url.includes("/outsider/") ? "write" : "admin" }), async (api) => {
    await assert.rejects(policy.resolveDevelopmentRequest(request(api, { triggeringActor: "outsider" })), /repository-admin/);
    await assert.rejects(policy.resolveDevelopmentRequest(request(api, { triggeringActor: "" })), /authenticated/);
  });
});

test("development request rejects malformed, pull-ref, and foreign-repository inputs", async () => {
  await apiFixture(() => ({ permission: "admin" }), async (api) => {
    for (const sourceRef of ["", "feature\ncommand", "refs/pull/42/head", "other/repo@" + revision, "main~1", " main"]) {
      await assert.rejects(policy.resolveDevelopmentRequest(request(api, { sourceRef })));
    }
  });
});

test("cached attempt-one outputs cannot authorize admin or non-admin selective reruns", async () => {
  const cached = { image: "ghcr.io/markhuangai/dense-mem-e2e:run-42-1", source_revision: revision };
  await apiFixture((incoming) => ({ permission: incoming.url.includes("/outsider/") ? "write" : "admin" }), async (api) => {
    for (const triggeringActor of ["owner", "outsider"]) {
      await assert.rejects(policy.authorizeDevelopmentExecution(request(api, { triggeringActor, runAttempt: 2, ...cached })),
        triggeringActor === "owner" ? /fresh development dispatch/ : /repository-admin/);
    }
    await assert.rejects(policy.resolveDevelopmentRequest(request(api, { runAttempt: 2 })), /fresh development dispatch/);
  });
  assert.equal(cached.source_revision, revision);
  const labels = {
    "org.opencontainers.image.variant": "production", "org.opencontainers.image.source": `https://github.com/${repository}`,
    "org.opencontainers.image.revision": revision, "org.opencontainers.image.version": "run-42-1",
    "io.dense-mem.e2e.repository": repository, "io.dense-mem.e2e.run-id": "42", "io.dense-mem.e2e.run-attempt": "1",
  };
  assert.doesNotThrow(() => policy.assertDevelopmentImage({ labels, repository, sourceRevision: revision, runId: 42, runAttempt: 1 }));
  assert.throws(() => policy.assertDevelopmentImage({ labels, repository, sourceRevision: revision, runId: 42, runAttempt: 2 }), /labels/);
});

test("development selections support E2E-only, integration-only, subsets, and all", async () => {
  const registry = readRegistry();
  const scenarios = await policy.selectDevelopmentTests(registry, "synchronous_write, mcp_oauth", "");
  assert.deepEqual(scenarios.scenario_matrix.include.map(({ name }) => name).sort(), ["mcp_oauth", "synchronous_write"]);
  assert.equal(scenarios.has_postgres, false);
  const postgres = await policy.selectDevelopmentTests(registry, "", "recall");
  assert.equal(postgres.has_scenarios, false);
  const recall = JSON.parse(await readFile(new URL("../../scripts/e2e-db-cases/recall.json", import.meta.url), "utf8"));
  const recallIds = recall.cases.filter(({ phase }) => phase === "precheck").map(({ id }) => id);
  const byId = await policy.selectDevelopmentTests(registry, "", recallIds.join(","));
  assert.equal(postgres.count, recallIds.length);
  assert.deepEqual(postgres.postgres_matrix, byId.postgres_matrix);
  const witness = "recall/TestRecallHopAuthorizationAndFreshness";
  assert.equal((await policy.selectDevelopmentTests(registry, "", witness)).count, 1);
  assert.ok(postgres.postgres_matrix.include.length > 1);
  const forward = await policy.selectDevelopmentTests(registry, "", "recall,migration");
  const reversed = await policy.selectDevelopmentTests(registry, "", "migration,recall");
  assert.ok(forward.count > postgres.count);
  assert.equal(forward.count, reversed.count);
  assert.deepEqual(forward.postgres_matrix, reversed.postgres_matrix);
  const id = "migration/TestV3Installer";
  assert.equal((await policy.selectDevelopmentTests(registry, "", id)).count, 1);
  for (const selection of ["0","2,0","6","migration,"+id,"recall,,migration","all,recall"])
    await assert.rejects(policy.selectDevelopmentTests(registry, "", selection));
  const all = await policy.selectDevelopmentTests(registry, "all", "all");
  assert.equal(all.scenario_matrix.include.length, registry.scenarios.length);
  assert.ok(all.count > postgres.count && all.postgres_matrix.include.length > 7);
  assert.deepEqual((await policy.selectDevelopmentTests(registry, "full", "")).scenario_matrix.include.map(({ name }) => name), ["full"]);
  const extended = structuredClone(registry);
  extended.scenarios.push({ ...extended.scenarios[0], name: "new_branch_scenario" });
  assert.equal((await policy.selectDevelopmentTests(extended, "new_branch_scenario", "")).scenario_matrix.include[0].name, "new_branch_scenario");
});

async function workspace(t) {
  const dir = await mkdtemp(join(tmpdir(), "development-integration-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  return dir;
}

test("the dispatched integration input validates the whole tested registry before building", async t => {
  const workflow = await readWorkflow("development-e2e.yml");
  assert.deepEqual(Object.keys(workflow.on.workflow_dispatch.inputs).sort(), ["integration", "scenarios", "source_ref"]);
  const step = workflow.jobs.authorize.steps.find(s => s.id === "selection");
  assert.equal(step.env.INTEGRATION, "${{ inputs.integration }}");
  assert.equal(workflow.jobs.postgres.name, "${{ matrix.name }}");
  const run = `const result={}, core={setOutput:(k,v)=>result[k]=JSON.parse(v)};
    (async()=>{\n${step.with.script}\n})().then(()=>console.log(JSON.stringify(result)));`;
  const dir = await workspace(t);
  const source = join(dir, ".ci-source");
  const registry = join(source, "scripts/e2e-db-cases");
  await mkdir(registry, { recursive: true });
  await cp("scripts/e2e-scenarios.json", join(source, "scripts/e2e-scenarios.json"));
  await cp(".github/scripts", join(dir, ".ci-policy/.github/scripts"), { recursive: true });
  for (const file of ["postgres-shards.cjs", "postgres-timing-seed.json", "e2e-scenario-registry.mjs"])
    await cp(join("scripts",file), join(dir,".ci-policy/scripts",file));
  const select = async (integration, scenarios = "") => JSON.parse(execFileSync(process.execPath, ["-e",run], {
    cwd: dir, stdio: "pipe", encoding: "utf8", env: { INTEGRATION: integration, SCENARIOS: scenarios },
  }));
  const cases = ["One", "Two"].map(name => ({id:"sample/Test"+name, package:"./sample", phase:"precheck", run:"^Test"+name+"$"}));
  const save = () => writeFile(join(registry,"sample.json"), JSON.stringify({version:1, capability:"sample", cases}));
  await save();
  await assert.rejects(select("sample"), /sample\/TestOne.*main/);
  assert.equal((await select("", "full")).has_postgres, false);
  Object.assign(cases[0], {area:"recall", purpose:"functional"});
  for (const purpose of [undefined, "constructor", ["load"], "unknown"]) {
    Object.assign(cases[1], {area:"memory", purpose});
    await save();
    await assert.rejects(select("sample/TestOne"), /sample\/TestTwo.*main/);
  }
  cases[1].purpose = "recovery";
  await save();
  const chosen = await select("area:recall/functional", "full");
  assert.equal(chosen.count, 1);
  assert.equal(chosen.postgres_matrix.include[0].name, "Development integration · Recall & search · Functional");
  assert.equal(chosen.has_scenarios, true);
});

test("areas, purposes, capabilities and root IDs select disjoint sets", async () => {
  const select = value => policy.selectDevelopmentTests(readRegistry(), "", value);
  const recall = await select("area:recall");
  assert.ok(recall.count > (await select("recall")).count);
  assert.equal((await select("purpose:load")).count, scheduler.readRegistry(".", true, true).filter(row => row.purpose === "load").length);
  assert.equal((await select("area:redis")).count, 10);
  const combined = await select("area:redis/functional, recall/TestRecallBridgeRecovery");
  assert.equal(combined.count, 9);
  assert.equal(combined.postgres_matrix.include.length, 2);
  assert.deepEqual(combined, await select("recall/TestRecallBridgeRecovery,area:redis/functional"));
  const load = scheduler.manualPlan(".", "development", ["purpose:load"]).plan;
  assert.ok(load.rows.some(r=>r.id==="migration/TestV3RetentionMeasurement"));
  const recoveryCases = {
    access: ["repository/TestPrivateMemoryMissingRetiredCredentialLosesClaim", "service/TestAuditRetention"],
    database: ["postgres/TestFixtureCloneCleanup", "postgres/TestFeatureStoragePostgresLargeRetainedRows"],
    memory: ["knowledge/TestKnowledgeOwnerRejectsStaleEmbeddingFence",
      "repository/TestKnownEvidenceFenceRejectsSnapshotAfterSameTransactionSourceAdvance",
      "repository/TestSessionPreparedCommitCannotReviveChangedOrErasedPrivateGeneration",
      "repository/TestHeadingMaintenancePublication"],
    recall: ["repository/TestSearchReconciliationSelectionAndHashFence",
      "recall/TestRecallHopRevalidatesSkippedInitialRerank"],
  };
  for (const [area, ids] of Object.entries(recoveryCases)) {
    const { plan } = scheduler.manualPlan(".", "development", ["area:"+area+"/recovery"]);
    const selected = new Set(plan.rows.map(r => r.id));
    for (const id of ids) assert.ok(selected.has(id), id);
  }
  // Its last assertion fences a stale generation, but the primary contract is private visibility.
  const functional = scheduler.manualPlan(".", "development", ["area:memory/functional"]).plan;
  assert.ok(functional.rows.some(r => r.id === "repository/TestSessionPrivateRLSAndGenerationFence"));
  for (const invalid of ["area:recall,recall", "purpose:load,area:database", "area:redis/load",
    "area:recall/", "purpose:unknown", "area:unknown", "area:recall,recovery", "migration/TestPublicURLUpgradeComposeSeed"])
    await assert.rejects(select(invalid));
});

test("development job reauthorization reads both actors and rejects stale attempts", async () => {
  const observed = [];
  await apiFixture((incoming) => {
    const actor = incoming.url.split("/").at(-2);
    observed.push(actor);
    return { permission: actor === "contributor" ? "write" : "admin" };
  }, async (api) => {
    const context = { repo: { owner: "markhuangai", repo: "dense-mem" }, actor: "owner", ref: "refs/heads/main" };
    const env = { GITHUB_API_URL: api.apiUrl, GITHUB_TOKEN: "fixture", TRIGGERING_ACTOR: "admin", GITHUB_RUN_ATTEMPT: "1" };
    await policy.authorizeDevelopmentJob(context, env);
    assert.deepEqual(observed, ["owner", "admin"]);
    await assert.rejects(policy.authorizeDevelopmentJob(context, { ...env, TRIGGERING_ACTOR: "contributor" }), /repository-admin permission/);
    await assert.rejects(policy.authorizeDevelopmentJob(context, { ...env, GITHUB_RUN_ATTEMPT: "2" }), /job reruns cannot reuse/);
    await assert.rejects(policy.authorizeDevelopmentJob({ ...context, ref: "refs/heads/feature" }, env), /workflow from main/);
  });
});

test("development selections reject empty, malformed, unknown, and duplicate lists", async () => {
  for (const [scenarios, postgres] of [["", ""], ["unknown", ""], ["synchronous_write,,mcp_oauth", ""], ["all,synchronous_write", ""], ["synchronous_write,synchronous_write", ""], ["conflict", ""], ["", "7"], ["", "all,0"], ["", "0,0"]]) {
    await assert.rejects(policy.selectDevelopmentTests(readRegistry(), scenarios, postgres));
  }
});

test("selected group failures and skips cannot produce successful development results", () => {
  const passing = { authorize: "success", build: "success", scenarios: "success", postgres: "skipped", hasScenarios: true, hasPostgres: false };
  assert.doesNotThrow(() => policy.assertDevelopmentResults(passing));
  for (const result of ["failure", "cancelled", "skipped"]) {
    assert.throws(() => policy.assertDevelopmentResults({ ...passing, scenarios: result }));
    assert.throws(() => policy.assertDevelopmentResults({ ...passing, hasPostgres: true, postgres: result }));
  }
  assert.throws(() => policy.assertDevelopmentResults({ ...passing, build: "failure" }));
});

test("development workflow runs selected groups independently with one pinned GHCR image", async () => {
  const workflow = await readFile(new URL("../../.github/workflows/development-e2e.yml", import.meta.url), "utf8");
  assert.match(workflow, /workflow_dispatch:/);
  assert.match(workflow, /TRIGGERING_ACTOR: \$\{\{ github.triggering_actor \}\}/);
  assert.match(workflow, /--platform linux\/amd64 --target production --load/);
  assert.match(workflow, /--provenance=false/);
  assert.equal((workflow.match(/docker buildx build/g) || []).length, 1);
  assert.doesNotMatch(workflow, /upload-artifact|build-push-action|statuses: write|secrets:\s*inherit/);
  assert.match(workflow, /uses: \.\/\.github\/workflows\/production-e2e-scenario\.yml/);
  assert.equal((workflow.match(/needs: \[authorize, build\]/g) || []).length, 2);
  assert.match(workflow, /max-parallel: 8/);
  assert.match(workflow, /max-parallel: 7/);
  assert.match(workflow, /source_revision: \$\{\{ needs.authorize.outputs.source_revision \}\}/);
  assert.match(workflow, /scripts\/postgres-source\.sh/);
  assert.match(workflow, /if: always\(\)/);
  assert.match(workflow, /policy.assertDevelopmentResults/);
  assert.match(workflow, /development: true/);
  const development = await readWorkflow("development-e2e.yml");
  const reusable = await readWorkflow("production-e2e-scenario.yml");
  assert.deepEqual(reusable.on.workflow_call.inputs.development, { required: false, default: false, type: "boolean" });
  for (const [definition, jobName] of [[development, "build"], [development, "postgres"], [reusable, "scenario"]]) {
    const { steps } = workflowJob(definition, jobName);
    const policyCheckout = steps.find((step) => step.with?.path === ".ci-policy");
    const sourceCheckout = steps.find((step) => step.name === "Checkout exact tested revision" || step.name === "Checkout exact tested source");
    const authorize = steps.find((step) => step.with?.script?.includes("policy.authorizeDevelopmentJob"));
    assert.equal(policyCheckout?.with.ref, "${{ github.workflow_sha }}");
    assert.match(authorize?.with.script, /require\('\.\/\.ci-policy\/\.github\/scripts\/development-e2e-policy\.cjs'\)/);
    assert.equal(authorize.env.TRIGGERING_ACTOR, "${{ github.triggering_actor }}");
    assert.ok(sourceCheckout);
    assert.ok(steps.indexOf(policyCheckout) < steps.indexOf(authorize) && steps.indexOf(authorize) < steps.indexOf(sourceCheckout));
    if (jobName === "scenario") assert.equal(authorize.if, "inputs.development");
  }
});

test("development cleanup uses trusted completion events and an hourly recovery sweep", async () => {
  const workflow = await readFile(new URL("../../.github/workflows/development-e2e-cleanup.yml", import.meta.url), "utf8");
  assert.match(workflow, /workflows: \[Development E2E\]/);
  assert.match(workflow, /types: \[completed\]/);
  assert.match(workflow, /cron: "17 \* \* \* \*"/);
  assert.doesNotMatch(workflow, /workflow_run.conclusion ==|head_sha|head_repository|upload-artifact|download-artifact/);
  assert.match(workflow, /ref: \$\{\{ github.workflow_sha \}\}/);
  assert.match(workflow, /packages: write/);
  assert.match(workflow, /bash \.github\/scripts\/install-regctl\.sh.*development-regctl\.json/);
  assert.match(workflow, /node \.github\/scripts\/development-e2e-cleanup\.cjs/);
});

test("manual execution checks effective permission for every role and bounds failures", async () => {
  const context = { repo: { owner: "markhuangai", repo: "dense-mem" }, actor: "owner",
    eventName: "workflow_dispatch", ref: "refs/heads/main", runId: 42, runAttempt: 2 };
  const events = [], lookups = [];
  const record = line => events.push(JSON.parse(line));
  const run = actors => admin.requireAdmins(actors, async login => {
    lookups.push(login);
    if (login === "offline") throw new Error("sensitive response body");
    if (login === "malformed") return {};
    return { permission: login === "writer" ? "write" : "admin" };
  }, context, { info: record, error: record });
  for (const trigger of [null, undefined, "", " ", 7]) {
    await assert.rejects(run({ initiator: "owner", trigger }), /missing_actor/);
    assert.equal(events.at(-1).role, "trigger");
  }
  assert.deepEqual(lookups, []);
  await run({ initiator: "owner", trigger: "owner", downstream: "second" });
  assert.deepEqual(lookups, ["owner", "second"]);
  assert.equal(events.at(-1).outcome, "success");
  for (const [login, reason] of [["writer", "not_admin"], ["malformed", "invalid_permission"], ["offline", "permission_unavailable"]]) {
    for (const role of ["initiator", "trigger", "downstream"]) {
      await assert.rejects(run({ initiator: "owner", trigger: "second", downstream: "owner", [role]: login }), new RegExp(reason));
      const event = events.at(-1);
      assert.equal(event.reason, reason);
      assert.equal(event.role, role);
      assert.equal(event.attempt, 2);
      assert.equal(event.outcome, "failure");
      assert.doesNotMatch(JSON.stringify(event), /sensitive response/);
    }
  }
});

test("manual jobs authorize from the workflow revision before using cached outputs or registry credentials", async () => {
  for (const [file, jobs] of [
    ["production-image-e2e", ["prechecks"]], ["postgres-source", ["source"]],
    ["production-e2e-scenario", ["scenario"]],
    ["evaluation", ["registry", "datasets", "aggregate"]],
    ["refresh-evaluation-seeds", ["admit", "migrate", "publish"]],
    ["pr-image-cleanup", ["cleanup"]],
  ]) {
    const workflow = await readWorkflow(file + ".yml");
    for (const name of jobs) {
      const job = workflowJob(workflow, name);
      const gate = job.steps.findIndex(s => s.with?.script?.includes("dispatch-admin.cjs"));
      assert.ok(gate > 0, file + "/" + name);
      const step = job.steps[gate];
      const checkout = job.steps.slice(0, gate).find(s => s.uses?.startsWith("actions/checkout@"));
      assert.equal(checkout.with.ref, name === "cleanup" ? "main" : "${{ github.workflow_sha }}");
      assert.equal(checkout.with["persist-credentials"], false);
      if (file === "postgres-source") assert.equal(checkout.with["sparse-checkout"].trim(), ".github/scripts\nscripts");
      else if (checkout.with["sparse-checkout"]) assert.match(checkout.with["sparse-checkout"], /^\.github\/scripts$/);
      assert.ok(job.steps.slice(0, gate).every(s => !s.uses || /^(actions\/checkout|actions\/github-script)@/.test(s.uses)));
      assert.ok(job.steps.slice(0, gate).every(s => !JSON.stringify(s).includes("secrets.")));
      if (file.includes("evaluation")) assert.match(job.if, /github.run_attempt == 1/);
      if (file === "production-image-e2e") assert.equal(workflow.jobs.scenarios.with.manual_production, "${{ github.event_name == 'workflow_dispatch' }}");
      if (name === "scenario") assert.equal(step.if, "inputs.manual_production");
      if (name === "cleanup") assert.equal(step.if, "env.MANUAL_REQUEST == 'true'");
      const execute = new (Object.getPrototypeOf(async () => {}).constructor)("github", "context", "core", "require", "process", step.with.script);
      const calls = [];
      const github = { rest: { repos: { getCollaboratorPermissionLevel: ({ username }) => {
        calls.push(username);
        return { data: { permission: username === "writer" ? "write" : "admin" } };
      } } } };
      const context = { repo: { owner: "markhuangai", repo: "dense-mem" }, actor: "owner", runAttempt: 1,
        payload: { workflow_run: { actor: { login: "owner" }, run_attempt: 2, triggering_actor: { login: "second" } } } };
      const run = (trigger, attempt = "1") => execute(github, context, { info() {}, error() {} }, path => {
        assert.equal(path, (checkout.with.path ? "./" + checkout.with.path : ".") + "/.github/scripts/dispatch-admin.cjs");
        return admin;
      }, { env: { DOWNSTREAM_ACTOR: trigger, TRIGGERING_ACTOR: trigger, GITHUB_RUN_ATTEMPT: attempt } });
      await run("owner");
      assert.deepEqual(calls, name === "cleanup" ? ["owner", "second"] : ["owner"]);
      await assert.rejects(run("writer"), /not_admin/);
      await assert.rejects(run(""), /missing_actor/);
      if (file.includes("evaluation")) await assert.rejects(run("owner", "2"), /fresh dispatch/);
      if (name === "cleanup") {
        delete context.payload.workflow_run.triggering_actor;
        await assert.rejects(run("owner"), /missing_actor/);
        context.payload.workflow_run.run_attempt = 1;
        await run("owner");
      }
    }
  }
  for (const [file, name] of [["deploy-stage", "deploy-staging"], ["staging-migration-rehearsal", "staging-migration-rehearsal"]]) {
    const condition = workflowJob(await readWorkflow(file + ".yml"), name).if;
    assert.match(condition, /github.actor == 'Z-M-Huang' && github.triggering_actor == 'Z-M-Huang'/);
    assert.equal(condition.includes("github.event_name == 'workflow_run'"), file === "staging-migration-rehearsal");
  }
});

test("Development restarts incomplete job pagination and requires current cleanup", async () => {
  const context = { repo: { owner: "owner", repo: "repo" }, runId: 10, runAttempt: 1 };
  const expected = Array.from({ length: 31 }, (_, i) => ({
    group: "Recall & search · Functional", name: "Development integration · Recall & search · Functional · "+(i+1)+"/31", count: 1,
  }));
  const jobs = expected.map(({ name }) => ({
    name, run_id: 10, run_attempt: 1, status: "completed", conclusion: "success",
    steps: [{ name: "Run integration tests and cleanup", status: "completed", conclusion: "success" }],
  }));
  let failures = 1;
  const waits = [];
  const github = { rest: { actions: { listJobsForWorkflowRunAttempt: "jobs" } },
    paginate: async (endpoint, params) => {
      assert.equal(endpoint, "jobs");
      assert.equal(params.attempt_number, 1);
      assert.equal(params.per_page, 30);
      const first = jobs.slice(0, params.per_page);
      if (failures-- > 0) throw Object.assign(new Error("page two"), { status: 502 });
      return first.concat(jobs.slice(params.per_page));
    } };
  const check = () => policy.integrationReport(github, context, expected, ms => waits.push(ms));
  assert.deepEqual(await check(), { rows: [["Recall & search · Functional", "31", "passed", "—"]], error: undefined });
  assert.deepEqual(waits, [1000]);
  failures = 3;
  const unavailable = await check();
  assert.match(unavailable.error.cause.message, /page two/);
  assert.equal(unavailable.rows[0][2], "incomplete");
  assert.deepEqual(waits, [1000, 1000, 2000]);
  const good = jobs[30];
  for (const change of [{run_attempt:2}, {run_id:11}, {name:"Development integration · Extra"},
    {name:jobs[0].name}, {status:"in_progress"}, {steps:[]}, {steps:[...good.steps,...good.steps]},
    {steps:[{...good.steps[0],conclusion:"skipped"}]}, {conclusion:"cancelled"}, {conclusion:"failure"}]) {
    jobs[30] = {...good,...change};
    const report = await check();
    assert.ok(report.error);
    assert.notEqual(report.rows[0][2], "passed");
  }
  jobs[30] = good;
  jobs.push({ ...good, name:"Development integration · Extra" });
  assert.match((await check()).error.message, /unexpected/);
});

test("Development assigns every selected root once to its named group and charges setup globally",()=>{
  const {schedule, TARGET} = scheduler;
  const root = process.cwd(), rows = scheduler.readRegistry(root);
  const {plan,hash,matrix}=scheduler.manualPlan(root,"development",["all"]);
  const cases=new Map(plan.rows.map(r=>[r.id,r]));
  assert.deepEqual(plan,schedule("development",plan.rows.toReversed()));
  assert.deepEqual(plan.workers.flatMap(w=>w.stages.flat()).sort(),rows.map(r=>r.id).sort());
  assert.equal(new Set(plan.workers.map(w=>w.name)).size,plan.workers.length);
  const queue=Array(7).fill(0);
  for (const [i,w] of plan.workers.entries()) {
    const ids=w.stages.flat(), selected=ids.map(id=>cases.get(id));
    assert.equal(w.part,"source-"+i);
    assert.ok(w.stages.every(stage=>stage.length>0));
    assert.equal(new Set(selected.map(r=>r.area+"/"+r.purpose)).size,1);
    assert.deepEqual(matrix.include[i],{shard:i,hash,group:w.group,name:w.name,count:ids.length});
    assert.ok(w.name.startsWith("Development integration · "+w.group));
    assert.ok(w.predicted<=TARGET && (i===0 || w.predicted<=plan.workers[i-1].predicted));
    queue[queue.indexOf(Math.min(...queue))]+=w.predicted;
  }
  assert.equal(plan.finish,Math.max(...queue));
  assert.equal(plan.cost,queue.reduce((a,b)=>a+b,0));
  assert.equal(plan.waves[0],Math.ceil(plan.workers.length/7));
  assert.ok(plan.workers.every(w=>w.stages.length===1));
  const recovery=scheduler.manualPlan(root,"development",["area:recall/recovery"]).plan;
  assert.ok(recovery.rows.every(r=>r.area==="recall" && r.purpose==="recovery"));
  assert.ok(recovery.workers.every(w=>w.group==="Recall & search · Concurrency & recovery"));
});

test("Development estimates cold cases across groups and splits only when needed", () => {
  const known = { area:"recall", purpose:"recovery", package:"./sample", name:"TestKnown", id:"sample/TestKnown" };
  const fixtures = Array.from({length:41}, (_,i) => ({
    ...known, purpose:"functional", name:"Test"+i, id:"sample/Test"+i,
  }));
  const history = [{times:{[scheduler.key(known)]:10000}}];
  for (const count of [40,41]) {
    const plan = scheduler.schedule("development", [known,...fixtures.slice(0,count)], history);
    assert.equal(plan.workers.length, 2);
    assert.equal(plan.times[fixtures[0].id], plan.times[known.id]);
    assert.equal(plan.workers[0].batchSetup, count===40 ? 4000 : 8000);
    assert.equal(plan.workers[0].name, "Development integration · Recall & search · Functional");
  }
});

test("Development reserves capacity for every group at the global job limit",()=>{
  const {schedule, key, TARGET} = scheduler;
  const items=Array.from({length:255},(_,i)=>({area:"access",purpose:"functional",package:"./fixture",name:"Test"+i,id:"fixture/Test"+i}));
  items.push({id:"fixture/TestSmall",name:"TestSmall",area:"recall",purpose:"load",package:"./fixture"});
  const times=Object.fromEntries(items.map(r=>[key(r),r.area==="recall"?1000:TARGET]));
  const plan=schedule("development",items,[{times}]);
  assert.equal(plan.workers.length,255);
  assert.deepEqual(plan.workers.flatMap(w=>w.stages.flat()).sort(),items.map(r=>r.id).sort());
  assert.match(plan.cause,/indivisible/);
  assert.deepEqual(plan.workers.find(w=>w.group==="Recall & search · Measurements & load").stages,[["fixture/TestSmall"]]);
});

test("the sparse report keeps independent results and blocks partial success", async t => {
  const dir = await workspace(t);
  await cp(".github/scripts", join(dir, ".github/scripts"), { recursive: true });
  const workflow = await readWorkflow("development-e2e.yml");
  const script = workflow.jobs.report.steps.at(-1).with.script;
  const run = new Function("require", "process", "core", "github", "context", "return (async()=>{" + script + "})()");
  const context = { repo: { owner: "owner", repo: "repo" }, serverUrl:"https://github.com", runId:10, runAttempt:1 };
  const selected = await policy.selectDevelopmentTests(readRegistry(), "", "area:redis,area:recall/functional");
  // Exercise a split group even when all current Recall cases fit in a single job.
  const rows = selected.postgres_matrix.include;
  const index = rows.findIndex(job => job.group === "Recall & search · Functional");
  const first = rows[index];
  if (rows.filter(job => job.group === first.group).length === 1) {
    assert.ok(first.count > 1);
    rows.splice(index, 1, ...[1, 2].map(part => ({
      ...first, name: first.name + " · " + part + "/2", count: part === 1 ? 1 : first.count - 1,
    })));
  }
  const env = { HAS_POSTGRES: "true", HAS_SCENARIOS: "false", AUTHORIZE: "success", BUILD: "success",
    SCENARIOS: "skipped", POSTGRES: "success", POSTGRES_MATRIX: JSON.stringify(selected.postgres_matrix) };
  const step = workflow.jobs.postgres.steps.at(-1);
  assert.equal(step.env.INTEGRATION_NAME, "${{ matrix.name }}");
  const jobs = selected.postgres_matrix.include.map(({name}, i) => ({
    name, id:42+i, run_id:10, run_attempt:1, status:"completed", conclusion:"success",
    steps:[{name:step.name, status:"completed", conclusion:"success"}],
  }));
  const github = {rest:{actions:{listJobsForWorkflowRunAttempt:"jobs"}},paginate:async()=>jobs};
  const tables = [];
  let writes = 0;
  const summary = {
    addHeading(){return this;}, addRaw(){return this;}, addTable(rows){tables.push(rows);return this;},
    write(){writes++;},
  };
  const report = () => run(createRequire(join(dir,"report.cjs")), {env}, {summary}, github, context);
  await report();
  assert.match(tables.at(-1)[1][3], /runs\/10\/job\/42/);
  assert.ok(tables.at(-1).slice(1).every(row=>row[2]==="passed"));
  const split = jobs.filter(job=>job.name.includes("Recall & search"));
  assert.ok(split.length>1);
  assert.ok(split.every(job=>job.name.endsWith("/"+split.length)));
  split[0].conclusion = "failure";
  await assert.rejects(report(), /integration execution/);
  assert.equal(tables.at(-1).find(row=>row[0]==="Recall & search · Functional")[2], "failure");
  assert.equal(tables.at(-1).find(row=>row[0]==="Redis coordination · Functional")[2], "passed");
  env.BUILD = "failure";
  env.POSTGRES = "skipped";
  jobs.length = 0;
  await assert.rejects(report(), /integration execution/);
  assert.ok(tables.at(-1).slice(1).every(row=>row[2]==="incomplete"));
  assert.equal(writes, 3);
});

test("Development proof binds the classified job and diagnoses a real Go child failure", async t => {
  const dir = await workspace(t);
  const id = "postgres/TestFixtureCloneIsolation";
  const {plan,hash,matrix} = scheduler.manualPlan(".", "development", [id]);
  const {name} = matrix.include[0];
  const env = {...process.env, GITHUB_RUN_ID:"77", GITHUB_RUN_ATTEMPT:"1", PG_LANE:"development",
    SHARD:"0", PG_PART:"source-0", INTEGRATION_NAME:name, EXPECTED_PLAN:hash, PG_SELECTORS:JSON.stringify([id]),
    SOURCE:execFileSync("git",["rev-parse","HEAD"],{encoding:"utf8"}).trim(), IMAGE:"fixture@sha256:"+"a".repeat(64),
    PG_PLAN_FILE:join(dir,"plan.json"), PG_RUNNER:plan.runner, PG_START_MS:String(Date.now())};
  const proof = (args, changes={}, input="") => spawnSync(process.execPath,["scripts/postgres-proof.cjs",...args],
    {encoding:"utf8", env:{...env,...changes},input});
  for (const change of [{INTEGRATION_NAME:"other"}, {PG_PART:"source-1"}, {EXPECTED_PLAN:"old"}, {SOURCE:"old"}])
    assert.notEqual(proof(["manual"],change).status,0);
  const issued = proof(["manual"]);
  assert.equal(issued.status,0,issued.stderr);
  env.PG_PLAN_HASH = issued.stdout.trim();
  const assignment = JSON.parse(issued.stderr);
  assert.equal(assignment.job,name);
  assert.equal(assignment.hash,hash);
  assert.equal(assignment.plan,env.PG_PLAN_HASH);
  assert.notEqual(assignment.hash,assignment.plan);
  assert.equal(proof(["select",env.PG_PART]).stdout.trim(),"cases:"+id);
  assert.notEqual(proof(["select",env.PG_PART],{PG_PLAN_HASH:"stale"}).status,0);

  await writeFile(join(dir,"go.mod"),"module example/internal/storage/postgres\n\ngo 1.26\n");
  await writeFile(join(dir,"fixture_test.go"),`package postgres
import ("testing"; "os")
func TestFixtureCloneIsolation(t *testing.T) {
  t.Run("roles", func(t *testing.T) { if os.Getenv("FAIL_CHILD")=="1" { t.Fatal("controlled failure") } })
  t.Run("teams", func(t *testing.T) {})
}`);
  const batch = outcome => JSON.stringify({event:"database_batch_progress",package:plan.rows[0].package,cases:[id],outcome})+"\n";
  const events = fail => {
    const go = spawnSync("go",["test","-json","-count=1","."],
      {cwd:dir,encoding:"utf8",env:{...process.env,GOWORK:"off",FAIL_CHILD:fail?"1":"0"}});
    assert.equal(go.status,fail?1:0,go.stderr);
    return batch("started")+go.stdout+batch("passed");
  };
  const failed = proof(["collect",dir],{},events(true));
  assert.equal(failed.status,1);
  const failure = failed.stderr.trim().split("\n").map(line=>JSON.parse(line)).find(e=>e.event==="postgres_failure");
  assert.equal(failure.job,name);
  assert.equal(failure.case_id,id);
  assert.equal(failure.package,plan.rows[0].package);
  assert.equal(failure.test,"TestFixtureCloneIsolation/roles");
  assert.equal(failure.stage,1);
  assert.match(failure.action,/integration=postgres\/TestFixtureCloneIsolation on a fresh dispatch/);
  assert.doesNotMatch(failed.stderr,/rerun the failed producer/);
  const success = events(false);
  const incomplete = proof(["collect",dir],{},success);
  assert.equal(incomplete.status,1);
  assert.match(incomplete.stderr,/incomplete PostgreSQL stage cleanup/);
  assert.doesNotMatch(incomplete.stderr,/postgres_failure/);
  await assert.rejects(readFile(join(dir,"receipt.json")),{code:"ENOENT"});
  const complete = proof(["collect",dir],{},success+'{"event":"postgres_stage_cleanup","outcome":"passed"}\n');
  assert.equal(complete.status,0,complete.stderr);
  assert.equal(JSON.parse(await readFile(join(dir,"receipt.json"))).required.length,2);
});

test("an expired Development budget identifies setup without blaming a case", async () => {
  const step = (await readWorkflow("development-e2e.yml")).jobs.postgres.steps.at(-1);
  const beforePlan = step.run.slice(0, step.run.indexOf("PG_PLAN_HASH="));
  const afterPlan = step.run.slice(step.run.indexOf("remaining="));
  const env = {PATH:process.env.PATH, RUNNER_TEMP:tmpdir(), SHARD:"5", POSTGRES_DEADLINE:"1",
    PG_START_MS:String(Date.now()), INTEGRATION_NAME:"Development integration · Recall & search · Functional"};
  const result = spawnSync("bash",["-c",beforePlan+afterPlan],{env,encoding:"utf8"});
  assert.equal(result.status,124,result.stderr);
  const event = JSON.parse(result.stderr);
  assert.equal(event.stage,"setup");
  assert.equal(event.part,"source-5");
  assert.equal(event.job,env.INTEGRATION_NAME);
  assert.match(event.action,/fresh dispatch/);
  assert.equal(event.case_id,undefined);
});
