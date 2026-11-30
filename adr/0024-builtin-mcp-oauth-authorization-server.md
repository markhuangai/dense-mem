# ADR 0024: Built-in MCP OAuth Authorization Server

- Status: Accepted
- Date: 2026-11-29
- Supersedes: the 2026-08-14 project direction that customer identity providers own every MCP OAuth login and refresh and that Dense-Mem never stores OAuth refresh tokens, for built-in mode only
- Refines: ADR 0002, ADR 0003, ADR 0004, ADR 0011, ADR 0019
- Maintainer approval: the directly approved implementation plan `dense-mem-builtin-mcp-oauth-20261129` revision 2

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
| `MCP_PUBLIC_BASE_URL` is non-empty and invalid | unavailable | `503` |
| `MCP_PUBLIC_BASE_URL` is empty | dormant | `404` |
| `MCP_PUBLIC_BASE_URL` is valid and no external provider applies | built-in | active |

External protected-resource mode keeps its existing behavior. Built-in mode
never falls back from a broken external configuration.

MCP resources are `<base>/mcp`, `<base>/teams/<team-id>/mcp`, and
`<base>/mcp/c/<alias>`, where an alias matches `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`.
Aliases are opaque connection names that let one client hold several
independent connections. Each grant is bound to one canonical resource and one
team. Every MCP request requires the token resource to equal the request
resource and, on team-scoped URLs, the grant team to equal the path team.

Consent happens in the browser through one of two sources:

- **Team API key.** The user submits a `team_key` that is verified statelessly
  with the bounded credential verifier and SSO entitlement validation. The
  grant acts for that credential: it inherits the credential's team, role,
  scopes, rate limit, and the credential's own private space under ADR 0011.
  The code and grant record `sha256(key_hash)` so key rotation invalidates them.
- **SSO.** The signed-in SSO identity picks one entitled team. The grant acts
  for that SSO team membership and uses its private space under ADR 0011.
  Consent never changes the portal session's selected team.

A pre-scoped `/teams/<team-id>/mcp` request is locked to that team. Before
authentication, consent reveals no team name or existence.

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

Users can list and revoke only their own grants from the User Portal. Operators
can review status and revoke grants from the Control Portal with audit.

## Risk and verification

- A corrupted external provider must not hand discovery to the built-in server.
  The resolver counts invalid protected-resource providers even with a blank
  issuer and fails closed.
- An unauthenticated caller must not learn whether a team exists. The pending
  request stores the requested team without a foreign key, and consent returns
  a uniform denial.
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
