#!/usr/bin/env bash
set -euo pipefail
CONTROLLER_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

CONTRACT_VERSION="dense-mem-ci-e2e.v1"
CONFIG_DIR="${DENSE_MEM_CI_CONFIG_DIR:-${HOME}/dense-mem-ci}"
COMPOSE_FILE="${DENSE_MEM_CI_COMPOSE_FILE:-${CONTROLLER_DIR}/e2e-stack.yml}"
PROMETHEUS_FILE="${DENSE_MEM_CI_PROMETHEUS_FILE:-${CONTROLLER_DIR}/../examples/prometheus.yml}"
ENV_FILE="${DENSE_MEM_CI_ENV_FILE:-${CONFIG_DIR}/.env}"
TELEMETRY_TOKEN_FILE="${DENSE_MEM_CI_TELEMETRY_TOKEN_FILE:-${CONFIG_DIR}/telemetry-scrape-token}"
JOB_DIR="${DENSE_MEM_CI_JOB_DIR:-${RUNNER_TEMP:-${TMPDIR:-/tmp}}/dense-mem-e2e}"
REPOSITORY="${DENSE_MEM_CI_REPOSITORY:-${GITHUB_REPOSITORY:-markhuangai/dense-mem}}"
REGISTRY_SCRIPT="${DENSE_MEM_CI_REGISTRY_SCRIPT:-${CONTROLLER_DIR}/e2e-scenario-registry.mjs}"
export DENSE_MEM_CI_ENV_FILE="$ENV_FILE"
DENSE_MEM_CI_COMPOSE_OVERLAY_FILE=""
DENSE_MEM_CI_HELPER_DIR=""
DENSE_MEM_CI_PRIVATE_DIR=""

fail() {
  printf 'dense-mem CI controller: %s\n' "$*" >&2
  exit 1
}

usage() {
  printf '%s\n' \
    'usage:' \
    '  e2e-host-controller.sh doctor' \
    '  e2e-host-controller.sh start RUN_ID ATTEMPT PHASE SCENARIO IMAGE_REF SOURCE_DIR' \
    '  e2e-host-controller.sh run RUN_ID ATTEMPT PHASE STACK_SCENARIO SCENARIO IMAGE_REF SOURCE_DIR' \
    '  e2e-host-controller.sh stop PROJECT' \
    '  e2e-host-controller.sh stale-cleanup [MAX_AGE_SECONDS] [RUN_ID ATTEMPT PHASE]' \
    '  e2e-host-controller.sh precheck RUN_ID ATTEMPT IMAGE_REF SOURCE_DIR [CAPABILITIES|shard:0..2|shard:0..5/6|shard:0..6/7]' >&2
  exit 2
}

require_command() {
  command -v "$1" >/dev/null 2>&1 || fail "required command is unavailable: $1"
}

require_command docker
require_command node
require_command git

validate_decimal() {
  [[ "$1" =~ ^[1-9][0-9]*$ ]] || fail "expected a positive decimal value: $1"
}

validate_digest() {
  [[ "$1" =~ ^sha256:[0-9a-f]{64}$ ]] || fail "invalid image digest"
}

validate_revision() {
  [[ "$1" =~ ^[0-9a-f]{40}$ ]] || fail "invalid source revision"
}

validate_project() {
  [[ "$1" =~ ^densemem-ci-[a-z0-9][a-z0-9-]{0,50}$ ]] || fail "refusing an unmanaged Compose project: $1"
}

