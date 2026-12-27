#!/usr/bin/env bash
# Historical test and recovery input. The v3 installer never sources this file.
set -euo pipefail
readonly V2_REVISION=baeca4fab64388f9bd390ac4114de32bc4f68f51
readonly V2_INVENTORY=8a85474ea675dfacfc7fae3959f4162b02dd0e13c7fab2c8677044ff695282df

postgres_inventory() (
  cd "$1"
  find migrations/postgres -name '*.sql' -type f -exec sha256sum {} + | LC_ALL=C sort
)

verify_v2_inventory() {
  [[ $(wc -l <"$1") == 174 && $(sha256sum <"$1" | cut -d' ' -f1) == "$V2_INVENTORY" ]] || {
    echo 'v2.9.9 SQL archive does not match the pinned 174-file inventory' >&2
    return 1
  }
}

# The caller owns a private temporary parent and removes it even on failure.
extract_v2_archive() (
  umask 077
  local dest=$1 repo=${DENSE_MEM_V2_ARCHIVE_REPO:-.}
  mkdir "$dest"
  export GIT_NO_REPLACE_OBJECTS=1 GIT_NO_LAZY_FETCH=1 GIT_TERMINAL_PROMPT=0
  if ! git -C "$repo" cat-file -e "$V2_REVISION^{commit}" 2>/dev/null; then
    if [[ -n ${DENSE_MEM_V2_ARCHIVE_REPO:-} ]]; then
      echo "offline archive repository lacks v2.9.9 $V2_REVISION" >&2
      exit 1
    fi
    # Shallow checkouts and CI workers receiving only git archive HEAD.
    repo="$dest/objects.git"
    git init -q --bare "$repo"
    timeout 90s git -C "$repo" fetch -q --depth=1 --no-tags \
      https://github.com/markhuangai/dense-mem.git "$V2_REVISION" || {
      echo "cannot fetch v2.9.9 $V2_REVISION, preload DENSE_MEM_V2_ARCHIVE_REPO" >&2
      exit 1
    }
  fi
  git -C "$repo" archive "$V2_REVISION" migrations/postgres | tar -x -C "$dest"
  postgres_inventory "$dest" > "$dest/inventory"
  verify_v2_inventory "$dest/inventory"
)

if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
  extract_v2_archive "${1:?expected a new archive directory}"
fi
