import { randomUUID } from "node:crypto";
import { expect, test, type APIRequestContext } from "@playwright/test";
import { confirmAction, navigate } from "../tests-support/portal";

const controlURL = process.env.DENSE_MEM_CONTROL_URL!.replace(/\/$/, "");
const userURL = process.env.DENSE_MEM_USER_URL!.replace(/\/$/, "");
const token = process.env.DENSE_MEM_CONTROL_TOKEN!;

async function control(request: APIRequestContext, path: string, data?: unknown, method = data ? "POST" : "GET") {
  const response = await request.fetch(`${controlURL}/control/api${path}`, { method, headers: { Authorization: `Bearer ${token}` }, ...(data ? { data } : {}) });
  expect(response.ok(), `${method} ${path}: ${response.status()}`).toBeTruthy();
  return (await response.json()).data;
}

test("Only Control can confirm permanent local team deletion", async ({ page, request }) => {
  const name = `Delete ${randomUUID()}`;
  const team = await control(request, "/teams", { name });
  const manager = await control(request, `/teams/${team.id}/credentials`, { name: "Delete manager", role: "manager", scopes: ["read", "write"], rate_limit: 300 });
  const headers = { Authorization: `Bearer ${manager.api_key}` };
  expect((await request.delete(`${userURL}/ui/api/team`, { headers })).status()).toBe(403);
  await page.goto(`${controlURL}/?section=teams&team_id=${team.id}&team_tab=settings`);
  await page.getByLabel("Control token").fill(token);
  await page.getByRole("button", { name: "Unlock" }).click();
  const remove = page.getByRole("button", {name: "Delete", exact: true});
  await remove.click();
  await expect(page.getByText(/permanently erases all shared and private memory on this installation, including members’ SSO notes/)).toBeVisible();
  await page.getByRole("button", { name: "Cancel", exact: true }).click();
  const surviving = await request.get(`${userURL}/ui/api/team`, { headers });
  expect(surviving.status()).toBe(200);
  expect((await surviving.json()).data).toMatchObject({ id: team.id, name });
  await remove.click();
  const result = page.waitForResponse(r => r.url().endsWith(`/control/api/teams/${team.id}`) && r.request().method() === "DELETE");
  await page.getByRole("button", { name: "Delete team", exact: true }).click();
  expect((await result).status()).toBe(200);
  expect((await request.get(`${userURL}/ui/api/team`, { headers })).status()).toBe(401);
});

for (const portal of ["Control", "Knowledge"] as const) {
  test(`${portal} refresh discards confirmed team edits and retains cancelled edits`, async ({ page, request }) => {
    const originalName = `Refresh ${portal} ${randomUUID()}`;
    const team = await control(request, "/teams", { name: originalName, description: "Original description" });
    try {
      if (portal === "Control") {
        await page.goto(`${controlURL}/?section=teams&team_id=${team.id}&team_tab=settings`);
        await page.getByLabel("Control token").fill(token);
        await page.getByRole("button", { name: "Unlock" }).click();
      } else {
        const credential = await control(request, `/teams/${team.id}/credentials`, { name: "Refresh manager", scopes: ["read", "write"], role: "manager", rate_limit: 300 });
        await page.goto(`${userURL}/ui/?section=team`);
        await page.getByLabel("API key").fill(credential.api_key);
        await page.getByRole("button", { name: "Sign in" }).click();
      }
      if (portal !== "Control") await page.getByRole("button", { name: "Edit team" }).click();
      const name = page.getByLabel("Name", { exact: true });
      const description = page.getByLabel("Description", { exact: true });
      await expect(name).toHaveValue(originalName);
      await name.fill(`${originalName} edited`);
      await description.fill("Unsaved description");
      const refresh = page.getByRole("button", { name: portal === "Control" ? "Refresh teams" : "Reload team details", exact: true });
      await refresh.click();
      await confirmAction(page, "Cancel");
      await expect(name).toHaveValue(`${originalName} edited`);
      await expect(description).toHaveValue("Unsaved description");
      await refresh.click();
      await confirmAction(page, "Discard changes");
      await expect(name).toHaveValue(originalName);
      await expect(description).toHaveValue("Original description");
      await expect(name).toBeEnabled();
      await navigate(page, portal === "Control" ? "Logs" : "Search memory");
      await expect(page.getByRole("alertdialog")).toHaveCount(0);
      await expect(name).toHaveCount(0);
      if (portal === "Control") {
        await navigate(page, "All teams");
        await page.locator(".team-directory-card").filter({hasText:originalName}).click();
        await navigate(page,"Team settings");
      } else {
        await navigate(page,"Team");
        await page.getByRole("button", { name: "Edit team" }).click();
      }
      await expect(name).toHaveValue(originalName);
      await name.fill("Discard before changed server response");
      await control(request, `/teams/${team.id}`, { name: `${originalName} changed`, description: "Changed on server" }, "PATCH");
      await refresh.click();
      await confirmAction(page, "Discard changes");
      await expect(name).toHaveValue(`${originalName} changed`);
      await expect(description).toHaveValue("Changed on server");
      await navigate(page, portal === "Control" ? "Logs" : "Search memory");
      await expect(page.getByRole("alertdialog")).toHaveCount(0);
    } finally {
      await control(request, `/teams/${team.id}`, undefined, "DELETE");
    }
  });
}

