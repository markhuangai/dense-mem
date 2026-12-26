#!/usr/bin/env bash
set -euo pipefail

DRIVER_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="${PG_TEST_ROOT:-$(cd "$DRIVER_DIR/.." && pwd)}"
cd "${ROOT_DIR}"

usage() {
	cat >&2 <<'EOF'
usage: scripts/coverage-report.sh --planned-part core|postgres-N | --merge-planned
       scripts/coverage-report.sh --transitional | --complete | --complete-part core|postgres|postgres-support | --merge-complete

--transitional runs the legacy Go inventory. --complete accounts for every
first-party root-module package, runner packages, focused PostgreSQL
application coverage, the nested E2E module, and cross-package execution, then
enforces the strict above-90-percent gate on the deduplicated merged inventory.
--complete-part core also produces the separately sealed supporting PostgreSQL
part inside the core artifact, so existing two-job callers transport all three
sets. --merge-complete requires every set from the same source and workflow
attempt before enforcing the gate. With COVERAGE_ARTIFACT_DIR set, the merge
selects each producer's newest same-run attempt from separate artifact directories.
EOF
}

planned_part=""
expanded=no
case "${1:-}" in
	--planned-part)
		[[ "$#" == 2 && "$2" =~ ^(core|postgres-[0-9]+)$ && "$2" == "$PG_PART" ]] || exit 2
		planned_part="$2"
		node "$DRIVER_DIR/postgres-proof.cjs" check ;;
	--merge-planned) [[ $# == 1 ]] || exit 2 ;;
	--transitional|--complete|--merge-complete) [[ $# == 1 ]] || { usage; exit 2; } ;;
	--complete-part) [[ $# == 2 && ( "$2" == core || "$2" == postgres || "$2" == postgres-support ) ]] || { usage; exit 2; } ;;
	*) usage; exit 2 ;;
esac

if [[ ( "$1" == --complete-part || "$1" == --planned-part ) && "${DENSE_MEM_CI_RESOURCE_REPORT_ACTIVE:-0}" != 1 ]]; then
	exec env DENSE_MEM_CI_RESOURCE_REPORT_ACTIVE=1 node "$DRIVER_DIR/ci-resource-report.mjs" "coverage-$2" --source-dir "$ROOT_DIR" -- bash "$DRIVER_DIR/coverage-report.sh" "$@"
fi

if [[ "$1" == --planned-part || "$1" == --merge-planned ]]; then
	expanded="$(node "$DRIVER_DIR/postgres-proof.cjs" expanded)"
fi

COVERAGE_DIR="${COVERAGE_OUTPUT_DIR:-${ROOT_DIR}/coverage}"
mkdir -p "${COVERAGE_DIR}"
SELECTED_CORE_DIR="" SELECTED_POSTGRES_DIR=""
SELECTED_CORE_ATTEMPT="" SELECTED_POSTGRES_ATTEMPT=""

report_total() {
	local profile="$1" report="$2" module_dir="$3" total
	(
		cd "${module_dir}"
		go tool cover -func="${profile}"
	) | sed '/^$/d' | tee "${report}"
	total="$(awk '/^total:/ { gsub(/%/, "", $3); print $3 }' "${report}")"
	printf 'coverage %.1f%%\n' "${total}"
}

profile_totals() {
	awk '
	NR > 1 && NF >= 3 {
		total += $2
		if (($3 + 0) > 0) covered += $2
	}
	END {
		if (total == 0) {
			printf "0 0 0.0\n"
			exit
		}
		printf "%d %d %.1f\n", covered, total, (covered / total) * 100
	}' "$1"
}

enforce_profile_threshold() {
	local profile="$1" label="$2" covered total
	read -r covered total _ < <(profile_totals "${profile}")
	if (( total <= 0 )); then
		echo "${label} coverage report is empty" >&2
		return 1
	fi
	if (( covered * 10 <= total * 9 )); then
		printf '%s coverage %d/%d does not exceed 90%%\n' "${label}" "${covered}" "${total}" >&2
		return 1
	fi
	printf '%s coverage %d/%d exceeds 90%%\n' "${label}" "${covered}" "${total}"
}

merge_profiles() {
	local output="$1"
	shift
	local mode profile
	for profile in "$@"; do
		if [[ ! -s "${profile}" ]] || ! awk 'NR > 1 && NF >= 3 { found = 1 } END { exit !found }' "${profile}"; then
			echo "coverage profile is missing or empty: ${profile}" >&2
			return 1
		fi
	done
	mode="$(head -n 1 "$1")"
	: > "${output}"
	printf '%s\n' "${mode}" > "${output}"
	for profile in "$@"; do
		if [[ "$(head -n 1 "${profile}")" != "${mode}" ]]; then
			echo "coverage profiles use different modes" >&2
			exit 1
		fi
	done
	for profile in "$@"; do
		tail -n +2 "${profile}"
	done | LC_ALL=C awk '
	!/^.+:[0-9]+\.[0-9]+,[0-9]+\.[0-9]+ [0-9]+ [0-9]+$/ {
		print "invalid Go coverage span" > "/dev/stderr"
		exit 1
	}
	{
		key = $0
		sub(/ [0-9]+$/, "", key)
		count = $NF + 0
		if (!(key in counts) || count > counts[key]) {
			counts[key] = count
			lines[key] = $0
		}
	}
	END {
		for (key in lines) print lines[key]
	}' | LC_ALL=C sort >> "${output}"
}

compact_root_profile() (
	# -coverpkg repeats the same spans across test binaries. Apply the final
	# merge rule before checksumming the bounded, attempt-scoped artifact.
	[[ -f "$root_profile" && ! -L "$root_profile" ]] || { echo "unsafe profile" >&2; exit 1; }
	local compact
	compact="$(mktemp "$root_profile.XXXXXX")"
	trap 'rm -f -- "$compact"' EXIT
	merge_profiles "$compact" "$root_profile"
	mv -- "$compact" "$root_profile"
)

run_transitional() {
	local profile="${ROOT_DIR}/coverage.out"
	local -a packages
	mapfile -t packages < <(
		go list -f '{{if .TestGoFiles}}{{.ImportPath}}{{end}}' ./internal/... |
			sed '/^$/d' |
			grep -Ev '/(evalharness|repository|knowledge/postgres|trace/postgres)$|/storage/(postgres|redis)$'
	)
	printf '%s\n' "${packages[@]}"
	go test "${packages[@]}" -timeout=30m -covermode=atomic -coverprofile="${profile}" -count=1
	report_total "${profile}" "${COVERAGE_DIR}/go-transitional.txt" "${ROOT_DIR}"

	local total
	total="$(awk '/^total:/ { gsub(/%/, "", $3); print $3 }' "${COVERAGE_DIR}/go-transitional.txt")"
	awk \
		-v total="${total}" \
		-v threshold="${COVERAGE_THRESHOLD:-90.0}" \
		'BEGIN {
			if ((total * 10) <= (threshold * 10)) {
				printf("coverage %.1f%% does not exceed required %.1f%%\n", total, threshold)
				exit 1
			}
			printf("coverage %.1f%% exceeds required %.1f%%\n", total, threshold)
		}'
}

complete_part_dir() {
	if [[ "$1" == postgres-support ]]; then
		printf '%s/postgres-support\n' "${SELECTED_CORE_DIR:-${COVERAGE_DIR}/core}"
	else
		case "$1" in
			core) printf '%s\n' "${SELECTED_CORE_DIR:-${COVERAGE_DIR}/core}" ;;
			postgres) printf '%s\n' "${SELECTED_POSTGRES_DIR:-${COVERAGE_DIR}/postgres}" ;;
		esac
	fi
}

