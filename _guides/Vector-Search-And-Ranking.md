---
title: "Vector Search And Ranking"
permalink: "/Vector-Search-And-Ranking/"
legacy_source: "Vector-Search-And-Ranking.md"
workflows: ["evidence","storage"]
---

# Vector Search And Ranking

This page owns similarity and fusion mathematics. [Recall Ranking]({{ '/Recall-Ranking/' | relative_url }}) owns eligibility and retrieval behavior; [ANN, HNSW, And Halfvec]({{ '/ANN-HNSW-And-Halfvec/' | relative_url }}) owns index execution.

## Embeddings And Distance

Document and question vectors must share the active embedding contract: model/vector space, dimensions, and compatible format. For nonzero vectors:

```text
cosine_similarity(a, b) = dot(a, b) / (norm(a) * norm(b))
cosine_distance(a, b) = 1 - cosine_similarity(a, b)
```

Lower distance means closer embedding-space similarity. It is not a calibrated probability or a judgment that a source is true.

## Candidate Fusion

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart TB
  Text["Strict text 1<br/>Relaxed text ⅛ or 1"] --> RRF["Reciprocal rank fusion<br/>k = 60"]
  Vector["Vector rank list<br/>Weight 1"] --> RRF
  RRF --> Canonical["Canonical hydration and eligibility"]
  Organization["Current organization candidates"] --> Canonical
  Canonical --> Groups["Eligible equivalence grouping"]
  Groups --> Optional["Optional typed relevance scores"]
  Optional --> Results["Ordered per-space Evidence"]
```

The [application source](https://github.com/markhuangai/dense-mem/blob/main/internal/recall/retrieval.go#L220-L298) ranks each authorized space independently. Check the running version before assuming this behavior is deployed.

Ranks start at 1 and keep their original positions, including after known Evidence is excluded.

```text
score(id) = sum(channel_weight / (60 + branch_rank))
```

Strict text and vector hits each have weight 1. A relaxed text hit has weight ⅛ when the same space has at least one vector hit with a nonempty Evidence ID outside the known-ID list. Otherwise it gets weight 1. A vector in another space cannot reduce its vote. This rule also applies when Recall recomputes scores after expansion.

For example, a relaxed hit at rank 60 in both channels earns 1.125/120, below a vector-only hit at rank 1 with 1/61. A text-only name can also lose a place in the returned results. The weight changes the score without deleting that candidate.

With `recall.expansion_enabled` set to `true`, expansion hits join the same fusion at weight 0.5. Equal fused candidate scores use immutable Evidence ID as a stable tie-breaker. Current organization candidates can fill the candidate set. For approximate vector search, eligible organization-discovered sources can be evaluated with full-precision vectors in the existing vector channel; they are not factual graph expansion.

| Candidate | Strict lexical rank | Vector rank | RRF score |
| --- | ---: | ---: | ---: |
| A | 1 | 4 | 0.032018 |
| B | 3 | 2 | 0.032002 |

A ranks slightly ahead of B. A higher rank is not stronger source authority.

## Optional Typed Reranking

When a typed Decision provider and Recall reranking are enabled, score only the eligible hydrated groups already selected in each authorized space, up to 50. A request for ten still fetches at most 60 lexical and 60 vector candidates per space, just as it does with scoring off. A higher score can promote a candidate; it cannot recover one that neither the authorized search nor subsequent selection supplied. RRF weights, filters and the cross-space tie rule do not change.

Apply only a complete valid scoring response. Stable ties retain their pre-score order. On exhausted optional failure, keep the full prior authorized order and report degradation; cancellation remains a failure.

Provider confidence, relevance scores, and generative assessment confidence have separate meanings. None can override lifecycle or visibility. [Configuration]({{ '/Configuration/#typed-decision-providers' | relative_url }}) owns provider and task settings.

## Memory-Space Fusion

Per-space results use equal-weight RRF with constant 60. Equal scores prefer private, then team-shared, then immutable Evidence ID. This combines only already authorized branches; it never widens access or joins private Evidence into shared organization.

## Change And Measurement

There is no public ranking mode, RRF toggle, or mutable ranking-contract API. Policy changes require code review and the applicable deterministic evaluation. Observational feedback does not automatically train ranking or alter weights.

Measure candidate recall against an exact scoped oracle when changing approximation. Full-precision reranking cannot recover a useful row absent from the candidate pool. Compare quality, latency, resource use, and explicit degradations under identical seed/suite and provider identities; see [Evaluation]({{ '/Evaluation/' | relative_url }}).

## Search headings

The proposed heading feature requires a server build that includes it. Check the deployed revision before relying on it.

Imagine a note about the Atlas migration. A later passage says “Version eight completed the move.” A search for “When did Atlas migrate?” may miss that passage because it never names Atlas. Remember can embed this additional input for search.

```text
Atlas migration
Version eight completed the move.
```

Recall can rank the passage using that vector and still return only the exact sentence. The passage gets one vector score. If a query filter excludes the passage that supplied the subject, the independent ordinary vector remains available. Keyword matching stays unchanged. The extra index costs storage and embedding time. It offers no guarantee of a higher rank or faster search.

The existing partition model can select a title, propose a short subject from the item or abstain. Only multi-part items with one subject qualify. The first passage, ambiguous occurrences and passages already prefixed with the heading keep ordinary search. Remember saves required embeddings with the original. A required failure prevents the save. A successful save is available to the next authorized Recall.
