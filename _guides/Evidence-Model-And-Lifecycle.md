---
title: "Evidence Model And Lifecycle"
permalink: "/Evidence-Model-And-Lifecycle/"
legacy_source: "Evidence-Model-And-Lifecycle.md"
workflows: ["evidence","corrections"]
---

# Evidence Model And Lifecycle

Evidence is exact submitted source content with provenance. Acceptance does not rewrite it into extracted facts. PostgreSQL retains its identity, occurrences, source revisions, decisions, and append-only lifecycle history.

## The Memory Model

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart TB
  Submission["Authenticated submission"] --> Occurrence["Exact occurrence"]
  Occurrence --> Evidence["Canonical Evidence"]
  Occurrence --> Revision["Source revision"]
  Evidence --> History["Decisions + lifecycle"]
  Evidence --> Search["Search projection"]
  Evidence -. "Shared sources" .-> Topics["Derived Topics"]
  Occurrence --> Provenance["Trace"]
  Revision --> Provenance
  History --> Provenance
```

| Concept | Responsibility |
| --- | --- |
| Evidence | Canonical retained source memory. |
| Occurrence | One exact submission and its source/authorship, including when canonical Evidence is reused. |
| Source revision | An owner-scoped source identity and its opaque revision token. |
| Decision | The validated assessment or lifecycle action and its provenance. |
| Search document | Rebuildable retrieval state tied to source and embedding generations. |
| Topic / membership / equivalence | Derived organization; see [Topics And Organization]({{ '/Topics-And-Organization/' | relative_url }}). |

Factual Relationships, Entities, typed Values, predicates, support edges, and Dream have no current memory path.

## Exactness And Reuse

Exact duplicate reuse and assessed semantic equivalence retain the exact submitted occurrence. Reuse does not authorize replacing one submitted quote with another. `force_insert` bypasses semantic duplicate reuse; exact-byte reuse still applies.

Content hashes identify retained content. They do not prove that a statement is correct or grant access to it. Recall equivalence groups do not merge authorship or lifecycle authority.

## Lifecycle

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart TB
  Eligible["Accepted, currently eligible Evidence"] -->|"Owned replacement"| Superseded["Superseded Evidence<br/>Original retained"]
  Eligible -->|"Owned retraction"| Retracted["Retracted Evidence<br/>Original retained"]
  Eligible -->|"Source advances"| Previous["Earlier source revision<br/>History retained"]
  Superseded --> History["Authorized temporal reads and trace"]
  Retracted --> History
  Previous --> History
  Replacement["Exact replacement Evidence"] --> Current["Eligible successor"]
  Superseded -. "Append-only replacement link" .-> Current
```

This diagram shows eligibility effects, not a public processing-state enum. Ordinary lifecycle changes preserve original text and provenance. Physical private erasure is a separate governed operation.

| Change | Current behavior |
| --- | --- |
| Direct supersession | Remember exact replacement Evidence with `supersedes_evidence_ids`. |
| Source revision advancement | Submit a consistent source identity/revision and, when advancing it, the exact expected previous revision. |
| Retraction | Use `retract_evidence` with owned Evidence IDs and a reason. |
| Conflict resolution | Appends a conflict decision; it does not rewrite source text. |
| Physical private erasure | Seals/fences the private space and removes its covered data, subject to transfer copy safeguards. |

Direct supersession and previous-source-revision input cannot be combined on the same Evidence item. See [Conflicts And Corrections]({{ '/Conflicts-And-Corrections/' | relative_url }}) for the supported procedures.

## Visibility And Ownership

Authentication determines the actual team, owner, allowed spaces, and generations. Read visibility does not grant another owner's lifecycle authority. An SSO user/team membership has its own private space; every API credential has a separate private space.

On builds with the personal key upgrade, a private inventory page combines
the key's own Evidence and any employee notes it can currently read. The
cursor and limit apply across both sets. Only the original writer can
correct or retract a note. A later membership cannot act as the previous
writer, even if the person returns with the same email address.

Authorization rules live in [Request Lifecycle And Security]({{ '/Request-Lifecycle-And-Security/#memory-space-authorization' | relative_url }}).

## Time Views And Provenance

| View | Meaning |
| --- | --- |
| Current recall | Currently eligible Evidence within authenticated visibility. |
| `known_at` | Exclude Evidence recorded after the cutoff. Current permissions still apply. |
| Trace | Authorized original occurrences, source revisions, decisions, lifecycle events, and search metadata. |

If a policy took effect Friday and someone first recorded it Monday, a Friday cutoff excludes that note. Dense-Mem does not infer effective dates from text. A cutoff between source revisions can miss both versions ([#1060](https://github.com/markhuangai/dense-mem/issues/1060)). Use Trace with an authorized Evidence ID to inspect retained history.

Topic metadata remains current during temporal Evidence reads. Trace budgets can omit or truncate content/history explicitly; an incomplete trace is not a complete ledger.
