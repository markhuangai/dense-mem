---
title: "Development And Testing"
permalink: "/Development-And-Testing/"
legacy_source: "Development-And-Testing.md"
workflows: ["contribute","evaluate"]
---

# Development And Testing

Follow the current module and toolchain files and browser manifests. For non-trivial changes, identify the decision owner, check for reusable code and dependencies, and cover supported success and an adverse case. [Code Ownership And Design Review]({{ '/Architecture/#code-ownership-and-design-review' | relative_url }})

## Deployment reference drills

The scenarios below are **proposed and unregistered**. They have no passing evidence. Use an authorized disposable environment, a cost ceiling and an owner. Record exact branch and merged main SHAs in separate runs. Review the [deployment design]({{ '/Cloud-Deployment-References/' | relative_url }}) before provisioning.

| Future scenario | Prerequisites and platform-specific assertions |
| --- | --- |
| `helm_multi_replica` | Disposable enforcing cluster, supported external PostgreSQL with vector and pgcrypto, TLS Redis, existing Secrets, controller, actual chart and production digest. Reject missing Redis for multiple replicas, invalid endpoints, inline credentials and local overlap. Check schema, packaging, rendered objects and restricted pod admission. Use release names `null` and `true` and verify names, selectors and references remain matching strings. |
| `gke_reference` | Dedicated project, Secret Manager and GKE identity. Verify secret denial for unrelated workloads, private Cloud SQL restore and new CA, all Memorystore roots and an owner-bound ADK session. Reject another owner and Google ID tokens. |
| `eks_reference` | Dedicated account, private API role and scoped IRSA. Verify immediate startup isolation in strict mode, RDS snapshot/PITR restore, ElastiCache dual-token rotation, synchronization and new connections accepting only the new token after retirement. |
| `aks_reference` | Dedicated subscription and group. Confirm NoCluster availability and private endpoint DNS. Require blocked access to Azure IMDS from application pods while the federated reader can sync runtime secrets and cannot read DBA credentials. Test PostgreSQL restore. On images with the [issuer change]({{ '/Operations-Runbook/#mcp-oauth-connections' | relative_url }}), sign in through Entra in the browser, select a team and exchange the code with Dense-Mem using PKCE. Verify that MCP rejects direct Entra access and ID tokens. Check that expired entitlements and inactive memberships deny access. |

