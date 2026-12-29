#!/usr/bin/env node

import { deepStrictEqual } from "node:assert/strict";
import { createHash, randomBytes, randomUUID } from "node:crypto";
import { spawnSync } from "node:child_process";
import { appendFileSync, readFileSync, writeFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { remember } from "./decision_providers/rpc.mjs";

const scenario = requiredEnv("DENSE_MEM_E2E_SCENARIO");
const userURL = requiredEnv("DENSE_MEM_USER_URL").replace(/\/$/, "");
const mcpPublicBaseURL = requiredEnv("DENSE_MEM_E2E_MCP_PUBLIC_BASE_URL").replace(/\/$/, "");
const controlURL = requiredEnv("DENSE_MEM_CONTROL_URL").replace(/\/$/, "");
const controlToken = requiredEnv("DENSE_MEM_CONTROL_TOKEN");
const seedTeamID = requiredEnv("DENSE_MEM_E2E_TEAM_ID");
const seedTeamName = requiredEnv("DENSE_MEM_E2E_TEAM_NAME");
const apiKey = requiredEnv("DENSE_MEM_E2E_API_KEY");
const oauthInternalURL = requiredEnv("DENSE_MEM_E2E_OAUTH_INTERNAL_URL").replace(/\/$/, "");
const oauthMockURL = requiredEnv("DENSE_MEM_E2E_OAUTH_MOCK_URL").replace(/\/$/, "");
const oauthFixtureToken = requiredEnv("DENSE_MEM_E2E_OAUTH_FIXTURE_TOKEN");
const ssoSessionToken = requiredEnv("DENSE_MEM_E2E_SSO_SESSION_TOKEN");
const ssoCSRFToken = requiredEnv("DENSE_MEM_E2E_SSO_CSRF_TOKEN");
const resultFile = requiredEnv("DENSE_MEM_E2E_RESULT_FILE");
const composeProject = requiredEnv("DENSE_MEM_E2E_COMPOSE_PROJECT");
const composeFile = requiredEnv("DENSE_MEM_E2E_COMPOSE_FILE");
// Private mktemp file (not the result file) that carries raw secrets to the
// post-Playwright scan. scripts/e2e-scenario.sh creates and removes it.
const secretHandoffFile = requiredEnv("DENSE_MEM_E2E_OAUTH_SECRET_FILE");
const runID = `oauth-mcp-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
const logSentinel = `oauth-private-token-sentinel-${randomUUID()}`;
const issuedTokens = [oauthFixtureToken];
const credentialLogExpectations = [];
// Phase 2 adverse paths must be diagnosable from correlated stage/reason_code logs.
const oauthLogExpectations = [];
let nativeRenewalProviderID;
let rpcID = 0;

if (scenario !== "mcp_oauth") {
  throw new Error(`unsupported OAuth E2E scenario ${scenario}`);
}

if (process.env.DENSE_MEM_E2E_OAUTH_FINAL_SECRET_SCAN === "1") {
  // Runs after both Playwright specs: rescan Phase 2 secrets and every secret
  // the browser specs produced across logs and persistence.
  const secrets = readSecretHandoff();
  assertNoOAuthSecretsPersisted(secrets);
  assertNoSecretsInServerLogs(serverLogs(), secrets);
  console.log(JSON.stringify({ status: "ok", scenario, final_secret_scan: true, scanned_secrets: secrets.length }));
  process.exit(0);
}

// Phase 1: external IdP protected-resource mode. These checks are unchanged.
const secondTeam = await createTeam(`${runID} Team B`);
const thirdTeam = await createTeam(`${runID} Team C`);
await controlJSON("/config/sso", {
  method: "PATCH",
  body: { items: [{ key: "PUBLIC_BASE_URL", value: mcpPublicBaseURL }] },
});

const providerInputs = {
  entra: providerInput({
    name: `${runID} Entra`,
    kind: "azure_ad",
    tenantID: "dense-mem-e2e-tenant",
    identityClaim: "oid",
    audience: "dense-mem-entra",
    algorithm: "RS256",
    scopeClaim: "scp",
    teamClaim: "dense_mem_team_id",
    mappings: [
      ["memory.read", ["read"]],
      ["memory.write", ["write"]],
    ],
  }),
  pingone: providerInput({
    name: `${runID} PingOne`,
    kind: "pingone",
    identityClaim: "sub",
    audience: "urn:dense-mem:pingone",
    algorithm: "PS256",
    scopeClaim: "scope",
    jwksSource: "static",
    mappings: [
      ["ping.read", ["read"]],
      ["ping.write", ["write"]],
    ],
  }),
  generic: providerInput({
    name: `${runID} Generic OIDC`,
    kind: "generic_oidc",
    identityClaim: "sub",
    audience: "https://dense-mem.example.test/mcp",
    algorithm: "ES256",
    scopeClaim: "permissions",
    teamClaim: "dense_mem_team_id",
    mappings: [
      ["generic.read", ["read"]],
      ["generic.write", ["write"]],
    ],
  }),
};

const strictProviderResponse = await controlRaw("/sso/providers", {
  method: "POST",
  body: { ...providerInputs.generic, unsupported_field: true },
});
assert(strictProviderResponse.status === 422, "provider configuration accepted an unknown field");

const providers = {};
for (const name of ["entra", "pingone", "generic"]) {
  providers[name] = (await controlJSON("/sso/providers", { method: "POST", body: providerInputs[name] })).data;
  assertUUID(providers[name]?.id, `${name} provider ID`);
}

const entraTeamAMapping = await createMapping(providers.entra.id, seedTeamID, "oauth-team-a", ["read", "write"]);
await createMapping(providers.entra.id, secondTeam.id, "oauth-team-b", ["read", "write"]);
await createMapping(providers.pingone.id, seedTeamID, "ping-team", ["read", "write"]);
await createMapping(providers.generic.id, seedTeamID, "generic-team", ["read", "write"]);
await createMapping(providers.generic.id, secondTeam.id, "generic-team-b", ["read", "write"]);

const identities = {
  entra: identityFixture(providers.entra.id, "entra-user", true),
  pingone: identityFixture(providers.pingone.id, "pingone-user", true),
  generic: identityFixture(providers.generic.id, "generic-user", true),
  noMembership: identityFixture(providers.entra.id, "oauth-no-membership", true),
  disabled: identityFixture(providers.entra.id, "oauth-disabled", false),
  suspended: identityFixture(providers.entra.id, "oauth-suspended", true),
};

const memberships = [
  membershipFixture(identities.entra, seedTeamID, ["read"], "oauth-team-a", "active"),
  membershipFixture(identities.entra, secondTeam.id, ["read", "write"], "oauth-team-b", "active"),
  membershipFixture(identities.pingone, seedTeamID, ["read", "write"], "ping-team", "active"),
  membershipFixture(identities.generic, seedTeamID, ["read", "write"], "generic-team", "active"),
  membershipFixture(identities.generic, secondTeam.id, ["read", "write"], "generic-team-b", "active"),
  membershipFixture(identities.disabled, seedTeamID, ["read"], "oauth-disabled", "active"),
  membershipFixture(identities.suspended, seedTeamID, ["read"], "oauth-suspended", "suspended"),
];
seedOAuthPrincipals(Object.values(identities), memberships, memberships[0]);
assertProfilePrivateSpaces(identities.entra.id, [seedTeamID, secondTeam.id], thirdTeam.id);

const metadata = await publicJSON("/.well-known/oauth-protected-resource/mcp");
assert(metadata.status === 200, "unscoped RFC 9728 metadata was unavailable");
assert(metadata.payload.resource === `${mcpPublicBaseURL}/mcp`, "unscoped metadata resource did not use the configured public base URL");
assert(metadata.payload.resource_name === "Dense-Mem MCP", "metadata resource name changed");
assert(JSON.stringify(metadata.payload.bearer_methods_supported) === JSON.stringify(["header"]), "metadata bearer method changed");
for (const name of ["entra", "pingone", "generic"]) {
  assert(metadata.payload.authorization_servers?.includes(providerInputs[name].issuer_url), `${name} issuer was missing from metadata`);
}
for (const scope of ["memory.read", "memory.write", "ping.read", "ping.write", "generic.read", "generic.write"]) {
  assert(metadata.payload.scopes_supported?.includes(scope), `metadata omitted external scope ${scope}`);
}

await assertChallenge("/mcp", `${mcpPublicBaseURL}/.well-known/oauth-protected-resource/mcp`);
await assertRetiredMCPRoutes();
const apiUnscoped = await mcpTools(apiKey, "/mcp");
assertMCPTools(apiUnscoped, { present: ["recall_memory", "remember"] });
await assertMCPToolSuccess(apiKey, "/mcp", "recall_memory", { query: `${runID} static credential`, limit: 1 });

const cookieOnly = await mcpRequest(undefined, "/mcp", {
  Cookie: `dense_mem_sso_session=${ssoSessionToken}; dense_mem_sso_csrf=${ssoCSRFToken}`,
});
assert(cookieOnly.status === 401, "MCP accepted a browser SSO cookie without a bearer token");

const unmappedToken = await issueToken("entra", { claims: { dense_mem_team_id: seedTeamID, scp: "feedback:read" } });
const emptyCatalog = await mcpTools(unmappedToken, "/mcp");
assertMCPTools(emptyCatalog, {});
assert(emptyCatalog.names.size === 0, "unmapped bearer received tools");
const blockedRecall = await mcpRPC(unmappedToken, "/mcp", "tools/call", { name: "recall_memory", arguments: { query: runID } });
assert(blockedRecall.payload.error && !blockedRecall.payload.result, "unmapped bearer invoked Recall");

const entraTeamA = await issueToken("entra", {
  claims: { dense_mem_team_id: seedTeamID, log_sentinel: logSentinel },
});
const entraTeamATools = await mcpTools(entraTeamA, "/mcp");
assertMCPTools(entraTeamATools, { present: ["recall_memory", "remember", "retract_evidence"] });
await assertMCPToolSuccess(entraTeamA, "/mcp", "recall_memory", { query: `${runID} OAuth profile private`, limit: 1 });
const privateOAuthRequest = {
  target_space: "private", idempotency_key: `${runID}:private-oauth`,
  evidence: [{ content: "Dense-Mem stores durable memory in PostgreSQL.", source_type: "manual" }],
};
const privateOAuth = await mcpRPC(entraTeamA, "/mcp", "tools/call", { name: "remember", arguments: privateOAuthRequest });
assert(privateOAuth.payload.result?.isError !== true && privateOAuth.payload.result?.structuredContent?.processing_state === "completed", "team-read-only OAuth private Remember failed");
assert(privateOAuth.payload.result.structuredContent.space_kind === "private", "OAuth private memory was misrouted");
const sharedDenied = await mcpRPC(entraTeamA, "/mcp", "tools/call", { name: "remember", arguments: { ...privateOAuthRequest, target_space: "team_shared", idempotency_key: `${runID}:denied-shared` } });
assert(sharedDenied.payload.result?.isError === true && sharedDenied.payload.result?.structuredContent?.reason_code === "memory_write_denied", "team-read-only OAuth shared write was not denied");

const entraTeamB = await issueToken("entra", { claims: { dense_mem_team_id: secondTeam.id } });
const entraTeamBTools = await mcpTools(entraTeamB, "/mcp");
assertMCPTools(entraTeamBTools, { present: ["recall_memory", "remember"] });

const entraMultipleAudiences = await issueToken("entra", {
  claims: { aud: ["unrelated-audience", "dense-mem-entra"], dense_mem_team_id: seedTeamID },
});
assert((await mcpTools(entraMultipleAudiences, "/mcp")).status === 200, "valid audience array was rejected");

const ambiguous = await issueToken("entra", { omit: ["dense_mem_team_id"] });
for (const [path, kind] of [["/mcp", "default"], ["/mcp/c/second", "alias"]]) {
  const denied = await expectMCPError(ambiguous, path, 400, "team_required");
  expectOAuthLog(denied, "mcp_oauth_auth", "team_required", "multi-team token needs a signed team claim", "WARN", { auth_source: "external_oauth_idp", resource_kind: kind });
}

await assertMCPToolSuccess(entraTeamB, "/mcp", "recall_memory", { query: `${runID} Team B`, limit: 1 });
const nonMemberClaim = await issueToken("entra", { claims: { dense_mem_team_id: thirdTeam.id } });
await expectMCPError(nonMemberClaim, "/mcp", 403, "FORBIDDEN");

const pingToken = await issueToken("pingone");
assert((await mcpTools(pingToken, "/mcp")).status === 200, "PingOne PS256/static-JWKS token was rejected");
const genericToken = await issueToken("generic", { claims: { dense_mem_team_id: seedTeamID } });
assert((await mcpTools(genericToken, "/mcp")).status === 200, "generic OIDC ES256 token was rejected");

for (const test of [
  ["wrong issuer", { claims: { iss: `${oauthInternalURL}/unknown`, dense_mem_team_id: seedTeamID } }, 401, "AUTH_INVALID"],
  ["wrong audience", { claims: { aud: "wrong-audience", dense_mem_team_id: seedTeamID } }, 401, "AUTH_INVALID"],
  ["wrong key", { key: "wrong", claims: { dense_mem_team_id: seedTeamID } }, 401, "AUTH_INVALID"],
  ["unknown kid", { kid: "unknown", claims: { dense_mem_team_id: seedTeamID } }, 401, "AUTH_INVALID"],
  ["algorithm confusion", { header_alg: "PS256", sign_alg: "RS256", claims: { dense_mem_team_id: seedTeamID } }, 401, "AUTH_INVALID"],
  ["expired", { claims: { exp: Math.floor(Date.now() / 1000) - 120, dense_mem_team_id: seedTeamID } }, 401, "AUTH_EXPIRED"],
  ["not yet valid", { claims: { nbf: Math.floor(Date.now() / 1000) + 120, dense_mem_team_id: seedTeamID } }, 401, "AUTH_INVALID"],
  ["future issued at", { claims: { iat: Math.floor(Date.now() / 1000) + 120, dense_mem_team_id: seedTeamID } }, 401, "AUTH_INVALID"],
  ["duplicate header", { mode: "duplicate_header", claims: { dense_mem_team_id: seedTeamID } }, 401, "AUTH_INVALID"],
  ["duplicate claim", { mode: "duplicate_claim", claims: { dense_mem_team_id: seedTeamID } }, 401, "AUTH_INVALID"],
]) {
  const [label, options, status, code] = test;
  await expectMCPError(await issueToken("entra", options), "/mcp", status, code, label);
}

for (const claim of ["iss", "aud", "sub", "exp"]) {
  const options = { omit: [claim], claims: { dense_mem_team_id: seedTeamID } };
  await expectMCPError(await issueToken("entra", options), "/mcp", 401, "AUTH_INVALID", `missing ${claim}`);
}
await expectMCPError("not.a.jwt", "/mcp", 401, "AUTH_INVALID", "malformed JWT");

const noMembership = await issueToken("entra", { claims: { oid: identities.noMembership.subject, dense_mem_team_id: seedTeamID } });
await expectMCPError(noMembership, "/mcp", 403, "FORBIDDEN", "identity without membership");
const disabledIdentity = await issueToken("entra", { claims: { oid: identities.disabled.subject, dense_mem_team_id: seedTeamID } });
await expectMCPError(disabledIdentity, "/mcp", 403, "FORBIDDEN", "disabled identity");
const suspendedMembership = await issueToken("entra", { claims: { oid: identities.suspended.subject, dense_mem_team_id: seedTeamID } });
await expectMCPError(suspendedMembership, "/mcp", 403, "FORBIDDEN", "suspended membership");

await controlJSON(`/sso/providers/${providers.entra.id}/mappings/${entraTeamAMapping.id}`, { method: "DELETE" });
await expectMCPError(entraTeamA, "/mcp", 403, "FORBIDDEN", "revoked membership mapping");
await controlJSON(`/sso/providers/${providers.entra.id}/mappings/${entraTeamAMapping.id}`, {
  method: "PATCH",
  body: {
    team_id: seedTeamID,
    group_id: "oauth-team-a",
    group_name: "oauth-team-a",
    scopes: ["read", "write"],
    role: "member",
    enabled: true,
  },
});
assert((await mcpTools(entraTeamA, "/mcp")).status === 200, "restored membership mapping did not restore access");

await setMockState("generic", { active_key: "secondary" });
await delay(1_100);
const rotatedGeneric = await issueToken("generic", { claims: { dense_mem_team_id: seedTeamID } });
assert((await mcpTools(rotatedGeneric, "/mcp")).status === 200, "unknown rotated key did not trigger bounded JWKS refresh");
await setMockState("generic", { jwks_outage: true });
assert((await mcpTools(rotatedGeneric, "/mcp")).status === 200, "cached known key failed during a JWKS outage");
await delay(1_100);
const unavailableUnknownKey = await issueToken("generic", { key: "future", claims: { dense_mem_team_id: seedTeamID } });
await expectMCPError(unavailableUnknownKey, "/mcp", 503, "SERVICE_UNAVAILABLE", "unknown key during outage");
const statsAfterFailure = await mockJSON("/fixture/stats", { profile: "generic" });
await expectMCPError(unavailableUnknownKey, "/mcp", 503, "SERVICE_UNAVAILABLE", "repeated unknown key during outage");
const statsAfterRepeat = await mockJSON("/fixture/stats", { profile: "generic" });
assert(statsAfterRepeat.jwks_requests === statsAfterFailure.jwks_requests, "provider outage caused an unbounded repeat refresh");
await setMockState("generic", { jwks_outage: false });

await assertCredentialEntitlementRefresh();

// The activation below rewrites every provider's protected_resource_config, so
// scan Phase 1 persistence first, as the external-IdP scenario always has.
assertNoOAuthSecretsPersisted([...new Set([...issuedTokens, logSentinel])]);

// Phase 1 -> Phase 2: providers stay enabled for browser SSO, but no provider
// owns MCP protected-resource mode, so the built-in authorization server starts.
await activateBuiltinAuthorizationServer();

// Phase 2: built-in OAuth 2.1 authorization server through real HTTP.
await assertBuiltinAuthorizationServer();

const phaseSecrets = [...new Set([...issuedTokens, logSentinel])];
assertNoOAuthSecretsPersisted(phaseSecrets);
assertNoOAuthSecretsInLogs(phaseSecrets);
appendSecretHandoff("phase2", phaseSecrets);

const topicsTeam = process.env.DENSE_MEM_E2E_RUN_PLAYWRIGHT === "1"
  ? await seedTopicSourcesBrowserFixture(providers.entra.id)
  : undefined;

// Phase 3 (Playwright compose specs) runs from scripts/e2e-scenario.sh with this handoff.
assert(typeof secondTeam.name === "string" && secondTeam.name.length > 0, "second team name missing for the Playwright handoff");
writeFileSync(resultFile, JSON.stringify({
  status: "ok",
  scenario,
  tested_commit: requiredEnv("DENSE_MEM_E2E_COMMIT_SHA"),
  second_team_id: secondTeam.id,
  second_team_name: secondTeam.name,
  third_team_id: thirdTeam.id,
  topic_sources_team_id: topicsTeam,
  provider_profiles: ["entra-rs256-discovery", "pingone-ps256-static", "generic-es256-discovery-trailing-slash"],
  metadata_and_challenges: true,
  team_selection_and_scope_intersection: true,
  a_b_c_membership_private_authorization: true,
  mcp_tool_invocation_for_both_token_families: true,
  key_rotation_and_outage: true,
  api_key_compatibility: true,
  sso_owned_credential_cache_refresh_and_owner_ceiling: true,
  sso_refresh_outage_and_unmapped_group_denied: true,
  credential_actor_session_parity: true,
  credential_actor_expiry_revocation_csrf: true,
  credential_actor_correlated_logs: true,
  browser_cookie_rejected: true,
  token_persistence_and_log_scan: true,
  builtin_external_precedence_and_fail_closed: true,
  builtin_dormant_without_public_base_url: true,
  builtin_discovery_dcr_and_cimd_rejections: true,
  builtin_alias_connections_without_cookie_clobbering: true,
  builtin_resource_replay_and_private_spaces: true,
  builtin_code_refresh_replay_family_revocation: true,
  builtin_key_rotation_and_entitlement_revocation: true,
  builtin_grant_portals_and_correlated_logs: true,
}, null, 2));

console.log(JSON.stringify({
  status: "ok",
  scenario,
  tested_commit: requiredEnv("DENSE_MEM_E2E_COMMIT_SHA"),
  provider_profiles: 3,
  second_team_id: secondTeam.id,
}, null, 2));

async function assertCredentialEntitlementRefresh() {
  const membership = memberships.find((item) => item.identity === identities.generic);
  const session = randomUUID();
  const csrf = randomUUID();
  issuedTokens.push(session, csrf);
  const seed = postgresCommand(`
    BEGIN;
    SELECT set_config('app.tx_mode', 'system', true);
    INSERT INTO sso_sessions (session_hash, identity_id, provider_id, membership_id, team_id, csrf_hash, expires_at, created_at, last_seen_at)
    VALUES (${sqlLiteral(sha256(session))}, ${sqlLiteral(identities.generic.id)}::uuid,
      ${sqlLiteral(providers.generic.id)}::uuid, ${sqlLiteral(membership.id)}::uuid,
      ${sqlLiteral(seedTeamID)}::uuid, ${sqlLiteral(sha256(csrf))}, now()+interval '1 hour', now(), now());
    COMMIT;
  `);
  assert(seed.status === 0, "could not seed the generic SSO browser session");
  const created = await publicJSON("/ui/api/sso/credentials", {
    method: "POST",
    headers: { Cookie: `dense_mem_sso_session=${session}; dense_mem_sso_csrf=${csrf}`, "X-Dense-Mem-CSRF": csrf },
    body: { name: `${runID} Refresh`, scopes: ["read", "write"], rate_limit: 600 },
  });
  assert(created.status === 201, `SSO-owned credential creation returned HTTP ${created.status}`);
  const key = created.payload.data?.api_key;
  assert(typeof key === "string" && key.startsWith("dm_"), "SSO credential creation omitted its key");
  issuedTokens.push(key);
  const expire = () => {
    const result = postgresCommand(`BEGIN; SELECT set_config('app.tx_mode', 'system', true);
      UPDATE sso_entitlement_cache SET expires_at=now()-interval '1 second'
      WHERE provider_id=${sqlLiteral(providers.generic.id)}::uuid AND subject='generic-user'; COMMIT;`);
    assert(result.status === 0, "could not expire the SSO entitlement cache");
  };
  const before = await mockJSON("/fixture/stats", { profile: "generic" });
  expire();
  assertMCPTools(await mcpTools(key, "/mcp"), { present: ["remember", "recall_memory"] });
  const signedIn = await publicJSON("/ui/api/session", {
    method: "POST", headers: { Authorization: `Bearer ${key}` }, body: { remember: false },
  });
  assert(signedIn.status === 200, "SSO-owned key could not create a portal session");
  const cookie = signedIn.headers.getSetCookie().find((item) => item.startsWith("dense_mem_ui_session="))?.split(";")[0];
  assert(cookie, "key-backed portal session cookie was missing");
  for (const item of signedIn.headers.getSetCookie()) {
    if (item.startsWith("dense_mem_ui_session=") || item.startsWith("dense_mem_ui_csrf=")) {
      issuedTokens.push(item.split(";")[0].slice(item.indexOf("=") + 1));
    }
  }
  expire();
  const portal = await publicJSON("/ui/api/session", { headers: { Cookie: cookie } });
  assert(portal.status === 200, "first portal request after SSO cache expiry was denied");
  assert(portal.payload.data?.credential?.memory_access?.team_shared?.write === true, "refreshed write entitlement was missing");
  const refreshed = await mockJSON("/fixture/stats", { profile: "generic" });
  assert(refreshed.group_requests === before.group_requests + 2, "API and portal requests did not each refresh the expired cache");
  const limit = postgresCommand(`BEGIN; SELECT set_config('app.tx_mode', 'system', true);
    UPDATE team_memberships SET maximum_grants=ARRAY['read']::text[] WHERE id=${sqlLiteral(membership.id)}::uuid; COMMIT;`);
  assert(limit.status === 0, "could not restrict the SSO owner membership");
  expire();
  const limited = await publicJSON("/ui/api/session", { headers: { Cookie: cookie } });
  assert(limited.status === 200, "read-only owner lost private credential access after refresh");
  const deniedRevoke = await publicJSON(`/ui/api/sso/credentials/${created.payload.data.credential.id}`, {
    method: "DELETE",
    headers: { Cookie: `dense_mem_sso_session=${session}; dense_mem_sso_csrf=${csrf}`, "X-Dense-Mem-CSRF": csrf },
  });
  assert(deniedRevoke.status === 403, "read-only membership must not revoke a personal key");
  const access = limited.payload.data?.credential?.memory_access;
  assert(access?.private?.write === true && access?.team_shared?.write === false, "SSO refresh bypassed the owner grant ceiling");
  const shared = await mcpRPC(key, "/mcp", "tools/call", { name: "remember", arguments: {
    ...privateOAuthRequest, target_space: "team_shared", idempotency_key: `${runID}:refresh-owner-shared-denied`,
  } });
  assert(shared.payload.result?.isError === true && shared.payload.result?.structuredContent?.reason_code === "memory_write_denied", "refreshed key bypassed its owner's shared-write ceiling");
  await setMockState("generic", { groups_outage: true });
  expire();
  await expectMCPError(key, "/mcp", 403, "FORBIDDEN", "SSO refresh provider outage");
  await setMockState("generic", { groups_outage: false, groups: ["unmapped"] });
  expire();
  await expectMCPError(key, "/mcp", 403, "FORBIDDEN", "SSO refresh unmapped group");
  await setMockState("generic", { groups: ["generic-team"] });
  expire();
  assertMCPTools(await mcpTools(key, "/mcp"), { present: ["remember", "recall_memory"] });
  await assertCredentialSessionLifecycle(key, created.payload.data?.credential?.id, cookie);
}

async function assertCredentialSessionLifecycle(key, credentialID, cookie) {
  assertUUID(credentialID, "credential identity");
  const observe = (response, status, cause = "", route = "/ui/api/session") => {
    assert(response.status === status, `credential authentication returned HTTP ${response.status}; expected ${status}`);
    if (cause) assert(response.payload.message === cause, "credential authentication changed its bounded rejection cause");
    const correlationID = response.headers.get("X-Correlation-ID");
    assertUUID(correlationID, "authentication correlation");
    credentialLogExpectations.push({ correlationID, status, cause, route, credentialID });
    return response.payload.data;
  };
  const headers = [{ Authorization: `Bearer ${key}` }, { Cookie: cookie }];
  const sessions = [];
  for (const auth of headers) sessions.push(observe(await publicJSON("/ui/api/session", { headers: auth }), 200));
  for (const field of ["team", "membership", "memory_access"]) {
    assert(JSON.stringify(sessions[0][field]) === JSON.stringify(sessions[1][field]), `bearer and portal ${field} projections diverged`);
  }
  for (const session of sessions) {
    assert(session.credential?.id === credentialID && session.membership?.team_id === seedTeamID, "credential actor identity or team changed");
    assert(session.membership.role === "member" && session.membership.grants.join(",") === "read", "credential actor bypassed refreshed grants");
    assert(session.memory_access.private.write === true && session.memory_access.team_shared.write === false, "credential actor lost its private/shared grant boundary");
  }
  const wrongCSRF = randomUUID();
  issuedTokens.push(wrongCSRF);
  for (const csrfHeaders of [{ Cookie: cookie }, { Cookie: cookie, "X-Dense-Mem-CSRF": wrongCSRF }]) {
    observe(await publicJSON("/ui/api/credential/rotate", { method: "POST", headers: csrfHeaders, body: {} }),
      403, "invalid user portal csrf token", "/ui/api/credential/rotate");
  }

  const expiredCredential = postgresCommand(`BEGIN; SELECT set_config('app.tx_mode','system',true);
    UPDATE credentials SET expires_at=now()-interval '1 second' WHERE id=${sqlLiteral(credentialID)}::uuid; COMMIT;`);
  assert(expiredCredential.status === 0, "could not expire the credential fixture");
  observe(await publicJSON("/ui/api/session", { headers: headers[0] }), 401, "invalid api key");
  observe(await publicJSON("/ui/api/session", { headers: headers[1] }), 401, "invalid user portal session");
  const expiredSession = postgresCommand(`BEGIN; SELECT set_config('app.tx_mode','system',true);
    UPDATE credentials SET expires_at=NULL WHERE id=${sqlLiteral(credentialID)}::uuid;
    UPDATE user_portal_sessions SET expires_at=now()-interval '1 second' WHERE key_id=${sqlLiteral(credentialID)}::uuid; COMMIT;`);
  assert(expiredSession.status === 0, "could not expire the portal session fixture");
  observe(await publicJSON("/ui/api/session", { headers: headers[0] }), 200);
  observe(await publicJSON("/ui/api/session", { headers: headers[1] }), 401, "invalid user portal session");

  const signedIn = await publicJSON("/ui/api/session", { method: "POST", headers: headers[0], body: { remember: false } });
  assert(signedIn.status === 200, "active credential could not replace its expired session");
  const cookies = signedIn.headers.getSetCookie().map((item) => item.split(";")[0])
    .filter((item) => item.startsWith("dense_mem_ui_session=") || item.startsWith("dense_mem_ui_csrf="));
  assert(cookies.some((item) => item.startsWith("dense_mem_ui_session=")), "replacement portal session cookie was missing");
  issuedTokens.push(...cookies.map((item) => item.slice(item.indexOf("=") + 1)));
  const freshSession = { Cookie: cookies.join("; ") };
  observe(await publicJSON("/ui/api/session", { headers: freshSession }), 200);
  const revoked = postgresCommand(`BEGIN; SELECT set_config('app.tx_mode','system',true);
    UPDATE credentials SET status='revoked',revoked_at=now() WHERE id=${sqlLiteral(credentialID)}::uuid; COMMIT;`);
  assert(revoked.status === 0, "could not revoke the credential fixture");
  observe(await publicJSON("/ui/api/session", { headers: headers[0] }), 401, "invalid api key");
  observe(await publicJSON("/ui/api/session", { headers: freshSession }), 401, "invalid user portal session");
}

async function activateBuiltinAuthorizationServer() {
  const external = (await controlJSON("/oauth/status")).data;
  assert(external?.authority_mode === "external" && external.reason_code === "", "external protected-resource providers did not own MCP OAuth");
  assertNotFound(await httpRaw("/.well-known/oauth-authorization-server"), "RFC 8414 metadata while an external IdP owns MCP OAuth");
  assertNotFound(await httpRaw("/oauth/register", { method: "POST", json: dcrInput() }), "/oauth/register while an external IdP owns MCP OAuth");
  for (const name of ["entra", "pingone", "generic"]) {
    const updated = await controlJSON(`/sso/providers/${providers[name].id}`, { method: "PATCH", body: browserOnlyProvider(name) });
    assert(updated.data?.enabled === true && updated.data.protected_resource?.enabled === false, `${name} provider did not keep browser SSO without protected-resource mode`);
  }
  assert(await ssoPortalTeam() === seedTeamID, "disabling protected-resource mode disturbed the seeded SSO session");
  await assertDormantAuthorizationServer();
  const status = (await controlJSON("/oauth/status")).data;
  assert(status?.authority_mode === "builtin" && status.reason_code === "" && status.public_base_url === mcpPublicBaseURL,
    "control status did not report the shared built-in public base");
  await controlJSON("/config/sso", { method: "PATCH", body: { items: [{ key: "SSO_COOKIE_SECURE", value: "false" }] } });
  assert(await ssoPortalTeam() === seedTeamID, "configuring public login disturbed the seeded SSO session");
}

async function assertDormantAuthorizationServer() {
  // AC1: without PUBLIC_BASE_URL or a protected-resource provider, every OAuth surface is dormant.
  await setPublicBaseURL("");
  try {
    const status = (await controlJSON("/oauth/status")).data;
    assert(status?.authority_mode === "dormant" && status.reason_code === "public_base_url_missing" && status.public_base_url === "", "control status did not report the dormant authorization server");
    for (const [path, options] of [
      ["/.well-known/oauth-authorization-server", {}],
      ["/.well-known/oauth-protected-resource/mcp", {}],
      ["/.well-known/oauth-protected-resource/mcp/c/team-a", {}],
      ["/oauth/register", { method: "POST", json: dcrInput() }],
      ["/oauth/authorize?response_type=code", {}],
      ["/oauth/token", { method: "POST", form: { grant_type: "refresh_token" } }],
      ["/oauth/revoke", { method: "POST", form: { token: "dormant-check" } }],
      [`/oauth/requests/${randomSecret()}`, {}],
      // The authority gate answers before the cross-site check, so this is 404 rather than 403.
      [`/oauth/requests/${randomSecret()}/deny`, { method: "POST", headers: { "Sec-Fetch-Site": "cross-site" } }],
    ]) assertNotFound(await httpRaw(path, options), `dormant ${path.split("?")[0]}`);
    const missingAuth = await mcpRequest(undefined, "/mcp");
    assert(missingAuth.status === 401 && missingAuth.headers.get("www-authenticate") === null, "dormant MCP advertised an OAuth challenge");
    assertMCPTools(await mcpTools(apiKey, "/mcp"), { present: ["recall_memory", "remember"] });
  } finally {
    await setPublicBaseURL(mcpPublicBaseURL);
  }
}

async function assertBuiltinAuthorizationServer() {
  issuedTokens.push(ssoSessionToken, ssoCSRFToken);
  await assertBuiltinDiscovery();
  await assertCorruptExternalProviderFailsClosed();
  await assertUnservableBasePathRejected();
  const client = await assertDynamicClientRegistration();
  await assertClientMetadataDocumentRejections();
  await assertAuthorizeRejections(client);

  const keys = {
    a: await createOAuthKey(seedTeamID, "OAuth A", ["read", "write"]),
    aRead: await createOAuthKey(seedTeamID, "OAuth A read-only", ["read"]),
    c: await createOAuthKey(thirdTeam.id, "OAuth C", ["read", "write"]),
  };
  const portalTeam = await ssoPortalTeam();
  const connections = {
    a: await connectOAuth(client, aliasResource("team-a"), teamKeyApproval(keys.a, seedTeamID)),
    // RFC 8252 section 7.3: the loopback port may differ from the registered one.
    b: await connectOAuth(client, aliasResource("team-b"), { method: "sso", teamID: secondTeam.id }, loopbackRedirect(50999)),
    c: await connectOAuth(client, aliasResource("team-c"), teamKeyApproval(keys.c, thirdTeam.id)),
    ssoA: await connectOAuth(client, `${mcpPublicBaseURL}/mcp`, { method: "sso", teamID: seedTeamID }),
    aRead: await connectOAuth(client, aliasResource("team-a-read"), teamKeyApproval(keys.aRead, seedTeamID)),
  };
  const tokens = Object.values(connections).flatMap(({ access, refresh }) => [access, refresh]);
  assert(new Set(tokens).size === tokens.length, "independent MCP connections shared OAuth tokens");
  assert(await ssoPortalTeam() === portalTeam, "OAuth consent changed the active /ui portal team");
  for (const connection of Object.values(connections)) await assertOAuthMCP(connection);

  await assertRetiredGrantLogs(client, keys.a);
  await assertRootConnections(client);
  await assertBackgroundGroupRemoval(client);
  await assertConsentRejections(client, keys.a);
  await assertResourceReplayDenied(connections);
  await assertOAuthPrivateMemory(connections, keys);
  await assertBearerSurfaces(connections.a);
  await assertCodeReplay(client, keys.a);
  await assertRefreshRotationReplay(client, keys.a);
  await assertExpiryAndClientRevocation(client, keys.a);
  await assertKeyRotation(client, connections, keys.c);
  const grants = await assertConnectedApps(connections, keys);
  await assertSSOEntitlementRevocation(client, connections);
  await assertOperatorControls(connections.a, grants.a, keys.a);
  await assertNativeSSORenewal(client);
  await assertInteractiveCapAndRefreshExpiry(client);
  assert(await ssoPortalTeam() === portalTeam, "built-in OAuth activity changed the active /ui portal team");
}

async function assertRetiredGrantLogs(client, key) {
  const connection = await connectOAuth(client, aliasResource("cutover-diagnostic"), teamKeyApproval(key, seedTeamID));
  const grantID = connectionGrantID(connection);
  const retired = postgresCommand(`BEGIN; SELECT set_config('app.tx_mode', 'system', true);
    UPDATE oauth_grants SET revoked_at=now(), revoked_reason='public_base_url_cutover' WHERE id=${sqlLiteral(grantID)}::uuid;
    UPDATE oauth_access_tokens SET revoked_at=now() WHERE grant_id=${sqlLiteral(grantID)}::uuid;
    UPDATE oauth_refresh_tokens SET revoked_at=now() WHERE grant_id=${sqlLiteral(grantID)}::uuid; COMMIT;`);
  assert(retired.status === 0, "could not retire the diagnostic grant family");
  const fields = { grant_id: grantID, team_id: seedTeamID, revocation_reason: "public_base_url_cutover" };
  const bearer = await expectOAuthDenied(connection.access, connection.path, 401, "AUTH_INVALID", "cutover-retired bearer", "grant_revoked");
  expectOAuthLog(bearer, "mcp_oauth_auth", "grant_revoked", "cutover-retired bearer identity", "WARN", fields);
  const refresh = await refreshRequest(client, connection.refresh);
  assertOAuthError(refresh, 400, "invalid_grant", "cutover-retired refresh");
  expectOAuthLog(refresh, "oauth_token_refresh", "grant_revoked", "cutover-retired refresh identity", "WARN", fields);
}

function connectionGrantID(connection) {
  const result = postgresCommand(`BEGIN; SELECT set_config('app.tx_mode', 'system', true);
    SELECT grant_id FROM oauth_access_tokens WHERE token_hash=${sqlLiteral(sha256(connection.access))}; COMMIT;`);
  assert(result.status === 0, "could not read fixture grant identity");
  const id = result.stdout.split("\n").find((line) => /^[0-9a-f-]{36}$/i.test(line));
  assertUUID(id, "fixture grant identity");
  return id;
}

async function assertNativeSSORenewal(client) {
  const created=await controlRaw("/sso/providers",{method:"POST",body:{name:`${runID} native roles`,kind:"generic_oidc",issuer_url:oauthInternalURL,identity_claim:"sub",client_id:"native-browser",scopes:["openid","profile","email"],group_claims:["groups"],groups_endpoint:"",groups_scopes:[],enabled:true,entitlement_lookup:{mode:"zitadel_project_roles",project_id:"native-project",organization_id:"native-org",credential_alias:"E2E"}}});
  assert(created.status===201,"native provider creation failed");const provider=created.payload.data;nativeRenewalProviderID=provider.id;
  for(const [team,role] of [[seedTeamID,"native-reader"],[secondTeam.id,"native-writer"]]){
    const mapping=await controlRaw(`/sso/providers/${provider.id}/mappings`,{method:"POST",body:{team_id:team,group_id:role,group_name:role,scopes:["read","write"],role:"member",enabled:true}});
    assert(mapping.status===201,"native role mapping failed");
  }
  await setMockState("native",{login_subject:"native-a",roles:{"native-a":["native-reader","native-writer"],"native-b":["native-reader"]},groups_outage:false});
  const start=await httpRaw(`/ui/api/sso/start/${provider.id}`);
  assert(start.status===302,"native login did not start");
  const authURL=new URL(start.headers.get("location"));assert(authURL.origin===new URL(oauthInternalURL).origin && authURL.pathname==="/authorize","native login used wrong authority");
  const authorized=await fetch(authURL,{redirect:"manual"});assert(authorized.status===302,"native IdP did not authorize");
  const callback=new URL(authorized.headers.get("location"));assert(callback.origin===new URL(mcpPublicBaseURL).origin && callback.pathname==="/ui/api/sso/callback","native callback authority changed");
  issuedTokens.push(authURL.searchParams.get("state"),callback.searchParams.get("code"));
  const loggedIn=await httpRaw(callback.pathname+callback.search);assert(loggedIn.status===302,"native callback failed");
  const cookies=loggedIn.headers.getSetCookie().filter(value=>value.startsWith("dense_mem_sso_")).map(value=>value.split(";")[0]);
  const session=cookies.find(value=>value.startsWith("dense_mem_sso_session="))?.split("=")[1];
  const csrf=cookies.find(value=>value.startsWith("dense_mem_sso_csrf="))?.split("=")[1];
  assert(session&&csrf,"native login did not create an employee session");issuedTokens.push(session,csrf);
  const cookie=cookies.join("; ");
  const expiry=postgresCommand(`SELECT extract(epoch FROM (expires_at-checked_at))::int FROM sso_entitlement_cache WHERE provider_id=${sqlLiteral(provider.id)}::uuid AND subject='native-a'`);
  assert(expiry.status===0 && Number(expiry.stdout.trim())===300,"first native cache used browser TTL");
  const connect=async(team)=>{
    const flow=await startConsent(client,aliasResource(`native-${team}`),loopbackRedirect(47613),cookie);
    const approved=await consentRequest("POST",flow,"/approve",{method:"sso",team_id:team},{"X-Dense-Mem-CSRF":csrf});assert(approved.status===200,"native consent failed");
    const code=authorizationCode(flow,approved.payload.data.redirect_url);
    const pair=issuedTokenPair(await exchangeCode(client,flow,code),"native exchange");
    return {...pair,client,resource:flow.resource,path:new URL(flow.resource).pathname};
  };
  let first=await connect(seedTeamID);let second=await connect(secondTeam.id);
  await assertOAuthMCP(first,"native before expiry");
  const grant=connectionGrantID(first);
  const initial=postgresCommand(`SELECT extract(epoch FROM(expires_at-created_at))::bigint FROM oauth_grants WHERE id=${sqlLiteral(grant)}::uuid`);
  assert(initial.status===0 && Number(initial.stdout.trim())===30*86400,"native grant inherited browser expiry");
  const beforeAging=await mockJSON("/fixture/stats",{profile:"native"});
  const failureCount=()=>{const result=postgresCommand("SELECT COALESCE(sum(failure_count),0) FROM security_ip_failures");assert(result.status===0,"failure-counter fixture unavailable");return Number(result.stdout.trim());};
  const failuresBefore=failureCount();
  const aged=postgresCommand(`BEGIN;SELECT set_config('app.tx_mode','system',true);
    UPDATE sso_sessions SET created_at=created_at-interval '9 hours',last_seen_at=last_seen_at-interval '9 hours',expires_at=expires_at-interval '9 hours' WHERE session_hash=${sqlLiteral(createHash("sha256").update(session).digest("hex"))};
    UPDATE sso_entitlement_cache SET checked_at=checked_at-interval '9 hours',expires_at=expires_at-interval '9 hours' WHERE provider_id=${sqlLiteral(provider.id)}::uuid AND subject='native-a';
    UPDATE oauth_grants SET created_at=created_at-interval '9 hours',expires_at=expires_at-interval '9 hours' WHERE id=${sqlLiteral(grant)}::uuid;
    UPDATE oauth_access_tokens SET created_at=created_at-interval '9 hours',expires_at=expires_at-interval '9 hours' WHERE grant_id=${sqlLiteral(grant)}::uuid;
    UPDATE oauth_refresh_tokens SET created_at=created_at-interval '9 hours',expires_at=expires_at-interval '9 hours' WHERE grant_id=${sqlLiteral(grant)}::uuid;COMMIT;`);
  assert(aged.status===0,"native clock fixture failed");
  assert((await httpRaw("/ui/api/session",{headers:{Cookie:cookie}})).status===401,"expired portal session remained active");
  await expectOAuthDenied(first.access,first.path,401,"AUTH_EXPIRED","native old access","token_expired");
  const rotatedResponse=await refreshRequest(client,first.refresh);const rotated=issuedTokenPair(rotatedResponse,"native after browser expiry");expectOAuthLog(rotatedResponse,"oauth_token_refresh",null,"native refresh","INFO");
  first={...first,...rotated};await assertOAuthMCP(first,"native after browser expiry");
  const afterAging=await mockJSON("/fixture/stats",{profile:"native"});assert(afterAging.group_requests===beforeAging.group_requests+1,"native renewal did not perform exactly one current-role check");
  const rolling=postgresCommand(`SELECT (g.expires_at=r.expires_at)::int,(r.expires_at>g.created_at+interval '30 days')::int FROM oauth_grants g JOIN oauth_refresh_tokens r ON r.grant_id=g.id WHERE r.token_hash=${sqlLiteral(createHash("sha256").update(first.refresh).digest("hex"))}`);
  assert(rolling.status===0 && rolling.stdout.trim()==="1|1","native grant did not advance with the refresh deadline");
  const lifetime=postgresCommand(`SELECT extract(epoch FROM(expires_at-created_at))::bigint FROM oauth_refresh_tokens WHERE token_hash=${sqlLiteral(createHash("sha256").update(first.refresh).digest("hex"))}`);
  assert(lifetime.status===0 && Number(lifetime.stdout.trim())===30*86400,"native replacement is not thirty days");
  const expire=()=>{const result=postgresCommand(`BEGIN;SELECT set_config('app.tx_mode','system',true);UPDATE sso_entitlement_cache SET expires_at=now()-interval '1 second' WHERE provider_id=${sqlLiteral(provider.id)}::uuid AND subject='native-a';COMMIT;`);assert(result.status===0,"native cache expiry failed");};
  const nativeServiceSecret=createHash("sha256").update(`native-service:${oauthFixtureToken}`).digest("hex");
  const nativeAccess=createHash("sha256").update(`native-access:${nativeServiceSecret}`).digest("hex");issuedTokens.push(nativeServiceSecret,nativeAccess);
  const beforeOutage=await mockJSON("/fixture/stats",{profile:"native"});
  await setMockState("native",{groups_outage:true});expire();
  for(let attempt=0;attempt<2;attempt++){
    const failed=await refreshRequest(client,first.refresh);assert(failed.status===503 && failed.payload.error==="temporarily_unavailable","native outage became permanent rejection");expectOAuthLog(failed,"oauth_token_refresh","sso_entitlement_refresh_failed","native outage","ERROR");
  }
  await expectOAuthDenied(first.access,first.path,503,"SERVICE_UNAVAILABLE","native unavailable bearer","sso_entitlement_refresh_failed");
  assert(failureCount()===failuresBefore,"expired or unavailable OAuth counted toward an IP ban");
  const afterOutage=await mockJSON("/fixture/stats",{profile:"native"});assert(afterOutage.service_token_requests===beforeOutage.service_token_requests+1,"cached outage retried the provider");
  assertNoOAuthSecretsPersisted([nativeServiceSecret,nativeAccess]);
  await setMockState("native",{groups_outage:false});expire();
  first={...first,...issuedTokenPair(await refreshRequest(client,first.refresh),"native outage recovery")};await assertOAuthMCP(first,"native recovered bearer");
  await setMockState("native",{page_incomplete:true});expire();
  const incomplete=await refreshRequest(client,first.refresh);assert(incomplete.status===503,"incomplete native roles produced authorization");
  await setMockState("native",{page_incomplete:false,malformed:true});expire();
  const malformed=await refreshRequest(client,first.refresh);assert(malformed.status===503,"malformed native response consumed authority");
  await setMockState("native",{malformed:false,roles:{"native-a":["native-writer"],"native-b":["native-reader"]}});expire();
  await expectOAuthDenied(first.access,first.path,403,"FORBIDDEN","removed native team","sso_entitlement_lost");
  await assertOAuthMCP(second,"surviving native team");
  await setMockState("native",{roles:{"native-a":[]}});expire();
  const denied=await refreshRequest(client,second.refresh);assert(denied.status===400 && denied.payload.error==="invalid_grant","empty native roles retained access");
  await setMockState("native",{roles:{"native-a":["native-reader","native-writer"]},user_active:false});expire();
  const inactive=await refreshRequest(client,second.refresh);assert(inactive.status===400 && inactive.payload.error==="invalid_grant","inactive native user retained access");
  await setMockState("native",{user_active:true});expire();
  const oldRefresh=second.refresh;second={...second,...issuedTokenPair(await refreshRequest(client,oldRefresh),"native final rotation")};
  const beforeReplay=await mockJSON("/fixture/stats",{profile:"native"});
  const replay=await refreshRequest(client,oldRefresh);assert(replay.status===400 && replay.payload.error==="invalid_grant","native refresh replay was accepted");
  const afterReplay=await mockJSON("/fixture/stats",{profile:"native"});assert(afterReplay.group_requests===beforeReplay.group_requests,"replay reached the role provider");
  for(const connection of [first,second])await httpRaw("/oauth/revoke",{method:"POST",form:{token:connection.refresh,client_id:client.client_id}});
}

async function assertInteractiveCapAndRefreshExpiry(client) {
  const provider = providers.entra.id;
  const subject = identities.entra.subject;
  const original = postgresCommand(`SELECT expires_at::text FROM sso_entitlement_cache WHERE provider_id=${sqlLiteral(provider)}::uuid AND subject=${sqlLiteral(subject)}`);
  assert(original.status === 0 && /^\d{4}-/.test(original.stdout.trim()), "claims-only cache expiry was unavailable");
  const capped = postgresCommand(`BEGIN; SELECT set_config('app.tx_mode','system',true);
    UPDATE sso_entitlement_cache SET expires_at=now()+interval '5 minutes' WHERE provider_id=${sqlLiteral(provider)}::uuid AND subject=${sqlLiteral(subject)}; COMMIT;`);
  assert(capped.status === 0, "could not shorten interactive entitlement fixture");
  let refresh;
  try {
    const flow = await startConsent(client, aliasResource("interactive-cap"));
    const redirect = await approveWithSSO(flow, { teamID: seedTeamID });
    const response = await exchangeCode(client, flow, authorizationCode(flow, redirect));
    assert(response.status === 200, "short interactive entitlement prevented code exchange");
    assertRawOAuthJSON(response, "short interactive exchange");
    const { access_token: access, refresh_token: issuedRefresh, expires_in: expiresIn } = response.payload;
    assert(/^dmoa_[A-Za-z0-9_-]{43}$/.test(access) && /^dmor_[A-Za-z0-9_-]{43}$/.test(issuedRefresh), "capped exchange did not issue opaque tokens");
    issuedTokens.push(access, issuedRefresh);
    refresh = issuedRefresh;
    assert(expiresIn > 0 && expiresIn <= 300, "interactive access exceeded its short entitlement cap");
    const deadlines = postgresCommand(`SELECT (a.expires_at=c.expires_at AND r.expires_at=c.expires_at AND g.expires_at=c.expires_at)::int
      FROM oauth_access_tokens a JOIN oauth_grants g ON g.id=a.grant_id JOIN oauth_refresh_tokens r ON r.grant_id=g.id
      JOIN sso_entitlement_cache c ON c.provider_id=${sqlLiteral(provider)}::uuid AND c.subject=${sqlLiteral(subject)}
      WHERE a.token_hash=${sqlLiteral(sha256(access))} AND r.token_hash=${sqlLiteral(sha256(refresh))}`);
    assert(deadlines.status === 0 && deadlines.stdout.trim() === "1", "interactive token or grant escaped its entitlement deadline");
    await assertOAuthMCP({ access, path: new URL(flow.resource).pathname }, "short interactive bearer");
    const expired = postgresCommand(`BEGIN; SELECT set_config('app.tx_mode','system',true);
      UPDATE oauth_refresh_tokens SET expires_at=now()-interval '1 second' WHERE token_hash=${sqlLiteral(sha256(refresh))}; COMMIT;`);
    assert(expired.status === 0, "could not expire refresh fixture");
    const rejected = await refreshRequest(client, refresh);
    assertOAuthError(rejected, 400, "invalid_grant", "expired refresh token");
    expectOAuthLog(rejected, "oauth_token_refresh", "refresh_expired", "expired refresh token");
  } finally {
    const restored = postgresCommand(`BEGIN; SELECT set_config('app.tx_mode','system',true);
      UPDATE sso_entitlement_cache SET expires_at=${sqlLiteral(original.stdout.trim())}::timestamptz WHERE provider_id=${sqlLiteral(provider)}::uuid AND subject=${sqlLiteral(subject)}; COMMIT;`);
    assert(restored.status === 0, "could not restore interactive cache fixture");
    if (refresh) {
      const revoked = await httpRaw("/oauth/revoke", { method: "POST", form: { token: refresh, client_id: client.client_id } });
      assert(revoked.status === 200, "interactive fixture cleanup failed");
    }
  }
}

async function assertRetiredMCPRoutes() {
  for (const path of [`/teams/${seedTeamID}/mcp`, `/.well-known/oauth-protected-resource/teams/${seedTeamID}/mcp`]) {
    for (const method of (path.startsWith("/.well-known/") ? ["GET", "OPTIONS"] : ["GET", "POST", "OPTIONS"])) {
      for (const headers of [{}, { Authorization: `Bearer ${apiKey}` }]) {
        const response = await httpRaw(path, { method, headers });
        assertNotFound(response, `${method} retired team resource`);
        assert(!response.headers.has("www-authenticate") && !response.headers.has("location"), "retired resource advertised authentication or redirected");
      }
    }
  }
}

async function assertRootConnections(client) {
  const resource = `${mcpPublicBaseURL}/mcp`;
  const first = await connectOAuth(client, resource, { method: "sso", teamID: seedTeamID });
  const second = await connectOAuth(client, resource, { method: "sso", teamID: secondTeam.id });
  assert(first.access !== second.access && first.refresh !== second.refresh, "separate approvals shared a token");
  const evidence = [];
  for (const [connection, label] of [[first, "root Support"], [second, "root Engineering"]]) {
    await assertOAuthMCP(connection, label);
    const written = await mcpRPC(connection.access, "/mcp", "tools/call", { name: "remember", arguments: oauthRememberInput(label, "private") });
    const id = written.payload.result?.structuredContent?.evidence?.find((item) => item.disposition === "stored")?.evidence_id;
    assertUUID(id, `${label} evidence`);
    evidence.push(id);
    const own = await mcpRPC(connection.access, "/mcp", "tools/call", { name: "trace_memory", arguments: { evidence_id: id } });
    assert(own.status === 200 && own.payload.result?.isError !== true && own.payload.result?.structuredContent?.evidence?.evidence_id === id, `${label} could not read its own evidence`);
  }
  for (const [connection, foreignID] of [[first, evidence[1]], [second, evidence[0]]]) {
    const denied = await mcpRPC(connection.access, "/mcp", "tools/call", { name: "trace_memory", arguments: { evidence_id: foreignID } });
    assert(denied.payload.result?.isError === true && denied.payload.result?.structuredContent?.reason_code === "reference_not_found", "one root connection read the other team's private evidence");
  }
  const revoked = await httpRaw("/oauth/revoke", { method: "POST", form: { token: first.refresh, token_type_hint: "refresh_token", client_id: client.client_id } });
  assert(revoked.status === 200, "root connection revocation failed");
  await expectOAuthDenied(first.access, "/mcp", 401, "AUTH_INVALID", "revoked root connection", "grant_revoked");
  await assertOAuthMCP(second, "second root connection after first revoked");
  const refreshed = issuedTokenPair(await refreshRequest(client, second.refresh), "remaining root connection refresh");
  await assertOAuthMCP({ ...second, access: refreshed.access });
  const cleanup = await httpRaw("/oauth/revoke", { method: "POST", form: { token: refreshed.refresh, token_type_hint: "refresh_token", client_id: client.client_id } });
  assert(cleanup.status === 200, "second root connection cleanup failed");
}

async function assertBackgroundGroupRemoval(client) {
  const session = randomSecret();
  issuedTokens.push(session);
  const membership = memberships.find((item) => item.identity === identities.generic && item.teamID === seedTeamID);
  const seeded = postgresCommand(`BEGIN; SELECT set_config('app.tx_mode', 'system', true);
    INSERT INTO sso_sessions (session_hash, identity_id, provider_id, membership_id, team_id, csrf_hash, expires_at, created_at, last_seen_at)
    VALUES (${sqlLiteral(sha256(session))}, ${sqlLiteral(identities.generic.id)}::uuid, ${sqlLiteral(providers.generic.id)}::uuid,
      ${sqlLiteral(membership.id)}::uuid, ${sqlLiteral(seedTeamID)}::uuid, ${sqlLiteral(sha256(ssoCSRFToken))}, now()+interval '1 hour', now(), now()); COMMIT;`);
  assert(seeded.status === 0, "could not seed group-refresh SSO session");
  const expire = () => {
    const result = postgresCommand(`BEGIN; SELECT set_config('app.tx_mode', 'system', true);
      UPDATE sso_entitlement_cache SET expires_at=now()-interval '1 second' WHERE provider_id=${sqlLiteral(providers.generic.id)}::uuid AND subject=${sqlLiteral(identities.generic.subject)}; COMMIT;`);
    assert(result.status === 0, "could not expire group lookup cache");
  };
  const connect = async (teamID) => {
    const flow = await startConsent(client, `${mcpPublicBaseURL}/mcp`);
    flow.cookie = flow.cookie.replace(ssoSessionToken, session);
    const approved = await consentRequest("POST", flow, "/approve", { method: "sso", team_id: teamID }, { "X-Dense-Mem-CSRF": ssoCSRFToken });
    assert(approved.status === 200, "group-refresh SSO approval failed");
    const tokens = issuedTokenPair(await exchangeCode(client, flow, authorizationCode(flow, approved.payload.data.redirect_url)), "group-refresh connection");
    return { ...tokens, path: "/mcp" };
  };
  await setMockState("generic", { groups: ["generic-team", "generic-team-b"], groups_outage: false });
  expire();
  const first = await connect(seedTeamID);
  let second = await connect(secondTeam.id);
  const firstFields = { team_id: seedTeamID, grant_id: connectionGrantID(first) };
  const secondFields = { team_id: secondTeam.id, grant_id: connectionGrantID(second) };
  try {
    await setMockState("generic", { groups: ["generic-team-b"] });
    expire();
    const firstDenied = await expectOAuthDenied(first.access, "/mcp", 403, "FORBIDDEN", "removed team triggers background lookup first", "sso_entitlement_lost");
    expectOAuthLog(firstDenied, "mcp_oauth_auth", "sso_entitlement_lost", "removed team identity", "WARN", firstFields);
    const deniedRefresh = await refreshRequest(client, first.refresh);
    assertOAuthError(deniedRefresh, 400, "invalid_grant", "removed team refresh");
    expectOAuthLog(deniedRefresh, "oauth_token_refresh", "sso_entitlement_lost", "removed team refresh", "WARN", firstFields);
    await assertOAuthMCP(second, "other team after group refresh");
    const secondRefreshed = await refreshRequest(client, second.refresh);
    second = { ...second, ...issuedTokenPair(secondRefreshed, "other team refresh") };
    expectOAuthLog(secondRefreshed, "oauth_token_refresh", null, "surviving team refresh identity", "INFO", secondFields);
    await setMockState("generic", { groups_outage: true });
    expire();
    await expectOAuthDenied(second.access, "/mcp", 503, "SERVICE_UNAVAILABLE", "background provider outage", "sso_entitlement_refresh_failed");
    await setMockState("generic", { groups: ["unmapped"], groups_outage: false });
    expire();
    await expectOAuthDenied(second.access, "/mcp", 403, "FORBIDDEN", "all teams removed", "sso_entitlement_lost");
  } finally {
    await setMockState("generic", { groups: ["generic-team"], groups_outage: false });
    expire();
    for (const connection of [first, second]) {
      const response = await httpRaw("/oauth/revoke", { method: "POST", form: { token: connection.refresh, token_type_hint: "refresh_token", client_id: client.client_id } });
      assert(response.status === 200, "background lookup grant cleanup failed");
    }
  }
}

async function assertBuiltinDiscovery() {
  const metadata = await httpRaw("/.well-known/oauth-authorization-server");
  assert(metadata.status === 200 && metadata.headers.get("cache-control") === "no-store", `RFC 8414 metadata returned HTTP ${metadata.status}`);
  assert(metadata.headers.get("access-control-allow-origin") === "*", "RFC 8414 metadata lost public CORS");
  // Exact raw document: no {data} envelope and no empty jwks_uri for opaque tokens.
  deepStrictEqual(metadata.payload, {
    issuer: mcpPublicBaseURL,
    authorization_endpoint: `${mcpPublicBaseURL}/oauth/authorize`,
    token_endpoint: `${mcpPublicBaseURL}/oauth/token`,
    registration_endpoint: `${mcpPublicBaseURL}/oauth/register`,
    revocation_endpoint: `${mcpPublicBaseURL}/oauth/revoke`,
    response_types_supported: ["code"],
    grant_types_supported: ["authorization_code", "refresh_token"],
    code_challenge_methods_supported: ["S256"],
    token_endpoint_auth_methods_supported: ["none"],
    revocation_endpoint_auth_methods_supported: ["none"],
    scopes_supported: ["read", "write"],
    client_id_metadata_document_supported: true,
    authorization_response_iss_parameter_supported: true,
  });
  // The configured base URL has no path, so the path-inserted form accepts no suffix.
  assertNotFound(await httpRaw("/.well-known/oauth-authorization-server/mcp"), "RFC 8414 metadata with a non-base-path suffix");
  for (const path of ["/mcp", "/mcp/c/team-a"]) {
    const document = await httpRaw(`/.well-known/oauth-protected-resource${path}`);
    assert(document.status === 200 && document.headers.get("cache-control") === "no-store" && document.headers.get("access-control-allow-origin") === "*", `${path} RFC 9728 metadata returned HTTP ${document.status}`);
    deepStrictEqual(document.payload, {
      resource: `${mcpPublicBaseURL}${path}`,
      resource_name: "Dense-Mem MCP",
      authorization_servers: [mcpPublicBaseURL],
      scopes_supported: ["read", "write"],
      bearer_methods_supported: ["header"],
    });
    await assertChallenge(path, `${mcpPublicBaseURL}/.well-known/oauth-protected-resource${path}`);
    const accept = "application/json, text/event-stream";
    for (const probe of [
      { headers: { Accept: "text/event-stream" } },
      { headers: { Accept: "*/*" } },
      { method: "POST", headers: { Accept: accept }, json: { jsonrpc: "2.0", id: ++rpcID, method: "initialize",
        params: { protocolVersion: "2025-11-25", capabilities: {}, clientInfo: { name: "connector", version: "1" } } } },
      { method: "POST", headers: { Accept: accept, "MCP-Protocol-Version": "2026-07-28", "Mcp-Method": "server/discover" },
        json: { jsonrpc: "2.0", id: ++rpcID, method: "server/discover",
          params: { _meta: { "io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientCapabilities": {} } } } },
    ]) {
      const response = await httpRaw(path, { ...probe, signal: AbortSignal.timeout(10000) });
      assert(response.status === 401 && response.headers.get("www-authenticate") === `Bearer resource_metadata="${mcpPublicBaseURL}/.well-known/oauth-protected-resource${path}"`,
        `${probe.method ?? "GET"} ${path} did not advertise OAuth before sign-in`);
    }
  }
  assertNotFound(await httpRaw("/.well-known/oauth-protected-resource/mcp/c/-invalid"), "RFC 9728 metadata for an invalid connection alias");
  // The alias is validated before the challenge and before credentials are evaluated.
  for (const headers of [{}, { Authorization: `Bearer ${apiKey}` }]) {
    const invalidAlias = await httpRaw("/mcp/c/-invalid", { method: "POST", headers, json: { jsonrpc: "2.0", id: ++rpcID, method: "tools/list", params: {} } });
    assertNotFound(invalidAlias, "invalid connection alias");
    assert(invalidAlias.headers.get("www-authenticate") === null, "invalid connection alias received an OAuth challenge");
  }
}

async function assertCorruptExternalProviderFailsClosed() {
  const corrupted = postgresCommand(`BEGIN; SELECT set_config('app.tx_mode', 'system', true);
    UPDATE sso_providers SET protected_resource_config=protected_resource_config || '{"enabled":true,"jwks_source":"corrupted"}'::jsonb
    WHERE id=${sqlLiteral(providers.pingone.id)}::uuid; COMMIT;`);
  assert(corrupted.status === 0, "could not corrupt the external provider fixture");
  try {
    for (const path of ["/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-authorization-server"]) {
      const unavailable = await httpRaw(path);
      assert(unavailable.status === 503 && apiError(unavailable).code === "SERVICE_UNAVAILABLE", `${path} returned HTTP ${unavailable.status} with a corrupted external provider`);
      expectOAuthLog(unavailable, "oauth_discovery", "external_provider_unavailable", `${path} with a corrupted external provider`);
    }
    const status = (await controlJSON("/oauth/status")).data;
    assert(status?.authority_mode === "unavailable" && status.reason_code === "external_provider_unavailable", "control status hid the unavailable external provider");
  } finally {
    await controlJSON(`/sso/providers/${providers.pingone.id}`, { method: "PATCH", body: browserOnlyProvider("pingone") });
  }
  assert((await httpRaw("/.well-known/oauth-authorization-server")).status === 200, "built-in metadata did not recover after the provider repair");
}

async function assertUnservableBasePathRejected() {
  // A path segment the consent cookie and portal route cannot carry is rejected before storage.
  const rejected = await controlRaw("/config/sso", { method: "PATCH", body: { items: [{ key: "PUBLIC_BASE_URL", value: `${mcpPublicBaseURL}/tenant:one` }] } });
  assert(rejected.status === 422 && apiError(rejected).code === "VALIDATION_ERROR", `PUBLIC_BASE_URL with a ':' segment returned HTTP ${rejected.status}`);
  const stored = postgresCommand("BEGIN; SET LOCAL app.tx_mode = 'system'; SELECT value FROM app_config WHERE key = 'PUBLIC_BASE_URL'; ROLLBACK;");
  assert(stored.status === 0 && stored.stdout.split("\n").includes(mcpPublicBaseURL), "a rejected PUBLIC_BASE_URL changed the stored value");
  assert((await httpRaw("/.well-known/oauth-authorization-server")).status === 200, "built-in metadata did not survive a rejected base URL");
}

async function assertDynamicClientRegistration() {
  // RFC 7591 section 3.2.1: a requested client_secret_post is overridden to a public client.
  const registered = await httpRaw("/oauth/register", { method: "POST", json: { ...dcrInput(), dense_mem_e2e_extension: "ignored" } });
  assert(registered.status === 201, `DCR returned HTTP ${registered.status}`);
  assertRawOAuthJSON(registered, "DCR");
  const client = registered.payload;
  assert(/^dmc_[A-Za-z0-9_-]{22}$/.test(client.client_id) && client.token_endpoint_auth_method === "none" && !("client_secret" in client), "DCR did not register a public PKCE client");
  assert(JSON.stringify(client.redirect_uris) === JSON.stringify([loopbackRedirect(47613)]), "DCR changed the registered redirect URIs");
  assert(JSON.stringify(client.grant_types) === JSON.stringify(["authorization_code", "refresh_token"]) && JSON.stringify(client.response_types) === JSON.stringify(["code"]), "DCR changed the registered grant or response types");
  expectOAuthLog(registered, "oauth_dcr", null, "DCR registration", "INFO", { oauth_client_id: client.client_id });
  for (const [label, body, code] of [
    ["javascript redirect", dcrInput({ redirect_uris: ["javascript:alert(1)"] }), "invalid_redirect_uri"],
    ["nine redirects", dcrInput({ redirect_uris: Array.from({ length: 9 }, (_, index) => loopbackRedirect(47613, `/callback-${index}`)) }), "invalid_redirect_uri"],
    ["private_key_jwt", dcrInput({ token_endpoint_auth_method: "private_key_jwt" }), "invalid_client_metadata"],
    ["out-of-range redirect port", dcrInput({ redirect_uris: [loopbackRedirect(65536)] }), "invalid_redirect_uri"],
    ["implicit grant", dcrInput({ grant_types: ["implicit"] }), "invalid_client_metadata"],
  ]) {
    const rejected = await httpRaw("/oauth/register", { method: "POST", json: body });
    assertOAuthError(rejected, 400, code, `DCR ${label}`);
    expectOAuthLog(rejected, "oauth_dcr", code, `DCR ${label}`);
  }
  // RFC 7591 section 3.2.1: every client receives refresh tokens, so both grant types are registered.
  const codeOnly = await httpRaw("/oauth/register", { method: "POST", json: dcrInput({ grant_types: ["authorization_code"] }) });
  assert(codeOnly.status === 201 && JSON.stringify(codeOnly.payload.grant_types) === JSON.stringify(["authorization_code", "refresh_token"]), "DCR did not register both grant types for an authorization_code-only request");
  return client;
}

async function assertClientMetadataDocumentRejections() {
  // Positive CIMD interop and dial-time ssrf_blocked run in Go with an injected
  // transport: the compose network has no dotted host name that resolves to a
  // private address, so every case here stops at the client_id URL grammar.
  const host = new URL(oauthInternalURL).hostname;
  for (const [label, clientID, reason] of [
    ["metadata IP literal", "https://169.254.169.254/dense-mem/client.json", "ssrf_blocked"],
    ["loopback IP literal", "https://127.0.0.1/dense-mem/client.json", "ssrf_blocked"],
    ["single-label internal host", `https://${host}/dense-mem/client.json`, "invalid_client_id_url"],
    ["non-443 port", "https://client.example.test:8443/dense-mem/client.json", "invalid_client_id_url"],
  ]) {
    const rejected = await authorizeCIMD(clientID);
    assertUnverifiedAuthorize(rejected, `CIMD ${label}`);
    expectOAuthLog(rejected, "oauth_cimd", reason, `CIMD ${label}`);
    expectOAuthLog(rejected, "oauth_authorize_init", "client_unverified", `CIMD ${label} authorize`);
  }
  // Control: the same host on 443 passes the grammar and fails only at fetch, so
  // the port is what rejected the case above.
  const unreachable = await authorizeCIMD("https://client.example.test/dense-mem/client.json");
  assertUnverifiedAuthorize(unreachable, "CIMD well-formed unreachable URL");
  expectOAuthLog(unreachable, "oauth_cimd", "fetch_failed", "CIMD well-formed unreachable URL");
  // A non-https client_id is never fetched; it is simply an unverified client.
  const plainHTTP = await authorizeCIMD(`http://${host}/dense-mem/client.json`);
  assertUnverifiedAuthorize(plainHTTP, "CIMD http scheme");
  expectOAuthLog(plainHTTP, "oauth_authorize_init", "client_unverified", "CIMD http scheme");
}

