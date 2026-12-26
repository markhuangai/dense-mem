#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="${DENSE_MEM_E2E_SOURCE_ROOT:-/workspace}"
SCENARIO="${1:-${DENSE_MEM_E2E_SCENARIO:-}}"

fail() {
  printf 'dense-mem CI scenario: %s\n' "$*" >&2
  exit 1
}

log() {
  printf 'dense-mem CI scenario [%s]: %s\n' "$SCENARIO" "$*" >&2
}

[[ "$SCENARIO" =~ ^[a-z0-9_]+$ ]] || fail "a scenario name is required"
scenario_info="$(node "${ROOT_DIR}/scripts/e2e-scenario-registry.mjs" --scenario "$SCENARIO")" || fail "scenario is not in the registry"
node - "$scenario_info" <<'NODE' || fail "scenario is not audited in the production registry"
const scenario = JSON.parse(process.argv[2]);
if (scenario.audited !== true || scenario.runtime !== "production") process.exit(1);
NODE

: "${DENSE_MEM_USER_URL:?DENSE_MEM_USER_URL is required}"
: "${DENSE_MEM_CONTROL_URL:?DENSE_MEM_CONTROL_URL is required}"
: "${DENSE_MEM_CONTROL_TOKEN:?DENSE_MEM_CONTROL_TOKEN is required}"
if [[ "$SCENARIO" != "onboarding" ]]; then
  : "${DENSE_MEM_E2E_TEAM_ID:?DENSE_MEM_E2E_TEAM_ID is required}"
  : "${DENSE_MEM_E2E_TEAM_NAME:?DENSE_MEM_E2E_TEAM_NAME is required}"
  : "${DENSE_MEM_E2E_API_KEY:?DENSE_MEM_E2E_API_KEY is required}"
fi
log "starting"

wait_for_url() {
  local label="$1" url="$2" ca_file="${3:-}"
  log "waiting for ${label}"
  for _ in $(seq 1 90); do
    if [[ -n "$ca_file" ]]; then
      if curl --connect-timeout 5 --max-time 10 --cacert "$ca_file" -fsS "$url" >/dev/null 2>&1; then
        log "${label} is ready"
        return 0
      fi
    elif curl --connect-timeout 5 --max-time 10 -fsS "$url" >/dev/null 2>&1; then
      log "${label} is ready"
      return 0
    fi
    sleep 2
  done
  fail "timed out waiting for ${label}"
}

wait_for_url "Dense-Mem readiness" "${DENSE_MEM_USER_URL%/}/ready"
curl --connect-timeout 5 --max-time 10 -fsS -H "Authorization: Bearer ${DENSE_MEM_CONTROL_TOKEN}" \
  "${DENSE_MEM_CONTROL_URL%/}/control/api/session" >/dev/null || fail "control portal is not ready"
if [[ -n "${DENSE_MEM_E2E_OAUTH_FIXTURE_TOKEN:-}" ]]; then
  wait_for_url "OAuth provider mock" "${DENSE_MEM_E2E_OAUTH_MOCK_URL%/}/health" "${NODE_EXTRA_CA_CERTS:-}"
  if [[ -n "${DENSE_MEM_E2E_OAUTH_HARNESS_URL:-}" ]]; then
    wait_for_url "OAuth compatibility harness" "${DENSE_MEM_E2E_OAUTH_HARNESS_URL%/}/health" "${NODE_EXTRA_CA_CERTS:-}"
  fi
  if [[ -n "${DENSE_MEM_ENTRA_MOCK_URL:-}" ]]; then
    wait_for_url "Entra OIDC mock" "${DENSE_MEM_ENTRA_MOCK_URL%/}/.well-known/openid-configuration" "${NODE_EXTRA_CA_CERTS:-}"
  fi
fi
if [[ "$SCENARIO" == "onboarding" || "$SCENARIO" == "langchain_retriever" || "$SCENARIO" == "google_adk_memory" || "$SCENARIO" == "session_ingest" || "$SCENARIO" == "python_client" || "$SCENARIO" == "mcp_transport_cancellation" || "$SCENARIO" == "synchronous_write" || "$SCENARIO" == "decision_providers" || "$SCENARIO" == "synchronous_write_primitives" || "$SCENARIO" == "synchronous_write_telemetry_disabled" ]]; then
  wait_for_url "synchronous-write provider" "http://synchronous-write-provider:8787/health"
