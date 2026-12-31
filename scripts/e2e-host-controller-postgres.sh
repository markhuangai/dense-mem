#!/usr/bin/env bash
# Sourced by e2e-host-controller.sh. PostgreSQL setup is shared by local and CI
# execution; the controller remains the only caller that decides when it runs.

DENSE_MEM_CI_BOOTSTRAP_POSTGRES_USER="densemem_e2e_bootstrap"
DENSE_MEM_CI_BOOTSTRAP_POSTGRES_PASSWORD="dense-mem-e2e-bootstrap-password"
export DENSE_MEM_CI_BOOTSTRAP_POSTGRES_USER DENSE_MEM_CI_BOOTSTRAP_POSTGRES_PASSWORD

compose_server_environment_value() {
  local field="$1" server_service="${2:-server}"
  ci_compose config --format json |
    node -e '
let input = "";
const field = process.argv[1];
const serverService = process.argv[2];
process.stdin.on("data", (chunk) => { input += chunk; });
process.stdin.on("end", () => {
  try {
    const value = JSON.parse(input).services?.[serverService]?.environment?.[field];
    if (typeof value !== "string" || value.length === 0 || /[\r\n]/.test(value)) process.exit(1);
    process.stdout.write(value);
  } catch {
    process.exit(1);
  }
});
' "$field" "$server_service"
}

wait_for_postgres_service() {
  local postgres_service="${1:-postgres}"
  # The image's temporary bootstrap server accepts sockets before initialization finishes.
  for _ in $(seq 1 90); do
    if ci_compose exec -T "$postgres_service" sh -ec \
      'pg_isready -h 127.0.0.1 -U "${POSTGRES_USER}" -d "${POSTGRES_DB}"' \
      >/dev/null 2>&1; then
      return 0
    fi
    sleep 2
  done
  fail "timed out waiting for the E2E PostgreSQL service"
}

validate_postgres_identifier() {
  [[ "$1" =~ ^[A-Za-z_][A-Za-z0-9_]{0,62}$ ]] ||
    fail "invalid PostgreSQL identifier in CI environment: $1"
}

provision_postgres_runtime_role() {
  local runtime_user runtime_password runtime_database role_state server_service="${2:-server}" postgres_service="${3:-postgres}"
  runtime_user="$(compose_server_environment_value POSTGRES_USER "$server_service")"
  runtime_password="$(compose_server_environment_value POSTGRES_PASSWORD "$server_service")"
  runtime_database="${1:-$(compose_server_environment_value POSTGRES_DB "$server_service")}"
  validate_postgres_identifier "$runtime_user"
  validate_postgres_identifier "$runtime_database"
  [[ -n "$runtime_password" ]] || fail "POSTGRES_PASSWORD is required for runtime role provisioning"
  [[ "$runtime_user" != "$DENSE_MEM_CI_BOOTSTRAP_POSTGRES_USER" ]] ||
    fail "POSTGRES_USER conflicts with the E2E bootstrap role"
  [[ "$runtime_user" != "densemem_e2e_database_owner" ]] ||
    fail "POSTGRES_USER conflicts with the E2E database owner role"

  ci_compose exec -T \
    -e "DENSE_MEM_RUNTIME_POSTGRES_USER=$runtime_user" \
    -e "DENSE_MEM_RUNTIME_POSTGRES_PASSWORD=$runtime_password" \
    -e "DENSE_MEM_RUNTIME_POSTGRES_DB=$runtime_database" \
    "$postgres_service" sh -ec \
      'psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$DENSE_MEM_RUNTIME_POSTGRES_DB" \
      -v runtime_user="$DENSE_MEM_RUNTIME_POSTGRES_USER" \
      -v runtime_password="$DENSE_MEM_RUNTIME_POSTGRES_PASSWORD" \
      -v runtime_database="$DENSE_MEM_RUNTIME_POSTGRES_DB"' >/dev/null <<'SQL'
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE EXTENSION IF NOT EXISTS vector;

SELECT format(
  'CREATE ROLE %I LOGIN PASSWORD %L NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS',
  :'runtime_user', :'runtime_password'
)
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = :'runtime_user')
\gexec

SELECT format(
  'ALTER ROLE %I LOGIN PASSWORD %L NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS',
  :'runtime_user', :'runtime_password'
)
\gexec

SELECT 'CREATE ROLE densemem_e2e_database_owner NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS'
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'densemem_e2e_database_owner')
\gexec

ALTER DATABASE :"runtime_database" OWNER TO densemem_e2e_database_owner;
GRANT CONNECT, CREATE, TEMPORARY ON DATABASE :"runtime_database" TO :"runtime_user";
GRANT USAGE, CREATE ON SCHEMA public TO :"runtime_user";
SQL

  role_state="$(
    ci_compose exec -T \
      -e "PGPASSWORD=$runtime_password" \
      "$postgres_service" psql -X -v ON_ERROR_STOP=1 -At -F '|' \
      -h 127.0.0.1 -U "$runtime_user" -d "$runtime_database" \
      -c "
        SELECT
          role.rolsuper,
          role.rolcreatedb,
          role.rolcreaterole,
          role.rolreplication,
          role.rolbypassrls,
          pg_get_userbyid(database.datdba) = CURRENT_USER,
          has_database_privilege(CURRENT_USER, current_database(), 'CREATE'),
          has_schema_privilege(CURRENT_USER, 'public', 'CREATE')
        FROM pg_roles AS role
        JOIN pg_database AS database ON database.datname = current_database()
        WHERE role.rolname = CURRENT_USER
      "
  )"
  if [[ "$role_state" != "f|f|f|f|f|f|t|t" ]]; then
    fail "unexpected E2E PostgreSQL runtime role state: ${role_state}"
  fi
}

identity_postgres_scalar() {
  local statement="$1" database="${2:-$DENSE_MEM_CI_IDENTITY_POSTGRES_DATABASE}"
  ci_compose exec -T \
    -e "PGPASSWORD=${DENSE_MEM_CI_IDENTITY_POSTGRES_PASSWORD}" \
    -e "PGOPTIONS=-c app.tx_mode=system -c app.storage_layout=feature-storage-v1 -c app.topic_layout=topic-storage-v1" \
    postgres psql -X -v ON_ERROR_STOP=1 -At \
    -h 127.0.0.1 \
    -U "$DENSE_MEM_CI_IDENTITY_POSTGRES_USER" \
    -d "$database" \
    -c "$statement"
}

load_identity_postgres_config() {
  DENSE_MEM_CI_IDENTITY_POSTGRES_USER="$(compose_server_environment_value POSTGRES_USER)"
  DENSE_MEM_CI_IDENTITY_POSTGRES_PASSWORD="$(compose_server_environment_value POSTGRES_PASSWORD)"
  DENSE_MEM_CI_IDENTITY_POSTGRES_DATABASE="$(compose_server_environment_value POSTGRES_DB)"
  export DENSE_MEM_CI_IDENTITY_POSTGRES_USER DENSE_MEM_CI_IDENTITY_POSTGRES_PASSWORD DENSE_MEM_CI_IDENTITY_POSTGRES_DATABASE
}

reset_identity_cleanup_database() {
  ci_compose down -v --remove-orphans >/dev/null || fail "failed to reset the fixture database"
  ci_compose up -d --wait --wait-timeout 300 postgres >/dev/null || fail "fixture PostgreSQL failed to start"
  wait_for_postgres_service
  provision_postgres_runtime_role
  load_identity_postgres_config
}

