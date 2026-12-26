import AxeBuilder from "@axe-core/playwright";
import { navigate, openNavigation, confirmAction, expectPageContained } from "../tests-support/portal";
import { checkControlLayout } from "../tests-support/control-layout";
import { expect, type Locator, type Page, test } from "@playwright/test";
import type { TopicMaintenanceConfig, TopicMaintenanceStatus } from "../src/api";

const team = {
  id: "11111111-1111-4111-8111-111111111111",
  name: "Default",
  description: "",
  metadata: null,
  config: null,
  created_at: "2026-05-01T12:00:00Z",
  updated_at: "2026-05-01T12:00:00Z",
};

type TestKey = {
  id: string;
  team_id: string;
  name: string;
  key_suffix: string;
  memory_access: { private: { read: boolean; write: boolean }; team_shared: { read: boolean; write: boolean } };
  scopes: string[];
  role: "manager" | "member";
  rate_limit: number;
  last_used_at: string | null;
  expires_at: string | null;
  created_at: string;
};

const key: TestKey = {
  id: "22222222-2222-4222-8222-222222222222",
  team_id: team.id,
  name: "default credential",
  key_suffix: "abc123",
  memory_access: { private: { read: true, write: true }, team_shared: { read: true, write: true } },
  scopes: ["read", "write"],
  role: "manager",
  rate_limit: 120,
  last_used_at: "2026-05-02T13:00:00Z",
  expires_at: null,
  created_at: "2026-04-30T12:00:00Z",
};

type TestBan = {
  ip: string;
  reason: string;
  source: "auto" | "manual";
  failure_count: number;
  banned_at: string;
  expires_at: string | null;
  last_failed_at: string | null;
  metadata: Record<string, unknown> | null;
  revoked_at: string | null;
};

const ban: TestBan = {
  ip: "203.0.113.10",
  reason: "auth failures: AUTH_INVALID",
  source: "auto",
  failure_count: 11,
  banned_at: "2026-05-02T12:00:00Z",
  expires_at: null,
  last_failed_at: "2026-05-02T12:00:00Z",
  metadata: {},
  revoked_at: null,
};

const metrics = {
  window: {
    from: "2026-05-02T12:00:00Z",
    to: "2026-05-02T13:00:00Z",
    bucket_seconds: 60,
    retention_days: 30,
  },
  system: {
    requests: 42,
    errors: 2,
    avg_latency_ms: 18.5,
    max_latency_ms: 90,
  },
  dependencies: [
    { name: "postgres", status: "ok", latency_ms: 3 },
    { name: "verifier", status: "ok", latency_ms: 52 },
    { name: "embeddings", status: "ok", latency_ms: 41 },
    { name: "telemetry", status: "ok", latency_ms: 6 },
    { name: "search_readiness", status: "error", reason_code: "check_failed", latency_ms: 161 },
    { name: "redis", status: "degraded", reason_code: "single_node_mode", latency_ms: null },
  ],
  teams: [
    { team_id: team.id, team_name: "Default", requests: 42, errors: 2, avg_latency_ms: 18.5, max_latency_ms: 90 },
  ],
  keys: [
    { team_id: team.id, team_name: "Default", key_id: key.id, key_name: "default credential", key_suffix: "abc123", requests: 40, errors: 1, avg_latency_ms: 17, max_latency_ms: 80 },
  ],
  routes: [
    { route: "/ui/api/evidence/:id", method: "GET", status_class: "2xx", requests: 39, errors: 0, avg_latency_ms: 16, max_latency_ms: 70 },
  ],
};

const telemetryCards = [
  { id: "http_requests", label: "HTTP requests", unit: "requests", value: 42, status: "ready", available: true },
  { id: "http_errors", label: "HTTP errors", unit: "requests", value: 2, status: "ready", available: true },
  { id: "verifier_tokens", label: "Verifier tokens", unit: "tokens", value: 1200, status: "ready", available: true },
  { id: "embedding_tokens", label: "Embedding tokens", unit: "tokens", value: 3200, status: "ready", available: true },
  { id: "recalls", label: "Recall requests", unit: "requests", value: 9, status: "ready", available: true },
  { id: "avg_recall_results", label: "Avg recall results", unit: "results", value: 3.2, status: "ready", available: true },
  { id: "llm_recall_used_rate", label: "LLM recall used", unit: "percent", value: 80, status: "ready", available: true },
  { id: "llm_recall_answer_supported_rate", label: "LLM answer supported", unit: "percent", value: 70, status: "ready", available: true },
  { id: "llm_recall_quality_score", label: "LLM recall quality", unit: "percent", value: 75, status: "ready", available: true },
  { id: "llm_recall_missing_context_rate", label: "LLM missing context", unit: "percent", value: 10, status: "ready", available: true },
  { id: "llm_recall_irrelevant_rate", label: "LLM irrelevant recall", unit: "percent", value: 5, status: "ready", available: true },
  { id: "avg_http_latency", label: "Avg HTTP latency", unit: "ms", value: 18.5, status: "ready", available: true },
  { id: "avg_embedding_latency", label: "Avg embedding latency", unit: "ms", value: 44.2, status: "ready", available: true },
  { id: "avg_verifier_latency", label: "Avg verifier latency", unit: "ms", value: 112.8, status: "ready", available: true },
  { id: "avg_conflict_review_duration", label: "Avg conflict review", unit: "ms", value: 210.4, status: "ready", available: true },
  { id: "ai_cost_usd", label: "AI cost", unit: "USD", value: 0, status: "unavailable", available: false, reason_code: "pricing_missing", reason: "Pricing is not configured for this usage." },
];

