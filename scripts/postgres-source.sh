#!/usr/bin/env bash
# The Go image runs source tests before a production image exists.
set -euo pipefail
umask 077
driver="$(cd "$(dirname "$0")" && pwd)"
export PG_PROFILE_DIR="${RUNNER_TEMP:?}/postgres-output"
export DENSE_MEM_CI_SOURCE_ONLY=1 DENSE_MEM_CI_CONFIG_DIR="$RUNNER_TEMP/postgres-config"
mkdir "$PG_PROFILE_DIR" "$DENSE_MEM_CI_CONFIG_DIR"
[[ "${PG_LANE:?}" == combined || "$PG_LANE" == precheck || "$PG_LANE" == development ]] || exit 1
[[ "${DOCKER_HOST:-}" =~ ^unix:///[^[:space:]]+\.sock$ ]] || exit 1
printf 'LOG_LEVEL=info\nDOCKER_HOST=%s\n' "$DOCKER_HOST" > "$DENSE_MEM_CI_CONFIG_DIR/.env"
PG_RUNNER="$(node "$driver/postgres-proof.cjs" runner)"
docker pull "$PG_RUNNER" >/dev/null
export PG_RUNNER
"$driver/e2e-host-controller.sh" precheck "$GITHUB_RUN_ID" "$GITHUB_RUN_ATTEMPT" \
  "$PG_RUNNER" "$PWD" "plan:$PG_PART" 2>&1 |
  node "$driver/postgres-proof.cjs" collect "$PG_PROFILE_DIR"
if [[ "$PG_LANE" == combined ]]; then
  node "$driver/postgres-proof.cjs" seal "$PG_PROFILE_DIR"
fi
