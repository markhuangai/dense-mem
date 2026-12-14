#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT_DIR}"

usage() {
	cat >&2 <<'EOF'
usage: scripts/coverage-report.sh --transitional | --complete | --complete-part core|postgres|postgres-support | --merge-complete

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

case "${1:-}" in
	--transitional|--complete|--merge-complete) [[ $# == 1 ]] || { usage; exit 2; } ;;
	--complete-part) [[ $# == 2 && ( "$2" == core || "$2" == postgres || "$2" == postgres-support ) ]] || { usage; exit 2; } ;;
	*) usage; exit 2 ;;
esac

if [[ "$1" == --complete-part && "${DENSE_MEM_CI_RESOURCE_REPORT_ACTIVE:-0}" != 1 ]]; then
	exec env DENSE_MEM_CI_RESOURCE_REPORT_ACTIVE=1 node "${ROOT_DIR}/scripts/ci-resource-report.mjs" "coverage-$2" -- bash "$0" "$@"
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
	done | awk '
	NF < 3 { next }
	{
		key = $1 SUBSEP $2
		count = $3 + 0
		if (!(key in counts) || count > counts[key]) {
			counts[key] = count
			lines[key] = $0
		}
	}
	END {
		for (key in lines) print lines[key]
	}' | LC_ALL=C sort >> "${output}"
}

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
	mapfile -t packages < <(scripts/go-packages.sh --coverage | grep -v '/cmd/server$')
	cover_packages=("${packages[@]}")
	local coverpkg
	coverpkg="$(IFS=,; printf '%s' "${cover_packages[*]}")"
	if [[ "$part" == core ]]; then
		printf '%s\n' "${packages[@]}"
		go test "${packages[@]}" -timeout=30m -covermode=atomic -coverpkg="${coverpkg}" -coverprofile="${root_profile}" -count=1
		go -C cmd/e2e test ./... -covermode=atomic -coverprofile="${e2e_profile}" -count=1
		seal_complete_part core "${core_profiles[@]}"
		run_complete_part postgres-support
	elif [[ "$part" == postgres ]]; then
		local ordinary_profile="${directory}/go-postgres-ordinary.raw"
		DENSE_MEM_REPOSITORY_TESTCONTAINERS=1 go test -tags integration ./internal/topics/postgres ./cmd/internal/serverapp ./cmd/eval-runner ./internal/transfer/postgres \
			-run '^(TestTopicMaintenanceFiveStageInterleaving|TestTopicMaintenancePartialAssignmentCommitAndRetry|TestTopicMaintenanceReassessmentReplayAndIsolation|TestCommunityPlacementChecksRevisionsAndAccountsForProviderWork|TestConcurrentTopicProposalsReuseScopedName|TestOntologyMaintenance(Finalization.*|Parallel.*|Revalidation.*|CurrentReceiptCompletion|DiscoveryCommittedDiagnostics|Cohort|MatchingCohort|RegenerationFailureRetry|ProviderPauseDrain|AccountingFailurePreventsPublication|ContextConfigurationAndManualReuse|BudgetRetirement.*|GlobalAccounting|LeaseInterruptionReturnsPending|ProgressBeyondFormerBudgets|ProviderFailureReleasesCapacity|DirectOrganizationRejectsMissingContext|ControlInterruptionResumesSameWindow|PauseCommandsAndWindows|OperatorHTTPAndScheduler|CommandAuditIsAtomic)|TestOntologyMatching.*|TestOntologyAutomaticRetirementPreservesGroupingOverrides|TestOntologyCurrentReadersDistinguishDependencyAndSourceChanges|TestOntologyGroupingOverridesPreserveAssignmentFreshness|TestOntologyCurrentReadersReportCanonicalFingerprintAndVersionChanges|TestOntologyVocabularyUsesCurrentCandidateWindow|TestOntologyVocabularyWindowPreservesTeamIsolationAndNameReuse|TestOntologyFollowupCohort|TestOntologyMaintenanceBoundedCompletionUsesPersistedOutcomes|TestOntologyMaintenanceEarlierAmbiguityKeepsBoundedRunIncomplete|TestOntologyMaintenanceScheduledRecoveryClearsCurrentReason|TestOntologyMaintenanceCompletedRunDoesNotHideUnrelatedFailures|TestOntologyMaintenanceConcurrentInterruptionPreservesRunWork|TestOntologyMixedSeparationOverrideProtectsEvidenceGroups|TestOntologyManagement.*|TestOntologySemantic.*|TestServerLifecycle.*|TestOAuthASServerCompositionIntegration|TestRunActiveServerCanceledBeforeWorkersDoesNotBuildRuntimeWorker|TestPrivateMemoryCommandsInspectFreshDatabaseWithoutStartingOrMigrating|TestPrivateMemoryPreflightCommandBoundsLegacyReportAndReturnsBlockers|TestRunnerCampaign.*|TestRunnerSeedLogicalRestoreMigrationAndCredentialIdentity|TestBootstrapSeedIdentityAndCredentialRejection|TestRememberEvaluationImporterAdmission|TestRememberEvaluationAuthenticatedSustainedImport|TestRuntimeLog.*|TestOntologyFailureCapturePersistsAtInfoAndScopesControlReads|TestOntologyCoverageFailureWitnesses|TestTeamTransfer.*)$' \
			-skip '^(TestOntologyMaintenanceCoalescingMeasurement|TestOntologyMaintenanceRevalidationDiscoveryMeasurement|TestOntologyMaintenance(Parallel|Revalidation).*)$' \
			-count=1 -timeout=30m -covermode=atomic -coverpkg="${coverpkg}" -coverprofile="${ordinary_profile}"
		merge_profiles "${postgres_profile}" "${ordinary_profile}"
		seal_complete_part postgres "${postgres_profiles[@]}"
	else
		DENSE_MEM_REPOSITORY_TESTCONTAINERS=1 go test -tags integration ./internal/storage/postgres ./internal/knowledge/postgres ./internal/recall/postgres ./internal/trace/postgres ./internal/privacy/postgres ./internal/operations/postgres ./cmd/internal/migrationapp ./cmd/internal/serverapp \
			-run '^(TestEvidenceOnlyPostgres|TestRecallAccuracy)' \
			-count=1 -timeout=30m -covermode=atomic -coverpkg="${coverpkg}" -coverprofile="${evidence_only_profile}"
		DENSE_MEM_REPOSITORY_TESTCONTAINERS=1 go test -tags integration ./internal/service \
			-run '^TestAudit' -count=1 -timeout=5m -covermode=atomic -coverpkg="${coverpkg}" -coverprofile="${audit_profile}"
		DENSE_MEM_REPOSITORY_TESTCONTAINERS=1 DENSE_MEM_REQUIRE_POSTGRES_TESTS=1 go test -tags integration ./internal/knowledge/postgres ./internal/settings ./internal/http \
			-run '^Test(Session|Decision|EvidenceInsertPreservesDriverFailures|SettingsControlPortal|PublicBaseURLCutoverControlAndDestinationGuard|OAuthASDiscoveryAndAuthorizationCodeFlowIntegration|SSOOIDCCallbackSkipsArchivedTeamMappingIntegration|MCPConnectionCutoverHistoricalOAuthStateIntegration)' -count=1 -timeout=15m -covermode=atomic -coverpkg="${coverpkg}" -coverprofile="${session_profile}"
		DENSE_MEM_REPOSITORY_TESTCONTAINERS=1 go test -tags integration ./internal/topics/postgres \
			-run '^TestOntologyMaintenance(Parallel|Revalidation).*$' \
			-skip '^TestOntologyMaintenanceRevalidationDiscoveryMeasurement$' \
			-count=1 -timeout=30m -covermode=atomic -coverpkg="${coverpkg}" -coverprofile="${parallel_profile}"
		seal_complete_part postgres-support "${postgres_support_profiles[@]}"
	fi
}

merge_complete() {
	if [[ -n "${COVERAGE_ARTIFACT_DIR:-}" ]]; then
		select_complete_artifacts
	fi
	complete_paths
	verify_complete_parts
	merge_profiles "${root_dedup_profile}" "${root_profile}"
	merge_profiles "${postgres_dedup_profile}" "${postgres_profile}" "${evidence_only_profile}" "${audit_profile}" "${session_profile}" "${parallel_profile}"
	merge_profiles "${e2e_dedup_profile}" "${e2e_profile}"
	merge_profiles "${merged_profile}" "${root_dedup_profile}" "${postgres_dedup_profile}" "${e2e_dedup_profile}"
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
	--transitional) run_transitional ;;
	--complete) run_complete ;;
	--complete-part) run_complete_part "$2" ;;
	--merge-complete) merge_complete ;;
esac
