#!/usr/bin/env node

import { spawnSync } from "node:child_process";
const userURL = requiredEnv("DENSE_MEM_USER_URL").replace(/\/$/, "");
const controlURL = requiredEnv("DENSE_MEM_CONTROL_URL").replace(/\/$/, "");
const controlToken = requiredEnv("DENSE_MEM_CONTROL_TOKEN");
const teamID = requiredEnv("DENSE_MEM_E2E_TEAM_ID");
const apiKey = requiredEnv("DENSE_MEM_E2E_API_KEY");
const credentialID = requiredEnv("DENSE_MEM_E2E_CREDENTIAL_ID");
const prometheusURL = requiredEnv("DENSE_MEM_PROMETHEUS_URL").replace(/\/$/, "");

let rpcID = 0;
const runID = `telemetry-e2e-${Date.now()}`;

const pricing = await controlJSON("/config/telemetry-pricing", { method: "GET" });
const effective = pricing.data?.effective ?? {};
if (!nonEmptyString(effective.verifier_model) || !nonEmptyString(effective.embedding_model)) {
  throw new Error("telemetry pricing must report the existing verifier and embedding models");
}
const rememberModel = process.env.AI_REMEMBER_MODEL?.trim() || effective.verifier_model;
const pricingKeys = new Set((pricing.data?.items ?? []).map((item) => item.key));
for (const key of [
  "TELEMETRY_COST_VERIFIER_INPUT_USD_PER_MILLION_TOKENS",
  "TELEMETRY_COST_VERIFIER_OUTPUT_USD_PER_MILLION_TOKENS",
  "TELEMETRY_COST_EMBEDDING_INPUT_USD_PER_MILLION_TOKENS",
  "TELEMETRY_COST_MODEL_PRICES_JSON",
]) {
  if (!pricingKeys.has(key)) {
    throw new Error(`telemetry pricing response missing ${key}`);
  }
}

let receipt;
try {
  receipt = await exerciseMonitoring();
} finally {
  await restoreConfig("/config/telemetry-pricing", pricing);
}
console.log(JSON.stringify(receipt, null, 2));

async function exerciseMonitoring() {
  await controlJSON("/config/telemetry-pricing", {
    method: "PATCH",
    body: JSON.stringify({
      items: [
        { key: "TELEMETRY_COST_VERIFIER_INPUT_USD_PER_MILLION_TOKENS", value: "1" },
        { key: "TELEMETRY_COST_VERIFIER_OUTPUT_USD_PER_MILLION_TOKENS", value: "1" },
        { key: "TELEMETRY_COST_EMBEDDING_INPUT_USD_PER_MILLION_TOKENS", value: "1" },
      ],
    }),
  });

  const modelPrices = JSON.stringify([
    { component: "verifier", model: "telemetry-uat-alternate", input_usd_per_million_tokens: 1, output_usd_per_million_tokens: 2 },
    { component: "verifier", model: rememberModel, input_usd_per_million_tokens: 1, output_usd_per_million_tokens: 1 },
  ]);
  const pricedModels = await controlJSON("/config/telemetry-pricing", {
    method: "PATCH",
    body: JSON.stringify({ items: [{ key: "TELEMETRY_COST_MODEL_PRICES_JSON", value: modelPrices }] }),
  });
  assert(pricedModels.data?.effective?.model_prices?.some((price) => price.model === "telemetry-uat-alternate") &&
    pricedModels.data.effective.model_prices.some((price) => price.model === rememberModel),
  "model-specific telemetry pricing was not stored");
  const invalidPricing = await fetch(`${controlURL}/control/api/config/telemetry-pricing`, {
    method: "PATCH",
    headers: { Authorization: `Bearer ${controlToken}`, "Content-Type": "application/json" },
    body: JSON.stringify({ items: [{ key: "TELEMETRY_COST_MODEL_PRICES_JSON", value: '[{"component":"verifier","model":"incomplete","input_usd_per_million_tokens":1}]' }] }),
  });
  assert(invalidPricing.status === 422, `incomplete model pricing was accepted: HTTP ${invalidPricing.status}`);
  const pricingAfterRejection = await controlJSON("/config/telemetry-pricing", { method: "GET" });
  assert(pricingAfterRejection.data?.effective?.model_prices?.some((price) => price.model === "telemetry-uat-alternate") &&
    pricingAfterRejection.data.effective.model_prices.some((price) => price.model === rememberModel),
  "invalid model pricing replaced the accepted rate card");

  const telemetryContent = `Telemetry E2E ${runID}: Dense-Mem uses exact evidence before semantic processing.`;
  const remember = await mcpTool("remember", {
    target_space: "team_shared",
    idempotency_key: `${runID}:batch`,
    evidence: [{
      content: telemetryContent,
      source_type: "document",
      source: `telemetry:${runID}`,
      source_group: `telemetry:${runID}`,
    }],
  });
  const submissionID = String(remember.submission_id ?? "");
  if (!submissionID) {
    throw new Error("remember did not return a submission_id");
  }

  const rememberStatus = String(remember.processing_state ?? "");
  if (!["completed", "failed"].includes(rememberStatus)) {
    throw new Error(`remember did not return a terminal result: ${JSON.stringify(remember)}`);
  }
  await mcpTool("recall_memory", {
    query: `Telemetry E2E ${runID} exact evidence`,
    limit: 5,
  });

  const signals = await waitForTelemetrySignals();
  const credentials = await controlJSON(`/teams/${teamID}/credentials`, { method: "GET" });
  const credential = credentials.data?.find((item) => item.id === credentialID);
  assert(credential, "telemetry e2e could not resolve the seeded credential ID");
  const credentialUsage = await validateCredentialUsage(credentialID, String(credential.name ?? ""));
  const credentialRollup = await validateCredentialRollup(credentialID, String(credential.name ?? ""));

  const retiredUserTelemetry = await validateRetiredUserTelemetry();
  const grafana = await validateGrafanaDashboards();
  // Runs before the outage step, which restarts the server and resets in-process counters.
  const embeddingErrorCount = await validateEmbeddingErrorsCountEveryCode(grafana);
  const outages = await validateMonitoringOutages(grafana);

  return {
    status: "ok",
    run_id: runID,
    remember_status: rememberStatus,
    remember_calls: signals.rememberCalls,
    remember_duration_samples: signals.rememberDurationSamples,
    recalls: signals.recalls,
    ai_cost_usd: signals.aiCostUSD,
    credential_usage: credentialUsage,
    credential_rollup: credentialRollup,
    retired_user_telemetry: retiredUserTelemetry,
    grafana: grafana.receipt,
    embedding_error_count: embeddingErrorCount,
    outages,
  };
}

