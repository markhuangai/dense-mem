import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import {
  jsonResponse,
  metricsSnapshot,
  mockPortalFetch,
  page,
  profileA,
  telemetrySnapshot,
} from "./App.test-helpers";
import type { ControlOnboarding } from "./onboarding-types";

beforeEach(() => {
  sessionStorage.clear();
  vi.restoreAllMocks();
  vi.mocked(navigator.clipboard.writeText).mockClear();
});

describe("App coverage additions", () => {
  it("shows a loading state instead of the token form while the SSO session probe is pending", async () => {
    let finish!: (response: Response) => void;
    const probe = new Promise<Response>((resolve) => { finish = resolve; });
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === "/control/auth/providers") return jsonResponse({ data: [] });
      if (url.endsWith("/session")) return probe;
      return jsonResponse({ data: {} });
    }));
    render(<App />);
    expect(await screen.findByText("Checking sign-in")).toBeInTheDocument();
    expect(screen.queryByLabelText("Control token")).not.toBeInTheDocument();

    finish(jsonResponse({ message: "authentication required" }, 401));
    expect(await screen.findByLabelText("Control token")).toBeInTheDocument();
    expect(screen.queryByText("Checking sign-in")).not.toBeInTheDocument();
  });

  it("derives control SSO sessions and signs out cleanly", async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === "/control/auth/providers") return jsonResponse({ data: [] });
      if (url.endsWith("/session")) return jsonResponse({ data: { authenticated: true } });
      if (new URL(url, location.origin).pathname.endsWith("/teams") && (init?.method ?? "GET") === "GET") return jsonResponse(page([]));
      if (url === "/control/auth/logout") return jsonResponse({});
      if (url === "/control/api/onboarding" && (init?.method ?? "GET") === "GET") {
        return jsonResponse({ data: {
          viewer: "sso", selection: "none",
          steps: [{ id: "team", required: true, state: "missing", reason: "no_teams", next_action: "Create a team in the team directory." }],
        } satisfies ControlOnboarding });
      }
      return jsonResponse({ data: {} });
    });
    vi.stubGlobal("fetch", fetchMock);
    render(<App />);
    expect(await screen.findByRole("heading", { name: "Create your first team" })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Sign out" }));
    expect(await screen.findByLabelText("Control token")).toBeInTheDocument();
    expect(fetchMock).toHaveBeenCalledWith("/control/auth/logout", expect.objectContaining({ method: "POST" }));
    cleanup();
  });

  it("loads secondary control sections and team directory empty states", async () => {
    mockPortalFetch({ teams: [profileA], keys: [] });
    sessionStorage.setItem("denseMem.controlToken", "secret");

    render(<App />);
    await screen.findByRole("button", { name: /Default/ });
    const teamSearch = screen.getByLabelText("Search teams");
    await userEvent.type(teamSearch, "no matching team");
    expect(screen.getByText("No matching teams")).toBeInTheDocument();
    await userEvent.clear(teamSearch);

    await userEvent.click(screen.getByRole("link", { name: "Recall feedback" }));
    await act(() => vi.dynamicImportSettled());
    expect(await screen.findByRole("heading", { name: "Recall Feedback" })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("link", { name: "Identity & access" }));
    await act(() => vi.dynamicImportSettled());
    expect(await screen.findByRole("heading", { name: /SSO providers/i })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("link", { name: "All teams" }));
    await userEvent.click(await screen.findByRole("button", { name: /Default/ }));
    await userEvent.click(screen.getByRole("link", { name: "Remember history" }));
    expect(await screen.findByRole("heading", { name: "Remember Attempts" })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("link", { name: "Search readiness" }));
    expect(await screen.findByRole("heading", { name: /Search convergence/i })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("link", { name: "Service settings" }));
    await userEvent.click(await screen.findByRole("button", { name: /^Service time/ }));
    expect(await screen.findByRole("heading", { name: "General" })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Close details panel" }));
    await userEvent.click(screen.getByRole("link", { name: "All teams" }));
    await userEvent.click(await screen.findByRole("button", { name: /Default/ }));
    await userEvent.click(screen.getByRole("link", { name: "Team settings" }));
    const teamName = screen.getByLabelText("Name", { selector: "#team-name" });
    await userEvent.clear(teamName);
    await userEvent.type(teamName, "ab");
    await userEvent.click(screen.getByRole("button", { name: /^Save$/i }));
    const validationError = await screen.findByText("Name must be at least 3 characters.", { exact: true });
    expect(screen.getAllByRole("alert")).toContain(validationError);
    await userEvent.click(screen.getByRole("button", { name: /^Delete$/i }));
    await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
  }, 15000);

  it("reports team editor save and delete failures", async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (url.endsWith("/session")) return jsonResponse({ data: { authenticated: true } });
      if (new URL(url, location.origin).pathname.endsWith("/teams") && method === "GET") return jsonResponse(page([profileA]));
      if (url.endsWith("/teams") && method === "POST") return jsonResponse({ message: "team create failed" }, 500);
      if (url.includes("/credentials") && method === "GET") return jsonResponse(page([]));
      if (url.includes("/metrics")) return jsonResponse({ data: metricsSnapshot });
      if (url.startsWith("/control/api/telemetry?") && method === "GET") return jsonResponse({ data: telemetrySnapshot });
      if (method === "PATCH") return jsonResponse({ message: "team update failed" }, 500);
      if (method === "DELETE") return jsonResponse({ message: "team delete failed" }, 500);
      const onboardingPath = "/control/api/onboarding";
      const selectedOnboardingPath = onboardingPath + "?team_id=" + profileA.id;
      if (method === "GET" && (url === onboardingPath || url === selectedOnboardingPath)) {
        return jsonResponse({ data: {
          viewer: "token_session", selection: url === selectedOnboardingPath ? "active" : "none",
          steps: [{ id: "team", required: true, state: "configured", reason: "teams_present", next_action: "Select the team you intend to connect." }],
        } satisfies ControlOnboarding });
      }
      return jsonResponse({ data: {} });
    });
    vi.stubGlobal("fetch", fetchMock);
    sessionStorage.setItem("denseMem.controlToken", "secret");

    render(<App />);
    await screen.findByRole("button", { name: /Default/ });
    await userEvent.click(screen.getByRole("button", { name: "New team" }));
    await userEvent.type(screen.getByLabelText("Name", { selector: "#new-team-name" }), "Created");
    await userEvent.click(screen.getByRole("button", { name: /^Create$/i }));
    expect(await screen.findByText("team create failed")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Close" }));
    await userEvent.click(screen.getByRole("button", { name: "Discard changes" }));
    await userEvent.click(screen.getByRole("button", { name: /Default/ }));
    await userEvent.click(screen.getByRole("link", { name: "Team settings" }));
    const teamName = screen.getByLabelText("Name", { selector: "#team-name" });
    await userEvent.clear(teamName);
    await userEvent.type(teamName, "ab");
    await userEvent.click(screen.getByRole("button", { name: /^Save$/i }));
    expect(await screen.findByRole("alert")).toHaveTextContent("at least 3");
    await userEvent.clear(teamName);
    await userEvent.type(teamName, "Updated");
    await userEvent.type(screen.getByLabelText("Description", { selector: "#team-description" }), " updated");
    await userEvent.click(screen.getByRole("button", { name: /^Save$/i }));
    expect(await screen.findByText("team update failed")).toBeInTheDocument();
    await waitFor(() => expect(screen.getByRole("button", { name: /^Delete$/i })).toBeEnabled(), { timeout: 5000 });
    await userEvent.click(screen.getByRole("button", { name: /^Delete$/i }));
    await userEvent.click(screen.getByRole("button", { name: "Delete team" }));
    expect(await screen.findByText("team delete failed")).toBeInTheDocument();
  }, 15000);
});
