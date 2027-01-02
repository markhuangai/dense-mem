#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MIGRATIONS_ROOT="${ROOT_DIR}/migrations/postgres"
source "${ROOT_DIR}/scripts/postgres-migration-release.sh"
BASE_REF="${1:-origin/main}"
MODE="${2:-}"
[[ -z "$MODE" || "$MODE" == --cumulative ]] || exit 2
KNOWN_EVIDENCE_REPAIR_VERSION="20260902010001"
KNOWN_EVIDENCE_REPAIR_BASE_SHA="d2fb2b615e840e63e8c0f291d65047869741b3c6ea69a29856cce8f283710eec"
KNOWN_EVIDENCE_REPAIR_CURRENT_SHA="4c24cbf39d5fd9d81bb8f04cee73e4da2f4436681fc1b4a57a8f9ad1ea6c18f3"
KNOWN_V2_CATALOG_LOOKUP_REPAIR_VERSION="20261110010000"
KNOWN_V2_CATALOG_LOOKUP_REPAIR_BASE_SHA="fa5a8b04c7ff72dc6469c675e3c68433a8397aa3c3911f51e1edd8a64f39ccae"
KNOWN_V2_CATALOG_LOOKUP_REPAIR_CURRENT_SHA="269a4d203f7568d06818c96817883db7aa1fe722207dcb32d2547294ada4b104"

# Observation-only exception approved in issue #749 comment 6832418853.
KNOWN_PROGRESS_BASE_SHA="269a4d203f7568d06818c96817883db7aa1fe722207dcb32d2547294ada4b104"
KNOWN_PROGRESS_CURRENT_SHA="2d9c529f820db4b6d2fe339f56ef4fbd6dc994046a550d1ee8407260d50d76b4"

# One-time derived catalog reset explicitly approved by the maintainer on 2026-11-13.
KNOWN_V2_CATALOG_RESET_BASE_SHA="2d9c529f820db4b6d2fe339f56ef4fbd6dc994046a550d1ee8407260d50d76b4"
KNOWN_V2_CATALOG_RESET_CURRENT_SHA="a613ce996c63ccf9469866ec3a2016387897019197e7e1daf29b146e08ff2649"

cd "${ROOT_DIR}"
git rev-parse --verify "${BASE_REF}^{commit}" >/dev/null 2>&1 || {
  echo "base ref ${BASE_REF} is unavailable; fetch the current upstream base" >&2
  exit 1
}

merge_base="$(git merge-base HEAD "${BASE_REF}")"
declare -A base_sha_by_version=()
declare -A base_filename_by_version=()
declare -A base_path_by_version=()
declare -A current_sha_by_version=()
declare -A current_filename_by_version=()
declare -A current_path_by_version=()
declare -A current_file_by_version=()
declare -A current_release_by_version=()
declare -A introduced_at=()
base_max=0
readonly migration_filename='^([0-9]{10}|[0-9]{14})_[a-z0-9][a-z0-9_-]*\.sql$'

validate_filename() {
  local filename="${1##*/}"
  [[ "${filename}" =~ $migration_filename ]] || {
    echo "malformed migration filename: $1" >&2
    exit 1
  }
  printf '%s\n' "${BASH_REMATCH[1]}"
}

has_goose_directive() {
  local directive="$1"
  local filename="$2"
  grep -Eiq -- "^--[[:space:]]+\\+goose[[:space:]]+${directive}[[:space:]]*$" "${filename}"
}

is_approved_migration_repair() {
  local version="$1"
  local base_sha="$2"
  local current_sha="$3"
  [[ "${version}" == "${KNOWN_EVIDENCE_REPAIR_VERSION}" &&
     "${base_sha}" == "${KNOWN_EVIDENCE_REPAIR_BASE_SHA}" &&
     "${current_sha}" == "${KNOWN_EVIDENCE_REPAIR_CURRENT_SHA}" ]] ||
  [[ "${version}" == "${KNOWN_V2_CATALOG_LOOKUP_REPAIR_VERSION}" &&
     "${base_sha}" == "${KNOWN_V2_CATALOG_LOOKUP_REPAIR_BASE_SHA}" &&
     "${current_sha}" == "${KNOWN_V2_CATALOG_LOOKUP_REPAIR_CURRENT_SHA}" ]] ||
  [[ "${version}" == "${KNOWN_V2_CATALOG_LOOKUP_REPAIR_VERSION}" &&
     "${base_sha}" == "${KNOWN_PROGRESS_BASE_SHA}" &&
     "${current_sha}" == "${KNOWN_PROGRESS_CURRENT_SHA}" ]] ||
  [[ "${version}" == "${KNOWN_V2_CATALOG_LOOKUP_REPAIR_VERSION}" &&
     "${base_sha}" == "${KNOWN_V2_CATALOG_RESET_BASE_SHA}" &&
     "${current_sha}" == "${KNOWN_V2_CATALOG_RESET_CURRENT_SHA}" ]]
}

