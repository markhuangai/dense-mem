import { spawnSync } from "node:child_process";
import { createHash, randomBytes, randomUUID } from "node:crypto";

const controlURL = requiredURL("DENSE_MEM_CONTROL_URL");
const userURL = requiredURL("DENSE_MEM_USER_URL");
const controlToken = requiredEnv("DENSE_MEM_CONTROL_TOKEN");
const entraMockURL = requiredURL("DENSE_MEM_ENTRA_MOCK_URL");
const composeProject = requiredEnv("DENSE_MEM_E2E_COMPOSE_PROJECT");
const composeFile = requiredEnv("DENSE_MEM_E2E_COMPOSE_FILE");

const controlHeaders = { Authorization: `Bearer ${controlToken}` };

await configureRuntimeIngress();
const provider = await createProvider();
const { connector, credential } = await createDirectoryConnector(provider.id);
await enterObserveMode(connector.id);
const scimToken = await issueSCIMToken(credential);
const user = await provisionUser(connector.id, scimToken);
const managerGroup = await provisionManagerGroup(connector.id, scimToken, user.id);
const unassignedGroup = await provisionUnassignedManagerGroup(connector.id, scimToken);
await verifyDirectoryPagination(connector.id, scimToken, user, [unassignedGroup, managerGroup]);
await verifyDirectoryStorageError(connector.id);
await activateDirectoryConnector(connector.id);
await createControlAdminGroup(provider.id);
await verifyConfiguredProviders(provider.id);

const userSession = await completeUserOIDCLogin(provider.id);
await verifyUserSession(userSession.session);

const controlSession = await completeControlOIDCLogin(provider.id);
await verifyControlSession(controlSession.session);
await assertLogoutCSRF(
  await completeUserOIDCLogin(provider.id),
  await completeControlOIDCLogin(provider.id),
);

await verifyMCPGroupRemoval(connector.id, scimToken, user.id, managerGroup, unassignedGroup, userSession);
await deactivateDirectoryUser(connector.id, scimToken, user.id);
await verifySessionsRevoked(userSession.session, controlSession.session);

await scimRequest(connector.id, scimToken, `/Users/${user.id}`, {
  method: "PATCH", body: { schemas: ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
    Operations: [{ op: "Replace", path: "active", value: true }] },
});
const reactivated = await completeUserOIDCLogin(provider.id);
const returned = await envelope(`${userURL}/ui/api/session`, { headers: { Cookie: reactivated.session } });
assert(returned.team.name === "Operations", "SCIM reactivation did not preserve the remaining team");
await deactivateDirectoryUser(connector.id, scimToken, user.id);
await expectResponse(`${userURL}/scim/v2/${connector.id}/Users/${user.id}`, {
  method: "DELETE", headers: { Authorization: `Bearer ${scimToken}`, "Content-Type": "application/scim+json" },
}, 204);

console.log("Entra SCIM compose e2e passed.");

async function configureRuntimeIngress() {
  await controlEnvelope("/control/api/config/sso", {
    method: "PATCH",
    body: {
      items: [
        { key: "PUBLIC_BASE_URL", value: userURL },
        { key: "SCIM_PUBLIC_BASE_URL", value: "https://scim.example.test" },
        { key: "CONTROL_PUBLIC_BASE_URL", value: "https://control.example.test" },
        { key: "SSO_COOKIE_SECURE", value: "false" },
      ],
    },
  });
}

async function createProvider() {
  return controlEnvelope("/control/api/sso/providers", {
    method: "POST",
    body: {
      name: "Compose Entra SCIM",
      kind: "azure_ad",
      issuer_url: "https://entra-mock:9443",
      tenant_id: "entra-tenant-1",
      identity_claim: "oid",
      client_id: "dense-mem-compose-e2e",
      client_secret_env: "",
      scopes: ["openid", "profile", "email"],
      group_claims: ["groups"],
      groups_endpoint: "",
      groups_scopes: [],
      enabled: true,
    },
  }, 201);
}

