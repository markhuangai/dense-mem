import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { copyFileSync, mkdirSync, readFileSync, renameSync, rmSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { test } from 'node:test';
import { createRequire } from 'node:module';
import pgMatrix from '../../.github/scripts/postgres-matrix.cjs';
import scheduler from '../../scripts/postgres-shards.cjs';
import history from '../../.github/scripts/prerelease-history.cjs';
import { fixture } from './release_fixture.mjs';
import cleanup from '../../.github/scripts/pr-image-cleanup.cjs';
import policy from '../../.github/scripts/image-release-policy.cjs';
import { readWorkflow, runStep, workflowJob } from './workflow_helpers.mjs';

const repository = { owner: 'markhuangai', repo: 'dense-mem' };
const fullName = 'markhuangai/dense-mem';
const source = 'a'.repeat(40);
const successful = name => ({ name, status: 'completed', conclusion: 'success', run_attempt: 1, started_at: '2026-12-12T00:00:00Z' });
const run = { id: 100, run_attempt: 1, status: 'completed', conclusion: 'success',
  path: '.github/workflows/release-rc.yml', event: 'workflow_run', head_branch: 'main',
  head_sha: 'b'.repeat(40), display_title: `Release prerelease: ${source}`,
  repository: { full_name: fullName }, head_repository: { full_name: fullName } };

test('history uses the trusted triggering SHA and excludes stale workflow head identity', () => {
  assert.equal(history.releaseTargetSha(run), source);
  for (const changed of [{ path: 'wrong.yml' }, { event: 'push' }, { head_branch: 'other' },
    { display_title: `Release prerelease: ${source}\n` }, { head_repository: { full_name: 'fork/repo' } }]) {
    assert.equal(history.releaseTargetSha({ ...run, ...changed }), null);
  }
  assert.equal(history.publicationTag([successful('Publish complete prerelease v2.9.5-rc.3')]), 'v2.9.5-rc.3');
  for (const state of ['failure', 'cancelled', 'skipped', 'timed_out']) {
    assert.equal(history.publicationTag([{ ...successful('Publish complete prerelease v2.9.5-rc.3'), conclusion: state }]), null);
  }
  assert.throws(() => history.publicationTag([successful('Publish complete prerelease v2.9.5-rc.3'), successful('Publish complete prerelease v2.9.5-rc.4')]), /ambiguous/);
});

const skippedPublisher = { id: 156796202821, run_attempt: 1, status: 'completed', conclusion: 'skipped',
  name: 'Publish complete prerelease ${{ needs.classify-release.outputs.tag }}' };
const rcPublisher = { id: 156834871591, run_attempt: 2, status: 'completed', conclusion: 'success',
  name: 'Publish complete prerelease v2.9.8-rc.1' };

test('job history requests small pages and retries only the failed attempt', async () => {
  const calls = [], waits = [];
  const github = { rest: { actions: { listJobsForWorkflowRunAttempt: 'jobs' } },
    paginate: async (endpoint, params) => {
      assert.equal(endpoint, 'jobs');
      assert.equal(params.per_page, 30);
      calls.push(params.attempt_number);
      if (params.attempt_number === 1) return [skippedPublisher];
      if (calls.length < 4) throw Object.assign(new Error('Server Error'), { status: 502 });
      return [rcPublisher];
    } };
  const jobs = await history.jobsThroughAttempt(github, repository, 50801708715, 2, ms => waits.push(ms));
  assert.deepEqual(calls, [1, 2, 2, 2]);
  assert.deepEqual(waits, [1000, 2000]);
  assert.equal(history.publicationTag(jobs), 'v2.9.8-rc.1');
});

test('unavailable job history propagates the last failure without retrying permanent errors', async () => {
  for (const [status, reads] of [[500, 3], [502, 3], [503, 3], [504, 3], [403, 1], [404, 1], [501, 1], [undefined, 1]]) {
    const failures = [];
    const github = { rest: { actions: { listJobsForWorkflowRunAttempt: 'jobs' } },
      paginate: async () => {
        const error = Object.assign(new Error('history unavailable'), { status });
        failures.push(error);
        throw error;
      } };
    await assert.rejects(history.jobsThroughAttempt(github, repository, 50801708715, 1, () => {}),
      error => error === failures.at(-1));
    assert.equal(failures.length, reads, `HTTP ${status}`);
  }
});

test('release history and cleanup recognize the real publisher after a skipped expression on attempt one', async t => {
  const { git, commit } = fixture(t);
  const sha = commit('published');
  git('tag', 'v2.9.8-rc.1');
  const request = { ...run, id: 50801708715, run_attempt: 2, display_title: `Release prerelease: ${sha}` };
  const releases = [{ id: 1, tag_name: 'v2.9.8-rc.1', prerelease: true, draft: false }];
  const github = { rest: { actions: { listJobsForWorkflowRunAttempt: 'jobs',
    getWorkflowRunAttempt: async ({ attempt_number }) => ({ data: { status: 'completed', conclusion: attempt_number === 2 ? 'success' : 'failure' } }) } },
    paginate: async (_, { attempt_number }) => attempt_number === 1 ? [successful('Classify release changes'), skippedPublisher] : [rcPublisher] };
  const jobs = await history.jobsThroughAttempt(github, repository, request.id, 2);
  assert.deepEqual(jobs.slice(1), [skippedPublisher, rcPublisher]);
  assert.equal(cleanup.releaseOutcome({ run: request, jobs, mergeCommitSha: sha }).eligible, true);
  const input = { github, repository, run: request, releases };
  assert.deepEqual(await history.successfulPublication(input),
    { tag: 'v2.9.8-rc.1', source: sha, run_id: request.id, attempt: 2, release_id: 1 });
  for (const change of [{ draft: true }, { prerelease: false }, { tag_name: 'v2.9.8-rc.2' }]) {
    await assert.rejects(history.successfulPublication({ ...input, releases: [{ ...releases[0], ...change }] }), /matching source/);
  }
  const other = commit('different source');
  await assert.rejects(history.successfulPublication({ ...input, run: { ...request, display_title: `Release prerelease: ${other}` } }), /matching source/);
});

test('only a completed, skipped publisher with the exact unresolved name is ignored', () => {
  assert.equal(history.publicationTag([skippedPublisher]), null);
  assert.equal(history.publicationTag([skippedPublisher, { ...rcPublisher, conclusion: 'failure' }]), null);
  assert.throws(() => history.publicationTag([{ ...skippedPublisher, conclusion: 'success' }]), /invalid final/);
  assert.throws(() => history.publicationTag([skippedPublisher, { ...rcPublisher, status: 'in_progress' }]), /invalid final/);
  for (const other of [{ ...rcPublisher, id: 2 }, { ...skippedPublisher, status: 'queued' },
    { ...skippedPublisher, conclusion: 'failure' }, { ...skippedPublisher, name: skippedPublisher.name + ' extra' },
    { ...skippedPublisher, name: 'Publish complete prerelease v2.9.8-rc.0' }]) {
    assert.throws(() => history.publicationTag([other, rcPublisher]), /ambiguous/);
  }
  const classifier = successful('Classify release changes');
  const eligible = (...jobs) => cleanup.releaseOutcome({ run, jobs: [classifier, skippedPublisher, ...jobs], mergeCommitSha: source }).eligible;
  assert.equal(eligible(), false);
  assert.equal(eligible(successful('Promote preview image')), false);
  assert.throws(() => eligible(rcPublisher, { ...rcPublisher, name: 'Publish complete prerelease v2.9.8-rc.0', conclusion: 'skipped' }), /ambiguous/);
  assert.equal(eligible({ ...successful('No prerelease required'), steps: [successful('Record confirmed no-release decision')] }), true);
});

test('real first-parent histories retain both omitted PR ranges and failed releases carry forward', async t => {
  const { git, commit } = fixture(t);
  const initial = commit('baseline');
  git('tag', 'v2.9.5-rc.0');
  const first = [974, 946, 943, 924, 930, 932, 955, 962, 965, 1003];
  const second = [921, 938, 948, 933, 961, 969, 977, 985];
  const metadata = new Map();
  let middle;
  for (const number of [...first, ...second]) {
    const sha = commit('This misleading subject contains no PR identity');
    metadata.set(sha, [{ number, title: number === 985 ? '[unsafe](javascript:alert(1)) <b>\nTitle' : 'Repeated title',
      merge_commit_sha: sha, merged_at: '2026-12-12T00:00:00Z', base: { ref: 'main', repo: { full_name: fullName } } }]);
    if (number === 1003) { middle = sha; git('tag', 'v2.9.5-rc.1'); }
  }
  const last = git('rev-parse', 'HEAD');
  const calls = [];
  const github = { rest: { repos: { listPullRequestsAssociatedWithCommit: 'associated' } },
    paginate: async (endpoint, args) => { assert.equal(endpoint, 'associated'); assert.equal(args.per_page, 100); calls.push(args.commit_sha); return metadata.get(args.commit_sha) || []; } };
  for (const [base, candidate, expected, tag] of [[initial, middle, first, 'v2.9.5-rc.0'], [middle, last, second, 'v2.9.5-rc.1'], [initial, last, [...first, ...second], 'v2.9.5-rc.0']]) {
    const logs = [];
    const notes = await history.renderNotes({ github, repository, baseline: { source: base, tag }, candidate,
      tag: 'v2.9.5-rc.2', log: item => logs.push(item) });
    assert.deepEqual([...notes.matchAll(/\/pull\/(\d+)\)/g)].map(match => Number(match[1])), expected);
    assert.ok(notes.endsWith(`/compare/${tag}...v2.9.5-rc.2)`));
    assert.deepEqual(logs.at(-1).prs, expected);
    assert.doesNotMatch(notes, /<b>|\]\(javascript:/);
  }
  assert.ok(calls.length > 18);
  const direct = commit('direct change');
  assert.match(await history.renderNotes({ github, repository, baseline: { source: last, tag: 'v2.9.5-rc.1' }, candidate: direct, tag: 'v2.9.5-rc.2' }), /^\[Full comparison\]/);
  metadata.set(direct, [metadata.get(last)[0], { ...metadata.get(last)[0], merge_commit_sha: direct }, { ...metadata.get(last)[0], number: 99, merge_commit_sha: direct }]);
  await assert.rejects(history.renderNotes({ github, repository, baseline: { source: initial, tag: 'v2.9.5-rc.0' }, candidate: direct, tag: 'v2.9.5-rc.2' }), /ambiguous/);
});