seed_identity_cleanup_database() {
  local source_dir="$1" project="$2" variant="$3"
  DENSE_MEM_CI_IDENTITY_UPGRADE_TEAM_ID="$(node -e 'process.stdout.write(require("node:crypto").randomUUID())')"
  DENSE_MEM_CI_IDENTITY_UPGRADE_PROFILE_ID="$(node -e 'process.stdout.write(require("node:crypto").randomUUID())')"
  DENSE_MEM_CI_IDENTITY_UPGRADE_API_KEY="dm_upgrade_$(node -e 'process.stdout.write(require("node:crypto").randomBytes(32).toString("base64url"))')"
  export DENSE_MEM_CI_IDENTITY_UPGRADE_TEAM_ID DENSE_MEM_CI_IDENTITY_UPGRADE_PROFILE_ID DENSE_MEM_CI_IDENTITY_UPGRADE_API_KEY

  # Both seeds are needed. The five independent V3 checks use their own
  # databases and run once, alongside the released variant.
  local -a selection=()
  if [[ "$variant" == bridge ]]; then
    selection=(--case postgres/TestIdentityCleanupComposeSeed)
  fi
  local go_image
  go_image="$(env_value DENSE_MEM_CI_GO_TEST_IMAGE 2>/dev/null || printf '%s' golang:1.26.12-bookworm)"
  [[ "$go_image" =~ ^[A-Za-z0-9._/:@-]+$ ]] || fail "invalid identity cleanup Go test image"
  local database_url
  database_url="$(node - "$DENSE_MEM_CI_BOOTSTRAP_POSTGRES_USER" "$DENSE_MEM_CI_BOOTSTRAP_POSTGRES_PASSWORD" "$DENSE_MEM_CI_IDENTITY_POSTGRES_DATABASE" <<'NODE'
const [user, password, database] = process.argv.slice(2);
const url = new URL("postgresql://postgres:5432");
url.username = user;
url.password = password;
url.pathname = `/${database}`;
url.searchParams.set("sslmode", "disable");
process.stdout.write(url.toString());
NODE
)"
  run_go_source_container \
    "$source_dir" "$go_image" "$project" "$DENSE_MEM_CI_RUN_ID" "$DENSE_MEM_CI_RUN_ATTEMPT" \
    "$DENSE_MEM_CI_PHASE" "$DENSE_MEM_CI_SCENARIO" "$DENSE_MEM_CI_IMAGE_DIGEST" "${project}_ci" "" "$ENV_FILE" \
    "$DENSE_MEM_CI_IDENTITY_UPGRADE_API_KEY" "$DENSE_MEM_CI_IDENTITY_UPGRADE_TEAM_ID" "$DENSE_MEM_CI_IDENTITY_UPGRADE_PROFILE_ID" -- \
    "DENSE_MEM_E2E_IDENTITY_SEED_VARIANT=${variant}" \
    "DENSE_MEM_E2E_IDENTITY_TEAM_ID=${DENSE_MEM_CI_IDENTITY_UPGRADE_TEAM_ID}" \
    "DENSE_MEM_E2E_IDENTITY_PROFILE_ID=${DENSE_MEM_CI_IDENTITY_UPGRADE_PROFILE_ID}" \
    "DENSE_MEM_E2E_IDENTITY_API_KEY=${DENSE_MEM_CI_IDENTITY_UPGRADE_API_KEY}" \
    "DENSE_MEM_E2E_POSTGRES_USER=${DENSE_MEM_CI_IDENTITY_POSTGRES_USER}" \
    "DENSE_MEM_E2E_POSTGRES_PASSWORD=${DENSE_MEM_CI_IDENTITY_POSTGRES_PASSWORD}" \
    "DENSE_MEM_E2E_POSTGRES_DB=${DENSE_MEM_CI_IDENTITY_POSTGRES_DATABASE}" \
    "DENSE_MEM_E2E_POSTGRES_HOST=postgres" \
    "DENSE_MEM_E2E_POSTGRES_PORT=5432" \
    "DATABASE_URL=${database_url}" \
    "DENSE_MEM_REQUIRE_POSTGRES_TESTS=1" -- \
    go -C cmd/e2e run . --root /workspace \
      --phase scenario --scenario identity_cleanup "${selection[@]}" \
      --timeout 20m --total-timeout 25m >&2

  local identity_file="${DENSE_MEM_CI_HELPER_DIR}/identity.env"
  printf 'DENSE_MEM_E2E_UPGRADE_TEAM_ID=%s\nDENSE_MEM_E2E_UPGRADE_PROFILE_ID=%s\nDENSE_MEM_E2E_UPGRADE_API_KEY=%s\n' \
    "$DENSE_MEM_CI_IDENTITY_UPGRADE_TEAM_ID" "$DENSE_MEM_CI_IDENTITY_UPGRADE_PROFILE_ID" "$DENSE_MEM_CI_IDENTITY_UPGRADE_API_KEY" > "$identity_file"
  chmod 600 "$identity_file"
}

