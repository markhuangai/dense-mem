import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import userEvent from "@testing-library/user-event";
import { ControlApi } from "../api";
import { jsonResponse, keyA, mockPortalFetch, profileA, telemetrySnapshot } from "../App.test-helpers";
import { TeamOverviewPanel } from "./TeamWorkspace";
import { TeamCredentialsPanel } from "./TeamCredentialsPanel";
import { TeamManagementPanel } from "../user/TeamManagementPanel";
import { UserApi, type UserSession } from "../user/api";
import { PortalEnvironment, usePortalNavigation } from "../ui/navigation";

function renderOverview() {
  return render(<TeamOverviewPanel api={new ControlApi("test-control-token")} team={profileA} />);
}

function telemetryRegion() {
  return within(screen.getByRole("region", { name: "Team telemetry" }));
}

afterEach(() => vi.unstubAllGlobals());

describe("Team overview telemetry", () => {
  it("fetches scoped telemetry independently and changes the range", async () => {
    const requests = mockPortalFetch({ teams: [profileA], keys: [] });
    renderOverview();
    await telemetryRegion().findByRole("group", { name: "HTTP requests samples" });
    expect(telemetryRegion().getByRole("button", { name: "1h" })).toHaveAttribute("aria-pressed", "true");
    expect(within(screen.getByRole("region", { name: "Top signals" })).getByText("90 ms")).toBeVisible();

    for (const window of ["15m", "12h", "1d"]) {
      fireEvent.click(telemetryRegion().getByRole("button", { name: window }));
      await telemetryRegion().findByRole("group", { name: "HTTP requests samples" });
      const telemetryRequest = requests.mock.calls.find(([url]) => String(url).includes(`/telemetry?window=${window}`));
      const params = new URL(String(telemetryRequest?.[0]), "http://localhost").searchParams;
      expect(Object.fromEntries(params)).toEqual({ scope: "team", team_id: profileA.id, window, series: "http_rps" });
    }
    expect(requests.mock.calls.filter(([url]) => String(url).includes("/metrics?"))).toHaveLength(1);
  });

  it.each([404, 503])("keeps metrics and alerts visible on telemetry HTTP %s", async (status) => {
    mockPortalFetch({ teams: [profileA], keys: [], telemetry: () => jsonResponse({ message: "unavailable" }, status) });
    renderOverview();
    expect(await telemetryRegion().findByText("Telemetry unavailable")).toBeVisible();
    expect(within(screen.getByRole("region", { name: "Recent alerts" })).getByText("Request errors detected")).toBeVisible();
    expect(telemetryRegion().queryByRole("group", { name: "HTTP requests samples" })).not.toBeInTheDocument();
  });

  it("reports an explicitly unavailable snapshot", async () => {
    mockPortalFetch({ teams: [profileA], keys: [], telemetry: () => jsonResponse({ data: { ...telemetrySnapshot, available: false } }) });
    renderOverview();
    expect(await telemetryRegion().findByText("Telemetry unavailable")).toBeVisible();
  });

  it("reports degradation and an empty series without making up samples", async () => {
    mockPortalFetch({ teams: [profileA], keys: [], telemetry: () => jsonResponse({
      data: { ...telemetrySnapshot, status: "degraded", message: "Some queries failed", series: [{ ...telemetrySnapshot.series[0], points: [] }] },
    }) });
    renderOverview();
    expect(await telemetryRegion().findByText("Telemetry degraded · Some queries failed")).toBeVisible();
    expect(telemetryRegion().getByText("No samples recorded in this window.")).toBeVisible();
    expect(telemetryRegion().queryByRole("group", { name: "HTTP requests samples" })).not.toBeInTheDocument();
  });

  it("keeps telemetry visible when the independent metrics request fails", async () => {
    mockPortalFetch({ teams: [profileA], keys: [], metrics: "error" });
    renderOverview();
    await telemetryRegion().findByRole("group", { name: "HTTP requests samples" });
    expect(await within(screen.getByRole("region", { name: "Recent alerts" })).findByText("Metrics unavailable")).toBeVisible();
  });

  it("aborts old requests and ignores a late result and an AbortError", async () => {
    let previousSignal: AbortSignal | null | undefined;
    let finishPrevious!: (response: Response) => void;
    const pendingResponse = new Promise<Response>((resolve) => { finishPrevious = resolve; });
    mockPortalFetch({ teams: [profileA], keys: [], telemetry: (url, signal) => {
      if (url.searchParams.get("window") === "1h") {
        previousSignal = signal;
        return pendingResponse;
      }
      if (url.searchParams.get("window") === "15m") return Promise.reject(new DOMException("aborted", "AbortError"));
      return jsonResponse({ data: telemetrySnapshot });
    } });
    renderOverview();
    await waitFor(() => expect(previousSignal).toBeDefined());
    await act(async () => fireEvent.click(telemetryRegion().getByRole("button", { name: "15m" })));
    expect(previousSignal?.aborted).toBe(true);
    expect(telemetryRegion().queryByText("Telemetry unavailable")).not.toBeInTheDocument();
    fireEvent.click(telemetryRegion().getByRole("button", { name: "12h" }));
    await telemetryRegion().findByRole("group", { name: "HTTP requests samples" });

    await act(async () => finishPrevious(jsonResponse({ message: "late error" }, 503)));
    expect(telemetryRegion().getByRole("group", { name: "HTTP requests samples" })).toBeVisible();
    expect(telemetryRegion().queryByText("Telemetry unavailable")).not.toBeInTheDocument();
  });
});

