---
title: "Recall Ranking"
permalink: "/Recall-Ranking/"
legacy_source: "Recall-Ranking.md"
workflows: ["evidence","diagnose"]
---

# Recall Ranking

Recall returns eligible authorized Evidence, bounded Evidence conflicts, current related-topic hints, search states, and explicit degradations. Array order conveys rank; scores and provider attempts are not public result fields.

Recall expansion is off by default. With `recall.expansion_enabled` set to `true`, Recall takes up to five initial authorized hits per space. One bounded expansion uses distinctive terms and, for current shared Evidence, direct Topic peers. Candidate limits and a discount for broad Topics constrain expansion. Up to two qualifying expansion hits can enter the top ten. The optional Decision API can reorder an authorized shortlist outside the database transaction. It cannot grant access or add a new candidate. Expansion and multi-hop remain separate settings.

## Retrieval Flow

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart TB
  Request["Question and/or current topic IDs"] --> Scope["Authenticated allowed-space branches"]
  Scope --> Filter["Current direct topic filter when requested"]
  Filter --> Text["Scoped full-text candidates"]
  Filter --> Vector["Scoped vector candidates"]
  Filter --> Topic["Current organization candidates"]
  Text --> Fuse["Bounded candidate fusion"]
  Vector --> Fuse
  Topic --> Fuse
  Fuse --> Expand["Optional term and direct-Topic expansion"]
  Expand --> Hydrate["Canonical hydration<br/>Authorization, lifecycle and time view"]
  Hydrate --> Group["Current eligible equivalence grouping"]
  Group --> Decisions["Optional typed relevance reranking"]
  Decisions --> Space["Fuse authorized private/shared results"]
  Space --> Result["Final Evidence results and conflicts"]
  Result --> Hints["Current related-topic hints<br/>Eligible unseen counts and truncation"]