fi
if [[ "$SCENARIO" == "team_transfer" ]]; then
  wait_for_url "destination readiness" "${DENSE_MEM_E2E_TRANSFER_B_USER_URL%/}/ready"
  wait_for_url "transfer embedding fixture" "http://synchronous-write-provider:8787/health"
fi

# Employee callbacks must use a browser-reachable canonical loopback or HTTPS base.
if [[ "$SCENARIO" == "oauth_provider_compatibility" || "$SCENARIO" == "onboarding" ]]; then
  mount=""
  if [[ "$SCENARIO" == "onboarding" ]]; then mount="/lab"; fi
  node "${ROOT_DIR}/tests/uat/oauth_loopback_proxy.mjs" "$DENSE_MEM_USER_URL" "$mount" &
  oauth_proxy_pid=$!
  stop_oauth_proxy() {
    kill "$oauth_proxy_pid" || true
    wait "$oauth_proxy_pid" || true
  }
  trap stop_oauth_proxy EXIT
  export DENSE_MEM_USER_URL="http://127.0.0.1:18080$mount"
  wait_for_url "employee public ingress" "http://127.0.0.1:18080/ready"
fi

export DENSE_MEM_E2E_COMPOSE_PROJECT="${DENSE_MEM_E2E_COMPOSE_PROJECT:-}"
export DENSE_MEM_E2E_COMPOSE_FILE="${DENSE_MEM_E2E_COMPOSE_FILE:-}"
export DENSE_MEM_E2E_COMPOSE_OVERLAY_FILE="${DENSE_MEM_E2E_COMPOSE_OVERLAY_FILE:-}"
export DENSE_MEM_E2E_OAUTH_INTERNAL_URL="${DENSE_MEM_E2E_OAUTH_INTERNAL_URL:-https://oauth-provider-mock:9444}"
export DENSE_MEM_E2E_SSO_SESSION_TOKEN="${DENSE_MEM_E2E_SSO_SESSION_TOKEN:-oauth-session-${DENSE_MEM_E2E_RUN_ID:-unknown}}"
export DENSE_MEM_E2E_SSO_CSRF_TOKEN="${DENSE_MEM_E2E_SSO_CSRF_TOKEN:-oauth-csrf-${DENSE_MEM_E2E_RUN_ID:-unknown}}"

run_node_case() {
  local script="$1"
  local status
  [[ -f "${ROOT_DIR}/${script}" ]] || fail "missing scenario script: ${script}"
  log "running ${script}"
  if node "${ROOT_DIR}/${script}"; then
    log "passed ${script}"
  else
    status=$?
    log "failed ${script} (exit ${status})"
    return "$status"
  fi
}

parse_json_root_field() {
  local field="$1"
  node -e '
const field = process.argv[1];
let input = "";
process.stdin.setEncoding("utf8");
process.stdin.on("data", (chunk) => { input += chunk; });
process.stdin.on("end", () => {
  let value;
  try {
    value = JSON.parse(input)?.[field];
  } catch {
    process.exitCode = 1;
    return;
  }
  if (typeof value !== "string" || value.length === 0 || /[\r\n]/.test(value)) {
    process.exitCode = 1;
    return;
  }
  process.stdout.write(value);
});
' "$field"
}