# A cumulative comparison may span more than one explicitly approved repair.
# Never execute an earlier branch's scripts or accept an arbitrary hash change.
approved_change() {
  local version="$1" prior="$2" final="$3" file="$4" commits revision next
  is_approved_migration_repair "$version" "$prior" "$final" && return 0
  [[ "$MODE" == --cumulative ]] || return 1
  commits="$(git log --first-parent --reverse --format=%H "${merge_base}..HEAD" -- "$file")" || return 1
  for revision in $commits; do
    next="$(git show "${revision}:${file}" | sha256sum | cut -d' ' -f1)" || return 1
    if is_approved_migration_repair "$version" "$prior" "$next"; then
      prior="$next"
    fi
  done
  [[ "$prior" == "$final" ]]
}

# Neither endpoint contains a version added and then removed between pushes.
# Collect first-parent additions once, including the old side of a later rename.
collect_introductions() {
  local additions line revision="" version
  additions="$(git log --first-parent --reverse --no-renames --diff-filter=A --format=%H \
    --name-only "${merge_base}..HEAD" -- ':(glob)migrations/postgres/**/*.sql')"
  while IFS= read -r line; do
    if [[ "$line" =~ ^[0-9a-f]{40}$ ]]; then
      revision="$line"
      continue
    fi
    [[ "${line##*/}" =~ $migration_filename ]] || continue
    version="${BASH_REMATCH[1]}"
    if [[ -z "${current_path_by_version[$version]:-}" ]]; then
      echo "migration version $version introduced at $revision was deleted or renamed" >&2
      exit 1
    fi
    if [[ -z "${introduced_at[$version]:-}" ]]; then
      introduced_at[$version]="$revision"
    fi
  done <<<"$additions"
}

check_introduction() {
  local version="$1" file="$2" intro paths prior_max original
  intro="${introduced_at[$version]:-}"
  [[ "$intro" =~ ^[0-9a-f]{40}$ ]] || { echo "missing introduction for $file" >&2; exit 1; }
  paths="$(git ls-tree -r --name-only "$intro" -- migrations/postgres | grep -E "/${version}_[^/]*\.sql$")"
  [[ "$paths" == "$file" ]] || { echo "ambiguous or moved migration $file" >&2; exit 1; }
  original="$(git show "${intro}:${file}" | sha256sum | cut -d' ' -f1)"
  if [[ "$original" != "${current_sha_by_version[$version]}" ]] &&
     ! approved_change "$version" "$original" "${current_sha_by_version[$version]}" "$file"; then
    echo "migration $file was modified after introduction" >&2
    exit 1
  fi
  prior_max="$(git ls-tree -r --name-only "$intro^1" -- migrations/postgres |
    sed -nE 's#^.*/([0-9]{10}|[0-9]{14})_[^/]*\.sql$#\1#p' | sort -n | tail -1)"
  [[ -n "$prior_max" ]] && (( version > prior_max )) || {
    echo "migration $file did not advance the version at introduction" >&2; exit 1;
  }
  expected_release="$(git show "${intro}:scripts/postgres-migration-release.sh" |
    sed -nE 's/^readonly CURRENT_RELEASE="(v[0-9]+_[0-9]+)"$/\1/p')"
  [[ "$expected_release" =~ ^v[0-9]+_[0-9]+$ ]] || {
    echo "missing or ambiguous release policy at $intro" >&2; exit 1;
  }
}

mapfile -t base_paths < <(
  git ls-tree -r --name-only "${merge_base}" -- migrations/postgres |
    grep -E '\.sql$' |
    awk -F/ '{print $NF "\t" $0}' |
    sort -n -k1,1 |
    cut -f2-
)
for repository_path in "${base_paths[@]}"; do
  version="$(validate_filename "${repository_path}")"
  if [[ -n "${base_sha_by_version[${version}]:-}" ]]; then
    echo "duplicate base migration version ${version}" >&2
    exit 1
  fi
  base_sha_by_version["${version}"]="$(git show "${merge_base}:${repository_path}" | sha256sum | awk '{print $1}')"
  base_filename_by_version["${version}"]="${repository_path##*/}"
  base_path_by_version["${version}"]="${repository_path}"
  if (( version > base_max )); then
    base_max="${version}"
  fi
done
(( base_max > 0 )) || { echo "base migration history is empty" >&2; exit 1; }

# Resolve the archived side only for the one transition from deployed files to
# the v3 tree. Later comparisons still verify the pin and use the ordinary
# introduction/deletion checks for every active version.
archive_script=scripts/postgres-v2-archive.sh
migration_roots=("$MIGRATIONS_ROOT")
archived_base=false
if git cat-file -e "$merge_base:$archive_script" 2>/dev/null; then
  archived_base=true
  diff -u <(git show "$merge_base:$archive_script" | grep '^readonly V2_') \
    <(grep '^readonly V2_' "$archive_script") || {
    echo "the v2 archive pin and SQL inventory are immutable" >&2
    exit 1
  }
