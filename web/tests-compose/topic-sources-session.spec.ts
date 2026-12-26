import { randomUUID } from "node:crypto";
import { appendFileSync, readFileSync } from "node:fs";

import { expect, test, type BrowserContext, type Page, type Route } from "@playwright/test";

import { navigate, openNavigation } from "../tests-support/portal";

const userURL = process.env.DENSE_MEM_USER_URL!.replace(/\/$/, "");
const sourcesPath = "/ui/api/topics/sources";

async function topicManager(context: BrowserContext) {
  const handoff = process.env.DENSE_MEM_E2E_OAUTH_SECRET_FILE!;
  const secrets = new Map(readFileSync(handoff, "utf8").trimEnd().split("\n")
    .map((line) => line.split("\t")).map(([name, value]) => [name, value]));
  const teamID = process.env.DENSE_MEM_E2E_TOPIC_SOURCES_TEAM_ID;
  const session = secrets.get("topics-session");
  const csrf = secrets.get("topics-csrf");
  const key = secrets.get("topics-api-key");
  if (!teamID || !session || !csrf || !key) throw new Error("Topic Sources browser credentials are missing");
  await context.addCookies([
    { name: "dense_mem_sso_session", value: session, url: userURL, httpOnly: true, sameSite: "Lax" },
    { name: "dense_mem_sso_csrf", value: csrf, url: userURL, sameSite: "Lax" },
  ]);
  const sso = await context.request.get(`${userURL}/ui/api/session`);
  expect(sso.status()).toBe(200);
  const { data } = await sso.json();
  expect(data).toMatchObject({ team: { id: teamID }, membership: { role: "manager" }, credential: null });
  return { handoff, key, csrf, teamID, teams: data.teams as { team: { id: string; name: string } }[] };
}

test("Topic Sources keeps pagination usable while a previous authentication mode still has a response pending", async ({ context, page }) => {
  const { handoff, key, teamID } = await topicManager(context);

  await page.goto(`${userURL}/ui/`);
  await navigate(page, "Topics");
  const firstResponse = page.waitForResponse((response) => new URL(response.url()).pathname === sourcesPath);
  await page.getByRole("tab", { name: "Sources" }).click();
  const first = await firstResponse;
  expect(first.status()).toBe(200);
  const initial = (await first.json()).data;
  expect(initial.sources).toHaveLength(50);
  expect(initial.next_cursor).toBeTruthy();
  const loadMore = page.getByRole("button", { name: "Load more sources" });
  await expect(loadMore).toBeEnabled();

  let holdResponse!: () => void;
  const held = new Promise<void>((resolve) => { holdResponse = resolve; });
  let reachedFixture!: () => void;
  const received = new Promise<void>((resolve) => { reachedFixture = resolve; });
  const stale = (url: URL) => url.pathname === sourcesPath && url.searchParams.get("q") === "unmatched-prior-inspection";
  await page.route(stale, async (route) => {
    const response = await route.fetch();
    expect(response.status()).toBe(200);
    expect((await response.json()).data.sources).toEqual([]);
    reachedFixture();
    await held;
    await route.fulfill({ response });
  }, { times: 1 });

  try {
    await page.getByLabel("Source text or ID").fill("unmatched-prior-inspection");
    await page.getByRole("button", { name: "Inspect sources" }).click();
    await received;
    await expect(loadMore).toBeDisabled();
    const rotate = await context.request.post(`${userURL}/ui/api/session`, {
      headers: { Authorization: `Bearer ${key}` },
      data: { remember: false },
    });
    expect(rotate.status()).toBe(200);
    const setCookies = rotate.headersArray().filter(({ name }) => name.toLowerCase() === "set-cookie");
    for (const { value } of setCookies) {
      const cookie = /^dense_mem_ui_(?:session|csrf)=([^;]+)/.exec(value);
      if (cookie) appendFileSync(handoff, `playwright\t${cookie[1]}\n`);
    }
    const rotated = await context.request.get(`${userURL}/ui/api/session`);
    expect(rotated.status()).toBe(200);
    expect((await rotated.json()).data).toMatchObject({
      team: { id: teamID }, membership: { role: "manager" }, credential: { id: expect.any(String) },
    });
    const refreshed = page.waitForResponse((response) => new URL(response.url()).pathname === "/ui/api/session");
    await page.getByRole("button", { name: "Refresh session" }).click();
    expect((await refreshed).status()).toBe(200);

    await expect(loadMore).toBeEnabled();
    const nextPage = page.waitForResponse((response) => {
      const url = new URL(response.url());
      return url.pathname === sourcesPath && url.searchParams.get("cursor") === initial.next_cursor &&
        url.searchParams.get("q") === "";
    });
    await loadMore.click();
    expect((await nextPage).status()).toBe(200);
    await expect(page.getByText(/^Pagination fixture row /)).toHaveCount(52);
    const staleFinished = page.waitForResponse((response) => stale(new URL(response.url())));
    holdResponse();
    expect((await staleFinished).status()).toBe(200);
    await page.evaluate(() => new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))));
    await expect(page.getByText(/^Pagination fixture row /)).toHaveCount(52);

    await page.getByLabel("Source text or ID").fill("filtered");
    await page.getByRole("button", { name: "Inspect sources" }).click();
    await expect(loadMore).toBeEnabled();
    await loadMore.click();
    await expect(page.getByText(/^Pagination fixture row /)).toHaveCount(26);
    await expect(page.getByText(/^Pagination fixture row .+ filtered$/)).toHaveCount(26);
    await expect(loadMore).toHaveCount(0);
  } finally {
    holdResponse();
  }
});

