import { createHash, randomBytes } from "node:crypto";
import { appendFileSync } from "node:fs";
import { expect, test, type APIRequestContext, type Browser, type BrowserContext, type Page } from "@playwright/test";

// Phase 3 of the mcp_oauth scenario: the real consent page for the built-in
// MCP OAuth authorization server. tests/uat/oauth_mcp_e2e.mjs has already
// switched the stack to built-in mode and handed off the team fixtures.
const userURL = requiredEnv("DENSE_MEM_USER_URL").replace(/\/$/, "");
const mcpPublicBaseURL = requiredEnv("DENSE_MEM_E2E_MCP_PUBLIC_BASE_URL").replace(/\/$/, "");
const rootResource = `${mcpPublicBaseURL}/mcp`;
const firstTeamID = requiredEnv("DENSE_MEM_E2E_TEAM_ID");
const firstTeamName = requiredEnv("DENSE_MEM_E2E_TEAM_NAME");
const firstTeamKey = requiredEnv("DENSE_MEM_E2E_API_KEY");
const secondTeamName = requiredEnv("DENSE_MEM_E2E_OAUTH_SECOND_TEAM_NAME");
const sessionToken = requiredEnv("DENSE_MEM_E2E_SSO_SESSION_TOKEN");
const csrfToken = requiredEnv("DENSE_MEM_E2E_SSO_CSRF_TOKEN");
// Private mktemp file read by the post-Playwright secret scan in oauth_mcp_e2e.mjs.
const secretFile = requiredEnv("DENSE_MEM_E2E_OAUTH_SECRET_FILE");
const redirectURI = "http://127.0.0.1:47631/callback";

type Authorization = { clientID: string; verifier: string; state: string; resource: string; requestID: string };
type Connection = { url: string; access: string; refresh: string };

test("team key consent selects the key’s team at the shared URL without portal cookies", async ({ browser, context, page, request }) => {
  test.setTimeout(60_000);
  const flow = await beginAuthorization(page, await registerClient(request), rootResource);
  await expect(page.getByRole("heading", { name: "Authorize with a team key" })).toBeVisible();
  await expect(page.getByText(flow.resource, { exact: true })).toBeVisible();
  const binding = (await context.cookies(`${userURL}/oauth/requests/${flow.requestID}`)).find((cookie) => cookie.name === "dense_mem_oauth_browser");
  expect(binding?.path).toBe(`/oauth/requests/${flow.requestID}`);
  expect(binding?.httpOnly).toBe(true);
  expect(binding?.sameSite).toBe("Lax");

  recordSecrets(firstTeamKey);
  await page.getByLabel("Team key", { exact: true }).fill(firstTeamKey);
  await page.getByRole("button", { name: "Verify key", exact: true }).click();
  await expect(page.getByLabel("Access preview")).toContainText(firstTeamName);
  await expect(page.getByRole("radio")).toHaveCount(0);
  const code = await connectAndCaptureCode(page, flow);
  await expectMCPConnection(request, flow, code, firstTeamName);
  // Every cookie in the context, whatever its path: portal cookies use Path=/ui.
  expect(portalCookieNames(await context.cookies())).toEqual([]);
  await expectCookieQueryCoversScopedPaths(browser);
});

test("concurrent authorizations in one browser keep independent bindings", async ({ context, request }) => {
  test.setTimeout(90_000);
  const firstPage = await context.newPage();
  const secondPage = await context.newPage();
  const clientID = await registerClient(request);
  const first = await beginAuthorization(firstPage, clientID, `${mcpPublicBaseURL}/mcp/c/pw-first-${randomBytes(4).toString("hex")}`);
  const second = await beginAuthorization(secondPage, clientID, `${mcpPublicBaseURL}/mcp/c/pw-second-${randomBytes(4).toString("hex")}`);
  const bindings = (await context.cookies()).filter((cookie) => cookie.name === "dense_mem_oauth_browser");
  expect(bindings.map((cookie) => cookie.path).sort()).toEqual([`/oauth/requests/${first.requestID}`, `/oauth/requests/${second.requestID}`].sort());

  // Completing the earlier authorization after a later one started must still succeed.
  recordSecrets(firstTeamKey);
  for (const [page, flow] of [[firstPage, first], [secondPage, second]] as const) {
    await page.getByLabel("Team key", { exact: true }).fill(firstTeamKey);
    await page.getByRole("button", { name: "Verify key", exact: true }).click();
    await expect(page.getByLabel("Access preview")).toContainText(firstTeamName);
    await expectMCPConnection(request, flow, await connectAndCaptureCode(page, flow), firstTeamName);
  }
});

