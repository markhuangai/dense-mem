---
title: "PostgreSQL Cluster-Safe Schema"
permalink: "/PostgreSQL-Cluster-Safe-Schema/"
legacy_source: "PostgreSQL-Cluster-Safe-Schema.md"
workflows: ["storage"]
---

# PostgreSQL Cluster-Safe Schema

The supported runtime uses one writable PostgreSQL primary. Explicit tenant keys, transactions, and RLS enforce isolation. This schema does not imply support for sharding or replica reads.

## Supported Topology

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart LR
  Servers["One or more application instances"] --> Primary[("One writable primary<br/>PostgreSQL + pgvector")]
  Servers --> Coordination["Shared coordination when replicated"]
  Primary --> Team["Transaction-local team / owner context"]
  Team --> Rows["Scoped rows, joins, constraints and RLS"]
```

Startup rejects standby/read-only connections, detected Citus/pg_shard configurations, and separate replica-read configuration. Route every instance to the writable primary.

## Transaction And Key Boundaries

| Mechanism | Invariant |
| --- | --- |
| Request transaction | Immutable authenticated team and owner context, applied transaction-locally. |
| Tenant-owned keys and joins | Include team and applicable owner/space dimensions; a valid foreign UUID cannot establish an unrelated tenant link. |
| RLS | Enforces permitted row visibility and mutations inside the explicit transaction. |
| System/migration modes | Separate audited infrastructure entrypoints; never selected by a request field. |
| Space generation | Fences stale writes, jobs, retries, and projections after erasure or replacement. |

Candidate full-text, vector, and source queries are scoped before returning IDs. Hydration and mutation reauthorize those IDs. Scope policy is owned by [Request Lifecycle And Security]({{ '/Request-Lifecycle-And-Security/' | relative_url }}).

## Versioned Search And Organization

Search writes retain source version/hash and embedding/index/projection identities. An older derived result cannot overwrite a newer source or generation. Physical index behavior is described in [ANN, HNSW, And Halfvec]({{ '/ANN-HNSW-And-Halfvec/' | relative_url }}).

Equivalence publication rechecks shared-source dependencies, revisions, leases, and generations. Provider work runs outside the publication transaction. Only eligible shared Evidence enters equivalence groups.

## Durable Work

| Work | Durable authority |
| --- | --- |
| Remember and session intake | Session intake stages exact events. Remember commits original items with its terminal receipt. Required semantic work completes synchronously. |
| Evidence equivalence | PostgreSQL runs, attempts, source progress, leases, and publication history. |
| Search reconciliation | Current source/contract fences and bounded recovery outcomes. |
| Private erasure/retention | Sealed target, generation fences, local migration copies, operation progress and verification of the purge. |

Redis wakeups or short coordination leases do not replace these durable records.

## Migrations And Proof

For the installer merged in [#1178](https://github.com/markhuangai/dense-mem/pull/1178) for [#1153](https://github.com/markhuangai/dense-mem/issues/1153), follow the [v3 offline upgrade procedure]({{ '/Operations-Runbook/#v3-database-entry' | relative_url }}). The installer reads its checked sources once per start. It inspects PostgreSQL before writing, checks again under the Goose session lock before initializing history, and verifies the database again with table writes fenced. It checks schema definitions, ownership, grants, forced RLS, policies, rotating log partitions and generation-specific search indexes.

| Starting state | History and authority after entry |
| --- | --- |
| Verified empty database | Goose records initialization and `20261226010001`. The same transaction creates the schema, defaults and `v3_fresh` authority. |
| Completed v2.9.9 checkpoint or matching earlier RC | Every existing Goose row and the cutover, Evidence, private, feature and relational receipts remain in place. Entry appends `20261226010001` and `v3_upgrade` authority without copying user data. |
| Valid v3 database | Startup verifies the recorded origin and applies later versions in order. On upgraded databases, the installer in #1178 verifies v2 conversion receipts on every startup. |

Both origins require a single compatible `dense-mem.v3.entry.v1` marker. Startup rejects missing, partial, inconsistent and newer histories. The eight detached control tables remain unless a separately approved retirement removed them. Historical `20260917010001` and v3 `20261226010000` are maintenance receipts, excluded from ordinary pending work. Their presence must match the catalog.

The integrity step `20261228010000` is on `main`. Images that include it require both fresh
(`v3_fresh`) and upgraded (`v3_upgrade`) installations to complete it in a
separate transaction after entry `20261226010001`. An installation that
stopped after entry must resume and commit the `v3_integrity` record at
`dense-mem.v3.integrity.v1` before serving requests.

The installer verifies historical conversion receipts through the integrity step
and continues checking the complete Goose journal and installed schema on
every restart. Once the step commits, ordinary startup, authority checks,
writes and erasure will use v3 integrity records and current data without
reading historical conversion progress. Historical records and checks remain
available for audit, recovery and explicit maintenance. Missing or inconsistent
v3 proof blocks service.

The procedures linked below assume the target image includes `20261231135819`. For an earlier installer, use its release guide to check transfer and erasure prerequisites.

Images containing `20261229031632` then retire direct company tokens in a separate irreversible transaction. The installer rechecks the catalog under ordered locks with a five-second lock timeout and system RLS. Exclusive locks allow metadata-only drops of `sso_providers.protected_resource_config`, its check and index, and `team_transfer_identity_mappings.incoming_membership`. Follow the [offline reconnect procedure]({{ '/Operations-Runbook/#mcp-oauth-connections' | relative_url }}).

The integrity step records historical local hold identities, including
released holds. Builds containing `20261230121500` automatically retire all
private legal holds. Only protected identifiers and timestamps remain.
Startup rejects missing original identities even when totals match.
The migration takes exclusive locks on altered relations and validates
batch constraints. It neither erases teams nor rewrites their notes.
Deletion later stores separate ownership receipts under forced row-level
security so a restart can distinguish intentional deletion from lost rows.
An already absent search entry does not block deletion or receive a purge
timestamp. The original Evidence, ownership and audit checks still apply.
Follow the [offline procedure]({{ '/Operations-Runbook/#v3-database-entry' | relative_url }}).

Migration `20261231135819` removes the online transfer tables, triggers and obsolete columns. Allow time for exclusive locks, inventory scans and rebuilding the historical audit key. The installer waits up to five seconds per lock and records `v3_local_history` in the same transaction. The protected tables `historical_team_origins` and `historical_audit_events` preserve the evidence needed to verify inherited records. Keep forced row-level security enabled. See [runtime grants]({{ '/Operations-Runbook/#v3-database-entry' | relative_url }}) and [upgrade outcomes]({{ '/Operations-Runbook/#interrupted-transfer' | relative_url }}).

New semantic assessments inherit the parent ingest's space and generation. An existing assessment can remain in a sealed archive while its ingest is active. Startup verifies placement and the trigger expected at each checkpoint. It rejects inconsistent history without rewriting it.

The [offline forward migration]({{ '/Operations-Runbook/#offline-upgrade-for-evidence-equivalence' | relative_url }}) carries existing Evidence equivalence groups and enabled and paused states into the same schema used by fresh installations. It supports v2.9.9 and compatible RCs including v2.9.10-rc.18.

Startup serializes ordered migrations under a PostgreSQL session lock. Deployed migrations remain immutable. Every schema change needs lock/rewrite analysis, RLS and constraint review, and an explicit recovery or irreversible boundary.

Migration `20261110010000` resets organization with an explicit `TRUNCATE ... RESTRICT` inventory in the same transaction as its preservation checks and receipt. Unexpected retained dependencies or applicable holds block the transaction. The migration-history guard accepts only explicitly approved hash transitions for this cutover; other deployed migration files remain immutable. See [operating procedure]({{ '/Operations-Runbook/#evidence-only-cutover' | relative_url }}).

Real PostgreSQL integration tests must prove tenant joins, RLS, transaction atomicity, concurrency, idempotency, generation fencing, and migration preservation. Mocked repository calls do not establish those guarantees. Commands and deployment procedures belong to [Development And Testing]({{ '/Development-And-Testing/' | relative_url }}) and [Operations Runbook]({{ '/Operations-Runbook/' | relative_url }}).
