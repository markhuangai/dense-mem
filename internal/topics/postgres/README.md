# Topics PostgreSQL verification

Topic maintenance selects a bounded hybrid shortlist from scoped Topic vectors
and indexed full-text search. Missing Topic vectors are backfilled in batches
of at most 256; Manager Save does not call a provider. A new Topic does not
enqueue definition invalidation. Material edits and retirement requeue direct
members, while Evidence dependency invalidation remains active. Consolidation
locks the catalog, Topic names and rows, then Evidence in sorted order; an
over-bound publication rolls back. Alias-only survivor revisions retain the
accepted Assignment fingerprint and effective placement.

Team transfer preserves publication revisions. A destination allocates each new
revision above the current maximum for that team, shared space and generation,
even when the local sequence lags behind imported history. Concurrent writers
retry only collisions on that scoped revision. Replaying a saved operation
returns its original publication and revision.

The registered PostgreSQL cases include vector revision and scope fences,
Community batch eligibility and stale-item isolation, consolidation
membership, hierarchy, and publication-bound regressions, in-batch merge
deferral, and Community hierarchy-conflict item outcomes, including the
failed-persistence case. Hosted validation after approval must pass the complete source
plan, `ontology_organization` and `ontology_management` on the exact revision.
[Development](../../../scripts/README.md) is optional. Use `integration=area:topics`
for the whole area, `integration=area:topics/recovery` for contention and
recovery, or `integration=topics` for the original capability fragment. Migrations follow the [offline upgrade procedure](../../../adr/architecture.md#offline-upgrades).
Interrupted backfills and concurrent index builds are resumable.

Current-schema tests clone an empty migrated template and populate fresh data
per sample. Historical schemas and fixed roles keep dedicated servers.
`TestOntologyMaintenanceCoalescingMeasurement` and
`TestOntologyMaintenanceRevalidationDiscoveryMeasurement` run uninstrumented
in separate first stages. Keep job logs, source SHA, plan, runner and image
digests, setup and execution durations, deadline headroom and cleanup evidence.
Reassemble Go JSON `Output` by package and test through each newline.
Keep failed samples and record setup separately from SQL under measurement.

Neither measurement calls a live model. The coalescing fixture uses
`coalescing-markers-v4` with prepared assignment outcomes. Incremental
discovery uses direct assignments. Retain protocol and workload hashes
and check the [scheduling limits](../../../.github/workflows/README.md#postgresql-scheduling).

Require three discovery `measurement` records for fixtures of 1, 8 and 20
sources, with pages limited to three. Periodic discovery must visit each
source without refreshing it. A targeted marker must advance each matching
revision once. Both passes require zero receipt checks and unchanged assignment
history and canonical state. Retain SQL counts and timings for each size.
Check seven concurrency, three cancellation, one isolation and one
lock-cancellation record from the corresponding registered cases.

The coalescing protocol requires one `coalescing_protocol`, 20 successful
`coalescing_measurement` records and two `coalescing_comparison` records.
Each shape uses five alternating sequential and combined pairs, a fresh
database per sample, 100 sources with direct assignments and 20 markers.
Setup drains initial notifications and runs ANALYZE before measurement.
Overlap requires 2,000 sequential versus 100 combined source refreshes
and a lower combined median. Disjoint requires 100 in each mode. Report
the measured change for both shapes, including regressions. Require zero
receipt checks, unchanged queues, canonical state and assignment history,
and zero added provider calls. Preserve failed or incomplete samples.
Only successful samples count toward the five required pairs.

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

## Incremental maintenance

The current source checkpoint and direct membership dependencies determine
assignment freshness. A changed Evidence seed first compares against neighbors.
Only proposed components need peer verification. Complete group validation
and scoped publication fences still apply.

The host keeps active vector, placement and consolidation work in
`topic_maintenance_work`. Versioned receipts, vectors and placement outcomes
remain authoritative. Check failed-run eligibility against the current scope.
A waiting merge resumes from its validated proposal after dependency repair.
Vector transports report input separately from structured model attempts.
The offline upgrade preserves historical unknowns and makes no provider calls.
Live placement conflicts track the rejected parent and its ancestry.
Upgrade checks the queued parent version and the material revision at the
failed batch or outcome. Transfer uses the material revision and outcome
timestamps because the queue and batches stay local. Both can detect a
material change to the installed parent even when the rejected parent is unknown.
Without a local run or a recorded candidate, only a genuine correction to
the child or its installed parent invalidates this hold. The destination
never reconstructs a retry from the installed edge.

Assignment and equivalence counts and filters use the stored outcome. A
live batch reports `state=active`, the original `stored_state` and its own
run and batch IDs. A failed source remains in the failed and blocked lists
until a new outcome is published. The active row has no retry action.

Run `TestTopicEmbeddingBackfillRevisionAndScopeFences` with real PostgreSQL
to check bounded reservation and exchange accounting. The full-batch case
reports SQL statement counts and estimates the state lock interval from
the first statement after the lock through transaction return. Compare
elapsed time separately for the competing team. A storage error during
admission or usage reporting stops the provider retry loop. A successful
exchange with missing usage still counts as dispatched.
