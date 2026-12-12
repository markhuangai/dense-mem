# ADR 0024: Built-in MCP OAuth Authorization Server

- Status: Accepted
- Date: 2026-11-29
- Supersedes: the 2026-08-14 project direction that customer identity providers own every MCP OAuth login and refresh and that Dense-Mem never stores OAuth refresh tokens, for built-in mode only
- Refines: ADR 0002, ADR 0003, ADR 0004, ADR 0011, ADR 0019
- Maintainer approval: the directly approved implementation plan `dense-mem-builtin-mcp-oauth-20261129` revision 2
- Amended 2026-12-11 by direct maintainer approval of “One public base URL and one team per MCP connection”. This supersedes this ADR’s original separate SSO/MCP settings and team-scoped resource.

## Decision

Dense-Mem provides a built-in OAuth 2.1 authorization server for MCP Streamable
HTTP clients so that a browser sign-in can replace a static `Authorization`
header in client configuration. The server supports RFC 9728 protected-resource
metadata, RFC 8414 authorization-server metadata, authorization code with
RFC 7636 `S256` PKCE, RFC 8707 resource indicators, RFC 9207 issuer
identification, RFC 8252 loopback redirects, Client ID Metadata Documents,
RFC 7591 dynamic registration of public clients, and RFC 7009 revocation.

One resolver owns discovery authority:

| Condition | Authority | Discovery and `/oauth/*` |
|---|---|---|
| Provider list or configuration cannot be read | unavailable | `503` |
| An enabled external SSO provider enables `protected_resource` | external | external issuers; built-in endpoints `404` |
| An enabled `protected_resource` provider is invalid, including a blank issuer | unavailable | `503`; never built-in |
| `PUBLIC_BASE_URL` is non-empty and invalid | unavailable | `503` |
| `PUBLIC_BASE_URL` is empty and no external provider applies | dormant | `404` |
| `PUBLIC_BASE_URL` is valid and no external provider applies | built-in | active |

External protected-resource mode keeps its existing behavior. Built-in mode
never falls back from a broken external configuration.

The shared runtime setting `PUBLIC_BASE_URL` supplies both the public MCP
resource base and the employee OIDC callback at `<base>/ui/api/sso/callback`.
The MCP client registers its own redirect URI. Control and SCIM retain their
dedicated ingress settings.

`<base>/mcp` is the standard MCP resource. A host that needs distinct URLs for
several connections can use `<base>/mcp/c/<alias>`, where an alias matches
`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`. The alias conveys no permissions. Each
approval binds one grant to its exact resource, one team and one principal.
Separate approvals for the same client, redirect URI and resource can select
different teams. Each request checks the grant’s audience and live access.
Direct API-key clients can still send their credential in the bearer header.

Consent happens in the browser through one of two sources:

- **Team API key.** The user submits a `team_key` that is verified statelessly
  with the bounded credential verifier and SSO entitlement validation. The
  grant acts for that credential: it inherits the credential's team, role,
  scopes, rate limit, and the credential's own private space under ADR 0011.
  The code and grant record `sha256(key_hash)` so key rotation invalidates them.
- **SSO.** The signed-in SSO identity picks one entitled team. The grant acts
  for that SSO team membership and uses its private space under ADR 0011.
  Consent never changes the portal session's selected team.

For an external OAuth authority, its signed team claim selects one eligible
membership. Without a team claim the caller must have exactly one eligible
membership. Team IDs supplied in paths or request bodies cannot establish
authorization.

Tokens are opaque. Access tokens (`dmoa_`, one hour) and rotating refresh tokens
(`dmor_`, thirty days) are stored only as SHA-256 hashes in PostgreSQL under
system-only forced row-level security. Authorization-code replay and
rotated-refresh replay revoke the entire grant family. Dense-Mem still never
stores upstream customer identity-provider refresh tokens and does not issue
signed JWTs.

Every access and refresh revalidates the live source: the credential must be
active with an unchanged key fingerprint and current SSO entitlement, or the SSO
identity, membership, provider, and entitlement must still be valid. Effective
scopes are the intersection of the grant scopes and live grants. Key
revocation, rotation, and retirement, team deletion, and SSO provider disablement
also revoke affected grants inside the same transaction. Built-in tokens
authenticate only MCP routes; they are not accepted by `/ui/api/*` or Control
Portal routes, and a refresh token is never a bearer credential.

SCIM removal takes effect on the next request or refresh after directory
synchronization. A background provider group lookup refreshes the employee’s
group data for all memberships. Losing the last mapping for one team ends
access to that team while the employee’s other eligible grants continue.
For sign-in-only group claims, grant lifetime is capped at entitlement expiry.

Users can list and revoke only their own grants from the User Portal. Operators
can review status and revoke grants from the Control Portal with audit.

## Upgrade

The forward-only migration compares the complete normalized legacy bases.
Both empty leaves built-in OAuth dormant. A single valid value or equal values
become the shared setting. A valid SSO-only address activates built-in OAuth
with fresh consent when there is no external authority. A conflict or invalid
value stops migration before settings or grants change. Retain the original
valid MCP issuer during migration so historical scoped grants can be identified.

Relative to that issuer, retire `/teams/<team-id>/mcp` and its discovery
metadata. Expire pending team-scoped approvals and codes, and revoke positively
identified scoped grant families. Preserve their original resource for audit
and preserve valid root and named connections at the same issuer. An issuer
already mounted at `/teams/<team-id>` has its own valid `/mcp` beneath it.
Subsequent changes to the shared setting must reject destinations whose
outstanding authorizations would become usable again. Operators must drain
issuance and retire ambiguous authorizations before reusing such an address.

## Risk and verification

- A corrupted external provider must not hand discovery to the built-in server.
  The resolver counts invalid protected-resource providers even with a blank
  issuer and fails closed.
- An unauthenticated caller must not learn whether a team exists. Verify a
  key before previewing its team and offer SSO users only entitled memberships.
- A retired code or refresh token must not acquire a new audience. Validate
  its stored resource at exchange even when the client omits `resource`.
- A stolen key or refresh token must not outlive revocation or rotation. Grants
  are revoked transactionally and the fingerprint is checked on every use.
- Client metadata fetches must not reach internal networks. CIMD uses HTTPS on
  port 443 with no redirects, dial-time rejection of non-global addresses, a
  timeout, and a body limit.
- Secrets must not reach logs, audit, ban diagnostics, or tables in raw form.
  Presented and minted secrets are registered for credential protection before
  logging, and only hashes persist.

Verification uses real PostgreSQL integration tests for RLS, lifecycle
revocation, and replay locking under a non-superuser role, focused unit tests
for protocol policy, and the `mcp_oauth`, `oauth_provider_compatibility`, and
`security_runtime` production E2E scenarios, including log-only diagnosis of
adverse paths.