test('successful publication survives a later failed rerun and rejects public-release mismatches', async t => {
  const { git, commit } = fixture(t);
  const sha = commit('published');
  git('tag', 'v2.9.5-rc.2');
  const request = { ...run, run_attempt: 2, display_title: `Release prerelease: ${sha}` };
  const attempts = [];
  const releases = [{ id: 1, tag_name: 'v2.9.5-rc.2', prerelease: true, draft: false }];
  const github = { rest: { actions: { getWorkflowRunAttempt: async args => {
    attempts.push(args.attempt_number);
    return { data: { ...request, status: 'completed', conclusion: args.attempt_number === 2 ? 'failure' : 'success' } };
  }, listJobsForWorkflowRunAttempt: 'jobs' } }, paginate: async () => [successful('Publish complete prerelease v2.9.5-rc.2')] };
  const receipt = await history.successfulPublication({ github, repository, run: request, releases });
  assert.equal(receipt.source, sha);
  assert.equal(receipt.attempt, 1);
  assert.deepEqual(attempts, [2, 1]);
  await assert.rejects(history.successfulPublication({ github, repository, run: request, releases: [] }), /matching source/);
  await assert.rejects(history.successfulPublication({ github: { ...github, paginate: async () => { throw new Error('history unavailable'); } }, repository, run: request, releases }), /history unavailable/);
});

test('legacy publication requires production, demo, rehearsal and an actual Python outcome', () => {
  const names = ['Classify release changes', 'Prepare prerelease', 'Rehearse migrations on staging data / Authorize rehearsal revision',
    'Rehearse migrations on staging data / Rehearse migrations on staging data', 'Publish demo image / Build and push demo image',
    'Verify changed Python prerelease / Verify Python release artifacts', 'Publish prerelease image / Build and push prerelease image', 'Publish changed Python prerelease'];
  const jobs = names.map(successful);
  assert.equal(history.legacyPublication(jobs), true);
  for (const name of names) assert.equal(history.legacyPublication(jobs.filter(job => job.name !== name)), false, name);
  const unchanged = jobs.filter(job => job.name !== 'Publish changed Python prerelease').map(job => job.name.startsWith('Verify changed Python') ? { ...job,
    steps: [{ name: 'Verify selected source and detect unpublished package changes', conclusion: 'success' }, { name: 'Check Python version and SDK matrix', conclusion: 'skipped' }] } : job);
  unchanged.push({ name: 'Publish changed Python prerelease', conclusion: 'skipped' });
  assert.equal(history.legacyPublication(unchanged), true);
  assert.equal(history.legacyPublication([...jobs, successful('No prerelease required')]), false);
});

test('two native queues preserve every request and exact trusted preview job identity', async () => {
  assert.deepEqual(Array.from({ length: 14 }, (_, i) => policy.validationLane(2358 + i)), [0, 1, 0, 1, 0, 1, 0, 1, 0, 1, 0, 1, 0, 1]);
  for (const invalid of ['', '0', '1\n', '-1', '1.5', Number.MAX_SAFE_INTEGER + 1]) assert.throws(() => policy.validationLane(invalid));
  for (const prefix of ['', 'Validate approved PR / ']) assert.equal(policy.successfulPreviewJob([successful(prefix + 'Publish trusted preview')], 'Publish trusted preview', 1), true);
  assert.equal(policy.successfulPreviewJob([successful('attacker / Publish trusted preview')], 'Publish trusted preview', 1), false);
  assert.equal(policy.successfulPreviewJob(policy.previewJobNames('Publish trusted preview').map(successful), 'Publish trusted preview', 1), false);
  const outer = await readWorkflow('pr-test-image.yml');
  assert.equal(outer.jobs.validation.concurrency.queue, 'max');
  assert.equal(outer.jobs.validation.concurrency['cancel-in-progress'], false);
  assert.equal(outer.jobs.validation.concurrency.group, 'pr-full-validation-${{ needs.resolve.outputs.lane }}');
  assert.ok(outer.jobs['fork-production-e2e'].needs.includes('validation'));
  assert.equal(outer.jobs['fork-production-e2e'].concurrency, undefined);
});

test('main security gate requires every processed language and has a bounded wait', async () => {
  const jobs = ['CodeQL analysis', 'Analyze (actions)', 'Analyze (go)', 'Analyze (javascript-typescript)'].map(successful);
  const analyses = ['actions', 'go', 'javascript-typescript'].map((language, index) => ({ id: index + 1, created_at: '2026-12-12T00:01:00Z', commit_sha: source, category: `/language:${language}`,
    error: '', analysis_key: '.github/workflows/codeql.yml:analyze', ref: 'refs/heads/main' }));
  let records = analyses, waits = 0;
  const github = { rest: { actions: { listWorkflowRuns: 'runs', listJobsForWorkflowRunAttempt: 'jobs' }, codeScanning: { listRecentAnalyses: 'analyses' } },
    paginate: async endpoint => endpoint === 'runs' ? [{ id: 2, run_attempt: 1, status: 'completed', conclusion: 'success', head_sha: source, path: '.github/workflows/codeql.yml' }] : endpoint === 'jobs' ? jobs : records };
  await history.verifyMainCodeQL({ github, repository, source, attempts: 2, wait: async () => waits++ });
  const completed = github.paginate;
  let state = 'in_progress';
  github.paginate = async endpoint => endpoint === 'runs' && state !== 'success'
    ? [{ id: 2, status: state === 'failure' ? 'completed' : state, conclusion: state }] : completed(endpoint);
  await history.verifyMainCodeQL({ github, repository, source, attempts: 2, wait: async () => { state='success'; } });
  state = 'failure';
  await assert.rejects(history.verifyMainCodeQL({ github, repository, source, attempts: 1 }), /CodeQL failed/);
  github.paginate = completed;
  records = analyses.slice(1);
  await assert.rejects(history.verifyMainCodeQL({ github, repository, source, attempts: 2, wait: async () => waits++ }), /15 minutes/);
  assert.equal(waits, 1);
  records = analyses.map(value => ({ ...value, created_at: '2026-12-11T00:00:00Z' }));
  await assert.rejects(history.verifyMainCodeQL({ github, repository, source, attempts: 1 }), /unavailable/);
  records = [...analyses, { ...analyses[0], id: 100, error: 'processing failed' }];
  await assert.rejects(history.verifyMainCodeQL({ github, repository, source, attempts: 1 }), /processing failed/);
  records = analyses.map(value => ({ ...value, commit_sha: 'b'.repeat(40) }));
  await assert.rejects(history.verifyMainCodeQL({ github, repository, source, attempts: 1 }), /unavailable/);
});

test('release publication waits for every candidate gate and notes are created last', async () => {
  const workflow = await readWorkflow('release-rc.yml');
  assert.equal(workflow.concurrency.group, 'release-version-tags');
  const fence = workflowJob(workflow, 'prepare-prerelease');
  for (const job of ['verify-production', 'verify-python', 'staging-migration-rehearsal']) assert.ok(fence.needs.includes(job));
  const publication = workflowJob(workflow, 'complete');
  assert.ok(publication.needs.includes('publish-candidates'));
  assert.ok(publication.needs.includes('publish-python'));
  assert.match(publication.if, /needs\.verify-python\.outputs\.should_publish == 'false'/);
  assert.match(JSON.stringify(publication), /strict: true/);
  assert.equal(workflowJob(workflow, 'verify-python').with.candidate, true);
  const python = await readWorkflow('publish-python.yml');
  assert.equal(python.jobs.matrix.strategy['fail-fast'], false);
  assert.deepEqual(python.jobs.matrix.strategy.matrix.python, ['3.11', '3.12', '3.13', '3.14']);
  assert.deepEqual(python.jobs.matrix.strategy.matrix.include, [{ python: '3.12', sdk: 'minimum' }]);
  assert.ok(python.jobs.build.needs.includes('matrix'));
  assert.match(python.jobs.build.if, /needs\.matrix\.result == 'success'/);
  runStep(python.jobs.package, 'driver/check.sh');
});

