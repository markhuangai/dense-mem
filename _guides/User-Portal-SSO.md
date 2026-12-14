---
title: "User Portal SSO"
permalink: "/User-Portal-SSO/"
legacy_source: "User-Portal-SSO.md"
workflows: ["identity","access"]
---

# User Portal SSO

This page owns IdP setup, entitled-team mapping, directory provisioning, and browser SSO troubleshooting. [Portals And API Keys]({{ '/Portals-And-API-Keys/' | relative_url }}) owns credential administration and portal procedures; [Request Lifecycle And Security]({{ '/Request-Lifecycle-And-Security/' | relative_url }}) owns authentication policy.

## Browser Login Flow

```mermaid
%%{init: {"sequence": {"rightAngles": true}}}%%
sequenceDiagram
  actor Browser
  participant DM as Dense-Mem
  participant IdP as OIDC provider
  participant PG as PostgreSQL
  Browser->>DM: Start enabled provider login
  DM->>IdP: Authorization request with state and PKCE
  IdP-->>DM: Authorization-code callback
  DM->>IdP: Validate tokens and load configured claims/groups
  DM->>PG: Resolve identity and entitled memberships
  PG-->>DM: Selected team, membership, role and grants
  DM-->>Browser: Browser session and CSRF cookies
  opt Select another entitled team
    Browser->>DM: POST /ui/api/sso/team
    DM->>PG: Revalidate entitlement and select membership
    DM-->>Browser: Refreshed session and connection details
  end
```

Register `<base>/ui/api/sso/callback` with your employee OIDC provider. Control shows the full callback derived from `PUBLIC_BASE_URL`, including its path prefix. After MCP consent, Dense-Mem returns an authorization code to the MCP client’s own registered callback. Use `GET /ui/api/sso/providers` to inspect login availability, and `GET /ui/api/sso/start/{providerId}` to start login.

One SSO identity can have memberships in several teams. Each membership has its own permanent owner alias and private space. Team selection never creates API-key material. Owned API credentials have separate private spaces; their administration is in [Portals And API Keys]({{ '/Portals-And-API-Keys/#sso-owned-credentials' | relative_url }}).

`POST /ui/api/sso/logout` expires the browser SSO cookies and attempts best-effort server-side session revocation. The `signed_out` response carries the cookie-expiry headers even if server-side session deletion fails. It is not an OIDC post-logout landing page. If an IdP requires a post-logout URL, use `/ui`; Dense-Mem does not implement RP-initiated logout as part of this flow.

Provider setup is version-sensitive: match the deployed release and the provider's current configuration.

### Knowledge portal behind a path prefix

