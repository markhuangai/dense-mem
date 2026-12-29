#!/usr/bin/env bash
# Local disposable rehearsal. Never take a DSN, provider URL or key from the host.
set -euo pipefail
umask 077
cd "$(dirname "$0")/.."
if [[ -n "${DOCKER_HOST:-}" || "$(docker context inspect --format '{{.Endpoints.docker.Host}}')" != unix://* ]]; then
  echo "demo expiry requires the local Docker socket" >&2
  exit 1
fi
directory="$(mktemp -d "${TMPDIR:-/tmp}/demo-expiry.XXXXXXXX")"
project="demo-expiry-$(node -p 'crypto.randomUUID()')"
tag="$project:fixture"
compose=(docker compose --env-file /dev/null -p "$project" -f "$directory/compose.json")
cleanup_demo_expiry() {
  local status=$? remaining kind
  trap - EXIT INT TERM
  if [[ -s "$directory/compose.json" ]]; then
    "${compose[@]}" down --volumes --timeout 30 || status=1
    for kind in container volume network; do
      remaining="$(docker "$kind" ls -q --filter "label=com.docker.compose.project=$project")" || status=1
      [[ -z "$remaining" ]] || status=1
    done
  fi
  if [[ -s "$directory/image" ]]; then
    [[ "$(docker image inspect "$tag" --format '{{.Id}}')" == "$(cat "$directory/image")" ]] &&
      docker image rm "$tag" >/dev/null || status=1
  fi
  rm -f "$directory"/{image,example.json,compose.json}
  rmdir "$directory" || status=1
  printf 'demo_expiry project=%s exit=%d\n' "$project" "$status"
  exit "$status"
}
trap cleanup_demo_expiry EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
docker build -f Dockerfile.demo --iidfile "$directory/image" -t "$tag" .
printf 'demo_expiry project=%s image=%s\n' "$project" "$(cat "$directory/image")"
env -i PATH="$PATH" HOME="$HOME" DENSE_MEM_DEMO_IMAGE="$tag" \
  POSTGRES_PASSWORD=disposable-demo-fixture AI_API_KEY=synthetic-demo-fixture \
  AI_API_URL=http://provider:8787/v1 AI_VERIFIER_API_URL=http://provider:8787/v1 \
  AI_VERIFIER_API_KEY=synthetic-demo-fixture AI_VERIFIER_MODEL=dense-mem-e2e-verifier \
  AI_REMEMBER_MODEL=dense-mem-e2e-remember AI_API_EMBEDDING_DIMENSIONS=1536 \
  docker compose --env-file /dev/null -p "$project" -f examples/docker-compose.demo.yml config --format json > "$directory/example.json"
node - "$directory" <<'NODE'
const fs = require("node:fs");
const dir = process.argv[2];
const config = JSON.parse(fs.readFileSync(dir + "/example.json"));
const {demo, postgres, redis} = config.services;
const local = target => [{target, host_ip:"127.0.0.1"}];
for (const service of [demo,postgres,redis]) {
  service.restart = "no";
  service.healthcheck = {...service.healthcheck, interval:"2s"};
}
demo.ports = local(8080);
demo.environment.SESSION_INGEST_ENABLED = "true";
config.services.sweeper = {...demo, ports:[]};
config.services.provider = {
  image:"node:22-alpine", networks:["private"], ports:local(8787),
  command:["node","/uat/synchronous_write/provider-fixture.mjs"],
  environment:{DENSE_MEM_E2E_TRANSFER_EMBEDDINGS:"1"},
  healthcheck: {
    test: ["CMD", "node", "-e", "fetch('http://127.0.0.1:8787/health').then(r => process.exit(r.ok ? 0 : 1)).catch(() => process.exit(1))"],
    interval: "1s", timeout: "2s", retries: 15,
  },
};
fs.writeFileSync(dir + "/compose.json",JSON.stringify(config));
NODE
# A sibling Docker daemon cannot bind the worktree in a dev container.
"${compose[@]}" create provider
provider="$("${compose[@]}" ps -aq provider)"
[[ -n "$provider" ]]
tar -C tests -cf - uat/embedding_upstream.mjs uat/security_intake_cases.mjs \
  uat/synchronous_write/provider-fixture.mjs uat/decision_providers/protocol.mjs |
  docker cp - "$provider:/"
if ! "${compose[@]}" up -d --wait --wait-timeout 300 provider demo; then
  "${compose[@]}" ps -a >&2
  "${compose[@]}" logs --no-color --tail=50 provider >&2
  exit 1
fi
for service in postgres redis provider demo; do
  docker inspect --format '{{.Id}} {{.Name}} {{.Image}} {{range .Mounts}}{{.Type}}:{{.Destination}} {{end}}' "$("${compose[@]}" ps -q "$service")"
done
[[ "$(docker inspect --format '{{.Image}}' "$("${compose[@]}" ps -q demo)")" == "$(cat "$directory/image")" ]]
node tests/uat/demo_expiry_e2e.mjs "$project" "$directory/compose.json"
