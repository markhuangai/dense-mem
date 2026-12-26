#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MIGRATIONS_ROOT="${ROOT_DIR}/migrations/postgres"
source "${ROOT_DIR}/scripts/postgres-migration-release.sh"
MIGRATIONS_DIR="${MIGRATIONS_ROOT}/${CURRENT_RELEASE}"
name="${1:-}"

if [[ ! "${name}" =~ ^[a-z][a-z0-9_]*$ ]]; then
  echo "usage: $0 <snake_case_name>" >&2
  exit 2
fi

latest="$(
  find "${MIGRATIONS_ROOT}" -type f -name '*.sql' -printf '%f\n' |
    sed -nE 's/^([0-9]{10}|[0-9]{14})_.*/\1/p' |
    sort -n |
    tail -1
)"
latest="${latest:-0}"
version="$(date -u +%Y%m%d%H%M%S)"
if (( version <= latest )); then
  version="$((latest + 1))"
fi

mkdir -p "${MIGRATIONS_DIR}"
filename="${MIGRATIONS_DIR}/${version}_${name}.sql"
if [[ -e "${filename}" ]]; then
  echo "migration already exists: ${filename}" >&2
  exit 1
fi

set -o noclobber
if ! exec {migration_fd}>"${filename}"; then
  echo "migration already exists: ${filename}" >&2
  exit 1
fi

cat >&"${migration_fd}" <<'EOF'
-- +goose Up
-- +goose StatementBegin

-- Lock/rewrite impact: describe locks, rewrites, and expected duration.
-- RLS impact: describe policies, FORCE RLS, and transaction-local context.
-- Backfill: describe bounded, resumable reconciliation behavior.
-- Backward compatibility: describe the previous-release read/write contract.
-- Rollback: describe the forward repair or irreversible boundary.

-- TODO: implement migration.

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

-- Local rollback only; production recovery uses roll-forward or PITR.

-- +goose StatementEnd
EOF
exec {migration_fd}>&-

echo "created ${filename#"${ROOT_DIR}/"}"
