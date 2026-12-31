import { execFileSync, spawnSync } from "node:child_process";
import { readFile, writeFile } from "node:fs/promises";
import { createServer, request as proxyRequest, type Server } from "node:http";
import { expect, test, devices, type BrowserContext, type Page, type Response } from "@playwright/test";
import { confirmAction, expectPageContained, expectPortalAccessible, navigate } from "../tests-support/portal";
import type { TransferHistoryEntry, TransferJob, TransferPrivacyOperation, TransferReview } from "../src/team-transfer-api-types";

test.use({ trace: "off", actionTimeout: 30000 });
test.setTimeout(10 * 60000);
const proxies: Server[] = [];
let aControl: string;
let bControl: string;
const aToken = required("DENSE_MEM_CONTROL_TOKEN");
const bToken = required("DENSE_MEM_E2E_TRANSFER_B_CONTROL_TOKEN");
const project = required("DENSE_MEM_E2E_COMPOSE_PROJECT");
const fixturePath = "/results/team-transfer-private.json";
const aURL = required("DENSE_MEM_USER_URL");
const bURL = required("DENSE_MEM_E2E_TRANSFER_B_USER_URL");
const waitForWorker = { timeout: 90000, intervals: [500, 1000, 2000] };

test.beforeAll(async () => {
  // Loopback gives each real browser a secure context for Web Crypto without changing the transfer TLS path.
  aControl = await loopback(required("DENSE_MEM_CONTROL_URL"));
  bControl = await loopback(required("DENSE_MEM_E2E_TRANSFER_B_CONTROL_URL"));
});

test.afterAll(async () => {
  for (const proxy of proxies) {
    proxy.closeAllConnections();
    await new Promise<void>((resolve, reject) => proxy.close((err) => err ? reject(err) : resolve()));
  }
});

