import { expect, test } from "@playwright/test";
import { navigate, openNavigation } from "../tests-support/portal";

const userURL = requiredEnv("DENSE_MEM_USER_URL").replace(/\/$/, "");
const mcpPublicBaseURL = requiredEnv("DENSE_MEM_E2E_MCP_PUBLIC_BASE_URL").replace(/\/$/, "");
const firstTeamID = requiredEnv("DENSE_MEM_E2E_TEAM_ID");
const secondTeamID = requiredEnv("DENSE_MEM_E2E_OAUTH_SECOND_TEAM_ID");
const sessionToken = requiredEnv("DENSE_MEM_E2E_SSO_SESSION_TOKEN");
const csrfToken = requiredEnv("DENSE_MEM_E2E_SSO_CSRF_TOKEN");

test("SSO workspace keeps the shared MCP URL when the portal team changes", async ({ context, page }) => {
  test.setTimeout(60_000);
  await context.addCookies([
    { name: "dense_mem_sso_session", value: sessionToken, url: userURL, httpOnly: true, sameSite: "Lax" },
    { name: "dense_mem_sso_csrf", value: csrfToken, url: userURL, sameSite: "Lax" },
  ]);
  const resetResponse = await context.request.post(`${userURL}/ui/api/sso/team`, {
    headers: { "X-Dense-Mem-CSRF": csrfToken },
    data: { team_id: firstTeamID },
  });
  expect(resetResponse.status()).toBe(200);

  await page.goto(`${userURL}/ui`);

  const workspace = page.getByLabel("Current workspace");
  await expect(workspace).toBeVisible();
  const connect = page.getByRole("button", { name: "Connect", exact: true });
  await expect(connect).toBeVisible();
  const firstTeamName = await workspace.innerText();
  await connect.click();
  const connection = page.getByRole("dialog");
  const copyValue = connection.locator('input[aria-hidden="true"]');
  const mcpURL = `${mcpPublicBaseURL}/mcp`;
  await expect(connection.getByText(firstTeamID, { exact: true })).toBeVisible();
  await expect(connection.getByText(mcpURL, { exact: true })).toBeVisible();
  await expect(copyValue).toHaveValue(mcpURL);
  await expect(connection.getByText(/directly configured API key/)).toHaveCount(0);

  await connection.getByRole("button", { name: "Copy MCP URL" }).click();
  await expect(connection.getByRole("button", { name: "MCP URL copied" })).toBeVisible();
  await page.keyboard.press("Escape");
  let releaseRead!: () => void;
  const holdRead = new Promise<void>(resolve => {releaseRead=resolve;});
  let captured!: () => void;
  const ready = new Promise<void>(resolve => {captured=resolve;});
  await page.route("**/ui/api/recall?**", async route => {
    const response = await route.fetch();
    expect(response.status()).toBe(200);
    captured();
    await holdRead;
    await route.fulfill({response});
  }, {times:1});
  await page.getByLabel("Keyword").fill("first workspace marker");
  await page.getByLabel("Keyword").press("Enter");
  await ready;
  await openNavigation(page);
  await page.getByRole("button", { name: "Choose team", exact: true }).click();
  await page.getByRole("textbox", { name: "Find a team" }).fill(secondTeamID);

  let finishSwitch!: () => void;
  let pendingSwitch = new Promise<void>((resolve) => { finishSwitch = resolve; });
  let switchRequests = 0;
  await page.route("**/ui/api/sso/team", async (route) => {
    switchRequests += 1;
    const response = await route.fetch();
    await pendingSwitch;
    await route.fulfill({ response });
  });
  const selectedTeam = page.locator(".workspace-options").getByRole("button");
  await Promise.all([
    page.waitForResponse((response) => response.url().endsWith("/ui/api/sso/team") && response.request().method() === "POST" && response.status() === 200),
    (async () => {
      try {
        await selectedTeam.dblclick();
        await expect(selectedTeam).toBeDisabled();
      } finally {
        finishSwitch();
      }
    })(),
  ]);
  expect(switchRequests).toBe(1);
  const delivered=page.waitForResponse(response=>response.url().includes("/ui/api/recall?"));
  releaseRead();
  await delivered;
  await expect(page.getByLabel("Keyword")).toHaveValue("");
  await expect(page.getByText(/first workspace marker/)).toHaveCount(0);
  await expect(page.locator(".workspace-picker")).toBeHidden();
  if (await page.locator(".mobile-navigation").isVisible()) await page.keyboard.press("Escape");
  await expect(page.locator(".mobile-navigation")).toBeHidden();
  await connect.click();

  await expect(connection.getByText(secondTeamID, { exact: true })).toBeVisible();
  await expect(connection.getByText(mcpURL, { exact: true })).toBeVisible();
  await expect(copyValue).toHaveValue(mcpURL);
  await expect(connection.getByText(firstTeamID, { exact: true })).toHaveCount(0);

  await connection.getByRole("button", { name: "Copy MCP URL" }).click();
  await expect(connection.getByRole("button", { name: "MCP URL copied" })).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(connection).toBeHidden();
  await navigate(page, "My credentials");
  await expect(page).toHaveURL(/[?&]section=credential(?:&|$)/);
  await expect(page.locator(".mobile-navigation")).toBeHidden();

  const command = page.getByRole("button", { name: "Command", exact: true });
  const palette = page.getByRole("dialog", { name: "Command palette" });
  const switchToFirst = palette.getByRole("option", { name: `${firstTeamName}, Team`, exact: true });
  pendingSwitch = new Promise<void>((resolve) => { finishSwitch = resolve; });
  await Promise.all([
    page.waitForResponse((response) => response.url().endsWith("/ui/api/sso/team") && response.request().method() === "POST" && response.status() === 200),
    (async () => {
      try {
        await command.click();
        await switchToFirst.click();
        await expect(page.getByText("Switching team", { exact: true })).toBeVisible();
        await command.click();
        await expect(palette).toBeVisible();
        await expect(switchToFirst).toHaveCount(0);
        await page.keyboard.press("Escape");
        await expect(palette).toBeHidden();
      } finally {
        finishSwitch();
      }
    })(),
  ]);
  expect(switchRequests).toBe(2);
  await expect(workspace).toHaveText(firstTeamName);
  await expect(page).toHaveURL(/[?&]section=search(?:&|$)/);
  await expect(page.getByRole("textbox", { name: "Keyword", exact: true })).toBeVisible();
});

function requiredEnv(name: string): string {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is required`);
  return value;
}
