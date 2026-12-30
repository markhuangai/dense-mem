import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { cpSync, existsSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { fixture } from './release_fixture.mjs';

const source = fileURLToPath(new URL('../../', import.meta.url));
const pin = 'baeca4fab64388f9bd390ac4114de32bc4f68f51';
const migrations = 'migrations/postgres';
const archiveScript = 'scripts/postgres-v2-archive.sh';
const checkScript = 'scripts/check-postgres-migrations.sh';

test('the exact v2 archive replaces the entire deployed set and preserves history checks', t => {
  const { directory, git, commit, env } = fixture(t);
  const archive = join(directory, '.git', 'archive');
  const copy = name => cpSync(join(source, name), name, { recursive: true });
  // Hydrate once, including on a shallow checkout. All other probes run offline.
  execFileSync('bash', [archiveScript, archive], { cwd: source, env });
  env.DENSE_MEM_V2_ARCHIVE_REPO = existsSync(join(archive, 'objects.git'))
    ? join(archive, 'objects.git') : env.DENSE_MEM_V2_ARCHIVE_REPO || source;
  env.GIT_ALLOW_PROTOCOL = 'file';
  const pinned = join(archive, migrations);
  const inventory = readFileSync(join(archive, 'inventory'), 'utf8').trim().split('\n');
  assert.equal(inventory.length, 174);
  assert.equal(execFileSync('git', ['-C', env.DENSE_MEM_V2_ARCHIVE_REPO, 'rev-parse', pin + '^{commit}'], { env, encoding: 'utf8' }).trim(), pin);
  const release = join(archive, 'release');
  assert.ok(!existsSync(release));
  const build = spawnSync('bash', [archiveScript, archive, '--build-fixture'], {
    cwd: source, encoding: 'utf8',
    env: { ...env, GOPROXY: 'off', GOMODCACHE: join(archive, 'empty-cache'), GOWORK: 'off', GOTOOLCHAIN: 'local' },
  });
  assert.equal(build.status, 1, build.stderr);
  assert.equal(build.stderr.trim(), `v2.9.9 fixture build ${pin} stopped, offline module unavailable, preload the release module cache`);
  assert.ok(!existsSync(join(release, 'fixture')));
  assert.deepEqual(readFileSync(join(release, 'inventory')), readFileSync(join(archive, 'inventory')));
  assert.deepEqual(readFileSync(join(release, 'go.mod')),
    execFileSync('git', ['-C', env.DENSE_MEM_V2_ARCHIVE_REPO, 'show', pin + ':go.mod'], { env }));
  cpSync(pinned, migrations, { recursive: true });
  git('add', '.');
  const v2 = commit('shipped v2.9.9');
  rmSync(migrations, { recursive: true });
  for (const name of [archiveScript, checkScript, 'scripts/postgres-migration-release.sh',
    'scripts/package-v3-installer.sh', migrations, 'internal/storage/postgres/v3schema']) copy(name);
  git('add', '.');
  const v3 = commit('install v3 and archive v2');

  function check(base, cumulative = false, error) {
    const result = spawnSync('bash', [checkScript, base, ...(cumulative ? ['--cumulative'] : [])], { env, encoding: 'utf8' });
    if (!error) return assert.equal(result.status, 0, result.stderr);
    assert.notEqual(result.status, 0);
    assert.match(result.stderr, error);
  }
  check(v2);
  check(v2, true);
  check(v3);
  const old = inventory[0].split('  ')[1];
  cpSync(join(archive, old), old);
  check(v2, false, /missing from v3.sha256/);
  check(v3, false, /missing from v3.sha256/);
  rmSync(old);
  const script = readFileSync(archiveScript, 'utf8');
  assert.ok(script.includes(pin));
  writeFileSync(archiveScript, script.replace(pin, v2));
  check(v3, false, /immutable/);
  writeFileSync(archiveScript, script);
  const repo = env.DENSE_MEM_V2_ARCHIVE_REPO;
  env.DENSE_MEM_V2_ARCHIVE_REPO = directory;
  check(v3, false, /lacks v2.9.9/);
  env.DENSE_MEM_V2_ARCHIVE_REPO = repo;
  const file = join(archive, old);
  writeFileSync(file, readFileSync(file, 'utf8') + '\n');
  const result = spawnSync('bash', ['-c', 'source "$1" && postgres_inventory "$2" > changed && verify_v2_inventory changed',
    'test', archiveScript, archive], { env, encoding: 'utf8' });
  assert.notEqual(result.status, 0);
  assert.match(result.stderr, /does not match/);
  rmSync('changed');

  const active = join(migrations, 'v2_9');
  const entry = join(active, '20261226010001_v3_entry.sql');
  const manifest = join(migrations, 'v3.sha256');
  const modify = () => {
    writeFileSync(entry, readFileSync(entry, 'utf8') + '\n');
    const sum = execFileSync('sha256sum', [entry], { encoding: 'utf8' }).split(' ')[0];
    writeFileSync(manifest, readFileSync(manifest, 'utf8').replace(/^\w+(?=  .*_v3_entry.sql$)/m, sum));
  };
  modify();
  check(v3, false, /was modified/);
  git('add', '.');
  commit('edit deployed v3 SQL and its checksum');
  check(v2, true, /modified after introduction/);
  check(v3, true, /was modified/);
  copy(entry);
  copy(manifest);
  git('add', '.');
  commit('restore deployed v3 SQL');
  check(v2, true);
  const next = join(active, '20261230121501_later.sql');
  cpSync(entry, next);
  git('add', '.');
  commit('add a subsequent migration');
  rmSync(next);
  git('add', '.');
  commit('remove the subsequent migration');
  check(v2, true, /deleted or renamed/);
  check(v3, true, /deleted or renamed/);
});
