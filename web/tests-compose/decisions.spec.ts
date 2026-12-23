import { expect, test } from "@playwright/test";
import { confirmAction, navigate, expectPageContained } from "../tests-support/portal";

const controlURL = process.env.DENSE_MEM_CONTROL_URL!;
const token = process.env.DENSE_MEM_CONTROL_TOKEN!;

for (const width of [1440, 768, 390]) {
  test(`decision loading, saved and error states at ${width}px`, async ({ page }, testInfo) => {
    await page.setViewportSize({ width, height: 900 });
    await page.goto(controlURL);
    await page.getByLabel("Control token").fill(token);
    await page.getByRole("button", { name: "Unlock" }).click();
    await navigate(page, "Service settings");
    await page.getByRole("button", { name: /^Prompt caching/ }).click();
    const caching = page.getByRole("switch", { name: "Prompt caching" });
    await expect(page.getByText("provider-managed", { exact: true })).toHaveCount(2);
    await expect(caching).toHaveAttribute("aria-checked", "false");
    for (const expected of ["true", "false"]) {
      await caching.click();
      await page.getByRole("button", { name: "Review changes", exact: true }).click();
      await page.getByRole("button", { name: "Save config", exact: true }).click();
      await expect(page.getByRole("status")).toContainText("Changes saved");
      const reload = page.waitForResponse(response => response.url().endsWith("/control/api/config/prompt-cache") && response.request().method() === "GET");
      await page.getByRole("button", { name: "Refresh prompt caching settings" }).click();
      expect((await (await reload).json()).data.enabled).toBe(expected === "true");
      await expect(caching).toHaveAttribute("aria-checked", expected);
    }
    await page.keyboard.press("Escape");
    await expect(caching).toBeHidden();
    let release: () => void = () => {};
    const held = new Promise<void>((resolve) => { release = resolve; });
    await page.route("**/control/api/config/decisions", async (route) => {
      await held;
      await route.continue();
    });
    await page.getByRole("button", { name: /^Model decisions/ }).click();
    await expect(page.getByText("Loading config", { exact: true })).toBeVisible();
    await expectPageContained(page);
    await page.screenshot({ path: testInfo.outputPath(`decisions-${width}-loading.png`), fullPage: true });
    release();
    await expect(page.getByText(/Provider configured: openai/)).toBeVisible();
    await page.unroute("**/control/api/config/decisions");
    const security = page.getByRole("switch", { name: /Security review/ });
    const before = await security.getAttribute("aria-checked");
    await security.click();
    await page.getByRole("button", { name: "Review changes", exact: true }).click();
    await page.getByRole("button", { name: "Save config", exact: true }).click();
    await expect(page.getByRole("status")).toContainText("Changes saved");
    await expectPageContained(page);
    await page.screenshot({ path: testInfo.outputPath(`decisions-${width}-saved.png`), fullPage: true });
    await page.getByRole("button", { name: "Refresh decision config" }).click();
    await expect(security).toHaveAttribute("aria-checked", before === "true" ? "false" : "true");
    await security.click();
    await page.getByRole("button", { name: "Review changes", exact: true }).click();
    await page.getByRole("button", { name: "Save config", exact: true }).click();
    await expect(page.getByRole("status")).toContainText("Changes saved");
    const requestBudget = page.getByLabel("Maximum request input tokens");
    const questionBudget = page.getByLabel("Maximum input tokens per question");
    await requestBudget.fill("40000");
    await page.getByRole("button", { name: "Review changes", exact: true }).click();
    await page.getByRole("button", { name: "Save config", exact: true }).click();
    await expect(page.getByText("Effective limit 40000 tokens").first()).toBeVisible();
    await expect(page.getByText("Effective limit 32000 tokens")).toBeVisible();
    await requestBudget.locator("..").getByRole("button", { name: "Clear override" }).click();
    await page.getByRole("button", { name: "Review changes", exact: true }).click();
    await page.getByRole("button", { name: "Save config", exact: true }).click();
    await expect(page.getByRole("status")).toContainText("Changes saved");
    await requestBudget.fill("100");
    await questionBudget.fill("101");
    await page.getByRole("button", { name: "Review changes", exact: true }).click();
    await page.getByRole("button", { name: "Save config", exact: true }).click();
    await expect(page.getByRole("alert")).toContainText("must not exceed");
    await page.getByRole("button", { name: "Refresh decision config" }).click();
    await confirmAction(page, "Discard changes");
    await expect(requestBudget).toHaveValue("");
    await expect(questionBudget).toHaveValue("");
    await page.route("**/control/api/config/decisions", async (route) => {
      if (route.request().method() === "PATCH") await route.fulfill({ status: 503, contentType: "application/json", body: JSON.stringify({ message: "Decision settings unavailable" }) });
      else await route.continue();
    });
    await page.getByRole("switch", { name: /Recall reranking/ }).click();
    await page.getByRole("button", { name: "Review changes", exact: true }).click();
    await page.getByRole("button", { name: "Save config", exact: true }).click();
    await expect(page.getByRole("alert")).toContainText("Decision settings unavailable");
    await expectPageContained(page);
    await page.screenshot({ path: testInfo.outputPath(`decisions-${width}-error.png`), fullPage: true });
    await page.getByRole("button", { name: "Refresh decision config" }).click();
    await confirmAction(page, "Discard changes");
    await expect(page.getByRole("switch", { name: /Recall reranking/ })).toHaveAttribute("aria-checked", "true");
  });
}

test("service settings persist multi-hop Recall across a portal reload", async ({ page, request }) => {
  const endpoint = new URL("/control/api/config/recall", controlURL).href;
  const key = "RECALL_MULTI_HOP_ENABLED";
  const headers = { Authorization: `Bearer ${token}` };
  async function readEffective(expectStored?: boolean) {
    const response = await request.get(endpoint, { headers });
    expect(response.ok()).toBe(true);
    const { data } = await response.json();
    expect(typeof data.effective.multi_hop_enabled).toBe("boolean");
    expect(data.invalid_stored_value).toBe(false);
    expect(data.items).toHaveLength(1);
    expect(data.items[0]).toMatchObject({ key, effective_value: String(data.effective.multi_hop_enabled) });
    if (expectStored !== undefined) {
      expect(data.effective.multi_hop_enabled).toBe(expectStored);
      expect(data.items[0].value).toBe(String(expectStored));
    }
    return data.effective.multi_hop_enabled as boolean;
  }
  const before = await readEffective(); // A missing row is an effective off, never a PATCH with "".
  try {
    await page.goto(controlURL);
    await page.getByLabel("Control token").fill(token);
    await page.getByRole("button", { name: "Unlock" }).click();
    await navigate(page, "Service settings");
    await page.getByRole("button", { name: /^Recall\b/ }).click();
    const toggle = page.getByRole("switch", { name: "Multi-hop Recall" });
    await expect(toggle).toHaveAttribute("aria-checked", String(before));
    await toggle.click();
    await page.getByRole("button", { name: "Review changes", exact: true }).click();
    await page.getByRole("button", { name: "Save config", exact: true }).click();
    await expect(page.getByRole("status")).toContainText("Changes saved");
    await readEffective(!before);
    await page.reload(); // The selected Recall tab and control session survive reload.
    await expect(toggle).toHaveAttribute("aria-checked", String(!before));
    await expectPageContained(page);
  } finally {
    const result = await request.patch(endpoint, { headers, data: { items: [{ key, value: String(before) }] } });
    expect(result.ok()).toBe(true);
    await readEffective(before);
  }
});
