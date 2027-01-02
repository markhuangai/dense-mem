import { navigate, expectPageContained, expectCompactNumberField } from "../tests-support/portal";
import { randomUUID } from "node:crypto";
import { expect, test } from "@playwright/test";

const controlURL = process.env.DENSE_MEM_CONTROL_URL!;
const token = process.env.DENSE_MEM_CONTROL_TOKEN!;

test("operators save per-team concurrency for the next window and retain rejected drafts", async ({ page, request }) => {
  const headers = { Authorization: `Bearer ${token}` };
  async function control(path: string, body?: unknown, method = body ? "PATCH" : "GET") {
    const response = await request.fetch(`${controlURL}/control/api${path}`, { method, headers, ...(body ? { data: body } : {}) });
    expect(response.ok()).toBeTruthy();
    return (await response.json()).data;
  }
  const original = await control("/config/equivalence-maintenance");
  const before = await control("/equivalence-maintenance/status");
  const teams = await control("/teams?limit=10&offset=0");
  const team = teams[0];
  expect(team).toBeTruthy();
  try {
    await page.goto(controlURL);
    await page.getByLabel("Control token").fill(token);
    await page.getByRole("button", { name: "Unlock" }).click();
    await navigate(page, "Memory housekeeping");
    await expect(page.getByRole("region", { name: "Search headings" })).toContainText("passage vectors saved");
    await page.getByLabel("Team for override").selectOption(team.id);
    await page.getByLabel("Concurrency override").fill("9");
    await expect(page.getByRole("button", { name: "Stage team override" })).toBeDisabled();
    await page.getByLabel("Concurrency override").fill("3");
    await page.getByRole("button", { name: "Stage team override" }).click();
    await page.getByLabel("Default concurrency per team").fill("9");
    await expect(page.getByRole("button", { name: "Review changes" })).toBeDisabled();
    const rejected = await request.patch(`${controlURL}/control/api/config/equivalence-maintenance`, {headers, data:{items:[{key:"EQUIVALENCE_MAINTENANCE_TEAM_MAX_CONCURRENCY",value:"9"}]}});
    expect(rejected.status()).toBe(422);
    await expect(page.getByLabel("Default concurrency per team")).toHaveValue("9");
    await expect(page.getByText(/Staged: 3/)).toBeVisible();
    await page.getByLabel("Default concurrency per team").fill("2");
    await page.getByRole("button", { name: "Review changes", exact: true }).click();
    await page.getByRole("button", { name: "Save config", exact: true }).click();
    await expect(page.getByText("Changes saved", { exact: true })).toBeVisible();
    const saved = await control("/config/equivalence-maintenance");
    expect(saved.effective.team_max_concurrency).toBe(2);
    expect(saved.effective.team_concurrency_overrides).toContainEqual({ team_id: team.id, max_concurrency: 3 });
    await page.getByRole("button", { name: "Refresh equivalence coverage" }).click();
    await expect(page.getByText(/Staged: 3.*Saved: 3.*Current effective:/)).toBeVisible();
    expect((await control("/equivalence-maintenance/status")).window?.policy).toEqual(before.window?.policy);
    await expectPageContained(page);
    await page.getByRole("button", { name: `Use default for ${team.name}`, exact: true }).click();
    await page.getByRole("button", { name: "Review changes", exact: true }).click();
    await page.getByRole("button", { name: "Save config", exact: true }).click();
    await expect.poll(async () => (await control("/config/equivalence-maintenance")).effective.team_concurrency_overrides.some((item: { team_id: string }) => item.team_id === team.id)).toBe(false);
  } finally {
    await control("/config/equivalence-maintenance", { items: original.items.map(({ key, value }: { key: string; value: string }) => ({ key, value })) });
  }
});

