#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT_DIR}"

packages="$(scripts/go-packages.sh)"
printf '%s\n' "${packages}"
printf '%s\n' 'default:' 'integration: -tags=integration' 'staging_rehearsal: -tags=staging_rehearsal' |
	go tool staticcheck -matrix -checks=inherit ${packages}

production_files="$(
	git ls-files '*.go' |
	while IFS= read -r file; do
		if [[ -f "${file}" && "${file}" != *_test.go && "${file}" != tests/* ]]; then
			printf '%s\n' "${file}"
		fi
	done
)"
if [[ -z "${production_files}" ]]; then
	echo "no tracked production Go files found" >&2
	exit 1
fi
printf '%s\n' "${production_files}" | go tool dupl -t 250 -files

# The trusted PR workflow runs this file from the checked-out candidate.
# Keep these fixture-only checks here so review-gated PRs run them before merge.
if [[ "${GITHUB_ACTIONS:-}" == true &&
	( "${GITHUB_EVENT_NAME:-}" == pull_request || "${GITHUB_EVENT_NAME:-}" == pull_request_target ) ]]; then
	eval_packages=(
		./internal/recall
		./internal/recall/contract
		./internal/config
		./internal/modelprovider
		./internal/provider/decision
		./internal/observability
		./internal/evalharness
		./cmd/internal/serverapp
		./cmd/eval-runner
	)
	printf "Focused offline evaluation Go checks for %s\n" "$(git rev-parse --verify HEAD)"
	timeout 10m go vet "${eval_packages[@]}" ./internal/recall/postgres
	timeout 20m go test -race -count=1 "${eval_packages[@]}" -run '^Test(RecallDecision|Rerank|RecallHop|HopControl|MCPStageTiming|RetrievalFuses|FuseRecallResultsLabeledTargets|ScoringSeparates|SplitEvaluation|RecallTrialTiming|ReadManifest|EvalProfileComposition|DecisionAnswersValidateCompleteTypedCoverage|DecisionConfiguration|DecisionDiagnostic|LargeDecisionExchangeReportsCaptureOmission|MalformedTaskRegeneratesCompletely|RecordedLogsIdentifyFailureWithoutTelemetryOrProbe|LoggerLogLevels|DiagnosticChunks|DiagnosticHTTPClient|ActualConsoleCapture|RuntimeLogCollector)'
	printf '%s\n' 'Focused offline evaluation Go vet and race checks passed.'
fi
