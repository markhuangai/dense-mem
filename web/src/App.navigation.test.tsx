import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";
import { App } from "./App";
import { mockPortalFetch, profileA } from "./App.test-helpers";

beforeEach(() => {
  sessionStorage.clear();
  localStorage.clear();
  sessionStorage.setItem("denseMem.controlToken", "secret");
  vi.restoreAllMocks();
});

it("opens team transfers from the directory without selecting a source team", async () => {
  mockPortalFetch({ teams: [profileA], keys: [] });
  render(<App />);
  await userEvent.click(await screen.findByRole("link", { name: "Team transfers" }));
  expect(await screen.findByRole("region", { name: "Team transfers" })).toBeVisible();
  expect(screen.getByLabelText("Source HTTPS service base")).toHaveValue("");
  expect(screen.queryByLabelText("Source team", { exact: true })).not.toBeInTheDocument();
  expect(new URLSearchParams(window.location.search).get("section")).toBe("transfers");
});

it("keeps the Remember outcome and page when inspecting and clearing a selected attempt", async () => {
  const attempts = Array.from({ length: 52 }, (_, index) => {
    const summary = {
      team_id: profileA.id, team_name: profileA.name, owner_profile_id: "owner-1", attempt_id: `attempt-${index}`,
      contract_version: "dense-mem.v2.8.0", submission_kind: "remember", outcome: index === 51 ? "failed" : "completed",
      evidence_count: 0, document_count: 0, assessor_turns: 0,
      duration_ms: 1, created_at: "2026-08-18T01:00:00Z",
    };
    return { summary, detail: {
      ...summary,
      public_result: {
        contract_version: "dense-mem.v2.8.0", submission_id: summary.attempt_id, submission_kind: "remember",
        processing_state: "completed", search_state: "current", correlation_id: "corr",
        evidence: [], errors: [],
      },
      events: [], diagnostics: { original_request: null, provider_exchanges: [], caller_response: null },
    } };
  });
  const fetchMock = mockPortalFetch({ teams: [profileA], keys: [], rememberAttempts: attempts });
  render(<App />);
  await userEvent.click(await screen.findByRole("button", { name: /Default/ }));
  await userEvent.click(screen.getByRole("link", { name: "Remember history" }));
  await userEvent.selectOptions(await screen.findByLabelText("Remember attempt outcome"), "completed");
  await waitFor(() => expect(screen.getByRole("button", { name: "Next" })).toBeEnabled());
  await userEvent.click(screen.getByRole("button", { name: "Next" }));
  await userEvent.click(await screen.findByRole("button", { name: "Inspect Remember attempt attempt-50" }));
  expect(await screen.findByRole("region", { name: "Remember attempt details" })).toHaveTextContent("attempt-50");
  expect(screen.getByLabelText("Remember attempt outcome")).toHaveValue("completed");
  expect(screen.getByText("51-51 of 51")).toBeInTheDocument();
  expect(new URLSearchParams(window.location.search).get("attempt_id")).toBe("attempt-50");
  const listQueries = () => fetchMock.mock.calls.map(([url]) => new URL(String(url), location.origin)).filter((url) => url.pathname.endsWith("/remember-attempts"));
  expect(listQueries().at(-1)?.searchParams.get("offset")).toBe("50");

  await userEvent.selectOptions(screen.getByLabelText("Remember attempt outcome"), "failed");
  await screen.findByRole("button", { name: "Inspect Remember attempt attempt-51" });
  expect(screen.getByLabelText("Remember attempt outcome")).toHaveValue("failed");
  expect(screen.getByText("1-1 of 1")).toBeInTheDocument();
  expect(new URLSearchParams(window.location.search).get("attempt_id")).toBeNull();
  expect(listQueries().at(-1)?.searchParams.get("outcome")).toBe("failed");
});

