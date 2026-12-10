# Recall and current Evidence browsing

Recall owns ranked Evidence retrieval and the separate provider-independent
`list_evidence` use case. PostgreSQL adapters own scoped queries and transaction
mechanics. The service resolves one readable space from the authenticated actor.
[ADR 0027](../../adr/0027-bounded-current-evidence-inventory.md) records the
inventory's limited exception to the retired batch-read contract.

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
