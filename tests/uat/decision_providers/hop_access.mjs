// Production-entry fixtures only. The authority, caller, corpus, database and
// delayed provider all belong to the disposable decision_providers deployment.
import assert from "node:assert/strict";
import { createHash, randomBytes, randomUUID } from "node:crypto";
import { lookup } from "node:dns/promises";
import { isIP } from "node:net";
import { setTimeout as sleep } from "node:timers/promises";
import { isDeepStrictEqual } from "node:util";
import { postgresQuery, postgresExec } from "../synchronous_write/cases/remember.mjs";
import { progressCall } from "../synchronous_write/cases/progress.mjs";
import { callTool, remember } from "./rpc.mjs";

const uuid = /^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$/i;
const publicFixture = "https://recall-hop.example.test";
const redirectURI = "http://127.0.0.1:47613/callback";
const random = () => randomBytes(32).toString("base64url");
const json = (data) => ({ method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(data) });
const form = (data) => ({ method: "POST", body: new URLSearchParams(data) });

async function at(base, path, expected, init = {}) {
  // Never dereference an issuer, redirect_uri, Location or URL from a response.
  const response = await fetch(new URL(path, base), { ...init, redirect: "manual", signal: AbortSignal.timeout(10000) });
  assert(response.status === expected, `local fixture ${init.method ?? "GET"} expected ${expected}, got ${response.status}`);
  return response;
}

async function openAuthority(control, controlToken) {
  const headers = { Authorization: `Bearer ${controlToken}`, "Content-Type": "application/json" };
  const status = async () => (await (await at(control, "/control/api/oauth/status", 200, { headers })).json()).data;
  const setBase = (value) => at(control, "/control/api/config/sso", 200, { method: "PATCH", headers, body: JSON.stringify({ items: [{ key: "PUBLIC_BASE_URL", value }] }) });
  const prior = await status();
  if (prior.authority_mode === "builtin" && prior.public_base_url && !prior.reason_code) {
    return { issuer: prior.public_base_url, restore: async () => {} };
  }
  assert(prior.authority_mode === "dormant" && !prior.public_base_url && prior.reason_code === "public_base_url_missing", "refusing to change an existing authority");
  await setBase(publicFixture);
  try {
    const active = await status();
    assert(active.authority_mode === "builtin" && active.public_base_url === publicFixture, "fixture authority was not activated");
    return { issuer: publicFixture, restore: async () => {
      await setBase("");
      const final = await status();
      assert(final.authority_mode === prior.authority_mode && final.reason_code === prior.reason_code && !final.public_base_url, "did not restore the original authority configuration");
    } };
  } catch (err) { await setBase(""); throw err; }
}

