---
title: "Request Lifecycle And Security"
permalink: "/Request-Lifecycle-And-Security/"
legacy_source: "Request-Lifecycle-And-Security.md"
workflows: ["access","session"]
---

# Request Lifecycle And Security

Authentication fixes an immutable team, identity, membership, permanent owner alias, role, grants, allowed spaces, optional credential, and correlation context. Later layers can restrict this authority; user text, headers, tool arguments, and provider output cannot replace it.

## Network Surfaces

| Surface | Authentication and exposure |
| --- | --- |
| MCP on the main listener | API-key or configured OAuth bearer; intentional public HTTPS. |
| User portal | Direct API-key bearer, optional API-key portal session, or configured SSO browser session. |
| Control listener | Separate control token/administrative SSO; private or dedicated administrative ingress. |
| Team transfer on the main listener | Pinned peer proof for a locally authorized transfer, with recipient encryption and phase-specific authority. Requires a deployment containing the feature. |
| Metrics | Private authenticated scrape endpoint. |
| Health/readiness | Bounded probes under deployment ingress policy. |

Port numbers and public origins belong to [Configuration]({{ '/Configuration/' | relative_url }}); ingress procedures belong to [Public HTTPS And Redis]({{ '/Public-HTTPS-And-Redis/' | relative_url }}).

## Protected Request Boundary

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart TB
  Request["Request with bounded correlation context"] --> Authentication["Authenticate credential or session"]
  Authentication --> Actor["Fix immutable actor and allowed spaces"]
  Actor --> Gates["Applicable role, scope, feature,<br/>CSRF and rate/concurrency gates"]
  Gates --> Bind["Strict transport binding and validation"]
  Bind --> App["Application policy and destination authorization"]
  App --> DB["Explicit PostgreSQL transaction<br/>Transaction-local RLS context"]
  DB --> Response["Bounded result/error and audit"]
```

This is a responsibility map; individual middleware ordering varies by registered route. Transports bind/translate, application owners decide policy, and storage/provider adapters implement ports. Required errors remain visible.

## API-Key Authentication

```mermaid
%%{init: {"sequence": {"rightAngles": true}}}%%
sequenceDiagram
  participant C as Client
  participant A as Access boundary
  participant PG as PostgreSQL
  C->>A: Authorization Bearer API key
  A->>PG: Find credential by bounded lookup prefix
  PG-->>A: Hash, identity, membership, grants and state
  A->>A: Verify hash, expiry, revocation and entitlement
  A->>A: Build immutable actor and remove raw bearer
  A-->>C: Authorized result or non-enumerating failure
```

The database retains a strong password hash and bounded display/lookup metadata. Creation and rotation return raw key material once. Raw authentication material never enters provider requests, audit projections, or operational logs. See [Portals And API Keys]({{ '/Portals-And-API-Keys/#credentials-and-api-keys' | relative_url }}) for administration.

## OAuth Bearer Authentication For MCP

One OAuth authority serves MCP at a time: a customer IdP or the [built-in authorization server](#built-in-authorization-server). [Configuration]({{ '/Configuration/#mcp-oauth-authority' | relative_url }}) owns the precedence. This diagram shows customer-IdP tokens.

```mermaid
%%{init: {"sequence": {"rightAngles": true}}}%%
sequenceDiagram
  participant C as MCP client
  participant DM as Dense-Mem
  participant IdP as Customer IdP
  participant PG as PostgreSQL
  C->>DM: Read RFC 9728 protected-resource metadata
  DM-->>C: Configured resource, issuer and external scopes
  C->>IdP: Obtain access token
  C->>DM: Bearer JWT on /mcp
  DM->>IdP: Discovery/JWKS when refresh is needed
  DM->>DM: Validate algorithm, signature, issuer, audience and claims
  DM->>PG: Resolve active identity and entitled membership
  DM->>DM: Intersect mapped token scopes and membership grants
  DM-->>C: Result under immutable team context