function migrationFixture(t) {
  const { directory, git, commit, env } = fixture(t);
  mkdirSync(join(directory, 'scripts'));
  for (const script of ['check-postgres-migrations.sh', 'new-postgres-migration.sh', 'postgres-migration-release.sh']) {
    copyFileSync(new URL('../../scripts/' + script, import.meta.url), join(directory, 'scripts', script));
  }
  mkdirSync(join(directory, 'migrations/postgres/v2_8'), { recursive: true });
  const migration = '-- +goose Up\nSELECT 1;\n-- +goose Down\nSELECT 1;\n-- Lock/rewrite impact: none\n-- RLS impact: none\n-- Backfill: none\n-- Backward compatibility: yes\n-- Rollback: none\n';
  writeFileSync(join(directory, 'migrations/postgres/v2_8/20261212010000_initial.sql'), migration);
  git('add', '.'); const approvedMain = commit('main A');
  const generated = execFileSync('bash', ['scripts/new-postgres-migration.sh', 'queued'], { encoding: 'utf8', env });
  const migrationPath = generated.trim().replace(/^created /, '');
  return { directory, git, commit, env, migration, migrationPath, approvedMain };
}

test('migration generation and history validation use one destination and a global version order', t => {
  const { migrationPath, approvedMain, env } = migrationFixture(t);
  const check = () => spawnSync('bash', ['scripts/check-postgres-migrations.sh', approvedMain], { encoding: 'utf8', env });
  assert.match(migrationPath, /^migrations\/postgres\/v\d+_\d+\/\d{14}_queued\.sql$/);
  assert.match(check().stderr, /unfinished migration/);
  writeFileSync(migrationPath, readFileSync(migrationPath, 'utf8').replace('-- TODO: implement migration.', 'SELECT 1;'));
  const valid = check();
  assert.equal(valid.status, 0, valid.stderr);
  const wrong = migrationPath.replace(/v\d+_\d+\//, 'v2_8/');
  renameSync(migrationPath, wrong);
  assert.match(check().stderr, /must be created under/);
  const duplicate = migrationPath.replace(/\d{14}/, '20261212010000');
  renameSync(wrong, duplicate);
  assert.match(check().stderr, /duplicate migration version/);
  renameSync(duplicate, migrationPath.replace(/\d{14}/, '20261211010000'));
  assert.match(check().stderr, /does not advance beyond base version/);
});

test('a canceled SQL change stays visible across an unrelated push, and a restored tip is not poisoned', t => {
  const { git, commit, migration, migrationPath, approvedMain, env } = migrationFixture(t);
  rmSync(migrationPath);
  const sql = 'migrations/postgres/v2_8/20261212010000_initial.sql';
  const check = (...refs) => spawnSync('bash', ['scripts/check-postgres-migrations.sh', ...refs], {encoding:'utf8',env});
  writeFileSync(sql, migration.replace('SELECT 1','SELECT 2'));
  git('add',sql); const canceled = commit('edit previously deployed SQL');
  commit('unrelated merge');
  assert.equal(check(canceled).status, 0);
  assert.match(check(approvedMain,'--cumulative').stderr, /was modified/);
  writeFileSync(sql, migration);
  git('add',sql); const restored = commit('restore original bytes');
  commit('next valid merge');
  assert.equal(check(restored).status,0);
  assert.equal(check(approvedMain,'--cumulative').status,0);
});

for (const action of ['deletion', 'renumbering']) {
  test(`an unrelated third merge cannot hide ${action} of a newly merged migration`, t => {
    const { git, commit, migrationPath, migration, approvedMain, env } = migrationFixture(t);
    const check = (...refs) => spawnSync('bash', ['scripts/check-postgres-migrations.sh', ...refs], { encoding: 'utf8', env });
    writeFileSync(migrationPath, migration);
    git('add', '.');
    const added = commit('add a migration on main');
    assert.equal(check(approvedMain).status, 0);
    if (action === 'renumbering') {
      renameSync(migrationPath, migrationPath.replace(/\d{14}/, '29990101000000'));
    } else {
      rmSync(migrationPath);
    }
    git('add', '-A');
    const removed = commit(action);
    assert.match(check(added).stderr, /was deleted or renamed/);
    commit('unrelated merge');
    assert.equal(check(removed).status, 0);
    const cumulative = check(approvedMain, '--cumulative');
    assert.notEqual(cumulative.status, 0);
    assert.match(cumulative.stderr, /was deleted or renamed/);
    if (action === 'deletion') {
      writeFileSync(migrationPath, migration);
      git('add', '.');
      commit('restore the original migration');
      assert.equal(check('HEAD^').status, 0);
      assert.equal(check(approvedMain, '--cumulative').status, 0);
    }
  });
}

test('cumulative history protects only the migration identity that reached main', t => {
  const { git, commit, migrationPath, migration, approvedMain, env } = migrationFixture(t);
  const main = git('branch', '--show-current');
  git('switch', '-q', '-c', 'proposed-migration');
  writeFileSync(migrationPath, migration);
  git('add', '.');
  commit('draft number');
  renameSync(migrationPath, migrationPath.replace(/\d{14}/, '29990101000000'));
  git('add', '-A');
  commit('renumber before merging');
  git('switch', '-q', main);
  git('merge', '--no-ff', '--quiet', '-m', 'admit final migration', 'proposed-migration');
  commit('unrelated merge');
  const checked = spawnSync('bash', ['scripts/check-postgres-migrations.sh', approvedMain, '--cumulative'], { encoding: 'utf8', env });
  assert.equal(checked.status, 0, checked.stderr);
});

test('only exact approved repair links compose across superseded pushes', t => {
  const { git, commit, migration, migrationPath, approvedMain, env } = migrationFixture(t);
  rmSync(migrationPath);
  const sql = 'migrations/postgres/v2_8/20261212010000_initial.sql';
  const script = 'scripts/check-postgres-migrations.sh';
  const check = (...refs) => spawnSync('bash', [script, ...refs], {encoding:'utf8',env});
  const hashes = [1, 2, 3].map(n => execFileSync('sha256sum', {input:migration.replace('SELECT 1','SELECT '+n)}).toString().split(' ')[0]);
  let validator = readFileSync(script,'utf8');
  const firstRepair = validator.match(/^KNOWN_(\w+)_VERSION="20261110010000"$/m)[1];
  validator = validator.replace('20261110010000','20261212010000');
  for (const [i,name] of [firstRepair,'PROGRESS'].entries()) {
    for (const [j,end] of ['BASE','CURRENT'].entries()) {
      const key = 'KNOWN_'+name+'_'+end+'_SHA=';
      validator = validator.replace(new RegExp(key+'".*"'),key+'"'+hashes[i+j]+'"');
    }
    writeFileSync(script,validator);
    writeFileSync(sql,migration.replace('SELECT 1','SELECT '+(i+2)));
    git('add','.'); commit('approved repair '+i);
    assert.equal(check('HEAD^').status,0);
  }
  assert.match(check(approvedMain).stderr,/was modified/);
  assert.equal(check(approvedMain,'--cumulative').status,0);
  writeFileSync(sql,migration.replace('SELECT 1','SELECT 4'));
  assert.match(check(approvedMain,'--cumulative').stderr,/was modified/);
});

test('cumulative validation uses data at introduction and rejects a later hidden edit', t => {
  const { git, commit, migrationPath, migration, approvedMain, env } = migrationFixture(t);
  const check = () => spawnSync('bash',['scripts/check-postgres-migrations.sh',approvedMain,'--cumulative'],{encoding:'utf8',env});
  writeFileSync(migrationPath,migration);
  git('add','.'); commit('first unvalidated addition');
  writeFileSync('scripts/postgres-migration-release.sh','readonly CURRENT_RELEASE="v2_10"\n');
  git('add','.'); commit('new release line');
  const valid = check();
  assert.equal(valid.status,0,valid.stderr);
  writeFileSync(migrationPath,migration.replace('SELECT 1','SELECT 2'));
  git('add','.'); commit('edit new migration');
  commit('unrelated merge');
  assert.match(check().stderr,/modified after introduction/);
});

test('admission uses current main to reject edits to migrations added while queued', async t => {
  const { directory, git, commit, migration, migrationPath, approvedMain } = migrationFixture(t);
  writeFileSync(migrationPath, migration); git('add', '.'); const currentMain = commit('main B');
  writeFileSync(migrationPath, migration.replace('SELECT 1', 'SELECT 2')); git('add', '.'); const source = commit('PR edits deployed migration');
  const pull = { number: 42, state: 'open', user: { login: 'Z-M-Huang' }, base: { ref: 'main', sha: approvedMain },
    head: { sha: source, repo: { full_name: fullName } }, labels: [] };
  const context = { repo: repository, actor: 'Z-M-Huang', eventName: 'pull_request_target', runId: 100,
    runNumber: 2358, runAttempt: 1, serverUrl: 'https://github.com', payload: { action: 'labeled', label: { name: 'deploy-test-image' }, pull_request: pull } };
  let current = pull, permission = 'admin', comparison = 'ahead', owner = 100, reads = 0, transferAt = Infinity;
  const logs = [];
  const github = { rest: { actions: { getWorkflowRun: async () => ({ data: { path: '.github/workflows/pr-test-image.yml', event: 'pull_request_target', created_at: '2026-12-12T00:00:00Z' } }) }, pulls: { get: async () => ({ data: current }) }, repos: {
    getCollaboratorPermissionLevel: async () => ({ data: { permission } }),
    getBranch: async () => ({ data: { commit: { sha: currentMain } } }),
    compareCommitsWithBasehead: async () => ({ data: { status: comparison } }), listCommitStatusesForRef: 'statuses', createCommitStatus: async () => {},
  } }, paginate: async () => { if (reads++ === transferAt) owner = 101; return ['Repository CI', 'PR test image policy', 'Production image E2E'].map(name => ({
    id: 1, context: name, state: 'pending', creator: { login: 'github-actions[bot]' }, target_url: `https://github.com/${fullName}/actions/runs/${owner}`,
  })); } };
  const admit = () => policy.admitValidation({ github, context, core: { info: value => logs.push(JSON.parse(value)) },
    head: source, repository: fullName, base: pull.base.sha, runCI: true, reviewGatedCI: true });
  const admittedMain = await admit();
  assert.equal(admittedMain, currentMain);
  assert.equal(spawnSync('bash', [join(directory, 'scripts/check-postgres-migrations.sh'), approvedMain], { encoding: 'utf8' }).status, 0);
  const checked = spawnSync('bash', [join(directory, 'scripts/check-postgres-migrations.sh'), admittedMain], { encoding: 'utf8' });
  assert.notEqual(checked.status, 0);
  assert.match(checked.stderr, /deployed migration version .* was modified/);
  assert.equal(logs.find(value => value.event === 'validation_admitted').outcome, 'running');
  permission = 'write'; await assert.rejects(admit(), /approval/); permission = 'admin';
  current = { ...pull, head: { ...pull.head, sha: 'd'.repeat(40) } }; await assert.rejects(admit(), /approval/); current = pull;
  comparison = 'behind'; await assert.rejects(admit(), /current main/); comparison = 'ahead';
  owner = 101; await assert.rejects(admit(), /owns/);
  owner = 100; transferAt = reads + 1;
  const admittedCount = logs.filter(value => value.event === 'validation_admitted').length;
  await assert.rejects(admit(), /owns/);
  assert.equal(logs.filter(value => value.event === 'validation_admitted').length, admittedCount);
});

test('candidate receipt rejects wrong run, source, variant, hash, and artifact origin', async () => {
  const receipt = { source, tag: 'v2.9.5-rc.3', run_id: '100', run_attempt: '1', variant: 'production',
    producer_job: 'Build production candidate / Build stamped production candidate', platforms: ['amd64', 'arm64'].map(architecture => ({ platform: `linux/${architecture}`, child: `sha256:${'1'.repeat(64)}`, config: `sha256:${'2'.repeat(64)}` })),
    artifact_id: 12, artifact_hash: `sha256:${'c'.repeat(64)}`, digest: `sha256:${'d'.repeat(64)}` };
  const context = { repo: repository, eventName: 'workflow_run', workflow: 'Release prerelease', ref: 'refs/heads/main', runId: 100,
    payload: { workflow_run: { head_sha: source, event: 'push', head_branch: 'main', path: '.github/workflows/ci-push.yml', status: 'completed', conclusion: 'success', repository: { full_name: fullName }, head_repository: { full_name: fullName } } } };
  let artifact = { expired: false, workflow_run: { id: 100 }, digest: receipt.artifact_hash, name: `rc-production-${source}-1` };
  const github = { rest: { actions: { getWorkflowRun: async () => ({ data: run }), getArtifact: async () => ({ data: artifact }), listJobsForWorkflowRunAttempt: 'jobs', listWorkflowRunArtifacts: 'artifacts' } },
    paginate: async endpoint => endpoint === 'jobs' ? [successful(receipt.producer_job)] : [artifact] };
  const validate = value => history.authorizeCandidate({ github, context, raw: JSON.stringify(value) });
  assert.deepEqual(await validate(receipt), receipt);
  for (const change of [{ source: 'b'.repeat(40) }, { run_id: '99' }, { run_attempt: '2' }, { variant: 'demo' }, { tag: 'v2.9.5' }, { artifact_hash: '' }]) {
    await assert.rejects(validate({ ...receipt, ...change }), /trusted automatic/);
  }
  for (const [name, value] of [['event', 'workflow_dispatch'], ['head_branch', 'other'], ['path', 'wrong.yml'], ['status', 'in_progress'], ['conclusion', 'failure'], ['repository', { full_name: 'fork/repo' }], ['head_repository', { full_name: 'fork/repo' }]]) {
    const original = context.payload.workflow_run[name];
    context.payload.workflow_run[name] = value;
    await assert.rejects(validate(receipt), /untrusted main CI/);
    context.payload.workflow_run[name] = original;
  }
  artifact = { ...artifact, workflow_run: { id: 99 } };
  await assert.rejects(validate(receipt), /artifact identity/);
});

test('owned status reporting preserves a newer run and terminal results on cancellation', async () => {
  const writes = [];
  const context = { repo: repository, runId: 100, serverUrl: 'https://github.com' };
  const status = { sha: source, context: 'Repository CI', state: 'failure' };
  let latest = { id: 1, context: status.context, state: 'pending', creator: { login: 'github-actions[bot]' },
    target_url: `https://github.com/${fullName}/actions/runs/100` };
  const github = { rest: { repos: { listCommitStatusesForRef: 'statuses', createCommitStatus: async value => writes.push(value) } }, paginate: async () => [latest] };
  assert.equal(await policy.publishOwnedStatus({ github, context, status, pendingOnly: true }), true);
  latest = { ...latest, state: 'success' };
  assert.equal(await policy.publishOwnedStatus({ github, context, status, pendingOnly: true }), false);
  latest = { ...latest, target_url: `https://github.com/${fullName}/actions/runs/101` };
  assert.equal(await policy.publishOwnedStatus({ github, context, status }), false);
  assert.equal(writes.length, 1);
});

test('production history restarts a failed later page without mixing partial jobs or rerunning earlier attempts', async () => {
  const context = { repo: repository, runId: 100, runAttempt: 2, eventName: 'workflow_dispatch' };
  const matrix = JSON.stringify({ include: [{ name: 'identity_cleanup' }] });
  const job = (name, id, attempt) => ({ ...successful(name), run_id: 100, id, run_attempt: attempt });
  const scenario = 'identity_cleanup / Run identity_cleanup';
  const original = [job('Authorize and resolve production image', 1, 1), job('Rootless controller precheck', 2, 1),
    { ...job(scenario, 3, 1), conclusion: 'failure' }];
  const retry = { ...job(scenario, 4, 2), steps: ['Run scenario', 'Stop scenario stack'].map(successful) };
  const pages = [], observed = [];
  let failures = 1;
  const github = { rest: { actions: { listJobsForWorkflowRunAttempt: 'jobs' } },
    paginate: async (endpoint, { run_id, attempt_number, per_page }) => {
      assert.equal(endpoint, 'jobs');
      assert.equal(run_id, 100);
      assert.equal(per_page, 30);
      pages.push([attempt_number, 1]);
      if (attempt_number === 1) return original;
      const jobs = Array.from({ length: per_page }, (_, i) => job('other ' + i, 10 + i, 2));
      // A partial first page would either duplicate the retry or falsely prove it.
      if (failures) jobs[0] = { ...retry, id: 5 };
      pages.push([attempt_number, 2]);
      if (failures) {
        failures--;
        throw Object.assign(new Error('Bad Gateway'), { status: 502 });
      }
      return jobs.concat(retry);
    } };
  const verify = () => history.verifyProductionJobs({ github, context, matrix, postgresCount: 0, log: event => observed.push(event) });
  await verify();
  assert.deepEqual(pages, [[1, 1], [2, 1], [2, 2], [2, 1], [2, 2]]);
  assert.deepEqual(observed.map(event => event.observed[0].attempt), [1, 1, 2]);
  assert.equal(observed.at(-1).observed[0].id, retry.id);
  pages.length = observed.length = 0;
  failures = 3;
  await assert.rejects(verify(), /job history unavailable for run 100 attempt 2 \(HTTP 502\)/);
  assert.deepEqual(pages, [[1, 1], [2, 1], [2, 2], [2, 1], [2, 2], [2, 1], [2, 2]]);
  assert.deepEqual(observed, []);
  retry.steps.pop();
  await assert.rejects(verify(), /cleanup is missing/);
  for (const invalid of [{ run_id: 101 }, { run_attempt: 0 }, { run_attempt: 2 }, { run_attempt: null }]) {
    original[2] = { ...job(scenario, 3, 1), ...invalid };
    await assert.rejects(verify(), /invalid job identity for run 100 attempt 1/);
  }
});

test('production aggregate rejects missing, skipped, duplicate and unclean scenario executions', async () => {
  const matrix = JSON.stringify({ include: [{ name: 'full' }, { name: 'mcp_sdk_parity' }] });
  const context = { repo: repository, runId: 100, runAttempt: 1, eventName: 'workflow_run' };
  const names = ['Authorize and resolve production image', 'Rootless controller precheck',
    ...Array.from({ length: 7 }, (_, i) => `PostgreSQL precheck shard ${i}`),
    'evidence_telemetry_portal / Run evidence_telemetry_portal', 'mcp_sdk_parity / Run mcp_sdk_parity'];
  const complete = names.map(name => ({ ...successful('Verify complete production candidate / ' + name), run_id: context.runId,
    steps: ['Run scenario', 'Stop scenario stack'].map(successful) }));
  let jobs = complete;
  const github = { rest: { actions: { listJobsForWorkflowRunAttempt: 'jobs' } }, paginate: async () => jobs };
  await history.verifyProductionJobs({ github, context, matrix, postgresCount: 7 });
  jobs = [...complete, { ...successful('Verify complete production candidate / PostgreSQL precheck shard 7'), run_id: context.runId }];
  await assert.rejects(history.verifyProductionJobs({github,context,matrix,postgresCount:7}), /unexpected/);
  await history.verifyProductionJobs({github,context,matrix,postgresCount:8});
  await assert.rejects(history.verifyProductionJobs({github,context,matrix,postgresCount:9}), /shard 8/);
  for (let i = 0; i < complete.length; i++) {
    jobs = complete.filter((_, index) => index !== i);
    await assert.rejects(history.verifyProductionJobs({ github, context, matrix, postgresCount: 7 }), /required production job/);
    jobs = complete.map((job, index) => index === i ? { ...job, conclusion: 'skipped' } : job);
    await assert.rejects(history.verifyProductionJobs({ github, context, matrix, postgresCount: 7 }), /required production job/);
  }
  jobs = [...complete, complete[0]];
  await assert.rejects(history.verifyProductionJobs({ github, context, matrix, postgresCount: 7 }), /required production job/);
  jobs = complete.map(job => ({ ...job, steps: [] }));
  await assert.rejects(history.verifyProductionJobs({ github, context, matrix, postgresCount: 7 }), /cleanup is missing/);
});

test('last-success discovery paginates metadata and retains retried legacy publication across seeds and stable tags', async t => {
  const { git, commit } = fixture(t);
  const baseline = commit('released'); git('tag', 'v2.9.5-rc.0');
  const failed = commit('failed product'); git('tag', 'v2.9.5-rc.1'); git('tag', 'v2.9.5-rc.2'); git('tag', 'v2.9.5');
  const candidate = commit('new candidate');
  const trusted = (id, sha, extra = {}) => ({ ...run, id, display_title: `Release prerelease: ${sha}`, head_sha: candidate,
    created_at: '2026-12-12T00:00:00Z', updated_at: '2026-12-12T01:00:00Z', ...extra });
  const automatic = [trusted(1, baseline, { run_attempt: 2 }), trusted(2, failed, { conclusion: 'failure' }),
    trusted(3, candidate), { ...trusted(4, failed), path: '.github/workflows/start-prerelease.yml', event: 'workflow_dispatch' }];
  const legacy = ['Classify release changes', 'Prepare prerelease', 'Rehearse migrations on staging data / Authorize rehearsal revision',
    'Rehearse migrations on staging data / Rehearse migrations on staging data', 'Publish demo image / Build and push demo image',
    'Verify changed Python prerelease / Verify Python release artifacts', 'Publish prerelease image / Build and push prerelease image', 'Publish changed Python prerelease'].map((name, i) => ({ ...successful(name), id: i + 1 }));
  const releases = [{ id: 1, tag_name: 'v2.9.5-rc.0', prerelease: true, draft: false, published_at: '2026-12-12T00:02:00Z' },
    { id: 2, tag_name: 'v2.9.5-rc.1', prerelease: true, draft: false, published_at: '2026-12-12T00:03:00Z' },
    { id: 3, tag_name: 'v2.9.5-rc.2', prerelease: true, draft: false, body: '', published_at: '2026-12-12T00:04:00Z' },
    { id: 4, tag_name: 'v2.9.5', prerelease: false, draft: false }];
  const endpoints = [];
  const github = { rest: { actions: { listWorkflowRuns: 'runs', listJobsForWorkflowRunAttempt: 'jobs',
    getWorkflowRunAttempt: async args => ({ data: { ...automatic.find(value => value.id === args.run_id), run_started_at: args.attempt_number === 2 ? '2026-12-12T00:30:00Z' : '2026-12-12T00:00:00Z' } }) }, repos: { listReleases: 'releases' } },
    paginate: async (endpoint, args) => {
      endpoints.push(endpoint);
      if (endpoint === 'runs') { assert.equal(args.per_page, 100); return automatic; }
      if (endpoint === 'releases') return releases;
      if (args.run_id === 1) return legacy;
      return [successful('Classify release changes'), successful('No prerelease required')];
    } };
  const logs = [];
  const receipt = await history.lastSuccessfulPrerelease({ github, repository, candidate, log: item => logs.push(item) });
  assert.equal(receipt.tag, 'v2.9.5-rc.0');
  assert.equal(receipt.source, baseline);
  assert.equal(receipt.attempt, 2);
  assert.ok(endpoints.includes('runs') && endpoints.includes('releases'));
  assert.ok(logs.some(value => value.reason === 'failure'));
  legacy.push(skippedPublisher);
  await assert.rejects(history.lastSuccessfulPrerelease({ github, repository, candidate }), /no fully successful/);
  legacy.pop();
  releases.push({ ...releases[0], id: 9 });
  await assert.rejects(history.lastSuccessfulPrerelease({ github, repository, candidate }), /unique tag/);
});

test('merge, squash and linear rebase histories emit the GitHub title only at each final merge', async t => {
  const { git, commit } = fixture(t);
  const base = commit('baseline'); git('tag', 'v2.9.5-rc.0');
  const branch = git('symbolic-ref', '--short', 'HEAD');
  git('checkout', '--quiet', '-b', 'merged-feature'); commit('side one');
  git('checkout', '--quiet', branch); git('merge', '--quiet', '--no-ff', '-m', 'merge without a PR subject', 'merged-feature');
  const merge = git('rev-parse', 'HEAD');
  git('checkout', '--quiet', '-b', 'squashed-feature');
  writeFileSync(join(process.cwd(), 'change.txt'), 'squashed'); git('add', 'change.txt'); git('commit', '--quiet', '-m', 'side two');
  git('checkout', '--quiet', branch); git('merge', '--quiet', '--squash', 'squashed-feature'); git('commit', '--quiet', '-m', 'squash without a PR subject');
  const squash = git('rev-parse', 'HEAD');
  commit('first rebased commit'); const rebase = commit('final rebased commit');
  const entries = new Map([[merge, { number: 1, title: 'Merge title' }], [squash, { number: 2, title: 'Squash title' }], [rebase, { number: 3, title: 'Rebased title' }]]);
  const github = { rest: { repos: { listPullRequestsAssociatedWithCommit: 'associated' } }, paginate: async (_, args) => entries.has(args.commit_sha) ? [{
    ...entries.get(args.commit_sha), merge_commit_sha: args.commit_sha, merged_at: '2026-12-12T00:00:00Z', base: { ref: 'main', repo: { full_name: fullName } },
  }] : [] };
  const notes = await history.renderNotes({ github, repository, baseline: { source: base, tag: 'v2.9.5-rc.0' }, candidate: rebase, tag: 'v2.9.5-rc.1' });
  assert.deepEqual([...notes.matchAll(/\/pull\/(\d+)\)/g)].map(value => value[1]), ['1', '2', '3']);
  assert.doesNotMatch(notes, /without a PR subject|rebased commit/);
});