// Mint only through production public PKCE, browser-bound consent and token
// exchange. No credential is manufactured in SQL or exposed in a receipt.
async function issueReader(base, issuer, apiKey, employee) {
  const registered = await at(base, "/oauth/register", 201, json({ client_name: `Hop fixture ${randomUUID()}`,
    redirect_uris: [redirectURI], grant_types: ["authorization_code", "refresh_token"], response_types: ["code"], token_endpoint_auth_method: "none" }));
  const { client_id: clientID } = await registered.json();
  assert(typeof clientID === "string" && clientID.startsWith("dmc_"), "fixture client registration failed");
  const resource = `${issuer.replace(/\/$/, "")}/mcp`, verifier = random(), state = random();
  const params = new URLSearchParams({ response_type: "code", client_id: clientID, redirect_uri: redirectURI, resource, state,
    code_challenge_method: "S256", code_challenge: createHash("sha256").update(verifier).digest("base64url") });
  const start = await at(base, `/oauth/authorize?${params}`, 302, { headers: { Accept: "text/html" } });
  const location = new URL(start.headers.get("location"), base);
  const requestID = location.searchParams.get("request");
  assert(location.pathname === "/ui/oauth/authorize" && /^[a-zA-Z0-9_-]{20,256}$/.test(requestID ?? ""), "missing valid consent request");
  const cookie = start.headers.getSetCookie().find((value) => value.startsWith("dense_mem_oauth_browser="))?.split(";")[0];
  assert(cookie, "missing browser binding");
  const path = `/oauth/requests/${encodeURIComponent(requestID)}`, headers = { Cookie: cookie, "Sec-Fetch-Site": "same-origin" };
  const view = (await (await at(base, path, 200, { headers })).json()).data;
  assert(view?.client?.client_id === clientID && view.resource === resource && view.csrf_token, "consent did not bind the registered client and resource");
  let consent;
  if (employee) {
    headers.Cookie += "; " + employee.headers.Cookie;
    headers["X-Dense-Mem-CSRF"] = employee.headers["X-Dense-Mem-CSRF"];
    consent = json({ method: "sso", team_id: employee.teamID });
  } else {
    const previewBody = json({ team_key: apiKey });
    const preview = (await (await at(base, `${path}/preview-key`, 200, { ...previewBody, headers: { ...previewBody.headers, ...headers, "X-Dense-Mem-OAuth-CSRF": view.csrf_token } })).json()).data;
    assert(preview?.preview_id, "missing reviewed key permissions");
    consent = json({ method: "team_key", team_key: apiKey, preview_id: preview.preview_id });
  }
  const granted = (await (await at(base, `${path}/approve`, 200, { ...consent, headers: { ...consent.headers, ...headers, "X-Dense-Mem-OAuth-CSRF": view.csrf_token } })).json()).data;
  const redirect = new URL(granted.redirect_url);
  const code = redirect.searchParams.get("code");
  assert(redirect.origin + redirect.pathname === redirectURI && redirect.searchParams.get("state") === state && redirect.searchParams.get("iss") === issuer && code, "OAuth consent return was not bound to the approved client");
  const issued = await (await at(base, "/oauth/token", 200, form({ grant_type: "authorization_code", code, code_verifier: verifier,
    client_id: clientID, redirect_uri: redirectURI, resource }))).json();
  assert(issued.token_type === "Bearer" && issued.scope?.split(" ").includes("read") && /^dmoa_[\w-]{43}$/.test(issued.access_token) && /^dmor_[\w-]{43}$/.test(issued.refresh_token), "OAuth fixture did not receive its read grant");
  const revoke = async (raw, hint) => { await at(base, "/oauth/revoke", 200, form({ token: raw, token_type_hint: hint, client_id: clientID })); };
  return { access: issued.access_token, revokeAccess: () => revoke(issued.access_token, "access_token"), cleanup: () => revoke(issued.refresh_token, "refresh_token") };
}

async function assertNoProviderTransaction(base) {
  // Distinguish this child's pool from the other fixture server and from the
  // observer. A missing/misaddressed pool must not pass as zero transactions.
  const addresses = (await lookup(new URL(base).hostname, { all: true })).map(({ address }) => address);
  assert(addresses.length && addresses.every((address) => isIP(address)), "cannot identify the held child's database connections");
  const ips = addresses.map((address) => `'${address}'::inet`).join(",");
  for (let attempt = 0; attempt < 4; attempt++) {
    const counts = postgresQuery(`SELECT count(*)||'|'||count(*) FILTER (WHERE s.xact_start IS NOT NULL)||'|'||count(*) FILTER (WHERE r.rolsuper OR r.rolbypassrls) FROM pg_stat_activity s JOIN pg_roles r ON r.rolname=s.usename WHERE s.datname=current_database() AND s.client_addr IN (${ips}) AND s.pid<>pg_backend_pid()`);
    const [connections, open, privileged] = counts.split("|").map(Number);
    if (connections > 0 && open === 0 && privileged === 0) return;
    await sleep(50);
  }
  assert.fail("the held child's real, non-bypass PostgreSQL pool was absent or had an open transaction");
}