# Historical diagnostics are assertions about the released converter. Scope
# both the Compose reference and the expected container identity to that leg.
with_v2_checkpoint() {
  local DENSE_MEM_IMAGE=ghcr.io/markhuangai/dense-mem@sha256:4b7f78b3907edba340b86f0e9580049dac0462dafa6f006dbd2cfb5695c7497f
  local DENSE_MEM_CI_CANDIDATE_SOURCE=baeca4fab64388f9bd390ac4114de32bc4f68f51 DENSE_MEM_CI_CANDIDATE_IMAGE_ID
  export DENSE_MEM_IMAGE
  docker image inspect "$DENSE_MEM_IMAGE" >/dev/null 2>&1 || pull_images docker pull "$DENSE_MEM_IMAGE"
  DENSE_MEM_CI_CANDIDATE_IMAGE_ID="$(docker image inspect --format '{{.Id}}' "$DENSE_MEM_IMAGE")"
  [[ $(docker image inspect --format '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$DENSE_MEM_IMAGE") == "$DENSE_MEM_CI_CANDIDATE_SOURCE" ]] ||
    fail "v2.9.9 installer revision mismatch"
  "$@"
  verify_upgrade_image "$DENSE_MEM_CI_CANDIDATE_SOURCE"
  ci_compose rm -sf server >/dev/null
}

# The local and registry-digest routes do not use a preloaded alias. Verify
# the actual container on both legs, including a stopped failure probe.
verify_upgrade_image() {
  local revision="$1" container expected actual
  container="$(ci_compose ps --all --quiet server)"
  expected="$(docker image inspect --format '{{.Id}}' "$DENSE_MEM_IMAGE")"
  actual="$(docker inspect --format '{{.Image}} {{index .Config.Labels "org.opencontainers.image.revision"}}' "$container")"
  [[ "$actual" == "$expected $revision" ]] || fail "upgrade server differs from the selected image and revision"
  printf 'upgrade_image revision=%s image=%s\n' "$revision" "$expected" >&2
}

start_recovered_candidate() {
  local source_dir="$1" database="${2:-$DENSE_MEM_CI_IDENTITY_POSTGRES_DATABASE}"
  local -a options=()
  if [[ -n "${3:-}" ]]; then options=(--file "$3"); fi
  ci_compose "${options[@]}" up -d --wait --wait-timeout 300 server >/dev/null || fail "V3 failed to open the recovered database"
  verify_upgrade_image "$(git -C "$source_dir" rev-parse HEAD)"
  verify_postgres_runtime_migration_state server postgres "$database"
  [[ "$(identity_postgres_scalar "SELECT count(*) FROM v2_compatibility_markers WHERE marker_kind='v3_upgrade' AND status='compatible'" "$database")" == 1 ]] ||
    fail "V3 did not publish the upgrade receipt on the recovered database"
}

verify_postgres_runtime_migration_state() {
  local expected_version=20261230121500
  if [[ "$DENSE_MEM_IMAGE" == ghcr.io/markhuangai/dense-mem@sha256:4b7f78b3907edba340b86f0e9580049dac0462dafa6f006dbd2cfb5695c7497f ]]; then
    expected_version=2026080603
  fi
  local runtime_user runtime_password runtime_database migration_state server_service="${1:-server}" postgres_service="${2:-postgres}"
  runtime_user="$(compose_server_environment_value POSTGRES_USER "$server_service")"
  runtime_password="$(compose_server_environment_value POSTGRES_PASSWORD "$server_service")"
  runtime_database="${3:-$(compose_server_environment_value POSTGRES_DB "$server_service")}"
  migration_state="$(
    ci_compose exec -T \
      -e "PGPASSWORD=$runtime_password" \
      "$postgres_service" psql -X -v ON_ERROR_STOP=1 -At -F '|' \
      -h 127.0.0.1 -U "$runtime_user" -d "$runtime_database" \
      -c "
        SELECT
          EXISTS (SELECT 1 FROM goose_db_version WHERE version_id = $expected_version AND is_applied),
          NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'dense_mem_portal_session_system'),
          NOT EXISTS (
            SELECT 1 FROM pg_proc AS procedure
            JOIN pg_namespace AS namespace ON namespace.oid = procedure.pronamespace
            WHERE namespace.nspname = 'public' AND procedure.proname LIKE 'dense_mem_portal_session_%'
          ),
          table_state.relrowsecurity,
          table_state.relforcerowsecurity,
          pg_get_userbyid(table_state.relowner) = CURRENT_USER,
          policy.polcmd = '*',
          policy.polroles = ARRAY[0::oid],
          pg_get_expr(policy.polqual, policy.polrelid) LIKE '%current_setting%' AND
            pg_get_expr(policy.polqual, policy.polrelid) LIKE '%app.tx_mode%' AND
            pg_get_expr(policy.polqual, policy.polrelid) LIKE '%system%',
          pg_get_expr(policy.polwithcheck, policy.polrelid) LIKE '%current_setting%' AND
            pg_get_expr(policy.polwithcheck, policy.polrelid) LIKE '%app.tx_mode%' AND
            pg_get_expr(policy.polwithcheck, policy.polrelid) LIKE '%system%',
          NOT EXISTS (
            SELECT 1
            FROM pg_class AS relation
            JOIN pg_namespace AS namespace ON namespace.oid = relation.relnamespace
            WHERE namespace.nspname = 'public'
              AND relation.relkind IN ('r', 'p', 'S', 'v', 'm')
              AND pg_get_userbyid(relation.relowner) <> CURRENT_USER
          )
        FROM pg_class AS table_state
        JOIN pg_policy AS policy ON policy.polrelid = table_state.oid
        WHERE table_state.oid = to_regclass('public.user_portal_sessions')
          AND policy.polname = 'user_portal_sessions_system_access'
      "
  )"
  if [[ "$migration_state" != "t|t|t|t|t|t|t|t|t|t|t" ]]; then
    fail "unexpected E2E PostgreSQL migration state: ${migration_state}"
  fi
}

verify_v25_cleanup_catalog() {
  local state
  state="$(identity_postgres_scalar "
    SELECT concat(
      (EXISTS (SELECT 1 FROM goose_db_version WHERE version_id = 2026081602 AND is_applied)
       OR (EXISTS (SELECT 1 FROM v2_compatibility_markers WHERE marker_kind='v3_fresh' AND status='compatible')
           AND NOT EXISTS (SELECT FROM goose_db_version WHERE version_id BETWEEN 1 AND 20261223120001))), '|',
      to_regclass('public.semantic_team_refs') IS NULL, '|',
      to_regclass('public.semantic_profile_refs') IS NULL, '|',
      to_regclass('public.embedding_config') IS NULL, '|',
      (SELECT count(DISTINCT constraint_state.conrelid) = 9 FROM pg_constraint AS constraint_state
       WHERE constraint_state.contype = 'f'
         AND constraint_state.conrelid::regclass::text = ANY(ARRAY[
           'evidence_fragments', 'evidence_lifecycle_operations', 'evidence_quarantines',
           'evidence_security_events', 'evidence_security_signals', 'evidence_source_revisions',
           'evidence_sources', 'knowledge_ingests', 'search_documents'
         ]::text[])
         AND constraint_state.confrelid = 'ownership_aliases'::regclass
         AND constraint_state.convalidated AND constraint_state.confdeltype = 'r'), '|',
      (SELECT count(DISTINCT constraint_state.conrelid) = 1 FROM pg_constraint AS constraint_state
       WHERE constraint_state.contype = 'f'
         AND constraint_state.conrelid::regclass::text = 'search_projection_generations'
         AND constraint_state.confrelid = 'teams'::regclass
         AND constraint_state.convalidated AND constraint_state.confdeltype = 'r'), '|',
      NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname LIKE 'dense_mem_v25_%')
    )
  ")"
  [[ "$state" == "true|true|true|true|true|true|true" || "$state" == "t|t|t|t|t|t|t" ]] ||
    fail "v2.5 cleanup catalog is incomplete: ${state}"
}

