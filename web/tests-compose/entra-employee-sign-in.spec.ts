import { spawnSync } from "node:child_process";
import { createHash, X509Certificate } from "node:crypto";
import { readFileSync } from "node:fs";
import { expect, test } from "@playwright/test";
import { expectPageContained, navigate } from "../tests-support/portal";

const userURL = requiredEnv("DENSE_MEM_USER_URL").replace(/\/$/, "");
const controlURL = requiredEnv("DENSE_MEM_CONTROL_URL").replace(/\/$/, "");
const entraURL = requiredEnv("DENSE_MEM_ENTRA_MOCK_URL").replace(/\/$/, "");
const controlToken = requiredEnv("DENSE_MEM_CONTROL_TOKEN");
const teamID = requiredEnv("DENSE_MEM_E2E_TEAM_ID");
const teamName = requiredEnv("DENSE_MEM_E2E_TEAM_NAME");
const callbackURL = `${userURL}/ui/api/sso/callback`;
const sessionCookies = ["dense_mem_sso_session", "dense_mem_sso_csrf"];
const mappedGroup = "11111111-2222-4333-8444-555555555555";
const fixtureSecret = "entra-claims-fixture-secret";

const fixtureCert = new X509Certificate(readFileSync(requiredEnv("NODE_EXTRA_CA_CERTS")));
const fixtureSPKI = createHash("sha256").update(fixtureCert.publicKey.export({ type: "spki", format: "der" })).digest("base64");
test.use({
  launchOptions: { args: [`--ignore-certificate-errors-spki-list=${fixtureSPKI}`] },
  trace: "off",
});

