import { execFileSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import { expect, test } from "@playwright/test";
import { navigate } from "../tests-support/portal";

const control = process.env.DENSE_MEM_CONTROL_URL!.replace(/\/$/, "");
const token = process.env.DENSE_MEM_CONTROL_TOKEN!;
const project = process.env.DENSE_MEM_E2E_COMPOSE_PROJECT!;
const compose = process.env.DENSE_MEM_E2E_COMPOSE_FILE!;

function setFault(enabled: boolean) {
  const sql = enabled
    ? `CREATE OR REPLACE FUNCTION public.dense_mem_e2e_browser_log_fault() RETURNS trigger LANGUAGE plpgsql AS $$
       BEGIN RAISE EXCEPTION 'operation log browser fault'; END $$;
       CREATE TRIGGER dense_mem_e2e_browser_log_fault BEFORE INSERT ON operation_logs
       FOR EACH ROW EXECUTE FUNCTION public.dense_mem_e2e_browser_log_fault();`
    : `DROP TRIGGER IF EXISTS dense_mem_e2e_browser_log_fault ON operation_logs;
       DROP FUNCTION IF EXISTS public.dense_mem_e2e_browser_log_fault();`;
  execFileSync("docker", ["compose", "-p", project, "-f", compose, "exec", "-T", "postgres",
    "sh", "-ec", 'psql -X -q -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "$1"',
    "browser-fault", sql], { stdio: "pipe" });
}

test("shows saved logs and warns while the writer fails", async ({ page, request }) => {
  const correlation = randomUUID();
  const seeded = await request.get(`${control}/control/api/session`, {
    headers: { "X-Control-Portal-Token": token, "X-Correlation-ID": correlation },
  });
  expect(seeded.ok()).toBeTruthy();
  const flush = await request.get(`${control}/control/api/logs?correlation_id=${correlation}`, {
    headers: { "X-Control-Portal-Token": token },
  });
  expect(flush.ok()).toBeTruthy();
  const savedTotal: number = (await flush.json()).pagination.total;
  expect(savedTotal).toBeGreaterThan(0);

  await page.goto(control);
  await page.getByLabel("Control token").fill(token);
  await page.getByRole("button", { name: "Unlock" }).click();
  await navigate(page, "Logs");
  try {
    setFault(true);
    await request.get(`${control}/control/api/session`, { headers: { "X-Control-Portal-Token": token } });
    await expect.poll(async () => (await request.get(`${control}/control/api/logs?allow_persisted=true&correlation_id=${correlation}`, {
      headers: { "X-Control-Portal-Token": token },
    })).json()).toMatchObject({ recent_events_may_be_missing: true });
    await page.getByRole("button", { name: "Filters", exact: true }).click();
    await page.getByLabel("Correlation ID").fill(correlation);
    await page.getByRole("button", { name: "Apply filters" }).click();
    await expect(page.getByText("Recent events may be missing.")).toBeVisible();
    await expect(page.getByText(correlation).first()).toBeVisible();
    await expect(page.getByText(`1-${Math.min(100, savedTotal)} of ${savedTotal}`, { exact: true })).toBeVisible();
    await page.getByRole("button", { name: "Filters", exact: true }).click();
    await page.getByLabel("Correlation ID").fill(randomUUID());
    await page.getByRole("button", { name: "Apply filters" }).click();
    await expect(page.getByText(/No matching logs/)).toBeVisible();
    await expect(page.getByText("0-0 of 0", { exact: true })).toBeVisible();
    await expect(page.getByText("Recent events may be missing.")).toBeVisible();
  } finally {
    setFault(false);
  }
  await expect.poll(async () => {
    await page.getByRole("button", { name: "Refresh logs" }).click();
    return page.getByText("Recent events may be missing.").count();
  }).toBe(0);
});