const telemetrySeries = [
  { id: "http_rps", label: "HTTP requests", unit: "rps" },
  { id: "http_errors_rps", label: "HTTP errors", unit: "rps" },
  { id: "embedding_tokens", label: "Embedding tokens", unit: "tokens/s" },
  { id: "verifier_tokens", label: "Verifier tokens", unit: "tokens/s" },
  { id: "recalls", label: "Recall requests", unit: "requests/s" },
  { id: "recall_results", label: "Recall results", unit: "results" },
  { id: "llm_recall_used_rate", label: "LLM recall used", unit: "percent" },
  { id: "llm_recall_answer_supported_rate", label: "LLM answer supported", unit: "percent" },
  { id: "llm_recall_quality_score", label: "LLM recall quality", unit: "percent" },
  { id: "llm_recall_missing_context_rate", label: "LLM missing context", unit: "percent" },
  { id: "llm_recall_irrelevant_rate", label: "LLM irrelevant recall", unit: "percent" },
].map((series, index) => ({
  ...series,
  status: "ready",
  points: [
    { timestamp: "2026-05-02T12:00:00Z", value: index / 10 },
    { timestamp: "2026-05-02T13:00:00Z", value: index / 10 + 0.4 },
  ],
}));

const telemetry = {
  available: true,
  window: {
    key: "1h",
    from: "2026-05-02T12:00:00Z",
    to: "2026-05-02T13:00:00Z",
    step_seconds: 60,
    retention_days: 30,
  },
  scope: { type: "system" },
  cards: telemetryCards,
  windowed_cards: telemetryCards,
  current_cards: [],
  series: telemetrySeries,
  activity_series: telemetrySeries,
  state_series: [],
  status: "degraded",
  generated_at: "2026-05-02T13:00:00Z",
};

const operationLogs = [
  {
    id: "33333333-3333-4333-8333-333333333333",
    timestamp: "2026-06-15T10:30:00Z",
    severity: "INFO",
    severity_rank: 20,
    message: "control_http_request",
    source: "/home/mark/dense-mem/internal/observability/logger.go:186",
    team_id: null,
    profile_id: null,
    correlation_id: "",
    error: "",
    attrs: {
      method: "GET",
      uri: "/control/api/logs",
      route: "/control/api/logs",
      status: 200,
      request_id: "req-control-1",
    },
  },
  {
    id: "44444444-4444-4444-8444-444444444444",
    timestamp: "2026-06-15T10:29:40Z",
    severity: "DEBUG",
    severity_rank: 10,
    message: "sso login oidc claims read",
    source: "/home/mark/dense-mem/internal/service/sso_service.go:462",
    team_id: team.id,
    profile_id: key.id,
    correlation_id: "corr-sso-1",
    error: "",
    attrs: {
      provider_found: true,
      provider_kind: "generic_oidc",
      provider_enabled: true,
      group_count: 1,
      groups_from_userinfo: true,
      id_token_claim_count: 12,
      userinfo_claim_count: 11,
    },
  },
];

const recallFeedbackEvents = [
  {
    recall_id: "rec_1234567890",
    created_at: "2026-06-23T10:00:00Z",
    updated_at: "2026-06-23T10:01:00Z",
    feedback_at: "2026-06-23T10:01:00Z",
    team_id: team.id,
    profile_id: key.id,
    key_id: key.id,
    auth_method: "api_key",
    tool_name: "recall_memory",
    query: "Why was recall bad?",
    tool_args: {
      input: { query: "Why was recall bad?", limit: 5 },
      effective: { query: "Why was recall bad?", limit: 5 },
    },
    result_refs: [
      { type: "evidence", id: "evidence-1", rank: 1, tier: "evidence", final_score: 0.74, status_at_recall: "active" },
    ],
    result_count: 1,
    snapshot_state: "captured",
    used: true,
    answer_supported: false,
    quality: "low",
    missing_context: true,
    irrelevant: false,
    feedback_comment: "Returned stale UI notes instead of the requested button pattern. SearchPanel disabled-state and listbox accessibility pattern.",
    irrelevant_result_refs: [{ type: "evidence", id: "evidence-1", rank: 1 }],
    resolved_results: [
      {
        type: "evidence",
        id: "evidence-1",
        rank: 1,
        resolution_status: "found",
        current_status: "retracted",
        current: { context: "The obsolete evidence has been retracted.", status: "retracted" },
        ref: { type: "evidence", id: "evidence-1", rank: 1, tier: "evidence", status_at_recall: "active" },
      },
    ],
  },
  {
    recall_id: "rec_pending",
    created_at: "2026-06-23T10:02:00Z",
    updated_at: "2026-06-23T10:02:00Z",
    feedback_at: null,
    team_id: team.id,
    profile_id: key.id,
    key_id: key.id,
    auth_method: "api_key",
    tool_name: "recall_memory",
    query: "Pending recall waiting",
    tool_args: {},
    result_refs: [],
    result_count: 0,
    snapshot_state: "captured",
    quality: "",
  },
];







type TestProfile = typeof team;

for (const width of [1440, 768, 390]) for (const theme of ["light", "dark"] as const) {
  test(`redesign control ${width}px ${theme}: accessible navigation, forms and history`, async ({ page }, testInfo) => {
    const pageErrors: string[] = [];
    page.on("pageerror", (error) => pageErrors.push(error.message));
    await page.setViewportSize({ width, height: 1000 });
    await page.emulateMedia({ colorScheme: theme, reducedMotion: "reduce" });
    await mockApi(page, { teams: [team], keys: [key] });
    await checkControlLayout(page, testInfo, width, theme);
    expect(pageErrors).toEqual([]);
  });
}

test("team creation flow", async ({ page }) => {
  await mockApi(page, { teams: [team], keys: [] });
  await openPortal(page);

  await page.getByRole("button", { name: "New team" }).click();
  await page.getByLabel("Name").first().fill(" Work Team ");
  await page.getByLabel("Description").first().fill(" for work ");
  const submitted = page.waitForRequest((request) => request.method() === "POST" && request.url().endsWith("/control/api/teams"));
  await page.getByRole("button", { name: /^Create$/ }).click();
  expect((await submitted).postDataJSON()).toEqual({ name: "Work Team", description: "for work" });
  await expect(page.getByRole("heading", { name: "Work Team" })).toBeVisible();
});

