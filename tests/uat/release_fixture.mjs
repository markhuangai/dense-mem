import { execFileSync } from 'node:child_process';
import { mkdtempSync, rmSync } from 'node:fs';
import { devNull, tmpdir } from 'node:os';
import { join } from 'node:path';

export function fixture(t) {
  const directory = mkdtempSync(join(tmpdir(), 'dense-mem-history-'));
  const prior = process.cwd();
  const env = Object.fromEntries(Object.entries(process.env).filter(([name]) => !name.startsWith('GIT_')));
  Object.assign(env, { GIT_CONFIG_GLOBAL: devNull, GIT_CONFIG_NOSYSTEM: '1' });
  const git = (...args) => execFileSync('git', args, { cwd: directory, encoding: 'utf8', env }).trim();
  git('init', '--quiet');
  git('config', 'user.email', 'history-test@example.invalid');
  git('config', 'user.name', 'History Test');
  process.chdir(directory);
  t.after(() => { process.chdir(prior); rmSync(directory, { recursive: true, force: true }); });
  const commit = title => { git('commit', '--quiet', '--allow-empty', '-m', title); return git('rev-parse', 'HEAD'); };
  return { directory, git, commit, env };
}
