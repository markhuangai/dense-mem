import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { chmodSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { devNull, tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import test from "node:test";
import { checkGitHubPrerelease, ensureGitHubPrerelease } from "../../.github/scripts/github-prerelease.cjs";
import { readWorkflow, workflowJob } from "./workflow_helpers.mjs";

const resolver = fileURLToPath(
  new URL("../../.github/scripts/prerelease-version.sh", import.meta.url),
);
const isolatedGitEnvironment = Object.fromEntries(
  Object.entries(process.env).filter(([name]) => !name.startsWith("GIT_")),
);
isolatedGitEnvironment.GIT_CONFIG_GLOBAL = devNull;
isolatedGitEnvironment.GIT_CONFIG_NOSYSTEM = "1";

function gitWithEnvironment(repository, environment, ...args) {
  const result = spawnSync("git", args, {
    cwd: repository,
    encoding: "utf8",
    env: environment,
  });
  assert.equal(result.status, 0, result.stderr);
  return result.stdout.trim();
}

function git(repository, ...args) {
  return gitWithEnvironment(repository, isolatedGitEnvironment, ...args);
}

function createRepository(t, environment = isolatedGitEnvironment) {
  const repository = mkdtempSync(join(tmpdir(), "dense-mem-prerelease-"));
  t.after(() => rmSync(repository, { recursive: true, force: true }));

  gitWithEnvironment(repository, environment, "init", "--quiet");
  gitWithEnvironment(
    repository,
    environment,
    "config",
    "user.email",
    "prerelease-test@example.invalid",
  );
  gitWithEnvironment(repository, environment, "config", "user.name", "Prerelease Test");
  gitWithEnvironment(repository, environment, "commit", "--quiet", "--allow-empty", "-m", "initial");
  return repository;
}

function resolve(repository, ...args) {
  return spawnSync("bash", [resolver, ...args], {
    cwd: repository,
    encoding: "utf8",
    env: isolatedGitEnvironment,
  });
}

function tag(repository, ...tags) {
  for (const name of tags) {
    git(repository, "tag", name);
  }
}

function commitFiles(repository, message, files) {
  for (const [path, contents] of Object.entries(files)) {
    const target = join(repository, path);
    mkdirSync(dirname(target), { recursive: true });
    writeFileSync(target, contents);
  }
  git(repository, "add", "--", ...Object.keys(files));
  git(repository, "commit", "--quiet", "-m", message);
  return git(repository, "rev-parse", "HEAD");
}

test("release finalizer and manual seed load pinned prerelease helpers", async () => {
  const release = workflowJob(await readWorkflow("release-rc.yml"), "complete");
  const start = workflowJob(await readWorkflow("start-prerelease.yml"), "start-prerelease");
  for (const job of [release, start]) {
    const checkout = job.steps.find(step => step.with?.["sparse-checkout"]?.includes(".github/scripts"));
    assert.equal(checkout.with.ref, "${{ github.workflow_sha }}");
    assert.equal(checkout.with["persist-credentials"], false);
    assert.match(job.steps.map(step => step.with?.script || "").join("\n"), /ensureGitHubPrerelease/);
  }
  assert.match(JSON.stringify(release), /strict: true/);
  assert.match(start.steps.find(step => step.name === "Ensure blank GitHub prerelease").with.script, /body: ""/);
});

test("GitHub prerelease creation preserves notes and retries without overwriting releases", async () => {
  const repository = { owner: "maintainer", repo: "memory" };
  const tag = "v1.0.0-rc.0";
  const targetSha = "a".repeat(40);
  for (const body of ["Release candidate notes", ""]) {
    const creations = [];
    const messages = [];
    const failures = [];
    let release;
    let lookupError;
    const repos = {
      async getReleaseByTag(request) {
        assert.deepEqual(request, { ...repository, tag });
        if (lookupError) throw lookupError;
        if (!release) throw Object.assign(new Error("missing release"), { status: 404 });
        return { data: release };
      },
      async createRelease(request) {
        creations.push(request);
        release = request;
      },
    };
    const request = {
      github: { rest: { repos } },
      core: { info: (message) => messages.push(message), setFailed: (message) => failures.push(message) },
      repository, tag, targetSha, body,
    };
    await ensureGitHubPrerelease(request);
    await ensureGitHubPrerelease(request);
    assert.deepEqual(creations, [{ ...repository, tag_name: tag, target_commitish: targetSha, name: tag, body, prerelease: true }]);
    assert.deepEqual(messages, [`${tag} prerelease already exists`]);
    release = { prerelease: false };
    await ensureGitHubPrerelease(request);
    assert.deepEqual(failures, [`${tag} exists as a non-prerelease GitHub Release`]);
    lookupError = Object.assign(new Error("GitHub unavailable"), { status: 503 });
    await assert.rejects(ensureGitHubPrerelease(request), /GitHub unavailable/);
    assert.equal(creations.length, 1);
  }
});

test("temporary repositories ignore configured global hooks", (t) => {
  const home = mkdtempSync(join(tmpdir(), "dense-mem-prerelease-home-"));
  const hooks = join(home, "hooks");
  t.after(() => rmSync(home, { recursive: true, force: true }));
  mkdirSync(hooks);
  writeFileSync(join(home, ".gitconfig"), `[core]\n\thooksPath = ${hooks}\n`);
  writeFileSync(join(hooks, "pre-commit"), "#!/bin/sh\nexit 97\n");
  chmodSync(join(hooks, "pre-commit"), 0o755);

  const repository = createRepository(t, { ...isolatedGitEnvironment, HOME: home });

  assert.equal(git(repository, "log", "-1", "--format=%s"), "initial");
});

test("next defaults to a patch RC when no newer prerelease line exists", (t) => {
  const repository = createRepository(t);
  tag(repository, "v2.4.8", "v2.4.8-rc.4", "v2.4.7-rc.6");

  const result = resolve(repository, "next");

  assert.equal(result.status, 0, result.stderr);
  assert.equal(result.stdout.trim(), "v2.4.9-rc.0");
});

test("next advances the highest prerelease base newer than stable", (t) => {
  const repository = createRepository(t);
  tag(
    repository,
    "v2.4.8",
    "v2.4.9-rc.0",
    "v2.5.0-rc.0",
    "v2.5.0-rc.9",
    "v2.5.0-rc.10",
  );

  const result = resolve(repository, "next");

  assert.equal(result.status, 0, result.stderr);
  assert.equal(result.stdout.trim(), "v2.5.0-rc.11");
});

test("next returns to patch allocation after the active line becomes stable", (t) => {
  const repository = createRepository(t);
  tag(
    repository,
    "v2.4.8",
    "v2.4.9-rc.0",
    "v2.5.0-rc.3",
    "v2.5.0",
  );

  const result = resolve(repository, "next");

  assert.equal(result.status, 0, result.stderr);
  assert.equal(result.stdout.trim(), "v2.5.1-rc.0");
});

test("should-release skips accumulated GitHub and root README changes", (t) => {
  const repository = createRepository(t);
  tag(repository, "v2.6.1-rc.0");
  const head = commitFiles(repository, "update repository metadata", {
    ".github/workflows/ci.yml": "name: CI\n",
    "README.md": "English\n",
    "README.zh-CN.md": "Chinese\n",
  });

  const result = resolve(repository, "should-release", head);

  assert.equal(result.status, 0, result.stderr);
  assert.equal(result.stdout.trim(), "false");
});

test("should-release skips an empty untagged commit", (t) => {
  const repository = createRepository(t);
  tag(repository, "v2.6.1-rc.0");
  git(repository, "commit", "--quiet", "--allow-empty", "-m", "empty");
  const head = git(repository, "rev-parse", "HEAD");

  const result = resolve(repository, "should-release", head);

  assert.equal(result.status, 0, result.stderr);
  assert.equal(result.stdout.trim(), "false");
});

test("should-release includes untagged code before a README-only commit", (t) => {
  const repository = createRepository(t);
  tag(repository, "v2.6.1-rc.0");
  commitFiles(repository, "change code", {
    "internal/service.go": "package internal\n",
  });
  const head = commitFiles(repository, "update docs", {
    "README.md": "Documentation\n",
  });

  const result = resolve(repository, "should-release", head);

  assert.equal(result.status, 0, result.stderr);
  assert.equal(result.stdout.trim(), "true");
});

test("should-release includes a code file renamed into an ignored path", (t) => {
  const repository = createRepository(t);
  commitFiles(repository, "add code", {
    "internal/config.go": "package internal\n",
  });
  tag(repository, "v2.6.1-rc.0");
  git(repository, "mv", "internal/config.go", "README.md");
  git(repository, "commit", "--quiet", "-m", "rename code");
  const head = git(repository, "rev-parse", "HEAD");

  const result = resolve(repository, "should-release", head);

  assert.equal(result.status, 0, result.stderr);
  assert.equal(result.stdout.trim(), "true");
});

test("should-release keeps tagged-head publication retries eligible", (t) => {
  const repository = createRepository(t);
  tag(repository, "v2.6.1-rc.0");
  const head = git(repository, "rev-parse", "HEAD");

  const result = resolve(repository, "should-release", head);

  assert.equal(result.status, 0, result.stderr);
  assert.equal(result.stdout.trim(), "true");
});

test("should-release publishes when no version baseline exists", (t) => {
  const repository = createRepository(t);
  const head = commitFiles(repository, "initial docs", {
    "README.md": "Documentation\n",
  });

  const result = resolve(repository, "should-release", head);

  assert.equal(result.status, 0, result.stderr);
  assert.equal(result.stdout.trim(), "true");
});

test("start accepts any canonical SemVer base newer than known lines", (t) => {
  const repository = createRepository(t);
  tag(repository, "v2.4.8", "v2.4.9-rc.0");
  const head = git(repository, "rev-parse", "HEAD");

  const result = resolve(repository, "start", "v3.0.0", head);

  assert.equal(result.status, 0, result.stderr);
  assert.equal(result.stdout.trim(), "v3.0.0-rc.0");
});

test("start is idempotent only for rc.0 on the requested target", (t) => {
  const repository = createRepository(t);
  tag(repository, "v2.4.8", "v2.5.0-rc.0");
  const taggedHead = git(repository, "rev-parse", "HEAD");

  const repeated = resolve(repository, "start", "v2.5.0", taggedHead);
  assert.equal(repeated.status, 0, repeated.stderr);
  assert.equal(repeated.stdout.trim(), "v2.5.0-rc.0");

  git(repository, "commit", "--quiet", "--allow-empty", "-m", "advance main");
  const advancedHead = git(repository, "rev-parse", "HEAD");
  const moved = resolve(repository, "start", "v2.5.0", advancedHead);
  assert.notEqual(moved.status, 0);
  assert.match(moved.stderr, /already exists at .* expected/);
});

test("start rejects malformed, stale, and already-advanced bases", async (t) => {
  const repository = createRepository(t);
  tag(repository, "v2.4.8", "v2.5.0-rc.1");
  const head = git(repository, "rev-parse", "HEAD");

  for (const releaseBase of ["2.6.0", "v02.6.0", "v2.4.8", "v2.4.9", "v2.5.0"]) {
    await t.test(releaseBase, () => {
      const result = resolve(repository, "start", releaseBase, head);
      assert.notEqual(result.status, 0);
    });
  }
});

test('published baseline carries a failed product RC across an ignored merge and ignores a blank seed', t => {
  const repository = createRepository(t);
  const baseline = commitFiles(repository, 'released product', { 'server.go': 'one' });
  tag(repository, 'v2.9.5-rc.0');
  const failed = commitFiles(repository, 'unreleased product', { 'server.go': 'two' });
  tag(repository, 'v2.9.5-rc.1');
  const head = commitFiles(repository, 'README only', { 'README.md': 'text' });
  assert.equal(resolve(repository, 'should-release', head).stdout.trim(), 'false');
  assert.equal(resolve(repository, 'should-release', head, baseline).stdout.trim(), 'true');
  assert.equal(resolve(repository, 'should-release', failed, baseline).stdout.trim(), 'true');
  tag(repository, 'v2.9.5-rc.2');
  assert.equal(resolve(repository, 'should-release', head, failed).stdout.trim(), 'false');
});

test('strict prerelease retries reject conflicting notes without editing a published release', async () => {
  let writes = 0;
  const data = { prerelease: true, draft: false, body: 'existing notes' };
  const github = { rest: { repos: { getReleaseByTag: async () => ({ data }), createRelease: async () => { writes++; }, updateRelease: async () => { writes++; } } } };
  const core = { info() {}, setFailed(message) { throw new Error(message); } };
  const arguments_ = { github, core, repository: { owner: 'markhuangai', repo: 'dense-mem' }, tag: 'v2.9.5-rc.2', targetSha: 'a'.repeat(40), strict: true };
  await ensureGitHubPrerelease({ ...arguments_, body: data.body });
  await assert.rejects(ensureGitHubPrerelease({ ...arguments_, body: 'changed notes' }), /approved body/);
  data.draft = true;
  await assert.rejects(ensureGitHubPrerelease({ ...arguments_, body: data.body }), /approved body/);
  assert.equal(writes, 0);
});


test('prepublication release compatibility is read-only and rejects conflicting public state', async () => {
  let existing, writes = 0;
  const github = { rest: { repos: { getReleaseByTag: async () => {
    if (!existing) throw Object.assign(new Error('missing'), { status: 404 });
    return { data: existing };
  }, createRelease: async () => writes++, updateRelease: async () => writes++ } } };
  const options = { github, core: { info() {} }, repository: { owner: 'markhuangai', repo: 'dense-mem' }, tag: 'v2.9.5-rc.3', body: 'approved notes', strict: true };
  assert.equal(await checkGitHubPrerelease(options), null);
  existing = { prerelease: true, draft: false, body: options.body };
  assert.equal(await checkGitHubPrerelease(options), existing);
  for (const changed of [{ draft: true }, { prerelease: false }, { body: 'conflicting notes' }]) {
    existing = { prerelease: true, draft: false, body: options.body, ...changed };
    await assert.rejects(checkGitHubPrerelease(options), /approved body/);
  }
  assert.equal(writes, 0);
  const workflow = await readWorkflow('release-rc.yml');
  const script = workflow.jobs['prepare-prerelease'].steps.find(step => step.name === 'Recheck before first public write').with.script;
  assert.ok(script.indexOf('await checkGitHubPrerelease(') < script.indexOf("execFileSync('git', ['push'"));
});
