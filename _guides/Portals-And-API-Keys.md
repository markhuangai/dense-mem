---
title: "Portals And API Keys"
permalink: "/Portals-And-API-Keys/"
legacy_source: "Portals-And-API-Keys.md"
workflows: ["credentials", "access", "identity", "privacy"]
---

# Portals And API Keys

Use the user portal for your team workspace and the separate private control portal for deployment administration. Browser interfaces are first-party product surfaces; external memory integrations use MCP.

## Portal Responsibilities

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart LR
  User["User or team manager"] --> UI["Main listener /ui"]
  UI --> Recall["Search memory"]
  UI --> Topics["Manager Topics workspace"]
  UI --> Access["Connect, credentials and permitted team management"]
  Operator["Private operator"] --> Control["Separate control portal"]
  Control --> Admin["Teams, credentials, settings and security"]
  Control --> Diagnose["Remember, conflicts, maintenance and logs"]
```

| Portal | Default local URL | Authentication |
| --- | --- | --- |
| User | `http://127.0.0.1:8080/ui` | API key, opt-in API-key portal session, or configured SSO. |
| Control | `http://127.0.0.1:8090/` | Control-plane token or configured administrative SSO. |

A user credential does not grant control access. Keep the control listener private. [Request Lifecycle And Security]({{ '/Request-Lifecycle-And-Security/' | relative_url }}) owns the authentication and authorization rules.

## Sign In And Connect

1. Open `/ui` and sign in with an API key or an available SSO provider.
2. Select an entitled team when using SSO.
3. Open **Connect** and copy the MCP URL. The dialog also lists your current portal team and its UUID.
4. Choose Streamable HTTP in your client, paste the entire URL and use the configured browser sign-in or API key. [Check the connection without writing memory]({{ '/MCP-Clients/#verify-the-connection' | relative_url }}).

The API-key login can opt into **Keep me signed in for 7 days**. The portal exchanges the validated key for an opaque session. Logout clears that session. Cookie/CSRF behavior is defined in [Request Lifecycle And Security]({{ '/Request-Lifecycle-And-Security/#browser-session-and-csrf' | relative_url }}).

| First-party session route | Purpose |
| --- | --- |
| `POST /ui/api/session` | Exchange direct bearer authentication, with exactly `{"remember":true}` or `{"remember":false}`. |
| `GET /ui/api/session` | Current team, membership, optional credential, entitled teams, personal credentials, `memory_access`, and `public_base_url`. |
| `POST /ui/api/session/logout` | End the API-key portal session. |

The `<base>/mcp` address comes from the shared public base. With no configured base, use a safe browser address for direct API-key clients only when the current checklist permits it. Switching workspaces updates the portal team and leaves the copied MCP URL unchanged. [Configuration]({{ '/Configuration/#mcp-oauth-authority' | relative_url }})

### Guided Setup By Role

Builds with guided setup show a read-only checklist in **All teams** or the selected team in Control and in **Connect** after user sign-in. No checklist creates a team, issues a key, or links an identity. If a read fails, retry the checklist or go straight to the existing administration screen. An optional step marked missing is not a failed installation.

If your Control build has a **Dismiss** button beside **Guided setup**, you can hide the checklist whenever you’re done, even with steps still open. Control remembers this choice for all teams on this site in the current browser profile, including after you sign out. Anyone sharing that profile shares the choice.

Select **Show guided setup** in the same spot to restore the checklist and refresh the status for the current view. Reopening it uses no provider quota. If the browser can’t save your choice, it may reset when you leave the page.

| Who is signed in? | Where the next action belongs |
| --- | --- |
| Private Control operator | Select an active team to inspect credential inventory. Use the team directory and **Credentials** for initial setup. A count of active keys does not verify scopes, current grants, rate policy, or client connectivity. |
| API-key manager | Use **Team** for ordinary member credentials in the current team. This does not grant SSO-owned personal credential creation. An ordinary API-key member cannot issue team credentials. |
| Employee using SSO | Sign in with an enabled provider and select an entitled team. Members and managers use **My credentials** for personal keys. Managers use **Team** for jobs and contractors. Employee sign-in verifies this portal session, not MCP access. |
| No key and no employee SSO | Ask the private Control operator for a team credential through your usual approved channel. The public portal cannot infer an administrative URL or issue the first key. |

Employee SSO, Control SSO, typed Decisions, and installing a particular client are optional. A configured provider is not a successful sign-in. For the MCP authority, access-token audience, and consent policy see [MCP OAuth authority]({{ '/Configuration/#mcp-oauth-authority' | relative_url }}) and [Browser sign-in]({{ '/MCP-Clients/#browser-sign-in' | relative_url }}).