function mainEvidence(source) {
  const {digest, schedule, key} = scheduler;
  const artifacts = [], archives = new Map(), jobs = [];
  function upload(name, file, value) {
    const bytes=execFileSync('python3',['-c',`import io,sys,zipfile
b=io.BytesIO()
with zipfile.ZipFile(b,"w") as z: z.writestr(sys.argv[1],sys.stdin.buffer.read())
sys.stdout.buffer.write(b.getvalue())`,file],{input:JSON.stringify(value)});
    const id = archives.size+1000;
    archives.set(id,bytes);
    const artifact={id,name,size_in_bytes:bytes.length,workflow_run:{id:10},digest:'sha256:'+digest(bytes)};
    artifacts.push(artifact);
    return artifact;
  }
  const rows = ['fixture/TestFirst','fixture/TestSecond','ordinary','session','audit','parallel','evidence_only','storage'].map((id,i) => ({
    id, name:'Test'+i, package:'./fixture', ...(i>=2?{profile:id,coverageOnly:true}:{})
  }));
  const plan = {...schedule('combined',rows),history:[],issued:1,environment:pgMatrix.environment,policy:pgMatrix.policyDigest(),
    run:'10',image:'',source,candidate:digest('')};
  plan.inventory=digest(plan.rows);
  plan.generation=1;
  const hash=digest(plan), id=upload('pg-plan-combined-'+hash,'plan.json',plan).id;
  const seals=[];
  for(const {part,stages} of plan.workers) {
    const name=part.startsWith('source-')?'PostgreSQL source '+part:'Go coverage '+part;
    jobs.push(successful('CI / '+name));
    const receipt={part,attempt:1,plan:hash,source,image:'',run:'10',profiles:digest(part),
      runner:plan.runner,cleanup:stages.length,
      times:Object.fromEntries(rows.filter(r=>stages.flat().includes(r.id)).map(r=>[key(r),10]))};
    upload('pg-proof-combined-'+part+'-1','receipt.json',receipt);
    seals.push(digest(receipt));
  }
  jobs.push(successful('Check latest main and migration baseline'), successful('CI / PostgreSQL migration history'),
    {...successful('CI / Aggregate repository CI'),steps:[successful('Confirm main before exporting results')]});
  const value={source,run:10,attempt:1,merged:digest(seals),ref:JSON.stringify({hash,id,count:plan.workers.length})};
  const main=upload('pg-main-1','source.json',value);
  return {upload,archives,artifacts,jobs:jobs.map((j,i)=>({...j,id:i+1000,run_id:10})),proof:{...value,artifact:main.id,digest:main.digest}};
}

