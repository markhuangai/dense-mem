import proof from "../../scripts/postgres-proof.cjs";
import scheduler from "../../scripts/postgres-shards.cjs";
import matrix from "../../.github/scripts/postgres-matrix.cjs";
import assert from "node:assert/strict";
import { renameSync, chmodSync, cpSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, truncateSync, writeFileSync } from "node:fs";
import { execFileSync, spawnSync } from "node:child_process";
import { readFile } from "node:fs/promises";
import { join } from "node:path";
import { devNull, tmpdir } from "node:os";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { actionSteps, readWorkflow, runStep, workflowJob } from "./workflow_helpers.mjs";

const root = new URL("../../", import.meta.url);
const repositoryRoot = fileURLToPath(root);
const packageScript = join(repositoryRoot, "scripts", "go-packages.sh");
const coverageScript = join(repositoryRoot, "scripts", "coverage-report.sh");
const coverageGate = join(repositoryRoot, "scripts", "coverage-gate.mjs");
const isolatedGitEnvironment = Object.fromEntries(
  Object.entries(process.env).filter(([name]) => !name.startsWith("GIT_")),
);
isolatedGitEnvironment.GIT_CONFIG_GLOBAL = devNull;
isolatedGitEnvironment.GIT_CONFIG_NOSYSTEM = "1";

async function read(relativePath) {
  return readFile(new URL(relativePath, root), "utf8");
}

test("coverage reports use complete Go discovery and deduplicated profiles", async () => {
  const script = await read("scripts/coverage-report.sh");
  const ci = await read("scripts/ci-check.sh");
  const gate = await read("scripts/coverage-gate.mjs");
  const textlintIgnore = await read(".textlintignore");
  const workflow = await readWorkflow("ci-shared.yml");

  assert.match(script, /--transitional/);
  assert.match(script, /--complete/);
  assert.match(script, /-coverpkg=/);
  assert.match(script, /cmd\/e2e/);
  assert.match(script, /merge_profiles/);
  assert.doesNotMatch(ci, /conflict\/postgres/);
  assert.doesNotMatch(ci, /storage\/(neo4j|postgres|redis)/);
  assert.match(textlintIgnore, /coverage\/\*\*/);
  assert.match(textlintIgnore, /coverage\.out/);
  assert.match(script, /grep -v '\/cmd\/server\$'/);
  assert.doesNotMatch(script, /--tags evaluation/);
  const coverageJob = workflowJob(workflow, "coverage");
  runStep(coverageJob, "scripts/coverage-report.sh --planned-part");
  assert.equal(coverageJob.strategy["max-parallel"], 11);
  assert.equal(coverageJob.strategy.matrix,"${{ fromJSON(needs.coverage-plan.outputs.matrix) }}");
  const downloads = actionSteps(workflowJob(workflow, "coverage-merge"), "actions/download-artifact").filter(step=>step.with.pattern);
  assert.equal(downloads.length, 1);
  assert.deepEqual(downloads[0].with, {
    pattern: "go-coverage-*-${{ github.run_id }}-*",
    path: "coverage/artifacts",
    "merge-multiple": false,
  });
  assert.equal(downloads[0].with["github-token"], undefined);
  assert.equal(downloads[0].with["run-id"], undefined);
  const mergeJob = workflowJob(workflow, "coverage-merge");
  assert.deepEqual(mergeJob.needs, ["coverage-plan","coverage","coverage-proof"]);
  assert.equal(runStep(mergeJob, "--merge-planned").env.PG_PRODUCER_ATTEMPTS, "${{ needs.coverage-proof.outputs.attempts }}");
  assert.equal(mergeJob.if, "always() && !cancelled() && needs.coverage-proof.result == 'success'");
  assert.equal(runStep(mergeJob, "scripts/coverage-report.sh --merge-planned").env.COVERAGE_ARTIFACT_DIR, "${{ github.workspace }}/coverage/artifacts");
  const uploads = actionSteps(coverageJob, "actions/upload-artifact").filter(step=>step.with.name.startsWith("go-coverage"));
  assert.equal(uploads.length, 1);
  assert.equal(uploads[0].with.name, "go-coverage-${{ matrix.part }}-${{ github.run_id }}-${{ github.run_attempt }}");
  assert.equal(uploads[0].with.overwrite, undefined);
  assert.match(script, /total \* 10/);
  assert.match(ci, /coverage-gate\.mjs/);
  assert.match(gate, /covered \* 10/);
});