it("preserves global Logs scope across team navigation, refresh and history", async () => {
  const fetchMock = mockPortalFetch({ teams: [profileA], keys: [] });
  const logQueries = () => fetchMock.mock.calls.map(([url]) => new URL(String(url), location.origin)).filter((url) => url.pathname === "/control/api/logs");
  let view = render(<App />);
  await userEvent.click(await screen.findByRole("button", { name: /Default/ }));
  await userEvent.click(screen.getByRole("link", { name: "Credentials" }));
  await userEvent.click(screen.getByRole("link", { name: "Logs" }));
  await waitFor(() => expect(logQueries().length).toBeGreaterThan(0));
  expect(logQueries().at(-1)?.searchParams.has("team_id")).toBe(false);
  expect(new URLSearchParams(location.search).get("logs_scope")).toBe("all");

  view.unmount();
  view = render(<App />);
  await waitFor(() => expect(logQueries().length).toBeGreaterThan(1));
  expect(logQueries().at(-1)?.searchParams.has("team_id")).toBe(false);
  await userEvent.click(await screen.findByRole("link", { name: "All teams" }));
  act(() => window.history.back());
  await screen.findByRole("heading", { name: "Operation Logs" });
  expect(logQueries().at(-1)?.searchParams.has("team_id")).toBe(false);
  act(() => window.history.forward());
  await screen.findByRole("heading", { name: "Teams" });

  view.unmount();
  window.history.replaceState(null, "", `/?section=logs&team_id=${profileA.id}`);
  render(<App />);
  await waitFor(() => expect(logQueries().at(-1)?.searchParams.get("team_id")).toBe(profileA.id));
});

it("keeps unsaved runtime settings while changing theme and cancelling navigation", async () => {
  const fetchMock = mockPortalFetch({ teams: [profileA], keys: [] });
  render(<App />);
  await screen.findByRole("button", { name: /Default/ });
  expect(screen.getAllByRole("link", {name:"IP bans"})).toHaveLength(1);
  expect(screen.queryByRole("link", {name:"Credentials"})).toBeNull();
  await userEvent.click(screen.getByRole("button", { name: "Choose theme" }));
  await userEvent.click(screen.getByRole("menuitem", { name: "Dark" }));
  await userEvent.click(screen.getByRole("link", { name: "Service settings" }));
  await userEvent.click(await screen.findByRole("button", { name: /^Sign-in & endpoints/ }));
  await userEvent.type(await screen.findByLabelText("Public base URL"), "https://unsaved.example.com");
  expect(fetchMock.mock.calls.filter(([url]) => String(url).endsWith("/config/sso"))).toHaveLength(1);
  await userEvent.keyboard("{Escape}");
  await userEvent.click(await screen.findByRole("button", { name: "Cancel" }));
  expect(screen.getByLabelText("Public base URL")).toHaveValue("https://unsaved.example.com");
});

it("remembers dismissal across Control views and reads only the current team when reopened", async () => {
  const fetchMock = mockPortalFetch({ teams: [profileA], keys: [] });
  const setupRequests = () => fetchMock.mock.calls.map(([url]) => String(url)).filter((url) => url.startsWith("/control/api/onboarding"));
  const user = userEvent.setup();
  const view = render(<App />);
  await user.click(await screen.findByRole("button", { name: "Dismiss guided setup" }));
  expect(setupRequests()).toEqual(["/control/api/onboarding"]);
  view.unmount();

  render(<App />);
  await user.click(await screen.findByRole("button", { name: /Default/ }));
  await screen.findByRole("link", { name: "Credentials" });
  expect(screen.queryByRole("region", { name: "Guided setup" })).not.toBeInTheDocument();
  expect(setupRequests()).toHaveLength(1);
  await user.click(screen.getByRole("button", { name: "Show guided setup" }));
  expect(setupRequests()).toEqual(["/control/api/onboarding", "/control/api/onboarding?team_id=" + profileA.id]);
  await user.click(screen.getByRole("link", { name: "All teams" }));
  expect(await screen.findByRole("region", { name: "Guided setup" })).toBeVisible();
});

it("restores collapsed navigation and closes the mobile sheet after a destination is selected", async () => {
  mockPortalFetch({ teams: [profileA], keys: [] });
  const user = userEvent.setup();
  const view = render(<App />);
  await screen.findByRole("button", { name: /Default/ });
  await user.click(screen.getByRole("button", { name: "Collapse navigation" }));
  expect(localStorage.getItem("denseMem.controlSidebar")).toBe("collapsed");
  expect(screen.getByRole("button", { name: "Expand navigation" })).toHaveAttribute("aria-expanded", "false");
  view.unmount();

  render(<App />);
  await screen.findByRole("button", { name: /Default/ });
  expect(screen.getByRole("button", { name: "Expand navigation" })).toHaveAttribute("aria-expanded", "false");
  await user.click(screen.getByRole("button", { name: "Expand navigation" }));
  expect(localStorage.getItem("denseMem.controlSidebar")).toBe("expanded");
  await user.click(screen.getByRole("button", { name: "Open navigation" }));
  const navigation = await screen.findByRole("dialog", { name: "Control navigation" });
  await user.click(within(navigation).getByRole("link", { name: "Logs" }));
  await screen.findByRole("heading", { name: "Operation Logs" });
  await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  expect(new URLSearchParams(location.search).get("section")).toBe("logs");
});