test("Control mapping saves stay clean for a non-first team while unsaved fields still guard navigation", async ({ page, request }) => {
  const provider = await control(request, "/sso/providers", {
    name: `Mapping regression ${randomUUID()}`, kind: "generic_oidc", issuer_url: "https://mapping.example.test", tenant_id: "", identity_claim: "sub",
    client_id: "mapping-regression", client_secret_env: "", scopes: ["openid"], group_claims: ["groups"], enabled: false,
  });
  try {
    const teams = await control(request, "/teams");
    expect(teams.length).toBeGreaterThan(1);
    const target = teams[1];
    await page.goto(controlURL);
    await page.getByLabel("Control token").fill(token);
    await page.getByRole("button", { name: "Unlock" }).click();
    await navigate(page, "Identity & access");
    await page.getByRole("button", { name: `Edit ${provider.name}`, exact: true }).click();
    await page.getByRole("tab", { name: "Mappings", exact: true }).click();
    await page.getByLabel("Team", { exact: true }).selectOption(target.id);
    await navigate(page, "Logs");
    await expect(page.getByRole("heading", { name: "Operation Logs", exact: true })).toBeVisible();
    await expect(page.getByRole("alertdialog")).toHaveCount(0);
    await navigate(page, "Identity & access");
    await page.getByRole("button", { name: `Edit ${provider.name}`, exact: true }).click();
    await page.getByRole("tab", { name: "Mappings", exact: true }).click();
    await page.getByLabel("Team", { exact: true }).selectOption(target.id);
    await page.getByLabel("Group ID", { exact: true }).fill(`group-${randomUUID()}`);
    const saved = page.waitForResponse((response) => response.request().method() === "POST" && new URL(response.url()).pathname === `/control/api/sso/providers/${provider.id}/mappings`);
    await page.getByRole("button", { name: "Add", exact: true }).click();
    expect((await saved).status()).toBe(201);
    await expect(page.getByLabel("Group ID", { exact: true })).toHaveValue("");
    await expect(page.getByLabel("Team", { exact: true })).toHaveValue(target.id);
    await navigate(page, "Logs");
    await expect(page.getByRole("heading", { name: "Operation Logs", exact: true })).toBeVisible();
    await expect(page.getByRole("alertdialog")).toHaveCount(0);
    await navigate(page, "Identity & access");
    await page.getByRole("button", { name: `Edit ${provider.name}`, exact: true }).click();
    await page.getByRole("tab", { name: "Mappings", exact: true }).click();
    await page.getByLabel("Group ID", { exact: true }).fill("Keep this unsaved group");
    await navigate(page, "Logs");
    await confirmAction(page, "Cancel");
    await expect(page.getByLabel("Group ID", { exact: true })).toHaveValue("Keep this unsaved group");
  } finally {
    await control(request, `/sso/providers/${provider.id}`, undefined, "DELETE");
  }
});