test("reviewed portal move resumes the interrupted part with both portals closed", async ({ browser, context, page }, testInfo) => {
  const fixture = JSON.parse(await readFile(fixturePath, "utf8"));
  const data = fixture.fixtures[testInfo.project.name];
  if (!data) throw new Error("transfer fixture does not match the selected browser project");
  const mobile = testInfo.project.name === "mobile";
  const desktop = fixture.fixtures.chromium;
  const forbidden = [aToken, bToken, data.ownerA.api_key, data.ownerB.api_key, data.retired.api_key, data.expired.api_key, data.existingKey.api_key,
    desktop.cancel.api_key, desktop.cancel.content, desktop.erasure.api_key, desktop.erasure.content,
    ...data.records.map((record: { sentinel: string }) => record.sentinel)];
  const responses: Promise<void>[] = [];
  let trafficError: unknown;
  const inspectTraffic = (response: Response) => {
    if (!new URL(response.url()).pathname.startsWith("/control/api/team-transfers/")) return;
    responses.push((async () => {
      const text = await response.text();
      if (forbidden.some((value) => text.includes(value))) throw new Error("transfer browser response contains private payload or operational credentials");
      if (/["'](?:manifest|authority_version|actor|key_hash|key_prefix|spans)["']\s*:/.test(text)) throw new Error("transfer browser response contains server-only state");
      expect(response.headers()["cache-control"]).toBe("no-store");
      const request = response.request();
      expect(new URL(request.url()).search).toBe("");
      if ("authorization" in request.headers() || "x-control-portal-token" in request.headers()) throw new Error("transfer UI presented raw credentials");
    })().catch((error) => { trafficError ??= error; }));
  };
  const finishInspection = async (...pages: Page[]) => {
    for (const portal of pages) portal.off("response", inspectTraffic);
    await Promise.all(responses);
    if (trafficError) throw trafficError;
  };
  page.on("response", inspectTraffic);
  const device = mobile ? devices["Pixel 7"] : devices["Desktop Chrome"];
  let sourceContext: BrowserContext | undefined = await browser.newContext(device);
  let destinationContext: BrowserContext | undefined;
  try {
    const source = await sourceContext.newPage(); source.on("response", inspectTraffic);
    await signIn(page, bControl, bToken);
    await signIn(source, aControl, aToken);
    await navigate(page, "Team transfers"); await navigate(source, "Team transfers");
    await expectPageContained(page);
    await expectPortalAccessible(page, "Blank transfer selection");

    const rawHeader = await page.request.post(`${bControl}/control/api/team-transfers/list`, { headers: { Authorization: `Bearer ${bToken}` }, data: {} });
    expect(rawHeader.status()).toBe(401);
    const missingCSRF = await page.request.post(`${bControl}/control/api/team-transfers/list`, { data: {} });
    expect(missingCSRF.status()).toBe(401);
    const providerBefore = await providerState();
    const preflight = ingress("state");
    const jobsBefore = await portalCall(page, bControl, "list", {});

    await page.getByLabel("Source HTTPS service base").fill(fixture.source_base);
    for (const choiceCount of [0, 1]) {
    await page.getByRole("button", { name: "Connect to source", exact: true }).click();
    const emptyPairing = await page.getByLabel("Public pairing request for A").inputValue();
    await source.getByRole("button", { name: "Allow preview", exact: true }).click();
    await source.getByLabel("Public pairing request from B").fill(emptyPairing);
    if (choiceCount) await source.getByRole("checkbox", { name: data.team.name, exact: true }).check();
    await source.getByRole("checkbox", { name: /I compared B's fingerprint/ }).check();
    await source.getByRole("checkbox", { name: /I understand that B's administrators/ }).check();
    await source.getByRole("button", { name: "Authorize preview only", exact: true }).click();
    await expect(source.getByRole("region", { name: "Preview authorization" })).toContainText(`${choiceCount} team(s)`);
    const connected = page.waitForResponse((response) => new URL(response.url()).pathname.endsWith("/team-transfers/check-host"));
    await page.getByRole("button", { name: "Check source connection", exact: true }).click();
    const hostResponse = await connected;
    expect(hostResponse.status()).toBe(200);
    expect((await hostResponse.json()).data.choices).toEqual([]);
    await expect(page.getByLabel("Source team", { exact: true })).toHaveCount(0);
    await page.getByRole("checkbox", { name: /I compared A's fingerprint/ }).check();
    await page.getByRole("button", { name: "Verify source identity", exact: true }).click();
    await expect(page.getByLabel("Source team", { exact: true })).toHaveValue("");
    await expect(page.getByLabel("Source team").locator("option")).toHaveCount(choiceCount + 1);
    await expect(page.getByRole("button", { name: "Check compatibility", exact: true })).toBeDisabled();
    await page.getByRole("button", { name: "Discard preview", exact: true }).click();
    await source.getByRole("button", { name: "Revoke preview authorization", exact: true }).click();
    await expect(page.getByLabel("Public pairing request for A")).toHaveCount(0);
    await expect(source.getByRole("region", { name: "Preview authorization" })).toHaveCount(0);
    expect((await portalCall(page, bControl, "list", {})).length).toBe(jobsBefore.length);
    }
    await page.getByRole("button", { name: "Connect to source", exact: true }).click();
    const requestText = await page.getByLabel("Public pairing request for A").inputValue();
    const pairing = JSON.parse(requestText);
    expect(pairing.destination.signing_key.d).toBeUndefined();
    expect(pairing.destination.encryption_key.d).toBeUndefined();
    await source.getByLabel("Public pairing request from B").fill(requestText);
    await expect(source.getByText(pairing.destination.fingerprint, { exact: true })).toBeVisible();
    await expect(source.getByRole("checkbox", { name: data.team.name, exact: true })).not.toBeChecked();
    await source.getByRole("checkbox", { name: data.team.name, exact: true }).check();
    await source.getByRole("checkbox", { name: fixture.previewExtra.name, exact: true }).check();
    await source.getByRole("checkbox", { name: /I compared B's fingerprint/ }).check();
    await source.getByRole("checkbox", { name: /I understand that B's administrators/ }).check();
    await source.getByRole("button", { name: "Authorize preview only", exact: true }).click();
    await expect(source.getByRole("region", { name: "Preview authorization" })).toBeVisible();
    await page.getByRole("button", { name: "Check source connection", exact: true }).click();
    const sourceFingerprint = await source.getByRole("region", { name: "Preview authorization" }).locator("code").textContent();
    await expect(page.getByRole("region", { name: "Host compatibility" }).locator("code")).toHaveText(sourceFingerprint!);
    await page.getByRole("checkbox", { name: /I compared A's fingerprint/ }).check();
    await page.getByRole("button", { name: "Verify source identity", exact: true }).click();
    await expect(page.getByLabel("Source team", { exact: true })).toHaveValue("");
    await expect(page.getByLabel("Source team").locator("option")).toHaveCount(3);
    await expect(page.getByLabel("Source team").locator("option").filter({ hasText: fixture.hidden.name })).toHaveCount(0);
    await expect(page.getByRole("button", { name: "Check compatibility", exact: true })).toBeDisabled();
    await page.getByLabel("Source team", { exact: true }).selectOption({ label: data.team.name });
    await page.getByRole("button", { name: "Check compatibility", exact: true }).click();
    await expect(page.getByRole("region", { name: "Transfer review" })).toContainText("Blocked", { timeout: 60000 });
    await expect(page.getByRole("button", { name: "Confirm and start import", exact: true })).toBeDisabled();
    await page.getByLabel("Destination team name").fill(data.destinationName);
    await expect(page.getByRole("region", { name: "Transfer review" })).toHaveCount(0);
    const reviewed = page.waitForResponse((response) => new URL(response.url()).pathname.endsWith("/team-transfers/preview"));
    await page.getByRole("button", { name: "Check compatibility", exact: true }).click();
    const review = (await (await reviewed).json()).data;
    expect(review.status).not.toBe("blocked");
    expect(review.inventory.bytes).toBeGreaterThan(1048576);
    expect(review.destination_search.requires_rebuild).toBe(mobile);
    expect(review.destination_search.private_documents).toBeGreaterThan(0);
    expect(review.destination_search.shared_documents).toBeGreaterThan(0);
    await expect(page.getByRole("region", { name: "Will move" })).toBeVisible();
    await expect(page.getByRole("region", { name: "Will stay on each host" })).toBeVisible();
    const attention = page.getByRole("region", { name: "Needs attention" });
    await expect(attention).toBeVisible();
    if (mobile) {
      await expect(attention).toContainText("A separate rebuild approval is required");
    } else {
      await expect(attention).toContainText(`${data.sso.source.name}: Reuse compatible provider`);
      await expect(attention).toContainText(`${data.sso.added.name}: Added disabled`);
      expect(review.mappings).toHaveLength(2);
    }
    await expect(page.getByRole("button", { name: "Confirm and start import", exact: true })).toBeDisabled();
    const noConsent = await portalRaw(page, bControl, "confirm", { review_id: review.id, version: review.version, operation_id: crypto.randomUUID(), compatibility_accepted: false, scope_accepted: false, warnings: [] });
    expect(noConsent.status()).toBe(401);
    if (!mobile) {
      const noWarnings = await portalRaw(page, bControl, "confirm", { review_id: review.id, version: review.version,
        operation_id: crypto.randomUUID(), compatibility_accepted: true, scope_accepted: true, warnings: [] });
      expect(noWarnings.status()).toBe(401);
    }
    expect((await portalCall(page, bControl, "list", {})).length).toBe(jobsBefore.length);
    expect((await providerState()).embedding_calls).toBe(providerBefore.embedding_calls);
    expect((await providerState()).assessment_calls).toBe(providerBefore.assessment_calls);
    expect(ingress("state").full_replies).toBe(preflight.full_replies);
    await expectPortalAccessible(page, "Complete transfer compatibility review");
    await expectPageContained(page);
    if (!mobile) {
      const changed = await source.request.patch(`${aControl}/control/api/teams/${data.team.id}`, {
        headers: { "X-Dense-Mem-Control-CSRF": await csrfToken(source, aControl) },
        data: { description: "Updated by A after B reviewed the team" },
      });
      expect(changed.status()).toBe(200);
      const rejected = await submitTransferReview(page);
      expect(rejected.status()).toBe(409);
      data.staleReviewID = review.id;
      data.staleOperationID = rejected.request().postDataJSON().operation_id;
      await expect(page.getByRole("alert")).toContainText(/check compatibility again/i);
      await expect(page.getByRole("region", { name: "Transfer review" })).toHaveCount(0);
      expect((await portalCall(page, bControl, "list", {})).length).toBe(jobsBefore.length);
      expect(ingress("state").full_replies).toBe(preflight.full_replies);
      expect((await providerState()).embedding_calls).toBe(providerBefore.embedding_calls);
      expect(await keyAccepted(aURL, data.ownerA.api_key)).toBe(true);
      const refreshed = await clickTransfer<TransferReview>(page, "Check compatibility", "preview");
      expect(refreshed.id).not.toBe(review.id);
      expect(refreshed.version).not.toBe(review.version);
      expect(refreshed.status).not.toBe("blocked");
      await expect(page.getByRole("button", { name: "Confirm and start import", exact: true })).toBeDisabled();
      await expect(page.getByRole("checkbox", { name: "I accept the displayed compatibility result.", exact: true })).not.toBeChecked();
      await expect(page.getByRole("checkbox", { name: /I confirm the complete move/ })).not.toBeChecked();
    }
    const confirmation = await submitTransferReview(page);
    expect(confirmation.ok()).toBe(true);
    const job = (await confirmation.json()).data;
    if (!mobile) {
      expect(job.review.id).not.toBe(data.staleReviewID);
      expect(confirmation.request().postDataJSON().operation_id).not.toBe(data.staleOperationID);
      data.pairingID = job.pairing_id;
    }
    const replay = await portalCall(page, bControl, "confirm", confirmation.request().postDataJSON());
    expect(replay.id).toBe(job.id);
    expect((await portalCall(page, bControl, "list", {})).length).toBe(jobsBefore.length + 1);
    data.jobID = job.id;
    await writeFile(fixturePath, JSON.stringify(fixture), { mode: 0o600 });
    expect(job.phase).toBe("awaiting_source_approval");
    await source.getByRole("button", { name: /^Transfers \(/ }).click();
    await expect(source.getByLabel("Transfer", { exact: true }).locator(`option[value="${job.id}"]`)).toHaveCount(1, { timeout: 30000 });
    await source.getByLabel("Transfer", { exact: true }).selectOption(job.id);
    await expect(source.getByRole("region", { name: "Transfer progress" })).toContainText(data.destinationName);
    expect(await keyAccepted(aURL, data.unrelated.api_key)).toBe(true);
    expect(await keyAccepted(bURL, data.existingKey.api_key)).toBe(true);
    ingress("arm");
    const paused = await clickTransfer<TransferJob>(source, "Approve pause", "pause", "Approve pause");
    expect(paused.phase).toBe("snapshotting");
    await expect.poll(() => ingress("state").held, { timeout: 180000, intervals: [250, 500, 1000] }).toBe(true);
    await finishInspection(page, source);
    const held = ingress("state");
    await sourceContext.close(); sourceContext = undefined;
    await context.close();
    ingress("drop");
    await expect.poll(() => ingress("state").full_replies, { timeout: 90000, intervals: [500, 1000] }).toBeGreaterThan(held.full_replies);
    if (mobile) {
      await expect.poll(() => committedPrefix(job.id), { timeout: 30000, intervals: [250, 500] }).toBeGreaterThanOrEqual(2);
      data.crashVerifiedParts = committedPrefix(job.id);
      await writeFile(fixturePath, JSON.stringify(fixture), { mode: 0o600 });
      docker(["restart", service("server-b")]);
      await expect.poll(async () => {
        try { return (await fetch(`${bURL}/ready`, { signal: AbortSignal.timeout(3000) })).ok; }
        catch (error) { if (error instanceof TypeError || (error instanceof Error && error.name === "TimeoutError")) return false; throw error; }
      }, waitForWorker).toBe(true);
    }
    destinationContext = await browser.newContext(device);
    const destination = await destinationContext.newPage(); destination.on("response", inspectTraffic);
    sourceContext = await browser.newContext(device);
    const recoveredSource = await sourceContext.newPage(); recoveredSource.on("response", inspectTraffic);
    await signIn(destination, bControl, bToken); await signIn(recoveredSource, aControl, aToken);
    await navigate(destination, "Team transfers"); await navigate(recoveredSource, "Team transfers");
    await destination.getByRole("button", { name: /^Transfers \(/ }).click();
    await destination.getByLabel("Transfer", { exact: true }).selectOption(job.id);
    await recoveredSource.getByRole("button", { name: /^Transfers \(/ }).click();
    await recoveredSource.getByLabel("Transfer", { exact: true }).selectOption(job.id);
    if (mobile) await approveRebuild(destination, recoveredSource, job.id, providerBefore.embedding_calls);
    await expect(recoveredSource.getByRole("button", { name: "Confirm handoff", exact: true })).toBeVisible({ timeout: 90000 });
    const providerAfter = await providerState();
    expect(providerAfter.assessment_calls).toBe(providerBefore.assessment_calls);
    if (mobile) {
      const batches = providerAfter.embedding_timing.events.filter((entry: { sequence: number; event: string }) => entry.sequence > providerBefore.embedding_calls && entry.event === "transfer_fixture_completed");
      expect(batches.reduce((count: number, batch: { item_count: number }) => count + batch.item_count, 0)).toBe(2);
    } else expect(providerAfter.embedding_calls).toBe(providerBefore.embedding_calls);
    expect(await keyAccepted(aURL, data.unrelated.api_key)).toBe(true);
    expect(await keyAccepted(bURL, data.existingKey.api_key)).toBe(true);
    expect(await keyAccepted(bURL, data.ownerA.api_key)).toBe(false);
    if (mobile) {
      await clickTransfer(recoveredSource, "Confirm handoff", "release", "Confirm handoff");
    } else {
      ingress("lose");
      try {
        const released = await clickTransfer<TransferJob>(recoveredSource, "Confirm handoff", "release", "Confirm handoff");
        expect(released.phase).toBe("released");
        const lostBefore = ingress("state").lost;
        const failuresBefore = lostHandoffReplies(job.id);
        await expect.poll(() => ingress("state").lost, waitForWorker).toBeGreaterThan(lostBefore);
        await expect.poll(() => lostHandoffReplies(job.id), waitForWorker).toBeGreaterThan(failuresBefore);
        expect(await keyAccepted(aURL, data.ownerA.api_key)).toBe(false);
        expect(await keyAccepted(bURL, data.ownerA.api_key)).toBe(false);
      } finally {
        ingress("online");
      }
    }
    await expect(destination.getByRole("heading", { name: "Transfer complete", exact: true })).toBeVisible({ timeout: 90000 });
    const complete = await portalCall(destination, bControl, "job", { job_id: job.id });
    expect(complete.activated).toBe(true); expect(complete.verified_parts).toBeGreaterThan(4);
    const history = await clickTransfer<TransferHistoryEntry[]>(destination, "View imported history", "history");
    expect(history.length).toBeGreaterThan(0);
    expect(history.every((entry) => entry.team_id === data.team.id && entry.source_event_id && entry.occurred_at)).toBe(true);
    await expect(destination.getByRole("table", { name: "Events recorded on A" })).toContainText(history[0].source_event_id);
    await expectPageContained(destination);
    if (!mobile) {
      data.privacyID = await exerciseErasure(recoveredSource, destination, job.id, data.erasure);
      await writeFile(fixturePath, JSON.stringify(fixture), { mode: 0o600 });
      await exerciseCancellation(recoveredSource, destination, fixture.source_base, data.cancel);
    }
    await finishInspection(destination, recoveredSource);
  } finally {
    await sourceContext?.close(); await destinationContext?.close();
  }
});

async function loopback(upstream: string) {
  const proxy = createServer((incoming, outgoing) => {
    const target = new URL(upstream);
    const path = new URL(incoming.url ?? "/", target);
    target.pathname = path.pathname;
    target.search = path.search;
    const forwarded = proxyRequest(target, { method: incoming.method, headers: incoming.headers }, (response) => {
      outgoing.writeHead(response.statusCode ?? 502, response.headers);
      response.pipe(outgoing);
    });
    forwarded.on("error", () => outgoing.headersSent ? outgoing.destroy() : outgoing.writeHead(502).end());
    outgoing.once("close", () => forwarded.destroy());
    incoming.pipe(forwarded);
  });
  await new Promise<void>((resolve, reject) => {
    proxy.once("error", reject);
    proxy.listen(0, "127.0.0.1", resolve);
  });
  proxies.push(proxy);
  const address = proxy.address();
  if (!address || typeof address === "string") throw new Error("Control portal proxy has no loopback address");
  return `http://127.0.0.1:${address.port}`;
}

async function keyAccepted(base: string, key: string) {
  const response = await fetch(`${base}/mcp`, {
    method: "POST", headers: { Authorization: `Bearer ${key}`, Accept: "application/json", "Content-Type": "application/json" },
    body: JSON.stringify({ jsonrpc: "2.0", id: crypto.randomUUID(), method: "tools/list", params: {} }),
  });
  if (response.status === 401 || response.status === 403) return false;
  expect(response.ok).toBe(true);
  expect(Array.isArray((await response.json()).result?.tools)).toBe(true);
  return true;
}

async function clickTransfer<T>(page: Page, label: string, action: string, confirm?: string): Promise<T> {
  const button = page.getByRole("button", { name: label, exact: true });
  await expect(button).toBeEnabled({ timeout: 30000 });
  const result = page.waitForResponse((response) => new URL(response.url()).pathname === `/control/api/team-transfers/${action}`);
  await button.click();
  if (confirm) await confirmAction(page, confirm);
  const response = await result;
  expect(response.ok(), `${action} returned HTTP ${response.status()}`).toBe(true);
  return (await response.json()).data;
}

async function submitTransferReview(page: Page) {
  await page.getByRole("checkbox", { name: "I accept the displayed compatibility result.", exact: true }).check();
  for (const warning of await page.getByRole("checkbox", { name: /^I acknowledge:/ }).all()) await warning.check();
  await page.getByRole("checkbox", { name: /I confirm the complete move/ }).check();
  const confirmed = page.waitForResponse((response) => new URL(response.url()).pathname.endsWith("/team-transfers/confirm"));
  await page.getByRole("button", { name: "Confirm and start import", exact: true }).click();
  await confirmAction(page, "Confirm and start import");
  return confirmed;
}

async function setInvalidEmbeddings(invalid: boolean) {
  const result = await fetch(`${required("DENSE_MEM_E2E_PROVIDER_URL")}/transfer-fixture`, {
    method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ invalid }),
  });
  expect(result.status).toBe(200);
  expect((await result.json()).invalid).toBe(invalid);
}

async function approveRebuild(destination: Page, source: Page, jobID: string, before: number) {
  const review = destination.getByRole("region", { name: "Search rebuild review" });
  await expect(review).toBeVisible({ timeout: 120000 });
  await expect(review).toContainText("1 shared, 1 private and 0 Topic documents");
  await expect(review).toContainText("Estimated cost");
  await expect(destination.getByRole("button", { name: "Decline rebuild", exact: true })).toBeVisible();
  await expect(source.getByRole("button", { name: "Confirm handoff", exact: true })).toHaveCount(0);
  const job: TransferJob = await portalCall(destination, bControl, "job", { job_id: jobID });
  expect(job.phase).toBe("awaiting_rebuild_approval");
  expect(job.activated).toBe(false);
  await destination.getByRole("button", { name: "Rebuild search", exact: true }).click();
  await destination.getByRole("alertdialog").getByRole("button", { name: "Cancel", exact: true }).click();
  expect((await providerState()).embedding_calls).toBe(before);
  await setInvalidEmbeddings(true);
  try {
    await clickTransfer(destination, "Rebuild search", "rebuild", "Rebuild search");
    await expect(destination.getByRole("heading", { name: "Operator attention required" })).toBeVisible({ timeout: 90000 });
    await expect(review).toContainText("batches have uncertain charges");
  } finally {
    await setInvalidEmbeddings(false);
  }
  const failed = await providerState();
  expect(failed.embedding_calls).toBeGreaterThan(before);
  expect(failed.embedding_timing.events.some((entry: { sequence: number; event: string }) => entry.sequence > before && entry.event === "transfer_fixture_incomplete")).toBe(true);
  const refreshed = await clickTransfer<TransferJob>(destination, "Refresh search rebuild review", "refresh-rebuild-review");
  expect(refreshed.activated).toBe(false);
  expect(refreshed.rebuild_review?.unknown_batches).toBeGreaterThan(0);
  expect(refreshed.rebuild_review?.version).not.toBe(job.rebuild_review?.version);
  const stale = await portalRaw(destination, bControl, "rebuild", { job_id: jobID, version: job.rebuild_review?.version });
  expect(stale.status()).toBe(409);
  expect((await providerState()).embedding_calls).toBe(failed.embedding_calls);
  await clickTransfer(destination, "Rebuild search", "rebuild", "Rebuild search");
}

type PrivacyFixture = { team: { id: string; name: string }; api_key: string; evidenceID: string };
type Portal = { page: Page; base: string; host: "A" | "B" };

function portals(source: Page, destination: Page): [Portal, Portal] {
  return [{ page: source, base: aControl, host: "A" }, { page: destination, base: bControl, host: "B" }];
}

async function privacyList(portal: Portal, jobID: string): Promise<TransferPrivacyOperation[]> {
  return portalCall(portal.page, portal.base, "privacy-list", { job_id: jobID });
}

async function waitForPrivacy(portal: Portal, jobID: string, match: (operation: TransferPrivacyOperation) => boolean) {
  let operation: TransferPrivacyOperation | undefined;
  await expect.poll(async () => {
    operation = (await privacyList(portal, jobID)).find(match);
    return Boolean(operation);
  }, { ...waitForWorker, message: `Waiting for privacy operation on ${portal.host}` }).toBe(true);
  return operation!;
}

async function reviewPrivacy(portal: Portal, id: string, held: boolean) {
  await expect.poll(async () => {
    const current: TransferPrivacyOperation = await portalCall(portal.page, portal.base, "privacy-review", { privacy_id: id });
    return Boolean(current.version) && current.held === held;
  }, waitForWorker).toBe(true);
  const section = portal.page.getByRole("region", { name: "Transfer privacy", exact: true });
  await section.getByRole("button", { name: /^(View|Refresh) privacy operations$/ }).click();
  await section.getByLabel("Privacy operation", { exact: true }).selectOption(id);
  const reviewed = await clickTransfer<TransferPrivacyOperation>(portal.page, "Review privacy operation", "privacy-review");
  expect(reviewed.id).toBe(id);
  expect(reviewed.version).toBeTruthy();
  expect(reviewed.held).toBe(held);
  expect(reviewed.local_purged || reviewed.peer_purged).toBe(false);
  expect(reviewed.copies).toBeGreaterThan(0);
  await expect(section.getByRole("table", { name: "Privacy status by host" })).toBeVisible();
  return reviewed;
}

async function privacyDecision(portal: Portal, action: "Approve erasure" | "Approve staging disposal" | "Place copy hold" | "Release copy hold") {
  const label = `${action} on ${portal.host}`;
  return clickTransfer<TransferPrivacyOperation>(portal.page, label, action.startsWith("Approve") ? "privacy-approve" : "privacy-hold", label);
}

async function controlPrivacy(portal: Portal, path: string, method = "GET", expected = method === "POST" ? 201 : 200) {
  const csrf = await csrfToken(portal.page, portal.base);
  const response = await portal.page.request.fetch(`${portal.base}/control/api/private-memory${path}`, {
    method, headers: { "X-Dense-Mem-Control-CSRF": csrf },
    ...(method === "POST" ? { data: { reason_code: "transfer_custody" } } : {}),
  });
  expect(response.status()).toBe(expected);
  return (await response.json()).data;
}

function privacyStorage(host: "A" | "B", id: string, evidenceID: string) {
  for (const value of [id, evidenceID]) if (!/^[a-f0-9-]{36}$/.test(value)) throw new Error("Invalid operation or Evidence identifier");
  // Only counts and one-way digests leave the two test databases, including during receipt loss.
  const result = spawnSync("docker", ["exec", "-i", service(host === "A" ? "postgres" : "postgres-b"), "sh", "-ec",
    'psql -X -qAt -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -v id="$1" -v evidence="$2"',
    "transfer-copy-observation", id, evidenceID], {
    encoding: "utf8", timeout: 15000, input: `BEGIN READ ONLY;
      SET LOCAL app.tx_mode='system';
      SET LOCAL app.storage_layout='feature-storage-v1';
      SET LOCAL app.topic_layout='topic-storage-v1';
      WITH operation AS (SELECT * FROM team_transfer_privacy_operations WHERE id=:'id'::uuid),
           copies AS (SELECT job_id, copy_id FROM team_transfer_fragments UNION ALL
                      SELECT job_id, copy_id FROM team_transfer_rebuild_documents UNION ALL
                      SELECT job_id, copy_id FROM team_transfer_rebuild_history UNION ALL
                      SELECT job_id, copy_id FROM team_transfer_validated_rows)
      SELECT json_build_object(
        'local', encode(sha256(convert_to(NULLIF(local_receipt,''),'UTF8')),'hex'),
        'peer', encode(sha256(convert_to(NULLIF(peer_receipt,''),'UTF8')),'hex'),
        'canonical', (SELECT count(*) FROM evidence_fragments WHERE fragment_id=:'evidence'::uuid),
        'recoverable', (SELECT count(*) FROM copies JOIN team_transfer_privacy_targets target
          ON target.operation_id=operation.id AND target.origin='local' AND target.kind='copy'
          AND target.key_hash=copies.copy_id WHERE copies.job_id=operation.job_id))
      FROM operation;
      COMMIT;`,
  });
  if (result.status !== 0 || !result.stdout.trim()) throw new Error(`Privacy storage observation failed on ${host}`);
  return JSON.parse(result.stdout) as { local: string | null; peer: string | null; canonical: number; recoverable: number };
}

async function expectRemoval(both: Portal[], jobID: string, id: string, evidenceID: string, erasure: boolean) {
  for (const portal of both) {
    const operation = await waitForPrivacy(portal, jobID, (item) => item.id === id && item.phase === "completed");
    expect(operation.local_purged && operation.peer_purged).toBe(true);
    await portal.page.getByRole("button", { name: "Refresh privacy operations", exact: true }).click();
    await expect(portal.page.getByRole("region", { name: "Privacy operation details" })).toContainText("Both hosts verified removal for this operation.");
    if (erasure) {
      expect(operation.local_operation_id).toBeTruthy();
      const request = await controlPrivacy(portal, `/erasures/${operation.local_operation_id}`);
      expect(request.status).toBe("completed");
      expect(request.completed_at).toBeTruthy();
    } else expect(operation.local_operation_id).toBeNull();
  }
  const a = privacyStorage("A", id, evidenceID);
  const b = privacyStorage("B", id, evidenceID);
  expect(a.local && b.local).toBeTruthy();
  expect(a.local === b.peer && b.local === a.peer).toBe(true);
  expect(a.recoverable + b.recoverable).toBe(0);
  expect(a.canonical).toBe(erasure ? 0 : 1);
  expect(b.canonical).toBe(0);
  return a;
}

async function assertLocalDeleteBlocked(portal: Portal, record: PrivacyFixture, id: string) {
  const before = privacyStorage(portal.host, id, record.evidenceID);
  expect(before.canonical).toBe(1);
  expect(before.recoverable).toBeGreaterThan(0);
  const csrf = await csrfToken(portal.page, portal.base);
  const correlation = crypto.randomUUID();
  const response = await portal.page.request.delete(portal.base + "/control/api/teams/" + record.team.id, {
    headers: { "X-Dense-Mem-Control-CSRF": csrf, "X-Correlation-ID": correlation },
  });
  expect(response.status()).toBe(409);
  expect(response.headers()["x-correlation-id"]).toBe(correlation);
  expect((await response.json()).reason_code).toBe("transfer_copy_held");
  expect(privacyStorage(portal.host, id, record.evidenceID)).toEqual(before);
  // Never echo the raw log line or the candidate secrets in assertion output.
  await expect.poll(() => {
    const logs = spawnSync("docker", ["logs", "--tail", "3000", service("server")], { encoding: "utf8", maxBuffer: 64 << 20, timeout: 45000 });
    if (logs.status !== 0 || logs.error) throw new Error("Private source log capture failed");
    for (const line of (logs.stdout + "\n" + logs.stderr).split("\n")) {
      let event;
      try { event = JSON.parse(line); } catch { continue; }
      if (event?.correlation_id !== correlation || (event.event ?? event.msg ?? event.message) !== "team_deletion") continue;
      if ([csrf, aToken, record.api_key, record.team.name, record.evidenceID].some(value => line.includes(value))) return false;
      return event.actor_role === "control" && event.team_id === record.team.id && event.stage === "eligibility" &&
        event.outcome === "blocked" && event.reason === "transfer_copy_held" && event.duration_ms >= 0 &&
        event.next_action === "Release the affected local transfer copy hold before deleting the team.";
    }
    return false;
  }).toBe(true);
}

async function exerciseErasure(source: Page, destination: Page, jobID: string, record: PrivacyFixture) {
  const [a, b] = portals(source, destination);
  const offline = ingress("offline");
  let id: string;
  let space: string;
  let operationID: string;
  try {
    const erased = await fetch(`${bURL}/ui/api/credential/private-memory`, {
      method: "DELETE", headers: { Authorization: `Bearer ${record.api_key}`, "Idempotency-Key": crypto.randomUUID(), "Content-Type": "application/json" },
      body: JSON.stringify({ acknowledge_irreversible: true }),
    });
    expect(erased.status).toBe(202);
    operationID = (await erased.json()).data.operation_id;
    const offlineOperation = await waitForPrivacy(b, jobID, (item) => item.local_operation_id === operationID && item.last_reason === "peer_http_rejection");
    id = offlineOperation.id;
    expect(offlineOperation.local_purged || offlineOperation.peer_purged).toBe(false);
    expect(ingress("state").unavailable).toBeGreaterThan(offline.unavailable);
    const pending = await controlPrivacy(b, `/erasures/${operationID}`);
    expect(pending.status).toBe("queued");
    expect(pending.attempt_count ?? 0).toBe(0);
    expect(pending.completed_at).toBeUndefined();
    space = pending.space_id;
    expect(offlineOperation.space_id).toBe(space);
    await controlPrivacy(a, `/spaces/${space}/legal-hold`, "POST", 404);
  } finally {
    ingress("online");
  }

  await waitForPrivacy(a, jobID, (item) => item.id === id);
  await reviewPrivacy(a, id, false);
  expect((await privacyDecision(a, "Place copy hold")).local_copy_held).toBe(true);
  await assertLocalDeleteBlocked(a, record, id);
  const blocked = await reviewPrivacy(b, id, true);
  expect(blocked.peer_held).toBe(true);
  await expect(destination.getByRole("button", { name: "Approve erasure on B", exact: true })).toBeDisabled();
  expect((await portalRaw(destination, bControl, "privacy-approve", { privacy_id: id, version: blocked.version })).status()).toBe(409);
  await reviewPrivacy(a, id, true);
  expect((await privacyDecision(a, "Release copy hold")).local_copy_held).toBe(false);
  const destinationReview = await reviewPrivacy(b, id, false);
  expect((await privacyDecision(b, "Approve erasure")).local_approved).toBe(true);
  const reviewed = await reviewPrivacy(a, id, false);
  expect(reviewed.space_id).toBe(space);
  for (const { host } of [a, b]) {
    const before = privacyStorage(host, id, record.evidenceID);
    expect(before.canonical).toBe(1);
    expect(before.recoverable).toBeGreaterThan(0);
  }
  expect((await privacyDecision(a, "Approve erasure")).local_approved).toBe(true);
  await waitForPrivacy(b, jobID, (item) => item.id === id && item.phase === "purging");
  ingress("lose");
  let receipt: string | null;
  try {
    const frozen = await portalRaw(destination, bControl, "privacy-hold", { privacy_id: id, version: destinationReview.version, place: true });
    expect(frozen.status()).toBe(409);
    expect((await frozen.json()).message).toContain("current phase");
    await expect.poll(() => Boolean(privacyStorage("A", id, record.evidenceID).local), waitForWorker).toBe(true);
    receipt = privacyStorage("A", id, record.evidenceID).local;
    const lost = ingress("state").lost;
    const prior = (await privacyList(b, jobID)).find((item) => item.id === id);
    const pending = await waitForPrivacy(b, jobID, (item) => item.id === id && item.last_reason === "incomplete_response" && item.next_attempt_at !== prior?.next_attempt_at);
    expect(ingress("state").lost).toBeGreaterThan(lost);
    expect(pending.peer_purged || pending.local_purged).toBe(false);
    expect(privacyStorage("B", id, record.evidenceID).canonical).toBe(1);
    const request = await controlPrivacy(b, `/erasures/${operationID}`);
    expect(request.status).toBe("queued");
    expect(request.attempt_count ?? 0).toBe(0);
  } finally {
    ingress("online");
  }
  const done = await expectRemoval([a, b], jobID, id, record.evidenceID, true);
  expect(done.local === receipt).toBe(true);
  return id;
}

async function exerciseCancellation(source: Page, destination: Page, sourceBase: string, record: PrivacyFixture) {
  const [a, b] = portals(source, destination);
  const credentials = `${aControl}/control/api/teams/${record.team.id}/credentials`;
  const urgent = await source.request.post(credentials, {
    headers: { "X-Dense-Mem-Control-CSRF": await csrfToken(source, aControl) },
    data: { name: "Retire while paused", role: "member", scopes: ["read"], rate_limit: 60 },
  });
  expect(urgent.status()).toBe(201);
  const { data: jobKey } = await urgent.json();
  expect(await keyAccepted(aURL, jobKey.api_key)).toBe(true);
  const provider = await providerState();
  const { request } = await portalCall(destination, bControl, "connect", { source_base: sourceBase });
  const allowed = await portalCall(source, aControl, "allow-preview", { request, team_ids: [record.team.id] });
  const checked = await portalCall(destination, bControl, "check-host", { pairing_id: request.id });
  expect(checked.identity.fingerprint).toBe(allowed.source.fingerprint);
  const pinned = await portalCall(destination, bControl, "pin-source", { pairing_id: request.id, source: checked.identity });
  expect(pinned.choices).toHaveLength(1);
  const review: TransferReview = await portalCall(destination, bControl, "preview", {
    pairing_id: request.id, choice: pinned.choices[0].reference, destination_name: record.team.name,
  });
  expect(review.status).not.toBe("blocked");
  expect(review.destination_search?.requires_rebuild).toBe(true);
  const job: TransferJob = await portalCall(destination, bControl, "confirm", {
    review_id: review.id, version: review.version, operation_id: crypto.randomUUID(), compatibility_accepted: true, scope_accepted: true,
    warnings: review.findings.filter((item) => item.level === "warning").map((item) => item.code),
  });
  for (const portal of [a, b]) {
    await portal.page.getByLabel("Transfer", { exact: true }).selectOption(job.id, { timeout: 30000 });
  }
  await clickTransfer(source, "Approve pause", "pause", "Approve pause");
  await expect(destination.getByRole("heading", { name: "Search rebuild needs approval" })).toBeVisible({ timeout: 90000 });
  await expect(destination.getByRole("region", { name: "Search rebuild review" })).toContainText("0 shared, 1 private");
  const declined = await clickTransfer<TransferJob>(destination, "Decline rebuild", "cancel", "Cancel transfer");
  expect(declined.activated).toBe(false);
  expect(declined.verified_parts).toBeGreaterThan(0);
  expect((await providerState()).embedding_calls).toBe(provider.embedding_calls);
  expect(await keyAccepted(aURL, record.api_key)).toBe(false);
  expect(await keyAccepted(bURL, record.api_key)).toBe(false);
  // B declined the rebuild, but the source stays paused until A acts.
  const retired = await source.request.delete(credentials + "/" + jobKey.credential.id, {
    headers: { "X-Dense-Mem-Control-CSRF": await csrfToken(source, aControl) },
  });
  expect(retired.status()).toBe(200);
  expect(await keyAccepted(aURL, record.api_key)).toBe(false);
  await clickTransfer(source, "Cancel transfer", "cancel", "Cancel transfer");
  await expect(destination.getByRole("heading", { name: "Cancelled before handoff" })).toBeVisible({ timeout: 90000 });
  expect(await keyAccepted(aURL, record.api_key)).toBe(true);
  expect(await keyAccepted(bURL, record.api_key)).toBe(false);
  expect(await keyAccepted(aURL, jobKey.api_key)).toBe(false);
  expect(await keyAccepted(bURL, jobKey.api_key)).toBe(false);
  const { id } = await waitForPrivacy(b, job.id, (item) => item.kind === "staging_disposal");
  const first = await reviewPrivacy(b, id, false);
  expect(first.canonical_rows).toBe(0);
  expect((await privacyDecision(b, "Place copy hold")).local_copy_held).toBe(true);
  await waitForPrivacy(a, job.id, (item) => item.id === id && item.peer_held);
  await reviewPrivacy(a, id, true);
  await expect(source.getByRole("button", { name: "Approve staging disposal on A", exact: true })).toBeDisabled();
  for (const portal of [a, b]) expect(privacyStorage(portal.host, id, record.evidenceID).recoverable).toBeGreaterThan(0);
  await reviewPrivacy(b, id, true);
  expect((await privacyDecision(b, "Release copy hold")).local_copy_held).toBe(false);
  const second = await reviewPrivacy(b, id, false);
  expect(second.version).not.toBe(first.version);
  expect((await portalRaw(destination, bControl, "privacy-approve", { privacy_id: id, version: first.version })).status()).toBe(409);
  expect((await privacyDecision(b, "Approve staging disposal")).local_approved).toBe(true);
  await reviewPrivacy(a, id, false);
  expect((await privacyDecision(a, "Approve staging disposal")).local_approved).toBe(true);
  await expectRemoval([a, b], job.id, id, record.evidenceID, false);
  expect((await providerState()).embedding_calls).toBe(provider.embedding_calls);
}

async function signIn(page: Page, url: string, token: string) {
  await page.goto(url); await page.getByLabel("Control token", { exact: true }).fill(token);
  await page.getByRole("button", { name: "Unlock", exact: true }).click();
  await expect(page.getByRole("button", { name: "Sign out", exact: true })).toBeVisible();
}
async function csrfToken(page: Page, base: string) {
  const cookie = (await page.context().cookies(base)).find((item) => item.name === "dense_mem_control_csrf");
  if (!cookie) throw new Error("control portal CSRF cookie is missing");
  return cookie.value;
}
async function portalRaw(page: Page, base: string, action: string, body: unknown) {
  return page.request.post(`${base}/control/api/team-transfers/${action}`, { headers: { "X-Dense-Mem-Control-CSRF": await csrfToken(page, base) }, data: body });
}
async function portalCall(page: Page, base: string, action: string, body: unknown) { const response = await portalRaw(page, base, action, body); expect(response.ok()).toBe(true); return (await response.json()).data; }
async function providerState() { const response = await fetch(`${required("DENSE_MEM_E2E_PROVIDER_URL")}/health`); if (!response.ok) throw new Error("provider fixture unavailable"); return response.json(); }
function ingress(action: "arm" | "drop" | "state" | "offline" | "lose" | "online") {
  const code = `fetch("http://127.0.0.1:9080/${action}",{method:"${action === "state" ? "GET" : "POST"}"}).then(async r=>{if(!r.ok)process.exit(1);process.stdout.write(await r.text())})`;
  return JSON.parse(docker(["exec", service("transfer-ingress"), "node", "-e", code]));
}
function service(name: string) { const id = docker(["ps", "-aq", "--filter", `label=com.docker.compose.project=${project}`, "--filter", `label=com.docker.compose.service=${name}`]).trim(); if (!/^[a-f0-9]{12,64}$/.test(id)) throw new Error("transfer fixture service unavailable"); return id; }
function docker(args: string[]) { return execFileSync("docker", args, { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"], timeout: 45000 }); }
function destinationEvents(jobID: string) {
  const logs = spawnSync("docker", ["logs", "--tail", "3000", service("server-b")], { encoding: "utf8", maxBuffer: 64 << 20, timeout: 45000 });
  if (logs.status !== 0 || logs.error) throw new Error("Private destination log capture failed");
  const lines = (logs.stdout + "\n" + logs.stderr).split("\n");
  const events = [];
  for (const line of lines) {
    let event; try { event = JSON.parse(line); } catch { continue; }
    if (event?.job_id === jobID || event?.transfer_id === jobID) events.push({ ...event, event: event.event ?? event.msg ?? event.message });
  }
  return events;
}
function committedPrefix(jobID: string) {
  return destinationEvents(jobID).reduce((prefix, event) => event.event === "transfer_part_committed" ? Math.max(prefix, event.ordinal + 1) : prefix, 0);
}
function lostHandoffReplies(jobID: string) {
  return destinationEvents(jobID).filter((event) => event.event === "transfer_worker_step" &&
    event.phase === "awaiting_handoff" && event.reason === "incomplete_response").length;
}
function required(name: string) { const value = process.env[name]; if (!value) throw new Error(`missing ${name}`); return value.replace(/\/$/, ""); }
