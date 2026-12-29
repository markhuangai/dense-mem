import AxeBuilder from "@axe-core/playwright";
import { expect, type Page } from "@playwright/test";

export function trackRetiredTelemetry(page: Page) {
  let reads = 0;
  page.on("request", (request) => {
    if (new URL(request.url()).pathname === "/control/api/telemetry") reads++;
  });
  return () => expect(reads, "retired Control telemetry requests").toBe(0);
}

export async function openNavigation(page: Page) {
  await expect(page.locator(".app-shell")).toBeVisible();
  const trigger = page.getByLabel("Open navigation", { exact: true });
  await expect(page.locator('.mobile-navigation[data-state="closed"]')).toBeHidden();
  if (await trigger.isVisible() && !await page.locator(".mobile-navigation").isVisible()) await trigger.click();
}

export async function navigate(page: Page, name: string | RegExp) {
  if (await page.locator(".contextual-sheet").isVisible()) await page.keyboard.press("Escape");
  await expect(page.locator(".contextual-sheet")).toBeHidden();
  if (typeof name === "string" && ["Overview", "Credentials", "Remember history", "Evidence conflicts", "Team settings"].includes(name)) {
    if (!await page.locator(".team-pages").isVisible()) {
      if (!await page.locator(".team-directory").isVisible()) await navigate(page, "All teams");
      await page.locator(".team-directory-card").first().click();
    }
    await page.locator(".team-pages").getByRole("link", { name, exact: true }).click();
    return;
  }
  await openNavigation(page);
  await page.getByRole("link", { name, exact: true }).click();
}

export async function confirmAction(page: Page, name: string) {
  const dialog = page.getByRole("alertdialog");
  await expect(dialog).toBeVisible();
  await dialog.getByRole("button", { name, exact: true }).click();
  await expect(dialog).toBeHidden();
}

export async function expectPageContained(page: Page) {
  const geometry = await page.evaluate(() => ({ viewport: Math.min(innerWidth, document.documentElement.clientWidth), document: Math.max(document.documentElement.scrollWidth, document.body.scrollWidth) }));
  expect(geometry.document).toBeLessThanOrEqual(geometry.viewport + 1);
  for (const table of await page.locator(".table-wrap").all()) {
    if (!await table.isVisible()) continue;
    expect(await table.evaluate((element) => getComputedStyle(element).overflowX)).toBe("auto");
  }
}

export async function expectPortalAccessible(page: Page, view: string) {
  await page.evaluate(async () => {
    await document.fonts.ready;
    const transitions = document.getAnimations().filter((animation) =>
      animation.playState === "running" && Number.isFinite(animation.effect?.getComputedTiming().endTime));
    await Promise.allSettled(transitions.map((animation) => animation.finished));
  });
  const { violations } = await new AxeBuilder({ page }).withTags(["wcag2a", "wcag2aa", "wcag21aa"]).analyze();
  expect(violations.map(({ id, nodes }) => ({
    id, elements: nodes.map(({ target, failureSummary }) => ({ target, failureSummary })),
  })), view).toEqual([]);
}

export async function expectCompactNumberField(page: Page, name: string) {
  const field = page.getByLabel(name, { exact: true });
  await expect(field).toBeVisible();
  const geometry = await field.evaluate((element) => {
    const input = element.getBoundingClientRect();
    const row = element.closest(".setting-row")!.getBoundingClientRect();
    return { width: input.width, left: input.left, right: input.right, rowLeft: row.left, rowRight: row.right };
  });
  expect(geometry.width).toBeGreaterThanOrEqual(80);
  expect(geometry.width).toBeLessThanOrEqual(136);
  expect(geometry.left).toBeGreaterThanOrEqual(geometry.rowLeft);
  expect(geometry.right).toBeLessThanOrEqual(geometry.rowRight + 1);
}

export async function expectConflictCardsContained(page: Page) {
  const cards = page.locator(".evidence-conflict-card");
  expect(await cards.count()).toBeGreaterThanOrEqual(2);
  const boxes = await cards.evaluateAll((elements) => elements.map((element) => {
    const card = element.getBoundingClientRect();
    return { left: card.left, right: card.right, top: card.top, bottom: card.bottom,
      containsContent: Array.from(element.children).every((child) => {
        const content = child.getBoundingClientRect();
        return content.top >= card.top && content.bottom <= card.bottom + 1 && content.left >= card.left && content.right <= card.right + 1;
      }),
    };
  }));
  for (const [index, box] of boxes.entries()) {
    expect(box.containsContent).toBe(true);
    for (const other of boxes.slice(index + 1)) {
      expect(Math.min(box.right, other.right) <= Math.max(box.left, other.left) || Math.min(box.bottom, other.bottom) <= Math.max(box.top, other.top)).toBe(true);
    }
  }
  const pagination = await page.getByLabel("Evidence conflict page navigation").boundingBox();
  expect(pagination!.y).toBeGreaterThanOrEqual(Math.max(...boxes.map((box) => box.bottom)));
  await cards.first().focus();
  await expect(cards.first()).toBeFocused();
}

export async function checkWorkspaceNavigation(page: Page, control: boolean) {
  await openNavigation(page);
  const links = page.locator(".rail-tabs:visible a");
  await expect(links.locator("xpath=self::*[@aria-current='page']")).toHaveCount(1);
  const paths = await links.evaluateAll(elements => elements.map(el => el.getAttribute("href")));
  expect(new Set(paths).size).toBe(paths.length);
  await expect(page.getByRole("link", { name:"IP bans",exact:true })).toHaveCount(control ? 1 : 0);
  if (control) await expect(page.locator(".nav-group:visible").filter({hasText:"Administration"}).getByRole("link",{name:"IP bans"})).toHaveCount(1);
  if (await page.locator(".mobile-navigation").isVisible()) await page.keyboard.press("Escape");
  await page.getByRole("button",{name:"Command",exact:true}).click();
  const commands = page.getByRole("listbox",{name:"Commands"}).getByRole("option");
  await expect(commands.first()).toBeVisible();
  const ids = await commands.evaluateAll(elements=>elements.map(el=>el.id));
  expect(new Set(ids).size).toBe(ids.length);
  await expect(commands.filter({hasText:"IP bans"})).toHaveCount(control ? 1 : 0);
  await page.keyboard.press("Escape");
}