async function delayed({base, args, access, arm, wait, release}, round, whileHeld) {
  let exchange;
  await arm(round);
  try {
    exchange = progressCall({ base, apiKey: access, name: "recall_memory", args, token: JSON.stringify(randomUUID()), signal: AbortSignal.timeout(65000) });
    // Bound the barrier and distinguish early completion from a real provider
    // wait. Attach a rejection handler immediately, including on cleanup.
    await Promise.race([wait(round), exchange.then(() => { throw new Error("Recall completed before its provider was held"); })]);
    await assertNoProviderTransaction(base);
    await whileHeld();
  } finally {
    try { await release(); } finally { if (exchange) await exchange; }
  }
  return exchange;
}

function cleanFrame(value, excluded) {
  const wire = JSON.stringify(value);
  assert(excluded.every((item) => !wire.includes(item)), "stale or credential material appeared in a public Recall frame");
}

// An operational failure after tools/call starts is an SDK tool error, not
// a JSON-RPC protocol error. Both public copies must contain only the denial.
export function assertWithdrawnRecall(terminal, { teamName, imageVersion }) {
  const result = terminal?.result, failure = result?.structuredContent;
  assert(terminal && !Object.hasOwn(terminal, "error") && result?.isError === true,
    "withdrawn access did not end in a Recall tool error");
  assert(failure?.code === "unauthorized_scope" && failure.reason_code === "authorization_required",
    "withdrawn access did not return the required authorization code and reason");
  const { message, remediation, correlation_id } = failure;
  const bounded = (s) => typeof s === "string" && s.length > 0 && s.length <= 512;
  assert(bounded(message) && bounded(remediation) && typeof correlation_id === "string" && uuid.test(correlation_id) && isDeepStrictEqual(failure, {
    code: "unauthorized_scope", reason_code: "authorization_required", message, remediation, correlation_id,
    retryable: false, next_action: "obtain_authorization", details: { tool: "recall_memory" },
  }), "withdrawn access returned unexpected fields or data with its denial");
  // progressCall requests MCP 2026-07-28. The SDK marks final results complete
  // and adds the server identity; verify it against the fixture, not the reply.
  const { resultType, _meta, ...payload } = result;
  assert(resultType === "complete" && isDeepStrictEqual(_meta, {
    "io.modelcontextprotocol/serverInfo": {
      name: `dense-mem-${teamName}`, title: teamName, description: `Dense-Mem MCP server for team "${teamName}".`, version: imageVersion,
    },
  }), "withdrawn access returned unexpected MCP completion metadata");
  const text = payload.content?.[0]?.text;
  assert(typeof text === "string" && isDeepStrictEqual(payload, {
    isError: true, structuredContent: failure, content: [{ type: "text", text }],
  }), "withdrawn access returned unexpected tool content");
  let copy;
  try { copy = JSON.parse(text); } catch { assert.fail("withdrawn access returned malformed text content"); }
  assert(isDeepStrictEqual(copy, failure), "withdrawn access returned inconsistent text and structured content");
}

