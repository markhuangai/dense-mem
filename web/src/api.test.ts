import { beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, ControlApi } from "./api";
import { collectAllPages } from "./http";

describe("ControlApi", () => {
  beforeEach(() => {
    vi.restoreAllMocks();
  });

  it("sends the portal token as a bearer token", async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response(JSON.stringify({ data: { authenticated: true } }), { status: 200 }));
    vi.stubGlobal("fetch", fetchMock);

    const api = new ControlApi("secret", "/control/api");
    await api.session();

    expect(fetchMock).toHaveBeenCalledWith("/control/api/session", expect.objectContaining({
      headers: expect.objectContaining({ Authorization: "Bearer secret" }),
    }));
  });

  it("throws ApiError with server message", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(JSON.stringify({ message: "invalid token" }), { status: 401 })));

    const api = new ControlApi("bad", "/control/api");

    await expect(api.session()).rejects.toMatchObject(new ApiError(401, "invalid token"));
  });

  it("preserves the server correlation ID on transfer failures", async () => {
    const correlation_id = "11111111-1111-4111-8111-111111111111";
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(JSON.stringify({
      code: "SERVICE_UNAVAILABLE", message: "service unavailable", correlation_id,
    }), { status: 503 })));

    await expect(new ControlApi("", "/control/api").listTeamTransfers(20, 0)).rejects.toMatchObject({
      name: "ApiError", status: 503, message: "service unavailable", correlation_id,
    });
  });

  it.each([{ raw: "invalid" }, "x".repeat(129)])("ignores malformed correlation references", async (correlation_id) => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(JSON.stringify({
      message: "invalid request", correlation_id,
    }), { status: 422 })));

    await expect(new ControlApi("", "/control/api").listTeamTransfers(20, 0)).rejects.toMatchObject({
      name: "ApiError", status: 422, message: "invalid request", correlation_id: undefined,
    });
  });

  it("throws ApiError with status text for non-JSON error responses", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response("<html>bad gateway</html>", {
      status: 502,
      statusText: "Bad Gateway",
    })));

    const api = new ControlApi("bad", "/control/api");

    await expect(api.session()).rejects.toMatchObject({
      name: "ApiError",
      status: 502,
      message: "Bad Gateway",
    });
  });

  it("throws ApiError for malformed JSON success responses", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response("{", { status: 200 })));

    const api = new ControlApi("secret", "/control/api");

    await expect(api.session()).rejects.toMatchObject({
      name: "ApiError",
      status: 200,
      message: "Invalid JSON response",
    });
  });

  it("requests metrics with window and team filters", async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response(JSON.stringify({
      data: {
        window: { from: "2026-05-02T12:00:00Z", to: "2026-05-02T13:00:00Z", bucket_seconds: 60, retention_days: 30 },
        system: { requests: 0, errors: 0, avg_latency_ms: 0, max_latency_ms: 0 },
        dependencies: [],
        teams: [],
        keys: [],
        routes: [],
      },
    }), { status: 200 }));
    vi.stubGlobal("fetch", fetchMock);

    const api = new ControlApi("secret", "/control/api");
    await api.getMetrics({ window_minutes: 60, team_id: "team-1" });

    expect(fetchMock).toHaveBeenCalledWith("/control/api/metrics?window_minutes=60&team_id=team-1", expect.any(Object));
  });



  it("requests telemetry with window and profile filters", async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response(JSON.stringify({
      data: {
        available: true,
        window: { key: "1h", from: "2026-05-02T12:00:00Z", to: "2026-05-02T13:00:00Z", step_seconds: 60, retention_days: 30 },
        scope: { type: "profile", team_id: "team-1", profile_id: "profile-1" },
        cards: [],
        series: [],
      },
    }), { status: 200 }));
    vi.stubGlobal("fetch", fetchMock);

    const api = new ControlApi("secret", "/control/api");
    await api.getTelemetry({ window: "1h", scope: "profile", team_id: "team-1", profile_id: "profile-1" });

    expect(fetchMock).toHaveBeenCalledWith("/control/api/telemetry?window=1h&scope=profile&team_id=team-1&profile_id=profile-1", expect.any(Object));
  });

  it("reads and updates SSO config", async () => {
    const fetchMock = vi.fn().mockImplementation(() => Promise.resolve(new Response(JSON.stringify({
      data: {
        update_time: "2026-06-09T12:00:00Z",
        items: [{ key: "PUBLIC_BASE_URL", value: "", effective_value: "", updated_at: "2026-06-09T12:00:00Z" }],
      },
    }), { status: 200 })));
    vi.stubGlobal("fetch", fetchMock);

    const api = new ControlApi("secret", "/control/api");
    await api.getSSOConfig();
    await api.updateSSOConfig({ items: [{ key: "PUBLIC_BASE_URL", value: "https://portal.example.com" }] });

    expect(fetchMock).toHaveBeenNthCalledWith(1, "/control/api/config/sso", expect.objectContaining({ method: "GET" }));
    expect(fetchMock).toHaveBeenNthCalledWith(2, "/control/api/config/sso", expect.objectContaining({
      method: "PATCH",
      body: JSON.stringify({ items: [{ key: "PUBLIC_BASE_URL", value: "https://portal.example.com" }] }),
    }));
  });

  it("reads existing models and updates telemetry pricing only", async () => {
	const fetchMock = vi.fn().mockImplementation(() => Promise.resolve(new Response(JSON.stringify({
	  data: {
		update_time: "2026-07-31T12:00:00Z",
		items: [{ key: "TELEMETRY_COST_VERIFIER_INPUT_USD_PER_MILLION_TOKENS", value: "", effective_value: "", updated_at: "2026-07-31T12:00:00Z" }],
		effective: {
		  verifier_model: "existing-verifier",
		  embedding_model: "existing-embedding",
		  verifier_input_usd_per_million_tokens: null,
		  verifier_output_usd_per_million_tokens: null,
		  embedding_input_usd_per_million_tokens: null,
		},
	  },
	}), { status: 200 })));
	vi.stubGlobal("fetch", fetchMock);

	const api = new ControlApi("secret", "/control/api");
	const config = await api.getTelemetryPricingConfig();
	await api.updateTelemetryPricingConfig({ items: [{ key: "TELEMETRY_COST_VERIFIER_INPUT_USD_PER_MILLION_TOKENS", value: "2.5" }] });

	expect(config.effective.verifier_model).toBe("existing-verifier");
	expect(config.effective.embedding_model).toBe("existing-embedding");
	expect(fetchMock).toHaveBeenNthCalledWith(1, "/control/api/config/telemetry-pricing", expect.objectContaining({ method: "GET" }));
	expect(fetchMock).toHaveBeenNthCalledWith(2, "/control/api/config/telemetry-pricing", expect.objectContaining({
	  method: "PATCH",
	  body: JSON.stringify({ items: [{ key: "TELEMETRY_COST_VERIFIER_INPUT_USD_PER_MILLION_TOKENS", value: "2.5" }] }),
	}));
  });

  it("reads and updates general config", async () => {
    const fetchMock = vi.fn().mockImplementation(() => Promise.resolve(new Response(JSON.stringify({
      data: {
        update_time: "2026-06-16T09:00:00Z",
        items: [{ key: "APP_TIMEZONE", value: "Local", effective_value: "Local", updated_at: "2026-06-16T09:00:00Z" }],
        effective: { timezone: "Local" },
      },
    }), { status: 200 })));
    vi.stubGlobal("fetch", fetchMock);

    const api = new ControlApi("secret", "/control/api");
    await api.getGeneralConfig();
    await api.updateGeneralConfig({ items: [{ key: "APP_TIMEZONE", value: "America/New_York" }] });

    expect(fetchMock).toHaveBeenNthCalledWith(1, "/control/api/config/general", expect.objectContaining({ method: "GET" }));
    expect(fetchMock).toHaveBeenNthCalledWith(2, "/control/api/config/general", expect.objectContaining({
      method: "PATCH",
      body: JSON.stringify({ items: [{ key: "APP_TIMEZONE", value: "America/New_York" }] }),
    }));
  });





});