async function restoreConfig(path, snapshot) {
  const items = (snapshot.data?.items ?? []).map((item) => ({ key: item.key, value: item.value }));
  if (items.length > 0) {
    const restored = await controlJSON(path, { method: "PATCH", body: JSON.stringify({ items }) });
    for (const { key, value } of items) {
      assert(restored.data.items.some((item) => item.key === key && item.value === value), `failed to restore ${key}`);
    }
  }
}

async function validateRetiredUserTelemetry() {
  const response = await fetch(`${userURL}/ui/api/telemetry?window=15m`, {
    method: "GET",
    headers: { Authorization: `Bearer ${apiKey}` },
  });
  assert(response.status === 404, `retired user telemetry returned HTTP ${response.status}`);
  return { status: response.status };
}

async function validateGrafanaDashboards() {
  const password = requiredEnv("DENSE_MEM_E2E_GRAFANA_ADMIN_PASSWORD");
  const url = "http://grafana:3000";
  const authorization = `Basic ${Buffer.from(`admin:${password}`).toString("base64")}`;
  const request = async (path, options = {}, expectOutage = false) => {
    const response = await fetch(`${url}${path}`, {
      ...options,
      headers: {
        Authorization: authorization,
        "Content-Type": "application/json",
        ...(options.headers ?? {}),
      },
    });
    const body = await response.text();
    if (expectOutage) {
      const result = JSON.parse(body).results?.A;
      assert(nonEmptyString(result?.error) && grafanaFrameNumber(result.frames ?? []) === null,
        "Grafana must report the Prometheus datasource failure without a value");
      return;
    }
    assert(response.ok, `Grafana HTTP ${response.status} ${path}`);
    return body ? JSON.parse(body) : {};
  };

  await waitForHTTP(`${url}/api/health`, 60_000);
  const anonymous = await fetch(`${url}/api/search?type=dash-db&limit=1`);
  assert(anonymous.status === 401, `Grafana dashboard API was accessible without credentials: HTTP ${anonymous.status}`);

  const expectedUIDs = ["dense-mem-service", "dense-mem-ai-recall", "dense-mem-workflows", "dense-mem-usage", "dense-mem-performance"];
  let dashboards = [];
  for (let attempt = 0; attempt < 45; attempt += 1) {
    dashboards = await request("/api/search?type=dash-db&limit=100");
    const ready = new Set(dashboards.map((dashboard) => dashboard.uid));
    if (expectedUIDs.every((uid) => ready.has(uid))) break;
    await delay(2_000);
  }
  const availableUIDs = new Set(dashboards.map((dashboard) => dashboard.uid));
  for (const uid of expectedUIDs) {
    assert(availableUIDs.has(uid), `Grafana did not provision dashboard ${uid}`);
  }

  const datasource = await request("/api/datasources/name/Dense-Mem%20Prometheus");
  assert(nonEmptyString(datasource.uid), "Grafana Prometheus datasource did not receive an installation UID");
  assert(datasource.url === "http://prometheus:9090", "Grafana datasource did not target the real Prometheus service");
  const query = async (expression, options = {}) => {
    const intervalMs = options.intervalMs ?? 30_000;
    const interval = options.interval ?? `${Math.max(1, Math.round(intervalMs / 1000))}s`;
    const resolvedExpression = expression
      .replaceAll("$__rate_interval", options.rateInterval ?? interval)
      .replaceAll("$__interval_ms", String(intervalMs))
      .replaceAll("$__interval", interval);
    const response = await request("/api/ds/query", {
      method: "POST",
      body: JSON.stringify({
        from: options.from ?? "now-15m",
        to: options.to ?? "now",
        queries: [{
          refId: "A",
          datasource: { type: "prometheus", uid: datasource.uid },
          expr: resolvedExpression,
          format: options.format ?? "time_series",
          instant: options.instant ?? true,
          range: !(options.instant ?? true),
          interval,
          intervalMs,
          maxDataPoints: options.maxDataPoints ?? 120,
        }],
      }),
    }, options.expectOutage);
    if (options.expectOutage) return;
    const result = response.results?.A;
    assert(result && !result.error && (result.status === undefined || result.status === 200),
      `Grafana query failed: ${result?.error ?? "missing or invalid result"}`);
    return result.frames ?? [];
  };

  const panels = [];
  const teamLinkPanels = new Map();
  for (const uid of expectedUIDs) {
    const result = await request(`/api/dashboards/uid/${uid}`);
    assert(result.dashboard?.templating?.list?.some((variable) => variable.name === "datasource"), `${uid} omitted the portable datasource variable`);
    assert(result.dashboard?.templating?.list?.some((variable) => variable.name === "job"), `${uid} omitted the bounded scrape-job selector`);
    assert(!result.dashboard.links.some((link) => /control_portal_url|team_id=/.test(link.url ?? "")), `${uid} exposes a portal link without a concrete team row`);
    if (uid === "dense-mem-usage") {
      assert(result.dashboard.templating.list.some((variable) => variable.name === "credential"), "credential usage dashboard omitted its key ID filter");
      assert(result.dashboard.panels.some((panel) => panel.title === "Requests by credential" && panel.type === "table"), "credential usage dashboard omitted its request table");
      const teamVariable = result.dashboard.templating.list.find((variable) => variable.name === "team");
      assert(teamVariable?.current?.value === "$__all", "credential usage dashboard did not retain its unselected All-team default");
    }
    if (uid === "dense-mem-performance") {
      assert(result.dashboard.panels.some((panel) => panel.title === "Read stage p95"), "performance dashboard omitted read-stage latency");
    }
    if (uid === "dense-mem-usage" || uid === "dense-mem-performance") {
      const teamLinks = result.dashboard.panels.find((panel) => panel.title === "Team diagnostic links");
      assert(teamLinks?.type === "table" && teamLinks.targets?.[0]?.format === "table", `${uid} omitted its concrete team link table`);
      assert(teamLinks.transformations?.some((transform) => transform.id === "labelsToFields" && transform.options?.mode === "columns"), `${uid} did not materialize team labels as table fields`);
      const links = teamLinks.fieldConfig?.defaults?.links ?? [];
      assert(links.length === 2, `${uid} must expose both protected team destinations`);
      assert(links.some((link) => link.url.includes("remember_view=attempts")) && links.some((link) => link.url.includes("section=logs")), `${uid} omitted Remember history or operation logs`);
      for (const link of links) {
        assert(link.url.includes('${__data.fields["team_id"]}') && !link.url.includes("${team}"), `${uid} used a dashboard selection instead of a team row`);
      }
      teamLinkPanels.set(uid, teamLinks);
    }
    if (uid === "dense-mem-service") {
      assert(result.dashboard.panels.some((panel) => panel.title === "HTTP error percentage" && panel.fieldConfig?.defaults?.thresholds?.steps?.length === 3), "overview dashboard omitted severity thresholds");
    }
    panels.push(...(result.dashboard.panels ?? []));
  }
  const scope = await verifyRequestAttribution(panels, query);
  for (const [uid, panel] of teamLinkPanels) {
    const expression = panel.targets[0].expr.replaceAll("$job", "dense-mem");
    const frames = await query(expression, { format: "table" });
    const teams = frames.flatMap((frame) => {
      const fields = frame.schema?.fields ?? [];
      const column = fields.findIndex((field) => field.name === "Value" && field.type === "number");
      const team = fields[column]?.labels?.team_id;
      return team && frame.data?.values?.[column]?.some((value) => Number(value) > 0) ? [team] : [];
    });
    assert(teams.includes(teamID), `${uid} did not expose the active concrete team row`);
    assert(teams.every((value) => /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i.test(value)), `${uid} exposed a non-concrete team row`);
    for (const link of panel.fieldConfig.defaults.links) {
      const resolved = new URL(link.url
        .replaceAll("${control_portal_url}", "http://control.example")
        .replaceAll('${__data.fields["team_id"]}', teamID));
      assert(resolved.searchParams.get("team_id") === teamID, `${uid} row link lost its selected team ID`);
      assert(resolved.searchParams.get("remember_view") === "attempts" || resolved.searchParams.get("section") === "logs", `${uid} row link has an unexpected destination`);
    }
  }
  const stagePanel = panels.find((panel) => panel.title === "Read stage p95");
  assert(stagePanel, "Grafana omitted the read-stage p95 drilldown");
  const stageExpression = stagePanel.targets[0].expr.replaceAll("$job", "dense-mem").replaceAll("$read_operation", ".*");
  const stageResult = await query(stageExpression, { rateInterval: "15m" });
  assert(grafanaFrameNumber(stageResult) !== null, "Grafana could not query read-stage latency");
  for (const title of ["MCP tool p50", "MCP tool p95", "MCP tool p99", "MCP tool calls", "MCP stage p95", "MCP stage executions"]) {
    const panel = panels.find((item) => item.title === title);
    assert(panel, `missing ${title}`);
    for (const tool of ["recall_memory", "absent_tool"]) {
      const expression = panel.targets[0].expr.replaceAll("$job", "dense-mem").replaceAll("$mcp_tool", tool).replaceAll("$mcp_stage", "invoke");
      const result = await query(expression, { rateInterval: "15m" });
      assert((grafanaFrameNumber(result) !== null) === (tool === "recall_memory"), `${title} mishandled ${tool}`);
    }
  }
  const parityPanels = new Map();
  for (const panel of panels) {
    const match = /^Parity: (card|series)\/([a-z0-9_]+)/.exec(panel.description ?? "");
    if (match) {
      assert(Array.isArray(panel.targets) && panel.targets.length === 1, `Grafana panel ${panel.title} must have one parity query`);
      assert(panel.targets[0].datasource?.uid === "$datasource", `Grafana panel ${panel.title} contains a fixed datasource UID`);
      assert(!/team_id|profile_id/.test(panel.targets[0].expr), `Grafana panel ${panel.title} contains identity labels`);
      const key = `${match[1]}/${match[2]}`;
      assert(!parityPanels.has(key), `Grafana maps ${key} more than once`);
      parityPanels.set(key, panel);
    }
  }
  // Exercise the provisioned targets. Their existing labels identify measures without a second catalog.
  assert(parityPanels.size === 52 && new Set([...parityPanels.keys()].map((key) => key.split("/")[1])).size === 34,
    "unexpected Grafana measure coverage");
  const panelFrames = (key, options) => {
    const panel = parityPanels.get(key);
    assert(panel, `missing Grafana measure ${key}`);
    return query(panel.targets[0].expr.replaceAll("$job", "dense-mem").replaceAll("$window", options.window), options);
  };
  const measure = async (key, options) => grafanaFrameNumber(await panelFrames(key, options));
  const fixed = fixedWindow("15m");
  const assessorRequests = await scalar(`sum(densemem_assessor_requests_total{job="dense-mem"})`, fixed);
  const values = new Map();
  for (const [key, panel] of parityPanels) {
    const value = await measure(key, fixed);
    values.set(key, value);
    if (key.includes("/llm_recall_")) {
      assert(value === null, `${key} reported a value without feedback`);
    } else if (key.includes("assessor")) {
      // An installation with no assessor traffic has no samples for this family.
      if (assessorRequests > 0) assert(value !== null, `${key} lost active assessor data`);
    } else {
      assert(value !== null && value >= 0, `${key} is missing or negative`);
    }
    if (panel.type === "timeseries") {
      const frames = await panelFrames(key, { ...fixed, instant: false });
      const last = grafanaFrameLastSample(frames);
      if (value === null) {
        assert(!last, `${key} has unexpected historical samples on this fresh stack`);
      } else {
        assert(last?.timestamp === Number(fixed.to), `${key} missed the aligned range endpoint`);
        assertClose(last.value, value, `${key} range endpoint`);
      }
    }
  }
  assert(values.get("card/embedding_requests") > 0 && values.get("card/embedding_errors") === 0,
    "active embeddings with no failures must show zero errors");
  await verifyActiveMeasures(values, fixed, assessorRequests);
  for (const window of ["15m", "1h", "30d"]) {
    const options = fixedWindow(window, Number(fixed.to));
    const requests = await scalar(`sum(increase(densemem_http_requests_total{job="dense-mem"}[${window}]))`, options);
    assert(requests > 0, `${window} lacked HTTP activity`);
    assertClose(await measure("card/http_requests", options), requests, `${window} HTTP requests`);
    const count = await observedTotal("http_requests_total", options);
    assert(count > requests, "expected first HTTP observations from this fresh stack");
    assertClose(await measure("series/http_rps", options), count / options.seconds, `${window} HTTP rate`);
  }

  for (const title of ["Logical operation attempts", "Provider token volume", "Provider usage without pricing or usage"]) {
    const groupedPanel = panels.find((panel) => panel.title === title);
    assert(groupedPanel, `Grafana omitted grouped activity panel ${title}`);
    const expression = groupedPanel.targets[0].expr.replaceAll("$job", "dense-mem");
    const frames = await query(expression, fixed);
    const values = frames.flatMap((frame) =>
      (frame.schema?.fields ?? []).flatMap((field, index) => {
        if (field.type !== "number") return [];
        return (frame.data?.values?.[index] ?? [])
          .filter((value) => value !== null && value !== undefined && value !== "")
          .map(Number);
      })
    );
    if (title !== "Provider usage without pricing or usage") {
      assert(values.length > 0, `Grafana grouped panel ${title} lost active activity`);
    }
    assert(values.every((value) => Number.isFinite(value) && value > 0), `Grafana grouped panel ${title} returned a zero-only series`);
  }

  for (const title of ["MCP transport duration", "Logical operation duration", "Remember phase duration"]) {
    const panel = panels.find((item) => item.title === title);
    assert(panel, `Grafana omitted grouped duration panel ${title}`);
    const frames = await query(panel.targets[0].expr.replaceAll("$job", "dense-mem"), fixed);
    const series = frames.flatMap((frame) =>
      (frame.schema?.fields ?? []).flatMap((field, index) => field.type === "number" ? [frame.data?.values?.[index] ?? []] : [])
    );
    if (title === "MCP transport duration") assert(series.length > 0, "Grafana lost active MCP transport duration");
    assert(series.every((values) => values.some((value) => value !== null && value !== undefined && value !== "" && Number.isFinite(Number(value)))),
      `Grafana grouped duration panel ${title} returned an inactive series`);
  }

  const feedbackConfig = await controlJSON("/config/recall-feedback", { method: "GET" });
  let feedbackPercent;
  try {
    await controlJSON("/config/recall-feedback", {
      method: "PATCH",
      body: JSON.stringify({ items: [{ key: "RECALL_FEEDBACK_ENABLED", value: "true" }] }),
    });
    const team = await controlJSON("/teams", {
      method: "POST",
      body: JSON.stringify({ name: `${runID} Grafana feedback`, description: "Grafana feedback UAT" }),
    });
    const feedbackTeamID = String(team.data?.id ?? "");
    assert(feedbackTeamID, "Grafana feedback fixture did not create a team");
    const credential = await controlJSON(`/teams/${feedbackTeamID}/credentials`, {
      method: "POST",
      body: JSON.stringify({ name: `${runID} Grafana feedback key`, scopes: ["read", "write"], rate_limit: 300 }),
    });
    const feedbackAPIKey = String(credential.data?.api_key ?? "");
    assert(feedbackAPIKey, "Grafana feedback fixture did not create a credential");
    const recalls = [];
    for (const used of [true, false]) {
      const recall = await mcpTool("recall_memory", { query: `Grafana feedback ${runID} ${used}`, limit: 1 }, feedbackAPIKey);
      assert(nonEmptyString(recall.recall_id), "feedback test recall omitted its event ID");
      recalls.push({ recall_event_id: recall.recall_id, used, answer_supported: used, quality: "high" });
    }
    const recorded = await mcpTool("submit_recall_session_feedback", { recalls }, feedbackAPIKey);
    assert(recorded.recorded === true && recorded.recorded_count === 2, "feedback test did not record both recall events");
    await freshScrapes(2);
    const feedbackWindow = { ...fixedWindow("15m"), rateInterval: "1m" };
    const observations = await samples(`densemem_recall_feedback_total{team_id="${feedbackTeamID}"}`, feedbackWindow);
    for (const used of ["true", "false"]) {
      assert(observations.some(({ metric, value }) => metric.used === used && metric.answer_supported === used && Number(value[1]) === 1),
        `missing controlled feedback event used=${used}`);
    }
    feedbackPercent = await measure("series/llm_recall_used_rate", feedbackWindow);
    assertClose(feedbackPercent, 50, "Grafana feedback percentage");
    assertClose(await measure("card/llm_recall_used_rate", feedbackWindow), 50, "Grafana feedback card");
    assert(await measure("series/recalls", feedbackWindow) > 0, "Grafana request rate was empty at a 15-second display step");
  } finally {
    await restoreConfig("/config/recall-feedback", feedbackConfig);
  }

  const before = await measure("card/embedding_requests", fixedWindow("1h"));
  assert(before > 0, "missing baseline embedding activity");
  const sparse = await createSparseTelemetryTeam();
  await freshScrapes(2);
  const hour = fixedWindow("1h");
  const filter = `team_id="${sparse.teamID}"`;
  for (const metric of ["densemem_embedding_requests_total", "densemem_embedding_duration_seconds_count"]) {
    const selector = `${metric}{${filter}}`;
    assert(await scalar(`min(min_over_time(${selector}[1h]))`, hour) > 0, `${metric} lost the first sample`);
    assert((await samples(`last_over_time(${selector}[1h] offset 1h)`, hour)).length === 0, `${metric} had previous samples`);
  }
  assert(await scalar(`sum(densemem_embedding_duration_seconds_sum{${filter}})`, hour) > 0, "missing sparse latency");
  const total = await observedTotal("embedding_requests_total", hour);
  assert(total > before, "new team's first sample did not reach the system total");
  assertClose(await measure("card/embedding_requests", hour), total, "sparse embedding count");
  assertClose(await measure("card/avg_embedding_latency", hour),
    await observedAverage("embedding_duration_seconds", hour), "sparse embedding latency in ms");
  assert((await samples(`densemem_embedding_tokens_total{${filter}}`, hour)).length === 0, "missing usage produced token samples");
  assert(await scalar(`sum(densemem_ai_operation_unpriced_total{${filter},component="embedding",reason="missing_usage"})`, hour) > 0,
    "missing provider usage did not publish the reason");
  for (const key of ["card/embedding_cost_usd", "card/ai_cost_usd"]) {
    assert(await measure(key, hour) === null, `${key} displayed incomplete cost as a number`);
  }

  const health = panels.find((panel) => panel.title === "Canonical ledger collection");
  const ledger = health.targets[0].expr.replaceAll("$job", "dense-mem");
  const up = 'min(up{job="dense-mem"})';
  return {
    measure,
    verifyScrapeFailure: async () => {
      assert(grafanaFrameNumber(await query(up)) === 0, "Grafana did not report a failed scrape");
      assert(await measure("card/http_requests", { window: "15m" }) === null, "Grafana retained stale requests");
      assert(grafanaFrameNumber(await query(ledger)) === null, "Grafana retained stale ledger health");
    },
    verifyDatasourceFailure: async () => {
      await request("/api/health");
      await query(up, { expectOutage: true });
    },
    verifyRecovery: async () => {
      assert(grafanaFrameNumber(await query(up)) === 1, "Grafana did not see the recovered target");
      assert(grafanaFrameNumber(await query(ledger)) === 1, "Grafana did not recover the ledger");
    },
    receipt: {
      dashboards: expectedUIDs,
      datasource: datasource.name,
      mapped_measures: parityPanels.size,
      evaluated_ready_measures: [...values.values()].filter((value) => value !== null).length,
      valid_zero_embedding_errors: true,
      absent_feedback_no_data: true,
      feedback_percent: feedbackPercent,
      windows: ["15m", "1h", "30d"],
      sparse_first_sample_counter_and_histogram: true,
      missing_provider_usage_no_data: true,
      scope,
    },
  };
}