function releaseFixture(sourceSHA = source) {
  const source = sourceSHA;
  const context = { repo: repository, eventName: 'workflow_run', workflow: 'Release prerelease', ref: 'refs/heads/main',
    runId: 100, runAttempt: 1, actor: 'Z-M-Huang', payload: { workflow_run: null } };
  const ci = { id: 10, run_attempt: 1, workflow_id: 30, path: '.github/workflows/ci-push.yml', event: 'push',
    head_branch: 'main', head_sha: source, status: 'completed', conclusion: 'success', repository: { full_name: fullName }, head_repository: { full_name: fullName } };
  context.payload.workflow_run = { ...ci };
  const codeql = { id: 20, run_attempt: 1, path: '.github/workflows/codeql.yml', event: 'push', head_branch: 'main', head_sha: source, status: 'completed', conclusion: 'success' };
  const production = { source, tag: 'v2.9.5-rc.3', variant: 'production', run_id: '100', run_attempt: '1',
    producer_job: 'Build production candidate / Build stamped production candidate',
    digest: 'sha256:' + '1'.repeat(64), artifact_id: 11, artifact_hash: 'sha256:' + 'a'.repeat(63) + '1',
    platforms: ['amd64', 'arm64'].map((architecture, index) => ({ platform: `linux/${architecture}`, child: `sha256:${String(index + 1).repeat(64)}`, config: `sha256:${String(index + 3).repeat(64)}` })) };
  const python = { package_id: '14', package_hash: 'sha256:'+'c'.repeat(64), package_attempt: '1', pair: 'd'.repeat(64),
    source_sha: source, should_publish: 'true', decision_attempt: '1', artifact_id: '13', artifact_hash: `sha256:${'b'.repeat(64)}`, producer_attempt: '1' };
  const artifacts = [{ id: production.artifact_id, name: `rc-production-${source}-1`, digest: production.artifact_hash, workflow_run: { id: 100 }, expired: false }];
  artifacts.push({ id: 13, name: 'python-release-1', digest: python.artifact_hash, workflow_run: { id: 100 }, expired: false });
  artifacts.push({ id: 14, name: 'python-package-1', digest: python.package_hash, workflow_run: { id: 100 }, expired: false });
  for (const name of ['3.11-latest','3.12-latest','3.13-latest','3.14-latest','3.12-minimum'])
    artifacts.push({id:artifacts.length+12,name:'python-install-14-'+python.pair+'-'+name+'-1',workflow_run:{id:100}});
  const evidence=mainEvidence(source);
  const productionNames = ['Authorize and resolve production image', 'Rootless controller precheck',
    'evidence_telemetry_portal / Run evidence_telemetry_portal', 'mcp_sdk_parity / Run mcp_sdk_parity', 'Aggregate production E2E results'];
  const jobs = ['Classify release changes', 'Rehearse migrations on staging data / Authorize rehearsal revision', 'Rehearse migrations on staging data / Rehearse migrations on staging data',
    'Verify changed Python prerelease / Resolve Python release source', 'Verify changed Python prerelease / Verify Python release artifacts',
    'Verify changed Python prerelease / Build stamped Python distributions',
    ...['3.11', '3.12', '3.13', '3.14'].map(version => `Verify changed Python prerelease / Verify stamped Python ${version} (latest)`),
    'Verify changed Python prerelease / Verify stamped Python 3.12 (minimum)', production.producer_job,
    ...productionNames.map(name => 'Verify complete production candidate / ' + name)].map((name, id) => ({ ...successful(name), id: id + 1, run_id: context.runId,
      steps: ['Run scenario', 'Stop scenario stack'].map(successful) }));
  const logs = [];
  const github = { rest: { actions: { getWorkflow: async () => ({ data: { id: 30 } }),
    getWorkflowRun: async args => ({ data: args.run_id === 10 ? ci : { ...run, run_attempt: 1 } }),
    getWorkflowRunAttempt: async args => ({ data: args.run_id === 10 ? ci : run }), listWorkflowRuns: 'runs', listJobsForWorkflowRunAttempt: 'jobs',
    downloadArtifact:async args=>({data:evidence.archives.get(args.artifact_id)}),
    getArtifact: async args => ({ data: artifacts.find(value => value.id === args.artifact_id) }), listWorkflowRunArtifacts: 'artifacts' },
    codeScanning: { listRecentAnalyses: 'analyses' } },
    paginate: async (endpoint, args) => {
      if (endpoint === 'runs') return [codeql];
      if (endpoint === 'artifacts') return args.run_id===10?evidence.artifacts:artifacts;
      if (endpoint === 'analyses') return ['actions', 'go', 'javascript-typescript'].map((language, index) => ({ id: index + 1, created_at: '2026-12-12T00:01:00Z', commit_sha: source, ref: 'refs/heads/main', category: `/language:${language}`, analysis_key: '.github/workflows/codeql.yml:analyze', error: '' }));
      if (args.run_id === 10) return evidence.jobs;
      if (args.run_id === 20) return ['CodeQL analysis', 'Analyze (actions)', 'Analyze (go)', 'Analyze (javascript-typescript)'].map(successful);
      return jobs;
    } };
  const core = { info: value => logs.push(JSON.parse(value)), error: value => logs.push(JSON.parse(value)) };
  const parameters = { github, context, core, source, sourceProof:evidence.proof, postgresCount: 0, tag: production.tag, upstream: { ...ci }, production: JSON.stringify(production),
    verifiedProduction: JSON.stringify(production), python, registry: { scenarios: [{ name: 'full' }, { name: 'mcp_sdk_parity' }] } };
  return { github, parameters, jobs, logs, evidence, ci, codeql, artifacts, production };
}