async function pendingSwitch(tab: Page, teamID: string) {
  const { promise, resolve } = Promise.withResolvers<Route>();
  await tab.route("**/ui/api/sso/team", resolve, { times: 1 });
  await openNavigation(tab);
  await tab.getByRole("button", { name: "Choose team" }).click();
  await tab.getByLabel("Find a team").fill(teamID);
  await tab.locator(".workspace-options").getByRole("button").click();
  return promise;
}

async function commitSwitch(route: Route) {
  const response = await route.fetch();
  expect(response.status()).toBe(200);
  expect((await response.json()).data.team.id).toBe(route.request().postDataJSON().team_id);
  return () => route.fulfill({ response });
}

test("Topic History rejects a publication fetched between two overlapping SSO team switches", async ({ context, page }) => {
  const { csrf, teamID, teams } = await topicManager(context);
  const first = teams.find(({ team }) => team.id === teamID)!.team;
  const other = teams.find(({ team }) => team.id !== teamID)!.team;
  const headers = { "X-Dense-Mem-CSRF": csrf };
  async function select(id: string) {
    const result = await context.request.post(userURL + "/ui/api/sso/team", { headers, data: { team_id: id } });
    expect(result.status()).toBe(200);
  }
  async function publish(reason: string) {
    const saved = await context.request.post(userURL + "/ui/api/topics/edits", { headers, data: {
      operation_key: randomUUID(), reason, edits: [{ action: "define", kind: "topic", expected_version: 0,
        definition: { key: randomUUID(), label: reason, description: "History isolation" } }],
    } });
    expect(saved.status()).toBe(200);
  }

  // Start one picker in each team, sharing the same SSO cookie.
  const original = "First team " + randomUUID();
  await publish(original);
  const fromFirst = await context.newPage();
  await fromFirst.goto(userURL + "/ui/");
  await expect(fromFirst.getByLabel("Current workspace")).toHaveText(first.name);
  await select(other.id);
  const reason = "Other team " + randomUUID();
  await publish(reason);
  const fromOther = await context.newPage();
  await fromOther.goto(userURL + "/ui/");
  await expect(fromOther.getByLabel("Current workspace")).toHaveText(other.name);
  await select(first.id);

  // The reader opens after both clicks but before either POST reaches the service.
  const away = await pendingSwitch(fromFirst, other.id);
  const back = await pendingSwitch(fromOther, first.id);
  await page.goto(userURL + "/ui/");
  await expect(page.getByLabel("Current workspace")).toHaveText(first.name);
  await navigate(page, "Topics");
  await expect(page.getByRole("tab", { name: "History" })).toBeEnabled();
  const publication = Promise.withResolvers<Route>();
  await page.route("**/ui/api/topics/publications?**", publication.resolve, { times: 1 });
  const drafts = page.waitForResponse("**/ui/api/topics/drafts?**");
  await page.getByRole("tab", { name: "History" }).click();
  expect((await drafts).headers()["x-dense-mem-team-id"]).toBe(first.id);

  // Commit both switches, withholding their acknowledgments from the tabs.
  // Only the publication list was served from the other workspace.
  const acknowledgeAway = await commitSwitch(away);
  const route = await publication.promise;
  const response = await route.fetch();
  expect(response.status()).toBe(200);
  expect(response.headers()["x-dense-mem-team-id"]).toBe(other.id);
  expect((await response.json()).data.publications.some((item: { reason: string }) => item.reason === reason)).toBe(true);
  const acknowledgeBack = await commitSwitch(back);
  await route.fulfill({ response });
  const wrongRevision = page.getByRole("button", { name: new RegExp(reason) });
  const warning = page.getByRole("alert").filter({ hasText: "Workspace changed" });
  await expect(warning.or(wrongRevision)).toBeVisible();
  await expect(page.getByLabel("Current workspace")).toHaveText(first.name);
  await expect(wrongRevision).toHaveCount(0);
  await expect(warning).toBeVisible();
  await Promise.all([acknowledgeAway(), acknowledgeBack()]);
  await expect(fromFirst.getByLabel("Current workspace")).toHaveText(other.name);
  await expect(fromOther.getByLabel("Current workspace")).toHaveText(first.name);
  await page.getByRole("button", { name: "Refresh session" }).click();
  await expect(warning).toHaveCount(0);
  await page.getByRole("tab", { name: "History" }).click();
  const ownRevision = page.getByRole("button", { name: new RegExp(original) });
  await expect(ownRevision).toBeVisible();
  await expect(wrongRevision).toHaveCount(0);

  // A refused selection in another tab leaves this workspace intact.
  await page.getByRole("tab", { name: "Catalog" }).click();
  const refused = await pendingSwitch(fromOther, other.id);
  const denied = await refused.fetch({ postData: { team_id: process.env.DENSE_MEM_E2E_OAUTH_THIRD_TEAM_ID } });
  expect(denied.status()).toBe(403);
  const checked = fromOther.waitForResponse("**/ui/api/session");
  await refused.fulfill({ response: denied });
  expect((await (await checked).json()).data.team.id).toBe(first.id);
  await page.getByRole("tab", { name: "History" }).click();
  await expect(ownRevision).toBeVisible();
  await expect(wrongRevision).toHaveCount(0);
});
