# Runner evaluation and public dataset seeds

Import new public datasets with local Docker. Stable releases refresh existing seeds on GitHub Actions. Evaluation campaigns and benchmarks
run on GitHub-hosted runners. Selective synthetic unit and policy checks use
`bash scripts/test-evaluation.sh`.

## Build public dataset seeds

Use the [seed-building skill](../../.agents/skills/dense-mem-build-seeds/SKILL.md)
or run the builder from a clean tracked checkout on a Linux amd64 machine with a
local Docker daemon, Node.js 24, Git, `flock` and an authenticated GitHub CLI. The builder
compiles its Go helper in Docker from the checked-out commit.

| Argument | Default | Meaning |
| --- | --- | --- |
| `--pr` | Current main release | Use the trusted preview image (`ghcr.io/markhuangai/dense-mem-preview`) for your own open, non-draft same-repository PR |
| `--dataset` | `all` | All five complete public packs, or one named pack |
| `--workers` | `20` | Concurrent Remember requests per dataset, from 1–100 |
| `--skip-ai-security-check` | Off | Skip contextual AI review for the pinned public rows in this build |
| `--resume <build-id>` | New build | Continue a saved local build with its original settings and dated tags |

For a PR, check out the exact head and wait for the trusted production preview
image (resolved to its pinned digest in `ghcr.io/markhuangai/dense-mem-preview`,
with transitional support for pre-cutover `dense-mem` receipts), Repository CI,
CodeQL analysis, CodeQL and Production image E2E. On current main, omit `--pr`
to use its published release in `ghcr.io/markhuangai/dense-mem` after main CI
and the release's merged-PR checks pass. The builder requires repository-admin
access and checks the source and validation again before public pushes.

```bash
node tests/eval/scripts/local-seeds.mjs --pr 777
```

The builder uses the shared empty bootstrap and processes one dataset at a time.
When an import stops, the builder keeps its PostgreSQL volume on the local
Docker daemon. It removes the other owned runtime resources during cleanup and
keeps the private build receipt under `tmp/eval-seeds/`. Resume using the printed
`local-…` build ID and the same tested checkout and evaluation credentials.

```bash
node tests/eval/scripts/local-seeds.mjs --resume "$build_id"
```

Set `build_id` to the ID printed by the builder. Resume uses the saved dataset
selection, workers, admission setting, bootstrap digest and dated tags. The
builder checks the retained database against the pinned requests, imports
unfinished rows, and reuses completed publications. It removes the checkpoint
volume after successful publication. Earlier builds whose volumes were
removed need a fresh import. After resume, the preparation time in the seed
receipt measures the successful invocation. Earlier import times remain in
that build's logs.

Each dataset restores the bootstrap, imports its complete corpus with Topic
maintenance disabled and paused, verifies the source/partition mapping and
search state, and exports a private PostgreSQL archive. The image build restores it once into a
clean cluster and bakes the stopped data directory, including indexes, into a
bootable image. Before publication the builder starts that image in fresh
storage and verifies startup, source mappings, canonical and search fingerprints,
and search convergence. Operation-log and Remember diagnostic tables retain
their schemas with empty payloads.

The optional switch sets `DANGEROUSLY_SKIP_AI_SECURITY_CHECK` for the local
import instance. Remember requires the original request hash and operation key
in a read-only manifest bound to the authenticated bootstrap identity and
shared space. The initial structural scan still applies. The seed and each
assessment record `ai_security_review=skipped`. Restore starts the application
with ordinary AI review enabled.

At twenty workers the application pool has fifty connections: twenty may be
held by request advisory locks while foreground queries and background activity
use the remainder. PostgreSQL also reserves connections for the separate logging
and observer pools and administration. Capacity is not a throughput guarantee.
Target at least forty completed documents/minute and aim for sixty for deadline
margin; confirm this over sustained live ingestion, including provider latency.

A confirmed HTTP 429 pauses new Remember requests from all seed import
workers for 60 seconds. Responses from requests already in flight can extend
the pause. The importer requeues the same request and idempotency key, with up
to five retries shared with the retryable network failures. Cancellation and
the dataset deadline interrupt the wait.

Import progress and resource logs appear initially, every sixty seconds and at
completion. Progress includes completed/failed/remaining documents and the
average documents/minute for rows imported in the current invocation. Resource
records share the run identity and timestamp with progress: interval-averaged
host CPU and I/O wait, available memory, disk
free, sampled container CPU/memory, and PostgreSQL active connections/lock waits.
Container CPU is a sampled per-core percentage and can exceed 100%. Missing
measurements have explicit unavailable reasons. Application pool wait counters
are measured by the authenticated sustained PostgreSQL regression; the production
runtime does not expose them. Resource sampling does not print environment
variables, SQL text, provider URLs or credentials.