verify_identity_cleanup_seed_upgrade() {
  local variant="$1" state
  verify_v25_cleanup_catalog
  state="$(identity_postgres_scalar "
    SELECT concat(
      EXISTS (SELECT 1 FROM goose_db_version WHERE version_id = 2026081001 AND is_applied), '|',
      EXISTS (SELECT 1 FROM goose_db_version WHERE version_id = 2026081501 AND is_applied), '|',
      to_regclass('public.team_profiles') IS NULL, '|',
      to_regclass('public.identity_compatibility_state') IS NULL, '|',
      EXISTS (SELECT 1 FROM credentials WHERE id = '${DENSE_MEM_CI_IDENTITY_UPGRADE_PROFILE_ID}'::uuid AND status = 'active'), '|',
      EXISTS (SELECT 1 FROM ownership_aliases WHERE team_id = '${DENSE_MEM_CI_IDENTITY_UPGRADE_TEAM_ID}'::uuid AND legacy_owner_id = '${DENSE_MEM_CI_IDENTITY_UPGRADE_PROFILE_ID}'::uuid), '|',
      EXISTS (SELECT 1 FROM credentials AS credential JOIN team_memberships AS membership
        ON membership.actor_identity_id = credential.actor_identity_id AND membership.team_id = credential.team_id
        WHERE credential.id = '${DENSE_MEM_CI_IDENTITY_UPGRADE_PROFILE_ID}'::uuid AND membership.team_admin), '|',
      (SELECT count(*) FROM ownership_aliases WHERE team_id = '${DENSE_MEM_CI_IDENTITY_UPGRADE_TEAM_ID}'::uuid) = 2, '|',
      EXISTS (SELECT 1 FROM usage_metric_buckets WHERE key_id = '${DENSE_MEM_CI_IDENTITY_UPGRADE_PROFILE_ID}'::uuid AND route = '/identity-upgrade'), '|',
      EXISTS (SELECT 1 FROM usage_metric_buckets WHERE key_id IN (
        SELECT legacy_owner_id FROM ownership_aliases WHERE team_id = '${DENSE_MEM_CI_IDENTITY_UPGRADE_TEAM_ID}'::uuid
          AND legacy_owner_id <> '${DENSE_MEM_CI_IDENTITY_UPGRADE_PROFILE_ID}'::uuid
      ) AND route = '/identity-upgrade-sso'), '|',
      EXISTS (SELECT 1 FROM user_portal_sessions WHERE key_id = '${DENSE_MEM_CI_IDENTITY_UPGRADE_PROFILE_ID}'::uuid), '|',
      EXISTS (SELECT 1 FROM sso_sessions AS session JOIN team_memberships AS membership ON membership.id = session.membership_id
        WHERE membership.team_id = '${DENSE_MEM_CI_IDENTITY_UPGRADE_TEAM_ID}'::uuid AND membership.sso_provider_id IS NOT NULL)
    )
  ")"
  [[ "$state" == "true|true|true|true|true|true|true|true|true|true|true|true" || "$state" == "t|t|t|t|t|t|t|t|t|t|t|t" ]] ||
    fail "identity cleanup ${variant} upgrade did not retain the expected canonical state: ${state}"

  ci_compose exec -T \
    -e "DENSE_MEM_IDENTITY_UPGRADE_API_KEY=${DENSE_MEM_CI_IDENTITY_UPGRADE_API_KEY}" \
    server sh -ec 'wget -q -O - --header="Authorization: Bearer ${DENSE_MEM_IDENTITY_UPGRADE_API_KEY}" \
      --header="Content-Type: application/json" --header="Accept: application/json, text/event-stream" \
      --post-data='"'"'{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}'"'"' \
      http://127.0.0.1:8080/mcp' |
    node -e 'let input="";process.stdin.on("data",c=>input+=c);process.stdin.on("end",()=>{const trimmed=input.trim();const dataLine=trimmed.split(/\r?\n/).find(line=>line.startsWith("data: "));const payload=dataLine?dataLine.slice(6):trimmed;try{const p=JSON.parse(payload);if(!p.result||p.error)process.exit(1);}catch{process.exit(1);}});'
}

run_identity_cleanup_retirement() {
  ci_compose stop server >/dev/null
  ci_compose run --rm --no-deps server /app/server migration-control-retirement >/dev/null
}

stage_identity_cleanup_retirement_preflight() {
  local run_id
  run_id="$(node -e 'process.stdout.write(require("node:crypto").randomUUID())')"
  ci_compose exec -T \
    -e "PGPASSWORD=${DENSE_MEM_CI_BOOTSTRAP_POSTGRES_PASSWORD}" \
    postgres psql -X -v ON_ERROR_STOP=1 \
    -h 127.0.0.1 \
    -U "$DENSE_MEM_CI_BOOTSTRAP_POSTGRES_USER" \
    -d "$DENSE_MEM_CI_IDENTITY_POSTGRES_DATABASE" \
    -v run_id="$run_id" \
    -v approved_commit="$DENSE_MEM_CI_IMAGE_DIGEST" <<'SQL' >/dev/null
BEGIN;
SELECT set_config('app.tx_mode', 'system', true);
SELECT set_config('app.storage_layout','feature-storage-v1',true);
SELECT set_config('app.topic_layout','topic-storage-v1',true);
SELECT set_config('app.current_team_id', '', true);
SELECT set_config('app.current_profile_id', '', true);

INSERT INTO v2_migration_runs (
  run_id,
  migration_contract_version,
  corpus_version,
  source_kind,
  state,
  preflight_approved,
  backup_reference,
  preflight_checks
) VALUES (
  :'run_id'::uuid,
  'dense-mem.e2e.retirement.v1',
  'dense-mem.e2e.identity-cleanup',
  'neo4j',
  'cut_over',
  true,
  'e2e://identity-cleanup/backup-restore-rehearsal',
  jsonb_build_object(
    'detached_release_deployed', true,
    'current_main_rehearsal', true,
    'backup_restore_rehearsal', true,
    'coordinated_stop', true,
    'catalog_preflight', true
  )
);

WITH gate_fixture(gate_name, evidence_ref, evidence_hash) AS (
  VALUES
    ('detached_release_deployed', 'e2e://identity-cleanup/detached-release', 'sha256:e2e-detached-release'),
    ('current_main_rehearsal', 'e2e://identity-cleanup/current-main', 'sha256:e2e-current-main'),
    ('backup_restore_rehearsal', 'e2e://identity-cleanup/backup-restore', 'sha256:e2e-backup-restore'),
    ('coordinated_stop', 'e2e://identity-cleanup/coordinated-stop', 'sha256:e2e-coordinated-stop'),
    ('catalog_preflight', 'e2e://identity-cleanup/catalog', 'sha256:e2e-catalog')
)
INSERT INTO v2_migration_gate_results (
  run_id, gate_name, outcome, evidence_ref, evidence_hash, message
)
SELECT :'run_id'::uuid, gate_name, 'pass', evidence_ref, evidence_hash,
       'identity cleanup retirement rehearsal passed'
  FROM gate_fixture;

INSERT INTO v2_migration_operator_actions (
  run_id, action, actor, reason, metadata
) VALUES (
  :'run_id'::uuid,
  'retire_migration_control',
  'dense-mem-e2e-maintenance',
  'verified identity cleanup retirement rehearsal',
  jsonb_build_object(
    'approved_commit', :'approved_commit',
    'detached_release_receipt', 'e2e://identity-cleanup/detached-release',
    'current_main_rehearsal', 'e2e://identity-cleanup/current-main',
    'backup_restore_rehearsal', 'e2e://identity-cleanup/backup-restore',
    'coordinated_stop', 'e2e://identity-cleanup/coordinated-stop',
    'node_fence', 'e2e://identity-cleanup/coordinated-stop',
    'catalog_preflight', 'e2e://identity-cleanup/catalog'
  )
);

UPDATE v2_migration_runs
   SET preflight_checks = jsonb_build_object(
     'detached_release_deployed', true,
     'current_main_rehearsal', true,
     'backup_restore_rehearsal', true,
     'coordinated_stop', true,
     'catalog_preflight', true,
     'row_counts', jsonb_build_object(
       'v2_migration_runs', (SELECT count(*) FROM v2_migration_runs),
       'v2_migration_corpus_items', (SELECT count(*) FROM v2_migration_corpus_items),
       'v2_migration_source_maps', (SELECT count(*) FROM v2_migration_source_maps),
       'v2_migration_checkpoints', (SELECT count(*) FROM v2_migration_checkpoints),
       'v2_migration_errors', (SELECT count(*) FROM v2_migration_errors),
       'v2_migration_exclusions', (SELECT count(*) FROM v2_migration_exclusions),
       'v2_migration_gate_results', (SELECT count(*) FROM v2_migration_gate_results),
       'v2_migration_operator_actions', (SELECT count(*) FROM v2_migration_operator_actions)
     )
   ),
       updated_at = now()
 WHERE run_id = :'run_id'::uuid;

COMMIT;
SQL
}