complete_paths() {
	local support_directory
	support_directory="$(complete_part_dir postgres-support)"
	root_profile="$(complete_part_dir core)/go-root-complete.raw"
	postgres_profile="$(complete_part_dir postgres)/go-postgres-complete.raw"
	evidence_only_profile="${support_directory}/go-evidence-only-complete.raw"
	audit_profile="${support_directory}/go-audit-complete.raw"
	session_profile="${support_directory}/go-session-complete.raw"
	parallel_profile="${support_directory}/go-postgres-parallel.raw"
	e2e_profile="$(complete_part_dir core)/go-e2e-complete.raw"
	root_dedup_profile="${COVERAGE_DIR}/go-root-complete.out"
	postgres_dedup_profile="${COVERAGE_DIR}/go-postgres-complete.out"
	e2e_dedup_profile="${COVERAGE_DIR}/go-e2e-complete.out"
	merged_profile="${COVERAGE_DIR}/go-complete.out"
	root_report="${COVERAGE_DIR}/go-root-complete.txt"
	postgres_report="${COVERAGE_DIR}/go-postgres-complete.txt"
	e2e_report="${COVERAGE_DIR}/go-e2e-complete.txt"
	complete_report="${COVERAGE_DIR}/go-complete.txt"
	core_profiles=("${root_profile}" "${e2e_profile}")
	postgres_profiles=("${postgres_profile}")
	postgres_support_profiles=("${evidence_only_profile}" "${audit_profile}" "${session_profile}" "${parallel_profile}")
}