```

Tokens require an allowlisted asymmetric algorithm, matching public key, exact issuer/audience, subject, expiry, configured identity claim, active identity, and active membership. MCP tokens cannot auto-provision membership. Dense-Mem does not acquire, refresh, issue, or persist these access tokens.

At `/mcp` or a named connection, Dense-Mem selects the single eligible membership or checks the issuer’s signed team claim against current membership. A multi-team employee without the claim receives HTTP 400 `team_required`. Obtain a fresh token from the issuer with an entitled Dense-Mem team UUID. A direct API key already identifies its team.

RFC 9728 metadata and the `401` challenge's `resource_metadata` link require the configured `PUBLIC_BASE_URL`. The configured address determines the advertised origin and path. Disabled providers are not advertised. Endpoint paths are in [Technical Reference]({{ '/Technical-Reference/#http-surface' | relative_url }}).

### Built-In Authorization Server

Release v2.9.2 introduces this mode; see [implementation status]({{ '/Documentation-Maintenance/#implementation-status' | relative_url }}). Dense-Mem acts as the OAuth 2.1 authorization server for MCP clients. A browser sign-in replaces a static key in the client configuration. [Architecture]({{ '/Architecture/#built-in-mcp-oauth' | relative_url }}) links the governing decision.

```mermaid
%%{init: {"sequence": {"rightAngles": true}}}%%
sequenceDiagram
  participant C as MCP client
  actor B as Browser
  participant DM as Dense-Mem
  participant PG as PostgreSQL
  C->>DM: MCP request without a token
  DM-->>C: 401 with resource_metadata link
  C->>DM: Read resource and authorization-server metadata
  C->>DM: Register or present client metadata document
  C->>B: Open authorization request with PKCE S256 and resource
  B->>DM: Consent with a team API key or SSO team choice
  DM->>PG: Store single-use code bound to client, resource and team
  DM-->>C: Redirect with code, state and issuer
  C->>DM: Exchange code and verifier
  DM->>PG: Create grant with hashed access and refresh tokens
  C->>DM: MCP request with access token
  DM->>PG: Check token resource, team and live credential or membership
  DM-->>C: Result under immutable team context