async function assertAuthorizeRejections(client) {
  const challenge = pkceChallenge(randomSecret());
  const unknownClient = await authorize({ client_id: `dmc_${randomSecret(16)}`, redirect_uri: loopbackRedirect(47613), code_challenge: challenge, state: randomSecret(16) });
  assertUnverifiedAuthorize(unknownClient, "unknown client_id");
  expectOAuthLog(unknownClient, "oauth_authorize_init", "client_unverified", "unknown client_id");
  const unregistered = await authorize({ client_id: client.client_id, redirect_uri: "https://attacker.example.test/callback", code_challenge: challenge, state: randomSecret(16) });
  assertUnverifiedAuthorize(unregistered, "unregistered redirect_uri");
  expectOAuthLog(unregistered, "oauth_authorize_init", "invalid_redirect_uri", "unregistered redirect_uri");
  const state = randomSecret(16);
  const plain = await authorize({ client_id: client.client_id, redirect_uri: loopbackRedirect(47613), code_challenge: randomSecret(), code_challenge_method: "plain", state });
  assert(plain.status === 302, `PKCE plain returned HTTP ${plain.status}`);
  const location = new URL(plain.headers.get("location") ?? "about:blank");
  assert(`${location.origin}${location.pathname}` === loopbackRedirect(47613) && location.searchParams.get("error") === "invalid_request", "PKCE plain did not redirect an RFC 6749 error to the verified client");
  assert(location.searchParams.get("state") === state && location.searchParams.get("iss") === mcpPublicBaseURL && !location.searchParams.has("code"), "PKCE plain error redirect lost state or RFC 9207 iss");
  assert(plain.headers.getSetCookie().length === 0, "PKCE plain bound a browser before rejecting the request");
  expectOAuthLog(plain, "oauth_authorize_init", "pkce_plain_rejected", "PKCE plain");
  // Only the port can reject this otherwise valid request: loopback matching ignores the port number.
  const outOfRangePort = await authorize({ client_id: client.client_id, redirect_uri: loopbackRedirect(65536), code_challenge: challenge, state: randomSecret(16) });
  assertUnverifiedAuthorize(outOfRangePort, "out-of-range loopback redirect port");
  expectOAuthLog(outOfRangePort, "oauth_authorize_init", "invalid_redirect_uri", "out-of-range loopback redirect port");
  // authorize() would re-encode the escape, so the query is written by hand.
  const malformed = await httpRaw(`/oauth/authorize?response_type=code&client_id=${encodeURIComponent(client.client_id)}`
    + `&redirect_uri=${encodeURIComponent(loopbackRedirect(47613))}&code_challenge=${challenge}&code_challenge_method=S256`
    + `&state=${randomSecret(16)}&resource=%ZZ`, { headers: { Accept: "text/html" } });
  assertUnverifiedAuthorize(malformed, "malformed resource escape");
  expectOAuthLog(malformed, "oauth_authorize_init", "malformed_query", "malformed resource escape");
}