// This fresh stack has no preceding window. Add the first observation to the
// extrapolated growth of each series with at least two scrapes, before summing.
function observedGrowth(metric, options, filter = "") {
  const range = `densemem_${metric}{job="dense-mem"${filter ? "," + filter : ""}}[${options.window}]`;
  return `increase(${range}) + min_over_time(${range})`;
}

function observedTotal(metric, options, filter) {
  return scalar(`sum(${observedGrowth(metric, options, filter)})`, options);
}

async function observedAverage(metric, options) {
  const sum = await observedTotal(`${metric}_sum`, options);
  const count = await observedTotal(`${metric}_count`, options);
  assert(sum !== null && count > 0, `missing histogram for ${metric}`);
  return (metric.endsWith("_seconds") ? 1000 : 1) * sum / count;
}

async function verifyActiveMeasures(values, options, assessorRequests) {
  const check = (id, expected, rate = false) => {
    assertClose(values.get(`card/${id}`), expected, id);
    if (rate) assertClose(values.get(`series/${id}`), expected / options.seconds, `${id} per second`);
  };
  for (const provider of ["embedding", "verifier"]) {
    const requests = await observedTotal(`${provider}_requests_total`, options);
    const tokens = await observedTotal(`${provider}_tokens_total`, options, 'kind="total"');
    const cost = await observedTotal("ai_operation_cost_usd_total", options, `component="${provider}"`);
    assert(requests > 0 && tokens > 0 && cost > 0, `missing priced ${provider} activity`);
    check(`${provider}_requests`, requests, true);
    check(`${provider}_tokens`, tokens, true);
    check(`${provider}_cost_usd`, cost);
    check(`avg_${provider}_latency`, await observedAverage(`${provider}_duration_seconds`, options));
  }
  check("ai_cost_usd", await observedTotal("ai_operation_cost_usd_total", options));
  check("embedding_errors", 0, true);
  check("avg_http_latency", await observedAverage("http_request_duration_seconds", options));
  const errors = 'status_class=~"4xx|5xx"';
  check("http_errors", await scalar(`sum(increase(densemem_http_requests_total{job="dense-mem",${errors}}[${options.window}]))`, options) ?? 0);
  const failures = await observedTotal("http_requests_total", options, errors);
  assertClose(values.get("series/http_errors_rps"), (failures ?? 0) / options.seconds, "HTTP errors per second");

  check("recalls", await observedTotal("recall_requests_total", options), true);
  check("remember_requests", await observedTotal("remember_acknowledgements_total", options), true);
  const results = await observedAverage("recall_results", options);
  check("avg_recall_results", results);
  assertClose(values.get("series/recall_results"), results, "Recall results per request");
  const duration = await observedAverage("remember_acknowledgement_duration_seconds", options);
  check("avg_remember_duration", duration);
  assertClose(values.get("series/avg_remember_duration"), duration, "Remember duration");
  for (const [metric, card, series] of [
    ["recall_duration_seconds", "p95_recall_latency", "recall_p95_latency"],
    ["remember_acknowledgement_duration_seconds", "p95_remember_duration", "p95_remember_duration"],
  ]) {
    const buckets = observedGrowth(`${metric}_bucket`, options);
    const seconds = await scalar(`histogram_quantile(0.95, sum by (le) (${buckets}))`, options);
    assert(seconds > 0, `missing ${metric} p95`);
    check(card, 1000 * seconds);
    assertClose(values.get(`series/${series}`), 1000 * seconds, series);
  }
  if (assessorRequests > 0) {
    check("assessor_requests", await observedTotal("assessor_requests_total", options), true);
    check("assessor_tokens", await observedTotal("assessor_tokens_total", options), true);
    check("assessor_request_failures", await observedTotal("assessor_requests_total", options,
      'outcome=~"provider_error|malformed_exhausted"') ?? 0, true);
    check("assessor_validation_failures", await observedTotal("assessor_validation_failures_total", options) ?? 0, true);
    const average = await observedAverage("assessor_duration_seconds", options);
    check("avg_assessor_duration", average);
    assertClose(values.get("series/assessor_duration"), average, "assessor duration");
  }
}

