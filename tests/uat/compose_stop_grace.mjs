import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { existsSync } from "node:fs";
import { join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

export function proveComposeStopGrace() {
  const root = fileURLToPath(new URL("../../", import.meta.url));
  const daemonSocket = "/dev/null/dense-mem-compose-grace.sock";
  assert.equal(existsSync(daemonSocket), false, "offline Compose endpoint must not exist");
  const env = {
    PATH: process.env.PATH,
    HOME: process.env.HOME,
    ...(process.env.DOCKER_CONFIG ? { DOCKER_CONFIG: process.env.DOCKER_CONFIG } : {}),
    DOCKER_HOST: `unix://${daemonSocket}`,
    DENSE_MEM_IMAGE: "dense-mem:fixture",
    POSTGRES_PASSWORD: "compose-grace-fixture",
    CONTROL_PORTAL_TOKEN: "compose-grace-fixture",
    AI_API_KEY: "compose-grace-fixture",
    AI_VERIFIER_MODEL: "compose-grace-fixture",
  };
  for (const [variant, target] of [["config-v2", "server"], ["base", "server"], ["expert", "server"], ["demo", "demo"]]) {
    const args = ["compose", "--env-file", "/dev/null", "--project-name", "densemem-grace", "--profile", "*",
      "-f", join(root, "examples", `docker-compose.${variant}.yml`)];
    const render = (input) => {
      const result = spawnSync("docker", [...args, ...(input ? ["-f", "-"] : []), "config", "--format", "json"], {
        env, input, encoding: "utf8", timeout: 30_000, maxBuffer: 1024 * 1024,
      });
      assert.equal(result.status, 0, `${variant} Compose render failed; output suppressed`);
      return JSON.parse(result.stdout).services;
    };
    const services = render();
    assert.equal(services[target].stop_grace_period, "1m0s", `${variant} application shutdown allowance`);
    for (const [name, service] of Object.entries(services)) {
      if (name !== target) assert.equal(service.stop_grace_period, undefined, `${variant}/${name} shutdown allowance changed`);
    }
    const overridden = render(`services:\n  ${target}:\n    stop_grace_period: 5s\n`);
    assert.equal(overridden[target].stop_grace_period, "5s", `${variant} ordinary Compose override`);
    for (const name of Object.keys(services)) {
      if (name !== target) assert.deepEqual(overridden[name], services[name], `${variant}/${name} changed through override`);
    }
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  proveComposeStopGrace();
  console.log(JSON.stringify({ status: "ok", compose_stop_grace: "60s", compose_override: "5s", daemon_required: false }));
}