async function createDirectoryConnector(providerID) {
  const path = `/control/api/sso/providers/${providerID}/directory-connector`;
  const body = {
      group_pattern: "^gAD7485(?P<team>.+?)(?P<role>Readonly|Member|Manager)Permission$",
      role_entitlements: {
        Readonly: { role: "member", scopes: ["read"] },
        Member: { role: "member", scopes: ["read", "write"] },
        Manager: { role: "manager", scopes: ["read", "write"] },
      },
      max_auto_teams: 10,
  };
  const stale = structuredClone(body);
  stale.role_entitlements.Manager.scopes.push("feedback:read");
  await expectResponse(controlURL + path, { method: "POST", headers: { ...controlHeaders, "Content-Type": "application/json" }, body: JSON.stringify(stale) }, 422);
  // The successful create also proves the invalid request created no connector.
  return controlEnvelope(path, { method: "POST", body }, 201);
}

async function issueSCIMToken(credential) {
  const response = await expectResponse(`${userURL}/scim/oauth/token`, {
    method: "POST",
    headers: {
      Authorization: `Basic ${Buffer.from(`${credential.oauth_client_id}:${credential.oauth_client_secret}`).toString("base64")}`,
      "Content-Type": "application/x-www-form-urlencoded",
    },
    body: "grant_type=client_credentials",
  }, 200);
  const payload = await response.json();
  requireString(payload.access_token, "SCIM OAuth access token");
  return payload.access_token;
}

async function provisionUser(connectorID, token, name = "alex") {
  return scimRequest(connectorID, token, "/Users", {
    method: "POST",
    body: {
      schemas: ["urn:ietf:params:scim:schemas:core:2.0:User"],
      externalId: name === "alex" ? "entra-user-1" : `entra-${name}`,
      userName: `${name}@example.test`,
      displayName: name === "alex" ? "Alex Entra" : name,
      active: true,
      emails: [{ value: `${name}@example.test`, type: "work", primary: true }],
    },
  }, 201);
}

async function provisionManagerGroup(connectorID, token, userID) {
  return scimRequest(connectorID, token, "/Groups", {
    method: "POST",
    body: {
      schemas: ["urn:ietf:params:scim:schemas:core:2.0:Group"],
      externalId: "entra-research-manager",
      displayName: "gAD7485ResearchManagerPermission",
      members: [{ value: userID, type: "User" }],
    },
  }, 201);
}

async function provisionUnassignedManagerGroup(connectorID, token) {
  return scimRequest(connectorID, token, "/Groups", {
    method: "POST",
    body: {
      schemas: ["urn:ietf:params:scim:schemas:core:2.0:Group"],
      externalId: "entra-operations-manager",
      displayName: "gAD7485OperationsManagerPermission",
      members: [],
    },
  }, 201);
}

async function verifyDirectoryPagination(connectorID, token, user, groups) {
  const config = await scimRequest(connectorID, token, "/ServiceProviderConfig");
  assert(config.filter?.maxResults === 100, "SCIM did not advertise the supported page maximum");
  for (const [kind, resources, nameField] of [["Users", [user], "userName"], ["Groups", groups, "displayName"]]) {
    for (const count of [undefined, 0, 1, 100, 101]) {
      const query = count === undefined ? "" : `?count=${count}`;
      const page = await scimRequest(connectorID, token, `/${kind}${query}`);
      const expectedLength = Math.min(count ?? 100, 100, resources.length);
      assert(page.totalResults === resources.length, `${kind} page changed its total`);
      assert(page.Resources?.length === expectedLength, `${kind} count=${count} returned the wrong number of resources`);
      assert(page.Resources.every((item, index) => item.id === resources[index].id), `${kind} page order changed`);
      assert(page.itemsPerPage === Math.min(count ?? 100, 100), `${kind} page did not preserve the protocol count`);
    }
    for (const startIndex of [2, resources.length + 1]) {
      const page = await scimRequest(connectorID, token, `/${kind}?startIndex=${startIndex}&count=1`);
      const expected = resources.slice(startIndex - 1, startIndex);
      assert(page.totalResults === resources.length, `${kind} offset changed its total`);
      assert(page.Resources?.length === expected.length, `${kind} offset returned the wrong page length`);
      assert(page.Resources.every((item, index) => item.id === expected[index].id), `${kind} offset selected the wrong resource`);
    }
    const resource = resources[0];
    for (const [field, value] of [[nameField, resource[nameField].toUpperCase()], ["externalId", resource.externalId], ["id", resource.id]]) {
      const page = await scimRequest(connectorID, token, `/${kind}?filter=${encodeURIComponent(`${field} eq ${JSON.stringify(value)}`)}&count=1`);
      assert(page.totalResults === 1 && page.Resources?.[0]?.id === resource.id, `${kind} supported filter changed its result`);
    }
    const injection = await scimRequest(connectorID, token, `/${kind}?filter=${encodeURIComponent(`${nameField} eq "' OR 1=1 --"`)}&count=100`);
    assert(injection.totalResults === 0 && injection.Resources?.length === 0, `${kind} filter value was treated as SQL`);
    for (const filter of ['email eq "anything"', 'id eq "not-a-uuid"', `${nameField} ne "anything"`]) {
      const rejected = await scimRequest(connectorID, token, `/${kind}?filter=${encodeURIComponent(filter)}`, {}, 400);
      assert(rejected.scimType === "invalidFilter", `${kind} invalid filter changed its error classification`);
    }
    for (const authorization of ["", "Bearer wrong-pagination-token"]) {
      const rejected = await scimRequest(connectorID, token, `/${kind}?count=0`, { headers: { Authorization: authorization } }, 401);
      assert(!("totalResults" in rejected) && !("Resources" in rejected), `${kind} unauthorized metadata exposed directory results`);
    }
  }
  console.log("Entra SCIM pagination positive and adverse cases passed.");
}