function fixedWindow(window, now = Date.now()) {
  const seconds = { "15m": 900, "1h": 3600, "30d": 2592000 }[window];
  const end = Math.floor(now / 15_000) * 15_000;
  return { window, seconds, from: String(end - seconds * 1000), to: String(end),
    interval: "15s", intervalMs: 15_000, rateInterval: window };
}

async function samples(expression, options = {}) {
  const url = new URL("/api/v1/query", prometheusURL);
  url.searchParams.set("query", expression);
  if (options.to) url.searchParams.set("time", String(Number(options.to) / 1000));
  const { status, data } = await httpJSON(url, { method: "GET" });
  assert(status === "success" && data?.resultType === "vector" && Array.isArray(data.result), "invalid Prometheus response");
  assert(data.result.every((item) => nonEmptyString(item.value?.[1]) && Number.isFinite(Number(item.value[1]))),
    "invalid Prometheus sample");
  return data.result;
}

async function scalar(expression, options) {
  const result = await samples(expression, options);
  assert(result.length <= 1, `expected at most one result for ${expression}`);
  return result.length ? Number(result[0].value[1]) : null;
}

// Prometheus timestamps the start of the scrape. Wait past the event and past the Grafana grid boundary.
async function freshScrapes(count, up = 1, align = true) {
  const start = Date.now() / 1000;
  let previous = start;
  for (let attempt = 0; attempt < 45; attempt++) {
    const current = await scalar(`timestamp(up{job="dense-mem"}) and (up{job="dense-mem"} == ${up})`);
    if (current !== null && current > previous) {
      previous = current;
      if (--count === 0) {
        if (align) await delay(Math.max(0, Math.ceil(current / 15) * 15_000 - Date.now() + 100));
        return;
      }
    }
    await delay(2_000);
  }
  throw new Error(`timed out waiting for fresh Dense-Mem scrapes with up=${up}`);
}