test("one SSO user can approve two independent teams for the same client and URL", async ({ context, page, request }) => {
  test.setTimeout(90_000);
  await addSSOCookies(context);
  const reset = await context.request.post(`${userURL}/ui/api/sso/team`, { headers: { "X-Dense-Mem-CSRF": csrfToken }, data: { team_id: firstTeamID } });
  expect(reset.status()).toBe(200);

  const clientID = await registerClient(request);
  const approveTeam = async (teamName: string): Promise<Connection> => {
    const flow = await beginAuthorization(page, clientID, rootResource);
    await expect(page.getByRole("heading", { name: "Choose a team" })).toBeVisible();
    await expect(page.getByRole("radio")).toHaveCount(2);
    await page.getByRole("radio", { name: teamName }).check();
    return expectMCPConnection(request, flow, await connectAndCaptureCode(page, flow), teamName);
  };
  const first = await approveTeam(firstTeamName);
  const second = await approveTeam(secondTeamName);
  const firstEvidenceID = await privateEvidenceID(request, first);
  const secondEvidenceID = await privateEvidenceID(request, second);
  expect(firstEvidenceID).not.toBe(secondEvidenceID);
  await expectPrivateRead(request, first, firstEvidenceID, true);
  await expectPrivateRead(request, first, secondEvidenceID, false);
  await expectPrivateRead(request, second, secondEvidenceID, true);
  await expectPrivateRead(request, second, firstEvidenceID, false);

  const account = await context.newPage();
  await account.goto(`${userURL}/ui/?section=connected-apps`);
  await expect(account.getByLabel("Current workspace")).toHaveText(firstTeamName);
  const disconnect = account.getByRole("button", {name:`Revoke Dense-Mem Playwright for ${rootResource}`,exact:true}).first();
  await disconnect.click();
  await account.getByRole("alertdialog").getByRole("button",{name:"Cancel"}).click();
  await expectPrivateRead(request,first,firstEvidenceID,true);
  await disconnect.click();
  await account.getByRole("alertdialog").getByRole("button",{name:"Revoke access"}).click();
  await expect.poll(async () => (await mcpRequest(request,first,"tools/list",{})).status()).toBe(401);
  await account.close();
  const revoked = await request.post(`${userURL}/oauth/revoke`, {
    form: { token: first.refresh, token_type_hint: "refresh_token", client_id: clientID },
  });
  expect(revoked.status()).toBe(200);
  expect((await mcpRequest(request, first, "tools/list", {})).status()).toBe(401);
  await expectPrivateRead(request, second, secondEvidenceID, true);

  const session = await context.request.get(`${userURL}/ui/api/session`);
  expect(session.status()).toBe(200);
  expect((await session.json()).data?.team?.id).toBe(firstTeamID);
  const cookies = await context.cookies();
  const ssoSessions = cookies.filter((cookie) => cookie.name === "dense_mem_sso_session");
  // Counts and booleans only, so a failure never prints a cookie value.
  expect(ssoSessions.length).toBe(1);
  expect(ssoSessions[0].value === sessionToken).toBe(true);
  expect(portalCookieNames(cookies).filter((name) => name.startsWith("dense_mem_ui_"))).toEqual([]);
});

async function registerClient(request: APIRequestContext): Promise<string> {
  const registered = await request.post(`${userURL}/oauth/register`, {
    data: { client_name: "Dense-Mem Playwright", redirect_uris: [redirectURI], token_endpoint_auth_method: "none" },
  });
  expect(registered.status()).toBe(201);
  return (await registered.json()).client_id;
}