describe("Credential list cancellation", () => {
  it("stops walking credential pages when the overview unmounts", async () => {
    const fetchMock = mockPortalFetch({ teams: [profileA], keys: [] });
    const initialFetch = fetchMock.getMockImplementation()!;
    let release!: (response: Response) => void;
    let firstSignal: AbortSignal | null | undefined;
    const credentialRequests = () => fetchMock.mock.calls.filter(([input]) => new URL(String(input), location.origin).pathname.endsWith("/credentials")).length;
    fetchMock.mockImplementation((input, init) => {
      if (!new URL(String(input), location.origin).pathname.endsWith("/credentials")) return initialFetch(input, init);
      firstSignal ??= init?.signal;
      return new Promise<Response>((resolve) => { release = resolve; });
    });
    const view = renderOverview();
    await waitFor(() => expect(credentialRequests()).toBe(1));

    view.unmount();
    expect(firstSignal?.aborted).toBe(true);
    await act(async () => release(jsonResponse({ data: [keyA()], pagination: { limit: 100, offset: 0, total: 250 } })));
    expect(credentialRequests()).toBe(1);
  });

  it("aborts the credential list when either credentials panel unmounts", async () => {
    const control = vi.fn((_teamId: string, _signal?: AbortSignal) => new Promise<never>(() => {}));
    const controlView = render(<TeamCredentialsPanel api={{ listTeamCredentials: control } as unknown as ControlApi} team={profileA} />);
    await waitFor(() => expect(control).toHaveBeenCalledTimes(1));
    controlView.unmount();
    expect(control.mock.calls[0][1]?.aborted).toBe(true);

    const user = vi.fn((_signal?: AbortSignal) => new Promise<never>(() => {}));
    const session = { team: { id: profileA.id, name: profileA.name, description: "" }, membership: { role: "manager", grants: ["read", "write"] } } as unknown as UserSession;
    const userView = render(<TeamManagementPanel api={{ listTeamCredentials: user } as unknown as UserApi} session={session} onTeamUpdated={() => {}} />);
    await waitFor(() => expect(user).toHaveBeenCalledTimes(1));
    userView.unmount();
    expect(user.mock.calls[0][0]?.aborted).toBe(true);
  });
});

