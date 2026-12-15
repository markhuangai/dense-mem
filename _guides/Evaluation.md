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

The hosted workflow is available on `main`. [PR #794](https://github.com/markhuangai/dense-mem/pull/794)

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
Each contributes 1,000 locked questions. The single-call and multi-turn policies
share the initial Recall. The multi-turn policy may make supported follow-up
calls within its memory-call budget. Scoring uses the locked answer aliases,
citations and canonical source mappings.

The [answer scorer at application revision `7f0efee70528`](https://github.com/markhuangai/dense-mem/blob/7f0efee70528706022893750054e146c009868a5/internal/evalharness/report.go)
records `public-rag-em-f1-canonical-sources-v2` for both the current and
previous prompts. Check the report’s scoring policy before comparing runs.
The source revision alone does not establish release or deployment availability.

The upstream rubric can give full credit when normalization reduces both
strings to empty. Dense-Mem v2 gives a blank prediction zero exact match
and zero F1 and ignores blank aliases. If both nonblank strings normalize
to empty, they must match literally after trimming whitespace and ignoring
case. Against the alias `!!!`, a blank or `???` earns 0/0 and `!!!` earns 1/1.
Other answers retain normalized exact match and token F1, taking the best
score for each metric across eligible aliases. Keep historical v1 results
separate. Retrieval still uses `initial-recall-canonical-sources-v1`.

## Validate And Smoke-Test

Use `mode=fixtures` in **Run evaluation** on `main`, or `evaluation=fixtures`
in **Production image E2E** on the validated own-PR branch. The hosted fixture
builds and boots one synthetic seed and scores both answer policies with a
deterministic provider. It exercises cutoff, protected log capture, and
cleanup. See the [repository evaluation guide](https://github.com/markhuangai/dense-mem/blob/main/tests/eval/README.md#delivery-and-acceptance)
for the fixture size and covered regressions.

## Matched Campaign And Comparison

For a live reading, open **Actions → Run evaluation → Run workflow** on
`main` and select a production image. Select at least one dataset.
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
| `evaluation-comparison` | Selected totals, immutable inputs, missing datasets, and the campaign outcome. |
| Actions summary | Per-policy counts, metrics, timings, and reasons for incomplete results from the same run. |
| Dataset job logs | Protected wire exchanges, retry decisions, deadlines, and capture failures. |

Numeric artifacts are retained for two days. The model deadline is 330 minutes
per dataset. A verified pre-cutoff result can finish protected capture within
the 360-minute job limit. An interrupted job can recover committed numeric
scores as an incomplete report. If an upload is missing, the aggregate shows
that dataset as unavailable.

A live PR run posts one combined comment once all five datasets finish both
policies and pass seed verification, protected capture, and cleanup. The
comment includes the numeric table and links to the run and aggregate artifact.

## Change Gate And Artifacts

Quality, ranking, placement, semantic assessment or review, embeddings, search
documents, migration placement, and performance changes require remote live
evaluation results for the applicable final-head PR image. The linked issue may
record an explicit maintainer-approved waiver and replacement verification
before implementation. See the [repository validation policy at revision `aa22286e`](https://github.com/markhuangai/dense-mem/blob/aa22286eb7fb5f0423947cd5756b47b1f12a4015/AGENTS.md#release-and-evaluation-rules).

After successful full production-image E2E for the current head, dispatch
`production-image-e2e.yml` on your validated current own-PR branch. Set
`pr_number` and `evaluation=live`, then select the applicable public datasets.
The workflow uses that head's validated image. The remote deterministic fixture
checks the evaluation machinery and does not satisfy this live gate. This route
is implemented at application revision `ecb645f65f46`. See the [workflow](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/.github/workflows/production-image-e2e.yml) and [evaluation guide](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/tests/eval/README.md#run-an-evaluation).

For comparisons, keep dataset locks, seed digests, authenticated scope, model
configuration, answer policies, and scoring inputs matched. Read the numeric
reports and incomplete-result reasons described above.

Keep generated seeds, downloaded corpora, databases, and protected captures in
ignored storage. Replace the [committed overall baseline](https://github.com/markhuangai/dense-mem/blob/f786f02390fb3c04bbb720187ac4c295932c65ee/tests/eval/baseline.json)
only after a complete, verified campaign across all five datasets. The current
baseline describes the recorded source revisions and limitations.