run_playwright() {
  if [[ "${DENSE_MEM_E2E_RUN_PLAYWRIGHT:-0}" != "1" ]]; then
    log "Playwright checks are disabled"
    return 0
  fi
  [[ -f "${ROOT_DIR}/web/package.json" ]] || fail "missing web package for Playwright"
  local diagnostics_attempt_id=""
  case "$SCENARIO" in
    mcp_oauth)
      [[ -n "${DENSE_MEM_E2E_OAUTH_SECOND_TEAM_ID:-}" && -n "${DENSE_MEM_E2E_OAUTH_SECOND_TEAM_NAME:-}" && -n "${DENSE_MEM_E2E_OAUTH_THIRD_TEAM_ID:-}" ]] ||
        fail "OAuth Playwright handoff is missing"
      ;;
    synchronous_write)
      local fixture_file="${DENSE_MEM_E2E_DIAGNOSTICS_FIXTURE_FILE:-}"
      [[ -n "$fixture_file" && -f "$fixture_file" ]] || fail "diagnostics Playwright handoff is missing"
      diagnostics_attempt_id="$(node -e 'const fs=require("node:fs");const value=JSON.parse(fs.readFileSync(process.argv[1],"utf8"));process.stdout.write(value.failed_attempt_id||"");' "$fixture_file")"
      [[ -n "$diagnostics_attempt_id" ]] || fail "diagnostics Playwright attempt is missing"
      export DENSE_MEM_E2E_DIAGNOSTIC_ATTEMPT_ID="$diagnostics_attempt_id"
      local validation_attempt_id
      validation_attempt_id="$(node -e 'const fs=require("node:fs");const value=JSON.parse(fs.readFileSync(process.argv[1],"utf8"));process.stdout.write(value.validation_attempt_id||"");' "$fixture_file")"
      [[ -n "$validation_attempt_id" ]] || fail "diagnostics validation Playwright attempt is missing"
      export DENSE_MEM_E2E_DIAGNOSTIC_VALIDATION_ATTEMPT_ID="$validation_attempt_id"
      local expired_invocation_id
      expired_invocation_id="$(node -e 'const fs=require("node:fs");const value=JSON.parse(fs.readFileSync(process.argv[1],"utf8"));process.stdout.write(value.expired_invocation_id||"");' "$fixture_file")"
      [[ -n "$expired_invocation_id" ]] || fail "diagnostics expired invocation handoff is missing"
      export DENSE_MEM_E2E_DIAGNOSTIC_EXPIRED_INVOCATION_ID="$expired_invocation_id"
      ;;
  esac
  local -a specs=("tests-compose/search-convergence.spec.ts" "tests-compose/compose-portal.spec.ts" "tests-compose/portal-audit.spec.ts")
  case "$SCENARIO" in
    onboarding) specs=("tests-compose/onboarding.spec.ts") ;;
    decision_providers) specs=("tests-compose/decisions.spec.ts") ;;
    synchronous_write) specs=("tests-compose/remember-attempts.spec.ts") ;;
    ontology_management) specs=("tests-compose/topic-management.spec.ts") ;;
    ontology_organization) specs=("tests-compose/topic-maintenance.spec.ts") ;;
    user_portal_prefix) specs=("tests-compose/user-portal-prefix.spec.ts") ;;
    oauth_provider_compatibility) specs=("tests-compose/entra-employee-sign-in.spec.ts") ;;
    mcp_oauth) specs=("tests-compose/oauth-team-resource.spec.ts" "tests-compose/oauth-builtin-authorize.spec.ts" "tests-compose/topic-sources-session.spec.ts") ;;
    operation_logging_browser) specs=("tests-compose/operation-log-outage.spec.ts") ;;
    team_transfer) specs=("tests-compose/team-transfer.spec.ts") ;;
  esac
  if [[ "$SCENARIO" == "synchronous_write" ]]; then
    specs+=("tests-compose/compose-evidence-conflict.spec.ts")
  fi
  log "running Playwright specs: ${specs[*]}"
  local web_dir="/tmp/dense-mem-web-${SCENARIO}-$$" status
  if [[ -e "$web_dir" ]]; then rm -r -- "$web_dir"; fi
  mkdir -p "$web_dir"
  cp -a "${ROOT_DIR}/web/." "$web_dir/"
  local config="playwright.compose.config.ts"
  if [[ "$SCENARIO" == "onboarding" ]]; then config="playwright.onboarding.config.ts"; fi
  if (cd "$web_dir" && npm ci --ignore-scripts && npx playwright test --config "$config" "${specs[@]}"); then
    status=0
  else
    status=$?
  fi
  rm -r -- "$web_dir"
  if ((status != 0)); then
    log "failed Playwright specs: ${specs[*]} (exit ${status})"
    if [[ "$SCENARIO" == "team_transfer" ]]; then
      node "${ROOT_DIR}/tests/uat/team_transfer_e2e.mjs" diagnose
    fi
    return "$status"
  fi
  log "passed Playwright specs: ${specs[*]}"
}