function grafanaRows(frames) {
  return frames.flatMap((frame) => frame.schema.fields.flatMap((field, index) => {
    if (field.type !== "number") return [];
    const value = frame.data.values[index].at(-1);
    assert(typeof value === "number" && Number.isFinite(value), "missing numeric Grafana sample");
    return [{ ...field.labels, value }];
  }));
}

async function verifyRequestAttribution(panels, query) {
  const makeTeam = async (name) => {
    const team = await controlJSON("/teams", { method: "POST", body: JSON.stringify({ name: `${runID} ${name}` }) });
    return team.data.id;
  };
  const a = await makeTeam("A");
  const b = await makeTeam("B");
  const keys = [];
  for (const [team, name, count] of [[a, "A1", 1], [a, "A2", 2], [b, "B1", 4]]) {
    const { data } = await controlJSON(`/teams/${team}/credentials`, {
      method: "POST", body: JSON.stringify({ name, scopes: ["read"], rate_limit: 300 }),
    });
    keys.push({ team, id: data.credential.id, name, token: data.api_key, count });
  }
  // Keep the controlled burst between scrapes, then hold these counters constant for two samples.
  const seedSession = () => httpJSON(`${userURL}/ui/api/session`, { headers: { Authorization: `Bearer ${apiKey}` } });
  await seedSession();
  await freshScrapes(1, 1, false);
  await seedSession(); // The system increase also needs a series that grows between scrapes.
  for (const key of keys) {
    for (let i = 0; i < key.count; i++) {
      const session = await httpJSON(`${userURL}/ui/api/session`, { headers: { Authorization: `Bearer ${key.token}` } });
      assert(session.data.team.id === key.team, "session resolved the wrong team");
    }
  }
  await freshScrapes(2);
  const aligned = fixedWindow("15m");
  const match = `{job="dense-mem",team_id=~"${a}|${b}"}`;
  const usage = await samples(`densemem_usage_http_requests_total${match}`, aligned);
  const http = await samples(`densemem_http_requests_total${match}`, aligned);
  for (const family of [usage, http]) {
    assert(family.every(({ metric }) => metric.method === "GET" && metric.route === "/ui/api/session" && metric.status_class === "2xx"),
      "controlled teams contained unexpected traffic");
    for (const team of [a, b]) {
      const total = family.filter(({ metric }) => metric.team_id === team).reduce((sum, item) => sum + Number(item.value[1]), 0);
      assert(total === (team === a ? 3 : 4), "HTTP counters did not match the controlled requests");
    }
  }
  assert(usage.length === keys.length, "credential attribution was lost");
  for (const key of keys) {
    const row = usage.find(({ metric }) => metric.team_id === key.team && metric.credential_id === key.id);
    assert(row?.metric.attribution === "credential" && Number(row.value[1]) === key.count, "wrong HTTP credential attribution");
    assert(nonEmptyString(row.metric.profile_id) && http.some(({ metric }) =>
      metric.team_id === key.team && metric.profile_id === row.metric.profile_id), "HTTP owner labels disagree");
    key.profile = row.metric.profile_id;
    const { data } = await controlJSON(`/metrics?window_minutes=60&team_id=${key.team}&credential_id=${key.id}`, { method: "GET" });
    assert(data.system.requests === key.count && data.keys.length === 1 && data.keys[0].key_id === key.id,
      "scoped Control minute buckets lost a credential");
  }

  const rows = async (title, team, credential, options) => {
    const panel = panels.find((item) => item.title === title);
    const expr = panel.targets[0].expr.replaceAll("$job", "dense-mem").replaceAll("$team", team)
      .replaceAll("$credential", credential).replaceAll("$window", options.window);
    return grafanaRows(await query(expr, { ...options, format: panel.targets[0].format }));
  };
  for (const window of ["15m", "1h", "30d"]) {
    const options = fixedWindow(window, Number(aligned.to));
    for (const team of [a, b, ".*"]) {
      const rates = await rows("Team request rate", team, ".*", options);
      const selected = team === ".*" ? rates.filter((row) => [a, b].includes(row.team_id)) : rates;
      assert(selected.length === (team === ".*" ? 2 : 1), "team rate leaked or omitted a series");
      for (const id of team === ".*" ? [a, b] : [team]) {
        const row = selected.find((item) => item.team_id === id && item.attribution === "credential");
        assertClose(row?.value, (id === a ? 3 : 4) / options.seconds, `${window} team request rate`);
      }
    }
    for (const key of keys) {
      const table = await rows("Requests by credential", key.team, key.id, options);
      const row = table[0];
      assert(table.length === 1 && row.team_id === key.team && row.credential_id === key.id && row.credential_name === key.name
        && row.profile_id === key.profile && row.attribution === "credential" && row.value === key.count,
        "credential table returned incorrect identity or count");
    }
    const mismatch = await rows("Requests by credential", b, keys[0].id, options);
    assert(mismatch.length === 0, "mismatched team and credential returned data");
    const all = await rows("Requests by credential", ".*", ".*", options);
    assert(keys.every((key) => all.some((row) => row.team_id === key.team && row.credential_id === key.id && row.value === key.count)),
      "All selection omitted controlled credentials");
  }
  const trend = await rows("Team request rate", a, ".*", { ...aligned, instant: false });
  assert(trend.length === 1 && trend[0].team_id === a && trend[0].attribution === "credential", "team trend lost its scope");
  assertClose(trend[0].value, 3 / aligned.seconds, "team trend endpoint");
  return { teams: 2, credentials: keys.length, requests: 7 };
}

