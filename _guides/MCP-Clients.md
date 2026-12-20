---
title: "MCP Clients"
permalink: "/MCP-Clients/"
legacy_source: "MCP-Clients.md"
workflows: ["client","access"]
---

# MCP Clients

Paste the public MCP URL from the user portal’s **Connect** dialog into your client. Every team can use the same address.

```text
https://memory.example.com/mcp
```

For a local client on the server machine, use `http://127.0.0.1:8080/mcp`. Keep any configured public path prefix. Switching the active workspace in the portal leaves the MCP address unchanged.

## Credentials And Discovery

```mermaid
%%{init: {"sequence": {"rightAngles": true}}}%%
sequenceDiagram
  participant Host as MCP host
  participant Server as Dense-Mem
  Host->>Server: Initialize over authenticated Streamable HTTP
  Server-->>Host: Negotiated protocol and instructions
  Host->>Server: tools/list
  Server-->>Host: Visible current schemas
  Host->>Server: tools/call using discovered schema
  Server-->>Host: Terminal result or actionable error
```

Use browser sign-in for OAuth-capable clients. Direct API-key configuration is supported for legacy clients. Both a directly configured key and an OAuth access token travel in the standard `Authorization: Bearer` header. Browser cookies are for the portal and consent page. [Browser sign-in](#browser-sign-in)

When a public base is configured, the MCP server returns a `401` challenge with a link to RFC 9728 resource metadata. With no configured base, **Connect** labels the browser address for direct API-key clients. See [OAuth authentication]({{ '/Request-Lifecycle-And-Security/#oauth-bearer-authentication-for-mcp' | relative_url }}).

### Copy A Client Example

In builds with guided setup, **Connect → Runnable client examples** generates the complete program for the signed-in workspace. Select a **Client**, **Authorization**, and **Resource**, then **Copy client example**. If clipboard access fails, select and copy the displayed code manually. A copy does not install a client, mint a credential, or verify a connection.

- **Resource:** keep the entire URL. For a portal mounted at `/memory`, the default might be `https://memory.example.com/memory/mcp` and the named example `https://memory.example.com/memory/mcp/c/dense-mem-setup`. The alias is not a team or an entitlement. **Copy MCP URL** can copy a valid configured `http://localhost` URL. **Copy client example** is stricter: it requires HTTPS or HTTP on a supported literal loopback IP such as `127.0.0.1` or `[::1]`, not an HTTP hostname.
- **Local direct key:** when a successful setup check permits the browser address because no public base is configured, open the user portal at its literal loopback address, for example `http://127.0.0.1:8080/memory/ui/` or `http://[::1]:8080/memory/ui/`. Use the real port and mount prefix. Then reopen **Connect**; in the first example the MCP URL is `http://127.0.0.1:8080/memory/mcp`. If a local-only installation has an explicit `http://localhost` base, visiting the portal at a different address does not override it. Use the copied URL to configure your client manually, or ask the private Control operator to correct the local base before generating a runnable example. Never use remote plain HTTP or the Control listener as a client endpoint.
- **Setup check unavailable:** **Copy MCP URL** can fall back only to a safe configured URL from your signed-in session, with a warning that current settings could not be verified. The portal does not infer a URL from the browser address or offer a runnable example in this state. If a fresh check withholds the URL, it removes the fallback.
- **Static API key** reads `DENSEMEM_API_KEY`. **Caller OAuth access token** reads `DENSEMEM_OAUTH_ACCESS_TOKEN`. For remote OAuth, use the configured public HTTPS MCP URL, including its mount. With Dense-Mem's built-in authority, obtain a token for the exact approved resource: approval for the default URL does not cover a named URL. With an external authority, use a token from the configured issuer that meets its MCP audience and scope policy. A named URL does not create a separate audience or grant for external tokens. The sample does not acquire or refresh credentials. Never use a refresh token or a portal cookie as a bearer, and do not paste a secret into source, URLs, or the portal example.
- **Writes:** use a disposable or intended private space. Before a fresh write, supply distinct retained `DENSEMEM_REMEMBER_KEY` and `DENSEMEM_SESSION_KEY` values for the operations the copy uses. The API key/token comes from a protected process environment, not from those operation keys. A real run can create private Evidence and use configured provider quota. For read-only retrieval, arrange matching Evidence visible to that same identity first.

| Client | Static key / caller OAuth | What the copied program does |
| --- | --- | --- |
| Node MCP SDK | Bearer from the selected environment variable | Streamable HTTP discovery; permitted private Remember and optional session intake; Recall and Trace. |
| Python | `DenseMemClient(token=…)` / async zero-argument `token_provider` | The same discovery and permitted private workflow using the typed client. |
| Google ADK | Static token with `bound_user_id` / async `credential_provider(app_name, user_id)` | If session intake is visible, submit a user event under its bound owner; search and trace a returned Evidence ID. |
| LangChain | `DenseMemRetriever(token=…)` / async zero-argument `token_provider` | Read-only: retrieve visible documents and use the core client to trace a returned Evidence ID. |

For **Node MCP SDK**, start in an empty directory with Node.js 20 or newer. Install the SDK, save the copied text there unchanged as `connect.mjs`, then run it in the prepared private environment:

```bash
npm install --save-exact @modelcontextprotocol/sdk@1.32.2
node connect.mjs
```

For the other six selections, follow [Run The Copied Python Examples]({{ '/Framework-Integrations/#run-the-copied-python-examples' | relative_url }}). For every client, actual `tools/list` and a successful authorized operation are the evidence of access. See [verify a private round trip]({{ '/Using-Dense-Mem/#verify-a-private-round-trip' | relative_url }}).

### Check The Server Build

After authenticating, inspect the server identity in your host's protocol response:

| MCP protocol | Compiled build identifier |
| --- | --- |
| `2025-11-25` | `initialize` response: `result.serverInfo.version` |
| `2026-07-28` | `server/discover` response: `result._meta["io.modelcontextprotocol/serverInfo"].version` |

This identifier uses the same bounded build-version resolver as operator diagnostics. A directly built image records its compiled build label; development/PR images can report `run-*` or `test-<PR>`. Without a valid explicit stamp, the resolver uses a valid Go module version, then `development`.

Automatic RC candidates built by the [verified-candidate workflow](https://github.com/markhuangai/dense-mem/tree/70a4020403d98e40d82ef7da651df4dcfc69639e) compile the final RC identifier before testing and publish the tested image digest. Earlier promoted previews can still report `test-<PR>`. Promotion preserves the executable, so stable and `latest` aliases can differ from the compiled identifier. For support, record the reported version and deployed image digest or source revision; two pushes to one PR can share the same compiled identifier.

The build identifier, separately maintained release label, Dense-Mem tool contract version, and negotiated MCP protocol revision serve different purposes. Use authenticated `tools/list` for the current schemas and available tools; version strings do not establish feature or scope access. This behavior is documented at the [implementation revision](https://github.com/markhuangai/dense-mem/blob/ee8d1333ca4cc6a4f07bd4b1ad224e8ada4c20d4/internal/mcp/sdk_server.go); source availability does not establish deployment availability.

For desktop or stdio-only hosts with an already mounted raw API key, use the Node stdio bridge from source revision [`091d22d66c5e`](https://github.com/markhuangai/dense-mem/tree/091d22d66c5e753bf69aecb27299e6aed15562da). Published npm `0.1.0` lacks file-backed keys. From that source repository root:

```bash
npm ci --prefix packages/mcp-proxy
DENSE_MEM_MCP_URL="https://memory.example.com/mcp" \
DENSE_MEM_API_KEY_FILE=/run/secrets/dense_mem_api_key \
node packages/mcp-proxy/bin/dense-mem-mcp-proxy.js
```

Replace the example URL with the exact public MCP URL from **Connect**, including its mount prefix, and the file path with a readable mounted file in the bridge host. Configure the host to launch that checkout entrypoint with these environment settings. Store only the key’s path in host configuration; keep its contents out of environment variables and command arguments. The bridge reads the key once at startup; restart it after replacing or rotating the secret. An invalid file stops startup before any request. See the [pinned package README](https://github.com/markhuangai/dense-mem/blob/091d22d66c5e753bf69aecb27299e6aed15562da/packages/mcp-proxy/README.md#mounted-api-key-source-checkout) for file format and credential precedence, and [implementation #965](https://github.com/markhuangai/dense-mem/pull/965). Source availability does not establish an installed package or deployed server revision.

## Browser Sign-In

Use these steps when Dense-Mem owns MCP sign-in and the host supports Streamable HTTP and OAuth. Configure `PUBLIC_BASE_URL` for the public HTTPS address. If an external authorization server owns sign-in, follow its registration and login requirements. [MCP OAuth authority]({{ '/Configuration/#mcp-oauth-authority' | relative_url }}) · [Implementation status]({{ '/Documentation-Maintenance/#implementation-status' | relative_url }})

1. Enter your deployment’s complete URL, such as `https://memory.example.com/mcp`, and start the OAuth connection. Leave optional client ID and secret fields blank. The client supplies a URL identifying its metadata document or registers dynamically.
2. On Dense-Mem’s consent page, enter the team API key (not the operator’s Control token) in **Team key** and select **Verify key**. Check the team in the preview. Alternatively, use configured company SSO and choose an eligible team. Keep the key out of the URL and OAuth client settings.
3. Select **Connect**. The client exchanges a single-use authorization code using S256 PKCE and uses its access token for MCP. Clients that support automatic renewal replace their refresh token after each successful refresh. Verify the team and available tools in the host.

Dense-Mem’s [built-in OAuth implementation](https://github.com/markhuangai/dense-mem/blob/73e15e05950ffbea3328060ccd0d1ec0a44c57f0/internal/service/access/oauth_as_tokens.go) supports public clients without a shared secret. Check the deployed build for support for clients advertising multiple authentication methods or grants. The client must offer public authentication (`none`) and authorization code flow. A client requiring a private key or client secret needs a compatible authorization server.

| URL | Use |
| --- | --- |
| `<base>/mcp` | Default. Each approval binds one team to one grant. The same client can hold independent approvals for different teams if it accepts duplicate URLs. |
| `<base>/mcp/c/<name>` | Use a distinct name for each connection when the host requires unique URLs. The name conveys no team or permissions. |

A name starts with a letter or digit and contains up to 64 letters, digits, underscores, or hyphens. For example, use `/mcp/c/research` and `/mcp/c/support` if the host reports `A server with this URL already exists`. Dense-Mem's built-in authorization binds access and refresh tokens to the exact approved resource. Approving or revoking one connection leaves other grants and the active portal workspace independent.

The consent page offers two sign-in methods:

| | Team API key | SSO |
| --- | --- | --- |
| Sign-in | Paste a key. The page previews the team, role, scopes, and memory access before you approve. | Sign in with an enabled provider if needed, then pick one entitled team. |
| Connection acts as | That credential, under its rate limit. | Your membership in the chosen team. |
| Private memory | The credential's private space. | Your membership's private space. |
| Ends when | The key is revoked, rotated, retired, or expires. | The identity, membership, entitlement, or provider is disabled. |

Either connection also ends when you revoke it in [Connected apps]({{ '/Portals-And-API-Keys/#connected-apps' | relative_url }}), when an operator revokes it, or after thirty days without a token refresh. An SSO connection can end sooner when the provider cannot renew group membership without a new login. Sign in again to reconnect. Token and revocation rules are in [Request Lifecycle And Security]({{ '/Request-Lifecycle-And-Security/#built-in-authorization-server' | relative_url }}).

| Host | Browser sign-in setup |
| --- | --- |
| ChatGPT | Add the HTTPS MCP URL as a custom app, choose OAuth and complete browser sign-in. Leave optional OAuth credentials blank. |
| Claude Desktop, Claude.ai | Add a custom connector with the URL, then complete the browser sign-in. Repeat with another `/mcp/c/<name>` URL for each additional team. |
| Gemini on Windows | Enter the complete MCP URL in the custom app configuration and start the OAuth connection. |
| Claude Code | `claude mcp add --transport http dense-mem-research "https://memory.example.com/mcp/c/research"`, then `claude mcp login dense-mem-research`. |
| Codex | `codex mcp add dense-mem-research --url "https://memory.example.com/mcp/c/research"`, then `codex mcp login dense-mem-research`. Keep `tool_timeout_sec = 240` as in the [Codex](#codex) example. |

The CLI commands were checked against the help output of Claude Code 2.1.331 and Codex 0.172.0; connector menus and OAuth handling are host behavior. A host configured with a static `Authorization` header keeps using that key and does not start browser sign-in. The examples below use the static-header form, which remains supported.

## OpenClaw: Two Trusted Agents

For OpenClaw `2026.12.2`, merge this fragment into your existing configuration for two mutually trusted agents, `research` and `clinic`. Supply the shared MCP URL copied from Dense-Mem **Connect** as `DENSE_MEM_MCP_URL`, and two separately created API credentials through the gateway's private environment. Do not reuse one credential under two aliases: that reuses the same Dense-Mem private space.

```json
{
  "mcp": {
    "servers": {
      "researchmem": {
        "transport": "streamable-http",
        "url": "${DENSE_MEM_MCP_URL}",
        "headers": { "Authorization": "Bearer ${DENSE_MEM_RESEARCH_API_KEY}" },
        "requestTimeoutMs": 240000
      },
      "clinicmem": {
        "transport": "streamable-http",
        "url": "${DENSE_MEM_MCP_URL}",
        "headers": { "Authorization": "Bearer ${DENSE_MEM_CLINIC_API_KEY}" },
        "requestTimeoutMs": 240000
      }
    }
  },
  "agents": {
    "ownership": "explicit",
    "entries": {
      "research": { "tools": { "deny": ["clinicmem__*"] } },
      "clinic": { "tools": { "deny": ["researchmem__*"] } }
    }
  }
}
```

Append these denials to any existing agent deny lists. The fragment adds no allowlist and preserves unrelated tool exposure; earlier global, provider, sandbox, and session restrictions still apply. OpenClaw names tools `<server>__<tool>`, so `research` may use `researchmem__recall_memory` while its sibling namespace is denied. No plugin or memory-slot replacement is needed.

To opt another agent out of these Dense-Mem connections, add `"tools": { "deny": ["researchmem__*", "clinicmem__*"] }` to that agent's `agents.entries.<id>` entry. An entry without these restrictions inherits its normal tool policies and may see both globally configured aliases. Adding an agent does not automatically exclude either connection. The roster sets `agents.ownership` to `explicit`; select the intended agent through an explicit binding or agent target rather than relying on the first entry.

These rules control host tool exposure. Dense-Mem authenticates each call with that connection's credential; aliases, agent names, and `user_id` do not establish server ownership. For private writes, explicitly set `target_space` to `private`. Separate credentials have separate private spaces, while authorized same-team shared Evidence intentionally remains readable. A gateway process and its operators remain one trust boundary; use isolated deployments for untrusted agents and separate Dense-Mem teams where team-shared memory must also be separated.

With the gateway stopped, check each saved connection:

```bash
openclaw mcp doctor researchmem --probe
openclaw mcp doctor clinicmem --probe
```

These commands validate configuration and connect/list server capabilities; they do not prove agent-level policy or Dense-Mem isolation. In explicitly selected `research` and `clinic` sessions, verify each agent can call its own alias and cannot call the sibling alias; verify an opted-out agent cannot call either. Inspect terminal outcomes rather than treating discovery or progress as a completed write. This host check does not establish server-side RLS enforcement.

The version-specific sources are OpenClaw [transport configuration](https://github.com/openclaw/openclaw/blob/8c9b2cb02e839b61a73c9ed0c605fb02f49f51c7/docs/cli/mcp/transports.md), [agent entries](https://github.com/openclaw/openclaw/blob/8c9b2cb02e839b61a73c9ed0c605fb02f49f51c7/docs/gateway/config-agents/entries-and-multi-agent.md), and [tool policy](https://github.com/openclaw/openclaw/blob/8c9b2cb02e839b61a73c9ed0c605fb02f49f51c7/docs/tools/multi-agent-sandbox-tools.md). Dense-Mem's accepted [credential/private-space contract](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/adr/0011-explicit-memory-destinations.md) and [authenticated MCP resources](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/adr/0024-builtin-mcp-oauth-authorization-server.md) govern server identity. Check your installed host and deployed Dense-Mem revision; these source references do not establish deployed availability.

## Claude Code

The installed Claude CLI exposes the HTTP transport/header form:

~~~bash
claude mcp add --transport http dense-mem   "http://127.0.0.1:8080/mcp"   --header "Authorization: Bearer $DENSE_MEM_API_KEY"
~~~

Point the command at the URL shown in **Connect**. Run
`claude mcp add --help` on the installed version before scripting the command
across machines.

## OpenCode V2

For OpenCode `v2.4.4`, merge this native MCP configuration into your project's `opencode.jsonc`. To use it across projects, put it in `~/.config/opencode/opencode.jsonc` instead. A project entry with the same server name replaces the entire global server object, so retain all connection fields when overriding it. No plugin is required.

```json
{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    "servers": {
      "densemem": {
        "type": "remote",
        "url": "{env:DENSE_MEM_MCP_URL}",
        "oauth": false,
        "headers": {
          "Authorization": "Bearer {env:DENSE_MEM_API_KEY}"
        }
      }
    }
  }
}
```

Supply `DENSE_MEM_MCP_URL` as the shared MCP URL copied from **Connect**, and make `DENSE_MEM_API_KEY` available privately to the OpenCode process. Keep the literal `{env:NAME}` references in JSON; `$NAME` is not substituted there. An unset variable becomes an empty string. `oauth: false` selects this static bearer setup. The default execution timeout already accommodates Dense-Mem's bounded calls.

Run from the configured project:

```bash
opencode mcp list
```

A successful connection is listed as:

```text
✓ densemem  connected
```

On a fresh project, if the first command prints `No MCP servers configured`, rerun it once after startup; if that persists, check the project directory and configuration location.

For `failed: ...`, check the effective project/global entry, URL, environment, and credential access privately; do not treat a listed but failed server as connected or share raw diagnostics containing secrets. Use `/mcps` to inspect/reconnect the server after correcting configuration. Connection status does not establish a completed memory operation; continue with [Verify The Connection](#verify-the-connection).

This syntax follows the version-pinned OpenCode [MCP guide](https://github.com/anomalyco/opencode/blob/5b84793faccfc258d866080ae3d9bdc3586c6ae9/services/site/src/docs/content/mcp-servers.mdx), [configuration locations](https://github.com/anomalyco/opencode/blob/5b84793faccfc258d866080ae3d9bdc3586c6ae9/services/site/src/docs/content/config.mdx), and [status command](https://github.com/anomalyco/opencode/blob/5b84793faccfc258d866080ae3d9bdc3586c6ae9/packages/cli/src/commands/handlers/mcp/list.ts). Dense-Mem's [Streamable HTTP implementation](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/internal/mcp/sdk_server.go) is the server contract; verify your installed host and deployed image rather than inferring availability from source.

## Codex

Codex uses config.toml for Streamable HTTP MCP servers:

~~~toml
[mcp_servers.dense_mem]
url = "http://127.0.0.1:8080/mcp"
bearer_token_env_var = "DENSE_MEM_API_KEY"
tool_timeout_sec = 240
enabled = true
~~~

Replace the example URL with the value copied from **Connect**. User
configuration normally lives at ~/.codex/config.toml; a trusted project can
use .codex/config.toml. Restart or refresh the host after changing
configuration, then use `codex mcp list` or `/mcp`.

Make `DENSE_MEM_API_KEY` available to the Codex process without committing it to
a configuration file. The 240-second client timeout allows the server's
180-second Remember budget plus transport overhead; it does not extend server
processing limits.

The version-sensitive source is the
[official Codex MCP documentation](https://developers.openai.com/codex/mcp).

## Node.js With The Official TypeScript SDK

Use Node.js 20 or newer in a separate directory. This example uses the official SDK's pinned 1.x API. Install it, save the module below as `recall.mjs`, then run it:

```bash
npm install --save-exact @modelcontextprotocol/sdk@1.32.2
node recall.mjs
```

Before running, supply `DENSE_MEM_MCP_URL` (the MCP URL from **Connect**) and `DENSE_MEM_API_KEY` through your private process environment or secret manager. Keep the key out of URLs, source files, and shell history.

If your HTTPS Dense-Mem endpoint requires an authorized HTTP forward proxy, run this same module with Node.js 24.x (checked on 24.22.3), enabling native environment-proxy support at process startup:

```bash
HTTPS_PROXY=http://proxy.example.com:8080 \
NODE_USE_ENV_PROXY=1 \
node recall.mjs
```

Replace the reserved proxy address with your operator-provided address. Keep `DENSE_MEM_MCP_URL` and the bearer credential in the private environment as above; do not put credentials in the proxy URL. This invocation uses the existing SDK transport and native fetch without another package. The `NODE_USE_ENV_PROXY` switch was introduced in Node.js 24.0.0; the SDK's Node.js 20 minimum does not establish support for this proxy setup.

Optionally supply `NO_PROXY=localhost,127.0.0.1` for destinations that should connect directly. Check inherited proxy variables and bypass exceptions before running; an exception matching your Dense-Mem hostname bypasses the proxy. Confirm the route with your operator's proxy records: a successful Recall alone does not prove it used the proxy. See Node.js 24.22.3's [startup switch](https://nodejs.org/download/release/v24.22.3/docs/api/cli.html#node_use_env_proxy1) and [proxy configuration](https://nodejs.org/download/release/v24.22.3/docs/api/http.html#built-in-proxy-support).

```javascript
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js";

const client = new Client({ name: "dense-mem-recall-example", version: "1.0.0" });
const options = { timeout: 240_000, maxTotalTimeout: 240_000 };
let stage = "configuration";
try {
  const endpoint = process.env.DENSE_MEM_MCP_URL;
  const key = process.env.DENSE_MEM_API_KEY;
  if (!endpoint || !key) throw new Error();
  const url = new URL(endpoint);
  if (url.username || url.password || url.search || url.hash) throw new Error();
  const transport = new StreamableHTTPClientTransport(url, {
    requestInit: { headers: { Authorization: `Bearer ${key}` } },
  });
  stage = "connection";
  await client.connect(transport, options);
  stage = "discovery";
  const catalog = await client.listTools({}, options);
  const recall = catalog.tools.find((tool) => tool.name === "recall_memory");
  if (!recall?.outputSchema) throw new Error();
  stage = "recall";
  const reply = await client.callTool({
    name: "recall_memory",
    arguments: { query: "Which database does this project use?", limit: 3 },
  }, undefined, options);
  stage = "result validation";
  const data = reply.structuredContent;
  if (reply.isError || !data) throw new Error();
  if (data.degradations.some((item) => item.required_failure)) throw new Error();
  console.log(`Recall returned ${data.results.length} result(s).`);
  if (data.degradations.length) {
    const optional = data.degradations.filter((item) => item.optional).length;
    console.warn(`Recall degraded: ${data.degradations.length} limitation(s), ${optional} optional; results may be incomplete.`);
  }
} catch {
  console.error(`Recall failed during ${stage}; check configuration, access, and server diagnostics privately.`);
  process.exitCode = 1;
} finally {
  try {
    await client.close();
  } catch {
    console.error("MCP client cleanup failed.");
    process.exitCode = 1;
  }
}
```

After discovery, the SDK validates structured results against the advertised output schema. This example makes one read-only call and prints counts rather than memory, credentials, or raw errors. Empty results with degradation are incomplete information, not proof that no memory exists. The client does not retry or write memory. The 240-second request ceiling includes transport headroom and does not extend server processing limits.

The example follows the exported [MCP output schema](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/internal/tools/registry/contract_schemas.go) and [Recall adapter](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/internal/tools/registry/contract_outputs.go) at application revision `ecb645f65f46`. Verify discovery against your deployed image; source contracts do not establish availability in an older release.

## Remember Progress

A supporting host can display changing status while `remember` remains pending. See the [processing sequence]({{ '/Write-Pipeline/#atomic-commit-and-deadlines' | relative_url }}) and [protocol examples]({{ '/Technical-Reference/#optional-progress' | relative_url }}).

Nginx response buffering can hold small MCP ready or progress frames while the response remains open, so a client may see no updates until completion. If your deployed Dense-Mem revision includes [proxy buffering control](https://github.com/markhuangai/dense-mem/blob/74f6d4234b3c83a08fe592f3530c04ef529f37ec/internal/http/handler/mcp_handler.go), successful GET and POST MCP event streams send `X-Accel-Buffering: no` before the first frame. Nginx honors this header by default and hides it from downstream clients. Ready and progress frames can then arrive while the call is pending.

An explicit proxy policy that ignores or overrides this control may still require `proxy_buffering off;` in the MCP location. See the [Nginx buffering reference](https://nginx.org/en/docs/http/ngx_http_proxy_module.html#proxy_buffering).

Illustrative text for a host that displays progress; each arrow replaces the running status:

~~~text
dense-mem · remember
  Preparing intake
          ↓
  Checking duplicate Evidence
          ↓
  Assessing Evidence
          ↓
  Preparing search state
          ↓
  Committing
          ↓
  Final result: saved Evidence or actionable error
~~~

The final line comes from the tool result. The sequence is abbreviated: a current server also reports partitioning, validation, Topic assignment, and provider waits or retries, and every other tool reports its own stages. A progress message alone never establishes success or a reason to resubmit.

| Client tested on 2026-11-12 | Observed CLI display | Verification limit |
| --- | --- | --- |
| Claude Code 2.1.288 | Live stage text before the terminal result. | Controlled presentation fixture; invocation remained host-dependent. IDE/desktop and a deployed Dense-Mem connection were not tested. |
| Codex 0.166.0 | Generic working/tool status without stage text, despite receiving all five notifications and the final result. | Controlled presentation fixture; app-server protocol support does not establish CLI or IDE rendering. |

The [client probes](https://github.com/markhuangai/dense-mem/pull/745) used numeric progress tokens. A valid final result alone does not prove that a host displays progress.

Claude Code documents automatic backgrounding of main-conversation MCP calls after two minutes by default; the task view retains the latest progress and later delivers the tool outcome. This is host behavior around the same server call. See [Claude Code's MCP reference](https://code.claude.com/docs/en/mcp#automatic-backgrounding-of-long-tool-calls).

Server progress emission requires no extra model inference. A host that only updates its UI needs no model turn for each update. Context injection or host-managed background-result handling can consume tokens; rendering, model resumption, correction, and retries remain client decisions.

## Verify The Connection

| Check | Expected behavior |
| --- | --- |
| Initialize and discover | Host negotiates protocol and reads the authenticated catalog. |
| Server build | Read the protocol-specific version above; retain the image digest or revision when distinguishing deployments. |
| Remember schema | Exact Evidence, explicit destination, retained key; retired graph fields absent. |
| Mutation outcome | Complete terminal receipt or typed failure, without required polling. |
| Recall | Eligible Evidence, current topic hints, conflicts, and explicit degradations. |
| Trace | Authorized `evidence_id`. |

Refresh tool discovery after upgrading; the MCP protocol revision and Dense-Mem contract version are different concepts. Feature/scopes can hide tools, and invocation rechecks the same gates.

## Session And Python Integrations

Use [Framework Integrations]({{ '/Framework-Integrations/' | relative_url }}) for the typed Python core, Google ADK memory service, and LangChain retriever. Exact private session intake is optional: send stable user-event IDs, original text/timestamps, and a retained complete request. External session/user identifiers never select authorization.

## Troubleshooting

| Symptom | Check |
| --- | --- |
| Initial `401` before sign-in | Expected for a protected MCP request. Check that the gateway forwards the `WWW-Authenticate` challenge and the client can read the advertised resource and authorization server metadata. The client opens the browser. |
| `405` before sign-in | Compare the time, HTTP method, path without query, status, challenge presence and server correlation ID in gateway and application logs. Check the upstream status and routing for the failing path. Omit raw headers, cookies, keys and authorization links from support reports. |
| `invalid_client` before consent | Check the deployed version, the client’s public HTTPS metadata document, its exact client ID, compatible authentication methods and grants, and the registered callback. A team key cannot resolve a client verification error. |
| `401` or `403` after sign-in | Check the bearer source, selected team, current credential or membership, and permitted scopes. |
| Missing tool | Current discovery, feature/provider configuration, and effective access. |
| Invalid parameters | Refresh schemas; remove retired graph fields and old trace handles. |
| Timeout or lost response | Preserve request/key and follow [unchanged-request recovery]({{ '/Write-Pipeline/#replay-and-recovery' | relative_url }}). |
| Browser works, MCP fails | Configure a bearer credential; browser cookies are deliberately separate. |
| No browser sign-in; discovery returns `404` | Check the public base and authority mode in Control. A customer IdP handles the login when it owns MCP OAuth. See [MCP OAuth authority]({{ '/Configuration/#mcp-oauth-authority' | relative_url }}). |
| Discovery returns `503` | An operator setting is invalid and discovery fails closed. Report it to the operator. |
| `A server with this URL already exists` | Use a different `/mcp/c/<name>` URL for each connection. |
| Consent denies the key or SSO team | Verify the key is active or ask your administrator to check the SSO group mapping for the intended team. |
| Old team URL returns `404` after upgrade | Switch the client to `<base>/mcp`. A direct-key client can keep its key. For OAuth, approve the new resource in the browser. |
| A signed-in connection starts returning `401` | The grant was revoked, its key rotated or revoked, or its refresh expired. Sign in again. |

Host CLI/config syntax can change independently of Dense-Mem. Verify the installed host's help when automating configuration.