managed_project_name() {
  local run_id="$1" attempt="$2" phase="$3" scenario="$4"
  local project="densemem-ci-${run_id}-${attempt}-${phase}"
  if [[ -n "$scenario" ]]; then
    local scenario_suffix="${scenario//_/-}"
    scenario_suffix="${scenario_suffix//,/-}"
    local scenario_digest
    scenario_digest="$(node -e 'process.stdout.write(require("node:crypto").createHash("sha256").update(process.argv[1]).digest("hex").slice(0,8))' "$scenario")"
    project+="-${scenario_suffix}-${scenario_digest}"
  fi
  if (( ${#project} > 63 )); then
    local suffix
    suffix="$(node -e 'process.stdout.write(require("node:crypto").createHash("sha256").update(process.argv[1]).digest("hex").slice(0,8))' "$project")"
    project="${project:0:$((63 - ${#suffix} - 1))}-${suffix}"
  fi
  validate_project "$project"
  printf '%s\n' "$project"
}

validate_phase() {
  [[ "$1" == "exclusive" || "$1" == "shared" ]] || fail "invalid phase: $1"
}

validate_cleanup_phase() {
  [[ "$1" == "precheck" || "$1" == "exclusive" || "$1" == "shared" ]] || fail "invalid cleanup phase: $1"
}

validate_scenario() {
  [[ "$1" =~ ^[a-z0-9_]+$ ]] || fail "invalid scenario: $1"
}

validate_registered_scenario() {
  local source_dir="$1" scenario="$2" phase="$3"
  [[ -f "$source_dir/scripts/e2e-scenario-registry.mjs" ]] || fail "scenario registry is unavailable in the tested source"
  [[ -f "$source_dir/scripts/e2e-scenarios.json" ]] || fail "scenario registry data is unavailable in the tested source"
  [[ -r "$REGISTRY_SCRIPT" ]] || fail "trusted scenario registry is unavailable: $REGISTRY_SCRIPT"
  local classification
  classification="$(DENSE_MEM_E2E_SCENARIO_REGISTRY="$source_dir/scripts/e2e-scenarios.json" node "$REGISTRY_SCRIPT" --scenario "$scenario")" || fail "scenario is not in the tested registry: $scenario"
  node - "$classification" "$phase" <<'NODE' || fail "scenario is not audited for the requested production phase"
const classification = JSON.parse(process.argv[2]);
const phase = process.argv[3];
const expectedIsolation = phase === "shared" ? "shared_team" : "exclusive";
if (classification.audited !== true || classification.runtime !== "production" || classification.isolation !== expectedIsolation) process.exit(1);
NODE
}

validate_image_ref() {
  [[ "$1" =~ ^ghcr\.io/[a-z0-9_.-]+/[a-z0-9_.-]+(:[A-Za-z0-9][A-Za-z0-9_.-]{0,127})?(@sha256:[0-9a-f]{64})?$ ]] || fail "image must be a GHCR repository reference"
}

resolve_image_ref() {
  local image_ref="$1" digest
  validate_image_ref "$image_ref"
  if [[ "$image_ref" == *@* ]]; then
    digest="${image_ref##*@}"
    image_ref="${image_ref%@*}"
  elif [[ "${DENSE_MEM_CI_LOCAL:-0}" == "1" ]]; then
    digest="$(docker image inspect "$image_ref" --format '{{.Id}}' 2>/dev/null)" ||
      fail "local E2E image is unavailable: ${image_ref}"
  else
    fail "image must be pinned by digest"
  fi
  validate_digest "$digest"
  DENSE_MEM_CI_RESOLVED_IMAGE="$image_ref"
  DENSE_MEM_CI_RESOLVED_DIGEST="$digest"
}

compose_image_ref() {
	local ref="$1" digest="$2" source_dir="${3:-$PWD}" alias="${DENSE_MEM_CI_CANDIDATE_ALIAS:-}"
	if [[ -n "$alias" ]]; then
		[[ "$alias" =~ ^dense-mem-candidate-[1-9][0-9]*-[1-9][0-9]*:production$ ]] || fail "invalid preloaded candidate alias"
		[[ "${DENSE_MEM_CI_CANDIDATE_INDEX:-}" == "$digest" ]] || fail "candidate index does not match requested image"
		[[ "$(git -C "$source_dir" rev-parse HEAD)" == "${DENSE_MEM_CI_CANDIDATE_SOURCE:-}" ]] || fail "candidate source differs from checkout"
		[[ "${DENSE_MEM_CI_CANDIDATE_CONFIG:-}" =~ ^sha256:[0-9a-f]{64}$ ]] || fail "candidate config is missing"
		[[ "$(docker image inspect "$alias" --format '{{.Id}}')" == "$DENSE_MEM_CI_CANDIDATE_CONFIG" ]] || fail "preloaded candidate changed"
		printf '%s\n' "$alias"
	elif [[ "${DENSE_MEM_CI_LOCAL:-0}" == 1 ]]; then
		printf '%s\n' "$ref"
	else
		printf '%s@%s\n' "$ref" "$digest"
	fi
}

validate_bundle() {
  [[ -f "$COMPOSE_FILE" ]] || fail "missing Compose bundle: $COMPOSE_FILE"
  [[ -f "$ENV_FILE" ]] || fail "missing CI environment file: $ENV_FILE"
  [[ -f "$PROMETHEUS_FILE" ]] || fail "missing Prometheus configuration: $PROMETHEUS_FILE"
  [[ -f "$TELEMETRY_TOKEN_FILE" ]] || fail "missing telemetry scrape token: $TELEMETRY_TOKEN_FILE"
  if [[ "${DENSE_MEM_CI_LOCAL:-0}" != "1" ]]; then
    local env_mode env_owner
    env_mode="$(stat -c '%a' "$ENV_FILE" 2>/dev/null || stat -f '%Lp' "$ENV_FILE")"
    [[ "$env_mode" == "600" ]] || fail "CI environment file must have mode 0600"
    env_owner="$(stat -c '%u' "$ENV_FILE" 2>/dev/null || stat -f '%u' "$ENV_FILE")"
    [[ "$env_owner" == "$(id -u)" ]] || fail "CI environment file is not owned by the runner user"
    local token_mode token_owner
    token_mode="$(stat -c '%a' "$TELEMETRY_TOKEN_FILE" 2>/dev/null || stat -f '%Lp' "$TELEMETRY_TOKEN_FILE")"
    [[ "$token_mode" == "600" ]] || fail "telemetry scrape token must have mode 0600"
    token_owner="$(stat -c '%u' "$TELEMETRY_TOKEN_FILE" 2>/dev/null || stat -f '%u' "$TELEMETRY_TOKEN_FILE")"
    [[ "$token_owner" == "$(id -u)" ]] || fail "telemetry scrape token is not owned by the runner user"
  fi
  local database_field database_value secret_field secret_value telemetry_secret verifier_url
  for database_field in POSTGRES_USER POSTGRES_DB; do
    database_value="$(env_value "$database_field" 2>/dev/null || true)"
    [[ -n "$database_value" ]] || fail "${database_field} must be configured"
  done
  for secret_field in POSTGRES_PASSWORD AI_API_KEY CONTROL_PORTAL_TOKEN; do
    secret_value="$(env_value "$secret_field" 2>/dev/null || true)"
    [[ ${#secret_value} -ge 2 ]] || fail "${secret_field} must contain at least two characters"
  done
  for secret_field in REDIS_PASSWORD AI_VERIFIER_API_KEY; do
    secret_value="$(env_value "$secret_field" 2>/dev/null || true)"
    [[ -z "$secret_value" || ${#secret_value} -ge 2 ]] || fail "${secret_field} must contain at least two characters"
  done
  verifier_url="$(env_value AI_VERIFIER_API_URL 2>/dev/null || true)"
  if [[ -n "$verifier_url" ]]; then
    secret_value="$(env_value AI_VERIFIER_API_KEY 2>/dev/null || true)"
    [[ ${#secret_value} -ge 2 ]] || fail "AI_VERIFIER_API_KEY must contain at least two characters"
  fi
  telemetry_secret="$(cat "$TELEMETRY_TOKEN_FILE")"
  [[ ${#telemetry_secret} -ge 2 ]] || fail "telemetry scrape token must contain at least two characters"
  docker_socket_path >/dev/null
}

env_value() {
  local field="$1"
  node --input-type=module - "$CONTROLLER_DIR/e2e-redact-diagnostics.mjs" "$ENV_FILE" "$field" <<'NODE'
import { pathToFileURL } from "node:url";

const [modulePath, envPath, field] = process.argv.slice(2);
const { valueFromEnvFile } = await import(pathToFileURL(modulePath).href);
const value = valueFromEnvFile(envPath, field);
if (typeof value !== "string" || value.length === 0) process.exit(1);
process.stdout.write(value);
NODE
}

redact_diagnostics() {
  local env_file="$1"
  shift
  DENSE_MEM_CI_REDACT_ENV_FILE="$env_file" \
    DENSE_MEM_CI_REDACT_ALLOW_SHORT=1 \
    DENSE_MEM_CI_REDACT_EXTRA_VALUES="$(printf '%s\n' "$@")" \
    node "${CONTROLLER_DIR}/e2e-redact-diagnostics.mjs"
}

docker_socket_path() {
  local docker_host docker_socket
  if [[ "${DENSE_MEM_CI_LOCAL:-0}" == "1" ]]; then
    if [[ -n "${DOCKER_CONTEXT:-}" ]]; then
      docker_host="$(docker context inspect "$DOCKER_CONTEXT" --format '{{.Endpoints.docker.Host}}' 2>/dev/null || true)"
    elif [[ -n "${DOCKER_HOST:-}" ]]; then
      docker_host="$DOCKER_HOST"
    else
      docker_host="$(docker context inspect --format '{{.Endpoints.docker.Host}}' 2>/dev/null || true)"
    fi
  else
    docker_host="$(env_value DOCKER_HOST 2>/dev/null || true)"
  fi
  case "$docker_host" in
    unix://*) docker_socket="${docker_host#unix://}" ;;
    "") fail "DOCKER_HOST must be configured in the CI environment file" ;;
    *) fail "DOCKER_HOST in the CI environment file must use a Unix socket" ;;
  esac
  [[ "$docker_socket" == /* ]] || fail "the CI Docker socket path must be absolute"
  [[ "$docker_socket" != *','* ]] || fail "the CI Docker socket path is invalid"
  printf '%s\n' "$docker_socket"
}

copy_git_source() {
  local container="$1" source_dir="$2"
  [[ -d "$source_dir" && "$source_dir" == /* ]] || fail "source directory must be an absolute directory"
  if [[ "${DENSE_MEM_CI_LOCAL:-0}" == "1" ]]; then
    copy_worktree_source "$container" "$source_dir"
    return
  fi
  git -C "$source_dir" archive --format=tar --prefix=workspace/ HEAD |
    docker cp - "$container:/"
}

copy_worktree_source() {
  local container="$1" source_dir="$2"
  git -C "$source_dir" ls-files --cached --others --exclude-standard -z |
    DENSE_MEM_CI_WORKTREE_SOURCE_DIR="$source_dir" node -e '
      const fs = require("node:fs");
      const pathModule = require("node:path");
      const sourceDir = process.env.DENSE_MEM_CI_WORKTREE_SOURCE_DIR;
      let input = "";
      const blocked = [
        /(?:^|\/)\.env(?:\..*)?$/,
        /(?:^|\/)telemetry-scrape-token$/,
        /(?:^|\/)coverage(?:\.out)?$/,
        /(?:^|\/)(?:test-results|playwright-report)(?:\/|$)/,
        /(?:^|\/)densemem-e2e-/,
      ];
      process.stdin.setEncoding("utf8");
      process.stdin.on("data", (chunk) => { input += chunk; });
      process.stdin.on("end", () => {
        for (const path of input.split("\0")) {
          if (!path || blocked.some((pattern) => pattern.test(path))) continue;
          try {
            fs.lstatSync(pathModule.join(sourceDir, path));
            process.stdout.write(`${path}\0`);
          } catch {
            // A tracked deletion is not part of the runnable worktree.
          }
        }
      });
    ' |
    tar --null --verbatim-files-from -C "$source_dir" \
      --transform='s,^,workspace/,' --files-from=- -cf - |
    docker cp - "$container:/"
}

copy_file_into_container() {
  local container="$1" source_file="$2" destination="$3"
  [[ -f "$source_file" ]] || fail "required copied file is unavailable: $source_file"
  docker cp "$source_file" "$container:$destination" >/dev/null
}

compose_base_env() {
  local project="$1"
  local phase="${2:-doctor}"
  local scenario="${3:-doctor}"
  local digest="${4:-sha256:0000000000000000000000000000000000000000000000000000000000000000}"
  local run_id="${5:-1}"
  local attempt="${6:-1}"
  local created_at="${7:-1970-01-01T00:00:00Z}"
  local image="${8:-ghcr.io/markhuangai/dense-mem:controller-doctor}"
  export COMPOSE_PROJECT_NAME="$project"
  export DENSE_MEM_IMAGE="$image"
  export DENSE_MEM_CI_CONTRACT="$CONTRACT_VERSION"
  export DENSE_MEM_CI_REPOSITORY="$REPOSITORY"
  export DENSE_MEM_CI_RUN_ID="$run_id"
  export DENSE_MEM_CI_RUN_ATTEMPT="$attempt"
  export DENSE_MEM_CI_PHASE="$phase"
  export DENSE_MEM_CI_SCENARIO="$scenario"
  export DENSE_MEM_CI_IMAGE_DIGEST="$digest"
  export DENSE_MEM_CI_CREATED_AT="$created_at"
  export DENSE_MEM_CI_PROMETHEUS_FILE="$PROMETHEUS_FILE"
  export DENSE_MEM_CI_TELEMETRY_TOKEN_FILE="$TELEMETRY_TOKEN_FILE"
  DENSE_MEM_CI_TELEMETRY_SCRAPE_TOKEN="$(cat "$TELEMETRY_TOKEN_FILE")"
  export DENSE_MEM_CI_TELEMETRY_SCRAPE_TOKEN
  export DENSE_MEM_CI_NETWORK_NAME="${project}_ci"
  export DENSE_MEM_CI_POSTGRES_VOLUME_NAME="${project}_postgres-data"
  export DENSE_MEM_CI_REDIS_VOLUME_NAME="${project}_redis-data"
  export DENSE_MEM_CI_PROMETHEUS_VOLUME_NAME="${project}_prometheus-data"
  export DENSE_MEM_CI_PROMETHEUS_CONFIG_VOLUME_NAME="${project}_prometheus-config"
  export DENSE_MEM_CI_TELEMETRY_TOKEN_VOLUME_NAME="${project}_telemetry-scrape-token"
  export DENSE_MEM_CI_CLIENT_VOLUME_NAME="${project}_client-env"
  export DENSE_MEM_CI_OAUTH_VOLUME_NAME="${project}_oauth-provider-files"
  export DENSE_MEM_CI_SYNCHRONOUS_WRITE_VOLUME_NAME="${project}_synchronous-write-provider-files"
}

ci_compose() {
  local -a compose_args=(--env-file "$ENV_FILE" --project-name "$COMPOSE_PROJECT_NAME" --file "$COMPOSE_FILE")
  if [[ -n "$DENSE_MEM_CI_COMPOSE_OVERLAY_FILE" ]]; then
    compose_args+=(--file "$DENSE_MEM_CI_COMPOSE_OVERLAY_FILE")
  fi
  local -a arguments=("$@")
  local candidate_start=0 index status
  if [[ -n "${DENSE_MEM_CI_CANDIDATE_ALIAS:-}" ]]; then
    for index in "${!arguments[@]}"; do
      if [[ "${arguments[index]}" == up ]]; then
        arguments=("${arguments[@]:0:index+1}" --pull never "${arguments[@]:index+1}")
        candidate_start=1
        break
      elif [[ "${arguments[index]}" == start || "${arguments[index]}" == restart ]]; then
        candidate_start=1
        break
      fi
    done
  fi
  if docker compose "${compose_args[@]}" "${arguments[@]}"; then status=0; else status=$?; fi
  if (( candidate_start )); then
    local container actual container_ids
    container_ids="$(docker ps -aq --filter "label=com.docker.compose.project=$COMPOSE_PROJECT_NAME" --filter label=com.docker.compose.service=server)" || return 1
    while IFS= read -r container; do
      [[ -n "$container" ]] || continue
      actual="$(docker inspect "$container" --format '{{.Image}}')" || return 1
      printf 'candidate_container project=%s container=%s expected=%s actual=%s source=%s\n' "$COMPOSE_PROJECT_NAME" "$container" "$DENSE_MEM_CI_CANDIDATE_CONFIG" "$actual" "$DENSE_MEM_CI_CANDIDATE_SOURCE" >&2
      [[ "$actual" == "$DENSE_MEM_CI_CANDIDATE_CONFIG" ]] || fail "started server differs from verified candidate"
    done <<< "$container_ids"
  fi
  return "$status"
}

report_phase() {
  local phase="$1" started="$2" status="$3" attempt="${4:-1}" project="${5:-${COMPOSE_PROJECT_NAME:-unknown}}"
  printf 'dense-mem CI phase: phase=%s project=%s status=%s elapsed_seconds=%s attempt=%s\n' \
    "$phase" "$project" "$status" "$((SECONDS - started))" "$attempt" >&2
}

transient_image_pull_failure() {
  node -e '
let input = "";
process.stdin.on("data", chunk => { input += chunk; });
process.stdin.on("end", () => {
  const lines = input.replace(/\x1b\[[0-9;]*[A-Za-z]/g, "").split(/[\r\n]+/).filter(Boolean);
  const deterministic = /unauthorized|authentication required|denied|forbidden|not found|manifest unknown|unknown blob|no matching manifest|digest mismatch|verification failed|invalid reference|x509|certificate|no space left/i;
  const transient = /\b(?:500 Internal Server Error|502 Bad Gateway|503 Service Unavailable|504 Gateway Timeout)\b/i;
  const registry = /\bunexpected status from (?:GET|HEAD) request to https?:\/\/[^\s]+\/v2\/[^\s]+/i;
  const blobTimeout = /failed to copy: httpReadSeeker: failed open: failed to do request: Get "https:\/\/ghcr\.io\/v2\/[^\s"]+\/blobs\/sha256:[0-9a-f]{64}": net\/http: timeout awaiting response headers/i;
  const errors = lines.filter(line => deterministic.test(line) || transient.test(line) || /\b(error|failed|unknown|invalid|mismatch|canceled|cancelled|unexpected|timeout|refused|unreachable|reset)\b/i.test(line));
  process.exit(errors.length > 0 && errors.every(line => !deterministic.test(line) && ((registry.test(line) && transient.test(line)) || blobTimeout.test(line))) ? 0 : 1);
});
'
}

pull_images() {
  local attempt output status started
  for attempt in 1 2; do
    started=$SECONDS
    if output="$("$@" 2>&1)"; then
      status=0
    else
      status=$?
    fi
    printf '%s\n' "$output" | redact_diagnostics "$ENV_FILE" "${DENSE_MEM_CI_TELEMETRY_SCRAPE_TOKEN:-}" >&2 ||
      fail "image-acquisition diagnostic redaction failed"
    report_phase image_acquisition "$started" "$status" "$attempt"
    ((status == 0)) && return 0
    if ((attempt == 2)) || ! printf '%s\n' "$output" | transient_image_pull_failure; then
      return "$status"
    fi
    printf '%s\n' 'dense-mem CI controller: transient image acquisition failed; retrying once in 2 seconds' >&2
    sleep 2
  done
}

assert_no_host_ports() {
  ci_compose config --format json |
    node -e '
let input = "";
process.stdin.on("data", (chunk) => { input += chunk; });
process.stdin.on("end", () => {
  const config = JSON.parse(input);
  const ports = Object.entries(config.services || {}).flatMap(([name, service]) =>
    (service.ports || []).map((port) => ({ name, port })));
  const hostNetwork = Object.entries(config.services || {})
    .filter(([, service]) => service.network_mode === "host")
    .map(([name]) => name);
  if (ports.length > 0 || hostNetwork.length > 0) {
    if (hostNetwork.length > 0) ports.push({ network_mode: "host", services: hostNetwork });
    process.stderr.write(`host port bindings are forbidden: ${JSON.stringify(ports)}\n`);
    process.exit(1);
  }
});
'
}

has_helper() {
  local helpers=",$1,"
  [[ "$helpers" == *,"$2",* ]]
}

remove_network_containers() {
  local network="$1" container_id
  while IFS= read -r container_id; do
    [[ -n "$container_id" ]] || continue
    docker rm -f "$container_id" >/dev/null 2>&1 || true
  done < <(
    docker network inspect --format '{{range $id, $container := .Containers}}{{$id}}{{"\n"}}{{end}}' \
      "$network" 2>/dev/null || true
  )
}

helper_env_value() {
  local path="$1"
  local field="$2"
  node - "$path" "$field" <<'NODE'
const fs = require("node:fs");
const [path, field] = process.argv.slice(2);
for (const line of fs.readFileSync(path, "utf8").split(/\r?\n/)) {
  const match = line.match(/^([A-Za-z_][A-Za-z0-9_]*)=(.*)$/);
  if (!match || match[1] !== field) continue;
  process.stdout.write(match[2]);
  process.exit(0);
}
process.exit(1);
NODE
}


source "${CONTROLLER_DIR}/e2e-host-controller-stack.sh"
source "${CONTROLLER_DIR}/e2e-host-controller-postgres.sh"

precheck_capability() {
  local run_id="$1" attempt="$2" image_ref="$3" source_dir="$4" capabilities="${5:-}" bounded="${6:-0}"
  validate_decimal "$run_id"
  validate_decimal "$attempt"
  validate_image_ref "$image_ref"
  local image_digest="${image_ref##*@}"
  validate_digest "$image_digest"
  [[ -d "$source_dir" && "$source_dir" == /* ]] || fail "precheck source directory must be absolute"
  local case_ids="" selection_key="$capabilities"
  if [[ "$capabilities" == cases:* ]]; then
    case_ids="${capabilities#cases:}"
    [[ "$case_ids" =~ ^[A-Za-z0-9_/-]+(,[A-Za-z0-9_/-]+)*$ ]] || fail "invalid precheck case selection"
    selection_key="cases-$(node -e 'process.stdout.write(require("node:crypto").createHash("sha256").update(process.argv[1]).digest("hex").slice(0,16))' "$case_ids")"
  elif [[ -n "$capabilities" ]]; then
    [[ "$capabilities" =~ ^[a-z0-9_-]+(,[a-z0-9_-]+)*$ ]] || fail "invalid precheck capability selection"
  fi
  validate_bundle
  doctor >/dev/null

  local docker_socket
  docker_socket="$(docker_socket_path)"
  local project
  project="$(managed_project_name "$run_id" "$attempt" precheck "$selection_key")"
  local precheck_network="$project"
  cleanup_precheck_resources() {
    remove_network_containers "$precheck_network"
    docker network rm "$precheck_network" >/dev/null 2>&1 || true
  }
  cleanup_precheck_resources
  docker network create \
    --driver bridge \
    --attachable \
    --label "io.dense-mem.ci.contract=${CONTRACT_VERSION}" \
    --label "io.dense-mem.ci.repository=${REPOSITORY}" \
    --label "io.dense-mem.ci.run-id=${run_id}" \
    --label "io.dense-mem.ci.run-attempt=${attempt}" \
    --label "io.dense-mem.ci.phase=precheck" \
    --label "io.dense-mem.ci.scenario=precheck" \
    --label "io.dense-mem.ci.image-digest=${image_digest}" \
    --label "io.dense-mem.ci.created-at=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    --label "io.dense-mem.ci.compose-project=${project}" \
    "$precheck_network" >/dev/null

  cleanup_precheck() {
    local status=$?
    trap - EXIT INT TERM
    cleanup_precheck_resources
    exit "$status"
  }
  trap cleanup_precheck EXIT INT TERM

  local test_image
  test_image="$(env_value DENSE_MEM_CI_GO_TEST_IMAGE 2>/dev/null || printf '%s' golang:1.26.12-bookworm)"
  [[ "$test_image" =~ ^[A-Za-z0-9._/:@-]+$ ]] || fail "invalid precheck Go test image"
  local test_status=0
  local -a runner_command=(go -C cmd/e2e run . --root /workspace --phase precheck --timeout 40m --total-timeout 58m)
  if [[ "$bounded" == 1 ]]; then
    runner_command=(go -C cmd/e2e run . --root /workspace --phase precheck --timeout 27m --total-timeout 27m)
  fi
  if [[ -n "$case_ids" ]]; then
    runner_command+=(--case "$case_ids")
  elif [[ -n "$capabilities" ]]; then
    runner_command+=(--capability "$capabilities")
  fi
  if run_go_source_container \
    "$source_dir" "$test_image" "$project" "$run_id" "$attempt" precheck precheck "$image_digest" \
    "$precheck_network" "$docker_socket" "$ENV_FILE" -- \
    "TESTCONTAINERS_RYUK_DISABLED=true" \
    "DENSE_MEM_REPOSITORY_TESTCONTAINERS=1" \
    "DENSE_MEM_REQUIRE_POSTGRES_TESTS=1" \
    "DENSE_MEM_CI_PRECHECK_CONTRACT=${CONTRACT_VERSION}" \
    "DENSE_MEM_CI_PRECHECK_REPOSITORY=${REPOSITORY}" \
    "DENSE_MEM_CI_PRECHECK_RUN_ID=${run_id}" \
    "DENSE_MEM_CI_PRECHECK_RUN_ATTEMPT=${attempt}" \
    "DENSE_MEM_CI_PRECHECK_PROJECT=${project}" \
    "DENSE_MEM_CI_PRECHECK_NETWORK=${precheck_network}" \
    "DENSE_MEM_CI_PRECHECK_IMAGE_DIGEST=${image_digest}" -- \
    "${runner_command[@]}"; then
    test_status=0
  else
    test_status=$?
  fi
  trap - EXIT INT TERM
  cleanup_precheck_resources
  if ((test_status != 0)); then
    return "$test_status"
  fi
  printf '%s\n' "precheck passed"
}

database_case_capabilities() {
  local source_dir="$1" phase="$2" scenario="${3:-}"
  node - "$source_dir/scripts/e2e-db-cases" "$phase" "$scenario" <<'NODE'
const fs = require("node:fs");
const path = require("node:path");
const [directory, phase, scenario] = process.argv.slice(2);
const capabilities = [];
for (const entry of fs.readdirSync(directory).filter((item) => item.endsWith(".json")).sort()) {
  const capability = path.basename(entry, ".json");
  const fragment = JSON.parse(fs.readFileSync(path.join(directory, entry), "utf8"));
  if (fragment.version !== 1 || fragment.capability !== capability) {
    throw new Error(`invalid database case registry ${entry}`);
  }
  if (fragment.cases.some((item) => item.phase === phase && (!scenario || item.scenario === scenario))) {
    capabilities.push(capability);
  }
}
process.stdout.write(capabilities.join("\n"));
if (capabilities.length > 0) process.stdout.write("\n");
NODE
}

partition_precheck_capabilities() {
  local source_dir="$1" shard_count="${2:-3}"
  node - "$source_dir/scripts/e2e-db-cases" "$shard_count" <<'NODE'
const fs = require("node:fs");
const path = require("node:path");

const directory = process.argv[2];
const shardCount = Number(process.argv[3]);
if (![3, 6, 7].includes(shardCount)) throw new Error("precheck requires three, six, or seven shards");
const batchSize = 40;
// Ceilings from runs 43576725917, 46293647611, and 46297717173 include fresh fixtures; package costs include
// compilation and batch startup. Each per-case value is the highest cost observed beyond the package setup below.
const secondsPerCase = {
  access: 7, audit: 6, conflict: 7, dream: 5, evaluation: 59, http: 2, "index-retirement": 4,
  knowledge: 6, migration: 25, "migration-control-detachment": 5, operations: 9,
  postgres: 5, privacy: 10, recall: 9, remember: 11, repository: 7, search: 8,
  server: 28, "session-ingest": 11, settings: 8, trace: 11,
};
const packageSetupSeconds = {
  "./internal/topics/postgres": 41, "./cmd/internal/serverapp": 75,
  "./internal/conflict/postgres": 47, "./internal/http": 18, "./internal/http/middleware": 16,
  "./internal/knowledge/postgres": 4, "./internal/sse": 2, "./internal/storage/postgres": 3,
  "./internal/storage/redis": 2, "./internal/trace/postgres": 2, "./cmd/internal/demo/postgres": 34,
  "./cmd/internal/migrationapp": 2, "./internal/privacy/postgres": 2, "./internal/recall/postgres": 2,
  "./internal/access/postgres": 33, "./internal/operations/postgres": 2, "./internal/service": 1,
  "./internal/settings": 6,
};
const groups = Array.from({ length: shardCount }, () => ({
  load: 0,
  packageCounts: new Map(),
  capabilities: [],
}));
const records = [];

for (const entry of fs.readdirSync(directory).filter((item) => item.endsWith(".json")).sort()) {
  const capability = path.basename(entry, ".json");
  const fragment = JSON.parse(fs.readFileSync(path.join(directory, entry), "utf8"));
  if (fragment.version !== 1 || fragment.capability !== capability) {
    throw new Error(`invalid database case registry ${entry}`);
  }
  const packageCounts = new Map();
  const selectedCases = [];
  for (const item of fragment.cases) {
    if (item.phase !== "precheck") continue;
    selectedCases.push(item);
    packageCounts.set(item.package, (packageCounts.get(item.package) || 0) + 1);
  }
  if (packageCounts.size === 0) continue;
  const cases = [...packageCounts.values()].reduce((total, count) => total + count, 0);
  const weight = [...packageCounts.values()].reduce((total, count) => total + Math.ceil(count / batchSize), 0);
  const caseIds = selectedCases.map((item) => item.id);
  // Evidence Recall hydration needs more room than its case count suggests in the bounded six-shard route.
  const load = shardCount === 7 ? cases * (secondsPerCase[capability] ?? 11) :
    shardCount === 6 ? cases * (capability === "recall" ? 2 : 1) : cases;
  records.push({ capability, cases, load, packageCounts, weight, caseIds });
}

if (records.length === 0) throw new Error("no populated precheck database capability fragments");

const topicIndex = records.findIndex((record) => record.capability === "topics");
const isolateTopics = topicIndex >= 0 && records.length >= 3;
const caseSelections = [];
let discoveryStage = [];
if (shardCount >= 6) {
  const topics = records[topicIndex];
  const dedicated = [
    "repository/TestOntologyMaintenanceCurrentReceiptCompletion",
    "repository/TestOntologyMaintenanceFinalizationAdmissionAndIsolation",
    "repository/TestOntologyMaintenanceLargeBacklogAndFairTurns",
    "repository/TestOntologyMaintenanceReadMeasurement",
    "repository/TestOntologyOrganizationVocabularyAndSourceFences",
    "repository/TestOntologyOrganizationBatchedDependencyBounds",
    "repository/TestOntologyOrganizationRejectsStaleAndMalformedPublication",
    "repository/TestOntologyVocabularyUsesCurrentCandidateWindow",
    ...[
      "repository/TestOntologyUnavailableSnapshotRetainsScopedHandleForMaintenance",
      "repository/TestOntologyOrganizationPreservesValidLargeSourceContext",
      "repository/TestOntologyOrganizationPreservesPerRecordDependencyBounds",
    ].filter((id) => topics?.caseIds.includes(id)),
  ].sort();
  const measurement = "repository/TestOntologyMaintenanceRevalidationDiscoveryMeasurement";
  const coalescing = "repository/TestOntologyMaintenanceCoalescingMeasurement";
  // Run these cases after isolated measurements to balance the seven-shard deadline.
  const overflow = [
    [
      "repository/TestOntologyEnrichmentBoundRejectsAtomically",
      "repository/TestOntologyMaintenanceCoalescingCursorAndGroupBounds",
      "repository/TestOntologyMaintenanceFinalizationRacesAndFences",
      "repository/TestOntologyMaintenanceInvalidationFamilies",
      "repository/TestOntologyMaintenanceRevalidationDiscoveryConcurrency",
      "repository/TestOntologyMaintenanceRevalidationRecovery",
    ],
    [
      "repository/TestCommunityPlacementChecksRevisionsAndAccountsForProviderWork",
      "repository/TestOntologyMaintenanceParallelSchedulerAttemptBounds",
      "repository/TestOntologyMaintenanceAttemptDiagnosticsPersistenceAndFailureBoundaries",
      "repository/TestOntologyFollowupCohort",
      "repository/TestOntologyMaintenanceRevalidationChurn",
      "repository/TestOntologyOrganizationBatchedPublicationFences",
      "repository/TestOntologyMaintenanceFinalizationCancellationAndDiscovery",
      "repository/TestOntologyOrganizationFreshnessStopsAfterStaleBatch",
    ],
  ].map((ids) => ids.filter((id) => topics?.caseIds.includes(id)).sort());
  if (shardCount === 7) {
    dedicated.push(
      "repository/TestOntologyOrganizationCompletedReceiptInvalidation",
      "repository/TestOntologyMaintenanceFinalizationReceiptsAndAccounting",
      "repository/TestOntologyMaintenanceCohort",
      "repository/TestOntologyMaintenanceCoalescingPages",
      "repository/TestOntologyMaintenanceMatchingCohort",
    );
    if (!topics?.caseIds.includes(coalescing)) throw new Error("seven precheck shards require both complete measurement cohorts");
  }
  const measurements = [...(topics?.caseIds.includes(coalescing) ? [coalescing] : []), measurement];
  const isolated = [...dedicated, ...measurements, ...(shardCount === 7 ? overflow.flat() : [])];
  if (!topics || isolated.some((id) => !topics.caseIds.includes(id)) || topics.caseIds.length <= isolated.length || records.length < 5) {
    throw new Error("six precheck shards require dedicated Topic cases, discovery measurement, remaining Topic cases, and four populated capability groups; seven also isolates coalescing");
  }
  const remaining = topics.caseIds.filter((id) => !isolated.includes(id)).sort().join(",");
  if (shardCount === 7) {
    const discoveryCapabilities = ["access", "privacy"];
    discoveryStage = discoveryCapabilities.filter((name) => records.some((record) => record.capability === name));
    for (const [index, id] of [coalescing, measurement].entries()) {
      const stages = [id, overflow[index].join(",")].filter(Boolean).map((ids) => `cases:${ids}`);
      if (id === measurement && discoveryStage.length > 0) stages.push(discoveryStage.join(","));
      caseSelections.push(stages.join("|"));
    }
    caseSelections.push(`cases:${dedicated.sort().join(",")}`, `cases:${remaining}`);
  } else {
    caseSelections.push(`cases:${dedicated.join(",")}`, `cases:${measurements.join(",")}`, `cases:${remaining}`);
  }
  groups.splice(0, caseSelections.length);
}
if (isolateTopics) {
  records.splice(topicIndex, 1);
  if (shardCount === 3) groups.pop();
}

records.sort((left, right) =>
  (shardCount >= 6 ? right.load - left.load : right.weight - left.weight) ||
  right.cases - left.cases ||
  (left.capability < right.capability ? -1 : left.capability > right.capability ? 1 : 0),
);

function batchWeight(packageCounts) {
  return [...packageCounts.values()].reduce((total, count) => total + Math.ceil(count / batchSize), 0);
}

function measuredSetup(packageCounts) {
  return [...packageCounts].reduce((total, [name, count]) =>
    total + (packageSetupSeconds[name] ?? 75) + 2 * (Math.ceil(count / batchSize) - 1), 0);
}

for (const record of records) {
  if (discoveryStage.includes(record.capability)) continue;
  let selected = null;
  for (let index = 0; index < groups.length; index += 1) {
    const projected = new Map(groups[index].packageCounts);
    for (const [packageName, count] of record.packageCounts) {
      projected.set(packageName, (projected.get(packageName) || 0) + count);
    }
    const projectedBatches = batchWeight(projected);
    const setupLoad = shardCount === 7 ? measuredSetup(projected) : shardCount === 6 ? batchSize * projectedBatches : 0;
    const candidate = [groups[index].load + record.load + setupLoad, projectedBatches, index];
    if (!selected || candidate[0] < selected[0] ||
        (candidate[0] === selected[0] && candidate[1] < selected[1]) ||
        (candidate[0] === selected[0] && candidate[1] === selected[1] && candidate[2] < selected[2])) {
      selected = candidate;
    }
  }
  const group = groups[selected[2]];
  group.capabilities.push(record.capability);
  group.load += record.load;
  for (const [packageName, count] of record.packageCounts) {
    group.packageCounts.set(packageName, (group.packageCounts.get(packageName) || 0) + count);
  }
}

if (shardCount >= 6 && groups.some((group) => group.capabilities.length === 0)) {
  throw new Error(`${shardCount} precheck shards require ${shardCount} populated selections`);
}
for (const selection of caseSelections) process.stdout.write(`${selection}\n`);
if (isolateTopics && shardCount === 3) process.stdout.write("topics\n");
for (const group of groups) {
  if (group.capabilities.length > 0) {
    process.stdout.write(`${group.capabilities.join(",")}\n`);
  }
}
NODE
}

precheck() {
  local run_id="$1" attempt="$2" image_ref="$3" source_dir="$4" capabilities="${5:-}"
  local -a selections=()
  local shard_count=3 shard_index="" bounded=0
  if [[ "$capabilities" == shard:* ]]; then
    if [[ "$capabilities" =~ ^shard:([0-6])/7$ ]]; then
      shard_index="${BASH_REMATCH[1]}"
      shard_count=7
      bounded=1
    elif [[ "$capabilities" =~ ^shard:([0-5])/6$ ]]; then
      shard_index="${BASH_REMATCH[1]}"
      shard_count=6
      bounded=1
    elif [[ "$capabilities" =~ ^shard:([0-2])$ ]]; then
      shard_index="${BASH_REMATCH[1]}"
    else
      fail "invalid precheck shard: $capabilities"
    fi
  fi
  if [[ -z "$capabilities" || "$capabilities" == shard:* ]]; then
    local capability_output
    if ! capability_output="$(partition_precheck_capabilities "$source_dir" "$shard_count")"; then
      fail "unable to discover precheck database capabilities"
    fi
    if [[ -n "$capability_output" ]]; then
      mapfile -t selections <<<"$capability_output"
    fi
  fi
  if [[ "$capabilities" == shard:* ]]; then
    [[ "${#selections[@]}" -eq "$shard_count" ]] || fail "precheck requires ${shard_count} populated shards"
    capabilities="${selections[shard_index]}"
  fi
  if [[ -n "$capabilities" ]]; then
    local -a stages=()
    local stage
    [[ "$capabilities" != \|* && "$capabilities" != *\| && "$capabilities" != *\|\|* ]] || fail "invalid precheck stage selection"
    IFS='|' read -r -a stages <<<"$capabilities"
    for stage in "${stages[@]}"; do
      precheck_capability "$run_id" "$attempt" "$image_ref" "$source_dir" "$stage" "$bounded"
    done
    return
  fi

  local pipe_dir
  pipe_dir="$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/dense-mem-precheck.XXXXXX")" ||
    fail "unable to create the precheck pipe directory"
  local -a pids=()
  local -a stream_pids=()
  local -a pipes=()
  local index label pipe pid selection
  cleanup_partitioned_precheck() {
    local status=$?
    trap - EXIT INT TERM
    for pid in "${pids[@]}" "${stream_pids[@]}"; do
      kill "$pid" >/dev/null 2>&1 || true
    done
    for pid in "${pids[@]}" "${stream_pids[@]}"; do
      wait "$pid" >/dev/null 2>&1 || true
    done
    for pipe in "${pipes[@]}"; do
      rm -f -- "$pipe"
    done
    rmdir "$pipe_dir" >/dev/null 2>&1 || true
    exit "$status"
  }
  trap cleanup_partitioned_precheck EXIT INT TERM

  for index in "${!selections[@]}"; do
    selection="${selections[index]}"
    label="${selection//,/-}"
    pipe="${pipe_dir}/${index}.pipe"
    mkfifo "$pipe"
    pipes+=("$pipe")
    sed -u "s/^/[${label}] /" <"$pipe" &
    stream_pids+=("$!")
    precheck_capability "$run_id" "$attempt" "$image_ref" "$source_dir" "$selection" >"$pipe" 2>&1 &
    pids+=("$!")
  done

  local status=0
  for pid in "${pids[@]}"; do
    if ! wait "$pid"; then
      status=1
    fi
  done
  for pid in "${stream_pids[@]}"; do
    if ! wait "$pid"; then
      status=1
    fi
  done
  trap - EXIT INT TERM
  for pipe in "${pipes[@]}"; do
    rm -f -- "$pipe"
  done
  rmdir "$pipe_dir" >/dev/null 2>&1 || true
  return "$status"
}

doctor() {
  validate_bundle
  [[ -r "$REGISTRY_SCRIPT" ]] || fail "missing trusted scenario registry: $REGISTRY_SCRIPT"
  docker info >/dev/null 2>&1 || fail "the Docker daemon is unavailable"
  if [[ "${DENSE_MEM_CI_LOCAL:-0}" != "1" ]]; then
    local security_options
    security_options="$(docker info --format '{{json .SecurityOptions}}' 2>/dev/null || true)"
    [[ "$security_options" == *rootless* ]] || fail "Docker daemon is not rootless"
  fi
  local project="densemem-ci-doctor-${BASHPID}"
  validate_project "$project"
  compose_base_env "$project"
  assert_no_host_ports || fail "Compose bundle publishes a host port"
  docker compose --env-file "$ENV_FILE" --project-name "$project" --file "$COMPOSE_FILE" config --quiet || fail "Compose bundle validation failed"
  printf '%s\n' "$CONTRACT_VERSION"
}

start_stack() (
  local run_id="$1" attempt="$2" phase="$3" scenario="$4" image_ref="$5" source_dir="${6:-${PWD}}"
  validate_decimal "$run_id"
  validate_decimal "$attempt"
  validate_phase "$phase"
  validate_scenario "$scenario"
  resolve_image_ref "$image_ref"
  image_ref="$DENSE_MEM_CI_RESOLVED_IMAGE"
  local digest="$DENSE_MEM_CI_RESOLVED_DIGEST"
  local compose_image
  compose_image="$(compose_image_ref "$image_ref" "$digest" "$source_dir")"
  [[ -d "$source_dir" && "$source_dir" == /* ]] || fail "stack source directory must be absolute"
  validate_bundle

  local project
  project="$(managed_project_name "$run_id" "$attempt" "$phase" "$scenario")"
  if [[ "$scenario" != "shared" ]]; then
    validate_registered_scenario "$source_dir" "$scenario" "$phase"
  fi
  local helpers
  helpers="$(scenario_helpers "$source_dir" "$phase" "$scenario")" || fail "scenario helper profiles are unavailable"
  [[ "$helpers" =~ ^[a-z0-9_,]*$ ]] || fail "invalid helper profile list"
  local created_at
  created_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  if [[ "$scenario" == "synchronous_write_telemetry_disabled" ]]; then
    export DENSE_MEM_E2E_TELEMETRY_DISABLED=1
    export DENSE_MEM_CI_TELEMETRY_ENABLED=false
  fi
  compose_base_env "$project" "$phase" "$scenario" "$digest" "$run_id" "$attempt" "$created_at" "$compose_image"
  local run_root="${JOB_DIR}/${run_id}-${attempt}/${phase}-${scenario}"
  mkdir -p "$run_root"
  chmod 700 "$run_root"
  local runtime_compose_path="${run_root}/runtime-compose.yml"
  local phase_started=$SECONDS current_phase=fixture_preparation
  cleanup_failed_start() {
    local status=$?
    trap - EXIT INT TERM
    set +e
    [[ -z "$current_phase" ]] || report_phase "$current_phase" "$phase_started" "$status"
    local cleanup_status=0
    printf 'dense-mem CI controller: startup server log window for %s\n' "$project" >&2
    ci_compose logs --no-color --timestamps server 2>&1 |
      redact_diagnostics "$ENV_FILE" "${DENSE_MEM_CI_TELEMETRY_SCRAPE_TOKEN:-}" "${DENSE_MEM_CI_IDENTITY_POSTGRES_PASSWORD:-}" >&2
    local -a diagnostics_pipeline_status=("${PIPESTATUS[@]}")
    if ((diagnostics_pipeline_status[0] != 0 || diagnostics_pipeline_status[1] != 0)); then
      printf 'dense-mem CI controller: startup diagnostic capture incomplete for %s\n' "$project" >&2
      cleanup_status=1
    fi
    cleanup_identity_cleanup_lock || cleanup_status=1
    stop_stack "$project" || cleanup_status=1
    if [[ -n "$runtime_compose_path" && -e "$runtime_compose_path" ]]; then
      rm -f -- "$runtime_compose_path" || cleanup_status=1
    fi
    if [[ -n "$DENSE_MEM_CI_HELPER_DIR" && -e "$DENSE_MEM_CI_HELPER_DIR" ]]; then
      rm -r -- "$DENSE_MEM_CI_HELPER_DIR" || cleanup_status=1
    fi
    if [[ -n "$DENSE_MEM_CI_PRIVATE_DIR" && -e "$DENSE_MEM_CI_PRIVATE_DIR" ]]; then
      rm -r -- "$DENSE_MEM_CI_PRIVATE_DIR" || cleanup_status=1
    fi
    ((cleanup_status == 0)) || printf 'dense-mem CI controller: failed-start cleanup incomplete for %s (original status %s)\n' "$project" "$status" >&2
    ((status != 0)) || status=$cleanup_status
    exit "$status"
  }
  trap cleanup_failed_start EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM

  prepare_stack_helpers "$project" "$source_dir" "$helpers" "$run_id" "$attempt" "$phase" "$scenario" >/dev/null
  assert_no_host_ports || fail "Compose bundle publishes a host port"
  if [[ "$scenario" == "synchronous_write_telemetry_disabled" ]]; then
    local rendered_telemetry_enabled
    rendered_telemetry_enabled="$(ci_compose config --format json | node -e 'let input="";process.stdin.on("data",c=>input+=c);process.stdin.on("end",()=>{const value=JSON.parse(input).services?.server?.environment?.TELEMETRY_ENABLED;if(value===undefined)process.exit(1);process.stdout.write(String(value));});')" || fail "telemetry-disabled scenario environment is missing"
    [[ "$rendered_telemetry_enabled" == "false" ]] || fail "telemetry-disabled scenario rendered TELEMETRY_ENABLED=${rendered_telemetry_enabled}"
  fi

  local -a profiles=(--profile client_env)
  if [[ "${DENSE_MEM_CI_HOSTED:-0}" == "1" ]]; then
    profiles+=(--profile verifier)
  fi
  if [[ -n "$helpers" ]]; then
    local helper
    local -a helper_values
    IFS=',' read -r -a helper_values <<< "$helpers"
    for helper in "${helper_values[@]}"; do
      [[ -n "$helper" ]] || continue
      profiles+=(--profile "$helper")
    done
  fi
  report_phase fixture_preparation "$phase_started" 0
  current_phase=""
  if [[ -n "${DENSE_MEM_CI_CANDIDATE_ALIAS:-}" ]]; then
    local service_names
    local -a candidate_dependencies
    service_names="$(ci_compose "${profiles[@]}" config --services)" || fail "candidate dependency discovery failed"
    mapfile -t candidate_dependencies < <(printf '%s\n' "$service_names" | grep -vx server)
    ((${#candidate_dependencies[@]} > 0)) || fail "candidate dependencies are unavailable"
    pull_images ci_compose "${profiles[@]}" pull --policy missing "${candidate_dependencies[@]}"
  else
    pull_images ci_compose "${profiles[@]}" pull --policy missing
  fi
  phase_started=$SECONDS
  current_phase=fixture_preparation
  seed_stack_inputs "$project" "$run_id" "$attempt" "$phase" "$scenario" "$source_dir"
  if ! ci_compose "${profiles[@]}" up -d --wait --wait-timeout 300 postgres >/dev/null; then
    fail "PostgreSQL failed to start"
  fi
  wait_for_postgres_service
  provision_postgres_runtime_role
  if [[ "$scenario" == "mcp_oauth" ]]; then
    verify_public_base_url_cutover_startup "$source_dir" "$project"
  fi
  if [[ "$scenario" == "identity_cleanup" ]]; then
    run_identity_cleanup_startup_matrix "$source_dir" "$project"
    if ! ci_compose "${profiles[@]}" up -d --wait --wait-timeout 300 synchronous-write-provider >/dev/null; then
      fail "identity cleanup provider helper failed to start"
    fi
  elif [[ "$scenario" == "ontology_upgrade" ]]; then
    run_feature_storage_startup_matrix "$source_dir" "$project"
    run_ontology_upgrade_startup_matrix "$source_dir" "$project"
  elif ! ci_compose "${profiles[@]}" up -d --wait --wait-timeout 300 >/dev/null; then
    fail "Compose stack failed to start"
  else
    verify_postgres_runtime_migration_state
  fi
  if ! ci_compose --profile client_env up -d --wait --wait-timeout 300 client-env >/dev/null; then
    fail "client runtime environment failed to start"
  fi
  if ! ci_compose --profile client_env exec -T \
    -e "DENSE_MEM_CI_USER_URL=http://server:8080" \
    -e "DENSE_MEM_CI_CONTROL_URL=http://server:8090" \
    -e "DENSE_MEM_CI_PROMETHEUS_URL=http://prometheus:9090" \
    -e "DENSE_MEM_CI_NETWORK=${project}_ci" \
    -e "DENSE_MEM_CI_SCENARIO=${scenario}" \
    client-env sh -ec 'umask 077; printf "DENSE_MEM_USER_URL=%s\\nDENSE_MEM_CONTROL_URL=%s\\nDENSE_MEM_PROMETHEUS_URL=%s\\nDENSE_MEM_E2E_NETWORK=%s\\nDENSE_MEM_E2E_SCENARIO=%s\\n" "$DENSE_MEM_CI_USER_URL" "$DENSE_MEM_CI_CONTROL_URL" "$DENSE_MEM_CI_PROMETHEUS_URL" "$DENSE_MEM_CI_NETWORK" "$DENSE_MEM_CI_SCENARIO" > /client/runtime.env' >/dev/null; then
    fail "failed to write the non-secret client runtime environment"
  fi

  if [[ "$scenario" != "ontology_upgrade" ]]; then
    start_stack_helpers "$project" "$source_dir" "$helpers"
  fi
  write_runtime_compose "$runtime_compose_path" "$project" "$compose_image"

  report_phase fixture_preparation "$phase_started" 0
  printf '%s\n' "$project"
  trap - EXIT INT TERM
)


source "${CONTROLLER_DIR}/e2e-host-controller-runtime.sh"

case "${1:-}" in
  doctor)
    [[ "$#" -eq 1 ]] || usage
    doctor
    ;;
  start)
    [[ "$#" -eq 7 ]] || usage
    start_stack "$2" "$3" "$4" "$5" "$6" "$7"
    ;;
  run)
    [[ "$#" -eq 8 ]] || usage
    run_scenario "$2" "$3" "$4" "$5" "$6" "$7" "$8"
    ;;
  stop)
    [[ "$#" -eq 2 ]] || usage
    stop_stack "$2"
    ;;
  stale-cleanup)
    [[ "$#" -le 5 ]] || usage
    stale_cleanup "${2:-86400}" "${3:-}" "${4:-}" "${5:-}"
    ;;
  precheck)
    [[ "$#" -eq 5 || "$#" -eq 6 ]] || usage
    precheck "$2" "$3" "$4" "$5" "${6:-}"
    ;;
  *)
    usage
    ;;
esac
