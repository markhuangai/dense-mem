import { randomUUID } from "node:crypto";
import { expect, test, type APIRequestContext, type Page } from "@playwright/test";
import { navigate } from "../tests-support/portal";

const controlUrl = requiredEnv("DENSE_MEM_CONTROL_URL").replace(/\/$/, "");
const controlToken = requiredEnv("DENSE_MEM_CONTROL_TOKEN");

type Team = { id: string; name: string };

test("lists every credential and every team beyond the first page", async ({ page, request }) => {
  const prefix = `Audit lists ${randomUUID().slice(0, 8)}`;
  const teams: Team[] = [];
  try {
    for (let index = 1; index <= 21; index += 1) {
      teams.push(await control(request, "/teams", { name: `${prefix} ${String(index).padStart(2, "0")}`, description: "" }));
    }
    const last = teams.at(-1)!;
    const names: string[] = [];
    for (let index = 1; index <= 21; index += 1) {
      const name = `${prefix} key ${String(index).padStart(2, "0")}`;
      await control(request, `/teams/${last.id}/credentials`, { name, scopes: ["read"], role: "member", rate_limit: 60 });
      names.push(name);
    }

    await openControl(page, `/?section=teams&team_id=${last.id}&team_tab=credentials`);
    const credentials = page.getByRole("heading", { name: "Credentials", exact: true }).locator("..").locator("..");
    await expect(credentials).toContainText("21");
    for (const name of names) await expect(page.getByLabel(`Credential name ${name}`)).toBeVisible();

    await navigate(page, "Recall feedback");
    await expect(page.getByRole("heading", { name: "Recall Feedback", exact: true })).toBeVisible();
    const teamFilter = page.locator("select").filter({ has: page.locator(`option[value="${last.id}"]`) });
    await expect(teamFilter).toHaveCount(1);
    await teamFilter.selectOption(last.id);
    await expect(teamFilter).toHaveValue(last.id);
  } finally {
    for (const team of teams) await control(request, `/teams/${team.id}`, undefined, "DELETE");
  }
});

test("shows credentials as unavailable on Overview when the load fails", async ({ page, request }) => {
  const team: Team = await control(request, "/teams", { name: `Audit overview ${randomUUID().slice(0, 8)}`, description: "" });
  try {
    await page.route(`**/control/api/teams/${team.id}/credentials**`, (route) => route.request().method() === "GET"
      ? route.fulfill({ status: 503, contentType: "application/json", body: JSON.stringify({ code: "SERVICE_UNAVAILABLE", message: "credentials unavailable" }) })
      : route.fallback());
    await openControl(page, `/?section=teams&team_id=${team.id}&team_tab=overview`);
    const summary = page.getByLabel("Summary", { exact: true });
    await expect(summary).toContainText("Credentials unavailable");
    await expect(summary).not.toContainText("0 managers");
  } finally {
    await control(request, `/teams/${team.id}`, undefined, "DELETE");
  }
});

test("pages IP bans and keeps the page when a page load fails", async ({ page, request }, testInfo) => {
  const base = testInfo.project.name === "mobile" ? 101 : 1;
  const ips = Array.from({ length: 21 }, (_, index) => `203.0.113.${base + index}`);
  try {
    for (const ip of ips) await control(request, "/security/bans", { ip, reason: "portal audit paging" });
    await openControl(page, "/?section=security");
    const range = page.getByText(/^\d+-\d+ of \d+$/);
    await expect(range).toBeVisible();
    const total = Number((await range.textContent())!.split(" of ")[1]);
    expect(total).toBeGreaterThanOrEqual(21);
    await expect(range).toHaveText(`1-20 of ${total}`);

    const found = new Set<string>();
    for (;;) {
      for (const ip of ips) if (await page.getByRole("cell", { name: ip, exact: true }).count()) found.add(ip);
      const next = page.getByRole("button", { name: "Next", exact: true });
      if (await next.isDisabled()) break;
      await next.click();
      await expect(range).not.toHaveText(`1-20 of ${total}`);
    }
    expect([...found].sort()).toEqual([...ips].sort());

    await page.getByRole("button", { name: "Previous", exact: true }).click();
    const before = await range.textContent();
    await page.route("**/control/api/security/bans?**", (route) => route.request().method() === "GET"
      ? route.fulfill({ status: 500, contentType: "application/json", body: JSON.stringify({ code: "INTERNAL_ERROR", message: "ban list unavailable" }) })
      : route.fallback());
    await page.getByRole("button", { name: "Next", exact: true }).click();
    await expect(page.getByRole("alert")).toBeVisible();
    await expect(range).toHaveText(before!);
  } finally {
    for (const ip of ips) await request.delete(`${controlUrl}/control/api/security/bans/${ip}`, { headers: { Authorization: `Bearer ${controlToken}` } });
  }
});

async function openControl(page: Page, path: string) {
  await page.goto(`${controlUrl}${path}`);
  await page.getByLabel("Control token").fill(controlToken);
  await page.getByRole("button", { name: "Unlock" }).click();
  await expect(page.getByRole("button", { name: "Sign out" })).toBeVisible();
}

async function control(request: APIRequestContext, path: string, data?: unknown, method = data ? "POST" : "GET") {
  const response = await request.fetch(`${controlUrl}/control/api${path}`, { method, headers: { Authorization: `Bearer ${controlToken}` }, ...(data ? { data } : {}) });
  expect(response.ok(), `${method} ${path}: ${response.status()}`).toBeTruthy();
  return (await response.json()).data;
}

function requiredEnv(name: string): string {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is required for compose e2e`);
  return value;
}
