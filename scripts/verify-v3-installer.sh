#!/usr/bin/env bash
# Offline upgrade rehearsal. Every service is disposable on a new internal
# network. Never accept a caller's database, provider or control credentials.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
source scripts/postgres-v2-archive.sh
mode=${1:-}
case "$mode" in
  archive) [[ $# == 1 ]] ;;
  candidate) [[ $# == 2 ]]; base=$(git rev-parse --verify "$2^{commit}") ;;
  *) echo "usage: $0 archive | candidate <base>" >&2; exit 2 ;;
esac
umask 077
work=$(mktemp -d)
project="installer-$(basename "$work" | tr -cd 'a-zA-Z0-9' | tr '[:upper:]' '[:lower:]')"
pg="$project-pg"
neo="$project-neo"
provider="$project-provider"
server="$project-server"
label="io.dense-mem.rehearsal=$project"
cleanup() {
  local status=$?
  trap - EXIT
  for id in $(docker ps -aq --filter "label=$label"); do docker rm -fv "$id" >/dev/null || status=1; done
  if docker network ls -q --filter "label=$label" | grep -q .; then docker network rm "$project" >/dev/null || status=1; fi
  for tag in "$project-base" "$project-integrity" "$project-oauth" "$project-recall" "$project-audit" "$project-deletion" "$project-legacy-writer" "$project-candidate"; do
    if docker image inspect "$tag" >/dev/null 2>&1; then docker image rm "$tag" >/dev/null || status=1; fi
  done
  rm -rf -- "$work"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 1' INT TERM
fail() { echo "$*" >&2; exit 1; }
declare -A image
while read -r tag revision digest count; do
  if [[ $mode == archive && ( $count == 2 || $tag == v2.9.10-rc.18 ) ]]; then continue; fi
  ref="ghcr.io/markhuangai/dense-mem@sha256:$digest"
  image[$tag]=$ref
  git cat-file -e "$revision^{commit}" || git fetch --no-tags origin "$revision"
  [[ $(git rev-parse "$revision^{commit}") == "$revision" ]]
  docker image inspect "$ref" >/dev/null 2>&1 || docker pull --platform linux/amd64 "$ref" ||
    fail "$tag image $ref unavailable, preload the pinned linux/amd64 image before rehearsal"
  observed=$(docker image inspect --format '{{.Architecture}} {{index .Config.Labels "org.opencontainers.image.revision"}}' "$ref")
  [[ $observed == "amd64 $revision" ]] ||
    fail "$tag image check failed, expected amd64 $revision, got $observed, restore $ref before rehearsal"
  mkdir "$work/$tag"
  git archive "$revision" migrations/postgres internal/storage/postgres README.md | tar -x -C "$work/$tag"
  postgres_inventory "$work/$tag" >"$work/source"
  [[ $(wc -l <"$work/source") == "$count" ]]
  docker run --rm --network none --label "$label" --entrypoint sh "$ref" -ec \
    'cd /app; find migrations/postgres -name "*.sql" -type f -exec sha256sum {} + | LC_ALL=C sort' >"$work/image"
  diff -u "$work/source" "$work/image"
  echo "$tag $revision $ref $count SQL files verified, inventory $(sha256sum <"$work/source" | cut -d' ' -f1)"
  if [[ $count == 2 || $tag == v2.9.10-rc.18 ]]; then
    manifest="$work/$tag/migrations/postgres/v3.sha256"
    expected=ebbea330da9c50908480bde6055ea8b6ed49d538042c0569f5100f73b4518c30
    if [[ $tag == v2.9.10-rc.18 ]]; then
      expected=578432ab23b796e06ca83612451c40508972f14a54d0b828f3ddee58470bd745
      head -n "$count" migrations/postgres/v3.sha256 | cmp "$manifest" -
    fi
    [[ $(sha256sum <"$manifest" | cut -d' ' -f1) == "$expected" ]]
    docker run --rm --network none --label "$label" --entrypoint sh "$ref" -ec \
      'cd /app/migrations/postgres; sha256sum -c v3.sha256 >&2; cat v3.sha256' | cmp "$manifest" -
    continue
  elif [[ $tag == v2.1.2 ]]; then
    recovery=docs/v2/migration-2026071909-v2-migration-control-plane.md
    git archive "$revision" internal/service/migrationexecutor "$recovery" | tar -x -C "$work/$tag"
    ( cd "$work/$tag"
      grep -q 'func (s \*service) RunOnce(' internal/service/migrationexecutor/service.go
      test -s internal/service/migrationexecutor/service_test.go
      grep -q '^## Rollback Boundary' "$recovery"
    )
  elif [[ $tag == v2.8.0 ]]; then
    recovery=adr/0017-evidence-only-memory-without-factual-relationships.md
    git archive "$revision" cmd/internal/migrationapp internal/privacy/postgres "$recovery" | tar -x -C "$work/$tag"
    ( cd "$work/$tag"
      test -s cmd/internal/migrationapp/evidence_only.go
      test -s cmd/internal/migrationapp/progress_integration_test.go
      test -s cmd/internal/migrationapp/private_memory_integration_test.go
      grep -q 'verified pre-cutover backup' "$recovery"
      for step in operationLogInvocationIndexMigrationUp TransactionDisabled evidenceOnlyMigrationSQLName RunDown Status; do
        grep -q "$step" internal/storage/postgres/migrator.go
      done
    )
  else
    if [[ $tag == v2.9.9 ]]; then
      verify_v2_inventory "$work/source"
      checkpoint=$revision
      cp "$work/source" "$work/v2"
    fi
    git archive "$revision" adr/architecture.md cmd/internal/migrationapp internal/privacy/postgres | tar -x -C "$work/$tag"
    ( cd "$work/$tag"
      sha256sum -c --quiet "$work/v2"
      test -s cmd/internal/migrationapp/topic_upgrade_integration_test.go
      test -s internal/privacy/postgres/private_memory_migration_integration_test.go
      grep -q 'verified backup' adr/architecture.md
      for step in publicBaseURLCutover operationLogPartition operationLogCorrelationIndex operationLogInvocationIndex \
        operationLogProjection topicHybridBackfill topicMaintenanceIndexes relationalTopicData topicStorageData \
        evidenceOnlyMigrationSQLName featureStorageDataSQLName featureStorageCutoverSQLName; do
        grep -q "$step" internal/storage/postgres/migrator.go
      done
      for op in TransactionDisabled RunTx RunDown Status; do grep -q "$op" internal/storage/postgres/migrator.go; done
    )
  fi
  echo "$tag migration code, tests and recovery guide verified"
done <<PINS
v2.9.10-rc.6 78aa0d22313a9e1f1a611c68c77a2409ac062356 9df259ae814918b97186da109be7f3588310608415d5e3eb6ce4df6e1b5360f7 2
v2.9.10-rc.7 09002fa68fc4a7c648eb67be1379dafdcee9fe57 fda05cb358edb451d7b8d72bfda4c6e6ef9387c330bba05932196460b57bd293 2
v2.9.10-rc.8 086ea742c4ee7810ab11ae46f06fbc7fe8175942 3bda2c884d3a956544ae4b34c931db33b2f42bba2a8066243258d05156d0b639 2
v2.9.10-rc.18 dc63b6c8bc083138ccd05b9f704c5d9d0af236ff 85a85cbd972b2fa46191ebbe80458f8d9fef52b6cf8e1027db4e34d7bb7f742d 8
v2.1.2 9c155642b31fd6ceaeb6a8c83172b93bfcbdbac4 e209c2d1781501f3141711c01c2bdf1b59f22e43cc3b1f2f67cc1e2a3e41031f 46
v2.8.0 cf3b1f73cfc1db0d2733f63727d9a1da7284072f 7ece62ca19b44eebe888ad6a2505238ac03df1e2a55871c133e8fba73effeabf 142
v2.9.9 $V2_REVISION 4b7f78b3907edba340b86f0e9580049dac0462dafa6f006dbd2cfb5695c7497f 174
v2.9.10-rc.2 9a9d1b3e8d2a8dd669a055919240dd6c4e652e0a 3ea6b7cdca45d8255b50d145e35d8597eac54c0a1c877b7c25fd6e57e812deac 174
PINS
diff -u "$work/v2" "$work/source"
if [[ $mode == candidate ]]; then
  mkdir "$work/base" "$work/current"
  git archive "$base" | tar -xp -C "$work/base"
  git ls-files -z --cached --others --exclude-standard |
    while IFS= read -r -d '' path; do
      if [[ -e $path || -L $path ]]; then printf '%s\0' "$path"; fi
    done | tar -c --null -T - | tar -xp -C "$work/current"
  build_image() {
    local name=$1 root=$2 dockerfile=$3 tag="$project-$1"
    docker build --platform linux/amd64 --provenance=false --build-arg IMAGE_VERSION=installer-rehearsal \
      --label "$label" -t "$tag" -f "$root/$dockerfile" "$root"
    image[$name]=$tag
    docker image inspect --format "$name {{.Id}} {{.Size}} bytes {{.Architecture}}" "$tag"
    docker run --label "$label" --network none --rm --entrypoint sh "$tag" -ec \
      'cd /app; find . -type f -exec stat -c "%s %n" {} +' |
      awk -F'[ /]' '{bytes[$3]+=$1;total+=$1} END{for (c in bytes)print c,bytes[c];print "total",total}' | LC_ALL=C sort
    if [[ $name == candidate ]]; then
      docker save -o "$work/layers.tar" "$tag"
      python3 scripts/verify-installer-layers.py "$work/layers.tar"
      docker run --label "$label" --network none --rm --entrypoint sh "$tag" -ec \
        'cd /app/migrations/postgres; sha256sum -c v3.sha256; test "$(find . -type f | wc -l)" -eq "$(($(wc -l <v3.sha256)+1))"'
    fi
  }
  build_image base "$work/base" Dockerfile
  # Rehearse exact historical prefixes even after main includes
  # local deletion. Never assume the comparison image is older.
  manifest=migrations/postgres/v3.sha256
  historical_image() {
    local name=$1 revision=$2 digest=$3
    if [[ $(sha256sum <"$work/base/$manifest" | cut -d' ' -f1) == "$digest" ]]; then
      image[$name]=${image[base]}
      return
    fi
    git cat-file -e "$revision^{commit}" || git fetch --no-tags origin "$revision"
    mkdir "$work/$name"
    git archive "$revision" | tar -xp -C "$work/$name"
    [[ $(sha256sum <"$work/$name/$manifest" | cut -d' ' -f1) == "$digest" ]]
    build_image "$name" "$work/$name" Dockerfile
  }
  historical_image integrity 5e89163f54f8c92b6a8f412152d32c0844578624 f5ffb32bd1db71f44ef9220b7c4b49db323f356e323bce8265d1caf4c48855d5
  historical_image oauth 3b8674e1eb63000e67f4b55ebee00800e862334b eee14519b36ee4c625f2adc60598278c5833dc50df855354f2103a248a15856f
  historical_image recall 5aaa35e948cc19701cbd6a48f3f0b4b45d88d75c dc64302e2fc9d81fd0ef08187f838ea6b025ffb3bb12a53d60babee51f169751
  historical_image audit c1a0c8f045ce59698af4ee7ff96f25f0d2f0578d 842be8ac0a05b4cefbe7c6210d86b13f8b295bde7f518def4849d4f51bd7789c
  historical_image deletion a1ed7cf3af31482560162b97191d924e75481da1 9db1036dd8450cd8b78147a575b907827ab52659dc5a72cabb711a944a226a00
  if [[ ${image[base]} != "${image[deletion]}" && ${image[base]} != "${image[audit]}" && ${image[base]} != "${image[recall]}" && ${image[base]} != "${image[integrity]}" && ${image[base]} != "${image[oauth]}" ]]; then
    cmp -s "$work/base/$manifest" "$work/v2.9.10-rc.18/$manifest" ||
      [[ $(sha256sum <"$work/base/$manifest" | cut -d' ' -f1) == 5cba859c36fdf66589f3ca59895f2603385b46d3183d1f6091cd4f7cdb96b953 ]] ||
      cmp "$work/base/$manifest" "$work/current/$manifest" || fail "unsupported comparison base manifest"
  fi
  # Compile the historical handler and storage writer from the same immutable revision.
  mkdir "$work/prior-writer"
  git archive a1ed7cf3af31482560162b97191d924e75481da1 | tar -xp -C "$work/prior-writer"
  cp scripts/installer-legacy-key-test.go.txt "$work/prior-writer/internal/http/legacy_rehearsal_test.go"
  cat >> "$work/prior-writer/Dockerfile" <<'DOCKER'
FROM builder-base AS legacy-writer
RUN --mount=type=cache,target=/go/pkg/mod,sharing=locked go test -c -o /writer ./internal/http
ENTRYPOINT ["/writer","-test.run=^TestLegacyKeyWriter$"]
DOCKER
  docker build --platform linux/amd64 --target legacy-writer --label "$label" -t "$project-legacy-writer" "$work/prior-writer"
  build_image candidate "$work/current" Dockerfile
fi
# Only the outbound model transport is synthetic. Exercise the real legacy
# reader, control API, migration supervisor, ledger and readiness gates.
docker network create --internal --label "$label" "$project" >/dev/null
start() {
  local name=$1 alias=$2
  shift 2
  docker run --platform linux/amd64 -d --network "$project" --label "$label" --name "$name" --network-alias "$alias" "$@" >/dev/null
}
wait_for() {
  local what=$1
  shift
  for ((i=0; i<180; i++)); do
    if "$@" >/dev/null 2>&1; then return; fi
    if [[ $what == server && $(docker inspect -f '{{.State.Running}}' "$server") != true ]]; then break; fi
    sleep 1
  done
  if [[ $what == server ]]; then
    # Only report bounded installer diagnostics. Older images may echo inputs.
    docker logs "$server" 2>&1 | grep -Eo '"(stage|transaction_outcome|migration_version)":("[a-z_]+"|[0-9]+)' | tail -9 >&2 || true
  fi
  fail "unavailable $what during $mode"
}
sql() { docker exec -i "$pg" psql -X -qAt -v ON_ERROR_STOP=1 -U postgres -d "$@"; }
create_db() {
  sql postgres -c "CREATE DATABASE $1"
  sql postgres -c "GRANT CREATE ON DATABASE $1 TO installer"
  sql "$1" -c 'CREATE EXTENSION pgcrypto; CREATE EXTENSION vector; GRANT USAGE, CREATE ON SCHEMA public TO installer'
}
backup() { docker exec "$pg" pg_dump -U postgres -d "$1" --format=custom -f "/tmp/$2.dump"; }
restore() {
  sql postgres -c "CREATE DATABASE $2"
  sql postgres -c "GRANT CREATE ON DATABASE $2 TO installer"
  docker exec "$pg" pg_restore -U postgres --exit-on-error --single-transaction -d "$2" "/tmp/$1.dump"
}
launch() {
  local binary=$1 db=$2
  shift 2
  start "$server" server -e POSTGRES_HOST=postgres -e POSTGRES_USER=installer -e POSTGRES_DB="$db" \
    -e POSTGRES_PASSWORD="$fixture" -e POSTGRES_SSLMODE=disable -e AI_API_URL=http://provider:7070/v1 \
    -e AI_API_KEY="$fixture" -e AI_API_EMBEDDING_MODEL=text-embedding-3-small -e AI_API_EMBEDDING_DIMENSIONS=1536 \
    -e AI_VERIFIER_MODEL=fixture -e AI_VERIFIER_API_URL=http://provider:7070/v1 -e AI_VERIFIER_API_KEY="$fixture" \
    -e CONTROL_PORTAL_TOKEN="$fixture" -e TELEMETRY_ENABLED=false "$@" "$binary"
}
stop_server() { docker stop -t 30 "$server" >/dev/null; docker rm -v "$server" >/dev/null; }
ready() { docker exec "$server" wget -qO- http://127.0.0.1:8080/ready; }
upgrade() {
  echo "start $1 on $2"
  launch "${image[$1]:-$1}" "$2"
  wait_for server ready
  stop_server
  sql "$2" -c 'SELECT count(*),max(version_id) FROM goose_db_version WHERE is_applied'
}
fixture=$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')
start "$pg" postgres -e POSTGRES_PASSWORD="$fixture" pgvector/pgvector:0.8.2-pg18-trixie
wait_for postgres docker exec "$pg" pg_isready -h 127.0.0.1 -U postgres
sql postgres <<<"CREATE ROLE installer LOGIN NOSUPERUSER NOCREATEDB NOBYPASSRLS PASSWORD '$fixture';"
start "$provider" provider -e FIXTURE="$fixture" -i node:26-alpine node -e "$(cat scripts/installer-provider.cjs)"
create_db legacy
create_neo() {
  docker create --platform linux/amd64 --label "$label" --network "$project" --network-alias neo4j --name "$neo" \
    -e NEO4J_AUTH="neo4j/$fixture" -e NEO4J_server_memory_heap_max__size=512m \
    -e NEO4J_server_memory_heap_initial__size=256m -e NEO4J_server_memory_pagecache_size=256m \
    neo4j@sha256:1d8d184679210c332c1ce719bc6b4d17dbed03ee80c419d0c10296fe6ecf3fd5 >/dev/null
}
create_neo
docker start "$neo" >/dev/null
cypher() { docker exec "$neo" cypher-shell -u neo4j -p "$fixture" "$1"; }
wait_for neo4j cypher 'RETURN 1'
team=10101010-1010-4010-8010-101010101010
owner=20202020-2020-4020-8020-202020202020
cypher "CREATE (:SourceFragment {fragment_id:'legacy-source',team_id:'$team',owner_profile_id:'$owner',content:'Archive migration sentinel.',source_type:'document',authority:'primary'})"
verify_neo() { cypher "MATCH (n:SourceFragment {fragment_id:'legacy-source'}) RETURN count(n)" | grep -qx 1 || fail "Neo4j fixture missing"; }
verify_neo
# Docker Desktop and remote engines may not share the client filesystem.
# Restore to a distinct volume and verify the active source before preflight.
docker stop "$neo" >/dev/null
docker cp "$neo:/data/." - >"$work/neo.tar"
docker rm -v "$neo" >/dev/null
create_neo
docker cp - "$neo:/data" <"$work/neo.tar"
docker start "$neo" >/dev/null
wait_for neo4j cypher 'RETURN 1'
verify_neo
launch "${image[v2.1.2]}" legacy -e NEO4J_URI=bolt://neo4j:7687 -e NEO4J_USER=neo4j -e NEO4J_PASSWORD="$fixture" -e NEO4J_DATABASE=neo4j
control() {
  docker exec "$provider" node -e '
  const [,path,body]=process.argv
  fetch("http://server:8090/control/api/v2/migration"+path,{method:body?"POST":"GET",body,
    headers:{"Content-Type":"application/json",Authorization:"Bearer "+process.env.FIXTURE}}).then(async response=>{
    if(!response.ok)throw Error("control "+response.status)
    console.log((await response.json()).data.state)
  })' "$@"
}
wait_for server control ''
sql legacy -c "SET app.tx_mode='system'; INSERT INTO teams(id,name) VALUES('$team','archive');
  INSERT INTO team_profiles(id,team_id,key_hash,key_prefix,name) VALUES('$owner','$team','fixture','prefix','owner')"
backup legacy preflight
restore preflight preflight_copy
[[ $(sql preflight_copy -c "SELECT count(*) FROM team_profiles WHERE id='$owner'") == 1 ]]
control /preflight '{"backups_confirmed":true}'
control /start '{"reason":"synthetic conversion"}'
converted() { [[ $(sql legacy -c "SELECT count(*) FROM v2_compatibility_markers WHERE status='compatible' AND marker_kind='v2_cutover'") == 1 ]]; }
wait_for conversion converted
sql legacy -c 'SELECT state,total_items,completed_items FROM v2_migration_runs'
[[ $(sql legacy -c 'SELECT sum(completed_items) FROM v2_migration_runs') == 1 ]] || fail "expected one converted item"
stop_server
upgrade v2.1.2 legacy
[[ $(sql legacy -c "SELECT count(*) FROM evidence_fragments WHERE content='Archive migration sentinel.'") == 1 ]]
upgrade v2.8.0 legacy
[[ $(sql legacy -c 'SELECT max(version_id) FROM goose_db_version') == 20261110010000 ]]
backup legacy floor
restore floor recovery
upgrade v2.9.9 recovery
upgrade v2.9.9 legacy
for db in recovery legacy; do
  [[ $(sql "$db" -c 'SELECT max(version_id) FROM goose_db_version') == 20261223120001 ]]
  [[ $(sql "$db" -c "SELECT count(*) FROM evidence_fragments WHERE content='Archive migration sentinel.'") == 1 ]]
  sql "$db" -c 'SELECT team_id,fragment_id,owner_profile_id,content_hash,space_id FROM evidence_fragments ORDER BY 1,2' >"$work/$db"
done
diff -u "$work/legacy" "$work/recovery"
echo "verified guided legacy conversion, released v2.8.0, v2.9.9 and offline restore"
[[ $mode == candidate ]] || exit 0

snapshot() {
  docker exec "$pg" pg_dump -U postgres -d "$1" "${@:2}" | sed -E 's/^(\\(un)?restrict) [[:alnum:]]+$/\1 NONCE/'
}
refuse() {
  local tag=$1 db=$2 reason=$3
  snapshot "$db" >"$work/before"
  launch "${image[$tag]}" "$db"
  wait_for refusal stopped
  [[ $(docker inspect -f '{{.State.ExitCode}}' "$server") != 0 ]]
  docker logs "$server" >"$work/refusal" 2>&1
  grep -qiE "$reason" "$work/refusal" || fail "missing $tag refusal diagnostic on $db"
  stop_server
  snapshot "$db" >"$work/after"
  cmp "$work/before" "$work/after" || fail "$tag changed refused database $db"
  echo "verified refusal by $tag on $db, schema and data unchanged"
}
stopped() { [[ $(docker inspect -f '{{.State.Running}}' "$server") == false ]]; }
history() { sql "$1" -c 'SELECT * FROM goose_db_version WHERE version_id<=20261223120001 ORDER BY id'; }
verify_origin() {
  local db=$1 origin=$2 count=$3
  [[ $(sql "$db" -c "SELECT count(*) FROM goose_db_version WHERE is_applied") == "$count" ]]
  [[ $(sql "$db" -c "SELECT count(*) FROM v2_compatibility_markers WHERE marker_kind='$origin' AND status='compatible' AND version='dense-mem.v3.entry.v1'") == 1 ]]
  [[ $(sql "$db" -c 'SELECT max(version_id) FROM goose_db_version') == 20270102191702 ]]
  [[ $(sql "$db" -c "SELECT to_regclass('public.equivalence_maintenance_state') IS NOT NULL
    AND NOT EXISTS (SELECT FROM pg_attribute WHERE attrelid='public.historical_migration_markers'::regclass AND attname='original_marker')
    AND NOT EXISTS (SELECT FROM pg_class WHERE relnamespace='public'::regnamespace AND relkind IN ('r','p','v') AND relname ~ '(topic|ontology|community_)')
    AND NOT EXISTS (SELECT FROM pg_trigger WHERE NOT tgisinternal AND tgname ~ '(topic|ontology|community_)')") == t ]]
  [[ $(sql "$db" -c "SELECT count(*) FROM v2_compatibility_markers WHERE marker_kind='v3_local_history' AND version='dense-mem.v3.local-history.v1' AND status='compatible'") == 1 ]]
  [[ $(sql "$db" -c "SELECT count(*) FROM v2_compatibility_markers WHERE marker_kind='v3_integrity' AND version='dense-mem.v3.integrity.v1' AND status='compatible' AND metadata->>'origin'='$origin'") == 1 ]]
  if [[ $origin == v3_upgrade ]]; then
    history "$db" >"$work/history-after"
    diff -u "$work/history" "$work/history-after"
    sql "$db" -c 'SELECT team_id,fragment_id,owner_profile_id,content_hash,space_id FROM evidence_fragments ORDER BY 1,2' >"$work/current-data"
    diff -u "$work/legacy" "$work/current-data"
  fi
}
# Compare actual identities, membership, revision payloads and source hashes
# across both the interrupted upgrade and a second run from its cold backup.
group_snapshot() {
  sql "$1" -c "SELECT f.team_id,f.space_id,f.fragment_id,f.owner_profile_id,f.content,f.content_hash,
      g.record_id,g.version,g.members,p.body
    FROM evidence_equivalences g JOIN evidence_equivalence_revision_payloads p
      USING(team_id,shared_space_id,space_generation,record_id,version)
    JOIN evidence_fragments f ON f.team_id=g.team_id AND f.space_id=g.shared_space_id
      AND f.space_generation=g.space_generation AND f.fragment_id=ANY(g.members)
    ORDER BY g.record_id,f.fragment_id"
}
verify_groups() {
  group_snapshot "$1" | diff -u "$work/groups" -
  [[ $(sql "$1" -c "SELECT
    (SELECT paused FROM equivalence_maintenance_state WHERE singleton)
    AND (SELECT value='true' FROM app_config WHERE key='EQUIVALENCE_MAINTENANCE_ENABLED')
    AND (SELECT value='false' FROM app_config WHERE key='DECISION_EVIDENCE_EQUIVALENCE_ENABLED')
    AND NOT EXISTS(SELECT FROM app_config WHERE key ~ '(TOPIC_|ONTOLOGY_|COMMUNITY_PLACEMENT)')
    AND (SELECT count(*)=1 FROM equivalence_publications WHERE operation_key='equivalence:fixture')
    AND (SELECT count(*)=1 FROM equivalence_publications)
    AND (SELECT count(*)=1 FROM equivalence_record_heads)
    AND (SELECT count(*)=1 FROM equivalence_revision_records)
    AND (SELECT count(*)=2 FROM equivalence_source_dependencies)") == t ]]
  echo "verified $1 group membership, original Evidence, attribution, pause and provider settings"
}
backup legacy checkpoint
restore checkpoint rc
upgrade v2.9.10-rc.2 rc
history legacy >"$work/history"
# Already-entered candidates share one prefix on both installation routes.
for n in 6 7 8 integrity oauth recall audit deletion 18; do
  tag="v2.9.10-rc.$n"
  prefix=20261226010001
  if [[ $n == integrity ]]; then
    tag=integrity
    prefix=20261228010000
  elif [[ $n == oauth ]]; then
    tag=oauth
    prefix=20261229031632
  elif [[ $n == recall ]]; then
    tag=recall
    prefix=20261229032116
  elif [[ $n == audit ]]; then
    tag=audit
    prefix=20261229180059
  elif [[ $n == deletion ]]; then
    tag=deletion
    prefix=20261230121500
  elif [[ $n == 18 ]]; then
    prefix=20261231135819
  fi
  for origin in v3_fresh v3_upgrade; do
    db="rc${n}_${origin}"
    if [[ $origin == v3_fresh ]]; then
      create_db "$db"
      rows=12
    else
      restore checkpoint "$db"
      rows=185
    fi
    upgrade "$tag" "$db"
    [[ $(sql "$db" -c 'SELECT max(version_id) FROM goose_db_version') == "$prefix" ]]
    if [[ $n == deletion ]]; then
      docker run --rm --network "$project" --label "$label" -e PGDATABASE="$db" -e PGPASSWORD="$fixture" "$project-legacy-writer"
      [[ $(sql "$db" -c "SELECT count(*) FROM audit_log a JOIN credentials c ON a.entity_id=c.id::text
        WHERE c.name IN ('prior-switched','prior-reused') AND a.actor_role='manager' AND a.operation='CREATE'
          AND c.team_id=(SELECT id FROM teams WHERE name='prior-finance') AND a.after_payload->>'rate_limit'='90'") == 2 ]]
    fi
    sql "$db" -c 'SELECT * FROM goose_db_version ORDER BY id' >"$work/prefix"
    if [[ $n == 18 ]]; then
      if [[ $origin == v3_fresh ]]; then
        sql "$db" <scripts/verify-v3-grouping.sql
        group_snapshot "$db" >"$work/groups"
        [[ $(wc -l <"$work/groups") == 2 ]]
      fi
      backup "$db" "$db"
      sql "$db" <<'SQL'
CREATE SCHEMA rehearsal;
CREATE FUNCTION rehearsal.interrupt() RETURNS event_trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'synthetic interruption during grouping separation';
END $$;
CREATE EVENT TRIGGER interrupt_installer ON ddl_command_end WHEN TAG IN ('DROP TABLE') EXECUTE FUNCTION rehearsal.interrupt();
SQL
      refuse candidate "$db" 'v3 separate_groups'
      sql "$db" -c 'DROP EVENT TRIGGER interrupt_installer; DROP FUNCTION rehearsal.interrupt(); DROP SCHEMA rehearsal'
      restore "$db" "${db}_restore"
      upgrade candidate "${db}_restore"
      verify_origin "${db}_restore" "$origin" "$rows"
      if [[ $origin == v3_fresh ]]; then verify_groups "${db}_restore"; fi
    fi
    upgrade candidate "$db"
    verify_origin "$db" "$origin" "$rows"
    if [[ $n == 18 && $origin == v3_fresh ]]; then verify_groups "$db"; fi
    sql "$db" -c "SELECT * FROM goose_db_version WHERE version_id<=$prefix ORDER BY id" | diff -u "$work/prefix" -
    if [[ $n == deletion ]]; then
      [[ $(sql "$db" -c "SELECT count(*) FROM credentials c JOIN memory_spaces s ON s.private_key_id=c.id
        WHERE NOT c.read_owner_notes AND s.lifecycle_state='active' AND (
          (c.name='prior-job' AND c.management_class='team' AND c.owner_identity_id IS NULL AND 'write'=ANY(c.scopes))
          OR (c.name IN ('prior-switched','prior-reused','prior-personal','prior-browser-job') AND c.management_class='personal'
              AND c.owner_membership_id IS NOT NULL AND c.scopes=ARRAY['read']))") == 5 ]]
      [[ $(sql "$db" -c "SELECT count(*) FROM sso_group_mappings g JOIN team_memberships m USING(team_id)
        JOIN memory_spaces s ON s.owner_membership_id=m.id
        WHERE g.group_id IN ('prior-disabled','prior-deleted') AND NOT g.enabled AND g.retired_at IS NOT NULL
          AND NOT g.explicitly_deleted AND m.ended_at IS NULL AND s.lifecycle_state='active'") == 2 ]]
      for pass in first restart; do
        if [[ $pass == restart ]]; then upgrade candidate "$db"; fi
        [[ $(sql "$db" -c "SELECT count(DISTINCT t.id) FROM teams t JOIN team_memberships m ON m.team_id=t.id
          JOIN memory_spaces s ON s.owner_membership_id=m.id JOIN knowledge_ingests k ON k.space_id=s.id
          WHERE t.name IN ('prior-directory-paused','prior-directory-deleted','prior-directory-a')
            AND k.source_summary='historical-directory-note' AND s.lifecycle_state='active'
            AND m.status='revoked' AND m.ended_at IS NULL AND m.sso_entitlement_status='denied'
            AND NOT EXISTS(SELECT FROM private_retirement_intents i WHERE i.membership_id=m.id)
            AND NOT EXISTS(SELECT FROM private_memory_erasure_operations o WHERE o.space_id=s.id)") == 3 ]]
      done
    fi
    refuse "$tag" "$db" 'v3 preflight'
    if [[ $n == deletion ]] && cmp -s "$work/base/$manifest" "$work/current/$manifest"; then
      upgrade base "$db"
      verify_origin "$db" "$origin" "$rows"
    fi
  done
done
create_db fresh
upgrade candidate fresh
verify_origin fresh v3_fresh 12
upgrade candidate fresh
verify_origin fresh v3_fresh 12
refuse v2.9.9 fresh 'newer than|missing migration|migration state is invalid'
restore floor older
refuse candidate older 'v3 preflight'
# Fail after publication, before Goose can commit. The trigger is external to
# the application schema. A retry must find the exact stopped checkpoint.
sql legacy <<'SQL'
CREATE SCHEMA rehearsal;
CREATE FUNCTION rehearsal.interrupt() RETURNS event_trigger LANGUAGE plpgsql AS $$
BEGIN
  IF tg_tag = 'DROP POLICY' THEN RAISE EXCEPTION 'synthetic interruption'; END IF;
END $$;
CREATE EVENT TRIGGER interrupt_installer ON ddl_command_end WHEN TAG IN ('DROP POLICY') EXECUTE FUNCTION rehearsal.interrupt();
SQL
refuse candidate legacy 'v3 publish'
sql legacy -c 'DROP EVENT TRIGGER interrupt_installer; DROP FUNCTION rehearsal.interrupt(); DROP SCHEMA rehearsal'
upgrade candidate legacy
verify_origin legacy v3_upgrade 185
upgrade candidate legacy
verify_origin legacy v3_upgrade 185
refuse v2.9.9 legacy 'newer than|missing migration|migration state is invalid'
upgrade candidate rc
verify_origin rc v3_upgrade 185
restore checkpoint restored
upgrade candidate restored
verify_origin restored v3_upgrade 185
# The stopped servers can straddle UTC midnight. Verify the default and
# every dated child against the installation window before replacing dates.
# If startup maintenance extended the horizon, compare both overlapping
# eight-day dumps so that every child still participates in the diff.
schema_window() {
  local db=$1 offset=$2
  snapshot "$db" --schema-only "${@:3}" >"$work/$db.window"
  python3 - "$work/$db" "$offset" <<'PYTHON'
from pathlib import Path
import sys

prefix, start = sys.argv[1], int(sys.argv[2])
schema = Path(prefix + ".window").read_text()
days = Path(prefix + ".days").read_text().splitlines()
for i, row in enumerate(days[start:start+8]):
    name, bounds = row.split("|")
    if name not in schema or schema.count(bounds) != 1:
        raise SystemExit("unexpected partition in dump: " + name)
    schema = schema.replace(name, f"operation_logs_pDAY{i}").replace(bounds, f"FOR VALUES FROM (DAY{i}) TO (DAY{i+1})")
sys.stdout.write(schema)
PYTHON
}
compare_partitions() {
  local db=$1
  local -a days
  sql "$db" <cmd/internal/migrationapp/operation_log_horizon_test.sql >"$work/$db.days"
  mapfile -t days <"$work/$db.days"
  case ${#days[@]} in
    8) schema_window "$db" 0 >"$work/$db.schema" ;;
    9)
      schema_window "$db" 0 --exclude-table="public.${days[8]%%|*}" >"$work/$db.schema"
      schema_window "$db" 1 --exclude-table="public.${days[0]%%|*}" >"$work/$db.next"
      diff -u "$work/$db.schema" "$work/$db.next"
      ;;
    *) fail "unexpected operation log horizon on $db" ;;
  esac
  echo "verified $db default and ${#days[@]} UTC partitions"
}
# Compare after the server has materialized per-contract ANN indexes. Each
# server generates a different UUID. The guided conversion also retains its
# v2_search index. Require the exact definitions before comparing the rest.
for db in fresh legacy; do
  contract=$(sql "$db" -c "SELECT embedding_contract_id FROM embedding_contracts WHERE lifecycle_state='active'")
  [[ $contract =~ ^[0-9a-f-]{36}$ ]]
  compare_partitions "$db"
  python3 - "$work/$db.schema" "$db" "$contract" >"$work/$db.static" <<'PYTHON'
from pathlib import Path
import sys

path, origin, contract = sys.argv[1:]
schema = Path(path).read_text()
prefixes = {"search": "search_documents", "heading": "recall_heading_vectors"}
if origin == "legacy":
    prefixes["v2_search"] = "search_documents"
for prefix, relation in prefixes.items():
    index = f"{prefix}_{contract.replace('-', '')[:12]}_1536_vector_hnsw_idx"
    state = " AND (search_state = 'current'::text)" if relation == "search_documents" else ""
    definition = (
        f"--\n-- Name: {index}; Type: INDEX; Schema: public; Owner: installer\n--\n\n"
        f"CREATE INDEX {index} ON public.{relation} USING hnsw (((embedding)::public.vector(1536)) "
        f"public.vector_cosine_ops) WITH (m='16', ef_construction='64') WHERE "
        f"((embedding_contract_id = '{contract}'::uuid) AND (embedding_dimensions = 1536){state} "
        "AND (embedding IS NOT NULL));\n\n\n"
    )
    if schema.count(definition) != 1:
        raise SystemExit("unexpected ANN definition: " + index)
    schema = schema.replace(definition, "")
    print("verified", origin, "ANN index", index, file=sys.stderr)
if " USING hnsw " in schema:
    raise SystemExit("unexpected extra ANN index")
sys.stdout.write(schema)
PYTHON
done
diff -u "$work/fresh.static" "$work/legacy.static"
echo "verified exact ANN variants, identical remaining schema, preserved checkpoint, RC, rollback, retry, offline restore and both forward-only boundaries"