test("team creation keeps the draft on conflict", async ({ page }) => {
  await mockApi(page, { teams: [team], keys: [] });
  await openPortal(page);
  await page.route("**/control/api/teams", (route) => route.request().method() !== "POST"
    ? route.fallback()
    : route.fulfill({ status: 409, json: { code: "conflict", reason_code: "team_name_conflict", message: "Team name already exists." } }));
  await page.getByRole("button", { name: "New team" }).click();
  const dialog = page.getByRole("dialog", { name: "Create team" });
  await dialog.getByLabel("Name", { exact: true }).fill("default");
  await dialog.getByLabel("Description").fill("still editing");
  await dialog.getByRole("button", { name: "Create", exact: true }).click();
  await expect(dialog.getByRole("alert")).toHaveText("Team name already exists.");
  await expect(dialog.getByLabel("Name", { exact: true })).toHaveValue("default");
  await expect(dialog.getByLabel("Description")).toHaveValue("still editing");
  await expect(dialog.getByRole("button", { name: "Create", exact: true })).toBeEnabled();
});

test("API key creation shows plaintext once", async ({ page }) => {
  await mockApi(page, { teams: [team], keys: [] });
  await openPortal(page);

  await navigate(page, "Credentials");
  await page.getByLabel("Role").selectOption("member");
  await page.getByLabel("Write").uncheck();
  await page.getByRole("button", { name: "Create credential" }).click();

  await expect(page.getByLabel("Generated API key")).toHaveValue("dm_plain_once");
  await page.getByRole("button", { name: "Dismiss API key" }).click();
  await expect(page.getByLabel("Generated API key")).toBeHidden();
});

test("team and credential names update and credential key regenerates", async ({ page }) => {
  const other = { ...key, id: "55555555-5555-4555-8555-555555555555", name: "Other credential", role: "member" as const };
  await mockApi(page, { teams: [team], keys: [key, other] });
  await openPortal(page);

  await navigate(page, "Team settings");
  await page.locator("#team-name").fill("Renamed Team");
  await page.getByRole("button", { name: /^Save$/ }).click();
  await expect(page.getByRole("heading", { name: "Renamed Team" })).toBeVisible();

  await navigate(page, "Credentials");
  await page.getByLabel("Credential name default credential").fill("Research credential");
  await page.getByRole("button", { name: /Save credential default credential/ }).click();
  await expect(page.getByLabel("Credential name Research credential")).toHaveValue("Research credential");

  await page.getByRole("button", { name: /Regenerate API key for credential Research credential/ }).click();
  await confirmAction(page, "Regenerate API key");
  await expect(page.getByLabel("Generated API key")).toHaveValue("dm_rotated_once");
  const unfinished = page.getByLabel("Credential name Research credential", { exact: true });
  await unfinished.fill("Unfinished rename");
  await page.getByRole("button", { name: "Regenerate API key for credential Other credential", exact: true }).click();
  await confirmAction(page, "Cancel");
  await expect(unfinished).toHaveValue("Unfinished rename");
  const reloaded = page.waitForResponse((response) => response.request().method() === "GET" && new URL(response.url()).pathname === `/control/api/teams/${team.id}/credentials`);
  await page.getByRole("button", { name: "Regenerate API key for credential Other credential", exact: true }).click();
  await confirmAction(page, "Regenerate API key");
  await reloaded;
  await expect(unfinished).toHaveValue("Unfinished rename");
});

test("team credential list and delete flow", async ({ page }) => {
  await mockApi(page, { teams: [team], keys: [key] });
  await openPortal(page);

  await navigate(page, "Credentials");
  await expect(page.getByText("******abc123")).toBeVisible();
  const keyRow = page.getByRole("row", { name: /abc123/ });
  await expect(keyRow.getByLabel("Read")).toBeChecked();
  await expect(keyRow.getByLabel("Write")).toBeChecked();
  await expect(keyRow.getByText(/May/)).toBeVisible();
  await page.getByRole("button", { name: /Delete credential default credential/ }).click();
  await confirmAction(page, "Delete");

  await expect(page.getByRole("button", { name: /Delete credential default credential/ })).toBeHidden();
  await expect(page.getByText("******abc123")).toBeHidden();
});

test("IP ban list and clear reset flow", async ({ page }, testInfo) => {
  await mockApi(page, { teams: [team], keys: [key], bans: [{ ...ban, metadata: { last_request: {
    id: "request-fixture", captured_at: ban.banned_at, method: "POST", url: "/mcp", route: "/mcp", reason: "AUTH_INVALID", message: "invalid api key", auth_scheme: "bearer", credential_fingerprint: "a".repeat(64),
    headers: { Authorization: ["[REDACTED]"], "X-Example": ["first", "second"] }, body: '{"password":"ordinary request content"}',
    header_capture: { state: "captured", bytes: 100, limit: 16384 }, body_capture: { state: "captured", bytes: 39, limit: 65536 }, url_capture: { state: "captured", bytes: 4, limit: 8192 },
  } } }] });
  await openPortal(page);

  await navigate(page, "IP bans");
  await expect(page.getByText("203.0.113.10")).toBeVisible();
  await expect(page.getByRole("row", { name: /203.0.113.10/ })).toContainText("11");
	await page.getByRole("button", { name: "View request for 203.0.113.10" }).click();
	await expect(page.getByLabel("Request headers")).toContainText("Authorization: [REDACTED]");
	await expect(page.getByLabel("Request headers")).toContainText("X-Example: second");
	await expect(page.getByLabel("Request body")).toHaveText('{"password":"ordinary request content"}');
	if (testInfo.project.name === "chromium") await expect(page.locator(".security-table .log-raw-row")).toBeVisible();
	else await expect(page.getByRole("dialog")).toBeVisible();
	await expectPageContained(page);
	const close = page.getByRole("button", { name: "Close details panel" });
	if (testInfo.project.name === "mobile") {
	  await expect.poll(() => page.locator(".contextual-sheet").evaluate((element) => { const rect = element.getBoundingClientRect(); return rect.left >= 0 && rect.right <= innerWidth + 1; })).toBe(true);
	}
	await expect.poll(() => page.locator(".security-request-details dt").evaluateAll((labels) => labels.every((label) => label.scrollWidth <= label.clientWidth + 1))).toBe(true);
	await page.screenshot({ path: testInfo.outputPath("ip-ban-request.png"), fullPage: testInfo.project.name === "chromium" });
	if (testInfo.project.name === "mobile") await close.click();
	await expect(page.locator(".contextual-sheet")).toBeHidden();
	if (testInfo.project.name === "chromium") await expect(page.locator(".security-table .log-raw-row")).toBeVisible();
	await page.evaluate(() => window.scrollTo(0, 0));
	await expect.poll(() => page.evaluate(() => scrollY)).toBe(0);
	await expectNoShellOverlap(page);

  await page.getByRole("button", { name: /Clear IP ban and reset strikes for 203.0.113.10/ }).click();
  await confirmAction(page, "Clear IP ban");

  await expect(page.getByText("203.0.113.10")).toBeHidden();
});