## Credentials And API Keys

| Concept | Behavior |
| --- | --- |
| Credential identity | Stable credential/API-client membership with a separate private space. |
| Raw key | Returned once on creation/rotation; retain it privately. |
| Role | Member or manager; controls permitted team administration. |
| Scopes | Read/write grants; shared writes still require current write permission. |
| `memory_access` | Effective private/shared read/write capability shown by the portals. |

The following rules apply to installations that have completed the private access upgrade (`20261230194715`). Check the deployed version before relying on these controls.

| Where you create a key | Team memory | Private notes | When its creator leaves |
|---|---|---|---|
| **My credentials**, for members and managers | Read only | Saves to its own space. You may let it read your notes in this team | The personal key and its notes are retired |
| **Team**, for managers | Read or read/write | Its own space only | The job or contractor key keeps working |
| **Control**, for operators | Selected team permissions | Its own space only | The key keeps working |

Maya manages Finance. She uses **My credentials** for an assistant and **Team** for the nightly import. The import runs after Maya leaves. The next manager must delete a contractor's team key when the engagement ends.

## Create And Rotate

1. In the control portal, select a team and create a credential, or use permitted same-team credential management in `/ui`.
2. Choose bounded scopes, role, expiry, and rate policy appropriate to the caller.
3. Save the one-time raw key privately and connect a client.
4. Rotate the selected credential when needed, then replace its key in clients.
5. Verify client access before revoking an unrelated credential.