async function beginAuthorization(page: Page, clientID: string, resource: string): Promise<Authorization> {
  const verifier = randomBytes(32).toString("base64url");
  const state = randomBytes(16).toString("base64url");
  const query = new URLSearchParams({
    response_type: "code",
    client_id: clientID,
    redirect_uri: redirectURI,
    code_challenge: createHash("sha256").update(verifier).digest("base64url"),
    code_challenge_method: "S256",
    state,
    resource,
  });
  const diagnostics = watchPage(page);
  const consentLoaded = page.waitForResponse((response) => response.request().method() === "GET"
    && /^\/oauth\/requests\/[A-Za-z0-9_-]+$/.test(new URL(response.url()).pathname));
  await page.goto(`${userURL}/oauth/authorize?${query}`);
  await expect(page).toHaveURL(/\/ui\/oauth\/authorize\?request=[A-Za-z0-9_-]+$/);
  const consent = await consentLoaded;
  expect(consent.status()).toBe(200);
  const view = (await consent.json()).data;
  // Every loaded consent state offers Deny; a render failure leaves the page blank.
  try {
    await expect(page.getByRole("button", { name: "Deny", exact: true })).toBeVisible();
  } catch (error) {
    const body = (await page.locator("body").innerText().catch(() => "")).slice(0, 2000);
    throw new Error(`consent page did not render its loaded state\npage errors:\n${diagnostics.join("\n") || "(none)"}\nbody text:\n${body || "(empty)"}`, { cause: error });
  }
  const requestID = new URL(page.url()).searchParams.get("request") ?? "";
  expect(requestID, "consent request ID").not.toBe("");
  const binding = (await page.context().cookies(`${userURL}/oauth/requests/${requestID}`)).find((cookie) => cookie.name === "dense_mem_oauth_browser")?.value ?? "";
  expect(binding, "browser binding cookie").not.toBe("");
  recordSecrets(verifier, requestID, String(view?.csrf_token ?? ""), binding);
  return { clientID, verifier, state, resource, requestID };
}

const pageDiagnostics = new WeakMap<Page, string[]>();

// Records uncaught page errors and console errors so a failure explains
// itself in the job log. Resource-load messages are skipped because their
// URLs can carry request IDs.
function watchPage(page: Page): string[] {
  let events = pageDiagnostics.get(page);
  if (!events) {
    const recorded: string[] = [];
    page.on("pageerror", (error) => recorded.push(`pageerror: ${error.stack ?? error.message}`));
    page.on("console", (message) => {
      if (message.type() === "error" && !message.text().startsWith("Failed to load resource")) recorded.push(`console.error: ${message.text()}`);
    });
    pageDiagnostics.set(page, recorded);
    events = recorded;
  }
  return events;
}

// Appends secrets for the post-Playwright log and persistence scan.
function recordSecrets(...secrets: string[]) {
  for (const secret of secrets) {
    if (secret.length < 8 || /[\t\r\n]/.test(secret)) throw new Error("Playwright produced a malformed secret handoff value");
  }
  appendFileSync(secretFile, secrets.map((secret) => `playwright\t${secret}\n`).join(""), { mode: 0o600 });
}

async function connectAndCaptureCode(page: Page, flow: Authorization): Promise<string> {
  // The loopback client is not running; fulfil its callback inside the browser.
  await page.route((url) => url.href.startsWith(redirectURI), (route) => route.fulfill({ status: 200, contentType: "text/html", body: "<!doctype html><title>Callback</title>" }), { times: 1 });
  const callback = page.waitForRequest((sent) => sent.url().startsWith(`${redirectURI}?`));
  await page.getByRole("button", { name: "Connect", exact: true }).click();
  const response = new URL((await callback).url());
  expect(response.searchParams.get("state")).toBe(flow.state);
  expect(response.searchParams.get("iss")).toBe(mcpPublicBaseURL);
  expect(response.searchParams.has("error")).toBe(false);
  const code = response.searchParams.get("code") ?? "";
  expect(code.length >= 32).toBe(true);
  recordSecrets(code);
  return code;
}