function compose(args) {
  const result = spawnSync("docker", ["compose", "-p", composeProject, "-f", composeFile, ...args], {
    encoding: "utf8", maxBuffer: 20 * 1024 * 1024,
  });
  assert(!result.error && result.status === 0, "directory scenario Compose command failed");
  return result.stdout;
}

function setDirectoryFault(enabled) {
  const sql = enabled ? `
    CREATE FUNCTION public.dense_mem_e2e_directory_fault() RETURNS trigger
    LANGUAGE plpgsql AS $fault$ BEGIN
      RAISE EXCEPTION 'directory activation storage fixture';
    END $fault$;
    CREATE TRIGGER dense_mem_e2e_directory_fault BEFORE UPDATE OF status ON sso_directory_connectors
      FOR EACH ROW WHEN (NEW.status = 'active')
      EXECUTE FUNCTION public.dense_mem_e2e_directory_fault();
  ` : `
    DROP TRIGGER IF EXISTS dense_mem_e2e_directory_fault ON sso_directory_connectors;
    DROP FUNCTION IF EXISTS public.dense_mem_e2e_directory_fault();
  `;
  compose(["exec", "-T", "postgres", "sh", "-ec",
    'psql -X -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "$1"', "directory-fault", sql]);
}

async function verifyDirectoryStorageError(connectorID) {
  const path = `/control/api/sso/directory/connectors/${connectorID}`;
  const preview = await controlEnvelope(`${path}/preview`);
  const correlationID = randomUUID();
  setDirectoryFault(true);
  try {
    const error = await jsonResponse(`${controlURL}${path}/status`, {
      method: "POST",
      headers: { ...controlHeaders, "X-Correlation-ID": correlationID },
      body: { status: "active", preview_version: preview.version },
    }, 500);
    assert(!JSON.stringify(error).includes("directory activation storage fixture"), "public error includes the PostgreSQL cause");
  } finally {
    setDirectoryFault(false);
  }
  const log = compose(["logs", "--no-color", "--no-log-prefix", "server"]);
  const events = log.trim().split("\n").map((line) => {
    try { return JSON.parse(line); } catch { return null; }
  }).filter((record) => record?.msg === "directory_operation_failed" && record.correlation_id === correlationID);
  assert(events.length === 1 && JSON.stringify(events[0]).includes("directory activation storage fixture"),
    "console did not associate the database failure with the activation request");
  assert(!JSON.stringify(events[0]).includes(controlToken), "directory diagnostic contains a credential");
  const event = events[0];
  assert(event.connector_id === connectorID, "directory diagnostic has the wrong connector");
  assert(event.preview_version === preview.version, "directory diagnostic has the wrong preview version");
  assert(event.elapsed_ms >= 0, "directory diagnostic omitted elapsed time");
  const hash = createHash("sha256").update(JSON.stringify(event)).digest("hex");
  console.log(JSON.stringify({
    event: "directory_activation_diagnosed", correlation_id: correlationID, connector_id: connectorID,
    preview_version: event.preview_version, elapsed_ms: event.elapsed_ms, outcome: event.outcome,
    count: events.length, chunk_count: 0, verified_sha256: hash,
    cause: "postgres_write_failed", corrective_action: "restore PostgreSQL write availability and retry the current preview",
  }));
}