describe("Team overview credentials", () => {
  it("shows credentials as unavailable, not zero, when the load fails", async () => {
    const fetchMock = mockPortalFetch({ teams: [profileA], keys: [] });
    const initialFetch = fetchMock.getMockImplementation()!;
    fetchMock.mockImplementation((input, init) => new URL(String(input), location.origin).pathname.endsWith("/credentials")
      ? Promise.resolve(jsonResponse({ message: "credentials unavailable" }, 503))
      : initialFetch(input, init));
    renderOverview();
    const summary = within(screen.getByRole("generic", { name: "Summary" }));
    expect(await summary.findByText("Credentials unavailable")).toBeVisible();
    expect(summary.queryByText("0 managers")).not.toBeInTheDocument();
    expect(within(screen.getByRole("region", { name: "Recent credential changes" })).getByText("Credentials unavailable")).toBeVisible();
  });

  it("counts every credential page", async () => {
    const keys = Array.from({ length: 21 }, (_, index) => ({ ...keyA(), id: `00000000-0000-4000-8000-${String(index + 1).padStart(12, "0")}`, name: `Key ${index + 1}` }));
    mockPortalFetch({ teams: [profileA], keys });
    renderOverview();
    const summary = within(screen.getByRole("generic", { name: "Summary" }));
    expect(await summary.findByText("21")).toBeVisible();
  });
});


function FilterNavigationTrigger() {
  const { transition } = usePortalNavigation();
  return <button onClick={() => void transition(() => {})}>Leave inventory</button>;
}

