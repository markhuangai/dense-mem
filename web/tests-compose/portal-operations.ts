import { execFileSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import { expect, type Page, test } from "@playwright/test";
import { expectPageContained, navigate } from "../tests-support/portal";

export const controlUrl = requiredEnv("DENSE_MEM_CONTROL_URL").replace(/\/$/, "");
export const controlToken = requiredEnv("DENSE_MEM_CONTROL_TOKEN");

export function bearer(token: string) {
  return {
    Authorization: `Bearer ${token}`,
    "Content-Type": "application/json",
  };
}

export function requiredEnv(name: string): string {
  const value = process.env[name];
  if (!value) {
    throw new Error(`${name} is required for compose e2e`);
  }
  return value;
}

export async function openControlPanel(page: Page) {
  await page.goto(`${controlUrl}/`);
  await page.getByLabel("Control token").fill(controlToken);
  await page.getByRole("button", { name: "Unlock" }).click();
  await expect(page.getByRole("heading", { name: "Teams" })).toBeVisible();
}

test("control Logs renders and inspects a source-less record", async ({ page }) => {
  const id = randomUUID();
  const message = "source-less operation log fixture " + id;
  const operationLogSQL = (sql: string) => {
    execFileSync("docker", ["compose", "-p", requiredEnv("DENSE_MEM_E2E_COMPOSE_PROJECT"), "-f", requiredEnv("DENSE_MEM_E2E_COMPOSE_FILE"),
      "exec", "-T", "postgres", "sh", "-ec", 'psql -X -q -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"',
    ], { input: `BEGIN; SET LOCAL app.tx_mode='system'; ${sql}; COMMIT;`, stdio: "pipe" });
  };
  operationLogSQL(`INSERT INTO public.operation_logs(id,severity,severity_rank,message,correlation_id,error)
    VALUES ('${id}','INFO',20,'${message}','${id}','Search_Error%${id}')`);
  try {
    await openControlPanel(page);
    await navigate(page, "Logs");
    await page.getByRole("button", { name: "Filters", exact: true }).click();
    await page.getByLabel("Correlation ID").fill(id);
    await page.getByRole("button", { name: "Apply filters" }).click();
    const keyword = page.getByLabel("Search log messages");
    await page.route("**/control/api/logs?**", route=>route.abort(),{times:1});
    await keyword.fill(id);
    await keyword.press("Enter");
    await page.getByRole("button",{name:"Retry",exact:true}).click();
    await expect(page.getByRole("row").filter({hasText:message})).toHaveCount(1);
    await keyword.fill("no-match-" + id);
    await keyword.press("Enter");
    await expect(page.getByText(/No matching logs/)).toBeVisible();
    for (const term of ["error%" + id, message.slice(1).toUpperCase()]) {
      await keyword.fill(term);
      await keyword.press("Enter");
      await expect(page.getByRole("row").filter({ hasText: message })).toBeVisible();
      expect(page.url()).not.toContain(encodeURIComponent(term));
    }
    const row = page.getByRole("row").filter({ hasText: message });
    await expect(row).toHaveCount(1);
    await expect(row.getByText("Not recorded", { exact: true })).toBeVisible();
    await row.getByRole("button", { name: `Inspect log ${message}`, exact: true }).press("Enter");
    await page.getByText("Raw log", { exact: true }).click();
    const raw = page.getByLabel(`Raw log body ${message}`, { exact: true });
    await expect(raw).toBeVisible();
    const record = JSON.parse((await raw.textContent())!);
    expect(record.id).toBe(id);
    expect(record).not.toHaveProperty("source");
    if (await page.locator(".contextual-sheet").isVisible()) await page.keyboard.press("Escape");
    await expect(page.locator(".contextual-sheet")).toBeHidden();
    await expect(row.getByRole("button",{name:/Inspect log/})).toBeFocused();
    await expect(page.getByRole("heading", { name: "Operation Logs", exact: true })).toBeVisible();
    await expectPageContained(page);
  } finally {
    operationLogSQL(`DELETE FROM public.operation_logs WHERE id='${id}' AND correlation_id='${id}'`);
  }
});

test("two operators change independent settings and review literal model prices", async ({ page, browser, request }) => {
  const other = await browser.newPage();
  const headers = bearer(controlToken);
  const url = (section: string) => `${controlUrl}/control/api/config/${section}`;
  const original = new Map<string, {key:string;value:string}[]>();
  for (const section of ["operation-logs", "audit-logs", "telemetry-pricing"]) {
    const response = await request.get(url(section), {headers});
    expect(response.ok()).toBe(true);
    original.set(section, (await response.json()).data.items.map(({key,value}:{key:string;value:string}) => ({key,value})));
  }
  async function commit(target: Page) {
    await target.getByRole("button", {name:"Review changes"}).click();
    const patch = target.waitForResponse(r => r.request().method() === "PATCH" && r.url().includes("/config/"));
    await target.getByRole("button", {name:"Save config"}).click();
    const saved = await patch;
    expect(saved.ok()).toBe(true);
    await expect(target.getByRole("dialog", { name: "Review changes" })).toBeHidden();
    await expect(target.getByText("Changes saved")).toBeVisible();
    return saved.request().postDataJSON().items;
  }
  try {
    for (const target of [page, other]) {
      await openControlPanel(target);
      await navigate(target, "Logs");
      await target.getByRole("button", {name:"Log retention"}).click();
    }
    const days = page.getByLabel("Retention days", {exact:true});
    await days.fill("366");
    await expect(page.getByRole("button", {name:"Review changes"})).toBeDisabled();
    await days.fill("47");
    await other.getByLabel("Storage threshold (MiB)").fill("2048");
    expect(await commit(other)).toEqual([{key:"OPERATION_LOG_MAX_MIB",value:"2048"}]);
    expect(await commit(page)).toEqual([{key:"OPERATION_LOG_RETENTION_DAYS",value:"47"}]);
    for (const target of [page, other]) {
      await target.reload();
      await target.getByRole("button", {name:"Log retention"}).click();
      await expect(target.getByLabel("Retention days", {exact:true})).toHaveValue("47");
      await expect(target.getByLabel("Storage threshold (MiB)")).toHaveValue("2048");
    }
    await days.clear();
    expect(await commit(page)).toEqual([{key:"OPERATION_LOG_RETENTION_DAYS",value:""}]);
    await page.getByRole("button", { name: "Close details panel" }).click();
    await expect(page.locator(".contextual-sheet")).toBeHidden();
    await navigate(page,"Service settings");
    await page.getByRole("button", {name: /^Audit log retention/}).click();
    const auditDays = page.getByLabel("Audit retention days");
    await expect(page.getByText("Effective · 30 days")).toBeVisible();
    await auditDays.fill("0");
    await expect(page.getByRole("button", {name:"Review changes"})).toBeDisabled();
    await auditDays.fill("90");
    expect(await commit(page)).toEqual([{key:"AUDIT_LOG_RETENTION_DAYS",value:"90"}]);
    await page.reload();
    await expect(auditDays).toHaveValue("90");
    const operation = await request.get(url("operation-logs"), {headers});
    expect((await operation.json()).data.effective.retention_days).toBe(30);
    await auditDays.clear();
    expect(await commit(page)).toEqual([{key:"AUDIT_LOG_RETENTION_DAYS",value:""}]);
    await expect(auditDays).toHaveValue("30");
    await page.getByRole("button", { name: "Close details panel" }).click();
    await expect(page.locator(".contextual-sheet")).toBeHidden();
    await page.getByRole("button",{name:/^Model pricing/}).click();
    const add = page.getByRole("button",{name:"Add model"});
    const review = page.getByRole("button",{name:"Review changes"});
    await add.click();
    await page.getByLabel("Model name").last().fill("workspace-fixture");
    await page.getByLabel("Input rate").last().fill("0");
    await expect(review).toBeDisabled();
    await page.getByLabel("Output rate").last().fill("2");
    await commit(page);
    await page.reload();
    await expect(page.getByLabel("Input rate").last()).toHaveValue("0");
    await add.click();
    await page.getByLabel("Model name").last().fill("workspace-fixture");
    await page.getByLabel("Input rate").last().fill("1");
    await page.getByLabel("Output rate").last().fill("1");
    await expect(review).toBeDisabled();
    await expect(page.getByText(/combination must be unique/)).toBeVisible();
  } finally {
    await other.close();
    for (const [section,items] of original) expect((await request.patch(url(section), {headers,data:{items}})).ok()).toBe(true);
  }
});
