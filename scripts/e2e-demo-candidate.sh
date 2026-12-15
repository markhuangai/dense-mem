#!/usr/bin/env bash
set -euo pipefail
: "${DENSE_MEM_CI_CANDIDATE_ALIAS:?verified demo candidate required}"
: "${DENSE_MEM_CI_CANDIDATE_IMAGE_ID:?verified demo image ID required}"
[[ "$DENSE_MEM_CI_CANDIDATE_ALIAS" =~ ^dense-mem-candidate-[1-9][0-9]*-[1-9][0-9]*:demo$ ]]
actual_image_id="$(docker image inspect "$DENSE_MEM_CI_CANDIDATE_ALIAS" --format '{{.Id}}')"
printf 'demo_candidate_identity expected=%s actual=%s\n' "$DENSE_MEM_CI_CANDIDATE_IMAGE_ID" "$actual_image_id"
[[ "$actual_image_id" == "$DENSE_MEM_CI_CANDIDATE_IMAGE_ID" ]]
[[ "$(docker info --format '{{json .SecurityOptions}}')" == *rootless* ]]
project="densemem-demo-${GITHUB_RUN_ID:?}-${GITHUB_RUN_ATTEMPT:?}"
directory="${RUNNER_TEMP:?}/demo-candidate"
mkdir -p "$directory"
chmod 700 "$directory"
export POSTGRES_PASSWORD=densemem-disposable-demo-test-password
export AI_API_KEY=densemem-disposable-demo-provider-key
export AI_API_URL=http://provider:8787/v1
export AI_VERIFIER_API_URL=http://provider:8787/v1
export AI_VERIFIER_API_KEY=densemem-disposable-demo-verifier-key
export AI_VERIFIER_MODEL=dense-mem-e2e-verifier
export DENSE_MEM_DEMO_IMAGE="$DENSE_MEM_CI_CANDIDATE_ALIAS"
docker compose --project-name "$project" --file examples/docker-compose.demo.yml config --format json > "$directory/example.json"
node - "$directory" <<'NODE'
const fs = require('node:fs');
const path = require('node:path');
const directory = process.argv[2];
const config = JSON.parse(fs.readFileSync(path.join(directory, 'example.json'), 'utf8'));
config.services.demo.ports = [];
config.services.provider = { image: 'node:22-alpine', command: ['node', '/workspace/tests/uat/synchronous_write/provider-fixture.mjs'],
  volumes: [{ type: 'bind', source: process.cwd(), target: '/workspace', read_only: true }], networks: ['private'] };
fs.writeFileSync(path.join(directory, 'compose.json'), JSON.stringify(config), { mode: 0o600 });
NODE
compose=(docker compose --project-name "$project" --file "$directory/compose.json")
cleanup_demo() {
  local status=$? cleanup_state=complete remaining
  trap - EXIT INT TERM
  if (( status != 0 )) && ! "${compose[@]}" logs --no-color --tail 200; then
    printf '::warning::demo_candidate_diagnostics project=%s outcome=incomplete\n' "$project" >&2
  fi
  "${compose[@]}" down --volumes --remove-orphans --timeout 30 || { status=1; cleanup_state=failed; }
  for kind in container network volume; do
    if ! remaining="$(docker "$kind" ls -q --filter "label=com.docker.compose.project=$project")"; then
      printf '::error::demo_candidate_cleanup project=%s resource=%s outcome=unverified\n' "$project" "$kind" >&2
      status=1; cleanup_state=failed
    elif [[ -n "$remaining" ]]; then
      status=1; cleanup_state=failed
    fi
  done
  printf 'demo_candidate project=%s image_id=%s outcome=%s cleanup=%s\n' "$project" "$DENSE_MEM_CI_CANDIDATE_IMAGE_ID" "$status" "$cleanup_state"
  exit "$status"
}
trap cleanup_demo EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
"${compose[@]}" up -d --wait --wait-timeout 300
container="$("${compose[@]}" ps -q demo)"
[[ "$(docker inspect "$container" --format '{{.Image}}')" == "$DENSE_MEM_CI_CANDIDATE_IMAGE_ID" ]]
"${compose[@]}" exec -T demo /app/demo-server healthcheck