run_onboarding() (
  : "${DENSE_MEM_ENTRA_MOCK_URL:?Entra OIDC fixture is required}"
  # Ignore any inherited handoff. Only this invocation can assign the
  # workspace that its private cleanup will consider removing.
  onboarding_copy_directory=""
  onboarding_copy_identity=""
  is_onboarding_copy_directory() {
    [[ "$onboarding_copy_directory" =~ ^/tmp/dense-mem-onboarding[.][[:alnum:]]{6}$ &&
      -d "$onboarding_copy_directory" && ! -L "$onboarding_copy_directory" ]]
  }
  cleanup_onboarding_copy_directory() {
    local status=$? current_identity=""
    trap - EXIT
    if [[ -n "$onboarding_copy_directory" ]]; then
      if is_onboarding_copy_directory &&
        current_identity="$(stat -c '%d:%i' -- "$onboarding_copy_directory")" &&
        [[ -n "$onboarding_copy_identity" && "$current_identity" == "$onboarding_copy_identity" ]] &&
        rm -r -- "$onboarding_copy_directory" &&
        [[ ! -e "$onboarding_copy_directory" && ! -L "$onboarding_copy_directory" ]]; then
        :
      else
        log "private onboarding client workspace cleanup was not verified"
        ((status != 0)) || status=1
      fi
    fi
    exit "$status"
  }
  trap cleanup_onboarding_copy_directory EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  onboarding_copy_directory="$(mktemp -d /tmp/dense-mem-onboarding.XXXXXX)" ||
    fail "private onboarding client workspace could not be created"
  is_onboarding_copy_directory || fail "private onboarding client workspace is invalid"
  onboarding_copy_identity="$(stat -c '%d:%i' -- "$onboarding_copy_directory")" ||
    fail "private onboarding client workspace ownership could not be established"
  readonly onboarding_copy_directory onboarding_copy_identity
  export DENSE_MEM_E2E_ONBOARDING_PRIVATE="$onboarding_copy_directory"
  bash "${ROOT_DIR}/tests/uat/onboarding-clients.sh"
  DENSE_MEM_E2E_RUN_PLAYWRIGHT=1 run_playwright
)

case "$SCENARIO" in
  onboarding) run_onboarding ;;
  langchain_retriever) bash "${ROOT_DIR}/packages/python/scripts/e2e.sh" langchain_retriever ;;
  ontology_management) run_node_case tests/uat/topic_management_e2e.mjs ;;
  ontology_upgrade) run_node_case tests/uat/topic_upgrade_e2e.mjs ;;
  google_adk_memory) bash "${ROOT_DIR}/packages/python/scripts/e2e.sh" google_adk_memory ;;
  python_client) bash "${ROOT_DIR}/packages/python/scripts/e2e.sh" ;;
  ontology_organization)
    run_node_case tests/uat/topic_concurrency_e2e.mjs
    run_node_case tests/uat/topic_organization_e2e.mjs ;;
  session_ingest) run_node_case tests/uat/session_ingest_e2e.mjs ;;
  decision_providers) run_node_case tests/uat/decision_providers/runner.mjs ;;
  mcp_boundaries|mcp_transport_cancellation) run_node_case tests/uat/mcp_boundaries_e2e.mjs ;;
  user_portal_prefix)
    DENSE_MEM_E2E_RUN_PLAYWRIGHT=1 run_playwright
    ;;
  team_transfer)
    run_node_case tests/uat/team_transfer_e2e.mjs
    DENSE_MEM_E2E_RUN_PLAYWRIGHT=1 run_playwright
    node "${ROOT_DIR}/tests/uat/team_transfer_e2e.mjs" verify
    ;;
  oauth_provider_compatibility)
    run_node_case tests/uat/oauth_provider_compatibility_e2e.mjs
    : "${DENSE_MEM_ENTRA_MOCK_URL:?Entra OIDC fixture is required}"
    # Run the Entra browser flow here so it precedes SCIM activation.
    DENSE_MEM_E2E_RUN_PLAYWRIGHT=1 run_playwright
    run_node_case tests/uat/entra_scim_e2e.mjs
    ;;
  mcp_oauth)
    # Raw OAuth secrets for the post-Playwright scan stay in a private file,
    # never in the result handoff.
    DENSE_MEM_E2E_OAUTH_SECRET_FILE="$(mktemp "${TMPDIR:-/tmp}/dense-mem-oauth-secrets.XXXXXX")"
    export DENSE_MEM_E2E_OAUTH_SECRET_FILE
    trap 'rm -f -- "$DENSE_MEM_E2E_OAUTH_SECRET_FILE"' EXIT
    run_node_case tests/uat/oauth_mcp_e2e.mjs
    ;;
  private_memory_erasure) run_node_case tests/uat/private_memory_erasure_e2e.mjs ;;
  synchronous_write)
    run_node_case tests/uat/synchronous_write/runner.mjs || fail "synchronous-write scenario failed"
    ;;
  synchronous_write_primitives)
    DENSE_MEM_E2E_WRITE_CASE=remember run_node_case tests/uat/synchronous_write/runner.mjs
    ;;
  synchronous_write_telemetry_disabled)
    DENSE_MEM_E2E_TELEMETRY_DISABLED=1 run_node_case tests/uat/synchronous_write/runner.mjs
    ;;
  identity_cleanup) run_node_case tests/uat/identity_cleanup_e2e.mjs ;;
  mcp_sdk_parity) run_node_case tests/uat/mcp_sdk_parity_e2e.mjs ;;
  mcp_sdk_transport) run_node_case tests/uat/mcp_sdk_transport_e2e.mjs ;;
  security_runtime) run_node_case tests/uat/security_runtime_e2e.mjs ;;
  infrastructure_credentials) run_node_case tests/uat/infrastructure_credentials_e2e.mjs ;;
  operation_logging_browser) [[ "${DENSE_MEM_E2E_RUN_PLAYWRIGHT:-0}" == 1 ]] || fail "browser outage checks require Playwright" ;;
  operation_logging) run_node_case tests/uat/operation_logging_e2e.mjs ;;
  enterprise_exports) run_node_case tests/uat/enterprise_exports_e2e.mjs ;;
  submission_terminal_errors) run_node_case tests/uat/submission_terminal_errors_e2e.mjs ;;
  security_intake) run_node_case tests/uat/security_intake_mcp_e2e.mjs ;;
  memory_space_backfill|memory_space_isolation|space_aware_recall|credential_memory_binding)
    run_node_case tests/uat/memory_spaces_e2e.mjs
    ;;
  full)
    run_node_case tests/uat/telemetry_mcp_e2e.mjs
    ;;
  *) fail "unsupported scenario: ${SCENARIO}" ;;