function grafanaFrameNumber(frames) {
  return grafanaFrameLastSample(frames)?.value ?? null;
}

function grafanaFrameLastSample(frames) {
  let latest = null;
  for (const frame of frames) {
    const fields = frame.schema?.fields ?? [];
    const values = frame.data?.values ?? [];
    const timeIndex = fields.findIndex((field) => field.type === "time");
    const times = timeIndex >= 0 ? values[timeIndex] ?? [] : [];
    for (let index = 0; index < fields.length; index += 1) {
      if (fields[index].type !== "number") continue;
      const samples = values[index] ?? [];
      for (let sample = samples.length - 1; sample >= 0; sample -= 1) {
        const raw = samples[sample];
        if (raw === null || raw === undefined || raw === "") continue;
        const value = Number(raw);
        if (!Number.isFinite(value)) continue;
        const timeValue = timeIndex >= 0 ? times[sample] : sample;
        const timestamp = typeof timeValue === "string" ? Date.parse(timeValue) : Number(timeValue);
        const candidate = { timestamp: Number.isFinite(timestamp) ? timestamp : sample, value };
        if (latest === null || candidate.timestamp > latest.timestamp) latest = candidate;
        break;
      }
    }
  }
  return latest;
}

async function createSparseTelemetryTeam() {
  const team = await controlJSON("/teams", {
    method: "POST",
    body: JSON.stringify({ name: `${runID} sparse telemetry`, description: "sparse telemetry UAT" }),
  });
  const sparseTeamID = String(team.data?.id ?? "");
  assert(sparseTeamID, "sparse telemetry fixture did not create a team");
  const credential = await controlJSON(`/teams/${sparseTeamID}/credentials`, {
    method: "POST",
    body: JSON.stringify({ name: `${runID} sparse telemetry key`, scopes: ["read", "write"], rate_limit: 300 }),
  });
  const sparseCredentialID = String(credential.data?.credential?.id ?? "");
  const sparseAPIKey = String(credential.data?.api_key ?? "");
  assert(sparseCredentialID && sparseAPIKey, "sparse telemetry fixture did not create a credential");
  await mcpTool("recall_memory", {
    query: `[fixture-fault:embedding-no-usage] Sparse telemetry E2E ${runID} exact evidence`,
    limit: 5,
  }, sparseAPIKey);
  return { teamID: sparseTeamID };
}

