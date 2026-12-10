# ADR 0027: Bounded Current Evidence Inventory

- Status: Accepted
- Date: 2026-12-05
- Supersedes: ADR 0025's batch-read retirement only for bounded current Evidence inventory pages with short previews
- Refines: ADR 0001, ADR 0011, ADR 0017, ADR 0019
- Maintainer authorization: Campaign-level authority to supersede accepted decisions for verified recurring demand when compatible alternatives are inadequate
- Plan selection: The orchestrator selected and froze this bounded inventory plan under that authority

## Context

Two independent programmatic reports describe collections whose later records
cannot be reached: [mem0 #6438](https://github.com/mem0ai/mem0/issues/6438) and
[mem0 #3751](https://github.com/mem0ai/mem0/issues/3751). A separate
[dashboard report](https://github.com/mem0ai/mem0/issues/5752) corroborates
truncation. [Letta #1648](https://github.com/letta-ai/letta/issues/1648) also
requests creation-date sorting. That request remains outside this change.
The campaign uses these external reports as demand evidence.

Ranked Recall selects relevant shortlists and cannot enumerate a collection.
Trace requires an already known Evidence ID. Privileged portal and Topic tools
do not provide ordinary callers with enumeration of their private Evidence.

## Decision

Permit the read-only `list_evidence` MCP tool to browse current canonical
Evidence in one explicitly selected authenticated `private` or `team_shared`
space. Each page returns at most 50 IDs, creation times and exact first previews
of up to 256 Unicode code points, with an explicit preview truncation flag.
The default page size is 20. Ascending UUID keyset ordering and exclusive
continuation let a static collection be traversed without omissions or repeats.
The actual current readable space comes only from authenticated grants.

A cursor sets an ordering boundary. Every page requires fresh authorization
and current canonical visibility before the limit. New rows behind
the cursor require a fresh traversal. Retraction and changed access take effect
on the next call. Missing, pending or failed derived search projections do not
hide otherwise eligible Evidence. Listing requires no provider or active search
contract and does not modify ranked Recall.

This narrowly supersedes ADR 0025's statement that the batch read is not
replaced. Memory packs, pack import/export, export prompts and full batch
provenance remain retired. Single-ID `trace_memory` retains exact text,
occurrences, source revisions, decisions, lifecycle and explicit omissions
within requested budgets. Trace defaults to 2,000 content code points and accepts
up to 16,384 through `max_fragment_content_runes`.
Remember, replay hashes and `dense-mem.v2.8.0` remain unchanged. `tools/list`
is the tool availability authority. No date sorting, counts, metadata filters,
new transport format or cross-page snapshot is introduced.

## Risk and verification

- A forged cursor or space selector can expose membership if authorization is
  delayed. Resolve only authenticated spaces and apply RLS, generation and
  semantic visibility before `LIMIT`, without looking up the cursor row.
- Projection dependence or late filtering can hide valid records or falsely
  end traversal. Read canonical fragments directly and prove interleaved
  hidden rows, more than three pages, missing/failed/pending projections,
  Unicode boundaries and exact continuation with real PostgreSQL.
- Clients can mistake previews or live traversal for a complete export.
  Document the bounds and mutation semantics, return explicit truncation,
  and direct full-text/provenance reads to Trace.

Registered PostgreSQL regressions and production MCP private-space scenarios
cover same-team private owners, foreign teams, read-only callers, source
revisions, lifecycle and old generations. Verify indexed seek access under the
application role. Existing Recall and final-head production checks continue to
protect unchanged retrieval behavior.