coverage_identity() {
	printf '%s\n' "$(git rev-parse HEAD)" "${GITHUB_RUN_ID:-local}" "${GITHUB_RUN_ATTEMPT:-1}"
}

seal_complete_part() {
	local part="$1" directory
	shift
	directory="$(complete_part_dir "$part")"
	for profile in "$@"; do
		if [[ ! -s "$profile" ]] || ! awk 'NR > 1 && NF >= 3 { found = 1 } END { exit !found }' "$profile"; then
			echo "coverage profile is missing or empty: ${profile}" >&2
			return 1
		fi
	done
	coverage_identity > "${directory}/identity.txt"
	(
		cd "${directory}"
		for profile in "$@"; do
			sha256sum "$(basename "$profile")"
		done > profiles.sha256
	)
}

newer_attempt() {
	local LC_ALL=C
	[[ ${#1} -gt ${#2} || ( ${#1} -eq ${#2} && "$1" > "$2" ) ]]
}

select_complete_artifacts() {
	local part directory name attempt selected selected_attempt
	[[ "${GITHUB_RUN_ID:-}" =~ ^[1-9][0-9]*$ && "${GITHUB_RUN_ATTEMPT:-}" =~ ^[1-9][0-9]*$ ]] || {
		echo "coverage artifact selection requires a numeric workflow run and attempt" >&2
		return 1
	}
	for part in core postgres; do
		selected="" selected_attempt=0
		for directory in "${COVERAGE_ARTIFACT_DIR}"/go-coverage-"${part}"-*; do
			[[ -e "$directory" ]] || continue
			name="${directory##*/}"
			attempt="${name#go-coverage-${part}-${GITHUB_RUN_ID}-}"
			[[ "$name" == "go-coverage-${part}-${GITHUB_RUN_ID}-${attempt}" && "$attempt" =~ ^[1-9][0-9]*$ ]] || {
				echo "coverage ${part} artifact name has an invalid run or attempt: ${name}" >&2
				return 1
			}
			if newer_attempt "$attempt" "$GITHUB_RUN_ATTEMPT"; then
				echo "coverage ${part} artifact has a future producer attempt: ${name}" >&2
				return 1
			fi
			if newer_attempt "$attempt" "$selected_attempt"; then
				selected="$directory" selected_attempt="$attempt"
			fi
		done
		[[ -n "$selected" && -d "$selected" ]] || {
			echo "coverage ${part} artifact is missing for run ${GITHUB_RUN_ID}" >&2
			return 1
		}
		case "$part" in
			core) SELECTED_CORE_DIR="$selected"; SELECTED_CORE_ATTEMPT="$selected_attempt" ;;
			postgres) SELECTED_POSTGRES_DIR="$selected"; SELECTED_POSTGRES_ATTEMPT="$selected_attempt" ;;
		esac
		printf 'coverage selected part=%s producer_attempt=%s current_attempt=%s source=%s run=%s\n' \
			"$part" "$selected_attempt" "$GITHUB_RUN_ATTEMPT" "$(git rev-parse HEAD)" "$GITHUB_RUN_ID"
	done
}

verify_complete_parts() {
	local part expected profile directory producer_attempt
	for part in core postgres postgres-support; do
		directory="$(complete_part_dir "$part")"
		producer_attempt="${GITHUB_RUN_ATTEMPT:-1}"
		case "$part" in
			core|postgres-support) producer_attempt="${SELECTED_CORE_ATTEMPT:-$producer_attempt}" ;;
			postgres) producer_attempt="${SELECTED_POSTGRES_ATTEMPT:-$producer_attempt}" ;;
		esac
		expected="$(GITHUB_RUN_ATTEMPT="$producer_attempt" coverage_identity)"
		[[ -f "${directory}/identity.txt" && "$(cat "${directory}/identity.txt")" == "$expected" ]] || {
			echo "coverage ${part} identity does not match the source and workflow attempt" >&2
			return 1
		}
		local -a expected_profiles
		case "$part" in
			core) expected_profiles=("${core_profiles[@]}") ;;
			postgres) expected_profiles=("${postgres_profiles[@]}") ;;
			postgres-support) expected_profiles=("${postgres_support_profiles[@]}") ;;
		esac
		local expected_checksums
		expected_checksums="$(for profile in "${expected_profiles[@]}"; do
			(cd "$(dirname "$profile")"; sha256sum "$(basename "$profile")") || return 1
		done | LC_ALL=C sort)"
		[[ -f "${directory}/profiles.sha256" && "$(LC_ALL=C sort "${directory}/profiles.sha256")" == "$expected_checksums" ]] || {
			echo "coverage ${part} profile inventory or checksum does not match" >&2
			return 1
		}
		(cd "${directory}"; sha256sum --check --status profiles.sha256) || {
			echo "coverage ${part} profile checksum verification failed" >&2
			return 1
		}
	done
}