assert_identity_cleanup_bridge_intact() {
  local state
  state="$(identity_postgres_scalar "
    SELECT concat(
      to_regclass('public.team_profiles') IS NOT NULL, '|',
      to_regclass('public.identity_compatibility_state') IS NOT NULL, '|',
      NOT EXISTS (SELECT 1 FROM goose_db_version WHERE version_id = 2026081501 AND is_applied)
    )
  ")"
  [[ "$state" == "true|true|true" || "$state" == "t|t|t" ]] ||
    fail "identity cleanup failure did not leave the bridge intact: ${state}"
}

start_identity_cleanup_server() {
  ci_compose up -d --wait --wait-timeout 300 redis prometheus server >/dev/null
  verify_postgres_runtime_migration_state
  verify_v25_cleanup_catalog
}

start_identity_cleanup_server_expect_failure() {
  local expected_log="$1" server_container="" restart_count=0
  ci_compose up -d --force-recreate redis prometheus server >/dev/null 2>&1 || true
  server_container="$(ci_compose ps -q server)"
  [[ -n "$server_container" ]] || fail "identity cleanup failure probe did not create a server container"
  for _ in $(seq 1 90); do
    restart_count="$(docker inspect --format '{{.RestartCount}}' "$server_container" 2>/dev/null || printf '%s' 0)"
    ((restart_count > 0)) && break
    sleep 1
  done
  ((restart_count > 0)) || fail "identity cleanup failure probe did not restart the server"
  ci_compose logs --no-color server 2>&1 | grep -F -- "$expected_log" >/dev/null ||
    fail "identity cleanup failure probe did not report ${expected_log}"
  ci_compose stop server >/dev/null
  assert_identity_cleanup_bridge_intact
}

hold_identity_cleanup_lock() {
  identity_postgres_scalar \
    "BEGIN; LOCK TABLE team_profiles IN ACCESS SHARE MODE; SELECT pg_sleep(3600); COMMIT;" \
    >/dev/null 2>&1 &
  DENSE_MEM_CI_IDENTITY_LOCK_PID=$!
  for _ in $(seq 1 30); do
    if [[ "$(identity_postgres_scalar "
      SELECT EXISTS (
        SELECT 1 FROM pg_locks
        WHERE relation = 'team_profiles'::regclass AND mode = 'AccessShareLock'
          AND granted AND pid <> pg_backend_pid()
      )
    ")" =~ ^(t|true)$ ]]; then
      return 0
    fi
    sleep 1
  done
  fail "timed out waiting for the identity cleanup lock fixture"
}

cleanup_identity_cleanup_lock() {
  if [[ -z "${DENSE_MEM_CI_IDENTITY_LOCK_PID:-}" ]]; then return; fi
  identity_postgres_scalar \
    "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = current_database() AND query LIKE '%pg_sleep(3600)%' AND pid <> pg_backend_pid();" \
    >/dev/null 2>&1 || true
  kill "$DENSE_MEM_CI_IDENTITY_LOCK_PID" >/dev/null 2>&1 || true
  wait "$DENSE_MEM_CI_IDENTITY_LOCK_PID" >/dev/null 2>&1 || true
  DENSE_MEM_CI_IDENTITY_LOCK_PID=""
}

run_identity_cleanup_startup_matrix() {
  local source_dir="$1" project="$2" initial_state
  load_identity_postgres_config

  reset_identity_cleanup_database
  start_identity_cleanup_server

  reset_identity_cleanup_database
  seed_identity_cleanup_database "$source_dir" "$project" bridge
  initial_state="$(identity_postgres_scalar "SELECT max(version_id) FROM goose_db_version WHERE is_applied")"
  [[ "$initial_state" == 2026081001 ]] || fail "unexpected populated bridge version"
  start_identity_cleanup_server_expect_failure "v3 actor_identities: catalog differs from checkpoint"
  verify_upgrade_image "$(git -C "$source_dir" rev-parse HEAD)"
  [[ "$(identity_postgres_scalar "SELECT max(version_id) FROM goose_db_version WHERE is_applied")" == "$initial_state" ]] ||
    fail "below-floor startup changed Goose history"

  reset_identity_cleanup_database
  seed_identity_cleanup_database "$source_dir" "$project" released
  with_v2_checkpoint start_identity_cleanup_server
  start_recovered_candidate "$source_dir"
  verify_identity_cleanup_seed_upgrade v2.8.0
  stage_identity_cleanup_retirement_preflight
  run_identity_cleanup_retirement
  ci_compose up -d --wait --wait-timeout 300 redis prometheus server >/dev/null
  verify_postgres_runtime_migration_state
  verify_identity_cleanup_seed_upgrade v2.8.0
}

seed_ontology_upgrade_database() {
  local source_dir="$1" project="$2" variant="$3" seed_variable="${4:-DENSE_MEM_E2E_ONTOLOGY_UPGRADE_VARIANT}" go_image database_url
  local interrupted_database="${5:-}"
  go_image="$(env_value DENSE_MEM_CI_GO_TEST_IMAGE 2>/dev/null || printf '%s' golang:1.26.12-bookworm)"
  database_url="$(node - "$DENSE_MEM_CI_IDENTITY_POSTGRES_USER" "$DENSE_MEM_CI_IDENTITY_POSTGRES_PASSWORD" "$DENSE_MEM_CI_IDENTITY_POSTGRES_DATABASE" <<'NODE'
const [user, password, database] = process.argv.slice(2);
const url = new URL("postgresql://postgres:5432");
url.username = user;
url.password = password;
url.pathname = `/${database}`;
url.searchParams.set("sslmode", "disable");
process.stdout.write(url.toString());
NODE
)"
  run_go_source_container \
    "$source_dir" "$go_image" "$project" "$DENSE_MEM_CI_RUN_ID" "$DENSE_MEM_CI_RUN_ATTEMPT" \
    "$DENSE_MEM_CI_PHASE" "$DENSE_MEM_CI_SCENARIO" "$DENSE_MEM_CI_IMAGE_DIGEST" "${project}_ci" "" "$ENV_FILE" \
    "$DENSE_MEM_CI_IDENTITY_POSTGRES_PASSWORD" -- \
    "${seed_variable}=${variant}" "DATABASE_URL=${database_url}" \
    "DENSE_MEM_E2E_ONTOLOGY_INTERRUPTED_DATABASE=${interrupted_database}" \
    "DENSE_MEM_REQUIRE_POSTGRES_TESTS=1" -- \
    go -C cmd/e2e run . --root /workspace --phase scenario --scenario ontology_upgrade \
      --timeout 10m --total-timeout 12m >&2
}

feature_storage_fixture_fingerprints() {
  local revision_table="$1" database="${2:-$DENSE_MEM_CI_IDENTITY_POSTGRES_DATABASE}" table
  for table in evidence_sources evidence_source_revisions evidence_exact_aliases evidence_occurrences evidence_fragments evidence_security_events evidence_security_signals evidence_quarantines evidence_lifecycle_operations evidence_lifecycle_events evidence_conflict_cases evidence_conflict_positions evidence_conflict_events; do
    identity_postgres_scalar "SELECT '${table}:'||md5(COALESCE(jsonb_agg(to_jsonb(row) ORDER BY to_jsonb(row)::text)::text,'[]')) FROM ${table} AS row" "$database" || return
  done
  identity_postgres_scalar "SELECT 'ontology_revisions:'||md5(COALESCE(jsonb_agg(to_jsonb(row) ORDER BY to_jsonb(row)::text)::text,'[]')) FROM ${revision_table} AS row" "$database"
}