In Control's team **Credentials** view and an authorized manager's **Team** panel, **Expiration (UTC, optional)** accepts a future UTC date and time when creating a credential. Leave it empty to create a credential without an expiration. The **Expires (UTC)** column shows the stored timestamp or **Never**. These controls require deployment of the [implementing application source](https://github.com/markhuangai/dense-mem/blob/main/web/src/credentialExpiry.ts).

Rotation retains the key's identity and notes, invalidates its old secret and signs out every browser using that key. Copy the replacement immediately. Reconnect clients and [OAuth apps](#connected-apps). Other credentials and employee sessions keep working.

Team managers use `/ui/api/team/credentials` and its per-credential routes. A team key with write permission can rotate through `POST /ui/api/credential/rotate`. Control administration uses `/control/api/teams/{teamId}/credentials` and per-credential routes.

Team managers can open **Team** in the user portal; control administrators can open a team's **Credentials** view. Enter part of a stored display name in **Filter credential names**, such as `production billing` to find `Production Billing Worker`. Matching trims surrounding spaces, ignores case, and finds the literal text within stored names in the authorized team. Clear the field to show all entries again.

These instructions describe [source revision `0904d84`](https://github.com/markhuangai/dense-mem/tree/0904d849aac174f672eb8dfd8843ce62dad930a2/web/src). Check that your release or deployed build includes the change.

## Move An Existing Team

Deployments containing team transfer expose **Teams → Import from another host** on the private Control Portal. B checks compatibility and offers only the teams A has authorized for preview. Select a team explicitly and review its contents, permissions, settings and required setup before confirming. The [transfer procedure]({{ '/Operations-Runbook/#transfer-a-team-between-installations' | relative_url }}) covers the separate source pause, rebuild consent, handoff and interrupted-transfer recovery.

## SSO-Owned Credentials

In **My credentials**, choose whether the new key may read your private notes in the selected team. Choose **No** for a key that only needs its own notes and shared read access. Choose **Yes** only if you trust every holder with your history. The owner can change this setting later. Existing apps and remembered browsers receive the extra access immediately, with the same secret. Rotate a shared secret before enabling this access.

If the key has 20 notes and Maya has 100, enabling access lets the key search, list and trace both sets. The next private save goes to the key's space, bringing it to 21 notes. Turning access off hides Maya's 100 notes again. Previously disclosed copies cannot be recalled. No API key can change Maya's own notes.

| Route under `/ui/api/sso` | Purpose |
| --- | --- |
| `GET /credentials` | List owned credentials in the selected team. |
| `POST /credentials` | Create an owned credential and return its key once. |
| `GET /credentials/{credentialId}` | Inspect one owned credential. |
| `POST /credentials/{credentialId}/rotate` | Rotate your selected personal key. |
| `PATCH /credentials/{credentialId}/private-memory` | Change read permission for your notes. |
| `DELETE /credentials/{credentialId}` | Disable it and queue private-space erasure/retirement. |

Only the signed-in owner can rotate a personal key or change access to their notes. A current member with team read access can still do both. Managers and Control may permanently delete the key without acquiring its secret.

IdP configuration, claim/group mapping, directory provisioning, and entitled-team selection belong to [User Portal SSO]({{ '/User-Portal-SSO/' | relative_url }}).

## Connected Apps

Release v2.9.2 introduces this tab; see [implementation status]({{ '/Documentation-Maintenance/#implementation-status' | relative_url }}). **Account → Connected apps** lists the MCP hosts you authorized through [browser sign-in]({{ '/MCP-Clients/#browser-sign-in' | relative_url }}) for the selected team. Every role can use it, including read-only members and SSO managers.

| Shown | Meaning |
| --- | --- |
| Client | Host name from its registration or client metadata document. |
| Resource | Connection URL the grant is bound to, such as `/mcp/c/research`. |
| Scopes and source | Granted scopes and whether a team API key or SSO approved it. |
| Created, last used, expires | Grant timestamps; last use is written at most about once a minute. |

The list contains only your grants: those approved with the API credential you signed in with, or with your SSO membership. A manager cannot see or revoke another member's grants here, and another user's grant ID returns `404`. **Revoke** asks for confirmation and immediately ends that grant's access and refresh tokens; the host must sign in again. Operator-wide review and revocation are in [Operations Runbook]({{ '/Operations-Runbook/#mcp-oauth-connections' | relative_url }}).

| Route under `/ui/api/oauth` | Purpose |
| --- | --- |
| `GET /grants` | List your active grants in the selected team. |
| `DELETE /grants/{grantId}` | Revoke one of your grants. |

## Private-Memory Erasure

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart TB
  Owner["Authorized owner request<br/>Retained key + irreversible acknowledgement"] --> Queue["202: durable erasure operation"]
  Queue --> Seal["Seal/fence exact private target"]
  Seal --> Purge["Purge covered data and verify"]
  Purge --> Done["Completed operation status"]
```

| Route | Target |
| --- | --- |
| `DELETE /ui/api/credential/private-memory` | Current credential's private memory. |
| `DELETE /ui/api/sso/private-memory` | Selected SSO membership's private memory. |
| `GET /ui/api/private-memory/erasures` | Your personal key cleanup requests in this team. |
| `POST /ui/api/private-memory/erasures/{operationId}/retry` | Retry an eligible failed retirement against the original target. |
| `GET /ui/api/private-memory/erasures/{operationId}` | Owner-visible operation status. |

Erasure and SSO-owned credential deletion require a retained `Idempotency-Key` and exactly `{"acknowledge_irreversible":true}`. Poll the returned owner-visible erasure operation until its terminal status; this is separate from synchronous Remember/session processing.

Deleting a credential disables that credential and retires its own private space. It does not erase the issuing user's separate space or team-shared memory. Expiry alone does not erase history. Retention, migration-copy lineage, and transfer copy holds are handled by the privacy owner; see [Operations Runbook]({{ '/Operations-Runbook/#private-memory-erasure' | relative_url }}).

## Deleting a team

With migration `20261230194715`, a Control administrator opens **Team settings**, chooses **Delete** and confirms **Delete team**. Cancel leaves the team unchanged. A team manager cannot delete a team.

Deleting Finance permanently erases all local Finance memory, including shared notes, Topics, API keys, employee private notes and sealed migration copies. Maya keeps her account and her notes in other teams. Reusing the team name creates a different team. See the [operator procedure]({{ '/Operations-Runbook/#local-team-deletion' | relative_url }}).

## Control Workspace

| Task | Canonical procedure |
| --- | --- |
| Enable or disable service-wide multi-hop Recall | [Service settings → Recall]({{ '/Configuration/#evidence-led-follow-up-searches' | relative_url }}) |
| Configure providers, maintenance, public origins, or telemetry | [Configuration]({{ '/Configuration/' | relative_url }}) |
| Diagnose Remember or search convergence | [Operations Runbook]({{ '/Operations-Runbook/' | relative_url }}) |
| Inspect Evidence conflicts | [Conflicts And Corrections]({{ '/Conflicts-And-Corrections/#operator-inspection-and-decision' | relative_url }}) |
| Inspect last-hour team activity, dependency checks, logs and protected captures, or find historical charts in Grafana | [Telemetry]({{ '/Telemetry/#observation-surfaces' | relative_url }}) |
| Review or revoke MCP OAuth connections | [Operations Runbook]({{ '/Operations-Runbook/#mcp-oauth-connections' | relative_url }}) |
| Organize shared Evidence | [Topics And Organization]({{ '/Topics-And-Organization/' | relative_url }}) |

The control portal also manages teams, security settings/bans, retention, and administrative audit access. It has no factual graph explorer, Dream workspace, or mutable RRF policy editor.