async function expectMCPConnection(request: APIRequestContext, flow: Authorization, code: string, teamName: string): Promise<Connection> {
  const exchanged = await request.post(`${userURL}/oauth/token`, {
    form: { grant_type: "authorization_code", code, code_verifier: flow.verifier, client_id: flow.clientID, redirect_uri: redirectURI, resource: flow.resource },
  });
  expect(exchanged.status()).toBe(200);
  const tokens = await exchanged.json();
  expect(/^dmoa_/.test(String(tokens.access_token)) && /^dmor_/.test(String(tokens.refresh_token))).toBe(true);
  recordSecrets(String(tokens.access_token), String(tokens.refresh_token));
  const connection: Connection = { url: userURL + new URL(flow.resource).pathname, access: tokens.access_token, refresh: tokens.refresh_token };
  const initialized = await mcpRequest(request, connection, "initialize", {
    protocolVersion: "2025-11-25", capabilities: {}, clientInfo: { name: "Dense-Mem Playwright", version: "1" },
  });
  expect(initialized.status()).toBe(200);
  expect((await initialized.json()).result?.serverInfo?.title).toBe(teamName);
  const listed = await mcpRequest(request, connection, "tools/list", {});
  expect(listed.status()).toBe(200);
  const names = ((await listed.json()).result?.tools ?? []).map((tool: { name: string }) => tool.name);
  expect(names).toEqual(expect.arrayContaining(["remember", "trace_memory"]));
  return connection;
}

async function expectPrivateRead(request: APIRequestContext, connection: Connection, evidenceID: string, visible: boolean) {
  const traced = await mcpRequest(request, connection, "tools/call", {
    name: "trace_memory", arguments: { evidence_id: evidenceID, include_evidence_content: false },
  });
  expect(traced.status()).toBe(200);
  const { result } = await traced.json();
  if (visible) {
    expect(result?.structuredContent?.evidence?.evidence_id).toBe(evidenceID);
  } else {
    expect(result?.isError).toBe(true);
    expect(result?.structuredContent?.reason_code).toBe("reference_not_found");
  }
}

async function privateEvidenceID(request: APIRequestContext, connection: Connection): Promise<string> {
  const listed = await mcpRequest(request, connection, "tools/call", {
    name: "list_evidence", arguments: { space: "private", page_size: 1 },
  });
  expect(listed.status()).toBe(200);
  const inventory = (await listed.json()).result?.structuredContent;
  expect(inventory?.space).toBe("private");
  expect(inventory.evidence).toHaveLength(1);
  return inventory.evidence[0].evidence_id;
}

function mcpRequest(request: APIRequestContext, connection: Connection, method: string, params: Record<string, unknown>) {
  return request.post(connection.url, {
    headers: { Authorization: `Bearer ${connection.access}`, Accept: "application/json" },
    data: { jsonrpc: "2.0", id: 1, method, params },
  });
}

function portalCookieNames(cookies: { name: string }[]): string[] {
  return cookies.map((cookie) => cookie.name).filter((name) => /^dense_mem_(ui|sso)_/.test(name));
}

// Control for the cookie checks: a cookie below the origin root is missed by
// cookies(userURL) and found by cookies(). A url ending in /ui/ gives a
// deterministic Path=/ui/ without depending on single-label domain cookies.
async function expectCookieQueryCoversScopedPaths(browser: Browser) {
  const probe = await browser.newContext();
  try {
    await probe.addCookies([{ name: "dense_mem_ui_session", value: "planted-control", url: `${userURL}/ui/` }]);
    expect(portalCookieNames(await probe.cookies(userURL))).toEqual([]);
    expect(portalCookieNames(await probe.cookies())).toEqual(["dense_mem_ui_session"]);
  } finally {
    await probe.close();
  }
}

async function addSSOCookies(context: BrowserContext) {
  await context.addCookies([
    { name: "dense_mem_sso_session", value: sessionToken, url: userURL, httpOnly: true, sameSite: "Lax" },
    { name: "dense_mem_sso_csrf", value: csrfToken, url: userURL, sameSite: "Lax" },
  ]);
}

function requiredEnv(name: string): string {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is required`);
  return value;
}