run_complete_part() {
	local part="$1"
	complete_paths
	local directory
	directory="$(complete_part_dir "$part")"
	mkdir -p "${directory}"
	rm -f -- "${directory}/identity.txt" "${directory}/profiles.sha256"
	local -a packages cover_packages
	local selected
	if [[ "$expanded" == yes ]]; then
		selected="$(node "$DRIVER_DIR/go-coverage.cjs" targets)"
	else
		selected="$("$DRIVER_DIR/go-packages.sh" --root "$ROOT_DIR" --coverage | grep -v '/cmd/server$')"
	fi
	[[ -n "$selected" ]] || return 1
	mapfile -t packages <<<"$selected"
	cover_packages=("${packages[@]}")
	local coverpkg
	coverpkg="$(IFS=,; printf '%s' "${cover_packages[*]}")"
	if [[ "$part" == core ]]; then
		printf '%s\n' "${packages[@]}"
		go test "${packages[@]}" -timeout=30m -covermode=atomic -coverpkg="${coverpkg}" -coverprofile="${root_profile}" -count=1
		if [[ "${PG_LANE:-}" == combined || "${PG_LANE:-}" == instrumented ]]; then
			compact_root_profile
		fi
		go -C cmd/e2e test ./... -covermode=atomic -coverprofile="${e2e_profile}" -count=1
		if [[ "$expanded" == yes ]]; then
			node "$DRIVER_DIR/go-coverage.cjs" startup "$directory"
		fi
		seal_complete_part core "${core_profiles[@]}"
		if [[ "${PG_LANE:-}" != combined && "${PG_LANE:-}" != instrumented ]]; then
			run_complete_part postgres-support
		fi
	elif [[ "$part" == postgres ]]; then
		if [[ "${PG_LANE:-}" == combined || "${PG_LANE:-}" == instrumented ]]; then
			local batches file limit pkg filter required
			batches="$(node "$DRIVER_DIR/postgres-proof.cjs" batches)"
			[[ -n "$batches" ]] || return 1
			(
				if [[ "$expanded" == yes ]]; then
					source "$DRIVER_DIR/coverage-services.sh"
					coverage_services_begin
				fi
				while IFS=$'\t' read -r file limit pkg filter required; do
					[[ "$expanded" != yes ]] || required=1
					DENSE_MEM_REPOSITORY_TESTCONTAINERS=1 DENSE_MEM_REQUIRE_POSTGRES_TESTS="$required" \
						go test -json -tags integration "$pkg" -run "$filter" -count=1 -timeout="$limit" \
						-covermode=atomic -coverpkg="$coverpkg" -coverprofile="$directory/$file" || exit 1
				done <<<"$batches"
			) | node "$DRIVER_DIR/postgres-proof.cjs" collect "$directory"
			return
		fi
		local ordinary_run ordinary_skip
		local -a ordinary_packages
		ordinary_run="$(node -p 'require(process.argv[1]).run' "$DRIVER_DIR/postgres-coverage.json")"
		ordinary_skip="$(node -p 'require(process.argv[1]).skip' "$DRIVER_DIR/postgres-coverage.json")"
		mapfile -t ordinary_packages < <(node -p 'require(process.argv[1]).packages.join("\n")' "$DRIVER_DIR/postgres-coverage.json")
		((${#ordinary_packages[@]} > 0)) || return 1
		local ordinary_profile="${directory}/go-postgres-ordinary.raw"
		if [[ -n "$planned_part" ]]; then
			local args
			args="$(node "$DRIVER_DIR/postgres-proof.cjs" args)"
			mapfile -t ordinary_packages <<<"$args"
			ordinary_run="${ordinary_packages[0]}"
			ordinary_packages=("${ordinary_packages[@]:1}")
			DENSE_MEM_REPOSITORY_TESTCONTAINERS=1 DENSE_MEM_REQUIRE_POSTGRES_TESTS=1 \
				go test -json -tags integration "${ordinary_packages[@]}" -run "$ordinary_run" -skip "$ordinary_skip" \
				-count=1 -timeout=30m -covermode=atomic -coverpkg="${coverpkg}" -coverprofile="${ordinary_profile}" |
				node "$DRIVER_DIR/postgres-proof.cjs" collect "$directory"
		else
			DENSE_MEM_REPOSITORY_TESTCONTAINERS=1 go test -tags integration "${ordinary_packages[@]}" \
			-run "$ordinary_run" -skip "$ordinary_skip" \
			-count=1 -timeout=30m -covermode=atomic -coverpkg="${coverpkg}" -coverprofile="${ordinary_profile}"
		fi
		merge_profiles "${postgres_profile}" "${ordinary_profile}"
		seal_complete_part postgres "${postgres_profiles[@]}"
	else
		local rules group pattern skip limit required output
		rules="$(node -e 'for (const [name,p] of Object.entries(require(process.argv[1]))) console.log(
			[name,p.run,p.skip,p.timeout,Number(p.require),...p.packages].join("\t"))' "$DRIVER_DIR/postgres-support.json")"
		while IFS=$'\t' read -r group pattern skip limit required packages_text; do
			local -a selected
			IFS=$'\t' read -ra selected <<<"$packages_text"
			case "$group" in
				evidence_only) output="$evidence_only_profile" ;;
				session) output="$session_profile" ;;
				audit) output="$audit_profile" ;;
				parallel) output="$parallel_profile" ;;
				*) return 1 ;;
			esac
			DENSE_MEM_REPOSITORY_TESTCONTAINERS=1 DENSE_MEM_REQUIRE_POSTGRES_TESTS="$required" \
				go test -tags integration "${selected[@]}" -run "$pattern" -skip "$skip" \
				-count=1 -timeout="$limit" -covermode=atomic -coverpkg="$coverpkg" -coverprofile="$output"
		done <<<"$rules"
		seal_complete_part postgres-support "${postgres_support_profiles[@]}"
	fi
}

