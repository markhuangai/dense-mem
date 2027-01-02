# Runner evaluation and public dataset seeds

Historical Recall captures can contain `suggested_actions`. The replay reader
keeps their original projection. New responses omit that field. Compare
captures with the same client and catalog revision when checking byte
identity. Retirement changes neither cohort definitions nor scoring.

Import new public datasets with local Docker. Stable releases refresh existing seeds on GitHub Actions. Evaluation campaigns and benchmarks
run on GitHub-hosted runners. Selective synthetic unit and policy checks use
`bash scripts/test-evaluation.sh`.

## Build public dataset seeds

Run the builder from a clean tracked checkout on a Linux amd64 machine with a
local Docker daemon, Node.js 24, Git, `flock` and an authenticated GitHub CLI. The builder
compiles its Go helper in Docker from the checked-out commit.

| Argument | Default | Meaning |
| --- | --- | --- |
| `--pr` | Current main release | Use the trusted preview image (`ghcr.io/markhuangai/dense-mem-preview`) for your own open, non-draft same-repository PR |
| `--dataset` | `all` | All five complete public packs, or one named pack |
| `--workers` | `20` | Concurrent Remember requests per dataset, from 1–100 |
| `--skip-ai-security-check` | Off | Skip contextual AI review for the pinned public rows in this build |
| `--resume <build-id>` | New build | Continue a saved local build with its original settings and dated tags |
| `--backfill-headings --parent-release <stable>` | Off | Prepare all five existing stable seeds and stage dated images |
| `--promote-after-smoke <run-id>` | Off | With `--resume`, verify the hosted smoke and request promotion |

For a PR, check out its exact head and wait for GitHub Actions to publish the
production preview. If a head has several publications, the builder matches
the current tag's digest, run and attempt to one GitHub Actions receipt for
this head and current main. It pins the digest in `ghcr.io/markhuangai/dense-mem-preview`
and still accepts pre-cutover `dense-mem` receipts. On current main, omit
`--pr` to use the newest reachable published release, including an RC.

Local preparation requires repository-admin access. On resume and before
pushing dated images it rechecks the source and resolves the preview or
release tag again. A changed digest stops the build even if the commit is
unchanged. These local checks do not read CI results.

The queued publisher independently requires successful Repository
CI, CodeQL analysis, CodeQL and Production image E2E before moving a dataset
alias. For a release worker it checks both main CI and the merged PR.
A dated image can therefore exist while promotion is blocked.

```bash
node tests/eval/scripts/local-seeds.mjs --pr 777
```

### Prepare headings on existing seeds

Use a stable release whose five automatic refresh images still match the five
`-latest` tags. For example, from your PR checkout run the following
command with the dedicated settings below.

```bash
node tests/eval/scripts/local-seeds.mjs --pr 777 --backfill-headings --parent-release v2.9.8
```

1. The builder pins the release, all five parent digests and the worker before
   generation. A newer eligible release, including an RC, blocks the requested
   suffix. Keep the original dated tags intact.
2. Each restored database keeps its Evidence, partitions and mapping. Topic
   maintenance stays off and paused. The local worker fills missing headings and
   vectors. An explicit skip is a decision. No Remember import, Decision API
   key, scoring or import options apply. Use `--resume <build-id>` to resume the
   same worker and parents. Exhausted decisions stay exhausted.
3. A clean boot with model endpoints disabled must reproduce the import
   fingerprints and heading proof. Each verified image is uploaded under a new
   shared UTC timestamp and the selected release, such as
   `popqa-20261225T120000000Z-v2.9.8`. The existing aliases remain in place.
   Save the build ID and suffix from `seed_batch_staged`.
