#!/usr/bin/env bash
# Sourced by e2e-host-controller.sh.

compose_image_ref() {
	local ref="$1" digest="$2" source_dir="${3:-$PWD}" alias="${DENSE_MEM_CI_CANDIDATE_ALIAS:-}"
	if [[ -n "$alias" ]]; then
		[[ "$alias" =~ ^dense-mem-candidate-[1-9][0-9]*-[1-9][0-9]*:production$ ]] || fail "invalid preloaded candidate alias"
		[[ "${DENSE_MEM_CI_CANDIDATE_INDEX:-}" == "$digest" ]] || fail "candidate index does not match requested image"
		[[ "$(git -C "$source_dir" rev-parse HEAD)" == "${DENSE_MEM_CI_CANDIDATE_SOURCE:-}" ]] || fail "candidate source differs from checkout"
		[[ "${DENSE_MEM_CI_CANDIDATE_IMAGE_ID:-}" =~ ^sha256:[0-9a-f]{64}$ ]] || fail "candidate image ID is missing"
		[[ "$(docker image inspect "$alias" --format '{{.Id}}')" == "$DENSE_MEM_CI_CANDIDATE_IMAGE_ID" ]] || fail "preloaded candidate changed"
		printf '%s\n' "$alias"
	elif [[ "${DENSE_MEM_CI_LOCAL:-0}" == 1 ]]; then
		printf '%s\n' "$ref"
	else
		printf '%s@%s\n' "$ref" "$digest"
	fi
}

ci_compose() {
  local -a compose_args=(--env-file "$ENV_FILE" --project-name "$COMPOSE_PROJECT_NAME" --file "$COMPOSE_FILE")
  if [[ -n "$DENSE_MEM_CI_COMPOSE_OVERLAY_FILE" ]]; then
    compose_args+=(--file "$DENSE_MEM_CI_COMPOSE_OVERLAY_FILE")
    local transfer_overlay="${DENSE_MEM_CI_COMPOSE_OVERLAY_FILE%/*}/team-transfer-compose.json"
    if [[ -f "$transfer_overlay" ]]; then compose_args+=(--file "$transfer_overlay"); fi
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
    local container actual container_ids candidate_service
    for candidate_service in server server-b; do
    container_ids="$(docker ps -aq --filter "label=com.docker.compose.project=$COMPOSE_PROJECT_NAME" --filter "label=com.docker.compose.service=$candidate_service")" || return 1
    while IFS= read -r container; do
      [[ -n "$container" ]] || continue
      actual="$(docker inspect "$container" --format '{{.Image}}')" || return 1
      printf 'candidate_container project=%s container=%s expected=%s actual=%s source=%s\n' "$COMPOSE_PROJECT_NAME" "$container" "$DENSE_MEM_CI_CANDIDATE_IMAGE_ID" "$actual" "$DENSE_MEM_CI_CANDIDATE_SOURCE" >&2
      [[ "$actual" == "$DENSE_MEM_CI_CANDIDATE_IMAGE_ID" ]] || fail "started server differs from verified candidate"
    done <<< "$container_ids"
    done
  fi
  return "$status"
}

run_go_source_container() (
  local source_dir="$1" image="$2" project="$3" run_id="$4" attempt="$5" phase="$6" scenario="$7" digest="$8" network="$9" docker_socket="${10}" redact_env_file="${11}"
  shift 11
  local -a redaction_values=()
  while [[ "$1" != "--" ]]; do
    redaction_values+=("$1")
    shift
  done
  shift
  local -a environment_args=()
  while [[ "$1" != "--" ]]; do
    environment_args+=(-e "$1")
    shift
  done
  shift
  local -a command=("$@")
  local container_name="${project}-driver-${BASHPID}"
  local container=""
  local created_at
  created_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  local -a docker_args=(
    create --name "$container_name"
    --label "io.dense-mem.ci.contract=${CONTRACT_VERSION}"
    --label "io.dense-mem.ci.repository=${REPOSITORY}"
    --label "io.dense-mem.ci.run-id=${run_id}"
    --label "io.dense-mem.ci.run-attempt=${attempt}"
    --label "io.dense-mem.ci.phase=${phase}"
    --label "io.dense-mem.ci.scenario=${scenario}"
    --label "io.dense-mem.ci.image-digest=${digest}"
    --label "io.dense-mem.ci.created-at=${created_at}"
    --label "io.dense-mem.ci.compose-project=${project}"
    --network "$network"
    --workdir /workspace
  )
  if [[ -n "$docker_socket" ]]; then
    docker_args+=(
      --mount "type=bind,source=${docker_socket},target=${docker_socket}"
      -e "DOCKER_HOST=unix://${docker_socket}"
    )
  fi
  local log_level source_revision
  log_level="$(env_value LOG_LEVEL 2>/dev/null || true)"
  source_revision="$(git -C "$source_dir" rev-parse HEAD)"
  docker_args+=("${environment_args[@]}"
    -e "LOG_LEVEL=${log_level}"
    -e "DENSE_MEM_CI_PRECHECK_RUN_ID=${run_id}"
    -e "DENSE_MEM_CI_PRECHECK_RUN_ATTEMPT=${attempt}"
    -e "DENSE_MEM_CI_PRECHECK_PROJECT=${project}"
    -e "DENSE_MEM_CI_PRECHECK_IMAGE_DIGEST=${digest}"
    -e "DENSE_MEM_E2E_SCENARIO=${scenario}"
    -e "DENSE_MEM_E2E_COMMIT_SHA=${source_revision}"
    -e "GOPROXY=https://proxy.golang.org|direct" "$image" "${command[@]}")

  cleanup_go_container() {
    local status=$?
    trap - EXIT INT TERM
    if [[ -n "$container" ]]; then
      docker rm -f "$container" >/dev/null 2>&1 || status=1
    fi
    exit "$status"
  }
  trap cleanup_go_container EXIT INT TERM
  container="$(docker "${docker_args[@]}")"
  copy_git_source "$container" "$source_dir"
  set +e
  docker start --attach "$container" 2>&1 |
    redact_diagnostics "$redact_env_file" "${redaction_values[@]}"
  local -a pipeline_status=("${PIPESTATUS[@]}")
  set -e
  ((pipeline_status[1] == 0)) || fail "diagnostic redaction failed for ${scenario}"
  local result_status="${pipeline_status[0]}"
  if [[ "$result_status" == 0 && -n "${PG_STAGE_PROFILES:-}" ]]; then
    docker cp "$container:/workspace/postgres-profiles/." - |
      python3 "$CONTROLLER_DIR/postgres-profile-copy.py" "${PG_PROFILE_DIR:?}" || fail "PostgreSQL profile export failed"
  fi
  trap - EXIT INT TERM
  docker rm "$container" >/dev/null
  container=""
  return "$result_status"
)

