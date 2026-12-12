#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C

SEMVER_REGEX='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
RC_REGEX='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-rc\.(0|[1-9][0-9]*)$'

fail() {
	printf 'prerelease version error: %s\n' "$*" >&2
	exit 1
}

version_is_greater() {
	local candidate="$1"
	local baseline="$2"
	local highest

	[[ "${candidate}" != "${baseline}" ]] || return 1
	highest="$(printf '%s\n%s\n' "${candidate}" "${baseline}" | sort -V | tail -n 1)"
	[[ "${highest}" == "${candidate}" ]]
}

latest_stable() {
	local latest=""
	local tag

	while IFS= read -r tag; do
		if [[ "${tag}" =~ ${SEMVER_REGEX} ]] &&
			{ [[ -z "${latest}" ]] || version_is_greater "${tag}" "${latest}"; }; then
			latest="${tag}"
		fi
	done < <(git tag -l 'v*.*.*')

	printf '%s\n' "${latest:-v0.0.0}"
}

latest_active_base() {
	local stable="$1"
	local active=""
	local base
	local tag

	while IFS= read -r tag; do
		[[ "${tag}" =~ ${RC_REGEX} ]] || continue
		base="${tag%-rc.*}"
		version_is_greater "${base}" "${stable}" || continue
		if [[ -z "${active}" ]] || version_is_greater "${base}" "${active}"; then
			active="${base}"
		fi
	done < <(git tag -l 'v*.*.*-rc.*')

	printf '%s\n' "${active}"
}

latest_rc() {
	local base="$1"
	local latest=""
	local tag

	while IFS= read -r tag; do
		[[ "${tag}" =~ ${RC_REGEX} ]] || continue
		[[ "${tag%-rc.*}" == "${base}" ]] || continue
		if [[ -z "${latest}" ]] || [[ "$(printf '%s\n%s\n' "${tag}" "${latest}" | sort -V | tail -n 1)" == "${tag}" ]]; then
			latest="${tag}"
		fi
	done < <(git tag -l "${base}-rc.*")

	printf '%s\n' "${latest}"
}

is_version_tag() {
	local tag="$1"

	[[ "${tag}" =~ ${SEMVER_REGEX} || "${tag}" =~ ${RC_REGEX} ]]
}

commit_has_version_tag() {
	local commit="$1"
	local tag

	while IFS= read -r tag; do
		is_version_tag "${tag}" && return 0
	done < <(git tag --points-at "${commit}")

	return 1
}

nearest_version_commit() {
	local target="$1"
	local commit

	while IFS= read -r commit; do
		if commit_has_version_tag "${commit}"; then
			printf '%s\n' "${commit}"
			return
		fi
	done < <(git rev-list --first-parent "${target}")

	return 1
}

release_path_is_ignored() {
	case "$1" in
	.github/* | README.md | README.zh-CN.md) return 0 ;;
	*) return 1 ;;
	esac
}

resolve_should_release() {
	local target="${1:-}"
	local published_baseline="${2:-}"
	local parent
	local baseline
	local path

	[[ "${target}" =~ ^[0-9a-f]{40}$ ]] || fail "target must be a 40-character commit SHA"
	git rev-parse --verify "${target}^{commit}" >/dev/null 2>&1 || fail "target commit does not exist: ${target}"

	if [[ -z "${published_baseline}" ]] && commit_has_version_tag "${target}"; then
		printf 'true\n'
		return
	fi

	if ! parent="$(git rev-parse "${target}^" 2>/dev/null)"; then
		printf 'true\n'
		return
	fi
	if [[ -n "${published_baseline}" ]]; then
		[[ "${published_baseline}" =~ ^[0-9a-f]{40}$ ]] || fail "invalid published baseline"
		git merge-base --is-ancestor "${published_baseline}" "${target}" || fail "published baseline is outside candidate ancestry"
		baseline="${published_baseline}"
	elif ! baseline="$(nearest_version_commit "${parent}")"; then
		printf 'true\n'
		return
	fi

	while IFS= read -r -d '' path; do
		if ! release_path_is_ignored "${path}"; then
			printf 'true\n'
			return
		fi
	done < <(git diff --name-only --no-renames -z "${baseline}" "${target}")

	printf 'false\n'
}

resolve_next() {
	local stable
	local base
	local latest
	local rc_number

	stable="$(latest_stable)"
	base="$(latest_active_base "${stable}")"
	if [[ -z "${base}" ]]; then
		[[ "${stable}" =~ ${SEMVER_REGEX} ]] || fail "latest stable tag is invalid: ${stable}"
		base="v${BASH_REMATCH[1]}.${BASH_REMATCH[2]}.$((BASH_REMATCH[3] + 1))"
	fi

	latest="$(latest_rc "${base}")"
	if [[ -z "${latest}" ]]; then
		rc_number=0
	elif [[ "${latest}" =~ ${RC_REGEX} ]]; then
		rc_number="$((BASH_REMATCH[4] + 1))"
	else
		fail "latest RC tag is invalid: ${latest}"
	fi

	printf '%s-rc.%s\n' "${base}" "${rc_number}"
}

resolve_start() {
	local base="${1:-}"
	local target="${2:-}"
	local stable
	local active
	local seed
	local latest
	local tagged_commit

	[[ "${base}" =~ ${SEMVER_REGEX} ]] ||
		fail "release base must be a canonical semantic version like v2.5.0"
	[[ "${target}" =~ ^[0-9a-f]{40}$ ]] || fail "target must be a 40-character commit SHA"
	git rev-parse --verify "${target}^{commit}" >/dev/null 2>&1 || fail "target commit does not exist: ${target}"

	stable="$(latest_stable)"
	version_is_greater "${base}" "${stable}" ||
		fail "release base ${base} must be newer than latest stable ${stable}"

	active="$(latest_active_base "${stable}")"
	seed="${base}-rc.0"
	if [[ -n "${active}" && "${base}" == "${active}" ]]; then
		latest="$(latest_rc "${base}")"
		[[ "${latest}" == "${seed}" ]] ||
			fail "prerelease line ${base} already advanced to ${latest}"
		tagged_commit="$(git rev-list -n 1 "refs/tags/${seed}")"
		[[ "${tagged_commit}" == "${target}" ]] ||
			fail "${seed} already exists at ${tagged_commit}; expected ${target}"
		printf '%s\n' "${seed}"
		return
	fi

	if [[ -n "${active}" ]]; then
		version_is_greater "${base}" "${active}" ||
			fail "release base ${base} must be newer than active prerelease base ${active}"
	fi
	[[ -z "$(latest_rc "${base}")" ]] || fail "prerelease line ${base} already exists"

	printf '%s\n' "${seed}"
}

usage() {
	printf '%s\n' \
		"usage:" \
		"  $0 next" \
		"  $0 should-release TARGET_SHA [PUBLISHED_BASELINE_SHA]" \
		"  $0 start RELEASE_BASE TARGET_SHA" >&2
	exit 2
}

case "${1:-}" in
next)
	[[ "$#" -eq 1 ]] || usage
	resolve_next
	;;
should-release)
	[[ "$#" -eq 2 || "$#" -eq 3 ]] || usage
	resolve_should_release "$2" "${3:-}"
	;;
start)
	[[ "$#" -eq 3 ]] || usage
	resolve_start "$2" "$3"
	;;
*)
	usage
	;;
esac