esac

if [[ "$SCENARIO" == "mcp_oauth" && "${DENSE_MEM_E2E_RUN_PLAYWRIGHT:-0}" == "1" ]]; then
  result_file="${DENSE_MEM_E2E_RESULT_FILE:-/results/${SCENARIO}-result.json}"
  [[ -f "$result_file" ]] || fail "OAuth scenario result handoff is missing"
  DENSE_MEM_E2E_OAUTH_SECOND_TEAM_ID="$(parse_json_root_field second_team_id < "$result_file")" || fail "OAuth scenario did not produce the Playwright team handoff"
  DENSE_MEM_E2E_OAUTH_SECOND_TEAM_NAME="$(parse_json_root_field second_team_name < "$result_file")" || fail "OAuth scenario did not produce the Playwright team name handoff"
  DENSE_MEM_E2E_OAUTH_THIRD_TEAM_ID="$(parse_json_root_field third_team_id < "$result_file")" || fail "OAuth scenario did not produce the Playwright locked-team handoff"
  export DENSE_MEM_E2E_OAUTH_SECOND_TEAM_ID DENSE_MEM_E2E_OAUTH_SECOND_TEAM_NAME DENSE_MEM_E2E_OAUTH_THIRD_TEAM_ID
  if [[ "${DENSE_MEM_E2E_RUN_PLAYWRIGHT:-0}" == "1" ]]; then
    DENSE_MEM_E2E_TOPIC_SOURCES_TEAM_ID="$(parse_json_root_field topic_sources_team_id < "$result_file")" || fail "Topic Sources team handoff is missing"
    export DENSE_MEM_E2E_TOPIC_SOURCES_TEAM_ID
  fi
fi

case "$SCENARIO" in
  mcp_oauth|synchronous_write|decision_providers|ontology_organization|ontology_management|operation_logging_browser|full) run_playwright ;;
esac

if [[ "$SCENARIO" == "mcp_oauth" && "${DENSE_MEM_E2E_RUN_PLAYWRIGHT:-0}" == "1" ]]; then
  # Rescan logs and persistence for Phase 2 and browser-produced secrets.
  DENSE_MEM_E2E_OAUTH_FINAL_SECRET_SCAN=1 run_node_case tests/uat/oauth_mcp_e2e.mjs
fi

log "completed"
printf '%s\n' "${SCENARIO} passed"