test("IP ban request omission and legacy states", async ({ page }) => {
  await mockApi(page, { teams: [team], keys: [key], bans: [ban, { ...ban, ip: "203.0.113.11", source: "manual" }, { ...ban, ip: "203.0.113.12", metadata: { last_request: {
    id: "oversized-fixture", captured_at: ban.banned_at, method: "POST", url: "/mcp", route: "/mcp", reason: "AUTH_INVALID", message: "invalid key", auth_scheme: "bearer", body: "",
    header_capture: { state: "unavailable", reason: "protection_unavailable", bytes: 0, limit: 16384 }, body_capture: { state: "unavailable", reason: "size_limit", bytes: 65537, limit: 65536 }, url_capture: { state: "captured", bytes: 4, limit: 8192 },
  } } }] });
  await openPortal(page);
  await navigate(page, "IP bans");
  await expect(page.getByText("Request details unavailable", { exact: true })).toBeVisible();
  await expect(page.getByText("Not applicable", { exact: true })).toBeVisible();
  await page.getByRole("button", { name: "View request for 203.0.113.12" }).click();
  await expect(page.getByText(/Body unavailable: size_limit/)).toBeVisible();
  await expect(page.getByText(/Headers unavailable: protection_unavailable/)).toBeVisible();
  await expectPageContained(page);
  const close = page.getByRole("button", { name: "Close details panel" });
  if (await close.isVisible()) { await close.click(); await expect(page.locator(".contextual-sheet")).toBeHidden(); }
  await page.evaluate(() => window.scrollTo(0, 0));
  await expect.poll(() => page.evaluate(() => scrollY)).toBe(0);
  await expectNoShellOverlap(page);
});

