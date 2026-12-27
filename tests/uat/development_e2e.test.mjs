import assert from "node:assert/strict";
import { createServer } from "node:http";
import { readFile } from "node:fs/promises";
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
    await assert.rejects(policy.resolveDevelopmentRequest(request(api, { ref: "refs/heads/topic" })), /from main/);
  });
  await apiFixture((incoming) => ({ permission: incoming.url.includes("/outsider/") ? "write" : "admin" }), async (api) => {
    await assert.rejects(policy.resolveDevelopmentRequest(request(api, { triggeringActor: "outsider" })), /repository-admin/);
    await assert.rejects(policy.resolveDevelopmentRequest(request(api, { triggeringActor: "" })), /authenticated/);
  });
});

test("development request rejects malformed, pull-ref, and foreign-repository inputs", async () => {
  await apiFixture(() => ({ permission: "admin" }), async (api) => {
    for (const sourceRef of ["", "topic\ncommand", "refs/pull/42/head", "other/repo@" + revision, "main~1", " main"]) {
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

test("development selections support E2E-only, PostgreSQL-only, subsets, and all", async () => {
  const registry = readRegistry();
  const scenarios = await policy.selectDevelopmentTests(registry, "synchronous_write, mcp_oauth", "");
  assert.deepEqual(scenarios.scenario_matrix.include.map(({ name }) => name).sort(), ["mcp_oauth", "synchronous_write"]);
  assert.equal(scenarios.has_postgres, false);
  const postgres = await policy.selectDevelopmentTests(registry, "", "topics");
  assert.equal(postgres.has_scenarios, false);
  const topics = JSON.parse(await readFile(new URL("../../scripts/e2e-db-cases/topics.json", import.meta.url), "utf8"));
  const topicIds = topics.cases.filter(({ phase }) => phase === "precheck").map(({ id }) => id);
  const byId = await policy.selectDevelopmentTests(registry, "", topicIds.join(","));
  assert.equal(postgres.count, topicIds.length);
  assert.deepEqual(postgres.postgres_matrix, byId.postgres_matrix);
  const witness = "repository/TestOrganizationDiagnosticCoverageWitnessResultProtection";
  assert.equal((await policy.selectDevelopmentTests(registry, "", witness)).count, 1);
  assert.ok(postgres.postgres_matrix.include.length > 1);
  const forward = await policy.selectDevelopmentTests(registry, "", "topics,transfer");
  const reversed = await policy.selectDevelopmentTests(registry, "", "transfer,topics");
  assert.ok(forward.count > postgres.count);
  assert.equal(forward.count, reversed.count);
  assert.deepEqual(forward.postgres_matrix, reversed.postgres_matrix);
  const id = "transfer/TestTeamTransferImportedAccessDenials";
  assert.equal((await policy.selectDevelopmentTests(registry, "", id)).count, 1);
  for (const selection of ["0","2,0","6","transfer,"+id,"topics,,transfer","all,topics"])
    await assert.rejects(policy.selectDevelopmentTests(registry, "", selection));
  const all = await policy.selectDevelopmentTests(registry, "all", "all");
  assert.equal(all.scenario_matrix.include.length, registry.scenarios.length);
  assert.ok(all.count > postgres.count && all.postgres_matrix.include.length > 7);
  assert.deepEqual((await policy.selectDevelopmentTests(registry, "full", "")).scenario_matrix.include.map(({ name }) => name), ["full"]);
  const extended = structuredClone(registry);
  extended.scenarios.push({ ...extended.scenarios[0], name: "new_branch_scenario" });
  assert.equal((await policy.selectDevelopmentTests(extended, "new_branch_scenario", "")).scenario_matrix.include[0].name, "new_branch_scenario");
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
  const expected = Array.from({ length: 31 }, (_, shard) => ({ shard }));
  const jobs = expected.map(({ shard }) => ({
    name: "Development PostgreSQL shard " + shard, run_id: 10, run_attempt: 1, conclusion: "success",
    steps: [{ name: "Run selected PostgreSQL tests and cleanup", conclusion: "success" }],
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
  const check = () => policy.verifyDevelopmentPostgres(github, context, expected, ms => waits.push(ms));
  await check();
  assert.deepEqual(waits, [1000]);
  failures = 3;
  await assert.rejects(check(), /page two/);
  assert.deepEqual(waits, [1000, 1000, 2000]);
  jobs[30].run_attempt = 2;
  await assert.rejects(check(), /missing Development/);
  jobs[30].run_attempt = 1;
  jobs[30].steps = [];
  await assert.rejects(check(), /cleanup/);
});