test("operators inspect equivalence coverage and pause or resume durable admission", async ({ page }) => {
  await page.goto(controlURL);
  await page.getByLabel("Control token").fill(token);
  await page.getByRole("button", { name: "Unlock" }).click();
  await navigate(page, "Memory housekeeping");
  await expect(page.getByRole("heading", { name: "Evidence equivalence coverage" })).toBeVisible();
  await expect(page.getByLabel("Enable equivalence maintenance")).toBeVisible();
  await expect(page.getByRole("heading", { name: "Pending policy", exact: true })).toBeVisible();
  await expect(page.getByRole("group", { name: "Equivalence schedule", exact: true })).toBeVisible();
  await expect(page.getByRole("group", { name: "Processing", exact: true })).toBeVisible();
  await expect(page.getByRole("group", { name: "Model capacity", exact: true })).toBeVisible();
  const cadence = page.getByRole("combobox", { name: "Equivalence cadence (hours)", exact: true });
  await expect(cadence).toBeVisible();
  expect(await cadence.locator("option").evaluateAll(options => options.map(option => option.getAttribute("value")))).toEqual(["12", "24"]);
  await expectCompactNumberField(page, "Window start time");
  await expectCompactNumberField(page, "Concurrent assessments");
  await expectPageContained(page);
  await page.getByRole("button", { name: "Pause equivalence maintenance", exact: true }).click();
  await expect(page.getByRole("status")).toContainText("Maintenance paused");
  const headings = page.getByRole("region", { name: "Search headings" });
  await expect(headings).toBeVisible();
  await expect(headings.getByText(/passage vectors saved/)).toBeVisible();
  await expect(headings.getByRole("button")).toHaveCount(0);
  await page.getByRole("button", { name: "Resume equivalence maintenance", exact: true }).click();
  await expect(page.getByRole("status")).toContainText("Maintenance resumed");
  await page.getByLabel("Maximum batches").fill("101");
  await expect(page.getByRole("button", { name: "Run bounded equivalence maintenance" })).toBeDisabled();
});

test("operators configure context capacity and retired budget controls reject writes", async ({ page, request }) => {
  const headers = { Authorization: `Bearer ${token}` };
  async function control(path: string, body?: unknown, method = body ? "PATCH" : "GET") {
    const response = await request.fetch(`${controlURL}/control/api${path}`, { method, headers, ...(body ? { data: body } : {}) });
    expect(response.ok()).toBeTruthy();
    return (await response.json()).data;
  }
  const original = await control("/config/equivalence-maintenance");
  const before = (await control("/equivalence-maintenance/status")).window;
  try {
    await page.goto(controlURL);
    await page.getByLabel("Control token").fill(token);
    await page.getByRole("button", { name: "Unlock" }).click();
    await navigate(page, "Memory housekeeping");
    await page.getByLabel("Model context window (tokens)").fill("262144");
    await page.getByRole("button", { name: "Review changes", exact: true }).click();
    await page.getByRole("button", { name: "Save config", exact: true }).click();
    await expect(page.getByText("Changes saved", { exact: true })).toBeVisible();
    expect((await control("/config/equivalence-maintenance")).effective.context_window_tokens).toBe(262144);
    expect((await control("/equivalence-maintenance/status")).window?.policy).toEqual(before?.policy);
    await expectCompactNumberField(page, "Model context window (tokens)");
    await expect(page.getByRole("button", { name: "Add allowance now" })).toHaveCount(0);
    await expect(page.getByRole("progressbar", { name: "Input tokens", exact: true })).toHaveCount(0);
    const retired = await request.post(`${controlURL}/control/api/equivalence-maintenance/allowances`, { headers, data: { operation_key: randomUUID() } });
    expect(retired.status()).toBe(404);
    for (const [key, value] of [["EQUIVALENCE_MAINTENANCE_CONTEXT_WINDOW_TOKENS", "0"], ["EQUIVALENCE_MAINTENANCE_INPUT_TOKENS", "1"], ["EQUIVALENCE_MAINTENANCE_OUTPUT_TOKENS", "1"]]) {
      const rejected = await request.patch(`${controlURL}/control/api/config/equivalence-maintenance`, { headers, data: { items: [{ key, value }] } });
      expect(rejected.status()).toBe(422);
    }
  } finally {
    await control("/config/equivalence-maintenance", { items: original.items.map(({ key, value }: { key: string; value: string }) => ({ key, value })) });
  }
});