test("team overview keeps request metrics after the Metrics tab is retired", async ({ page }) => {
  const calls = await mockApi(page, { teams: [team], keys: [key] });
  await openPortal(page);
  await navigate(page, "Overview");

  await expect(page.getByRole("button", { name: /^Metrics$/ })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Open Metrics" })).toHaveCount(0);
  await expect(page.getByLabel("Team activity")).toContainText("HTTP requests");
  await expect(page.getByLabel("Team activity")).toContainText("42");
  await expect(page.getByLabel("Recent alerts")).toContainText("Request errors detected");
  await expect.poll(() => calls.metricsUrls.some((url) => url.includes("window_minutes=60"))).toBe(true);
  await expectNoShellOverlap(page);
});

test("logs tab renders structured details and raw output", async ({ page }) => {
  const calls = await mockApi(page, { teams: [team], keys: [key] });
  await openPortal(page);

  await navigate(page, "Logs");
  await expect(page.locator(".resource-rail")).toHaveCount(0);

  await expect(page.getByText("GET /control/api/logs status 200")).toBeVisible();
  await expect(page.getByText("control_http_request", { exact: true }).first()).toBeVisible();
  await page.getByRole("button", { name: "Inspect log control_http_request" }).first().click();
  await expect(page.getByRole("dialog")).toContainText("req-control-1");
  await page.getByText("Raw log", { exact: true }).click();
  await expect(page.getByLabel("Raw log body control_http_request")).toContainText('"msg": "control_http_request"');
  await expectNoShellOverlap(page);

  if (await page.locator(".contextual-sheet").isVisible()) await page.keyboard.press("Escape");
  await page.getByRole("button",{name:"Inspect log sso login oidc claims read"}).click();
  await expect(page.getByRole("dialog")).toContainText("generic_oidc");
  await page.keyboard.press("Escape");
  await page.getByLabel("Rows").selectOption("25");
  await expect.poll(() => calls.logUrls.some((url) => url.includes("limit=25"))).toBe(true);
});

test("recall feedback tab renders query, params, result ids, and resolved state", async ({ page }) => {
  const calls = await mockApi(page, { teams: [team], keys: [key] });
  await openPortal(page);

  await navigate(page, "Recall feedback");

  await expect(page.getByText("Why was recall bad?")).toBeVisible();
  await expect(page.getByText("Pending recall waiting")).toHaveCount(0);
  await expect(page.getByText("missing context", { exact: true })).toBeVisible();
  await page.getByLabel("Include pending").check();
  await expect(page.getByText("Pending recall waiting")).toBeVisible();
  await expect.poll(() => calls.recallFeedbackUrls.some((url) => url.includes("include_pending=true"))).toBe(true);

  await page.getByRole("button", { name: /View recall feedback rec_1234567890/ }).click();
  const resultRefs = page.getByRole("table", { name: "Recall feedback result refs" });
  await expect(resultRefs.getByRole("row", { name: /evidence-1/ })).toBeVisible();
  const commentDetails = page.getByRole("table", { name: "Recall feedback comment details" });
  await expect(commentDetails.getByText("Returned stale UI notes instead of the requested button pattern. SearchPanel disabled-state and listbox accessibility pattern.")).toBeVisible();
  await expect(commentDetails.getByText("#1 evidence:evidence-1")).toBeVisible();
  await expect(resultRefs.getByText("The obsolete evidence has been retracted.")).toBeVisible();
  await expect(page.getByLabel(/Raw recall feedback rec_1234567890/)).toContainText('"feedback_comment"');
  await expectNoShellOverlap(page);

  if (await page.locator(".contextual-sheet").isVisible()) await page.keyboard.press("Escape");
  await page.getByLabel("Quality").selectOption("low");
  await expect.poll(() => calls.recallFeedbackUrls.some((url) => url.includes("quality=low"))).toBe(true);
});



test("team workspace header stays compact across team tabs", async ({ page }) => {
  await mockApi(page, { teams: [team], keys: [key] });
  await openPortal(page);

  const heights: number[] = [];
  for (const tab of ["Overview", "Credentials", "Team settings"]) {
    await navigate(page, tab);
    const box = await page.locator(".team-workspace-header").boundingBox();
    expect(box, `${tab} header was not rendered`).not.toBeNull();
    heights.push(box?.height ?? 0);
  }

  expect(Math.max(...heights), `team header heights: ${heights.join(", ")}`).toBeLessThanOrEqual(125);
  expect(Math.max(...heights) - Math.min(...heights), `team header heights: ${heights.join(", ")}`).toBeLessThanOrEqual(8);
});

test("top signals keeps long dependency diagnostics inside its metric row", async ({ page }) => {
  await mockApi(page, { teams: [team], keys: [key] });
  await openPortal(page);
  await navigate(page, "Overview");

  const topSignals = page.getByLabel("Top signals");
  const dependencyRow = topSignals.locator(".metric-row", { hasText: "Dependency checks" });
  const detail = dependencyRow.locator(".metric-detail");
  await expect(dependencyRow).toContainText("4/6");
  await expect(detail).toContainText("search_readiness · check_failed · 161 ms");
  await expect(detail).toContainText("redis · single_node_mode · latency n/a");
  await expectMetricDetailContained(dependencyRow, detail);
});

test("config tab opens the filtered settings directory and retention drawer", async ({ page }) => {
  await mockApi(page, { teams: [team], keys: [key] });
  await openPortal(page);

  await navigate(page, "Service settings");

  await page.getByLabel("Find a setting").fill("logs");
  await page.getByRole("button", { name: /^Log retention/ }).click();
  await expect(page.getByRole("dialog", { name: "Log retention" })).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(page.getByLabel("Find a setting")).toHaveValue("logs");
  await expectNoShellOverlap(page);
});

test("recall feedback retention config saves from control portal", async ({ page }) => {
  const calls = await mockApi(page, { teams: [team], keys: [key] });
  await openPortal(page);

  await navigate(page, "Service settings");
  await page.getByRole("button", { name: /^Feedback collection/ }).click();

  await expect(page.getByLabel("Investigation retention days")).toHaveValue("30");
  await page.getByLabel("Investigation retention days").fill("45");
  await page.getByRole("button", { name: "Review changes", exact: true }).click();
  await page.getByRole("button", { name: /Save config/ }).click();

  await expect.poll(() => calls.recallConfigBodies.some((body) => (
    body.items.some((item) => item.key === "RECALL_FEEDBACK_RETENTION_DAYS" && item.value === "45")
  ))).toBe(true);
});

test("team delete flow", async ({ page }) => {
  await mockApi(page, { teams: [team], keys: [key] });
  await openPortal(page);

  await navigate(page, "Team settings");
  await page.getByRole("button", { name: /^Delete$/ }).click();
  await confirmAction(page, "Delete team");

  await expect(page.getByLabel("Control details").getByRole("heading", { name: "Create your first team" })).toBeVisible();
});

test("auth token failure", async ({ page }) => {
  await page.route("**/control/auth/session", async (route) => {
    await route.fulfill({ status: 401, json: { message: "invalid token" } });
  });
  await page.route("**/control/api/session", async (route) => {
    await route.fulfill({ status: 401, contentType: "application/json", body: JSON.stringify({ message: "invalid token" }) });
  });
  await page.goto("/");

  await page.getByLabel("Control token").fill("wrong");
  await page.getByRole("button", { name: "Unlock" }).click();

  await expect(page.getByRole("alert")).toContainText("invalid token");
});

for (const colorScheme of ["light", "dark"] as const) {
  test(`workspace errors remain accessible inside mobile navigation in ${colorScheme}`, async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 });
    await page.emulateMedia({ colorScheme });
    await mockApi(page, { teams: [team], keys: [key] });
    await openPortal(page);
    let finishRequest!: () => void;
    const pending = new Promise<void>((resolve) => { finishRequest = resolve; });
    await page.route(/\/control\/api\/teams(?:\?|$)/, async (route) => {
      await pending;
      await route.fulfill({ status: 503, contentType: "application/json", body: JSON.stringify({ message: "Team directory unavailable" }) });
    });
    await page.getByRole("button", { name: "Refresh teams", exact: true }).click();
    const navigation = page.getByRole("dialog", { name: "Control navigation" });
    try {
      await openNavigation(page);
      await expect(navigation).toBeVisible();
    } finally {
      finishRequest();
    }
    await expect(navigation.getByRole("alert")).toHaveText("Team directory unavailable");
    await expect(page.getByRole("alert")).toHaveCount(1);
    expect((await new AxeBuilder({ page }).withTags(["wcag2a", "wcag2aa", "wcag21aa"]).analyze()).violations).toEqual([]);
    await expectPageContained(page);
    await page.keyboard.press("Escape");
    await expect(navigation).toBeHidden();
    await expect(page.getByRole("alert").filter({ hasText: /^Team directory unavailable$/ })).toBeVisible();
  });
}