it("keeps the current team's edits when a filtered workspace switch is cancelled", async () => {
  const secondTeam = { ...profileA, id: "22222222-2222-4222-8222-222222222222", name: "Research" };
  mockPortalFetch({ teams: [profileA, secondTeam], keys: [] });
  const user = userEvent.setup();
  render(<App />);
  await user.click(await screen.findByRole("button", { name: /Default/ }));
  await user.click(screen.getByRole("link", { name: "Team settings" }));
  await user.type(await screen.findByLabelText("Name", { exact: true }), " edited");
  await user.click(screen.getByRole("link", { name: "All teams" }));
  await user.click(await screen.findByRole("button", { name: "Cancel" }));
  expect(screen.getByLabelText("Name", { exact: true })).toHaveValue("Default edited");
  await user.click(screen.getByRole("link", { name: "All teams" }));
  await user.click(await screen.findByRole("button", { name: "Discard changes" }));
  await user.type(await screen.findByLabelText("Search teams"), "research");
  await user.click(await screen.findByRole("button", { name: /Research/ }));
  await waitFor(() => expect(screen.getByLabelText("Current workspace")).toHaveTextContent("Research"));
  expect(new URLSearchParams(location.search).get("team_id")).toBe(secondTeam.id);
});

it("searches across all loaded pages of the team directory", async () => {
  const research = { ...profileA, id: "22222222-2222-4222-8222-222222222222", name: "Research" };
  const teams = [profileA, ...Array.from({ length: 119 }, (_, index) => ({
    ...profileA, id: `00000000-0000-4000-8000-${String(index + 1).padStart(12, "0")}`, name: `Team ${index + 1}`,
  })), research];
  const fetchMock = mockPortalFetch({ teams, keys: [] });
  render(<App />);
  await userEvent.type(await screen.findByLabelText("Search teams"), "Research");
  await userEvent.click(await screen.findByRole("button", { name: /Research/ }));
  expect(new URLSearchParams(location.search).get("team_id")).toBe(research.id);
  const teamPages = fetchMock.mock.calls.map(([url]) => new URL(String(url), location.origin))
    .filter((parsed) => parsed.pathname === "/control/api/teams")
    .map((parsed) => `${parsed.searchParams.get("limit")}:${parsed.searchParams.get("offset")}`);
  expect(teamPages).toEqual(["100:0", "100:100"]);
});

it.each(["unchanged", "changed", "failed"])("discards a confirmed Control team draft before a %s refresh", async (outcome) => {
  const fetchMock = mockPortalFetch({ teams: [profileA], keys: [] });
  const initialFetch = fetchMock.getMockImplementation()!;
  let finish!: (response: Response) => void;
  const refreshed = new Promise<Response>((resolve) => { finish = resolve; });
  let refreshing = false;
  fetchMock.mockImplementation((input, init) => refreshing && new URL(String(input), location.origin).pathname === "/control/api/teams"
    ? refreshed : initialFetch(input, init));
  render(<App />);
  await userEvent.click(await screen.findByRole("button", { name: /Default/ }));
  await userEvent.click(screen.getByRole("link", { name: "Team settings" }));
  const name = await screen.findByLabelText("Name", { exact: true });
  await userEvent.type(name, " edited");
  await userEvent.type(screen.getByLabelText("Description", { exact: true }), "discard this");
  const count = fetchMock.mock.calls.length;
  await userEvent.click(screen.getByRole("button", { name: "Refresh teams" }));
  await userEvent.click(await screen.findByRole("button", { name: "Cancel" }));
  expect(name).toHaveValue("Default edited");
  expect(fetchMock.mock.calls.length).toBe(count);
  refreshing = true;
  await userEvent.click(screen.getByRole("button", { name: "Refresh teams" }));
  await userEvent.click(await screen.findByRole("button", { name: "Discard changes" }));
  await waitFor(() => expect(name).toHaveValue("Default"));
  expect(screen.getByLabelText("Description", { exact: true })).toHaveValue("");
  expect(name).toBeDisabled();
  const team = outcome === "changed" ? { ...profileA, name: "Updated on server", description: "New description" } : profileA;
  finish(new Response(JSON.stringify(outcome === "failed" ? { message: "refresh unavailable" } : { data: [team], pagination: { limit: 20, offset: 0, total: 1 } }), { status: outcome === "failed" ? 503 : 200, headers: { "Content-Type": "application/json" } }));
  await waitFor(() => expect(name).toBeEnabled());
  await waitFor(() => expect(name).toHaveValue(team.name));
  if (outcome === "failed") {
    const refreshUnavailable = await screen.findByText("refresh unavailable", { exact: true });
    expect(refreshUnavailable.closest('[role="alert"]')).toBeInTheDocument();
  }
  await userEvent.click(screen.getByRole("link", { name: "Logs" }));
  expect(await screen.findByRole("heading", { name: "Operation Logs" })).toBeInTheDocument();
  expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
});

