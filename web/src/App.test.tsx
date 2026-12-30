import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import { ControlMetrics, SecurityBan, Team } from "./api";

import { jsonResponse, keyA, metricsSnapshot, mockPortalFetch, profileA, securityBan } from "./App.test-helpers";

beforeEach(() => {
  sessionStorage.clear();
  window.history.replaceState(null, "", window.location.pathname);
  vi.restoreAllMocks();
  vi.mocked(navigator.clipboard.writeText).mockClear();
});

describe("App", () => {
  it("ignores a delayed expiry from the session before sign-out", async () => {
    const fetchMock = mockPortalFetch({ teams: [profileA], keys: [] });
    const fallback = fetchMock.getMockImplementation()!;
    let release!: (response: Response) => void;
    const delayed = new Promise<Response>((resolve) => { release = resolve; });
    let reads = 0;
    fetchMock.mockImplementation(async (input, init) => {
      const path = new URL(String(input), location.origin).pathname;
      if (path === "/control/auth/session" || path === "/control/auth/logout") return new Response(null, { status: 204 });
      if (path === "/control/api/teams") {
        if (++reads === 1) return delayed;
        if (reads === 3) return jsonResponse({ message: "expired" }, 401);
      }
      return fallback(input, init);
    });
    render(<App />);
    await waitFor(() => expect(reads).toBe(1));
    await userEvent.click(screen.getByRole("button", { name: "Sign out" }));
    await userEvent.type(await screen.findByLabelText(/control token/i), "new-token");
    await userEvent.click(screen.getByRole("button", { name: /unlock/i }));
    await screen.findByRole("button", { name: /Default/ });
    await act(async () => release(jsonResponse({ message: "expired" }, 401)));
    await userEvent.click(screen.getByRole("button", { name: "Refresh teams" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Your session expired");
  });

  it("validates the token before opening the portal", async () => {
    const fetchMock = vi.fn()
      .mockImplementation(() => Promise.resolve(jsonResponse({ message: "invalid token" }, 401)));
    vi.stubGlobal("fetch", fetchMock);

    render(<App />);
    await userEvent.type(await screen.findByLabelText(/control token/i), "bad-token");
    await userEvent.click(screen.getByRole("button", { name: /unlock/i }));

    expect(await screen.findByRole("alert")).toHaveTextContent("invalid token");
  });

  it("discards the legacy token and exchanges a new token for a session", async () => {
    const fetchMock = mockPortalFetch({ teams: [profileA], keys: [] });
    const fallback = fetchMock.getMockImplementation()!;
    fetchMock.mockImplementation(async (input, init) => {
      const path = new URL(String(input), "http://localhost").pathname;
      if (path === "/control/api/session") return jsonResponse({ message: "signed out" }, 401);
      if (path === "/control/auth/session" || path === "/control/auth/logout") return new Response(null, { status: 204 });
      return fallback(input, init);
    });
    sessionStorage.setItem("denseMem.controlToken", "legacy-token");
    document.cookie = ["dense_mem_control_csrf", "csrf-fixture"].join("=") + "; path=/";
    render(<App />);
    expect(await screen.findByLabelText(/control token/i)).toBeVisible();
    expect(sessionStorage.getItem("denseMem.controlToken")).toBeNull();
    await userEvent.type(screen.getByLabelText(/control token/i), "new-token");
    await userEvent.click(screen.getByRole("button", { name: /unlock/i }));
    await screen.findByRole("button", { name: "Sign out" });
    expect(fetchMock).toHaveBeenCalledWith("/control/auth/session", expect.objectContaining({
      method: "POST", credentials: "include",
      headers: expect.objectContaining({ "X-Control-Portal-Token": "new-token" }),
    }));
    expect(sessionStorage.getItem("denseMem.controlToken")).toBeNull();
    await userEvent.click(screen.getByRole("button", { name: "Sign out" }));
    expect(await screen.findByLabelText(/control token/i)).toBeVisible();
    expect(fetchMock).toHaveBeenCalledWith("/control/auth/logout", expect.objectContaining({
      method: "POST", credentials: "include",
      headers: expect.objectContaining({ "X-Dense-Mem-Control-CSRF": "csrf-fixture" }),
    }));
    document.cookie = "dense_mem_control_csrf=; Max-Age=0; path=/";
  });

  it("keeps the portal open and allows sign-out to be retried after a failure", async () => {
    const fetchMock = mockPortalFetch({ teams: [profileA], keys: [] });
    const fallback = fetchMock.getMockImplementation()!;
    let logoutCalls = 0;
    fetchMock.mockImplementation(async (input, init) => {
      const path = new URL(String(input), "http://localhost").pathname;
      if (path === "/control/auth/logout") {
        logoutCalls += 1;
        return logoutCalls === 1 ? jsonResponse({ message: "unavailable" }, 503) : new Response(null, { status: 204 });
      }
      return fallback(input, init);
    });
    render(<App />);
    await userEvent.click(await screen.findByRole("button", { name: "Sign out" }));
    const signOutError = await screen.findByText("Sign-out could not be confirmed. Please retry.", { exact: true });
    expect(screen.getAllByRole("alert")).toContain(signOutError);
    expect(screen.getByRole("button", { name: "Sign out" })).toBeVisible();
    expect(screen.queryByLabelText(/control token/i)).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Sign out" }));
    expect(await screen.findByLabelText(/control token/i)).toBeVisible();
    expect(logoutCalls).toBe(2);
  });

  it("shows team validation states", async () => {
    mockPortalFetch({ teams: [profileA], keys: [] });
    sessionStorage.setItem("denseMem.controlToken", "secret");

    render(<App />);
    await screen.findByRole("button", { name: /Default/ });
    await userEvent.click(screen.getByRole("button", { name: "New team" }));
    await userEvent.type(screen.getByLabelText("Name", { selector: "input#new-team-name" }), "ab");
    await userEvent.click(screen.getByRole("button", { name: /^create$/i }));

    expect(await screen.findByRole("alert")).toHaveTextContent("Name must be at least 3 characters.");
  });

  it("creates a team and selects it", async () => {
    const created: Team = {
      ...profileA,
      id: "33333333-3333-4333-8333-333333333333",
      name: "Work Team",
      description: "for work",
    };
    mockPortalFetch({ teams: [profileA], keys: [], createdProfile: created });
    sessionStorage.setItem("denseMem.controlToken", "secret");

    render(<App />);
    await screen.findByRole("button", { name: /Default/ });
    await userEvent.click(screen.getByRole("button", { name: "New team" }));
    await userEvent.type(screen.getByLabelText("Name", { selector: "input#new-team-name" }), "Work Team");
    await userEvent.type(screen.getByLabelText("Description", { selector: "input#new-team-description" }), "for work");
    await userEvent.click(screen.getByRole("button", { name: /^create$/i }));

    await waitFor(() => expect(screen.getByLabelText("Current workspace")).toHaveTextContent("Work Team"));
  });

  it("creates an API key and shows plaintext once", async () => {
    const fetchMock = mockPortalFetch({ teams: [profileA], keys: [] });
    sessionStorage.setItem("denseMem.controlToken", "secret");

    render(<App />);
    await userEvent.click(await screen.findByRole("button", { name: /Default/ }));
    await userEvent.click(screen.getByRole("link", { name: "Credentials" }));
    await userEvent.click(screen.getByLabelText("Recall feedback"));
    await userEvent.click(screen.getByRole("button", { name: /create credential/i }));

    expect(await screen.findByDisplayValue("dm_plain_once")).toHaveAccessibleName("Generated API key");
    await userEvent.click(screen.getByRole("button", { name: /copy api key/i }));
    expect(navigator.clipboard.writeText).toHaveBeenCalledWith("dm_plain_once");
    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining(`/teams/${profileA.id}/credentials`),
        expect.objectContaining({
          method: "POST",
          body: expect.stringContaining(`"scopes":["read","write","feedback:read"]`),
        }),
      );
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining(`/teams/${profileA.id}/credentials`),
        expect.objectContaining({
          method: "POST",
          body: expect.stringContaining(`"role":"manager"`),
        }),
      );
    });
    await userEvent.click(screen.getByRole("button", { name: /dismiss api key/i }));
    await waitFor(() => expect(screen.queryByDisplayValue("dm_plain_once")).not.toBeInTheDocument());
  });

  it("updates team and credential names and regenerates a key", async () => {
    const fetchMock = mockPortalFetch({ teams: [profileA], keys: [keyA()] });
    sessionStorage.setItem("denseMem.controlToken", "secret");

    render(<App />);
    await userEvent.click(await screen.findByRole("button", { name: /Default/ }));
    await userEvent.click(screen.getByRole("link", { name: "Team settings" }));

    const teamName = screen.getByLabelText("Name", { selector: "#team-name" });
    await userEvent.clear(teamName);
    await userEvent.type(teamName, "Renamed Team");
    await userEvent.click(screen.getByRole("button", { name: /^save$/i }));
    await waitFor(() => expect(screen.getByLabelText("Current workspace")).toHaveTextContent("Renamed Team"));

    await userEvent.click(screen.getByRole("link", { name: "Credentials" }));
    const credentialName = await screen.findByLabelText("Credential name default credential");
    await userEvent.clear(credentialName);
    await userEvent.type(credentialName, "Research credential");
    await userEvent.click(screen.getByRole("button", { name: /save credential default credential/i }));

    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining(`/teams/${profileA.id}/credentials/${keyA().id}`),
        expect.objectContaining({ method: "PATCH" }),
      );
    });
    expect(await screen.findByDisplayValue("Research credential")).toBeInTheDocument();

    await userEvent.selectOptions(screen.getByLabelText("Credential role Research credential"), "member");
    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining(`/teams/${profileA.id}/credentials/${keyA().id}`),
        expect.objectContaining({
          method: "PATCH",
          body: expect.stringContaining(`"role":"member"`),
        }),
      );
    });

    const credentialRow = (await screen.findByDisplayValue("Research credential")).closest("tr");
    expect(credentialRow).not.toBeNull();
    await userEvent.click(within(credentialRow as HTMLElement).getByLabelText("Recall feedback"));
    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining(`/teams/${profileA.id}/credentials/${keyA().id}`),
        expect.objectContaining({
          method: "PATCH",
          body: expect.stringContaining(`"scopes":["read","write","feedback:read"]`),
        }),
      );
    });

    await userEvent.click(screen.getByRole("button", { name: /regenerate api key for credential Research credential/i }));
    await userEvent.click(screen.getByRole("button", { name: "Regenerate API key" }));
    expect(await screen.findByDisplayValue("dm_rotated_once")).toBeInTheDocument();
    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining(`/teams/${profileA.id}/credentials/${keyA().id}/rotate`),
        expect.objectContaining({ method: "POST" }),
      );
    });
  });


  it("shows team credentials with suffix, last used time, and delete action", async () => {
    const fetchMock = mockPortalFetch({ teams: [profileA], keys: [keyA()] });
    sessionStorage.setItem("denseMem.controlToken", "secret");

    render(<App />);
    await userEvent.click(await screen.findByRole("button", { name: /Default/ }));
    await userEvent.click(screen.getByRole("link", { name: "Credentials" }));

    expect(await screen.findByText("******abc123")).toBeInTheDocument();
    const keyRow = screen.getByText("******abc123").closest("tr");
    expect(keyRow).not.toBeNull();
    expect(within(keyRow as HTMLElement).getByLabelText("Read")).toBeChecked();
    expect(within(keyRow as HTMLElement).getByLabelText("Write")).toBeChecked();
    expect(within(keyRow as HTMLElement).getByLabelText("Credential role default credential")).toHaveValue("manager");
    expect(within(keyRow as HTMLElement).getByText(/May/i)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: /delete credential default credential/i }));
    await userEvent.click(screen.getByRole("button", { name: "Delete" }));

    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining(`/teams/${profileA.id}/credentials/${keyA().id}`),
        expect.objectContaining({ method: "DELETE" }),
      );
    });
    await waitFor(() => expect(screen.queryByText("******abc123")).not.toBeInTheDocument());
  });

  it("shows effective private and team access independently of credential scopes", async () => {
    const credential = {
      ...keyA(),
      memory_access: { private: { read: true, write: true }, team_shared: { read: true, write: false } },
    };
    mockPortalFetch({ teams: [profileA], keys: [credential] });
    sessionStorage.setItem("denseMem.controlToken", "secret");

    render(<App />);
    await userEvent.click(await screen.findByRole("button", { name: /Default/ }));
    await userEvent.click(screen.getByRole("link", { name: "Credentials" }));

    const row = (await screen.findByText("******abc123")).closest("tr")!;
    expect(within(row).getByText("Private: Read/write · Team-read-only")).toBeInTheDocument();
    expect(within(row).queryByText("Team read/write")).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Memory binding")).not.toBeInTheDocument();
  });

  it("shows IP ban attempts and clears a ban with strikes reset", async () => {
    const fetchMock = mockPortalFetch({ teams: [profileA], keys: [keyA()], bans: [securityBan] });
    sessionStorage.setItem("denseMem.controlToken", "secret");

    render(<App />);
    await screen.findByRole("button", { name: /Default/ });
    await userEvent.click(screen.getByRole("link", { name: "IP bans" }));

    expect(await screen.findByText("203.0.113.10")).toBeInTheDocument();
    expect(screen.getByText("11")).toBeInTheDocument();
	await userEvent.click(screen.getByRole("button", { name: "View request for 203.0.113.10" }));
	expect(await screen.findByLabelText("Request headers")).toHaveTextContent("Authorization: [REDACTED]");
	expect(screen.getByLabelText("Request headers")).toHaveTextContent("X-Example: first");
	expect(screen.getByLabelText("Request headers")).toHaveTextContent("X-Example: second");
	expect(screen.getByLabelText("Request body").textContent).toBe(securityBan.metadata?.last_request?.body);
	expect(screen.getByText("a".repeat(64))).toBeInTheDocument();
	await userEvent.click(screen.getByRole("button", { name: "Close details panel" }));

    await userEvent.click(screen.getByRole("button", { name: /clear ip ban and reset strikes for 203.0.113.10/i }));
    await userEvent.click(screen.getByRole("button", { name: "Clear IP ban" }));

    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining("/security/bans/203.0.113.10"),
        expect.objectContaining({ method: "DELETE" }),
      );
    });
    await waitFor(() => expect(screen.queryByText("203.0.113.10")).not.toBeInTheDocument());
  });

  it("pages IP bans and steps back after clearing the only row of the last page", async () => {
    const bans = Array.from({ length: 21 }, (_, index) => ({ ...securityBan, ip: `203.0.113.${index + 1}` }));
    const fetchMock = mockPortalFetch({ teams: [profileA], keys: [keyA()], bans });
    sessionStorage.setItem("denseMem.controlToken", "secret");
    render(<App />);
    await screen.findByRole("button", { name: /Default/ });
    await userEvent.click(screen.getByRole("link", { name: "IP bans" }));
    expect(await screen.findByText("203.0.113.1")).toBeInTheDocument();
    expect(screen.getByText("21 IPs")).toBeInTheDocument();
    expect(screen.getByText("1-20 of 21")).toBeInTheDocument();
    expect(screen.queryByText("203.0.113.21")).not.toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "Next" }));
    expect(await screen.findByText("203.0.113.21")).toBeInTheDocument();
    expect(screen.getByText("21-21 of 21")).toBeInTheDocument();
    const listed = fetchMock.mock.calls.map(([url]) => new URL(String(url), location.origin))
      .filter((url) => url.pathname === "/control/api/security/bans");
    expect(listed.at(-1)?.searchParams.get("offset")).toBe("20");

    await userEvent.click(screen.getByRole("button", { name: /clear ip ban and reset strikes for 203.0.113.21/i }));
    await userEvent.click(screen.getByRole("button", { name: "Clear IP ban" }));
    expect(await screen.findByText("1-20 of 20")).toBeInTheDocument();
    expect(screen.getByText("203.0.113.1")).toBeInTheDocument();
    expect(screen.getByText("20 IPs")).toBeInTheDocument();
  });

  it("keeps the IP ban list matching the Include expired control when responses arrive out of order", async () => {
    const fetchMock = mockPortalFetch({ teams: [profileA], keys: [keyA()], bans: [securityBan] });
    const initialFetch = fetchMock.getMockImplementation()!;
    let releaseExpired!: () => void;
    fetchMock.mockImplementation(async (input, init) => {
      const url = new URL(String(input), location.origin);
      if (url.pathname === "/control/api/security/bans" && url.searchParams.get("include_expired") === "true") {
        await new Promise<void>((resolve) => { releaseExpired = resolve; });
        return jsonResponse({ data: [{ ...securityBan, ip: "198.51.100.99" }], pagination: { limit: 20, offset: 0, total: 1 } });
      }
      return initialFetch(input, init);
    });
    sessionStorage.setItem("denseMem.controlToken", "secret");
    render(<App />);
    await screen.findByRole("button", { name: /Default/ });
    await userEvent.click(screen.getByRole("link", { name: "IP bans" }));
    expect(await screen.findByText("203.0.113.10")).toBeInTheDocument();
    const toggle = screen.getByLabelText("Include expired");
    await userEvent.click(toggle);
    await waitFor(() => expect(releaseExpired).toBeTypeOf("function"));
    await userEvent.click(toggle);
    await waitFor(() => expect(toggle).not.toBeChecked());
    await act(async () => {
      releaseExpired();
      await new Promise((resolve) => setTimeout(resolve, 50));
    });
    expect(screen.getByText("203.0.113.10")).toBeInTheDocument();
    expect(screen.queryByText("198.51.100.99")).not.toBeInTheDocument();
  });

  it.each(["legacy", "manual", "oversized"])("shows honest IP ban request state: %s", async (state) => {
    const request = securityBan.metadata!.last_request!;
    const ban: SecurityBan = { ...securityBan, source: state === "manual" ? "manual" : "auto", metadata: state === "oversized" ? { last_request: { ...request, body: "", body_capture: { state: "unavailable", reason: "size_limit", bytes: 65537, limit: 65536 } } } : {} };
    mockPortalFetch({ teams: [profileA], keys: [keyA()], bans: [ban] });
    sessionStorage.setItem("denseMem.controlToken", "secret");
    render(<App />);
    await screen.findByRole("button", { name: /Default/ });
    await userEvent.click(screen.getByRole("link", { name: "IP bans" }));
    if (state === "oversized") {
      await userEvent.click(await screen.findByRole("button", { name: "View request for 203.0.113.10" }));
      expect(await screen.findByText(/Body unavailable: size_limit/)).toBeInTheDocument();
      expect(screen.queryByLabelText("Request body")).not.toBeInTheDocument();
    } else {
      expect(await screen.findByText(state === "manual" ? "Not applicable" : "Request details unavailable")).toBeInTheDocument();
    }
  });

  it("keeps team-overview request summaries without the retired Metrics tab", async () => {
    const fetchMock = mockPortalFetch({ teams: [profileA], keys: [keyA()] });
    sessionStorage.setItem("denseMem.controlToken", "secret");

    render(<App />);
    await userEvent.click(await screen.findByRole("button", { name: /Default/ }));
    await userEvent.click(screen.getByRole("link", { name: "Overview" }));
    expect(screen.queryByRole("button", { name: /^metrics$/i })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Open Metrics" })).not.toBeInTheDocument();
    await waitFor(() => expect(screen.getByLabelText("Team activity")).toHaveTextContent("42"));
    expect(screen.getByLabelText("Recent alerts")).toHaveTextContent("Request errors detected");

    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining("/metrics?window_minutes=60"),
        expect.objectContaining({ method: "GET" }),
      );
    });
  });

  it("marks team overview metrics unavailable when metrics cannot load", async () => {
    mockPortalFetch({ teams: [profileA], keys: [keyA()], metrics: "error" });
    sessionStorage.setItem("denseMem.controlToken", "secret");

    render(<App />);
    await userEvent.click(await screen.findByRole("button", { name: /Default/ }));
    await userEvent.click(screen.getByRole("link", { name: "Overview" }));

    await waitFor(() => expect(screen.getByLabelText("Team overview")).toHaveTextContent("Metrics unavailable"));
    expect(screen.getByLabelText("Team activity")).toHaveTextContent("unavailable");
    expect(screen.getByLabelText("Top signals")).toHaveTextContent("n/a");
  });

  it("keeps dependency diagnostics in a dedicated wrapping metric row", async () => {
    const degradedMetrics: ControlMetrics = {
      ...metricsSnapshot,
      dependencies: [
        { name: "postgres", status: "ok", latency_ms: 3 },
        { name: "search_readiness", status: "error", reason_code: "check_failed", latency_ms: 161 },
        { name: "redis", status: "degraded", reason_code: "single_node_mode", latency_ms: null },
      ],
    };
    mockPortalFetch({ teams: [profileA], keys: [keyA()], metrics: degradedMetrics });
    sessionStorage.setItem("denseMem.controlToken", "secret");

    render(<App />);
    await userEvent.click(await screen.findByRole("button", { name: /Default/ }));
    await userEvent.click(screen.getByRole("link", { name: "Overview" }));

    const topSignals = screen.getByLabelText("Top signals");
    const dependencyDetails = await within(topSignals).findByText(/search_readiness/);
    const dependencyRow = dependencyDetails.closest(".metric-row");
    expect(dependencyRow).not.toBeNull();
    expect(within(dependencyRow as HTMLElement).getByText("Dependency checks")).toHaveClass("metric-label");
    expect(dependencyDetails).toHaveClass("metric-detail");
    expect(dependencyRow).toHaveTextContent("1/3");
    expect(dependencyRow).toHaveTextContent("redis · single_node_mode · latency n/a");
  });

  it("shows operation log details, raw log expansion, and page size selection", async () => {
    const fetchMock = mockPortalFetch({ teams: [profileA], keys: [keyA()] });
    sessionStorage.setItem("denseMem.controlToken", "secret");

    render(<App />);
    await screen.findByRole("button", { name: /Default/ });
    await userEvent.click(screen.getByRole("link", { name: "Logs" }));
    await act(() => vi.dynamicImportSettled());

    expect(await screen.findByText("GET /control/api/logs status 200")).toBeInTheDocument();
    await userEvent.click(screen.getByText("control_http_request"));
    await userEvent.click(screen.getByText("Raw log"));
    const raw = screen.getByLabelText("Raw log body control_http_request");
    expect(raw).toHaveTextContent('"msg": "control_http_request"');
    expect(raw).toHaveTextContent('"request_id": "req-control-1"');
    const drawer = within(screen.getByRole("dialog"));
    await userEvent.click(drawer.getByRole("button", { name: "Next" }));
    expect(drawer.getByText("generic_oidc")).toBeInTheDocument();
    await userEvent.click(drawer.getByRole("button", { name: "Next" }));
    expect(drawer.getByText("submission_failed")).toBeInTheDocument();
    expect(drawer.getByText("submission")).toBeInTheDocument();
    expect(drawer.getByText("provider_unavailable")).toBeInTheDocument();
    await userEvent.keyboard("{Escape}");

    await userEvent.selectOptions(screen.getByLabelText("Rows"), "25");
    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining("/logs?limit=25"),
        expect.objectContaining({ method: "GET" }),
      );
    });
  });

  it("clears a related-log query on normal Logs navigation", async () => {
    const invocation = {
      team_id: profileA.id, owner_profile_id: "owner-1", invocation_id: "invocation-app", canonical_attempt_id: "",
      request_hash: "hash-app", correlation_id: "stale-correlation", classification: "execution", outcome: "completed",
      phase: "", protected_cause: "", delivery_stage: "unknown_receipt", retryable: false,
      duration_ms: 1, created_at: "2026-08-18T01:00:00Z", expires_at: "2026-08-25T01:00:00Z",
    };
    mockPortalFetch({
      teams: [profileA],
      keys: [keyA()],
      rememberInvocation: {
        summary: invocation,
        detail: { ...invocation, request_capture_state: "captured", provider_exchanges: [], caller_response_capture_state: "captured" },
      },
    });
    sessionStorage.setItem("denseMem.controlToken", "secret");

    render(<App />);
    await userEvent.click(await screen.findByRole("button", { name: /Default/ }));
    await userEvent.click(screen.getByRole("link", { name: "Remember history" }));
    await userEvent.click(await screen.findByRole("tab", { name: /^Calls \(/ }));
    await userEvent.click(await screen.findByRole("button", { name: "Inspect Remember call invocation-app" }));
    await userEvent.click(await screen.findByRole("button", { name: "View related logs" }));
    expect(await screen.findByRole("heading", { name: "Operation Logs" })).toBeInTheDocument();
    expect(await screen.findByText(/Request stale-correlation/)).toBeVisible();
    await userEvent.click(screen.getByRole("link", { name: "All teams" }));
    await userEvent.click(screen.getByRole("link", { name: "Logs" }));
    expect(await screen.findByRole("heading", { name: "Operation Logs" })).toBeInTheDocument();
    await waitFor(() => expect(screen.queryByText(/Request (history|stale)-correlation/)).toBeNull());
  });

  it("opens a scoped Remember call from a control portal link", async () => {
    const invocation = {
      team_id: profileA.id, owner_profile_id: "owner-1", invocation_id: "linked-call", canonical_attempt_id: "",
      request_hash: "hash", correlation_id: "linked-correlation", classification: "execution", outcome: "completed",
      phase: "commit", delivery_stage: "write_observed", retryable: false,
      duration_ms: 1, created_at: "2026-08-18T01:00:00Z", expires_at: "2026-08-25T01:00:00Z",
    };
    const fetchMock = mockPortalFetch({
      teams: [profileA], keys: [keyA()],
      rememberInvocation: { summary: invocation, detail: { ...invocation, request_capture_state: "captured", provider_exchanges: [], caller_response_capture_state: "captured" } },
    });
    sessionStorage.setItem("denseMem.controlToken", "secret");
    window.history.replaceState(null, "", `/?team_id=${profileA.id}&remember_view=calls&invocation_id=linked-call`);

    render(<App />);
    expect(await screen.findByRole("heading", { name: "Remember Calls" })).toBeInTheDocument();
    expect(await screen.findByRole("region", { name: "Remember call details" })).toHaveTextContent("linked-call");
    expect(fetchMock.mock.calls.some(([url]) => String(url).includes(`/teams/${profileA.id}/remember-invocations/linked-call`))).toBe(true);
    await userEvent.click(screen.getByRole("link", { name: "All teams" }));
    await userEvent.click(await screen.findByRole("button", { name: /Default/ }));
    await userEvent.click(screen.getByRole("link", { name: "Remember history" }));
    expect(await screen.findByRole("heading", { name: "Remember Attempts" })).toBeInTheDocument();
    expect(screen.queryByRole("region", { name: "Remember call details" })).not.toBeInTheDocument();
    expect(window.location.search).not.toContain("invocation_id");
  });

  it("keeps the selected Remember attempt in a reloadable URL and clears it with the view", async () => {
    const attempts = ["attempt-a", "attempt-b"].map((attemptID) => ({
      summary: {
        team_id: profileA.id, team_name: profileA.name, owner_profile_id: "owner-1", attempt_id: attemptID,
        contract_version: "dense-mem.v2.8.0", submission_kind: "remember", outcome: "completed",
        evidence_count: 0, document_count: 0, assessor_turns: 0,
        duration_ms: 1, created_at: "2026-08-18T01:00:00Z",
      },
      detail: {
        team_id: profileA.id, team_name: profileA.name, owner_profile_id: "owner-1", attempt_id: attemptID,
        contract_version: "dense-mem.v2.8.0", submission_kind: "remember", outcome: "completed",
        evidence_count: 0, document_count: 0, assessor_turns: 0,
        duration_ms: 1, created_at: "2026-08-18T01:00:00Z",
        public_result: {
          contract_version: "dense-mem.v2.8.0", submission_id: attemptID, submission_kind: "remember",
          processing_state: "completed", search_state: "current", correlation_id: "corr",
          evidence: [], errors: [],
        },
        events: [], diagnostics: { original_request: null, provider_exchanges: [], caller_response: null },
      },
    }));
    const invocation = {
      team_id: profileA.id, owner_profile_id: "owner-1", invocation_id: "call-a", canonical_attempt_id: "attempt-b",
      request_hash: "hash", correlation_id: "corr", classification: "execution", outcome: "completed",
      phase: "commit", delivery_stage: "write_observed", retryable: false,
      duration_ms: 1, created_at: "2026-08-18T01:00:00Z", expires_at: "2026-08-25T01:00:00Z",
    };
    const fetchMock = mockPortalFetch({
      teams: [profileA], keys: [], rememberAttempts: attempts,
      rememberInvocation: { summary: invocation, detail: { ...invocation, request_capture_state: "captured", provider_exchanges: [], caller_response_capture_state: "captured" } },
    });
    sessionStorage.setItem("denseMem.controlToken", "secret");

    const { unmount } = render(<App />);
    await userEvent.click(await screen.findByRole("button", { name: /Default/ }));
    await userEvent.click(screen.getByRole("link", { name: "Remember history" }));
    expect(fetchMock.mock.calls.some(([url]) => String(url).includes("/remember-attempts/attempt-a"))).toBe(false);
    await userEvent.click(await screen.findByRole("button", { name: "Inspect Remember attempt attempt-a" }));
    await waitFor(() => expect(new URLSearchParams(window.location.search).get("attempt_id")).toBe("attempt-a"));
    await userEvent.click(screen.getByRole("button", { name: "Inspect Remember attempt attempt-b" }));
    await waitFor(() => expect(new URLSearchParams(window.location.search).get("attempt_id")).toBe("attempt-b"));
    const copiedURL = window.location.href;

    unmount();
    window.history.replaceState(null, "", copiedURL);
    render(<App />);
    expect(await screen.findByRole("region", { name: "Remember attempt details" })).toHaveTextContent("attempt-b");
    expect(new URLSearchParams(window.location.search).get("attempt_id")).toBe("attempt-b");

    await userEvent.click(screen.getByRole("tab", { name: /^Calls \(/ }));
    await userEvent.click(await screen.findByRole("button", { name: "Inspect Remember call call-a" }));
    await waitFor(() => expect(new URLSearchParams(window.location.search).get("invocation_id")).toBe("call-a"));
    expect(new URLSearchParams(window.location.search).get("attempt_id")).toBeNull();
    await userEvent.click(screen.getByRole("tab", { name: /^Attempts \(/ }));
    await waitFor(() => expect(new URLSearchParams(window.location.search).get("invocation_id")).toBeNull());
    expect(new URLSearchParams(window.location.search).get("attempt_id")).toBe("attempt-b");
    await userEvent.selectOptions(screen.getByLabelText("Remember attempt outcome"), "failed");
    await waitFor(() => expect(new URLSearchParams(window.location.search).get("attempt_id")).toBeNull());
  });

  it("keeps Remember open after navigating from a Logs link and reloading", async () => {
    mockPortalFetch({ teams: [profileA], keys: [] });
    sessionStorage.setItem("denseMem.controlToken", "secret");
    window.history.replaceState(null, "", `/?team_id=${profileA.id}&section=logs`);

    const { unmount } = render(<App />);
    expect(await screen.findByRole("heading", { name: "Operation Logs" })).toBeInTheDocument();
    await userEvent.click(await screen.findByRole("link", { name: "All teams" }));
    await userEvent.click(await screen.findByRole("button", { name: /Default/ }));
    await userEvent.click(await screen.findByRole("link", { name: "Remember history" }));
    expect(await screen.findByRole("heading", { name: "Remember Attempts" })).toBeInTheDocument();
    expect(new URLSearchParams(window.location.search).get("section")).toBe("teams");
    expect(new URLSearchParams(window.location.search).get("remember_view")).toBe("attempts");

    unmount();
    render(<App />);
    expect(await screen.findByRole("heading", { name: "Remember Attempts" })).toBeInTheDocument();
  });

  it("opens a Remember link with an uppercase team UUID", async () => {
    const team = { ...profileA, id: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" };
    mockPortalFetch({ teams: [team], keys: [] });
    sessionStorage.setItem("denseMem.controlToken", "secret");
    window.history.replaceState(null, "", `/?team_id=${team.id.toUpperCase()}&remember_view=attempts`);

    render(<App />);
    expect(await screen.findByRole("heading", { name: "Remember Attempts" })).toBeInTheDocument();
    expect(screen.queryByText("Linked team is unavailable or you do not have access.")).not.toBeInTheDocument();
  });

  it("opens a Remember link for a team beyond the first page", async () => {
    const linkedTeam = { ...profileA, id: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", name: "Linked Team" };
    const otherTeams = Array.from({ length: 120 }, (_, index) => ({
      ...profileA, id: `${String(index).padStart(8, "0")}-0000-4000-8000-000000000001`, name: `Team ${index}`,
    }));
    const fetchMock = mockPortalFetch({ teams: [...otherTeams, linkedTeam], keys: [] });
    sessionStorage.setItem("denseMem.controlToken", "secret");
    window.history.replaceState(null, "", `/?team_id=${linkedTeam.id}&remember_view=attempts`);

    render(<App />);
    expect(await screen.findByRole("heading", { name: "Remember Attempts" })).toBeInTheDocument();
    expect(fetchMock.mock.calls.some(([url]) => String(url).includes("/teams?limit=100&offset=0"))).toBe(true);
    expect(fetchMock.mock.calls.some(([url]) => String(url).includes("/teams?limit=100&offset=100"))).toBe(true);
    await waitFor(() => expect(fetchMock.mock.calls.some(([url]) => String(url).includes(`remember-attempts?team_id=${linkedTeam.id}`))).toBe(true));
    expect(screen.queryByText("Linked team is unavailable or you do not have access.")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("link", { name: "Overview" }));
    await userEvent.click(screen.getByRole("button", { name: "Refresh teams" }));
    await waitFor(() => expect(fetchMock.mock.calls.filter(([url]) => String(url).includes("/teams?limit=100&offset=100"))).toHaveLength(2));
    await waitFor(() => expect(screen.getByLabelText("Current workspace")).toHaveTextContent("Linked Team"));
  });

  it("does not open another team's history when the linked team is unavailable", async () => {
    const otherTeams = Array.from({ length: 20 }, (_, index) => ({
      ...profileA, id: `${String(index).padStart(8, "0")}-0000-4000-8000-000000000001`, name: `Team ${index}`,
    }));
    const fetchMock = mockPortalFetch({ teams: [profileA, ...otherTeams], keys: [] });
    sessionStorage.setItem("denseMem.controlToken", "secret");
    window.history.replaceState(null, "", "/?team_id=22222222-2222-4222-8222-222222222222&remember_view=attempts&attempt_id=missing-attempt");

    render(<App />);
    expect(await screen.findByRole("alert")).toHaveTextContent("Linked team is unavailable or you do not have access.");
    expect(screen.queryByRole("heading", { name: "Remember Attempts" })).not.toBeInTheDocument();
    expect(fetchMock.mock.calls.some(([url]) => String(url).includes("/teams?limit=100&offset=0"))).toBe(true);
    expect(fetchMock.mock.calls.some(([url]) => String(url).includes("remember-attempts"))).toBe(false);
    await userEvent.click(screen.getByRole("link",{name:"All teams"}));
    await userEvent.click(await screen.findByRole("button", { name: /Default/ }));
    await userEvent.click(screen.getByRole("link",{name:"Remember history"}));
    expect(await screen.findByRole("heading", { name: "Remember Attempts" })).toBeInTheDocument();
    expect(window.location.search).not.toContain("missing-attempt");
  });



  it("edits SSO runtime config", async () => {
    const fetchMock = mockPortalFetch({ teams: [profileA], keys: [keyA()] });
    sessionStorage.setItem("denseMem.controlToken", "secret");

    render(<App />);
    await screen.findByRole("button", { name: /Default/ });
    await userEvent.click(screen.getByRole("link", { name: "Service settings" }));
    await userEvent.click(await screen.findByRole("button", { name: /^Sign-in & endpoints/i }));

    expect(await screen.findByRole("dialog", {name:"Sign-in & endpoints"})).toBeVisible();
    expect(await screen.findByRole("heading", { name: "SSO" })).toBeInTheDocument();
    await userEvent.type(screen.getByLabelText("Public base URL"), "https://portal.example.com");
    await userEvent.click(screen.getByRole("button", {name:"Review changes"}));
    await userEvent.click(screen.getByRole("button", { name: /save config/i }));

    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining("/config/sso"),
        expect.objectContaining({
          method: "PATCH",
          body: expect.stringContaining(`"PUBLIC_BASE_URL"`),
        }),
      );
    });
    expect(await screen.findByText("Changes saved")).toBeInTheDocument();
  });

  it("edits global timezone config", async () => {
    const fetchMock = mockPortalFetch({ teams: [profileA], keys: [keyA()] });
    sessionStorage.setItem("denseMem.controlToken", "secret");

    render(<App />);
    await screen.findByRole("button", { name: /Default/ });
    await userEvent.click(screen.getByRole("link", { name: "Service settings" }));

    await userEvent.click(await screen.findByRole("button", {name:/^Service time/}));
    expect(await screen.findByRole("heading", { name: "General" })).toBeInTheDocument();
    await userEvent.selectOptions(screen.getByLabelText("Timezone", { selector: "select" }), "America/New_York");
    await userEvent.click(screen.getByRole("button", {name:"Review changes"}));
    await userEvent.click(screen.getByRole("button", { name: /save config/i }));

    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining("/config/general"),
        expect.objectContaining({
          method: "PATCH",
          body: expect.stringContaining(`"APP_TIMEZONE"`),
        }),
      );
    });
    const patchCall = fetchMock.mock.calls.find(([url, init]) => String(url).endsWith("/config/general") && init?.method === "PATCH");
    expect(patchCall).toBeDefined();
    const body = JSON.parse(String(patchCall?.[1]?.body));
    expect(body.items).toEqual([{ key: "APP_TIMEZONE", value: "America/New_York" }]);
  });

  it("edits operation log runtime config from the config subnavigation", async () => {
    const fetchMock = mockPortalFetch({ teams: [profileA], keys: [keyA()] });
    sessionStorage.setItem("denseMem.controlToken", "secret");

    render(<App />);
    await screen.findByRole("button", { name: /Default/ });
    await userEvent.click(screen.getByRole("link", { name: "Service settings" }));
    await userEvent.click(await screen.findByRole("button", { name: /^Log retention/i }));

    expect(await screen.findByRole("heading", { name: "Operation Logs" })).toBeInTheDocument();
    const retention = screen.getByLabelText("Retention days");
    await userEvent.clear(retention);
    await userEvent.type(retention, "45");
    const threshold = screen.getByLabelText("Storage threshold (MiB)");
    expect(threshold).toHaveAttribute("min", "16");
    expect(threshold).toHaveAttribute("max", "1048576");
    await userEvent.clear(threshold);
    await userEvent.type(threshold, "512");
    await userEvent.click(screen.getByRole("button", {name:"Review changes"}));
    await userEvent.click(screen.getByRole("button", { name: /save config/i }));

    await waitFor(() => {
      const request = fetchMock.mock.calls.find(([url, init]) =>
        String(url).endsWith("/config/operation-logs") && init?.method === "PATCH",
      );
      expect(request).toBeDefined();
      expect(JSON.parse(String(request?.[1]?.body)).items).toEqual(expect.arrayContaining([
        { key: "OPERATION_LOG_RETENTION_DAYS", value: "45" },
        { key: "OPERATION_LOG_MAX_MIB", value: "512" },
      ]));
    });
  });



  it.each([false, true])("deletes a team with cleanup warning %s", async (degraded) => {
    const deleteMock = mockPortalFetch({ teams: [profileA], keys: [keyA()] });
    sessionStorage.setItem("denseMem.controlToken", "secret");

    render(<App />);
    await userEvent.click(await screen.findByRole("button", { name: /Default/ }));
    await userEvent.click(screen.getByRole("link", { name: "Team settings" }));
    await userEvent.click(screen.getByRole("button", { name: /^delete$/i }));
    if (degraded) deleteMock.mockResolvedValueOnce(jsonResponse({ data: { status: "deleted", degradation: "coordination_cleanup_failed", retained_sealed_records: 2 } }));
    await userEvent.click(screen.getByRole("button", { name: "Delete team" }));
    if (degraded) {
      expect(await screen.findByText(/Cache cleanup could not be confirmed/)).toBeVisible();
      expect(screen.getByText(/Sealed records retained: 2/)).toBeVisible();
      await userEvent.click(screen.getByRole("button", { name: "Dismiss" }));
    }
    expect(screen.queryByText(/Cache cleanup could not be confirmed/)).not.toBeInTheDocument();

    await waitFor(() => {
      expect(deleteMock).toHaveBeenCalledWith(expect.stringContaining(`/teams/${profileA.id}`), expect.objectContaining({ method: "DELETE" }));
    });
  });


});