// Seed only the employee sign-in. The real portal creates the personal key
// and changes its read permission while the original OAuth call is in flight.
export async function verifyDelayedOwnerWithdrawal({ base, control, controlToken, teamID, teamName, imageVersion, args, arm, wait, release }) {
  assert(process.env.DENSE_MEM_E2E_SCENARIO === "decision_providers" && uuid.test(teamID));
  const provider = randomUUID(), identity = randomUUID(), member = randomUUID();
  const session = random(), csrf = random();
  const hash = value => createHash("sha256").update(value).digest("hex");
  postgresExec(`
    INSERT INTO sso_providers(id,name,kind,issuer_url,client_id,enabled)
      VALUES('${provider}','${provider}','generic_oidc','https://employee.example.test/${provider}','${provider}',true);
    INSERT INTO actor_identities(id,kind,provider,subject,display_name,active)
      VALUES('${identity}','human','${provider}','${identity}','Reader',true);
    INSERT INTO sso_identities(id,provider_id,subject,external_id,display_name,active)
      VALUES('${identity}','${provider}','${identity}','${identity}','Reader',true);
    INSERT INTO sso_group_mappings(provider_id,team_id,group_id,scopes,enabled)
      VALUES('${provider}','${teamID}','reader',ARRAY['read'],true);
    INSERT INTO team_memberships(id,actor_identity_id,team_id,status,maximum_grants,sso_provider_id,sso_group_id,sso_entitlement_status)
      VALUES('${member}','${identity}','${teamID}','active',ARRAY['read'],'${provider}','reader','active');
    INSERT INTO membership_grants(membership_id,grant_name,source) VALUES('${member}','read','explicit');
    INSERT INTO ownership_aliases(team_id,legacy_owner_id,canonical_identity_id,reason)
      VALUES('${teamID}','${member}','${identity}','employee_fixture');
    INSERT INTO sso_entitlement_cache(provider_id,subject,groups,status,checked_at,expires_at)
      VALUES('${provider}','${identity}',ARRAY['reader'],'active',now(),now()+interval '1 hour');
    INSERT INTO sso_sessions(session_hash,identity_id,provider_id,membership_id,team_id,csrf_hash,expires_at)
      VALUES('${hash(session)}','${identity}','${provider}','${member}','${teamID}','${hash(csrf)}',now()+interval '1 hour')
  `, "decision-employee");
  const headers = { Cookie: `dense_mem_sso_session=${session}; dense_mem_sso_csrf=${csrf}`,
    "X-Dense-Mem-CSRF": csrf, "Content-Type": "application/json" };
  const path = "/ui/api/sso/credentials";
  const authority = await openAuthority(control, controlToken);
  try {
    const created = (await (await at(base, path, 201, { ...json({ name: identity, scopes: ["read"], rate_limit: 100,
      expected_team_id: teamID, expected_membership_id: member, read_owner_notes: true }), headers })).json()).data;
    const key = created.credential;
    assert(key.read_owner_notes && key.read_revision > 0);
    const employee = await issueReader(base, authority.issuer, null, { teamID, headers });
    const filter = { hop_fixture: randomUUID() };
    const text = "The Orchardhop pilot names Zerophine as its owner. The Orchardhop pilot office is in the private employee notebook.";
    let employeeID;
    try {
      const saved = await remember(base, employee.access, {
        target_space: "private", idempotency_key: randomUUID(),
        evidence: [{ content: text, source_type: "manual", force_insert: true, metadata: filter }],
      });
      employeeID = saved.evidence[0].evidence_id;
      assert(uuid.test(employeeID));
    } finally { await employee.cleanup(); }
    const reader = await issueReader(base, authority.issuer, created.api_key);
    try {
      const receipt = await delayed({ base, args: { ...args, metadata_filter: filter },
        access: reader.access, arm, wait: round => wait(round, employeeID), release }, 1, async () => {
        await at(base, path + "/" + key.id + "/private-memory", 200, {
          ...json({ expected_team_id: teamID, read_revision: key.read_revision, read_owner_notes: false }), method: "PATCH", headers,
        });
      });
      assertWithdrawnRecall(receipt.terminal, { teamName, imageVersion });
      cleanFrame([receipt.terminal, receipt.progress], [employeeID, text, created.api_key, session, csrf, reader.access]);
      const lookup = () => callTool(base, reader.access, "list_evidence", { space: "private" });
      const withdrawn = await lookup();
      assert(!withdrawn.isError && !withdrawn.receipt.evidence.some(item => item.evidence_id === employeeID));
      await at(base, path + "/" + key.id + "/private-memory", 200, {
        ...json({ expected_team_id: teamID, read_revision: key.read_revision + 1, read_owner_notes: true }), method: "PATCH", headers,
      });
      const restored = await lookup();
      assert(!restored.isError && restored.receipt.evidence.some(item => item.evidence_id === employeeID));
    } finally { await reader.cleanup(); }
  } finally { await authority.restore(); }
}