```

A question embedding is reused across authorized branches. With `recall.disable_query_embedding` set to `true`, Recall uses the lexical arm. Explicit topic selection searches shared Evidence only. Candidate selection and counting are scoped before IDs leave the adapter. Hydration checks authorization and eligibility again. See [Recall Search Modes]({{ '/Configuration/#recall-search-modes' | relative_url }}).

## What Optional Reranking Changes

On the [#1081 source profile]({{ '/Evaluation/#decision-reranking-on-the-same-shortlist' | relative_url }}), turning on **Recall reranking** changes the ordering step, not lexical or vector search depth. For requested limits 1, 10 and 50, the corresponding per-channel bounds are 60, 60 and 200. These are maxima, not guaranteed counts. The same depth applies to [direct and targeted reads](https://github.com/markhuangai/dense-mem/blob/6a8a5c4a2259546f6908ff279ec65f591b0aade7/internal/recall/retrieval.go#L67-L97) and [prepared reads](https://github.com/markhuangai/dense-mem/blob/6a8a5c4a2259546f6908ff279ec65f591b0aade7/internal/recall/overlap.go#L36-L58), including a stale read that must be repeated.

After eligibility checks and grouping, each nonempty allowed space contributes up to 50 groups for scoring. The provider scores only that authorized list. A complete valid response reorders it; equal scores keep the prior order. An exhausted optional failure keeps the complete prior authorized order and reports degradation, not a partially scored prefix. Cancellation, stale eligibility or lost access is not permission to return the old data. Merge authorized spaces, apply the requested limit and derive related Topics and conflicts for the **actual** final selection. That selection can produce one feedback snapshot, but only if Recall feedback is enabled. A comparison of the two orders does not write another feedback event.

For example, with a limit of ten, a source at position 14 in the shortlist can move into the result; one absent from the shortlist cannot. The [evaluation guide]({{ '/Evaluation/#decision-reranking-on-the-same-shortlist' | relative_url }}) explains why the first-lookup comparison and the final answer are separate.

**中文：** 开启重排不会多取候选。请求 10 条时，每个已授权空间的词法、向量通道各最多取 60 条，随后最多对 50 组符合条件的结果打分。并列保留原顺序；可选评分失败时保留完整的原授权顺序并报告降级。已失效的权限不能靠回退绕过。只有启用召回反馈时，才会根据实际返回的结果生成反馈快照；比较前后排序不会新增反馈事件。

## Eligibility

| Check | Consequence |
| --- | --- |
| Team, space, and active generation | No cross-team or unbound private reads. |
| Accepted source and Evidence lifecycle | Staged, retracted, superseded, or otherwise ineligible content cannot enter the current result set. |
| Source revision and requested time view | Current and temporal reads use the applicable source/lifecycle history. |
| Known Evidence IDs | Exclude seen sources and applicable equivalent results. |
| Organization freshness | Only eligible current groups/memberships affect recall. |

Evidence does not need a factual Relationship or support edge to be recalled. [Evidence Model And Lifecycle]({{ '/Evidence-Model-And-Lifecycle/' | relative_url }}) owns lifecycle and time semantics.

## Optional Evidence-Led Multi-Hop

The [private Control Portal switch]({{ '/Configuration/#evidence-led-follow-up-searches' | relative_url }})
is off by default. When enabled, Recall can look for a missing connection
before returning its results. If a question asks where a project's owner works,
the first search might identify the owner. A follow-up can use that exact name
to find a separate passage about the office. The server returns Evidence; the
client still decides what it supports, writes the answer and makes any further
requests. No new MCP argument or result field is needed.

1. Start with the ordinary authorized ranking. Skip assessment for a limit of
   one, no results, a topic-only request or an already degraded search. Consider
   at most the first ten results and never send a truncated item for assessment.
2. Offer the configured assessment route `sufficient`, `no_clue` and an ordered
   list of exact clues from those passages. Each clue is bound to its passage,
   round and Unicode offsets. It covers one to three adjacent letter or number
   tokens, up to 64 code points, with a non-stop term absent from the question.
   A provider cannot invent search text. A tied Decision maximum does not
   supply a reliable clue.
3. Append the verified clue to the original question. Plan a fresh search only
   in the clue's original space, retaining the original time, metadata and
   direct Topic filters and exclusions. Skip repeated queries or those that
   would exceed 512 code points or 200 exclusion IDs. Exclude items already
   seen in this request from later lookups, not from the final result.
4. Combine rankings within each space with equal reciprocal-rank votes
   (`1 / (60 + rank)`). Break ties by earlier lookup, original rank and then
   stable ID. This does not change weighting inside each lookup or the normal
   cross-space merge. It does not reserve slots for discoveries.

At most two assessments and two targeted lookups share one deadline: the
remaining request time, the configured verifier timeout or 60 seconds,
whichever is shortest. Provider retries do not extend it. Stop when enough
Evidence is found, no valid clue or new eligible result is available, or the
budget is exhausted. Exhaustion does not establish sufficiency. This policy is
separate from term and Topic expansion and from relevance reranking.

Recall rechecks the current read grant, original space generation and exact
Evidence before provider work, after waits and before returning. If a clue
becomes ineligible, discard discoveries that depend on it. A failed optional
assessment retains only revalidated results and reports a degradation. A lost
required grant or required read failure produces a typed error. Final conflicts,
topics, provenance and feedback reflect only the final selection. Clues are not
stored as memory or feedback.

Use the protected operator DEBUG console to distinguish `recall_hop_assessment`
from `recall_hop_search` and to compare initial, intermediate and final ranks.
Opt-in multi-hop Recall and measured Recall in both authenticated #1081
evaluation arms retain up to 512 stage intervals and 4,096 SQL timing
intervals per call. This includes measured ordinary multi-turn Recall without
server-side multi-hop. Ordinary production Recall and Trace retain up to
64 stage and 256 SQL timing intervals per call.
Check the omission counters before comparing timing breakdowns. Keep exact
text and provider exchanges out of public logs and reports.

An ordinary production request [samples the service-wide switch once](https://github.com/markhuangai/dense-mem/blob/6a8a5c4a2259546f6908ff279ec65f591b0aade7/internal/recall/recall.go#L118-L127), after authentication and
request validation. If the setting cannot be read or is invalid, ordinary
Recall skips multi-hop, reports degradation and keeps its normal authorized
retrieval path. Neither a query nor a client option can turn it on. The owned
[evaluation profile]({{ '/Evaluation/#decision-reranking-on-the-same-shortlist' | relative_url }})
separately rejects settings drift.

**中文说明：** 多跳召回使用管理员在私有控制门户保存的设置，而不是请求参数。
未设置时默认关闭；如果读取失败或保存值无效，普通召回会报告降级，跳过多跳，
并保留原有授权范围内的检索。

## Topics And Equivalence

When enabled, current organization can add source candidates and group equivalent shared Evidence while retaining alternate IDs and truncation. Private Evidence does not enter organization.

A topic-only query retrieves eligible direct members without a question embedding. A question plus topic IDs restricts retrieval to that direct-membership union. No descendant expansion occurs.

`related_topics` is a bounded follow-up surface with IDs, names, descriptions, eligible Evidence counts, and rank. Its budget is separate from the primary Evidence limit. Read [Topics And Organization]({{ '/Topics-And-Organization/#discover-and-follow-a-topic' | relative_url }}) for selection, pause, and enablement semantics.

## Authorized Space Branches

Ordinary recall can search shared and allowed private memory independently, then fuse the authorized results. Private-only visibility never grants access to shared topics. Each result retains `space_kind`.

[Vector Search And Ranking]({{ '/Vector-Search-And-Ranking/' | relative_url }}) owns fusion mathematics and tie-breaking. [ANN, HNSW, And Halfvec]({{ '/ANN-HNSW-And-Halfvec/' | relative_url }}) owns physical candidate execution.

## Failure And Degradation

| Situation | Result |
| --- | --- |
| Query embedding unavailable | Explicit vector degradation can accompany lexical results. |
| Optional organization or topic hints unavailable | Explicit degradation; ordinary Evidence retrieval can remain useful. |
| Explicit selected topic missing, foreign, or stale | Bounded `topic_unavailable`; refresh current authorized topic IDs. |
| Optional typed relevance reranking fails | Keep original ranking and report degradation; cancellation still fails. |
| Required search, canonical hydration, or conflict read fails | Typed error; never fabricate an empty success. |
| Optional private-space branch fails | Explicit branch degradation can accompany successful shared results. |

Read `search_states.evidence` and `degradations` before drawing conclusions from missing results. A successful lexical-only response does not establish full vector-search quality.

## Trace And Feedback

Use a returned `evidence_id` for bounded trace. Honor omissions and truncation. Recall feedback is voluntary and observational; the tool does not prompt for mandatory feedback. Exact schemas are in [Technical Reference]({{ '/Technical-Reference/#recall_memory' | relative_url }}).
