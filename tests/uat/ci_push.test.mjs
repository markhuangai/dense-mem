import assert from 'node:assert/strict';
import { readdirSync } from 'node:fs';
import { test } from 'node:test';
import push from '../../.github/scripts/ci-push.cjs';
import { readWorkflow, runStep } from './workflow_helpers.mjs';
import { fixture } from './release_fixture.mjs';

const repository = { owner: 'markhuangai', repo: 'dense-mem' };
const fullName = 'markhuangai/dense-mem';
const source = 'a'.repeat(40);
const successful = name => ({ name, status: 'completed', conclusion: 'success', run_attempt: 1, started_at: '2026-12-12T00:00:00Z' });
const run = { id: 100, run_attempt: 1, status: 'completed', conclusion: 'success',
  path: '.github/workflows/release-rc.yml', event: 'workflow_run', head_branch: 'main',
  head_sha: 'b'.repeat(40), display_title: `Release prerelease: ${source}`,
  repository: { full_name: fullName }, head_repository: { full_name: fullName } };

test('only automatic current main CI shares a cancellation group and publishes proof', async () => {
  const workflow = await readWorkflow('ci-push.yml');
  const shared = await readWorkflow('ci-shared.yml');
  assert.deepEqual(workflow.on, { push: { branches: ['main'] } });
  assert.equal(workflow.jobs.ci.needs, 'admit');
  assert.equal(workflow.jobs.ci.concurrency['cancel-in-progress'], true);
  assert.equal(workflow.jobs.ci.concurrency.group,
    "${{ github.run_attempt == '1' && 'ci-push-main' || format('ci-push-retry-{0}', github.run_id) }}");
  assert.deepEqual(workflow.jobs.admit.permissions, { contents: 'read', actions: 'read' });
  assert.equal(workflow.jobs.admit.steps[0].with['fetch-depth'], 0);
  assert.match(workflow.jobs.admit.steps[1].with.script, /await requireTip/);
  assert.equal(workflow.jobs.ci.with['migration-history-base'], '${{ needs.admit.outputs.baseline }}');
  assert.equal(runStep(shared.jobs['postgres-migrations'], '--cumulative').if, "github.event_name == 'push'");
  for (const name of ['coverage-proof', 'coverage-merge', 'result']) {
    assert.match(shared.jobs[name].if, /^always\(\) && !cancelled\(\)/);
  }
  const steps = shared.jobs.result.steps;
  const recheck = steps.findIndex(step => step.with?.script?.includes('requireTip'));
  assert.ok(recheck >= 0 && recheck < steps.findIndex(step => step.id === 'verify'));
  for (const step of steps.filter(step => step.uses?.startsWith('actions/upload-artifact'))) {
    assert.match(step.if, /!cancelled\(\)/);
  }
});

test('every shared CI caller supplies the declared contract and only automatic main pushes share cancellation', async () => {
  const shared = await readWorkflow('ci-shared.yml');
  const { inputs, outputs } = shared.on.workflow_call;
  for (const {value} of Object.values(outputs)) {
    const [, job, key] = value.match(/jobs\.([\w-]+)\.outputs\.([\w-]+)/);
    assert.ok(shared.jobs[job].outputs[key], value);
  }
  const callers = [], referenced = new Set();
  for (const file of readdirSync('.github/workflows').filter(f => /\.ya?ml$/.test(f))) {
    const workflow = await readWorkflow(file);
    assert.doesNotMatch(JSON.stringify(workflow.concurrency ?? ''), /ci-push-(main|retry)/i, file);
    for (const [id, job] of Object.entries(workflow.jobs)) {
      const push = file === 'ci-push.yml' && id === 'ci';
      if (!push) assert.doesNotMatch(JSON.stringify(job.concurrency ?? ''), /ci-push-(main|retry)/i, file);
      if (job.uses !== './.github/workflows/ci-shared.yml') continue;
      callers.push(file);
      assert.deepEqual(job.permissions ?? workflow.permissions, {actions:'read', contents:'read'}, file);
      assert.equal(Object.hasOwn(job.with, 'migration-history-base'), push, file);
      for (const [key, input] of Object.entries(inputs)) {
        if (input.required) assert.ok(Object.hasOwn(job.with, key), file + ' ' + key);
      }
      for (const key of Object.keys(job.with)) assert.ok(Object.hasOwn(inputs, key), file + ' ' + key);
      for (const [, owner, key] of JSON.stringify(workflow).matchAll(/needs\.([\w-]+)\.outputs\.([\w-]+)/g)) {
        if (owner !== id) continue;
        assert.ok(Object.hasOwn(outputs, key), file + ' ' + key);
        referenced.add(key);
      }
    }
  }
  assert.deepEqual([...referenced].sort(), ['passed','source_proof']);
  assert.deepEqual(callers.sort(), ['ci-pr.yml','ci-push.yml','pr-validation.yml','production-image-e2e.yml']);
});

test('delayed admission and stale retries identify a failed, missing or canceled tip without validating it', async () => {
  const current = 'c'.repeat(40);
  let records, tags = [];
  const events = [];
  const context = { repo: repository, sha: source, serverUrl: 'https://github.com', runAttempt: 1 };
  const github = { paginate: async () => tags, rest: { repos: { getBranch: async () => ({ data: { commit: {sha: current} } }) },
    actions: { listWorkflowRuns: async args => {
      assert.equal(args.head_sha, current);
      return { data: { workflow_runs: records } };
    } } } };
  const admit = () => push.requireTip({github, context, log: (_, fields) => events.push(fields)});
  for (const state of ['cancelled','failure','missing','in_progress']) {
    records = state === 'missing' ? [] : [{ id: 123, conclusion: state === 'in_progress' ? null : state, status: state }];
    await assert.rejects(admit(), /Superseded by main/);
    assert.equal(events.at(-1).state, state);
    if (state === 'cancelled') assert.match(events.at(-1).action, /Re-run all jobs/);
    context.runAttempt = 2;
  }
  tags = [{name: 'v2.9.9-rc.0', commit:{sha:source}}];
  await admit();
  assert.equal(events.at(-1).tag,tags[0].name);
  context.runAttempt = 1;
  await assert.rejects(admit(), /Superseded/);
  context.sha = current;
  context.runAttempt = 2;
  await admit();
  assert.equal(events.at(-1).source, current);
});