```

| Rule | Behavior |
| --- | --- |
| Resource binding | Each grant binds one canonical resource (`<base>/mcp` or `<base>/mcp/c/<alias>`) and one team. The token resource must equal the request resource. Separate approvals can bind different teams at the same URL. |
| Team API key consent | The browser submits the key for stateless verification; nothing is stored in the browser or client. The grant acts as that credential, with its team, role, scopes, rate limit, and private space. The grant records a fingerprint of the key hash. |
| SSO consent | The signed-in identity picks one entitled team. The grant acts as that SSO membership and uses its private space. Consent does not change the portal's selected team. |
| Tokens | Opaque access tokens (`dmoa_`, one hour) and refresh tokens (`dmor_`, thirty days, rotated on each refresh). PostgreSQL stores only SHA-256 hashes under system-only forced RLS. When an SSO provider has no background group refresh, so only a new login can renew the user's entitlement, an SSO grant's tokens expire no later than that entitlement; refresh then fails with `invalid_grant` and the client signs in again. |
| Browser binding | Each pending authorization sets its own HttpOnly `dense_mem_oauth_browser` cookie scoped to that request's consent path, so several connections can be authorized in one browser at the same time. Consent calls also require the per-request CSRF token. |
| Live revalidation | Every MCP request and refresh rechecks the key's status, expiry, and fingerprint, or the SSO identity, membership, provider, and entitlement. Effective scopes are the intersection of grant scopes and current grants. |
| Replay | Reusing an authorization code or a rotated refresh token revokes the whole grant with its tokens and records a security audit event. |
| Lifecycle | Key revocation, rotation, retirement, or expiry, team deletion, and SSO provider disablement deny affected grants on the next call. Revocation by the user, operator, or client takes effect on the next request. |
| Surface | Built-in tokens authenticate only MCP routes. `/ui/api/*` and control routes reject them, and a refresh token is never accepted as a bearer. An expired access token returns `401` without counting toward IP bans. |

Dense-Mem does not issue signed JWTs and never stores customer-IdP refresh tokens. Client setup is in [MCP Clients]({{ '/MCP-Clients/#browser-sign-in' | relative_url }}).

## Browser Session And CSRF

| Authentication | Boundary |
| --- | --- |
| Direct API key | Bearer authentication on the first-party user interface. |
| API-key portal session | Explicit opt-in exchange; opaque session references a stable credential ID. |
| Browser SSO | Separate OIDC authorization-code/PKCE session tied to the selected membership. |
| MCP | Accepts bearer credentials only; neither browser cookie authenticates MCP. |

Portal and SSO cookies use secure/HttpOnly/SameSite policy and a readable double-submit CSRF cookie. Cookie-authenticated mutations require `X-Dense-Mem-CSRF`. API-key portal sessions have an absolute seven-day lifetime and reload current credential authorization on each request. Rotation preserves the stable ID; revocation, expiry, and entitlement loss still invalidate access.

An invalid presented cookie does not silently become authenticated by another source. Portal/SSO exchanges clear the alternative browser session as implemented. Session persistence and CSRF tokens use fingerprints; the raw API key is not stored as the cookie value.

[Portals And API Keys]({{ '/Portals-And-API-Keys/#sign-in-and-connect' | relative_url }}) owns login procedures; [User Portal SSO]({{ '/User-Portal-SSO/' | relative_url }}) owns IdP setup and entitlement mapping.

## Memory Space Authorization

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart TB
  Actor["Authenticated actor"] --> Shared["Team-shared visibility"]
  Actor --> Private["Own membership/credential private space"]
  Target{"Remember target_space"} -->|"private"| Own["Resolve own private ID and generation"]
  Target -->|"team_shared"| Write["Require current shared write permission"]
  Own --> Fence["Recheck authority at commit"]
  Write --> Owner["Require ownership for lifecycle targets"]
  Owner --> Fence
```

| Operation | Authority |
| --- | --- |
| Read/recall | Authenticated team and allowed spaces, then target authorization. |
| Remember privately / ingest session | Own active private space; team-read-only callers retain private write access. |
| Remember shared | Explicit shared target and current write permission. |
| Supersede/retract | Target ownership as well as destination permission. |
| Trace | Read authorization for the Evidence target and exposed provenance. |
| Topic assignment | Eligible shared sources in the current space generation. |

Every API credential has its own private space through its API-client membership. SSO, customer-IdP OAuth, and built-in SSO grants use the user's selected team membership private space; a built-in team-API-key grant uses that credential's private space. Credentials issued by one SSO user remain isolated from each other and from that user's membership-private space. A manager cannot read another user's private memory merely by being a manager.

Payloads cannot provide actual team/owner/space IDs as authorization. A denied shared write is never redirected. Destination participates in replay identity. Scopes and feature visibility are rechecked for both `tools/list` and `tools/call`.

## Row And Search Isolation

Normal storage work uses explicit transactions with transaction-local team/profile RLS context. System and migration modes are separate audited entrypoints, not request-selectable options.

Scope full-text, vector, source, and topic-membership reads before IDs leave the adapter. Reauthorize during hydration and mutation. Use bound SQL values. Redis key namespacing prevents collisions; it is not an authorization boundary. See [PostgreSQL Cluster-Safe Schema]({{ '/PostgreSQL-Cluster-Safe-Schema/' | relative_url }}).

## Write-Time Security

Strict input validation and the initial deterministic scan precede provider work. Remember blocks structural hazards in Evidence and sends ambiguous text, such as quoted instructions, inert comments, and technical identifiers, to contextual review. The scan still checks provenance. Session intake retains its pre-staging scan.

Initial security rejection retains only bounded rule, span, and correlation metadata. Contextual review evaluates the original Evidence in full, and the server validates every result before using partitions. The initial rejection remains final, and durable memory decisions stay with the server.

[Memory Write Pipeline]({{ '/Write-Pipeline/' | relative_url }}) owns subsequent orchestration; [Technical Reference]({{ '/Technical-Reference/#errors-and-client-actions' | relative_url }}) owns public error fields and client actions.

## Diagnostics, Providers, And Audit

| Surface | Exposure contract |
| --- | --- |
| Provider request | Authorized bounded task data; no raw operational credentials, request headers, or arbitrary tool access. |
| Admitted operator diagnostics | Exact admitted fields/text can remain in bounded protected captures for diagnosis. Configured operational secrets and supported serialized authentication forms are protected. |
| Initial security rejection | No request-content capture. |
| Public errors and audit | Separate bounded projections; no cross-team existence disclosure. |

A field name or secret-like phrase alone does not cause masking. Registered operational credentials and authentication material must remain protected. Diagnostic capture availability, delivery observations, and retention are defined in [Telemetry]({{ '/Telemetry/#operation-logs-and-protected-captures' | relative_url }}).

Long-lived streams honor cancellation and configured lifetime/concurrency bounds, releasing slots on every disconnect or error. Multiple instances require distributed coordination; they cannot silently fall back to independent counters.

## Progress Notification Boundary

See [implementation status]({{ '/Documentation-Maintenance/#implementation-status' | relative_url }}) and the [protocol contract]({{ '/Technical-Reference/#optional-progress' | relative_url }}).

| Boundary | Rule |
| --- | --- |
| Request and actor | Route progress only to the originating authenticated call/session. Equal tokens from different clients never merge routing or authority. |
| Correlation token | Client metadata correlates messages; it cannot choose team, profile, destination, ownership, or another request. Treat it as untrusted caller metadata when producing diagnostics. |
| Public payload | Server-authored bounded stage and wait messages; no Evidence text, provider output/reasoning, operational credentials, or private-context details. Operator captures remain a separate exposure contract. |
| Delivery | Bound each optional write to 100 ms and the earlier phase/request deadline, outside semantic transactions. Unsupported write deadlines or delivery failure disable subsequent updates. Preserve required outcomes and existing disconnect/cancellation rules. |
| Lifetime | Stop notifications before the final response; preserve phase/operation deadlines and release stream resources on every exit. |

A progress update does not extend a request deadline or prove a commit.

| Negotiated MCP protocol | Disconnect behavior |
| --- | --- |
| `2025-11-25` | Closing the client connection can leave server processing running. |
| `2026-07-28` | The transport propagates request cancellation. |

A disconnect can lose receipt delivery after a commit under either protocol. Follow [unchanged-request recovery]({{ '/Write-Pipeline/#replay-and-recovery' | relative_url }}).

Envelope-token decoding preserves large integer values exactly. The token stays outside the tool arguments and canonical request hash. Eligibility logs omit its value before admission; stage-delivery diagnostics use the existing credential protector.

## Team Transfer Authority

The operator authenticates independently on each private Control Portal. Transfer decisions require a current cookie session and CSRF protection. The dedicated peer route accepts only the registered peer's bounded signed messages. Each approval binds its purpose, source and destination, selected team and current scope. Preview authority permits summaries only. A current, explicitly confirmed review is required before job creation, and A separately approves the pause and final handoff.

Local session references, control-token verification tags and private signing keys stay on their host. Transfer payloads, encrypted credential verifiers, proofs and pairing requests stay outside operator logs and public diagnostic exports. Server checkpoints and authenticated receipts govern resume and handoff. Browser progress cannot change authority.

Retained source, staging and supporting copies remain subject to the original writer's privacy lineage. [Transfer recovery and privacy]({{ '/Operations-Runbook/#privacy-after-transfer' | relative_url }}) describes the operator dependency on both installations.

## Private Erasure Boundary

Erasure seals the authorized private target, advances/fences its generation, checks applicable holds, and purges the catalog-complete scope. Old receipts and unfinished jobs cannot recreate erased content. Unaffected spaces remain separate. [Portals And API Keys]({{ '/Portals-And-API-Keys/#private-memory-erasure' | relative_url }}) owns the request/status workflow; [Operations Runbook]({{ '/Operations-Runbook/#private-memory-erasure' | relative_url }}) owns operator recovery.

## Historical provider use

On heading-capable builds, Memory housekeeping automatically sends eligible older multi-part originals, including private notes, to the configured Remember model for a subject check. Even a document with a first-line title needs this check. The service records a title, generated subject or skip and reuses valid decisions during repair. Retries can incur additional charges. Session excerpts keep their own intake path.

Heading links follow the original space and erasure rules. An ordinary transfer rebuild approval does not authorize sending the full original to another model. Check destination compatibility and consent before expecting contextual search there.
