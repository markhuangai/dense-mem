import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { UserPortalApp } from "./App";
import { authorizationHeader, expectCurrentWorkspace, jsonResponse, ssoSessions } from "./App.test-helpers";
import { UserApi, type UserSession } from "./api";

const baseSession: UserSession = {
  memory_access: { private: { read: true, write: true }, team_shared: { read: true, write: false } },
  public_base_url: "https://memory.example.test",
  team: {
    id: "11111111-1111-4111-8111-111111111111",
    name: "Research Team",
    description: "",
    created_at: "2026-05-01T12:00:00Z",
    updated_at: "2026-05-01T12:00:00Z",
  },
  membership: {
    team_id: "11111111-1111-4111-8111-111111111111",
    name: "Mine",
    grants: ["read"],
    role: "member",
  },
  credential: {
    id: "22222222-2222-4222-8222-222222222222",
    team_id: "11111111-1111-4111-8111-111111111111",
    name: "Mine",
    key_suffix: "abc123",
    scopes: ["read"],
    role: "member",
    rate_limit: 120,
    last_used_at: null,
    expires_at: null,
    created_at: "2026-05-01T12:00:00Z",
    memory_access: { private: { read: true, write: true }, team_shared: { read: true, write: false } },
  },
  teams: [],
  personal_credentials: [],
};

const signedOut = () => jsonResponse({ code: "AUTH_MISSING", message: "authentication required", details: null }, 401);

function historyResponse(teamID: string, data: unknown) {
  const response = jsonResponse({ data });
  response.headers.set("X-Dense-Mem-Team-ID", teamID);
  return response;
}

type Handler = (init?: RequestInit) => Response | Promise<Response>;