async function assertConsentRejections(client, keyA) {
  const unknown = await startConsent(client, `${mcpPublicBaseURL}/mcp`);
  const denied = await consentRequest("POST", unknown, "/deny");
  assert(denied.status === 200, `consent deny returned HTTP ${denied.status}`);
  const deniedURL = new URL(denied.payload.data?.redirect_url ?? "about:blank");
  assert(`${deniedURL.origin}${deniedURL.pathname}` === unknown.redirectURI && deniedURL.searchParams.get("error") === "access_denied"
    && deniedURL.searchParams.get("state") === unknown.state && deniedURL.searchParams.get("iss") === mcpPublicBaseURL && !deniedURL.searchParams.has("code"), "consent deny did not return access_denied to the client");
  expectOAuthLog(denied, "oauth_consent_deny", null, "consent deny", "INFO");
  const consumed = await consentRequest("GET", unknown, "");
  assert(consumed.status === 400 && apiError(consumed).code === "VALIDATION_ERROR", "denied authorization request remained usable");
  // Deny deletes the pending request, so its hash no longer resolves.
  expectOAuthLog(consumed, "oauth_consent_auth", "request_unknown", "denied authorization request reuse");

  const notEntitled = await startConsent(client, `${mcpPublicBaseURL}/mcp`);
  const anonymous = await consentRequest("GET", notEntitled, "/sso", undefined, { Cookie: `dense_mem_oauth_browser=${notEntitled.browser}` });
  assert(anonymous.status === 401 && apiError(anonymous).code === "AUTH_MISSING", "SSO consent options did not require an SSO session");
  expectOAuthLog(anonymous, "oauth_consent_auth", "sso_session_invalid", "SSO consent options without an SSO session");
  const options = await consentRequest("GET", notEntitled, "/sso");
  assert(options.status === 200 && options.payload.data.teams.length === 2
    && !options.payload.data.teams.some((team) => team.team_id === thirdTeam.id), "consent offered an unentitled team");
  const invalidKey = `dm_${randomSecret()}`;
  issuedTokens.push(invalidKey);
  const invalid = await consentRequest("POST", notEntitled, "/preview-key", { team_key: invalidKey });
  assert(invalid.status === 401 && apiError(invalid).code === "AUTH_INVALID" && !invalid.text.includes(invalidKey), "invalid team key preview was not rejected");
  expectOAuthLog(invalid, "oauth_consent_auth", "key_invalid", "invalid team key preview");
  const forgedCSRF = randomSecret();
  issuedTokens.push(forgedCSRF);
  const forged = await consentRequest("POST", notEntitled, "/preview-key", { team_key: keyA.apiKey }, { "X-Dense-Mem-OAuth-CSRF": forgedCSRF });
  assert(forged.status === 403 && apiError(forged).code === "FORBIDDEN", "consent accepted a forged CSRF token");
  expectOAuthLog(forged, "oauth_consent_auth", "csrf_invalid", "forged consent CSRF");
  const crossSite = await consentRequest("GET", notEntitled, "", undefined, { "Sec-Fetch-Site": "cross-site" });
  assert(crossSite.status === 403 && apiError(crossSite).code === "FORBIDDEN", "consent accepted a cross-site request");
  expectOAuthLog(crossSite, "oauth_consent_auth", "cross_site_blocked", "cross-site consent request");
  const foreignBrowser = await consentRequest("GET", notEntitled, "", undefined, { Cookie: ssoCookies() });
  assert(foreignBrowser.status === 400 && apiError(foreignBrowser).code === "VALIDATION_ERROR", "consent request was usable without its browser binding");
  expectOAuthLog(foreignBrowser, "oauth_consent_auth", "request_expired", "consent request without its browser binding");
  const ssoDenied = await consentRequest("POST", notEntitled, "/approve", { method: "sso", team_id: thirdTeam.id }, { "X-Dense-Mem-CSRF": ssoCSRFToken });
  assertUniformDenial(ssoDenied, "SSO approval for a non-entitled team");
  expectOAuthLog(ssoDenied, "oauth_consent_auth", "team_not_entitled", "SSO approval for a non-entitled team");
}