test('publication fence rechecks upstream CI, producer identity, test attempts and all stamped Python cases', async () => {
  const fixture = releaseFixture();
  await history.verifyPublicationFence(fixture.parameters);
  assert.equal(fixture.logs.at(-1).outcome, 'success');
  fixture.ci.conclusion = 'failure';
  await assert.rejects(history.verifyPublicationFence(fixture.parameters), /exact successful/); fixture.ci.conclusion = 'success';
  fixture.codeql.conclusion = 'failure';
  await assert.rejects(history.verifyPublicationFence(fixture.parameters), /CodeQL failed/); fixture.codeql.conclusion = 'success';
  for (const name of ['Verify changed Python prerelease / Verify stamped Python 3.14 (latest)', fixture.production.producer_job,
    'Verify complete production candidate / mcp_sdk_parity / Run mcp_sdk_parity']) {
    const job = fixture.jobs.find(value => value.name === name); job.conclusion = 'failure';
    await assert.rejects(history.verifyPublicationFence(fixture.parameters)); job.conclusion = 'success';
  }
  for (const name of [fixture.production.producer_job, 'Verify complete production candidate / Aggregate production E2E results']) {
    const missing = releaseFixture();
    const index = missing.jobs.findIndex(job => job.name === name);
    assert.notEqual(index, -1);
    missing.jobs.splice(index, 1);
    await assert.rejects(history.verifyPublicationFence(missing.parameters));
  }
  const failedCleanup = releaseFixture();
  failedCleanup.jobs.find(job => job.name.endsWith('/ Run mcp_sdk_parity')).steps[1].conclusion = 'failure';
  await assert.rejects(history.verifyPublicationFence(failedCleanup.parameters));
  fixture.parameters.verifiedProduction = JSON.stringify({ ...fixture.production, digest: `sha256:${'f'.repeat(64)}` });
  await assert.rejects(history.verifyPublicationFence(fixture.parameters), /current candidate artifact/);
  fixture.parameters.verifiedProduction = fixture.parameters.production;
  fixture.artifacts.push({ ...fixture.artifacts[0], id: 99, name: `rc-production-${source}-2`, expired: true });
  await assert.rejects(history.verifyPublicationFence(fixture.parameters), /newer candidate/); fixture.artifacts.pop();
  fixture.parameters.python.artifact_hash = `sha256:${'0'.repeat(64)}`;
  await assert.rejects(history.verifyPublicationFence(fixture.parameters), /distribution artifact/);
  fixture.parameters.python.artifact_hash = fixture.artifacts.find(value => value.id === 13).digest;
  const stamp = fixture.artifacts.find(a=>a.name.endsWith('3.12-minimum-1'));
  stamp.expired = true;
  await assert.rejects(history.verifyPublicationFence(fixture.parameters),/missing or ambiguous Python/);
  stamp.expired = false;
  for(const change of [{pair:'d'.repeat(63)+'a'},{package_attempt:'2'},{package_id:'15'},{package_hash:'sha256:'+'b'.repeat(64)}]) {
    const python = {...fixture.parameters.python,...change};
    await assert.rejects(history.verifyPublicationFence({...fixture.parameters,python}),/Python/);
  }
  const aggregate=fixture.evidence.jobs.find(job=>job.name==='CI / Aggregate repository CI');
  aggregate.steps[0].conclusion='skipped';
  await assert.rejects(history.verifyPublicationFence(fixture.parameters),/completion proof/);
  aggregate.steps[0].conclusion='success';
  fixture.parameters.python.should_publish = 'false';
  await history.verifyPublicationFence(fixture.parameters);
  assert.ok(fixture.logs.some(value => value.event === 'production_job_evidence' && value.observed[0]?.cleanup === 'success'));
});