merge_complete() {
	local -a ordinary_profiles extra_profiles
	if [[ "${1:-}" == planned ]]; then
		local dirs directory
		dirs="$(node "$DRIVER_DIR/postgres-proof.cjs" merge)"
		mapfile -t selected_dirs <<<"$dirs"
		if [[ "$PG_LANE" == combined || "$PG_LANE" == instrumented ]]; then
			((${#selected_dirs[@]} > 2)) || return 1
			complete_paths
			root_profile="${selected_dirs[0]}"
			e2e_profile="${selected_dirs[1]}"
			if [[ "$expanded" == yes ]]; then
				ordinary_profiles=("${selected_dirs[@]:6}")
			else
				ordinary_profiles=("${selected_dirs[@]:2}")
			fi
		else
			SELECTED_CORE_DIR="${selected_dirs[0]}"
			complete_paths
			for directory in "${selected_dirs[@]:1}"; do
				ordinary_profiles+=("$directory/go-postgres-complete.raw")
			done
		fi
	else
		if [[ -n "${COVERAGE_ARTIFACT_DIR:-}" ]]; then
			select_complete_artifacts
		fi
		complete_paths
		verify_complete_parts
		ordinary_profiles=("$postgres_profile")
	fi
	mkdir -p "$COVERAGE_DIR"
	merge_profiles "${root_dedup_profile}" "${root_profile}"
	if [[ "${PG_LANE:-}" != combined && "${PG_LANE:-}" != instrumented ]]; then
		extra_profiles=("$evidence_only_profile" "$audit_profile" "$session_profile" "$parallel_profile")
	fi
	merge_profiles "${postgres_dedup_profile}" "${ordinary_profiles[@]}" "${extra_profiles[@]}"
	merge_profiles "${e2e_dedup_profile}" "${e2e_profile}"
	merge_profiles "${merged_profile}" "${root_dedup_profile}" "${postgres_dedup_profile}" "${e2e_dedup_profile}"
	if [[ "$expanded" == yes ]]; then
		node "$DRIVER_DIR/go-coverage.cjs" project "$merged_profile" "$(dirname "$root_profile")"
		report_total "$COVERAGE_DIR/go-shipped.out" "$COVERAGE_DIR/go-shipped.txt" "$ROOT_DIR"
		read -r covered total _ <<<"$(profile_totals "$COVERAGE_DIR/go-shipped.out")"
		(( total > 0 ))
		printf 'Shipped Go baseline %d/%d\n' "$covered" "$total"
	fi
	report_total "${root_dedup_profile}" "${root_report}" "${ROOT_DIR}"
	report_total "${postgres_dedup_profile}" "${postgres_report}" "${ROOT_DIR}"
	report_total "${e2e_dedup_profile}" "${e2e_report}" "${ROOT_DIR}/cmd/e2e"

	local -a totals
	read -r -a totals <<< "$(profile_totals "${merged_profile}")"
	{
		printf 'production profile\n'
		cat "${root_report}"
		printf '\nPostgreSQL application profile\n'
		cat "${postgres_report}"
		printf '\ncmd/e2e module\n'
		cat "${e2e_report}"
		printf '\ncomplete total: %d/%d %.1f%%\n' "${totals[0]}" "${totals[1]}" "${totals[2]}"
	} | tee "${complete_report}"
	enforce_profile_threshold "${merged_profile}" "complete Go"
}

run_complete() {
	run_complete_part core
	run_complete_part postgres
	merge_complete
}

case "$1" in
	--planned-part)
		part="${planned_part%%-*}"
		run_complete_part "$part"
		node "$DRIVER_DIR/postgres-proof.cjs" seal "$(complete_part_dir "$part")" ;;
	--merge-planned) merge_complete planned ;;
	--transitional) run_transitional ;;
	--complete) run_complete ;;
	--complete-part) run_complete_part "$2" ;;
	--merge-complete) merge_complete ;;
esac