async function assertResourceReplayDenied({ a, b, ssoA }) {
  for (const [token, path, label] of [
    [a.access, "/mcp/c/other", "alias token on another alias"],
    [a.access, "/mcp", "alias token on the default resource"],
    [b.access, "/mcp/c/team-a", "SSO alias token on another connection"],
    [ssoA.access, "/mcp/c/team-a", "default token on an alias"],
  ]) await expectOAuthDenied(token, path, 401, "AUTH_INVALID", label, "resource_mismatch");
  for (const token of [a.access, ssoA.access]) {
    assertNotFound(await httpRaw(`/teams/${secondTeam.id}/mcp`, { method: "POST", headers: { Authorization: `Bearer ${token}` } }), "retired authenticated team endpoint");
  }
}

async function assertOAuthPrivateMemory({ a, b, aRead, ssoA }, keys) {
  const entraMembership = (teamID) => memberships.find((item) => item.identity === identities.entra && item.teamID === teamID).id;
  for (const [connection, ownerMembershipID, label] of [
    [a, credentialMembership(keys.a.id), "team key"],
    [b, entraMembership(secondTeam.id), "sso"],
    [aRead, credentialMembership(keys.aRead.id), "team key read only"],
    [ssoA, entraMembership(seedTeamID), "sso read only"],
  ]) {
    const remembered = await mcpRPC(connection.access, connection.path, "tools/call", { name: "remember", arguments: oauthRememberInput(label, "private") });
    const result = remembered.payload.result?.structuredContent;
    assert(remembered.payload.result?.isError !== true && result?.processing_state === "completed" && result.space_kind === "private", `${label} OAuth private Remember failed`);
    assertPrivateSpaceOwner(result.evidence, ownerMembershipID, label);
  }
  for (const [connection, label] of [[aRead, "team key read only"], [ssoA, "sso read only"]]) {
    const denied = await mcpRPC(connection.access, connection.path, "tools/call", { name: "remember", arguments: oauthRememberInput(label, "team_shared") });
    assert(denied.payload.result?.isError === true && denied.payload.result?.structuredContent?.reason_code === "memory_write_denied", `${label} OAuth grant wrote team-shared memory`);
  }
}

