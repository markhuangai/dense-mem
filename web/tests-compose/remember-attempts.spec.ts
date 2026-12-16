import { navigate } from "../tests-support/portal";
import { expect, test } from "@playwright/test";

const controlURL = requiredEnv("DENSE_MEM_CONTROL_URL").replace(/\/$/, "");
const controlToken = requiredEnv("DENSE_MEM_CONTROL_TOKEN");
const teamID = requiredEnv("DENSE_MEM_E2E_TEAM_ID");
const teamName = requiredEnv("DENSE_MEM_E2E_TEAM_NAME");
const fixtureAttemptID = requiredEnv("DENSE_MEM_E2E_DIAGNOSTIC_ATTEMPT_ID");
const validationAttemptID = requiredEnv("DENSE_MEM_E2E_DIAGNOSTIC_VALIDATION_ATTEMPT_ID");
const expiredInvocationID = requiredEnv("DENSE_MEM_E2E_DIAGNOSTIC_EXPIRED_INVOCATION_ID");

test("control panel shows the Remember Attempts diagnostic transcript", async ({ page, request }) => {
  const listResponse = await request.get(`${controlURL}/control/api/remember-attempts?team_id=${encodeURIComponent(teamID)}&outcome=failed&limit=100`, { headers: { Authorization: `Bearer ${controlToken}` } });
  expect(listResponse.status()).toBe(200);
  const list = await listResponse.json() as { data?: Array<{ attempt_id: string; error_code?: string }> };
  const failed = list.data?.find((item) => item.attempt_id === fixtureAttemptID);
  expect(failed).toBeDefined();

  await page.goto(`${controlURL}/?team_id=${teamID}&remember_view=attempts`);
  await page.getByLabel("Control token").fill(controlToken);
  await page.getByRole("button", { name: "Unlock" }).click();
  await expect(page.getByRole("heading", { name: "Remember Attempts" })).toBeVisible();
  const workspace = page.getByLabel("Current workspace");
  await expect(workspace).toBeVisible();
  await expect(workspace).toHaveText(teamName);
  await expect(page.getByRole("tab", { name: /^Calls \(\d+\)$/ })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Attempt Detail" })).toHaveCount(0);
  await page.getByRole("tab", { name: /^Attempts \(/ }).focus();
  await page.keyboard.press("ArrowLeft");
  await expect(page.getByRole("tab", { name: /^Calls \(/ })).toBeFocused();
  await page.keyboard.press("ArrowRight");
  await expect(page.getByRole("tab", { name: /^Attempts \(/ })).toBeFocused();
  await page.getByRole("tab", { name: /^Calls \(/ }).click();
  await expect(page.getByRole("heading", { name: "Remember Calls" })).toBeVisible();
  const canonicalAttemptRow = page.locator(".remember-attempts-table tbody tr").filter({ has: page.getByRole("button", { name: /Attempt / }) }).first();
  await canonicalAttemptRow.getByRole("button", { name: /Attempt / }).click();
  await expect(page.getByRole("heading", { name: "Remember Attempts" })).toBeVisible();
  await page.getByRole("tab", { name: /^Calls \(/ }).click();
  await expect(page.getByRole("heading", { name: "Remember Calls" })).toBeVisible();
  await page.getByRole("button", { name: `Inspect Remember call ${expiredInvocationID}` }).click();
  await expect(page.getByRole("heading", { name: "Call Detail" })).toBeVisible();
  await expect.poll(() => new URL(page.url()).searchParams.get("invocation_id")).toBe(expiredInvocationID);
  expect(new URL(page.url()).searchParams.get("attempt_id")).toBeNull();
  const copiedCallURL = page.url();
  await page.goto(copiedCallURL);
  await expect(page.getByRole("region", { name: "Remember call details" })).toContainText(expiredInvocationID);
  await expect(page.getByText("This capture expired after seven days and its body is no longer available.")).toBeVisible();
  await navigate(page, "Logs");
  await expect(page.locator(".scope-bar")).toBeHidden();
  await expect(page.getByRole("heading", { name: "Operation Logs" })).toBeVisible();
  const globalLogsURL = page.url();
  await navigate(page, "All teams");
  await page.locator(".team-directory-card").filter({ has: page.getByText(teamName, { exact: true }) }).click();
  await navigate(page, "Remember history");
  await page.getByRole("tab", { name: /^Calls \(/ }).click();
  await page.getByRole("button", { name: `Inspect Remember call ${expiredInvocationID}` }).click();
  await page.getByRole("button", { name: "View related logs" }).click();
  await expect(page.getByRole("heading", { name: "Operation Logs" })).toBeVisible();
  await expect(page.locator(".scope-bar")).toContainText("Request expired-invocation-correlation");
  await page.goBack();
  await expect(page.getByRole("region", { name: "Remember call details" })).toBeVisible();
  await page.goBack();
  await expect(page.getByLabel("Top signals")).toBeVisible();
  await page.goBack();
  await expect(page.getByLabel("Team directory")).toBeVisible();
  const globalRequest = page.waitForRequest((request) => new URL(request.url()).pathname === "/control/api/logs");
  await page.goBack();
  await expect(page).toHaveURL(globalLogsURL);
  await expect(page.locator(".scope-bar")).toBeHidden();
  const globalQuery = new URL((await globalRequest).url()).searchParams;
  for (const field of ["team_id", "correlation_id", "invocation_id"]) expect(globalQuery.has(field)).toBe(false);
  await page.goForward();
  await expect(page.getByLabel("Team directory")).toBeVisible();
  await page.goForward();
  await expect(page.getByLabel("Top signals")).toBeVisible();
  await page.goForward();
  await expect(page.getByRole("region", { name: "Remember call details" })).toBeVisible();
  const relatedRequest = page.waitForRequest((request) => new URL(request.url()).pathname === "/control/api/logs");
  await page.goForward();
  await expect(page.locator(".scope-bar")).toContainText("Request expired-invocation-correlation");
  const relatedQuery = new URL((await relatedRequest).url()).searchParams;
  expect(relatedQuery.get("team_id")).toBe(teamID);
  expect(relatedQuery.get("correlation_id")).toBe("expired-invocation-correlation");
  expect(relatedQuery.get("invocation_id")).toBe(expiredInvocationID);
  await page.reload();
  await expect(page.locator(".scope-bar")).toContainText("Request expired-invocation-correlation");
  await navigate(page, "Logs");
  await expect(page.locator(".scope-bar")).toBeHidden();
  await navigate(page, "All teams");
  await page.locator(".team-directory-card").filter({ has: page.getByText(teamName, { exact: true }) }).click();
  await navigate(page, "Remember history");
  await expect(page.getByRole("heading", { name: "Remember Attempts" })).toBeVisible();
  await page.getByLabel("Remember attempt outcome").selectOption("failed");
  await expect(page.locator(".remember-attempts-table")).toContainText("Provider Unavailable");
  await page.getByRole("button", { name: `Inspect Remember attempt ${failed?.attempt_id}` }).click();
  await expect(page.getByRole("heading", { name: "Attempt Detail" })).toBeVisible();
  await expect.poll(() => new URL(page.url()).searchParams.get("attempt_id")).toBe(failed?.attempt_id);
  expect(new URL(page.url()).searchParams.get("invocation_id")).toBeNull();
  const copiedAttemptURL = page.url();
  await page.goto(copiedAttemptURL);
  await expect(page.getByRole("region", { name: "Remember attempt details" })).toContainText(failed?.attempt_id ?? "");
  await expect(page.getByRole("heading", { name: "Event spine" })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Assessor validation" })).toBeVisible();
  await expect(page.getByText("Validation details unavailable for this attempt.")).toBeVisible();
  await expect(page.locator(".remember-event-metadata").filter({ hasText: "<script>bad()</script>" })).toHaveCount(1);
  await expect(page.locator(".remember-event-metadata script")).toHaveCount(0);
  await expect(page.getByRole("heading", { name: "Original request" })).toBeVisible();
  await expect(page.getByRole("heading", { name: "AI provider exchanges" })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Response returned to caller" })).toBeVisible();
  await expect(page.locator(".remember-diagnostic-body pre").first()).toContainText('"name":"remember"');
  await expect(page.locator(".remember-diagnostic-body pre").filter({ hasText: '"isError":true' })).toHaveCount(1);
  await page.locator(".remember-diagnostic-body").first().getByRole("button", { name: "Copy" }).click();
  await expect(page.locator(".remember-diagnostic-body").first().getByRole("button", { name: "Copied" })).toBeVisible();

  await page.getByLabel("Remember attempt outcome").selectOption("failed");
  await page.getByRole("button", { name: `Inspect Remember attempt ${validationAttemptID}` }).click();
  await expect.poll(() => new URL(page.url()).searchParams.get("attempt_id")).toBe(validationAttemptID);
  await expect(page.getByRole("heading", { name: "Assessor validation" })).toBeVisible();
  await expect(page.locator(".remember-validation")).toContainText("Failure class");
  await expect(page.locator(".remember-validation table")).toContainText("Fields");

  await page.goto(`${controlURL}/?team_id=${teamID}&remember_view=calls&invocation_id=${expiredInvocationID}`);
  await expect(page.getByRole("heading", { name: "Call Detail" })).toBeVisible();
  await expect(page.getByRole("region", { name: "Remember call details" })).toContainText(expiredInvocationID);

  const teamHeaders = { Authorization: `Bearer ${controlToken}` };
  const createdTeamIDs: string[] = [];
  try {
    const initialTeamsResponse = await request.get(`${controlURL}/control/api/teams?limit=20`, { headers: teamHeaders });
    expect(initialTeamsResponse.status()).toBe(200);
    const initialTeams = await initialTeamsResponse.json() as { data: Array<{ id: string }> };
    if (initialTeams.data.some((team) => team.id === teamID)) {
      for (let index = 0; index < 20; index += 1) {
        const response = await request.post(`${controlURL}/control/api/teams`, {
          headers: teamHeaders,
          data: { name: `Remember pagination ${Date.now()} ${index}`, description: "Linked team pagination test" },
        });
        expect(response.status()).toBe(201);
        const created = await response.json() as { data: { id: string } };
        createdTeamIDs.push(created.data.id);
      }
    }
    const firstPageResponse = await request.get(`${controlURL}/control/api/teams?limit=20`, { headers: teamHeaders });
    expect(firstPageResponse.status()).toBe(200);
    const firstPage = await firstPageResponse.json() as { data: Array<{ id: string }> };
    expect(firstPage.data.some((team) => team.id === teamID)).toBe(false);

    await page.goto(`${controlURL}/?team_id=${teamID}&remember_view=calls&invocation_id=${expiredInvocationID}`);
    await expect(page.getByRole("heading", { name: "Call Detail" })).toBeVisible();
    await expect(page.getByRole("region", { name: "Remember call details" })).toContainText(expiredInvocationID);
    await navigate(page, "Overview");
    const laterPage = page.waitForResponse((response) => response.url().includes("/control/api/teams?limit=100&offset=") && response.status() === 200);
    await page.getByRole("button", { name: "Refresh teams" }).click();
    await laterPage;
    await expect(page.getByRole("heading", { name: teamName })).toBeVisible();
    await page.goto(`${controlURL}/?team_id=22222222-2222-4222-8222-222222222222&remember_view=attempts`);
    await expect(page.getByRole("alert")).toContainText("Linked team is unavailable or you do not have access.");
    await expect(page.getByRole("heading", { name: "Remember Attempts" })).toHaveCount(0);
  } finally {
    for (const id of createdTeamIDs) {
      const response = await request.delete(`${controlURL}/control/api/teams/${id}`, { headers: teamHeaders });
      expect(response.status()).toBe(200);
    }
  }
});

test("Remember detail URLs do not hydrate another team's attempt", async ({ page, request }) => {
  const headers = { Authorization: `Bearer ${controlToken}` };
  const response = await request.post(`${controlURL}/control/api/teams`, {
    headers, data: { name: `Remember URL isolation ${Date.now()}`, description: "Detail URL isolation test" },
  });
  expect(response.status()).toBe(201);
  const created = await response.json() as { data: { id: string } };
  try {
    await page.goto(`${controlURL}/?team_id=${created.data.id}&remember_view=attempts&attempt_id=${fixtureAttemptID}`);
    await page.getByLabel("Control token").fill(controlToken);
    await page.getByRole("button", { name: "Unlock" }).click();
    await expect(page.getByRole("heading", { name: "Remember Attempts" })).toBeVisible();
    await expect(page.getByRole("heading", { name: "Attempt Detail" })).toHaveCount(0);
    await expect(page.getByRole("alert")).toContainText("remember attempt not found");
    expect(new URL(page.url()).searchParams.get("team_id")).toBe(created.data.id);
  } finally {
    const deleted = await request.delete(`${controlURL}/control/api/teams/${created.data.id}`, { headers });
    expect(deleted.status()).toBe(200);
  }
});

function requiredEnv(name: string): string {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is required`);
  return value;
}