test('admission preserves automatic compatibility, other-author and external-fork paths', async () => {
  for (const [gated, action, author, headRepository, expectedCI] of [[false, 'opened', 'Z-M-Huang', fullName, false],
    [true, 'labeled', 'contributor', fullName, false], [true, 'labeled', 'external', 'external/dense-mem', true]]) {
    const pull = { number: 42, state: 'open', user: { login: author }, base: { ref: 'main', sha: 'b'.repeat(40) },
      head: { sha: source, repo: { full_name: headRepository } }, labels: [] };
    const context = { repo: repository, actor: 'Z-M-Huang', eventName: 'pull_request_target', runId: 100,
      runNumber: 2358, runAttempt: 1, serverUrl: 'https://github.com', payload: { action, label: { name: 'deploy-test-image' }, pull_request: pull } };
    const writes = [];
    const github = { rest: { actions: { getWorkflowRun: async () => ({ data: { path: '.github/workflows/pr-test-image.yml', event: 'pull_request_target', created_at: '2026-12-12T00:00:00Z' } }) },
      pulls: { get: async () => ({ data: pull }) }, repos: {
        getCollaboratorPermissionLevel: async args => { if (args.username === 'external') throw Object.assign(new Error('not a collaborator'), { status: 404 }); return { data: { permission: 'admin' } }; },
        getBranch: async () => ({ data: { commit: { sha: pull.base.sha } } }), compareCommitsWithBasehead: async () => ({ data: { status: 'ahead' } }),
        listCommitStatusesForRef: 'statuses', createCommitStatus: async value => writes.push(value),
      } }, paginate: async () => ['PR test image policy', 'Production image E2E', ...(expectedCI ? ['Repository CI'] : [])].map(context => ({
        id: 1, context, state: 'pending', creator: { login: 'github-actions[bot]' }, target_url: `https://github.com/${fullName}/actions/runs/100`,
      })) };
    await policy.admitValidation({ github, context, core: { info() {} }, head: source, repository: headRepository, base: pull.base.sha, runCI: expectedCI, reviewGatedCI: gated });
    assert.ok(writes.every(value => value.description === 'Approved full validation is running.'));
    assert.equal(writes.some(value => value.context === 'Repository CI'), expectedCI);
  }
});

test('manual seed quiescence uses the actual triggering source and a complete decision', async () => {
  const start = workflowJob(await readWorkflow('start-prerelease.yml'), 'start-prerelease');
  const step = start.steps.find(value => value.name === 'Require quiescent release state');
  const execute = new (Object.getPrototypeOf(async function () {}).constructor)('github', 'context', 'core', 'process', 'require', step.with.script);
  const valid = { ...run, status: 'completed', conclusion: 'success' };
  let jobs = [successful('Classify release changes'), { ...successful('No prerelease required'), steps: [successful('Record confirmed no-release decision')] }];
  const github = { rest: { actions: { listWorkflowRuns: 'runs', listJobsForWorkflowRunAttempt: 'jobs' } },
    paginate: async (endpoint, args) => endpoint === 'jobs' ? jobs : args.workflow_id === 'release.yml' ? [] : [valid,
      { ...valid, id: 101, display_title: `Release prerelease: ${'b'.repeat(40)}`, head_sha: source }] };
  const invoke = () => execute(github, { repo: repository }, {}, { env: { TARGET_SHA: source } }, path => path.endsWith('prerelease-history.cjs') ? history : cleanup);
  await invoke();
  jobs = [...jobs, successful('Publish complete prerelease v2.9.5-rc.3')];
  await assert.rejects(invoke(), /proven publication/);
  jobs = [successful('Classify release changes')];
  await assert.rejects(invoke(), /proven publication/);
});

test('structured log evidence diagnoses a missing scenario and reconstructs chunks without operational secrets', async () => {
  const { workflowEvents, loggedGate } = await import('../../.github/scripts/workflow-events.cjs');
  const entries = [];
  const context = { repo: repository, runId: 100, runAttempt: 2, actor: 'Z-M-Huang' };
  const core = { info: value => entries.push(JSON.parse(value)), error: value => entries.push(JSON.parse(value)) };
  const env = { GITHUB_WORKFLOW_SHA: source, GITHUB_JOB: 'fence', GITHUB_TOKEN: 'synthetic-operational-credential' };
  const log = workflowEvents({ context, core, env });
  log('payload', { admitted_title: 'token password secret are valid title text', diagnostic: 'x'.repeat(30000), detail: env.GITHUB_TOKEN });
  const chunks = entries.filter(value => value.event === 'diagnostic_chunk');
  assert.ok(chunks.length > 1);
  const reconstructed = JSON.parse(chunks.sort((a, b) => a.index - b.index).map(value => value.payload).join(''));
  assert.equal(reconstructed.detail, '[REDACTED]');
  assert.equal(reconstructed.admitted_title, 'token password secret are valid title text');
  const fixture = releaseFixture();
  fixture.jobs.splice(fixture.jobs.findIndex(value => value.name.endsWith('mcp_sdk_parity / Run mcp_sdk_parity')), 1);
  await assert.rejects(history.verifyPublicationFence(fixture.parameters), /Run mcp_sdk_parity/);
  const problem = fixture.logs.find(value => value.expected === 'mcp_sdk_parity / Run mcp_sdk_parity');
  assert.deepEqual(problem.observed, []);
  assert.equal(problem.outcome, 'failure');
  await assert.rejects(loggedGate({ context, core, env, name: 'fixture_error', operation: async () => { throw new Error(`blocked ${env.GITHUB_TOKEN}`); } }), /blocked/);
  assert.doesNotMatch(JSON.stringify(entries), /synthetic-operational-credential/);
  assert.ok(entries.some(value => value.outcome === 'failure' && value.job === 'fence' && value.attempt === 2 && value.retry));
});


const requireModule = createRequire(import.meta.url);
const AsyncFunction = Object.getPrototypeOf(async function () {}).constructor;

function githubScript(job, name) {
  const step = job.steps.find(value => value.name === name);
  assert.ok(step?.with?.script, name);
  return new AsyncFunction('github', 'context', 'core', 'process', 'require', step.with.script);
}

test('reserved full reruns fail visibly before rebuilding, even after main advances', async t => {
  const { git, commit } = fixture(t);
  const baseline = commit('released'); git('tag', 'v2.9.5-rc.0');
  const candidate = commit('candidate'); git('tag', 'v2.9.5-rc.1');
  const advanced = commit('main advanced');
  const { github, parameters, ci } = releaseFixture(candidate);
  parameters.context.payload.workflow_run = { ...ci };
  const published = { ...run, id: 44, display_title: `Release prerelease: ${baseline}` };
  let main = advanced;
  github.rest.repos = { getBranch: async () => ({ data: { commit: { sha: main } } }), listReleases: 'releases' };
  github.rest.actions.getWorkflowRunAttempt = async args => ({ data: args.run_id === 10 ? ci : published });
  const paginate = github.paginate;
  github.paginate = async (endpoint, args) => {
    if (args.run_id === ci.id) return paginate(endpoint, args);
    if (endpoint === 'runs') return [published];
    if (endpoint === 'releases') return [{ id: 1, tag_name: 'v2.9.5-rc.0', prerelease: true, draft: false }];
    return [successful('Publish complete prerelease v2.9.5-rc.0')];
  };
  const workflow = await readWorkflow('release-rc.yml');
  const execute = githubScript(workflow.jobs['classify-release'], 'Verify combined main and resolve publication range');
  const outputs = {};
  const core = { info() {}, error() {}, setOutput: (name, value) => { outputs[name] = value; } };
  const load = name => name.endsWith('prerelease-history.cjs') ? history : name.endsWith('workflow-events.cjs') ? requireModule('../../.github/scripts/workflow-events.cjs') : requireModule(name);
  for (main of [advanced, candidate]) {
    await assert.rejects(execute(github, parameters.context, core, process, load), /Reserved prerelease .* exact-byte recovery.*rerun failed jobs/);
    assert.equal(outputs.should_release, undefined);
  }
  git('tag', '-d', 'v2.9.5-rc.1'); main = advanced;
  await execute(github, parameters.context, core, process, load);
  assert.equal(outputs.should_release, 'false');
  assert.equal(outputs.is_latest_main, 'false');
});