async function assertBearerSurfaces(a) {
  await expectOAuthDenied(a.refresh, a.path, 401, "AUTH_INVALID", "refresh token as MCP bearer", "refresh_token_as_bearer");
  const portal = await httpRaw("/ui/api/session", { headers: { Authorization: `Bearer ${a.access}` } });
  assert(portal.status === 401 && apiError(portal).code === "AUTH_INVALID" && !portal.text.includes(a.access), "built-in OAuth access token authenticated a /ui API");
  expectOAuthLog(portal, "mcp_oauth_auth", "surface_forbidden", "OAuth access token on /ui");
  await assertOAuthMCP(a, "team-a after rejected bearer surfaces");
}

async function assertCodeReplay(client, keyA) {
  const started = await startConsent(client, aliasResource("code-replay"));
  const code = authorizationCode(started, await approveWithTeamKey(started, teamKeyApproval(keyA, seedTeamID)));
  const wrongVerifier = randomSecret();
  issuedTokens.push(wrongVerifier);
  const mismatch = await exchangeCode(client, started, code, { code_verifier: wrongVerifier });
  assertOAuthError(mismatch, 400, "invalid_grant", "PKCE verifier mismatch");
  expectOAuthLog(mismatch, "oauth_token_exchange", "pkce_mismatch", "PKCE verifier mismatch");
  const issued = { ...issuedTokenPair(await exchangeCode(client, started, code), "code exchange after PKCE mismatch"), path: "/mcp/c/code-replay" };
  await assertOAuthMCP(issued);
  const replay = await exchangeCode(client, started, code);
  assertOAuthError(replay, 400, "invalid_grant", "authorization code replay");
  expectOAuthLog(replay, "oauth_token_exchange", "code_replayed", "authorization code replay", "WARN", { revoked_family: true });
  assertReplayAudited(replay, "code_replayed");
  await expectOAuthDenied(issued.access, issued.path, 401, "AUTH_INVALID", "access token after code replay", "grant_revoked");
  const refresh = await refreshRequest(client, issued.refresh);
  assertOAuthError(refresh, 400, "invalid_grant", "refresh after code replay");
  expectOAuthLog(refresh, "oauth_token_refresh", "grant_revoked", "refresh after code replay");
  assertGrantFamilyRevoked(issued.access, "code_replayed");
}

async function assertRefreshRotationReplay(client, keyA) {
  const first = await connectOAuth(client, aliasResource("refresh-replay"), teamKeyApproval(keyA, seedTeamID));
  const wrongResource = await refreshRequest(client, first.refresh, { resource: `${mcpPublicBaseURL}/mcp` });
  assertOAuthError(wrongResource, 400, "invalid_target", "refresh for another resource");
  expectOAuthLog(wrongResource, "oauth_token_refresh", "resource_mismatch", "refresh for another resource");
  const rotated = { ...issuedTokenPair(await refreshRequest(client, first.refresh), "refresh rotation"), path: first.path };
  assert(rotated.access !== first.access && rotated.refresh !== first.refresh, "refresh did not rotate both tokens");
  await assertOAuthMCP(rotated, "rotated refresh connection");
  const replay = await refreshRequest(client, first.refresh);
  assertOAuthError(replay, 400, "invalid_grant", "rotated refresh token replay");
  expectOAuthLog(replay, "oauth_token_refresh", "refresh_replayed", "rotated refresh token replay", "WARN", { revoked_family: true });
  assertReplayAudited(replay, "refresh_replayed");
  await expectOAuthDenied(rotated.access, first.path, 401, "AUTH_INVALID", "successor access after refresh replay", "grant_revoked");
  const successor = await refreshRequest(client, rotated.refresh);
  assertOAuthError(successor, 400, "invalid_grant", "successor refresh after refresh replay");
  expectOAuthLog(successor, "oauth_token_refresh", "grant_revoked", "successor refresh after refresh replay");
  assertGrantFamilyRevoked(rotated.access, "refresh_replayed");
}