test("responsive portal layout", async ({ page }) => {
  await mockApi(page, { teams: [team], keys: [key] });
  await openPortal(page);

  await expect(page.getByLabel("Current workspace")).toContainText("Service");
  await expect(page.getByRole("heading", { name: "Teams" })).toBeVisible();
  const shellMinHeight = await page.locator(".app-shell").evaluate((element) => Number.parseFloat(getComputedStyle(element).minHeight));
  expect(shellMinHeight).toBeGreaterThanOrEqual((page.viewportSize()?.height ?? 0) - 1);
  await expect(page.locator(".topbar")).toHaveCSS("position", "sticky");
  if ((page.viewportSize()?.width ?? 0) >= 768) {
    await expect(page.locator(".primary-rail")).toBeVisible();
    await expect(page.locator(".primary-rail")).toHaveCSS("position", "sticky");
  } else {
    await expect(page.getByRole("button", { name: "Open navigation" })).toBeVisible();
  }
  await expect(page.locator(".resource-rail")).toHaveCount(0);
  await navigate(page, "Credentials");
  await expect(page.getByRole("heading", { name: "Credentials" })).toBeVisible();
  await expectNoShellOverlap(page);

  await expectPageContained(page);
});

async function openPortal(page: Page) {
  await page.goto("/");
  await page.getByLabel("Control token").fill("secret");
  await page.getByRole("button", { name: "Unlock" }).click();
  await expect(page.getByRole("heading", { name: "Teams" })).toBeVisible();
  await expect(page.getByRole("button", { name: /Default/ })).toBeVisible();
}

async function expectNoShellOverlap(page: Page) {
  const overflow = await page.evaluate(() => ({
    viewportWidth: window.innerWidth,
    documentWidth: Math.max(document.documentElement.scrollWidth, document.body.scrollWidth),
    tableWraps: Array.from(document.querySelectorAll(".table-wrap")).map((element) => ({
      className: element.className,
      clientWidth: element.clientWidth,
      scrollWidth: element.scrollWidth,
    })),
    navContainers: Array.from(document.querySelectorAll(".workspace, .detail-pane, .primary-rail, .top-nav-tabs, .rail-tabs, .team-workspace-tabs, .config-tabs")).map((element) => ({
      className: element.className,
      clientWidth: element.clientWidth,
      scrollWidth: element.scrollWidth,
    })),
  }));
  expect(overflow.documentWidth).toBeLessThanOrEqual(overflow.viewportWidth + 1);
  await expectPageContained(page);
  for (const navContainer of overflow.navContainers) {
    expect(navContainer.scrollWidth, `${navContainer.className} overflowed horizontally`).toBeLessThanOrEqual(navContainer.clientWidth + 1);
  }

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
    const style = getComputedStyle(detailElement);
    return {
      row: { left: rowRect.left, right: rowRect.right, bottom: rowRect.bottom },
      detail: { left: detailRect.left, right: detailRect.right, top: detailRect.top, bottom: detailRect.bottom },
      firstLineBottom: Math.max(labelRect.bottom, valueRect.bottom),
      clientWidth: detailElement.clientWidth,
      scrollWidth: detailElement.scrollWidth,
      overflowWrap: style.overflowWrap,
      whiteSpace: style.whiteSpace,
    };
  });

  expect(geometry.detail.left).toBeGreaterThanOrEqual(geometry.row.left);
  expect(geometry.detail.right).toBeLessThanOrEqual(geometry.row.right + 1);
  expect(geometry.detail.bottom).toBeLessThanOrEqual(geometry.row.bottom + 1);
  expect(geometry.detail.top).toBeGreaterThanOrEqual(geometry.firstLineBottom);
  expect(geometry.scrollWidth).toBeLessThanOrEqual(geometry.clientWidth + 1);
  expect(geometry.overflowWrap).toBe("anywhere");
  expect(geometry.whiteSpace).toBe("normal");
  await expect(detail).toBeVisible();
}