async function activateDirectoryConnector(connectorID) {
  const preview = await controlEnvelope(`/control/api/sso/directory/connectors/${connectorID}/preview`);
  requireString(preview.version, "directory preview version");
  assert(preview.candidates.some((candidate) => candidate.team_name === "Research" && candidate.binding_origin === "directory_created"), "preview did not include the expected directory-created Research team");

  const active = await controlEnvelope(`/control/api/sso/directory/connectors/${connectorID}/status`, {
    method: "POST",
    body: { status: "active", preview_version: preview.version },
  });
  assert(active.status === "active", "connector did not activate from the current preview");
}

async function enterObserveMode(connectorID) {
  const observing = await controlEnvelope(`/control/api/sso/directory/connectors/${connectorID}/status`, {
    method: "POST",
    body: { status: "observe", preview_version: "" },
  });
  assert(observing.status === "observe", "connector did not enter observe mode");
}

async function createControlAdminGroup(providerID) {
  const group = await controlEnvelope(`/control/api/sso/providers/${providerID}/control-admin-groups`, {
    method: "POST",
    body: { group_id: "entra-control-admins", group_name: "Entra control admins", enabled: true },
  }, 201);
  assert(group.group_id === "entra-control-admins", "control admin group was not stored");
}

async function verifyConfiguredProviders(providerID) {
  const userProviders = await envelope(`${userURL}/ui/api/sso/providers`);
  assert(userProviders.some((provider) => provider.id === providerID), "configured provider is missing from user sign-in options");

  const controlProviders = await envelope(`${controlURL}/control/auth/providers`);
  assert(controlProviders.some((provider) => provider.id === providerID), "configured provider is missing from control sign-in options");
}

async function completeUserOIDCLogin(providerID) {
  const start = await expectResponse(`${userURL}/ui/api/sso/start/${providerID}`, { redirect: "manual" }, 302);
  const authorization = rewriteMockURL(requireLocation(start, "user OIDC start"));
  const consent = await expectResponse(authorization, { redirect: "manual" }, 302);
  const callback = requireLocation(consent, "user OIDC authorization");
  assert(new URL(callback).origin === new URL(userURL).origin, "user OIDC callback did not use the configured public ingress");
  const completed = await expectResponse(callback, { redirect: "manual" }, 302);
  return {
    session: cookieFromResponse(completed, "dense_mem_sso_session"),
    csrf: cookieFromResponse(completed, "dense_mem_sso_csrf"),
  };
}

async function completeControlOIDCLogin(providerID) {
  const start = await expectResponse(`${controlURL}/control/auth/start/${providerID}`, { redirect: "manual" }, 302);
  const authorization = rewriteMockURL(requireLocation(start, "control OIDC start"));
  const consent = await expectResponse(authorization, { redirect: "manual" }, 302);
  const callback = rewriteControlCallback(requireLocation(consent, "control OIDC authorization"));
  const completed = await expectResponse(callback, { redirect: "manual" }, 302);
  return {
    session: cookieFromResponse(completed, "dense_mem_control_session"),
    csrf: cookieFromResponse(completed, "dense_mem_control_csrf"),
  };
}

