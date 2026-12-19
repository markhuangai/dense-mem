---
title: "Evaluation"
permalink: "/Evaluation/"
legacy_source: "Evaluation.md"
workflows: ["evaluate"]
---

# Evaluation

Public QA evaluation scores five saved PostgreSQL datasets through the
production runtime and the supported MCP Recall and Trace tools. A full run
expects 10,000 answers from 5,000 questions across two answer policies.

The manual **Run evaluation** workflow scores one image with the current answer instructions.
It reports retrieval quality from the Evidence returned by the first client
Recall and scores both answer policies. Any comparison with an earlier run is
a separate manual review.
It has no effect on CI or merge readiness.

The [manual workflow](https://github.com/markhuangai/dense-mem/blob/45a931bef1d249bc67e4fbfe3ad27006727aee18/.github/workflows/run-evaluation.yml) is separate from CI and production E2E. In the [#1081](https://github.com/markhuangai/dense-mem/issues/1081) source profile, **the branch and mode choose the readers**, not a public trial selector:

| Workflow source and mode | What the readers receive |
| --- | --- |
| `main`, live (even if `image` names a PR preview) | Both readers share one initial Recall. Supplying an image does not switch the workflow to the PR route. |
| Validated, owned PR branch, live | [Two independent jobs per dataset](#decision-reranking-on-the-same-shortlist): Decision-assessed hopping for the single-call reader, ordinary Recall for the multi-turn reader. Both rerank eligible searches. |
| Fixtures on a supported branch | Shared synthetic behavior; no live Decision work. |

There is no `recall_trial` input in this profile. Use the [historical split](#independent-reader-jobs) and [generation-hop](#evidence-led-hop-trial) sections to interpret older receipts, not to dispatch a new run. This guide describes source behavior, not a deployment, a published result, or permission to call a provider.

**中文：** `main` 的实跑和合成验证沿用共享首次召回。只有从经过验证的本人 PR 分支手动实跑，才会自动拆成两组：单次调用启用 Decision 判断的多跳，普通多轮关闭服务端多跳；两组都对符合条件的候选重排。镜像标签本身不会切换模式。

## Image Boundary And Tool Surface

The hosted runner uses a digest-pinned Dense-Mem production image. On `main`
(since `fcefe8446661`), bare PR preview tags (`test-<PR>`) in **Run evaluation**
resolve to `ghcr.io/markhuangai/dense-mem-preview`, while release and prerelease
tags resolve to `ghcr.io/markhuangai/dense-mem`. Each dataset
job boots its own pinned PostgreSQL seed in fresh writable storage. The runner
verifies authenticated scope, source mappings, canonical Evidence, and search
state before and after scoring. Topic organization stays disabled and drained during the
run. Use the local Docker builder for fresh corpus imports.

The [stable seed refresh workflow at 13da168a52d4](https://github.com/markhuangai/dense-mem/blob/13da168a52d48403067edc0c8c032b1d037c43d1/.github/workflows/refresh-evaluation-seeds.yml)
takes effect on the first qualifying release after it reaches main. After image
promotion and stable release publication, it migrates copies of all five seeds
with that production image. It checks a fresh boot and the original data before
publishing dated versions. The publisher verifies every dated version before
moving the five `-latest` tags. Fresh local imports use the same queue for
their tag updates.
[Repository evaluation guide](https://github.com/markhuangai/dense-mem/blob/45a931bef1d249bc67e4fbfe3ad27006727aee18/tests/eval/README.md)

## Current Evidence Evaluation

For the shared route, both readers use one initial Recall per question:

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart TB
  Inputs["Select datasets and production image"] --> Pin["Pin image and seed digests"]
  Pin --> Restore["Restore and verify each seed"]
  Restore --> Recall["Recall once per question"]
  Recall --> Score["Score single-call and multi-turn answers"]
  Score --> Verify["Verify state and collect protected logs"]
  Verify --> Report["Retain dataset reports and aggregate"]
```

The published packs are HotpotQA, MuSiQue, 2WikiMultiHopQA, NQ Rear, and PopQA.
Each contributes 1,000 locked questions. The multi-turn policy may make
supported follow-up calls within its memory-call budget. Scoring uses the locked answer aliases,
citations and canonical source mappings.

The [answer scorer at application revision `ab7d27e446de`](https://github.com/markhuangai/dense-mem/blob/ab7d27e446deabe092f323732cb4aa212a2e3ae1/internal/evalharness/report.go)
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
`condition` and `policy`. Expect one `single` and one `multi_turn` row per
question in condition `off`, in separate files for independent trials. For an independent job, verify the receipt version and its expected
retrieval strategy and reader for each score artifact, then
match each row's `policy`, `condition` and `question_id` to that cell. Flag every
missing, extra or duplicate row before interpreting score changes.

| Compare | What a match establishes |
| --- | --- |
| `initial_sha256` | Recall delivered the same ordered canonical sources, Evidence IDs and context. |
| `reader_input_version` and `reader_input_sha256` | The same projection produced the same first user message for that policy. |
| `identity.prompt_sha256` | Both runs used the same system instruction. |
| `identity.history_policy` | Both readers added memory calls to the conversation in the same way. |
| `identity.text_followup_policy` | Both readers applied the same exclusions to text searches. |

The [reader at application revision `ca6a5d7bac73`](https://github.com/markhuangai/dense-mem/blob/ca6a5d7bac734194c7ca085a95a89d779178ec39/internal/evalharness/host.go)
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
The [comparison code](https://github.com/markhuangai/dense-mem/blob/ca6a5d7bac734194c7ca085a95a89d779178ec39/internal/evalharness/report.go)
describes this source revision. Check release and deployment status separately.

## Validate And Smoke-Test

Use `mode=fixtures` in **Run evaluation** on `main` or your PR branch with a
published preview. Fixtures do not accept a trial selector, require the dedicated
live Decision key, or measure live model quality. Synthetic recovery checks run
inside the fixture suite. The hosted fixture
builds and boots one synthetic seed and scores both answer policies with a
deterministic provider. It exercises cutoff, protected log capture, and
cleanup. See the [repository evaluation guide](https://github.com/markhuangai/dense-mem/blob/main/tests/eval/README.md#delivery-and-acceptance)
for the fixture size and covered regressions.

## Matched Campaign And Comparison

Use a fresh, explicitly authorized manual dispatch. **Use workflow from** selects the workflow and runner source; `image` selects the runtime to test. To test a release or preview with the shared reader route, select `main`. To measure the current owned PR with independent readers, select that branch and its matching immutable preview. A published image is not itself proof that its current head and base passed full review, CI and production E2E.

The selections and reports immediately below describe the shared live route on `main`. Live runs select all five datasets by default; select at least one. `seed_version` defaults to `latest`. Prefer a dated suffix for reproducibility: the five tags move individually. Check each dataset’s recorded predecessor for an older binary, and group datasets with different suffixes for separate shared evaluations. The workflow resolves each selected seed to a digest before model work. See [the independent PR route](#decision-reranking-on-the-same-shortlist) for its stricter seed, input and worker requirements.

Shared evaluation defaults to four answer workers; set `answer_workers` between 4 and 10. With ten workers, at most two
datasets score concurrently. Each dataset expects 2,000 answers across
both policies and preserves its own numeric report. The aggregate keeps
the full selected denominator when a seed, score, capture or cleanup is
incomplete.

| Report | What to read |
| --- | --- |
| `evaluation-<dataset>-off` | Both policies, Recall@1/5/10, all-support recovery, exact match, F1, valid citations, timing and usage. |
| `evaluation-comparison` | Totals, immutable inputs, missing datasets and outcome for this run only. |
| Actions summary | Per-policy counts, metrics, timings, and reasons for incomplete results from the same run. |
| Dataset job output | Progress, retry and deadline outcomes, and capture failures. For protected trials, exact exchanges stay in private capture. |

Numeric artifacts are retained for two days. The model deadline is 330 minutes
per dataset. A verified pre-cutoff result can finish protected capture within
the 360-minute job limit. An interrupted job can recover committed numeric
scores as an incomplete report. If an upload is missing, the aggregate shows
that dataset as unavailable.

Save the run URL and numeric artifacts within two days if you want to review
them alongside an earlier report. The workflow does not fetch a previous run,
execute an older image or calculate a historical difference. Compare the
runner source, seed digests, dataset locks, model, answer policies, workers,
scorer and coverage. When those differ, the image alone cannot explain a
change in scores. See the [operator guide](https://github.com/markhuangai/dense-mem/blob/main/tests/eval/README.md#run-an-evaluation)
for diagnosis and manual review.

## Independent Reader Jobs

The [ordinary split profile at `fcaa342`](https://github.com/markhuangai/dense-mem/blob/fcaa342444cd55d354269ab76a3c6b4adedcaddc/tests/eval/README.md#independent-reader-jobs) is historical. Its two reader jobs ran independent searches with server hopping off; a legacy `split_version: 1` receipt is not evidence of the new reranking route. No live run was authorized for [#1078](https://github.com/markhuangai/dense-mem/issues/1078#issuecomment-7793995233).

For an archived split run, match each dataset’s distinct `single` and `multi_turn` score and cleanup files to its comparison: same PR, head/base, image, seed, registry, reader, attempt and all locked question IDs. Ten jobs or 10,000 rows alone do not establish completeness. A duplicate job cannot replace a missing one. A partial or even complete independent run never sets `full_public_campaign` to true. The [current PR route](#decision-reranking-on-the-same-shortlist) has its own version and must not reinterpret old receipts.

### Read the measurements

Start with the equally weighted single-reader Recall@5 mean for HotpotQA,
2WikiMultiHopQA and MuSiQue. Then inspect Recall@1 and @10, All@10, EM,
supporting text coverage and latency. The five-dataset mean also includes
NQ Rear and PopQA.

For historical split receipts with weight replay, the single reader replays each supported initial ranking
packet with [ordinary weighting]({{ '/Vector-Search-And-Ranking/#candidate-fusion' | relative_url }}),
full weight, zero weight and removal of relaxed text hits. Zero retains
candidates for refinement. Without usable vectors, retained text gets full
weight. Removal leaves independent vector votes intact. Replay makes no
provider calls. Explicit historical control profiles retain full weight.

Check the version 1 `weight_replay` receipt against the matching scores.
The ordinary arm must reproduce the captured order, contexts and source
scores. Read exclusions separately. Wins, losses and ties compare ordinary
and full Recall@5. Recovered and displaced sources compare the returned ten.
Identical trimmed questions within a dataset share an uncertainty group
while retaining distinct IDs. The rare-name subset requires a planned name
phrase in exactly one canonical candidate source. The four-source subset
requires four distinct gold sources. Neither subset selects a weight.
Keep these comparisons separate from historical differences. A live study
requires a separate request and is outside PR validation.

- **Retrieval.** At 1, 5 and 10 returned Evidence slots, Recall is the fraction
  of distinct required canonical sources found. Hit means any and All means
  every required source. For two required sources A and B, two partitions of
  A in the first five slots give Recall@5 = ½, Hit@5 = 1 and All@5 = 0.
  Complete supporting text requires all mapped partitions of a source.
  Never count later Trace or search calls as part of the returned ten.
- **Answers.** Read normalized exact match (EM), token F1, valid quotes,
  cited-source coverage and EM with valid quotes for every required source.
  Quotes must occur in text actually delivered for the cited Evidence.
  Citation credit follows mapped occurrences, not just canonical retrieval.
  Report single-call results first, multi-turn separately, with failures
  and denominators.
- **Reader parity.** Pair by dataset and question ID. To compare answers with
  equal initial inputs, require matching complete first-call digests of the same policy-neutral
  version. These cover the question, tool, arguments, results, topics,
  conflicts, budget and errors, excluding policy, volatile IDs and elapsed
  time. Neither legacy hash above substitutes. Show matches, mismatches,
  unavailable pairs and wins/losses/ties. Matched first inputs do not rule out
  later retrieval differences. Zero matches prevents pairing, not completion.
- **Source movement.** Compare numeric membership in the candidate union
  and the returned ten. The scorer assigns ordinals to distinct required
  sources after shutdown, outside retrieval and reader input. Require matching
  versions, registry, corpus, canonical and mapping hashes and source order.
  Without compatible ordinals, recovered or displaced sources are unavailable.
- **Latency.** Read successful nearest-rank p50/p95/p99 for initial search,
  returned Recall and time to answer. Keep time to failure, timeouts, calls,
  retries and available token counts separate. Within one clock and call,
  SQL from 0–70 ms and provider HTTP from 20–100 ms give 20 ms SQL only,
  50 ms concurrent and 30 ms provider only: 100 ms total, not 150 ms.
  Separate embedding, assessment, reranking and reader HTTP, local admission
  waits, backoff, measured application stages and unattributed time. Client
  SQL spans do not measure all transaction setup. Leave unsampled work and
  transport residuals unattributed. Never subtract clocks across processes
  or interpret elapsed time as CPU, provider processing time or cost.

### Review a saved comparison

Freeze the candidate, settings and reference before seeing scores. Prefer the latest
compatible human-accepted result on the base lineage, then a compatible
saved baseline. Otherwise [run 49841352412](https://github.com/markhuangai/dense-mem/actions/runs/49841352412)
is descriptive only: shared searches, 9,997 of 10,000 answers. Do not rerun
a control or substitute the six-axis baseline.

Save verified numeric receipts in ignored storage within two days. Record
run and job links, dates, source and runner revisions, image and seed digests,
dataset locks and mappings, settings, providers, prompt and scoring versions,
workers and artifact hashes. Reject corrupt inputs. If rows expire, use only
compatible saved aggregates. Mark missing paired evidence, old timing splits
and incompatible deltas **unavailable** with a reason. Keep current values.

Use `tests/eval/scripts/trial-comparison.mjs` offline with the saved
`comparison.json` files and independently recorded SHA-256 hashes. Preserve
both sets of job artifacts for question-level comparisons. Review the new
Markdown file under ignored `tmp/evaluation-reports/` by dataset and check
the equal-weight single-turn means for HotpotQA, 2WikiMultiHopQA and MuSiQue
and for all five datasets. Show current and reference values,
accuracy changes in percentage points, timing changes in milliseconds and
percent, paired counts and digest drift. Historical differences do not prove
causation. **Run evaluation** does not post a PR comment or edit the PR.
If a comparison is requested, the authorized PR owner can add the reviewed
section to the PR body. Check the head and body, stop on concurrent edits,
preserve other text and verify readback. Keep protected logs, text, vectors, credentials
and private records out of artifacts and PRs. Leave disposition to a human.

## Evidence-Led Hop Trial

The [#1080](https://github.com/markhuangai/dense-mem/issues/1080) profile is historical. It paired `generation_hop` / `single` with `ordinary` / `multi_turn`: the first client made one Recall with bounded internal searches; the second could issue ordinary client follow-ups. Decision calls, independent reranking, peer expansion and Topic maintenance were **off**. The generation model assessed sufficiency. The [portal-managed runner](https://github.com/markhuangai/dense-mem/blob/73142e30cdc66e0f48157b27fa6292e086e46895/cmd/eval-runner/main.go#L148-L155) later set and read back the expected hop preference on its verified disposable stack; that source reference does not change what any earlier run executed.

For these receipts, verify ten unique cells, their score and cleanup evidence and the exact historical job, image, source and seed. Compare first search, returned Evidence and answers separately; do not fold later client calls into the returned ten. The [#1080 run](https://github.com/markhuangai/dense-mem/actions/runs/50330398182) used dated seed `20261215T154439000Z-v2.9.6`; its ordinary [reference run](https://github.com/markhuangai/dense-mem/actions/runs/50186711595) and [#1094 receipts](https://github.com/markhuangai/dense-mem/pull/1094#live-evaluation-results) belong to that comparison. Neither the old shared baseline nor the generation-hop trial proves live Decision quality, cost, or causation for #1081. Do not re-run a missing reference.

## Decision Reranking On The Same Shortlist

**What does the reranker change if it cannot fetch more candidates?** At a return limit of ten, the [same fetch bound](https://github.com/markhuangai/dense-mem/blob/45a931bef1d249bc67e4fbfe3ad27006727aee18/internal/recall/retrieval.go#L67-L97) allows each enabled lexical or vector channel up to 60 candidates per authorized space, whether Decision scoring is on or off. Previously, enabling Decisions raised that depth from 60 to 200: a better top ten could come from finding more candidates, not scoring them better. Up to 50 eligible, hydrated groups per space may be scored. If a supporting passage ranked 14th enters the first ten, the scorer promoted an existing candidate. If the passage never reached the authorized shortlist, scoring could not promote it. These are different findings.

| For a live owned-PR evaluation | Required selection or proof |
| --- | --- |
| Workflow, branch and image | Fresh manual **Run evaluation** from the owner’s open, non-draft same-repository PR targeting `main`, on native GitHub-hosted runners. Bind the workflow/source SHA and `test-<PR>@sha256:<verified digest>` to the current head, base and trusted publisher. |
| Cases and workers | All five locked datasets, 1,000 questions each. Specify one verified dated `seed_version`; `latest` is not accepted. Six answer workers per job (the default on this route), up to three jobs in parallel. |
| Authorization | The [dispatch guard](https://github.com/markhuangai/dense-mem/blob/45a931bef1d249bc67e4fbfe3ad27006727aee18/.github/scripts/evaluation-dispatch.cjs#L123-L159) requires both initiating and triggering repository admins. The [per-job gate](https://github.com/markhuangai/dense-mem/blob/45a931bef1d249bc67e4fbfe3ad27006727aee18/.github/workflows/evaluation.yml#L293-L310) rechecks before releasing credentials or starting model work: the exact original PR test-image, Repository CI and full production E2E receipts, refs, both admins and queued job ownership. A stale or replaced receipt does not authorize a job. |
| Model and settings | The dedicated OpenAI Decisions route uses `https://api.openai.com/v1`, requested model `gpt-6-luna`, 32,000 input tokens per request and per question, a 10-second timeout and concurrency four. Only eligible live jobs get the dedicated Decision credential; never include its value in logs or reports. A configured key does not prove entitlement or successful execution. |
| Reader and embedding | `dense-mem-testing` reader, 500,000-token context; `text-embedding-3-small`, 1,536 dimensions. Topic maintenance and expansion stay off. |

Per dataset, require exactly `decision_hop` / `single` and `ordinary` / `multi_turn` (matrix version 3, score identity version 4). Each job has its own verified seed restore and initial Recall. Only on the job’s own disposable loopback Control Portal, the runner [sets and reads back](https://github.com/markhuangai/dense-mem/blob/45a931bef1d249bc67e4fbfe3ad27006727aee18/cmd/eval-runner/hop_control.go#L157-L235) all six Decision preferences, enabling only Recall reranking, and sets and reads back the separate hop preference (on for single, off for multi-turn). The settings must agree with the hashed job identity before the first query and [remain at the same verified revision](https://github.com/markhuangai/dense-mem/blob/45a931bef1d249bc67e4fbfe3ad27006727aee18/internal/settings/app_config_rerank_evaluation.go#L14-L43) throughout scoring. Validation, recovery and cleanup do not set preferences. Nothing in this dispatch changes production operator settings.

Single-call can use the same dedicated Decision provider to assess whether a clue warrants a targeted search. Ordinary multi-turn does not use server hopping but can issue new client Recalls. Scoring applies to eligible nonempty per-space shortlists on both paths, including targeted and later client searches. Keep the requested model, returned model if reported, and actual physical requests for ranking and assessment separate. An admitted attempt that fails is not a successful score. Count the failure; on optional exhaustion, keep the prior authorized order. A skipped task cannot prove live execution, and an unreported model identity must stay unknown.

**How to read the result:**

1. **First lookup, order only.** Use the complete pre/post ordering (or explicit fallback) of the *same* authorized candidates before trimming. Apply the [actual space merge](https://github.com/markhuangai/dense-mem/blob/45a931bef1d249bc67e4fbfe3ad27006727aee18/internal/recall/rerank_projection.go#L44-L85) to each order; do not call the provider again. Report Recall, Hit and All at 1, 5 and 10, and supporting-text coverage for the projected ten. Count each distinct required canonical source once. A wrong fetch depth, mismatched identity, lost packet or partial score cannot prove a reranking gain.
2. **Returned Evidence and answers.** Report separately: source discovery outside the candidate union; candidates lost to selection, hydration, grouping, refinement or the 50-item cap; changes in order; conditional follow-ups; and the final returned ten. Single-call and multi-turn answers reflect different policies and possibly different evidence. Report paired outcomes only with matching complete policy-neutral first inputs. Later tools or retrieval can still differ, so the paired outcome is not a reader-only causal estimate. Report full denominators, including unavailable, failed, degraded and unscored cases.
3. **Time and usage.** Show successful p50/p95/p99 initial-search, returned-Recall and answer times; timeouts and time to failure separately. Count each HTTP batch/retry once. Distinguish provider-reported tokens from missing usage; overlap, queue time or an offline before-order replay is not an observed provider-off run, bill, or server CPU time. Keep exact exchanges in bounded private capture; publish only safe numeric evidence, never private IDs, text, vectors or credentials.
4. **Completeness and comparison.** Require ten unique cells, 10,000 locked answers and verified score, cleanup and aggregate hashes; preserve partial counts and explicitly unavailable deltas otherwise. Show single-call first, then multi-turn; report each dataset, the equal-weight three multi-hop datasets and all-five mean. Match corpus, registry, mapping, seed, source and image identities before interpreting a comparison. Retain verified **numeric** evidence before the two-day expiry. Independent results leave `full_public_campaign=false` and never replace the shared baseline.

For #1081 specifically, the authorized measurement is **one** standalone live run after the reviewed app passes CI and full E2E and the companion docs preview passes. No CI-triggered run, extra live control or automatic retry. A changed head invalidates attribution; reconcile an ambiguous dispatch rather than sending a second one. Report what actually completed. Keep the docs preview separate from permanent documentation: after a human squash-merges the app, pin the docs to the resulting application commit reachable from `main`, regenerate contracts and recheck the docs before their own merge. Neither a PR preview nor this procedure establishes a release or deployment.

## Change Gate And Artifacts

Start or retry an evaluation only when the user explicitly requests that run.
Use **Run evaluation** manually. CI and E2E never dispatch it, and PR readiness
requires neither a live result nor a waiver. The fixture checks the runner.
Claims about retrieval or placement quality require measured results for the
tested image. See the [testing principles](https://github.com/markhuangai/dense-mem/blob/119c3f432d145255e5371839d610f165fddce30d/adr/testing-principles.md#evaluation-and-release-evidence).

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
ignored storage. Replace the [committed overall baseline](https://github.com/markhuangai/dense-mem/blob/f786f02390fb3c04bbb720187ac4c295932c65ee/tests/eval/baseline.json)
only after a newer verified shared-search campaign across all five datasets
with `full_public_campaign=true`, never from an independent split, generation-hop or Decision-reranking trial.
The current baseline describes the recorded source revisions and limitations.