describe("Team credential name filters", () => {
  it.each(["control", "user"] as const)("filters all pages and preserves drafts, guards and key disclosure in %s", async (surface) => {
    const user = userEvent.setup();
    const credential = { ...keyA(), name: "Production Billing Worker", role: "member" as const };
    const other = { ...credential, id: "other-credential", name: "Archive Worker" };
    let records = [other, credential];
    let switched = false;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), location.origin);
      if (init?.method === "PATCH") {
        const updated = { ...credential, ...JSON.parse(String(init.body)) };
        records = records.map((item) => item.id === credential.id ? updated : item);
        return jsonResponse({ data: updated });
      }
      if (init?.method === "POST") return jsonResponse({ data: { credential, api_key: "synthetic-test-key" } });
      const offset = Number(url.searchParams.get("offset"));
      return jsonResponse({ data: switched ? [] : records.slice(offset, offset + 1), pagination: { total: switched ? 0 : records.length, offset, limit: 1 } });
    });
    vi.stubGlobal("fetch", fetchMock);
    const api = surface === "control" ? new ControlApi("test-control-token") : new UserApi("test-user-token");
    const session = { team: profileA, membership: { role: "manager", grants: ["read", "write"] } } as unknown as UserSession;
    const panel = (teamID: string) => <PortalEnvironment><FilterNavigationTrigger />{surface === "control"
      ? <TeamCredentialsPanel api={api as ControlApi} team={{ ...profileA, id: teamID }} />
      : <TeamManagementPanel api={api as UserApi} session={{ ...session, team: { ...session.team, id: teamID } }} onTeamUpdated={() => {}} />}</PortalEnvironment>;
    const view = render(panel(profileA.id));
    const name = await screen.findByRole("textbox", { name: `Credential name ${credential.name}` });
    expect(fetchMock.mock.calls.some(([input]) => new URL(String(input), location.origin).searchParams.get("offset") === "1")).toBe(true);
    const filter = screen.getByRole("searchbox", { name: "Filter credential names" });
    expect(screen.queryByText(/credentials shown/)).not.toBeInTheDocument();
    await user.clear(name);
    await user.type(name, "Unfinished rename");
    await user.type(filter, "  PRODUCTION BILLING  ");
    expect(name).toBeVisible();
    expect(screen.queryByRole("textbox", { name: `Credential name ${other.name}` })).not.toBeInTheDocument();
    expect(screen.getByText("1 of 2 credentials shown")).toBeVisible();
    const requestsBeforeFiltering = fetchMock.mock.calls.length;
    for (const query of ["Unfinished rename", credential.id, credential.key_suffix!, credential.role]) {
      await user.clear(filter);
      await user.type(filter, query);
      expect(screen.getByText("No matching credentials")).toBeVisible();
      expect(screen.getByText("0 of 2 credentials shown")).toBeVisible();
    }
    expect(fetchMock).toHaveBeenCalledTimes(requestsBeforeFiltering);
    await user.click(screen.getByRole("button", { name: "Leave inventory" }));
    const guard = await screen.findByRole("alertdialog", { name: "Discard unsaved changes?" });
    await user.click(within(guard).getByRole("button", { name: "Cancel" }));
    await user.clear(filter);
    expect(screen.getByRole("textbox", { name: `Credential name ${credential.name}` })).toBe(name);
    expect(name).toHaveValue("Unfinished rename");
    await user.type(filter, "production billing");
    await user.click(screen.getByRole("button", { name: `Regenerate API key for credential ${credential.name}` }));
    const rotation = await screen.findByRole("alertdialog", { name: "Regenerate API key?" });
    await user.click(within(rotation).getByRole("button", { name: "Regenerate API key" }));
    expect(await screen.findByRole("textbox", { name: "Generated API key" })).toBeVisible();
    await waitFor(() => expect(screen.getByRole("button", { name: `Save credential ${credential.name}` })).toBeEnabled());
    expect(filter).toHaveValue("production billing");
    expect(name).toHaveValue("Unfinished rename");
    if (surface === "user") {
      await user.click(screen.getByRole("button", { name: "Refresh credentials" }));
      await waitFor(() => expect(screen.getByRole("button", { name: "Refresh credentials" })).toBeEnabled());
      expect(filter).toHaveValue("production billing");
      expect(name).toHaveValue("Unfinished rename");
    }
    await user.clear(filter);
    await user.type(filter, "no match");
    expect(screen.getByRole("textbox", { name: "Generated API key" })).toBeVisible();
    await user.clear(filter);
    await user.click(screen.getByRole("button", { name: `Save credential ${credential.name}` }));
    await waitFor(() => expect(fetchMock.mock.calls.some(([input, init]) => new URL(String(input), location.origin).pathname.endsWith(`/credentials/${credential.id}`) && init?.method === "PATCH" && String(init.body) === JSON.stringify({ name: "Unfinished rename" }))).toBe(true));
    const [savedURL] = fetchMock.mock.calls.find(([, init]) => init?.method === "PATCH")!;
    expect(new URL(String(savedURL), location.origin).pathname).toBe(surface === "control" ? `/control/api/teams/${profileA.id}/credentials/${credential.id}` : `/ui/api/team/credentials/${credential.id}`);
    switched = true;
    await user.type(filter, "worker");
    view.rerender(panel("another-team"));
    expect(screen.getByRole("searchbox", { name: "Filter credential names" })).toHaveValue("");
    expect(screen.queryByRole("textbox", { name: "Generated API key" })).not.toBeInTheDocument();
    expect(screen.queryByRole("textbox", { name: `Credential name ${credential.name}` })).not.toBeInTheDocument();
    expect(await screen.findByText("No credentials")).toBeVisible();
    expect(screen.queryByText("No matching credentials")).not.toBeInTheDocument();
  });

  it.each(["control", "user"] as const)("withholds unknown inventory counts and empty states in %s", async (surface) => {
    let reject!: (error: Error) => void;
    const listTeamCredentials = vi.fn(() => new Promise<never>((_, rejectLoad) => { reject = rejectLoad; }));
    const api = { listTeamCredentials };
    const session = { team: profileA, membership: { role: "manager" } } as unknown as UserSession;
    render(surface === "control"
      ? <TeamCredentialsPanel api={api as unknown as ControlApi} team={profileA} />
      : <TeamManagementPanel api={api as unknown as UserApi} session={session} onTeamUpdated={() => {}} />);
    await userEvent.type(screen.getByRole("searchbox", { name: "Filter credential names" }), "worker");
    expect(screen.getByText("Loading credentials")).toBeVisible();
    expect(screen.queryByText(/credentials shown/)).not.toBeInTheDocument();
    expect(screen.queryByText("No matching credentials")).not.toBeInTheDocument();
    expect(screen.queryByText("No credentials")).not.toBeVisible();
    await act(async () => reject(new Error("Inventory unavailable")));
    expect(screen.getByRole("alert")).toHaveTextContent("Inventory unavailable");
    expect(screen.queryByText(/credentials shown/)).not.toBeInTheDocument();
    expect(screen.queryByText("No matching credentials")).not.toBeInTheDocument();
    expect(screen.queryByText("No credentials")).not.toBeVisible();
  });
});
