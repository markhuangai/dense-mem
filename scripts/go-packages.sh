#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PRODUCTION_ONLY=false
COVERAGE_ONLY=false
GO_TAGS=""

usage() {
	cat >&2 <<'EOF'
usage: scripts/go-packages.sh [--production|--coverage] [--tags <tags>] [--root <dir>]

Print import paths for tracked and non-ignored working-tree Go directories.
The default includes tests/integration even when it contains only tests;
--production limits discovery to runtime packages and commands. --coverage
selects all first-party production packages, including evaluation packages,
for complete source accounting.
--tags selects an additional Go build-tag profile without changing the default
invocation used by CI.
EOF
}

while (($# > 0)); do
	case "$1" in
		--production)
			PRODUCTION_ONLY=true
			shift
			;;
		--coverage)
			COVERAGE_ONLY=true
			shift
			;;
		--tags)
			if (($# < 2)) || [[ -z "$2" ]]; then
				usage
				exit 2
			fi
			GO_TAGS="$2"
			shift 2
			;;
		--root)
			if (($# < 2)) || [[ -z "$2" ]]; then
				usage
				exit 2
			fi
			ROOT_DIR="$2"
			shift 2
			;;
		-h|--help)
			usage
			exit 0
			;;
		*)
			echo "unknown option: $1" >&2
			usage
			exit 2
			;;
	esac
done

ROOT_DIR="$(cd "${ROOT_DIR}" && pwd)"
cd "${ROOT_DIR}"

go_list_args=()
if [[ -n "${GO_TAGS}" ]]; then
	go_list_args+=("-tags" "${GO_TAGS}")
fi

is_excluded() {
	local path="$1"
	if [[ "${path}" == tests/* || "${path}" == */tests/* ]]; then
		return 0
	fi
	if [[ "${COVERAGE_ONLY}" == true && ( "${path}" == internal/*/postgres || "${path}" == internal/*/postgres/* || "${path}" == internal/storage/postgres || "${path}" == internal/storage/postgres/* || "${path}" == internal/storage/redis || "${path}" == cmd/internal/demo/postgres || "${path}" == cmd/internal/demo/postgres/* || "${path}" == cmd/e2e/* ) ]]; then
		return 0
	fi
	if [[ "${PRODUCTION_ONLY}" == true && ( "${path}" == cmd/eval-* || "${path}" == internal/evalharness || "${path}" == internal/testfixture/* ) ]]; then
		return 0
	fi
	return 1
}

is_nested_module() {
	local dir="$1"
	local absolute_dir
	absolute_dir="$(cd "${dir}" 2>/dev/null && pwd)" || return 1
	while [[ "${absolute_dir}" != "${ROOT_DIR}" ]]; do
		if [[ -f "${absolute_dir}/go.mod" ]]; then
			return 0
		fi
		absolute_dir="$(dirname "${absolute_dir}")"
	done
	return 1
}

has_go_tag() {
	local wanted="$1"
	local tag
	IFS=',' read -r -a requested_tags <<< "${GO_TAGS}"
	for tag in "${requested_tags[@]}"; do
		tag="${tag//[[:space:]]/}"
		if [[ "${tag}" == "${wanted}" ]]; then
			return 0
		fi
	done
	return 1
}

integration_only_sources() {
	local dir="$1"
	local source first_line
	local found=false
	while IFS= read -r source; do
		found=true
		first_line="$(sed -n '1p' "${source}")"
		if [[ "${first_line}" != "//go:build integration" ]]; then
			return 1
		fi
	done < <(find "${dir}" -maxdepth 1 -type f -name '*.go' ! -name '*_test.go' -print)
	[[ "${found}" == true ]]
}

mapfile -t tracked_files < <(
	if git -C "${ROOT_DIR}" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
		git -C "${ROOT_DIR}" ls-files --cached --others --exclude-standard -- '*.go'
	else
		find "${ROOT_DIR}" -type f -name '*.go' -print | sed "s#^${ROOT_DIR}/##"
	fi
)

mapfile -t tracked_dirs < <(
	printf '%s\n' "${tracked_files[@]}" |
	awk '{ file = $0; if (file ~ /\//) { sub(/\/[^\/]+$/, "", file) } else { file = "." }; print file }' |
	while IFS= read -r dir; do
		# During a staged cleanup, git ls-files can still report a directory whose
		# tracked Go files have been deleted from the worktree. It is not a package.
		if [[ "${dir}" == "." ]]; then
			if ! find . -maxdepth 1 -type f -name '*.go' -print -quit | grep -q .; then
				continue
			fi
		elif ! find "${dir}" -maxdepth 1 -type f -name '*.go' -print -quit 2>/dev/null | grep -q .; then
			continue
		fi
	if is_nested_module "${dir}"; then
			continue
		fi
		if ! has_go_tag integration && integration_only_sources "${dir}"; then
			continue
		fi
		# Keep the repository documentation checks in ordinary CI.
		if [[ "${dir}" != tests/integration ]] \
			&& ! find "${dir}" -maxdepth 1 -type f -name '*.go' ! -name '*_test.go' -print -quit 2>/dev/null | grep -q . \
			&& ! has_go_tag integration; then
			continue
		fi
		if [[ "${PRODUCTION_ONLY}" == true || "${COVERAGE_ONLY}" == true ]] && is_excluded "${dir}"; then
			continue
		fi
		if [[ "${dir}" != tests/uat/* && "${dir}" != tests/eval/runtime/* ]]; then
			printf '%s\n' "${dir}"
		fi
	done |
	sort -u
)

if ((${#tracked_dirs[@]} == 0)); then
	echo "no tracked Go packages found" >&2
	exit 1
fi

package_dirs=()
for dir in "${tracked_dirs[@]}"; do
	package_dirs+=("./${dir#./}")
done

go list "${go_list_args[@]}" "${package_dirs[@]}" | sort -u
