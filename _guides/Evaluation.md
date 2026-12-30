---
title: "Evaluation"
permalink: "/Evaluation/"
legacy_source: "Evaluation.md"
workflows: ["evaluate"]
---

# Evaluation

The manual **Run evaluation** workflow measures one compatible production
image against selected PostgreSQL seeds. It uses the current answer
instructions and the supported MCP Recall and Trace tools. Compare saved
reports separately. An evaluation has no effect on CI or merge readiness.

## Choose one Recall setup

For each explicitly requested run or retry, start a fresh [manual dispatch](https://github.com/markhuangai/dense-mem/blob/main/.github/workflows/run-evaluation.yml) on GitHub-hosted runners. **Re-run jobs** is rejected. Both the dispatching and triggering users must be repository administrators.

**Use workflow from** selects the workflow and runner code. Choose `main` or the current head of your own open, non-draft PR in this repository targeting `main`. The separate `image` input selects the runtime. A published preview can be evaluated while PR checks are running, failed or absent. Verify deployment separately.

| Input | Default | What to select |
| --- | --- | --- |
| `image` | Required | One compatible Linux amd64 production image with verified source metadata. See [supported references](#image-boundary-and-tool-surface). |
| `mode` | `live` | Use `fixtures` for synthetic checks with both readers, hopping off and no live providers. |
| `scoring_set` | `full` | Choose `quick-100` for repeatable comparisons or `smoke-10` for a preflight. Fixtures require `full`. |
| `topic_baseline` | `false` | Enable the [Topic comparison](#compare-topic-automation) on supported workflow revisions. |
| `reader_mode` | `single` | `single+multiple` adds a multi-turn reader. Live scoring rejects it when `multi_hop=true`, even with `decision_provider=absent`. |
| `decision_provider` | `default` | Use the configured provider and saved reranking preference, require reranking with `configured`, or omit the Decision credential with `absent`. |
| `multi_hop` | `true` | Allow up to two additional server lookups per Recall. Choose `false` to disable them. |
| `seed_version` | `latest` | One common suffix for the selected seeds. Use a compatible dated suffix to reproduce a run. |
| `answer_workers` | Blank, meaning 4 | Use 4–10 per dataset. Values outside that range fail validation. |
| `run_hotpotqa`, `run_musique`, `run_2wikimultihopqa`, `run_nq_rear`, `run_popqa` | Each `true` | Select each live dataset independently. Selecting none is rejected. |

In ordinary scoring, each selected live dataset runs once. An incompatible seed leaves that dataset incomplete. Other verified datasets can finish. The workflow does not try another setup or compare past runs.

The `scoring_set` dropdown applies to every selected dataset. Check that
the selected workflow branch exposes it. With `single`, the reader answers from the initial
Recall. With `single+multiple`, a second reader can ask for more Evidence.

| Live scoring set | Questions per dataset | All five with `single` | All five with `single+multiple` |
| --- | --- | ---: | ---: |
| `full` (default) | All 1,000 | 5,000 answers | 10,000 answers |
| `quick-100` | Same 100 from a fixed shuffle | 500 answers | 1,000 answers |
| `smoke-10` | First 10 in source order | 50 answers | Unavailable |

For example, to measure only HotpotQA, select an available preview such as `image=test-777`, set `mode=live` and `reader_mode=single`, leave `run_hotpotqa=true` and clear the other four dataset boxes. Choose **one** of the following input pairs. All four use managed embeddings.

| Example | `decision_provider` | `multi_hop` | Initial Recall |
| --- | --- | --- | --- |
| A | `absent` | `false` | Hybrid retrieval only |
| B | `absent` | `true` | Hybrid retrieval and generative hop assessment |
| C | `configured` | `false` | Hybrid retrieval and Decision reranking |
| D | `configured` | `true` | Decision reranking and Decision hop assessment |

For B, removing the Decision credential selects generative hop assessment. Simply switching off **Recall reranking** disables the ranking step only. With `default` and hopping enabled, the configured Decision provider can still assess whether another lookup would help. Explicit C and D fail if the saved preference disables reranking.

Choose an image exposing both Decision and multi-hop Recall controls. For `default` and `configured` live runs, set the `DENSE_MEM_EVAL_DECISION_API_KEY` Actions secret explicitly. A missing or invalid key fails with `decision_api_key`. The disposable server uses `gpt-6-luna` for Decisions. **Service settings → Model decisions → Recall reranking** defaults on with a configured provider. The runner checks the effective route and hop setting before preparation and again at scoring.

The runner saves `multi_hop` on each disposable live server and reads it back
before scoring. With it on, even one client call can trigger extra server
lookups. With it off, a multi-turn reader can still make more client calls.
Production defaults to off. Synthetic fixtures continue to exercise both readers.

**中文说明** 选择一个兼容的镜像和数据集。默认使用单轮回答（`single`），评估服务器默认开启多跳召回。
在 `scoring_set` 中选择每个数据集的题量。`full`（默认）使用全部 1,000 题，`quick-100` 每次使用固定打乱顺序后的前 100 题，便于比较不同版本。比较时请核对每个数据集的 `roster_sha256`。`smoke-10` 按文件顺序取前 10 题，仅用于预检，需使用单轮回答、已配置的 Decisions、多跳召回和已准备好标题的种子。旧命令中的 `smoke=true` 请改为 `scoring_set=smoke-10`。
实时评估默认使用 Decisions。选择 `absent` 可停用决策模型，选择 `configured` 时必须已启用重排。只有关闭多跳召回才能选择 `single+multiple`。此时，两种回答共享首次召回结果，每个问题分别计分。关闭多跳不会禁止多轮回答继续检索。
生产环境默认关闭多跳。历史报告单独比较。

## Compare Topic automation

For a separately authorized comparison, use a workflow revision that exposes
`topic_baseline`. Select live Quick 100, a single reader, configured Decisions,
multi-hop and four workers. Verify the selected production image and runner
revisions independently. A source change alone does not establish release
availability.

Each selected dataset gets two fresh copies of the same verified seed.
Both require prepared headings and reject new heading work. One
stays off. The other organizes the complete corpus and pauses background work
before scoring with Topic reads enabled. If organization cannot settle in
time, the comparison stays incomplete. Open the dataset’s
`evaluation-topics-<dataset>-enabled` artifact and check `progress.json`
for the last recorded coverage and usage. The write and repair examples
run on a separate disposable database.

Use `evaluation-topics-comparison` to compare matched questions. Check
the number of measured results, retries, token reports and missing values.
Costs appear only when reported. With Topics off, the direct-filter probe
records the search as unavailable and excludes it from scored misses.
Repetition is scored on examples with known matching meanings. See the [evaluation guide](https://github.com/markhuangai/dense-mem/blob/main/tests/eval/README.md)
for the reporting procedure and retention limits.

## Image Boundary And Tool Surface

The hosted runner uses a digest-pinned Dense-Mem production image. On either supported branch,
bare PR preview tags (`test-<PR>`) in **Run evaluation**
resolve to `ghcr.io/markhuangai/dense-mem-preview`, while release and prerelease
tags resolve to `ghcr.io/markhuangai/dense-mem`. A full GHCR reference can specify a tag or digest in either package. Each dataset
job boots its own pinned PostgreSQL seed in fresh writable storage. The runner
verifies authenticated scope, source mappings, canonical Evidence, and search
state before and after scoring. Ordinary scoring keeps Topic organization disabled and drained. Use the local Docker builder for fresh corpus imports.

The [stable seed refresh workflow](https://github.com/markhuangai/dense-mem/blob/main/.github/workflows/refresh-evaluation-seeds.yml)
takes effect on the first qualifying release after it reaches main. After image
promotion and stable release publication, it migrates copies of all five seeds
with that production image. It checks a fresh boot and the original data before
publishing dated versions. The publisher verifies every dated version before
moving the five `-latest` tags. The same queue promotes verified local builds.
With prepared seeds, refresh preserves the heading record and checks the
migrated database against it on both boots. A mismatch blocks publication.
[Repository evaluation guide](https://github.com/markhuangai/dense-mem/blob/main/tests/eval/README.md)

## Current Evidence Evaluation

Each question starts with one Recall. When both readers run, each receives an independent copy of that result.

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart TB
  Inputs["Select datasets and production image"] --> Pin["Pin image and seed digests"]
  Pin --> Restore["Restore and verify each seed"]
  Restore --> Select["Apply the selected question list"]
  Select --> Recall["Recall once per selected question"]
  Recall --> Single["Score single-turn answer"]
  Recall -->|single+multiple| Multi["Score multi-turn answer"]
  Single --> Verify["Verify state and collect protected logs"]
  Multi --> Verify
  Verify --> Report["Retain dataset reports and aggregate"]
```

The published packs are HotpotQA, MuSiQue, 2WikiMultiHopQA, NQ Rear, and PopQA.
Each contains 1,000 locked questions. The multi-turn policy may make
up to eight memory calls including the initial Recall. Scoring uses the locked answer aliases,
citations and canonical source mappings.

The [answer scorer](https://github.com/markhuangai/dense-mem/blob/main/internal/evalharness/report.go)
records `public-rag-em-f1-canonical-sources-v2` for answers.
Check the report’s scoring policy before comparing runs.
The source revision alone does not establish release or deployment availability.

The upstream rubric can give full credit when normalization reduces both
strings to empty. Dense-Mem v2 gives a blank prediction zero exact match
and zero F1 and ignores blank aliases. If both nonblank strings normalize
to empty, they must match literally after trimming whitespace and ignoring
case. Against the alias `!!!`, a blank or `???` earns 0/0 and `!!!` earns 1/1.
Other answers retain normalized exact match and token F1, taking the best
score for each metric across eligible aliases. Keep historical v1 results
separate. Retrieval still uses `initial-recall-canonical-sources-v1`.

### Comparing reader inputs

For a same-policy review across runs, check saved `scores.json` files against
each dataset’s locked question list. Match each entry by dataset, `question_id`,
`condition` and `policy`. Expect a `single` row per question and a `multi_turn` row only for `single+multiple`. The `off` condition refers to Topic maintenance. Check the hop setting independently. Flag every
missing, extra or duplicate row before interpreting score changes.

| Compare | What a match establishes |
| --- | --- |
| `initial_sha256` | Recall delivered the same ordered canonical sources, Evidence IDs and context. |
| `reader_input_version` and `reader_input_sha256` | The same projection produced the same first user message for that policy. |
| `identity.prompt_sha256` | Both runs used the same system instruction. |
| `identity.history_policy` | Both readers added memory calls to the conversation in the same way. |
| `identity.text_followup_policy` | Both readers applied the same exclusions to text searches. |

The [reader](https://github.com/markhuangai/dense-mem/blob/main/internal/evalharness/host.go)
uses `memory-calls-v1`. A slower Recall or a new request ID leaves the reader
hash unchanged. Changing a conflict quote can change the reader hash even
when the retrieval hash matches. Check every mismatch. A missing version or
hash, including on legacy rows, leaves the comparison unverified.

With `incremental-history-v1`, each user message carries the newest memory
call. Earlier messages stay in order, so the reader can still cite the first
passage after an empty search. The eight-call budget includes the initial
Recall. At eight calls, the last request contains eight call entries. The
cumulative reader repeated earlier calls for a total of 36 entries in that
request. Check the source revision before treating an unversioned run as
the cumulative control.

With `unseen-text-v1`, a text follow-up after seeing passages B and A sends
`"known_evidence_ids":["A","B"]`. The sorted IDs include text delivered by
Trace. A reference to an equivalent Evidence ID alone does not count. The
host omits the field when the list is empty and stops if it exceeds 200 IDs.
An empty response is valid. Returning an excluded ID fails the call and
stops the conversation. Earlier passages remain available for Trace and
citations throughout a successful conversation.

Exclusions also prevent concurrent lexical preparation and embedding.
Local refinement still follows the retrieval profile. Compare the combined
host when interpreting quality, token usage and timing. A matching first
message alone cannot show which later calls changed.

A changed instruction hash indicates another difference between runs.
Matching first messages leave later calls, answers and live accuracy open.
The [comparison code](https://github.com/markhuangai/dense-mem/blob/main/internal/evalharness/report.go)
describes this source revision. Check release and deployment status separately.

## Validate And Smoke-Test

Use `mode=fixtures` in **Run evaluation** on `main` or your PR branch with a
supported image. Leave `scoring_set=full` for the seven synthetic questions.
Fixtures do not accept a trial selector, require the dedicated
live Decision key, or measure live model quality. Synthetic recovery checks run
inside the fixture suite. The hosted fixture
builds and boots one synthetic seed and scores both answer policies with a
deterministic provider. It exercises cutoff, protected log capture, and
cleanup. See the [repository evaluation guide](https://github.com/markhuangai/dense-mem/blob/main/tests/eval/README.md#delivery-and-acceptance)
for the fixture size and covered regressions.

## Matched Campaign And Comparison

In **Run evaluation**, choose **Use workflow from** for the evaluator source and enter a compatible preview, prerelease or stable release tag in `image`. A full Dense-Mem GHCR reference with a digest is also supported. The workflow pins that digest once. Check the scoring method, requested image, image revision and runner revision in the summary before comparing results.

Live runs select all five datasets by default. Select at least one. `seed_version` defaults to `latest`. Prefer a dated suffix for reproducibility because the five tags move individually. One suffix applies to every selected dataset. Use separate runs for different suffixes. Check the requested version in the aggregate and each pinned digest in its dataset report before comparing runs.

For a quick comparison, choose `quick-100` or add `-f scoring_set=quick-100`
to a manual dispatch. The [selection policy](https://github.com/markhuangai/dense-mem/blob/main/.github/scripts/evaluation-policy.mjs)
uses a fixed shuffle of original question IDs per dataset. Each build sees
the same 100 questions, even if worker counts or the other datasets change.
Each job still verifies the full seed and both source files. Use Full to
measure performance on the remaining questions too.

For a separately requested preflight, replace `-f smoke=true` with
`-f scoring_set=smoke-10`. Choose a heading-capable image, prepared seeds,
`reader_mode=single`, `decision_provider=configured` and `multi_hop=true`.
Only a matching five-pack Smoke report can support staged seed promotion.
Both samples stay separate from the full benchmark.

Shared evaluation defaults to four answer workers. Set `answer_workers` between 4 and 10. With ten workers, at most two
datasets score concurrently. Each dataset preserves its own numeric report for the selected readers. The aggregate keeps
the full selected denominator when a seed, score, capture or cleanup is
incomplete.

| Report | What to read |
| --- | --- |
| `evaluation-<dataset>-off` and `evaluation-comparison` | Full per-reader scores, timing and usage, plus combined results and any missing datasets. |
| `evaluation-quick-<dataset>-off` and `evaluation-quick-comparison` | Fixed sample scores and selected question counts. |
| `evaluation-topics-<dataset>-<arm>` | Open `scores.json` for the `off` or `enabled` job. For write and repair probes, open `evaluation-topics-topic_probes-probes`. |
| `evaluation-topics-comparison` | Compare matched questions across both jobs and check for incomplete results. |
| `evaluation-smoke-<dataset>-off` and `evaluation-smoke-comparison` | Preflight answers and heading verification. |
| Actions summary | Per-policy counts, metrics, timings, and reasons for incomplete results from the same run. |
| Dataset job output | The scoring step streams progress, per-question timings, HTTP status, retries and capture failures. |

### Read one initial Recall

In the selected dataset artifact, open `scores.json` and locate the question under `initial_recall.outcomes`. Match scores by original question ID. The ordinal gives the position in the selected list. One assignment contributes once even when two readers receive detached copies. The caller clock starts before admission and stops after response validation. It includes retries, network, embeddings, ranking, hop assessments and target lookups. Earlier worker scheduling, scoring, answer generation and later reader calls have separate clocks. Server stages can overlap, so avoid adding them to the caller duration.

The study target is p95 strictly below 500 ms. Pool individual validated returns for nearest-rank p50 and p95. A 499.999 ms return qualifies for the deadline count. A 500 ms return is late. Divide timely returns by all assigned questions, including failures, invalid responses, interruptions and missing records. Keep empty and degraded returns visible. The workflow records measurements without imposing a quality threshold.

For HotpotQA and 2WikiMultiHopQA, read `support.delivered` out of `support.mapped`. Each distinct labeled sentence needs gap-free coverage in actual top-ten passages from its source. A sentence can cross partition boundaries. Zero is a measured miss. Null marks unavailable labels, ambiguous mappings or missing observations. Read the aggregate distribution and timely nondegraded counts with any and all support separately from source hits, answer exact match, F1 and citations.

### Trace a slow or failed question

Use the dataset artifact from the exact run and attempt. For these synthetic examples, open run 42, attempt 1, `evaluation-hotpotqa-off`. Check the runner revision and pinned image and seed digests. This run uses setup B. Confirm `decision_route=absent`, `recall_reranking=false` and `multi_hop=true` under `server_settings` in `scores.json`. Select each row by `question_id` in `initial_recall.outcomes`.

| Observation | Follow the evidence |
| --- | --- |
| Slow return for `hotpotqa:7` | With `status=validated`, `elapsed_ns=740000000` means 740 ms. Compare `server_timing` fields `embedding_http_us`, `assessment_http_us` and `backoff_us` in microseconds. For a caller retry, match the question, `call_index=0` and `attempt` to the protected `memory_retry_wait` event’s `actual_wait_ms`. |
| Failed stage for `hotpotqa:8` | A validated response can have `degraded=true`. In `transport[].evidence.stages[]`, look for `stage=hop_assessment`, `route=generation` and `failed=true`. Follow `lookup`, provider `attempt`, `operation_sha256` and `exchange_sha256`. Check whether `hop_finished` reports `assessment_unavailable`. |
| Skipped work for `hotpotqa:9` | The `rerank_policy` route `provider_absent` explains why no Decision rerank ran. A `hop_finished` reason of `sufficient` with zero attempted lookups means the initial passages were enough. The skipped lookup has no measured latency. |
| Failed request for `hotpotqa:10` | With `status=failed`, inspect each `transport[]` entry’s `attempt`, `http_status` when available, `retry` flag and `correlation_sha256`. Check the final error in protected diagnostics. Keep this question in the assigned denominator. |

Match the attempt’s correlation hash to the hash of the correlation ID in authorized protected diagnostics for that job. Use the operation and exchange hashes to separate repeated calls. If `evidence.omitted` is positive, the stage list is partial. Missing timing, missing evidence or expired captures leave a gap. An absent stage alone cannot prove that the server skipped it.

A local seed build can incur heading generation and embedding charges. Live scoring can incur charges for managed embeddings, enabled Decision calls, generative assessment, target lookups, answer turns and retries. Usage may be partial. Actual billing is unavailable. Keep private captures, raw text, vectors and credentials out of exported notes. For the separate [RE3 study](https://github.com/markhuangai/dense-mem/issues/1114), preserve verified findings in an issue comment with immutable run links, artifact hashes, settings, denominators and limitations before expiry. Another session can then review the findings without starting a new evaluation.

The scoring log records the effective Decision provider, reranking and multi-hop flags in `server_settings`. Live scoring stops if it cannot confirm the provider, read the reranking preference or verify the requested value of `multi_hop`, including off. The summary also shows expansion when observed. A configured provider alone does not establish that a request ran.

The summary shows `hop_1` and `hop_2` once per dataset. These are extra server lookups inside the initial Recall. Later multi-turn calls stay in the diagnostic logs. Read attempted and measured counts together. Recall@1/5/10 uses only measured lookups. Disabled, no attempts, partial records and unavailable data have distinct labels.

A measured lookup that misses the only expected source scores zero. A missing
measurement stays unavailable. Inspect protected logs when you need to
investigate a miss.

Live scoring allows up to five HTTP attempts per memory call or answer
turn. Answer regenerations share that turn’s budget. An invalid fifth
response ends the turn even if schema attempts remain. Retrying an answer
reuses the accepted Recall result. Network failures, interrupted responses
and HTTP 400–599 can retry. An HTTP 429 with the structured error code
`credit_balance_exhausted` ends that request immediately. A single valid `Retry-After` gives a delay in
seconds or an HTTP date. Zero and past dates allow an immediate retry.
Missing or invalid headers mean 60 seconds, even for HTTP 524. Five failures
without headers incur four waits, totaling four minutes.

Cancellation and the run deadline stop retries. A failure before any response
that cannot be identified as a network error ends that request. Completed
responses with malformed JSON follow separate validation rules. A structured
MCP failure ends the memory call. If the first Recall exhausts its budget,
all selected readers fail for that question. Other questions can continue.

Both numeric uploads request 90 days. Check the actual expiry in Actions because repository and organization limits can shorten it. Model work has a 330-minute limit per dataset for Full and Quick and a 30-minute limit for Smoke.
A verified pre-cutoff result can finish protected capture within
the 360-minute job limit. If the scoring worker dies, the job fails immediately. Recovery reads only verified scores from that job and reports the full expected count, with missing answers marked incomplete. It never restarts scoring. If an upload is missing, the aggregate shows
that dataset as unavailable.

Save the run URL and numeric artifacts before expiry if you want to review
them alongside an earlier report. The workflow does not fetch a previous run,
execute an older image or calculate a historical difference. Match `scoring_set`,
`selection_version` and each dataset's `roster_sha256` before comparing scores.
Recovery checks the same ordered IDs. Compare the
runner source, seed digests, dataset locks, model, reader mode, multi-hop setting, workers,
scorer and coverage. When those differ, the image alone cannot explain a
change in scores. See the [operator guide](https://github.com/markhuangai/dense-mem/blob/main/tests/eval/README.md#run-an-evaluation)
for diagnosis and manual review.

## Independent Reader Jobs

Older split runs used separate jobs and searches for each reader. Keep their receipts separate from current shared results. Use a separate analysis session for comparisons.

## Evidence-Led Hop Trial

The historical [generation-hop run](https://github.com/markhuangai/dense-mem/actions/runs/50330398182) changed server settings between readers. Current runs respect the selected server configuration throughout.

## Change Gate And Artifacts

Start or retry an evaluation only when the user explicitly requests that run.
Use **Run evaluation** manually. CI and E2E never dispatch it, and PR readiness
requires neither a live result nor a waiver. The fixture checks the runner.
Claims about retrieval or placement quality require measured results for the
tested image. See the [testing principles](https://github.com/markhuangai/dense-mem/blob/main/adr/testing-principles.md#evaluation-and-release-evidence).

For #1078 the [maintainer waiver](https://github.com/markhuangai/dense-mem/issues/1078#issuecomment-7793995233)
excludes live measurement. The maintainer also approved skipping the
standalone pre-PR Development E2E run for [application PR #1085](https://github.com/markhuangai/dense-mem/pull/1085).
For that historical PR, the checks were scoped as follows:

1. Under review-first CI, require current-head reviews, resolved findings,
   focused regressions, **CodeQL** and **CodeQL analysis** before an admin
   applies `deploy-test-image` to the approved own PR. The request is consumed.
2. Verify **Repository CI** and full **Production image E2E** on the final
   head; record the preview digest, run attempts and cleanup. A skipped job
   is not a pass. Stop there: no evaluation dispatch, merge or deployment.
   A new head needs its own PR checks.
3. Keep any earlier fixture receipt tied to its tested head and run. Its
   two Docker fixture suites and `TestScoreCheckpoint` recovery step are
   separate from the PR checks; do not present them as a new-head rerun.

Keep generated seeds, downloaded corpora, databases, and protected captures in
ignored storage. Replace the [committed overall baseline](https://github.com/markhuangai/dense-mem/blob/main/tests/eval/baseline.json)
only after a newer verified shared-search campaign across all five datasets
with `full_public_campaign=true`, never from an independent split, generation-hop or Decision-reranking trial.
The current baseline describes the recorded source revisions and limitations.

## Heading coverage

Select a workflow revision with prepared-seed support and a compatible
production image. Check the workflow inputs and seed labels before relying on
this feature. Older workflow revisions can still prepare headings during a run.

The local builder checks the source and pins the production image without
waiting for CI. It can restore the five stable seeds, populate missing headings
and publish new dated images after a clean boot. The queued publisher still
requires passing checks before moving the dataset aliases.

The backfill preserves the original Evidence, source mappings and import
history. Run the authorized smoke against the dated suffix before requesting
promotion. Verify that each `-latest` tag points to its tested digest before
a full run.
See the [seed builder instructions](https://github.com/markhuangai/dense-mem/blob/main/tests/eval/README.md#build-public-dataset-seeds).

Heading-capable scoring jobs keep the historical worker blocked. They check
all eligible decisions, skips and vector links against the pinned image record
before scoring and recheck the digest afterward. Missing or stale coverage
blocks scoring. Check the dated version and the worker and seed digests before
requesting a rebuild. Ordinary scoring keeps Topic maintenance off.

Read verification time separately from Recall latency. Public documents usually carry titles. Check untitled notes separately before generalizing. Both readers share the first Recall, so their difference cannot measure the heading effect. A saved score without source membership cannot identify which passages moved into or out of the results.