test("Control Portal configures Entra claims-only login and employees see their access", async ({ browser, browserName, page, request }, testInfo) => {
  expect(browserName).toBe("chromium");
  expect(controlURL).not.toBe(userURL);
  const providerName = `Entra employee sign-in ${testInfo.project.name}`;
  const configResponse = await request.patch(`${controlURL}/control/api/config/sso`, {
    headers: { Authorization: `Bearer ${controlToken}` },
    data: { items: [{ key: "PUBLIC_BASE_URL", value: userURL }, { key: "SSO_COOKIE_SECURE", value: "false" }] },
  });
  expect(configResponse.status()).toBe(200);

  await page.goto(controlURL);
  await page.getByLabel("Control token").fill(controlToken);
  await page.getByRole("button", { name: "Unlock" }).click();
  await navigate(page, "Identity & access");
  await page.getByRole("button", { name: "New", exact: true }).click();
  await expect(page.getByLabel("User Portal callback URL")).toHaveValue(callbackURL);
  await expect(page.getByRole("link", { name: "User Portal", exact: true })).toHaveAttribute("href", `${userURL}/ui`);
  await expect(page.getByText("Token configuration", { exact: true })).toBeVisible();
  await expectPageContained(page);
  await page.getByLabel("Name", { exact: true }).fill(providerName);
  await page.getByLabel("Kind", { exact: true }).selectOption("azure_ad");
  await page.getByLabel("Issuer URL").fill(entraURL);
  await page.getByLabel("Tenant ID").fill("entra-tenant-1");
  await page.getByLabel("Client ID").fill("dense-mem-compose-entra-claims");
  await page.getByLabel("Client secret env").fill("DENSE_MEM_E2E_ENTRA_CLIENT_SECRET");
  const endpoint = page.getByLabel("Groups endpoint");
  const scopes = page.getByLabel("Groups scopes");
  const notice = page.getByLabel("Effective membership source");
  await scopes.fill("groups");
  await endpoint.fill(`${entraURL}/users/{subject}/groups`);
  await expect(notice).toContainText("Background group verification configured");
  await endpoint.fill(`${entraURL}/users/prefix{subject}/groups`);
  await expect(notice).toContainText("Interactive sign-in evidence");
  await endpoint.clear();
  await scopes.clear();
  const providerSaved = page.waitForResponse((response) =>
    new URL(response.url()).pathname === "/control/api/sso/providers" && response.request().method() === "POST");
  await page.getByRole("button", { name: "Save provider" }).click();
  const providerResponse = await providerSaved;
  expect(providerResponse.status()).toBe(201);
  const { data: provider } = await providerResponse.json();

  await page.getByRole("tab", { name: "Directory provisioning" }).click();
  const captures = page.getByLabel("Role capture");
  await expect(captures).toHaveCount(3);
  await page.getByRole("button", { name: "Add mapping", exact: true }).click();
  await captures.last().fill(" Member ");
  const create = page.getByRole("button", { name: "Create connector" });
  await create.click();
  await expect(page.getByRole("alert")).toContainText("Duplicate role capture");
  await captures.last().fill("Reader");
  const mappingRow = page.getByRole("group", { name: "Mapping 4", exact: true });
  await mappingRow.getByLabel("read", { exact: true }).uncheck();
  await create.click();
  await expect(page.getByRole("alert")).toContainText("at least one scope");
  await mappingRow.getByLabel("read", { exact: true }).check();
  await expect(mappingRow.getByLabel("feedback:read", { exact: true })).toHaveCount(0);
  await create.click();
  await expect(page.getByText(/Connector created disabled/)).toBeVisible();
  await page.getByRole("button", { name: "Dismiss directory credentials" }).first().click();
  await page.getByRole("tab", { name: "Providers", exact: true }).click();
  await page.getByRole("tab", { name: "Directory provisioning" }).click();
  await expect(page.getByText("disabled", { exact: true }).first()).toBeVisible();
  const savedReader = page.locator("fieldset").filter({ has: page.locator('input[value="Reader"]') }).last();
  await expect(savedReader.getByLabel("read", { exact: true })).toBeChecked();
  await expect(savedReader.getByLabel("write", { exact: true })).not.toBeChecked();
  await expect(savedReader.getByLabel("feedback:read", { exact: true })).toHaveCount(0);

  await page.getByRole("tab", { name: "Mappings", exact: true }).click();
  const mappings = page.getByRole("tabpanel", { name: "Mappings", exact: true });
  await mappings.getByLabel("Team", { exact: true }).selectOption(teamID);
  await mappings.getByLabel("Group ID", { exact: true }).fill(mappedGroup);
  await mappings.getByLabel("Role", { exact: true }).selectOption("manager");
  const mappingSaved = page.waitForResponse((response) =>
    new URL(response.url()).pathname === `/control/api/sso/providers/${provider.id}/mappings` && response.request().method() === "POST");
  await mappings.getByRole("button", { name: "Add", exact: true }).click();
  const mappingResponse = await mappingSaved;
  expect(mappingResponse.status()).toBe(201);
  const { data: mapping } = await mappingResponse.json();
  await expect(mappings.getByText(mappedGroup, { exact: true })).toBeVisible();

  const attempts = [
    { account: "mapped", reason: "", status: 302 },
    { account: "unmapped", reason: "mapping_missing", status: 403 },
    { account: "wrong-tenant", reason: "tenant_mismatch", status: 403 },
  ];
  const observed = [];
  const knownSecrets = [controlToken, fixtureSecret, "entra-mock-access-token"];
  for (const { account, reason, status } of attempts) {
    const employee = await browser.newContext();
    try {
      await employee.addCookies([{ name: "entra_fixture_account", value: account, url: entraURL, secure: true, sameSite: "Lax" }]);
      const employeePage = await employee.newPage();
      await employeePage.goto(`${userURL}/ui`);
      const authorization = employeePage.waitForRequest((req) => req.url().startsWith(`${entraURL}/authorize?`));
      const callback = employeePage.waitForResponse((response) => response.url().startsWith(`${callbackURL}?`));
      await employeePage.getByRole("button", { name: providerName, exact: true }).click();
      const authorizeURL = new URL((await authorization).url());
      expect(authorizeURL.searchParams.get("redirect_uri")).toBe(callbackURL);
      expect(authorizeURL.searchParams.get("code_challenge_method")).toBe("S256");
      const callbackResponse = await callback;
      expect(callbackResponse.status()).toBe(status);
      const correlation = (await callbackResponse.allHeaders())["x-correlation-id"];
      expect(correlation).toMatch(/^[0-9a-f-]{36}$/);
      const callbackParams = new URL(callbackResponse.url()).searchParams;
      for (const name of ["code", "state"]) {
        const value = callbackParams.get(name);
        if (!value) throw new Error(`Entra callback is missing ${name}`);
        knownSecrets.push(value);
      }
      observed.push({ correlation, reason });

      const sessionResponse = await employee.request.get(`${userURL}/ui/api/session`);
      const cookies = (await employee.cookies(userURL)).filter(({ name }) => sessionCookies.includes(name));
      if (!reason) {
        expect(sessionResponse.status()).toBe(200);
        const { data: session } = await sessionResponse.json();
        expect(session.team.id).toBe(teamID);
        expect(session.membership.role).toBe("manager");
        await expect(employeePage.getByLabel("Current workspace")).toHaveText(teamName);
        await expect(employeePage.getByText(/· Manager/)).toBeVisible();
        await expectPageContained(employeePage);
        expect(cookies.map(({ name }) => name).sort()).toEqual([...sessionCookies].sort());
        const headers = { Authorization: `Bearer ${controlToken}` };
        const teamsURL = `${controlURL}/control/api/teams`;
        const created = await request.post(teamsURL, { headers, data: { name: `Entra secondary ${Date.now()}` } });
        expect(created.status()).toBe(201);
        const { data: extra } = await created.json();
        try {
          const url = `${controlURL}/control/api/sso/providers/${provider.id}/mappings`;
          const data = { team_id: extra.id, group_id: mappedGroup, role: "member", scopes: ["read"], enabled: true };
          const added = await request.post(url, { headers, data });
          expect(added.status()).toBe(201);
          const { data: secondary } = await added.json();
          const checkTeams = async (count: number) => {
            const response = await employee.request.get(`${userURL}/ui/api/session`);
            expect(response.status()).toBe(200);
            const { data: fresh } = await response.json();
            expect(fresh.team.id).toBe(teamID);
            expect(fresh.teams.filter(({ team }: { team: { id: string } }) => team.id === extra.id)).toHaveLength(count);
          };
          await checkTeams(1);
          const disabled = await request.patch(`${url}/${secondary.id}`, { headers, data: { ...data, enabled: false } });
          expect(disabled.status()).toBe(200);
          await checkTeams(0);
        } finally {
          expect((await request.delete(`${teamsURL}/${extra.id}`, { headers })).status()).toBe(200);
        }
        knownSecrets.push(...cookies.map(({ value }) => value));
      } else {
        expect(sessionResponse.status()).toBe(401);
        expect(cookies.map(({ name }) => name)).toEqual([]);
        await expect(employeePage.locator("body")).toHaveText(reason === "mapping_missing"
          ? /Ask your administrator to check your identity-provider group assignment and Dense-Mem team mapping/
          : /^sso access denied$/);
      }
    } finally {
      await employee.close();
    }
  }

  if (testInfo.project.name === "chromium") {
    const updatedMapping = await request.patch(`${controlURL}/control/api/sso/providers/${provider.id}/mappings/${mapping.id}`, {
      headers: { Authorization: `Bearer ${controlToken}` },
      data: { team_id: teamID, group_id: mappedGroup, role: "member", scopes: ["read", "write"], enabled: true },
    });
    expect(updatedMapping.status()).toBe(200);
    const employee = await browser.newContext();
    try {
      await employee.addCookies([{ name: "entra_fixture_account", value: "mapped", url: entraURL, secure: true, sameSite: "Lax" }]);
      const employeePage = await employee.newPage();
      await employeePage.goto(`${userURL}/ui`);
      const callback = employeePage.waitForResponse((response) => response.url().startsWith(`${callbackURL}?`));
      await employeePage.getByRole("button", { name: providerName, exact: true }).click();
      const callbackResponse = await callback;
      expect(callbackResponse.status()).toBe(302);
      const callbackParams = new URL(callbackResponse.url()).searchParams;
      for (const name of ["code", "state"]) {
        const value = callbackParams.get(name);
        if (!value) throw new Error(`Entra member callback is missing ${name}`);
        knownSecrets.push(value);
      }
      const sessionResponse = await employee.request.get(`${userURL}/ui/api/session`);
      expect(sessionResponse.status()).toBe(200);
      const { data: session } = await sessionResponse.json();
      expect(session.team.id).toBe(teamID);
      expect(session.membership.role).toBe("member");
      expect(session.membership.grants).toEqual(expect.arrayContaining(["read", "write"]));
      const cookies = (await employee.cookies(userURL)).filter(({ name }) => sessionCookies.includes(name));
      expect(cookies.map(({ name }) => name).sort()).toEqual([...sessionCookies].sort());
      knownSecrets.push(...cookies.map(({ value }) => value));
      const credentialName = `Revocation disclosure ${Date.now()}`;
      await navigate(employeePage, "My credentials");
      await employeePage.getByRole("button", { name: "New API key" }).click();
      await employeePage.getByLabel("Credential name", { exact: true }).fill(credentialName);
      await expect(employeePage.getByRole("button", { name: "Create API key", exact: true })).toBeDisabled();
      await employeePage.getByLabel(/May this key read your private/).selectOption("no");
      const createdResponse = employeePage.waitForResponse((response) =>
        new URL(response.url()).pathname === "/ui/api/sso/credentials" && response.request().method() === "POST");
      await employeePage.getByRole("button", { name: "Create API key", exact: true }).click();
      const response = await createdResponse;
      expect(response.status()).toBe(201);
      const { data: created } = await response.json();
      knownSecrets.push(created.api_key);
      expect(created.credential.scopes).toEqual(["read"]);
      expect(created.credential.read_owner_notes).toBe(false);
      await employeePage.getByRole("button", { name: "Dismiss API key", exact: true }).click();
      const deletes: string[] = [];
      employeePage.on("request", (req) => {
        if (req.method() === "DELETE" && new URL(req.url()).pathname === `/ui/api/sso/credentials/${created.credential.id}`) deletes.push(req.method());
      });
      await employeePage.getByRole("button", { name: "Permanently delete", exact: true }).click();
      const dialog = employeePage.getByRole("alertdialog", { name: /^Permanently delete .+\?$/ });
      await expect(dialog).toContainText(`Permanently delete ${credentialName}?`);
      await expect(dialog).toContainText("Its own private notes will be permanently erased.");
      await expect(dialog.getByRole("button", { name: "Delete key and erase its notes", exact: true })).toBeVisible();
      await dialog.getByRole("button", { name: "Cancel", exact: true }).click();
      await expect(dialog).toBeHidden();
      const afterCancel = await employee.request.get(`${userURL}/ui/api/session`);
      expect(afterCancel.status()).toBe(200);
      const { data: activeSession } = await afterCancel.json();
      expect(activeSession.personal_credentials.some((credential: { id: string; name: string }) =>
        credential.id === created.credential.id && credential.name === credentialName)).toBe(true);
      expect(deletes).toEqual([]);
      for (const enabled of [true, false]) {
        const action = enabled ? "Allow reading my notes" : "Stop access";
        await employeePage.getByRole("button", { name: action, exact: true }).click();
        const consent = employeePage.getByRole("alertdialog");
        if (enabled) await expect(consent).toContainText("apps and browsers already connected");
        const change = employeePage.waitForResponse((res) => res.request().method() === "PATCH" &&
          new URL(res.url()).pathname === `/ui/api/sso/credentials/${created.credential.id}/private-memory`);
        await consent.getByRole("button", { name: action, exact: true }).click();
        expect((await change).status()).toBe(200);
        const current = await employee.request.get(`${userURL}/ui/api/session`);
        const keys = (await current.json()).data.personal_credentials;
        expect(keys.find((key: { id: string }) => key.id === created.credential.id).read_owner_notes).toBe(enabled);
      }
      await employeePage.getByRole("button", { name: "New API key" }).click();
      await employeePage.getByLabel(/May this key read your private/).selectOption("yes");
      await expect(employeePage.getByText(/Anyone with this key/)).toBeVisible();
      const optedIn = employeePage.waitForResponse((res) => res.request().method() === "POST" &&
        new URL(res.url()).pathname === "/ui/api/sso/credentials");
      await employeePage.getByRole("button", { name: "Create API key", exact: true }).click();
      const { data: additional } = await (await optedIn).json();
      knownSecrets.push(additional.api_key);
      expect(additional.credential.read_owner_notes).toBe(true);
      expect(additional.credential.scopes).toEqual(["read"]);
      const access = async () => (await request.get(`${userURL}/ui/api/session`, {
        headers: { Authorization: `Bearer ${created.api_key}` },
      })).status();
      const edit = async (enabled: boolean) => {
        await mappings.getByLabel("Team", { exact: true }).selectOption(teamID);
        await mappings.getByLabel("Group ID", { exact: true }).fill(mappedGroup);
        await mappings.getByLabel("Role", { exact: true }).selectOption("member");
        const toggle = mappings.locator("#sso-map-enabled");
        if ((await toggle.getAttribute("aria-checked") === "true") !== enabled) await toggle.click();
        const add = mappings.getByRole("button", { name: "Add", exact: true });
        if (!enabled) {
          await add.click();
          await page.getByRole("alertdialog").getByRole("button", { name: "Cancel" }).click();
          expect(await access()).toBe(200);
        }
        const saved = page.waitForResponse((res) => res.request().method() === "POST" &&
          new URL(res.url()).pathname === `/control/api/sso/providers/${provider.id}/mappings`);
        await add.click();
        if (!enabled) await page.getByRole("alertdialog").getByRole("button", { name: "Pause mapping" }).click();
        expect((await saved).status()).toBe(201);
      };
      await edit(false);
      expect([401, 403]).toContain(await access());
      await edit(true);
      expect(await access()).toBe(200);
      const selected = mappings.getByRole("row").filter({ hasText: mappedGroup });
      await expect(selected).toContainText("enabled");
      const remove = selected.getByRole("button", { name: "Delete group mapping" });
      await remove.click();
      await page.getByRole("alertdialog").getByRole("button", { name: "Cancel" }).click();
      expect(await access()).toBe(200);
      await remove.click();
      const deleted = page.waitForResponse(res => res.request().method() === "DELETE" &&
        new URL(res.url()).pathname.endsWith("/mappings/" + mapping.id));
      await page.getByRole("alertdialog").getByRole("button", { name: "Delete mapping" }).click();
      expect((await deleted).status()).toBe(200);
      expect([401, 403]).toContain(await access());
      expect((await employee.request.get(`${userURL}/ui/api/session`)).status()).toBe(401);

    } finally {
      await employee.close();
    }
  }

  const logs = serverLogs();
  for (const secret of knownSecrets) {
    if (logs.includes(secret)) throw new Error("An employee login credential reached server logs");
  }
  const events = logs.split("\n").flatMap((line) => {
    try {
      const record = JSON.parse(line);
      return record.msg === "sso_login_outcome" ? [record] : [];
    } catch {
      return [];
    }
  });
  for (const { correlation, reason } of observed) {
    const matching = events.filter((event) => event.correlation_id === correlation);
    expect(matching).toHaveLength(1);
    const [event] = matching;
    expect(event.provider_id).toBe(provider.id);
    expect(event.elapsed_ms).toBeGreaterThanOrEqual(0);
    if (!reason) {
      expect(event).toMatchObject({
        outcome: "session_created", selected_team_id: teamID, role: "manager",
        entitlement_source: "claims", group_count: 1, mapping_count: 1,
      });
    } else {
      expect(event).toMatchObject({ outcome: "denied", reason });
      expect(event).not.toHaveProperty("selected_team_id");
      if (reason === "mapping_missing") {
        expect(event).toMatchObject({ entitlement_source: "claims", group_count: 1, mapping_count: 0 });
      }
    }
    console.log(JSON.stringify({
      event: "entra_employee_login_verified", correlation_id: correlation,
      outcome: event.outcome, reason: event.reason, provider_id: event.provider_id,
      selected_team_id: event.selected_team_id, role: event.role,
      elapsed_ms: event.elapsed_ms, entitlement_source: event.entitlement_source,
      group_count: event.group_count, mapping_count: event.mapping_count,
    }));
  }
});