async function assertLogoutCSRF(userSession, controlSession) {
  const userMissing = await expectResponse(`${userURL}/ui/api/sso/logout`, {
    method: "POST",
    headers: { Cookie: userSession.session },
  }, 403);
  assert(userMissing.status === 403, "user SSO logout without CSRF was not rejected");
  const controlMissing = await expectResponse(`${controlURL}/control/auth/logout`, {
    method: "POST",
    headers: { Cookie: controlSession.session },
  }, 403);
  assert(controlMissing.status === 403, "control logout without CSRF was not rejected");
  const userValid = await expectResponse(`${userURL}/ui/api/sso/logout`, {
    method: "POST",
    headers: { Cookie: `${userSession.session}; ${userSession.csrf}`, "X-Dense-Mem-CSRF": cookieValue(userSession.csrf) },
  }, 200);
  assert(userValid.status === 200, "user SSO logout with CSRF did not succeed");
  const controlValid = await expectResponse(`${controlURL}/control/auth/logout`, {
    method: "POST",
    headers: { Cookie: `${controlSession.session}; ${controlSession.csrf}`, "X-Dense-Mem-Control-CSRF": cookieValue(controlSession.csrf) },
  }, 204);
  assert(controlValid.status === 204, "control logout with CSRF did not succeed");
}

async function verifyUserSession(sessionCookie) {
  const session = await envelope(`${userURL}/ui/api/session`, { headers: { Cookie: sessionCookie } });
  assert(session.credential === null, "user SSO session unexpectedly exposed a direct credential");
  assert(session.team?.name === "Research", "user SSO session did not receive the directory-created Research team");
  assert(session.membership?.team_id === session.team?.id, "user SSO session membership did not match the selected team");
  assert(session.membership?.grants?.includes("read"), "user SSO session did not expose its read grant");
  assert(session.teams?.length === 1, "OIDC-only group claims granted a team that SCIM did not provision");
  assert(session.teams[0]?.team?.name === "Research", "SCIM membership was not the sole active directory entitlement source");
  assert(session.teams[0]?.membership?.team_id === session.team?.id, "SCIM team option omitted its membership");
}

async function verifyControlSession(sessionCookie) {
  const session = await envelope(`${controlURL}/control/api/session`, { headers: { Cookie: sessionCookie } });
  assert(session.auth_method === "sso", "control session did not authenticate through SSO");
}