async function mockApi(page: Page, state: { teams: TestProfile[]; keys: TestKey[]; bans?: TestBan[] }) {
  const calls = {
    metricsUrls: [] as string[],
    logUrls: [] as string[],
    recallFeedbackUrls: [] as string[],
    recallConfigBodies: [] as Array<{ items: Array<{ key: string; value: string }> }>,
  };
  let teams = [...state.teams];
  let keys = [...state.keys];
  let bans = [...(state.bans ?? [])];
  let authenticated = false;
  await page.route("**/control/auth/**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    if (path === "/control/auth/providers") return route.fulfill({ json: { data: [] } });
    if (path === "/control/auth/session" && route.request().method() === "POST") {
      if (route.request().headers()["x-control-portal-token"] !== "secret") {
        return route.fulfill({ status: 401, json: { message: "invalid token" } });
      }
      authenticated = true;
      return route.fulfill({ status: 204 });
    }
    if (path === "/control/auth/logout" && route.request().method() === "POST") {
      authenticated = false;
      return route.fulfill({ status: 204 });
    }
    return route.fulfill({ status: 404, json: { message: "Not Found" } });
  });
  const topicPolicy = { enabled: true, cadence_hours: 12 as const, start_time_local: "03:00", timezone: "UTC", model: "maintenance-model", max_concurrency: 1, context_window_tokens: 300000, settings_version: "1" };
  let topicConfig: TopicMaintenanceConfig = {
    update_time: "2026-10-18T12:00:00Z", effective: topicPolicy,
    items: Object.entries({ TOPIC_MAINTENANCE_ENABLED: "true", TOPIC_MAINTENANCE_CADENCE_HOURS: "12", TOPIC_MAINTENANCE_START_TIME_LOCAL: "03:00", TOPIC_MAINTENANCE_MODEL: "maintenance-model", TOPIC_MAINTENANCE_MAX_CONCURRENCY: "1", TOPIC_MAINTENANCE_CONTEXT_WINDOW_TOKENS: "300000" }).map(([key, value]) => ({ key, value, effective_value: value, updated_at: "2026-10-18T12:00:00Z" })),
  };
  const topicUsage = { attempts: 10, unreconciled_attempts: 1, unavailable_usage_attempts: 1, partial_usage_attempts: 0, reported_input_tokens: 144000, reported_output_tokens: 34000, reported_total_tokens: 178000 };
  const topicStatus: TopicMaintenanceStatus = {
    active_work: 1, usage: topicUsage, historical_usage: topicUsage,
    observed_at: "2026-10-18T12:00:00Z", enabled: true, paused: false, discovery_complete: false, coverage_complete: false,
    counts: { eligible: 1024, organized: 842, pending: 112, failed: 8, ambiguous: 18 }, pending_policy: topicPolicy,
    window: { id: "window-a", starts_at: "2026-10-18T03:00:00Z", ends_at: "2026-10-18T15:00:00Z", policy: topicPolicy, usage: topicUsage },
  };
  let recallFeedbackConfig = {
    update_time: "2026-06-16T12:00:00Z",
    items: [
      { key: "RECALL_FEEDBACK_ENABLED", value: "true", effective_value: "true", updated_at: "2026-06-16T12:00:00Z" },
      { key: "RECALL_FEEDBACK_RETENTION_DAYS", value: "30", effective_value: "30", updated_at: "2026-06-16T12:00:00Z" },
    ],
    effective: { enabled: true, retention_days: 30 },
  };
  await page.route("**/control/api/**", async (route) => {
    const url = route.request().url();
    const method = route.request().method();

    if (url.includes("/evidence-conflicts?")) return route.fulfill({ json: { data: { items: [1, 2, 3].map((index) => ({ team_id: team.id, conflict_id: `${index}1111111-1111-4111-8111-111111111111`, space_id: "shared-space", space_generation: 1, kind: "evidence_conflict", status: "open", version: 1, created_at: "2026-10-18T12:00:00Z", updated_at: "2026-10-18T12:00:00Z", positions: [{ position_id: `position-${index}`, evidence_id: `evidence-${index}`, occurrence_id: `occurrence-${index}`, quote: "A bounded cited position", span_start: 0, span_end: 23, authority: "primary", submitted: true, created_at: "2026-10-18T12:00:00Z" }] })), next_cursor: null } } });
    if (url.includes("/conflicts/queue")) return route.fulfill({ json: { data: { items: [], next_cursor: null, summary: { open_count: 0, overdue_count: 0, active_lease_count: 0, expired_lease_count: 0, failed_assessment_count_24h: 0, lww_resolution_count_24h: 0, pending_derived_task_count: 0, failed_derived_task_count: 0, oldest_open_age_seconds: 0, oldest_overdue_age_seconds: 0, collected_at: "2026-10-18T12:00:00Z" } } } });

    if (url.includes("/config/topic-maintenance")) {
      if (method === "PATCH") {
        const values = route.request().postDataJSON().items as Array<{ key: string; value: string }>;
        topicConfig = { ...topicConfig, items: topicConfig.items.map((item) => ({ ...item, value: values.find((value) => value.key === item.key)?.value ?? item.value })) };
      }
      return route.fulfill({ json: { data: topicConfig } });
    }
    if (url.endsWith("/search/convergence")) {
      return route.fulfill({ json: { data: { headings: { discovered: true, completed: 42, remaining: 3, skipped: 2, failed: 0, vectors: 87, retrying: 1 } } } });
    }
    if (url.endsWith("/topic-maintenance/status")) return route.fulfill({ json: { data: topicStatus } });
    if (url.includes("/topic-maintenance/runs?")) return route.fulfill({ json: { data: { runs: [] } } });

    if (url.endsWith("/session")) {
      if (!authenticated) {
        return route.fulfill({ status: 401, contentType: "application/json", body: JSON.stringify({ message: "missing token" }) });
      }
      return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ data: { authenticated: true, auth_method: "token" } }) });
    }
    if (url.includes("/telemetry") && method === "GET") {
      return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ data: telemetry }) });
    }
    if (url.includes("/metrics") && method === "GET") {
      calls.metricsUrls.push(url);
      return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ data: metrics }) });
    }
    if (url.includes("/config/general") && method === "GET") {
      return route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          data: {
            update_time: "2026-06-16T09:00:00Z",
            items: [{ key: "APP_TIMEZONE", value: "Local", effective_value: "Local", updated_at: "2026-06-16T09:00:00Z" }],
            effective: { timezone: "Local" },
          },
        }),
      });
    }
    if (url.includes("/config/sso") && method === "GET") {
      return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ data: { update_time: "2026-06-09T12:00:00Z", items: [] } }) });
    }


    if (url.includes("/config/operation-logs") && method === "GET") {
      return route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          data: {
            update_time: "2026-06-14T12:00:00Z",
            items: [{ key: "OPERATION_LOG_RETENTION_DAYS", value: "30", effective_value: "30", updated_at: "2026-06-14T12:00:00Z" }],
            effective: { retention_days: 30 },
          },
        }),
      });
    }
    if (url.includes("/config/recall-feedback") && method === "GET") {
      return route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({ data: recallFeedbackConfig }),
      });
    }
    if (url.includes("/config/recall-feedback") && method === "PATCH") {
      const body = route.request().postDataJSON() as { items: Array<{ key: string; value: string }> };
      calls.recallConfigBodies.push(body);
      recallFeedbackConfig = {
        ...recallFeedbackConfig,
        update_time: "2026-06-16T12:01:00Z",
        items: recallFeedbackConfig.items.map((item) => {
          const update = body.items.find((candidate) => candidate.key === item.key);
          return update ? { ...item, value: update.value, effective_value: update.value, updated_at: "2026-06-16T12:01:00Z" } : item;
        }),
        effective: {
          enabled: body.items.find((item) => item.key === "RECALL_FEEDBACK_ENABLED")?.value === "true",
          retention_days: Number(body.items.find((item) => item.key === "RECALL_FEEDBACK_RETENTION_DAYS")?.value ?? "30"),
        },
      };
      return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ data: recallFeedbackConfig }) });
    }
    if (url.includes("/control/api/recall-feedback-events/rec_1234567890") && method === "GET") {
      return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ data: recallFeedbackEvents[0] }) });
    }
    if (url.includes("/control/api/recall-feedback-events") && method === "GET") {
      const parsedUrl = new URL(url);
      const limit = Number(parsedUrl.searchParams.get("limit") ?? "100");
      const offset = Number(parsedUrl.searchParams.get("offset") ?? "0");
      const quality = parsedUrl.searchParams.get("quality") ?? "";
      const includePending = parsedUrl.searchParams.get("include_pending") === "true";
      calls.recallFeedbackUrls.push(url);
      const filtered = recallFeedbackEvents.filter((event) => {
        if (quality) {
          return event.quality === quality;
        }
        return includePending || event.quality;
      });
      return route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({ data: filtered.slice(offset, offset + limit), pagination: { limit, offset, total: filtered.length } }),
      });
    }
    if (url.includes("/control/api/logs") && method === "GET") {
      const parsedUrl = new URL(url);
      const limit = Number(parsedUrl.searchParams.get("limit") ?? "100");
      const offset = Number(parsedUrl.searchParams.get("offset") ?? "0");
      calls.logUrls.push(url);
      return route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({ data: operationLogs.slice(offset, offset + limit), pagination: { limit, offset, total: operationLogs.length } }),
      });
    }



    if (new URL(url).pathname.endsWith("/teams") && method === "GET") {
      return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(pageOf(teams)) });
    }
    if (url.endsWith("/teams") && method === "POST") {
      const body = route.request().postDataJSON() as { name: string; description: string };
      const created = { ...team, id: "33333333-3333-4333-8333-333333333333", name: body.name, description: body.description };
      teams = [...teams, created];
      return route.fulfill({ status: 201, contentType: "application/json", body: JSON.stringify({ data: created }) });
    }
    if (url.includes("/credentials") && method === "GET") {
      return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(pageOf(keys)) });
    }
    if (url.includes("/credentials/") && url.endsWith("/rotate") && method === "POST") {
      const body = route.request().postDataJSON() as { name: string };
      const rotated = { ...(keys.find((item) => url.includes(item.id)) ?? key), name: body.name, key_suffix: "rot8ed", last_used_at: null };
      keys = keys.map((item) => (item.id === rotated.id ? rotated : item));
      return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ data: { api_key: "dm_rotated_once", credential: rotated } }) });
    }
    if (url.includes("/credentials/") && method === "PATCH") {
      const body = route.request().postDataJSON() as { name?: string; role?: TestKey["role"]; scopes?: string[] };
      const current = keys.find((item) => url.endsWith(`/credentials/${item.id}`)) ?? key;
      const updated = { ...current, name: body.name ?? current.name, role: body.role ?? current.role, scopes: body.scopes ?? current.scopes };
      keys = keys.map((item) => (item.id === updated.id ? updated : item));
      return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ data: updated }) });
    }
    if (url.endsWith("/credentials") && method === "POST") {
      const body = route.request().postDataJSON() as { label?: string; name: string; role?: "manager" | "member"; scopes: string[] };
      expect(body.label).toBeUndefined();
      expect(body.scopes).toEqual(["read"]);
      const created = { ...key, name: body.name, role: body.role ?? "member", scopes: body.scopes };
      keys = [created, ...keys];
      return route.fulfill({ status: 201, contentType: "application/json", body: JSON.stringify({ data: { api_key: "dm_plain_once", credential: created } }) });
    }
    if (url.includes("/credentials/") && method === "DELETE") {
      keys = keys.filter((item) => !url.endsWith(`/credentials/${item.id}`));
      return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ data: { status: "deleted" } }) });
    }
    if (url.includes("/teams/") && method === "PATCH") {
      const body = route.request().postDataJSON() as { name: string; description: string };
      const updated = { ...(teams.find((item) => url.endsWith(`/teams/${item.id}`)) ?? team), name: body.name, description: body.description };
      teams = teams.map((item) => (item.id === updated.id ? updated : item));
      return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ data: updated }) });
    }
    if (url.includes("/teams/") && method === "DELETE") {
      teams = [];
      return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ data: { status: "deleted" } }) });
    }
    if (url.endsWith("/security/settings") && method === "GET") {
      return route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({ data: { enabled: true, failure_threshold: 10, failure_window_seconds: 600, ban_duration_seconds: 0, updated_at: "2026-05-01T12:00:00Z" } }),
      });
    }
    if (url.includes("/security/bans") && method === "GET") {
      return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(pageOf(bans)) });
    }
    if (url.endsWith("/security/bans") && method === "POST") {
      const body = route.request().postDataJSON() as { ip: string; reason: string };
      const created = { ...ban, ip: body.ip, reason: body.reason, source: "manual" as const, failure_count: 0, last_failed_at: null };
      bans = [created, ...bans];
      return route.fulfill({ status: 201, contentType: "application/json", body: JSON.stringify({ data: created }) });
    }
    if (url.includes("/security/bans/") && method === "DELETE") {
      bans = bans.filter((item) => !url.endsWith(`/security/bans/${item.ip}`));
      return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ data: { status: "deleted" } }) });
    }
    return route.fulfill({ status: 404, contentType: "application/json", body: JSON.stringify({ message: "not found" }) });
  });
  return calls;
}

function pageOf<T>(data: T[]) {
  return { data, pagination: { limit: 20, offset: 0, total: data.length } };
}