fi
if [[ $archived_base == true || -e $archive_script || -e $MIGRATIONS_ROOT/v3.sha256 ]]; then
  source "$archive_script"
  staging="$(mktemp -d)"
  trap 'rm -rf -- "$staging"' EXIT
  archive_dir="$staging/archive"
  extract_v2_archive "$archive_dir"
  sh scripts/package-v3-installer.sh "$staging/bundle" >/dev/null
  if [[ $archived_base == false ]]; then
    migration_roots+=("$archive_dir/migrations/postgres")
  fi
fi

mapfile -t current_paths < <(
  find "${migration_roots[@]}" -type f -name '*.sql' -printf '%f\t%p\n' |
    sort -n -k1,1 |
    cut -f2-
)
previous=0
for absolute_path in "${current_paths[@]}"; do
  relative_path="${absolute_path#"${MIGRATIONS_ROOT}/"}"
  if [[ "$relative_path" == "$absolute_path" ]]; then
    relative_path="${absolute_path#"$archive_dir/migrations/postgres/"}"
  fi
  repository_path="migrations/postgres/$relative_path"
  if [[ ! "${relative_path}" =~ ^(v[0-9]+_[0-9]+)/([^/]+)$ ]]; then
    echo "migration must be inside one versioned release directory: ${repository_path}" >&2
    exit 1
  fi
  release="${BASH_REMATCH[1]}"
  version="$(validate_filename "${repository_path}")"
  if [[ -n "${current_sha_by_version[${version}]:-}" ]]; then
    echo "duplicate migration version ${version}" >&2
    exit 1
  fi
  if (( version <= previous )); then
    echo "migration versions are not strictly increasing at ${repository_path}" >&2
    exit 1
  fi
  previous="${version}"
  current_sha_by_version["${version}"]="$(sha256sum "${absolute_path}" | awk '{print $1}')"
  current_filename_by_version["${version}"]="${absolute_path##*/}"
  current_path_by_version["${version}"]="${repository_path}"
  current_release_by_version["${version}"]="${release}"
  current_file_by_version["$version"]="$absolute_path"
  has_goose_directive Up "${absolute_path}" || { echo "${repository_path} is missing Goose Up" >&2; exit 1; }
  has_goose_directive Down "${absolute_path}" || { echo "${repository_path} is missing Goose Down" >&2; exit 1; }
done
(( ${#current_paths[@]} > 0 )) || { echo "migration history is empty" >&2; exit 1; }

if [[ "$MODE" == --cumulative ]]; then
  collect_introductions
fi

for version in "${!base_sha_by_version[@]}"; do
  if [[ -z "${current_sha_by_version[${version}]:-}" ]]; then
    echo "deployed migration version ${version} was deleted or renamed" >&2
    exit 1
  fi
  if [[ "${base_sha_by_version[${version}]}" != "${current_sha_by_version[${version}]}" ]]; then
    # Exact hashes bind maintainer-approved repairs without permitting later history edits.
    if ! approved_change "$version" "${base_sha_by_version[$version]}" "${current_sha_by_version[$version]}" "${current_path_by_version[$version]}"; then
      echo "deployed migration version ${version} was modified" >&2
      exit 1
    fi
    echo "approved migration repair accepted for version ${version}"
  fi
  if [[ "${base_filename_by_version[${version}]}" != "${current_filename_by_version[${version}]}" ]]; then
    echo "deployed migration version ${version} was renamed" >&2
    exit 1
  fi
  if [[ "${base_path_by_version[${version}]}" != "${current_path_by_version[${version}]}" ]]; then
    initial_path="migrations/postgres/${base_filename_by_version[${version}]}"
    organized_path="migrations/postgres/v2_4/${base_filename_by_version[${version}]}"
    if [[ "${base_path_by_version[${version}]}" != "${initial_path}" || "${current_path_by_version[${version}]}" != "${organized_path}" ]]; then
      echo "deployed migration version ${version} was moved" >&2
      exit 1
    fi
  fi
done

for version in "${!current_sha_by_version[@]}"; do
  if [[ -n "${base_sha_by_version[${version}]:-}" ]]; then
    continue
  fi
  if (( version <= base_max )); then
    echo "new migration ${current_path_by_version[${version}]} does not advance beyond base version ${base_max}" >&2
    exit 1
  fi
  expected_release="$CURRENT_RELEASE"
  if [[ "$MODE" == --cumulative ]]; then
    check_introduction "$version" "${current_path_by_version[$version]}"
  fi
  if [[ "${current_release_by_version[$version]}" != "$expected_release" ]]; then
    echo "new migration ${current_path_by_version[$version]} must be created under $expected_release" >&2
    exit 1
  fi
  for marker in 'Lock/rewrite impact' 'RLS impact' 'Backfill' 'Backward compatibility' 'Rollback'; do
    grep -qi -- "${marker}" "${current_file_by_version[$version]}" || {
      echo "new migration ${current_path_by_version[${version}]} is missing ${marker} review metadata" >&2
      exit 1
    }
  done
done

if grep -RIn --include='*.sql' -E 'TODO:[[:space:]]*implement migration|FIXME:[[:space:]]*migration' "${MIGRATIONS_ROOT}" >/dev/null; then
  echo "unfinished migration review placeholder found" >&2
  exit 1
fi

echo "postgres migration history is immutable, ordered, and release-organized"