function assertClose(actual, expected, label) {
  assert(Number.isFinite(actual) && Number.isFinite(expected) && Math.abs(actual - expected) <= Math.abs(expected) * 1e-6,
    `${label}=${actual}, expected ${expected}`);
}

// The provider fixture closes the connection for this marker, so the retrying
// provider records a network_error code that the old dashboard filter dropped.
async function validateEmbeddingErrorsCountEveryCode(grafana) {
  const recalled = await mcpTool("recall_memory", {
    query: `[fixture-fault:embedding-unavailable] Embedding error telemetry E2E ${runID}`,
    limit: 5,
  });
  assert((recalled.degradations ?? []).some((item) => item.frontier === "evidence" && item.code === "provider_unavailable"),
    `a failed query embedding did not degrade vector recall: ${JSON.stringify(recalled.degradations ?? [])}`);
  await freshScrapes(2);
  const fixed = fixedWindow("15m");
  const errors = await scalar('sum(densemem_embedding_errors_total{job="dense-mem",code="network_error"})', fixed);
  assert(errors >= 1, "the provider disconnect was not recorded as a network error");
  const value = await grafana.measure("card/embedding_errors", fixed);
  assert(value >= errors, "Grafana omitted the embedding network error");
  return value;
}

async function scrapeRecallUsage() {
  const scrape = await fetch(`${controlURL}/metrics`, {
    headers: { Authorization: `Bearer ${requiredEnv("DENSE_MEM_E2E_TELEMETRY_TOKEN")}` },
  });
  assert(scrape.ok, `protected scrape failed: HTTP ${scrape.status}`);
  const body = await scrape.text();
  assert(body.includes("densemem_http_requests_total"), "metrics publication relied on Prometheus");
  const usage = body.split("\n").filter((line) => line.includes(`team_id="${teamID}"`) &&
    line.includes('operation="recall_embedding"') && line.includes('component="embedding"'));
  const total = (metric, label = "") => {
    const lines = usage.filter((line) => line.startsWith(metric + "{") && line.includes(label));
    if (!lines.length) return null;
    return lines.reduce((sum, line) => sum + Number(line.slice(line.lastIndexOf("}") + 1)), 0);
  };
  return {
    tokens: total("densemem_ai_operation_tokens_total", 'kind="input"'),
    cost: total("densemem_ai_operation_cost_usd_total"),
  };
}

async function validateMonitoringOutages(grafana) {
  const compose = ["compose", "-p", requiredEnv("DENSE_MEM_E2E_COMPOSE_PROJECT"), "-f", requiredEnv("DENSE_MEM_E2E_COMPOSE_FILE")];
  const change = (command, service) => {
    const result = spawnSync("docker", [...compose, command, service], { encoding: "utf8" });
    assert(result.status === 0, `failed to ${command} ${service}`);
  };
  change("stop", "server");
  try {
    await freshScrapes(1, 0);
    await grafana.verifyScrapeFailure();
  } finally {
    change("start", "server");
    await waitForHTTP(`${userURL}/ready`, 60_000);
    await waitForHTTP(`${controlURL}/control/api/session`, 60_000, { headers: { Authorization: `Bearer ${controlToken}` } });
    await freshScrapes(1);
    await grafana.verifyRecovery();
  }

  change("stop", "prometheus");
  try {
    await grafana.verifyDatasourceFailure();
    await httpJSON(`${userURL}/ui/api/session`, { headers: { Authorization: `Bearer ${apiKey}` } });
    const summary = await controlJSON(`/metrics?window_minutes=60&team_id=${teamID}`, { method: "GET" });
    assert(summary.data.system.requests > 0 && summary.data.dependencies.length > 0, "Control lost its summary during the outage");
    const prices = await controlJSON("/config/telemetry-pricing", { method: "GET" });
    assert(prices.data.effective.model_prices.some((price) => price.model === "telemetry-uat-alternate"),
      "Control lost its rate card during the outage");
    const before = await scrapeRecallUsage();
    await mcpTool("recall_memory", { query: `Priced Recall during Prometheus outage ${runID}`, limit: 1 });
    const after = await scrapeRecallUsage();
    assert(after.tokens !== null && after.cost !== null, "missing Recall usage during Prometheus outage");
    const tokens = after.tokens - (before.tokens ?? 0);
    const cost = after.cost - (before.cost ?? 0);
    assert(tokens > 0 && cost > 0, "Recall did not record priced embedding usage during Prometheus outage");
    assertClose(cost, tokens / 1_000_000, "Recall embedding cost at USD 1 per million tokens");
  } finally {
    change("start", "prometheus");
    await waitForHTTP(`${prometheusURL}/-/ready`, 60_000);
    await freshScrapes(1);
    await grafana.verifyRecovery();
  }
  return { scrape_failed: true, datasource_failed: true, recovered: true };
}

