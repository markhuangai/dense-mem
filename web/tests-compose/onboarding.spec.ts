import { spawnSync } from "node:child_process";
import { createHash, randomBytes, randomUUID, X509Certificate } from "node:crypto";
import { readFileSync, unlinkSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { expect, test, type APIRequestContext, type Page } from "@playwright/test";
import { expectPageContained } from "../tests-support/portal";

const base = required("DENSE_MEM_USER_URL");
const control = required("DENSE_MEM_CONTROL_URL") + "/control/api";
const provider = required("DENSE_MEM_E2E_PROVIDER_URL");
const entra = required("DENSE_MEM_ENTRA_MOCK_URL");
const work = required("DENSE_MEM_E2E_ONBOARDING_PRIVATE");
const controlToken = required("DENSE_MEM_CONTROL_TOKEN");
const managedHeaders = { Authorization: "Bearer " + controlToken };
const resource = base + "/mcp";
const named = resource + "/c/dense-mem-setup";
const cert = new X509Certificate(readFileSync(required("NODE_EXTRA_CA_CERTS")));
const spki = createHash("sha256").update(cert.publicKey.export({ type: "spki", format: "der" })).digest("base64");

test.use({ launchOptions: { args: [`--ignore-certificate-errors-spki-list=${spki}`] } });

test("desktop first boot repairs its provider and executes eight actual copies", async ({ page, context, request, browser }) => {
  const privateDiagnostics = await import("/workspace/tests/uat/onboarding-diagnostics.mjs");
  const secrets = [controlToken, "dense-mem-synchronous-write-e2e-key", "entra-claims-fixture-secret",
    process.env.DENSE_MEM_E2E_TELEMETRY_TOKEN, process.env.DENSE_MEM_E2E_POSTGRES_PASSWORD, process.env.DENSE_MEM_E2E_OAUTH_FIXTURE_TOKEN];
  const publicEvidence: string[] = [];
  const started = new Date().toISOString();
  await context.grantPermissions(["clipboard-read", "clipboard-write"]);
  try {
    const before = await readiness(request);
    await test.step("first_boot_no_teams_or_provider_dispatch", async () => {
      const hitBefore = await counts(request);
      const teams = await getData(request, "/teams", managedHeaders);
      expect(teams).toHaveLength(0);
      await signIntoControl(page);
      const guide = page.getByRole("region", { name: "Guided setup" });
      await expect(guide.locator("[data-step=team]")).toHaveAttribute("data-state", "missing");
      await expect(guide.locator("[data-step=employee_sso]")).toHaveAttribute("data-state", "missing");
      await expect(guide).not.toContainText("http://server");
      for (const body of ["null", "{\"model\":\"invalid\"}", "{}", "[]", "{}{}"]) {
        const headers = { "Content-Type": "application/json", ...(body === "{}" ? {} : managedHeaders) };
        const response = await request.post(control + "/onboarding/provider-test", { headers, data: body });
        expect(response.status()).toBe(body === "{}" ? 401 : 422);
        publicEvidence.push(await response.text());
      }
      // Cookie admission must still require its existing CSRF protection.
      const controlCookies = await context.cookies();
      secrets.push(...controlCookies.map(({ value }) => value));
      if (controlCookies.some(({ name }) => name === "dense_mem_control_session")) {
        expect((await context.request.post(control + "/onboarding/provider-test", { data: {} })).status()).toBe(401);
      } else {
        throw new Error("Control browser session was not established");
      }
      expect(await counts(request)).toEqual(hitBefore);
    });
    await test.step("provider_failure_repair_retest_and_log_only_diagnosis", async () => {
      const guide = page.getByRole("region", { name: "Guided setup" });
      await guide.getByText("Check provider compatibility", { exact: true }).click();
      const result = guide.getByTestId("onboarding-provider-result");
      const failed = page.waitForResponse((response) => response.url() === control + "/onboarding/provider-test" && response.request().method() === "POST");
      await guide.getByRole("button", { name: "Test providers", exact: true }).click();
      const failedBody = await failed;
      expect(failedBody.status()).toBe(200);
      publicEvidence.push(await failedBody.text());
      await expect(result.locator("[data-step=structured_chat_and_security]")).toHaveAttribute("data-state", "failed");
      await expect(result.getByText(/3 provider attempts/)).toBeVisible();
      await expect(result.locator("[data-step=embedding]")).toHaveAttribute("data-state", "untested");
      expect(await readiness(request)).toEqual(before);
      const observed = await counts(request);
      expect((await request.post(provider + "/onboarding-fixture", { data: { mode: "compatible" } })).status()).toBe(200);
      expect(await readiness(request)).toEqual(before);
      expect(await counts(request)).toEqual(observed);
      const next = page.waitForResponse((response) => response.url() === control + "/onboarding/provider-test" && response.request().method() === "POST");
      await guide.getByRole("button", { name: "Retest providers", exact: true }).click();
      const response = await next;
      expect(response.status()).toBe(200);
      publicEvidence.push(await response.text());
      await expect(result.locator("[data-state=verified]")).toHaveCount(3);
      expect(await readiness(request)).toEqual(before);
      expect(await getData(request, "/teams", managedHeaders)).toHaveLength(0);
      const proof = privateDiagnostics.diagnoseOnboardingWindow(privateDiagnostics.captureOnboardingWindow(started), secrets);
      expect(proof.failed).toBe("missing_security_results_after_three_complete_responses");
      expect(proof.repaired).toBe("complete_security_and_assessment_with_valid_vector");
    });
    const team = await createTeam(request, "Onboarding desktop");
    const other = await createTeam(request, "Onboarding isolation");
    const empty = await getData(request, "/onboarding?team_id=" + team.id, managedHeaders);
    expect(empty.selection).toBe("active");
    expect(step(empty.steps,"credential").reason).toBe("no_active_key");
    const teamKey = await makeManager(request, team.id);
    const otherKey = await makeManager(request, other.id);
    secrets.push(teamKey, otherKey);
    const teamHeaders = { Authorization: "Bearer " + teamKey };
    let memberKey = "";
    await test.step("existing_scope_administration_and_denial", async () => {
      const active = await getData(request, "/onboarding?team_id=" + team.id, managedHeaders);
      expect(step(active.steps,"credential").reason).toBe("active_key_present");
      const created = await request.post(base + "/ui/api/team/credentials", { headers: teamHeaders,
        data: { name: "Onboarding ordinary member", role: "member", scopes: ["read"], rate_limit: 120 } });
      expect(created.status()).toBe(201);
      memberKey = (await created.json()).data.api_key;
      secrets.push(memberKey);
      const denied = await request.get(base + "/ui/api/sso/credentials", { headers: teamHeaders });
      expect(denied.status()).toBe(403);
      publicEvidence.push(await denied.text());
      const memberHeaders = { Authorization: "Bearer " + memberKey };
      expect((await request.get(base + "/ui/api/team/credentials", { headers: memberHeaders })).status()).toBe(403);
      expect((await request.get(base + "/ui/api/onboarding?team_id=" + other.id, { headers:teamHeaders })).status()).toBe(422);
      const viewResponse = await request.get(base + "/ui/api/onboarding", { headers: memberHeaders });
      expect(viewResponse.status()).toBe(200);
      const view = (await viewResponse.json()).data;
      expect(view.can_manage_team).toBe(false);
      expect(view.can_manage_personal).toBe(false);
      expect(view.memory_access.private.write).toBe(true);
      expect(view.memory_access.team_shared.write).toBe(false);
      publicEvidence.push(JSON.stringify(view));
      for (const id of [team.id, other.id]) expect(JSON.stringify(view).includes(id)).toBe(false);
      const impostor = await request.post(base + "/ui/api/onboarding", { headers: memberHeaders, data: { create: true } });
      expect([404,405]).toContain(impostor.status());
    });

    await test.step("malformed_resource_mismatch_and_canonical_ingress", async () => {
      await setBase(request, "http://example.test/lab", 422);
      await setBase(request, new URL(base).origin);
      const mismatch = await request.get(base + "/ui/api/onboarding", { headers: teamHeaders });
      expect(mismatch.status()).toBe(200);
      const data = (await mismatch.json()).data;
      expect(step(data.steps,"ingress").reason).toBe("portal_prefix_mismatch");
      expect(Boolean(data.connection.resource || data.connection.allow_oauth || data.connection.allow_browser_key_fallback)).toBe(false);
      publicEvidence.push(JSON.stringify(data));
      await setBase(request, base);
      expect(await readiness(request)).toEqual(before);
    });

    const employee = await browser.newContext();
    try {
      await test.step("employee_sign_in_and_personal_credential", async () => {
        const configured = await request.post(control + "/sso/providers", { headers: managedHeaders,
          data: { name: "Onboarding employee", kind: "azure_ad", issuer_url: entra, tenant_id: "entra-tenant-1",
            identity_claim: "oid", client_id: "dense-mem-onboarding", client_secret_env: "DENSE_MEM_E2E_ENTRA_CLIENT_SECRET",
            scopes: ["openid","profile","email"], group_claims: ["groups"], enabled: true } });
        expect(configured.status()).toBe(201);
        const id = (await configured.json()).data.id;
        const mapped = await request.post(control + "/sso/providers/" + id + "/mappings", { headers: managedHeaders,
          data: { group_id: "11111111-2222-4333-8444-555555555555", team_id: team.id, role: "member", scopes: ["read"], enabled: true } });
        expect(mapped.status()).toBe(201);
        await employee.addCookies([{ name: "entra_fixture_account", value: "mapped", url: entra, secure: true, sameSite: "Lax" }]);
        const employeePage = await employee.newPage();
        await employeePage.goto(base + "/ui/");
        const callback = employeePage.waitForResponse((response) => response.url().startsWith(base + "/ui/api/sso/callback?"));
        await employeePage.getByRole("button", { name: "Onboarding employee", exact: true }).click();
        const verified = await callback;
        expect(verified.status()).toBe(302);
        for (const param of ["state","code"]) secrets.push(new URL(verified.url()).searchParams.get(param) ?? "");
        const scopedCookies = await employee.cookies(base + "/ui/");
        secrets.push(...scopedCookies.map(({ value }) => value));
        const csrf = scopedCookies.find(({ name }) => name.startsWith("dense_mem_sso_csrf"))?.value;
        expect(Boolean(csrf)).toBe(true);
        const sso = await employee.request.get(base + "/ui/api/onboarding");
        expect(sso.status()).toBe(200);
        const result = (await sso.json()).data;
        expect(result.can_manage_personal).toBe(true);
        expect(result.can_manage_team).toBe(false);
        expect(step(result.steps,"employee_sso").reason).toBe("signed_in");
        publicEvidence.push(JSON.stringify(result));
        const csrfHeaders = { "X-Dense-Mem-CSRF": csrf ?? "" };
        const ungranted = await employee.request.post(base + "/ui/api/sso/credentials", {
          headers: csrfHeaders, data: { name: "Invalid grant", scopes:["read","write"],rate_limit:120 },
        });
        expect(ungranted.status()).toBe(403);
        const personal = await employee.request.post(base + "/ui/api/sso/credentials", {
          headers: csrfHeaders, data: { name: "Onboarding personal", scopes:["read"],rate_limit:120 },
        });
        expect(personal.status()).toBe(201);
        const own = (await personal.json()).data.api_key;
        expect(Boolean(own)).toBe(true);
        secrets.push(own);
      });
    } finally { await employee.close(); }

    const authorizer = await browser.newContext();
    const grants = new Map<string, Awaited<ReturnType<typeof authorizeKey>>>();
    const adkGrants: Array<Awaited<ReturnType<typeof authorizeKey>>> = [];
    const adkEvidence = new Set<string>();
    try {
      await test.step("oauth_browser_consent_exact_resource_and_denial", async () => {
        const consentPage = await authorizer.newPage();
        for (const target of [resource,named]) grants.set(target,await authorizeKey(consentPage,teamKey,target,secrets));
        const bearer = grants.get(resource)?.access_token ?? "";
        const denied = await mcp(request,named,bearer,"tools/list",{});
        expect(denied.status()).toBe(401);
        publicEvidence.push(await denied.text());
        const cannotPortal = await request.get(base+"/ui/api/onboarding",{ headers:{ Authorization:"Bearer "+bearer } });
        expect(cannotPortal.status()).toBe(401);
        publicEvidence.push(await cannotPortal.text());
      });
      await signInWithKey(page,teamKey);
      await openConnect(page);
      for (const client of ["node","python","adk","langchain"]) {
        for (const auth of ["key","oauth"]) {
          const selection = auth === "key" ? "default" : "named";
          await test.step("unmodified_copy_" + client + "_" + auth, async () => {
            const url = selection === "default" ? resource : named;
            if (client !== "adk") {
              const copy = await takeCopy(page, client, auth, selection);
              privateDiagnostics.assertPublicOnboarding(copy, secrets);
              expect(copy.includes(url)).toBe(true);
              const token = auth === "key" ? teamKey : grants.get(url)?.access_token ?? "";
              runCopy(client, auth, copy, token, privateDiagnostics.assertPublicOnboarding, secrets);
              return;
            }

            // ADK can correctly return a terminal no_memory. Give each
            // copied variant a fresh ordinary private owner so old Node,
            // Python, or ADK evidence cannot make a failed write pass.
            const ownerResponse = await request.post(base + "/ui/api/team/credentials", {
              headers: teamHeaders, data: { name: "Onboarding ADK " + auth, role: "member", scopes: ["read"], rate_limit: 120 },
            });
            expect(ownerResponse.status()).toBe(201);
            const ownerKey: string = (await ownerResponse.json()).data.api_key;
            expect(Boolean(ownerKey)).toBe(true);
            secrets.push(ownerKey);
            let token = ownerKey;
            if (auth === "oauth") {
              const consentPage = await authorizer.newPage();
              try {
                const grant = await authorizeKey(consentPage, ownerKey, url, secrets);
                adkGrants.push(grant);
                token = grant.access_token;
              } finally { await consentPage.close(); }
            }

            const isolatedBrowser = await browser.newContext();
            try {
              await isolatedBrowser.grantPermissions(["clipboard-read", "clipboard-write"]);
              const isolatedPage = await isolatedBrowser.newPage();
              await signInWithKey(isolatedPage, ownerKey);
              secrets.push(...(await isolatedBrowser.cookies(base + "/ui/")).map(({ value }) => value));
              await openConnect(isolatedPage);
              const copy = await takeCopy(isolatedPage, client, auth, selection);
              privateDiagnostics.assertPublicOnboarding(copy, secrets);
              expect(copy.includes(url)).toBe(true);

              const before = await onboardingPrivateEvidence(request, url, token);
              expect(before.evidence).toEqual([]);
              expect(before.next_cursor).toBeUndefined();
              const sessionID = runCopy(client, auth, copy, token, privateDiagnostics.assertPublicOnboarding, secrets);
              const id = await verifyADKPrivateEvidence(request, url, token, sessionID);
              // With OAuth, independently confirm this is the owner's
              // private evidence, not an unrelated authorized connection.
              if (auth === "oauth") {
                const viaKey = await onboardingPrivateEvidence(request, resource, ownerKey);
                expect(viaKey.evidence.map((row) => row.evidence_id)).toEqual([id]);
              }
              expect(adkEvidence.has(id)).toBe(false);
              adkEvidence.add(id);
            } finally { await isolatedBrowser.close(); }
          });
        }
      }
      expect(adkEvidence.size).toBe(2);
      await test.step("private_profile_team_boundaries_and_readiness", async () => {
        const listed = await mcp(request,resource,teamKey,"tools/call",{ name:"list_evidence",arguments:{space:"private",page_size:1} });
        expect(listed.status()).toBe(200);
        const id = (await listed.json()).result?.structuredContent?.evidence?.[0]?.evidence_id;
        expect(Boolean(id)).toBe(true);
        for (const key of [memberKey,otherKey]) {
          const denied = await mcp(request,resource,key,"tools/call",{name:"trace_memory",arguments:{ evidence_id:id }});
          expect(denied.status()).toBe(200);
          const result = (await denied.json()).result;
          expect(result.isError).toBe(true);
          expect(result.structuredContent.reason_code).toBe("reference_not_found");
          publicEvidence.push(JSON.stringify(result));
        }
        expect(await readiness(request)).toEqual(before);
      });
      await test.step("terminal_no_memory_and_same_request_replay", async () => {
        const args = { idempotency_key:randomUUID(),framework:"generic",app_name:"onboarding",
          user_id:"example-user",session_id:randomUUID(),events:[{event_id:"hello",text:"Hello.",occurred_at:"2026-10-10T10:00:00Z"}] };
        const run = () => mcp(request,resource,teamKey,"tools/call",{name:"ingest_session",arguments:args});
        const original = await run();
        expect(original.status()).toBe(200);
        const receipt = (await original.json()).result?.structuredContent;
        expect(receipt.processing_state).toBe("completed");
        expect(receipt.memory_outcome).toBe("no_memory");
        const replay = await run();
        expect(replay.status()).toBe(200);
        expect((await replay.json()).result?.structuredContent).toEqual(receipt);
      });
    } finally {
      await authorizer.close();
      for (const grant of [...grants.values(), ...adkGrants]) {
        const revoke = await request.post(base+"/oauth/revoke",{
          form:{ token:grant.refresh_token,token_type_hint:"refresh_token",client_id:grant.client_id },
        });
        expect(revoke.status()).toBe(200);
      }
    }
  } finally {
    privateDiagnostics.assertPublicOnboarding(publicEvidence.join("\n"),secrets);
    privateDiagnostics.assertNoCredentials(privateDiagnostics.captureOnboardingWindow(started),secrets);
  }
});

test("mobile setup keeps real prefix and denial UI contained", async ({ page, context, request }) => {
  const diagnostics = await import("/workspace/tests/uat/onboarding-diagnostics.mjs");
  const before = await readiness(request);
  const since = new Date().toISOString();
  const secrets = [controlToken, "dense-mem-synchronous-write-e2e-key", process.env.DENSE_MEM_E2E_POSTGRES_PASSWORD];
  await context.grantPermissions(["clipboard-read", "clipboard-write"]);
  try {
    await test.step("pixel_7_mounted_connection_and_copy", async () => {
      const team = await createTeam(request, "Onboarding mobile");
      const key = await makeManager(request, team.id); secrets.push(key);
      await signInWithKey(page, key);
      const dialog = await openConnect(page);
      await expect(dialog.getByLabel("MCP URL", { exact: true })).toHaveText(resource);
      await expectPageContained(page);
      const code = await takeCopy(page, "node", "key", "default");
      diagnostics.assertPublicOnboarding(code,secrets);
      expect(code.includes(resource)).toBe(true);
      await page.keyboard.press("Escape");
      await expect(dialog).not.toBeVisible();
      expect(await readiness(request)).toEqual(before);
    });
  } finally {
    diagnostics.assertNoCredentials(diagnostics.captureOnboardingWindow(since),secrets);
  }
});

async function signIntoControl(page: Page) {
  await page.goto(control.replace(/\/control\/api$/, ""));
  await page.getByLabel("Control token").fill(controlToken);
  await page.getByRole("button", { name: "Unlock" }).click();
  await expect(page.getByRole("region", { name: "Guided setup" })).toBeVisible();
}
async function signInWithKey(page: Page, key: string) {
  await page.goto(base + "/ui/");
  await page.getByLabel("API key", { exact: true }).fill(key);
  await page.getByRole("button", { name: "Sign in", exact: true }).click();
  await expect(page.getByLabel("Current workspace")).toBeVisible();
}
async function openConnect(page: Page) {
  await page.getByRole("button", { name: "Connect", exact: true }).click();
  const dialog = page.getByRole("dialog", { name: "Connect to Dense-Mem" });
  await expect(dialog.getByLabel("Integration client")).toBeVisible();
  return dialog;
}
async function takeCopy(page: Page, client: string, authorization: string, connection: string) {
  const dialog = page.getByRole("dialog", { name: "Connect to Dense-Mem" });
  await dialog.getByLabel("Integration client").selectOption(client);
  await dialog.getByLabel("Integration authorization").selectOption(authorization);
  await dialog.getByLabel("Integration resource").selectOption(connection);
  await dialog.getByRole("button", { name: "Copy client example" }).click();
  await expect(dialog.getByText("Client example copied.")).toBeVisible();
  const copied = await page.evaluate(() => navigator.clipboard.readText());
  expect(Boolean(copied) && copied === await dialog.getByTestId("onboarding-copy-text").textContent()).toBe(true);
  return copied;
}

function step(steps: Array<{ id: string; reason: string }>, id: string) {
  const ui = steps.find((value) => value.id === id);
  if (!ui) throw new Error("setup step missing");
  return ui;
}
async function readiness(request: APIRequestContext) {
  const response = await request.get(new URL("/ready",base).href);
  expect(response.status()).toBe(200);
  const body = await response.json();
  expect(body.status).toBe("ready");
  return body;
}
async function counts(request: APIRequestContext) {
  const response = await request.get(provider + "/health");
  expect(response.status()).toBe(200);
  const body = await response.json();
  return [body.assessment_calls, body.embedding_calls];
}
async function getData(request: APIRequestContext, path: string, headers: Record<string, string>) {
  const response = await request.get(control + path, { headers });
  expect(response.status()).toBe(200);
  return (await response.json()).data;
}
async function createTeam(request: APIRequestContext, name: string) {
  const response = await request.post(control + "/teams", { headers: managedHeaders, data: { name } });
  expect(response.status()).toBe(201);
  return (await response.json()).data;
}
async function makeManager(request: APIRequestContext, id: string): Promise<string> {
  const response = await request.post(control + "/teams/" + id + "/credentials", {
    headers: managedHeaders, data: { name: "Onboarding manager", role: "manager", scopes: ["read","write"], rate_limit: 300 },
  });
  expect(response.status()).toBe(201);
  const key = (await response.json()).data.api_key;
  expect(Boolean(key)).toBe(true);
  return key;
}

async function setBase(request: APIRequestContext, baseURL: string, expected = 200) {
  const response = await request.patch(control + "/config/sso", {
    headers: managedHeaders, data: { items: [
      { key:"PUBLIC_BASE_URL",value:baseURL }, { key:"SSO_COOKIE_SECURE",value:"false" },
    ] },
  });
  expect(response.status()).toBe(expected);
}
async function authorizeKey(page: Page, key: string, target: string, secrets: Array<string | undefined>) {
  const redirect = "http://127.0.0.1:47631/callback";
  const registered = await page.request.post(base+"/oauth/register",{
    data:{ client_name:"Onboarding client",redirect_uris:[redirect],token_endpoint_auth_method:"none" },
  });
  expect(registered.status()).toBe(201);
  const client = (await registered.json()).client_id;
  const verifier = randomBytes(32).toString("base64url");
  const state = randomBytes(16).toString("base64url");
  secrets.push(verifier,state);
  const query = new URLSearchParams({ response_type:"code",client_id:client,redirect_uri:redirect,resource:target,
    code_challenge:createHash("sha256").update(verifier).digest("base64url"), code_challenge_method:"S256",state });
  await page.goto(base+"/oauth/authorize?"+query);
  const consentID = new URL(page.url()).searchParams.get("request") ?? "";
  const load = await page.request.get(base+"/oauth/requests/"+consentID);
  expect(load.status()).toBe(200);
  secrets.push(consentID,(await load.json()).data.csrf_token,...(await page.context().cookies(base+"/oauth/requests/"+consentID)).map(({value})=>value));
  await page.getByLabel("Team key", { exact:true }).fill(key);
  await page.getByRole("button",{name:"Verify key",exact:true}).click();
  await expect(page.getByLabel("Access preview")).toBeVisible();
  await page.route(redirect+"**",route=>route.fulfill({status:200,body:"Connected."}),{times:1});
  const callback = page.waitForRequest((request) => request.url().startsWith(redirect+"?"));
  await page.getByRole("button",{name:"Connect",exact:true}).click();
  const params = new URL((await callback).url()).searchParams;
  expect(params.get("state") === state).toBe(true);
  expect(params.has("error")).toBe(false);
  const code = params.get("code") ?? "";
  secrets.push(code);
  const issued = await page.request.post(base+"/oauth/token",{ form:{grant_type:"authorization_code",code,
    client_id:client,redirect_uri:redirect,code_verifier:verifier,resource:target} });
  expect(issued.status()).toBe(200);
  const { access_token,refresh_token } = await issued.json();
  expect(/^dmoa_/.test(access_token) && /^dmor_/.test(refresh_token)).toBe(true);
  secrets.push(access_token,refresh_token);
  return { access_token,refresh_token,client_id:client };
}
function mcp(request: APIRequestContext, endpoint: string, credential: string,method: string,params: Record<string,unknown>) {
  return request.post(endpoint,{headers:{Authorization:"Bearer "+credential,Accept:"application/json"},data:{jsonrpc:"2.0",id:1,method,params}});
}
async function onboardingTool<T>(request: APIRequestContext, endpoint: string, token: string, name: string, args: Record<string, unknown>): Promise<T> {
  const response = await mcp(request, endpoint, token, "tools/call", { name, arguments: args });
  expect(response.status()).toBe(200);
  const { result } = await response.json();
  expect(Boolean(result && !result.isError && result.structuredContent)).toBe(true);
  return result.structuredContent as T;
}

async function onboardingPrivateEvidence(request: APIRequestContext, endpoint: string, token: string) {
  const data = await onboardingTool<{ space: string; evidence: Array<{ evidence_id: string; preview: string }>; next_cursor?: string }>(
    request, endpoint, token, "list_evidence", { space: "private", page_size: 2 },
  );
  expect(data.space).toBe("private");
  return data;
}

async function verifyADKPrivateEvidence(request: APIRequestContext, endpoint: string, token: string, sessionID: string) {
  const text = "Ari uses Go.";
  const inventory = await onboardingPrivateEvidence(request, endpoint, token);
  expect(inventory.evidence).toHaveLength(1);
  expect(inventory.next_cursor).toBeUndefined();
  const [item] = inventory.evidence;
  expect(item.preview).toBe(text);
  expect(Boolean(item.evidence_id)).toBe(true);

  const recall = await onboardingTool<{ results: Array<{ evidence_id: string; context: string }> }>(
    request, endpoint, token, "recall_memory", { query: text, limit: 5 },
  );
  expect(recall.results.some((row) => row.evidence_id === item.evidence_id && row.context.includes(text))).toBe(true);
  const trace = await onboardingTool<{
    evidence: { evidence_id: string; content: string };
    occurrences: Array<{ content: string; session?: { framework: string; session_id: string; event_id: string } }>;
  }>(request, endpoint, token, "trace_memory", { evidence_id: item.evidence_id, include_evidence_content: true });
  expect(trace.evidence.evidence_id).toBe(item.evidence_id);
  expect(trace.evidence.content).toBe(text);
  expect(trace.occurrences).toHaveLength(1);
  const [occurrence] = trace.occurrences;
  expect(occurrence.content).toBe(text);
  expect(occurrence.session?.framework).toBe("google-adk");
  expect(occurrence.session?.event_id).toBe("setup-user-event");
  expect(occurrence.session?.session_id).toBe(sessionID);
  return item.evidence_id;
}

function runCopy(client: string, auth: string, copy: string, token: string,
  scan: (value:string,secrets:Array<string|undefined>)=>void,secrets:Array<string|undefined>) {
  const dir = join(work,client);
  const file = join(dir,client === "node" ? "copied.mjs" : "copied.py");
  const exec = client === "node" ? process.execPath : join(dir,"bin","python");
  const env = { PATH:process.env.PATH,HOME:work,
    [auth === "key" ? "DENSEMEM_API_KEY" : "DENSEMEM_OAUTH_ACCESS_TOKEN"]:token,
    DENSEMEM_REMEMBER_KEY:randomUUID(),DENSEMEM_SESSION_KEY:randomUUID() };
  writeFileSync(file,copy,{flag:"wx",mode:0o600});
  try {
    const parse = client === "node" ? ["--check",file] : ["-c","import ast,sys; ast.parse(open(sys.argv[1], encoding='utf-8').read())",file];
    const checked = spawnSync(exec,parse,{env:{PATH:process.env.PATH,HOME:work},encoding:"utf8",timeout:15_000});
    scan(checked.stdout + checked.stderr,secrets);
    expect(checked.status).toBe(0);
    expect(readFileSync(file,"utf8") === copy).toBe(true);
    const ran = spawnSync(exec,[file],{env,encoding:"utf8",timeout:60_000});
    scan(ran.stdout + ran.stderr,secrets);
    expect(ran.status).toBe(0);
    expect(ran.stdout.includes("Recall and Trace verified")).toBe(true);
    if (client === "node" || client === "python") {
      expect(ran.stdout.includes("Remember verified") && ran.stdout.includes("Session verified: stored")).toBe(true);
    } else if (client === "adk") {
      expect(ran.stdout.includes("ADK session verified")).toBe(true);
    }
    expect(readFileSync(file,"utf8") === copy).toBe(true);
    return env.DENSEMEM_SESSION_KEY;
  } finally { unlinkSync(file); }
}

function required(name: string) {
  const value = process.env[name];
  if (!value) throw new Error("missing required onboarding fixture environment");
  return value;
}