collect_feature_storage_logs() {
  local source_dir="$1" outcome="$2" output
  output="$(ci_compose logs --no-color --no-log-prefix server 2>&1)" || fail "feature storage stdout capture failed"
  printf '%s\n' "$output" | node "$source_dir/scripts/verify-feature-storage-logs.mjs" "$outcome" >&2 || fail "feature storage log-only diagnosis failed"
}

verify_public_base_url_cutover_startup() {
  local source_dir="$1" project="$2" fixture_database=mcp_public_url_probe
  local probe_compose="${DENSE_MEM_CI_PRIVATE_DIR}/public-url-probe.yml" rows canonical
  load_identity_postgres_config
  [[ "$fixture_database" != "$DENSE_MEM_CI_IDENTITY_POSTGRES_DATABASE" ]] || fail "public URL probe requires a separate database"
  ontology_backup_command createdb -h 127.0.0.1 -U "$DENSE_MEM_CI_BOOTSTRAP_POSTGRES_USER" \
    --template=template0 --owner=densemem_e2e_database_owner "$fixture_database" || fail "public URL probe database creation failed"
  provision_postgres_runtime_role "$fixture_database"
  DENSE_MEM_CI_IDENTITY_POSTGRES_DATABASE="$fixture_database" seed_ontology_upgrade_database "$source_dir" "$project" v2.8.1 ||
    fail "pre-cutover public URL fixture seed failed"
  rows="$(identity_postgres_scalar "WITH changed AS (
    UPDATE app_config SET value=CASE key
      WHEN 'SSO_PUBLIC_BASE_URL' THEN 'https://employee.public-url-fixture.invalid'
      ELSE 'https://memory.public-url-fixture.invalid' END
    WHERE key IN ('SSO_PUBLIC_BASE_URL','MCP_PUBLIC_BASE_URL') RETURNING key
  ) SELECT count(*) FROM changed" "$fixture_database")" || fail "legacy public URL fixture setup failed"
  [[ "$rows" == "2" ]] || fail "the legacy public URL fixture is missing a setting"

  cat >"$probe_compose" <<YAML
services:
  server:
    restart: "no"
    environment:
      POSTGRES_DSN: ""
      POSTGRES_DB: "$fixture_database"
      LOG_LEVEL: "info"
YAML
  with_v2_checkpoint recover_public_base_url "$source_dir" "$fixture_database" "$probe_compose"
  start_recovered_candidate "$source_dir" "$fixture_database" "$probe_compose"
  canonical="$(identity_postgres_scalar "SELECT value FROM app_config WHERE key='PUBLIC_BASE_URL'" "$fixture_database")" ||
    fail "repaired public URL lookup failed"
  [[ "$canonical" == "https://memory.public-url-fixture.invalid" ]] || fail "public URL recovery changed the prior MCP issuer"
  ci_compose --file "$probe_compose" rm -sf server >/dev/null || fail "recovered public URL probe failed to stop"
  ontology_backup_command dropdb -h 127.0.0.1 -U "$DENSE_MEM_CI_BOOTSTRAP_POSTGRES_USER" "$fixture_database" ||
    fail "public URL probe database cleanup failed"
}

recover_public_base_url() {
  local source_dir="$1" fixture_database="$2" probe_compose="$3" container exit_code
  ci_compose --file "$probe_compose" up -d --no-deps server >/dev/null || fail "public URL conflict probe did not start"
  container="$(ci_compose ps --all --quiet server)" || fail "public URL conflict probe container lookup failed"
  [[ -n "$container" ]] || fail "public URL conflict probe container missing"
  exit_code="$(timeout 300 docker wait "$container")" || fail "public URL conflict probe did not exit within five minutes"
  [[ "$exit_code" == "1" ]] || fail "public URL conflict probe did not stop with a startup failure"
  ci_compose logs --no-color --no-log-prefix server 2>&1 | node "$source_dir/scripts/verify-public-url-cutover-logs.mjs" >&2 ||
    fail "public URL conflict log-only diagnosis failed"

  identity_postgres_scalar "UPDATE app_config SET value=(SELECT value FROM app_config WHERE key='MCP_PUBLIC_BASE_URL')
    WHERE key='SSO_PUBLIC_BASE_URL'" "$fixture_database" >/dev/null || fail "legacy public URL fixture repair failed"
  ci_compose --file "$probe_compose" up -d --wait --wait-timeout 300 redis prometheus server >/dev/null ||
    fail "public URL recovery failed to start the server"
  verify_postgres_runtime_migration_state server postgres "$fixture_database"
}

run_feature_storage_startup_matrix() {
  local source_dir="$1" project="$2" before state
  reset_identity_cleanup_database
  seed_ontology_upgrade_database "$source_dir" "$project" interrupted DENSE_MEM_E2E_FEATURE_STORAGE_VARIANT || fail "feature storage fixture seed failed"
  start_ontology_upgrade_helpers "$source_dir" "$project"
  before="$(feature_storage_fixture_fingerprints ontology_record_revisions)" || fail "feature storage preservation snapshot failed"
  with_v2_checkpoint recover_feature_storage "$source_dir" "$before"
  start_recovered_candidate "$source_dir"
  [[ "$(feature_storage_fixture_fingerprints topic_revision_records)" == "$before" ]] || fail "feature storage resumed conversion changed original data"
  state="$(identity_postgres_scalar "SELECT concat(
    (SELECT count(*) FROM topic_revision_payloads),'|',
    EXISTS(SELECT 1 FROM data_migration_runs run JOIN v2_compatibility_markers marker ON marker.marker_kind='feature_storage' AND marker.version='feature-storage-v1' AND marker.status='compatible' WHERE run.migration_version=20261113010001 AND run.phase='complete' AND marker.metadata->>'source_fingerprint'=run.source_fingerprint))")"
  [[ "$state" == '210|true' || "$state" == '210|t' ]] || fail "feature storage recovery receipt is incomplete: ${state}"
  printf '%s\n' '{"scenario":"ontology_upgrade","feature_storage_failed_batch_rolled_back":true,"feature_storage_resumed":true,"feature_storage_evidence_preserved":true}' >&2
}

recover_feature_storage() {
  local source_dir="$1" before="$2" state observed=0
  ci_compose up -d redis prometheus server >/dev/null || fail "feature storage failure probe failed to start"
  for _ in $(seq 1 90); do
    if ci_compose logs --no-color --no-log-prefix server 2>&1 | grep -F 'feature_storage_migration_failed' >/dev/null; then observed=1; break; fi
    sleep 1
  done
  ci_compose stop server >/dev/null || fail "feature storage failure probe failed to stop"
  collect_feature_storage_logs "$source_dir" failed
  ((observed == 1)) || fail "feature storage startup did not report its required failure"
  state="$(identity_postgres_scalar "SELECT concat(
    (SELECT count(*) FROM ontology_topic_revision_payloads),'|',
    (SELECT row_count FROM data_migration_checkpoints WHERE migration_version=20261113010001 AND phase='copy' AND work_unit='ontology_record_revisions'),'|',
    NOT EXISTS(SELECT 1 FROM v2_compatibility_markers WHERE marker_kind='feature_storage'),'|',
    NOT EXISTS(SELECT 1 FROM goose_db_version WHERE version_id=20261113010001 AND is_applied))")"
  [[ "$state" == '100|100|true|true' || "$state" == '100|100|t|t' ]] || fail "feature storage failed batch did not retain only committed progress: ${state}"
  [[ "$(feature_storage_fixture_fingerprints ontology_record_revisions)" == "$before" ]] || fail "feature storage failed conversion changed original data"
  # This writer has the current layout, but a partial copy is still fenced.
  # An unexpected success raises inside the same transaction to undo the probe.
  identity_postgres_scalar "DO \$probe\$
    BEGIN
      INSERT INTO operation_logs(severity,severity_rank,message,source,attrs)
        VALUES('INFO',20,'writer fixture','test','{}');
      RAISE EXCEPTION 'write succeeded during interrupted feature copy';
    EXCEPTION WHEN SQLSTATE '55000' THEN
      IF SQLERRM <> 'feature_storage_blocked: incompatible writer or incomplete migration' THEN RAISE; END IF;
    END \$probe\$;" >/dev/null || fail "interrupted feature copy did not reject the system writer"
  identity_postgres_scalar 'DROP TRIGGER feature_storage_fixture_failure ON ontology_topic_revision_payloads; DROP FUNCTION feature_storage_fixture_failure()' >/dev/null || fail "feature storage fixture failure removal failed"
  if ! ci_compose up -d --force-recreate --wait --wait-timeout 300 redis prometheus server >/dev/null; then
    collect_feature_storage_logs "$source_dir" resumed
    fail "feature storage recovery failed to become healthy"
  fi
  collect_feature_storage_logs "$source_dir" resumed
  verify_postgres_runtime_migration_state
}