it("restores each Logs entry's initial query through Back, Forward and reload", async () => {
  const invocation = {
    team_id: profileA.id, owner_profile_id: "owner-1", invocation_id: "history-call", canonical_attempt_id: "",
    request_hash: "hash", correlation_id: "history-correlation", classification: "execution", outcome: "completed",
    phase: "", protected_cause: "", delivery_stage: "unknown_receipt", retryable: false,
    duration_ms: 1, created_at: "2026-08-18T01:00:00Z", expires_at: "2026-08-25T01:00:00Z", retained_by_legal_hold: false,
  };
  const fetchMock = mockPortalFetch({ teams: [profileA], keys: [], rememberInvocation: {
    summary: invocation, detail: { ...invocation, request_capture_state: "captured", provider_exchanges: [], caller_response_capture_state: "captured" },
  } });
  const queries = () => fetchMock.mock.calls.map(([input]) => new URL(String(input), location.origin)).filter((url) => url.pathname === "/control/api/logs");
  const view = render(<App />);
  await screen.findByRole("button", { name: /Default/ });
  await userEvent.click(screen.getByRole("link", { name: "Logs" }));
  await screen.findByRole("heading", { name: "Operation Logs" });
  const globalURL = location.href;
  await userEvent.click(screen.getByRole("link",{name:"All teams"}));
  await userEvent.click(await screen.findByRole("button",{name:/Default/}));
  await userEvent.click(screen.getByRole("link", { name: "Remember history" }));
  await userEvent.click(await screen.findByRole("tab", { name: /^Calls \(/ }));
  await userEvent.click(await screen.findByRole("button", { name: "Inspect Remember call history-call" }));
  await userEvent.click(await screen.findByRole("button", { name: "View related logs" }));
  await waitFor(() => expect(queries().at(-1)?.searchParams.get("invocation_id")).toBe("history-call"));
  expect(await screen.findByText(/Request history-correlation/)).toBeVisible();
  act(() => window.history.back());
  await screen.findByRole("tab", { name: /^Calls \(/ });
  act(() => window.history.go(-3));
  await waitFor(() => expect(location.href).toBe(globalURL));
  await waitFor(() => expect(queries().at(-1)?.searchParams.has("correlation_id")).toBe(false));
  expect(screen.queryByText(/Request (history|stale)-correlation/)).toBeNull();
  expect(queries().at(-1)?.searchParams.has("invocation_id")).toBe(false);
  act(() => window.history.go(3));
  await screen.findByRole("tab", { name: /^Calls \(/ });
  act(() => window.history.forward());
  await waitFor(() => expect(queries().at(-1)?.searchParams.get("invocation_id")).toBe("history-call"));
  expect(queries().at(-1)?.searchParams.get("team_id")).toBe(profileA.id);
  view.unmount();
  render(<App />);
  expect(await screen.findByText(/Request history-correlation/)).toBeVisible();
  await userEvent.click(screen.getByRole("link", { name: "Logs" }));
  await waitFor(() => expect(queries().at(-1)?.searchParams.has("invocation_id")).toBe(false));
});


it("queries Logs once when returning to it and again for a same-entry click", async () => {
  const fetchMock = mockPortalFetch({ teams: [profileA], keys: [] });
  const queries = () => fetchMock.mock.calls.map(([input]) => new URL(String(input), location.origin)).filter((url) => url.pathname === "/control/api/logs");
  render(<App />);
  await screen.findByRole("button", { name: /Default/ });
  await userEvent.click(screen.getByRole("link", { name: "Logs" }));
  await screen.findByRole("heading", { name: "Operation Logs" });
  await userEvent.click(screen.getByRole("link", { name: "All teams" }));
  await waitFor(() => expect(screen.queryByRole("heading", { name: "Operation Logs" })).not.toBeInTheDocument());
  const before = queries().length;

  await userEvent.click(screen.getByRole("link", { name: "Logs" }));
  await screen.findByRole("heading", { name: "Operation Logs" });
  await waitFor(() => expect(queries()).toHaveLength(before + 1));
  await act(async () => { await new Promise((resolve) => setTimeout(resolve, 50)); });
  expect(queries()).toHaveLength(before + 1);

  await userEvent.click(screen.getByRole("link", { name: "Logs" }));
  await waitFor(() => expect(queries()).toHaveLength(before + 2));
});

it("omits retired graph and Dream destinations", async () => {
  mockPortalFetch({ teams: [profileA], keys: [] });
  render(<App />);
  await screen.findByRole("button", { name: /Default/ });
  expect(screen.queryByRole("link", {name:"Dream history"})).not.toBeInTheDocument();
  expect(screen.queryByRole("link", {name:"Conflicts"})).not.toBeInTheDocument();
  await userEvent.click(screen.getByRole("button", {name:/Default/}));
  expect(screen.getByRole("link", {name:"Evidence conflicts"})).toBeInTheDocument();
});

it.each(["Filters", "Logs"])("restores each investigation after returning through %s and discards forward entries on a new branch", async (via) => {
  window.history.replaceState(null, "", "?section=logs&logs_scope=all");
  mockPortalFetch({ teams: [profileA], keys: [] });
  render(<App />);
  const search = () => screen.findByLabelText("Search log messages");
  for (const draft of ["first draft", "second draft"]) {
    if (draft === "second draft") {
      if (via === "Filters") {
        await userEvent.click(screen.getByRole("button", { name: "Filters" }));
        await userEvent.clear(screen.getByLabelText("Correlation ID"));
        await userEvent.click(screen.getByRole("button", { name: "Apply filters" }));
      } else {
        await userEvent.click(screen.getByRole("link", { name: "Logs" }));
      }
    }
    await userEvent.type(await search(), draft);
    await userEvent.click(await screen.findByRole("button", { name: "Inspect log sso login oidc claims read" }));
    await userEvent.click(await screen.findByRole("button", { name: "View related logs" }));
    await screen.findByRole("button", { name: "Back to results" });
    expect(location.href + JSON.stringify(history.state)).not.toContain("draft");
  }
  act(() => history.back());
  await screen.findByDisplayValue("second draft");
  act(() => history.go(via === "Filters" ? -1 : -2));
  await screen.findByDisplayValue("first draft");
  act(() => history.go(via === "Filters" ? 2 : 1));
  await screen.findByRole("button", { name: "Back to results" });
  await userEvent.click(screen.getByRole("link", { name: "Logs" }));
  await waitFor(() => expect(location.search).not.toContain("correlation_id"));
  expect(await search()).toHaveValue("");
  expect(screen.queryByRole("button", { name: "Back to results" })).toBeNull();
});

it("keeps a restored log investigation when branching to All teams", async () => {
  window.history.replaceState(null, "", "?section=logs&logs_scope=all");
  mockPortalFetch({ teams: [profileA], keys: [] });
  render(<App />);
  await userEvent.type(await screen.findByLabelText("Search log messages"), "saved investigation{Enter}");
  await userEvent.click(await screen.findByRole("button", { name: "Inspect log sso login oidc claims read" }));
  await userEvent.click(await screen.findByRole("button", { name: "View related logs" }));
  await screen.findByRole("button", { name: "Back to results" });
  act(() => history.back());
  await screen.findByDisplayValue("saved investigation");
  await userEvent.click(screen.getByRole("link", { name: "All teams" }));
  await screen.findByRole("button", { name: /Default/ });
  act(() => history.back());
  expect(await screen.findByLabelText("Search log messages")).toHaveValue("saved investigation");
});
