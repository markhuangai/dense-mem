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

Since [workflow revision `119c3f43`](https://github.com/markhuangai/dense-mem/blob/119c3f432d145255e5371839d610f165fddce30d/.github/workflows/run-evaluation.yml),
manual evaluation is separate from PR CI and Production image E2E. The default
[shared search](https://github.com/markhuangai/dense-mem/pull/1073) uses one
initial Recall for both readers; the optional [split trial](#independent-reader-jobs)
runs two independent searches. The optional [hop trial](#evidence-led-hop-trial)
compares a single call with evidence-led hopping against ordinary multi-turn.
The [ordinary split reference at `fcaa342`](https://github.com/markhuangai/dense-mem/blob/fcaa342444cd55d354269ab76a3c6b4adedcaddc/tests/eval/README.md#independent-reader-jobs)
does not establish whether the selected branch supports `hop`.
Publishing this guide does not deploy the workflow.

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
[Repository evaluation guide](https://github.com/markhuangai/dense-mem/blob/main/tests/eval/README.md)

## Current Evidence Evaluation

By default, both readers use one initial Recall per question:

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
question in condition `off`, in separate files for independent trials. For a
hop trial, verify `identity.retrieval_strategy` once per score artifact, then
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
published preview. Omit `recall_trial`: synthetic recovery checks run inside
the fixture suite, not through a live trial dispatch. The hosted fixture
builds and boots one synthetic seed and scores both answer policies with a
deterministic provider. It exercises cutoff, protected log capture, and
cleanup. See the [repository evaluation guide](https://github.com/markhuangai/dense-mem/blob/main/tests/eval/README.md#delivery-and-acceptance)
for the fixture size and covered regressions.

## Matched Campaign And Comparison

Use a fresh manual dispatch with initiating and triggering repository admins.
Each job rechecks both accounts before privileged work. Select the branch for the image you want to measure.

| Workflow | Branch and inputs | Image |
| --- | --- | --- |
| **Run evaluation** | Select `main`, `mode=live` and `image`. | Production or preview tag or digest |
| **Run evaluation** | Select your PR branch, `mode=live` and `image=test-<PR>`. | Published preview for that exact head |

**Use workflow from** selects the workflow and the runner source. For example,
select the branch for PR #777 and enter `test-777` to use its runner. Selecting
`main` with the same image uses the runner from `main`.

Running from a PR branch requires your own open, non-draft PR in this repository
targeting `main`. The trusted publisher must have published a matching preview
for the current head and base. A published image alone does not prove full
E2E passed. The shared route may admit a published preview before full E2E
succeeds; both independent trials require that success. Follow the
[change gate](#change-gate-and-artifacts) and review branch code before
dispatching a job that uses provider credentials.

The selections and artifact names below describe the default shared search
with `recall_trial` omitted. Live runs select all five datasets by default.
Select at least one.
`seed_version` defaults to `latest`. Use a dated suffix to reproduce a specific
published seed. The five tags move individually. During publication, use the
same verified dated suffix for all selected datasets to keep them on one
release. For an older binary, check each dataset’s recorded predecessor.
Local imports can give datasets different suffixes. Group datasets by suffix
and run one evaluation per group. The workflow resolves each selected seed
to a digest before model work.

Set `answer_workers` between 4 and 10. With ten workers, at most two
datasets score concurrently. Each dataset expects 2,000 answers across
both policies and preserves its own numeric report. The aggregate keeps
the full selected denominator when a seed, score, capture or cleanup is
incomplete.

| Report | What to read |
| --- | --- |
| `evaluation-<dataset>-off` | Both policies, Recall@1/5/10, all-support recovery, exact match, F1, valid citations, timing and usage. |
| `evaluation-comparison` | Totals, immutable inputs, missing datasets and outcome for this run only. |
| Actions summary | Per-policy counts, metrics, timings, and reasons for incomplete results from the same run. |
| Dataset job output | Progress, retry and deadline outcomes, and capture failures. For `hop`, exact exchanges stay in the private runner capture. |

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

An ordinary split trial keeps server hopping off for both readers. Use this
mode only for a separately authorized live measurement. **Do not
run live for [#1078](https://github.com/markhuangai/dense-mem/issues/1078#issuecomment-7793995233)**.
Check the [PR validation evidence](#change-gate-and-artifacts) instead. A
passing CI or E2E run is not a measured reference.

| Input in **Run evaluation** | Split example |
| --- | --- |
| **Use workflow from** and `image` | Select your validated PR branch and enter `test-<PR>` for its published preview. The PR must be open, non-draft, and target `main` in this repository. |
| `mode` and `recall_trial` | `live` and `split` for ordinary split. See [the hop trial](#evidence-led-hop-trial) for the other live option. |
| Dataset checkboxes and `answer_workers` | All five checked, six workers per job |
| `seed_version` | One verified dated suffix shared by all five, e.g. `20261217T022244000Z-v2.9.6` (format only, not a published-seed claim). Not `latest`. |

Both initiating and triggering actors must have admin rights. Split
authorization requires a fresh first attempt and trusted evidence that full
production E2E passed for the same preview, PR head and base. Each job
rechecks the owning PR before starting the preview with provider credentials.
A rerun cannot start more model work. The trial uses ordinary retrieval, `answers` only,
no Topic maintenance or additional search for replay, `dense-mem-testing` and 1,536-dimensional
`text-embedding-3-small`. There is no arbitrary strategy or prompt input.

Each dataset gets a `single` job and a `multi_turn` job. Each job runs its own
initial searches for the same 1,000 locked IDs, in isolated storage. At most
three jobs run concurrently (20 divided by six, rounded down). One failed
job does not cancel the others. Each job has a non-resetting 330-minute
model deadline from job start and 360 minutes total, including preservation
and cleanup. Recovery can preserve verified same-attempt checkpoints, not
restart work or turn an interrupted job into a success.

Inspect `scores.json` and `cleanup.json` in each
`evaluation-<dataset>-off-<policy>` artifact against `comparison.json` in
`evaluation-comparison`. Check the file hashes and the repository, PR,
head/base, image, seed, registry, strategy, reader, run and attempt.
`split_version: 1` requires ten distinct verified jobs and all their locked
answers for `split_complete: true`. A duplicated job cannot replace a missing
one, even at 10,000 rows. Failed capture, cleanup or transfer also prevents
a complete result. Read verified partial counts against the full denominator
in the Actions summary and numeric artifacts. Even a complete split trial
has `full_public_campaign: false`.

### Read the measurements

Start with the equally weighted single-reader Recall@5 mean for HotpotQA,
2WikiMultiHopQA and MuSiQue. Then inspect Recall@1 and @10, All@10, EM,
supporting text coverage and latency. The five-dataset mean also includes
NQ Rear and PopQA.

After shutdown, the single reader replays each supported initial ranking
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
- **Reader parity.** Pair by dataset and question ID. To isolate the reader,
  require equal, complete first-call digests of the same policy-neutral
  version. These cover the question, tool, arguments, results, topics,
  conflicts, budget and errors, excluding policy, volatile IDs and elapsed
  time. Neither legacy hash above substitutes. Show matches, mismatches,
  unavailable pairs and wins/losses/ties. Zero matches means no reader-only
  estimate, not an incomplete matrix.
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

Dispatch **Run evaluation** for `hop` only on explicit request and after full
validation on the final preview. Use a fresh manual run from your current,
open, non-draft same-repository PR branch. Both actors must be repository
admins. In addition to the own-PR gate, hop requires successful trusted
**PR test image policy**, **Production image E2E**, and **Repository CI**
statuses. It pins the exact status IDs when admitting the run. Each queued
job rechecks those IDs before provider credentials and again before model
work. A replaced receipt can stop a job even if the head and base have not
changed. Do not use a stale result as current evidence.

| Input | Required selection |
| --- | --- |
| `mode`, `recall_trial` | `live`, `hop` |
| **Use workflow from**, `image` | Current validated PR branch and `test-<PR>@sha256:<verified digest>` |
| `seed_version` | One verified dated suffix for all five datasets, not `latest` |
| Dataset checkboxes, `answer_workers` | All five checked, six workers per job |

Each dataset has exactly one `generation_hop` / `single` job and one
`ordinary` / `multi_turn` job. The first makes one client Recall, which can
run [bounded internal searches]({{ '/Recall-Ranking/#optional-evidence-led-multi-hop' | relative_url }}).
The second has server hopping off and can make the ordinary client follow-up
calls. On builds with portal-managed multi-hop, the [protected runner](https://github.com/markhuangai/dense-mem/blob/39c0f392ae84b86a63bab5a7f8fb09273159d4f6/cmd/eval-runner/main.go#L148-L155) sets
the expected value in its verified disposable stack and reads it back through
the private control API before model work. A failed read-back or a later
mismatch fails the protected path; a manifest alone never enables multi-hop.
This does not change historical runs or authorize a new evaluation.

Both keep Decision calls, peer expansion, independent reranking and
Topic maintenance off. They use `dense-mem-testing` for the Remember model and
reader, and `text-embedding-3-small` at 1,536 dimensions. At most three jobs run
at once on GitHub-hosted runners. The same 330-minute model deadline and
360-minute job limit apply. Recovery preserves verified scores without another
model call. This trial provides no live Decision quality or latency evidence.

Verify all ten unique cells and 10,000 locked answers, with each score and
cleanup receipt tied to the expected trial, strategy, reader, source, image and
seed. Missing, skipped, duplicate, failed or mismatched cells, or incomplete
capture or cleanup, cannot produce `hop_complete: true`. A complete hop trial
still has `full_public_campaign: false` and does not replace the baseline.

Report single-call quality first. Compare the initial ranking and the final
Evidence at 1, 5 and 10 slots; do not join later client calls into the returned
ten. Start with R@5, R@10 and All@10 on HotpotQA, 2WikiMultiHopQA and MuSiQue,
then report the five-dataset mean. Include supporting-text coverage where
available, valid quotes, partial-to-complete gains and initially complete losses.
Show how much ordinary multi-turn answer quality the single call recovers,
alongside stop reasons, lookup counts, available token counts and p50/p95/p99
for initial search, returned Recall and time to answer. Keep failed timings and
unobserved metrics separate. Do not apply ordinary weight replay to fused hop
results.

For [#1080](https://github.com/markhuangai/dense-mem/issues/1080), freeze the
requested dated seed `20261215T154439000Z-v2.9.6` and the ordinary
[reference run 50186711595](https://github.com/markhuangai/dense-mem/actions/runs/50186711595)
before viewing hop results. The requested live measurement is one ten-job run,
with no additional single-turn control. Verify the reference run and artifact
identities against
[#1094's receipts](https://github.com/markhuangai/dense-mem/pull/1094#live-evaluation-results).
Pair by dataset and question ID. Require matching, complete, versioned
policy-neutral first-reader digests for reader-only claims. Check the
source-ordinal mapping and registry before reporting recovered or displaced
sources. Different strategies alone do not make underlying inputs incompatible;
historical deltas do not prove causation. Publish current scores and mark
unverified deltas unavailable. A missing reference does not authorize another
run. Retain verified numeric receipts before expiry without exporting private
console text, credentials or vectors. Leave the decision to a human.

## Change Gate And Artifacts

Start or retry an evaluation only when the user explicitly requests that run.
Use **Run evaluation** manually. CI and E2E never dispatch it, and PR readiness
requires neither a live result nor a waiver. The fixture checks the runner.
Claims about retrieval or placement quality require measured results for the
tested image. See the [testing principles](https://github.com/markhuangai/dense-mem/blob/119c3f432d145255e5371839d610f165fddce30d/adr/testing-principles.md#evaluation-and-release-evidence).

For #1078 the [maintainer waiver](https://github.com/markhuangai/dense-mem/issues/1078#issuecomment-7793995233)
excludes live measurement. The maintainer also approved skipping the
standalone pre-PR Development E2E run for [application PR #1085](https://github.com/markhuangai/dense-mem/pull/1085).
For this PR, complete review and validation without starting another evaluation:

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
with `full_public_campaign=true`, never from an independent split or hop trial.
The current baseline describes the recorded source revisions and limitations.