async function assertExpiryAndClientRevocation(client, keyA) {
  const connection = await connectOAuth(client, aliasResource("client-revoke"), teamKeyApproval(keyA, seedTeamID));
  const expired = postgresCommand(`BEGIN; SELECT set_config('app.tx_mode', 'system', true);
    UPDATE oauth_access_tokens SET expires_at=now()-interval '1 second' WHERE token_hash=${sqlLiteral(sha256(connection.access))}; COMMIT;`);
  assert(expired.status === 0, "could not expire the OAuth access token fixture");
  await expectOAuthDenied(connection.access, connection.path, 401, "AUTH_EXPIRED", "expired OAuth access token", "token_expired");
  const renewed = { ...issuedTokenPair(await refreshRequest(client, connection.refresh), "refresh after access expiry"), path: connection.path };
  await assertOAuthMCP(renewed, "renewed connection");
  const revoked = await httpRaw("/oauth/revoke", { method: "POST", form: { token: renewed.refresh, token_type_hint: "refresh_token", client_id: client.client_id } });
  assert(revoked.status === 200 && revoked.text === "" && revoked.headers.get("cache-control") === "no-store", `RFC 7009 revocation returned HTTP ${revoked.status}`);
  expectOAuthLog(revoked, "oauth_revoke", null, "RFC 7009 refresh revocation", "INFO", { revocation_reason: "client_revocation", revoked_family: true });
  await expectOAuthDenied(renewed.access, connection.path, 401, "AUTH_INVALID", "access after RFC 7009 revocation", "grant_revoked");
  const refresh = await refreshRequest(client, renewed.refresh);
  assertOAuthError(refresh, 400, "invalid_grant", "refresh after RFC 7009 revocation");
  expectOAuthLog(refresh, "oauth_token_refresh", "grant_revoked", "refresh after RFC 7009 revocation");
  const unknownToken = `dmor_${randomSecret()}`;
  issuedTokens.push(unknownToken);
  const unknown = await httpRaw("/oauth/revoke", { method: "POST", form: { token: unknownToken, client_id: client.client_id } });
  assert(unknown.status === 200 && unknown.text === "", "RFC 7009 revocation exposed token existence");
}

async function assertKeyRotation(client, { a, b, c }, keyC) {
  const rotation = await controlRaw(`/teams/${thirdTeam.id}/credentials/${keyC.id}/rotate`, { method: "POST", body: {} });
  const rotated = rotation.payload.data;
  assert(rotation.status === 200 && typeof rotated?.api_key === "string" && rotated.api_key !== keyC.apiKey && rotated.credential?.id === keyC.id, "control rotation did not replace the key in place");
  issuedTokens.push(rotated.api_key);
  // Plan section 5: RotateForTeam revocation is diagnosable from an oauth_revoke INFO record.
  expectOAuthLog(rotation, "oauth_revoke", null, "key rotation grant revocation", "INFO", { revocation_reason: "key_rotated" });
  // RotateForTeam revokes the grant family atomically, so the bearer sees a revoked grant.
  await expectOAuthDenied(c.access, c.path, 401, "AUTH_INVALID", "OAuth access after key rotation", "grant_revoked");
  const refresh = await refreshRequest(client, c.refresh);
  assertOAuthError(refresh, 400, "invalid_grant", "OAuth refresh after key rotation");
  expectOAuthLog(refresh, "oauth_token_refresh", "grant_revoked", "OAuth refresh after key rotation");
  assertGrantFamilyRevoked(c.access, "key_rotated");
  await assertOAuthMCP(a, "team-a after another key rotated");
  await assertOAuthMCP(b, "team-b after another key rotated");
}

async function assertConnectedApps(connections, keys) {
  const listA = await portalGrants({ Authorization: `Bearer ${keys.a.apiKey}` }, "team key");
  const grantA = ownedGrant(listA, connections.a.resource, "team_key");
  assert(listA.length === 1, "team key portal listed revoked or foreign OAuth grants");
  const listRead = await portalGrants({ Authorization: `Bearer ${keys.aRead.apiKey}` }, "read-only key");
  const grantRead = ownedGrant(listRead, connections.aRead.resource, "team_key");
  assert(listRead.length === 1, "read-only key portal listed OAuth grants it does not own");
  const listSSO = await portalGrants({ Cookie: ssoCookies() }, "SSO session");
  const grantSSO = ownedGrant(listSSO, connections.ssoA.resource, "sso");
  assert(listSSO.length === 1, "SSO portal listed grants outside its active team or subject");

  const foreign = await httpRaw(`/ui/api/oauth/grants/${grantA.id}`, { method: "DELETE", headers: { Authorization: `Bearer ${keys.aRead.apiKey}` } });
  assert(foreign.status === 404 && apiError(foreign).code === "NOT_FOUND", "read-only user revoked another user's OAuth grant");
  await assertOAuthMCP(connections.a, "team-a after a foreign revocation attempt");
  const own = await httpRaw(`/ui/api/oauth/grants/${grantRead.id}`, { method: "DELETE", headers: { Authorization: `Bearer ${keys.aRead.apiKey}` } });
  assert(own.status === 200 && own.payload.data?.id === grantRead.id && own.payload.data.revoked === true, `own grant revocation returned HTTP ${own.status}`);
  expectOAuthLog(own, "oauth_revoke", null, "user portal grant revocation", "INFO", { revocation_reason: "user_revocation", revoked_family: true });
  await expectOAuthDenied(connections.aRead.access, connections.aRead.path, 401, "AUTH_INVALID", "access after user portal revocation", "grant_revoked");
  return { a: grantA, ssoA: grantSSO };
}

async function assertSSOEntitlementRevocation(client, { b, ssoA }) {
  // Deleting the mapping retires it; the membership stays listed but its entitlement no longer validates.
  await controlJSON(`/sso/providers/${providers.entra.id}/mappings/${entraTeamAMapping.id}`, { method: "DELETE" });
  try {
    await expectOAuthDenied(ssoA.access, ssoA.path, 403, "FORBIDDEN", "SSO grant after entitlement loss", "sso_entitlement_lost");
    const refresh = await refreshRequest(client, ssoA.refresh);
    assertOAuthError(refresh, 400, "invalid_grant", "SSO refresh after entitlement loss");
    expectOAuthLog(refresh, "oauth_token_refresh", "sso_entitlement_lost", "SSO refresh after entitlement loss");
    await assertOAuthMCP(b, "team-b after Team A entitlement loss");
  } finally {
    await controlJSON(`/sso/providers/${providers.entra.id}/mappings/${entraTeamAMapping.id}`, {
      method: "PATCH",
      body: { team_id: seedTeamID, group_id: "oauth-team-a", group_name: "oauth-team-a", scopes: ["read", "write"], role: "member", enabled: true },
    });
  }
}

async function assertOperatorControls(a, grantA, keyA) {
  // Active grants at this point: team-a and SSO team-a (Team A) plus SSO team-b.
  const status = (await controlJSON("/oauth/status")).data;
  assert(status?.authority_mode === "builtin" && status.active_grant_count === 3, "control status miscounted active built-in grants");
  const listed = (await controlJSON(`/oauth/grants?team_id=${seedTeamID}&limit=100&offset=0`)).data;
  const operatorView = listed?.grants?.find((grant) => grant.id === grantA.id);
  assert(listed?.total === 2 && listed.grants.length === 2 && operatorView?.team_id === seedTeamID && operatorView.team_name === seedTeamName, "control grant list lost team context or listed inactive grants");
  assert(operatorView.auth_source === "team_key" && operatorView.subject_display_name === keyA.name && operatorView.resource === a.resource, "control grant list lost subject or resource context");
  const nilTeam = await controlRaw("/oauth/grants?team_id=00000000-0000-0000-0000-000000000000");
  assert(nilTeam.status === 400 && apiError(nilTeam).code === "INVALID_UUID", `control grant list with the nil team UUID returned HTTP ${nilTeam.status}`);
  assert((await controlRaw(`/oauth/grants/${randomUUID()}`, { method: "DELETE" })).status === 404, "operator revoked an unknown grant");
  const revoked = await controlRaw(`/oauth/grants/${grantA.id}`, { method: "DELETE" });
  assert(revoked.status === 200 && revoked.payload.data?.id === grantA.id && revoked.payload.data.revoked === true, `operator revocation returned HTTP ${revoked.status}`);
  expectOAuthLog(revoked, "oauth_revoke", null, "operator grant revocation", "INFO", { revocation_reason: "operator_revocation", revoked_family: true });
  await expectOAuthDenied(a.access, a.path, 401, "AUTH_INVALID", "access after operator revocation", "grant_revoked");
  assert((await controlRaw(`/oauth/grants/${grantA.id}`, { method: "DELETE" })).status === 404, "operator revoked an inactive grant twice");
}

async function connectOAuth(client, resource, approval, redirectURI = loopbackRedirect(47613)) {
  const started = await startConsent(client, resource, redirectURI);
  const redirectURL = approval.method === "team_key" ? await approveWithTeamKey(started, approval) : await approveWithSSO(started, approval);
  const tokens = issuedTokenPair(await exchangeCode(client, started, authorizationCode(started, redirectURL)), `${resource} code exchange`);
  return { ...tokens, resource, path: new URL(resource).pathname };
}

async function startConsent(client, resource, redirectURI = loopbackRedirect(47613), sessionCookie = ssoCookies()) {
  const verifier = randomSecret();
  const state = randomSecret(16);
  issuedTokens.push(verifier);
  const started = await authorize({ client_id: client.client_id, redirect_uri: redirectURI, code_challenge: pkceChallenge(verifier), state, resource });
  assert(started.status === 302, `authorize returned HTTP ${started.status}`);
  const handoff = new URL(started.headers.get("location") ?? "about:blank", userURL);
  const requestID = handoff.searchParams.get("request");
  assert(handoff.pathname === "/ui/oauth/authorize" && requestID, "authorize did not hand off to the consent page");
  const cookies = started.headers.getSetCookie();
  assertOnlyBrowserBindingCookies(cookies, "authorize");
  const binding = cookies.find((item) => item.startsWith("dense_mem_oauth_browser="));
  // The binding is scoped to this request's consent endpoints so concurrent authorizations never clobber each other.
  const cookiePath = binding?.split(";").map((part) => part.trim()).find((part) => /^path=/i.test(part))?.slice("path=".length);
  assert(binding && cookiePath === `/oauth/requests/${requestID}` && /;\s*HttpOnly/i.test(binding) && /;\s*SameSite=Lax/i.test(binding) && /;\s*Max-Age=[1-9]/i.test(binding), "browser binding cookie lost its path, HttpOnly, SameSite, or TTL");
  const browser = binding.split(";")[0].slice("dense_mem_oauth_browser=".length);
  // The service logs only hashes of request IDs, so raw IDs must not reach logs either.
  issuedTokens.push(browser, requestID);
  // The simulated browser also carries /ui SSO cookies; consent must never replace them.
  const flow = { requestID, browser, cookie: `dense_mem_oauth_browser=${browser}; ${sessionCookie}`, verifier, state, redirectURI, resource };
  const view = await consentRequest("GET", flow, "");
  assert(view.status === 200, `consent view returned HTTP ${view.status}`);
  const data = view.payload.data;
  const shape = resourceShape(resource);
  assert(data?.request_id === requestID && data.resource === resource && data.resource_kind === shape.kind, "consent view did not describe the requested resource");
  assert((data.connection_alias ?? null) === shape.alias && !("locked_team_id" in data), "consent view lost its alias or advertised a locked team");
  assert(data.client?.client_id === client.client_id && data.client.registration_kind === "dcr" && data.client.redirect_uri === redirectURI, "consent view did not bind the verified client and runtime redirect_uri");
  assert(data.sso_providers?.some((provider) => provider.id === providers.entra.id), "consent view omitted the enabled SSO provider");
  assert(typeof data.csrf_token === "string" && data.csrf_token.length >= 32, "consent view omitted its CSRF token");
  issuedTokens.push(data.csrf_token);
  for (const name of [seedTeamName, secondTeam.name, thirdTeam.name]) assert(!view.text.includes(name), "pre-authentication consent revealed a team name");
  for (const [header, value] of [["x-frame-options", "DENY"], ["x-content-type-options", "nosniff"], ["referrer-policy", "no-referrer"]]) {
    assert(view.headers.get(header)?.toLowerCase() === value.toLowerCase(), `consent view lost ${header}`);
  }
  assert(view.headers.get("cache-control")?.includes("no-store") && view.headers.get("access-control-allow-origin") !== "*", "consent view was cacheable or wildcard-CORS");
  return { ...flow, csrf: data.csrf_token };
}

async function approveWithTeamKey(flow, { key, teamID }) {
  const preview = await consentRequest("POST", flow, "/preview-key", { team_key: key.apiKey });
  const data = preview.payload.data;
  assert(preview.status === 200 && data?.team_id === teamID && data.credential_name === key.name && data.private_memory === true, `team key preview returned HTTP ${preview.status}`);
  assert(data.team_shared_access === key.sharedAccess && data.scopes?.includes("read") && !preview.text.includes(key.apiKey), "team key preview misdescribed access or reflected the key");
  const approved = await consentRequest("POST", flow, "/approve", { method: "team_key", team_key: key.apiKey });
  assert(approved.status === 200 && typeof approved.payload.data?.redirect_url === "string", `team key approval returned HTTP ${approved.status}`);
  expectOAuthLog(approved, "oauth_consent_approve", null, "team key approval", "INFO", { team_id: teamID });
  return approved.payload.data.redirect_url;
}

async function approveWithSSO(flow, { teamID }) {
  const options = await consentRequest("GET", flow, "/sso");
  assert(options.status === 200 && options.payload.data?.provider_id === providers.entra.id, `SSO consent options returned HTTP ${options.status}`);
  const teams = options.payload.data.teams ?? [];
  const expected = [seedTeamID, secondTeam.id];
  assert(JSON.stringify(teams.map((team) => team.team_id).sort()) === JSON.stringify(expected.sort()), "SSO consent did not list exactly the entitled teams");
  for (const team of teams) {
    assert(team.team_shared_access === (team.team_id === seedTeamID ? "read" : "write"), "SSO consent misdescribed team-shared access");
  }
  const approved = await consentRequest("POST", flow, "/approve", { method: "sso", team_id: teamID }, { "X-Dense-Mem-CSRF": ssoCSRFToken });
  assert(approved.status === 200 && typeof approved.payload.data?.redirect_url === "string", `SSO approval returned HTTP ${approved.status}`);
  expectOAuthLog(approved, "oauth_consent_approve", null, "SSO approval", "INFO", { team_id: teamID });
  return approved.payload.data.redirect_url;
}

function authorizationCode(flow, redirectURL) {
  const response = new URL(redirectURL);
  assert(`${response.origin}${response.pathname}` === flow.redirectURI, "approval redirected somewhere other than the runtime redirect_uri");
  assert(response.searchParams.get("state") === flow.state && response.searchParams.get("iss") === mcpPublicBaseURL && !response.searchParams.has("error"), "authorization response lost state or RFC 9207 iss");
  const code = response.searchParams.get("code");
  assert(typeof code === "string" && code.length >= 32, "authorization response omitted its code");
  issuedTokens.push(code);
  return code;
}

function exchangeCode(client, flow, code, overrides = {}) {
  return httpRaw("/oauth/token", { method: "POST", form: {
    grant_type: "authorization_code", code, code_verifier: flow.verifier, client_id: client.client_id,
    redirect_uri: flow.redirectURI, resource: flow.resource, ...overrides,
  } });
}

function refreshRequest(client, refreshToken, overrides = {}) {
  return httpRaw("/oauth/token", { method: "POST", form: { grant_type: "refresh_token", refresh_token: refreshToken, client_id: client.client_id, ...overrides } });
}

function issuedTokenPair(response, label) {
  assert(response.status === 200, `${label} returned HTTP ${response.status}`);
  assertRawOAuthJSON(response, label);
  const { access_token: access, refresh_token: refresh, token_type: type, expires_in: expiresIn, scope } = response.payload;
  assert(/^dmoa_[A-Za-z0-9_-]{43}$/.test(access) && /^dmor_[A-Za-z0-9_-]{43}$/.test(refresh), `${label} did not issue opaque Dense-Mem tokens`);
  issuedTokens.push(access, refresh);
  assert(type === "Bearer" && expiresIn === 3600, `${label} token type or lifetime changed`);
  assert(typeof scope === "string" && scope.split(" ").includes("read"), `${label} token scope omitted read`);
  return { access, refresh };
}

async function assertOAuthMCP({ access, path }, label = path) {
  const initialized = await mcpRPC(access, path, "initialize", { protocolVersion: "2025-11-25", capabilities: {}, clientInfo: { name: "dense-mem-oauth-e2e", version: "1.0.0" } });
  assert(initialized.status === 200 && initialized.payload.result?.protocolVersion === "2025-11-25", `${label} OAuth initialize returned HTTP ${initialized.status}`);
  assertMCPTools(await mcpTools(access, path), { present: ["recall_memory", "remember"] });
}

async function expectOAuthDenied(token, path, status, code, label, reason) {
  const response = await mcpRequest(token, path);
  assert(response.status === status && response.payload.code === code, `${label} returned HTTP ${response.status} ${String(response.payload.code)}; expected ${status} ${code}`);
  assert(!JSON.stringify(response.payload).includes(token), `${label} reflected bearer material`);
  expectOAuthLog(response, "mcp_oauth_auth", reason, label);
  return response;
}