async function verifyMCPGroupRemoval(connectorID, scimToken, userID, researchGroup, operationsGroup, session) {
  const add = async operation => scimRequest(connectorID, scimToken, `/Groups/${operationsGroup.id}`, {
    method: "PATCH", body: { schemas: ["urn:ietf:params:scim:api:messages:2.0:PatchOp"], Operations: [operation] },
  });
  const members = [{ value: userID, type: "User" }];
  await add({ op: "Add", path: "members", value: members });
  for (const [name, withPath] of [["bob", true], ["carol", false]]) {
    const extra = await provisionUser(connectorID, scimToken, name);
    const incoming = [{ value: extra.id, type: "User" }];
    await add(withPath ? { op: "Add", path: "members", value: incoming } : { op: "Add", value: { members: incoming } });
    members.push(...incoming);
    const group = await scimRequest(connectorID, scimToken, `/Groups/${operationsGroup.id}`);
    for (const expected of members) {
      assert(group.members.filter(member => member.value === expected.value).length === 1, "SCIM Add lost or duplicated a user");
    }
  }
  const current = await envelope(`${userURL}/ui/api/session`, { headers: { Cookie: session.session } });
  const research = current.teams.find((item) => item.team.name === "Research");
  const operations = current.teams.find((item) => item.team.name === "Operations");
  assert(research && operations, "SCIM did not grant both team memberships");
  const redirect = "http://127.0.0.1:47613/callback";
  const client = await jsonResponse(`${userURL}/oauth/register`, {
    method: "POST", body: { client_name: "SCIM employee MCP", redirect_uris: [redirect], grant_types: ["authorization_code", "refresh_token"], response_types: ["code"], token_endpoint_auth_method: "none" },
  }, 201);
  const tokenRequest = (values, expected = 200) => jsonResponse(`${userURL}/oauth/token`, {
    method: "POST", headers: { "Content-Type": "application/x-www-form-urlencoded" },
    body: new URLSearchParams({ client_id: client.client_id, ...values }).toString(),
  }, expected);
  const authorize = async (teamID) => {
    const verifier = randomBytes(32).toString("base64url");
    const state = randomBytes(16).toString("base64url");
    const query = new URLSearchParams({ client_id: client.client_id, redirect_uri: redirect, response_type: "code", code_challenge_method: "S256", code_challenge: createHash("sha256").update(verifier).digest("base64url"), state, resource: `${userURL}/mcp` });
    const started = await expectResponse(`${userURL}/oauth/authorize?${query}`, { redirect: "manual" }, 302);
    const location = new URL(requireLocation(started, "MCP authorization"), userURL);
    const requestID = location.searchParams.get("request");
    requireString(requestID, "MCP request ID");
    const binding = cookieFromResponse(started, "dense_mem_oauth_browser");
    const headers = { Cookie: `${binding}; ${session.session}; ${session.csrf}`, "Sec-Fetch-Site": "same-origin" };
    const view = await envelope(`${userURL}/oauth/requests/${requestID}`, { headers });
    const approved = await envelope(`${userURL}/oauth/requests/${requestID}/approve`, {
      method: "POST", headers: { ...headers, "X-Dense-Mem-OAuth-CSRF": view.csrf_token, "X-Dense-Mem-CSRF": cookieValue(session.csrf) },
      body: { method: "sso", team_id: teamID },
    });
    const callback = new URL(approved.redirect_url);
    assert(callback.searchParams.get("state") === state && callback.searchParams.get("iss") === userURL, "MCP callback did not preserve state and issuer");
    return tokenRequest({ grant_type: "authorization_code", code: callback.searchParams.get("code"), code_verifier: verifier, redirect_uri: redirect, resource: `${userURL}/mcp` });
  };
  const first = await authorize(research.team.id);
  let second = await authorize(operations.team.id);
  assert(first.access_token !== second.access_token, "SCIM team connections shared a token");
  const mcp = (token, expected = 200) => jsonResponse(`${userURL}/mcp`, {
    method: "POST", headers: { Authorization: `Bearer ${token}`, Accept: "application/json", "MCP-Protocol-Version": "2025-11-25" },
    body: { jsonrpc: "2.0", id: 1, method: "tools/list", params: {} },
  }, expected);
  assert((await mcp(first.access_token)).result?.tools?.length > 0, "Research MCP connection did not list tools");
  assert((await mcp(second.access_token)).result?.tools?.length > 0, "Operations MCP connection did not list tools");
  const switched = await envelope(`${userURL}/ui/api/sso/team`, {
    method: "POST", headers: { Cookie: `${session.session}; ${session.csrf}`, "X-Dense-Mem-CSRF": cookieValue(session.csrf) },
    body: { team_id: operations.team.id },
  });
  assert(switched.team?.id === operations.team.id, "portal session did not select the surviving team");
  await scimRequest(connectorID, scimToken, `/Groups/${researchGroup.id}`, {
    method: "PATCH", body: { schemas: ["urn:ietf:params:scim:api:messages:2.0:PatchOp"], Operations: [{ op: "Replace", path: "members", value: [] }] },
  });
  await mcp(first.access_token, [401, 403]);
  const rejected = await tokenRequest({ grant_type: "refresh_token", refresh_token: first.refresh_token }, 400);
  assert(rejected.error === "invalid_grant", "Removed SCIM team refreshed its MCP grant");
  assert((await mcp(second.access_token)).result?.tools?.length > 0, "Removing Research denied Operations");
  second = await tokenRequest({ grant_type: "refresh_token", refresh_token: second.refresh_token });
  assert((await mcp(second.access_token)).result?.tools?.length > 0, "Operations MCP refresh lost access");
  const surviving = await envelope(`${userURL}/ui/api/session`, { headers: { Cookie: session.session } });
  assert(surviving.team?.id === operations.team.id, "session was already inactive before SCIM deactivation");
}

async function deactivateDirectoryUser(connectorID, token, userID) {
  await scimRequest(connectorID, token, `/Users/${userID}`, {
    method: "PATCH",
    body: {
      schemas: ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
      Operations: [{ op: "Replace", path: "active", value: false }],
    },
  }, 200);
}

async function verifySessionsRevoked(userSessionCookie, controlSessionCookie) {
  const [userResponse, controlResponse] = await Promise.all([
    fetch(`${userURL}/ui/api/session`, { headers: { Cookie: userSessionCookie } }),
    fetch(`${controlURL}/control/api/session`, { headers: { Cookie: controlSessionCookie } }),
  ]);
  assert(userResponse.status >= 400, "SCIM deactivation did not invalidate the user SSO session");
  assert(controlResponse.status >= 400, "SCIM deactivation did not invalidate the control SSO session");
}

