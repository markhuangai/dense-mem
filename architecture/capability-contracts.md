# Capability contract ownership

[Capability boundaries](../adr/architecture.md#capability-boundaries) define
dependency direction. [Coding principles](../adr/coding-principles.md) guide
ownership and design review.

## Native owners

- `internal/remember/service` prepares exact partitions, assessment, required
  embeddings and eligible Topic assignments before atomic publication through
  Knowledge ports. Remember has no durable intake stage before provider work.
  `internal/assessor` validates complete security, equivalence and Evidence
  conflict decisions.
- `internal/knowledge/contract` and `internal/knowledge/postgres` own Evidence,
  occurrences, source revisions, lifecycle, conflicts, search documents, and
  reconciliation writes. Scoped operation keys and request hashes determine
  replay. Retired contracts remain non-retryable historical outcomes.
- `internal/session` stages private events and processing intent before provider
  work, then selects exact current-event excerpts with original Unicode offsets.
  Prior context is read-only. Session acceptance uses the same Evidence
  assessment and atomic commit owners as Remember.
- `internal/topics/contract` owns organizational topics, direct Evidence
  memberships, equivalence, dependency fingerprints and publication policy.
  Manager edits use per-record versions without permanent override precedence.
  The PostgreSQL adapter implements current shared-source reads, maintenance
  coordination and atomic publications. Organization never writes submitted
  Evidence or establishes factual support.
- `internal/recall` owns Evidence candidate fusion, ranking, known-result
  suppression, current topic hints, and direct-topic follow-up. Its adapter
  scopes selection and counting before hydration and reauthorizes hydrated data.
- `internal/trace` owns Evidence provenance and lifecycle budgets. Its adapter
  implements authorized repeatable reads.
- `internal/search` owns query and reconciliation orchestration, provider bounds,
  readiness, ranking, and error projection. Its adapter owns query reads,
  bootstrap, and index mechanics; Knowledge persists canonical projections.
- `internal/storage/postgres` owns shared RLS, migrations, locks, and transaction
  infrastructure. The ordered Evidence-only migration has an explicit inventory
  and fingerprint check; it does not call providers.
- Access, Privacy, Settings, Operations, and Audit retain their native application
  owners. Privacy inventories distinguish legacy upgrade sequencing from the
  final Evidence-only catalog. Audit and operator diagnostics retain separate
  exposure contracts. HTTP and MCP bind and translate application contracts;
  composition supplies private adapters and credential protection.

Every live implementation has one owner. Test fixtures use owner-local helpers
or public capability ports without creating a second runtime authority.

## Cross-capability contracts

- Team, authenticated spaces, ownership, active generations, and current write
  permissions bound every read and mutation. Read visibility does not grant
  another owner's lifecycle authority. Private Evidence never enters ontology.
- Recall's topic filter selects the union of current direct memberships without
  descendant expansion. Lifecycle, temporal eligibility, freshness, and known
  exclusions apply before selection and counts. Topic metadata remains current
  during temporal Evidence reads. Pause preserves eligible publications;
  disabling organization removes it from Recall.
- Trace derives its space from the authorized Evidence target. It never
  reconstructs a factual graph or promotes retrieved context into submitted
  Evidence.
- Evaluation composition uses the same native Evidence contracts with separate
  build-profile discovery. Historical experimental captures are data artifacts;
  they do not register executable graph contracts.
- Required errors remain visible. Optional Recall degradation is explicit.
  Provider exchanges use bounded protected stdout capture independently of
  optional telemetry; public errors and audit remain bounded separately.

## Database-case registry

Every tagged `_integration_test.go` source has one declaration in
`scripts/e2e-db-cases/`. The declaration's package is the source directory, and
its run expression names one concrete test. The registry loader checks duplicate
IDs, missing declarations, package mismatches, build tags, and stale source
paths before invoking a batch. Database-free cases remain ordinary `_test.go`
files and are covered by the normal Go test suite. The frozen baseline preserves
IDs, run expressions, phases, and scenario ownership while allowing a
capability to relocate a fixture to its native package.

Each `precheck` root declares one Development `area` and `purpose` alongside
its existing ID. Classify the primary assertion and keep all children together.
Choose the area from `topics`, `access` (including privacy and audit),
`database` (including upgrades), `memory` (writes and sessions), `recall`
(including search and trace), `operations` (including server), `transfer`
and `redis`. Use `functional` for behavior and state, `recovery` for
concurrency, interruption, rollback or retries, and `load` for measurements
and sustained workloads. For example, skipping a held lock within a deadline
tests recovery. A timed comparison of two implementations tests load.

The [trusted planner](../scripts/postgres-shards.cjs) validates these codes
before selecting Development cases. Filenames still identify capabilities.
Scenario-owned cases keep their existing production entry points.

## Coverage and verification

Database-free Go production and evaluation packages, browser modules, and the
MCP proxy are inventoried independently. Each report fails closed for missing
sources, empty reports, omitted browser modules, exact-boundary percentages,
and profile duplication. PostgreSQL adapter and integration coverage remains a
separate proof of SQL, RLS, transaction, lock, and concurrency behavior.

Design review follows changed callers, contracts, and private implementations.
Exercise worker startup, cancellation, and shutdown at their lifecycle
boundary when that behavior changes.
