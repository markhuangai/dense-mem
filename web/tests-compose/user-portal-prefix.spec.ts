import { spawnSync } from "node:child_process";
import { createHash, randomBytes, X509Certificate } from "node:crypto";
import { readFileSync } from "node:fs";
import { createServer, request as proxyRequest } from "node:http";
import { expect, test } from "@playwright/test";

const upstream = requiredEnv("DENSE_MEM_USER_URL");
const control = requiredEnv("DENSE_MEM_CONTROL_URL");
const controlToken = requiredEnv("DENSE_MEM_CONTROL_TOKEN");
const teamID = requiredEnv("DENSE_MEM_E2E_TEAM_ID");
const apiKey = requiredEnv("DENSE_MEM_E2E_API_KEY");
const entra = requiredEnv("DENSE_MEM_ENTRA_MOCK_URL");
const suffix = createHash("sha256").update("/lab").digest("hex").slice(0, 12);
const names = { session: `dense_mem_ui_session_${suffix}`, csrf: `dense_mem_ui_csrf_${suffix}`, sso: `dense_mem_sso_session_${suffix}`, ssoCSRF: `dense_mem_sso_csrf_${suffix}` };
const certificate = new X509Certificate(readFileSync(requiredEnv("NODE_EXTRA_CA_CERTS")));
const spki = createHash("sha256").update(certificate.publicKey.export({ type: "spki", format: "der" })).digest("base64");
test.use({ launchOptions: { args: [`--ignore-certificate-errors-spki-list=${spki}`] }, trace: "off" });