The public registry package is `ghcr.io/markhuangai/dense-mem-eval-postgres`:

```text
hotpotqa-20261116T150001234Z-v2.8.1-rc.5
hotpotqa-latest
```

Dated tags are immutable. A local build uses a UTC timestamp and the release
associated with main, including release candidates. A PR build uses its base
release. The builder retains a per-alias lock on the designated Linux host.
Before switching to the new builder, finish any older direct publishers.
The updated builder needs GitHub CLI access with Actions write permission to
dispatch the active workflow on main. It uploads the verified dated image
and waits up to 90 minutes for the queued publisher's exact run, successful
job and matching alias digest. Use `--resume` after an interruption. It rejoins
a pending run. After a confirmed failure, cancellation or timeout, it checks
the candidate and predecessor again and submits one new request. An
ambiguous dispatch requires reconciling the run ID in the private promotion
receipt before continuing. The bootstrap alias is created once locally.

Dataset images contain a
PostgreSQL 18/pgvector cluster on the pinned base, metadata, mappings and source
notices. The private archive is a build input. The shared bootstrap uses a
logical archive under the same package with a `bootstrap-` prefix.

Supply the following dedicated settings to the builder process through your
secret manager. Configure the corresponding Secrets
for hosted scoring separately.

- `DENSE_MEM_EVAL_API_KEY` and `DENSE_MEM_EVAL_VERIFIER_URL` for generation
- `DENSE_MEM_EVAL_EMBED_API_KEY` for OpenAI embeddings
- `DENSE_MEM_EVAL_TEAM_API_KEY` for the shared evaluation team credential
- `DENSE_MEM_EVAL_DATABASE_PASSWORD` for the isolated PostgreSQL instances

The local verifier may use HTTP or HTTPS and must be reachable from Docker.
Log Docker into `ghcr.io` with `write:packages` access to the public seed package.
Use `--password-stdin` and retrieve the registry token from your secret manager.

The bootstrap preserves the evaluation team, credential, owner and space IDs
across isolated dataset databases. It stores the credential hash. Plaintext
keys and database login passwords stay outside the images. A mismatched team
key fails before ingestion. The seeded PostgreSQL entrypoint applies the
configured database password through a local socket before accepting TCP
connections. Each Dense-Mem runtime generates its own control token.

## Stable seed refresh

After the **Release** workflow on main promotes the production image and creates
a stable GitHub Release, **Refresh evaluation seeds** pins that image and the
five current seeds. Python package publication is independent. Five isolated
jobs use the production server to migrate copies, verify the original corpus,
scope and fingerprints, and rebuild clean PostgreSQL images. A second boot
must preserve the complete migration history. Refresh uses the evaluation
team credential and no model keys. It never imports the corpus or scores it.

All five dated tags share the release publication time in UTC and the stable
version, even if there were no pending migrations. Import provenance stays in
`seed.json`. The image labels record the release and predecessor digests.
The publisher verifies all five dated images before advancing any dataset
alias, then checks all ten tags. Local imports use this same queue to promote
one dataset. A stale or ambiguous predecessor blocks promotion.

GHCR updates aliases one at a time. For a consistent batch during publication
select the common dated suffix after all five dated images are verified. Use
each dataset’s recorded predecessor suffix for an older binary. A local import
can give one dataset a different suffix. Each evaluation accepts a single
`seed_version`, so run datasets with different suffixes separately.
To recover an interruption, inspect `seed_alias_progress` and the release and
dataset digests. An administrator can start a fresh dispatch on main with
the **original Release run ID**. Leave the local candidate fields empty.

```bash
gh workflow run refresh-evaluation-seeds.yml --ref main -f release_run="$release_run_id"
```

The first run to reach migration records the batch fingerprint in its job
names. Before any dated upload, recovery checks those fingerprints. If
migration never started, a fresh dispatch can select the initial parents.
After an upload, the dated image labels identify the original parents.
Recovery reuses verified outputs. It stops
on a newer release, conflicting digest or changed alias. Never roll back an
alias or overwrite a dated tag. Check package write access and the first
local dispatch after rollout. Only future qualifying releases trigger refresh.

## Run an evaluation

Start a live run only on an explicit request through **Run evaluation**.
CI and E2E never dispatch evaluations. A live run scores one image with the
current answer instructions. These inputs describe this workflow revision,
not archived dispatches. Distinct locked question IDs stay distinct
even when their text matches.

**Use workflow from** selects the workflow and runner source. `image`
selects the runtime. There is no public `recall_trial` input.

