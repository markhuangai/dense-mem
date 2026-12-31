# Architecture

How can clients rely on a memory operation when providers, permissions or
the underlying data can change while it runs?

- Status: Accepted

## Decision

Keep one authoritative memory service. Expose bounded operations through
MCP. Application services apply policy to authenticated requests and
validated proposals. PostgreSQL is the durable authority. Recheck the
inputs to each write and commit the outcome and its replay receipt together.

## Rationale

A model call can take seconds. Holding a database transaction open across
that call would tie up locks and connections. Trusting the earlier read
would let a late answer overwrite a correction or revive erased memory.
Prepare outside the transaction, then check authorization, versions and
eligibility again when publishing. The same rule applies to background work.

## Capability boundaries

Transports validate request shape and translate results. Application
services orchestrate use cases through domain rules and ports. PostgreSQL,
Redis and provider adapters implement those ports. Keep SQL, transactions,
wire formats and driver error translation inside the relevant adapters.
Repositories never call model providers. Composition wires private
implementations. Other capabilities use public contracts. Shared PostgreSQL
infrastructure stays private to its adapters and composition.

Follow [one owner for each decision](coding-principles.md#one-owner-for-each-decision)
and the [capability guide](../architecture/capability-contracts.md) when
placing a change. Browser handlers are first-party interfaces. Keep the
Control listener private or behind dedicated administrative ingress.

## MCP contract

The [registry](../internal/tools/registry/contract.go) supplies both
`tools/list` and `tools/call` with the same schema, version, feature, scope
and visibility rules. Discover availability from the catalog. The Remember
contract version also participates in replay identity, so a change to the
tool list alone must not invalidate receipts.

Bound inputs, provider calls, retries, execution time, result sizes and
pagination. Report meaningful stages and waits, including capacity,
backoff and regeneration, to progress-capable clients. Preserve the exact
token, monotonic order and request isolation. Bound delivery, honor
cancellation and stop progress before the terminal response.

Required work finishes in the originating call. Only the final result
acknowledges success. Return a typed, bounded error with a safe next action
on failure. Clients without progress support receive the same outcome.
A caller may need to supply new information, but never needs to poll for
completion of server-owned work.

## Intake and publication

```mermaid
flowchart TD
    A[Authenticated input] -->|Remember| B[Validate destination and partition exact text]
    A -->|Private session| C[Stage events and intent]
    C -->|Current events only| D[Extract exact excerpts]
    D -->|No excerpts| E[Record no memory]
    D -->|Excerpts with offsets| F[Assess and prepare required embeddings]
    B -->|Original items and ordered spans| F
    F -->|Validated result| G[Recheck scope and versions in PostgreSQL]
    G -->|Eligible| H[Commit memory and receipt together]
    F -->|Required failure| I[No new semantic memory]
    G -->|Rejected| I
```

[Remember](../internal/remember/service/remember_processor.go) accepts
Evidence and provenance under `dense-mem.v2.8.0`. Reject retired graph
fields before provider work. Partition each new item by meaning using
server-enumerated boundary IDs. Preserve up to 16,384 Unicode code points
per item exactly, including whitespace. Validate the full ordered coverage
against the [original items](../internal/knowledge/contract/partition.go).
Remember does not stage intake before providers.

[Session intake](../internal/session/service/service.go) is opt-in and
private. Reject changes to existing events before staging the batch. Keep
immutable user events and processing intent for recovery. Preserve original
offsets and accept excerpts only from current events. Earlier context is
read-only. A different key cannot claim unfinished events. Reuse validated
checkpoints only for an unchanged request and still-valid private context.

Before committing, complete all required assessments, embeddings and
applicable [Topic assignment](#topic-publication). A single semantic
transaction writes accepted Evidence, occurrences, provenance, decisions,
lifecycle, search state, memberships and the receipt. A required failure
publishes none of these. Staged session input survives for authorized retry.

Scope operation keys to the authenticated caller. Bind the full request
including the destination. A matching retry replays a completed outcome or
non-retryable failure. Retryable failures allow another attempt with the
unchanged request and key. Changed content under that key conflicts. Preserve
historical identities and receipts without guessing a missing destination or
replaying a retired contract as a current success.

## Authorization

Authentication fixes the team, principal, profile, credential, role, scopes
and correlation context. A tool argument, header override or provider answer
cannot replace them. Resolve [destinations and ownership](domain-model.md#destinations-and-ownership)
from current grants before provider work and reauthorize at commit.

A credential has one private write target. An employee may separately grant
a personal key read access to their space in that same team. Supply this
additional generation only to authorized, read-only Evidence transactions.
Revalidate with the original authenticator before provider dispatch, after
waits and retries and before release. A permission revision invalidates
in-flight results. A key revision invalidates logins across rotation.

### OAuth

Use one `PUBLIC_BASE_URL` for the public MCP resource and employee SSO
callback. Dense-Mem alone issues MCP OAuth credentials. A valid base
enables OAuth 2.1. An empty base leaves discovery and issuance dormant.
An invalid or unreadable base fails closed. Company tokens cannot establish
an MCP principal. This keeps team choice and scope ceilings under local
control, including for employees entitled to several teams.

A provider-list failure makes employee sign-in visibly unavailable while
independent key consent and key-backed access continue. Always enforce
required identity checks, including for employee-owned keys. A first OIDC
callback can establish a mapped employee membership before consent.
Keep Control sign-in independent.

A built-in browser approval binds one grant to the exact resource, one team
and one backing API credential or SSO membership. Bind credential grants to
the current key fingerprint. Bind the reviewed key, owner, effective access
and revisions to the pending browser authorization. A stale preview cannot
issue a code. Existing grants follow current private read permission within
their read scope. SSO consent leaves the selected portal team
unchanged. `/mcp` and named
`/mcp/c/<alias>` connections convey no permissions through their paths.
Require authorization code flow with S256 PKCE and validate issuer,
redirect and audience. Keep supported loopback redirects, public client
registration, metadata discovery and revocation. Protect client metadata
fetches with HTTPS on port 443, public addresses checked at dial time,
no redirects, a five-second timeout and a 64 KiB body limit.

Store only hashes of opaque access and rotating refresh tokens under
system-only forced row-level security. Access tokens last at most an hour
and refresh tokens at most 30 days. Respect earlier entitlement expiry.
[Revalidate the backing identity](../internal/service/access/oauth_as_tokens.go)
and intersect scopes on access and refresh. Reused codes or refresh tokens
revoke the grant family. Invalidate grants transactionally on credential
rotation or revocation, team deletion and provider disablement. Enforce
membership loss on the next check. Keep revocation available to grant
owners and audited operators.

MCP tokens cannot authenticate to either portal. Keep upstream refresh
tokens out of storage. Migration must stop on conflicting legacy bases and
preserve valid root and named connections while revoking retired team-scoped
grants. Reject issuer changes that would reactivate retired authorizations.

## Storage and retrieval

Use PostgreSQL with pgvector for Evidence, provenance, workflows, security,
audit, search and Topics. Redis or process memory coordinates work. Process
memory suffices on one node. Multiple instances need distributed coordination.
A namespaced key grants no access.

Use bound parameters and explicit transactions with transaction-local team
and profile context. Keep system and migration modes separate, audited and
inaccessible to callers. Apply row-level security (RLS), allowed spaces,
generation and eligibility before returning candidate IDs, counts or pages
from an adapter. Reauthorize during hydration and mutation. Retain scoped
full-text, name and vector queries, exact reranking where applicable and
current-source checks. Evaluate plan changes under the application role
without relaxing RLS or PostgreSQL operator protections.

### Reading Evidence

| Need | Contract |
| --- | --- |
| Find relevant memory | `recall_memory` ranks authorized Evidence, applies temporal and [direct Topic filters](domain-model.md#topics-and-equivalence), and can return related Topics. Candidate expansion is opt-in. Keep conflict context and provenance tied to the final selection. Return `recall_id` for correlation. |
| Browse a space | `list_evidence` reads current canonical Evidence for one requested kind. Private pages combine the key and any authorized employee space in one UUID order. Recheck visibility before each limit. Return up to 50 IDs with creation times and exact previews of up to 256 code points. An exclusive UUID cursor confers no rights and creates no snapshot. Search projection health cannot hide eligible rows. |
| Explain one result | `trace_memory` takes one authorized Evidence ID. Return exact content, canonical hashes, occurrences, source revisions, decisions, bounded lifecycle history and explicit omissions. |

A page of previews cannot supply batch provenance. Memory packs, import,
export and the export prompt remain retired. See the [inventory contract](../internal/recall/README.md#mcp-inventory-contract)
for continuation and truncation rules.

## Control-authorized team transfer

A complete team move preserves knowledge across installations without making
private memory or operational credentials into a browser export. This separate
operator-authorized operation does not restore MCP memory packs, import or
export. The maintainer approved transfer plan revision 4, fingerprint
`9d2bf3414e92855d2d83fffb55aa2128f3f2d526d1c55d0f37cee3ad5d8ce569`,
for [the implementation](https://github.com/markhuangai/dense-mem/pull/1015).
Deployment and actual data movement need their own operational authorization.

Move one complete team into a separate team on another installation through
independently authenticated Control Portals. B pulls from a dedicated,
authenticated transfer route on A's regular HTTPS service. Keep both control
listeners private. Browsers carry a public pairing request, approvals and
bounded summaries. Transfer payloads and credential verifiers travel directly
between servers with recipient encryption and authenticated messages. Pin peer
identities and enforce TLS and public-address checks on every connection.

Settle moves on matching versions before schema changes. Before release,
finish or abort on A, explicitly reopen and reconcile. After release, finish
on B. Repeat stale previews. Upgrading cannot release a fence or discard
staging safely because a peer may already hold a signed decision.

A authorizes a limited set of teams for preview. B requires explicit selection,
a current compatibility review, acknowledgement of warnings and confirmation
of the complete scope before recording a job. Preview cannot pause a team,
reserve a destination, stage or download business data, or invoke a provider.
Bind confirmation to its operator, peers, selected team, inventory, mappings,
effective settings, compatibility results and expiry. Revalidate on confirmation
and after the separately approved source pause. Changed terms require renewed
review. Consume an approval once and return the original job for a matching retry.

Preserve canonical Evidence and exact provenance, lifecycle, history, private
ownership, users, memberships, eligible API credentials, team settings and
privacy obligations. Reject identifier and credential lookup collisions. Match
people by verified provider and subject, with consistent external identity.
Reuse only compatible providers. Add new provider configuration disabled and
without secret bindings or administrative grants. Sessions, OAuth grants,
upstream secrets, deployment policy and host authority remain local. Require
separate informed consent before sending memory to B's embedding provider to
rebuild search.

PostgreSQL owns grants, immutable snapshots, staging, checkpoints, worker
leases, reservations and receipts. Pause and drain all selected-team writers.
Save each complete verified part with its checkpoint atomically. Retry bounded
transient failures and resume from verified progress. Retry and resume cannot
grant missing approval. Keep prepared data until A's durable decision is recovered.

A records a single signed release and fences source access before B can
activate. B publishes once after validating that release. Recover lost responses
from durable receipts. Before release, A may cancel and reopen only after
recording its abort. After release, recover forward on B. A retains the source
inactive without automatic deletion.

Track retained, staged and supporting copies under the [privacy rules](domain-model.md#lifecycle-and-privacy).
Revocation, transfer copy hold and erasure changes invalidate an unreleased snapshot. Later
privacy operations need separate authority for the affected lineage on both
hosts. Keep erasure pending while any recoverable copy is unaccounted for.
An offline peer cannot be treated as successful disposal.

For [local team deletion](domain-model.md#local-team-deletion), Access locks
provisioning, transfer, team, spaces and claims in that order. Privacy follows
the verified erasure inventory in the same forced-RLS transaction. Fence
queued work, remove shared organization and recoverable local copies, scrub
audit payloads and logs, and record the deletion audit before commit.
Retain usage totals, signed decisions and non-content ownership receipts.
Verify detached links against exact row and target IDs. Purge employee,
credential and mixed records together. Keep historical counts and digests
for earlier Control deletions, including when the original event has expired.
Transfer management class, exact membership bindings and writer aliases.
Local retirement work must be settled before a new handoff.
A retired identity can verify historical lineage but grants no live access.
Invalidate mutable transfer reviews. Never issue a peer receipt for local
deletion. Report postcommit cache failures separately from the durable result.

Require real policy and PostgreSQL regressions for preview isolation, consent,
unchanged-count drift, replay, RLS, ownership, leases, checkpoints and handoff.
A two-installation production-entry scenario verifies portal selection and
review, credential continuity, SSO restrictions, rebuild consent, interruption
and recovery, and later privacy handling. Retain hosted CI and production-image
E2E gates. Follow the [manual evaluation policy](testing-principles.md#evaluation-and-release-evidence)
for separate quality measurements.

## Decision providers

Configured providers propose structured results. The service validates the
complete closed schema, identity, cardinality and allowed candidates. Reject
missing, duplicate, unknown or malformed answers. Regenerate the complete
response within bounds. Never splice answers or accept a partial semantic
result. Transport failure, refusal or exhausted retries remain explicit.

Use the [typed Decision port](../internal/modelprovider/decision.go) for
OpenAI Decisions, TypeSafe Jev, Google Gemini Decisions and Microsoft
Foundry Microsoft-Decision-1.1. Select one adapter at startup so credentials
and wire formats cannot drift between batches. Configure the Decision API key
explicitly for the selected direct or compatible gateway base. Only direct Foundry
HTTPS resource endpoints may use system-assigned managed identity instead.
Authenticate before admission without credential fallback or redirects.
Require the resolved Microsoft model independently of its deployment alias.
Each supports
typed predicates, choices and scores over supplied text. Validate each
provider's own envelope before applying common policy. Preserve a requested
model separately when a provider omits the resolved identity. Keep model identity, distributions,
vendor confidence, usage, settings revision, policy, input hash and routing
reason distinct. Confidence cannot replace a probability threshold. The
following rules apply when the corresponding task is enabled.

| Task | Server policy |
| --- | --- |
| [Intake security and duplicate reuse](../internal/remember/service/submission_decisions.go) | Keep deterministic screening. All hazard probabilities must be ≤ 0.01 to pass directly. Reuse one authorized match at ≥ 0.99 only if all alternatives are ≤ 0.01. All ≤ 0.01 means new Evidence. Route valid uncertainty to generation for the whole task. |
| Conflict selection | Require both position and support probabilities ≥ 0.99 for a typed selection. Preserve the policy reason. Never infer ownership from a score. |
| [Topic assignment and placement](../internal/topics/decision_policy.go) | Select each candidate at ≥ 0.80. An uncovered subject at ≥ 0.80 triggers generation for missing subjects. An empty selection can remain uncategorized. Place under the proposed parent at ≥ 0.80, otherwise leave the Topic standalone. |
| Consolidation and Evidence equivalence | Require ≥ 0.95 for either. Use the assignment setting for both, with independent eligibility and freshness checks. |
| [Recall reranking](../internal/recall/decisions.go) | Score only hydrated, authorized shortlists of up to 50 Evidence items per space. Preserve original order for ties. Optional failure preserves the original ranking with an explicit degradation. Cancellation still fails. |

Disabling Decisions preserves the generative path for assessment tasks.
Local public evaluation seed preparation has a narrow exception for
contextual AI security review. Keep the structural scan and require an
exact match to the read-only admission manifest for the bootstrap
credential, shared space and pinned request. Record the skip in provenance.
Restored instances use ordinary policy.

### Provider limits

Keep [Decision configuration](../internal/config/decision.go) independent
so changing another provider's credentials cannot silently change the Decision
key. In live evaluation, the explicitly configured Decision key may have the
same value as the embedding or generation key when authorized for both roles.
Freeze one effective settings and candidate snapshot per operation. Preserve
explicit task preferences across restarts and provider changes. Missing
preferences default on for a configured provider. A failed refresh marks the
last valid snapshot stale. Required work fails visibly without a valid one.
Cleared request or question limits inherit configuration. A saved override
incompatible with a new provider stays visible and blocks dispatch until fixed.

Size the full request on each attempt, including schema, instructions, context,
retry history and response headroom. Bound the request and shared state plus
each question. Keep groups intact, with at most 400 questions and 64 MiB per
wire request. TypeSafe limits are 64,000 input tokens per request and 32,000
per question, or 262,000 each with explicit long-context opt-in. Enforce
TypeSafe's 32 MiB body limit. Gemini Decision 1 and 2 share a 262,144-token
limit across input and all questions. For OpenAI and Gemini an omitted
question limit follows the effective request limit. Microsoft requires
both limits explicitly. Its 32,768-token ceiling applies to shared state
plus each question, independently of the aggregate request budget. A model's
advertised window alone cannot establish an endpoint's limit. Reject an
oversized group explicitly without truncating Evidence.

## Topic publication

For eligible shared Evidence, prepare a bounded hybrid candidate set using
current Topic vectors, indexed full-text matches and memberships needing
repair. Reuse Evidence embeddings. Lexical retrieval remains available during
Topic vector backfill. Publish foreground assignments with Remember.

Keep current Topics, direct memberships and equivalences in relational
tables scoped by team, shared space and generation. [Manager Save](../internal/topics/management.go)
needs no provider. Require a reason, operation key and per-record versions
for the bounded edit list. Commit edits, history, audit and replay together.
Stale versions or changed requests under the same key conflict. Legacy drafts
remain readable by their owners. Authorize matching historical replays and
reject new legacy commands. Manager edits do not impose permanent overrides.

Check relevant versions and fingerprints at publication. Lock Topic names
and rows before affected Evidence. An unrelated catalog change alone cannot
invalidate an assignment. Serialize hierarchy changes within scope, reject
cycles and check both endpoint versions. Use a current settled placement,
including an explicit standalone decision, or the declared parent when no
such placement applies. Keep historical declarations and outcomes.

### Maintenance

Pausing stops background admission while foreground assignment and reads
continue. Disabling defers assignment and keeps ordinary Evidence searchable.
Drain dispatched work in either case. Freeze operator limits at the next
window. The per-team default is one, with limits of 1–8 bounded by global
capacity. Rotate fairly and exclude overlapping live work.

Reserve the exclusive global state lock for admission, pause, resume and
window transitions. Run heavy discovery first in read-only transactions.
Use a shared lock for per-call admission, reconcile only the attempt row
and coordinate finalization and recovery on batch and team rows in a fixed
lock order. Fence publication by lease, generation, source and model
revisions so expired work cannot win a race.

Account for every attempt and retry. Unknown usage stays unknown. Per-call
context limits protect correctness. Cumulative token spending and historical
allowances never gate future work. Preserve accounting, maintenance runs and
replay receipts. Events in the local [audit log](#audit-retention) expire
under the same policy as other administrative actions.

Interleave assignment, vector backfill, consolidation, placement and
equivalence. Validate a complete batch before independent per-Evidence
maintenance commits. A new Topic does not requeue earlier assignments.
Material edits and retirement requeue direct members. Preserve transitive
source invalidation. Alias-only enrichment keeps current assignment
fingerprints and placement.

For consolidation prefer a manager-authored Topic, then earliest publication,
then lowest ID. Move eligible memberships atomically and check hierarchy
limits. Advance rejected pairs for their current revisions. Placement requires
manager authorship or at least two active Evidence members. Track equivalence
separately. Distinguish retry of failures from explicit bounded reassessment
of eligible uncategorized Evidence. See [Topic verification](../internal/topics/postgres/README.md).

## Audit retention

Keep audit history append-only for callers. Only scheduled system retention
may delete expired local events, including maintenance commands and erasure
events. An independent finite policy limits the lifetime of operational
identifiers and payloads without deleting accounting, Evidence, erasure
proof, transfer archives or replay receipts. Team deletion alone does not
remove audit events. When retention expires a team deletion event, the same
transaction records the expiry time, sealed count and integrity digest on
the protected team receipt. Startup rejects an unexplained missing event.

Use the saved installation-wide window, default 30 elapsed days and range
1–365. Recheck it under lock for every short batch. A missing setting uses
the default. A corrupt or unreadable setting stops deletion. Respect holds
on all affected copies, transfer fences and active erasure. A queued
erasure alone cannot extend retention indefinitely. Revisit protected
rows after release. Only committed deletion changes visibility. A resumed
export returns surviving events and cannot detect an expired gap.

## Operator diagnostics

Preserve trusted team, profile, request and operation correlation. Protect
configured operational secrets, authentication material and serialized
forms before logging. After schema and security admission, bounded operator
diagnostics can retain exact input and provider exchanges. The [capture
limit](../internal/modelprovider/diagnostics.go) is 16 MiB per provider body.
Record omissions and capture failures. Detailed chunks may appear only on
the protected console, independently of telemetry.

Keep initial security rejections content-free. The narrow private IP-ban
exception allows one protected failed-authentication request with at most
16 KiB of headers and 64 KiB of text body. Keep these out of public errors,
audit projections and exports. Preserve the [exposure rules](../AGENTS.md#security-and-isolation)
for each audience.

## Offline upgrades

Classify keys before cleaning up private data. Proven manager-issued jobs
retain their stored credential and API membership limits immediately, even
when the issuer's SSO cache has expired. Personal and ambiguous SSO keys
lose shared write and administrative rights. Existing keys start with no
employee read permission. Preserve revocation, expiry, transfer denials
and released-source custody. No provider lookup is part of job migration.

The [private access upgrade](../migrations/postgres/README.md#private-access-upgrade)
records the stopped-writer inventory, processes each verified deleted team
in its own transaction under the installer lock and admits service only
after completion. An old soft deletion has a migration receipt. An existing
Control receipt keeps its origin, digest and expiry proof.

Keep deployed migration versions, paths and bytes immutable. The 174 SQL
files through v2.9.9 are preserved in the [pinned release archive](https://github.com/markhuangai/dense-mem/tree/baeca4fab64388f9bd390ac4114de32bc4f68f51/migrations/postgres).
This one-time exception to keeping deployed files in the current tree removes
obsolete conversions from v3 while retaining a reproducible upgrade history.
Verify the pinned commit and the complete inventory before using temporary
copies for regression tests. Preserve all later migrations in place and
continue checking both individual and cumulative changes.

For v3, v2.9.9 is the last stable v2 checkpoint. Verify the live catalog,
complete Goose history and completion receipts. A pre-change release candidate with the same database state also
qualifies. Keep the historical installer available by source revision and
image digest for earlier databases. Convert legacy Neo4j through v2.1.2.
Databases below v2.8.0 must pass through released v2.8.0 before v2.9.9.
This staged route keeps historical executors and recovery procedures available
while letting a new installation avoid the entire conversion history.

Stop writers and DDL, verify quiescence and test the backup before proceeding.
Check admission before any writes and again under the migration lock. Fence
the transition and verify mutable state under those locks. Install directly
on a verified empty database or admit the checkpoint in place. Publish the
origin-specific authority marker and common v3 entry atomically. Record only
work actually performed. Preserve every prior Goose row and require upgraded
installations to retain their v2 lineage. Reject unknown or incomplete states.
Resume only a verified committed prefix. Keep separately approved control
retirement outside the ordinary sequence.

Verify historical conversion receipts through the v3 integrity migration.
Preserve the complete Goose journal and prior lineage. After the migration,
the installer continues to validate the journal and installed schema. Ordinary
startup, authority checks, writes and erasure use v3 integrity records and
current data without reading historical conversion progress. Retain historical
checks for audit, recovery and explicit maintenance. Refuse service if
required v3 proof is missing or inconsistent.

Search documents are derived. A missing search entry does not block team
deletion or count as a purge. Verify the original Evidence, ownership and
audit history independently. Remove every targeted search entry still present.

Both origins install the same assessment placement trigger at v3 entry.
A legacy assessment can be sealed separately from its parent ingest. Only
a fenced destination transfer may preserve that placement on insert. Other
inserts inherit the ingest's space and generation. Verify the original
trigger at the v2 checkpoint and the corrected trigger on v3. Refuse
inconsistent placements without rewriting history.

Historical copies use bounded transactions and durable checkpoints. Verify
the committed prefix and reconcile identities, counts and fingerprints
before lifting the fence. Preserve original Evidence, receipts, historical
mappings, [erasure obligations](domain-model.md#lifecycle-and-privacy) and proof of historical holds.
The offline deletion migration automatically retires private legal holds,
including imported holds. It removes their enforcement and diagnostic
exemptions without purging data. Queued erasures and expired data can be
processed as soon as workers restart. Transfer copy holds remain effective.
Refuse incompatible writers or an incomplete cutover.

Before reopening writes, recovery can use the verified backup. After writes
resume, repair forward. A restore at that point could erase newer decisions.