describe("collectAllPages", () => {
  const item = (index: number) => ({ id: `item-${index}` });

  it("walks every page to the reported total", async () => {
    const items = Array.from({ length: 205 }, (_, index) => item(index));
    const loadPage = vi.fn(async (limit: number, offset: number) => ({
      data: items.slice(offset, offset + limit),
      pagination: { limit, offset, total: items.length },
    }));
    const page = await collectAllPages(loadPage);
    expect(loadPage.mock.calls).toEqual([[100, 0], [100, 100], [100, 200]]);
    expect(page.data).toEqual(items);
    expect(page.pagination.total).toBe(205);
  });

  it("keeps one row per ID when a row shifts into the next page", async () => {
    const loadPage = vi.fn(async (limit: number, offset: number) => ({
      data: offset === 0 ? [item(1), item(2)] : [item(2), item(3)],
      pagination: { limit, offset, total: 4 },
    }));
    const page = await collectAllPages(loadPage);
    expect(page.data.map((value) => value.id)).toEqual(["item-1", "item-2", "item-3"]);
  });

  it("stops on an empty page even when the total says more remain", async () => {
    const loadPage = vi.fn(async (limit: number, offset: number) => ({
      data: offset === 0 ? [item(1)] : [],
      pagination: { limit, offset, total: 50 },
    }));
    const page = await collectAllPages(loadPage);
    expect(loadPage).toHaveBeenCalledTimes(2);
    expect(page.data).toEqual([item(1)]);
  });

  it("stops before the next page once aborted", async () => {
    const controller = new AbortController();
    const loadPage = vi.fn(async (limit: number, offset: number) => {
      controller.abort();
      return { data: [item(offset)], pagination: { limit, offset, total: 500 } };
    });
    await expect(collectAllPages(loadPage, controller.signal)).rejects.toMatchObject({ name: "AbortError" });
    expect(loadPage).toHaveBeenCalledTimes(1);
  });
});