test.describe("Team credential expiration in UTC", () => {
  test.use({ timezoneId: "America/Los_Angeles" });
  for (const portal of ["Control", "Knowledge"] as const) {
    test(`${portal} creates and lists optional UTC credential expiry`, async ({ page, request }) => {
      const team = await control(request, "/teams", { name: `Expiry ${portal} ${randomUUID()}` });
      try {
        if (portal === "Control") {
          await page.goto(`${controlURL}/?section=teams&team_id=${team.id}&team_tab=credentials`);
          await page.getByLabel("Control token").fill(token);
          await page.getByRole("button", { name: "Unlock" }).click();
        } else {
          const manager = await control(request, `/teams/${team.id}/credentials`, { name: "Expiry manager", scopes: ["read", "write"], role: "manager", rate_limit: 300 });
          await page.goto(`${userURL}/ui/?section=team`);
          await page.getByLabel("API key").fill(manager.api_key);
          await page.getByRole("button", { name: "Sign in" }).click();
        }
        if (portal !== "Control") await page.getByRole("button",{name:"New member credential"}).click();
        const expiry = page.getByLabel("Expiration (UTC, optional)");
        const create = page.getByRole("button", { name: portal === "Control" ? "Create credential" : "Create member credential", exact: true });
        await expect(expiry).toHaveValue("");
        await expect(create).toBeEnabled();
        await expiry.fill("2000-01-01T00:00");
        await create.click();
        await expect(page.getByRole("alert")).toContainText("Expiration must be in the future (UTC).");
        await expect(expiry).toHaveValue("2000-01-01T00:00");
        const name = page.getByLabel("Credential name", { exact: true });
        await name.fill("Expiring credential");
        await expiry.fill("2099-07-08T09:10");
        const endpoint = portal === "Control" ? `/control/api/teams/${team.id}/credentials` : "/ui/api/team/credentials";
        const submitted = page.waitForRequest((req) => new URL(req.url()).pathname === endpoint && req.method() === "POST");
        await create.click();
        expect((await submitted).postDataJSON().expires_at).toBe("2099-07-08T09:10:00.000Z");
        if (portal !== "Control") await page.getByRole("button",{name:"Dismiss API key"}).click();
        else await expect(expiry).toHaveValue("");
        const credentialTable = page.getByRole("table").filter({ has: page.getByRole("columnheader", { name: "Expires (UTC)", exact: true }) });
        await expect(credentialTable.getByRole("columnheader", { name: "Expires (UTC)", exact: true })).toBeVisible();
        const expiryColumn = await credentialTable.getByRole("columnheader").allTextContents();
        const column = expiryColumn.indexOf("Expires (UTC)");
        expect(column).toBeGreaterThanOrEqual(0);
        const expiringRow = credentialTable.getByRole("row").filter({ has: page.getByLabel("Credential name Expiring credential", { exact: true }) });
        await expect(expiringRow.getByRole("cell").nth(column)).toHaveText("2099-07-08 09:10:00 UTC");
        if (portal !== "Control") await page.getByRole("button",{name:"New member credential"}).click();
        await expect(create).toBeEnabled();
        await name.fill("Indefinite credential");
        const blank = page.waitForRequest((req) => new URL(req.url()).pathname === endpoint && req.method() === "POST");
        await create.click();
        expect((await blank).postDataJSON()).not.toHaveProperty("expires_at");
        const indefiniteRow = credentialTable.getByRole("row").filter({ has: page.getByLabel("Credential name Indefinite credential", { exact: true }) });
        await expect(indefiniteRow.getByRole("cell").nth(column)).toHaveText("Never");
        const listed = await control(request, `/teams/${team.id}/credentials`);
        expect(listed.find((item: { name: string }) => item.name === "Expiring credential").expires_at).toBe("2099-07-08T09:10:00Z");
        expect(listed.find((item: { name: string }) => item.name === "Indefinite credential").expires_at).toBeNull();
      } finally {
        await control(request, `/teams/${team.id}`, undefined, "DELETE");
      }
    });
  }
});