prepare_stack_helpers() {
  local project="$1" source_dir="$2" helpers="$3" run_id="$4" attempt="$5" phase="$6" scenario="$7"
  DENSE_MEM_CI_HELPER_DIR="${JOB_DIR}/${run_id}-${attempt}/${phase}-${scenario}-helpers"
  DENSE_MEM_CI_PRIVATE_DIR="${JOB_DIR}/${run_id}-${attempt}/${phase}-${scenario}-private"
  DENSE_MEM_CI_COMPOSE_OVERLAY_FILE=""
  mkdir -p "$DENSE_MEM_CI_HELPER_DIR" "$DENSE_MEM_CI_PRIVATE_DIR"
  chmod 700 "$DENSE_MEM_CI_HELPER_DIR" "$DENSE_MEM_CI_PRIVATE_DIR"
  [[ -d "$source_dir" && "$source_dir" == /* ]] || fail "helper source directory must be an absolute directory"

  local oauth_token=""
  local harness_image=""
  local grafana_password_file=""
  local provider_model provider_dimensions embedding_timeout_seconds
  provider_model="$(env_value AI_API_EMBEDDING_MODEL 2>/dev/null || true)"
  provider_dimensions="$(env_value AI_API_EMBEDDING_DIMENSIONS 2>/dev/null || printf '%s' 1536)"
  embedding_timeout_seconds="$(env_value AI_API_EMBEDDING_TIMEOUT_SECONDS 2>/dev/null || printf '%s' 30)"
  if [[ "$scenario" == "full" ]]; then
    grafana_password_file="${DENSE_MEM_CI_PRIVATE_DIR}/grafana-admin-password"
    node - "$grafana_password_file" <<'NODE'
const fs = require("node:fs");
const crypto = require("node:crypto");
const destination = process.argv[2];
fs.writeFileSync(destination, `${crypto.randomBytes(32).toString("base64url")}\n`, { mode: 0o600 });
NODE
    chmod 600 "$grafana_password_file"
    export DENSE_MEM_E2E_GRAFANA_ADMIN_PASSWORD="$(cat "$grafana_password_file")"
  fi
  if has_helper "$helpers" oauth || has_helper "$helpers" oauth_compatibility; then
    require_command openssl
    [[ -f "${source_dir}/tests/uat/oauth_provider_mock.mjs" ]] || fail "missing OAuth provider fixture"
    openssl req -x509 -newkey rsa:2048 -nodes \
      -keyout "${DENSE_MEM_CI_PRIVATE_DIR}/server.key" \
      -out "${DENSE_MEM_CI_HELPER_DIR}/ca.pem" \
      -days 1 \
      -subj "/CN=dense-mem-ci-oauth" \
      -addext "subjectAltName=DNS:oauth-provider-mock,DNS:oauth-compat-harness,DNS:entra-mock,DNS:server,DNS:localhost,IP:127.0.0.1" >/dev/null 2>&1 ||
      fail "failed to create the OAuth fixture certificate"
    chmod 600 "${DENSE_MEM_CI_PRIVATE_DIR}/server.key"
    chmod 644 "${DENSE_MEM_CI_HELPER_DIR}/ca.pem"
    oauth_token="oauth-fixture-$(node -e 'process.stdout.write(require("node:crypto").randomBytes(24).toString("base64url"))')"
    node - "${DENSE_MEM_CI_HELPER_DIR}/config.json" <<'NODE'
const fs = require("node:fs");
const destination = process.argv[2];
const issuer = "https://oauth-provider-mock:9444";
const profiles = [
  {
    name: "entra",
    issuer: `${issuer}/entra`,
    protected_resource: {
      audiences: ["dense-mem-entra", "api://dense-mem-entra"],
      jwks_source: "discovery",
      jwks_uri: "",
      algorithms: ["RS256"],
      scope_claim: "scp",
      scope_mappings: [
        { external_scope: "memory.read", internal_scopes: ["read"] },
        { external_scope: "memory.write", internal_scopes: ["write"] },
      ],
      team_claim: "tenant",
    },
  },
  {
    name: "pingone",
    issuer: `${issuer}/pingone`,
    protected_resource: {
      audiences: ["urn:dense-mem:pingone"],
      jwks_source: "static",
      jwks_uri: `${issuer}/pingone/jwks`,
      algorithms: ["PS256"],
      scope_claim: "scope",
      scope_mappings: [
        { external_scope: "ping.read", internal_scopes: ["read"] },
        { external_scope: "ping.write", internal_scopes: ["write"] },
      ],
      team_claim: "tenant",
    },
  },
  {
    name: "generic",
    issuer: `${issuer}/generic/`,
    protected_resource: {
      audiences: ["https://dense-mem.example.test/mcp"],
      jwks_source: "discovery",
      jwks_uri: "",
      algorithms: ["ES256"],
      scope_claim: "permissions",
      scope_mappings: [
        { external_scope: "generic.read", internal_scopes: ["read"] },
        { external_scope: "generic.write", internal_scopes: ["write"] },
      ],
      team_claim: "tenant",
    },
  },
];
fs.writeFileSync(destination, `${JSON.stringify({ profiles }, null, 2)}\n`, { mode: 0o644 });
NODE
    printf 'DENSE_MEM_E2E_OAUTH_FIXTURE_TOKEN=%s\nDENSE_MEM_E2E_OAUTH_INTERNAL_URL=https://oauth-provider-mock:9444\nDENSE_MEM_E2E_OAUTH_MOCK_URL=https://oauth-provider-mock:9444\nDENSE_MEM_E2E_OAUTH_ISSUER_BASE=https://oauth-provider-mock:9444\n' \
      "$oauth_token" > "${DENSE_MEM_CI_HELPER_DIR}/runtime.env"
    if has_helper "$helpers" oauth_compatibility; then
      require_command docker
      harness_image="${project}-oauth-compat-harness:built"
      docker build --label "io.dense-mem.ci.contract=${CONTRACT_VERSION}" \
        --label "io.dense-mem.ci.repository=${REPOSITORY}" \
        --label "io.dense-mem.ci.run-id=${run_id}" \
        --label "io.dense-mem.ci.run-attempt=${attempt}" \
        --label "io.dense-mem.ci.phase=${phase}" \
        --label "io.dense-mem.ci.scenario=${scenario}" \
        --label "io.dense-mem.ci.image-digest=${DENSE_MEM_CI_IMAGE_DIGEST}" \
        --label "io.dense-mem.ci.created-at=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
        --label "com.docker.compose.project=${project}" \
        --tag "$harness_image" \
        --file "${source_dir}/cmd/oauth-compat-harness/Dockerfile" \
        "$source_dir" >/dev/null || fail "failed to build the OAuth compatibility helper"
      printf 'DENSE_MEM_E2E_OAUTH_HARNESS_URL=https://oauth-compat-harness:9445\n' >> "${DENSE_MEM_CI_HELPER_DIR}/runtime.env"
    fi
    chmod 600 "${DENSE_MEM_CI_HELPER_DIR}/runtime.env"
  fi

  if [[ -n "$helpers" || "${DENSE_MEM_CI_HOSTED:-0}" == "1" || "$scenario" == "mcp_boundaries" || "$scenario" == "memory_space_isolation" ]]; then
    DENSE_MEM_CI_COMPOSE_OVERLAY_FILE="${DENSE_MEM_CI_HELPER_DIR}/compose.yml"
    node - "$DENSE_MEM_CI_COMPOSE_OVERLAY_FILE" "$helpers" "$oauth_token" "$harness_image" "$provider_model" "$provider_dimensions" "$scenario" "$project" "$embedding_timeout_seconds" <<'NODE'
const fs = require("node:fs");
const [destination, helpers, oauthToken, harnessImage, providerModel, providerDimensions, scenario, project, embeddingTimeoutSeconds] = process.argv.slice(2);
const has = (name) => new Set(helpers.split(",").filter(Boolean)).has(name);
const hosted = process.env.DENSE_MEM_CI_HOSTED === "1";
const fixtureEmbeddingProvider = hosted || scenario === "identity_cleanup" || ["ontology_organization", "ontology_management", "ontology_upgrade"].includes(scenario) || has("synchronous_write") || scenario === "full";
const fromEnv = (name, fallback) => JSON.stringify(fallback ? `\${${name}:-${fallback}}` : `\${${name}}`);
const lines = ["# dense-mem-ci-e2e.v1 generated helper overlay", "services:"];
const serverEnvironment = new Map();
const serverVolumes = [];
const helperServices = [];
if (has("verifier")) {
  for (const [key, value] of Object.entries({
    AI_VERIFIER_API_URL: "http://synchronous-write-provider:8787/v1",
    AI_VERIFIER_API_KEY: "dense-mem-e2e-verifier-key",
    AI_VERIFIER_MODEL: "dense-mem-e2e-verifier",
    AI_VERIFIER_DISABLE_TEMPERATURE: "true",
  })) serverEnvironment.set(key, value);
}
if (scenario === "identity_cleanup") {
  for (const [key, value] of Object.entries({
    AI_API_URL: "http://synchronous-write-provider:8787/v1",
    AI_API_KEY: "dense-mem-identity-cleanup-e2e-key",
  })) serverEnvironment.set(key, value);
}
if (["ontology_organization", "ontology_management", "ontology_upgrade"].includes(scenario)) {
  for (const [key, value] of Object.entries({
    AI_API_URL: "http://synchronous-write-provider:8787/v1",
    AI_API_KEY: "dense-mem-ontology-e2e-key",
  })) serverEnvironment.set(key, value);
}
if (scenario === "ontology_organization") {
  serverEnvironment.set("LOG_LEVEL", "");
  serverEnvironment.set("AI_VERIFIER_MAX_CONCURRENCY", "12");
}
if (scenario === "mcp_transport_cancellation") {
  serverEnvironment.set("SSE_HEARTBEAT_SECONDS", "1");
}
if (scenario === "mcp_boundaries") {
  serverEnvironment.set("LOG_LEVEL", "");
  serverEnvironment.set("SSE_HEARTBEAT_SECONDS", "1");
  serverEnvironment.set("SSE_MAX_DURATION_SECONDS", "6");
  serverEnvironment.set("SSE_MAX_CONCURRENT_STREAMS", "1");
}
const localSharedRecall = scenario === "shared" && process.env.DENSE_MEM_CI_LOCAL === "1" &&
  process.env.DENSE_MEM_E2E_SCENARIO === "space_aware_recall";
if (scenario === "space_aware_recall" || localSharedRecall) {
  serverEnvironment.set("LOG_LEVEL", "");
  serverEnvironment.set("RECALL_EXPANSION_ENABLED", "true");
}
if (["oauth_provider_compatibility", "ontology_management", "ontology_upgrade", "synchronous_write_telemetry_disabled"].includes(scenario)) {
  serverEnvironment.set("LOG_LEVEL", "");
  serverEnvironment.set("TELEMETRY_ENABLED", "false");
}
if (["oauth_provider_compatibility", "user_portal_prefix", "onboarding"].includes(scenario)) {
  serverEnvironment.set("DENSE_MEM_E2E_ENTRA_CLIENT_SECRET", "entra-claims-fixture-secret");
}
if (scenario === "user_portal_prefix" || scenario === "onboarding") serverEnvironment.set("USER_PORTAL_BASE_PATH", "/lab");
if (scenario === "onboarding") {
  serverEnvironment.set("TELEMETRY_ENABLED", "false");
  serverEnvironment.set("OTLP_ENABLED", "false");
}
if (scenario === "full") {
  for (const [key, value] of Object.entries({
    AI_API_URL: "http://synchronous-write-provider:8787/v1",
    AI_API_KEY: "dense-mem-grafana-e2e-key",
  })) serverEnvironment.set(key, value);
}
if (["google_adk_memory", "session_ingest", "python_client", "full", "synchronous_write", "synchronous_write_telemetry_disabled", "onboarding"].includes(scenario)) {
  serverEnvironment.set("SESSION_INGEST_ENABLED", "true");
}
if (["google_adk_memory", "langchain_retriever", "python_client", "onboarding"].includes(scenario)) serverEnvironment.set("RATE_LIMIT_PER_MINUTE", "1000");
if (has("synchronous_write")) {
  for (const [key, value] of Object.entries({
    AI_API_URL: "http://synchronous-write-provider:8787/v1",
    AI_API_KEY: "dense-mem-synchronous-write-e2e-key",
    AI_VERIFIER_API_URL: "http://synchronous-write-provider:8787/v1",
    AI_VERIFIER_API_KEY: "dense-mem-synchronous-write-e2e-key",
    AI_VERIFIER_MODEL: "dense-mem-synchronous-write-e2e-verifier",
    AI_REMEMBER_MODEL: "dense-mem-synchronous-write-e2e-remember",
    AI_VERIFIER_TIMEOUT_SECONDS: "2",
    AI_VERIFIER_DISABLE_TEMPERATURE: "true",
  })) serverEnvironment.set(key, value);
}
if (["synchronous_write", "session_ingest", "python_client", "memory_space_isolation", "mcp_transport_cancellation", "onboarding"].includes(scenario)) serverEnvironment.set("LOG_LEVEL", "debug");
if (scenario === "synchronous_write") {
  serverEnvironment.set("AI_VERIFIER_HEADERS_FILE", "/e2e/gateway/headers.json");
  serverVolumes.push("gateway-headers:/e2e/gateway:ro");
}
if (scenario === "decision_providers") {
  for (const [key, value] of Object.entries({
    AI_DECISION_PROVIDER: "openai",
    AI_DECISION_API_URL: "http://synchronous-write-provider:8787/v1",
    AI_DECISION_API_KEY: "dense-mem-e2e-decision-key",
    AI_DECISION_MODEL: "gpt-6-luna",
    AI_DECISION_MAX_INPUT_TOKENS: "32000",
    AI_DECISION_MAX_QUESTION_INPUT_TOKENS: "32000",
    AI_DECISION_TIMEOUT_SECONDS: "10",
    AI_DECISION_MAX_CONCURRENCY: "4",
    LOG_LEVEL: "debug",
  })) serverEnvironment.set(key, value);
}
if (fixtureEmbeddingProvider) {
  serverEnvironment.set("AI_API_EMBEDDING_OMIT_DIMENSIONS", String(scenario === "synchronous_write_telemetry_disabled"));
  const providerService = [
    "    command: [\"sh\", \"-c\", \"sleep infinity\"]",
    "    environment:",
    ...(scenario === "onboarding" ? [] : [
      `      DENSE_MEM_E2E_EMBEDDING_BASE_URL: ${fromEnv("AI_API_URL")}`,
      `      DENSE_MEM_E2E_EMBEDDING_API_KEY: ${fromEnv("AI_API_KEY")}`,
    ]),
    `      DENSE_MEM_E2E_EMBEDDING_MODEL: ${fromEnv("AI_API_EMBEDDING_MODEL")}`,
    `      DENSE_MEM_E2E_EMBEDDING_DIMENSIONS: ${fromEnv("AI_API_EMBEDDING_DIMENSIONS")}`,
    `      DENSE_MEM_E2E_EMBEDDING_OMIT_DIMENSIONS: "${scenario === "synchronous_write_telemetry_disabled"}"`,
    `      DENSE_MEM_E2E_EMBEDDING_MAX_BATCH_ITEMS: ${fromEnv("AI_API_EMBEDDING_MAX_BATCH_ITEMS", "256")}`,
  ];
  if (has("synchronous_write")) {
    const timeoutSeconds = Number(embeddingTimeoutSeconds);
    if (!Number.isSafeInteger(timeoutSeconds) || timeoutSeconds < 0) throw new Error("invalid E2E embedding timeout");
    providerService.push(`      DENSE_MEM_E2E_PROVIDER_TIMEOUT_DELAY_MS: "${(Math.max(timeoutSeconds, 30) + 5) * 1000}"`);
  }
  if (scenario === "synchronous_write") providerService.push('      DENSE_MEM_E2E_GATEWAY_HEADERS: "1"');
  if (scenario === "full") providerService.push('      DENSE_MEM_E2E_GRAFANA_USAGE: "1"');
  if (scenario === "onboarding") providerService.push('      DENSE_MEM_E2E_ONBOARDING_FIXTURE: "1"');
  helperServices.push(["synchronous-write-provider", providerService]);
}
if (has("oauth") || has("oauth_compatibility")) {
  serverEnvironment.set("SSL_CERT_FILE", "/e2e/oauth-files/ca.pem");
  serverEnvironment.set("DENSE_MEM_E2E_SSO_CLIENT_SECRET", oauthToken);
  const nativeServiceSecret = require("node:crypto").createHash("sha256").update(`native-service:${oauthToken}`).digest("hex");
  serverEnvironment.set("DENSE_MEM_ZITADEL_E2E_ISSUER", "https://oauth-provider-mock:9444");
  serverEnvironment.set("DENSE_MEM_ZITADEL_E2E_CLIENT_ID", "native-service");
  serverEnvironment.set("DENSE_MEM_ZITADEL_E2E_CLIENT_SECRET", nativeServiceSecret);
  serverVolumes.push("oauth-provider-files:/e2e/oauth-files:ro");
  helperServices.push(["oauth-provider-mock", [
    "    command: [\"sh\", \"-c\", \"sleep infinity\"]",
    "    environment:",
    "      DENSE_MEM_OAUTH_CERT: /e2e/ca.pem",
    "      DENSE_MEM_OAUTH_KEY: /e2e/server.key",
    "      DENSE_MEM_OAUTH_ISSUER_BASE: https://oauth-provider-mock:9444",
    `      DENSE_MEM_OAUTH_FIXTURE_TOKEN: ${JSON.stringify(oauthToken)}`,
    `      DENSE_MEM_NATIVE_SERVICE_SECRET: ${JSON.stringify(nativeServiceSecret)}`,
  ]]);
}
if (has("oauth_compatibility")) {
  helperServices.push(["oauth-compat-harness", [
    `    image: ${JSON.stringify(harnessImage)}`,
    "    command: [\"sh\", \"-ec\", \"while [ ! -f /e2e/harness-ready ]; do sleep 1; done; exec /app/oauth-compat-harness --listen=:9445 --public-base-url=https://oauth-compat-harness:9445 --config=/e2e/config.json --tls-cert=/e2e/ca.pem --tls-key=/e2e/server.key\"]",
    "    environment:",
    "      SSL_CERT_FILE: \"/e2e/ca.pem\"",
  ]]);
  helperServices.push(["entra-mock", [
    "    command: [\"sh\", \"-c\", \"sleep infinity\"]",
    "    environment:",
    "      DENSE_MEM_ENTRA_CERT: /e2e/ca.pem",
    "      DENSE_MEM_ENTRA_KEY: /e2e/server.key",
    "      DENSE_MEM_ENTRA_ISSUER: https://entra-mock:9443",
  ]]);
}
if (scenario === "full") {
  helperServices.push(["grafana", [
    "    image: grafana/grafana:13.2.2",
    "    environment:",
    "      GF_SECURITY_ADMIN_USER: admin",
    "      GF_SECURITY_ADMIN_PASSWORD__FILE: /run/secrets/grafana-admin-password",
    "      GF_AUTH_ANONYMOUS_ENABLED: \"false\"",
    "      GF_USERS_ALLOW_SIGN_UP: \"false\"",
    "      GF_PLUGINS_PREINSTALL_DISABLED: \"true\"",
    "    volumes:",
    "      - grafana-provisioning:/etc/grafana/provisioning:ro",
    "      - grafana-dashboards:/opt/dense-mem/grafana/dashboards:ro",
    "      - grafana-data:/var/lib/grafana",
    "    secrets: [grafana-admin-password]",
    "    networks: [ci]",
    "    restart: unless-stopped",
    "    labels:",
    `      io.dense-mem.ci.contract: ${JSON.stringify(process.env.DENSE_MEM_CI_CONTRACT)}`,
    `      io.dense-mem.ci.repository: ${JSON.stringify(process.env.DENSE_MEM_CI_REPOSITORY)}`,
    `      io.dense-mem.ci.run-id: ${JSON.stringify(process.env.DENSE_MEM_CI_RUN_ID)}`,
    `      io.dense-mem.ci.run-attempt: ${JSON.stringify(process.env.DENSE_MEM_CI_RUN_ATTEMPT)}`,
    `      io.dense-mem.ci.phase: ${JSON.stringify(process.env.DENSE_MEM_CI_PHASE)}`,
    `      io.dense-mem.ci.scenario: ${JSON.stringify(process.env.DENSE_MEM_CI_SCENARIO)}`,
    `      io.dense-mem.ci.image-digest: ${JSON.stringify(process.env.DENSE_MEM_CI_IMAGE_DIGEST)}`,
    `      io.dense-mem.ci.created-at: ${JSON.stringify(process.env.DENSE_MEM_CI_CREATED_AT)}`,
    `      io.dense-mem.ci.compose-project: ${JSON.stringify(project)}`,
  ]]);
}
if (scenario === "enterprise_exports") {
  for (const [key, value] of Object.entries({
    OTLP_ENABLED: "true", OTLP_TRACE_ENDPOINT: "http://enterprise-collector:4318/v1/traces",
    OTLP_METRIC_ENDPOINT: "http://enterprise-collector:4318/v1/metrics",
    AUDIT_EXPORT_ENABLED: "true", DIAGNOSTIC_BUNDLE_ENABLED: "true",
  })) serverEnvironment.set(key, value);
  const configuration = "receivers:\n  otlp:\n    protocols:\n      http:\n        endpoint: 0.0.0.0:4318\nexporters:\n  file:\n    path: /telemetry.json\n    flush_interval: 1s\n    rotation:\n      max_megabytes: 32\n      max_backups: 1\nservice:\n  pipelines:\n    traces:\n      receivers: [otlp]\n      exporters: [file]\n    metrics:\n      receivers: [otlp]\n      exporters: [file]\n";
  const collector = [
    "    image: otel/opentelemetry-collector-contrib:0.162.0@sha256:39923a8e431bd1f57be82411999d389fcfe40857492e4365456d97a4c1f74be6",
    "    command: [\"--config=env:OTEL_COLLECTOR_CONFIG\"]",
    "    environment:", `      OTEL_COLLECTOR_CONFIG: ${JSON.stringify(configuration)}`,
    "    networks: [ci]", "    user: \"0:0\"", "    labels:",
  ];
  for (const [label, value] of Object.entries({
    "io.dense-mem.ci.contract": process.env.DENSE_MEM_CI_CONTRACT,
    "io.dense-mem.ci.repository": process.env.DENSE_MEM_CI_REPOSITORY,
    "io.dense-mem.ci.run-id": process.env.DENSE_MEM_CI_RUN_ID,
    "io.dense-mem.ci.run-attempt": process.env.DENSE_MEM_CI_RUN_ATTEMPT,
    "io.dense-mem.ci.phase": process.env.DENSE_MEM_CI_PHASE,
    "io.dense-mem.ci.scenario": process.env.DENSE_MEM_CI_SCENARIO,
    "io.dense-mem.ci.image-digest": process.env.DENSE_MEM_CI_IMAGE_DIGEST,
    "io.dense-mem.ci.created-at": process.env.DENSE_MEM_CI_CREATED_AT,
    "io.dense-mem.ci.compose-project": project,
  })) collector.push(`      ${label}: ${JSON.stringify(value)}`);
  helperServices.push(["enterprise-collector", collector]);
}
if (serverEnvironment.size > 0 || serverVolumes.length > 0) {
  lines.push("  server:");
  if (serverEnvironment.size > 0) {
    lines.push("    environment:");
    for (const [key, value] of serverEnvironment) lines.push(`      ${key}: ${JSON.stringify(value)}`);
  }
  if (serverVolumes.length > 0) {
    lines.push("    volumes:");
    for (const volume of serverVolumes) lines.push(`      - ${volume}`);
  }
}
for (const [name, serviceLines] of helperServices) lines.push(`  ${name}:`, ...serviceLines);
if (scenario === "full") {
  lines.push(
    "volumes:",
    "  grafana-provisioning:",
    `    name: ${project}_grafana-provisioning`,
    "    external: true",
    "  grafana-dashboards:",
    `    name: ${project}_grafana-dashboards`,
    "    external: true",
    "  grafana-data:",
    `    name: ${project}_grafana-data`,
    "    labels:",
    `      io.dense-mem.ci.contract: ${JSON.stringify(process.env.DENSE_MEM_CI_CONTRACT)}`,
    `      io.dense-mem.ci.repository: ${JSON.stringify(process.env.DENSE_MEM_CI_REPOSITORY)}`,
    `      io.dense-mem.ci.compose-project: ${JSON.stringify(project)}`,
    "secrets:",
    "  grafana-admin-password:",
    "    environment: DENSE_MEM_E2E_GRAFANA_ADMIN_PASSWORD",
  );
}
if (scenario === "synchronous_write") {
  lines.push("volumes:", "  gateway-headers:", `    name: ${project}_gateway-headers`, "    external: true");
}
if (lines.length === 2) lines[1] = "services: {}";
lines.push("");
fs.writeFileSync(destination, `${lines.join("\n")}\n`, { mode: 0o600 });
NODE
  fi
  if [[ "$scenario" == "team_transfer" ]]; then
    require_command openssl
    openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=dense-mem-transfer-test-ca \
      -keyout "${DENSE_MEM_CI_PRIVATE_DIR}/transfer-ca.key" -out "${DENSE_MEM_CI_HELPER_DIR}/transfer-ca.pem" >/dev/null 2>&1 || fail "transfer test CA creation failed"
    openssl req -newkey rsa:2048 -nodes -subj /CN=source.transfer.test \
      -keyout "${DENSE_MEM_CI_PRIVATE_DIR}/transfer-server.key" -out "${DENSE_MEM_CI_PRIVATE_DIR}/transfer-server.csr" >/dev/null 2>&1 || fail "transfer test certificate request failed"
    printf 'subjectAltName=DNS:source.transfer.test\nbasicConstraints=CA:FALSE\nkeyUsage=digitalSignature,keyEncipherment\nextendedKeyUsage=serverAuth\n' > "${DENSE_MEM_CI_PRIVATE_DIR}/transfer-extensions.cnf"
    openssl x509 -req -in "${DENSE_MEM_CI_PRIVATE_DIR}/transfer-server.csr" \
      -CA "${DENSE_MEM_CI_HELPER_DIR}/transfer-ca.pem" -CAkey "${DENSE_MEM_CI_PRIVATE_DIR}/transfer-ca.key" \
      -CAcreateserial -days 1 -extfile "${DENSE_MEM_CI_PRIVATE_DIR}/transfer-extensions.cnf" \
      -out "${DENSE_MEM_CI_HELPER_DIR}/transfer-server.pem" >/dev/null 2>&1 || fail "transfer test certificate signing failed"
    chmod 600 "${DENSE_MEM_CI_PRIVATE_DIR}/transfer-ca.key" "${DENSE_MEM_CI_PRIVATE_DIR}/transfer-server.key"
    ci_compose config --format json | node "${source_dir}/scripts/e2e-team-transfer.mjs" prepare "$project" "$DENSE_MEM_CI_HELPER_DIR" || fail "transfer fixture generation failed"
  fi
  printf '%s\n' "$DENSE_MEM_CI_HELPER_DIR"
}

start_stack_helpers() {
  local project="$1" source_dir="$2" helpers="$3" scenario="$4"
  if has_helper "$helpers" oauth || has_helper "$helpers" oauth_compatibility; then
    local provider
    provider="$(ci_compose ps -q oauth-provider-mock)"
    [[ -n "$provider" ]] || fail "OAuth provider helper was not created"
    docker cp "${DENSE_MEM_CI_HELPER_DIR}/ca.pem" "${provider}:/e2e/ca.pem" >/dev/null
    docker cp "${DENSE_MEM_CI_PRIVATE_DIR}/server.key" "${provider}:/e2e/server.key" >/dev/null
    docker cp "${DENSE_MEM_CI_HELPER_DIR}/config.json" "${provider}:/e2e/config.json" >/dev/null
    docker cp "${source_dir}/tests/uat/oauth_provider_mock.mjs" "${provider}:/e2e/oauth-provider-mock.mjs" >/dev/null
    docker exec "$provider" chmod 644 /e2e/ca.pem /e2e/server.key /e2e/config.json /e2e/oauth-provider-mock.mjs >/dev/null
    docker exec -d "$provider" node /e2e/oauth-provider-mock.mjs >/dev/null
    if has_helper "$helpers" oauth_compatibility; then
      local harness
      harness="$(ci_compose ps -q oauth-compat-harness)"
      [[ -n "$harness" ]] || fail "OAuth compatibility harness was not created"
      docker exec --user root "$harness" sh -ec \
        'chown densemem:densemem /e2e/ca.pem /e2e/server.key /e2e/config.json && touch /e2e/harness-ready'
      local entra
      entra="$(ci_compose ps -q entra-mock)"
      [[ -n "$entra" ]] || fail "Entra mock helper was not created"
      docker cp "${source_dir}/web/tests-compose/entra-mock.mjs" "${entra}:/e2e/entra-mock.mjs" >/dev/null
      docker exec "$entra" chmod 644 /e2e/entra-mock.mjs >/dev/null
      docker exec -d "$entra" node /e2e/entra-mock.mjs >/dev/null
    fi
  fi
  if [[ "${DENSE_MEM_CI_HOSTED:-0}" == "1" ]] || has_helper "$helpers" verifier || has_helper "$helpers" synchronous_write; then
    local provider
    provider="$(ci_compose ps -q synchronous-write-provider)"
    [[ -n "$provider" ]] || fail "deterministic provider helper was not created"
    docker exec "$provider" mkdir -p /e2e/synchronous_write >/dev/null
    docker cp "${source_dir}/tests/uat/embedding_upstream.mjs" "${provider}:/e2e/embedding_upstream.mjs" >/dev/null
    docker cp "${source_dir}/tests/uat/security_intake_cases.mjs" "${provider}:/e2e/security_intake_cases.mjs" >/dev/null
    docker cp "${source_dir}/tests/uat/synchronous_write/provider-fixture.mjs" "${provider}:/e2e/synchronous_write/provider-fixture.mjs" >/dev/null
    docker exec "$provider" mkdir -p /e2e/decision_providers >/dev/null
    docker cp "${source_dir}/tests/uat/decision_providers/protocol.mjs" "${provider}:/e2e/decision_providers/protocol.mjs" >/dev/null
    if [[ "$scenario" == "decision_providers" ]]; then
      require_command openssl
      openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=synchronous-write-provider \
        -addext 'subjectAltName=DNS:synchronous-write-provider' \
        -keyout "${DENSE_MEM_CI_PRIVATE_DIR}/decision.key" -out "${DENSE_MEM_CI_HELPER_DIR}/decision.pem" >/dev/null 2>&1 || fail "decision TLS certificate generation failed"
      chmod 600 "${DENSE_MEM_CI_PRIVATE_DIR}/decision.key"
      docker cp "${DENSE_MEM_CI_PRIVATE_DIR}/decision.key" "${provider}:/e2e/decision.key" >/dev/null
      docker cp "${DENSE_MEM_CI_HELPER_DIR}/decision.pem" "${provider}:/e2e/decision.pem" >/dev/null
      docker exec "$provider" chmod 644 /e2e/decision.pem >/dev/null
      docker exec -d -e DECISION_TLS=1 "$provider" node /e2e/synchronous_write/provider-fixture.mjs >/dev/null
    else
      docker exec -d "$provider" node /e2e/synchronous_write/provider-fixture.mjs >/dev/null
    fi
  fi
}

seed_stack_inputs() {
  local project="$1" run_id="$2" attempt="$3" phase="$4" scenario="$5" source_dir="$6"
  if ! docker image inspect alpine:3.24 >/dev/null 2>&1; then
    pull_images docker pull alpine:3.24
  fi
  local created_at
  created_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  local -a labels=(
    --label "io.dense-mem.ci.contract=${CONTRACT_VERSION}"
    --label "io.dense-mem.ci.repository=${REPOSITORY}"
    --label "io.dense-mem.ci.run-id=${run_id}"
    --label "io.dense-mem.ci.run-attempt=${attempt}"
    --label "io.dense-mem.ci.phase=${phase}"
    --label "io.dense-mem.ci.scenario=${scenario}"
    --label "io.dense-mem.ci.image-digest=${DENSE_MEM_CI_IMAGE_DIGEST}"
    --label "io.dense-mem.ci.created-at=${created_at}"
  )
  labels+=(--label "io.dense-mem.ci.compose-project=${project}")
  docker volume create "${labels[@]}" "$DENSE_MEM_CI_PROMETHEUS_CONFIG_VOLUME_NAME" >/dev/null
  docker volume create "${labels[@]}" "$DENSE_MEM_CI_TELEMETRY_TOKEN_VOLUME_NAME" >/dev/null

  local -a mounts=(
    --mount "type=volume,source=${DENSE_MEM_CI_PROMETHEUS_CONFIG_VOLUME_NAME},target=/config"
    --mount "type=volume,source=${DENSE_MEM_CI_TELEMETRY_TOKEN_VOLUME_NAME},target=/token"
  )
  if [[ "$scenario" == "full" ]]; then
    local provisioning_volume="${project}_grafana-provisioning"
    local dashboards_volume="${project}_grafana-dashboards"
    docker volume create "${labels[@]}" "$provisioning_volume" >/dev/null
    docker volume create "${labels[@]}" "$dashboards_volume" >/dev/null
    mounts+=(
      --mount "type=volume,source=${provisioning_volume},target=/grafana-provisioning"
      --mount "type=volume,source=${dashboards_volume},target=/grafana-dashboards"
    )
  fi

  if [[ "$scenario" == "synchronous_write" ]]; then
    docker volume create "${labels[@]}" "${project}_gateway-headers" >/dev/null
    mounts+=(--mount "type=volume,source=${project}_gateway-headers,target=/gateway")
    node - "${DENSE_MEM_CI_PRIVATE_DIR}/gateway-headers.json" <<'NODE'
const fs = require("node:fs");
fs.writeFileSync(process.argv[2], JSON.stringify({ "Helicone-Auth": "Bearer synthetic-gateway-acceptance-credential" }), { mode: 0o600 });
NODE
  fi

  if [[ "$scenario" == "team_transfer" ]]; then
    docker volume create "${labels[@]}" "${project}_transfer-ca" >/dev/null
    docker volume create "${labels[@]}" "${project}_transfer-ingress-files" >/dev/null
    mounts+=(--mount "type=volume,source=${project}_transfer-ca,target=/transfer-ca" --mount "type=volume,source=${project}_transfer-ingress-files,target=/transfer-ingress")
  fi

  local seed_container="${project}-inputs"
  seed_container="$(docker run -d --name "$seed_container" "${labels[@]}" \
    "${mounts[@]}" \
    alpine:3.24 sh -ec 'sleep infinity')"
  docker cp "$PROMETHEUS_FILE" "$seed_container:/config/prometheus.yml" >/dev/null
  docker cp "$TELEMETRY_TOKEN_FILE" "$seed_container:/token/telemetry-scrape-token" >/dev/null
  docker exec "$seed_container" chmod 0444 /config/prometheus.yml /token/telemetry-scrape-token >/dev/null
  if [[ "$scenario" == "team_transfer" ]]; then
    docker cp "${DENSE_MEM_CI_HELPER_DIR}/transfer-bundle.pem" "$seed_container:/transfer-ca/bundle.pem" >/dev/null
    docker cp "${DENSE_MEM_CI_HELPER_DIR}/transfer-server.pem" "$seed_container:/transfer-ingress/server.pem" >/dev/null
    docker cp "${DENSE_MEM_CI_PRIVATE_DIR}/transfer-server.key" "$seed_container:/transfer-ingress/server.key" >/dev/null
    docker cp "${source_dir}/tests/uat/team_transfer/tls-ingress.mjs" "$seed_container:/transfer-ingress/tls-ingress.mjs" >/dev/null
    docker exec "$seed_container" chmod 0444 /transfer-ca/bundle.pem /transfer-ingress/server.pem /transfer-ingress/tls-ingress.mjs >/dev/null
    docker exec "$seed_container" chmod 0400 /transfer-ingress/server.key >/dev/null
  fi
  if [[ "$scenario" == "full" ]]; then
    docker cp "${source_dir}/examples/grafana/provisioning/." "$seed_container:/grafana-provisioning/" >/dev/null
    docker cp "${source_dir}/examples/grafana/dashboards/." "$seed_container:/grafana-dashboards/" >/dev/null
    docker exec "$seed_container" chmod -R a+rX /grafana-provisioning /grafana-dashboards >/dev/null
  fi
  if [[ "$scenario" == "synchronous_write" ]]; then
    docker cp "${DENSE_MEM_CI_PRIVATE_DIR}/gateway-headers.json" "$seed_container:/gateway/headers.json" >/dev/null
    docker exec "$seed_container" chmod 0444 /gateway/headers.json >/dev/null
  fi
  docker rm -f "$seed_container" >/dev/null
}

write_runtime_compose() {
  local path="$1" project="$2" image="$3" scenario="${4:-}"
  node - "$path" "$project" "$image" "$scenario" <<'NODE'
const fs = require("node:fs");
const [path, project, image, scenario] = process.argv.slice(2);
const lines = [
  "# dense-mem-ci-e2e.v1 non-secret runtime view",
  "services:",
  "  postgres:", "    image: pgvector/pgvector:0.8.2-pg18-trixie", "    networks: [ci]",
  "  redis:", "    image: redis:7-alpine", "    networks: [ci]",
  "    healthcheck:", "      test: [\"CMD-SHELL\", \"REDISCLI_AUTH= redis-cli ping | grep -q PONG\"]",
  "  server:", `    image: ${JSON.stringify(image)}`, "    networks: [ci]",
  "  prometheus:", "    image: prom/prometheus:v3.12.0", "    networks: [ci]",
  "  oauth-provider-mock:", "    image: node:26-alpine", "    networks: [ci]",
  "  entra-mock:", "    image: node:26-alpine", "    networks: [ci]",
  "  oauth-compat-harness:", "    image: alpine:3.24", "    networks: [ci]",
  "  synchronous-write-provider:", "    image: node:22-alpine", "    networks: [ci]",
  "volumes:", "  oauth-provider-files:", `    name: ${project}_oauth-provider-files`, "    external: true",
  "networks:", "  ci:", scenario === "team_transfer" ? "    internal: true" : "    external: true", `    name: ${project}_ci`, "",
];
fs.writeFileSync(path, `${lines.join("\n")}\n`, { mode: 0o600 });
NODE
}

run_synchronous_primitives_driver() {
  local source_dir="$1" project="$2" postgres_db="$3" run_id="$4" attempt="$5" phase="$6" scenario="$7" digest="$8"
  local database_url
  database_url="$(node - "$DENSE_MEM_CI_BOOTSTRAP_POSTGRES_USER" "$DENSE_MEM_CI_BOOTSTRAP_POSTGRES_PASSWORD" "$postgres_db" <<'NODE'
const [user, password, database] = process.argv.slice(2);
const url = new URL("postgresql://postgres:5432");
url.username = user;
url.password = password;
url.pathname = `/${database}`;
url.searchParams.set("sslmode", "disable");
process.stdout.write(url.toString());
NODE
)"
  local go_image
  go_image="$(env_value DENSE_MEM_CI_GO_TEST_IMAGE 2>/dev/null || printf '%s' golang:1.26.12-bookworm)"
  run_go_source_container \
    "$source_dir" "$go_image" "$project" "$run_id" "$attempt" "$phase" "$scenario" "$digest" "${project}_ci" "" "$ENV_FILE" \
    "$DENSE_MEM_CI_BOOTSTRAP_POSTGRES_PASSWORD" "$DENSE_MEM_CI_BOOTSTRAP_POSTGRES_USER" "$postgres_db" -- \
    "DATABASE_URL=${database_url}" \
    "DENSE_MEM_E2E_PRIMITIVES_PROVIDER_URL=http://synchronous-write-provider:8787/v1" \
    "DENSE_MEM_ALLOW_DESTRUCTIVE_POSTGRES_TESTS=1" \
    "DENSE_MEM_REQUIRE_POSTGRES_TESTS=1" -- \
    go -C cmd/e2e run . --root /workspace \
      --phase scenario --scenario synchronous_write_primitives --timeout 20m --total-timeout 25m
}

run_mcp_sdk_parity_driver() {
  local source_dir="$1" project="$2" run_id="$3" attempt="$4" phase="$5" scenario="$6" digest="$7"
  local go_image
  go_image="$(env_value DENSE_MEM_CI_GO_TEST_IMAGE 2>/dev/null || printf '%s' golang:1.26.12-bookworm)"
  run_go_source_container \
    "$source_dir" "$go_image" "$project" "$run_id" "$attempt" "$phase" "$scenario" "$digest" "${project}_ci" "" "$ENV_FILE" -- \
    -- \
    go test ./internal/mcp -run '^TestConformanceHarness$' -count=1
}

verify_onboarding_required_startup() {
  local scenario="$1" project="$2"
  shift 2
  [[ "$scenario" == "onboarding" ]] || return 0
  # One-shot server must reject missing mandatory inputs before first boot.
  # Capture diagnostics privately without printing provider or tenant data.
  local name missing status container_name owned
  for name in CONTROL_PORTAL_TOKEN AI_API_URL; do
    container_name="${project}-onboarding-missing-${name,,}"
    ! docker inspect "$container_name" >/dev/null 2>&1 || fail "onboarding startup fixture name is already in use"
    status=0
    missing="$(timeout 30s docker compose --env-file "$ENV_FILE" --project-name "$COMPOSE_PROJECT_NAME" \
      --file "$COMPOSE_FILE" --file "$DENSE_MEM_CI_COMPOSE_OVERLAY_FILE" "$@" \
      run --rm --no-deps -T --name "$container_name" -e "$name=" server 2>&1)" || status=$?
    if owned="$(docker inspect --format '{{index .Config.Labels "com.docker.compose.project"}}' "$container_name" 2>/dev/null)"; then
      [[ "$owned" == "$project" ]] || fail "onboarding startup fixture ownership is unverified"
      docker rm -f "$container_name" >/dev/null || fail "onboarding startup fixture cleanup failed"
      fail "onboarding startup fixture left a container"
    fi
    [[ "$status" == 1 && "$missing" == *"$name"* && "$missing" == *"required"* ]] || fail "onboarding startup did not report missing $name"
    # Stdout is reserved for the final Compose project name.
    printf 'onboarding required startup setting rejected: %s\n' "$name" >&2
  done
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
  if [[ "$scenario" == "synchronous_write_telemetry_disabled" || "$scenario" == "onboarding" ]]; then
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
    local -a startup_servers=(server) startup_secrets=()
    if [[ "${scenario:-}" == "team_transfer" && -f "${DENSE_MEM_CI_HELPER_DIR}/team-transfer.env" ]]; then
      local transfer_secret_name transfer_secret_value transfer_secrets_available=1
      for transfer_secret_name in DENSE_MEM_E2E_TRANSFER_B_CONTROL_TOKEN DENSE_MEM_E2E_TRANSFER_B_POSTGRES_PASSWORD DENSE_MEM_E2E_TRANSFER_B_BOOTSTRAP_PASSWORD DENSE_MEM_E2E_TRANSFER_B_REDIS_PASSWORD; do
        if transfer_secret_value="$(helper_env_value "${DENSE_MEM_CI_HELPER_DIR}/team-transfer.env" "$transfer_secret_name")"; then
          startup_secrets+=("$transfer_secret_value")
        else
          transfer_secrets_available=0
          printf '%s\n' 'destination startup log redaction material is unavailable' >&2
        fi
      done
      if ((transfer_secrets_available)); then startup_servers+=(server-b postgres-b redis-b); else cleanup_status=1; fi
    fi
    if [[ "$scenario" == "onboarding" ]]; then
      printf '%s\n' 'onboarding startup details are private; shared output omits raw server logs' >&2
    else
    ci_compose logs --no-color --timestamps "${startup_servers[@]}" 2>&1 |
      redact_diagnostics "$ENV_FILE" "${DENSE_MEM_CI_TELEMETRY_SCRAPE_TOKEN:-}" "${DENSE_MEM_CI_IDENTITY_POSTGRES_PASSWORD:-}" "${startup_secrets[@]}" >&2
    local -a diagnostics_pipeline_status=("${PIPESTATUS[@]}")
    if ((diagnostics_pipeline_status[0] != 0 || diagnostics_pipeline_status[1] != 0)); then
      printf 'dense-mem CI controller: startup diagnostic capture incomplete for %s\n' "$project" >&2
      cleanup_status=1
    fi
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
    mapfile -t candidate_dependencies < <(printf '%s\n' "$service_names" | grep -vxE 'server|server-b')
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
  verify_onboarding_required_startup "$scenario" "$project" "${profiles[@]}"
  if [[ "$scenario" == "team_transfer" ]]; then
    ci_compose "${profiles[@]}" up -d --wait --wait-timeout 120 postgres-b redis-b >/dev/null || fail "destination dependencies failed to start"
    wait_for_postgres_service postgres-b
    provision_postgres_runtime_role "" server-b postgres-b
  fi
  if [[ "$scenario" == "mcp_oauth" ]]; then
    with_v2_checkpoint verify_public_base_url_cutover_startup "$source_dir" "$project"
  fi
  if [[ "$scenario" == "identity_cleanup" ]]; then
    run_identity_cleanup_startup_matrix "$source_dir" "$project"
    if ! ci_compose "${profiles[@]}" up -d --wait --wait-timeout 300 synchronous-write-provider >/dev/null; then
      fail "identity cleanup provider helper failed to start"
    fi
  elif [[ "$scenario" == "ontology_upgrade" ]]; then
    with_v2_checkpoint run_feature_storage_startup_matrix "$source_dir" "$project"
    with_v2_checkpoint run_ontology_upgrade_startup_matrix "$source_dir" "$project"
    ci_compose --profile verifier up -d --wait --wait-timeout 300 server >/dev/null || fail "v3 checkpoint transition failed"
    verify_postgres_runtime_migration_state
  elif ! ci_compose "${profiles[@]}" up -d --wait --wait-timeout 300 >/dev/null; then
    fail "Compose stack failed to start"
  else
    verify_postgres_runtime_migration_state
    if [[ "$scenario" == "team_transfer" ]]; then verify_postgres_runtime_migration_state server-b postgres-b; fi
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
    start_stack_helpers "$project" "$source_dir" "$helpers" "$scenario"
  fi
  write_runtime_compose "$runtime_compose_path" "$project" "$compose_image" "$scenario"

  report_phase fixture_preparation "$phase_started" 0
  printf '%s\n' "$project"
  trap - EXIT INT TERM
)