test("shared portal mount preserves assets, sessions and actual OIDC-assisted OAuth through a stripping proxy", async ({ context, page, request }, testInfo) => {
  test.setTimeout(120_000);
  const proxy = createServer((incoming, outgoing) => {
    const external = new URL(incoming.url ?? "/", "http://proxy.invalid");
    if (!external.pathname.startsWith("/lab/") && !external.pathname.startsWith("/.well-known/")) {
      outgoing.writeHead(404).end();
      return;
    }
    const target = new URL(upstream);
    target.pathname = external.pathname.startsWith("/lab/") ? external.pathname.slice(4) : external.pathname;
    target.search = external.search;
    const forwarded = proxyRequest(target, { method: incoming.method, headers: { ...incoming.headers, host: target.host } }, (response) => {
      outgoing.writeHead(response.statusCode ?? 502, response.headers);
      response.pipe(outgoing);
    });
    forwarded.on("error", () => outgoing.writeHead(502).end());
    incoming.pipe(forwarded);
  });
  await new Promise<void>((resolve) => proxy.listen(0, "127.0.0.1", resolve));
  const address = proxy.address();
  if (!address || typeof address === "string") throw new Error("Prefix proxy address unavailable");
  const origin = `http://127.0.0.1:${address.port}`;
  const base = `${origin}/lab`;
  const secrets = [apiKey, controlToken];
  const config = async (publicBase: string) => {
    const response = await request.patch(`${control}/control/api/config/sso`, {
      headers: { Authorization: `Bearer ${controlToken}` },
      data: { items: [{ key: "PUBLIC_BASE_URL", value: publicBase }, { key: "SSO_COOKIE_SECURE", value: "false" }] },
    });
    expect(response.status()).toBe(200);
  };
  let providerID: string | undefined;
  try {
    await config(base);
    const providerResponse = await request.post(`${control}/control/api/sso/providers`, {
      headers: { Authorization: `Bearer ${controlToken}` },
      data: { name: `Prefix employee ${testInfo.project.name}`, kind: "azure_ad", issuer_url: entra, tenant_id: "entra-tenant-1", identity_claim: "oid", client_id: "dense-mem-prefix", client_secret_env: "DENSE_MEM_E2E_ENTRA_CLIENT_SECRET", scopes: ["openid", "profile", "email"], group_claims: ["groups"], groups_endpoint: "", groups_scopes: [], enabled: true },
    });
    expect(providerResponse.status()).toBe(201);
    const provider = (await providerResponse.json()).data;
    providerID = provider.id;
    const mappingResponse = await request.post(`${control}/control/api/sso/providers/${provider.id}/mappings`, {
      headers: { Authorization: `Bearer ${controlToken}` },
      data: { group_id: "11111111-2222-4333-8444-555555555555", group_name: "Prefix managers", team_id: teamID, role: "manager", scopes: ["read", "write"], enabled: true },
    });
    expect(mappingResponse.status()).toBe(201);

    const wrongPaths: string[] = [];
    const assetFailures: number[] = [];
    const assets = new Set<string>();
    page.on("request", (sent) => {
      const url = new URL(sent.url());
      if (url.origin === origin && !url.pathname.startsWith("/lab/") && !url.pathname.startsWith("/.well-known/")) wrongPaths.push(url.pathname);
    });
    page.on("response", (response) => {
      if (response.url().includes("/assets/") && response.status() !== 200) assetFailures.push(response.status());
      if (response.status() === 200 && response.url().startsWith(`${base}/ui/assets/`)) assets.add(new URL(response.url()).pathname);
    });
    await page.goto(`${base}/ui`);
    await expect(page.getByLabel("API key", { exact: true })).toBeVisible();
    await page.evaluate(() => sessionStorage.setItem("denseMem.userApiKey", "legacy-root-key-must-not-migrate"));
    await page.goto(`${base}/ui/`);
    await expect(page.getByLabel("API key", { exact: true })).toHaveValue("");
    await page.getByLabel("API key", { exact: true }).fill(apiKey);
    await page.getByRole("checkbox", { name: /7 days/ }).check();
    await page.getByRole("button", { name: "Sign in", exact: true }).click();
    await expect(page.getByLabel("Current workspace")).toBeVisible();
    await page.reload();
    await expect(page.getByLabel("Current workspace")).toBeVisible();
    if (await page.getByRole("button", { name: "Open navigation", exact: true }).isVisible()) await page.getByRole("button", { name: "Open navigation", exact: true }).click();
    await page.getByRole("link", { name: "Connected apps", exact: true }).click();
    await page.getByRole("button",{name:"Connect",exact:true}).click();
    await expect(page.getByRole("dialog").getByText(`${base}/mcp`,{exact:true})).toBeVisible();
    await page.keyboard.press("Escape");
    expect(new URL(page.url()).pathname).toMatch(/^\/lab\/ui\/?$/);
    await expect(page).toHaveURL(/section=connected-apps/);
    await expect(page.getByRole("heading", { name: "Connected apps", exact: true })).toBeVisible();
    await page.reload();
    await expect(page.getByRole("heading", { name: "Connected apps", exact: true })).toBeVisible();
    if (await page.getByRole("button", { name: "Open navigation", exact: true }).isVisible()) await page.getByRole("button", { name: "Open navigation", exact: true }).click();
    await page.getByRole("link", { name: "Search memory", exact: true }).click();
    const first = (await context.cookies(`${base}/ui`)).find(({ name }) => name === names.session);
    expect(first !== undefined).toBe(true);
    if (!first) throw new Error("Scoped remembered session absent");
    secrets.push(first.value);
    expect(first.path).toBe("/lab/ui");
    expect(first.httpOnly).toBe(true);
    expect(first.sameSite).toBe("Lax");
    expect(first.secure).toBe(false);
    expect(first.expires - Date.now() / 1000).toBeGreaterThan(6 * 86400);
    await context.addCookies([{ name: "dense_mem_ui_session", value: first.value, domain: "127.0.0.1", path: "/ui", httpOnly: true, sameSite: "Lax" }]);
    const second = await context.request.post(`${base}/ui/api/session`, { headers: { Authorization: `Bearer ${apiKey}` }, data: { remember: true } });
    expect(second.status()).toBe(200);
    const csrf = (await context.cookies(`${base}/ui`)).find(({ name }) => name === names.csrf);
    expect(csrf?.path).toBe("/lab/ui");
    expect(csrf?.httpOnly).toBe(false);
    expect(csrf?.secure).toBe(false);
    expect(csrf?.sameSite).toBe("Lax");
    secrets.push(...(await context.cookies()).map(({ value }) => value));
    const logout = await context.request.post(`${base}/ui/api/session/logout`, { headers: { "X-Dense-Mem-CSRF": csrf?.value ?? "" } });
    expect(logout.status()).toBe(200);
    for (const name of [names.session, names.csrf]) {
      const cleared = logout.headersArray().find((header) => header.name.toLowerCase() === "set-cookie" && header.value.startsWith(`${name}=`));
      expect(cleared?.value).toContain("Path=/lab/ui;");
      expect(cleared?.value).toContain("Max-Age=0");
    }
    expect((await context.cookies()).some(({ name }) => Object.values({ session: names.session, csrf: names.csrf }).includes(name))).toBe(false);
    expect((await context.request.get(`${base}/ui/api/session`)).status()).toBe(401);

    await context.addCookies([{ name: "entra_fixture_account", value: "mapped", url: entra, secure: true, sameSite: "Lax" }]);
    const login = async () => {
      const callback = page.waitForResponse((response) => response.url().startsWith(`${base}/ui/api/sso/callback?`));
      await page.goto(`${base}/ui/api/sso/start/${provider.id}`);
      expect((await callback).status()).toBe(302);
      await expect(page).toHaveURL(`${base}/ui`);
      await expect(page.getByLabel("Current workspace")).toBeVisible();
    };
    const redirectURI = "http://127.0.0.1:47631/callback";
    const registration = await request.post(`${base}/oauth/register`, { data: { client_name: "Prefix consent", redirect_uris: [redirectURI], token_endpoint_auth_method: "none" } });
    expect(registration.status()).toBe(201);
    const clientID = (await registration.json()).client_id;
    const verifier = randomBytes(32).toString("base64url");
    const query = new URLSearchParams({ response_type: "code", client_id: clientID, redirect_uri: redirectURI, code_challenge: createHash("sha256").update(verifier).digest("base64url"), code_challenge_method: "S256", state: "prefix-state", resource: `${base}/mcp` });
    // Exercise the first mapped callback from consent before any portal login.
    await page.goto(`${base}/oauth/authorize?${query}`);
    await expect(page).toHaveURL(/\/lab\/ui\/oauth\/authorize\?request=/);
    await page.reload();
    await page.getByRole("link", { name: `Sign in with ${provider.name}`, exact: true }).click();
    await expect(page.getByRole("heading", { name: "Choose a team" })).toBeVisible();
    const requestID = new URL(page.url()).searchParams.get("request");
    const binding = (await context.cookies(`${base}/oauth/requests/${requestID}`)).find(({ name }) => name === "dense_mem_oauth_browser");
    secrets.push(...(await context.cookies()).map(({ value }) => value));
    expect(binding?.path).toBe(`/lab/oauth/requests/${requestID}`);
    expect(binding?.httpOnly).toBe(true);
    expect(binding?.sameSite).toBe("Lax");
    expect(binding?.secure).toBe(false);
    expect((await context.cookies(`${base}/ui`)).some(({ name }) => name === "dense_mem_oauth_browser")).toBe(false);
    expect((await context.cookies(`${base}/oauth/requests/sibling`)).some(({ name }) => name === "dense_mem_oauth_browser")).toBe(false);
    const approval = page.waitForResponse((response) => response.url().endsWith(`/oauth/requests/${requestID}/approve`));
    await page.route(`${redirectURI}**`, (route) => route.fulfill({ status: 200, body: "connected" }));
    await page.getByRole("radio").first().check();
    await page.getByRole("button", { name: "Connect", exact: true }).click();
    expect((await approval).status()).toBe(200);
    await expect(page).toHaveURL(/callback\?code=/);
    const code = new URL(page.url()).searchParams.get("code") ?? "";
    secrets.push(code);
    const token = await request.post(`${base}/oauth/token`, { form: { grant_type: "authorization_code", code, client_id: clientID, redirect_uri: redirectURI, code_verifier: verifier, resource: `${base}/mcp` } });
    expect(token.status()).toBe(200);
    const issuedTokens = await token.json();
    secrets.push(issuedTokens.access_token, issuedTokens.refresh_token);

    const tools = await request.post(base + "/mcp", {
      headers: { Authorization: "Bearer " + issuedTokens.access_token, Accept: "application/json" },
      data: { jsonrpc: "2.0", id: 1, method: "tools/list", params: {} },
    });
    expect(tools.status()).toBe(200);
    expect((await tools.json()).result.tools.length).toBeGreaterThan(0);

    const remembered = await context.request.post(`${base}/ui/api/session`, { headers: { Authorization: `Bearer ${apiKey}` }, data: { remember: true } });
    expect(remembered.status()).toBe(200);
    await login();
    expect((await context.cookies()).some(({ name }) => name === names.session || name === names.csrf)).toBe(false);
    const firstSSO = (await context.cookies(base)).find(({ name }) => name === names.sso);
    expect(firstSSO !== undefined).toBe(true);
    if (!firstSSO) throw new Error("OIDC callback did not create scoped SSO cookie");
    secrets.push(firstSSO.value);
    await context.addCookies([{ name: "dense_mem_sso_session", value: firstSSO.value, domain: "127.0.0.1", path: "/", httpOnly: true, sameSite: "Lax" }]);
    await login();
    secrets.push(...(await context.cookies()).map(({ value }) => value));
    const initialSSOCSRF = (await context.cookies(base)).find(({ name }) => name === names.ssoCSRF);
    expect(initialSSOCSRF?.path).toBe("/lab");
    expect(initialSSOCSRF?.httpOnly).toBe(false);
    expect(initialSSOCSRF?.secure).toBe(false);
    expect(initialSSOCSRF?.sameSite).toBe("Lax");
    const currentSSO = (await context.cookies(base)).find(({ name }) => name === names.sso);
    expect(currentSSO?.path).toBe("/lab");
    expect(currentSSO?.httpOnly).toBe(true);
    expect(currentSSO?.sameSite).toBe("Lax");
    expect(currentSSO?.secure).toBe(false);
    expect(currentSSO?.value === firstSSO.value).toBe(false);
    expect((await context.cookies(`${origin}/sibling/ui`)).some(({ name }) => Object.values(names).includes(name))).toBe(false);
    expect((await context.cookies(`${base}/oauth/requests/example`)).some(({ name }) => name === names.session)).toBe(false);
    expect((await context.request.get(`${base}/control/api/session`)).status()).toBe(404);

    const switchedToKey = await context.request.post(`${base}/ui/api/session`, { headers: { Authorization: `Bearer ${apiKey}` }, data: { remember: true } });
    expect(switchedToKey.status()).toBe(200);
    expect((await context.cookies()).some(({ name }) => name === names.sso || name === names.ssoCSRF)).toBe(false);
    await login();
    expect((await context.cookies()).some(({ name }) => name === names.session || name === names.csrf)).toBe(false);

    await page.goto(`${base}/ui`);
    const ssoCSRF = (await context.cookies(base)).find(({ name }) => name === names.ssoCSRF);
    const ssoLogout = await context.request.post(`${base}/ui/api/sso/logout`, { headers: { "X-Dense-Mem-CSRF": ssoCSRF?.value ?? "" } });
    expect(ssoLogout.status()).toBe(200);
    for (const name of [names.sso, names.ssoCSRF]) {
      const cleared = ssoLogout.headersArray().find((header) => header.name.toLowerCase() === "set-cookie" && header.value.startsWith(`${name}=`));
      expect(cleared?.value).toContain("Path=/lab;");
      expect(cleared?.value).toContain("Max-Age=0");
    }
    expect((await context.cookies()).some(({ name }) => name === names.sso || name === names.ssoCSRF)).toBe(false);
    expect((await context.cookies()).some(({ name }) => name === "dense_mem_sso_session")).toBe(true);
    expect((await context.request.get(`${base}/ui/api/session`)).status()).toBe(401);
    await config(origin);
    expect((await request.get(`${base}/ui/api/sso/start/${provider.id}`, { maxRedirects: 0 })).status()).toBe(503);
    await config(`${origin}/other`);
    for (const redirect of [`/lab/ui/oauth/authorize?request=${requestID}`, `/lab/ui/oauth/authorize/?request=${requestID}`, `/other/ui/oauth/authorize?request=${requestID}`]) {
      expect((await request.get(`${base}/ui/api/sso/start/${provider.id}?redirect=${encodeURIComponent(redirect)}`, { maxRedirects: 0 })).status()).toBe(503);
    }
    const mismatchedStatus = await request.get(`${control}/control/api/oauth/status`, { headers: { Authorization: `Bearer ${controlToken}` } });
    expect(mismatchedStatus.status()).toBe(200);
    expect((await mismatchedStatus.json()).data).toMatchObject({ authority_mode: "builtin", public_base_url: `${origin}/other`, portal_base_mismatch: true });
    expect((await request.get(`${base}/ui/api/session`, { headers: { Authorization: `Bearer ${apiKey}` } })).status()).toBe(200);
    expect([...assets].some((asset) => asset.endsWith(".css"))).toBe(true);
    expect([...assets].filter((asset) => asset.endsWith(".js")).length).toBeGreaterThanOrEqual(3);
    expect(assetFailures).toEqual([]);
    expect(wrongPaths).toEqual([]);
    const logs = serverLogs();
    expect(logs.includes("user portal public base mismatch")).toBe(true);
    expect(logs.includes("USER_PORTAL_BASE_PATH, PUBLIC_BASE_URL")).toBe(true);
    for (const secret of secrets.filter(Boolean)) expect(logs.includes(secret)).toBe(false);
  } finally {
    try {
      if (providerID) {
        const deleted = await request.delete(`${control}/control/api/sso/providers/${providerID}`, { headers: { Authorization: `Bearer ${controlToken}` } });
        expect(deleted.ok()).toBe(true);
      }
    } finally {
      try { await config(""); }
      finally { await new Promise<void>((resolve, reject) => proxy.close((error) => error ? reject(error) : resolve())); }
    }
  }
});

function serverLogs() {
  const result = spawnSync("docker", ["compose", "-p", requiredEnv("DENSE_MEM_E2E_COMPOSE_PROJECT"), "-f", requiredEnv("DENSE_MEM_E2E_COMPOSE_FILE"), "logs", "--no-color", "--no-log-prefix", "server"], { encoding: "utf8", maxBuffer: 20 * 1024 * 1024 });
  if (result.status !== 0) throw new Error("Could not collect production server stdout");
  return result.stdout;
}
function requiredEnv(name: string) {
  const value = process.env[name]?.trim();
  if (!value) throw new Error(`${name} is required`);
  return value;
}