test("ordinary PR tests subtract only packages exercised by the trusted coverage driver", async t => {
  const { jobs } = await readWorkflow("ci-shared.yml");
  const job = jobs["go-tests"];
  const policy = name => jobs[name].steps.find(step => step.with?.path === ".ci-policy");
  assert.equal(job.defaults.run["working-directory"], ".ci-source");
  assert.deepEqual(policy("go-tests"), policy("coverage"));
  assert.ok(policy("go-tests") && !policy("go-tests").if);
  const root = mkdtempSync(join(tmpdir(), "go-pr-selection-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const trusted = join(root, ".ci-policy/scripts"), cwd = join(root, ".ci-source");
  for (const file of ["go-packages.sh", "go-coverage.cjs", "go-expanded.json", "postgres-proof.cjs",
    "postgres-shards.cjs", "postgres-coverage.json", "postgres-timing-seed.json"]) {
    writeFixture(trusted, file, readFixture(join(repositoryRoot, "scripts", file)));
  }
  chmodSync(join(trusted, "go-packages.sh"), 0o755);
  writeFixture(cwd, "go.mod", "module example.test/selection\n\ngo 1.26\n");
  for (const cmd of ["server", "demo-server"])
    writeFixture(cwd, "cmd/" + cmd + "/main.go", "package main\nfunc main() {}\n");
  writeFixture(cwd, "tests/integration/doc_test.go",
    'package integration\nimport "testing"\nfunc TestGuide(t *testing.T) {}\n');
  // The branch claims to cover the documentation checks. Its base does not.
  writeFixture(cwd, "scripts/go-coverage.cjs", 'console.log("example.test/selection/tests/integration");\n');
  writeFixture(cwd, "scripts/go-packages.sh", "#!/bin/sh\nexit 42\n");
  chmodSync(join(cwd, "scripts/go-packages.sh"), 0o755);
  const exercise = (event, expected) => {
    const env = { ...isolatedGitEnvironment, GITHUB_EVENT_NAME: event, RUNNER_TEMP: root };
    const output = execFileSync("bash", ["-c", runStep(job, "go test -timeout=").run], { cwd, env, encoding: "utf8" });
    assert.match(output, /ok\s+example\.test\/selection\/tests\/integration\b/);
    assert.deepEqual(readFixture(join(root, "plain")).trim().split("\n"), expected.map(s => "example.test/selection/" + s));
  };
  for (const event of ["pull_request", "pull_request_target"]) exercise(event, ["tests/integration"]);
  rmSync(join(trusted, "go-expanded.json"));
  rmSync(join(trusted, "go-coverage.cjs"));
  exercise("pull_request", ["cmd/server", "tests/integration"]);
});

function assertProxyCoverage(packageJSON) {
  assert.equal(typeof packageJSON.devDependencies?.c8, "string");
  assert.ok(packageJSON.devDependencies.c8.trim(), "c8 must be declared");
  assert.match(packageJSON.scripts["test:coverage"], /c8/);
}

test("maintenance coverage moves to support without including measurement cohorts", async () => {
  const script = await read("scripts/coverage-report.sh");
  const excluded = new RegExp(JSON.parse(await read("scripts/postgres-coverage.json")).skip);
  for (const name of ["TestOntologyMaintenanceCoalescingMeasurement", "TestOntologyMaintenanceRevalidationDiscoveryMeasurement"]) {
    assert.equal(excluded.test(name), true);
  }
  assert.equal(excluded.test("TestOntologyMaintenanceCoalescingMeasurementExtra"), false);
  assert.equal(excluded.test("TestOntologyMaintenanceRevalidationDiscoveryConcurrency"), true);
  assert.equal(excluded.test("TestOntologyMaintenanceParallelSchedulerFillsAvailableSlots"), true);
  assert.match(script, /postgres-support\.json/);
  const support = JSON.parse(await read("scripts/postgres-support.json"));
  assert.equal(support.parallel.run, "^TestOntologyMaintenance(Parallel|Revalidation).*$");
  assert.equal(support.parallel.skip, "^TestOntologyMaintenanceRevalidationDiscoveryMeasurement$");
});

test("browser and proxy coverage keep only bootstrap wrappers outside the inventory", async () => {
  const webPackage = JSON.parse(await read("web/package.json"));
  const webConfig = await read("web/vite.config.ts");
  const proxyPackage = JSON.parse(await read("packages/mcp-proxy/package.json"));
  const proxyIntegration = await read("packages/mcp-proxy/tests/proxy.integration.test.js");
  const workflow = await readWorkflow("ci-shared.yml");

  assert.equal(webPackage.scripts["test:coverage"], "vitest run --coverage");
  assert.match(webConfig, /provider: "v8"/);
  assert.match(webConfig, /all: true/);
  assert.match(webConfig, /src\/App\.test-helpers\.ts/);
  assert.match(webConfig, /src\/main\.tsx/);
  assert.match(webConfig, /src\/user\/main\.tsx/);
  assertProxyCoverage(proxyPackage);
  for (const version of ["13.1.0", "^13.1.0", "~13.1.0", "14.0.0-beta.1"]) {
    assertProxyCoverage({ ...proxyPackage, devDependencies: { ...proxyPackage.devDependencies, c8: version } });
  }
  for (const c8 of [undefined, "", " "]) {
    assert.throws(() => assertProxyCoverage({ ...proxyPackage, devDependencies: { c8 } }));
  }
  assert.match(proxyIntegration, /NODE_V8_COVERAGE/);
  const quality = workflowJob(workflow, "quality");
  runStep(quality, "npm run test:coverage --prefix web");
  runStep(quality, "npm run test:coverage --prefix packages/mcp-proxy");
});

test("Go coverage discovery keeps external tests, testless packages, and working-tree sources", (t) => {
  const fixture = mkdtempSync(join(tmpdir(), "dense-mem-coverage-discovery-"));
  t.after(() => rmSync(fixture, { recursive: true, force: true }));

  writeFixture(fixture, "go.mod", "module example.com/discovery\n\ngo 1.26\n");
  writeFixture(fixture, ".gitignore", "ignored/**\n");
  writeFixture(fixture, "cmd/server/main.go", "package main\nfunc main() {}\n");
  writeFixture(fixture, "cmd/eval-runner/main.go", "package main\nfunc main() {}\n");
  writeFixture(fixture, "internal/evalharness/eval.go", "package evalharness\n");
  writeFixture(fixture, "internal/testfixture/evaluation/fixture.go", "package evaluation\n");
  writeFixture(fixture, "cmd/internal/demo/postgres/cleanup.go", "package postgres\nfunc Cleanup() {}\n");
  writeFixture(fixture, "cmd/e2e/go.mod", "module example.com/discovery/cmd/e2e\n\ngo 1.26\n");
  writeFixture(fixture, "cmd/e2e/main.go", "package main\nfunc main() {}\n");
  writeFixture(fixture, "internal/storage/postgres/graphread/traversal.go", "package graphread\nfunc Traverse() {}\n");
  writeFixture(fixture, "internal/storage/postgres/lockadmission/admission.go", "package lockadmission\nfunc Admit() {}\n");
  writeFixture(fixture, "internal/example/postgres/adapter.go", "package postgres\nfunc Adapt() {}\n");
  writeFixture(fixture, "internal/with-tests/with.go", "package withtests\nfunc Value() int { return 1 }\n");
  writeFixture(fixture, "internal/with-tests/with_external_test.go", "package withtests_test\n");
  writeFixture(fixture, "internal/no-tests/no.go", "package notests\nfunc Value() int { return 1 }\n");
  writeFixture(fixture, "internal/integration-only/only_integration_test.go", "//go:build integration\n\npackage integrationonly\nimport \"testing\"\nfunc TestOnlyIntegration(t *testing.T) {}\n");
  writeFixture(fixture, "tests/integration/docs_test.go", "package integration\n");
  writeFixture(fixture, "tests/compose/other_test.go", "package compose_test\n");
  writeFixture(fixture, "tests/uat/fixture.go", "package fixture\n");
  writeFixture(fixture, "ignored/ignored.go", "package ignored\n");

  const gitOptions = { cwd: fixture, env: isolatedGitEnvironment };
  execFileSync("git", ["init", "-q"], gitOptions);
  execFileSync("git", ["config", "user.email", "coverage@example.test"], gitOptions);
  execFileSync("git", ["config", "user.name", "Coverage Fixture"], gitOptions);
  execFileSync("git", ["add", "."], gitOptions);
  execFileSync("git", ["commit", "-qm", "fixture"], gitOptions);
  writeFixture(fixture, "internal/working-tree/working.go", "package workingtree\nfunc Value() int { return 1 }\n");

  const complete = run("bash", [packageScript, "--coverage", "--root", fixture]);
  assert.equal(complete.status, 0, complete.stderr);
  assert.match(complete.stdout, /example\.com\/discovery\/internal\/with-tests/);
  assert.match(complete.stdout, /example\.com\/discovery\/internal\/no-tests/);
  assert.match(complete.stdout, /example\.com\/discovery\/internal\/working-tree/);
  const ordinary = run("bash", [packageScript, "--root", fixture]);
  assert.equal(ordinary.status, 0, ordinary.stderr);
  for (const result of [ordinary, complete]) {
    const packages = new Set(result.stdout.trim().split(/\r?\n/));
    for (const path of ["cmd/eval-runner", "internal/evalharness", "internal/testfixture/evaluation"]) {
      assert.ok(packages.has("example.com/discovery/" + path), path);
    }
  }
  assert.doesNotMatch(complete.stdout, /example\.com\/discovery\/cmd\/internal\/demo\/postgres/);
  assert.doesNotMatch(complete.stdout, /example\.com\/discovery\/internal\/storage\/postgres\/(graphread|lockadmission)/);
  assert.doesNotMatch(complete.stdout, /example\.com\/discovery\/internal\/example\/postgres/);
  assert.doesNotMatch(complete.stdout, /example\.com\/discovery\/cmd\/e2e/);
  assert.doesNotMatch(complete.stdout, /example\.com\/discovery\/internal\/integration-only/);
  assert.doesNotMatch(complete.stdout, /example\.com\/discovery\/tests\/uat/);
  assert.doesNotMatch(complete.stdout, /example\.com\/discovery\/ignored/);

  const production = run("bash", [packageScript, "--production", "--root", fixture]);
  assert.equal(production.status, 0, production.stderr);
  assert.doesNotMatch(production.stdout, /example\.com\/discovery\/cmd\/eval-runner/);
  assert.match(production.stdout, /example\.com\/discovery\/internal\/no-tests/);
  assert.doesNotMatch(production.stdout, /example\.com\/discovery\/internal\/integration-only/);

  const integration = run("bash", [packageScript, "--tags", "integration", "--root", fixture]);
  assert.equal(integration.status, 0, integration.stderr);
  assert.match(integration.stdout, /example\.com\/discovery\/internal\/integration-only/);

  for (const result of [ordinary, integration]) {
    assert.match(result.stdout, /^example\.com\/discovery\/tests\/integration$/m);
  }
  assert.doesNotMatch(ordinary.stdout, /\/tests\/compose$/m);
  for (const result of [production, complete]) {
    assert.doesNotMatch(result.stdout, /\/tests\/integration$/m);
  }

  const notIntegration = run("bash", [packageScript, "--tags", "notintegration", "--root", fixture]);
  assert.equal(notIntegration.status, 0, notIntegration.stderr);
  assert.doesNotMatch(notIntegration.stdout, /example\.com\/discovery\/internal\/integration-only/);

  writeFixture(
    fixture,
    "internal/integration-only/broken.go",
    "//go:build integration\n\npackage integrationonly\n\nimport (\n",
  );
  const brokenIntegration = run("bash", [packageScript, "--tags", "integration", "--root", fixture]);
  assert.notEqual(brokenIntegration.status, 0);
});

test("complete Go coverage deduplicates profiles and rejects exact thresholds", (t) => {
  const fixture = mkdtempSync(join(tmpdir(), "dense-mem-coverage-runner-"));
  t.after(() => rmSync(fixture, { recursive: true, force: true }));
  for (const file of ["coverage-report.sh","postgres-coverage.json","go-expanded.json","postgres-support.json","postgres-shards.cjs","postgres-timing-seed.json","postgres-proof.cjs"]) {
    writeFixture(fixture,"scripts/"+file,readFixture(join(repositoryRoot,"scripts",file)));
  }
  writeFixture(fixture, "scripts/ci-resource-report.mjs", readFixture(join(repositoryRoot, "scripts/ci-resource-report.mjs")));
  writeFixture(fixture, "scripts/go-packages.sh", readFixture(packageScript));
  chmodSync(join(fixture, "scripts/go-packages.sh"), 0o755);
  writeFixture(fixture, "fixture.go", "package fixture\n");
  mkdirSync(join(fixture, "cmd/e2e"), { recursive: true });
  const fakeGo = join(fixture, "go");
  writeFileSync(fakeGo, fakeGoScript());
  chmodSync(fakeGo, 0o755);

  const completeDir = join(fixture, "complete");
  const complete = runCoverage(fakeGo, completeDir, "--complete");
  assert.equal(complete.status, 1, complete.stderr);
  const merged = readFixture(join(completeDir, "go-complete.out"));
  assert.equal((merged.match(/^example\//gmu) || []).length, 7);
  assert.match(merged, /example\/evaluation\.go/);
  assert.match(merged, /example\/audit\.go:1\.1,1\.2 1 1/);
  assert.match(merged, /example\/root\.go:2\.1,2\.2 1 1/);
  assert.match(readFixture(join(completeDir, "go-postgres-complete.out")), /example\/audit\.go:1\.1,1\.2 1 1/);
  assert.match(readFixture(join(completeDir, "go-postgres-complete.out")), /example\/evidence-only\.go:1\.1,1\.2 1 1/);
  assert.match(readFixture(join(completeDir, "go-complete.txt")), /complete total: 6\/7 85\.7%/);

  for (const profile of ["ordinary", "parallel"]) {
    for (const flag of ["FAKE_SKIP_POSTGRES", "FAKE_EMPTY_POSTGRES"]) {
      const missingPostgres = runCoverage(fakeGo, join(fixture, flag, profile), "--complete", { [flag]: profile });
      assert.notEqual(missingPostgres.status, 0);
      assert.match(missingPostgres.stderr, new RegExp(`coverage profile is missing or empty: .*go-postgres-${profile}\\.raw`));
    }
  }
  for (const flag of ["FAKE_SKIP_AUDIT", "FAKE_EMPTY_AUDIT"]) {
    const missingAudit = runCoverage(fakeGo, join(fixture, flag), "--complete", { [flag]: "1" });
    assert.notEqual(missingAudit.status, 0);
    assert.match(missingAudit.stderr, /coverage profile is missing or empty: .*go-audit-complete\.raw/);
  }
  for (const flag of ["FAKE_SKIP_SESSION", "FAKE_EMPTY_SESSION"]) {
    const missingSession = runCoverage(fakeGo, join(fixture, flag), "--complete", { [flag]: "1" });
    assert.notEqual(missingSession.status, 0);
    assert.match(missingSession.stderr, /coverage profile is missing or empty: .*go-session-complete\.raw/);
  }
  for (const flag of ["FAKE_SKIP_EVIDENCE_ONLY", "FAKE_EMPTY_EVIDENCE_ONLY"]) {
    const missingScale = runCoverage(fakeGo, join(fixture, flag), "--complete", { [flag]: "1" });
    assert.notEqual(missingScale.status, 0);
    assert.match(missingScale.stderr, /coverage profile is missing or empty: .*go-evidence-only-complete\.raw/);
  }

  const exact = runCoverage(fakeGo, join(fixture, "exact"), "--transitional", { FAKE_COVERAGE_TOTAL: "90.0" });
  assert.equal(exact.status, 1, exact.stderr);
  const below = runCoverage(fakeGo, join(fixture, "below"), "--transitional", { FAKE_COVERAGE_TOTAL: "89.9" });
  assert.equal(below.status, 1);
});

test("browser and proxy coverage gates fail closed for missing, empty, and exact reports", (t) => {
  const fixture = mkdtempSync(join(tmpdir(), "dense-mem-browser-coverage-gate-"));
  t.after(() => rmSync(fixture, { recursive: true, force: true }));
  const writeReport = (name, value) => {
    const path = join(fixture, name);
    if (value !== undefined) writeFileSync(path, JSON.stringify(value));
    return path;
  };
  const exact = writeReport("exact.json", { total: { statements: { total: 10, covered: 9 } } });
  const empty = writeReport("empty.json", { total: { statements: { total: 0, covered: 0 } } });
  const passing = writeReport("passing.json", { total: { statements: { total: 11, covered: 10 } } });
  for (const label of ["browser", "MCP proxy"]) {
    assert.equal(run("node", [coverageGate, label, exact]).status, 1);
    assert.equal(run("node", [coverageGate, label, empty]).status, 1);
    assert.equal(run("node", [coverageGate, label, join(fixture, "missing.json")]).status, 1);
    assert.equal(run("node", [coverageGate, label, passing]).status, 0);
  }
});

function run(command, args, options = {}) {
  return spawnSync(command, args, {
    cwd: options.cwd,
    encoding: "utf8",
    env: { ...isolatedGitEnvironment, ...(options.env || {}) },
  });
}

function runCoverage(fakeGo, outputDir, mode, extraEnv = {}) {
  const fixture = join(fakeGo, "..");
  return run("bash", [join(fixture, "scripts/coverage-report.sh"), mode], {
    cwd: fixture,
    env: {
      ...fixtureGitEnvironment(fixture),
      PATH: `${join(fakeGo, "..")}:${process.env.PATH}`,
      COVERAGE_OUTPUT_DIR: outputDir,
      ...extraEnv,
    },
  });
}

function fixtureGitEnvironment(fixture) {
  const gitDir = execFileSync("git", ["rev-parse", "--absolute-git-dir"], { cwd: repositoryRoot, encoding: "utf8" }).trim();
  const index = join(gitDir, "index");
  const savedIndex = readFileSync(index);
  const env = { GIT_DIR: gitDir, GIT_WORK_TREE: fixture, GIT_INDEX_FILE: join(fixture, ".coverage-fixture-index"), GIT_OPTIONAL_LOCKS: "0" };
  const result = run("git", ["read-tree", "--empty"], { cwd: fixture, env });
  assert.equal(result.status, 0, result.stderr);
  assert.deepEqual(readFileSync(index), savedIndex);
  return env;
}

function writeFixture(rootPath, relativePath, contents) {
  const filePath = join(rootPath, relativePath);
  mkdirSync(join(filePath, ".."), { recursive: true });
  writeFileSync(filePath, contents);
}

function readFixture(filePath) {
  return readFileSync(filePath, "utf8");
}

function fakeGoScript() {
  return [
    "#!/usr/bin/env bash",
    "set -euo pipefail",
    'if [[ "$1" == build || "$1 $2" == "tool covdata" || "$1 $2" == "list -deps" ]]; then exec "$REAL_GO" "$@"; fi',
    "",
    "if [[ \"${1:-}\" == \"list\" ]]; then",
    "  printf '%s\\n' github.com/markhuangai/dense-mem/internal/conflict/postgres",
    "  exit 0",
    "fi",
    "",
    "if [[ \"${1:-}\" == \"tool\" && \"${2:-}\" == \"cover\" ]]; then",
    "  percent=\"${FAKE_COVERAGE_TOTAL:-60.0}\"",
    "  printf 'fake coverage\\ntotal: (statements) %s%%\\n' \"${percent}\"",
    "  exit 0",
    "fi",
    "",
    "profile=\"\"",
    "for argument in \"$@\"; do",
    "  case \"${argument}\" in",
    "    -coverprofile=*) profile=\"${argument#-coverprofile=}\" ;;",
    "  esac",
    "done",
    "if [[ -z \"${profile}\" ]]; then exit 0; fi",
    "if [[ \"${profile}\" == *go-postgres-ordinary.raw || \"${profile}\" == *go-postgres-parallel.raw ]]; then",
    "  [[ \"${DENSE_MEM_REPOSITORY_TESTCONTAINERS:-}\" == \"1\" ]] || exit 1",
    "  if [[ \"${profile}\" == *go-postgres-${FAKE_SKIP_POSTGRES:-none}.raw ]]; then exit 0; fi",
    "fi",
    "if [[ \"${profile}\" == *go-evidence-only-complete.raw ]]; then",
    "  [[ \"${DENSE_MEM_REPOSITORY_TESTCONTAINERS:-}\" == \"1\" ]] || exit 1",
    "  if [[ \"${FAKE_SKIP_EVIDENCE_ONLY:-}\" == \"1\" ]]; then exit 0; fi",
    "fi",
    "if [[ \"${profile}\" == *go-audit-complete.raw ]]; then",
    "  [[ \"${DENSE_MEM_REPOSITORY_TESTCONTAINERS:-}\" == \"1\" ]] || exit 1",
    "  if [[ \"${FAKE_SKIP_AUDIT:-}\" == \"1\" ]]; then exit 0; fi",
    "fi",
    "if [[ \"${profile}\" == *go-session-complete.raw ]]; then",
    "  [[ \"${DENSE_MEM_REPOSITORY_TESTCONTAINERS:-}\" == \"1\" && \"${DENSE_MEM_REQUIRE_POSTGRES_TESTS:-}\" == \"1\" ]] || exit 1",
    "  if [[ \"${FAKE_SKIP_SESSION:-}\" == \"1\" ]]; then exit 0; fi",
    "fi",
    "mkdir -p \"$(dirname \"${profile}\")\"",
    "{",
    "  printf 'mode: atomic\\n'",
    "  case \"${profile}\" in",
    "    *go-root-complete.raw|*coverage.out)",
    "      if [[ -n \"${FAKE_ROOT_PROFILE:-}\" ]]; then cat \"$FAKE_ROOT_PROFILE\"; exit 0; fi",
    "      printf 'example/evaluation.go:1.1,1.2 1 1\\n'",
    "      printf 'example/evaluation.go:2.1,2.2 1 0\\n'",
    "      printf 'example/root.go:1.1,1.2 1 1\\n'",
    "      printf 'example/root.go:1.1,1.2 1 0\\n'",
    "      printf 'example/root.go:2.1,2.2 1 0\\n'",
    "      ;;",
    "    *go-e2e-complete.raw)",
    "      printf 'example/e2e.go:1.1,1.2 1 1\\n'",
    "      ;;",
    "    *go-postgres-ordinary.raw|*go-postgres-parallel.raw)",
    "      if [[ \"${profile}\" != *go-postgres-${FAKE_EMPTY_POSTGRES:-none}.raw ]]; then",
    "        printf 'example/root.go:2.1,2.2 1 1\\n'",
    "        printf 'example/evaluation.go:1.1,1.2 1 1\\n'",
    "      fi",
    "      ;;",
    "    *go-audit-complete.raw)",
    "      if [[ \"${FAKE_EMPTY_AUDIT:-}\" != \"1\" ]]; then",
    "        printf 'example/audit.go:1.1,1.2 1 1\\n'",
    "        printf 'example/root.go:2.1,2.2 1 0\\n'",
    "      fi",
    "      ;;",
    "    *go-evidence-only-complete.raw)",
    "      if [[ \"${FAKE_EMPTY_EVIDENCE_ONLY:-}\" != \"1\" ]]; then",
    "        printf 'example/evidence-only.go:1.1,1.2 1 1\\n'",
    "      fi",
    "      ;;",
    "    *go-session-complete.raw)",
    "      if [[ \"${FAKE_EMPTY_SESSION:-}\" != \"1\" ]]; then",
    "        printf 'example/root.go:2.1,2.2 1 1\\n'",
    "      fi",
    "      ;;",
    "  esac",
    "} > \"${profile}\"",
  ].join("\n") + "\n";
}

function writeStartupCommands(fixture) {
  for (const name of ["server", "demo-server"]) {
    writeFixture(fixture, "cmd/"+name+"/main.go",
      'package main\nimport "os"\nvar quit=os.Exit\nfunc main() { quit(1) }\n');
  }
  writeFixture(fixture, "cmd/demo-server/main_test.go",
    'package main\nimport "testing"\nfunc TestDemo(t *testing.T) { quit=func(int) {}; main() }\n');
}

test("planned core compacts repeated root spans before sealing and still rejects unsafe profiles", (t) => {
  const fixture = mkdtempSync(join(tmpdir(), "dense-mem-core-coverage-"));
  t.after(() => rmSync(fixture, { recursive: true, force: true }));
  writeFixture(fixture, "go.mod", "module example.com/fixture\n\ngo 1.26\n");
  writeStartupCommands(fixture);
  writeFixture(fixture, "fixture.go", "package fixture\n");
  writeFixture(fixture, "go", fakeGoScript());
  chmodSync(join(fixture, "go"), 0o755);
  const source = execFileSync("git", ["rev-parse", "HEAD"], { cwd: repositoryRoot, encoding: "utf8" }).trim();
  const input = join(fixture, "input");
  const env = { ...fixtureGitEnvironment(fixture), PATH: fixture + ":" + process.env.PATH, PG_TEST_ROOT: fixture,
    PG_PART: "core", PG_PLAN_FILE: join(fixture, "plan.json"), GITHUB_RUN_ID: "123", GITHUB_RUN_ATTEMPT: "1",
    REAL_GO: join(execFileSync("go", ["env", "GOROOT"], {encoding:"utf8"}).trim(), "bin/go"),
    PG_START_MS: String(Date.now()), FAKE_ROOT_PROFILE: input };
  const produce = (lane, dir) => {
    const plan = { lane, source, run: "123", issued: 1, image: "", environment:proof.environment,
      policy:proof.policyDigest(), rows: [], workers: [{ part: "core", stages: [] }] };
    writeFileSync(env.PG_PLAN_FILE, JSON.stringify(plan));
    const result = run("bash", [coverageScript, "--planned-part", "core"], { cwd: fixture, env: {
      ...env, PG_LANE: lane, PG_PLAN_HASH: scheduler.digest(plan), COVERAGE_OUTPUT_DIR: dir,
    } });
    return { plan, result };
  };

  const mode = "mode: atomic\n";
  const hit = "example.com/fixture/internal/crosspackage/coverage.go:10.1,20.9 3 ";
  const miss = "example.com/fixture/internal/testless/value.go:1.1,1.9 2 0\n";
  const repeated = (hit + "0\n").repeat(16384);
  writeFileSync(input, hit + "2\n" + miss + hit + "17\n");
  for (let size = 0; size <= 64 * 1024 * 1024; size += repeated.length) writeFileSync(input, repeated, { flag: "a" });
  const dir = join(fixture, "combined");
  const { plan, result } = produce("combined", dir);
  assert.equal(result.status, 0, result.stderr);
  const core = join(dir, "core");
  const root = join(core, "go-root-complete.raw");
  assert.equal(readFixture(root), mode + hit + "17\n" + miss);
  const verify = () => proof.sealedProfiles(plan, "core", core, source + "\n123\n1\n");
  assert.equal(verify(), JSON.parse(readFixture(join(core, "receipt.json"))).profiles);
  writeFileSync(root, mode + hit + "0\n" + miss);
  assert.throws(verify, /checksum mismatch/);
  truncateSync(root, 64 * 1024 * 1024 + 1);
  assert.throws(verify, /unsafe profile/);
  rmSync(root);
  symlinkSync(input, root);
  assert.throws(verify, /unsafe profile/);

  writeFileSync(input, hit + "3\n" + hit + "7\n" + miss);
  const small = join(fixture, "instrumented");
  const instrumented = produce("instrumented", small);
  assert.equal(instrumented.result.status, 0, instrumented.result.stderr);
  assert.equal(readFixture(join(small, "core/go-root-complete.raw")), mode + hit + "7\n" + miss);
  writeFileSync(input, hit + "3\ntruncated\n");
  const invalid = produce("combined", join(fixture, "malformed")).result;
  assert.notEqual(invalid.status, 0);
  assert.match(invalid.stderr, /invalid Go coverage span/);
});

test("real Go coverage parts retain cross-package and testless execution and reject stale artifacts", { timeout: 300000 }, (t) => {
  const fixture = mkdtempSync(join(tmpdir(), "dense-mem-real-coverage-"));
  t.after(() => rmSync(fixture, { recursive: true, force: true }));
  for (const file of ["coverage-report.sh","postgres-coverage.json","go-expanded.json","postgres-support.json","postgres-shards.cjs","postgres-timing-seed.json","postgres-proof.cjs"]) {
    writeFixture(fixture,"scripts/"+file,readFixture(join(repositoryRoot,"scripts",file)));
  }
  writeFixture(fixture, "scripts/ci-resource-report.mjs", readFixture(join(repositoryRoot, "scripts/ci-resource-report.mjs")));
  writeFixture(fixture, "scripts/go-packages.sh", readFixture(packageScript));
  chmodSync(join(fixture, "scripts/go-packages.sh"), 0o755);
  writeFixture(fixture, "go.mod", "module example.com/fixture\n\ngo 1.26\n");
  writeFixture(fixture, "internal/example/value.go", "package example\nfunc Choose(value bool) int { if value { return 1 }; return 2 }\n");
  writeFixture(fixture, "internal/example/value_test.go", 'package example\nimport "testing"\nfunc TestCore(t *testing.T) { if Choose(false) != 2 { t.Fatal("wrong branch") } }\n');
  writeFixture(fixture, "internal/example/evaluation.go", "package example\nfunc Evaluation() int { return 99 }\n");
  writeFixture(fixture, "internal/example/evaluation_test.go", 'package example\nimport "testing"\nfunc TestEvaluation(t *testing.T) { if Evaluation() != 99 { t.Fatal("evaluation") } }\n');
  writeFixture(fixture, "internal/testless/value.go", "package testless\nfunc Value() int { return 7 }\n");
  writeFixture(fixture, "internal/decisiononly/value.go", "package decisiononly\nfunc Workflow() int { return 11 }\nfunc Settings() int { return 13 }\n");
  writeFixture(fixture, "internal/diagnosticonly/value.go", "package diagnosticonly\nfunc FailureCapture() int { return 17 }\nfunc AssessmentWitness() int { return 19 }\n");
  writeFixture(fixture, "internal/parallelonly/value.go", "package parallelonly\nfunc Value() int { return 23 }\n");
  writeFixture(fixture, "internal/semanticonly/value.go", "package semanticonly\nfunc Hierarchy() int { return 27 }\nfunc Publication() int { return 29 }\n");
  writeFixture(fixture, "internal/transferonly/value.go", "package transferonly\nfunc Consent() int { return 31 }\n");
  const targets = {
    "internal/topics/postgres": ["TestOntologyMaintenanceCohort", "TestOntologyCoverageFailureWitnesses", "TestOntologyMaintenanceParallelClaimsAndLimits", "TestOntologyMaintenanceParallelSchedulerExecution", "TestOntologyMaintenanceRevalidationRecovery", "TestOntologyManagementTopicPublication", "TestOntologyManagementTopicDependencies", "TestOntologyManagementTopicRollbackAndPins", "TestOntologyManagementTopicRacesAndIsolation"],
    "internal/transfer/postgres": ["TestTeamTransferPrivacyConsent"],
    "internal/storage/postgres": ["TestEvidenceOnlyPostgresUpgrade"],
    "cmd/internal/migrationapp": ["TestEvidenceOnlyPostgresMigrationDiagnostics"],
    "internal/recall/postgres": ["TestEvidenceOnlyPostgresTopics", "TestRecallAccuracyCohort"],
    "internal/trace/postgres": ["TestEvidenceOnlyPostgresTrace"],
    "internal/privacy/postgres": ["TestEvidenceOnlyPostgresPrivacy"],
    "internal/operations/postgres": ["TestEvidenceOnlyPostgresTelemetry"],
    "cmd/internal/serverapp": ["TestServerLifecycleCore", "TestOAuthASServerCompositionIntegration", "TestOntologyFailureCapturePersistsAtInfoAndScopesControlReads", "TestOntologySemanticPublicationLogOnlyDiagnostics", "TestEvidenceOnlyPostgresIntake", "TestRunnerCampaignConditionsAndCapture", "TestRunnerSeedLogicalRestoreMigrationAndCredentialIdentity", "TestRememberEvaluationImporterAdmission"],
    "cmd/eval-runner": ["TestRuntimeLogDockerFixture", "TestBootstrapSeedIdentityAndCredentialRejection"],
    "internal/service": ["TestAuditFixture"],
    "internal/http": ["TestOAuthASDiscoveryAndAuthorizationCodeFlowIntegration", "TestSSOOIDCCallbackSkipsArchivedTeamMappingIntegration", "TestMCPConnectionCutoverHistoricalOAuthStateIntegration"],
    "internal/knowledge/postgres": ["TestSessionFixture", "TestDecisionWorkflowFixture", "TestEvidenceOnlyPostgresSession"],
    "internal/settings": ["TestDecisionSettingsFixture", "TestSettingsControlPortalPositiveAndDurableAudit", "TestPublicBaseURLCutoverControlAndDestinationGuard"],
  };
  for (const [directory, names] of Object.entries(targets)) {
    const buildTag = directory === "cmd/eval-runner" ? "" : "//go:build integration\n\n";
    writeFixture(fixture, `${directory}/value.go`, buildTag + 'package fixture\nimport ("example.com/fixture/internal/example"; "example.com/fixture/internal/testless")\nfunc Value() int { return example.Choose(true) + testless.Value() }\n');
    const decisionImport = names.some((name) => name.startsWith("TestDecision")) ? '; "example.com/fixture/internal/decisiononly"' : "";
    const diagnosticImport = names.some((name) => name.startsWith("TestOntologyCoverage") || name.startsWith("TestOntologyFailureCapture")) ? '; "example.com/fixture/internal/diagnosticonly"' : "";
    const parallelImport = names.some((name) => name.startsWith("TestOntologyMaintenanceParallel")) ? '; "example.com/fixture/internal/parallelonly"' : "";
    const semanticImport = names.some((name) => (name.startsWith("TestOntologySemantic") || name.startsWith("TestOntologyManagementTopic"))) ? '; "example.com/fixture/internal/semanticonly"' : "";
    const transferImport = names.some((name) => name.startsWith("TestTeamTransfer")) ? '; "example.com/fixture/internal/transferonly"' : "";
    const tests = names.map((name) => {
      let expression = name.includes("DecisionSettings") ? "decisiononly.Settings() != 13" : name.includes("DecisionWorkflow") ? "decisiononly.Workflow() != 11" : "Value() != 8";
      if (name === "TestOntologyCoverageFailureWitnesses") expression = "diagnosticonly.AssessmentWitness() != 19";
      if (name === "TestOntologyFailureCapturePersistsAtInfoAndScopesControlReads") expression = "diagnosticonly.FailureCapture() != 17";
      if (name.startsWith("TestOntologyManagementTopic")) expression = "semanticonly.Hierarchy() != 27";
      if (name === "TestOntologySemanticPublicationLogOnlyDiagnostics") expression = "semanticonly.Publication() != 29";
      if (name.startsWith("TestOntologyMaintenanceParallel")) expression = "parallelonly.Value() != 23";
      if (name.startsWith("TestTeamTransfer")) expression = "transferonly.Consent() != 31";
      return `func ${name}(t *testing.T) { record(t); if ${expression} { t.Fatal("cross-package execution") } }`;
    });
    const record = `func record(t *testing.T) {
      t.Helper()
      file, err := os.OpenFile(os.Getenv("COVERAGE_SELECTION_LOG"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
      if err != nil { t.Fatal(err) }
      _, writeErr := file.WriteString(t.Name()+"\\n")
      closeErr := file.Close()
      if writeErr != nil { t.Fatal(writeErr) }
      if closeErr != nil { t.Fatal(closeErr) }
      if os.Getenv("COVERAGE_FAILURE_TEST") == t.Name() { t.Fatal("requested fixture failure") }
    }`;
    writeFixture(fixture, `${directory}/value_test.go`, `//go:build integration\n\npackage fixture\nimport ("os"; "testing"${decisionImport}${diagnosticImport}${parallelImport}${semanticImport}${transferImport})\n${record}\n${tests.join("\n")}\n`);
  }
  writeFixture(fixture, "cmd/e2e/go.mod", "module example.com/fixture/cmd/e2e\n\ngo 1.26\n");
  writeFixture(fixture, "cmd/e2e/value.go", "package e2e\nfunc Value() int { return 3 }\n");
  writeFixture(fixture, "cmd/e2e/value_test.go", 'package e2e\nimport "testing"\nfunc TestNested(t *testing.T) { if Value() != 3 { t.Fatal("nested") } }\n');
  writeStartupCommands(fixture);
  const outputDir = join(fixture, "coverage");
  const selectionLog = join(fixture, "selection.log");
  const env = { ...fixtureGitEnvironment(fixture), COVERAGE_OUTPUT_DIR: outputDir, COVERAGE_SELECTION_LOG: selectionLog, GITHUB_RUN_ID: "123", GITHUB_RUN_ATTEMPT: "1" };
  const script = join(fixture, "scripts/coverage-report.sh");
  const coverage = (...args) => run("bash", [script, ...args], { cwd: fixture, env });
  const requirePass = (result) => assert.equal(result.status, 0, result.stdout + result.stderr);
  requirePass(coverage("--complete-part", "core"));
  const core = readFixture(join(outputDir, "core/go-root-complete.raw"));
  assert.match(core, /fixture\/internal\/testless\/value.go:[^\n]+ 0/m);
  assert.notEqual(coverage("--merge-complete").status, 0);
  for (const name of ["go-evidence-only-complete.raw", "go-audit-complete.raw", "go-session-complete.raw"]) {
    writeFixture(outputDir, `postgres/${name}`, "mode: atomic\nexample.com/unused.go:1.1,1.2 1 0\n");
  }
  requirePass(coverage("--complete-part", "postgres"));
  assert.deepEqual(readFixture(selectionLog).trim().split("\n").sort(), Object.values(targets).flat().sort());
  assert.match(readFixture(join(outputDir, "postgres/go-postgres-complete.raw")), /fixture\/internal\/testless\/value.go:[^\n]+ [1-9]/m);
  assert.match(readFixture(join(outputDir, "postgres/go-postgres-complete.raw")), /fixture\/internal\/parallelonly\/value.go:[^\n]+ 0$/m);
  assert.match(readFixture(join(outputDir, "core/postgres-support/go-postgres-parallel.raw")), /fixture\/internal\/parallelonly\/value.go:[^\n]+ [1-9][0-9]*$/m);
  assert.match(readFixture(join(outputDir, "core/postgres-support/profiles.sha256")), /go-postgres-parallel.raw/);
  assert.match(readFixture(join(outputDir, "postgres/go-postgres-complete.raw")), /fixture\/internal\/transferonly\/value.go:[^\n]+ [1-9]/m);
  for (const line of [2, 3]) assert.match(readFixture(join(outputDir, "postgres/go-postgres-complete.raw")), new RegExp(`fixture/internal/diagnosticonly/value.go:${line}\\.[^\\n]+ [1-9]`, "m"));
  assert.doesNotMatch(readFixture(join(outputDir, "postgres/profiles.sha256")), /go-(audit|session|evidence-only)-complete/);
  for (const line of [2, 3]) assert.match(readFixture(join(outputDir, "core/postgres-support/go-session-complete.raw")), new RegExp(`fixture/internal/decisiononly/value.go:${line}\\.[^\\n]+ [1-9]`, "m"));
  requirePass(coverage("--merge-complete"));
  assert.match(readFixture(join(outputDir, "go-complete.txt")), /100\.0%/);
  for (const line of [2, 3]) assert.match(readFixture(join(outputDir, "postgres/go-postgres-complete.raw")), new RegExp(`fixture/internal/semanticonly/value.go:${line}\\.[^\\n]+ [1-9]`, "m"));
  for (const [name, part] of [["TestOntologyMaintenanceCohort", "postgres"], ["TestOntologyMaintenanceParallelClaimsAndLimits", "postgres-support"], ["TestOntologyMaintenanceRevalidationRecovery", "postgres-support"], ["TestOntologySemanticPublicationLogOnlyDiagnostics", "postgres"]]) {
    const failed = run("bash", [script, "--complete-part", part], { cwd: fixture, env: { ...env, COVERAGE_FAILURE_TEST: name } });
    assert.notEqual(failed.status, 0);
    assert.match(failed.stdout + failed.stderr, /requested fixture failure/);
    assert.notEqual(coverage("--merge-complete").status, 0);
  }
  requirePass(coverage("--complete-part", "postgres-support"));
  requirePass(coverage("--complete-part", "postgres"));
  requirePass(coverage("--merge-complete"));
  const sourceSHA=execFileSync("git",["rev-parse","HEAD"],{cwd:repositoryRoot,encoding:"utf8"}).trim();
  const driverFiles=["postgres-coverage.json","go-expanded.json","postgres-support.json","postgres-proof.cjs","postgres-shards.cjs","postgres-timing-seed.json","coverage-report.sh"];
  for (const name of driverFiles) renameSync(join(fixture,"scripts",name),join(fixture,name));
  const selector=join(fixture,"scripts/postgres-coverage.json");
  writeFileSync(selector,'{"packages":[]}');
  assert.throws(()=>matrix.coverageRows(fixture),/selection policy differs/);
  rmSync(selector);
  const rows=matrix.coverageRows(fixture);
  const plan={...scheduler.schedule("coverage",rows),source:sourceSHA,run:"123",image:""};
  const planned=join(fixture,"planned"), artifactsDir=join(planned,"artifacts"),planFile=join(fixture,"plan.json");
  writeFileSync(planFile,JSON.stringify(plan));
  const plannedEnv={...env,PG_TEST_ROOT:fixture,PG_PLAN_FILE:planFile,PG_PLAN_HASH:scheduler.digest(plan),PG_LANE:"coverage",
    COVERAGE_SELECTION_LOG:join(fixture,"planned.log"),COVERAGE_OUTPUT_DIR:planned};
  const produce=(part,attempt)=> {
    const result=run("bash",[coverageScript,"--planned-part",part],{cwd:fixture,env:{...plannedEnv,PG_PART:part,GITHUB_RUN_ATTEMPT:String(attempt)}});
    requirePass(result);
    const target=join(artifactsDir,`go-coverage-${part}-123-${attempt}`);
    cpSync(join(planned,part.split("-")[0]),target,{recursive:true});
    return target;
  };
  for (const args of [["--planned-part","core"],["--planned-part","postgres-0"],["--merge-planned"]]) {
    const missing=run("bash",[coverageScript,...args],{cwd:repositoryRoot,env:{...plannedEnv,PG_PART:args[1]||"",PG_PLAN_FILE:join(fixture,"absent")}});
    assert.notEqual(missing.status,0);
    assert.match(missing.stderr,/absent/);
  }
  for (const {part} of plan.workers) produce(part,2);
  assert.deepEqual(readFixture(plannedEnv.COVERAGE_SELECTION_LOG).trim().split("\n").sort(),Object.values(targets).flat().sort());
  const attempts=Object.fromEntries(plan.workers.map(w=>[w.part,2]));
  const mergePlanned=()=>run("bash",[coverageScript,"--merge-planned"],{cwd:fixture,env:{...plannedEnv,
    PG_PRODUCER_ATTEMPTS:JSON.stringify(attempts),GITHUB_RUN_ATTEMPT:"10",COVERAGE_ARTIFACT_DIR:artifactsDir}});
  requirePass(mergePlanned());
  const blocks=dir=>readFixture(join(dir,"go-complete.out")).trim().split("\n").slice(1).map(line=>line.replace(/ [1-9]\d*$/," 1")).sort();
  assert.deepEqual(blocks(planned),blocks(outputDir));
  assert.equal(readFixture(join(planned,"go-complete.txt")).split("complete total:").at(-1),readFixture(join(outputDir,"go-complete.txt")).split("complete total:").at(-1));
  // Drive one group through the real precheck runner and transfer its stopped
  // output locally. The other four groups use coverage-only Go batches.
  const modern=join(fixture,"combined"), archive=join(modern,"artifacts");
  const registrySource="internal/service/value_integration_test.go";
  renameSync(join(fixture,"internal/service/value_test.go"),join(fixture,registrySource));
  const id="service/TestAuditFixture";
  writeFixture(fixture,"scripts/e2e-db-cases/service.json",JSON.stringify({version:1,capability:"service",cases:[
    {id,package:"./internal/service",run:"^TestAuditFixture$",phase:"precheck",source:registrySource},
    ...Object.entries(targets).filter(([dir])=>dir!=="internal/service").flatMap(([dir,names])=>
      names.map(name=>({id:"fixture/"+name,package:"./"+dir,run:"^"+name+"$",phase:"scenario",
        scenario:"fixture",source:dir+"/value_test.go"}))),
  ]}));
  const joined=scheduler.joinInventory(scheduler.readRegistry(fixture),matrix.profileRows(fixture));
  const workers=[{part:"core",stages:[]},{part:"source-0",stages:[[id]]},
    {part:"postgres-0",stages:[joined.filter(r=>r.coverageOnly).map(r=>r.id)]}];
  const combined={lane:"combined",runner:scheduler.SOURCE_RUNNER,workers,rows:joined,issued:1,source:sourceSHA,
    environment:proof.environment,policy:proof.policyDigest(),run:"123",image:""};
  const combinedEnv={...plannedEnv,PG_LANE:"combined",PG_START_MS:String(Date.now()),PG_PLAN_FILE:join(fixture,"combined.json"),
    PG_PLAN_HASH:scheduler.digest(combined),COVERAGE_OUTPUT_DIR:modern,COVERAGE_SELECTION_LOG:join(fixture,"combined.log")};
  writeFileSync(combinedEnv.PG_PLAN_FILE,JSON.stringify(combined));
  const artifact=part=>join(archive,`go-coverage-${part}-123-1`);
  const produceCombined = part => {
    requirePass(run("bash",[coverageScript,"--planned-part",part],{cwd:fixture,env:{...combinedEnv,PG_PART:part}}));
    cpSync(join(modern,part.split("-")[0]),artifact(part),{recursive:true});
  };
  for (const part of ["core","postgres-0"]) produceCombined(part);
  const sourceDir=artifact("source-0");
  mkdirSync(sourceDir);
  const runnerEnv={...combinedEnv,PG_PART:"source-0",PG_RUNNER:combined.runner};
  const runner=`set -euo pipefail
export DENSE_MEM_PG_PROFILES="$(node "$1/scripts/postgres-proof.cjs" profiles "$3")"
export DENSE_MEM_PG_COVERPKG="$(bash scripts/go-packages.sh --coverage | grep -v '/cmd/server$' | paste -sd,)"
{ go -C "$1/cmd/e2e" run . --root "$PWD" --phase precheck --case "$3" 2>&1 &&
  echo '{"event":"postgres_stage_cleanup","outcome":"passed"}'; } | node "$1/scripts/postgres-proof.cjs" collect "$2"
mv postgres-profiles/*.raw "$2"
node "$1/scripts/postgres-proof.cjs" seal "$2"`;
  requirePass(run("bash",["-c",runner,"fixture",repositoryRoot,sourceDir,id],{cwd:fixture,env:runnerEnv}));
  const mergeCombined=()=>run("bash",[coverageScript,"--merge-planned"],{cwd:fixture,env:{...combinedEnv,
    PG_PRODUCER_ATTEMPTS:JSON.stringify(Object.fromEntries(workers.map(w=>[w.part,1]))),COVERAGE_ARTIFACT_DIR:archive}});
  requirePass(mergeCombined());
  const historical = raw => raw.replace(/^.*\/cmd\/server\/main.go:.*\n/gm, "");
  assert.equal(historical(readFixture(join(artifact("core"), "go-root-complete.raw"))), readFixture(join(outputDir, "go-root-complete.out")));
  assert.match(readFixture(join(modern,"go-shipped.out")),/cmd\/server\/main.go:.* [1-9]/);
  assert.deepEqual(readFixture(combinedEnv.COVERAGE_SELECTION_LOG).trim().split("\n").sort(),Object.values(targets).flat().sort());
  const support="core/postgres-support/go-";
  for (const [old,part,file] of [
    ["core/go-root-complete","core","go-root-complete"],["core/go-e2e-complete","core","go-e2e-complete"],
    ["postgres/go-postgres-complete","postgres-0","ordinary"],[support+"evidence-only-complete","postgres-0","evidence_only"],
    [support+"audit-complete","source-0","audit"],[support+"session-complete","postgres-0","session"],
    [support+"postgres-parallel","postgres-0","parallel"]]) {
    proof.compareProfiles(readFixture(join(outputDir,old+".raw")),historical(readFixture(join(artifact(part),file+".raw"))));
  }
  proof.compareProfiles(readFixture(join(outputDir,"go-complete.out")),readFixture(join(modern,"go-complete.out")));
  // Only the shipped inventory includes cmd/server. With eight statements
  // in main, one in demo and one uncalled, the older gate still passes.
  const entry=join(fixture,"cmd/server/main.go");
  const originalMain=readFixture(entry);
  writeFileSync(entry, originalMain.replace("quit(1)", "_ = 0; ".repeat(7)+"quit(1)")+"func uncalled() int { return 1 }\n");
  produceCombined("core");
  const exactShipped=mergeCombined();
  assert.notEqual(exactShipped.status,0);
  assert.match(exactShipped.stderr,/shipped Go coverage 9\/10 does not exceed 90%/);
  writeFileSync(entry,originalMain);
  produceCombined("core");
  requirePass(mergeCombined());
  rmSync(join(sourceDir,"audit.raw"));
  assert.notEqual(mergeCombined().status,0);
  renameSync(join(fixture,registrySource),join(fixture,"internal/service/value_test.go"));
  for(const name of ["identity.txt","profiles.sha256"]) {
    const file=join(artifactsDir,"go-coverage-core-123-2","postgres-support",name);
    const original=readFixture(file);
    writeFileSync(file,"corrupt");
    const rejected=mergePlanned();
    assert.notEqual(rejected.status,0);
    assert.match(rejected.stderr,/mismatch core\/postgres-support/);
    writeFileSync(file,original);
  }
  attempts["postgres-0"]=10;
  const missingLatest=mergePlanned();
  assert.notEqual(missingLatest.status,0);
  assert.match(missingLatest.stderr,/coverage producer mismatch for postgres-0: expected 10, found 2/);
  const newest=produce("postgres-0",10);
  requirePass(mergePlanned());
  writeFileSync(join(newest,"profiles.sha256"),"corrupt\n");
  const bad=mergePlanned();
  assert.notEqual(bad.status,0);
  assert.match(bad.stderr,/checksum mismatch postgres-0/);
  for (const name of driverFiles) renameSync(join(fixture,name),join(fixture,"scripts",name));
  const downloaded = join(fixture, "downloaded");
  for (const part of ["core", "postgres"]) cpSync(join(outputDir, part), join(downloaded, part), { recursive: true });
  const downloadedCoverage = () => run("bash", [script, "--merge-complete"], { cwd: fixture, env: { ...env, COVERAGE_OUTPUT_DIR: downloaded } });
  requirePass(downloadedCoverage());
  let artifactCase = 0;
  const artifactMerge = (generations, currentAttempt, mutate = () => {}) => {
    const directory = join(fixture, `artifacts-${++artifactCase}`);
    const artifacts = join(directory, "artifacts");
    mkdirSync(artifacts, { recursive: true });
    for (const [part, attempt] of generations) {
      const target = join(artifacts, `go-coverage-${part}-123-${attempt}`);
      cpSync(join(outputDir, part), target, { recursive: true });
      for (const nested of part === "core" ? ["", "postgres-support"] : [""]) {
        const identity = join(target, nested, "identity.txt");
        writeFileSync(identity, readFixture(identity).replace("\n123\n1\n", `\n123\n${attempt}\n`));
      }
    }
    mutate(artifacts);
    return run("bash", [script, "--merge-complete"], { cwd: fixture, env: {
      ...env, GITHUB_RUN_ATTEMPT: String(currentAttempt), COVERAGE_OUTPUT_DIR: directory,
      COVERAGE_ARTIFACT_DIR: artifacts,
    } });
  };
  for (const [generations, currentAttempt, coreAttempt, postgresAttempt] of [
    [[["core", 1], ["postgres", 1]], 1, 1, 1],
    [[["core", 1], ["postgres", 2]], 2, 1, 2],
    [[["core", 2], ["postgres", 1]], 2, 2, 1],
    [[["core", 1], ["postgres", 1]], 3, 1, 1],
    [[["core", 1], ["core", 2], ["postgres", 1], ["postgres", 2]], 2, 2, 2],
    [[["core", 2], ["core", 10], ["postgres", 9]], 11, 10, 9],
  ]) {
    const result = artifactMerge(generations, currentAttempt);
    requirePass(result);
    for (const [part, attempt] of [["core", coreAttempt], ["postgres", postgresAttempt]]) {
      assert.match(result.stdout, new RegExp(`coverage selected part=${part} producer_attempt=${attempt} current_attempt=${currentAttempt} source=[a-f0-9]{40} run=123`));
    }
  }
  for (const part of ["core", "postgres", "core/postgres-support"]) {
    const [producer, nested = ""] = part.split("/");
    for (const replacement of [
      (identity) => identity.replace(/^[^\n]+/, "0".repeat(40)),
      (identity) => identity.replace("\n123\n1\n", "\n456\n1\n"),
      (identity) => identity.replace("\n123\n1\n", "\n123\n2\n"),
    ]) {
      const result = artifactMerge([["core", 1], ["postgres", 1]], 2, (artifacts) => {
        const identity = join(artifacts, `go-coverage-${producer}-123-1`, nested, "identity.txt");
        writeFileSync(identity, replacement(readFixture(identity)));
      });
      assert.notEqual(result.status, 0, part);
      assert.match(result.stderr, /identity does not match/);
    }
  }
  for (const generations of [[["core", 1]], [["postgres", 1]], []]) {
    const result = artifactMerge(generations, 2);
    assert.notEqual(result.status, 0);
    assert.match(result.stderr, /artifact is missing/);
  }
  for (const corrupt of ["identity.txt", "profiles.sha256", "go-root-complete.raw", "postgres-support/identity.txt"]) {
    const result = artifactMerge([["core", 1], ["core", 2], ["postgres", 1]], 2, (artifacts) => {
      writeFileSync(join(artifacts, "go-coverage-core-123-2", corrupt), "corrupt\n");
    });
    assert.notEqual(result.status, 0, `newest corrupt ${corrupt} must not fall back`);
    assert.match(result.stdout, /part=core producer_attempt=2/);
  }
  for (const name of ["go-coverage-core-456-1", "go-coverage-core-123-0", "go-coverage-core-123-01", "go-coverage-core-123-x", "go-coverage-core-123-3"]) {
    const result = artifactMerge([["core", 1], ["postgres", 1]], 2, (artifacts) => {
      mkdirSync(join(artifacts, name));
    });
    assert.notEqual(result.status, 0, name);
    assert.match(result.stderr, /invalid run or attempt|future producer attempt/);
  }
  const strictRerun = run("bash", [script, "--merge-complete"], { cwd: fixture, env: {
    ...env, GITHUB_RUN_ATTEMPT: "2", COVERAGE_OUTPUT_DIR: downloaded,
  } });
  assert.notEqual(strictRerun.status, 0);
  assert.match(strictRerun.stderr, /identity does not match/);
  rmSync(join(downloaded, "core/postgres-support"), { recursive: true });
  assert.notEqual(downloadedCoverage().status, 0);
  cpSync(join(outputDir, "core/postgres-support"), join(downloaded, "core/postgres-support"), { recursive: true });
  requirePass(downloadedCoverage());
  const profile = join(outputDir, "core/postgres-support/go-audit-complete.raw");
  const savedProfile = readFixture(profile);
  writeFileSync(profile, "mode: atomic\n");
  assert.notEqual(coverage("--merge-complete").status, 0);
  writeFileSync(profile, savedProfile);
  for (const part of ["core", "postgres", "core/postgres-support"]) {
    const identity = join(outputDir, part, "identity.txt");
    const savedIdentity = readFixture(identity);
    for (const replacement of [savedIdentity.replace(/^[^\n]+/, "0".repeat(40)), savedIdentity.replace("\n123\n1\n", "\n123\n2\n")]) {
      writeFileSync(identity, replacement);
      assert.notEqual(coverage("--merge-complete").status, 0);
    }
    rmSync(identity);
    assert.notEqual(coverage("--merge-complete").status, 0);
    writeFileSync(identity, savedIdentity);
  }
  const manifest = join(outputDir, "core/postgres-support/profiles.sha256");
  const savedManifest = readFixture(manifest);
  writeFileSync(manifest, savedManifest.split("\n").filter((line) => !line.includes("go-audit-complete.raw")).join("\n"));
  assert.notEqual(coverage("--merge-complete").status, 0);
  writeFileSync(manifest, savedManifest);
  requirePass(coverage("--merge-complete"));
  writeFileSync(profile, "");
  assert.notEqual(coverage("--merge-complete").status, 0);
  rmSync(profile);
  assert.notEqual(coverage("--merge-complete").status, 0);

  const threshold = join(fixture, "threshold");
  writeFixture(threshold, "go.mod", "module example.com/threshold\n\ngo 1.26\n");
  writeFixture(threshold, "value.go", "package threshold\n" + Array.from({ length: 10 }, (_, i) => `func Value${i}() int { return ${i} }`).join("\n") + "\n");
  writeFixture(threshold, "value_test.go", 'package threshold\nimport "testing"\nfunc TestNine(t *testing.T) { ' + Array.from({ length: 9 }, (_, i) => `if Value${i}() != ${i} { t.Fatal("value") };`).join(" ") + " }\n");
  const exactProfile = join(threshold, "exact.out");
  requirePass(run("go", ["test", "-covermode=atomic", `-coverprofile=${exactProfile}`, "./..."], { cwd: threshold }));
  const source = readFixture(coverageScript);
  const helpers = source.slice(source.indexOf("profile_totals() {"), source.indexOf("merge_profiles() {"));
  const exact = run("bash", ["-c", `${helpers}\nenforce_profile_threshold "$1" fixture`, "threshold", exactProfile]);
  assert.notEqual(exact.status, 0);
  assert.match(exact.stdout + exact.stderr, /9\/10 does not exceed 90%/);
});

test("profile parity rejects denominator shrinkage and lost spans despite a higher percentage",async()=>{
  const {default:proof}=await import("../../scripts/postgres-proof.cjs");
  const input="mode: atomic\npkg/a.go:1.1,2.2 1 1\nother/b.go:2.1,2.2 2 0\n";
  assert.throws(()=>proof.compareProfiles(input,"mode: atomic\npkg/a.go:1.1,2.2 1 1\n"),/denominator/);
  assert.throws(()=>proof.compareProfiles(input,input.replace("1 1\n","1 0\n").replace("2 0\n","2 1\n")),/lost coverage/);
  proof.compareProfiles(input,input.replace("1 1\n","1 5\n"));
});

test("trusted driver executes exact ordinary and session coverage-only roots",t=>{
  const dir=mkdtempSync(join(tmpdir(),"pg-only-"));
  t.after(()=>rmSync(dir,{recursive:true,force:true}));
  const names=["TestDecisionPreferencesDefaultAndPartialUpdates","TestRuntimeLogCollectorConcurrentStop"];
  const rows=matrix.profileRows(repositoryRoot).filter(r=>names.includes(r.name)).map(r=>({...r,coverageOnly:true}));
  assert.equal(rows.length,2);
  const source=execFileSync("git",["rev-parse","HEAD"],{encoding:"utf8",cwd:repositoryRoot}).trim();
  const part="postgres-1";
  const plan={lane:"instrumented",run:"11",issued:1,source,image:"",environment:proof.environment,
    policy:proof.policyDigest(),rows,workers:[{part,stages:[rows.map(r=>r.id)]}]};
  const file=join(dir,"plan.json");
  writeFileSync(file,JSON.stringify(plan));
  const result=spawnSync("bash",[coverageScript,"--planned-part",part],{cwd:repositoryRoot,encoding:"utf8",maxBuffer:16<<20,
    env:{...isolatedGitEnvironment,PG_LANE:plan.lane,PG_PLAN_HASH:scheduler.digest(plan),PG_PLAN_FILE:file,
      PG_START_MS:String(Date.now()),PG_PART:part,GITHUB_RUN_ID:plan.run,GITHUB_RUN_ATTEMPT:"1",COVERAGE_OUTPUT_DIR:dir}});
  assert.equal(result.status,0,result.stderr);
  const receipt=JSON.parse(readFixture(join(dir,"postgres/receipt.json")));
  assert.deepEqual(Object.keys(receipt.times).sort(),rows.map(scheduler.key).sort());
  for(const group of ["ordinary","session"]) assert.match(readFixture(join(dir,"postgres",group+".raw")),/^mode: atomic\n/);
});

test("only the first coverage worker accounts for zero-match selector packages",()=>{
  const row={id:"./internal/settings/TestDecisionFixture",name:"TestDecisionFixture",package:"./internal/settings",profile:"session",coverageOnly:true};
  const plan={rows:[row],workers:["postgres-0","postgres-1"].map(part=>({part,stages:[[row.id]]}))};
  const batches=proof.coverageBatches(plan,"postgres-0").filter(b=>b.profile==="session");
  assert.deepEqual(batches.filter(b=>b.filter==="^$").map(b=>b.pkg).sort(),["./internal/http","./internal/knowledge/postgres"]);
  assert.ok(proof.coverageBatches(plan,"postgres-1").every(b=>b.ids.length));
});
