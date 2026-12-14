# When a decision has no recorded reason

Design questions for review under [When a reason is missing](../adr/business-purpose.md#when-a-reason-is-missing).
A decision stands on its own. Clients decide what they know, what they may
share and when to stop. Dense-Mem never infers a reason from silence or
researches an answer. Only the ordinary `remember` examples below work today.
The other exchanges are sketches outside the closed v2.8.0 contract.

## #1011 — Feedback on the current submission

Try a client prompt first. After success, consider the whole original item
and any explicit rationale elsewhere in the same authorized submission.
A reason can be a constraint, trade-off or simple preference. Brevity,
length, detail count and writing style do not measure completeness.

| Approach | Consistency and cost | Failure and compatibility |
|---|---|---|
| Client trial | Host-dependent interpretation, no extra server round trip or provider cost | Clients can skip it. Existing clients and receipts work unchanged. |
| Optional isolated assessment | One rubric across clients, additional provider cost and bounded latency before sealing a new receipt | An isolated timeout or invalid score yields unavailable. Requires version negotiation and persisted feedback for replay. |

Keep any future assessor separate from required semantic assessment. It can
use the submitted material in the requested space only. No score or prompt
changes acceptance, exact text, warnings, placement, ranking, lifecycle,
authority or the outcome of a required failure. Never convert warnings into
questions. Old receipts stay intact without retroactive scoring.

For example, submit these items together, in order.

| Index | Original | Ordinal interpretation |
|---|---|---|
| 0 | We chose PostgreSQL. | 0 means an apparent gap if considered alone. In this batch item 1 already explains it. |
| 1 | We chose PostgreSQL because the team already operates it and needs transactional writes. | 1 means sufficient even if split across partitions. |
| 2 | The office closes at 17:00 on Fridays. | Inapplicable. A fact needs no justification. |
| 3 | We chose to archive monthly. | 0 means a decision with no apparent reason in this submission. |

A possible opt-in response fragment, with source UUIDs abbreviated throughout
this note, follows. The score is bounded to 0 or 1. Missing assessment has
no ordinal value and must never trigger a prompt.

```json
{"feedback":[
  {"evidence_index":0,"source_item_id":"A","score":1},
  {"evidence_index":1,"source_item_id":"B","score":1},
  {"evidence_index":2,"source_item_id":"C","state":"inapplicable"},
  {"evidence_index":3,"source_item_id":"D","score":0,"gap":"reason","prompt":"What constraint or trade-off led to this schedule, if known?"}
]}
```

For a single bare PostgreSQL decision the same rule could ask “What
constraint or trade-off led to this choice, if known?” If scoring fails,
return `{"evidence_index":0,"source_item_id":"A","state":"unavailable"}`.
Group receipt rows by zero-based `evidence_index` and `source_item_id`,
including both partitions (B,0) and (B,1) exactly once as B. Identical
canonical Evidence can back distinct inputs. Never join feedback by its ID.
If the original cannot be identified, omit the prompt.

Use at most one skippable prompt per original item. Suppress repeats by
authorized space, source version and gap, including replay and explicit
decline. If unknown, stop. Retrying the same key and unchanged request in
its original scope replays the original receipt including any unavailable
result. An actual new source needs a fresh key. For example, a client
authorized to share the meeting notes could submit the following.

```json
{"target_space":"team_shared","idempotency_key":"minutes-42-reason-1","evidence":[
  {"content":"We chose PostgreSQL because the team already operates it and needs transactional writes.","source_type":"document","source":"Approved engineering minutes, item 42"}
]}
```

Measure useful sourced replies and false prompts on reviewed examples,
including terse reasons, verbose gaps, split explanations and duplicates.
Test declined prompts, unavailable scoring, replay after model changes,
unchanged legacy results and identical private/shared wording with different
reasons. Neither space may affect feedback in the other. Decide thresholds,
version negotiation and acceptable latency only after the trial.

## #1012 — Shared questions across sessions

Start with bounded on-demand discovery. Regenerate the same question from
current eligible shared source occurrences and versions, so another client
can find it later. A durable derived queue would make ordering, dismissal
and review history more stable, but requires invalidation and erasure on
every lifecycle change. Neither design makes generated text Evidence.

1. Derive team, shared space and generation from authentication. Reauthorize
   each page and each answer. Only current eligible shared material may
   generate, prioritize, deduplicate, answer or suppress a question. Private
   or foreign answers must have no observable effect, including counts.
2. Examine at most 50 sources per page and 10 possible answers per candidate.
   Inspect authorized exact text beyond truncated inventory previews. If
   coverage is incomplete, report partial coverage and defer ambiguous gaps.
   A partial scan cannot establish that no answer exists.
3. Group equivalent decisions by source occurrences, versions and gap kind.
   Prefer unresolved decisions with several independent shared references,
   then recent decisions, then stable ID order. Bind opaque cursors to the
   authorized scope, snapshot and order. Expire on change and restart.
   Return at most 10 questions. Omit already explained decisions.

Example future discovery, continuation and local skip, with opaque handles
abbreviated for readability, follow.

```text
list_questions {"limit":2}
→ {"items":[{"id":"Q","version":"v1","sources":[{"occurrence":"O","revision":"r1"}],"text":"What constraint drove the PostgreSQL decision?"}],"coverage":"partial","next":"C"}
list_questions {"limit":2,"cursor":"C"}
→ {"items":[],"coverage":"complete"}
skip Q → no write, no global dismissal
```

Prefer normal shared `remember` using the minutes example above. A dedicated
answer tool could atomically validate the question and intake, but would
duplicate the intake, replay and authorization contract. Instead, use a
separate link to the **returned occurrence**, accepting a possible stale
link after a successful write. Keep the link as derived metadata. Recheck
the shared write grant, source versions, exact authorized occurrence,
answer ownership and provenance at link time. Reject guesses and unrelated
links. A writer may supply their own answer without changing another
owner's decision.

```text
remember (minutes-42-reason-1 above) → stored occurrence R, source item S
link_answer {"question":"Q","version":"v1","occurrence":"R","key":"link-42"}
→ {"state":"resolved","version":"v2"}
same authorized link retry → same result, one association
different current sourced answer → {"state":"conflict","resolution":"open"}
source withdrawn between write and link → {"state":"unavailable"}
```

A stale link leaves the successful receipt untouched. Rediscover before
linking again, reusing the occurrence if still valid. Reject changed payloads
under the same key. Use indistinguishable unavailable responses for hidden
and absent records. Do not retry writes to compensate for a failed link.

Resolve only when current supported answers cover the gap without unresolved
conflict. Preserve conflicting occurrences and normal ownership rules for
correction. Recompute after authorized resolution. Reopen on withdrawal,
retraction or supersession of the only answer if the question still applies.
Invalidate old questions on source correction and drop them on source
withdrawal. Erasure removes dependent text, references and cached results.
If nobody knows, leave the question open.

Test writer A's decision and writer B's answer, duplicate submissions,
conflicting answers, correction, pagination under change and a reason after
the preview cutoff. A read-only teammate may discover and skip but cannot
answer. Compare results with and without a private answer and a foreign
team's matching decision. Revoke access between pages and before linking.
Withdraw the source after successful intake and verify the stale result
and unchanged receipt. Open decisions include ranking weights, scan limits,
cursor lifetime and whether persistent review history justifies a queue.

### Contract references

- [Tool registry](../internal/tools/registry/contract.go) and [closed schemas](../internal/tools/registry/contract_schemas.go)
- [Receipt](../internal/knowledge/contract/remember_result.go), [partition mapping](../internal/knowledge/postgres/remember_result.go) and [processing](../internal/remember/service/remember_processor.go)
- [Scoped inventory and preview bounds](../internal/recall/postgres/inventory.go)