// Routes are keyed "METHOD /path"; anything else answers 404.
function routeFetch(routes: Record<string, Handler>) {
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const handler = routes[`${init?.method ?? "GET"} ${String(input)}`];
    return handler ? handler(init) : jsonResponse({ message: "not found" }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

function requestCount(fetchMock: ReturnType<typeof routeFetch>, route: string) {
  return fetchMock.mock.calls.filter(([input, init]) => `${init?.method ?? "GET"} ${String(input)}` === route).length;
}

function deferred() {
  let resolve!: (response: Response) => void;
  const promise = new Promise<Response>((done) => { resolve = done; });
  return { promise, resolve };
}

beforeEach(() => {
  sessionStorage.clear();
  localStorage.clear();
  vi.restoreAllMocks();
});

describe("UserPortalApp cookie sessions", () => {
  it("exchanges a remembered API-key login without storing the raw key", async () => {
    let portalSessionCreated = false;
    const fetchMock = routeFetch({
      "GET /ui/api/sso/providers": () => jsonResponse({ data: [] }),
      "GET /ui/api/session": (init) => {
        expect(authorizationHeader(init)).toBe("");
        return portalSessionCreated ? jsonResponse({ data: baseSession }) : signedOut();
      },
      "POST /ui/api/session": (init) => {
        expect(authorizationHeader(init)).toBe("Bearer dm_key");
        expect(init?.body).toBe(JSON.stringify({ remember: true }));
        portalSessionCreated = true;
        return jsonResponse({ data: { status: "signed_in" } });
      },
    });

    render(<UserPortalApp />);
    await userEvent.type(await screen.findByLabelText(/api key/i), "dm_key");
    await userEvent.click(screen.getByRole("checkbox", { name: /7 days/i }));
    await userEvent.click(screen.getByRole("button", { name: /sign in/i }));

    await expectCurrentWorkspace("Research Team");
    expect(sessionStorage.getItem("denseMem.userApiKey")).toBeNull();
    expect(requestCount(fetchMock, "POST /ui/api/session")).toBe(1);
    // The mount probe plus the cookie check after sign-in; the portal reuses that session.
    expect(requestCount(fetchMock, "GET /ui/api/session")).toBe(2);
  });

  it.each([
    ["an SSO session", ssoSessions(baseSession).initial],
    ["a remembered API-key session", baseSession],
  ])("opens %s from one probe without showing the sign-in form", async (_mode, session) => {
    const probe = deferred();
    const fetchMock = routeFetch({
      "GET /ui/api/sso/providers": () => jsonResponse({ data: [] }),
      "GET /ui/api/session": () => probe.promise,
    });

    render(<UserPortalApp />);
    expect(await screen.findByText("Checking sign-in")).toBeInTheDocument();
    expect(screen.queryByLabelText(/api key/i)).not.toBeInTheDocument();
    probe.resolve(jsonResponse({ data: session }));

    await expectCurrentWorkspace("Research Team");
    expect(screen.queryByLabelText(/api key/i)).not.toBeInTheDocument();
    expect(requestCount(fetchMock, "GET /ui/api/session")).toBe(1);
    expect(requestCount(fetchMock, "GET /ui/api/sso/providers")).toBe(1);
  });

  it("treats a 401 probe as signed out", async () => {
    routeFetch({
      "GET /ui/api/sso/providers": () => jsonResponse({ data: [] }),
      "GET /ui/api/session": signedOut,
    });

    render(<UserPortalApp />);
    expect(await screen.findByLabelText(/api key/i)).toBeInTheDocument();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Retry" })).not.toBeInTheDocument();
  });

  it("opens a valid session while provider discovery is still pending", async () => {
    routeFetch({
      "GET /ui/api/sso/providers": () => new Promise<Response>(() => {}),
      "GET /ui/api/session": () => jsonResponse({ data: baseSession }),
    });

    render(<UserPortalApp />);
    await expectCurrentWorkspace("Research Team");
    expect(screen.queryByLabelText(/api key/i)).not.toBeInTheDocument();
  });

  it("shows API-key sign-in while provider discovery is still pending", async () => {
    const providers = deferred();
    routeFetch({
      "GET /ui/api/sso/providers": () => providers.promise,
      "GET /ui/api/session": signedOut,
    });

    render(<UserPortalApp />);
    expect(await screen.findByLabelText(/api key/i)).toBeInTheDocument();
    expect(screen.queryByText("Checking sign-in")).not.toBeInTheDocument();

    providers.resolve(jsonResponse({ data: [{ id: "okta", name: "Okta" }] }));
    expect(await screen.findByRole("button", { name: "Okta" })).toBeInTheDocument();
  });

  it("shows the server's 403 message on the sign-in form without Retry", async () => {
    routeFetch({
      "GET /ui/api/sso/providers": () => jsonResponse({ data: [] }),
      "GET /ui/api/session": () => jsonResponse({ code: "FORBIDDEN", message: "SSO access was revoked for this account" }, 403),
    });

    render(<UserPortalApp />);
    expect(await screen.findByRole("alert")).toHaveTextContent("SSO access was revoked for this account");
    expect(screen.getByLabelText(/api key/i)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Retry" })).not.toBeInTheDocument();
  });

  it.each([
    ["429", () => jsonResponse({ code: "RATE_LIMITED", message: "too many requests" }, 429)],
    ["500", () => jsonResponse({ code: "INTERNAL_ERROR", message: "session store unavailable" }, 500)],
    ["a network failure", () => Promise.reject(new TypeError("Failed to fetch"))],
  ])("keeps the sign-in form with an error and Retry after %s", async (_failure, failure) => {
    let attempts = 0;
    const fetchMock = routeFetch({
      "GET /ui/api/sso/providers": () => jsonResponse({ data: [] }),
      "GET /ui/api/session": () => (attempts += 1) === 1 ? failure() : jsonResponse({ data: baseSession }),
    });

    render(<UserPortalApp />);
    expect(await screen.findByRole("alert")).toHaveTextContent("Could not check your sign-in");
    expect(screen.getByLabelText(/api key/i)).toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "Retry" }));
    await expectCurrentWorkspace("Research Team");
    expect(requestCount(fetchMock, "GET /ui/api/session")).toBe(2);
  });

  it.each([401, 404])("shows no SSO notice when providers answer %i", async (status) => {
    routeFetch({
      "GET /ui/api/sso/providers": () => jsonResponse({ message: "not available" }, status),
      "GET /ui/api/session": signedOut,
    });

    render(<UserPortalApp />);
    expect(await screen.findByLabelText(/api key/i)).toBeInTheDocument();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Retry" })).not.toBeInTheDocument();
  });

  it("shows a providers failure beside the form and retries it", async () => {
    let attempts = 0;
    routeFetch({
      "GET /ui/api/sso/providers": () => (attempts += 1) === 1
        ? jsonResponse({ code: "INTERNAL_ERROR", message: "provider registry unavailable" }, 500)
        : jsonResponse({ data: [{ id: "okta", name: "Okta" }] }),
      "GET /ui/api/session": signedOut,
    });

    render(<UserPortalApp />);
    expect(await screen.findByRole("alert")).toHaveTextContent("provider registry unavailable");
    expect(screen.getByLabelText(/api key/i)).toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("button", { name: "Okta" })).toBeInTheDocument();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });

  it("submits one sign-in while the first is pending", async () => {
    const created = deferred();
    let portalSessionCreated = false;
    const fetchMock = routeFetch({
      "GET /ui/api/sso/providers": () => jsonResponse({ data: [] }),
      "GET /ui/api/session": () => portalSessionCreated ? jsonResponse({ data: baseSession }) : signedOut(),
      "POST /ui/api/session": () => created.promise,
    });

    render(<UserPortalApp />);
    const key = await screen.findByLabelText(/api key/i);
    await userEvent.type(key, "dm_key");
    fireEvent.submit(key.closest("form")!);
    await waitFor(() => expect(screen.getByRole("button", { name: /sign in/i })).toBeDisabled());
    fireEvent.submit(key.closest("form")!);
    expect(requestCount(fetchMock, "POST /ui/api/session")).toBe(1);

    portalSessionCreated = true;
    created.resolve(jsonResponse({ data: { status: "signed_in" } }));
    await expectCurrentWorkspace("Research Team");
    expect(requestCount(fetchMock, "POST /ui/api/session")).toBe(1);
  });

  it("honors a returned 401 after closing Connect in the same cookie session", async () => {
    const pending = deferred();
    let signal: AbortSignal | null | undefined;
    routeFetch({
      "GET /ui/api/session": () => jsonResponse({ data: baseSession }),
      "GET /ui/api/onboarding": (init) => { signal = init?.signal; return pending.promise; },
    });
    render(<UserPortalApp />);
    await expectCurrentWorkspace(baseSession.team.name);
    await userEvent.click(screen.getByRole("button", { name: "Connect" }));
    const dialog = await screen.findByRole("dialog", { name: "Connect to Dense-Mem" });
    await userEvent.click(within(dialog).getByRole("button", { name: "Close" }));
    await waitFor(() => expect(signal?.aborted).toBe(true));
    pending.resolve(signedOut());
    expect(await screen.findByText("Session expired. Sign in again.")).toBeVisible();
  });

  it("honors a Connect 401 even when an unchanged session refresh finishes first", async () => {
    const refresh = deferred();
    const connect = deferred();
    let refreshing = false;
    const calls = routeFetch({
      "GET /ui/api/session": () => refreshing ? refresh.promise : jsonResponse({ data: baseSession }),
      "GET /ui/api/onboarding": () => connect.promise,
    });
    render(<UserPortalApp />);
    await expectCurrentWorkspace(baseSession.team.name);
    refreshing = true;
    await userEvent.click(screen.getByRole("button", { name: "Refresh session" }));
    await waitFor(() => expect(requestCount(calls, "GET /ui/api/session")).toBe(2));
    await userEvent.click(screen.getByRole("button", { name: "Connect" }));
    await waitFor(() => expect(requestCount(calls, "GET /ui/api/onboarding")).toBe(1));
    await act(async () => { refresh.resolve(jsonResponse({ data: baseSession })); });
    connect.resolve(signedOut());
    expect(await screen.findByText("Session expired. Sign in again.")).toBeVisible();
    expect(screen.queryByLabelText("Current workspace")).toBeNull();
  });

  it("honors an outstanding session 401 after updating the personal key list", async () => {
    const { initial } = ssoSessions(baseSession);
    const credential = { ...baseSession.credential!, scopes: ["read", "write"] };
    const session = { ...initial, membership: { ...initial.membership, grants: credential.scopes }, personal_credentials: [credential] };
    const rotation = deferred();
    const refresh = deferred();
    let refreshing = false;
    const calls = routeFetch({
      "GET /ui/api/session": () => refreshing ? refresh.promise : jsonResponse({ data: session }),
      [`POST /ui/api/sso/credentials/${credential.id}/rotate`]: () => rotation.promise,
    });
    render(<UserPortalApp />);
    await expectCurrentWorkspace(initial.team.name);
    await userEvent.click(screen.getByRole("link", { name: "My credentials" }));
    await userEvent.click(await screen.findByRole("button", { name: "Regenerate key" }));
    const dialog = await screen.findByRole("alertdialog", { name: "Regenerate API key?" });
    await userEvent.click(within(dialog).getByRole("button", { name: "Regenerate key" }));
    refreshing = true;
    await userEvent.click(screen.getByRole("button", { name: "Refresh session" }));
    await waitFor(() => expect(requestCount(calls, "GET /ui/api/session")).toBe(2));
    rotation.resolve(jsonResponse({ data: { credential, api_key: "synthetic-replacement" } }));
    expect(await screen.findByDisplayValue("synthetic-replacement")).toBeVisible();
    refresh.resolve(signedOut());
    expect(await screen.findByText("Session expired. Sign in again.")).toBeVisible();
    expect(screen.queryByLabelText("Current workspace")).toBeNull();
    expect(screen.queryByDisplayValue("synthetic-replacement")).toBeNull();
  });

  it.each(["team", "grants", "sign-in"])("checks cached History after another tab changes the SSO %s", async (change) => {
    const { switched, initial } = ssoSessions(baseSession);
    let current = switched;
    const calls = routeFetch({
      "GET /ui/api/session": () => jsonResponse({ data: current }),
      "GET /ui/api/topics/records?kind=&cursor=&limit=50": () => jsonResponse({ data: { records: [] } }),
      "GET /ui/api/topics/status": () => jsonResponse({ data: null }),
      "GET /ui/api/topics/drafts?cursor=&limit=50": () => historyResponse(switched.team.id, { drafts: [
        { id: "draft", reason: "Original draft", version: 1, state: "open", edits: [] },
      ] }),
      "GET /ui/api/topics/publications?after=0&limit=50": () => historyResponse(switched.team.id, { publications: [] }),
    });
    document.cookie = "dense_mem_sso_csrf=first; path=/";
    try {
      render(<UserPortalApp />);
      await expectCurrentWorkspace(switched.team.name);
      await userEvent.click(screen.getByRole("link", { name: "Topics" }));
      await userEvent.click(await screen.findByRole("tab", { name: "History" }));
      expect(await screen.findByText(/Original draft/)).toBeVisible();
      await userEvent.click(screen.getByRole("tab", { name: "Catalog" }));
      if (change === "team") current = { ...initial, membership: { ...switched.membership, team_id: initial.team.id } };
      if (change === "grants") current = { ...switched, membership: { ...switched.membership, grants: ["read"] } };
      if (change === "sign-in") document.cookie = "dense_mem_sso_csrf=second; path=/";
      await userEvent.click(screen.getByRole("tab", { name: "History" }));
      expect(await screen.findByRole("alert")).toHaveTextContent("Workspace changed. Refresh session");
      expect(screen.queryByText(/Original draft/)).toBeNull();
      expect(requestCount(calls, "GET /ui/api/topics/drafts?cursor=&limit=50")).toBe(1);
    } finally {
      document.cookie = "dense_mem_sso_csrf=; max-age=0; path=/";
    }
  });

  it.each(["another team", "another team and back"])("discards a delayed History response after a switch to %s", async (change) => {
    const { switched, initial } = ssoSessions(baseSession);
    let current = switched;
    const pending = deferred();
    const calls = routeFetch({
      "GET /ui/api/session": () => jsonResponse({ data: current }),
      "POST /ui/api/sso/team": (init) => {
        current = JSON.parse(String(init?.body)).team_id === switched.team.id ? switched : initial;
        return jsonResponse({ data: current });
      },
      "GET /ui/api/topics/records?kind=&cursor=&limit=50": () => jsonResponse({ data: { records: [] } }),
      "GET /ui/api/topics/status": () => jsonResponse({ data: null }),
      "GET /ui/api/topics/drafts?cursor=&limit=50": () => pending.promise,
      "GET /ui/api/topics/publications?after=0&limit=50": () => historyResponse(switched.team.id, { publications: [] }),
    });
    render(<UserPortalApp />);
    await expectCurrentWorkspace(switched.team.name);
    await userEvent.click(screen.getByRole("link", { name: "Topics" }));
    await userEvent.click(await screen.findByRole("tab", { name: "History" }));
    await waitFor(() => expect(requestCount(calls, "GET /ui/api/topics/drafts?cursor=&limit=50")).toBe(1));
    const otherTab = new UserApi("", "sso");
    await otherTab.switchSSOTeam(initial.team.id);
    if (change === "another team and back") await otherTab.switchSSOTeam(switched.team.id);
    pending.resolve(historyResponse(switched.team.id, { drafts: [{ id: "late", reason: "Late draft", edits: [] }] }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Workspace changed. Refresh session");
    expect(screen.queryByText(/Late draft/)).toBeNull();
  });

  it("keeps cached History available if the server refuses a switch in another tab", async () => {
    const { switched, initial } = ssoSessions(baseSession);
    const calls = routeFetch({
      "GET /ui/api/session": () => jsonResponse({ data: switched }),
      "POST /ui/api/sso/team": () => jsonResponse({ message: "Access denied" }, 403),
      "GET /ui/api/topics/records?kind=&cursor=&limit=50": () => jsonResponse({ data: { records: [] } }),
      "GET /ui/api/topics/status": () => jsonResponse({ data: null }),
      "GET /ui/api/topics/drafts?cursor=&limit=50": () => historyResponse(switched.team.id, { drafts: [] }),
      "GET /ui/api/topics/publications?after=0&limit=50": () => historyResponse(switched.team.id, {
        publications: [{ id: "saved", revision: 1, reason: "Original publication" }],
      }),
    });
    render(<UserPortalApp />);
    await expectCurrentWorkspace(switched.team.name);
    await userEvent.click(screen.getByRole("link", { name: "Topics" }));
    await userEvent.click(await screen.findByRole("tab", { name: "History" }));
    expect(await screen.findByText(/Original publication/)).toBeVisible();
    await userEvent.click(screen.getByRole("tab", { name: "Catalog" }));
    await expect(new UserApi("", "sso").switchSSOTeam(initial.team.id)).rejects.toMatchObject({ status: 403 });
    await userEvent.click(screen.getByRole("tab", { name: "History" }));
    expect(await screen.findByText(/Original publication/)).toBeVisible();
    expect(requestCount(calls, "GET /ui/api/topics/publications?after=0&limit=50")).toBe(1);
  });

  it("can retry History with only one session GET available per window", async () => {
    const { switched } = ssoSessions(baseSession);
    let remaining = 1;
    const calls = routeFetch({
      "GET /ui/api/session": () => remaining-- > 0 ? jsonResponse({ data: switched }) : jsonResponse({ message: "Rate limited" }, 429),
      "GET /ui/api/topics/records?kind=&cursor=&limit=50": () => jsonResponse({ data: { records: [] } }),
      "GET /ui/api/topics/status": () => jsonResponse({ data: null }),
      "GET /ui/api/topics/drafts?cursor=&limit=50": () => historyResponse(switched.team.id, { drafts: [] }),
      "GET /ui/api/topics/publications?after=0&limit=50": () => historyResponse(switched.team.id, {
        publications: [{ id: "saved", revision: 1, reason: "Published revision" }],
      }),
    });
    render(<UserPortalApp />);
    await expectCurrentWorkspace(switched.team.name);
    await userEvent.click(screen.getByRole("link", { name: "Topics" }));
    await userEvent.click(await screen.findByRole("tab", { name: "History" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Rate limited");
    expect(screen.queryByText(/Published revision/)).toBeNull();
    remaining = 1;
    await userEvent.click(screen.getByRole("button", { name: "Retry history" }));
    expect(await screen.findByRole("button", { name: /Published revision/ })).toBeVisible();
    expect(requestCount(calls, "GET /ui/api/session")).toBe(3);
  });

  it("ignores a late History 401 from the previous SSO team", async () => {
    const { initial, switched } = ssoSessions(baseSession);
    const pending = deferred();
    let signal: AbortSignal | null | undefined;
    routeFetch({
      "GET /ui/api/session": () => jsonResponse({ data: switched }),
      "POST /ui/api/sso/team": () => jsonResponse({ data: initial }),
      "GET /ui/api/topics/records?kind=&cursor=&limit=50": () => jsonResponse({ data: { records: [] } }),
      "GET /ui/api/topics/status": () => jsonResponse({ data: null }),
      "GET /ui/api/topics/drafts?cursor=&limit=50": (init) => { signal = init?.signal; return pending.promise; },
      "GET /ui/api/topics/publications?after=0&limit=50": () => historyResponse(switched.team.id, { publications: [] }),
    });
    render(<UserPortalApp />);
    await expectCurrentWorkspace(switched.team.name);
    await userEvent.click(screen.getByRole("link", { name: "Topics" }));
    await userEvent.click(await screen.findByRole("tab", { name: "History" }));
    await waitFor(() => expect(signal?.aborted).toBe(false));
    await userEvent.click(screen.getByRole("button", { name: "Choose team" }));
    await userEvent.click(screen.getByRole("button", { name: initial.team.name }));
    await expectCurrentWorkspace(initial.team.name);
    expect(signal?.aborted).toBe(true);
    await act(async () => { pending.resolve(signedOut()); });
    await expectCurrentWorkspace(initial.team.name);
    expect(screen.queryByText("Session expired. Sign in again.")).toBeNull();
  });

  it("returns to sign-in when a later cookie-session request answers 401", async () => {
    let expired = false;
    const fetchMock = routeFetch({
      "GET /ui/api/sso/providers": () => jsonResponse({ data: [] }),
      "GET /ui/api/session": () => expired ? signedOut() : jsonResponse({ data: ssoSessions(baseSession).initial }),
    });

    render(<UserPortalApp />);
    await expectCurrentWorkspace("Research Team");
    expired = true;
    await userEvent.click(screen.getByRole("button", { name: "Refresh session" }));

    expect(await screen.findByRole("alert")).toHaveTextContent("Session expired. Sign in again.");
    expect(screen.getByLabelText(/api key/i)).toBeInTheDocument();
    expect(screen.queryByLabelText("Current workspace")).not.toBeInTheDocument();
    expect(requestCount(fetchMock, "GET /ui/api/session")).toBe(2);
  });

  it.each(["cached", "pending"])("withholds %s History when a legacy bearer manager is demoted", async (state) => {
    sessionStorage.setItem("denseMem.userApiKey", "dm_key");
    const manager: UserSession = {
      ...baseSession,
      membership: { ...baseSession.membership, role: "manager" },
      credential: { ...baseSession.credential!, role: "manager" },
    };
    let demoted = false;
    const pending = deferred();
    const calls = routeFetch({
      "GET /ui/api/session": () => jsonResponse({ data: demoted ? baseSession : manager }),
      "GET /ui/api/topics/records?kind=&cursor=&limit=50": () => jsonResponse({ data: { records: [] } }),
      "GET /ui/api/topics/status": () => jsonResponse({ data: null }),
      "GET /ui/api/topics/drafts?cursor=&limit=50": () => pending.promise,
      "GET /ui/api/topics/publications?after=0&limit=50": () => historyResponse(manager.team.id, { publications: [] }),
    });
    render(<UserPortalApp />);
    await expectCurrentWorkspace(manager.team.name);
    await userEvent.click(screen.getByRole("link", { name: "Topics" }));
    await userEvent.click(await screen.findByRole("tab", { name: "History" }));
    expect(requestCount(calls, "GET /ui/api/topics/drafts?cursor=&limit=50")).toBe(1);
    const drafts = historyResponse(manager.team.id, { drafts: [
      { id: "draft", reason: "Manager draft", version: 1, state: "open", edits: [] },
    ] });
    if (state === "cached") {
      pending.resolve(drafts);
      expect(await screen.findByText(/Manager draft/)).toBeVisible();
      await userEvent.click(screen.getByRole("tab", { name: "Catalog" }));
      demoted = true;
      await userEvent.click(screen.getByRole("tab", { name: "History" }));
    } else {
      demoted = true;
      pending.resolve(drafts);
    }
    expect(await screen.findByRole("alert")).toHaveTextContent("Workspace changed. Refresh session");
    expect(screen.queryByText(/Manager draft/)).toBeNull();
    expect(requestCount(calls, "GET /ui/api/topics/drafts?cursor=&limit=50")).toBe(1);
  });

  it("keeps a legacy bearer session in the portal when a request answers 401", async () => {
    sessionStorage.setItem("denseMem.userApiKey", "dm_key");
    let revoked = false;
    routeFetch({
      "GET /ui/api/session": () => revoked ? jsonResponse({ code: "AUTH_INVALID", message: "api key revoked" }, 401) : jsonResponse({ data: baseSession }),
    });

    render(<UserPortalApp />);
    await expectCurrentWorkspace("Research Team");
    revoked = true;
    await userEvent.click(screen.getByRole("button", { name: "Refresh session" }));

    expect(await screen.findByRole("alert")).toHaveTextContent("api key revoked");
    expect(screen.queryByLabelText(/api key/i)).not.toBeInTheDocument();
  });

  it("re-enables Refresh when a team switch supersedes a pending refresh", async () => {
    const { initial, switched, secondTeam } = ssoSessions(baseSession);
    const refresh = deferred();
    let refreshing = false;
    routeFetch({
      "GET /ui/api/sso/providers": () => jsonResponse({ data: [] }),
      "GET /ui/api/session": () => refreshing ? refresh.promise : jsonResponse({ data: initial }),
      "POST /ui/api/sso/team": () => jsonResponse({ data: switched }),
    });

    render(<UserPortalApp />);
    await expectCurrentWorkspace(initial.team.name);
    refreshing = true;
    const refreshButton = screen.getByRole("button", { name: "Refresh session" });
    await userEvent.click(refreshButton);
    await waitFor(() => expect(refreshButton).toBeDisabled());

    await userEvent.click(screen.getByRole("button", { name: "Choose team" }));
    await userEvent.click(screen.getByRole("button", { name: secondTeam.name }));
    await expectCurrentWorkspace(secondTeam.name);
    await waitFor(() => expect(refreshButton).toBeEnabled());
    refresh.resolve(jsonResponse({ data: initial }));
  });
});