start_ontology_upgrade_helpers() {
  local source_dir="$1" project="$2" observed=0
  ci_compose --profile verifier up -d redis prometheus synchronous-write-provider >/dev/null || fail "ontology upgrade helpers failed to start"
  start_stack_helpers "$project" "$source_dir" verifier ontology_upgrade
  for _ in $(seq 1 30); do
    if ci_compose exec -T synchronous-write-provider node -e 'fetch("http://127.0.0.1:8787/health",{signal:AbortSignal.timeout(5000)}).then(r=>{if(!r.ok)process.exit(1)}).catch(()=>process.exit(1))' >/dev/null 2>&1; then
      observed=1
      break
    fi
    sleep 1
  done
  ((observed == 1)) || fail "ontology upgrade provider was not ready before startup reconciliation"
}

ontology_backup_command() {
  ci_compose exec -T -e "PGPASSWORD=${DENSE_MEM_CI_BOOTSTRAP_POSTGRES_PASSWORD}" postgres "$@"
}

restore_pre_cutover_backup() {
  local source_dir="$1" archive="$2" before="$3" restored_database="topic_cutover_restore" schema
  local restore_list="${archive}.restore-list"
  ontology_backup_command createdb -h 127.0.0.1 -U "$DENSE_MEM_CI_BOOTSTRAP_POSTGRES_USER" \
    --owner=densemem_e2e_database_owner "$restored_database" || fail "isolated pre-cutover restore database creation failed"
  ontology_backup_command pg_restore --list "$archive" |
    node --input-type=module -e '
      import { readFileSync } from "node:fs";
      import { pathToFileURL } from "node:url";
      const { remainingSeedRestoreEntries } = await import(pathToFileURL(process.argv[1]));
      process.stdout.write(remainingSeedRestoreEntries(readFileSync(0, "utf8")));
    ' "$source_dir/.github/scripts/evaluation-seeds.mjs" |
    ontology_backup_command sh -ec 'umask 077; cat > "$1"' sh "$restore_list" || fail "pre-cutover restore list preparation failed"
  local -a restore=(pg_restore -h 127.0.0.1 -U "$DENSE_MEM_CI_BOOTSTRAP_POSTGRES_USER" --exit-on-error --single-transaction -d "$restored_database")
  ontology_backup_command "${restore[@]}" --section=pre-data "$archive" || fail "pre-cutover schema restore failed"
  # Legacy scope checks resolve the shared memory space while copying dependent rows.
  ontology_backup_command "${restore[@]}" --data-only --schema=public --table=memory_spaces "$archive" || fail "pre-cutover memory space restore failed"
  ontology_backup_command "${restore[@]}" --section=data --section=post-data --use-list="$restore_list" "$archive" || fail "pre-cutover data restore failed"
  schema="$(identity_postgres_scalar "SELECT to_regclass('public.ontology_record_heads') IS NOT NULL
    AND to_regclass('public.topic_record_heads') IS NULL AND EXISTS(SELECT 1 FROM ontology_publications WHERE operation_key='feature-storage-progress')
    AND NOT EXISTS(SELECT 1 FROM v2_compatibility_markers WHERE marker_kind='topic_storage')" "$restored_database")"
  [[ "$schema" == "t" ]] || fail "restored database has the wrong physical layout or missing operation"
  [[ "$(feature_storage_fixture_fingerprints ontology_revision_records "$restored_database")" == "$before" ]] || fail "pre-cutover backup did not reproduce source history"
}