1. Review formatting, static security, OpenTofu validation and a private plan for identity, public exposure, retention and encryption. Check that state, output, user data, release history, diagnostics and manifests contain no operational credentials. Compare costs and quotas against the approved budget. Provision only within the authorized scope.
2. Onboard through private Control. Exercise Dense-Mem OAuth and API-key authentication with multiple replicas. Use authenticated tool discovery, Remember, session submission and status where enabled, Recall and Trace. Verify original Evidence and owner provenance. Deny cross-team reads and mutations. Verify real model, vector and migration compatibility.
3. Check source addresses, spoofed forwarding headers, protected metrics with valid and invalid tokens, and denial of Control administration with the scrape token. From outside, require failure for Control, metrics, probes, SCIM and transfer on every public listener. On 80 allow only a current challenge, deny application paths and stale challenges, then renew and verify the served certificate.
4. Exercise connection loss, Redis interruption, database failover and pod and node replacement during in-flight requests and streams. With one of two pods unavailable, verify the remaining pod stays in routing. Simulate loss of capacity during drain and a refused eviction separately. Verify immediate restoration of the healthy pod to both Services and the gateway. For a successful replacement, verify withdrawal before eviction and continuous service from other healthy replicas. Require terminal success or replay the unchanged request and key after an unknown outcome. Confirm exactly one publication. Stop on ambiguous drain or local-process overlap.
5. Exercise previous-to-current **offline** version change, interrupted migration and resume, verified isolated restore and compatible rollback before new writes. Reconcile history, receipts, RLS and search. After writes resume, demonstrate forward recovery.
6. With telemetry off and DEBUG enabled beforehand, trigger an admitted provider failure in isolation. Collect protected console output from every affected pod before renewal. From logs alone, follow trusted team, profile, request, operation, model, settings, attempts, timings and terminal failure to the cause and corrective action. Group each request and response by attempt, join zero-based chunks in order, check count and SHA-256 of the complete protected bytes. Flag missing indices, interrupted, unavailable, truncated or mismatched captures. Check configured operational and request credentials including serialized forms, exact admitted noncredential text and content-free initial security rejection. Keep raw logs private. See [diagnostic capture](https://github.com/markhuangai/dense-mem/blob/main/internal/observability/diagnostic_capture.go).
7. Retain sanitized commit, digest, configuration, version, timing, denial and recovery receipts. Keep secrets, raw request bodies and private infrastructure identifiers out of public reports. Obtain separate permission for [guarded retirement]({{ '/Cloud-Deployment-References/#retirement' | relative_url }}). Reconcile leftovers and costs.

The Helm performance smoke and any required larger comparison remain outstanding. Each cloud needs a deterministic 1k comparison before production-suitability claims. Evaluation requires separate authorization and the supported hosted workflow. Neither documentation checks nor ordinary CI proves a live drill.

## Change Workflow

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart LR
  Inspect["Inspect source"] --> Prove["Prove behavior"]
  Prove --> Change["Edit one owner"]
  Change --> Focus["Focused checks"]
  Focus --> Review["Current-head review"]
  Review --> Integration["Full CI and E2E"]
```

Keep unrelated worktree/staged changes intact. Reuse existing owners rather than adding duplicate defaults, validators, or wrappers. Similar syntax is not sufficient evidence of shared policy.

## Local Checks

From the application repository:

```bash
go test ./internal/remember/... ./internal/recall/... ./internal/tools/registry/... -count=1
npm test --prefix web
```

The repository script `./scripts/ci-check.sh` lists the expanded Python, browser, proxy, Go, static analysis, and coverage checks. During Dense-Mem delivery, run the assigned focused checks locally. Full suites and coverage run through remote PR CI after the review phase.

## PostgreSQL And Production-Entry Tests

| Behavior | Required proof |
| --- | --- |
| Domain validation and deterministic policy | Real logic at its owning boundary. |
| RLS, SQL constraints, migrations, transactions, locks, idempotency, pgvector, concurrency | Real PostgreSQL/service integration tests. |
| New/changed supported public behavior | Positive and distinct adverse production-entry cases. |
| Retrieval quality, placement, ranking, assessment, embeddings, search documents, or performance | Functional regression tests. Support quality claims with [explicitly requested live measurements]({{ '/Evaluation/#change-gate-and-artifacts' | relative_url }}). |
| Documentation-only changes | Source/example/link/diagram validation; no new runtime E2E scenario solely for prose. |

Register every Go test enabled only by the integration tag under `scripts/e2e-db-cases/`, regardless of the test filename. Native capability adapters own their fixtures. Use the registered scenario or corresponding remote PostgreSQL tests; mocked method calls do not prove database guarantees.

```bash
scripts/e2e.sh synchronous_write_primitives
scripts/e2e.sh session_ingest
scripts/e2e.sh ontology_management
```

The [scenario registry](https://github.com/markhuangai/dense-mem/blob/main/scripts/e2e-scenarios.json) owns selections. Remote proof must name source SHA, image digest, selected tests and scenarios, and run URL. A passing run proves its exact source, not later worktree edits.

### Guided Onboarding Proof

Run the exclusive [onboarding scenario](https://github.com/markhuangai/dense-mem/blob/main/scripts/README.md#guided-onboarding) from the exact application revision under test. Use a disposable Docker controller and private test configuration. Onboarding uses synthetic identities, deterministic provider responses and loopback OAuth. The direct-setup checks below apply to builds with [#1193](https://github.com/markhuangai/dense-mem/issues/1193). The [Quick Start baseline]({{ '/Quick-Start/#1-pin-deployment-inputs' | relative_url }}) predates this scenario.

```bash
node scripts/e2e-scenario-registry.mjs --scenario onboarding
DENSE_MEM_E2E_ENV_FILE="${verified_test_env:?select the private test environment}" scripts/e2e.sh onboarding
```

When container checks run in GitHub instead, use the authorized production-image E2E on the reviewed head and record its run URL, exact source SHA, immutable candidate image digest, scenario selection, and teardown result. A green parent job without the named assertions is not proof.

| Gate | Evidence to look for |
| --- | --- |
| Fresh start and repair | The server rejects missing mandatory settings separately. A valid startup has no seeded team or keys. On a deliberately incompatible structured reply the real validator exhausts its bounded repair; the operator corrects the test provider fixture, retests explicitly, and structural readiness stays unchanged. No provider request on a checklist read. |
| Authenticated setup | Existing Control, manager, member and employee paths behave as their roles allow; the correct key/grant/resource works and a mismatched one does not. Require the registered `http/TestOnboardingIsolationIntegration` PostgreSQL case, including isolation between owners within a team. |
| Direct connection | Chromium and Pixel 7 exercise exact mounted URLs, named addresses, invalid settings, unavailable setup, copy fallback and denial. Connect leaves credentials and memory unchanged. The installed Node SDK uses authenticated discovery and a single private inventory read. |
| Explicit writes and adapters | Verify distinct attempts and exact occurrences on duplicate Remember, session provenance, no-memory replay, Recall to Trace and repeated ADK intake with a named grant. Run `python_client`, `google_adk_memory`, `langchain_retriever`, `mcp_sdk_transport` and `mcp_sdk_parity` separately. |
| Diagnostics and cleanup | Use isolated deterministic structured/embedding transport, test identity provider and loopback OAuth. Correlate protected logs from failure through the separate successful retest. Keep credentials and private bodies out of public outputs, screenshots, videos and traces. Check run-owned files and containers are removed, including on failure. |

Passing the selected scenario is not the release gate. Require applicable current-head review, CodeQL, Repository CI and Production image E2E; verify the separate docs-source PR’s **Documentation site** check. After the app merges, verify a fresh exact-source run, the containing release/image and package provenance, then the docs sync receipt and live guide links before claiming availability. This guide states what to verify, not that a candidate has passed, shipped, or been deployed. See [documentation publication]({{ '/Documentation-Maintenance/#publish-and-recover' | relative_url }}).

### Evidence-led Recall proof

For [#1080](https://github.com/markhuangai/dense-mem/issues/1080), run the
assigned static, focused race and Node checks locally after independent audit.
The disposable application-role PostgreSQL cases and four production-entry
scenarios run through GitHub validation on the same pushed source and preview.
Require exact case selection, a terminal pass for each named case and subcase,
matching `database_batch_progress` and owned teardown. A green job or aggregate
alone does not show that each assertion ran.

Read the `decision_providers`, `space_aware_recall`, `memory_space_isolation`
and `mcp_oauth` receipts. The positive case adds a previously absent supporting
passage to a full result. Adverse cases use namesakes, other owners and teams,
exclusions and filters, and a delayed provider while a grant or Evidence
changes. Exercise real authenticated MCP and PostgreSQL, including the built-in
OAuth grant, and check that no application transaction stays open across the
provider wait. Verify that stale results do not appear in the response or
progress messages. Keep the browser and database assertions and the ordinary
off-path cases.

Deterministic Decision and generator fixtures exercise the real validation
and authorized retrieval paths with the same ordered choices. They are not
live model measurements. Full Repository CI, CodeQL and Production image E2E
remain required. A separate [hop measurement]({{ '/Evaluation/#evidence-led-hop-trial' | relative_url }})
requires its own explicit manual request after final validation; it is not a
CI job or merge gate.

## Behavioral Acceptance

| Path | Include an adverse case |
| --- | --- |
| Remember | Retired/unknown fields, security rejection, invalid complete assessment, provider/embedding failure, unchanged replay, changed-key payload conflict, and bounded request-isolated progress before the terminal response. |
| Session intake | Changed event, exact Unicode/whitespace offsets, prior-context exclusion, explicit empty extraction, and private erasure fences. |
| Recall/topics | Private/team isolation, unavailable or stale topics, direct membership without descendant expansion, and visible optional degradation. |
| Lifecycle/conflicts | Different owners, stale versions/revisions, exact conflict positions, and rollback preserving source history. |
| Trace | Unauthorized targets, bounded history/content, canonical hashes, and explicit omissions. |

Isolation-sensitive cross-profile behavior needs real A/B/C actors, including different read-visible and mutation-owning profiles.

## Staging Validation

| Path | Verification boundary |
| --- | --- |
| Prerelease rehearsal | After `classify-release` confirms a releasable commit is the latest `main` head (skipping stale `main` heads cleanly without recording a `no-release` decision so preview retention is preserved), `staging-migration-rehearsal.yml` authorizes the exact 40-character same-repository commit on `ubuntu-latest` and delegates to the host `rehearsal-db.sh`. That helper clones the sanitized plain-`ext4` physical base into a disposable ephemeral PostgreSQL 18 container (`127.0.0.1:15434`) with a per-run `denseMemService` password, runs `TestStagingMigrationRehearsal`, and destroys the container and clone on exit without stopping or mutating persistent `pgvector-stage` (`15433`). |
| Pre-merge rehearsal dispatch | Repository owner `Z-M-Huang` can dispatch **Staging migration rehearsal** from `refs/heads/main` with an optional same-repository `revision` (branch, tag, or proven commit SHA; empty defaults to `main` `HEAD`) to rehearse migration changes against production data before merging. The `authorize` job rejects non-owner dispatches, non-`main` workflow refs, `refs/pull/*`, ref metacharacters, and unproven fork commits before the self-hosted runner executes. |
| Rehearsal checks and fingerprinting | `TestStagingMigrationRehearsal` checks `(*Migrator).HasPending` (read-only on fresh databases, excluding maintenance-only retirement migrations) and skips redundant before/after Evidence table scans when no runtime migrations are pending while still executing `RunUp`, `ValidateStartupMigrationState`, `CheckPGVectorExtension`, and Evidence-only catalog verification. When migrations are pending, per-table streaming SHA-256 fingerprinting verifies retained Evidence without hitting PostgreSQL's 1 GB `jsonb_agg` limit. |
| Deploy staging | The manually installed host helper `deploy-staging-copy.sh` holds `state/stage.lock`, restores persistent `pgvector-stage` (`15433`) through physical-base `sync.sh`, migrates with the pinned image, runs read-only checks on `15433`, and starts that image. Follow [Operations Runbook]({{ '/Operations-Runbook/#staging-deployment' | relative_url }}). |
| Repository checks | Exercise image/source/digest policy, `authorize` rejection/resolution rules, `HasPending` PostgreSQL integration coverage, and real PostgreSQL migration preservation. Live host-helper installation and execution require their own evidence; merged source changes take effect on the staging host only after the host scripts and updated `pgvector-stage` Compose layout are deployed there. |
| Evidence-only cutover | Cover reset counts, retained Evidence, holds, unexpected dependencies, rollback, saved controls/accounting, enabled/paused rebuild, private/generation isolation, and skipping an already-applied migration. |

Record exact source, image digest, scenario selections, and outcome. A successful rehearsal does not establish a running application or completed background organization rebuild.

## Python Package And Frameworks

```bash
bash packages/python/scripts/check.sh
scripts/e2e.sh python_client
scripts/e2e.sh google_adk_memory
scripts/e2e.sh langchain_retriever
```

The package check builds reproducible wheel/sdist artifacts, verifies installed-core/extra behavior, types, audit/SBOM, and existing tests. The Python matrix script covers supported Python versions and minimum/latest compatible MCP SDK. Use a fresh ignored output directory for retained artifacts.

Release verification installs one reproducible stamped wheel in all five slim
environments. It can reuse a passing main functional suite only when the exact
source, normalized package contents, tests, policy, image, interpreter, tools
and resolved dependencies match. Missing proof or changed inputs rerun the
affected tests. Host checks, security scans, installation checks and exact
wheel and source archive verification still run. Conflicting release identity
or altered proof blocks publication.

Runnable examples are under `packages/python/examples/`. They require the documented endpoint/token and retained operation identity. Runtime use belongs to [Framework Integrations]({{ '/Framework-Integrations/' | relative_url }}).

Python publication follows the shared `vX.Y.Z` / `vX.Y.Z-rc.N` server release identity and trusted merged source. Never overwrite a published version. Workflow provenance and artifact checks remain publication gates; an implementation or fixture pass does not establish that a package has been published.

## Review And CI Phases

The two full repository checkpoints cover the reviewed PR and the combined
revision on `main`. With `REVIEW_GATED_CI=true`, the PR author and source
determine when the expensive checks start.

| Trigger | What runs | What it proves |
| --- | --- | --- |
| Owner opens or updates a PR | Reviews and CodeQL | Reviewers inspect the current change and code scanning checks for security defects. |
| Another same-repository author opens or updates a PR | Reviews, CodeQL and ordinary CI | Policy and workflow tests, Go, browser, proxy, Python, migration history and instrumented service checks run automatically. |
| A fork opens or updates a PR | Reviews and CodeQL, subject to GitHub approval | An admin must authorize repository CI and image tests. Fork execution stays isolated. |
| An admin applies `deploy-test-image` to the current revision | Missing repository checks, real service cases, a trusted preview and the full production-image suite | Server startup, permissions, browser actions, MCP writes, failure recovery and cleanup work together. A new commit needs a new request. |
| A PR merges into `main` | Fresh repository CI and CodeQL | The combined changes pass together. A newer admitted push cancels the older automatic CI job. |
| A successful current main revision qualifies for a prerelease | Stamped image tests, migration rehearsal and package verification | The selected release files and image work with the validated source. |
| Stable promotion | Verify existing image digests and the stable Python package when applicable | The release uses the approved artifacts and checks exact publication bytes. |

For example, a team creation test exercises service decisions and maps a
duplicate to a conflict. A browser test checks the submitted JSON and retained
draft on conflict. A real database test proves case-insensitive uniqueness.
Onboarding then checks a successful request and verifies that an unauthorized
request creates no team.

Record `reviews_clean` for the current owner head before requesting validation.
Only the exact trusted awaiting-approval statuses may be deferred. Require
successful Repository CI, CodeQL, CodeQL analysis and Production image E2E
on the final head for `automation_clean`. A changed head invalidates prior
validation. Follow the [review rules](https://github.com/markhuangai/dense-mem/blob/main/AGENTS.md).

For overlapping merges, migration validation checks both the immediate parent
and the combined changes since the prior successful main revision. When that
revision is retried, migration history can still use the earlier successful
attempt after verifying its aggregate and migration jobs. A new release still
requires current successful checks. If GitHub
cancels the newest run out of order, verify the SHA still equals the tip and
use **Re-run all jobs** on its CI Push. Missing frozen evidence requires
operator reconciliation. Never use a canceled result for a new release.

Approved full validation requests enter two native queues after the trusted
controller consumes the request for the current commit. Admission checks approval,
source, current main and status ownership again. CodeQL and other authors'
automatic ordinary CI continue independently. The complete required checks,
real PostgreSQL cases, coverage and production scenarios remain mandatory. Both
standalone portal suites also run on desktop and mobile Chromium.

Administrators retain their merge bypass. Automatic prereleases validate the
combined main revision after its CI passes, including full production-image E2E,
CodeQL, migration rehearsal and five parallel stamped Python cases.
The tested production image is published by digest before the public GitHub prerelease.
Future notes include every merged PR since the last fully successful automatic
prerelease, oldest first. Failed attempts carry forward, and historical notes stay
unchanged.

For an interrupted automatic publication, retry failed jobs in the original run
while its one-day OCI candidate artifacts remain valid. This reuses the successful
producers and their exact tested bytes. A full rerun with an incomplete reserved
tag stops before rebuilding, including after main advances. Expired proof and
conflicting published bytes require operator reconciliation.

PR previews stay in `ghcr.io/markhuangai/dense-mem-preview`. Candidate layouts are
same-run Actions artifacts accessible to repository readers. See the
[workflow guide](https://github.com/markhuangai/dense-mem/blob/main/.github/workflows/README.md#approved-pr-validation-queues)
for queue capacity, recovery, publication and cleanup rules. This describes the
[application change](https://github.com/markhuangai/dense-mem/tree/70a4020403d98e40d82ef7da651df4dcfc69639e).
Its PR checks prove source behavior. Merged workflow runs establish rollout.

## Data, Migrations, And Artifacts

Deployed migrations are immutable. Add an ordered migration with lock/rewrite analysis, RLS impact, constraints, recovery, and required PostgreSQL tests. The [schema migration rules]({{ '/PostgreSQL-Cluster-Safe-Schema/#migrations-and-proof' | relative_url }}) identify the exact approved Evidence-only cutover hash transition. Stop incompatible writers before destructive boundaries.

Generated seeds, downloaded data, runtime databases, full runs/comparisons, and protected captures stay ignored. Keep reproducible generators, locks, scoring/validation, and required safe fixtures. Only the latest overall measured result belongs in `tests/eval/baseline.json`; keep limitations and unavailable measurements intact.

## Remote Development Tests


Commit and push a worktree branch, then open **Actions → Development E2E → Run
workflow**. Select `main` for the workflow and enter the branch or full commit
SHA in `source_ref`. This route requires repository-admin permission and works
before a pull request exists.

Development is optional. Use the form from `main` to check availability.
The grouped selection described here applies once the trusted workflow shows
`integration`. Selecting a feature branch in `source_ref` does not upgrade
the workflow. The previous shard input has no alias after cutover. Update
scripts to use `integration` and bring older test branches up to date with
`main`. Integration requests require a fully classified case registry.

Use `scenarios` for [production-image scenarios](https://github.com/markhuangai/dense-mem/blob/main/scripts/e2e-scenarios.json)
and `integration` for Go integration tests with disposable services. Supply
either input or both. Scenario-only requests do not require classification.
Use `all` by itself in either input to run that entire group. The scenario
`full` runs Evidence lifecycle, telemetry and portal coverage.

For example, run only Topics concurrency and recovery checks on a pushed branch.

```bash
gh workflow run development-e2e.yml --ref main \
  -f source_ref=issue/my-change \
  -f integration=area:topics/recovery
```

| Integration selection | What runs |
| --- | --- |
| `area:topics` | Topics across packages, including server pacing |
| `topics` | Only the original Topics capability fragment |
| `purpose:load` | Measurements and load across areas |
| `area:redis,area:memory/functional` | Redis coordination and functional memory writes and sessions |
| `postgres/TestFixtureCloneIsolation` | One test including its required children |

See the [area and purpose codes](https://github.com/markhuangai/dense-mem/blob/main/architecture/capability-contracts.md#database-case-registry)
and [registered test IDs](https://github.com/markhuangai/dense-mem/tree/main/scripts/e2e-db-cases).
Separate disjoint selections with commas. Repeated or overlapping cases,
numbered parts and empty groups are rejected before the image build.

The workflow resolves one commit and builds one native production image in
the dedicated `dense-mem-e2e` GHCR package. Production scenarios use the
candidate digest. Integration jobs run the selected source in a pinned Go
image. Each job names its area and purpose. A suffix such as `1/2` identifies
a part when the group needs multiple jobs. The scheduler targets 22 minutes
including setup and runs up to seven integration jobs at once. Execution stops
at 27 minutes to leave cleanup time within each 30-minute job.

The summary records the SHA, digest, selections and verified group results.
Follow the job link for a failing group. For a Go assertion, use the root
ID in `postgres_failure` even when a child failed. For example, request
`-f integration=transfer/TestTeamTransferImportedAccessDenials` on a fresh
dispatch. If the deadline expired, check the last stage and
`database_batch_progress` before attributing a failure to a test. Inspect the
matching **Clean development E2E images** run as well: it removes eligible owned
images after completion, including failures and cancellations. GitHub prevents
deleting a package's final version, so cleanup retains that verified completed
image and reports its version, digest, and run identity. An hourly sweep recovers
missed cleanup and preserves active runs or unexpected image ownership.

Start a fresh dispatch for retries. Each privileged job rechecks the acting
accounts and rejects job reruns, which can reuse cached authorization or an
image that has already been deleted.
Successful remote results can satisfy the corresponding focused E2E and real
PostgreSQL checks for their exact commit. Keep lightweight local checks and
attach the run URL and summary to the PR. Every PR still requires its current-head
full production-image E2E gate through the ordinary validation route.

New manual workflows become dispatchable after their workflow files reach the
default branch. Live rollout must verify E2E-only, PostgreSQL-only, combined,
failed, and cancelled runs together with GHCR cleanup.

For a review-gated owner PR, `deploy-test-image` starts one full PostgreSQL
plan alongside the preview build. Eligible tests run once and provide both the precheck result and
coverage. These include team service, heading and migration recovery cases.
Use unit tests for input and policy errors. Use real PostgreSQL for row-level
security, constraints, rollback and recovery. Timing and lock checks keep
their dedicated runs.

For other authors in the same repository, automatic CI runs the instrumented
tests first. After approval, the image workflow runs the remaining prechecks
when it can verify those results for the same PR, commit and trusted workflow
revision. Otherwise it schedules all prechecks. If the earlier results change
after scheduling, request fresh validation.

Each of five statement coverage gates must exceed **90% before rounding**.
CI checks historical Go, shipped Go, web, the MCP proxy and installed Python
separately. Shipped Go includes startup and adapters in the production server
on Linux amd64 and arm64. Each Python environment includes all shipped modules, even those
that its tests never import. A high score elsewhere cannot offset a failure.

The image gate also requires the preview scenarios and cleanup. After merge,
a fresh main CI result must pass before automatic prerelease builds. Each
candidate still runs its image checks. See [PostgreSQL scheduling](https://github.com/markhuangai/dense-mem/blob/main/.github/workflows/README.md#postgresql-scheduling).

Repository admins can benchmark changes to CI/E2E workflows before merge using
`production-image-e2e.yml` on their own current PR branch with `pr_number`.
The initiator and current trigger must both have repository-admin permission.
Manual prechecks, database jobs and scenarios recheck the accounts on reruns.
The manual trial requires the trusted preview receipt and runs candidate shared
CI with the full PostgreSQL plan alongside all registered scenarios. It does not replace
the normal required PR checks. Record the exact source SHA, image digest,
workflow attempt, preview-build duration, queue and execution times, and cleanup
results; accept the latency change only when all execution jobs finish below
30 minutes and the trial plus preview-build allowance finishes within 60 minutes.


## Fork Pull-Request Validation


Public fork PRs use contributor-owned Cloudflare credentials for production
E2E. The upstream repository never forwards its Cloudflare token to a fork.

1. In your public fork, enable Actions and configure the repository variable
   `CLOUDFLARE_ACCOUNT_ID` and secret `CLOUDFLARE_API_TOKEN`. The token needs
   Workers AI access. Keep the token out of workflow inputs and PR comments.
2. Ask a repository administrator to apply `deploy-test-image` to the upstream
   PR. After the preview finishes, its comment contains the approved source
   SHA, image digest (in `ghcr.io/markhuangai/dense-mem-preview`, requiring
   public package visibility for fork pulls), preview run ID/attempt, and
   trusted upstream revision.
3. In your fork's Actions page, manually run **Contributor fork E2E request**
   on the branch at that exact PR head. Enter the upstream PR number,
   `source_sha`, `preview_run_id`, `preview_run_attempt`, and `trusted_revision`
   from the current preview receipt. The workflow must already be present on
   your fork's default branch for GitHub to offer manual dispatch.
4. Keep the PR head unchanged while every registered scenario and required PostgreSQL
   precheck, rootless-controller checks, and cleanup finish. The upstream
   verifier waits up to 120 minutes and automatically verifies the signed
   receipt before reporting `Production image E2E` success.

The trusted upstream workflow signs in a separate job that runs no candidate
code and receives no Cloudflare secret. Verification binds the signer revision,
PR head, image digest, both run attempts, and complete results. Missing
credentials, failed/skipped jobs, forged signatures, stale approvals, and
timeouts fail validation. If the head or approved upstream workflow changes,
request a fresh administrator-approved preview and start its matching run.
Same-repository PRs retain the ordinary production E2E route.

Issue #508's live public-fork acceptance run is deferred by maintainer direction.
Signed-fixture, receipt-policy, and workflow tests cover the bridge locally and
in CI; they do not establish that live fork acceptance has completed.


## Documentation Changes

The [scripts guide](https://github.com/markhuangai/dense-mem/blob/main/scripts/README.md) identifies executable entry points. Feature PRs update affected directory guides and link a companion PR targeting `docs-source`, or explain why the site needs no update. [Documentation Maintenance]({{ '/Documentation-Maintenance/#repository-documentation-and-publication' | relative_url }}) owns branch, publication, and recovery instructions. Site PRs run the documentation check. Feature PRs run the applicable product review and CI gates on `main`.
