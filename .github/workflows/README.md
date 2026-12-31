# GitHub Actions workflows

## Find a workflow

| Task | Entry point | Shared work |
| --- | --- | --- |
| Validate changes | `ci-pr.yml` for PRs, `ci-push.yml` for pushes to `main`, and `codeql.yml` for code scanning. The PR review process follows the code review rules in [AGENTS.md](../../AGENTS.md#code-review-rules). | `ci-shared.yml` owns the repository and browser checks. |
| Validate a preview or a pushed development commit | `pr-test-image.yml` owns the admin preview request, publishes `test-<PR>` previews to `ghcr.io/markhuangai/dense-mem-preview`, and reports merge checks. Use `development-e2e.yml` for selected tests on a pushed SHA. Contributors run `fork-e2e-request.yml` in their forks. | `production-image-e2e.yml` runs the full matrix or an authorized manual trial. `fork-e2e.yml` verifies contributor approval and signs the fork receipt. Both and Development E2E call `production-e2e-scenario.yml`. |
| Clean temporary images | `pr-image-cleanup-request.yml` records a manual cleanup request for `dense-mem-preview`. `pr-image-cleanup.yml` consumes it and handles PR-close, prerelease completion, and scheduled cleanup of `dense-mem-preview`. `development-e2e-cleanup.yml` handles completed development runs and its recovery sweep. | The cleanup workflows own distinct packages (`dense-mem-preview` vs `dense-mem-e2e`) and verify run or PR ownership before deletion. |
| Run evaluation | On explicit request, manually dispatch [Run evaluation](../../tests/eval/README.md#run-an-evaluation) with a Dense-Mem preview, prerelease or release tag. | Both answer modes share the first Recall on every image. Fixtures remain synthetic. |
| Refresh evaluation seeds | `refresh-evaluation-seeds.yml` follows stable image promotion and GitHub Release creation on main. | The [seed publisher](../../tests/eval/README.md#stable-seed-refresh) shares a queue with stable image promotion and GitHub Release creation. Migrations run outside the queue. |
| Release and deploy | `release-rc.yml` follows successful main CI, verifies the combined revision and its stamped production candidate, and skips stale heads without marking `no-release`. Use `start-prerelease.yml` to start a release line, `release.yml` for stable promotion, and `deploy-stage.yml` for staging deployment. | `publish-image.yml` builds the production prerelease image. `publish-python.yml` verifies package artifacts and supports manual recovery. `staging-migration-rehearsal.yml` authorizes the target revision on `ubuntu-latest` (supporting `release-rc.yml` and owner-dispatched same-repository revisions from `main`) and requires the resolved commit to include the [ephemeral rehearsal cutover](https://github.com/markhuangai/dense-mem/commit/71ff70d3c6c9f60d86250e7c1968d4066b9564f7) before scheduling the self-hosted job. It runs the rehearsal via the host `rehearsal-db.sh` on a disposable ephemeral PostgreSQL copy (`127.0.0.1:15434`) cloned from the sanitized physical base, leaving persistent `pgvector-stage` (`15433`) untouched. |
| Publish documentation | Merge a checked documentation PR to `docs-source`. | `content.markhuang.ai` syncs the structured source to the documentation site. |

Interrupted automatic prerelease publications must retry only failed jobs in the original
run, preserving its successful candidate producers and test receipts. OCI
candidates are retained for one day. If the reservation job fails after pushing
the tag and the same CI Push run is rerun, retrying that job requires the tag
to match the exact source and both the original and latest CI attempts to
pass verification against the same PostgreSQL plan. New reservations require
the latest attempt. Retrying only failed publishers reuses the successful
reservation without rerunning its CI checks. A full rerun encountering an incomplete
reserved tag fails before rebuilding, including after main advances. Expired
proof or conflicting published bytes requires visible operator reconciliation;
neither permits replacement under the reserved tag.

## Manual dispatch permissions

GitHub requires write access to dispatch or rerun a workflow. A rerun uses the original actor's token privileges. Where the table requires admins, `dispatch-admin.cjs` verifies the effective repository permission of the initiator and current trigger before privileged work. A missing identity or failed lookup blocks admission. Check the `dispatch_permission` event for the failed role and reason. The selected workflow revision must itself be trusted. A check inside a branch cannot protect against changes to that branch's workflow.

| Workflow | Initiator and rerun | Workflow and source constraints |
|---|---|---|
| `development-e2e` | Admins, fresh dispatch only | Main policy resolves a pushed branch or commit in this repository. |
| `production-image-e2e` | Admins, including selective retries | Own open PR branch at the current head, matching preview receipt and trusted base. Automatic PR and release callers keep their provenance checks. |
| `run-evaluation` | Both actors must be admins, first attempt on GitHub-hosted runners | Use `main` or the current branch of your own open non-draft PR in this repository targeting `main`. Any supported Dense-Mem image can be selected from either source. |
| `refresh-evaluation-seeds` | Admins, fresh dispatch only | Main rechecks queued publication. Local builds check the signed-in admin and main or own PR. Automatic refresh follows successful stable promotion and GitHub Release creation. |
| `pr-image-cleanup-request` | Writers can record a request. Cleanup checks upstream initiator, upstream rerunner and downstream trigger as admins. | Only successful same-repository main requests reach the main cleanup helper. Automatic cleanup keeps separate ownership checks. |
| `deploy-stage` | Both actors must be Z-M-Huang | Main resolves a tag or preview PR head before entering staging-migration. |
| `staging-migration-rehearsal` | Both manual actors must be Z-M-Huang | Main resolves an eligible same-repository revision before staging-migration. Automatic rehearsal uses the verified prerelease caller. |
| `start-prerelease` | Writers, including rerunners | Dispatch from main and validate current main and tag history. |
| `release` | Writers, including rerunners | Use main. The dispatch ref supplies the workflow. Promotion checks the latest eligible RC tag. The PyPI job requires main. |
| `publish-image` | Writers, including rerunners | Use main for the workflow. The manual build checks out the specified existing prerelease tag. |
| `publish-python` | Writers, including rerunners | Main verifies the release tag against merged history before publication through pypi. |
| `fork-e2e-request` | Fork writers, including rerunners | The fork calls the upstream main workflow with an admin-approved preview, exact head and trusted harness revision. |

The manual evaluator pins the requested image by digest and records its
revision separately from the workflow source. It never waits for PR checks.
The workflow verifies the source and both administrators. Live scoring defaults to OpenAI Decisions. Select `decision_provider=absent`
to omit the Decision credential or `configured` to require effective reranking.
See the [four input examples](../../tests/eval/README.md#run-an-evaluation).
The optional [Topic comparison](../../tests/eval/README.md#compare-topic-automation)
uses live Quick with one reader, configured Decisions, multi-hop and four
workers. It adds a separately restored enabled job per dataset and an isolated
write workload. The ordinary off path remains the default. Neither the
comparison nor its partial results can produce a benchmark or promotion receipt.
Both numeric uploads request 90 days of retention. Each disposable server must confirm the requested
`multi_hop` setting (default `true`). With multi-hop on, live runs require
`reader_mode=single`. Choose `scoring_set=full` (default) for all 1,000 questions
or `quick-100` for the same 100 per selected dataset. Across all five, that
means 5,000 or 500 answers. With multi-hop off, `single+multiple` doubles
those counts. A compatible `seed_version` applies across the selection.
Each live memory call or answer turn has five attempts. Full and Quick allow
330 minutes for model work. Network failures and HTTP 400–599 use a single valid
`Retry-After` or 60 seconds. HTTP 429 with `credit_balance_exhausted` ends
the request without retrying. A failed process stays failed. Recovery keeps
verified same-job scores without restarting scoring. Historical comparisons
are offline only.
See the [evaluation guide](../../tests/eval/README.md#run-an-evaluation)
for seed defaults, image selection and failure diagnostics. PR review, CI and
production E2E remain separate. They never authorize or trigger evaluation.

Only the staging and PyPI paths above use deployment environments. Environment protection applies when the respective job is scheduled. At the December 2026 review, `pypi` allowed main only and `staging-migration` had no branch restriction or required reviewer. The main ruleset required one review and up-to-date Repository CI, CodeQL, CodeQL analysis and Production image E2E. Check live settings for changes and administrator bypasses. Main merge rules do not restrict which ref a writer can select for dispatch.

## Approved PR validation queues

The trusted PR controller consumes an administrator's one-shot request before
queueing and binds it to the current PR head. Two native concurrency groups use
the trusted workflow run number modulo two. Each admits one complete validation,
including repository CI, preview publication and same-repository production E2E.
Approval, head, repository, main ancestry and status ownership are checked again
at admission. CodeQL and other authors' automatic ordinary CI stay independent.
The contributor-owned signed fork-result wait does not hold either slot.

Each group retains up to 100 waiting jobs in arrival order. Interleaved events
can skew the groups. A cancelled, rejected or superseded request stays non-green.
Inspect its run before issuing a fresh request for the current reviewed head.
Queued work has a distinct pending description and cannot be deferred as awaiting
approval. All four required final results still need actual success.
Administrators retain their configured bypass. Automatic prerelease validation
covers the combined main revision after main CI passes.

```mermaid
flowchart LR
  A[Trusted approval] --> B[Mark current head pending]
  B --> C[Queue 0]
  B --> D[Queue 1]
  C --> E[Recheck permission and source]
  D --> E
  E --> F[Repository CI and image E2E]
  F --> G[Require full successful results]
```

The scenario registry starts the historically longest independent cases first.
Its scenarios, settings, isolation and cleanup are preserved. Both standalone
portal suites run on desktop and mobile Chromium alongside real Compose cases.
The Go job runs evaluation packages through normal package discovery. The
repository and browser job runs offline policy tests with `--policy-only`.
Neither starts a live or fixture evaluation.

The five slim Python jobs run full package tests. The `python_client`
scenario also runs them on Ubuntu Noble. The [Python test guide](../../packages/python/README.md#development-and-release)
describes the separate server checks and release verification.

## Overlapping merges

Each push to `main` verifies the current tip before entering the automatic
`ci-push-main` group. A newer admitted push cancels the previous repository
CI job. CodeQL, PR validation, release queues and explicit retries run
independently. CI checks the tip again before reporting success. A canceled
or stale run cannot authorize a new release or a no-release decision.

The migration job checks the immediate previous main and the net changes since
the nearest successful main CI ancestor. A retry can change the run's current
status. For migration history, CI verifies the earlier successful attempt for
that exact commit, including the aggregate and migration jobs. Release
eligibility still requires current successful checks. CI checks placement when
each migration first reaches main and accepts only exact approved repairs.
An unrelated merge cannot hide an edit, deletion or renumbering, even if CI
for the original addition was canceled. A corrected tree must also satisfy
the immediate check. If Actions history has expired, only a published
prerelease on that first-parent history can supply the older boundary.
Migration rehearsal separately applies the changes to disposable staging data.

GitHub can admit jobs out of order. Inspect `main_superseded` for the current
SHA, run URL and state. If that tip was canceled, confirm it still matches
`main`, then select **Re-run all jobs** on that exact CI Push. Explicit retries
use their own run ID. A lost frozen plan, ambiguous baseline or conflicting
proof requires operator reconciliation. For an already reserved tag, use
the original release recovery procedure above.

## PostgreSQL scheduling

After admin approval, shared CI runs one PostgreSQL plan for the reviewed
owner head alongside the preview build. The controller requires both source
proof and all scenarios on that preview. On main, CI Push creates a fresh
plan. Release classification and publication verify its exact run, aggregate,
plan and producer receipts. Candidate images still run every image scenario.
For another same-repository author, automatic CI runs the instrumented tests.
At approval the planner checks the successful CI run for the same PR, head
and trusted workflow revision. It verifies the frozen plan, merged profiles
and worker receipts, then schedules the remaining prechecks. Missing or
incompatible proof at planning time requires the full precheck inventory.
Workers check that the two selections cover the exact registry, including
required subtests. Retries and final verification recheck the CI run recorded
in the plan, even if another PR updates the status for the same commit.
A change to reused proof blocks completion and requires fresh validation.
Fork CI runs coverage upstream. The approved upstream harness signs a v2
receipt binding the pinned fork plan and every worker after cleanup.

The [planner](../scripts/postgres-matrix.cjs) reads regular test sources as
data and joins [prechecks](../../scripts/e2e-db-cases) to the
[ordinary](../../scripts/postgres-coverage.json) and
[support](../../scripts/postgres-support.json) selectors by package and test.
Eligible roots emit both real test results and atomic coverage. This includes
team service tests, heading reads and writes, and migration and storage
recovery tests. Real PostgreSQL tests verify rollback, authorization, and
durable state after retries. Input validation runs in unit tests. Measurements,
pacing and lock recovery checks retain separate modes. The bootstrap seed
test keeps its instrumented run on the host so the resource monitor can use
the Docker CLI to sample its PostgreSQL container.

Both the combined and split paths use the same instrumented host workers.
The trusted planner checks every integration-only Go root against the registry
using the test runner. The [expanded policy](../../scripts/go-expanded.json)
also selects adapter tests and identifies cases owned by the production image.
Host workers use mapped ports, require every named subtest and verify teardown
before reporting success. Separate rootless workers retain the remaining
plain prechecks. Their receipts contribute to completion without adding hits.

The core job runs ordinary packages shared with coverage once. The ordinary
Go job runs the remainder. CI requires **more than 90% statement coverage**
before rounding for each of five inventories. They cover historical Go,
shipped Go, web, the MCP proxy and installed Python. The shipped Go inventory
includes files linked into the production server on Linux amd64 and arm64,
including startup and unexecuted adapters. Each Python matrix case combines
its installed suites by source path and counts unimported modules. A failure
in one inventory blocks CI regardless of the results for the others.

[Development](../../scripts/README.md#development-e2e-on-github-hosted-runners)
selects source tests with `integration`. Each job runs one area and purpose.
For example, `Development integration · Topics · Functional · 1/2` runs the
first of two parts of that group. The trusted controller validates the entire
tested registry before building, computes estimates across the selection once
and packs the longest cases first within each group. It chooses the fewest
parts that meet the 22-minute target including setup, 40-case package batches
and fresh measurement stages. The two isolated Topics measurements retain
separate first stages. The global limit is 255 parts. An unavoidable excess
forecast produces a warning and retains every case.

The 27-minute execution deadline starts before setup and leaves time for
cleanup in the 30-minute job. Shared CI budgets ten source jobs and ten
instrumented PostgreSQL jobs plus core. Development and fork prechecks
allow seven workers at once. Compare queue waves, total runner minutes and
end-to-end wait as well as the slowest job. Manual plans use pinned estimates
and package fallbacks. The history below applies to automated plans.

Development verifies each named job and its execution and cleanup step
against the current run and attempt. The summary links groups to their jobs.
Missing evidence blocks a pass. A fresh dispatch is required for Development
retries. Keep the workflow name `Development E2E` synchronized with the
image-cleanup trigger. The pinned Go image runs source tests. The candidate
production image identifies the run and is used for the selected scenarios.

Only successful main CI pushes train the source estimates.
The planner takes up to three compatible samples
from the last ten completed runs within 14 days. Missing data produces a
warning. The [initial precheck estimates](../../scripts/postgres-timing-seed.json)
come from [775 passed roots](https://github.com/markhuangai/dense-mem/actions/runs/50200624478).
New cases use conservative estimates. Register tests in their owning inventory.
Do not edit seed timings to assign workers. Timing publication failures warn
without blocking validation. Plans, execution receipts and profiles remain mandatory.

Inspect `postgres_assignment`, `postgres_estimates`, `database_batch_progress`,
`postgres_result` and `postgres_elapsed` by run, attempt and plan hash.
Check queue delay separately from setup, first-test latency and execution.
A forecast over the cap still schedules all work. Investigate expensive roots
and repeated saturation before changing limits. Compare the next ten first
attempts per route to the Dec 15–19 baseline (32m14s PR, 57m48s releasable main),
including overlapping validations, total runner minutes and deadline failures.
A rollback must restore the corresponding verifier with the workflow.

Partial retries reuse the immutable plan and the latest real execution for each
worker. A copied job retains its original attempt. A rebuilt candidate needs
fresh receipts. Missing plans or conflicting evidence block validation. Start
a new validation if proof has expired. Production plans and receipts last 30
days, coverage evidence seven days and timing summaries 14 days.

The production aggregate reads each attempt in pages of 30 jobs. A GitHub
500, 502, 503 or 504 restarts only that attempt from page one, with waits
of one and two seconds. After three failed reads, use the reported run and
attempt to investigate. Incomplete history cannot certify a shard or scenario.

`ontology_upgrade` and `identity_cleanup` allow ten minutes for stack setup.
Other scenarios allow seven. Setup still counts toward the 27-minute
execution limit within the 30-minute job. The upgrade fixtures isolate
the base schemas, interrupted maintenance and placement recovery.

## Coverage retries

Automatic pull requests whose trusted base still has the old two-part driver
use that driver for both production and merge. A missing or invalid plan on
a scheduler-enabled base fails validation.

Coverage uploads remain immutable and attempt-scoped. For combined and
instrumented plans, the core job combines duplicate Go spans before sealing
the root profile. It retains each span's statement count and highest hit
count. The 64 MiB limit applies to each sealed profile. After the matrix passes,
a trusted job resolves each part's latest real successful execution. The merge
job checks the same-run artifact directories against those attempts before
calculating coverage. A partial or
merge-only rerun can retain an earlier successful producer. The selected profiles
must match the checked-out source, run, and producer attempt. Use
`postgres_result` and `coverage_selected` to identify the producer for a
missing or corrupt artifact, including parallel and revalidation tests.
Rerun that producer and its dependents. A corrupt newest artifact fails
without falling back. Only historical `coverage` plans seal nested PostgreSQL
support with core and require retrying core for that support. The combined deduplicated statement coverage must exceed 90%.

## Publish documentation

The [documentation site](https://markhuang.ai/docs/dense-mem) uses the
`docs-source` branch as its structured source. Start a separate documentation worktree
from freshly fetched `origin/docs-source`. Keep application changes in their own
worktree from `origin/main` and synchronize each PR with its matching base.

For documented behavior changes, link the non-draft site PR and feature PR to
each other. Link to current `main` and distinguish
implemented behavior from release or deployment availability. A documentation
change by itself can ship in a single site PR. The feature PR retains the
applicable product review, CI and E2E gates.

Use the `docs-source` contributor README and **Documentation site** check in
`docs-check.yml`. It validates the structured source and runs `tests/contracts.py`
against the same current `main` checkout used for source links. It does not
build Jekyll. Verify source references, examples, and affected routes for the
final PR head. Keep one explanation per subject and reuse shared data.

`content.markhuang.ai` pulls `docs-source` every 30 minutes. After a site merge,
wait for that sync or, when authorized, run:

```bash
gh workflow run sync-docs.yml --repo markhuangai/content.markhuang.ai -f project=dense-mem
```

1. Read `https://cdn.markhuang.ai/docs/dense-mem/sync-state.json`. Verify that
   `repo` is `markhuangai/dense-mem`, `branch` is `docs-source`, and `commitSha`
   is a full commit SHA. Fetch `origin/docs-source` and verify that the receipt SHA
   resolves to a commit in that branch's history.
2. Record the site's merge SHA and the receipt SHA. If they match, verify
   exact-commit publication. If they differ, run
   `git merge-base --is-ancestor "$merged_sha" "$published_sha"` with those
   full SHAs. Exit 0 means the receipt names a descendant. Inspect the changes
   from the merge through that descendant in the affected source paths to
   determine what it still includes. If ancestry fails or either SHA is
   unresolved, report publication as unverified and inspect the sync.
3. Open the affected routes, heading links and walkthrough steps on the live
   site. Check the expected content and anchors. Read the receipt again and
   repeat the comparison and live checks if its SHA changed. Record **exact
   commit published** or **content verified at descendant `<SHA>`** when those
   checks pass. If the descendant and the live site show a later edit or
   revert that removed the expected change, record **superseded at `<SHA>`**
   and identify the affected content. Report incomplete or mismatched evidence
   as **unverified** with the failing checks.

For failures, inspect the sync run and source commit. Fix source errors
through a documentation PR. Contact the `content.markhuang.ai` service owner
for service or authorization failures. Verify the resulting sync.
Publish and verify new destinations before merging a PR that replaces links.
Keep GitHub Pages disabled. Only `content.markhuang.ai` publishes the site.

## Publish a prerelease image

The automatic workflow reuses the exact successful main CI result, requires
processed CodeQL analyses, and tests one release-stamped production candidate.
The controller, upstream PostgreSQL proof, candidate scenario matrix and cleanup
must pass. Migration rehearsal and Python verification run in parallel.
After a reproducible build, five Python jobs install the same stamped
distribution pair in parallel. Only matching successful main functional
tests can be reused. The [Python release checks](../../packages/python/README.md#development-and-release)
still verify the actual package, dependencies, attestations and PyPI contents.

The production OCI layout stays in the workflow run until all gates pass.
Repository readers can access the artifact, which contains no credentials.
The publisher checks the latest main before its first write, creates an immutable
Git tag, copies the tested image by digest, verifies registry and any PyPI uploads,
then creates the public GitHub prerelease. After the first write, recovery keeps
the selected source and version. A conflicting existing object blocks recovery.
Runtime E2E runs on amd64. ARM64 manifests and metadata are verified.

```mermaid
flowchart LR
  A[Successful main CI] --> B[Verify security and candidate source]
  B --> C[Production E2E]
  B --> D[Migration rehearsal]
  B --> E[Parallel Python verification]
  C --> F[Require all matching results]
  D --> F
  E --> F
  F --> G[Publish tested artifacts]
  G --> H[Publish GitHub prerelease]
```

Future automatic notes list one linked title per merged PR since the last fully
successful automatic prerelease, oldest first, followed by a comparison link.
Failed and incomplete attempts carry changes forward. No-release decisions,
stable tags and blank manual line seeds do not advance that boundary. Published
notes remain unchanged. Missing or ambiguous publication history blocks release.
The classifier reads 30 jobs per page. On HTTP 500, 502, 503 or 504, it rereads
the affected attempt after one second and, if needed, again after two seconds.
If the third read fails, classification stops before any candidate build.
If GitHub skips the final publisher before resolving its tag expression, the
completed, skipped placeholder supplies no publication proof. A rerun still
needs a unique successful publisher with a valid tag. Preview cleanup uses
the same check and cannot substitute an older image step for that publisher.

To rebuild an existing tag manually, dispatch **Publish prerelease Docker image**
from `main`.

```bash
gh workflow run publish-image.yml --repo markhuangai/dense-mem --ref main \
  -f tag='<existing-prerelease-tag>'
```

The workflow publishes the production image with the selected version tag.

## Clean PR preview images

PR preview images live in the dedicated `ghcr.io/markhuangai/dense-mem-preview`
package. Automatic triggers (`schedule`, `pull_request_target`, and
`release-rc.yml` `workflow_run`) target only `dense-mem-preview` for version
listing and deletion using direct OCI Distribution v2 HTTP reads (inspecting
`dense-mem` read-only only when verifying a merged PR's matching prerelease
tag), keeping release images in `ghcr.io/markhuangai/dense-mem` isolated from
automatic deletion. If `dense-mem-preview` has not been created yet, cleanup
exits cleanly without error.

The latest merged PR keeps its `test-<PR>` image for retry until its production
prerelease publishes in `ghcr.io/markhuangai/dense-mem`, the workflow confirms
no prerelease is needed, or a later PR merge into `main` contains its merge
commit. A later PR can retire the older preview even if the newer rehearsal
fails. A direct push leaves the older PR's retry window open. Cleanup defers a
target while its preview publisher or prerelease workflow is active or its
activity is unverified.

Automatic runs process whole PRs within the 200-version budget and delete
parent indexes before platform child manifests. When a cleanup would delete
every remaining version in `dense-mem-preview`, it removes the `test-<PR>` tag
and parent manifests but retains one untagged leaf platform manifest
(`status: "partially_cleaned"` or `"retained"`) so GHCR does not reject
deleting the package's final version; that leaf is cleaned once a newer preview
exists. Subsequent scheduled runs reconsider deferred PRs.

Structured `[pr-image-cleanup]` stderr JSON logs and the Actions summary record
timings, OCI/GitHub diagnostics, merge SHAs, release attempts, retained final
versions, and actions behind each decision. For an on-demand sweep (or a single
closed PR via `pr_number`), dispatch **Request PR image cleanup** from `main`.
Manual requests always execute live against `ghcr.io/markhuangai/dense-mem-preview`,
require repository-admin permission, and stay within the same 200-version budget.

### Heading preparation during Run evaluation

Heading-capable images require [prepared seeds](../../tests/eval/README.md#prepare-headings-on-existing-seeds).
The local builder runs the historical worker. The stable refresh preserves
the proof on both boots. Live jobs [verify frozen coverage](../../tests/eval/README.md#measuring-search-headings)
without generating headings. For a separate manual preflight, replace
`smoke=true` with `scoring_set=smoke-10`. It scores the first ten questions
per selected dataset with one reader, configured Decisions and multi-hop
enabled. It keeps its 30-minute model deadline and separate smoke artifacts.
Only a completed Full run across all five datasets can update the baseline. Every run and
retry needs an explicit request. PR validation never dispatches this workflow.
