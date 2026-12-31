# Development and test commands

Run commands from the repository root. Scripts own their executable behavior;
this guide identifies entry points. The
[Development And Testing](https://markhuang.ai/docs/dense-mem/guides/development-and-testing)
page explains the test layers and review workflow.

## Focused local checks

Select packages and cases for the behavior being changed:

```bash
go test ./internal/remember/... ./internal/recall/... -count=1
npm test --prefix web
```

For changes to review or coverage policy, use the corresponding focused
tests in `tests/uat/`. [Coding principles](../adr/coding-principles.md)
define the ownership and dependency rules used in design review.

RLS, migrations, transactions, constraints, idempotency, vector execution, and
concurrency require real PostgreSQL-backed proof. Provider transport fixtures
do not replace domain-policy or database assertions. Registered production-entry
scenarios live in [e2e-scenarios.json](e2e-scenarios.json). The `synchronous_write`
scenario alone mounts a disposable verifier headers file and
requires chat gateway authentication. Its `gateway_headers` case proves a
committed Remember receipt, embedding isolation, and protected refusal diagnostics.

For the Dense-Mem delivery workflow, local execution is selective. Complete
suites, coverage, browser builds, vulnerability scans, and repository checks run
in full remote PR CI. The existing [ci-check.sh](ci-check.sh) is the expanded
repository gate; invoking the delivery workflow does not assign it to local
execution. Follow [repository policy](../AGENTS.md) and the approved test map.

### Choosing the test layer

| Behavior | Smallest useful check |
| --- | --- |
| Service or API decision | Exercise the real policy with controlled port results, including a failure. |
| Portal request and response | Assert the outgoing JSON and UI state with an HTTP fixture. For a team conflict, check that the form retains the draft. |
| Transaction or storage behavior | Select registered cases with real PostgreSQL or Redis. Include a second owner for isolation. |
| Production wiring | Exercise the installed client or browser against a disposable production image, including the registered adverse cases. |

Register Go tests enabled only by the integration tag in
[e2e-db-cases](e2e-db-cases), including tests outside files ending in
`_integration_test.go`. Give each `precheck` its [area and purpose](../architecture/capability-contracts.md#database-case-registry).
List the exact IDs before running them. An empty
selection or missing named subtest cannot establish a pass.

```bash
go -C cmd/e2e run . --phase precheck --case postgres/TestFixtureCloneIsolation --list
```

The [hosted planner](../.github/workflows/README.md#postgresql-scheduling)
owns coverage selection. Keep the original `go-packages.sh --coverage` input
stable for older trusted controllers.

### Historical PostgreSQL tests

Use the [complete v2.9.9 checkout](../migrations/postgres/README.md#historical-regressions)
for tests of old conversions. [#1188](https://github.com/markhuangai/dense-mem/issues/1188)
lists the cases, their children, the remaining fixtures and the exact replay
commands. For the database selection, copy the issue's `ids` assignment,
check `go -C cmd/e2e run . --phase precheck --case "${ids:?}" --list` against
those IDs, then execute the isolated command from the issue. Check every
expected child in Go's JSON events. A skipped child leaves the proof incomplete.
Historical timings stay in scheduling replay even after a case leaves the registry.

On main, tests that need an intermediate database build the
[fixture driver](postgres-v2-fixture.go.txt) and its
[release-specific stops](postgres-v2-stops.go.txt) once per test process.
Pass the actual target DSN, including the restored database name. The driver
checks the database and login against the open pool before running a step.
For guarded recovery, reuse the fingerprint from the original preflight.
Verify the recovered database with the current installer before discarding it.

For offline use, preload the release dependencies with Go 1.26.12 and
`GOWORK=off go mod download` in the complete pinned checkout. Use the same
isolated `GOMODCACHE` on main with `GOPROXY=off`, `GOTOOLCHAIN=local` and
`DENSE_MEM_V2_ARCHIVE_REPO` pointing to that checkout. SQL-only tests skip
the build. A missing pin, mismatched inventory or failed build stops setup.

For `identity_cleanup`, `ontology_upgrade` and `mcp_oauth`, use the default
`DENSE_MEM_CI_GO_TEST_IMAGE=golang:1.26.12-bookworm` in the dedicated E2E
environment. The controller shares the verified release objects and Go caches
between seeds in one project volume. The seed workers receive exported source
without the Docker socket or host Git credentials. Project teardown removes
the volume. The bridge pass runs just the identity seed. The released pass
runs the second seed and all five current identity checks. Only the paired
maintenance seed requires the interrupted relational database.

To replay the 24 historical SQL migration tests from #1189, run this from
the pinned checkout with disposable Docker access. Check the printed list
against the selection before running the second command.

```bash
test "$(git rev-parse HEAD)" = baeca4fab64388f9bd390ac4114de32bc4f68f51 || exit 1
ids=$(paste -sd, <<'CASES'
postgres/TestEvidenceConflictMigrationEnforcesLedgerAndRollbackBoundary
postgres/TestEvidenceFirstRememberPrimitivesMigrationEnforcesDurableContract
postgres/TestEvidenceOccurrenceMigrationBackfillPrefersCurrentSourceRevision
postgres/TestEvidenceOccurrenceMigrationBackfillsAliasesAndOccurrencesInBatches
postgres/TestEvidenceOccurrenceMigrationKeepsIndependentSourceLineagesSeparate
postgres/TestEvidenceSecurityScanPolicyMigrationPreservesEventHistory
postgres/TestIdentityBridgeBackfillsStableIDsAndLegacyGovernance
postgres/TestIdentityBridgeKeepsSSOActorTeamNeutralAcrossMemberships
postgres/TestIdentityBridgePreservesGovernanceAliasesAndSSOExternalLinks
postgres/TestMemorySpaceBackfillPreservesAppendOnlyGuards
postgres/TestOAuthProtectedResourceMigrationDefaultsDormantAndRetainsSystemRLS
postgres/TestOrganizationDirectoryIdentityMigrationSeedsConfigAndBackfillsLegacyAzureIdentity
postgres/TestOrganizationDirectoryIdentityMigrationUsesSystemRLSMode
postgres/TestPrivateMemoryAuditBackfillAssociatesMatchingCredentialRows
postgres/TestRememberAttemptDiagnosticsMigrationCopiesRetainedLegacyBytesAndHidesHashSummaries
postgres/TestRetireEvidenceDiscoveryMigrationPreservesHistoryAndGraph
postgres/TestSynchronousWriteFoundationAppendOnlyRowsAndGuardedDown
postgres/TestSynchronousWriteFoundationConstrainsReplayAndAssessmentLineage
postgres/TestSynchronousWriteFoundationRLSIsolatesProfileWritesWithinTeam
postgres/TestSynchronousWriteFoundationStoresAdditiveLineage
postgres/TestTelemetryModelPriceMigrationPreservesExistingRates
postgres/TestTelemetryPricingMigrationsCreateRatesAndMarkerUniqueness
postgres/TestTransitionalSchemaCleanupPreservesSemanticOwnersAndInstallsDirectForeignKeys
postgres/TestUsageCredentialBucketMigrationUpAndDown
CASES
)
go -C cmd/e2e run . --phase precheck --case "${ids:?}" --list
env -i HOME="$HOME" PATH="$PATH" DOCKER_HOST="${DOCKER_HOST:-}" \
  DENSE_MEM_REPOSITORY_TESTCONTAINERS=1 \
  DENSE_MEM_REQUIRE_POSTGRES_TESTS=1 go -C cmd/e2e run . --phase precheck \
  --case "${ids:?}" --timeout 45m --total-timeout 120m
```

The eleven SQL text checks run without a database or registry entry.

```bash
test "$(git rev-parse HEAD)" = baeca4fab64388f9bd390ac4114de32bc4f68f51 || exit 1
go test -mod=readonly -json -count=1 -timeout 15m -run '^Test(EmbeddingReconciliationMigrationHasOneRestartGatedBackfill|EvidenceFirstRememberPrimitivesMigrationContainsContract|OperationLogInvocationIndexMigrationContract|RememberAttemptDiagnostics(GlobalIndexes|Indexes|UnavailableCapture)?MigrationContract|RememberInvocationDiagnosticsMigrationDefinesAppendOnlyBoundedRLSStore|RememberReliabilityMigrationContainsFinalV26Contract|RememberRetryActivationMigrationContainsForwardOnlyIndexRecovery|SynchronousWriteFoundationMigrationContract)$' ./internal/storage/postgres
```

## Development E2E on GitHub-hosted runners

Repository admins can test a pushed same-repository commit before opening a PR:

```bash
gh workflow run development-e2e.yml --repo markhuangai/dense-mem --ref main \
  -f 'source_ref=<full-40-character-commit-sha>' \
  -f scenarios=synchronous_write,mcp_oauth \
  -f integration=area:topics/recovery
```

Development is optional. Supply `scenarios`, `integration` or both. The scenario
`full` is one scenario. Use `all` in either input to select its entire registry.
The integration input replaces the old shard input without an alias. Update
calling scripts and bring older branches up to date with main. An integration
request requires a classified registry even for one ID. Scenario-only requests
can use older sources.

| `integration` example | What runs |
| --- | --- |
| `area:topics/recovery` | Topics concurrency and recovery |
| `purpose:load` | Measurements and load across all areas |
| `area:topics` | All Topics tests, including server pacing |
| `topics` | Only the original Topics capability fragment |
| `area:redis,area:memory/functional` | Two disjoint selections |
| `postgres/TestFixtureCloneIsolation` | One root with all its children |

Use [registered IDs](e2e-db-cases) or the [area and purpose codes](../architecture/capability-contracts.md#database-case-registry).
Empty tokens, overlapping selections and worker numbers are invalid. Keep `all`
on its own. The [scheduler](../.github/workflows/README.md#postgresql-scheduling)
splits each group as needed. Check the summary for the group and job link.
For an assertion failure, find `postgres_failure` and start a fresh dispatch
with `integration=<case_id>`. For a timeout, inspect the last stage,
`database_batch_progress` and teardown before retrying. A started case alone
does not establish the cause.

Retain the tested source SHA, image digest, run URL/attempt, selected cases, their
results, and run-owned image-cleanup receipt. `mcp_transport_cancellation` uses
an isolated one-second `SSE_HEARTBEAT_SECONDS` interval and the provider hold
control to prove an idle authenticated POST flushes a comment before its single
terminal result, and that disconnect still cancels work with correlated logs.
A passing build alone does not
prove execution. Follow the delivery workflow's timeout investigation and retry
rules; do not substitute local full CI when the remote route fails.

### Native-width embedding transport regression

The registered `synchronous_write_telemetry_disabled` production scenario also
enables native-width embeddings (`ai.embedding.omit_dimensions`). Its existing provider fixture rejects
any received `dimensions` member and forwards successful requests to the configured
real embedding upstream. The discovered `embedding_native_dimensions` case proves
MCP Remember, usable Recall with a successful query embedding observed by input
hash, and wrong-width rejection with zero canonical publication. It also checks
the protected operator attempt retains the omitted field, HTTP status, and actual
rejected response width. The ordinary `synchronous_write` scenario retains explicit dimensions.
Both `scripts/e2e.sh synchronous_write_telemetry_disabled` and the Development E2E
workflow's `synchronous_write_telemetry_disabled` selection run this case through
the host controller. Hosted receipts must identify the source and image digest.

### Two-host team transfer

The exclusive `team_transfer` scenario runs two copies of the same candidate
image with independent PostgreSQL, Redis and credentials. Its destination uses
an internal test network with a disposable trusted CA and a transfer-only TLS
ingress at `source.transfer.test`. The production HTTPS and address checks stay
enabled. The fixture checks DNS, routes, network membership and host-port
isolation before traffic. Embeddings are deterministic and never forwarded to
an upstream provider in this scenario.

Desktop and mobile portal flows require explicit selection, compatibility
review, complete-scope confirmation, a separate pause and final handoff. The
ingress holds and interrupts a full encrypted reply while both portals are
closed. Safe source and checkpoint logs identify the retried ordinal. Private
run-owned fixture files stay in the scenario container and are removed after
verification. Hosted receipts must include the exact source, candidate digest,
both browser projects, registered PostgreSQL cases and cleanup outcome.

### Guided onboarding

The exclusive `onboarding` production scenario starts with required settings
and no seeded team. A separate startup check rejects missing required settings.
The normal candidate keeps structural readiness through a deterministic
provider failure, complete repairs, explicit retest and existing administration.
Chromium and Pixel 7 exercise the mounted Connect dialog, exact default and
named addresses, direct key and OAuth, rejected settings, copy fallback,
access denial and unchanged credential and memory state.

The installed Node SDK checks discovery and a single private inventory page.
Separate explicit writes check deduplication, provenance, Recall, Trace,
isolation and replay. The installed ADK example runs twice with a named
OAuth grant and must leave one event and one occurrence. Run `python_client`,
`google_adk_memory` and `langchain_retriever` for the remaining installed
wheel cases, and `mcp_sdk_transport` and `mcp_sdk_parity` for protocol coverage.

Record each selection, tested source, hosted image digest, browser outcomes
and teardown. Keep provider payloads in the private controller. The reporter
emits bounded stage results without screenshots, traces or client output.
No evaluation is part of setup validation.

## Pull-request validation

Main-targeting PRs retain the repository's configured review-first policy.
After current-head reviews and CodeQL are clean, an authorized
`deploy-test-image` request queues the remaining validation for that commit.
The controller checks approval and source freshness again at admission. Two
complete validations run at a time, with the longest independent scenarios first.
Required final results include `Repository CI`, `CodeQL`, `CodeQL analysis`, and
`Production image E2E`; pending, absent, or skipped required results do not pass.
Both standalone portal browser suites and resource reporter regressions are
included. See the [workflow guide](../.github/workflows/README.md#approved-pr-validation-queues)
for queue limits, recovery and automatic prerelease validation.

Fork contributors use their own Cloudflare credentials and the trusted preview
receipt through the Contributor fork E2E request workflow. Follow its current
inputs and [development guide](https://markhuang.ai/docs/dense-mem/guides/development-and-testing#h-fork-pull-request-validation).
Never place credentials in inputs, PR comments, or committed files.

## Evaluation and migrations

- The [evaluation guide](../tests/eval/README.md) covers building public
  PostgreSQL seeds with local Docker and scoring them on GitHub-hosted runners.
- [verify-v3-installer.sh](verify-v3-installer.sh) uses isolated Docker
  services and pinned Git and image identities. Run `bash scripts/verify-v3-installer.sh archive`
  to rehearse guided v1 conversion, released v2.8.0, offline restore and
  v2.9.9. Run `bash scripts/verify-v3-installer.sh candidate origin/main`
  from a clean task checkout to check amd64 production layers,
  compare production bytes, exercise both entry paths and RC.6–8 upgrades, test rejection and
  verify recovery. The candidate run includes the archive rehearsal.
  See [the migration guide](../migrations/postgres/README.md#v3-installer)
  for authority, maintenance and future schema changes.
- [new-postgres-migration.sh](new-postgres-migration.sh) creates ordered
  migrations under the [release directory policy](../migrations/postgres/README.md).
- [check-postgres-migrations.sh](check-postgres-migrations.sh) compares
  deployed history against the supplied base. It shares the
  [verified v2 archive](../migrations/postgres/README.md#historical-regressions)
  with historical fixtures and the installer rehearsal.
- [static-analysis.sh](static-analysis.sh): Go static analysis and duplication
  checks, assigned to remote full CI during delivery.

## Documentation branches

Feature PRs target `main`. Link an affected documentation PR targeting
`docs-source`, or explain why the site needs no update. Update file-specific
instructions in their owning directory guide. See the
[documentation delivery policy](../.github/workflows/README.md#publish-documentation).

## Evidence inventory regressions

The [Recall PostgreSQL catalog](e2e-db-cases/recall.json) registers the current
Evidence inventory cases. They prove pagination and canonical visibility through
real PostgreSQL without a provider. The production `space_aware_recall`
scenario checks the public MCP inventory contract. The [Recall guide](../internal/recall/README.md)
owns input, output and continuation semantics.
