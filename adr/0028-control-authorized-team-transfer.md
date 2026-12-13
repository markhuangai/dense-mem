# ADR 0028 — Control-authorized team transfer

- Status — Accepted
- Date — 2026-12-13
- Maintainer approval — Direct approval of implementation plan revision 4, SHA-256 `9d2bf3414e92855d2d83fffb55aa2128f3f2d526d1c55d0f37cee3ad5d8ce569`
- Supersedes — ADRs 0025 and 0027 only for this operator-authorized transfer between installations
- Refines — ADRs 0011, 0017, 0019, 0021, 0023, 0024 and 0026

## Decision

Move one complete team into a separate team on another installation through independently authenticated Control Portals. Host B pulls from a dedicated, authenticated transfer route on A's regular HTTPS service. Keep both control listeners private. Browsers carry a public pairing request, approvals and bounded summaries. Transfer payloads and credential verifiers travel directly between servers with recipient encryption and authenticated messages.

A authorizes a limited set of teams for preview. B requires an explicit selection, a current compatibility review, acknowledgement of warnings and confirmation of the complete scope before recording a job. Preview cannot pause a team, reserve a destination, stage or download business data, or invoke a model provider. Bind confirmation to its operator, both peers, selected team, inventory, mappings, effective settings, compatibility results and expiry. Revalidate on confirmation and after the separately approved source pause. Changed terms require renewed review. Consume an approval once and return the original job for a matching retry.

Preserve canonical Evidence and exact provenance, lifecycle, history, private ownership, users, memberships, eligible API credentials, team settings and privacy obligations. Reject identifier and credential lookup collisions. Match people by verified provider and subject, with consistent external identity. Reuse only compatible providers. Add new provider configuration disabled and without secret bindings or administrative grants. Sessions, OAuth grants, upstream secrets, deployment policy and host authority remain local. Require separate informed consent before sending memory to B's embedding provider to rebuild search.

PostgreSQL owns grants, immutable snapshots, staging, checkpoints, worker leases, reservations and receipts. Pause and drain all selected-team writers. Save each complete verified part with its checkpoint atomically. Retry bounded transient transport failures and resume from verified progress. Retry and resume cannot grant missing approval. Keep prepared data until A's durable decision is recovered.

A records a single signed release and fences source access before B can activate. B publishes once after validating that release. Recover lost responses from durable receipts. Before release, A may cancel and reopen only after recording its abort. After release, recover forward on B. A retains the source inactive without automatic deletion.

Track retained, staged and supporting copies under ADR 0011. Revocation, hold and erasure changes invalidate an unreleased snapshot. Later privacy operations need separate authority for the affected lineage on both hosts. Keep erasure pending while any recoverable copy is unaccounted for. An offline peer cannot be treated as successful disposal.

The public MCP contract and the retirement of memory packs remain unchanged. This decision authorizes implementation. Deployment and actual data movement need their own operational authorization.

## Risk

- A stale review could restore revoked access. Bind approval to actual record fingerprints and repeat checks after writer drain and before activation.
- A lost release response could leave both hosts serving the team. Fence A before issuing release, make activation idempotent and prohibit automatic reopening after release.
- A forged peer or rebound hostname could disclose private data. Confirm pinned identities in both portals and enforce TLS and public-address checks on every connection.
- Retained source or staging could defeat erasure. Record copy lineage and require coordinated, durable hold and disposal decisions.

## Verification

Require real policy and PostgreSQL regressions for preview isolation, consent, unchanged-count drift, replay, RLS, ownership, leases, checkpoints and handoff. A two-installation production-entry scenario verifies portal selection and review, credential continuity, SSO restrictions, rebuild consent, interruption and recovery, and later privacy handling. Retain the approved hosted CI, production-image and live evaluation gates.