| Workflow ref and mode | Selection and behavior |
| --- | --- |
| `main`, live | Shared initial Recall, including when `image` is a PR preview. Choose at least one public dataset (all five by default). Omitted `seed_version` uses `latest`; prefer a verified dated suffix for reproducibility. `answer_workers` defaults to four and accepts 4–10. |
| Own validated PR branch, live | Use `image=test-<PR>@sha256:<verified digest>` for the branch's current preview, all five datasets, and an explicitly specified dated `seed_version` shared by all five; `latest` is rejected. Six answer workers per job, also the default when omitted. Both readers rerank, but they do not share a search. |
| Supported branch, fixtures | Shared synthetic behavior with four workers by default; no live Decision credential or live provider work. Use the branch's matching preview when selecting a PR. |

On `main`, a reference such as `test-777` resolves to
`ghcr.io/markhuangai/dense-mem-preview:test-777`, while release and prerelease
tags resolve to `ghcr.io/markhuangai/dense-mem`. A full tag or digest reference
can name either repository. A preview tag alone does not select the PR profile.
With shared scoring, each selected dataset runs one job and the concurrency
bound is `floor(20 / answer_workers)`; ten workers allow two jobs at once.

A live PR dispatch requires a fresh first attempt on native GitHub-hosted
runners, both initiating and triggering repository admins, and the owner's
current open, non-draft, same-repository PR targeting `main`. Review the exact
workflow and runner source. Bind its SHA, current head and base, and the
trusted publisher's preview digest to the exact **PR test image policy**,
**Repository CI** and full **Production image E2E** receipts. A supplied digest
must match the trusted receipt. Recheck the refs, both admins, original
receipt IDs and job ownership before releasing credentials and again before
model work. A stale or replaced receipt, changed head or incomplete job plan
does not authorize scoring.

