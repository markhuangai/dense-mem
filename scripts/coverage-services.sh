#!/usr/bin/env bash
# Sourced in the hosted integration batch subshell. A host process uses mapped
# ports. Only the separate source workers may use bridge-local host names.
coverage_services_begin() {
	[[ "${GITHUB_RUN_ID:?}" =~ ^[1-9][0-9]*$ && "${GITHUB_RUN_ATTEMPT:?}" =~ ^[1-9][0-9]*$ ]]
	[[ "${PG_PART:?}" =~ ^postgres-[0-9]+$ ]]
	unset DENSE_MEM_CI_PRECHECK_NETWORK
	export TESTCONTAINERS_RYUK_DISABLED=true DENSE_MEM_E2E_DB_RUNNER=1
	export DENSE_MEM_CI_PRECHECK_RUN_ID="$GITHUB_RUN_ID"
	export DENSE_MEM_CI_PRECHECK_RUN_ATTEMPT="$GITHUB_RUN_ATTEMPT"
	export DENSE_MEM_CI_PRECHECK_PROJECT="dm-cover-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT-$PG_PART"
	# Only a hosted job has exclusive use of its Docker daemon.
	coverage_snapshot=
	if [[ ${RUNNER_ENVIRONMENT:-} == github-hosted ]]; then
		coverage_snapshot="$(mktemp -d)"
		coverage_snapshot_services > "$coverage_snapshot/before"
	fi
	trap 'coverage_services_cleanup' EXIT
	trap 'exit 130' INT
	trap 'exit 143' TERM
}

coverage_snapshot_services() {
	{
		docker container ls -aq --no-trunc || exit 1
		docker network ls -q --no-trunc || exit 1
		docker volume ls -q || exit 1
	} | LC_ALL=C sort -u
}

coverage_services_cleanup() {
	local status=$? ids kind
	local -a flags
	trap - EXIT INT TERM
	for kind in container network volume; do
		flags=(-q --filter "label=com.docker.compose.project=$DENSE_MEM_CI_PRECHECK_PROJECT"
			--filter "label=io.dense-mem.ci.run-id=$DENSE_MEM_CI_PRECHECK_RUN_ID"
			--filter "label=io.dense-mem.ci.run-attempt=$DENSE_MEM_CI_PRECHECK_RUN_ATTEMPT")
		if [[ "$kind" == container ]]; then flags+=(-a); fi
		ids="$(docker "$kind" ls "${flags[@]}")"
		[[ -n "$ids" ]] || continue
		printf '::error::Leaked coverage %s for %s\n' "$kind" "$PG_PART" >&2
		status=1
		if [[ "$kind" == container ]]; then
			printf '%s\n' "$ids" | xargs -r docker container rm -fv >&2
		else
			printf '%s\n' "$ids" | xargs -r docker "$kind" rm >&2
		fi
	done
	if [[ -n "$coverage_snapshot" ]]; then
		coverage_snapshot_services > "$coverage_snapshot/after"
		if [[ -n "$(LC_ALL=C comm -13 "$coverage_snapshot/before" "$coverage_snapshot/after")" ]]; then
			printf '::error::Docker resources remain after %s. Inspect the test fixture teardown.\n' "$PG_PART" >&2
			status=1
		fi
		rm -f -- "$coverage_snapshot/before" "$coverage_snapshot/after"
		rmdir "$coverage_snapshot"
	fi
	((status == 0)) || exit "$status"
	printf '%s\n' '{"event":"postgres_stage_cleanup","outcome":"passed"}'
}
