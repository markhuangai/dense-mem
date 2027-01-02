# Recall and current Evidence browsing

Recall owns ranked Evidence retrieval and the separate provider-independent
`list_evidence` use case. PostgreSQL adapters own scoped queries and transaction
mechanics. The service resolves one readable space from the authenticated actor.
[Reading Evidence](../../adr/architecture.md#reading-evidence) explains
the boundaries between browsing, ranked Recall and single-item Trace.

## Recorded time

Omit the cutoff for current results. A `known_at` RFC 3339 timestamp excludes
Evidence recorded later, even if the text describes an earlier event. Current
access, erasure and quarantine still apply. A cutoff
between two source revisions can miss both versions (#1060). Use authorized
Trace by Evidence ID to inspect retained history.

Before upgrading to the first build containing #1200, remove top-level
`valid_at` from requests, including null placeholders. Refresh `tools/list`.
MCP returns -32602 with a `valid_at_retired` issue at `/valid_at`. The browser
endpoint returns HTTP 422 for the retired parameter. Never substitute a
recorded-time cutoff for a real-world effective date.

## Client upgrade

A nonblank `query` is required. Use `known_evidence_ids` to exclude previous
results and `metadata_filter` for literal occurrence matches. Independent
Evidence equivalence can group current shared results. Only authorized,
eligible alternate IDs are returned. A temporal read omits current grouping.

Refresh tool discovery and stop submitting ratings. A cached
`submit_recall_session_feedback` call receives JSON-RPC `-32601` with
`tool_not_available`. Recall omits `suggested_actions` and keeps `recall_id`
for correlation. Upgrade strict clients before the server. Remember and
session receipts retain the existing contract version.

## Ranked reads

Recall keeps strict full-text hits first and fills remaining text slots with bounded name and term pairs.
Negated or weak queries and signed or decimal numbers stay strict. Integer qualifiers must match. Each space uses reciprocal rank fusion with a denominator of 60 plus the
original one-based channel rank. Strict text and vector hits each contribute
one vote. Relaxed text contributes ⅛ when that space has a usable Evidence
vector after known-ID exclusion, otherwise one. Expansion retains its half
vote and uses the same text rule when recomputing ranks. Check `relaxed_weight`
and `weight_reason` in the protected `recall_ranking` event. On ambiguous queries, local refinement can promote two stronger matches among
the first twenty eligible representatives. Strict hits and reserved bridge positions stay fixed.
When enabled, Decision reranking changes ordering, not candidate read depth.
Every physical ranking batch carries one `shared` object for the query
and temporal bounds. Each question can use that object and its own
candidate and bridge. Hop assessment groups clues under their exact passages
in both routes. The original ordered choices still govern validation.
The service-wide Prompt caching switch is frozen for the entire Recall.
Supported direct OpenAI routes request explicit mode without breakpoints by
default. Gateways and unconfirmed models retain provider-managed behavior.
For normalized return limits of 1, 10 and 50, the per-space lexical and vector
bounds are 60, 60 and 200 with or without scoring. Use the same limit for
direct, prepared, invalidated-prepared and targeted reads. These are fetch
bounds, not counts of authorized results. Expansion remains opt-in and favors
rare eligible peers.

Score up to 50 eligible hydrated groups per allowed space, outside the read
transaction. A valid response covers the whole submitted shortlist and stable
ties keep the previous order. On exhausted optional failure, keep the full
prior authorized order and report a degradation; do not merge partial scores.
Cancellation or a lost required grant is not an optional failure. Recheck
eligibility before returning, and derive conflicts from
the final selection. Keep `recall_id` for correlation with protected diagnostics.

Current, unfiltered reads can run one embedding alongside sequential scoped text reads.
Recall checks the search contract and document versions again before using those candidates.
An index change discards prepared text. A vector can be reused only with the same embedding contract.
If no vector is available and no prepared hits survive, Recall runs one fresh scoped text search.
Use DEBUG events `recall_overlap`, `recall_ranking` and `recall_timing` to separate provider waits
from SQL and selection time. Overlapping intervals cannot be summed into request latency.

For a dispatched MCP call, the DEBUG console event `mcp_tool_timing` also covers
policy, embedding, reranking and space merge
when reached. Compare `lexical` and `query_embedding` offsets. The `join`
interval measures only the remaining wait after the lexical branches finish.
The read-stage `total` can occur once per space. Use the handler's `elapsed_us`
for the complete call. Check retrieval quality separately with matched Recall
and supporting-text scores. See [Grafana](../../examples/grafana/README.md#find-a-slow-mcp-call).

The protected DEBUG console also emits `eval_sql_intervals` for measured
Recall and Trace calls. Join by authenticated scope and echoed correlation ID,
not query text or delivery order. Timing version 1 uses monotonic microseconds
from the same handler start: SQL pairs are [begin, end), other stages are
offset plus duration. GORM Trace stops before formatting. It includes client
wait and row work where observed, not database CPU. RLS setup statements
are included; transaction begin/commit outside Trace are not. The channel
normally holds 256 statement pairs and 64 MCP stages. Multi-hop Recall
can record 4,096 statement pairs and 512 stages. Missing groups
or a positive `sql_omitted` or `omitted` make the split result unavailable.

The evaluator partitions SQL-only, HTTP-only, their overlap, backoff,
admission wait, direct application stages and residual in that order.
HTTP ends at body read, not provider-side computation. The enclosing
`provider_attempt`, `invoke`, `join` and read totals are not additive.
Fusion ends before expansion; selection excludes diagnostic serialization,
hydration and space merge. Unmeasured application work stays residual.
Returned Recall includes runner-side transport and decoding, on a separate
clock. Never subtract the server's timestamps from the runner's. Reader HTTP,
capacity waits and actual retry delays are measured on the runner.

## Optional evidence-led second searches

The private Control Portal’s **Service settings → Recall → Multi-hop Recall** switch applies to every team and defaults to off. Each authorized Recall reads the saved setting once: a committed change takes effect on the next request without restarting any replica. A missing setting means off; an unreadable or invalid setting skips optional work and reports degradation on ordinary Recall. The portal lets an operator repair an invalid value. When enabled, one Recall can assess its first ten complete items and make at most two extra searches, each grounded in an exact span from an authorized result. The host still gets one ranked list and owns the answer and any further requests. This is independent of peer expansion and optional Decision reranking. A configured Decision provider assesses sufficiency; only a disabled or absent Decision route uses the configured Remember generator. An invalid enabled route degrades without switching providers.

Authentication fixes the allowed spaces at admission. Recall rechecks read
access during the request, including after provider work. A follow-up or
retry that reaches the server authenticates again. Before final selection,
the service checks current Evidence and expansion parents in their original
spaces under the request deadline. Protected ranking diagnostics use these
eligible ranks without fetching unselected candidates again.

Each targeted query preserves the original question and filters, uses a fresh lexical plan and embedding, stays in the original space, and excludes prior seen items. Lookups vote within each space before the ordinary cross-space merge. An admission and final read check drops evidence that changed while a provider was working. A lost read grant fails the request rather than returning earlier results. No new client field or stored clue is introduced. The shared optional deadline can only shorten the configured verifier timeout and is capped at 60 seconds. Protected DEBUG records distinguish initial, intermediate and final rankings; no raw passage or provider exchange belongs in a public report.

The [evaluation report](../../tests/eval/README.md#interpret-the-report)
counts targeted lookups inside the shared initial Recall once per question.
A later client request starts another Recall and does not add to these counts.

## MCP inventory contract

```json
{"space":"private","page_size":20}
```

`space` is required and accepts `private` or `team_shared`. `page_size` is
optional, defaults to 20 and ranges from 1 to 50. Continue with the returned
`next_cursor` in optional `cursor`, using the same space. The cursor must be a
canonical lowercase, nonzero UUID. Arbitrary space, team and owner IDs are
rejected. Existing `read` permission is required, including for private memory.

```json
{
  "space":"private",
  "evidence":[{
    "evidence_id":"11111111-1111-1111-1111-111111111111",
    "created_at":"2026-12-05T00:00:00Z",
    "preview":"Exact stored text prefix",
    "preview_truncated":false
  }]
}
```

`next_cursor` appears only when another eligible row exists. An empty
`evidence` array means the current page is empty or exhausted. Entries use
ascending UUID order, exclusively after `cursor`. Creation time is informational.
Previews retain up to the first 256 Unicode code points
without trimming or normalization. Use `trace_memory` for exact text and provenance.
Trace returns the requested text budget and explicit omissions. Its default budget
is 2,000 code points. Set `max_fragment_content_runes` up to 16,384 to request more.

For a personal key with employee consent, private inventory combines its own
notes and the owner's private notes in the same team. Apply the cursor and
limit once across both spaces. Withdrawal takes effect on the next request,
including with a cursor from an earlier page. A cursor never authorizes a read.

Every page reads the freshly authorized current collection. Hidden aliases,
retracted/replaced Evidence, deletion-only conflict records, active quarantine,
old source revisions and stale or inactive space generations are excluded before
the page limit. Missing, pending and failed search projections do not remove
otherwise eligible Evidence. No provider or active embedding contract is needed.

A static collection is traversable without repeated or missing entries. There
is no cross-page snapshot: inserts behind the cursor require a fresh traversal,
and retractions or access changes take effect on the next call. Cursors confer
no rights and are not checked for row existence. Date sorting, counts, metadata
filters and batch provenance are outside this contract. Remember and its replay
version are unchanged.

This guide describes source behavior. Deployment availability depends on the
running application revision. Refresh `tools/list` to discover support.

## Verification

The inventory cases in [the Recall PostgreSQL catalog](../../scripts/e2e-db-cases/recall.json)
exercise actual RLS reads, projection-independent traversal, semantic exclusions,
Unicode previews and indexed seek access. `TestInventoryRejectsInvalidAndUnauthorizedRequestsBeforeRead`
covers deterministic service rejection and cancellation without provider work.
The production `space_aware_recall` scenario enters through MCP for private
and shared browsing, continuation, Trace and rejection cases.

### Conflict relevance at the result limit

After space fusion, a conflict must involve a returned Evidence ID or one of
its displayed eligible equivalents. Selection checks all authorized positions
before deduplicating cases and keeping the first 20. Each case retains up to
ten positions, including opposing context, with explicit truncation. The
protected DEBUG event `recall_conflict_selection` records the decision for
each candidate case. Join it to `recall_selected` by Recall ID and to
`mcp_tool_timing` by correlation ID.

## Search headings

The heading belongs to one original item. A later passage can use its contextual
vector only while that occurrence unambiguously identifies the body and every
contributing passage remains eligible for this query. A hidden or filtered
dependency restores the ordinary vector path. The two sets share a single
distance ordering and vector limit. The lexical list remains independent.

Heading text is search metadata. Hydration, reranking, answers and Trace keep
the original passage. An additional index increases write and storage cost.
Measure retrieval quality and latency separately.