// reason null accepts any reason_code; success records carry none.
function expectOAuthLog(response, stage, reason, label, level = "WARN", fields = {}) {
  const correlationID = response.headers.get("X-Correlation-ID");
  assertUUID(correlationID, `${label} correlation`);
  oauthLogExpectations.push({ correlationID, stage, reason, label, level, fields });
}

function assertNotFound(response, label) {
  assert(response.status === 404 && apiError(response).code === "NOT_FOUND", `${label} returned HTTP ${response.status} instead of 404 NOT_FOUND`);
}

function authorizeCIMD(clientID) {
  return authorize({ client_id: clientID, redirect_uri: loopbackRedirect(47613), code_challenge: pkceChallenge(randomSecret()), state: randomSecret(16) });
}

// A replayed code or refresh token is a security event with its own audit row.
function assertReplayAudited(response, reason) {
  const correlationID = response.headers.get("X-Correlation-ID");
  assertUUID(correlationID, `${reason} correlation`);
  const result = postgresCommand(`
    SELECT count(*) FROM audit_log
    WHERE operation='REVOKE' AND entity_type='oauth_grant' AND correlation_id=${sqlLiteral(correlationID)}
      AND metadata->>'revocation_reason'=${sqlLiteral(reason)} AND metadata->>'security_event'='oauth_token_replay'
      AND metadata->>'revoked_family'='true';
  `);
  assert(result.status === 0 && result.stdout.trim() === "1", `${reason} did not write exactly one correlated security audit row`);
}

async function setPublicBaseURL(value) {
  await controlJSON("/config/sso", { method: "PATCH", body: { items: [{ key: "PUBLIC_BASE_URL", value }] } });
}

async function consentRequest(method, flow, suffix, body, headers = {}) {
  const csrf = flow.csrf === undefined ? {} : { "X-Dense-Mem-OAuth-CSRF": flow.csrf };
  const response = await httpRaw(`/oauth/requests/${encodeURIComponent(flow.requestID)}${suffix}`, {
    method,
    json: body,
    headers: { Cookie: flow.cookie, "Sec-Fetch-Site": "same-origin", ...csrf, ...headers },
  });
  assertOnlyBrowserBindingCookies(response.headers.getSetCookie(), `consent ${suffix || "view"}`);
  return response;
}

function authorize(params) {
  const query = new URLSearchParams(Object.entries({ response_type: "code", code_challenge_method: "S256", ...params }).filter(([, value]) => value !== undefined));
  return httpRaw(`/oauth/authorize?${query}`, { headers: { Accept: "text/html" } });
}

function assertUnverifiedAuthorize(response, label) {
  assert(response.status === 400 && (response.headers.get("content-type") ?? "").startsWith("text/html"), `${label} returned HTTP ${response.status} instead of an HTML 400`);
  assert(!response.headers.get("location") && response.headers.getSetCookie().length === 0, `${label} redirected or bound a browser before client verification`);
}

function assertOnlyBrowserBindingCookies(cookies, label) {
  for (const cookie of cookies) {
    assert(cookie.startsWith("dense_mem_oauth_browser="), `${label} replaced a cookie outside the OAuth browser binding`);
  }
}

function assertRawOAuthJSON(response, label) {
  assert((response.headers.get("content-type") ?? "").includes("application/json") && !("data" in response.payload), `${label} was not a raw RFC JSON response`);
  assert(response.headers.get("cache-control")?.includes("no-store") && response.headers.get("pragma") === "no-cache", `${label} lost no-store caching headers`);
}

function assertOAuthError(response, status, code, label) {
  assert(response.status === status, `${label} returned HTTP ${response.status}; expected ${status}`);
  assertRawOAuthJSON(response, label);
  assert(response.payload.error === code && typeof response.payload.error_description === "string", `${label} returned OAuth error ${String(response.payload.error)}; expected ${code}`);
}

function assertUniformDenial(response, label) {
  const error = apiError(response);
  assert(response.status === 403 && error.code === "FORBIDDEN" && error.message === "This sign-in cannot authorize the requested connection.", `${label} did not return the uniform consent denial`);
  for (const name of [seedTeamName, secondTeam.name, thirdTeam.name]) assert(!response.text.includes(name), `${label} revealed a team name`);
}

function assertGrantFamilyRevoked(accessToken, reason) {
  const result = postgresCommand(`
    SELECT grant_row.revoked_reason || ':' || (grant_row.revoked_at IS NOT NULL)::text
      || ':' || (SELECT count(*) FROM oauth_access_tokens item WHERE item.grant_id=grant_row.id AND item.revoked_at IS NULL)
      || ':' || (SELECT count(*) FROM oauth_refresh_tokens item WHERE item.grant_id=grant_row.id AND item.revoked_at IS NULL)
    FROM oauth_access_tokens token JOIN oauth_grants grant_row ON grant_row.id=token.grant_id
    WHERE token.token_hash=${sqlLiteral(sha256(accessToken))};
  `);
  assert(result.status === 0 && result.stdout.trim() === `${reason}:true:0:0`, `${reason} did not atomically revoke the whole grant family`);
}

function assertPrivateSpaceOwner(evidence, ownerMembershipID, label) {
  const ids = (evidence ?? []).map((item) => item.evidence_id).filter(Boolean);
  assert(ids.length > 0, `${label} private Remember returned no Evidence IDs`);
  const result = postgresCommand(`
    SELECT DISTINCT space.kind || ':' || COALESCE(space.owner_membership_id::text, '')
    FROM evidence_fragments fragment JOIN memory_spaces space ON space.team_id=fragment.team_id AND space.id=fragment.space_id
    WHERE fragment.fragment_id::text IN (${ids.map(sqlLiteral).join(",")});
  `);
  assert(result.status === 0 && result.stdout.trim() === `private:${ownerMembershipID}`, `${label} OAuth memory landed outside its ADR 0011 private space`);
}

function credentialMembership(credentialID) {
  const result = postgresCommand(`SELECT member.id::text FROM team_memberships member JOIN credentials credential
    ON credential.actor_identity_id=member.actor_identity_id AND credential.team_id=member.team_id WHERE credential.id=${sqlLiteral(credentialID)}::uuid`);
  assert(result.status === 0, "could not resolve the credential membership");
  const membershipID = result.stdout.trim();
  assertUUID(membershipID, "credential membership");
  return membershipID;
}

async function createOAuthKey(teamID, label, scopes) {
  const name = `${runID} ${label}`;
  const created = (await controlJSON(`/teams/${teamID}/credentials`, { method: "POST", body: { name, role: "member", scopes, rate_limit: 600 } })).data;
  assert(typeof created?.api_key === "string" && created.api_key.startsWith("dm_"), `${label} credential creation omitted its key`);
  issuedTokens.push(created.api_key);
  assertUUID(created.credential?.id, `${label} credential`);
  const shared = created.credential.memory_access?.team_shared;
  return { apiKey: created.api_key, id: created.credential.id, name, sharedAccess: shared?.write ? "write" : shared?.read ? "read" : "none" };
}

async function portalGrants(headers, label) {
  const response = await httpRaw("/ui/api/oauth/grants", { headers });
  assert(response.status === 200 && Array.isArray(response.payload.data?.grants), `${label} connected apps returned HTTP ${response.status}`);
  return response.payload.data.grants;
}

function ownedGrant(grants, resource, authSource) {
  const grant = grants.find((item) => item.resource === resource);
  assert(grant && grant.auth_source === authSource && Array.isArray(grant.scopes) && typeof grant.client_name === "string", `connected apps omitted the ${authSource} grant for ${resource}`);
  assertUUID(grant.id, "connected app grant");
  return grant;
}

async function ssoPortalTeam() {
  const session = await httpRaw("/ui/api/session", { headers: { Cookie: ssoCookies() } });
  assert(session.status === 200, `seeded SSO portal session returned HTTP ${session.status}`);
  return session.payload.data?.team?.id;
}

function browserOnlyProvider(name) {
  const input = providerInputs[name];
  return { ...input, protected_resource: { ...input.protected_resource, enabled: false }, enabled: true };
}

function dcrInput(overrides = {}) {
  return {
    client_name: `${runID} MCP client`,
    redirect_uris: [loopbackRedirect(47613)],
    grant_types: ["authorization_code", "refresh_token"],
    response_types: ["code"],
    token_endpoint_auth_method: "client_secret_post",
    ...overrides,
  };
}

function oauthRememberInput(label, targetSpace) {
  const slug = label.replaceAll(" ", "-");
  return {
    target_space: targetSpace,
    idempotency_key: `${runID}:oauth-${slug}-${targetSpace}`,
    evidence: [{ content: `The ${label} OAuth connection keeps ${targetSpace} notes for ${runID}.`, source_type: "manual" }],
  };
}

function resourceShape(resource) {
  const path = new URL(resource).pathname;
  const alias = path.match(/^\/mcp\/c\/([^/]+)$/)?.[1] ?? null;
  return { kind: alias ? "alias" : "default", alias };
}

function teamKeyApproval(key, teamID) {
  return { method: "team_key", key, teamID };
}

function aliasResource(alias) {
  return `${mcpPublicBaseURL}/mcp/c/${alias}`;
}

function loopbackRedirect(port, path = "/callback") {
  return `http://127.0.0.1:${port}${path}`;
}

function ssoCookies() {
  return `dense_mem_sso_session=${ssoSessionToken}; dense_mem_sso_csrf=${ssoCSRFToken}`;
}

function randomSecret(bytes = 32) {
  return randomBytes(bytes).toString("base64url");
}

function pkceChallenge(verifier) {
  return createHash("sha256").update(verifier).digest("base64url");
}

function apiError(response) {
  const body = response.payload?.error && typeof response.payload.error === "object" ? response.payload.error : response.payload;
  return { code: body?.code, message: body?.message };
}

async function httpRaw(path, { method = "GET", headers = {}, json, form, signal } = {}) {
  const init = { method, redirect: "manual", headers: { Accept: "application/json", ...headers }, signal };
  if (json !== undefined) {
    init.headers["Content-Type"] = "application/json";
    init.body = JSON.stringify(json);
  }
  if (form !== undefined) {
    init.headers["Content-Type"] = "application/x-www-form-urlencoded";
    init.body = new URLSearchParams(Object.entries(form).filter(([, value]) => value !== undefined)).toString();
  }
  const response = await fetch(`${userURL}${path}`, init);
  const text = await response.text();
  let payload = {};
  if (text && (response.headers.get("content-type") ?? "").includes("application/json")) {
    try {
      payload = JSON.parse(text);
    } catch {
      throw new Error(`${path.split("?")[0]} returned malformed JSON HTTP ${response.status}`);
    }
  }
  return { status: response.status, headers: response.headers, text, payload };
}

function providerInput({ name, kind, tenantID = "", identityClaim, audience, algorithm, scopeClaim, teamClaim = "", jwksSource = "discovery", mappings }) {
  const profile = kind === "azure_ad" ? "entra" : kind === "pingone" ? "pingone" : "generic";
  return {
    name,
    kind,
    issuer_url: oauthProfileIssuer(profile),
    tenant_id: tenantID,
    identity_claim: identityClaim,
    client_id: `${runID}-${profile}-browser-client`,
    client_secret_env: profile === "generic" ? "DENSE_MEM_E2E_SSO_CLIENT_SECRET" : "",
    scopes: ["openid", "profile", "email"],
    group_claims: ["groups"],
    groups_endpoint: profile === "generic" ? `${oauthInternalURL}/generic/users/{subject}/groups` : "",
    groups_scopes: profile === "generic" ? ["groups.read"] : [],
    protected_resource: {
      enabled: true,
      audiences: [audience],
      jwks_source: jwksSource,
      jwks_uri: jwksSource === "static" ? `${oauthInternalURL}/${profile}/jwks` : "",
      algorithms: [algorithm],
      scope_claim: scopeClaim,
      scope_mappings: mappings.map(([external_scope, internal_scopes]) => ({ external_scope, internal_scopes })),
      team_claim: teamClaim,
    },
    enabled: true,
  };
}

function oauthProfileIssuer(profile) {
  const issuer = `${oauthInternalURL}/${profile}`;
  return profile === "generic" ? `${issuer}/` : issuer;
}

function identityFixture(providerID, subject, active) {
  return { id: randomUUID(), providerID, subject, active };
}

function membershipFixture(identity, teamID, grants, groupID, status) {
  return {
    id: randomUUID(),
    ownerID: randomUUID(),
    identity,
    teamID,
    grants,
    groupID,
    status,
  };
}

function seedOAuthPrincipals(identityFixtures, membershipFixtures, initialMembership,
  { session = ssoSessionToken, csrf = ssoCSRFToken } = {}) {
  const statements = ["BEGIN", "SELECT set_config('app.tx_mode', 'system', true)"];
  for (const identity of identityFixtures) {
    statements.push(`
      INSERT INTO actor_identities (id, kind, team_id, provider, subject, display_name, active)
      VALUES (${sqlLiteral(identity.id)}::uuid, 'human', NULL, ${sqlLiteral(identity.providerID)}, ${sqlLiteral(identity.subject)}, ${sqlLiteral(`E2E ${identity.subject}`)}, true);
      INSERT INTO sso_identities (id, provider_id, subject, external_id, email, display_name, active, last_login_at, last_entitlement_check_at)
      VALUES (${sqlLiteral(identity.id)}::uuid, ${sqlLiteral(identity.providerID)}::uuid, ${sqlLiteral(identity.subject)}, ${sqlLiteral(identity.subject)}, ${sqlLiteral(`${identity.subject}@example.test`)}, ${sqlLiteral(`E2E ${identity.subject}`)}, true, now(), now());
    `);
  }
  for (const membership of membershipFixtures) {
    statements.push(`
      INSERT INTO team_memberships (
        id, actor_identity_id, team_id, status, team_admin, maximum_grants,
        sso_provider_id, sso_group_id, sso_profile_name, sso_entitlement_status,
        sso_last_entitlement_checked_at, sso_last_login_at
      ) VALUES (
        ${sqlLiteral(membership.id)}::uuid, ${sqlLiteral(membership.identity.id)}::uuid,
        ${sqlLiteral(membership.teamID)}::uuid, ${sqlLiteral(membership.status)}, ${membership.teamAdmin === true},
        ARRAY[${membership.grants.map(sqlLiteral).join(",")}]::text[],
        ${sqlLiteral(membership.identity.providerID)}::uuid, ${sqlLiteral(membership.groupID)},
        ${sqlLiteral(`E2E ${membership.identity.subject}`)}, 'active', now(), now()
      );
      INSERT INTO ownership_aliases (team_id, legacy_owner_id, canonical_identity_id, credential_id, reason)
      VALUES (${sqlLiteral(membership.teamID)}::uuid, ${sqlLiteral(membership.ownerID)}::uuid, ${sqlLiteral(membership.identity.id)}::uuid, NULL, 'oauth_e2e');
      INSERT INTO membership_grants (membership_id, grant_name, source)
      SELECT ${sqlLiteral(membership.id)}::uuid, grant_name, 'explicit'
      FROM unnest(ARRAY[${membership.grants.map(sqlLiteral).join(",")}]::text[]) AS grant_name;
    `);
  }
  for (const identity of identityFixtures.filter((item) => !item.active)) {
    statements.push(`
      UPDATE actor_identities SET active=false WHERE id=${sqlLiteral(identity.id)}::uuid;
      UPDATE sso_identities SET active=false WHERE id=${sqlLiteral(identity.id)}::uuid;
    `);
  }
  const entitlementGroups = new Map();
  for (const membership of membershipFixtures) {
    const key = `${membership.identity.providerID}:${membership.identity.subject}`;
    const existing = entitlementGroups.get(key) ?? { identity: membership.identity, groups: new Set() };
    existing.groups.add(membership.groupID);
    entitlementGroups.set(key, existing);
  }
  for (const { identity, groups } of entitlementGroups.values()) {
    statements.push(`
      INSERT INTO sso_entitlement_cache (provider_id, subject, groups, status, checked_at, expires_at, error)
      VALUES (
        ${sqlLiteral(identity.providerID)}::uuid, ${sqlLiteral(identity.subject)},
        ARRAY[${[...groups].map(sqlLiteral).join(",")}]::text[], 'active', now(), now() + interval '8 hours', ''
      );
    `);
  }
  statements.push(`
    INSERT INTO sso_sessions (
      session_hash, identity_id, provider_id, membership_id, team_id, csrf_hash,
      expires_at, created_at, last_seen_at
    ) VALUES (
      ${sqlLiteral(sha256(session))}, ${sqlLiteral(initialMembership.identity.id)}::uuid,
      ${sqlLiteral(initialMembership.identity.providerID)}::uuid, ${sqlLiteral(initialMembership.id)}::uuid,
      ${sqlLiteral(initialMembership.teamID)}::uuid, ${sqlLiteral(sha256(csrf))},
      now() + interval '8 hours', now(), now()
    );
    COMMIT;
  `);
  const result = postgresCommand(statements.join(";\n"));
  if (result.status !== 0) throw new Error("PostgreSQL OAuth fixture seeding failed");
}

