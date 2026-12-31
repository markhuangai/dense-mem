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
    echo "v2.9.9 SQL archive does not match the pinned 174-file inventory (expected $V2_INVENTORY, got $(sha256sum <"$1" | cut -d' ' -f1)); restore the matching release before setup" >&2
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
      echo "offline archive repository lacks v2.9.9 $V2_REVISION; preload the pinned commit before setup" >&2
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

# Test-only. Reuse the private Git objects on exported source workers. Build
# outside the SQL tree so a caller's filtered copy cannot affect other tests.
build_v2_fixture() {
  local archive=$1 repo=${DENSE_MEM_V2_ARCHIVE_REPO:-.} dir="$1/release"
  [[ ! -d $archive/objects.git ]] || repo=$archive/objects.git
  export GIT_NO_REPLACE_OBJECTS=1 GIT_NO_LAZY_FETCH=1 GIT_TERMINAL_PROMPT=0
  mkdir -m 700 "$dir"
  git -C "$repo" archive "$V2_REVISION" 2>/dev/null | tar -x -C "$dir" 2>/dev/null || {
    echo "cannot export v2.9.9 $V2_REVISION; preload the complete pinned release" >&2
    exit 1
  }
  postgres_inventory "$dir" >"$dir/inventory"
  verify_v2_inventory "$dir/inventory"
  cp scripts/postgres-v2-fixture.go.txt "$dir/cmd/fixture.go"
  cp scripts/postgres-v2-stops.go.txt "$dir/internal/storage/postgres/fixture_stops.go"
  export GOWORK=off GOTOOLCHAIN=local
  [[ $(go env GOVERSION 2>/dev/null) == go1.26.12 ]] || {
    echo "v2.9.9 fixture build $V2_REVISION stopped, install Go 1.26.12 locally" >&2
    exit 1
  }
  # Keep Go as the cancellable process. Never forward arbitrary tool output.
  exec go -C "$dir" build -mod=readonly -o fixture cmd/fixture.go 2> >(
    awk -v pin="$V2_REVISION" '
      /module lookup disabled by GOPROXY=off/ && !reported++ {
        print "v2.9.9 fixture build " pin " stopped, offline module unavailable, preload the release module cache"
      }' >&2
  )
}

if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
  case ${2:-} in
    '') extract_v2_archive "${1:?expected a new archive directory}" ;;
    --build-fixture) build_v2_fixture "${1:?expected a verified archive directory}" ;;
    *) exit 2 ;;
  esac
fi
