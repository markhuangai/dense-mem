import { appendFileSync, readFileSync } from "node:fs";

import { expect, test } from "@playwright/test";

import { navigate } from "../tests-support/portal";

const userURL = process.env.DENSE_MEM_USER_URL!.replace(/\/$/, "");
const sourcesPath = "/ui/api/topics/sources";

test("Topic Sources keeps pagination usable while a previous authentication mode still has a response pending", async ({ context, page }) => {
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
  expect((await sso.json()).data).toMatchObject({ team: { id: teamID }, membership: { role: "manager" }, credential: null });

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
