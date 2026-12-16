import { randomUUID } from "node:crypto";
import { expect, test, type APIRequestContext, type Page } from "@playwright/test";
import { navigate } from "../tests-support/portal";

const controlUrl = requiredEnv("DENSE_MEM_CONTROL_URL").replace(/\/$/, "");
const controlToken = requiredEnv("DENSE_MEM_CONTROL_TOKEN");
const userUrl = requiredEnv("DENSE_MEM_USER_URL").replace(/\/$/, "");
const immutable = "public, max-age=31536000, immutable";

type Team = { id: string; name: string };

test("serves hashed portal assets compressed and immutable, and portal HTML revalidated and unframeable", async ({ request }) => {
  for (const portal of [
    { origin: controlUrl, index: "/", assetPath: /^\/assets\/[^/]+\.js$/, missing: "/assets/index-Missing0.js" },
    { origin: userUrl, index: "/ui/", assetPath: /^\/ui\/assets\/[^/]+\.js$/, missing: "/ui/assets/index-Missing0.js" },
  ]) {
    const html = await request.get(`${portal.origin}${portal.index}`);
    expect(html.status(), portal.index).toBe(200);
    expect(html.headers()["cache-control"], portal.index).toBe("no-cache");
    expect(html.headers()["x-frame-options"], portal.index).toBe("DENY");
    expect(html.headers()["content-security-policy"], portal.index).toBe("frame-ancestors 'none'");

    const script = (await html.text()).match(/<script\b[^>]*\bsrc="([^"]+\.js)"/)?.[1];
    expect(script, portal.index).toBeTruthy();
    const indexURL = new URL(`${portal.origin}${portal.index}`);
    const assetURL = new URL(script!, indexURL);
    expect(assetURL.origin, script).toBe(indexURL.origin);
    expect(assetURL.pathname, script).toMatch(portal.assetPath);
    const asset = await request.get(assetURL.href, { headers: { "Accept-Encoding": "gzip" } });
    expect(asset.status(), script).toBe(200);
    expect(asset.headers()["content-encoding"], script).toBe("gzip");
    expect(asset.headers()["cache-control"], script).toBe(immutable);

    const missing = await request.get(`${portal.origin}${portal.missing}`, { headers: { "Accept-Encoding": "gzip" } });
    expect(missing.status(), portal.missing).toBe(404);
    expect(missing.headers()["cache-control"] ?? "", portal.missing).not.toContain("immutable");
  }
});

test("renders lazy control sections in turn and offers Reload when a chunk fails", async ({ page }) => {
  await openControl(page, "/");
  await navigate(page, "Logs");
  await expect(page.getByRole("heading", { name: "Operation Logs", exact: true })).toBeVisible();
  await navigate(page, "IP bans");
  await expect(page.getByRole("heading", { name: "IP Bans", exact: true })).toBeVisible();

  // A fresh page re-imports every chunk; routing also bypasses the HTTP cache.
  const broken = await page.context().newPage();
  try {
    await broken.route(/\/assets\/LogsPanel-[^/]+\.js$/, (route) => route.abort());
    await broken.goto(`${controlUrl}/`);
    await expect(broken.getByRole("button", { name: "Sign out" })).toBeVisible();
    await navigate(broken, "Logs");
    await expect(broken.getByRole("heading", { name: "Panel unavailable", exact: true })).toBeVisible();
    await expect(broken.getByRole("button", { name: "Reload", exact: true })).toBeVisible();

    await broken.unrouteAll();
    await broken.getByRole("button", { name: "Reload", exact: true }).click();
    await expect(broken.getByRole("heading", { name: "Operation Logs", exact: true })).toBeVisible();
  } finally {
    await broken.close();
  }
});

test("opens a cookie session from one probe and keeps the form with Retry when the probe fails", async ({ page, request }) => {
  const team: Team = await control(request, "/teams", { name: `Audit sign-in ${randomUUID().slice(0, 8)}`, description: "" });
  try {
    const created: { api_key: string } = await control(request, `/teams/${team.id}/credentials`, { name: "Audit sign-in key", scopes: ["read"], role: "member", rate_limit: 60 });
    const secure = await request.patch(`${controlUrl}/control/api/config/sso`, { headers: { Authorization: `Bearer ${controlToken}` }, data: { items: [{ key: "SSO_COOKIE_SECURE", value: "false" }] } });
    expect(secure.status()).toBe(200);

    await page.goto(`${userUrl}/ui/`);
    await page.getByLabel("API key").fill(created.api_key);
    await page.getByRole("checkbox", { name: /7 days/i }).check();
    await page.getByRole("button", { name: "Sign in" }).click();
    await expect(page.getByLabel("Current workspace")).toHaveText(team.name);

    const sessionProbes: string[] = [];
    page.on("request", (sent) => {
      if (sent.method() === "GET" && new URL(sent.url()).pathname === "/ui/api/session") sessionProbes.push(sent.url());
    });
    await page.reload();
    await expect(page.getByLabel("Current workspace")).toHaveText(team.name);
    await page.waitForLoadState("networkidle");
    expect(sessionProbes).toHaveLength(1);
    await expect(page.getByLabel("API key")).toHaveCount(0);

    await page.route("**/ui/api/session", (route) => route.request().method() === "GET"
      ? route.fulfill({ status: 500, contentType: "application/json", body: JSON.stringify({ code: "INTERNAL_ERROR", message: "session store unavailable" }) })
      : route.fallback());
    await page.reload();
    await expect(page.getByRole("alert").filter({ hasText: "Could not check your sign-in" })).toBeVisible();
    await expect(page.getByLabel("API key")).toBeVisible();
    await page.unrouteAll();
    await page.getByRole("button", { name: "Retry", exact: true }).click();
    await expect(page.getByLabel("Current workspace")).toHaveText(team.name);
    await expect(page.getByRole("link",{ name:"Team",exact:true })).toHaveCount(0);
    const denied = await page.request.get(`${userUrl}/ui/api/team/credentials`);
    expect(denied.status()).toBe(403);
    await page.context().clearCookies();
    await page.getByRole("button",{name:"Refresh session"}).click();
    await expect(page.getByText(/Session expired/)).toBeVisible();
    await expect(page.getByLabel("Current workspace")).toHaveCount(0);
  } finally {
    await control(request, `/teams/${team.id}`, undefined, "DELETE");
  }
});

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
      const shown = await range.textContent();
      await next.click();
      await expect(range).not.toHaveText(shown!);
    }
    expect([...found].sort()).toEqual([...ips].sort());

    // Read the range only after the previous page has loaded.
    const last = await range.textContent();
    await page.getByRole("button", { name: "Previous", exact: true }).click();
    await expect(range).not.toHaveText(last!);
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