For [#1081](https://github.com/markhuangai/dense-mem/issues/1081), the one
authorized standalone campaign comes after current-head review, both CodeQL
checks, Repository CI, full production E2E and the companion docs preview.
Run it before the human application merge. Do not add a live control or retry.
If submission is uncertain, reconcile the exact run before acting; do not
submit again. This gate does not make evaluation a merge check. A CI/preview
result alone is not permission to evaluate, release, or publish docs.

This example uses the shared route on `main`, not the live PR profile:

```bash
gh workflow run run-evaluation.yml --repo markhuangai/dense-mem --ref main \
  -f image=test-777 -f run_musique=false -f run_2wikimultihopqa=false \
  -f run_nq_rear=false -f run_popqa=false
```

The application must be a Linux amd64 production image from this repository
with verified source metadata. The workflow pins the application and each
selected seed to a digest before model work. A missing or incompatible seed
leaves its selected dataset incomplete. Other verified datasets can finish.

Each scoring job starts its pinned PostgreSQL image in fresh writable storage.
Dense-Mem applies pending migrations. Before and after scoring, the runner
verifies the locked inputs, authenticated scope, row counts, source mappings,
canonical and search fingerprints, and embedding contract. Topic maintenance
must be disabled and drained with zero organized sources and provider attempts.

The seed image build creates the schema, loads memory spaces before rows whose
checks resolve shared-space identity, then restores remaining data and indexes
with two workers. Each evaluation starts from the same seeded contents.

Canonical Evidence and provenance must remain unchanged. A newer compatible
application can reuse an older seed; incompatible schema, search or canonical
state requires a deliberate seed rebuild. Older logical dataset images also
require a rebuild. Reports record seed pull, PostgreSQL startup, and Dense-Mem
migration and readiness times separately.

The separate `mode=fixtures` path prepares three synthetic documents through a deterministic
provider, including a document that succeeds after two HTTP 524 responses.
The fixture builds and boots one seed and scores 14 answers across seven
questions and two policies. The provider is local to the GitHub-hosted job.

## Prove seed intake before a push

Build the Linux amd64 `production` target from the working tree using a build
context that contains only intended source files. Set `IMAGE_REVISION` to the
checkout commit and label the image `io.dense-mem.eval.source-sha256` with the
build context fingerprint. Build `./cmd/eval-runner` from the same source tree.

```bash
node tests/eval/scripts/local-intake-proof.mjs \
  --image <local-image-id> --runner <eval-runner-binary>
```

The proof freezes 20 public rows per pack, including the 28 previously rejected
rows, and verifies their source locks. Both runs use fresh databases from the
same pinned bootstrap and use four workers. The comparison records all 100
ordinary outcomes. Passing requires 100 seed-mode imports and 100 verified
after fresh restores, including exact text, partition receipts, current search
state, and matching fingerprints. Private proof receipts and exports live
under `tmp/eval-seeds/`.

## Sources, scoring and measurements

[datasets.json](datasets.json) pins the complete HippoRAG_2 packs at revision
`5ec05b38deecc3318bb432c69865959c56058990`: 45,895 corpus rows and 5,000 questions.
The [source lock](source_locks/hipporag_2.json) retains hashes, joins and upstream
attribution/licensing limitations. QASPER and custom question subsets are
excluded. Downloaded sources, databases and runtime files stay in private
temporary directories on the build host or runner.

The shared route provides one initial Recall to both answer policies. On the
live PR route each reader starts its own Recall; both rerank eligible searches.
Only the single-call job permits server hops. Ordinary multi-turn can make
client follow-up Recall, returned-topic calls and authorized Trace, within
its eight-call budget including the first Recall. Gold references stay outside
retrieval, settings and provider inputs.
Answer regeneration is bounded to three complete attempts per turn. During seed
preparation, a confirmed HTTP 502, 503, 504 or 524, temporary DNS failure,
connection reset, interrupted response or request-level network timeout puts
the row at the back of the queue. It can run up to six times total, including
the initial attempt, with the same authenticated scope, content and idempotency key.
The existing deadline still applies. Other seed import failures retain their
existing one-retry limit when eligible. Attempt logs preserve the status and
outcome, and exhausted retries leave the run incomplete.

Deterministic scoring keeps answer/alias EM/F1, exact citation validity,
retrieval R@1/5/10, all-support recovery and delivered supporting text coverage
separate. Original sources receive credit once; partitions and undelivered
equivalent IDs cannot inflate retrieval. Expect 2,000 answers per dataset and
10,000 for all five. Failed and missing answers count toward the selected
denominator. Scoring uses the locked references and rubric.

Current answers use `public-rag-em-f1-canonical-sources-v2`. A blank
prediction earns zero and blank aliases are ineligible. When both nonblank
strings normalize to empty, only trimmed case-insensitive literal agreement
earns EM and F1. Against `!!!`, a blank or `???` earns 0/0 and `!!!` earns 1/1.
This Dense-Mem rule differs from upstream normalized-empty equality. Keep
historical v1 results separate. Inspect protected `answer_normalization_edge`
records by question and policy for the decision and zero-based winning alias.
Retrieval remains on `initial-recall-canonical-sources-v1`.

Generation is pinned to `dense-mem-testing` with the maintainer-specified
500000-token context. Embeddings use OpenAI `text-embedding-3-small`, 1536
dimensions, and `https://api.openai.com/v1`. Use the existing dedicated Secrets
`DENSE_MEM_EVAL_API_KEY`, `DENSE_MEM_EVAL_EMBED_API_KEY`, and
`DENSE_MEM_EVAL_VERIFIER_URL`. Ordinary settings resolve workflow value, repository
Variable, repository Secret, then explicit error; invalid supplied values fail.
Embedding concurrency is two. The report records the effective answer worker
count, and the local import builder records its requested import workers. The
Decision profile below has its own dedicated credential and limits; it is not
a replacement for the generation or embedding configuration.

Each answer turn shares two transport retries across response regenerations.
Connection interruptions and HTTP 429, 502, 503, 504 and 524 use one- and
two-second backoffs. Once both retries are spent, only a current HTTP 524
allows one more retry, with a two-second minimum. For example, two 503s
followed by a 524 permit a fourth attempt. Two 524s followed by a 503 end
the turn. Four consecutive 524s fail the turn. Retries reuse the same request
without repeating Recall. Only a new turn resets the counter.

On 429, new answer dispatches for that dataset wait
through the longer of the backoff and a valid `Retry-After`. The model deadline
bounds every wait. A 524 delays only the affected turn. A single valid
`Retry-After` (seconds or HTTP date) takes precedence over a complete Cloudflare
524 JSON body with `retryable: true` and integer `retry_after` seconds.
The longer of the hint and backoff applies. While waiting, the question
keeps its conversation and frees a worker slot. At most twice the worker
count can have questions in progress. Each attempt and any unavailable usage remain visible.

Use `gh run view <run> --job <job> --log` for sanitized outcomes and failures
only. Read exact server and runner DEBUG exchanges from the owned bounded
private captures, not public Actions logs or numeric artifacts. Match run,
cell, question, scope, operation, lookup, capture and exchange identity;
reassemble each direction and verify sequence, count, byte length and
SHA-256. Reconcile each admitted batch or retry with its outcome and reported
usage once; a pre-dispatch rejection is not an HTTP attempt. Keep missing
usage unknown. Wire timing such as `headers_ms`, `body_ms` and `http_ms`
does not separate provider queue time from inference.

Check `answer_transport_retry` for hint source, rejected headers, effective
retry limit and retries remaining before scheduling,
due time and reason. Compare its planned wait with `answer_retry_wait`
for actual time through readmission or cancellation. Sum `timer_ms`,
`slot_ms`, `admission_ms` and `overhead_ms`. Null means skipped. Without
a parked worker, admission includes the delay. Check `interrupted_stage`
before interpreting partial intervals. Shared policies can reference one
`initial_recall` record per question; independent PR cells cannot assume the
same call or first-reader input. Initial security rejection stays content-free. For failures,
`eval_seed_pin_failed` gives the input and reason. Read the first typed capture
failure in `eval_capture_unavailable` or `eval_capture_failed`, including the
phase, record kind, sequence when assigned, and budget or sink error.
Protection failures name the check (`payload`, `chunking`, `metadata` or
`chunk_serialization`). Use the protected operation, attempt and exchange ID
on the error to locate the wire request, since concurrent records interleave.
The failed body stays withheld. A matching work failure depends on the
contents and credential inventory, so byte length alone cannot reproduce it.
The numeric report and recovered checkpoint retain the first failure and
its check even when the console fails.

### Investigate a gateway timeout

1. Collect the UTC window, route, model alias and any available provider
   request or Ray ID. The runner exchange ID is local. For the MuSiQue
   incident, use 2026-12-15 06:50:55–07:03:28 UTC and `dense-mem-testing`.
   Correlate gateway and origin logs to separate queue time, inference,
   first byte, proxy expiry, cancellation and late completion. Record missing
   evidence if the responsible hop cannot be identified.
2. The gateway operator records the owner, route, previous setting, change
   reference, time, request volume, latency, 524 rate and in-flight work.
   Address observed queue or inference delays first. Only if a read timeout
   is confirmed and a change is authorized, increase it on the affected
   route with room for response transfer below the five-minute client timeout.
   Dense-Mem has no gateway timeout setting.
3. Compare equivalent authorized traffic windows with the same backend,
   alias, concurrency and scoring. Require fewer 524s and valid responses.
   Restore the recorded setting if benefit is unclear or queue pressure,
   abandoned work or client timeouts increase. Record the verification
   window and rollback result. Synthetic CI cannot verify the gateway.

### Interpret the report

Reports include seed identity, pull, PostgreSQL startup, migration, readiness,
scoring through log flush, queue wait and HTTP timing. Current-run usage excludes historical seed
preparation. Host latency and throughput retain their existing definitions;
unavailable billing remains unavailable rather than an inferred monetary cost.

Model work stops after 330 minutes per scoring job. Hosted jobs end after
360 minutes. The runner stops the owned server before collecting terminal logs.
A direct interrupt before cutoff makes the runner stop its owned server immediately,
skip the maintenance drain and confirm exit before protected capture. At the
model deadline the workflow initiates the stop.
The preservation window allows up to two minutes for shutdown and up to twenty
minutes for capture. A verified pre-cutoff result can finish capture during
that window. Interrupted model work or incomplete capture fails the dataset.
Scoring jobs use `fail-fast: false`. The runner checkpoints numeric scores
after each policy. If the scoring process is interrupted, the workflow can
recover committed scores before cleanup and upload. Recovered reports are
incomplete. A runner loss or failed upload can leave a dataset unavailable.

Read the Actions summary for counts, retrieval and answer scores, available
usage and timing by dataset and policy. Download the numeric artifacts within
two days. The shared `evaluation-<dataset>-off` artifact contains both
reader scores and its cleanup receipt. For an independent run, match each
score and cleanup to its expected dataset, strategy, reader, source, image,
seed and attempt. `evaluation-comparison` contains only the current aggregate.

If a job fails, inspect the first failed step for that run, attempt and
dataset. Check authorization, seed verification, scoring, protected capture,
cleanup and artifact transfer. A failed download makes all unverified counts
unavailable. After a successful download, verified partial results stay
visible against the full selected denominator. Keep protected logs and vectors private.

### Optional manual comparison

Save the run URL and numeric reports. You can review them alongside a previous
run later. The workflow never fetches that run, reruns its image or gates CI
or merge on a score difference. Check the image digest, runner source,
dataset locks, seed digests, scoring policy, model, worker settings and
coverage before interpreting a change. Report other differences explicitly
and avoid attributing the result to the image alone when inputs differ.

Replace [baseline.json](baseline.json) only after a newer verified complete
shared campaign with `full_public_campaign=true`. Independent PR results
keep the flag false. Preserve historical evidence.

### Decision reranking on the same shortlist

The live PR profile selects a closed version-3 matrix and version-4 score
identity. Each of HotpotQA, 2WikiMultiHopQA, MuSiQue, NQ Rear and PopQA gets
exactly two independently restored jobs:

| Job | Server-side Recall | Client policy |
| --- | --- | --- |
| `decision_hop` / `single` | Decision reranking plus Decision-assessed optional hops | One Recall |
| `ordinary` / `multi_turn` | Decision reranking; server hopping off | Ordinary client follow-ups allowed |

Both rerank every eligible Recall, including targeted lookups or later client
calls where applicable. Each job scores 1,000 locked questions, with six
answer workers per job and at most three concurrent jobs across the campaign. Require ten unique cells
and matching score, cleanup and aggregate proofs, not just 10,000 rows.
Keep incomplete and unexpectedly degraded cases visible against the full
denominator. Missing provider proof, capture or cleanup is not a success.

Only eligible live PR scoring jobs consume the dedicated Decisions secret
`DENSE_MEM_EVAL_DECISION_API_KEY`; never reuse a generation or embedding
credential. Both Decision tasks use the approved OpenAI Decisions adapter at
`https://api.openai.com/v1`, requested `gpt-6-luna`, 32,000 input tokens per
request and per question, 10-second timeout and concurrency four. Keep
requested model identity separate from the returned model; a configured
secret by name does not prove provider entitlement or successful work.
On the verified disposable job runtime's loopback Control Portal, set and
read back all six Decision preferences (only Recall reranking on), and the
separate hop setting on for single-call and off for multi-turn. Check the
effective state against the immutable job binding before scoring and for
drift. Topic maintenance and peer expansion stay off. Validation, recovery
and cleanup do not write these settings.

For a requested ten, enabling reranking does not raise the bounded per-space
lexical or vector fetch limit beyond 60. Score at most 50 authorized groups
per space from those reads; absent candidates cannot be promoted. Compare the
first lookup's two complete orders or verified fallback on the same authorized
groups, using the actual cross-space merge to form each top ten. This is an
order-only comparison: no additional retrieval, Decision request or feedback.
Do not count later lookups as part of that first comparison. Read the actual
returned Recall and reader answers separately, including optional degradation.
An exhausted optional provider timeout may preserve the original authorized
order and still be an observed failed attempt.

Report Recall, Hit and All at 1/5/10 slots for distinct required canonical
sources. Measure complete supporting-text coverage over the returned top ten.
Distinguish outside-union evidence,
losses at selection or grouping, and promoted/displaced sources. Report answers
(EM, F1, valid quotes and cited-source coverage) single first, multi-turn
separately, with each dataset plus the equal-weight three-multi-hop-set and
five-dataset means. Paired comparisons need matching complete first-reader
digests with the same policy-neutral version; later tools and Recall can still
differ. Separate time to first search,
returned Recall and answer from failure timing, HTTP attempts, overlapping
work and unknown usage. Offline before-order replay is not a live provider-off
timing measurement or a bill. Keep numeric evidence and hashes before expiry;
do not export raw text, private identifiers, vectors or credentials.

Freeze the compatible reference and its provenance before looking at scores.
The [earlier #1080 run](https://github.com/markhuangai/dense-mem/actions/runs/50330398182)
and the shared baseline do not establish the new Decision profile's accuracy
or cost. Historical differences are descriptive. Keep incompatible metrics
unavailable and do not launch a replacement run for missing evidence.

### Generation-hop trial

**Historical receipt reader only.** The former `recall_trial=hop` input
describes the old own-PR live profile. Do not pass this removed input to the
current workflow. Old jobs had separate administrator, current-head, dated
seed and preview validation; interpret their proofs under their published
workflow revision.

The version-2 matrix is closed: each dataset gets **generation_hop/single** (one client Recall) and **ordinary/multi_turn** (hopping off). Decisions and peer expansion are off; the generation route and reader use the pinned model. Each running server verifies a read-only binding to its cell, code, image and seed. Protected DEBUG packets and provider exchanges stay in the runner’s private console; the two-day numeric artifacts include only scores and their bound cleanup receipt. A missing capture, swapped strategy, skipped case or ambiguous identity is not success. This independent result uses `hop_complete`, never `full_public_campaign`.

Compare the saved numeric artifacts with `tests/eval/scripts/trial-comparison.mjs`. It verifies each supplied score and cleanup hash, the ordinal mapping, and matched measurement identities before producing differences. It reports initial, per-lookup and final returned source coverage; a top-ten-only candidate lower bound is never compared as a full union. Select the reference before seeing scores. Historical differences are descriptive, and unavailable evidence does not justify another evaluation.

### Independent reader jobs

**Historical receipt reader only.** The former `recall_trial=split` selector
is not a current dispatch option. Its version-1 policy used ordinary Recall
in two separate jobs per dataset (one per reader) on the same dated five-seed
selection, with six answer workers and the preview's matching full production
E2E proof. For a saved run, read independently identified jobs and cleanup in
the Actions summary and numeric artifacts. The 330-minute model and 360-minute
job limits applied to each cell, not to the campaign as a whole. Do not rerun a
historical job to fill a missing receipt.

Only a verified shared campaign can qualify for `full_public_campaign`.
A complete legacy split receipt requires
all expected identities, 1,000 distinct questions per job and owned cleanup.
Missing or duplicate cells prevent completion regardless of aggregate totals.
A mismatch in first-reader inputs does not make a valid run incomplete; it makes
those questions unavailable for reader-only comparisons. Source metrics count
canonical sources in returned Evidence slots, not extra partitions or later
memory calls. Distinct occurrence citations remain a separate answer measure.

Read the equal-weight single-reader R@5 across HotpotQA, 2WikiMultiHopQA
and MuSiQue first. Keep NQ Rear and PopQA in the five-dataset mean.
After shutdown the single reader replays the same authorized initial packet
with reduced (⅛), full, zero and removed relaxed text votes. Without a usable
vector, retained text gets full weight. Zero keeps candidates for refinement.
Removal drops the relaxed text channel only. Live order, context and source
score parity are required. Unsupported packets have explicit exclusions.

The version 1 numeric receipt reports Recall, Hit and All at 1, 5 and 10,
supporting text coverage and paired R@5 outcomes against full weight.
Recovered and displaced sources use matching top-ten gold ordinals.
Equal trimmed queries within each dataset form uncertainty groups only.
Rare names require a planned phrase in exactly one candidate source.
Four-source questions require four distinct gold sources. Both subsets
can overlap. Offline replay tables require matching score artifacts.
Historical differences cannot establish causation or nominate a weight.

The split report separates successful percentiles from failures, timeouts and
retry counts. Server and runner clocks are measured independently. SQL and
provider intervals are credited once, including their overlap. Unavailable
columns, unsampled database work and transport residuals are not CPU or provider
processing time. Keep protected logs private; preserve only vetted numeric
receipts and artifact digests before the two-day retention window ends.

Prepare a comparison without starting another evaluation. Supply the saved
`evaluation-comparison` JSON files and their independently recorded SHA-256
digests. To compare ordinal-level source membership, download the split ZIP
artifacts named `evaluation-<dataset>-off-<reader_policy>`. Extract each into a
matching subdirectory of its run’s artifact root, so its score file is at
`evaluation-<dataset>-off-<reader_policy>/scores.json`. For example, use
`evaluation-hotpotqa-off-single/scores.json` for the HotpotQA single-turn job.
Do not mix jobs from different runs or extract multiple score files into the
same directory.

```bash
node tests/eval/scripts/trial-comparison.mjs comparison.md \
  "$current_json" "$current_sha256" "$reference_json" "$reference_sha256" \
  saved "$current_artifacts" "$reference_artifacts"
```

If only the aggregate JSON files are available, omit both artifact roots.
The comparison will report per-source changes as unavailable.

```bash
node tests/eval/scripts/trial-comparison.mjs comparison.md \
  "$current_json" "$current_sha256" "$reference_json" "$reference_sha256" saved
```

To keep verified current per-cell details when no reference is available, omit
all reference arguments and pass `--current-artifacts "$current_artifacts"`.
Artifact roots can be supplied independently as `--current-artifacts` and
`--reference-artifacts`; a reference root requires its aggregate receipt.
A verified current cell does not make a partly failed campaign complete.

Use `accepted` for the selected compatible human-accepted result on the base
lineage, `saved` for a compatible saved baseline, or `historical` for a
descriptive reference. Omit the reference arguments if none is available.
The script writes a new file under ignored `tmp/evaluation-reports/`. It does
not contact GitHub or select a reference by score. To include dates and job
links, export a separate numeric Actions metadata file from read-only inspection
of the exact run and its first attempt. Verify the run ID, runner source SHA and
each expected reader job name against GitHub; record the digest of that file and
supply `--current-actions "$metadata_json" "$metadata_sha256"` (and optionally
`--reference-actions`). This file never modifies the scored artifact. Its
structure is `{run_id, run_attempt, source_revision, created_at, jobs}`; date
is UTC ISO 8601 and each job row contains `dataset`, `reader_policy`, decimal
`job_id` and exact `job_name`. Use an empty jobs list when only the run is
verified. If the metadata is absent, the PR owner adds the verified dates and
cell links before publishing the comparison instead of guessing. Use matching ordinal receipts
for source gains and losses; missing rows or incompatible measurement
identities are unavailable, not zero. The authorized PR owner can apply the
reviewed section without replacing unrelated content. Verify the PR head and
read back the section. Split runs do not update the overall baseline.

For [#1078](https://github.com/markhuangai/dense-mem/issues/1078), the maintainer
approved synthetic validation instead of a live evaluation. This verifies
the infrastructure, not measured production Recall or answer time.

## Delivery and acceptance

Use the [repository validation policy](../../AGENTS.md#release-and-evaluation-rules)
for changes to scoring or retrieval. The hosted synthetic fixture verifies
seed export and restore, both answer policies, answer worker saturation, phase
timings across cutoff outcomes, protected failure capture and owned cleanup.
The registered PostgreSQL regressions cover seed identity, native state,
migrations and sustained Remember intake. Record the tested source and image,
seed pins and run receipts with any measured result.

### Comparing reader inputs

For a manual investigation, use the pinned question roster and both policies. Match each
row in `scores.json` by question ID, condition and policy. Check these fields
separately with `evalharness.CompareReaderInputs`.

| Field | Scope |
| --- | --- |
| `initial_sha256` | Ordered canonical source, Evidence ID and context |
| `reader_input_version`, `reader_input_sha256` | Projection and exact UTF-8 bytes of the first user message for that policy |
| `identity.prompt_sha256` | System instruction shared by the run |

The `memory-calls-v1` projection omits call elapsed time, result correlation
ID, Recall ID and suggested-action Recall event IDs on every turn. Arguments,
order, errors, guidance, quotes, topics, conflicts, remaining call allowance
and nested metadata survive. A clock change leaves the reader hash stable.
An opposing quote can change it even when retrieval matches. Raw calls stay
in protected capture for scoring and recovery.

Answer identities record `history_policy=incremental-history-v1` and
`text_followup_policy=unseen-text-v1`. Each additional user message carries
one new call. Earlier messages stay in order. Eight calls including initial
Recall use eight entries in the last request, down from 36. Verify the source
revision before treating an unversioned run as the cumulative control.

If Recall delivered text for B and A, a text follow-up includes
`"known_evidence_ids":["A","B"]`. The host includes text from Trace, omits
an empty list and stops above 200 IDs. An empty result keeps earlier quotes
available. Returning an excluded ID fails the call. Nonempty exclusions
prevent lexical overlap while refinement still follows the profile.
Use `reader_turn_size` and `host_memory` to separate retries from new calls.

Inspect every missing, extra, duplicate, unverifiable and differing row.
Legacy scores and failed initial calls without identities cannot prove parity.
Different instruction hashes indicate different inputs. Equal first messages
cannot establish equal later turns, answers or live accuracy.

Join protected DEBUG `initial_recall` by run, attempt, dataset, reader cell and
question to `reader_input_identity`, then match policy, condition, operation,
turn and attempt to `answer_request` and `answer_wire_request`. Reassemble chunks in
sequence and verify their count and SHA-256 before inspecting content. Hash
the decoded first user content, excluding outer JSON quoting. Protection may
replace credentials, so only verify exact bytes on an unmodified fixture.

### Fixed retrieval replay diagnostics

Fixed-vector replay is an isolated diagnostic outside live scoring. If the
same query produced different embeddings, the diagnostic rejects the freeze.
Never choose an arbitrary vector. For existing replay reports, use the protected
hosted job log (`gh run view "$run" --job "$job" --log`). Group
`retrieval_replay_comparison` by dataset, pass and question. Check both
overlap runs against L fixed-1 and other second runs against their own
fixed-1. Reconstruct any split event by run and sequence, validating chunk
indices, count and SHA-256. Follow its correlation ID and space to the
`retrieval_replay_candidates` packet. The initial score digest trims outer
whitespace as the scorer does. Delivered context digests retain exact bytes.
Join strict prefixes by request, space and diagnostic capture ID. Check
`retrieval_stage_summary` for counts of source losses, gains and final misses.
A missing availability counter means the stage did not run. To trace a
specific source, join Evidence IDs in the protected packet to the verified
seed mapping inside the runner.

Inspect the first differing stage and rank, membership versus permutation,
context length and digest, then compare source recall and coverage. Private
references contain digests, so no character offset is available across runs.
An upstream-only difference leaves final parity intact. A changed final
packet emits `retrieval_replay_divergence` and fails the aggregate after
collection. Missing joins or frozen-vector mismatches invalidate comparison.
The earlier historical drift remains unexplained. Timing alone cannot
attribute it to an index or a scheduling decision.
