import assert from "node:assert/strict";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { spawnSync } from "node:child_process";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import events from "../../.github/scripts/workflow-events.cjs";
import policy from "../../.github/scripts/image-release-policy.cjs";
import { actionStep, parseWorkflow } from "./workflow_helpers.mjs";

const repository = "markhuangai/dense-mem";
const agentsURL = new URL("../../AGENTS.md", import.meta.url);
const adrIndexURL = new URL("../../adr/README.md", import.meta.url);
const designADRFile = "coding-principles.md";
const head = "a".repeat(40);
const pull = {
  number: 42,
  state: "open",
  base: { ref: "main", sha: "b".repeat(40) },
  user: { login: "contributor" },
  head: { sha: head, repo: { full_name: repository } },
  labels: [],
};

async function assertAcceptedDesignDecision(path) {
  const adr = await readFile(path, "utf8");
  assert.match(adr, /^- Status: Accepted$/m);
  const decision = adr.split(/^## Decision[ \t]*\r?$/m)[1]?.split(/^#{1,2}[ \t]/m)[0];
  const parts = decision?.match(/<!--[\s\S]*?(?:-->|$)|[^<]+|</g) ?? [];
  assert.ok(parts.some((part) => !part.startsWith("<!--") && /[\p{L}\p{N}]/u.test(part)), "accepted ADR must contain a Decision");
}

test("repository guidance requires material, scoped, simple review findings", async (t) => {
  const [agents, index, designADR] = await Promise.all([
    readFile(agentsURL, "utf8"),
    readFile(adrIndexURL, "utf8"),
    readFile(new URL(designADRFile, adrIndexURL), "utf8"),
  ]);
  const normalizedAgents = agents.replace(/\s+/g, " ");

  assert.match(agents, /## Code Review Rules/);
  assert.match(agents, /### Material supported defects and scope/);
  assert.match(normalizedAgents, /concrete supported, reachable path/);
  assert.match(normalizedAgents, /Do not report speculative hardening/);
  assert.match(agents, /### Root cause and remedy/);
  assert.match(normalizedAgents, /evidence of a symptom, not the presumed edit location/);
  assert.match(normalizedAgents, /narrowest existing owner/);
  assert.match(normalizedAgents, /Combine variants that share one root cause/);
  assert.match(normalizedAgents, /simplest sufficient verified fix/);
  assert.match(normalizedAgents, /request replanning/);
  assert.match(agents, /### Falsification/);
  assert.match(normalizedAgents, /construct a concrete supported counterexample/);
  assert.match(normalizedAgents, /reject hypothetical, pre-existing, unreachable, contradicted/);
  assert.match(normalizedAgents, /Start or retry an evaluation only when the user explicitly requests that run/);
  assert.match(normalizedAgents, /PR readiness requires neither evaluation results nor a waiver/);
  assert.ok(agents.includes("](adr/README.md)"));
  assert.ok(agents.includes(`](adr/${designADRFile})`));
  for (const file of ["business-purpose.md", "domain-model.md", "architecture.md", designADRFile, "testing-principles.md"]) {
    assert.ok(index.includes(`](${file})`), `missing index link to ${file}`);
    await assertAcceptedDesignDecision(new URL(file, adrIndexURL));
  }
  const fixtureDir = await mkdtemp(join(tmpdir(), "dense-mem-review-adr-"));
  t.after(() => rm(fixtureDir, { recursive: true }));
  const fixture = join(fixtureDir, "design.md");
  const section = /^## Decision[ \t]*\r?\n[\s\S]*?(?=^##[ \t])/m;
  await writeFile(fixture, designADR.replace(section, "## Decision\n\nOwn each policy in one place.\n\n"));
  await assertAcceptedDesignDecision(fixture);
  for (const content of ["", "## Decision\n\n", "## Decision\n\n<!-- Pending decision -->\n\n"]) {
    await writeFile(fixture, designADR.replace(section, content));
    await assert.rejects(assertAcceptedDesignDecision(fixture), /must contain a Decision/);
  }
});

test("CI workflow activates exactly one routing path without changing bootstrap behavior", async () => {
  const workflow = await readFile(new URL("../../.github/workflows/ci-pr.yml", import.meta.url), "utf8");
  assert.deepEqual(parseWorkflow(workflow).on.pull_request, {
    branches: ["main"],
    types: ["opened", "synchronize", "reopened", "ready_for_review"],
  });
  const condition = parseWorkflow(workflow).jobs.ci.if.trim().replace(/^\$\{\{\s*|\s*\}\}$/g, "");
  assert.ok(condition);
  const permits = new Function("vars", "github", "needs", "always", `return (${condition});`);
  for (const enabled of ["", "false", "true"]) {
    for (const event of ["pull_request", "pull_request_target"]) {
      for (const run of ["", "false", "true"]) {
        const expected = enabled === "true" ? event === "pull_request_target" && run === "true" : event === "pull_request";
        assert.equal(permits({ REVIEW_GATED_CI: enabled }, { event_name: event },
          { resolve: { outputs: { run_ci: run } } }, () => true), expected);
      }
    }
  }
  assert.match(workflow, /ref: \$\{\{ github\.sha \}\}/);
  const verified = { head_repository: "trusted/repository", head_sha: "c".repeat(40), base_sha: "d".repeat(40) };
  const fields = { "source-repository": "head_repository", "source-revision": "head_sha", "migration-base-ref": "base_sha" };
  for (const [input, field] of Object.entries(fields)) {
    const expression = workflow.match(new RegExp(`^      ${input}: \\$\\{\\{ (.+) \\}\\}$`, "m"))?.[1];
    assert.ok(expression, `${input} must be explicit`);
    const evaluate = new Function("needs", "github", `return (${expression});`);
    const github = { repository, sha: "e".repeat(40), event: { pull_request: pull } };
    assert.equal(evaluate({ resolve: { outputs: verified } }, github), verified[field]);
    const fallback = { head_repository: repository, head_sha: github.sha, base_sha: pull.base.sha };
    for (const headRepository of [repository, "contributor/dense-mem"]) {
      github.event.pull_request = { ...pull, head: { ...pull.head, repo: { full_name: headRepository } } };
      assert.equal(evaluate({ resolve: { outputs: {} } }, github), fallback[field]);
    }
  }
  const shared = await readFile(new URL("../../.github/workflows/ci-shared.yml", import.meta.url), "utf8");
  assert.match(shared, /git fetch --no-tags "\$\{GITHUB_SERVER_URL\}\/\$\{GITHUB_REPOSITORY\}\.git" "\$\{MIGRATION_BASE\}"/);
});

test("review-first ordinary CI runs only for other same-repository authors", () => {
  assert.equal(policy.runsAutomaticRepositoryCI(pull, repository), true);
  assert.equal(policy.runsAutomaticRepositoryCI({ ...pull, user: { login: "Z-M-Huang" } }, repository), false);
  for (const author of ["new-contributor", "returning-contributor", "Z-M-Huang"]) {
    assert.equal(policy.runsAutomaticRepositoryCI({
      ...pull,
      user: { login: author },
      head: { ...pull.head, repo: { full_name: "contributor/dense-mem" } },
    }, repository), false);
  }
  assert.throws(() => policy.runsAutomaticRepositoryCI({ ...pull, head: { sha: head } }, repository), /head repository/);
});

test("trusted CI resolution refuses stale, closed, or retargeted requests", async () => {
  for (const [current, shouldRun] of [
    [pull, true],
    [{ ...pull, state: "closed" }, false],
    [{ ...pull, base: { ...pull.base, ref: "release" } }, false],
    [{ ...pull, head: { ...pull.head, sha: "c".repeat(40) } }, false],
    [{ ...pull, user: { login: "Z-M-Huang" } }, false],
    [{ ...pull, head: { ...pull.head, repo: { full_name: "contributor/dense-mem" } } }, false],
  ]) {
    const result = await policy.resolveRepositoryCI({
      github: { rest: { pulls: { get: async () => ({ data: current }) } } },
      context: {
        repo: { owner: "markhuangai", repo: "dense-mem" },
        payload: { action: "synchronize", pull_request: pull },
      },
    });
    assert.equal(result.shouldRun, shouldRun);
    if (shouldRun) {
      assert.equal(result.headSha, head);
      assert.equal(result.headRepository, repository);
      assert.equal(result.baseSha, pull.base.sha);
    }
  }
});

test("review-first preview requests require a fresh admin label even for the owner", () => {
  const event = {
    action: "synchronize",
    eventLabel: "",
    hasPreviewLabel: false,
    triggerHeadMatches: true,
    actorPermission: "admin",
    pullRequestAuthor: "Z-M-Huang",
    pullRequestAuthorPermission: "admin",
    pullRequestState: "open",
    pullRequestBase: "main",
    reviewGatedCI: true,
  };
  assert.equal(policy.decidePreviewEvent(event).mode, "skipped");
  assert.equal(policy.decidePreviewEvent({ ...event, reviewGatedCI: false }).mode, "attempt");
  const approved = { ...event, action: "labeled", eventLabel: "deploy-test-image", hasPreviewLabel: true };
  assert.deepEqual(policy.decidePreviewEvent(approved), { mode: "attempt", reason: "admin_label", removeLabel: true });
  for (const actorPermission of ["none", "read", "triage", "write", "maintain"]) {
    assert.equal(policy.decidePreviewEvent({ ...approved, actorPermission }).mode, "skipped");
  }
  assert.deepEqual(policy.decidePreviewEvent({ ...approved, triggerHeadMatches: false }), { mode: "noop", reason: "stale_event" });
  assert.equal(policy.decidePreviewEvent({ ...approved, action: "synchronize" }).mode, "skipped");
});

test("approved previews run deferred CI without duplicating another same-repository author's CI", async () => {
  for (const [current, runCI] of [
    [pull, false],
    [{ ...pull, user: { login: "Z-M-Huang" } }, true],
    [{ ...pull, head: { ...pull.head, repo: { full_name: "contributor/dense-mem" } } }, true],
  ]) {
    const result = await policy.resolvePreviewAttempt({
      github: { rest: { pulls: { get: async () => ({ data: current }) } } },
      context: {
        repo: { owner: "markhuangai", repo: "dense-mem" },
        payload: { action: "labeled", label: { name: "deploy-test-image" }, pull_request: pull },
      },
      actorPermission: "admin",
      authorPermission: "write",
      reviewGatedCI: true,
    });
    assert.equal(result.mode, "attempt");
    assert.equal(result.runCI, runCI);
    assert.equal(result.headSha, head);
  }
});

test("CodeQL aggregate requires each language's latest execution and permits partial retries", async () => {
  const workflow = await readFile(new URL("../../.github/workflows/codeql.yml", import.meta.url), "utf8");
  const script = workflow.split("      - name: Require all language analyses\n")[1]
    ?.split("          script: |\n")[1]?.replace(/^            /gm, "");
  assert.ok(script, "aggregate script must exist");
  const run = new (Object.getPrototypeOf(async function () {}).constructor)("github", "context", "core", "process", script);
  const passed = ["actions", "go", "javascript-typescript"].map((language) => ({
    name: `Analyze (${language})`, status: "completed", conclusion: "success", run_attempt: 2,
  }));
  const cases = [[passed, true], [passed.slice(1), false], [[...passed, passed[0]], false]];
  cases.push([[{ ...passed[0], run_attempt: 1 }, ...passed.slice(1)], true]);
  cases.push([[{ ...passed[0], run_attempt: 1, conclusion: "failure" }, ...passed], true]);
  cases.push([[{ ...passed[0], run_attempt: 3 }, ...passed.slice(1)], false]);
  for (const conclusion of ["failure", "skipped", "cancelled", "timed_out", null]) {
    cases.push([[{ ...passed[0], conclusion }, ...passed.slice(1)], false]);
  }
  for (const [jobs, succeeds] of cases) {
    let failure;
    await run({
      rest: { actions: { listJobsForWorkflowRun: "jobs" } },
      paginate: async (_endpoint, input) => {
        assert.equal(input.filter, "all");
        assert.equal(input.run_id, 10);
        return jobs;
      },
    }, { repo: { owner: "markhuangai", repo: "dense-mem" }, runId: 10 }, {
      setFailed: (message) => { failure = message; },
    }, { env: { GITHUB_RUN_ATTEMPT: "2" } });
    assert.equal(!failure, succeeds);
  }
});

test("repository CI aggregate rejects absent and non-successful mandatory jobs", async (t) => {
  const workflow = await readFile(new URL("../../.github/workflows/ci-shared.yml", import.meta.url), "utf8");
  const script = workflow.split("      - name: Require every CI job\n")[1]
    ?.split("        run: |\n")[1]?.replace(/^          /gm, "");
  assert.ok(script, "aggregate script must exist");
  const directory = await mkdtemp(join(tmpdir(), "dense-mem-ci-result-"));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const env = {
    FULL_POSTGRES: "true", SOURCE_PROOF: "verified", NPM_RESULT: "success", MIGRATIONS_RESULT: "success", QUALITY_RESULT: "success", PYTHON_RESULT: "success",
    GO_RESULT: "success", PLAN_RESULT: "success", COVERAGE_RESULT: "success", COVERAGE_MERGE_RESULT: "success",
    GITHUB_OUTPUT: join(directory, "output"),
  };
  assert.equal(spawnSync("bash", ["-c", script], { env }).status, 0);
  assert.notEqual(spawnSync("bash", ["-c", script], { env: {...env,SOURCE_PROOF:""} }).status, 0);
  assert.equal(await readFile(env.GITHUB_OUTPUT, "utf8"), "passed=true\n");
  assert.equal(workflowValue(workflowJob(workflow, "result"), "passed", {
    steps: { result: { outputs: { passed: "true" } } },
  }), "true");
  assert.equal(workflowValue(workflow, "value", {
    jobs: { result: { outputs: { passed: "true" } } },
  }), "true");
  for (const name of ["NPM_RESULT", "MIGRATIONS_RESULT", "QUALITY_RESULT", "GO_RESULT", "PLAN_RESULT", "COVERAGE_RESULT", "COVERAGE_MERGE_RESULT", "PYTHON_RESULT"]) {
    for (const result of ["", "failure", "skipped", "cancelled", "pending"]) {
      const output = join(directory, `${name}-${result || "missing"}`);
      assert.notEqual(spawnSync("bash", ["-c", script], { env: { ...env, [name]: result, GITHUB_OUTPUT: output } }).status, 0);
      await assert.rejects(readFile(output), { code: "ENOENT" });
    }
  }
  assert.match(workflowJob(workflow, "result"), /needs: \[npm-audit, postgres-migrations, quality, go-tests, coverage-plan, coverage, coverage-merge, python\]/);
  assert.match(workflow, /fromJSON\(needs.coverage-plan.outputs.matrix\)/);
  assert.match(workflowJob(workflow, "coverage-merge"), /needs: \[coverage-plan, coverage, coverage-proof\]/);
});

function workflowJob(workflow, name) {
  const job = workflow.split(`  ${name}:\n`)[1]?.split(/^  [a-z][a-z0-9-]+:/m)[0];
  assert.ok(job, `${name} job must exist`);
  return job;
}

function workflowValue(block, name, context) {
  const expression = block.match(new RegExp(`^ +${name}: \\$\\{\\{ (.+) \\}\\}$`, "m"))?.[1];
  assert.ok(expression, `${name} expression must exist`);
  return evaluateExpression(expression, context);
}

function evaluateExpression(expression, context) {
  const javascript = expression.replace(/inputs\.([a-z][a-z0-9_-]*)/g, 'inputs["$1"]');
  return new Function(...Object.keys(context), `return (${javascript});`)(...Object.values(context));
}

function workflowScript(workflow, name) {
  const step = workflow.split(`      - name: ${name}\n`)[1]?.split(/^      - |^  [a-z][a-z0-9-]+:/m)[0];
  const script = step?.split("          script: |\n")[1]?.replace(/^            /gm, "");
  assert.ok(script, `${name} script must exist`);
  return new (Object.getPrototypeOf(async function () {}).constructor)("github", "context", "core", "process", "require", script);
}

const validationWorkflow = await readFile(new URL("../../.github/workflows/pr-validation.yml", import.meta.url), "utf8");
const previewWorkflow = await readFile(new URL("../../.github/workflows/pr-test-image.yml", import.meta.url), "utf8");
const ownerPull = { ...pull, user: { login: "Z-M-Huang" } };
const forkPull = { ...pull, head: { ...pull.head, repo: { full_name: "contributor/dense-mem" } } };
const deferredDescription = previewWorkflow.match(/^  DEFERRED_VALIDATION_DESCRIPTION: (.+)$/m)[1];

function previewFixture({ current = ownerPull, action = "labeled", triggerHead = head, statuses = [], failAt, gated = "true" } = {}) {
  const writes = [], removedLabels = [], outputs = {};
  const env = { REVIEW_GATED_CI: gated, ACTOR_PERMISSION: "admin", AUTHOR_PERMISSION: "admin", PREVIEW_LABEL: "deploy-test-image",
    POLICY_STATUS_CONTEXT: "PR test image policy", E2E_STATUS_CONTEXT: "Production image E2E", CI_STATUS_CONTEXT: "Repository CI",
    DEFERRED_VALIDATION_DESCRIPTION: deferredDescription, GITHUB_RUN_NUMBER: "10" };
  const context = { repo: { owner: "markhuangai", repo: "dense-mem" }, serverUrl: "https://github.com", runId: 10,
    payload: { action, label: { name: "deploy-test-image" }, pull_request: { ...current, head: { ...current.head, sha: triggerHead } } } };
  const repos = {
    getBranch: async () => ({ data: { commit: { sha: pull.base.sha } } }),
    compareCommitsWithBasehead: async () => ({ data: { status: "ahead" } }),
    getCommit: async () => ({ data: { commit: { committer: { date: "2026-09-16T00:00:00Z" } } } }),
    createCommitStatus: async (status) => { writes.push(status); statuses.push({ ...status, id: statuses.length + 1, creator: { login: "github-actions[bot]" } }); },
    listCommitStatusesForRef: "statuses",
  };
  if (failAt) repos[failAt] = async () => { throw new Error(`failed ${failAt}`); };
  const github = { rest: { repos, pulls: { get: async () => ({ data: current }) },
    issues: { removeLabel: async (label) => { removedLabels.push(label); } } },
  paginate: async (endpoint, input) => {
    assert.equal(endpoint, "statuses");
    assert.equal(input.ref, current.head.sha);
    return statuses;
  } };
  const core = { info() {}, setOutput: (name, value) => { outputs[name] = value; } };
  const run = (name, extraEnv = {}) => workflowScript(previewWorkflow, name)(github, context, core, { env: { ...env, ...extraEnv } },
    (path) => path.endsWith("workflow-events.cjs") ? events : policy);
  return { run, writes, removedLabels, outputs, context };
}

test("controller failure reports deferred CI without replacing another author's automatic CI", async () => {
  for (const current of [ownerPull, forkPull, pull]) {
    for (const failAt of ["getBranch", "compareCommitsWithBasehead", "getCommit"]) {
      const fixture = previewFixture({ current, failAt });
      await assert.rejects(fixture.run("Resolve current pull request state"), new RegExp(`failed ${failAt}`));
      assert.equal(fixture.removedLabels.length, 1);
      const deferred = current !== pull;
      assert.equal(fixture.outputs.report_ci, String(deferred));
      assert.equal(fixture.outputs.should_run_ci, undefined, "failed resolution must not authorize CI");
      const report = workflowValue(workflowJob(previewWorkflow, "resolve"), "report_ci", {
        steps: { resolve: { outputs: fixture.outputs } },
      });
      const reportEnv = workflowValue(workflowJob(previewWorkflow, "resolve-failure"), "REPORT_CI", {
        needs: { resolve: { outputs: { report_ci: report } } },
      });
      await fixture.run("Publish controller failure", { REPORT_CI: reportEnv });
      assert.deepEqual(fixture.writes.filter(status => status.state === "failure").map((status) => status.context), [
        "PR test image policy", "Production image E2E", ...(deferred ? ["Repository CI"] : []),
      ]);
      assert.ok(fixture.writes.filter(status => status.state === "failure").every((status) => status.sha === head));
    }
  }
});

test("both repository CI publishers require success and the reusable passed receipt on the expected head", async () => {
  const ciWorkflow = await readFile(new URL("../../.github/workflows/ci-pr.yml", import.meta.url), "utf8");
  for (const [workflow, job] of [[ciWorkflow, "report"], [validationWorkflow, "report-ci"]]) {
    const reporter = workflowJob(workflow, job);
    const run = workflowScript(reporter, "Publish repository CI result");
    for (const result of ["success", "failure", "skipped", "cancelled", ""]) {
      for (const passed of ["true", "false", ""]) {
        const values = { inputs: { head_sha: head }, needs: { resolve: { outputs: { head_sha: head } }, ci: { result, outputs: { passed } } } };
        const env = { CI_STATUS_CONTEXT: "Repository CI" };
        for (const name of ["EXPECTED_HEAD", "CI_RESULT", "CI_PASSED"]) env[name] = workflowValue(reporter, name, values);
        const writes = [];
        await run(ownedGithub(writes),
          { repo: { owner: "markhuangai", repo: "dense-mem" }, runId: 10, serverUrl: "https://github.com" }, {}, { env }, () => policy);
        assert.equal(writes.length, 1);
        assert.equal(writes[0].sha, head);
        assert.equal(writes[0].context, "Repository CI");
        assert.equal(writes[0].state, result === "success" && passed === "true" ? "success" : "failure");
        assert.equal(writes[0].target_url, `https://github.com/${repository}/actions/runs/10`);
      }
    }
  }
});

test("deferred placeholders preserve the latest started and terminal validation statuses", async () => {
  assert.equal(deferredDescription, "Awaiting repository-admin validation request.");
  const contexts = ["PR test image policy", "Production image E2E", "Repository CI"];
  for (const current of [ownerPull, forkPull]) {
    for (const existing of [null, { state: "pending", description: deferredDescription },
      { state: "pending", description: "Building the requested test image." },
      ...["success", "failure", "error"].map((state) => ({ state, description: deferredDescription }))]) {
      const statuses = contexts.flatMap((context) => existing ? [
        { id: 2, context, ...existing }, { id: 1, context, state: "pending", description: deferredDescription },
      ] : []);
      const fixture = previewFixture({ current, action: "synchronize", statuses });
      await fixture.run("Resolve current pull request state");
      const expected = !existing || (existing.state === "pending" && existing.description === deferredDescription) ? contexts : [];
      assert.deepEqual(fixture.writes.map((status) => status.context), expected);
      assert.ok(fixture.writes.every((status) => status.sha === head && status.state === "pending" && status.description === deferredDescription));
      assert.equal(fixture.outputs.should_build, "false");
      assert.equal(fixture.outputs.should_run_ci, undefined);
    }
    const mixed = previewFixture({ current, action: "synchronize", statuses: [
      { id: 3, context: "unrelated", state: "success" },
      { id: 2, context: "Production image E2E", state: "failure" },
      { id: 1, context: "PR test image policy", state: "success" },
    ] });
    await mixed.run("Resolve current pull request state");
    assert.deepEqual(mixed.writes.map((status) => status.context), ["Repository CI"]);
  }
});

test("coverage uses only the triggering checkout on main and manual trials", async () => {
  const shared = parseWorkflow(await readFile(new URL("../../.github/workflows/ci-shared.yml", import.meta.url), "utf8"));
  const planning = shared.jobs["coverage-plan"].steps;
  assert.deepEqual(planning.filter(step=>step.uses?.startsWith("actions/checkout")).map(step=>step.with.path), [".ci-policy"]);
  const plan = planning.find(step=>step.id==="plan");
  assert.match(plan.with.script, /coverageInputs\(.*repository.*source, lane\)/);
  for (const job of ["go-tests", "coverage", "coverage-merge"]) {
    const sources = shared.jobs[job].steps.filter(step => step.uses?.startsWith("actions/checkout") && step.with.path === ".ci-source");
    const active = event_name => sources.filter(step => !step.if || evaluateExpression(step.if, { github: { event_name } }));
    for (const event of ["push", "workflow_dispatch"]) {
      assert.deepEqual(active(event).map(step => step.with), [{ path: ".ci-source", "persist-credentials": false }]);
    }
    for (const event of ["pull_request", "pull_request_target"]) {
      assert.deepEqual(active(event).map(step => step.with.ref), ["${{ inputs.source-revision }}"]);
    }
    assert.deepEqual(active("workflow_run"), []);
  }
});

test("approved owner and fork CI handoffs preserve the resolved source through every shared checkout", async () => {
  const shared = parseWorkflow(await readFile(new URL("../../.github/workflows/ci-shared.yml", import.meta.url), "utf8"));
  const caller = workflowJob(validationWorkflow, "ci");
  const condition = caller.match(/^    if: (.+)$/m)[1];
  const shouldRun = new Function("inputs", `return (${condition});`);
  for (const current of [ownerPull, forkPull, pull]) {
    const fixture = previewFixture({ current });
    await fixture.run("Resolve current pull request state");
    const controller = parseWorkflow(previewWorkflow).jobs.validation;
    const reusableInputs = Object.fromEntries(Object.entries(controller.with).map(([key, value]) =>
      [key, evaluateExpression(value.slice(4, -3), { needs: { resolve: { outputs: fixture.outputs } } })]));
    assert.equal(reusableInputs.main_sha, pull.base.sha);
    const admittedMain = 'c'.repeat(40);
    const needs = { admit: { outputs: { main_sha: admittedMain } } };
    assert.equal(shouldRun(reusableInputs), current !== pull);
    const inputs = Object.fromEntries(["source-repository", "source-revision", "migration-base-ref"]
      .map((name) => [name, workflowValue(caller, name, { needs, inputs: reusableInputs })]));
    assert.deepEqual(inputs, { "source-repository": current.head.repo.full_name, "source-revision": head, "migration-base-ref": admittedMain });
    const planner = shared.jobs["coverage-plan"].steps.find(step=>step.id==="plan");
    const values = { inputs, github: { repository, sha: "e".repeat(40) } };
    assert.equal(evaluateExpression(planner.env.SOURCE_REPOSITORY.slice(4, -3), values), current.head.repo.full_name);
    assert.equal(evaluateExpression(planner.env.SOURCE.slice(4, -3), values), head);
    for (const name of ["npm-audit", "postgres-migrations", "quality", "go-tests", "coverage", "coverage-merge", "python"]) {
      const checkout = shared.jobs[name].steps.find(step=>step.uses?.startsWith("actions/checkout") && step.with.path!==".ci-policy");
      assert.equal(checkout.with.ref, "${{ inputs.source-revision }}");
      assert.equal(evaluateExpression(checkout.with.repository.slice(4, -3), values), current.head.repo.full_name);
      assert.equal(evaluateExpression(checkout.with.ref.slice(4, -3), values), head);
      assert.equal(checkout.with["persist-credentials"], false);
    }
    const stale = previewFixture({ current, triggerHead: "f".repeat(40) });
    await stale.run("Resolve current pull request state");
    assert.equal(shouldRun(stale.outputs), false);
    assert.deepEqual(stale.writes, []);
    assert.deepEqual(stale.removedLabels, []);
  }
  const migrations = shared.jobs["postgres-migrations"].steps.find((step) => step.env?.MIGRATION_BASE);
  assert.equal(migrations?.env.MIGRATION_BASE, "${{ inputs.migration-base-ref }}");
});

test("fork previews withhold the upstream Cloudflare token and require a verified contributor result", async () => {
  const e2e = workflowJob(validationWorkflow, "production-e2e");
  const condition = e2e.split("    if: >-\n")[1]?.split("    permissions:")[0]
    ?.trim().replace(/^\$\{\{\s*|\s*\}\}$/g, "");
  assert.ok(condition);
  const shouldRun = new Function("needs", "github", "inputs", `return (${condition});`);
  const needs = {
    resolve: { outputs: { should_build: "true", head_repository: repository } },
    build: { result: "success" }, publish: { result: "success" },
  };
  assert.equal(shouldRun({ ...needs, admit: { result: "success" } }, { repository }, { head_repository: repository }), true);
  assert.equal(shouldRun({ ...needs, admit: { result: "success" } }, { repository }, { head_repository: "contributor/dense-mem" }), false);

  const report = workflowScript(previewWorkflow, "Publish production E2E result");
  const writes = [];
  const github = ownedGithub(writes);
  const context = { repo: { owner: "markhuangai", repo: "dense-mem" }, serverUrl: "https://github.com", runId: 10 };
  for (const [source, e2eResult, forkResult, expected] of [
    [repository, "success", "failure", "success"],
    [repository, "failure", "success", "failure"],
    ["contributor/dense-mem", "skipped", "skipped", "failure"],
    ["contributor/dense-mem", "success", "failure", "failure"],
    ["contributor/dense-mem", "skipped", "success", "success"],
  ]) {
    const env = { IMAGE_PUBLISHED: "true", E2E_PASSED: String(e2eResult === "success"), FORK_E2E_RESULT: forkResult,
      EXPECTED_HEAD: head, SOURCE_REPOSITORY: source, E2E_STATUS_CONTEXT: "Production image E2E" };
    await report(github, context, {}, { env }, () => policy);
    const status = writes.at(-1);
    assert.equal(status.state, expected);
    assert.equal(status.sha, head);
    assert.equal(status.context, "Production image E2E");
    if (source !== repository) {
      assert.match(status.description, expected === "success" ? /Verified full fork/ : /no verified receipt/);
    }
  }
  assert.equal(writes.length, 5);
});

function ownedGithub(writes) {
  return { rest: { repos: { listCommitStatusesForRef: 'statuses', createCommitStatus: async status => { writes.push(status); } } },
    paginate: async () => ['Repository CI', 'PR test image policy', 'Production image E2E'].map(context => ({
      id: 1, context, state: 'pending', creator: { login: 'github-actions[bot]' },
      target_url: `https://github.com/${repository}/actions/runs/10`,
    })) };
}

test('incomplete queued validation closes only its owned pending contexts', async () => {
  const step = workflowScript(previewWorkflow, 'Report incomplete validation');
  const writes = [];
  const context = { repo: { owner: 'markhuangai', repo: 'dense-mem' }, serverUrl: 'https://github.com', runId: 10 };
  const github = ownedGithub(writes);
  github.paginate = async () => [
    { id: 1, context: 'PR test image policy', state: 'pending', creator: { login: 'github-actions[bot]' }, target_url: `https://github.com/${repository}/actions/runs/10` },
    { id: 2, context: 'Repository CI', state: 'success', creator: { login: 'github-actions[bot]' }, target_url: `https://github.com/${repository}/actions/runs/10` },
  ];
  await step(github, context, {}, { env: { EXPECTED_HEAD: head, REPORT_CI: 'true' } }, () => policy);
  assert.deepEqual(writes.map(value => value.context), ['PR test image policy']);
  assert.equal(writes[0].state, 'failure');
});


test('preview report rejects lost ownership without a receipt comment', async () => {
  const report = workflowScript(validationWorkflow, 'Publish attempt result');
  const writes = [], comments = [];
  const github = ownedGithub(writes);
  github.paginate = async () => [{ id: 2, context: 'PR test image policy', state: 'pending',
    creator: { login: 'github-actions[bot]' }, target_url: `https://github.com/${repository}/actions/runs/11` }];
  github.rest.issues = { createComment: async value => comments.push(value) };
  await assert.rejects(report(github, { repo: { owner: 'markhuangai', repo: 'dense-mem' }, runId: 10, serverUrl: 'https://github.com' }, {},
    { env: { EXPECTED_HEAD: head, PR_NUMBER: '42', BUILD_RESULT: 'success', PUBLISH_RESULT: 'success', POLICY_STATUS_CONTEXT: 'PR test image policy' } }, () => policy), /ownership changed/);
  assert.deepEqual(writes, []);
  assert.deepEqual(comments, []);
});

test('fork verification runs after independent CI failure when the image receipt is ready', () => {
  const condition = parseWorkflow(previewWorkflow).jobs['fork-production-e2e'].if.replace(/^\$\{\{\s*|\s*\}\}$/g, '');
  const evaluate = new Function('needs', 'github', 'always', 'cancelled', `return (${condition});`);
  const needs = { resolve: { outputs: { head_repository: 'contributor/dense-mem', should_build: 'true' } },
    validation: { result: 'failure', outputs: { image_published: 'true' } } };
  assert.equal(evaluate(needs, { repository }, () => true, () => false), true);
  needs.validation.outputs.image_published = 'false';
  assert.equal(evaluate(needs, { repository }, () => true, () => false), false);
});

test('every trusted status writer shares a short per-head lock outside heavy work', async () => {
  const workflows = [parseWorkflow(previewWorkflow), parseWorkflow(validationWorkflow),
    parseWorkflow(await readFile(new URL('../../.github/workflows/ci-pr.yml', import.meta.url), 'utf8'))];
  for (const workflow of workflows) {
    for (const [name, job] of Object.entries(workflow.jobs)) {
      const scripts = job.steps?.map(step => step.with?.script || '').join('\n') || '';
      if (!/createCommitStatus|publishOwnedStatus|admitValidation/.test(scripts)) continue;
      assert.match(job.concurrency?.group || '', /^pr-validation-status-\$\{\{ .*head(?:_sha|\.sha).* \}\}$/i, name);
      assert.equal(job.concurrency['cancel-in-progress'], false, name);
      assert.equal(job.concurrency.queue, 'max', name);
      assert.equal(job.uses, undefined, name);
    }
  }
  const fork = workflows[0].jobs['fork-production-e2e'];
  assert.doesNotMatch(fork.steps.map(step => step.with?.script || '').join('\n'), /publishOwnedStatus|createCommitStatus/);
});

test("approval joins source proof and image results while publication remains independent",async t=>{
  const workflow=parseWorkflow(validationWorkflow);
  assert.equal(workflow.on.workflow_call.inputs.should_run_ci.type,"string");
  const {ci,result,"production-e2e":image}=workflow.jobs;
  const route=(value,inputs)=>evaluateExpression(value.slice(3,-2),{github:{repository},inputs});
  assert.equal(route(ci.with["full-postgres"],{head_repository:repository}),true);
  assert.equal(route(ci.with["full-postgres"],{head_repository:"contributor/dense-mem"}),false);
  assert.equal(route(image.with.run_prechecks,{should_run_ci:"true"}),false);
  assert.equal(route(image.with.run_prechecks,{should_run_ci:"false"}),true);
  assert.ok(result.needs.includes("ci") && result.needs.includes("production-e2e"));
  const dir=await mkdtemp(join(tmpdir(),"validation-join-"));
  t.after(()=>rm(dir,{recursive:true,force:true}));
  const step=result.steps.find(s=>s.id==="result");
  for(const [i,[change,passed]] of [
    [{},true],[{SOURCE_PROOF:""},false],[{CI:"failure"},false],[{E2E:"failure"},false],
    [{RUN_CI:"false",CI:"skipped",SOURCE_PROOF:""},true],
    [{RUN_CI:"false",CI:"skipped",SOURCE_PROOF:"",E2E:"failure"},false],
  ].entries()){
    const output=join(dir,String(i));
    const run=spawnSync("bash",["-c",step.run],{env:{GITHUB_OUTPUT:output,ADMISSION:"success",
      PUBLICATION:"success",REPORT:"success",E2E:"success",CI:"success",RUN_CI:"true",SOURCE_PROOF:"verified",...change}});
    assert.equal(run.status,0);
    assert.equal(await readFile(output,"utf8"),"image_published=true\ne2e_passed="+passed+"\n");
  }
});