4. On explicit request, run the [live smoke](#run-an-evaluation) on that PR
   branch with `image=test-777`, all five datasets, four workers and the new
   dated suffix. After all 50 answers pass, use its Actions run ID.

```bash
node tests/eval/scripts/local-seeds.mjs --resume "$build_id" --promote-after-smoke "$run_id"
```

The builder checks the smoke report against the staged digests, worker, source
and settings. The queued publisher on main verifies each candidate before moving
its alias. The builder checks all ten tags. On interruption repeat the same
promotion command only while the checkout, worker and release remain eligible.
If an input changes during promotion, preserve the dated images and reconcile
any partially updated aliases before using `latest` for a full run.

### Import a fresh corpus

A fresh import uses the shared empty bootstrap and processes one dataset at a time.
For a bootstrap at v2.8.0 or later that predates the v2.9.9 checkpoint, the
builder runs the pinned v2.9.9 installer on the disposable restore before
starting the selected image. This preserves the shared archive and its
team identity. Resuming a retained import volume skips that step.

If the bootstrap is missing, the local builder initializes `bootstrap-latest`
directly after a clean restore. Use a tested source for this operation. The
dataset publisher does not validate bootstrap initialization.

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
The builder needs GitHub CLI access with Actions write permission to
dispatch the active workflow on main. A fresh import uploads the verified dated image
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
version, even if there were no pending migrations. Refresh keeps the incoming
`seed.json` build and import fields and records its own release and predecessor
in image labels. On prepared seeds it preserves the original heading record
byte for byte and checks the database against it on both boots. Incompatible
headings block refresh and require a separately authorized preparation.
The publisher verifies all five dated images before advancing any dataset
alias, then checks all ten tags. Local imports use this same queue to promote
one dataset. A stale or ambiguous predecessor blocks promotion.

GHCR updates aliases one at a time. For a consistent batch during publication
select the common dated suffix after all five dated images are verified. A local import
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
selects the runtime. Both live checkboxes default off. With multi-hop enabled, the
workflow rejects `single+multiple` before starting any dataset. Choose
`reader_mode=single` or disable multi-hop to use both readers.

- `reader_mode=single` uses one reader. Select `single+multiple` to add
  `multi_turn`. Both readers start from copies of the same first Recall.
- `multi_hop=true` lets the server make up to two grounded lookups inside
  each Recall. Set it to `false` to disable them for either reader selection.

| Example | `enable_decision_api` | `multi_hop` | Initial Recall |
| --- | --- | --- | --- |
| A | `false` | `false` | Hybrid retrieval only |
| B | `false` | `true` | Hybrid retrieval and generative hop assessment |
| C | `true` | `false` | Hybrid retrieval and Decision reranking |
| D | `true` | `true` | Decision reranking and Decision hop assessment |

With Decisions checked, the evaluator enables reranking on the disposable
server and uses the live API for eligible ranking and hop assessments.
Unchecked runs omit the Decision key and can still use generative hops.
Saved production preferences have no effect on these runs.

Fixtures always use both readers with hopping disabled. Archived trials
remain available for offline analysis only.

| Workflow ref and mode | Selection and behavior |
| --- | --- |
| `main` or an owned PR branch, live | Enter a preview tag such as `test-777`, a prerelease or a release. Shared scoring runs one job per selected dataset with four answer workers by default (4–10). |
| Supported branch, fixtures | Synthetic scoring without live providers. |

The only required input is `image`. Preview tags resolve in
`ghcr.io/markhuangai/dense-mem-preview` and release tags in
`ghcr.io/markhuangai/dense-mem`. A full tag or digest reference can name
either package. The workflow pins the selected digest once and reports the
scoring method, requested image, digest, image revision and runner revision.
Changing a tag later does not change an active run. Shared scoring uses the
latest seed for each dataset unless you specify a compatible dated
`seed_version`. All selected datasets use that suffix. Select different
suffixes in separate dispatches. The aggregate records the requested version
and each available dataset’s pinned seed digest.
The concurrency limit is `floor(20 / answer_workers)`.

Choose one `scoring_set` for every selected dataset. Each job verifies the
complete seed and both source files before scoring. The five dataset checkboxes
still control which jobs run.

| Live scoring set | Questions per dataset | Five datasets, single reader | Five datasets, both readers |
| --- | --- | ---: | ---: |
| `full` (default) | All 1,000 in source order | 5,000 answers | 10,000 answers |
| `quick-100` | Same 100 from a fixed shuffle | 500 answers | 1,000 answers |
| `smoke-10` | First 10 in source order | 50 answers | Unavailable |

To compare builds quickly, add `-f scoring_set=quick-100` to the manual
dispatch. Selection v1 sorts the original question IDs by the SHA-256 of
`dense-mem-quick-v1`, one line feed and the ID in UTF-8. It takes the first
100, breaking ties by numeric source index. The image, seed tag, worker count
and other selected datasets have no effect on that order. Full covers the
remaining 900 questions too. Seed startup and verification still take time.

For a separately requested preflight, replace the retired `-f smoke=true`
with `-f scoring_set=smoke-10`. Choose a heading-capable image, prepared seeds,
`reader_mode=single` and `multi_hop=true`. Ordinary smoke accepts either Decision setting.
Heading promotion still requires Topics off and Decisions on for all five seeds.
Both samples are excluded from full benchmark receipts. For `mode=fixtures`,
leave the set at `full` to run the seven synthetic questions.

Use a current image that supports OpenAI Decisions and the multi-hop Recall
control API. Only configured live scoring requires the `DENSE_MEM_EVAL_DECISION_API_KEY`
Actions secret. It can have the same value as the embedding or generation key.
The workflow requires an explicit value and reports `decision_api_key` if
it is missing or invalid. Fixtures and seed jobs have no Decision credential.

Use a fresh manual dispatch on GitHub-hosted runners. Both dispatch actors
must be administrators. For a workflow from a PR branch, use your current open,
non-draft PR in this repository targeting `main`. The workflow checks that
source independently of the runtime image. Repository CI, review, preview
status and full production E2E results do not control evaluation.

Check the failed Actions step for `evaluation_failed`, its stage and reason.
Reconcile ambiguous submissions before requesting another run.

This example selects HotpotQA on a preview image.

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
canonical and search fingerprints, and embedding contract. Every restored seed starts with Topic maintenance disabled, paused and drained.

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

### Compare Topic automation

**Enable Topic assignment** (`enable_topics`) and **Enable Decision API**
(`enable_decision_api`) both default off. Each live dispatch scores one
condition per dataset. To compare Topics, request two runs with the same
dated seed digests, image, reader, hop setting, Decision setting, workers
and question roster. Change only `enable_topics`. Check the reported
`condition`, `prepared_topics` and `server_settings` on both runs.

Topics on uses prepared Topic links and equivalence grouping. Topics off
keeps ordinary retrieval and headings. Seeds without Topic preparation
work only with Topics off. The evaluator checks prepared data in either
mode and keeps maintenance paused. Missing or changed proofs stop scoring.
There is no live catch-up or write probe.

### Temporary HotpotQA comparison

Only the experimental branch `eval/hotpotqa-quick100-pilot` accepts the
[locked snapshot](../../internal/evalharness/hotpotqa_pilot.json) in a manual
**Run evaluation** request. Select only HotpotQA, the pinned application,
the temporary seed tag, `quick-100`, the single reader, server multi-hop,
four workers and Decisions off. Change only `enable_topics` between runs.
Compare the same question IDs for exact match, F1 and changes in
`answer_sha256` (the question ID, newline and answer text hashed together).

This pilot trusts the frozen image. The runner loads the scoring map and
canonical Evidence once, keeps maintenance paused and selects Topic reads.
Reported seed digests come from the export. The pilot skips seed rescans
before and after scoring. Ordinary runs keep their verification steps.

The full corpus has 13,628 direct assignments, 181 uncategorized outcomes
and one failed assignment. Maintenance stays paused with 11,578 Topics
awaiting consolidation. This snapshot cannot qualify for seed promotion.
The comparison includes equivalence grouping and covers one dataset.

### Build a prepared Topic batch

Use the dedicated local Docker seed environment with the exact reviewed PR
head and its published preview. A fresh HotpotQA pilot may start while that
preview's CI and production E2E are still running. CodeQL must pass first.
Any failed validation blocks startup. Resuming, starting the other four
datasets and uploading images all require successful full validation.

```sh
node tests/eval/scripts/local-seeds.mjs --prepare-topics --pr "$pr" --parent-release v2.9.9 --workers 64
```

The builder checks the five stable parents, migrates copies to schema v3
and preserves heading labels and import provenance. The dated tag suffix
identifies the parent release. Use a v3-compatible reader. HotpotQA goes
first. With a passing cold restore and full validation, four parallel
builds follow.

For `--prepare-topics`, `--workers` limits generation requests in flight
across the batch. Choose a multiple of four from 4 to 64 (default 64).
HotpotQA uses the entire budget. Each later dataset has one quarter, even
when another dataset stops. Each server also allows two embedding requests.
These limits include native retries. The checkpoint pins the worker count.

HotpotQA starts at 400 generation requests per minute. After each five
minutes of successful provider calls, its limit rises to 600 and then
800. A transport failure or a gap of more than a minute between successes
resets the healthy period. HTTP 429 reduces the limit one step, continuing
from 400 to 200, 100 and then 50 if needed. Requests already in flight count as
one reduction. The builder honors the provider's bounded `Retry-After`.
For a temporary HTTP 429, it resends the same request only after recording
the failed attempt. Rate retries and quote repairs share the three-attempt
limit. Exhausted credits and failed accounting stop the request immediately.
Each of the four parallel servers follows the same steps independently at
one quarter of these rates. A resume starts at the initial rate. Actual
throughput depends on latency and available work. Check the private
`topic_seed_generation_rate` records for the target, elapsed time, request
count and 429 responses. The 330-minute deadline per dataset still applies.

Keep at least 64 GiB free on the Docker filesystem for private server logs,
in addition to space for the databases and exports. HotpotQA can retain up
to 64 GiB of logs before compression. Each of the four parallel servers
can retain 16 GiB. After the server stops, the runner has up to an hour
to stream and verify those logs offline. A missing startup record or an
unmatched provider exchange blocks the capture receipt and export.

The complete catch-up covers assignment, vectors, consolidation, placement
and equivalence. Each dataset needs at least 98% direct membership among
distinct eligible Evidence, with 99% as the target. Every other item must
be explicitly uncategorized.

If HotpotQA fails, the other builds stay idle. After it passes, a failure
pauses and drains only the affected dataset. The others finish independently.
The command waits for all four, names every failed dataset and withholds
uploads if any failed. An operator interrupt still stops the whole build.

Keep the private checkpoints and verified exports on the same Docker daemon.
If a checkpoint contains prior batches, the builder must verify them against
its private `topic-capture.json` receipt. Without that proof, preserve the
checkpoint for diagnosis and request a fresh build. A stored terminal failure
requires a separate repair decision. Resume never retries or skips it.
After reviewing the failure and authorizing recovery, use `--resume "$build_id"`
with the original checkout and credentials. The builder rechecks completed
exports without repeating their provider work.

An independently verified private copy can retain work from a previous
worker. The private controller keeps the original checkpoint and capture
file intact and assigns the copy a separate build ID and volume. Its version
2 Topic label records both worker identities, the prior batch count and
the digests of the frozen capture and transition record. Only the private
builder can verify that label during a local cold restore. Ordinary resume,
scoring, staging and promotion reject it. Changing workers does not clear
failed assignments or reset their retry history.

After all five cold restores pass, the builder stages dated tags. Separately
request Smoke 10 from the PR branch using its preview and that dated suffix.
Select all five datasets, Topics on, Decisions off, single reader, multi-hop
on and four workers. After 50/50 answers, verified capture and cleanup and
human merge, request the queued promotion from a compatible checkout with

```sh
node tests/eval/scripts/local-seeds.mjs --resume "$build_id" --promote-after-smoke "$run_id"
```

Only the trusted main publisher moves aliases. If publication is interrupted,
review the changed, held and pending tags before requesting recovery.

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
attribution/licensing limitations. QASPER and user-supplied question lists are
excluded. Downloaded sources, databases and runtime files stay in private
temporary directories on the build host or runner.

Each question starts with one accepted initial Recall. Single-call answers use that result. Multi-turn can make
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
equivalent IDs cannot inflate retrieval. Multiply selected question counts by the
reader count. Failed and missing answers count toward the selected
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
count, and the local import builder records its requested import workers.

Live scoring allows five HTTP attempts per logical memory call and five
per answer turn, including regenerations. An invalid fifth response ends
the turn even if schema attempts remain. Network failures, interrupted
responses, request timeouts and HTTP 400–599 can retry. An HTTP 429 with the structured error code
`credit_balance_exhausted` ends that request immediately. A single valid
`Retry-After` in seconds or HTTP date sets the delay. Zero or a past date
allows an immediate retry. Otherwise a missing or invalid header means
60 seconds, including for 524. Response bodies cannot change the delay.
Five failures without headers mean four waits totaling 240 seconds.
Cancellation and the model deadline take precedence.

A 429 pauses new answer dispatches for that dataset. Waiting releases
worker capacity while preserving the conversation. At most twice the worker
count can have questions in progress. Retries consume no extra reader turns
and never repeat a successful Recall to regenerate an answer. Exhausting
the first Recall fails all selected readers for that question. Independent
questions can continue. Structured MCP errors inside a successful HTTP
response end the call. Usage stays unavailable when unobserved.

Open the scoring step in Actions or use `gh run view <run> --job <job> --log`.
Look for `eval_startup` to identify the last setup phase. While the server
starts, readiness waits report elapsed time every 30 seconds. Live startup
failures print protected server diagnostics in the scoring step when available.
If capture fails, check **Preserve protected startup failure logs**.
During local heading preparation, `eval_heading_progress` reports inspections,
assessments, embedding batches and retries at startup, every minute and at
the readiness boundary. Inspections include repeat visits.
Scoring streams protected diagnostics directly to the job log, including
progress, answer attempts, HTTP status, retries and capture failures.

After server shutdown, check `decision.exchange.completed` in the protected
log. Each batch or retry with `diagnostics.http_ms`, including zero, counts
once in `server_usage` under `recall_reranking` or `recall_evidence_assessment`.
Pre-dispatch rejections have no HTTP timing and do not count. Decision totals
sum reported input and output tokens. Missing usage stays unavailable.
Wire timing such as `headers_ms`, `body_ms` and `http_ms`
does not separate provider queue time from inference.

Check `answer_transport_retry` for hint source, rejected headers, effective
retry limit and retries remaining before scheduling,
due time and reason. Compare its planned wait with `answer_retry_wait`
for actual time through readmission or cancellation. Sum `timer_ms`,
`slot_ms`, `admission_ms` and `overhead_ms`. Null means skipped. Without
a parked worker, admission includes the delay. Check `interrupted_stage`
before interpreting partial intervals. Check `memory_transport_attempt` and
`memory_retry_wait` for individual requests and waits. Only the accepted
first Recall contributes lookup metrics once per question. Initial security rejection stays content-free. For failures,
`eval_seed_pin_failed` gives the input and reason. Read the first typed capture
failure in `eval_capture_unavailable` or `eval_capture_failed`, including the
phase, record kind, sequence when assigned, and budget or sink error.
Protection failures name the check (`payload`, `chunking`, `metadata` or
`chunk_serialization`). Use the run, question, attempt and sequence fields when records interleave.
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

Model work stops after 330 minutes per Full or Quick job or 30 minutes per Smoke job. Hosted jobs end after
360 minutes. The runner stops the owned server before collecting terminal logs.
A direct interrupt before cutoff makes the runner stop its owned server immediately,
skip the maintenance drain and confirm exit before protected capture. At the
model deadline the workflow initiates the stop.
The preservation window allows up to two minutes for shutdown and up to twenty
minutes for capture. A verified pre-cutoff result can finish capture during
that window. Interrupted model work or incomplete capture fails the dataset.
Scoring jobs use `fail-fast: false`. The runner checkpoints numeric scores
after each policy. A scoring process failure fails the job immediately.
The workflow never restarts scoring. It can recover verified scores from
the same job attempt before cleanup and numeric upload. Recovered reports
remain incomplete against the full selected denominator. Keep raw
checkpoints private. A runner loss or failed upload can leave a dataset unavailable.

Read the Actions summary for counts, retrieval and answer scores, available
usage and timing by dataset and policy. Both numeric uploads request 90 days. Check actual expiry in Actions. The Full `evaluation-<dataset>-off` artifact contains selected
reader scores and its cleanup receipt. The suffix is `-enabled` for prepared Topic reads and `-off` otherwise. `evaluation-comparison` contains only the current aggregate.
Quick uses `evaluation-quick-<dataset>-off` and `evaluation-quick-comparison`.
Smoke uses `evaluation-smoke-<dataset>-off` and `evaluation-smoke-comparison`.
Recovery checks the same ordered question IDs against the workflow matrix.
On `evaluation_roster_mismatch`, check the run, dataset, scoring set and
expected and observed digests in the failed step before comparing scores.

In `scores.json`, join `initial_recall.outcomes` to scores by question ID.
Count each assignment once. The caller duration includes admission, retries
and validation. Worker scheduling and reader time are separate. Pool validated
durations for nearest-rank p50 and p95. Compare strictly below 500 ms against
all assignments. Timely any/all sentence counts exclude degraded calls.
A null support measurement is unavailable. A measured zero means no complete
labeled sentence appeared in the returned top ten. The aggregate reports
the delivered/mapped distribution without setting a quality threshold.

If a job fails, inspect the first failed step for that run, attempt and
dataset. Check authorization, seed verification, scoring, protected capture,
cleanup and artifact transfer. A failed download makes all unverified counts
unavailable. After a successful download, verified partial results stay
visible against the full selected denominator. Keep protected logs and vectors private.

Each configured live dataset server uses OpenAI Decisions at `https://api.openai.com/v1`
with `gpt-6-luna`, 32,000 input tokens per request and question, a ten-second
timeout and concurrency four. The evaluator verifies effective reranking before and after scoring.

Before scoring, the runner verifies the disposable server and database,
sets **Multi-hop Recall** through its private Control Portal and independently
reads it back to confirm the requested boolean. The same setting covers the shared first Recall and later
multi-turn searches. Production defaults stay unchanged. An incompatible API,
provider mismatch or unconfirmed setting stops live scoring. Check the
`server_settings` event for the effective flags. Expansion is observed later
on the first text ranking packet.

The shared initial Recall can make extra server lookups. The `hop_1` and
`hop_2` rows count each lookup once per dataset and exclude subsequent client
calls. Recall@1/5/10 averages the fraction of distinct gold sources among
eligible hits at the corresponding ranks for measured lookups. An empty
measured search scores zero. A missing ranking has no score. Check attempted
and measured counts, including partial coverage. The report distinguishes
disabled hopping, no attempts and unavailable records. Enabling multi-hop
allows extra lookups when the initial evidence is insufficient.

### Optional manual comparison

Save the run URL and numeric reports. You can review them alongside a previous
run later. The workflow never fetches that run, reruns its image or gates CI
or merge on a score difference. Match `scoring_set`, `selection_version` and
each dataset's `roster_sha256`. The ordered IDs are in `initial_recall.outcomes`
in `scores.json`. A sample position can differ from the original source index.
Check the image digest, runner source,
dataset locks, seed digests, reader selection, hop setting, scoring policy,
model, worker settings and
coverage before interpreting a change. Report other differences explicitly
and avoid attributing the result to the image alone when inputs differ.

Replace [baseline.json](baseline.json) only after a newer verified complete
shared campaign with `full_public_campaign=true`. Preserve historical evidence.

## Delivery and acceptance

Use the [repository validation policy](../../AGENTS.md#release-and-evaluation-rules)
for changes to scoring or retrieval. The hosted synthetic fixture verifies
seed export and restore, both answer policies, answer worker saturation, phase
timings across cutoff outcomes, protected failure capture and owned cleanup.
The registered PostgreSQL regressions cover seed identity, native state,
migrations and sustained Remember intake. Record the tested source and image,
seed pins and run receipts with any measured result.

### Comparing reader inputs

For a manual investigation, compare reports with the same reader selection.
Older reports without `reader_mode` require both policies. Use the pinned
question roster and match each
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

## Measuring search headings

For a heading-capable image, choose a prepared seed. Its
`io.dense-mem.eval.headings` label binds the worker revision, digest and model,
the immutable parent for backfills, the original import revision and release,
source fingerprints, counts and digests of the embedding contract, active search
generation and headings. In a local backfill, `source_revision` and `base_release` in
`seed.json` identify the builder and its release. Read `original_import` in the
label for the preserved corpus origin.

Live scoring holds maintenance closed on the disposable restore. The runner
checks all eligible decisions and vectors under a lock and compares the result
with the pinned proof before and after scoring. A missing label
(`seed_heading_proof_incompatible`), incomplete coverage, changed membership
or historical provider work fails verification. Select the right dated seed or
[prepare it locally](#prepare-headings-on-existing-seeds) before requesting a
new run. For a failed build, check `eval_heading_progress.failure_reason` and
the protected worker attempts. A scheduled retry or an active fifth attempt
can still finish. A confirmed terminal failure ends preparation immediately.

Report heading preparation separately from question latency. Title, generated
and skipped counts describe the public seed, whose documents already include
title lines. They cannot establish performance on untitled private notes.
Both readers share the initial Recall. Comparing their scores cannot isolate
the heading effect. Withhold source gains and losses when the reference
lacks equivalent source membership.

Shared-reader reports use nearest-rank p50, p95 and p99 from completed
answers for client first Recall and total answer time (including that Recall).
Failed answers have a separate elapsed-time distribution. Missing rows have
no timing. A missing or invalid duration makes its distribution unavailable.
These client measurements cannot identify server search, SQL, provider,
queue, backoff or overlapping time. Timeout counts are also unavailable.
Quote validity uses observed citations. Exact matches citing every gold
source use all expected answers as the denominator. Equal-weight single-turn
means require every dataset in the group to be complete with verified cleanup.