// Run last because case two deliberately retracts the chosen parent in this
// child's own synthetic corpus. wait(2) verifies the descendant really entered
// the next assessment before the parent changes; mere absence is not evidence.
export async function verifyDelayedHopAccess(fixture) {
  const { base, control, teamID, teamName, imageVersion, args, parentEvidenceID, descendantEvidenceID, clue } = fixture;
  const user = new URL(base), admin = new URL(control);
  assert(process.env.DENSE_MEM_E2E_SCENARIO === "decision_providers" && user.protocol === "http:" && admin.protocol === "http:" && user.hostname === admin.hostname && !user.hostname.includes(".") && user.port === "8080" && admin.port === "8090", "delayed checks require the same isolated production child");
  assert([teamID, parentEvidenceID, descendantEvidenceID].every((id) => uuid.test(id)) && parentEvidenceID !== descendantEvidenceID && args.limit === 10 && typeof clue === "string" && clue.length > 0, "expected the isolated ten-result parent/descendant fixture");
  assert(typeof teamName === "string" && teamName.startsWith("hop-") && uuid.test(teamName.slice(4)) &&
    typeof imageVersion === "string" && imageVersion === imageVersion.trim() && /^[a-zA-Z0-9][a-zA-Z0-9._+-]{0,127}$/.test(imageVersion),
    "expected the isolated tenant name and binary image version");
  return exerciseDelayedReads(fixture);
}

async function exerciseDelayedReads({ base, control, controlToken, apiKey, teamID, teamName, imageVersion, args, parentEvidenceID, descendantEvidenceID, clue, arm, wait, release }) {
  const exclusions = [parentEvidenceID, descendantEvidenceID];
  const checkStorage = () => assert.equal(postgresQuery("SELECT to_regclass('public.recall_feedback_events') IS NULL AND to_regclass('public.recall_outcomes') IS NULL AND to_regclass('public.recall_rerank_outcomes') IS NULL"), "t");
  checkStorage();
  await verifyDelayedOwnerWithdrawal({ base, control, controlToken, teamID, teamName, imageVersion, args, arm, wait, release });
  const authority = await openAuthority(control, controlToken);
  let revokedCorrelationID;
  try {
    const revoked = await issueReader(base, authority.issuer, apiKey);
    try {
      const receipt = await delayed({ base, args, access: revoked.access, arm, wait, release }, 1, async () => {
        await revoked.revokeAccess();
      });
      assertWithdrawnRecall(receipt.terminal, { teamName, imageVersion });
      cleanFrame([receipt.terminal, receipt.progress], [...exclusions, clue, revoked.access, apiKey]);
      revokedCorrelationID = receipt.correlationID;
    } finally { await revoked.cleanup(); }

    const reader = await issueReader(base, authority.issuer, apiKey);
    try {
      const receipt = await delayed({ base, args, access: reader.access, arm, wait, release }, 2, async () => {
        const removed = await callTool(base, apiKey, "retract_evidence", { evidence_ids: [parentEvidenceID], reason: "Disposable delayed Recall freshness fixture", idempotency_key: randomUUID() });
        assert(!removed.isError && removed.receipt.retracted_evidence_ids?.includes(parentEvidenceID), "fixture owner could not retract its Evidence");
      });
      const result = receipt.terminal.result?.structuredContent;
      assert(!receipt.terminal.error && !receipt.terminal.result?.isError && Array.isArray(result?.results) && result.results.length > 0, "retained grant must return freshly eligible Evidence");
      cleanFrame(receipt.terminal, [...exclusions, reader.access, apiKey]);
      cleanFrame(receipt.progress, [...exclusions, clue, reader.access, apiKey]);
      assert(typeof result.recall_id === "string" && result.recall_id.startsWith("rec_") && uuid.test(result.recall_id.slice(4)), "successful Recall omitted a valid Recall ID");
      const finalIDs = result.results.map((row) => row.evidence_id);
      assert(!Object.hasOwn(result, "suggested_actions"));
      checkStorage();
      return { revokedCorrelationID, retractedCorrelationID: receipt.correlationID, finalIDs };
    } finally { await reader.cleanup(); }
  } finally { await authority.restore(); }
}
