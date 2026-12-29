import { navigate, openNavigation, confirmAction, expectPageContained } from "../tests-support/portal";
import { expect, type APIRequestContext, type Locator, type Page, test } from "@playwright/test";
import { execFileSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import "./portal-state";
import "./portal-obsidian";
import { bearer, controlToken, controlUrl, openControlPanel, requiredEnv } from "./portal-operations";

const userUrl = requiredEnv("DENSE_MEM_USER_URL").replace(/\/$/, "");
const seedTeamId = requiredEnv("DENSE_MEM_E2E_TEAM_ID");
const seedTeamName = requiredEnv("DENSE_MEM_E2E_TEAM_NAME");
const seedApiKey = requiredEnv("DENSE_MEM_E2E_API_KEY");




const prometheusUrl = requiredEnv("DENSE_MEM_PROMETHEUS_URL").replace(/\/$/, "");






type CreatedCredential = {
  api_key: string;
  credential: {
    id: string;
    team_id: string;
    name: string;
    key_suffix: string;
    scopes: string[];
    rate_limit: number;
  };
};

type PrometheusSample = { metric: Record<string, string>; value: [number, string] };

type UserSessionResponse = {
  data?: {
    membership?: {
      team_id?: string;
      name?: string;
      grants?: string[];
      role?: string;
    };
    credential?: {
      id?: string;
      name?: string;
      scopes?: string[];
      role?: string;
    };
    team?: {
      id?: string;
    };
  };
};

test("control panel logs in against compose and creates a team", async ({ page }, testInfo) => {
  await openControlPanel(page);
  await expect(page.getByRole("button", { name: new RegExp(escapeRegExp(seedTeamName)) })).toBeVisible();

  const teamName = uniqueName("Compose Team", testInfo);
  await page.getByRole("button", { name: "New team" }).click();
  await page.getByLabel("Name").first().fill(teamName);
  await page.getByLabel("Description").first().fill("created by compose e2e");
  await page.getByRole("button", { name: /^Create$/ }).click();

  await expect(page.getByRole("heading", { name: teamName })).toBeVisible();
});

test("control panel rejects an invalid control token", async ({ page }) => {
  await page.goto(`${controlUrl}/`);

  await page.getByLabel("Control token").fill("wrong-token");
  await page.getByRole("button", { name: "Unlock" }).click();

  await expect(page.getByRole("alert")).toContainText(/invalid/i);
});

test("control overview keeps request metrics without a Metrics tab", async ({ page }) => {
  await openControlPanel(page);
  await page.getByRole("button", { name: new RegExp(escapeRegExp(seedTeamName)) }).click();

  await expect(page.getByRole("button", { name: /^Metrics$/ })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Open Metrics" })).toHaveCount(0);
  await expect(page.getByLabel("Team activity")).toContainText("HTTP requests");
  await expect(page.getByLabel("Top signals")).toBeVisible();
  await expect(page.getByLabel("Recent alerts")).toBeVisible();
});

test("control overview contains every Top Signals diagnostic", async ({ page }) => {
  await openControlPanel(page);
  await page.getByRole("button", { name: new RegExp(escapeRegExp(seedTeamName)) }).click();

  const topSignals = page.getByLabel("Top signals");
  await expect(topSignals).toBeVisible();
  const rows = topSignals.locator(".metric-row");
  await expect(rows).toHaveCount(4);
  for (let index = 0; index < await rows.count(); index += 1) {
    const row = rows.nth(index);
    await expectMetricDetailContained(row, row.locator(".metric-detail"));
  }
});

test("control panel keeps security settings display-only against compose", async ({ page }) => {
  await openControlPanel(page);

  await navigate(page, "IP bans");

  await expect(page.getByRole("heading", { name: "IP Bans" })).toBeVisible();
  await expect(page.getByLabel("IP ban rules")).toContainText("Protection");
  await expect(page.getByLabel("IP ban rules")).toContainText("Threshold");
  await expect(page.getByRole("button", { name: /Save settings/ })).toHaveCount(0);
  await expectNoShellOverlap(page);
});







test("IP bans retain protected latest requests against compose", async ({ page, request }, testInfo) => {
  const headers = bearer(controlToken);
  const rulesResponse = await request.get(`${controlUrl}/control/api/security/settings`, { headers });
  expect(rulesResponse.ok()).toBe(true);
  const { data: original } = await rulesResponse.json();
  const originalRules = { enabled: original.enabled, failure_threshold: original.failure_threshold, failure_window_seconds: original.failure_window_seconds, ban_duration_seconds: original.ban_duration_seconds };
  const rules = { ...originalRules, enabled: true, failure_threshold: 2 };
  const ip = testInfo.project.name === "mobile" ? "198.51.100.220" : "198.51.100.219";
  const failedToken = `dm_diagnostic_${Date.now()}_wrong_credential_${"x".repeat(24)}`;
  const body = JSON.stringify({ password: "ordinary request content", presented: failedToken, configured: controlToken, cookie: "diagnostic-cookie" }, null, 2);
  const failedHeaders = { Authorization: `Bearer ${failedToken}`, "Content-Type": "application/json", "X-Forwarded-For": ip, "X-Diagnostic": "visible request header", Cookie: "session=diagnostic-cookie" };
  const clear = () => request.delete(`${controlUrl}/control/api/security/bans/${ip}`, { headers });
  try {
    const configured = await request.patch(`${controlUrl}/control/api/security/settings`, { headers, data: rules });
    expect(configured.ok()).toBe(true);
    for (let attempt = 0; attempt < rules.failure_threshold; attempt += 1) {
      const rejected = await request.post(`${userUrl}/mcp`, { headers: failedHeaders, data: body });
      expect(rejected.status()).toBe(401);
      expect(await rejected.text()).not.toContain("ordinary request content");
    }
    const stdout = execFileSync("docker", ["compose", "-p", requiredEnv("DENSE_MEM_E2E_COMPOSE_PROJECT"), "-f", requiredEnv("DENSE_MEM_E2E_COMPOSE_FILE"), "logs", "--no-color", "--no-log-prefix", "server"], { encoding: "utf8", maxBuffer: 256 * 1024 * 1024, timeout: 10_000 });
    for (const secret of [failedToken, controlToken, "diagnostic-cookie"]) expect(stdout.includes(secret)).toBe(false);
    const records = stdout.split(/\r?\n/).filter((line) => line.startsWith("{")).map((line) => JSON.parse(line));
    const outcome = records.findLast((record) => record.msg === "security.auto_ban" && record.client_ip === ip);
    expect(outcome).toMatchObject({ level: "INFO", message: "invalid api key", reason: "auth failures: AUTH_INVALID", failure_count: rules.failure_threshold, body_capture_state: "captured", header_capture_state: "captured" });
    expect(outcome.settings).toMatchObject({ failure_threshold: rules.failure_threshold, failure_window_seconds: rules.failure_window_seconds, ban_duration_seconds: rules.ban_duration_seconds });
    expect(outcome.duration_ms).toBeGreaterThanOrEqual(0);
    expect(outcome.snapshot_id).toMatch(/^[0-9a-f-]{36}$/);
    const correlated = records.filter((record) => record.snapshot_id === outcome.snapshot_id);
    expect(correlated.some((record) => record.payload_chunk)).toBe(false);
    expect(JSON.stringify(correlated)).not.toContain("ordinary request content");
    console.log(`security diagnostic proof ${JSON.stringify(outcome)}`);
    const list = await request.get(`${controlUrl}/control/api/security/bans`, { headers });
    const { data: bans } = await list.json();
    const found = bans.find((item: { ip: string }) => item.ip === ip);
    expect(found).toBeTruthy();
    const snapshot = found.metadata.last_request;
    expect(snapshot.id).toBe(outcome.snapshot_id);
    expect(snapshot.message).toBe("invalid api key");
    expect(snapshot.body_capture.state).toBe("captured");
    expect(snapshot.credential_prefix).toBe(failedToken.slice(0, 24));
    expect(snapshot.credential_fingerprint).toMatch(/^[a-f0-9]{64}$/);
    expect(snapshot.body).toContain("ordinary request content");
    expect(JSON.stringify(snapshot)).not.toContain(failedToken);
    expect(JSON.stringify(snapshot)).not.toContain(controlToken);
    expect(JSON.stringify(snapshot)).not.toContain("diagnostic-cookie");
    const blocked = await request.post(`${userUrl}/mcp`, { headers: { ...failedHeaders, Authorization: "Bearer different-attempt" }, data: "{}" });
    expect(blocked.status()).toBe(403);
    const unauthorized = await request.get(`${controlUrl}/control/api/security/bans`);
    expect(unauthorized.status()).toBe(401);
    expect(await unauthorized.text()).not.toContain(snapshot.id);
    await openControlPanel(page);
    await navigate(page, "IP bans");
    await page.getByRole("button", { name: `View request for ${ip}` }).click();
    await expect(page.getByLabel("Request headers")).toContainText("X-Diagnostic: visible request header");
    await expect(page.getByLabel("Request body")).toContainText("ordinary request content");
    await expectPageContained(page);
    const close = page.getByRole("button", { name: "Close details panel" });
    if (await close.isVisible()) { await close.click(); await expect(page.locator(".contextual-sheet")).toBeHidden(); }
    await page.evaluate(() => window.scrollTo(0, 0));
    await expect.poll(() => page.evaluate(() => scrollY)).toBe(0);
    await expectNoShellOverlap(page);
    for (const [payload, reason] of [["x".repeat(65537), "size_limit"], ["before\0after", "binary_body"]]) {
      expect((await clear()).ok()).toBe(true);
      for (let attempt = 0; attempt < rules.failure_threshold; attempt += 1) {
        const rejected = await request.post(`${userUrl}/mcp`, { headers: { ...failedHeaders, "Content-Type": "text/plain" }, data: payload });
        expect(rejected.status()).toBe(401);
      }
      const banned = await request.post(`${userUrl}/mcp`, { headers: failedHeaders, data: "{}" });
      expect(banned.status()).toBe(403);
      await page.getByRole("button", { name: "Refresh security" }).click();
      await expect(page.getByRole("button", { name: "Refresh security" })).toBeEnabled();
      const viewRequest = page.getByRole("button", { name: `View request for ${ip}` });
      if (await viewRequest.getAttribute("aria-expanded") !== "true") await viewRequest.click();
      await expect(page.getByText(`Body unavailable: ${reason}`)).toBeVisible();
      if (await close.isVisible()) { await close.click(); await expect(page.locator(".contextual-sheet")).toBeHidden(); }
    }
  } finally {
    try { expect((await clear()).ok()).toBe(true); }
    finally { expect((await request.patch(`${controlUrl}/control/api/security/settings`, { headers, data: originalRules })).ok()).toBe(true); }
  }
});

test("Prometheus telemetry remains available without portal dashboards", async ({ page, request }) => {
  test.setTimeout(150_000);
  const sessionResponse = await request.get(`${userUrl}/ui/api/session`, { headers: bearer(seedApiKey) });
  expect(sessionResponse.status()).toBe(200);

  await expectSamples(request, `densemem_http_requests_total{route="/ui/api/session"}`);

  const response = await request.get(`${controlUrl}/control/api/telemetry?window=15m&scope=team&team_id=${seedTeamId}&series=http_rps`, {
    headers: bearer(controlToken),
  });
  expect(response.status()).toBe(404);
  expect(response.headers()["content-type"]).not.toContain("text/html");

  await openControlPanel(page);
  await expect(page.getByRole("button", { name: /^Metrics$/ })).toHaveCount(0);
  await openNavigation(page);
  await expect(page.getByRole("link", { name: "Logs" })).toBeVisible();
  const history = page.getByRole("link", { name: "Remember history", exact: true });
  await expect(history).toHaveCount(0);
  await page.getByRole("link", { name: "All teams", exact: true }).click();
  await expect(page.locator(".mobile-navigation")).toBeHidden();
  await page.locator(".team-directory-card").filter({ has: page.getByText(seedTeamName, { exact: true }) }).click();
  await expect(history).toBeVisible();
  await openUserPortal(page, seedApiKey);
  await expect(page.getByRole("button", { name: "Usage" })).toHaveCount(0);
  await expect(page.getByRole("link", { name: "Dream history" })).toHaveCount(0);
  await expectNoShellOverlap(page);

  const retired = await request.get(`${userUrl}/ui/api/telemetry?window=15m`, { headers: bearer(seedApiKey) });
  expect(retired.status()).toBe(404);
});

test("MCP supersedes and retracts caller-owned evidence against compose", async ({ request }) => {
  test.setTimeout(120_000);
  const runID = `compose-evidence-lifecycle-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
  const toolsResponse = await mcpCall(request, "tools/list", {});
  expect(mcpToolNames(toolsResponse)).toEqual(expect.arrayContaining(["remember", "retract_evidence"]));
  const originalContent = `The deployment protects a prompt for ${runID}.`;
  const replacementContent = `The deployment protects a replacement prompt for ${runID}.`;

  const original = mcpToolPayload(await mcpCall(request, "tools/call", {
    name: "remember",
    arguments: {
      target_space: "team_shared",
      idempotency_key: `${runID}:original`,
      evidence: [{
        content: originalContent,
        source_type: "manual",
      }],
    },
  }));
	expect(original.processing_state).toBe("completed");
	requiredString(original, "submission_id");
	const originalItem = submissionEvidence(original);
	const originalEvidenceID = requiredString(originalItem, "evidence_id");

  const replacement = mcpToolPayload(await mcpCall(request, "tools/call", {
    name: "remember",
    arguments: {
      target_space: "team_shared",
      idempotency_key: `${runID}:replacement`,
      evidence: [{
        content: replacementContent,
        source_type: "manual",
        supersedes_evidence_ids: [originalEvidenceID],
      }],
    },
  }));
	expect(replacement.processing_state, JSON.stringify(replacement)).toBe("completed");
	const replacementItem = submissionEvidence(replacement);
  const replacementEvidenceID = requiredString(replacementItem, "evidence_id");
  expect(replacementItem.superseded_evidence_ids).toEqual([originalEvidenceID]);

  const retractionArgs = {
    evidence_ids: [replacementEvidenceID],
    reason: "compose e2e retraction",
    idempotency_key: `${runID}:retract`,
  };
  const retraction = mcpToolPayload(await mcpCall(request, "tools/call", {
    name: "retract_evidence",
    arguments: retractionArgs,
  }));
  expect(retraction.processing_state).toBe("completed");
  expect(retraction.retracted_evidence_ids).toEqual([replacementEvidenceID]);

  const replay = mcpToolPayload(await mcpCall(request, "tools/call", {
    name: "retract_evidence",
    arguments: retractionArgs,
  }));
  expect(replay.decision_id).toBe(retraction.decision_id);
});

test("MCP recall feedback is submitted and retained in operator telemetry", async ({ request }) => {
  test.setTimeout(180_000);
  const created = await request.post(`${controlUrl}/control/api/teams`, {
    headers: bearer(controlToken), data: { name: `Feedback ${randomUUID()}` },
  });
  expect(created.status()).toBe(201);
  const { data: { id: teamID } } = await created.json() as { data: { id: string } };
  const key = await createTeamCredential(request, "Feedback", ["read", "write"], teamID);
  const call = (method: string, params: unknown) => mcpCall(request, method, params, key.api_key);
  const recallFeedbackWasEnabled = await recallFeedbackEnabled(request);
  try {
    await setRecallFeedback(request, true);
    await call("initialize", {
      protocolVersion: "2025-11-25",
      capabilities: {},
      clientInfo: { name: "compose-recall-feedback", version: "1.0.0" },
    });

    const toolsResponse = await call("tools/list", {});
    expect(mcpToolNames(toolsResponse)).toEqual(expect.arrayContaining(["recall_memory", "submit_recall_session_feedback"]));

    const recallPayload = mcpToolPayload(await call("tools/call", {
      name: "recall_memory",
      arguments: {
        query: "compose e2e recall feedback",
        limit: 5,
      },
    }));

    expect(Array.isArray(recallPayload.results)).toBe(true);
    expect(typeof recallPayload.recall_id).toBe("string");
    expect(String(recallPayload.recall_id)).toMatch(/^rec_/);

    const submitPayload = mcpToolPayload(await call("tools/call", {
      name: "submit_recall_session_feedback",
      arguments: {
        recalls: [{
          recall_event_id: recallPayload.recall_id,
          used: true,
          answer_supported: true,
          quality: "high",
          missing_context: false,
          irrelevant: false,
        }],
      },
    }));
    expect(submitPayload.recorded).toBe(true);
    expect(submitPayload.recorded_count).toBe(1);

    const query = `{team_id="${teamID}",__name__=~"densemem_recall_feedback_(total|quality_score_(sum|count))"}`;
    const samples = await expectSamples(request, query);
    const one = (suffix: string) => {
      const matches = samples.filter(({ metric }) => metric.__name__ === `densemem_recall_feedback_${suffix}`);
      expect(matches).toHaveLength(1);
      return matches[0];
    };
    const event = one("total");
    const total = Number(event.value[1]);
    expect(total).toBe(1);
    expect(event.metric).toMatchObject({
      team_id: teamID, quality: "high", used: "true", answer_supported: "true",
      missing_context: "false", irrelevant: "false",
    });
    const count = Number(one("quality_score_count").value[1]);
    expect(count).toBe(total);
    expect(100 * Number(one("quality_score_sum").value[1]) / count).toBe(100);
  } finally {
    await setRecallFeedback(request, recallFeedbackWasEnabled);
    expect(await recallFeedbackEnabled(request)).toBe(recallFeedbackWasEnabled);
  }
});

test("user portal logs in with a real API key and shows only that credential", async ({ page, request }, testInfo) => {
  const otherCredential = await createTeamCredential(request, uniqueName("Other credential", testInfo), ["read"]);
  const sessionResponse = await request.get(`${userUrl}/ui/api/session`, { headers: bearer(seedApiKey) });
  expect(sessionResponse.status()).toBe(200);
  const sessionBody = await sessionResponse.json() as UserSessionResponse;
  const seedCredentialName = sessionBody.data?.credential?.name;
  if (!seedCredentialName) {
    throw new Error("seed API key session did not return a credential name");
  }

  await openUserPortal(page, seedApiKey);

  await expect(page.getByLabel("Current workspace")).toHaveText(seedTeamName);
  await expect(page.getByLabel("Current workspace")).not.toContainText(seedCredentialName);
  await navigate(page, "My credentials");
  await expect(page.getByText(seedCredentialName, { exact: true })).toBeVisible();
  await expect(page.getByText(otherCredential.credential.name)).toBeHidden();

  await navigate(page, "Search memory");
  await expect(page.getByLabel("Knowledge explorer")).toBeVisible();
  await expect(page.getByText(/Enter a question or phrase/)).toBeVisible();
  const marker = randomUUID();
  for (const space of ["private", "team_shared"]) {
    const res = await request.post(`${userUrl}/mcp`, {
      headers:{...bearer(seedApiKey),Accept:"application/json","MCP-Protocol-Version":"2025-11-25"},
      data:{jsonrpc:"2.0",id:marker,method:"tools/call",params:{name:"remember",arguments:{
        target_space:space,idempotency_key:randomUUID(),evidence:[{source_type:"manual",content:`The ${space} workspace marker is ${marker}.`}],
      }}},
    });
    expect(res.status()).toBe(200);
    expect((await res.json()).result.isError).not.toBe(true);
  }
  const query = page.getByLabel("Keyword");
  await page.route("**/ui/api/recall?**",route=>route.abort(),{times:1});
  await query.fill(marker);
  await query.press("Enter");
  await page.getByRole("button",{name:"Retry",exact:true}).click();
  const rows = page.getByRole("listbox").getByRole("option").filter({hasText:marker});
  await expect(rows).toHaveCount(2);
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await rows.first().press("Enter");
  await expect(page.getByRole("dialog",{name:"Evidence details"})).toContainText(marker);
  await page.keyboard.press("Escape");
  await expect(rows.first()).toBeFocused();
  const peer = await request.get(`${userUrl}/ui/api/recall?query=${marker}&limit=10`,{headers:bearer(otherCredential.api_key)});
  expect(peer.status()).toBe(200);
  const contexts = (await peer.json()).data.results.map((item:{context:string})=>item.context).join(" ");
  expect(contexts.includes(`private workspace marker is ${marker}`)).toBe(false);
  expect(contexts.includes(`team_shared workspace marker is ${marker}`)).toBe(true);

  await expect(page.getByRole("link", { name: "Dream history" })).toHaveCount(0);
});

test("control navigation retains theme, guards unsaved settings, and restores global Logs scope", async ({ page, request }) => {
  async function createCredential(role: "manager" | "member") {
    const response = await request.post(`${controlUrl}/control/api/teams/${seedTeamId}/credentials`, {
      headers: bearer(controlToken), data: { name: `Unsaved ${role} ${Date.now()}`, role, scopes: ["read", "write"], rate_limit: 300 },
    });
    expect(response.status()).toBe(201);
    return (await response.json()).data as CreatedCredential;
  }
  const manager = await createCredential("manager");
  const member = await createCredential("member");
  await page.emulateMedia({ colorScheme: "light" });
  await openControlPanel(page);
  await page.getByRole("button", { name: new RegExp(escapeRegExp(seedTeamName)) }).click();
  await navigate(page, "Credentials");
  expect(new URL(page.url()).searchParams.get("team_id")).toBeTruthy();
  const filter = page.getByRole("searchbox", { name: "Filter credential names" });
  async function checkCredentialFilter(name: string, otherName: string, field: Locator) {
    const draft = await field.inputValue();
    await filter.fill(`  ${name.toUpperCase()}  `);
    await expect(field).toBeVisible();
    await expect(page.getByLabel(`Credential name ${otherName}`, { exact: true })).toBeHidden();
    await filter.fill("no matching credential inventory marker");
    await expect(page.getByText("No matching credentials", { exact: true })).toBeVisible();
    await filter.clear();
    await expect(field).toHaveValue(draft);
  }
  const rename = page.getByLabel(`Credential name ${manager.credential.name}`, { exact: true });
  await rename.fill("Keep unfinished Control rename");
  if (test.info().project.name === "chromium") {
    await checkCredentialFilter(manager.credential.name, member.credential.name, rename);
  }
  const rotate = page.getByRole("button", { name: `Regenerate API key for credential ${member.credential.name}`, exact: true });
  await rotate.click();
  await confirmAction(page, "Cancel");
  await expect(rename).toHaveValue("Keep unfinished Control rename");
  const reloaded = page.waitForResponse((response) => response.request().method() === "GET" && new URL(response.url()).pathname === `/control/api/teams/${seedTeamId}/credentials`);
  await rotate.click();
  await confirmAction(page, "Regenerate API key");
  await reloaded;
  await expect(rename).toHaveValue("Keep unfinished Control rename");
  if (test.info().project.name === "chromium") {
    await filter.fill("no matching credential inventory marker");
    await expect(page.getByLabel("Generated API key", { exact: true })).toBeVisible();
    await filter.clear();
  }
  await rename.fill(manager.credential.name);
  await navigate(page, "Service settings");
  await page.getByRole("button", { name: "Choose theme", exact: true }).click();
  await page.getByRole("menuitem", { name: "Dark", exact: true }).click();
  await page.getByRole("button", { name: /^Sign-in & endpoints/ }).click();
  const publicURL = page.getByLabel("Public base URL", { exact: true });
  await publicURL.fill("https://unsaved.example.com");
  await page.keyboard.press("Escape");
  await confirmAction(page, "Cancel");
  await expect(publicURL).toHaveValue("https://unsaved.example.com");
  await page.keyboard.press("Escape");
  await confirmAction(page, "Discard changes");
  const logsRequest = page.waitForRequest((request) => new URL(request.url()).pathname === "/control/api/logs");
  await navigate(page, "Logs");
  expect(new URL((await logsRequest).url()).searchParams.has("team_id")).toBe(false);
  await expect(page.getByRole("heading", { name: "Operation Logs", exact: true })).toBeVisible();
  await page.goBack();
  await expect(page.getByLabel("Find a setting")).toBeVisible();
  await page.goForward();
  await expect(page.getByRole("heading", { name: "Operation Logs", exact: true })).toBeVisible();
  const refreshedLogs = page.waitForRequest((request) => new URL(request.url()).pathname === "/control/api/logs");
  await page.reload();
  expect(new URL((await refreshedLogs).url()).searchParams.has("team_id")).toBe(false);
  await expect(page.locator("html")).toHaveAttribute("data-theme", "dark");
  await expectPageContained(page);
  await openUserPortal(page, manager.api_key);
  await navigate(page, "Team");
  const memberName = page.getByLabel(`Credential name ${member.credential.name}`, { exact: true });
  await memberName.fill("Keep unfinished Knowledge rename");
  if (test.info().project.name === "chromium") {
    await checkCredentialFilter(member.credential.name, manager.credential.name, memberName);
    await filter.fill(member.credential.name);
  }
  const refreshed = page.waitForResponse((response) => response.request().method() === "GET" && new URL(response.url()).pathname === "/ui/api/team/credentials");
  await page.getByRole("button", { name: "Refresh credentials", exact: true }).click();
  await refreshed;
  await expect(memberName).toHaveValue("Keep unfinished Knowledge rename");
  if (test.info().project.name === "chromium") {
    await expect(filter).toHaveValue(member.credential.name);
    await filter.clear();
  }
  await expectPageContained(page);
});

test("read-only user key cannot regenerate itself", async ({ page, request }, testInfo) => {
  const readOnly = await createTeamCredential(request, uniqueName("Read only", testInfo), ["read"]);

  await openUserPortal(page, readOnly.api_key);
  await expect(page.getByRole("button", { name: "Usage" })).toHaveCount(0);
  await navigate(page, "My credentials");

  await expect(page.getByRole("button", { name: /Regenerate key/i })).toBeDisabled();

  const telemetryResponse = await request.get(`${userUrl}/ui/api/telemetry?window=15m`, { headers: bearer(readOnly.api_key) });
  expect(telemetryResponse.status()).toBe(404);
});

test("write user key regenerates itself and invalidates the old key", async ({ page, request }, testInfo) => {
  const writable = await createTeamCredential(request, uniqueName("Writable", testInfo), ["read", "write"]);

  await openUserPortal(page, writable.api_key);
  await navigate(page, "My credentials");
  await page.getByRole("button", { name: /Regenerate key/i }).click();
  await confirmAction(page, "Regenerate key");

  const rotatedKey = page.getByLabel("Generated API key");
  await expect(rotatedKey).toHaveValue(/^dm_/);
  const newApiKey = await rotatedKey.inputValue();
  expect(newApiKey).not.toBe(writable.api_key);
  await expect
    .poll(() => page.evaluate(() => sessionStorage.getItem("denseMem.userApiKey")))
    .toBeNull();

  const oldSession = await request.get(`${userUrl}/ui/api/session`, { headers: bearer(writable.api_key) });
  expect(oldSession.status()).toBe(401);

  const newSession = await request.get(`${userUrl}/ui/api/session`, { headers: bearer(newApiKey) });
  expect(newSession.status()).toBe(200);
});

test("remembered API-key login uses a seven-day server session", async ({ page, request, browser }, testInfo) => {
  await setSSOCookieSecure(request, false);
  const writable = await createTeamCredential(request, uniqueName("Cookie session", testInfo), ["read", "write"]);

  await page.goto(`${userUrl}/ui/`);
  await page.getByLabel("API key").fill(writable.api_key);
  await page.getByRole("checkbox", { name: /7 days/i }).check();
  await page.getByRole("button", { name: "Sign in" }).click();
  await expect(page.getByLabel("Current workspace")).toBeVisible();

  const cookies = await page.context().cookies(`${userUrl}/ui/`);
  const sessionCookie = cookies.find((cookie) => cookie.name === "dense_mem_ui_session");
  const csrfCookie = cookies.find((cookie) => cookie.name === "dense_mem_ui_csrf");
  expect(sessionCookie).toBeDefined();
  expect(sessionCookie?.path).toBe("/ui");
  expect(sessionCookie?.httpOnly).toBe(true);
  expect(sessionCookie?.secure).toBe(false);
  expect(sessionCookie?.sameSite).toBe("Lax");
  expect((sessionCookie?.expires ?? 0) - Date.now() / 1000).toBeGreaterThan(6 * 24 * 60 * 60);
  expect(csrfCookie?.path).toBe("/ui");
  expect(csrfCookie?.httpOnly).toBe(false);
  expect(await page.evaluate(() => sessionStorage.getItem("denseMem.userApiKey"))).toBeNull();

  const storageState = await page.context().storageState();
  const freshContext = await browser.newContext({ storageState });
  const freshPage = await freshContext.newPage();
  try {
    await freshPage.goto(`${userUrl}/ui/`);
    await expect(freshPage.getByLabel("Current workspace")).toBeVisible();
    expect(await freshPage.evaluate(() => sessionStorage.getItem("denseMem.userApiKey"))).toBeNull();
  } finally {
    await freshContext.close();
  }

  const missingCsrfStatus = await page.evaluate(async () => {
    const response = await fetch("/ui/api/credential/rotate", {
      method: "POST",
      credentials: "include",
      headers: { "Content-Type": "application/json" },
      body: "{}",
    });
    return response.status;
  });
  expect(missingCsrfStatus).toBe(403);

  await navigate(page, "My credentials");
  await page.getByRole("button", { name: /Regenerate key/i }).click();
  await confirmAction(page, "Regenerate key");
  const rotatedKey = page.getByLabel("Generated API key");
  const newApiKey = await rotatedKey.inputValue();
  expect(newApiKey).not.toBe(writable.api_key);
  expect(await page.evaluate(() => sessionStorage.getItem("denseMem.userApiKey"))).toBeNull();

  const oldBearerSession = await request.get(`${userUrl}/ui/api/session`, { headers: bearer(writable.api_key) });
  expect(oldBearerSession.status()).toBe(401);
  const cookieSession = await page.evaluate(async () => {
    const response = await fetch("/ui/api/session", { credentials: "include" });
    return { status: response.status, body: await response.json() as UserSessionResponse };
  });
  expect(cookieSession.status).toBe(200);
  expect(cookieSession.body.data?.credential?.id).toBe(writable.credential.id);

  await page.getByRole("button", { name: /sign out/i }).click();
  await expect(page.getByLabel("API key", { exact: true })).toBeVisible();
  const remainingCookies = await page.context().cookies(`${userUrl}/ui/`);
  expect(remainingCookies.some((cookie) => cookie.name === "dense_mem_ui_session")).toBe(false);
  expect(remainingCookies.some((cookie) => cookie.name === "dense_mem_ui_csrf")).toBe(false);
});

test("user self-rotate endpoint rejects credential edits", async ({ request }, testInfo) => {
  const writable = await createTeamCredential(request, uniqueName("No edit", testInfo), ["read", "write"]);

  const response = await request.post(`${userUrl}/ui/api/credential/rotate`, {
    headers: bearer(writable.api_key),
    data: { name: "Renamed from user portal" },
  });

  expect(response.status()).toBe(422);
  const body = await response.json() as { message?: string };
  expect(body.message).toContain("does not accept editable fields");

  const session = await request.get(`${userUrl}/ui/api/session`, { headers: bearer(writable.api_key) });
  expect(session.status()).toBe(200);
});

test("user portal shows an invalid API key error", async ({ page }) => {
  await page.goto(`${userUrl}/ui/`);

  await page.getByLabel("API key").fill("wrong-key");
  await page.getByRole("button", { name: "Sign in" }).click();

  await expect(page.getByRole("alert")).toContainText(/invalid|auth/i);
});

async function openUserPortal(page: Page, apiKey: string) {
  await page.goto(`${userUrl}/ui/`);
  await page.getByLabel("API key").fill(apiKey);
  await page.getByRole("button", { name: "Sign in" }).click();
  await expect(page.getByLabel("Current workspace")).toBeVisible();
}

async function createTeamCredential(request: APIRequestContext, name: string, scopes: string[], teamID = seedTeamId): Promise<CreatedCredential> {
  const response = await request.post(`${controlUrl}/control/api/teams/${teamID}/credentials`, {
    headers: bearer(controlToken),
    data: { name, scopes, rate_limit: 300 },
  });
  if (response.status() !== 201) {
    throw new Error(`create credential failed: ${response.status()} ${await response.text()}`);
  }
  const payload = await response.json() as { data: CreatedCredential };
  return payload.data;
}

async function setSSOCookieSecure(request: APIRequestContext, enabled: boolean) {
  const response = await request.patch(`${controlUrl}/control/api/config/sso`, {
    headers: bearer(controlToken),
    data: { items: [{ key: "SSO_COOKIE_SECURE", value: String(enabled) }] },
  });
  expect(response.status()).toBe(200);
}

async function recallFeedbackEnabled(request: APIRequestContext) {
  const response = await request.get(`${controlUrl}/control/api/config/recall-feedback`, {
    headers: bearer(controlToken),
  });
  if (response.status() !== 200) {
    throw new Error(`get recall feedback config failed: ${response.status()} ${await response.text()}`);
  }
  const payload = await response.json() as { data?: { effective?: { enabled?: boolean } } };
  return payload.data?.effective?.enabled === true;
}

async function setRecallFeedback(request: APIRequestContext, enabled: boolean) {
  const response = await request.patch(`${controlUrl}/control/api/config/recall-feedback`, {
    headers: bearer(controlToken),
    data: { items: [{ key: "RECALL_FEEDBACK_ENABLED", value: enabled ? "true" : "false" }] },
  });
  if (response.status() !== 200) {
    throw new Error(`set recall feedback failed: ${response.status()} ${await response.text()}`);
  }
}

async function prometheusSamples(request: APIRequestContext, query: string) {
  const response = await request.get(`${prometheusUrl}/api/v1/query`, { params: { query } });
  expect(response.status()).toBe(200);
  const body = await response.json() as { status: string; data: { resultType: string; result: PrometheusSample[] } };
  expect(body.status).toBe("success");
  expect(body.data.resultType).toBe("vector");
  expect(Array.isArray(body.data.result)).toBe(true);
  return body.data.result;
}

async function expectSamples(request: APIRequestContext, query: string) {
  let samples: PrometheusSample[] = [];
  await expect.poll(async () => {
    samples = await prometheusSamples(request, query);
    return samples.length;
  }, { intervals: [1_000, 5_000, 10_000], timeout: 120_000 }).toBeGreaterThan(0);
  return samples;
}

let mcpRequestID = 0;

async function mcpCall(request: APIRequestContext, method: string, params: unknown, key = seedApiKey) {
  mcpRequestID += 1;
  const response = await request.post(`${userUrl}/mcp`, {
    headers: {
      ...bearer(key),
      Accept: "application/json",
      "MCP-Protocol-Version": "2025-11-25",
    },
    data: {
      jsonrpc: "2.0",
      id: mcpRequestID,
      method,
      params,
    },
  });
  if (response.status() !== 200) {
    throw new Error(`MCP ${method} failed: ${response.status()} ${await response.text()}`);
  }
  return await response.json() as Record<string, unknown>;
}

function mcpToolNames(response: Record<string, unknown>) {
  expect(response.error).toBeUndefined();
  const result = response.result;
  expect(isRecord(result)).toBe(true);
  if (!isRecord(result) || !Array.isArray(result.tools)) {
    return [];
  }
  return result.tools
    .map((tool) => (isRecord(tool) && typeof tool.name === "string" ? tool.name : ""))
    .filter(Boolean);
}

function mcpToolPayload(response: Record<string, unknown>) {
  expect(response.error).toBeUndefined();
  const result = response.result;
  expect(isRecord(result)).toBe(true);
  if (!isRecord(result) || !Array.isArray(result.content)) {
    throw new Error("MCP tool result content missing");
  }
  const first = result.content[0];
  if (!isRecord(first) || typeof first.text !== "string") {
    throw new Error("MCP tool result text missing");
  }
  return JSON.parse(first.text) as Record<string, unknown>;
}

function submissionEvidence(value: Record<string, unknown>) {
	const evidence = value.evidence;
	expect(Array.isArray(evidence) && evidence.length > 0).toBe(true);
	const first = Array.isArray(evidence) ? evidence[0] : undefined;
	expect(isRecord(first)).toBe(true);
	if (!isRecord(first)) {
		throw new Error("MCP response evidence missing");
	}
	return first;
}

function requiredString(value: Record<string, unknown>, field: string) {
  const result = value[field];
  if (typeof result !== "string" || result === "") {
    throw new Error(`MCP response missing ${field}`);
  }
  return result;
}



function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null;
}

async function expectNoShellOverlap(page: Page) {
  const boxes = await page.locator(".topbar, .primary-rail, .resource-rail, .detail-pane").evaluateAll((elements) => (
    elements.filter((element) => element.getBoundingClientRect().width > 0).map((element) => {
      const rect = element.getBoundingClientRect();
      return {
        className: element.className,
        left: rect.left,
        top: rect.top,
        right: rect.right,
        bottom: rect.bottom,
        width: rect.width,
        height: rect.height,
      };
    })
  ));
  for (const box of boxes) {
    expect(box.width).toBeGreaterThan(0);
    expect(box.height).toBeGreaterThan(0);
  }
  for (let i = 0; i < boxes.length; i += 1) {
    for (let j = i + 1; j < boxes.length; j += 1) {
      expect(rectanglesOverlap(boxes[i], boxes[j]), `${boxes[i].className} overlaps ${boxes[j].className}`).toBe(false);
    }
  }
}

function rectanglesOverlap(
  first: { left: number; top: number; right: number; bottom: number },
  second: { left: number; top: number; right: number; bottom: number },
) {
  return first.left < second.right && first.right > second.left && first.top < second.bottom && first.bottom > second.top;
}

async function expectMetricDetailContained(row: Locator, detail: Locator) {
  const geometry = await row.evaluate((element) => {
    const detailElement = element.querySelector<HTMLElement>(".metric-detail");
    const labelElement = element.querySelector<HTMLElement>(".metric-label");
    const valueElement = element.querySelector<HTMLElement>("strong");
    if (!detailElement || !labelElement || !valueElement) {
      throw new Error("metric row structure is incomplete");
    }
    const rowRect = element.getBoundingClientRect();
    const detailRect = detailElement.getBoundingClientRect();
    const labelRect = labelElement.getBoundingClientRect();
    const valueRect = valueElement.getBoundingClientRect();
    return {
      row: { left: rowRect.left, right: rowRect.right, bottom: rowRect.bottom },
      detail: { left: detailRect.left, right: detailRect.right, top: detailRect.top, bottom: detailRect.bottom },
      firstLineBottom: Math.max(labelRect.bottom, valueRect.bottom),
      clientWidth: detailElement.clientWidth,
      scrollWidth: detailElement.scrollWidth,
    };
  });

  expect(geometry.detail.left).toBeGreaterThanOrEqual(geometry.row.left);
  expect(geometry.detail.right).toBeLessThanOrEqual(geometry.row.right + 1);
  expect(geometry.detail.bottom).toBeLessThanOrEqual(geometry.row.bottom + 1);
  expect(geometry.detail.top).toBeGreaterThanOrEqual(geometry.firstLineBottom);
  expect(geometry.scrollWidth).toBeLessThanOrEqual(geometry.clientWidth + 1);
  await expect(detail).toHaveCSS("overflow-wrap", "anywhere");
  await expect(detail).toHaveCSS("white-space", "normal");
}

function uniqueName(prefix: string, testInfo: { project: { name: string }; workerIndex: number }) {
  const suffix = Math.random().toString(36).slice(2, 8);
  return `${prefix} ${testInfo.project.name} ${testInfo.workerIndex} ${suffix}`;
}

function escapeRegExp(value: string) {
  return value.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
}