test('latest combined push spans two or three merges, verifies attempts and paginates before using a release', async t => {
  const { git, commit } = fixture(t);
  const good = commit('previous successful main');
  const first = commit('merge A');
  const second = commit('merge B');
  const context = { repo: repository, sha: second, payload: {before:first} };
  const trusted = { ...run, path: '.github/workflows/ci-push.yml', workflow_id: 10, event: 'push', head_sha: good };
  let latest = trusted;
  let pages = [[{ ...trusted, id: 102, head_sha: first, conclusion: 'cancelled' }, trusted]];
  let releases = [], jobs = ['CI / Aggregate repository CI','CI / PostgreSQL migration history'].map(successful);
  const github = { rest: { actions: {
    getWorkflow: async () => ({data:{id:10}}),
    listWorkflowRuns: async ({page}) => ({data:{workflow_runs: pages[page-1]}}),
    getWorkflowRunAttempt: async ({run_id,attempt_number}) => {
      assert.equal(run_id, trusted.id);
      assert.equal(attempt_number, 1);
      return { data: latest };
    }, listJobsForWorkflowRunAttempt: 'jobs',
  }, repos: { listReleases: async () => ({data:releases}) } }, paginate: async () => jobs };
  const resolve = () => push.migrationBaseline({github, context, log:()=>{}});
  assert.equal(await resolve(),good);
  context.sha = commit('merge C'); context.payload.before = second;
  pages = [Array(100).fill({ ...trusted, head_sha: second, conclusion:'failure' }),pages[0]];
  assert.equal(await resolve(),good);
  latest = {...trusted, run_attempt:2};
  await assert.rejects(resolve(), /invalid main CI attempt/);
  latest = {...trusted, conclusion:'cancelled'};
  await assert.rejects(resolve(), /untrusted/);
  latest = trusted;
  jobs = jobs.slice(1);
  await assert.rejects(resolve(), /missing successful/);
  pages = [[trusted,{...trusted,id:101}]];
  await assert.rejects(resolve(), /ambiguous/);
  pages = [[]];
  git('tag','v2.9.8-rc.1',good);
  await assert.rejects(resolve(), /no verified/);
  releases = [{prerelease:true, draft:false, tag_name:'v2.9.8-rc.1', published_at:'2026-12-10T12:00:00Z'}];
  assert.equal(await resolve(),good);
  releases[0].draft = true;
  await assert.rejects(resolve(), /no verified/);
});

test('a retry before or after listing cannot erase a successful migration boundary', async t => {
  const { commit } = fixture(t);
  const older = commit('previous success');
  const before = commit('latest successful migration');
  const context = { repo:repository, sha:commit('newer main'), payload:{before} };
  const good = {...run, workflow_id:10, path:'.github/workflows/ci-push.yml', event:'push', head_sha:before};
  const prior = {...good, id:99, head_sha:older};
  const calls = [];
  let listed = good;
  const github = {rest:{actions:{
    getWorkflow: async () => ({data:{id:10}}),
    listWorkflowRuns: async () => ({data:{workflow_runs:[listed,prior]}}),
    getWorkflowRunAttempt: async ({run_id,attempt_number}) => {
      calls.push([run_id,attempt_number]);
      const attempt = run_id === prior.id ? prior : good;
      return {data:{...attempt,run_attempt:attempt_number,conclusion:attempt_number===2?'failure':'success'}};
    },
    listJobsForWorkflowRunAttempt: 'jobs',
  }},paginate:async (_, {attempt_number}) => {
    assert.equal(attempt_number, 1);
    return ['CI / Aggregate repository CI','CI / PostgreSQL migration history'].map(successful);
  }};
  const resolve = () => push.migrationBaseline({github,context,log:()=>{}});
  assert.equal(await resolve(),before);
  for (const conclusion of [null,'cancelled','failure']) {
    listed = {...good,run_attempt:3,status:conclusion?'completed':'in_progress',conclusion};
    assert.equal(await resolve(),before);
  }
  assert.deepEqual(calls,[[100,1],[100,2],[100,1],[100,2],[100,1],[100,2],[100,1]]);
  listed = {...good,run_attempt:2,conclusion:'failure'};
  github.rest.actions.getWorkflowRunAttempt = async ({run_id}) =>
    ({data:run_id===prior.id?prior:{...good,conclusion:'cancelled'}});
  assert.equal(await resolve(),older);
  for (const change of [{workflow_id:11},{head_sha:older},{id:99},{run_attempt:2},{status:'in_progress'},
    {head_repository:{full_name:'another/fork'}}]) {
    github.rest.actions.getWorkflowRunAttempt = async () => ({data:{...good,...change}});
    await assert.rejects(resolve(), /invalid main CI attempt|untrusted main CI trigger/);
  }
  github.rest.actions.getWorkflowRunAttempt = async () => { throw Error('attempt unavailable'); };
  await assert.rejects(resolve(),/attempt unavailable/);
});
