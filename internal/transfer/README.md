# Team transfer backend

Before crossing the Recall retirement boundary, follow [transfer and backup clearance](../../migrations/postgres/README.md#recall-feedback-clearance). Refresh previews on matching versions. Historical copy IDs and privacy receipts keep their original inventory context.

`Service` owns control decisions and the authenticated peer protocol for one
complete team move. `postgres` owns transactional grants, expiring preview
metadata, frozen mappings, immutable encrypted fragments, worker leases,
receipts and copy lineage. `client` applies the shared public-address guard,
TLS validation and bounded HTTP policy. The public MCP registry does not change.

The server registers the peer route only with Control Portal enabled. Browsers
exchange a public pairing request and bounded summaries. Payloads, signing keys,
credential verifiers and private operator references stay server-side.

```mermaid
flowchart LR
    P[Preview] -->|B confirms current scope| W[Wait for A]
    W -->|A approves pause| S[Seal snapshot]
    S --> D[Pull verified parts]
    D --> V[Validate staging]
    V -->|Rebuild needed| R[Approve provider use]
    R --> V
    V --> H[Wait for A handoff]
    H -->|Durable source release| A[Activate on B]
    A --> C[Retain source and copy obligations]
```

Preview writes only pairing, nonce, expiring comparison and review metadata,
plus scrubbed audit. A retry can resume comparison from a saved section cursor.
Inventory and comparison requests carry the destination schema in the signed
message. The source rejects a missing or mismatched schema before reading
the selection. The destination checks the returned inventory before using
section numbers. After an upgrade, refresh the preview on compatible hosts.
It creates no job, reservation, snapshot, staging or provider work. Confirmation
consumes the exact operator-bound review once, reserves capacity and freezes
identity, directory and embedding mappings for that job and review. A later
preview cannot replace those mappings.

Source pause takes the privacy team lock, drains writers and revalidates the
reviewed inventory. Each persisted fragment encrypts at most 64 KiB separately;
a wire part contains at most 256 KiB of plaintext and authenticated row spans.
The adapter checkpoints source materialization, verified download, validation
and approved rebuild progress. Only complete, authenticated parts advance the
verified prefix. Worker generations reject stale writers and recover lost
responses through durable receipts.

A repeated source confirmation takes the job advisory lock, then the existing
job row, then the pairing. A checkpoint release can need the pairing for a
foreign-key check while it holds the job. If release fails, the last snapshot
batch is already durable. Check the lease generation and claimed progress in
`transfer_worker_step` and wait for a newer claim after expiry. A scheduled
retry alone does not prove the lease was released.

Transient PostgreSQL availability, lock, deadlock and serialization failures use the same
bounded retry and explicit resume path, including after source release. Peer
calls checkpoint intermediate progress before quota waits, so even one request
per window can advance after a restart without repeating the first call.
Interrupted source snapshots resume on A only while their paused fence remains
valid. A changed destination search contract can require the first rebuild
review after release; refreshing it never grants provider consent. An approved
post-release rebuild verifies A's saved release and uses B's retained staging.

The existing access adapter decides identity and directory compatibility.
Source-denied memberships retain their literal state and an additional denial
flag, including when a matching B identity is active. New providers and their
imported mappings remain disabled. Directory connectors stay local; imported
teams become manually managed. A mapping that would replace an existing B
directory binding is blocked. Authentication, sessions and OAuth consent
stay local. A user with multiple memberships chooses a team at consent.

Finish transfers on matching versions before upgrading either peer. Before
release, you can instead abort at the source, explicitly reopen and reconcile.
After release, complete activation at the destination. Repeat stale previews.
The installer leaves fences, staging and signed receipts in place.

Knowledge and Topics own search document planning and publication. Compatible
vectors make no transfer embedding calls. A rebuild requires its separate
versioned consent, including the private subset and a USD estimate from B's
configured model-specific embedding rate or fallback rate. The existing
`cl100k_base` token counter supplies a labelled estimate. Missing rates remain
explicitly unpriced; settings and tokenization errors block the review.
A started batch with an unknown outcome cannot run again automatically.
Changing the destination contract regenerates the full owner plan and retains
prior derived documents and vectors as separately governed supporting copies.
Different vectors can change retrieval scores and ranking. Declining starts no
provider calls. Cancellation cannot recall disclosed text or reverse charges
already incurred. Existing accepted vectors remain usable after a credential-only rotation;
future provider requests require fresh approval for the changed deployment.
An approved transfer rebuild can replace a matching current vector within the
publication transaction; ordinary reconciliation still preserves current vectors.

Preparation tests actual canonical constraints within a savepoint and rolls
back those rows. Publication holds the destination fence and mapped foreign
keys, rather than table-wide locks. Canonical writers participate in a short
reservation lock at confirmation; unrelated team writers continue during
publication. Relevant access or directory changes invalidate staging. Source
release and destination activation remain separate atomic decisions. Once B
has prepared, cancellation belongs on A before release; B retains custody and
continues recovering A's decision. A signed
abort caused by security or privacy invalidation keeps A paused until its
operator explicitly reopens it. Release never reopens A automatically.
Both source abort paths validate their proof against the locked job. Snapshot
completion during signing causes one fresh read and retry before cancellation
can reopen A. Destination SSO login timestamps and profile labels leave staging
valid; substantive permission and identity changes still invalidate it.

Local actions append bounded audit metadata in the same state transaction.
Source audit events become a distinct, paginated historical view on B; payloads
and authentication material are excluded. Unsupported non-UUID historical
entity references are explicitly omitted. Copy governance and erasure are owned
by `internal/privacy`, through the transfer privacy port and its separate
managed worker. Peer copy inventories use pages of at most 256 opaque IDs. Both
hosts approve the same lineage; B records the disposal decision and each host
returns a signed result receipt. Canonical erasure receives a one-use grant for
the ordinary operation's next worker fence. Finalization stays pending until
both receipts prove all governed copies disposed. An offline peer does not
count as disposal.

Privacy reconciliation exchanges current state and an optional copy page in one
peer request. Persisted inventory fingerprints and page cursors survive quota
waits and restarts; drift invalidates approvals before further disposal.
Discovery and claimed privacy work share a PostgreSQL queue per source
installation. Due times retain their ordering across quota waits, while fenced
leases preserve peer availability across workers and restarts. Staging
capacity counts every job's reservation and retained ciphertext, including teams
authorized through the same pairing, while excluding only the current job when
rechecking its reservation.

The ordered transfer migration adds forced-RLS state tables, the membership
access-denial column and write guards. PostgreSQL's constant default avoids a
membership heap rewrite. Trigger DDL takes relation locks with a five-second
lock timeout. Rollback refuses to discard grants, decisions or copy lineage;
use the offline upgrade and backup procedure in ADR 0021.

Verification lives in `policy_test.go`, `crypto_test.go`, `client/client_test.go`,
`privacy_test.go`, `postgres/transfer_integration_test.go` and
`postgres/privacy_integration_test.go`. Registered PostgreSQL cases use
independent PostgreSQL 18/pgvector databases and a non-superuser application
role. The `team_transfer` E2E scenario owns real portal and HTTPS verification.
Run the checks assigned by the approved delivery plan only after a conformant
independent whole-plan audit. Authored tests alone do not establish readiness.

## Heading data

The transfer inventory includes Remember heading decisions and contextual
vectors. Remap compatible contracts and generations at publication. A historical
review can disclose a complete original to the configured model. Consent for
ordinary embedding repair does not authorize that disclosure. Keep imported
items on their ordinary path when contextual work lacks authorization. A worker
reservation is local to its PostgreSQL session and cannot move with a snapshot.

New Remember writes mark local intake on the heading decision. Transfer omits this
marker and the local housekeeping check time. The destination ignores both
on import. A routine recheck leaves transfer approval valid, while changes to
decisions or vectors still require review. For an already transferred
team, earlier originals without this proof remain excluded from automatic
heading work. Source and destination timestamps cannot establish consent.

## Local team deletion

The [ownership rule](../../adr/domain-model.md#local-team-deletion) applies on
one installation. Keep the former legal-hold section empty to preserve wire
positions. Refuse incoming records in that section. Deletion receipts belong
only to the local host. Keep signed handoff history. Check each affected
local copy and space before disposal, including staging and rebuild data.
Overlapping holds and frozen decisions block deletion. Invalidate affected
mutable reviews. Employee spaces and mixed archives are in scope, including
their local copy holds. Preserve peer custody and original audit proof.

The credential class and both ordinary and delegated membership bindings
travel with the signed records. The receiving host resolves employee access
against its local provider. A released source remains fenced. Settle any
outstanding local retirement before a new handoff.