function assertProfilePrivateSpaces(identityID, allowedTeamIDs, deniedTeamID) {
  const result = postgresCommand(`
    SELECT space.team_id::text
    FROM memory_spaces space JOIN team_memberships membership ON membership.team_id=space.team_id AND membership.id=space.owner_membership_id
    WHERE space.kind='private' AND membership.actor_identity_id=${sqlLiteral(identityID)}::uuid
    ORDER BY space.team_id;
  `);
  if (result.status !== 0) throw new Error("could not verify OAuth profile-private memory spaces");
  const actual = new Set(result.stdout.trim().split(/\s+/).filter(Boolean));
  for (const teamID of allowedTeamIDs) {
    assert(actual.has(teamID), `OAuth identity is missing its profile-private space for team ${teamID}`);
  }
  assert(!actual.has(deniedTeamID), "OAuth identity received a profile-private space in unrelated team C");
  assert(actual.size === allowedTeamIDs.length, "OAuth identity received an unexpected profile-private space");
}

async function seedTopicSourcesBrowserFixture(providerID) {
  const team = await createTeam(`${runID} Topic Sources`);
  const scopes = ["read", "write"];
  const group = `topics-manager-${randomUUID()}`;
  await createMapping(providerID, team.id, group, scopes, "manager");
  const identity = identityFixture(providerID, `topic-sources-${randomUUID()}`, true);
  const membership = { ...membershipFixture(identity, team.id, scopes, group, "active"), teamAdmin: true };
  const otherTeam = await createTeam(`${runID} Topic History`);
  const otherGroup = `topics-manager-${randomUUID()}`;
  await createMapping(providerID, otherTeam.id, otherGroup, scopes, "manager");
  const other = { ...membershipFixture(identity, otherTeam.id, scopes, otherGroup, "active"), teamAdmin: true };
  const session = randomUUID();
  const csrf = randomUUID();
  seedOAuthPrincipals([identity], [membership, other], membership, { session, csrf });
  const credential = (await controlJSON(`/teams/${team.id}/credentials`, {
    method: "POST", body: { name: "Topic Sources manager", scopes, role: "manager", rate_limit: 300 },
  })).data;
  appendSecretHandoff("topics-session", [session]);
  appendSecretHandoff("topics-csrf", [csrf]);
  appendSecretHandoff("topics-api-key", [credential.api_key]);

  const seed = await remember(userURL, credential.api_key, {
    idempotency_key: randomUUID(), target_space: "team_shared",
    evidence: [{ content: "Page fixture seed.", source_type: "manual", force_insert: true }],
  });
  assert(seed.processing_state === "completed" && seed.evidence.length === 1, "could not create Topic Sources fixture ingest");
  const seedID = seed.evidence[0].evidence_id;
  assertUUID(seedID, "Topic Sources fixture Evidence ID");

  const inserted = postgresCommand(`
    BEGIN;
    SELECT set_config('app.tx_mode', 'system', true);
    WITH records AS (
      SELECT gen_random_uuid() AS id, ordinal,
        'Pagination fixture row ' || lpad(ordinal::text, 2, '0') ||
        CASE WHEN ordinal % 2 = 0 THEN ' filtered' ELSE '' END AS content
      FROM generate_series(1, 52) AS series(ordinal)
    )
    INSERT INTO evidence_fragments (team_id, fragment_id, ingest_id, owner_profile_id,
      space_id, space_generation, evidence_index, content, content_hash, source_type, authority, force_insert)
    SELECT seed.team_id, records.id, seed.ingest_id, seed.owner_profile_id, seed.space_id, seed.space_generation,
      records.ordinal, records.content, 'sha256:' || encode(sha256(convert_to(records.content, 'UTF8')), 'hex'),
      'manual', 'primary', true
    FROM evidence_fragments AS seed CROSS JOIN records
    WHERE seed.team_id=${sqlLiteral(team.id)}::uuid AND seed.fragment_id=${sqlLiteral(seedID)}::uuid;
    COMMIT;
  `);
  assert(inserted.status === 0 && inserted.stdout.includes("INSERT 0 52"), "could not seed all Topic Sources rows");
  return team.id;
}

async function createTeam(name) {
  const response = await controlJSON("/teams", {
    method: "POST",
    body: { name, description: "OAuth protected-resource E2E" },
  });
  assertUUID(response.data?.id, "created team ID");
  return response.data;
}

async function createMapping(providerID, teamID, groupID, scopes, role = "member") {
  const response = await controlJSON(`/sso/providers/${providerID}/mappings`, {
    method: "POST",
    body: { team_id: teamID, group_id: groupID, group_name: groupID, scopes, role, enabled: true },
  });
  assertUUID(response.data?.id, "mapping ID");
  return response.data;
}

async function issueToken(profile, options = {}) {
  const response = await mockJSON("/fixture/token", { profile, ...options });
  const token = response.token;
  if (typeof token !== "string" || token.split(".").length !== 3) throw new Error("OAuth fixture did not return a JWT");
  issuedTokens.push(token);
  return token;
}

async function setMockState(profile, state) {
  await mockJSON("/fixture/state", { profile, ...state });
}

async function mockJSON(path, body) {
  const response = await fetch(`${oauthMockURL}${path}`, {
    method: "POST",
    headers: { Authorization: `Bearer ${oauthFixtureToken}`, Accept: "application/json", "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  const payload = await response.json().catch(() => ({}));
  if (!response.ok) throw new Error(`OAuth fixture HTTP ${response.status}; response body redacted`);
  return payload;
}

async function assertChallenge(path, expectedMetadataURL) {
  const response = await mcpRequest(undefined, path);
  assert(response.status === 401, `${path} missing-auth response was not 401`);
  assert(response.headers.get("www-authenticate") === `Bearer resource_metadata="${expectedMetadataURL}"`, `${path} challenge did not identify its matching RFC 9728 document`);
}

async function mcpTools(token, path) {
  const response = await mcpRequest(token, path);
  const names = new Set((response.payload.result?.tools ?? []).map((tool) => tool.name));
  return { ...response, names };
}

async function expectMCPStatus(token, path, status) {
  const response = await mcpRequest(token, path);
  assert(response.status === status, `${path} returned HTTP ${response.status}; expected ${status}`);
}

async function expectMCPError(token, path, status, code, label = path) {
  const response = await mcpRequest(token, path);
  assert(response.status === status, `${label} returned HTTP ${response.status}; expected ${status}`);
  assert(response.payload.code === code, `${label} returned bounded code ${String(response.payload.code)}; expected ${code}`);
  assert(!JSON.stringify(response.payload).includes(token), `${label} reflected bearer material`);
  return response;
}

function assertMCPTools(response, { present = [], absent = [] }) {
  assert(response.status === 200 && response.payload.result && !response.payload.error, `MCP tools/list returned HTTP ${response.status}`);
  for (const name of present) assert(response.names.has(name), `MCP tools/list omitted ${name}`);
  for (const name of absent) assert(!response.names.has(name), `MCP tools/list exposed ${name} beyond intersected grants`);
}

async function mcpRequest(token, path, extraHeaders = {}) {
  return mcpRPC(token, path, "tools/list", {}, extraHeaders);
}

async function assertMCPToolSuccess(token, path, name, args) {
  const response = await mcpRPC(token, path, "tools/call", { name, arguments: args });
  assert(response.status === 200 && response.payload.result !== undefined && !response.payload.error, `${name} was not invokable through ${path}`);
}

async function mcpRPC(token, path, method, params, extraHeaders = {}) {
  const headers = { Accept: "application/json", "Content-Type": "application/json", ...extraHeaders };
  if (token !== undefined) headers.Authorization = `Bearer ${token}`;
  const response = await fetch(`${userURL}${path}`, {
    method: "POST",
    headers,
    body: JSON.stringify({ jsonrpc: "2.0", id: ++rpcID, method, params }),
  });
  const text = await response.text();
  let payload = {};
  try {
    payload = text ? JSON.parse(text) : {};
  } catch {
    throw new Error(`MCP ${path} returned non-JSON HTTP ${response.status}`);
  }
  return { status: response.status, headers: response.headers, payload };
}

async function publicJSON(path, options = {}) {
  const response = await fetch(`${userURL}${path}`, {
    method: options.method ?? "GET",
    headers: { Accept: "application/json", "Content-Type": "application/json", ...options.headers },
    body: options.body === undefined ? undefined : JSON.stringify(options.body),
  });
  const text = await response.text();
  let payload = {};
  try {
    payload = text ? JSON.parse(text) : {};
  } catch {
    throw new Error(`public ${path} returned non-JSON HTTP ${response.status}`);
  }
  return { status: response.status, headers: response.headers, payload };
}

async function controlJSON(path, options = {}) {
  const response = await controlRaw(path, options);
  if (response.status < 200 || response.status > 299) {
    throw new Error(`control ${path} returned HTTP ${response.status}; response body redacted`);
  }
  return response.payload;
}

async function controlRaw(path, options = {}) {
  const response = await fetch(`${controlURL}/control/api${path}`, {
    method: options.method ?? "GET",
    headers: { Authorization: `Bearer ${controlToken}`, Accept: "application/json", "Content-Type": "application/json" },
    body: options.body === undefined ? undefined : JSON.stringify(options.body),
  });
  const text = await response.text();
  let payload = {};
  try {
    payload = text ? JSON.parse(text) : {};
  } catch {
    throw new Error(`control ${path} returned non-JSON HTTP ${response.status}`);
  }
  return { status: response.status, headers: response.headers, payload };
}

// Secrets include the claim sentinel, so the whole-row scan also covers the
// audit metadata and payload columns the sentinel check used to read.
function assertNoOAuthSecretsPersisted(secrets) {
  assertScannableSecrets(secrets);
  const tables = [
    "sso_providers", "sso_entitlement_cache", "audit_log", "operation_logs", "security_ip_bans",
    "oauth_clients", "oauth_auth_requests", "oauth_grants", "oauth_authorization_codes", "oauth_access_tokens", "oauth_refresh_tokens",
  ];
  // LATERAL serializes each row once and tests every secret against it.
  const result = postgresCommand(`
    SELECT DISTINCT persisted.source || '#' || hit.secret_index::text
    FROM (
      ${tables.map((table) => `SELECT ${sqlLiteral(table)} AS source, to_jsonb(persisted_row)::text AS row_text FROM ${table} persisted_row`).join("\n      UNION ALL ")}
    ) persisted
    CROSS JOIN LATERAL (
      SELECT item.secret_index FROM unnest(ARRAY[${secrets.map(sqlLiteral).join(",")}]::text[]) WITH ORDINALITY AS item(secret_text, secret_index)
      WHERE strpos(persisted.row_text, item.secret_text) > 0
    ) hit;
  `);
  if (result.status !== 0) throw new Error("could not scan persistence boundaries for OAuth secret material");
  // Report only table and secret index, never the secret itself.
  if (result.stdout.trim()) throw new Error(`OAuth secret material crossed a persistence boundary: ${result.stdout.trim().split("\n").join(", ")}`);
}

function assertScannableSecrets(secrets) {
  // An empty string would match every row and log line.
  assert(secrets.length > 0 && secrets.every((secret) => typeof secret === "string" && secret.length >= 8), "secret scan received an empty or malformed secret");
}

function serverLogs() {
  // Phase 2 roughly doubles TRACE output; keep headroom so a full buffer is not misread as a failure.
  const result = spawnSync("docker", ["compose", "-p", composeProject, "-f", composeFile, "logs", "--no-color", "server"], {
    cwd: repositoryRoot(), encoding: "utf8", maxBuffer: 128 * 1024 * 1024,
  });
  if (result.status !== 0) throw new Error("could not inspect server logs for OAuth bearer leakage");
  return `${result.stdout}\n${result.stderr}`;
}

function assertNoSecretsInServerLogs(logs, secrets) {
  assertScannableSecrets(secrets);
  const leaked = secrets.flatMap((secret, index) => (logs.includes(secret) ? [index + 1] : []));
  if (leaked.length > 0) throw new Error(`OAuth bearer or claim material crossed the server log boundary: secret #${leaked.join(", #")}`);
}

// Raw secrets travel to the post-Playwright scan through a private mktemp file,
// never through the result file.
function appendSecretHandoff(source, secrets) {
  assert(secrets.every((secret) => !/[\t\r\n]/.test(secret)), "secret handoff value contains a separator");
  appendFileSync(secretHandoffFile, secrets.map((secret) => `${source}\t${secret}\n`).join(""), { mode: 0o600 });
}

function readSecretHandoff() {
  const entries = readFileSync(secretHandoffFile, "utf8").split("\n").filter(Boolean).map((line) => line.split("\t"));
  const sources = new Set(entries.map(([source]) => source));
  assert(entries.every((entry) => entry.length === 2 && entry[1]), "OAuth secret handoff is malformed");
  assert(sources.has("phase2") && sources.has("playwright"), "OAuth secret handoff lacks Phase 2 or Playwright secrets");
  return [...new Set(entries.map(([, secret]) => secret))];
}

function assertNoOAuthSecretsInLogs(secrets) {
  const logs = serverLogs();
  assertNoSecretsInServerLogs(logs, secrets);
  const records = logs.split("\n").filter((line) => line.includes('{"time":'))
    .map((line) => JSON.parse(line.slice(line.indexOf('{"time":'))));
  if(nativeRenewalProviderID){
    const checks=records.filter(r=>r.msg==="sso_entitlement_checked" && r.provider_id_hash===createHash("sha256").update(nativeRenewalProviderID).digest("hex").slice(0,16));
    for(const outcome of ["active","denied","error"])assert(checks.some(r=>r.outcome===outcome),`native diagnostics omitted ${outcome}`);
    for(const record of checks){assert(record.entitlement_source==="zitadel_project_roles" && record.reason_code && record.checked_at && record.entitlement_expires_at && Number.isInteger(record.check_order) && Number.isInteger(record.authority_revision),"native logs lost decision context");assertUUID(record.correlation_id,"native entitlement correlation");}
    const failed=checks.find(r=>r.outcome==="error");assert(failed.next_action==="retry" && failed.retry_at,"native outage log omitted retry action");
  }
  let profileID;
  assert(credentialLogExpectations.length > 0, "credential authentication log cases were not exercised");
  for (const expected of credentialLogExpectations) {
    const matching = records.filter((record) => record.msg === "http_request" && record.correlation_id === expected.correlationID);
    assert(matching.length === 1, "credential authentication did not retain one correlated console outcome");
    const record = matching[0];
    assert(record.level === (expected.status === 200 ? "INFO" : "ERROR") && record.status === expected.status, "credential authentication log level or outcome changed");
    assert(record.route === expected.route && Number.isFinite(record.duration_ms), "credential authentication log lost its route or timing");
    if (expected.cause) {
      assert(record.error?.endsWith(`: ${expected.cause}`), "credential authentication logs did not explain the bounded rejection cause");
    } else {
      assert(record.team_id === seedTeamID && record.credential_id === expected.credentialID, "credential authentication logs lost trusted team or credential context");
      assertUUID(record.profile_id, "authenticated log profile");
      profileID ??= record.profile_id;
      assert(record.profile_id === profileID, "bearer and portal authentication logs disagree on the owner");
    }
  }
  assert(oauthLogExpectations.length > 0, "built-in OAuth log cases were not exercised");
  for (const expected of oauthLogExpectations) {
    const matching = records.filter((record) => record.correlation_id === expected.correlationID
      && record.stage === expected.stage
      && (expected.reason === null || record.reason_code === expected.reason)
      && record.level === expected.level
      && Object.entries(expected.fields).every(([key, value]) => record[key] === value));
    assert(matching.length > 0, `${expected.label} lacked a correlated ${expected.level} ${expected.stage} log with reason_code ${expected.reason ?? "(any)"}`);
  }
}

function postgresCommand(sql) {
  return spawnSync("docker", [
    "compose", "-p", composeProject, "-f", composeFile, "exec", "-T", "-e", "PGOPTIONS=-c app.storage_layout=feature-storage-v1 -c app.topic_layout=topic-storage-v1", "postgres", "sh", "-ec",
    'psql -X -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -At -c "$1"',
    "oauth-mcp-e2e", sql,
  ], { cwd: repositoryRoot(), encoding: "utf8", maxBuffer: 20 * 1024 * 1024 });
}

function sha256(value) {
  return createHash("sha256").update(value).digest("hex");
}

function sqlLiteral(value) {
  return `'${String(value).replaceAll("'", "''")}'`;
}

function repositoryRoot() {
  return fileURLToPath(new URL("../..", import.meta.url));
}

function assertUUID(value, label) {
  assert(typeof value === "string" && /^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i.test(value), `${label} missing`);
}

function assert(condition, message) {
  if (!condition) throw new Error(message);
}

function delay(milliseconds) {
  return new Promise((resolve) => setTimeout(resolve, milliseconds));
}

function requiredEnv(name) {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is required`);
  return value;
}