run_ontology_upgrade_startup_matrix() {
  local source_dir="$1" project="$2" before archive state control_token
  local interrupted_database=topic_upgrade_interrupted
  reset_identity_cleanup_database
  seed_ontology_upgrade_database "$source_dir" "$project" v2.8.1 || fail "v2.8.1 fixture seed failed"
  before="$(feature_storage_fixture_fingerprints ontology_revision_records)" || fail "v2.8.1 source snapshot failed"
  archive="$(ontology_backup_command mktemp /tmp/topic-precutover.XXXXXXXX)" || fail "pre-cutover archive allocation failed"
  ontology_backup_command pg_dump -h 127.0.0.1 -U "$DENSE_MEM_CI_BOOTSTRAP_POSTGRES_USER" \
    --format=custom --file="$archive" "$DENSE_MEM_CI_IDENTITY_POSTGRES_DATABASE" || fail "pre-cutover backup failed"
  restore_pre_cutover_backup "$source_dir" "$archive" "$before"
  start_ontology_upgrade_helpers "$source_dir" "$project"
  with_v2_checkpoint start_topic_checkpoint
  start_recovered_candidate "$source_dir"
  [[ "$(feature_storage_fixture_fingerprints topic_revision_records)" == "$before" ]] ||
    fail "v2.8.1 upgrade changed Evidence or Topic history"

  reset_identity_cleanup_database
  # Compile the driver once for both independently seeded databases.
  ontology_backup_command createdb -h 127.0.0.1 -U "$DENSE_MEM_CI_BOOTSTRAP_POSTGRES_USER" \
    --owner=densemem_e2e_database_owner "$interrupted_database" || fail "interrupted fixture database creation failed"
  provision_postgres_runtime_role "$interrupted_database"
  seed_ontology_upgrade_database "$source_dir" "$project" v2.9.0-interrupted-maintenance DENSE_MEM_E2E_ONTOLOGY_UPGRADE_VARIANT "$interrupted_database" ||
    fail "v2.9.0 interrupted maintenance and interrupted relational fixture seed failed"
  before="$(feature_storage_fixture_fingerprints topic_revision_records)" || fail "v2.9.0 interrupted maintenance source snapshot failed"
  start_ontology_upgrade_helpers "$source_dir" "$project"
  with_v2_checkpoint start_topic_checkpoint "$source_dir"
  start_recovered_candidate "$source_dir"
  [[ "$(feature_storage_fixture_fingerprints topic_revision_records)" == "$before" ]] ||
    fail "v2.9.0 interrupted maintenance upgrade changed Evidence or Topic history"
  control_token="$(env_value CONTROL_PORTAL_TOKEN)" || fail "control credential unavailable for Topic usage verification"
  ci_compose exec -T -e "DENSE_MEM_CI_CONTROL_TOKEN=$control_token" synchronous-write-provider \
    node --input-type=module - <<'NODE' >&2 || fail "v2.9.0 interrupted maintenance upgrade did not expose terminal unavailable usage"
const response = await fetch('http://server:8090/control/api/topic-maintenance/status', {
  headers: { Authorization: `Bearer ${process.env.DENSE_MEM_CI_CONTROL_TOKEN}` },
  signal: AbortSignal.timeout(5000),
});
if (!response.ok) throw new Error(`Topic maintenance status returned HTTP ${response.status}`);
const { data } = await response.json();
const { unreconciled_attempts, unavailable_usage_attempts } = data.usage;
if (unreconciled_attempts !== 0 || unavailable_usage_attempts !== 3) {
  throw new Error('Topic usage did not retain the three interrupted attempts as unavailable');
}
const { attempts, reported_input_tokens, reported_output_tokens, reported_total_tokens } = data.usage;
if (data.active_work !== 0 || attempts !== 4 || reported_input_tokens !== 11 ||
    reported_output_tokens !== 7 || reported_total_tokens !== 18) {
  throw new Error('Topic recovery left active work or changed the completed attempt and its reported usage');
}
const failures = await fetch('http://server:8090/control/api/topic-maintenance/work?stage=assignment&state=failed', {
  headers: { Authorization: `Bearer ${process.env.DENSE_MEM_CI_CONTROL_TOKEN}` }, signal: AbortSignal.timeout(5000),
});
const {data: page} = await failures.json();
if (!failures.ok || page.items.length !== 1 || !page.items[0].run_id || page.items[0].next_at || page.items[0].attempts !== undefined || !page.items[0].remedy) {
  throw new Error('Expected one linked historical assignment failure without automatic retries');
}
process.stdout.write(JSON.stringify({ scenario: 'ontology_upgrade', unreconciled_attempts, unavailable_usage_attempts }) + '\n');
NODE

  ci_compose stop server >/dev/null || fail "v2.9.0 interrupted maintenance upgrade server failed to stop"
  ontology_backup_command psql -X -v ON_ERROR_STOP=1 -h 127.0.0.1 -U "$DENSE_MEM_CI_BOOTSTRAP_POSTGRES_USER" \
    -d template1 -v runtime_database="$DENSE_MEM_CI_IDENTITY_POSTGRES_DATABASE" \
    -v interrupted_database="$interrupted_database" >/dev/null <<'SQL' || fail "interrupted relational fixture switch failed"
BEGIN;
ALTER DATABASE :"runtime_database" RENAME TO topic_upgrade_completed;
ALTER DATABASE :"interrupted_database" RENAME TO :"runtime_database";
COMMIT;
SQL
  before="$(feature_storage_fixture_fingerprints topic_revision_records)" || fail "current-layout source snapshot failed"
  with_v2_checkpoint recover_relational_topics "$source_dir" "$before"
  start_recovered_candidate "$source_dir"
  [[ "$(feature_storage_fixture_fingerprints topic_revision_records)" == "$before" ]] ||
    fail "relational recovery changed Evidence or Topic history"
  state="$(identity_postgres_scalar "SELECT concat(
    (SELECT count(*) FROM topics),'|',
    EXISTS(SELECT 1 FROM data_migration_runs WHERE migration_version=20261125010001 AND phase='complete'),'|',
    NOT EXISTS(SELECT 1 FROM pg_trigger WHERE tgname IN ('offline_upgrade_fence','feature_storage_write_gate')))")"
  [[ "$state" == "210|true|true" || "$state" == "210|t|t" ]] || fail "relational cutover receipt is incomplete"
  reset_identity_cleanup_database
  seed_ontology_upgrade_database "$source_dir" "$project" holds || fail "interrupted placement fixture failed"
  start_ontology_upgrade_helpers "$source_dir" "$project"
  with_v2_checkpoint start_topic_checkpoint
  start_recovered_candidate "$source_dir"
  printf '%s\n' '{"scenario":"ontology_upgrade","v2_8_1":true,"v2_9_0_interrupted_maintenance":true,"pre_cutover_restore_read":true,"relational_copy_resumed":true,"history_preserved":true}' >&2
}

start_topic_checkpoint() {
  local source_dir="${1:-}" log_output
  ci_compose --profile verifier up -d --wait --wait-timeout 300 >/dev/null || fail "released Topic upgrade failed"
  verify_postgres_runtime_migration_state
  if [[ -n "$source_dir" ]]; then
    log_output="$(ci_compose logs --no-color --no-log-prefix server 2>&1)" || fail "interrupted maintenance stdout capture failed"
    printf '%s\n' "$log_output" | node "$source_dir/scripts/verify-feature-storage-logs.mjs" topic-upgrade-cleanup >&2 ||
      fail "interrupted maintenance cleanup log diagnosis failed"
  fi
}

recover_relational_topics() {
  local source_dir="$1" before="$2" observed=0 log_output state
  ci_compose up -d --force-recreate server >/dev/null || fail "interrupted relational probe failed to start"
  for _ in $(seq 1 90); do
    if ci_compose logs --no-color --no-log-prefix server 2>&1 | grep -F 'relational_topic_migration_failed' >/dev/null; then
      observed=1
      break
    fi
    sleep 1
  done
  ci_compose stop server >/dev/null || fail "interrupted relational probe failed to stop"
  ((observed == 1)) || fail "interrupted relational migration did not produce a failure receipt"
  log_output="$(ci_compose logs --no-color --no-log-prefix server 2>&1)" || fail "interrupted relational stdout capture failed"
  printf '%s\n' "$log_output" | node "$source_dir/scripts/verify-feature-storage-logs.mjs" relational-failed >&2 ||
    fail "interrupted relational log-only diagnosis failed"
  state="$(identity_postgres_scalar "SET app.tx_mode='migration'; SELECT concat(
    (SELECT count(*) FROM topics),'|',
    (SELECT row_count FROM data_migration_checkpoints WHERE migration_version=20261125010001 AND phase='copy'),'|',
    NOT EXISTS(SELECT 1 FROM goose_db_version WHERE version_id=20261125010001 AND is_applied))" | tail -n1)"
  [[ "$state" == "100|100|true" || "$state" == "100|100|t" ]] || fail "interrupted relational copy moved beyond its committed checkpoint"
  [[ "$(feature_storage_fixture_fingerprints topic_revision_records)" == "$before" ]] || fail "interrupted relational copy changed source history"
  if identity_postgres_scalar "UPDATE teams SET updated_at=updated_at" >/dev/null 2>&1; then
    fail "offline upgrade fence allowed a write"
  fi
  identity_postgres_scalar "DROP TRIGGER relational_topic_fixture_failure ON topics; DROP FUNCTION relational_topic_fixture_failure()" >/dev/null ||
    fail "interrupted relational fixture cleanup failed"
  ci_compose --profile verifier up -d --force-recreate --wait --wait-timeout 300 server >/dev/null || fail "relational recovery failed"
  log_output="$(ci_compose logs --no-color --no-log-prefix server 2>&1)" || fail "resumed relational stdout capture failed"
  printf '%s\n' "$log_output" | node "$source_dir/scripts/verify-feature-storage-logs.mjs" relational-resumed >&2 ||
    fail "resumed relational log-only diagnosis failed"
  verify_postgres_runtime_migration_state
}
