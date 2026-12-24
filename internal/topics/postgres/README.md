# Topics PostgreSQL verification

Topic maintenance selects a bounded hybrid shortlist from scoped Topic vectors
and indexed full-text search. Missing Topic vectors are backfilled in batches
of at most 256; Manager Save does not call a provider. A new Topic does not
enqueue definition invalidation. Material edits and retirement requeue direct
members, while Evidence dependency invalidation remains active. Consolidation
locks the catalog, Topic names and rows, then Evidence in sorted order; an
over-bound publication rolls back. Alias-only survivor revisions retain the
accepted Assignment fingerprint and effective placement.

The registered PostgreSQL cases include vector revision and scope fences,
Community batch eligibility and stale-item isolation, consolidation
membership, hierarchy, and publication-bound regressions, in-batch merge
deferral, and Community hierarchy-conflict item outcomes, including the
failed-persistence case. Hosted validation after approval must pass the complete source
plan, `ontology_organization` and `ontology_management` on the exact revision.
[Development](../../../scripts/README.md) is optional. Select `postgres_shards=topics`
for earlier feedback. Migrations follow the [offline upgrade procedure](../../../adr/architecture.md#offline-upgrades).

Current-schema tests clone an empty migrated template and populate fresh data
per sample. Historical schemas and fixed roles keep dedicated servers.
`TestOntologyMaintenanceCoalescingMeasurement` and
`TestOntologyMaintenanceRevalidationDiscoveryMeasurement` run uninstrumented
in separate first stages. Keep job logs, source SHA, plan, runner and image
digests, setup and execution durations, deadline headroom and cleanup evidence.
Reassemble Go JSON `Output` by package and test through each newline.
Keep failed samples and record setup separately from SQL under measurement.

Discovery checks 1, 8 and 20 sources, pages of at most three, periodic reads,
exact requeues, unchanged canonical state and zero receipt checks.

The `coalescing-markers-v4` protocol requires one `coalescing_protocol`, 20 successful `coalescing_measurement` records and
two `coalescing_comparison` records. Each shape has five alternating sequential/combined pairs, a fresh
database per sample, 100 sources, five real 20-source receipts and 20 markers. Setup drains source
notifications and runs ANALYZE after receipts and definition setup; there is no warmup drain. Overlap requires
2,000 sequential versus 100 combined freshness checks and a lower combined median. Disjoint requires 100 in
each mode and reports the measured change, including regressions. Require unchanged queue, canonical state and
receipts and zero added provider calls. Preserve failed or incomplete samples; they cannot satisfy the
five-pair gate.

Discovery duration includes commit. Preparation includes discovery, provider turns may overlap, and GORM
timing excludes decoding/transaction boundaries; do not add these measurements as exclusive phases or infer
release speedup. Concurrent writers can invalidate a later source check of the same receipt. Preserve
per-source freshness, marker/cursor progress, cancellation and rollback.

`TestOntologyMaintenanceReadMeasurement` reports batch-claim SQL statements and
elapsed time on 20-source fixtures with 20 and 100 catalog records. Each shape
uses two warmups and ten measured claims. The fixture verifies that every claim
selects the same sources and preserves canonical state. SQL counts include the
lease and claim writes.

The registered server precheck `TestRunnerOntologyPacingUnderForegroundLoad`
compares consecutive admissions with one batch per tick for three ticks while
MCP Remember and Recall run against real PostgreSQL. Each arm samples 48 calls
per tool at the same cadence around admissions. The precheck uses one-minute
ticks. Direct Go runs use accelerated ticks to check correctness. Reports
include foreground p95, correction-to-topic time through Recall, and backlog
drain time.

Recall metadata equality uses the shared PostgreSQL occurrence predicate before
assignment discovery limits and again during Recall hydration. A single visible
occurrence must contain every requested literal string equality. Alias identity
is resolved as of `known_at`; active generation, source freshness, lifecycle and
RLS still govern. Unfiltered discovery retains its existing SQL path. Filtered HNSW Recall enables
transaction-local relaxed iterative scanning and retains exact outer reranking;
if the bounded scan returns fewer than the requested shortlist, the existing
scoped exact-vector path completes it. The previous iterative setting is restored
before another query uses the transaction. Unfiltered HNSW behavior is unchanged.
The registered `TestRecallMetadata*` cases cover the affected retrieval paths.