test('candidate source selection uses merged local history and rejects an unmerged commit before checkout', async t => {
  const workflow = await readWorkflow('publish-image.yml');
  const job = workflow.jobs.candidate;
  const checkout = job.steps.find(step => step.uses?.startsWith('actions/checkout'));
  assert.equal(checkout.with.ref, '${{ github.workflow_sha }}');
  assert.equal(checkout.with['fetch-depth'], 0);
  const selection = runStep(job, 'git switch --quiet --detach');
  const { git, commit, directory, env } = fixture(t);
  const source = commit('merged candidate');
  const main = commit('main advanced');
  git('update-ref', 'refs/remotes/origin/main', main);
  git('switch', '--quiet', '-c', 'unmerged');
  const unmerged = commit('unmerged source');
  git('switch', '--quiet', '--detach', main);
  const invoke = source => spawnSync('bash', ['-c', selection.run], { cwd: directory, env: { ...env, SOURCE: source }, encoding: 'utf8' });
  const admission = runStep(job, '"$SOURCE" == "$UPSTREAM"');
  const approved = { ...env, SOURCE: source, UPSTREAM: source, TAG: 'v2.9.5-rc.3' };
  assert.equal(spawnSync('bash', ['-c', admission.run], { env: approved }).status, 0);
  for (const changes of [{ UPSTREAM: main }, { TAG: 'v2.9.5' }]) {
    assert.notEqual(spawnSync('bash', ['-c', admission.run], { env: { ...approved, ...changes } }).status, 0);
  }
  for (const valid of [source, main]) {
    const result = invoke(valid);
    assert.equal(result.status, 0, result.stderr);
    assert.equal(git('rev-parse', 'HEAD'), valid);
  }
  for (const invalid of [unmerged, 'HEAD', '']) {
    assert.notEqual(invoke(invalid).status, 0);
    assert.equal(git('rev-parse', 'HEAD'), main);
  }
  assert.ok(job.steps.indexOf(selection) < job.steps.findIndex(step => step.name === 'Build complete candidate layout'));
});

test('Python matrix and artifact build select receipt-owned merged source before stamping', async () => {
  const workflow = await readWorkflow('publish-python.yml');
  for (const name of ['matrix', 'package']) {
    const job = workflow.jobs[name];
    const checkout = job.steps.find(step => step.uses?.startsWith('actions/checkout'));
    assert.equal(checkout.with.ref, '${{ github.workflow_sha }}');
    assert.equal(checkout.with['fetch-depth'], 0);
    assert.equal(checkout.with['persist-credentials'], false);
    const select = runStep(job, 'release.py" checkout --receipt');
    const stamp = runStep(job, 'release.py" stamp --receipt');
    assert.ok(job.steps.indexOf(select) < job.steps.indexOf(stamp));
  }
  assert.equal(workflow.on.workflow_call.outputs.source_sha.value, '${{ jobs.source.outputs.source_sha }}');
});

test("copied jobs cannot certify a rebuilt production candidate at either release fence",async()=>{
  const {parameters,github,jobs,production,artifacts}=releaseFixture();
  parameters.context.runAttempt=2;
  const target=jobs.find(j=>j.name.endsWith("Rootless controller precheck"));
  Object.assign(target,{runner_id:7,completed_at:"2026-12-12T00:05:00Z"});
  const retry=jobs.filter(j=>j.name===production.producer_job || j.name.startsWith("Verify complete production candidate / "))
    .map(j=>({...j,id:j.id+100,run_attempt:2,created_at:"2026-12-12T00:06:00Z"}));
  const paginate=github.paginate;
  github.paginate=(endpoint,args)=>endpoint==="jobs"&&args.run_id===100&&args.attempt_number===2?retry:paginate(endpoint,args);
  const matrix=JSON.stringify({include:parameters.registry.scenarios});
  await assert.rejects(history.verifyProductionJobs({...parameters,matrix,minimumAttempt:2}),/predates candidate.*Rootless controller/);
  github.rest.actions.getWorkflowRun=async args=>({data:args.run_id===100?{...run,run_attempt:2}:parameters.upstream});
  production.run_attempt="2";
  artifacts[0].name=`rc-production-${source}-2`;
  parameters.production=parameters.verifiedProduction=JSON.stringify(production);
  await assert.rejects(history.verifyPublicationFence(parameters),/predates candidate.*Rootless controller/);
  retry.find(j=>j.name===target.name).runner_id=8;
  const obsolete = { ...successful("Verify complete production candidate / PostgreSQL precheck shard 7"), run_id: parameters.context.runId };
  jobs.push({...obsolete,id:900});
  await history.verifyProductionJobs({...parameters,matrix,minimumAttempt:2});
  await history.verifyPublicationFence(parameters);
  retry.push({...obsolete,id:901,run_attempt:2});
  await assert.rejects(history.verifyPublicationFence(parameters),/unexpected production precheck shard/);
  const workflow=await readWorkflow("release-rc.yml");
  const fence=Object.values(workflow.jobs).flatMap(j=>j.steps||[]).find(s=>s.id==="fence");
  assert.equal(fence.env.PLAN_REF,undefined);
  assert.match(fence.with.script,/verifyPublicationFence\(\{[^}]*sourceProof: plan.sourceProof/);
});

test("main CI evidence rejects an expired plan, foreign receipt and superseded upstream proof",async()=>{
  const {parameters,evidence}=releaseFixture();
  const plan=evidence.artifacts[0];
  plan.expired=true;
  await assert.rejects(history.verifyPublicationFence(parameters),/invalid plan.json/);
  plan.expired=false;
  evidence.artifacts[1].workflow_run.id=11;
  await assert.rejects(history.verifyPublicationFence(parameters),/invalid receipt.json/);
  evidence.artifacts[1].workflow_run.id=10;
  parameters.sourceProof={...parameters.sourceProof,run:11};
  await assert.rejects(history.verifyPublicationFence(parameters),/proof changed/);
});

test("only a reserved release retry can revalidate the original and a newer CI Push attempt", async () => {
  const { parameters, github, ci, evidence, logs } = releaseFixture();
  const latest = { ...ci, run_attempt: 2 };
  const actions = github.rest.actions;
  actions.getWorkflowRun = async args => ({ data: args.run_id === ci.id ? latest : { ...run, run_attempt: parameters.context.runAttempt } });
  actions.getWorkflowRunAttempt = async args => ({ data: args.run_id === ci.id ? (args.attempt_number === 2 ? latest : ci) : run });
  const paginate = github.paginate;
  github.paginate = async (endpoint, args) => {
    if (endpoint === 'jobs' && args.attempt_number === 2) {
      if (args.run_id === ci.id) return [{ ...successful('CI / Aggregate repository CI'), steps:[successful('Confirm main before exporting results')], id: 2000, run_id: ci.id, run_attempt: 2 }];
      if (args.run_id === parameters.context.runId) return [];
    }
    return paginate(endpoint, args);
  };
  const { ref, merged } = evidence.proof;
  const retry = { source, run: ci.id, attempt: 2, ref, merged };
  const aggregate = evidence.upload('pg-main-2', 'source.json', retry);
  await assert.rejects(history.verifyMainCI({ github, repository, upstream: ci, source }), /superseded/);
  await assert.rejects(history.verifyPublicationFence({ ...parameters, reserved: true }), /superseded/);
  parameters.context.runAttempt = 2;
  await assert.rejects(history.verifyPublicationFence(parameters), /superseded/);
  parameters.reserved = true;
  await history.verifyPublicationFence(parameters);
  assert.ok(logs.some(entry => entry.event === 'reserved_main_ci_reverified' && entry.original === 1 && entry.latest === 2));
  await assert.rejects(history.verifyPublicationFence({ ...parameters, sourceProof: { ...evidence.proof, artifact: 1 } }), /proof changed/);
  latest.conclusion = 'failure';
  await assert.rejects(history.verifyPublicationFence(parameters), /no exact successful execution/);
  latest.conclusion = 'success';
  const original = evidence.artifacts.find(a => a.id === evidence.proof.artifact);
  original.expired = true;
  await assert.rejects(history.verifyPublicationFence(parameters), /invalid source.json/);
  original.expired = false;
  evidence.artifacts.splice(evidence.artifacts.indexOf(aggregate), 1);
  await assert.rejects(history.verifyPublicationFence(parameters), /missing or ambiguous main/);
  const plan = JSON.parse(ref);
  const copy = evidence.upload('another-plan', 'plan.json', {});
  evidence.archives.set(copy.id, evidence.archives.get(plan.id));
  Object.assign(copy, { digest: evidence.artifacts[0].digest, size_in_bytes: evidence.artifacts[0].size_in_bytes });
  evidence.upload('pg-main-2', 'source.json', { ...retry, ref: JSON.stringify({ ...plan, id: copy.id }) });
  await assert.rejects(history.verifyPublicationFence(parameters), /reserved main PostgreSQL plan changed/);

  const workflow = await readWorkflow('release-rc.yml');
  const script = workflow.jobs['prepare-prerelease'].steps.find(step => step.id === 'fence').with.script;
  assert.match(script, /candidate tag identifies another source[\s\S]*verifyPublicationFence\(\{[^}]*reserved: existing === plan.tag/);
});