This opt-in setup requires an application image containing [the shared-mount implementation](https://github.com/markhuangai/dense-mem/blob/dfa65ed3c9d688ef2c2cdb80f6884ba37b6137e0/examples/README.md#knowledge-portal-behind-a-path-prefix). Check the deployed revision before using it; publication of this guide does not upgrade a deployment. With no startup mount configured (empty or `/`), the portal stays at the origin’s `/ui/`; a prefixed MCP issuer still requires the proxy to serve or rewrite those root assets.

For a public base of `https://memory.example.com/lab`:

1. Supply the startup environment variable to the application container and recreate the server. If your Compose manifest does not forward it, add this deployment override:

   ```yaml
   services:
     server:
       environment:
         USER_PORTAL_BASE_PATH: /lab
   ```

   The path is at most 1024 characters, absolute, and contains only nonempty segments of letters, digits, `.`, `_`, `~`, or `-`; whole `.` and `..` segments and trailing slashes are rejected. Forwarded headers cannot select the mount.
2. In the private Control portal, open **Settings → SSO runtime → Public base URL** and set `PUBLIC_BASE_URL` to `https://memory.example.com/lab`. This one runtime key supplies both the employee callback and MCP public base; it is not a startup environment override. For an older installation with separate SSO and MCP bases, follow the [base path upgrade check]({{ '/Configuration/#base-path-upgrade-check' | relative_url }}) first.
3. Configure the public proxy using the routes below. Strip only `/lab` from ordinary application requests, preserving their query strings. Forward standards-defined metadata paths unchanged, including the issuer suffix after `/.well-known/`.
4. Register `https://memory.example.com/lab/ui/api/sso/callback` as the IdP's Web redirect URI. The Control provider form shows the actual callback derived from `PUBLIC_BASE_URL`. Keep Control on its separate private listener or dedicated administrative ingress; `/lab/control/...` on the public listener does not expose it.

| Public path | Application path after proxy routing |
| --- | --- |
| `/lab/ui`, `/lab/ui/`, `/lab/ui/assets/...`, `/lab/ui/api/...` | `/ui`, `/ui/`, `/ui/assets/...`, `/ui/api/...` |
| `/lab/ui/oauth/authorize` (consent page) | `/ui/oauth/authorize` |
| `/lab/oauth/authorize`, `/lab/oauth/register`, `/lab/oauth/token`, `/lab/oauth/revoke`, `/lab/oauth/requests/...` | `/oauth/authorize`, `/oauth/register`, `/oauth/token`, `/oauth/revoke`, `/oauth/requests/...` |
| `/lab/mcp`, `/lab/mcp/c/<alias>` | `/mcp`, `/mcp/c/<alias>` |
| `GET /.well-known/oauth-authorization-server/lab` | Unchanged |
| `GET /.well-known/oauth-protected-resource/lab/mcp` | Unchanged |
| `GET /.well-known/oauth-protected-resource/lab/mcp/c/<alias>` | Unchanged |

```mermaid
flowchart LR
  Browser -->|/lab/ui and /lab/oauth| Proxy
  Proxy -->|strip /lab, preserve query| Public[Public listener]
  Client -->|GET /.well-known/.../lab| Proxy
  Proxy -->|metadata path unchanged| Public
  Operator -->|separate private ingress| Control[Control listener]
```

A `PUBLIC_BASE_URL` whose path differs from `USER_PORTAL_BASE_PATH` blocks portal SSO start with `503`. SSO-assisted built-in consent also requires an active built-in issuer at that public base. A mismatch blocks that SSO flow and removes its provider choices from consent; Control reports `portal_base_mismatch`, and protected diagnostics report `user portal public base mismatch` or `user portal oauth base mismatch` and identify the settings to correct. Team-key consent remains available if the built-in issuer is independently valid. Dormant and external OAuth authority keep their existing behavior. See [the compatibility checks](https://github.com/markhuangai/dense-mem/blob/dfa65ed3c9d688ef2c2cdb80f6884ba37b6137e0/internal/service/access/sso_service.go#L1003-L1067).

| Browser state | Set, refresh, and clear scope at this mount |
| --- | --- |
| Remembered API-key session and CSRF cookies | `/lab/ui` |
| SSO session and CSRF cookies, shared with consent | `/lab` |
| OAuth browser binding cookie | `/lab/oauth/requests/<request-id>` only |

New portal session and CSRF cookie names append a deterministic mount suffix (the first 12 hexadecimal characters of SHA-256 of `/lab`). Session cookies are HttpOnly; CSRF cookies are readable by the portal. They use SameSite=Lax; use secure cookies for public HTTPS. Switching between key and SSO login clears the other login's cookies at the current mount. Scoped logout expires the current mount's browser cookies and attempts best-effort server-side SSO session revocation, leaving root and sibling-mount sessions alone. The OAuth binding retains its request-specific name/path policy.

Sign in again after moving the portal: the new mount issues separate session names and ignores legacy root cookies and root session-storage keys. An old root cookie cannot sign the prefixed portal back in after logout. Sign out from the old portal before retiring it to clear its browser cookies and attempt revocation of its SSO session. See [cookie policy](https://github.com/markhuangai/dense-mem/blob/dfa65ed3c9d688ef2c2cdb80f6884ba37b6137e0/internal/service/access/user_portal_cookie_policy.go) and the [production-browser scenario](https://github.com/markhuangai/dense-mem/blob/dfa65ed3c9d688ef2c2cdb80f6884ba37b6137e0/web/tests-compose/user-portal-prefix.spec.ts), which exercises assets, reloads, actual OIDC callback and OAuth code exchange, scoped logout, legacy cookies, sibling exclusion, and mismatch diagnostics. The scenario is verification coverage; its presence alone is not evidence that a deployment has passed it.

## SSO Login Visibility

The user portal shows SSO login only when public SSO is ready:

- `PUBLIC_BASE_URL` is configured and valid. [Public URL requirements]({{ '/Configuration/#mcp-oauth-authority' | relative_url }})
- At least one SSO provider is enabled.
- The provider has a valid issuer URL and client ID.
- If the provider uses `Client secret env`, that environment variable exists
  and is not empty.

When these conditions are not met, `/ui` should only show API-key login and
`GET /ui/api/sso/providers` should return no public providers. This is
intentional for deployments such as the hosted demo.

## Provider Fields

Configure providers under **Identity & access → Providers** in the control portal.

| Field | Meaning |
| --- | --- |
| Name | Display name shown on the user portal login screen. |
| Kind | Use `OIDC` for standards-based OIDC providers. Use provider-specific kinds only when Dense-Mem has a provider-specific integration. |
| Issuer URL | Provider issuer base URL, without `/.well-known/openid-configuration`. |
| Client ID | OIDC application client ID. |
| Client secret env | Environment variable name that contains the client secret. Leave empty for public PKCE clients. |
| Scopes | Login scopes requested during the browser flow. Use at least `openid`, `profile`, and `email`. |
| Group claims | Claim names that contain group, role, or entitlement values. |
| Groups endpoint | Optional endpoint used when group claims are not present or when SSO entitlement refresh needs a provider lookup. |
| Groups scopes | Scopes for the groups endpoint. If a groups endpoint is configured, these are also requested during browser login. |
| Enabled | Enables the provider for login after the rest of the setup is correct. |

The same provider can separately validate OAuth access tokens for MCP. This is
not the browser login flow and remains disabled until its protected-resource
settings are complete:

| Protected-resource field | Meaning |
| --- | --- |
| Accept OAuth JWTs on MCP | Under **MCP access tokens**. Enables access-token validation and RFC 9728 discovery for this issuer. |
| Allowed audiences | Exact accepted `aud` values; at least one is required. |
| JWKS source | `discovery` reads the issuer's OIDC document; `static` uses the configured JWKS URL. |
| JWKS URL | Absolute HTTPS public-key endpoint, required only for `static`. |
| Signature algorithms | Explicit asymmetric allowlist; `RS256` is the initial default. |
| Scope claim | Token claim containing a space-delimited string or string array, commonly `scope` or `scp`. |
| Team claim | Signed claim containing an entitled Dense-Mem team UUID. Required for an employee with multiple eligible memberships using a token issued by this provider. A single eligible membership can be resolved without the claim. |
| Scope mappings | Maps each external OAuth scope to bounded Dense-Mem grants. Effective access is the intersection with the selected membership. |

Dense-Mem matches the token subject through the provider's configured identity
claim and requires an existing active SSO identity and team membership. It does
not auto-provision from an MCP token and never stores the token.

Enabling **Accept OAuth JWTs on MCP** on any enabled provider makes that
customer IdP the MCP OAuth authority and turns off built-in MCP sign-in. An
invalid protected-resource provider makes discovery fail closed. See
[MCP OAuth authority]({{ '/Configuration/#mcp-oauth-authority' | relative_url }}).
With external authority, HTTP 400 `team_required` means the issuer must supply a fresh token carrying the configured team claim for an eligible team. With built-in authority, employees choose an entitled team in the browser and Dense-Mem issues the client’s access and refresh tokens. [Browser sign-in]({{ '/MCP-Clients/#browser-sign-in' | relative_url }})

Group mappings connect provider group values to Dense-Mem teams:

| Mapping field | Meaning |
| --- | --- |
| Team | Dense-Mem team to grant access to. |
| Group ID | Exact group or role value from the provider claim. |
| Permission | Dense-Mem API scopes for member mappings, such as read-only or read/write. Manager mappings always grant read/write. |
| Role | Dense-Mem membership role, either member or manager. Manager role grants the `/ui` Team tab for that team. |
| Enabled | Turn off to disable a mapping without deleting it. |

## Microsoft Entra employee sign-in with group claims

These Control Portal instructions apply to builds that include [the Entra setup change](https://github.com/markhuangai/dense-mem/commit/57f0c783fea324357cf354f28ca50ccff71a9386).

In the Control Portal, open **Identity & access → Providers** and select
**Azure AD** for Microsoft Entra. The provider form shows the exact **User
Portal callback URL** for this deployment. If it is missing, set the public
deployment address in **Settings → SSO runtime → Public base URL** (`PUBLIC_BASE_URL`).

1. In the [Microsoft Entra admin center](https://entra.microsoft.com/), open
   **App registrations → New registration**. Choose **Accounts in this
   organizational directory only**. Under **Authentication**, add a **Web**
   platform and paste the callback URL into **Redirect URIs**.
2. Copy the **Directory (tenant) ID** and **Application (client) ID** into the
   matching Dense-Mem fields. Set the issuer to
   `https://login.microsoftonline.com/<tenant-id>/v2.0`, and keep `oid` as
   the identity claim. Under **Certificates & secrets**, create a client
   secret and put its value in the Dense-Mem server environment. Enter the
   variable name in **Client secret env**.
3. Under **Token configuration → Add groups claim**, choose **Security groups**
   and include group **Object IDs** in the ID token. Keep `groups` in Dense-Mem’s
   **Group claims** field. Leave **Groups endpoint** and **Groups scopes** empty
   for this setup. Save and enable the provider.
4. Open **Mappings**, enter the Object ID of an Entra security group, and choose
   the Dense-Mem team, role, and permissions for its members. Add the enabled
   mapping. Assign the test employee to the security group in Entra.
5. Open the **User Portal** link in a separate browser session, use the Entra
   sign-in button, and check the team name and membership role shown in the
   portal. An employee whose groups do not match a mapping gets instructions
   to ask an administrator to check their group and team mapping. Sign-in from
   a different tenant is denied.

Directory provisioning can stay inactive for this flow. The same employee sign-in supplies the team choices for built-in MCP consent. Enable **Accept OAuth JWTs on MCP** only when the company identity provider should issue MCP access tokens itself. Entra can omit the group
list from a JWT for users with more than 200 groups. See Microsoft’s guidance
for [redirect URIs](https://learn.microsoft.com/en-us/entra/identity-platform/how-to-add-redirect-uri)
and [group claims](https://learn.microsoft.com/en-us/entra/identity-platform/optional-claims).

## Microsoft Entra ID / Azure AD SCIM Directory Automation

One Dense-Mem deployment is one organization boundary. An Entra provider can
have one SCIM connector. The connector provisions durable users, groups, and
group memberships; it does not create a second organization or a second
authorization store.

Set up the provider first, using the tenant's discovered OIDC issuer, the
application client ID, the Entra tenant ID, and `oid` as the stable identity
claim. Register the normal user callback:

```text
https://<dense-mem-user-host>/ui/api/sso/callback
```

Then configure a directory connector from that provider's SSO panel. Dense-Mem
shows the connector ID and its bearer token plus OAuth client credentials once.
Store those values in the Entra provisioning application or a secret manager;
they cannot be read back from Dense-Mem. Rotate them from the control portal if
they are lost or suspected exposed.

Set `SCIM_PUBLIC_BASE_URL` to the dedicated HTTPS base URL that fronts the main
listener. The connector's SCIM base is:

```text
https://<scim-host>/scim/v2/<connector-id>
```

The OAuth client-credentials token endpoint is:

```text
https://<scim-host>/scim/oauth/token
```

The SCIM service accepts either the connector bearer token or an OAuth access
token issued for that connector. It supports SCIM 2.0 `Users` and `Groups`,
including PATCH and exact equality filters used by ordinary Entra provisioning.
Bulk provisioning, a gallery-specific shortcut, workload identity federation,
and multiple connectors for one provider are not part of this version.

Configure a full-match RE2 pattern with named `team` and `role` captures, then
map each allowed role capture to a Dense-Mem member or manager entitlement. For
example:

```text
^ActiveDirectoryGroup(?P<team>.+?)(?P<role>Readonly|Member|Manager)Permission$
```

With the matching entitlement map, a group named
`ActiveDirectoryGroupResearchManagerPermission` can create or bind the `Research` team and
grant its current members manager access. The connector previews its plan before
activation and enforces the configured auto-team cap.

The lifecycle is deliberate:

1. `disabled` has no directory authority.
2. `observe` accepts provisioning state and shows the proposed bindings,
   candidates, and durable issues without changing authorization.
3. `active` requires the current preview version and applies that initial
   reconciliation atomically. SCIM becomes the authority for that provider's
   user/team entitlements.

While a connector is active, the OIDC login proves the user identity only.
Dense-Mem does not grant user-portal teams from OIDC group claims, UserInfo, or
a configured Graph/groups endpoint. It requires an active SCIM user and a
current durable SCIM membership for the selected team. Once loss of the employee’s last group granting a team has synced, that team’s next MCP request or token refresh is denied. Other entitled teams remain usable. Portal sessions and SSO-owned API keys also check current directory membership.

The connector treats the external group ID as durable. A later display-name
rename never rebinds a group, moves a team, renames a team, or changes a role.
An exact manual group-to-team mapping wins over automation. Otherwise, an
unambiguous normalized active team name can be previewed as an exact-name
binding; a newly created directory team stays marked directory-managed. Removing
a group archives only a directory-created team. Exact-name, manual, and adopted
teams remain active but lose the removed directory access. An operator may adopt
a directory-created team to make it manual before that removal.

## Control Portal SSO

The control portal keeps the break-glass `CONTROL_PORTAL_TOKEN`, and can also
use an enabled OIDC provider plus explicitly configured control-admin group IDs.
Set `CONTROL_PUBLIC_BASE_URL` to the dedicated HTTPS administrative ingress and
register this separate callback with the selected provider:

```text
https://<control-host>/control/auth/callback
```

Control-group membership is not a user-team mapping. It grants only control
portal access. A control SSO session is checked against the active configured
admin group on every use; when its provider has an active SCIM connector, the
identity must also remain an active SCIM user. Keep the control listener private
or behind dedicated administrative ingress, and retain the break-glass token
outside browser-accessible configuration.

For unattended team transfers, the server must also be able to verify current administrative group membership after a browser session ends. Configure background group resolution for the administrative SSO provider or sign in with a control-token browser session. Transfer preflight reports this prerequisite before any team pause. Ordinary browser login can continue to use its supported sign-in claims.

## Generic OIDC Group And Role Mapping

Dense-Mem is not tied to a specific SSO vendor. A provider without an active
SCIM connector can use stable group, role, or entitlement values through one of
these paths:

- ID-token claims
- UserInfo claims
- a configured groups endpoint

Set `Group claims` to the claim names that contain the values you want to map.
Dense-Mem accepts common claim shapes:

| Claim shape | Dense-Mem group values |
| --- | --- |
| `["admin", "writer"]` | `admin`, `writer` |
| `"admin"` | `admin` |
| `{ "admin": {...}, "writer": {...} }` | `admin`, `writer` |

The group mapping `Group` field must exactly match one emitted value. This can
be an IdP group name, a role key, an application role, or any stable entitlement
string your provider emits.

For claim-only providers, leave `Groups endpoint` and `Groups scopes` empty.
Claim-derived entitlements are cached for the browser SSO session lifetime. A new sign-in can update them sooner. Built-in grants based on sign-in-only claims are capped at the entitlement’s expiry and then require sign-in again.

For background group refresh, configure `Groups endpoint` and its required scopes. Once cached groups expire, a successful lookup refreshes the employee’s groups for all memberships. Each grant checks the mappings for its own team. Losing the final mapping for one team denies that connection while the employee’s other entitled teams continue to work. A failed provider lookup is reported separately.

Examples:

| Provider style | Typical `Group claims` |
| --- | --- |
| Generic OIDC group claims | `groups` |
| Entra ID or Azure AD groups | `groups` or provider-specific group endpoint |
| Application roles | `roles` |
| ZITADEL project roles | `urn:zitadel:iam:org:project:<project_id>:roles, urn:zitadel:iam:org:project:roles` |

Use the callback’s `X-Correlation-ID` to find `sso_login_outcome` in the
server logs. For a claims-based login, the event includes the group and mapping
counts and the selected team and role or the denial reason. Debug claim
details include counts and hashed claim names and group values.

## Example: ZITADEL Cloud With Project Roles

For hosted ZITADEL, use the ZITADEL instance that owns the application as the
issuer URL:

```text
https://<instance>.us1.zitadel.cloud
```

If you have multiple ZITADEL URLs, use the one whose
`/.well-known/openid-configuration` issuer matches the application client ID.

In ZITADEL:

1. Create or open the project used for Dense-Mem.
2. Create a web application that uses Authorization Code with PKCE.
3. Add the Dense-Mem redirect URI:

   ```text
   https://<dense-mem-host>/ui/api/sso/callback
   ```

4. Copy the application client ID.
5. Create project roles for Dense-Mem access.

Example project role:

| ZITADEL role field | Example |
| --- | --- |
| Key | `dense-mem-admin` |
| Display name | `Dense-Mem Admin` |
| Group | `dense-mem` |

Dense-Mem matches the role key from the token claim. The ZITADEL role group is
only a ZITADEL-side organizer unless your emitted claim contains that value.

Assign the role to each user that should access Dense-Mem. For example, assign
your own user the `dense-mem-admin` role before testing login.

In Dense-Mem, configure the provider:

| Dense-Mem field | Value |
| --- | --- |
| Name | `ZITADEL` |
| Kind | `OIDC` |
| Issuer URL | `https://<instance>.us1.zitadel.cloud` |
| Client ID | ZITADEL application client ID |
| Client secret env | Empty for a public PKCE app, or an environment variable name for a confidential app secret. |
| Scopes | `openid, profile, email` |
| Group claims | `urn:zitadel:iam:org:project:<project_id>:roles, urn:zitadel:iam:org:project:roles` |
| Groups endpoint | Empty when using ZITADEL role claims. |
| Groups scopes | Empty when using ZITADEL role claims. |
| Enabled | Checked after the provider, roles, and mappings are ready. |

If ZITADEL does not emit role claims, enable `Assert Roles on Authentication`
on the project for UserInfo role claims, or `User Roles Inside ID Token` on the
application for ID-token role claims. When required by your ZITADEL setup, add
the project audience scope to `Scopes`:

```text
urn:zitadel:iam:org:project:id:<project_id>:aud
```

Create a Dense-Mem group mapping whose `Group` value is the ZITADEL role key:

| Dense-Mem mapping field | Example |
| --- | --- |
| Team | `Mark` |
| Group ID | `dense-mem-admin` |
| Permission | Not shown for `Manager`; manager implies read/write. |
| Role | `Manager` |
| Enabled | On |

A successful ZITADEL login records the selected team and role in
`sso_login_outcome`. When checking a mapping, compare the configured role key
with the claim at the identity provider.

## Providers After A Team Transfer

For deployments containing team transfer, the compatibility summary shows how each incoming provider will be handled. A matching issuer alone does not establish the same user. Reuse requires compatible provider kind, issuer, tenant, identity claim and subject namespace, with consistent subject and external identity. A matching email or display name cannot merge users.

New providers and their mappings remain disabled until B's operator reviews local configuration, binds required credentials, verifies entitlement and previews any directory provisioning effects. Missing provider secrets or IdP callback registration can require deployment or IdP administration outside the portals. Affected users and their personal API keys remain blocked until setup is ready. Imported configuration cannot enable protected-resource OAuth or grant Control Portal administration.

Users sign in again after moving. OAuth clients grant consent against B's local authority. The [transfer procedure]({{ '/Operations-Runbook/#transfer-a-team-between-installations' | relative_url }}) owns the full move and recovery sequence.

## Automatic MCP Renewal

This behavior requires an application image containing
[revision `0c759ec3`](https://github.com/markhuangai/dense-mem/commit/0c759ec3d38298feaf436452063cc43c809c4af9).
Publishing this guide does not upgrade a deployment.

MCP renewal uses the available membership source automatically. A separate renewal
switch is unnecessary. Browser sessions expire independently of MCP connections.

| Item | Default behavior |
| --- | --- |
| Browser session | Expires eight hours after sign-in |
| MCP access token | Expires after one hour, or earlier for a capped grant |
| MCP refresh token | Each successful rotation grants up to thirty more days |
| Active SCIM directory | Current synchronized membership controls access |
| Verified role or group lookup | Cache for five minutes, then check on next use |
| Login claims alone | Grant cannot outlive the sign-in evidence |

These defaults use the existing SSO runtime settings. Ordinary MCP traffic does
not slide a token deadline. A connection idle beyond the refresh-token deadline
requires sign-in. A provider outage returns a temporary error without consuming
the refresh token. The client can retry that token. Loss of the final role for
one team denies that team while other entitled connections remain usable.

```mermaid
flowchart TD
 A[MCP use or refresh] -->|Resolve membership source| B{Current evidence}
 B -->|Fresh| C[Check selected team and granted scopes]
 B -->|Stale and independently verifiable| D[Read current membership]
 B -->|Expired login claims only| E[Sign in again]
 D -->|Complete reply| C
 D -->|Unavailable or incomplete| F[Temporary failure and retry]
 C -->|Allowed| G[Permit request or rotate tokens]
 C -->|Removed| H[Deny affected team]
```

Generic machine lookups require a subject-specific endpoint, a server credential
reference and the required scopes. Use `{subject}` as a complete path segment
or query value. You can also enclose `subject` in two pairs of braces.
Dense-Mem encodes the placeholder for its location.
A static groups endpoint or `/me` can resolve groups with an employee token at
sign-in. It cannot independently verify that employee later with a machine token.
After upgrading, such configurations keep an interactive expiry cap until the
operator provides a subject-specific source. An empty, complete role list denies
access. A malformed or incomplete list produces a temporary failure.

### ZITADEL Current Project Roles

The claims-only setup above still works with its sign-in expiry cap. To verify
roles after that sign-in expires, use the built-in reader. This profile supports
direct assignments to active human users in the same organization that owns the
project. Shared projects and delegated cross-organization grants are outside this
profile. Dense-Mem verifies the active user, organization, project, OIDC
application and exact role keys. The service account must see all matching
assignments. A visibility-filtered empty response can resemble role removal.

1. Create a separate ZITADEL service account with client credentials and the
   effective `user.read`, `org.read`, `project.read`, `project.app.read` and
   `user.grant.read` permissions for the organization. The default
   `ORG_OWNER_VIEWER` includes these permissions and additional reads. Prefer a
   narrower read-only grant when your deployment supports it.
2. Add this Docker Compose override and recreate the Dense-Mem server container
   to apply the new environment. Keep the secret in your deployment's secret handling.

   ```yaml
   services:
     server:
       environment:
         DENSE_MEM_ZITADEL_CORPORATE_ISSUER: https://identity.example.com
         DENSE_MEM_ZITADEL_CORPORATE_CLIENT_ID: ${ZITADEL_READER_CLIENT_ID}
         DENSE_MEM_ZITADEL_CORPORATE_CLIENT_SECRET: ${ZITADEL_READER_CLIENT_SECRET}
   ```

3. In the existing OIDC provider, choose **ZITADEL project roles** as the membership
   source. Enter the project ID, owning organization ID and credential alias
   `CORPORATE`. Keep the stable identity claim `sub`. Leave generic groups
   endpoint and scopes empty. Keep browser credentials separate. The pinned
   service-account issuer must exactly match the OIDC issuer.
4. Keep mapping the role key to the desired Dense-Mem team. Verify an assigned
   human can sign in and an unassigned human is denied. An active SCIM connector
   continues to take precedence over the reader.
5. Reconnect existing MCP clients after changing membership authority. Subsequent
   renewal uses current roles automatically. Changing the organization, project or
   membership source invalidates affected sessions and grants.

The reader requires ZITADEL's v2 authorization, user, organization, project and
application APIs. It uses the issuer's HTTPS origin and rejects redirects. An
unsupported API, missing credential or insufficient permission produces a bounded
verification failure. Dense-Mem does not fall back to old claims when the reader
fails and does not persist upstream user refresh tokens.

For upgrades, stop older server writers before migrating. The migration expires
old machine-backed cache entries. Roll forward after activation. To return to
claims, select the previous membership source and sign in again. This source
change requires fresh MCP authorization. Tenant configuration and deployed
ZITADEL API compatibility must be verified by the operator. The feature's source
availability is established by the companion application PR. Deployment
availability requires a release containing that change.

### Diagnose Renewal From Logs

```bash
docker compose logs --since 24h --no-color --no-log-prefix server |
  jq -Rc 'fromjson? | select((.msg // "") | test("^(sso_|oauth_)"))'
```

Keep the protected console stream before rotation or container removal. Correlate
`correlation_id`, then the known grant and client across requests. At INFO,
`sso_entitlement_checked` shows the source, decision, expiry, bounded reason and
check ordering. OAuth issuance records access and refresh deadlines. DEBUG adds
operation codes and timing without identity assertions or credentials. No
telemetry service is required. Changing verbosity after an incident cannot
recover earlier missing details.

| Observed reason or outcome | Operator action |
| --- | --- |
| Interactive evidence expired | Sign in again, or configure independent verification |
| Service credential or permission failure | Check the server alias, pinned issuer and read permissions |
| Timeout, rate limit or incomplete response | Retry after the failure cache expires and check provider health |
| Authoritative empty roles or inactive user | Check the current role assignment and account status |
| Superseded check | A newer check or authority change won. Retry against current state |

Pruned refresh records can produce `refresh_invalid` without a grant ID. Such an
event alone cannot establish whether expiry, rotation or another cause removed
the record. Inspect preceding correlated events before attributing it to Gemini.

## SSO Troubleshooting

Match the browser callback’s `X-Correlation-ID` to the server’s
`sso_login_outcome` event. For `mapping_missing`, check the employee’s group
assignment and the enabled mapping. For `tenant_mismatch`, check the tenant ID
on the provider and which Entra tenant issued the sign-in.

| Browser message | What to check |
| --- | --- |
| `sso setup failed: no groups found in configured claims` | `Group claims` does not match the token or UserInfo claim names, or the provider is not emitting the expected group or role claims. |
| `sso setup failed: group lookup failed` | The groups endpoint, delegated scopes, or client credentials are wrong. |
| `No mapping matched your groups.` | The Dense-Mem mapping `Group` value does not exactly match the emitted role or group value. |
| `sso setup failed: no enabled team entitlement matched` | A mapping exists, but it is disabled or does not grant an enabled team entitlement. |
| `sso access denied` | Check the provider’s enabled status, configured tenant, and the denial reason in the server log. |

For claim-based setups, the usual fix is:

1. Read `id_token_claim_names` and `userinfo_claim_names` in the debug log.
2. Put the provider's group or role claim names in `Group claims`.
3. Set the Dense-Mem mapping `Group` to the emitted group or role value.
4. Confirm the user is assigned that group, role, or entitlement in the IdP.

ZITADEL example references:

- [Retrieve User Roles in ZITADEL](https://zitadel.com/docs/guides/integrate/retrieve-user-roles)
- [Claims in ZITADEL](https://zitadel.com/docs/apis/openidoauth/claims)
- [Applications in ZITADEL](https://zitadel.com/docs/guides/manage/console/applications-overview)

## Related Configuration

The canonical setting names and defaults remain in
[Configuration]({{ '/Configuration/#runtime-sso-oauth-and-private-memory' | relative_url }}). This page owns the setup process
and behavior; the configuration page owns the setting reference.