function serverLogs() {
  const result = spawnSync("docker", [
    "compose", "-p", requiredEnv("DENSE_MEM_E2E_COMPOSE_PROJECT"), "-f", requiredEnv("DENSE_MEM_E2E_COMPOSE_FILE"),
    "logs", "--no-color", "--no-log-prefix", "server",
  ], { encoding: "utf8", maxBuffer: 20 * 1024 * 1024 });
  if (result.status !== 0) throw new Error("Could not collect production server stdout");
  return result.stdout;
}

test("Control Portal configures automatic renewal from ZITADEL project roles", async ({ browser, page, request }, testInfo) => {
  const issuer=requiredEnv("DENSE_MEM_E2E_OAUTH_INTERNAL_URL").replace(/\/$/, "");
  const fixtureToken=requiredEnv("DENSE_MEM_E2E_OAUTH_FIXTURE_TOKEN");
  const providerName=`ZITADEL current project roles ${testInfo.project.name}`;
  await page.goto(controlURL);
  await page.getByLabel("Control token").fill(controlToken);
  await page.getByRole("button",{name:"Unlock"}).click();
  await navigate(page,"Identity & access");
  await page.getByRole("button",{name:"New",exact:true}).click();
  await page.getByLabel("Name",{exact:true}).fill(providerName);
  await page.getByLabel("Kind",{exact:true}).selectOption("generic_oidc");
  await page.getByLabel("Issuer URL").fill(issuer);
  await page.getByLabel("Client ID",{exact:true}).fill("native-browser");
  await page.getByLabel("Membership source", { exact: true }).selectOption("zitadel_project_roles");
  await page.getByLabel("ZITADEL project ID").fill("native-project");
  await page.getByLabel("ZITADEL organization ID").fill("native-org");
  await page.getByLabel("Service credential alias").fill("E2E");
  const saved=page.waitForResponse(r=>new URL(r.url()).pathname==="/control/api/sso/providers" && r.request().method()==="POST");
  await page.getByRole("button",{name:"Save provider"}).click();
  const providerResponse=await saved;expect(providerResponse.status()).toBe(201);
  const {data:provider}=await providerResponse.json();
  expect(provider.entitlement_lookup).toEqual({mode:"zitadel_project_roles",project_id:"native-project",organization_id:"native-org",credential_alias:"E2E"});
  const renamed = await request.patch(`${controlURL}/control/api/sso/providers/${provider.id}`, {
    headers: { Authorization: `Bearer ${controlToken}` },
    data: { name: providerName, kind: "generic_oidc", issuer_url: issuer, identity_claim: "sub", client_id: "native-browser", scopes: ["openid", "profile", "email"], group_claims: ["groups"], groups_endpoint: "", groups_scopes: [], enabled: true },
  });
  expect(renamed.status()).toBe(200);
  expect((await renamed.json()).data.entitlement_lookup).toEqual(provider.entitlement_lookup);
  const mapped=await request.post(`${controlURL}/control/api/sso/providers/${provider.id}/mappings`,{headers:{Authorization:`Bearer ${controlToken}`},data:{team_id:teamID,group_id:"native-reader",group_name:"Reader",scopes:["read"],role:"member",enabled:true}});
  expect(mapped.status()).toBe(201);
  const serviceSecret = createHash("sha256").update(`native-service:${fixtureToken}`).digest("hex");
  const knownSecrets = [controlToken, fixtureToken, serviceSecret, createHash("sha256").update(`native-access:${serviceSecret}`).digest("hex")];
  const observed: { correlation: string; subject: string; outage: boolean }[] = [];
  for(const {subject, outage} of [
    { subject: "native-a", outage: false }, { subject: "native-b", outage: false },
    { subject: "native-unmapped", outage: false }, { subject: "native-a", outage: true },
    { subject: "native-a", outage: false },
  ]){
    const updated=await request.post(`${issuer}/fixture/state`,{headers:{Authorization:`Bearer ${fixtureToken}`},data:{profile:"native",login_subject:subject,roles:{"native-a":["native-reader"],"native-b":["native-reader"]},groups_outage:outage}});
    expect(updated.status()).toBe(200);
    const employee=await browser.newContext();
    try {
      const employeePage=await employee.newPage();
      await employeePage.goto(`${userURL}/ui`);
      const callback=employeePage.waitForResponse(r=>r.url().startsWith(`${callbackURL}?`));
      await employeePage.getByRole("button",{name:providerName,exact:true}).click();
      const result=await callback;
      expect(result.status()).toBe(subject==="native-unmapped" || outage?403:302);
      const correlation = (await result.allHeaders())["x-correlation-id"];
      expect(correlation).toMatch(/^[0-9a-f-]{36}$/);
      observed.push({ correlation, subject, outage });
      const params = new URL(result.url()).searchParams;
      for (const key of ["code", "state"]) {
        const value = params.get(key);
        if (value) knownSecrets.push(value);
      }
      knownSecrets.push(...(await employee.cookies(userURL)).filter(({ name }) => sessionCookies.includes(name)).map(({ value }) => value));
      const adminAttempt=await employee.request.get(`${controlURL}/control/api/session`);
      expect(adminAttempt.status()).toBe(401);
      if(subject!=="native-unmapped" && !outage){
        await expect(employeePage.getByLabel("Current workspace")).toHaveText(teamName);
      }
    } finally {await employee.close();}
  }
  const logs = serverLogs();
  for (const secret of knownSecrets) {
    if (logs.includes(secret)) throw new Error("An SSO renewal credential reached server stdout");
  }
  const events = logs.split("\n").flatMap((line) => {
    try { return [JSON.parse(line)]; } catch { return []; }
  });
  for (const { correlation, subject, outage } of observed) {
    const records = events.filter((event) => event.correlation_id === correlation);
    const outcomes = records.filter((event) => event.msg === "sso_login_outcome");
    expect(outcomes).toHaveLength(1);
    expect(outcomes[0].entitlement_source).toBe("zitadel_project_roles");
    expect(outcomes[0].entitlement_expires_at ?? "").not.toMatch(/^0001-/);
    if (outage) {
      expect(outcomes[0]).toMatchObject({ outcome: "denied", reason: "group_lookup_failed" });
      expect(records.some((event) => event.msg === "sso_lookup_exchange" && event.operation === "client_credentials" && event.dependency_code !== "ok")).toBe(true);
      continue;
    }
    expect(records.some((event) => event.level === "TRACE" && event.msg === "sso_lookup_step")).toBe(true);
    expect(records.some((event) => event.msg === "sso_lookup_page" && event.observed_count >= 0)).toBe(true);
    if (subject === "native-unmapped") {
      expect(outcomes[0]).toMatchObject({ outcome: "denied", reason: "mapping_missing", group_count: 0, mapping_count: 0 });
    } else {
      expect(outcomes[0]).toMatchObject({ outcome: "session_created", entitlement_source: "zitadel_project_roles", selected_team_id: teamID });
      const expiresAt = Date.parse(outcomes[0].entitlement_expires_at);
      const lastProviderPageAt = Math.max(...records.filter((event) => event.msg === "sso_lookup_page").map((event) => Date.parse(event.time)));
      expect(expiresAt - lastProviderPageAt).toBeGreaterThanOrEqual(300_000);
      // Timestamp parsing and elapsed logging truncate to milliseconds.
      expect(expiresAt - Date.parse(outcomes[0].checked_at)).toBeLessThanOrEqual(300_000 + outcomes[0].elapsed_ms + 1);
    }
  }
});

function requiredEnv(name: string) {
  const value = process.env[name]?.trim();
  if (!value) throw new Error(`${name} is required`);
  return value;
}