async function controlEnvelope(path, options = {}, expectedStatus = 200) {
  return envelope(`${controlURL}${path}`, {
    ...options,
    headers: { ...controlHeaders, ...(options.headers ?? {}) },
  }, expectedStatus);
}

async function scimRequest(connectorID, token, path, options = {}, expectedStatus = 200) {
  return jsonResponse(`${userURL}/scim/v2/${connectorID}${path}`, {
    ...options,
    headers: {
      Authorization: `Bearer ${token}`,
      "Content-Type": "application/scim+json",
      ...(options.headers ?? {}),
    },
  }, expectedStatus);
}

async function envelope(url, options = {}, expectedStatus = 200) {
  const payload = await jsonResponse(url, options, expectedStatus);
  if (!payload || typeof payload !== "object" || !("data" in payload)) {
    throw new Error(`expected a data envelope from ${safeURL(url)}`);
  }
  return payload.data;
}

async function jsonResponse(url, options = {}, expectedStatus = 200) {
  const response = await expectResponse(url, options, expectedStatus);
  try {
    return await response.json();
  } catch {
    throw new Error(`expected JSON from ${safeURL(url)}`);
  }
}

async function expectResponse(url, options, expectedStatus) {
  const headers = new Headers(options.headers ?? {});
  let body = options.body;
  if (body !== undefined && typeof body !== "string") {
    headers.set("Content-Type", headers.get("Content-Type") ?? "application/json");
    body = JSON.stringify(body);
  }
  const response = await fetch(url, { ...options, headers, body });
  const expected = Array.isArray(expectedStatus) ? expectedStatus : [expectedStatus];
  if (!expected.includes(response.status)) {
    throw new Error(`${options.method ?? "GET"} ${safeURL(url)} returned ${response.status}`);
  }
  return response;
}

function rewriteMockURL(location) {
  const destination = new URL(location);
  assert(destination.hostname === "entra-mock" && destination.port === "9443", "OIDC start did not target the isolated Entra mock");
  const publicMock = new URL(entraMockURL);
  destination.protocol = publicMock.protocol;
  destination.host = publicMock.host;
  return destination.toString();
}

function rewriteControlCallback(location) {
  const destination = new URL(location);
  assert(destination.origin === "https://control.example.test", "control OIDC callback did not use the configured HTTPS ingress");
  const localControl = new URL(controlURL);
  destination.protocol = localControl.protocol;
  destination.host = localControl.host;
  return destination.toString();
}

function requireLocation(response, label) {
  const location = response.headers.get("location");
  if (!location) {
    throw new Error(`${label} did not return a redirect`);
  }
  return location;
}

function cookieFromResponse(response, name) {
  const values = typeof response.headers.getSetCookie === "function"
    ? response.headers.getSetCookie()
    : [response.headers.get("set-cookie") ?? ""];
  const prefix = `${name}=`;
  const cookie = values.find((value) => value.startsWith(prefix) && cookieValue(value.split(";")[0]) !== "");
  if (!cookie) {
    throw new Error(`${name} was not set after OIDC callback`);
  }
  const separator = cookie.indexOf(";");
  return separator === -1 ? cookie : cookie.slice(0, separator);
}

function cookieValue(cookie) {
  const separator = cookie.indexOf("=");
  return separator === -1 ? "" : cookie.slice(separator + 1);
}

function safeURL(value) {
  const url = new URL(value);
  return `${url.origin}${url.pathname}`;
}

function requiredEnv(name) {
  const value = process.env[name]?.trim();
  if (!value) {
    throw new Error(`${name} is required`);
  }
  return value;
}

function requiredURL(name) {
  const value = requiredEnv(name).replace(/\/$/, "");
  const url = new URL(value);
  if (url.protocol !== "http:" && url.protocol !== "https:") {
    throw new Error(`${name} must be an HTTP URL`);
  }
  return value;
}

function requireString(value, label) {
  if (typeof value !== "string" || value.trim() === "") {
    throw new Error(`${label} is missing`);
  }
}

function assert(condition, message) {
  if (!condition) {
    throw new Error(message);
  }
}