async function controlJSON(path, options) {
  return httpJSON(`${controlURL}/control/api${path}`, {
    ...options,
    headers: {
      Authorization: `Bearer ${controlToken}`,
      "Content-Type": "application/json",
      ...(options.headers ?? {}),
    },
  });
}

async function mcpTool(name, args, key = apiKey) {
  const response = await httpJSON(`${userURL}/mcp`, {
    method: "POST",
    headers: {
      Authorization: `Bearer ${key}`,
      Accept: "application/json",
      "Content-Type": "application/json",
    },
    body: JSON.stringify({
      jsonrpc: "2.0",
      id: ++rpcID,
      method: "tools/call",
      params: { name, arguments: args },
    }),
  });
  if (response.error) {
    throw new Error(`MCP ${name} error: ${JSON.stringify(response.error)}`);
  }
  const text = response.result?.content?.[0]?.text;
  if (typeof text !== "string") {
    throw new Error(`MCP ${name} result missing text`);
  }
  return JSON.parse(text);
}

async function validateCredentialUsage(credentialID, expectedName) {
  assert(/^[0-9a-f-]{36}$/i.test(credentialID), "credential usage did not receive a UUID credential ID");
  const selector = `team_id="${teamID}",credential_id="${credentialID}"`;
  let requests = [];
  for (let attempt = 0; attempt < 12; attempt += 1) {
    requests = await samples(`densemem_usage_http_requests_total{${selector}}`);
    if (requests.some((sample) => Number(sample.value?.[1] ?? 0) > 0)) break;
    await delay(5_000);
  }
  assert(requests.some((sample) => Number(sample.value?.[1] ?? 0) > 0), "authenticated requests were not attributed to their credential ID");
  assert(requests.every((sample) => sample.metric?.attribution === "credential"), "credential requests had an incorrect attribution category");
  const names = await samples(`densemem_usage_credential_last_observed_timestamp_seconds{${selector}}`);
  if (expectedName) {
    assert(names.some((sample) => sample.metric?.credential_name === expectedName), "credential display name was not exported with its ID");
  }
  const otherTeam = await samples(`densemem_usage_http_requests_total{team_id="00000000-0000-4000-8000-000000000001",credential_id="${credentialID}"}`);
  assert(otherTeam.length === 0, "credential usage appeared in another team");
  const runtime = await samples('go_goroutines{job="dense-mem"}');
  assert(runtime.some((sample) => Number(sample.value?.[1] ?? 0) > 0), "Go runtime collector was unavailable");
  return { credential_id: credentialID, request_series: requests.length, name_available: names.length > 0 };
}

async function validateCredentialRollup(credentialID, expectedName) {
  const scoped = await controlJSON(`/metrics?window_minutes=30&team_id=${teamID}&credential_id=${credentialID}`, { method: "GET" });
  const key = scoped.data?.keys?.find((item) => item.key_id === credentialID);
  assert(key && key.requests > 0, "control usage rollup omitted the active credential ID");
  assert(key.key_name === expectedName, "control usage rollup omitted the credential name");
  assert(scoped.data?.system?.requests >= key.requests, "credential request totals exceeded the scoped system total");

  const otherTeam = await controlJSON(`/metrics?window_minutes=30&team_id=00000000-0000-4000-8000-000000000001&credential_id=${credentialID}`, { method: "GET" });
  assert(otherTeam.data?.system?.requests === 0 && otherTeam.data?.keys?.length === 0, "control usage rollup crossed the team filter");
  return { credential_id: credentialID, requests: key.requests };
}

async function waitForTelemetrySignals() {
  let signals;
  for (let attempt = 0; attempt < 30; attempt += 1) {
    signals = {
      rememberCalls: await prometheusValue("densemem_remember_acknowledgements_total"),
      rememberDurationSamples: await prometheusValue("densemem_remember_acknowledgement_duration_seconds_count"),
      recalls: await prometheusValue("densemem_recall_requests_total"),
      aiCostUSD: await prometheusValue("densemem_ai_operation_cost_usd_total"),
      embeddingRequests: await prometheusValue("densemem_embedding_requests_total"),
    };
    if (signals.rememberCalls > 0 && signals.rememberDurationSamples > 0 && signals.recalls > 0 && signals.aiCostUSD > 0 && signals.embeddingRequests > 0) {
      return signals;
    }
    await delay(5_000);
  }
  throw new Error(`timed out waiting for synchronous Remember, recall, AI-cost, and windowed and sampled embedding telemetry: ${JSON.stringify(signals)}`);
}

function prometheusValue(metric) {
  return scalar(`sum(${metric}{team_id="${teamID}"})`);
}

async function httpJSON(url, options) {
  const response = await fetch(url, options);
  const text = await response.text();
  if (!response.ok) {
    throw new Error(`HTTP ${response.status} ${url}: ${redactHTTPBody(text)}`);
  }
  return text ? JSON.parse(text) : {};
}

function redactHTTPBody(text) {
  return text.replace(/"api_key"\s*:\s*"[^"]*"/g, "\"api_key\":\"<redacted>\"");
}

function nonEmptyString(value) {
  return typeof value === "string" && value.trim() !== "";
}

function requiredEnv(name) {
  const value = process.env[name];
  if (!value) {
    throw new Error(`${name} is required`);
  }
  return value;
}

function delay(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function waitForHTTP(url, timeoutMs, options = {}) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    try {
      const response = await fetch(url, options);
      if (response.ok) {
        return;
      }
    } catch {
      // Retry until the bounded deadline.
    }
    await delay(1_000);
  }
  throw new Error(`timed out waiting for ${url}`);
}

function assert(condition, message) {
  if (!condition) {
    throw new Error(message);
  }
}
