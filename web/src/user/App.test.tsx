import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { UserPortalApp } from "./App";
import { authorizationHeader, expectCurrentWorkspace, isRecallSequence, jsonResponse, recallPayloadForHits, ssoSessions } from "./App.test-helpers";
import { RecallEvidenceContext, UserCredential, UserSession } from "./api";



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

const memberCredential: UserCredential = {
  id: "33333333-3333-4333-8333-333333333333",
  team_id: baseSession.team.id,
  name: "Reader credential",
  key_suffix: "def456",
  scopes: ["read"],
  role: "member",
  rate_limit: 120,
  last_used_at: null,
  expires_at: null,
  created_at: "2026-05-01T12:00:00Z",
  memory_access: { private: { read: true, write: true }, team_shared: { read: true, write: false } },
};

const recallHits: RecallEvidenceContext[] = [
 { evidence_id:"evidence-1",rank:1,context:"Alice is working on project-x with Dense-Mem.",source:"notes",source_type:"manual",created_at:"2026-05-02T12:00:00Z",equivalent_evidence_ids:[],equivalents_truncated:false },
 { evidence_id:"evidence-2",rank:2,context:"Alice uses: Dense-Mem",source:"journal",created_at:"2026-05-02T12:00:00Z",equivalent_evidence_ids:[],equivalents_truncated:false },
 { evidence_id:"evidence-3",rank:3,context:"Project-x uses Dense-Mem.",source:"notes",source_type:"manual",created_at:"2026-05-02T12:00:00Z",equivalent_evidence_ids:[],equivalents_truncated:false },
];

beforeEach(() => {
  sessionStorage.clear();
  localStorage.clear();
  vi.restoreAllMocks();
  vi.mocked(navigator.clipboard.writeText).mockClear();
});

describe("UserPortalApp", () => {
  it("keeps sign-in and sign-out available without a Usage tab", async () => {
    const fetchMock = mockUserFetch(baseSession);
    render(<UserPortalApp />);

    await userEvent.click(await screen.findByRole("button", { name: /sign in/i }));
    expect(await screen.findByRole("alert")).toHaveTextContent("API key is required.");
    expect(fetchMock.mock.calls.some(([url, init]) => String(url) === "/ui/api/session" && init?.method === "POST")).toBe(false);

    await userEvent.click(screen.getByRole("button", { name: "Choose theme" }));
    await userEvent.click(screen.getByRole("menuitem", { name: "Dark" }));
    expect(localStorage.getItem("denseMem.userTheme")).toBe("dark");
    await userEvent.type(screen.getByLabelText("API key"), "dm_key");
    await userEvent.click(screen.getByRole("button", { name: /sign in/i }));

    await expectCurrentWorkspace("Research Team");
    expect(screen.queryByRole("link", { name: "Usage" })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: /sign out/i }));

    expect(await screen.findByRole("button", { name: /sign in/i })).toBeInTheDocument();
    expect(screen.queryByLabelText("Current workspace")).not.toBeInTheDocument();
    expect(fetchMock.mock.calls.some(([url, init]) => String(url) === "/ui/api/session/logout" && init?.method === "POST")).toBe(true);
  });

  it("logs in with an API key and does not call team credential list APIs", async () => {
    const fetchMock = mockUserFetch(baseSession);
    render(<UserPortalApp />);

    await userEvent.type(await screen.findByLabelText(/api key/i), "dm_key");
    await userEvent.click(screen.getByRole("button", { name: /sign in/i }));

    await expectCurrentWorkspace("Research Team");
    expect(screen.getByLabelText("Knowledge navigation")).toHaveClass("primary-rail");
    expect(screen.getByLabelText("Knowledge sections")).toHaveClass("rail-tabs");
    expect(screen.getByLabelText("Current workspace")).not.toHaveTextContent("Mine");
	 expect(screen.queryByRole("button", { name: "Communities" })).not.toBeInTheDocument();
    expect(fetchMock.mock.calls.some(([url]) => String(url).includes("/credentials"))).toBe(false);
  });

  it("disables self rotation for read-only keys", async () => {
    mockUserFetch(baseSession);
    sessionStorage.setItem("denseMem.userApiKey", "dm_read");

    render(<UserPortalApp />);
    await expectCurrentWorkspace("Research Team");
    expect(sessionStorage.getItem("denseMem.userApiKey")).toBeNull();
    await userEvent.click(screen.getByRole("link", { name: "My credentials" }));

    expect(await screen.findByRole("button", { name: /rotate key/i })).toBeDisabled();
  });

  it("hides usage telemetry for read-only keys", async () => {
    const fetchMock = mockUserFetch(baseSession);
    sessionStorage.setItem("denseMem.userApiKey", "dm_read");

    render(<UserPortalApp />);
    await expectCurrentWorkspace("Research Team");

    expect(screen.queryByRole("link", { name: "Usage" })).not.toBeInTheDocument();
    expect(fetchMock.mock.calls.some(([url]) => String(url).startsWith("/ui/api/telemetry"))).toBe(false);
  });

  it("filters exact Evidence and selects its details", async () => {
    mockUserFetch(baseSession, [], { recallHits });
    sessionStorage.setItem("denseMem.userApiKey", "dm_read");
    render(<UserPortalApp />);
    await expectCurrentWorkspace("Research Team");
    expect(screen.queryByRole("link",{name:"Graph"})).not.toBeInTheDocument();
    await userEvent.type(screen.getByLabelText("Keyword"),"project");
    await userEvent.click(screen.getByRole("button",{name:"Search"}));
    const list=await screen.findByRole("listbox",{name:"Recall result list"});
    expect(within(list).getAllByRole("option")).toHaveLength(3);
    await userEvent.selectOptions(screen.getByLabelText("Source"),"journal");
    const option=within(list).getByRole("option");
    expect(option).toHaveTextContent("Alice uses: Dense-Mem");
    await userEvent.click(option);
    const details = await screen.findByRole("dialog", { name: "Evidence details" });
    expect(details).toHaveTextContent("evidence-2");
    expect(details).toHaveTextContent("Alice uses: Dense-Mem");
    await userEvent.click(within(details).getByRole("button", { name: "Close details panel" }));
    await waitFor(() => expect(details).not.toBeInTheDocument());
  });

  it("resets stale source filters after a new recall search", async () => {
    mockUserFetch(baseSession, [], { recallHits: [recallHits, [recallHits[0]]] });
    sessionStorage.setItem("denseMem.userApiKey", "dm_read");

    render(<UserPortalApp />);
    await expectCurrentWorkspace("Research Team");
    await userEvent.type(screen.getByLabelText("Keyword"), "project");
    await userEvent.click(screen.getByRole("button", { name: "Search" }));

    await userEvent.selectOptions(await screen.findByLabelText("Source"), "notes");
    expect(screen.getByRole("listbox", { name: "Recall result list" })).toHaveTextContent("Alice is working on project-x with Dense-Mem.");
    expect(screen.getByRole("listbox", { name: "Recall result list" })).not.toHaveTextContent("Alice uses: Dense-Mem");

    await userEvent.clear(screen.getByLabelText("Keyword"));
    await userEvent.type(screen.getByLabelText("Keyword"), "alice");
    await userEvent.click(screen.getByRole("button", { name: "Search" }));

    expect(await screen.findByLabelText("Source")).toHaveValue("all");
    expect(screen.getByRole("listbox", { name: "Recall result list" })).toHaveTextContent("Alice is working on project-x with Dense-Mem.");
  });

  it("omits the retired Usage tab for write members", async () => {
    const writeSession: UserSession = {
      ...baseSession,
      membership: { ...baseSession.membership, grants: ["read", "write"] },
      credential: { ...baseSession.credential!, scopes: ["read", "write"] },
    };
    const fetchMock = mockUserFetch(writeSession);
    sessionStorage.setItem("denseMem.userApiKey", "dm_write");

    render(<UserPortalApp />);
    await expectCurrentWorkspace("Research Team");
    expect(screen.queryByRole("link", { name: "Usage" })).not.toBeInTheDocument();
    expect(fetchMock.mock.calls.some(([url]) => String(url).startsWith("/ui/api/telemetry"))).toBe(false);
  });

  it("rotates the current write-scoped key without storing the replacement", async () => {
    const writeSession: UserSession = {
      ...baseSession,
      membership: { ...baseSession.membership, grants: ["read", "write"] },
      credential: { ...baseSession.credential!, scopes: ["read", "write"] },
    };
    const fetchMock = mockUserFetch(writeSession);
    sessionStorage.setItem("denseMem.userApiKey", "dm_old");

    render(<UserPortalApp />);
    await expectCurrentWorkspace("Research Team");
    await userEvent.click(screen.getByRole("link", { name: "My credentials" }));
    await userEvent.click(await screen.findByRole("button", { name: /rotate key/i }));
    await userEvent.click(screen.getByRole("button", { name: "Rotate key" }));

    expect(await screen.findByDisplayValue("dm_new_plaintext")).toHaveAccessibleName("Generated API key");
    await userEvent.click(screen.getByRole("button", { name: /copy api key/i }));
    expect(navigator.clipboard.writeText).toHaveBeenCalledWith("dm_new_plaintext");
    expect(sessionStorage.getItem("denseMem.userApiKey")).toBeNull();
    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith("/ui/api/credential/rotate", expect.objectContaining({ method: "POST" }));
    });
  });

  it("lets a manager update the team and manage member credentials", async () => {
    const managerSession: UserSession = {
      ...baseSession,
      membership: {
        ...baseSession.membership,
        name: "Manager",
        grants: ["read", "write"],
        role: "manager",
      },
      credential: {
        ...baseSession.credential!,
        name: "Manager",
        scopes: ["read", "write"],
        role: "manager",
      },
    };
    const managerCredential: UserCredential = { ...managerSession.credential! };
    const fetchMock = mockUserFetch(managerSession, [managerCredential, memberCredential]);
    sessionStorage.setItem("denseMem.userApiKey", "dm_manager");

    render(<UserPortalApp />);
    await expectCurrentWorkspace("Research Team");
    await userEvent.click(screen.getByRole("link", { name: "Team" }));

    expect(await screen.findByLabelText("Credential name Manager")).toBeDisabled();
    expect(screen.getByRole("button", { name: /regenerate api key for credential Manager/i })).toBeDisabled();

    await userEvent.click(screen.getByRole("button", { name: "Edit team" }));
    const teamName = screen.getByLabelText("Name", { selector: "#user-team-name" });
    await userEvent.clear(teamName);
    await userEvent.type(teamName, "Renamed Team");
    await userEvent.click(screen.getByRole("button", { name: /save team/i }));
    await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Save team" }));
    await expectCurrentWorkspace("Renamed Team");
    await userEvent.click(screen.getByRole("button", { name: "New member credential" }));

    const newCredentialName = screen.getByLabelText("Credential name", { selector: "#managed-credential-name" });
    await userEvent.clear(newCredentialName);
    await userEvent.type(newCredentialName, "Writer");
    const createForm = screen.getByRole("button", { name: /create member credential/i }).closest("form");
    expect(createForm).not.toBeNull();
    expect(within(createForm as HTMLElement).queryByLabelText("Recall feedback")).not.toBeInTheDocument();
    const submit = screen.getByRole("button", { name: /create member credential/i });
    let release!: (response: Response) => void;
    const pending = new Promise<Response>((resolve) => { release = resolve; });
    fetchMock.mockImplementationOnce(() => pending);
    await userEvent.click(submit);
    await userEvent.keyboard("{Escape}");
    await userEvent.click(screen.getByRole("button", { name: "Close details panel" }));
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(submit).toBeDisabled();
    expect(newCredentialName).toBeDisabled();
    release(jsonResponse({ message: "Creation failed" }, 400));
    await screen.findByText("Creation failed");
    expect(newCredentialName).toHaveValue("Writer");
    await userEvent.click(submit);
    const generated = await screen.findByDisplayValue("dm_member_plaintext");
    await waitFor(() => expect(generated).toHaveFocus());
    await waitFor(() => expect(fetchMock).toHaveBeenCalledWith(
      expect.stringContaining("/ui/api/team/credentials"),
      expect.objectContaining({ method: "POST", body: expect.not.stringContaining("role") }),
    ));
    expect(fetchMock.mock.calls.map(([, init]) => String(init?.body ?? ""))).toContainEqual(expect.stringContaining(`"scopes":["read","write"]`));

    const memberName = await screen.findByLabelText("Credential name Reader credential");
    await userEvent.clear(memberName);
    await userEvent.type(memberName, "Reader Updated");
    await userEvent.click(screen.getByRole("button", { name: /save credential Reader credential/i }));
    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining(`/ui/api/team/credentials/${memberCredential.id}`),
        expect.objectContaining({
          method: "PATCH",
          body: expect.stringContaining(`"name":"Reader Updated"`),
        }),
      );
    });

    const memberRow = (await screen.findByDisplayValue("Reader Updated")).closest("tr");
    expect(memberRow).not.toBeNull();
    await userEvent.click(within(memberRow as HTMLElement).getByLabelText("Write"));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledWith(
      expect.stringContaining(`/ui/api/team/credentials/${memberCredential.id}`),
      expect.objectContaining({ method: "PATCH", body: expect.stringContaining(`"scopes":["read","write"]`) }),
    ));

    await userEvent.click(screen.getByRole("button", { name: /regenerate api key for credential Reader Updated/i }));
    await userEvent.click(screen.getByRole("button", { name: "Rotate key" }));
    expect(await screen.findByDisplayValue("dm_member_rotated")).toBeInTheDocument();
    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining(`/ui/api/team/credentials/${memberCredential.id}/rotate`),
        expect.objectContaining({ method: "POST" }),
      );
    });

    await userEvent.click(screen.getByRole("button", { name: /delete credential Reader Updated/i }));
    await userEvent.click(screen.getByRole("button", { name: "Delete key and erase its notes" }));
    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining(`/ui/api/team/credentials/${memberCredential.id}`),
        expect.objectContaining({ method: "DELETE" }),
      );
    });
  });


  it("omits the retired Usage tab for managers", async () => {
    const managerSession: UserSession = {
      ...baseSession,
      membership: {
        ...baseSession.membership,
        name: "Manager",
        grants: ["read", "write"],
        role: "manager",
      },
      credential: {
        ...baseSession.credential!,
        name: "Manager",
        scopes: ["read", "write"],
        role: "manager",
      },
    };
    const fetchMock = mockUserFetch(managerSession, [{ ...managerSession.credential! }]);
    sessionStorage.setItem("denseMem.userApiKey", "dm_manager");

    render(<UserPortalApp />);
    await expectCurrentWorkspace("Research Team");
    expect(screen.getByRole("link", { name: "Team" })).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: "Usage" })).not.toBeInTheDocument();
    expect(fetchMock.mock.calls.some(([url]) => String(url).startsWith("/ui/api/telemetry"))).toBe(false);
  });

  it("drops a late recall response after switching authenticated teams", async () => {
    const { initial, switched, secondTeam } = ssoSessions(baseSession);
    const fetcher = mockSSOUserFetch(initial, switched);
    const original = fetcher.getMockImplementation()!;
    let release: ((value: Response) => void) | undefined;
    fetcher.mockImplementation((input: RequestInfo | URL, init?: RequestInit) => String(input).startsWith("/ui/api/recall") ? new Promise<Response>((resolve) => { release = resolve; }) : original(input, init));
    render(<UserPortalApp />);
    await expectCurrentWorkspace(initial.team.name);
    await userEvent.type(screen.getByLabelText("Keyword"), "team-a private draft");
    await userEvent.click(screen.getByRole("button", { name: "Search" }));
    await waitFor(() => expect(release).toBeDefined());
    await userEvent.click(screen.getByRole("button", { name: "Choose team" }));
    await userEvent.click(screen.getByRole("button", { name: secondTeam.name }));
    await expectCurrentWorkspace(secondTeam.name);
    release!(jsonResponse({ data: recallPayloadForHits([{ evidence_id:"old",context:"Old team result",rank:1,equivalent_evidence_ids:[],equivalents_truncated:false }]) }));
    await waitFor(() => expect(screen.queryByText("Old team result")).not.toBeInTheDocument());
    expect(screen.getByLabelText("Keyword")).toHaveValue("");
    expect(window.location.href).not.toContain("private");
    expect(screen.getByRole("link", { name: "My credentials" })).toBeInTheDocument();
  });

  it("does not request manager data on a restricted deep link", async () => {
    const { initial, switched } = ssoSessions(baseSession);
    window.history.replaceState(null, "", "/ui/?section=topics");
    const fetchMock = mockSSOUserFetch(initial, switched);
    render(<UserPortalApp />);
    await screen.findByLabelText("Keyword");
    expect(screen.getByRole("alert")).toHaveTextContent("unavailable");
    expect(fetchMock.mock.calls.some(([url]) => String(url).includes("/ui/api/topics"))).toBe(false);
    window.history.replaceState(null, "", "/ui/");
  });

  it("rechecks a lost switch response before showing the new scope", async () => {
    const { initial, switched, secondTeam } = ssoSessions(baseSession);
    const fetchMock = mockSSOUserFetch(initial, switched);
    const original = fetchMock.getMockImplementation()!;
    fetchMock.mockImplementation(async (input, init) => {
      const response = await original(input, init);
      if (String(input) === "/ui/api/sso/team") throw new Error("Lost response");
      return response;
    });
    render(<UserPortalApp />);
    await expectCurrentWorkspace(initial.team.name);
    await userEvent.click(screen.getByRole("button", {name:"Choose team"}));
    await userEvent.click(screen.getByRole("button", {name:secondTeam.name}));
    await expectCurrentWorkspace(secondTeam.name);
    expect(fetchMock.mock.calls.filter(([url]) => String(url) === "/ui/api/session").length).toBeGreaterThan(1);
  });

  it.each(["success", "failure"] as const)("prevents overlapping SSO team switches and recovers after %s", async (outcome) => {
    const { initial, switched, secondTeam } = ssoSessions(baseSession);
    const fetchMock = mockSSOUserFetch(initial, switched);
    const original = fetchMock.getMockImplementation()!;
    let finishSwitch!: () => void;
    const pending = new Promise<void>((resolve) => { finishSwitch = resolve; });
    fetchMock.mockImplementation((input, init) => String(input) === "/ui/api/sso/team" && init?.method === "POST"
      ? pending.then(() => outcome === "success" ? original(input, init) : jsonResponse({ error: { message: "Team switch unavailable" } }, 503))
      : original(input, init));
    render(<UserPortalApp />);
    await expectCurrentWorkspace(initial.team.name);
    const picker = screen.getByRole("button", { name: "Choose team" });
    await userEvent.click(picker);
    await userEvent.click(screen.getByRole("button", { name: secondTeam.name }));
    try {
      await screen.findByText("Switching team");
      const currentTeam = within(screen.getByLabelText("Available teams")).getByRole("button", { name: new RegExp(initial.team.name) });
      await userEvent.click(currentTeam);
      expect(fetchMock.mock.calls.filter(([input, init]) => String(input) === "/ui/api/sso/team" && init?.method === "POST")).toHaveLength(1);
      expect(currentTeam).toBeDisabled();
      expect(screen.getByRole("button", { name: secondTeam.name })).toBeDisabled();
    } finally {
      finishSwitch();
    }
    await waitFor(() => expect(picker).toBeEnabled());
    await expectCurrentWorkspace(outcome === "success" ? secondTeam.name : initial.team.name);
    if (outcome === "success") {
      expect(screen.queryByRole("textbox", { name: "Find a team" })).not.toBeInTheDocument();
    } else {
      expect(await screen.findByRole("alert")).toBeInTheDocument();
      expect(screen.getByRole("button", { name: secondTeam.name })).toBeEnabled();
    }
  });

  it("derives SSO cookie auth from the credential-free session and switches teams", async () => {
    const { initial, switched, secondTeam } = ssoSessions(baseSession);
    const fetchMock = mockSSOUserFetch(initial, switched);

    render(<UserPortalApp />);

    await expectCurrentWorkspace("Research Team");
    expect(screen.getByRole("link", { name: "My credentials" })).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: "Team" })).not.toBeInTheDocument();
    const teamSelect = await screen.findByRole("button", { name: "Choose team" });
    expect(teamSelect).toHaveTextContent(initial.team.name);
    await userEvent.click(screen.getByRole("button", { name: "Connect" }));
    expect(screen.getByText("https://memory.example.test/mcp")).toBeInTheDocument();
    const initialConnection = screen.getByRole("dialog", { name: "Connect to Dense-Mem" });
    await userEvent.click(within(initialConnection).getByRole("button", { name: "Close" }));
    await waitFor(() => expect(initialConnection).not.toBeInTheDocument());

    await userEvent.click(teamSelect);
    await userEvent.click(screen.getByRole("button", { name: secondTeam.name }));

    await expectCurrentWorkspace("Analytics Team");
    await userEvent.click(screen.getByRole("button", { name: "Connect" }));
    expect(screen.getByText("https://memory.example.test/mcp")).toBeInTheDocument();
    const switchedConnection = screen.getByRole("dialog", { name: "Connect to Dense-Mem" });
    await userEvent.click(within(switchedConnection).getByRole("button", { name: "Close" }));
    await waitFor(() => expect(switchedConnection).not.toBeInTheDocument());
    expect(screen.getByRole("link", { name: "My credentials" })).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Team" })).toBeInTheDocument();
    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        "/ui/api/sso/team",
        expect.objectContaining({
          method: "POST",
          credentials: "include",
          body: JSON.stringify({ team_id: secondTeam.id }),
        }),
      );
    });
    expect(sessionStorage.getItem("denseMem.userApiKey")).toBeNull();
  });

  it("recovers a committed deletion after a lost response and browser reload", async () => {
    const { initial, switched } = ssoSessions(baseSession);
    const requests = mockSSOUserFetch({ ...initial, personal_credentials: [memberCredential] }, switched, { loseDelete: true });
    const first = render(<UserPortalApp />);
    await expectCurrentWorkspace("Research Team");
    await userEvent.click(screen.getByRole("link", { name: "My credentials" }));
    await userEvent.click(screen.getByRole("button", { name: "Permanently delete" }));
    await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Delete key and erase its notes" }));
    await screen.findByRole("alert");
    first.unmount();
    render(<UserPortalApp />);
    await expectCurrentWorkspace("Research Team");
    await userEvent.click(screen.getByRole("link", { name: "My credentials" }));
    expect(screen.queryByRole("button", { name: "Permanently delete" })).toBeNull();
    const retry = async () => {
      await userEvent.click(await screen.findByRole("button", { name: "Retry erasure" }));
      await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Retry erasure" }));
    };
    await retry();
    await screen.findByText(/Refresh before retrying/);
    await userEvent.click(screen.getByRole("button", { name: "Refresh cleanup" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Retry erasure" })).toBeEnabled());
    await retry();
    await screen.findByText(/Cleanup requested/);
    expect(requests.mock.calls.filter(([, init]) => init?.method === "DELETE")).toHaveLength(1);
    const keys = requests.mock.calls.filter(([url]) => String(url).endsWith("/op-1/retry"))
      .map(([, init]) => new Headers(init?.headers).get("Idempotency-Key"));
    expect(keys[0]).toBeTruthy();
    expect(keys).toEqual([keys[0], keys[0]]);
  });

  it("shows effective SSO and API-key capabilities independently of declared grants", async () => {
    const { initial, switched } = ssoSessions(baseSession);
    const session: UserSession = {
      ...initial,
      membership: { ...initial.membership, grants: ["read", "write"] },
      memory_access: { private: { read: true, write: true }, team_shared: { read: true, write: false } },
      personal_credentials: [{
        ...memberCredential,
        scopes: ["read", "write"],
        memory_access: { private: { read: true, write: true }, team_shared: { read: true, write: false } },
      }],
    };
    mockSSOUserFetch(session, switched);

    render(<UserPortalApp />);
    await expectCurrentWorkspace("Research Team");
    await userEvent.click(screen.getByRole("link", { name: "My credentials" }));

    expect(screen.getByText("Private: Read/write · Team-read-only")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Connect" }));
    expect(screen.getByText("Private memory").parentElement).toHaveTextContent("Read/write");
    expect(screen.getByText("Team memory").parentElement).toHaveTextContent("Team-read-only");
    expect(screen.getByText("Team memory").parentElement).not.toHaveTextContent("Team read/write");
    expect(screen.queryByLabelText("Memory binding")).not.toBeInTheDocument();
  });

  it("keeps the SSO portal open when logout fails", async () => {
    const { initial, switched } = ssoSessions(baseSession);
    mockSSOUserFetch(initial, switched, { logoutStatus: 500 });

    render(<UserPortalApp />);

    await expectCurrentWorkspace("Research Team");
    await userEvent.click(screen.getByRole("button", { name: /sign out/i }));

    expect(await screen.findByRole("alert")).toHaveTextContent("logout failed");
    expect(screen.getByLabelText("Current workspace")).toHaveTextContent("Research Team");
    expect(screen.queryByLabelText(/api key/i)).not.toBeInTheDocument();
  });

  it("discloses selected-key erasure and preserves cancellation, creation and rotation", async () => {
    const { initial, switched } = ssoSessions(baseSession);
    const membership = { ...initial.membership, grants: ["read", "write"] };
    const readWriteSession: UserSession = {
      ...initial,
      membership,
      teams: initial.teams.map((item, index) => index === 0 ? { ...item, membership } : item),
    };
    const fetchMock = mockSSOUserFetch(readWriteSession, switched);

    render(<UserPortalApp />);

    await expectCurrentWorkspace("Research Team");
    await userEvent.click(screen.getByRole("link", { name: "My credentials" }));
    await userEvent.click(await screen.findByRole("button", { name: "New API key" }));
    await userEvent.type(screen.getByLabelText("Credential name", { selector: "#sso-personal-credential-name" }), "First key");
    expect(screen.getByRole("button", { name: /create api key/i })).toBeDisabled();
    await userEvent.selectOptions(screen.getByLabelText(/May this key read your private/), "no");
    await userEvent.click(screen.getByRole("button", { name: /create api key/i }));

    const generated = await screen.findByDisplayValue("dm_sso_personal_plaintext");
    await waitFor(() => expect(generated).toHaveFocus());
    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        "/ui/api/sso/credentials",
        expect.objectContaining({
          method: "POST",
          credentials: "include",
          body: expect.stringContaining(`"scopes":["read"]`),
        }),
      );
    });

    await userEvent.click(screen.getByRole("button", { name: "Dismiss API key" }));
    await userEvent.click(screen.getByRole("button", { name: "New API key" }));
    const secondName = screen.getByLabelText("Credential name", { selector: "#sso-personal-credential-name" });
    await userEvent.type(secondName, "Second key");
    expect(screen.queryByLabelText("Memory binding")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /create api key/i })).toBeDisabled();
    await userEvent.selectOptions(screen.getByLabelText(/May this key read your private/), "no");
    await userEvent.click(screen.getByRole("button", { name: /create api key/i }));
    expect((await screen.findAllByText("Second key")).length).toBeGreaterThan(0);
    expect(screen.queryByLabelText("Credential name")).toBeNull();
    const secondCredential = screen.getByRole("button", { name: /Second key/ });
    await userEvent.click(secondCredential);

    await userEvent.click(screen.getByRole("button", { name: /rotate key/i }));
    await userEvent.click(screen.getByRole("button", { name: "Rotate key" }));
    expect(await screen.findByDisplayValue("dm_sso_personal_rotated")).toBeInTheDocument();
    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        "/ui/api/sso/credentials/88888888-8888-4888-8888-888888888888/rotate",
        expect.objectContaining({ method: "POST", credentials: "include" }),
      );
    });
    await userEvent.click(screen.getByRole("button", { name: "Permanently delete" }));
    const dialog = await screen.findByRole("alertdialog", { name: /^Permanently delete .+\?$/ });
    expect(dialog).toHaveTextContent("Permanently delete Second key?");
    expect(dialog).toHaveTextContent("Its own private notes will be permanently erased.");
    expect(dialog).not.toHaveTextContent("First key");
    await userEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
    expect(fetchMock.mock.calls.filter(([, init]) => init?.method === "DELETE")).toHaveLength(0);
    expect(screen.getByRole("button", { name: /Second key/ })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Permanently delete" }));
    await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Delete key and erase its notes" }));
    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        "/ui/api/sso/credentials/88888888-8888-4888-8888-888888888888",
        expect.objectContaining({ method: "DELETE", credentials: "include", body: JSON.stringify({ acknowledge_irreversible: true }),
          headers: expect.objectContaining({ "Idempotency-Key": expect.stringMatching(/^sso-credential-delete-/) }),
        }),
      );
    });
    expect(screen.queryByText("Second key")).not.toBeInTheDocument();
  });

  it("allows a team reader to rotate and retire their own personal key", async () => {
    const { initial, switched } = ssoSessions(baseSession);
    mockSSOUserFetch(initial, switched);

    render(<UserPortalApp />);

    await expectCurrentWorkspace("Research Team");
    await userEvent.click(screen.getByRole("link", { name: "My credentials" }));
    await userEvent.click(await screen.findByRole("button", { name: "New API key" }));
    expect(screen.getByRole("button", { name: /create api key/i })).toBeDisabled();
    await userEvent.selectOptions(screen.getByLabelText(/May this key read your private/), "no");
    await userEvent.click(screen.getByRole("button", { name: /create api key/i }));

    const generated = await screen.findByDisplayValue("dm_sso_personal_plaintext");
    await waitFor(() => expect(generated).toHaveFocus());
    expect(screen.getByRole("button", { name: /rotate key/i })).toBeEnabled();
    expect(screen.getByRole("button", { name: /permanently delete/i })).toBeEnabled();
    await userEvent.click(screen.getByRole("button", { name: "Allow reading my notes" }));
    const consent = await screen.findByRole("alertdialog");
    expect(consent).toHaveTextContent("including apps and browsers already connected");
    expect(consent).toHaveTextContent("Your key stays the same");
    await userEvent.click(within(consent).getByRole("button", { name: "Allow reading my notes" }));
    await userEvent.click(await screen.findByRole("button", { name: "Stop access" }));
    await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Stop access" }));
    expect(await screen.findByRole("button", { name: "Allow reading my notes" })).toBeEnabled();
  });
});

describe("UserPortalApp OAuth", () => {
  const grant = {
    id: "aaaaaaaa-0000-4000-8000-000000000001",
    client_id: "dmc_desktop",
    client_name: "Claude Desktop",
    resource: "https://memory.example.test/mcp/c/team-a",
    scopes: ["read"],
    auth_source: "sso",
    created_at: "2026-11-01T10:00:00Z",
    last_used_at: null,
    expires_at: "2026-12-01T10:00:00Z",
  };

  it("renders the consent page under the base path instead of portal sign-in", async () => {
    window.history.replaceState(null, "", "/base/ui/oauth/authorize?request=req-9");
    try {
      const fetchMock = vi.fn(async (input: RequestInfo | URL) => String(input) === "/base/oauth/requests/req-9"
        ? jsonResponse({ data: { request_id: "req-9", client: { client_id: "dmc_x", client_name: "Claude Desktop", registration_kind: "dcr", redirect_uri: "http://127.0.0.1:1/cb" }, resource: "https://memory.example.test/base/mcp", resource_kind: "default", connection_alias: null, requested_scopes: [], expires_at: "2026-11-29T16:00:00Z", csrf_token: "csrf", sso_providers: [] } })
        : jsonResponse({ message: "not found" }, 404));
      vi.stubGlobal("fetch", fetchMock);

      render(<UserPortalApp />);

      expect(await screen.findByRole("heading", { name: "Connect Claude Desktop" })).toBeInTheDocument();
      expect(screen.queryByLabelText("API key")).not.toBeInTheDocument();
      expect(fetchMock.mock.calls.map(([input]) => String(input))).toEqual(["/base/oauth/requests/req-9"]);
    } finally {
      window.history.replaceState(null, "", "/");
    }
  });

  it("shows Connected apps to SSO managers and lists their grants", async () => {
    const { switched } = ssoSessions(baseSession);
    const fetchMock = mockSSOUserFetch(switched, switched);
    const original = fetchMock.getMockImplementation()!;
    fetchMock.mockImplementation((input, init) => String(input) === "/ui/api/oauth/grants"
      ? Promise.resolve(jsonResponse({ data: { grants: [grant] } }))
      : original(input, init));

    render(<UserPortalApp />);

    await expectCurrentWorkspace("Analytics Team");
    expect(screen.getByRole("link", { name: "Team" })).toBeInTheDocument();
    expect(fetchMock.mock.calls.some(([input]) => String(input) === "/ui/api/oauth/grants")).toBe(false);
    await userEvent.click(screen.getByRole("link", { name: "Connected apps" }));

    expect(await screen.findByText("Claude Desktop")).toBeInTheDocument();
    expect(window.location.search).toContain("section=connected-apps");
  });

  it("shows Connected apps to read-only API key members", async () => {
    mockUserFetch(baseSession);
    sessionStorage.setItem("denseMem.userApiKey", "dm_read");

    render(<UserPortalApp />);

    await expectCurrentWorkspace("Research Team");
    expect(screen.getByRole("link", { name: "Connected apps" })).toBeInTheDocument();
  });
});
function mockUserFetch(session: UserSession, credentials: UserCredential[] = [], options: { recallHits?: RecallEvidenceContext[] | RecallEvidenceContext[][] } = {}) {
  let currentTeam = session.team;
  let currentCredentials = credentials;
  let recallCallCount = 0;
  let portalSessionCreated = false;
  const rotatedSession = {
    ...session,
    credential: session.credential ? { ...session.credential, key_suffix: "new123", last_used_at: null } : null,
  };
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    const method = init?.method ?? "GET";

    if (url === "/ui/api/sso/providers" && method === "GET") {
      return jsonResponse({ data: [] });
    }
    if (url === "/ui/api/session" && method === "GET") {
      const auth = authorizationHeader(init);
      if (!auth) {
        return portalSessionCreated
          ? jsonResponse({ data: { ...session, team: currentTeam } })
          : jsonResponse({ code: "AUTH_MISSING", message: "missing authorization header", details: null }, 401);
      }
      const selectedSession = auth.includes("dm_new_plaintext") ? rotatedSession : session;
      return jsonResponse({ data: { ...selectedSession, team: currentTeam } });
    }
    if (url === "/ui/api/session" && method === "POST") {
      portalSessionCreated = true;
      return jsonResponse({ data: { status: "signed_in" } });
    }
    if (url === "/ui/api/session/logout" && method === "POST") {
      portalSessionCreated = false;
      return jsonResponse({ data: { status: "signed_out" } });
    }
    if (url === "/ui/api/credential/rotate" && method === "POST") {
      return jsonResponse({
        data: {
          api_key: "dm_new_plaintext",
          credential: rotatedSession.credential,
        },
      });
    }
    if (url === "/ui/api/team" && method === "PATCH") {
      const body = JSON.parse(String(init?.body));
      currentTeam = { ...currentTeam, name: body.name ?? currentTeam.name, description: body.description ?? currentTeam.description, config: body.config ?? currentTeam.config };
      return jsonResponse({ data: currentTeam });
    }
    if (url.split("?")[0] === "/ui/api/team/credentials" && method === "GET") {
      return jsonResponse({ data: currentCredentials, pagination: { limit: 20, offset: 0, total: currentCredentials.length } });
    }
    if (url === "/ui/api/team/credentials" && method === "POST") {
      const body = JSON.parse(String(init?.body));
      const created: UserCredential = {
        ...memberCredential,
        id: "44444444-4444-4444-8444-444444444444",
        name: body.name,
        scopes: body.scopes,
        role: "member",
        key_suffix: "new456",
      };
      currentCredentials = [created, ...currentCredentials];
      return jsonResponse({ data: { api_key: "dm_member_plaintext", credential: created } }, 201);
    }
    if (url.includes("/ui/api/team/credentials/") && url.endsWith("/rotate") && method === "POST") {
      const rotated = { ...(currentCredentials.find((credential) => url.includes(credential.id)) ?? memberCredential), key_suffix: "rot789" };
      currentCredentials = currentCredentials.map((credential) => (credential.id === rotated.id ? rotated : credential));
      return jsonResponse({ data: { api_key: "dm_member_rotated", credential: rotated } });
    }
    if (url.includes("/ui/api/team/credentials/") && method === "PATCH") {
      const body = JSON.parse(String(init?.body));
      const current = currentCredentials.find((credential) => url.endsWith(`/credentials/${credential.id}`)) ?? memberCredential;
      const updated = { ...current, name: body.name ?? current.name, scopes: body.scopes ?? current.scopes };
      currentCredentials = currentCredentials.map((credential) => (credential.id === updated.id ? updated : credential));
      return jsonResponse({ data: updated });
    }
    if (url.includes("/ui/api/team/credentials/") && method === "DELETE") {
      currentCredentials = currentCredentials.filter((credential) => !url.endsWith(`/credentials/${credential.id}`));
      return jsonResponse({ data: { status: "deleted" } });
    }
    if (url.startsWith("/ui/api/recall")) {
      const configuredHits = options.recallHits ?? [];
      const hits = isRecallSequence(configuredHits)
        ? configuredHits[Math.min(recallCallCount, configuredHits.length - 1)] ?? []
        : configuredHits;
      recallCallCount += 1;
      return jsonResponse({ data: recallPayloadForHits(hits) });
    }
    return jsonResponse({ message: "not found" }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

function mockSSOUserFetch(initial: UserSession, switched: UserSession, options: { logoutStatus?: number; loseDelete?: boolean } = {}) {
  let current = initial;
  let removed = false;
  let retries = 0;
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    const method = init?.method ?? "GET";

    if (url === "/ui/api/sso/providers" && method === "GET") {
      return jsonResponse({ data: [] });
    }
    if (url === "/ui/api/session" && method === "GET") {
      return jsonResponse({ data: current });
    }
    if (url === "/ui/api/sso/team" && method === "POST") {
      current = switched;
      return jsonResponse({ data: current });
    }
    if (url.startsWith("/ui/api/private-memory/erasures?")) return jsonResponse({ data: removed ? [
      { credential_id: memberCredential.id, operation_id: "op-1", status: retries < 2 ? "failed" : "queued", can_retry: retries < 2 },
    ] : [] });
    if (url.endsWith("/op-1/retry") && method === "POST") {
      if (++retries === 1) throw new TypeError("connection closed");
      return jsonResponse({ data: {} });
    }
    if (url.endsWith("/private-memory") && method === "PATCH") {
      const key = current.personal_credentials.find((item) => item.id === url.split("/").at(-2))!;
      const body = JSON.parse(String(init?.body));
      const changed = { ...key, read_revision: body.read_revision + 1, read_owner_notes: body.read_owner_notes };
      current = { ...current, personal_credentials: current.personal_credentials.map((item) => item.id === key.id ? changed : item) };
      return jsonResponse({ data: changed });
    }
    if (url === "/ui/api/sso/credentials" && method === "POST") {
      const body = JSON.parse(String(init?.body));
      const createdID = current.personal_credentials.length === 0
        ? "77777777-7777-4777-8777-777777777777"
        : "88888888-8888-4888-8888-888888888888";
      const created: UserCredential = {
        ...memberCredential,
        team_id: current.team.id,
        id: createdID,
        read_revision: 1, read_owner_notes: body.read_owner_notes,
        name: body.name,
        key_suffix: "own123",
        scopes: body.scopes,
        role: "member",
        memory_access: { private: { read: true, write: true }, team_shared: { read: true, write: body.scopes.includes("write") } },
      };
      current = {
        ...current,
        personal_credentials: [...current.personal_credentials, created],
      };
      return jsonResponse({ data: { api_key: "dm_sso_personal_plaintext", credential: created } }, 201);
    }
    if (url.includes("/ui/api/sso/credentials/") && url.endsWith("/rotate") && method === "POST") {
      const credentialID = url.split("/").at(-2);
      const rotated = { ...(current.personal_credentials.find((credential) => credential.id === credentialID) ?? memberCredential), team_id: current.team.id, key_suffix: "rot321" };
      current = { ...current, personal_credentials: current.personal_credentials.map((credential) => credential.id === rotated.id ? rotated : credential) };
      return jsonResponse({ data: { api_key: "dm_sso_personal_rotated", credential: rotated } });
    }
    if (url.includes("/ui/api/sso/credentials/") && method === "DELETE") {
      const credentialID = url.split("/").at(-1);
      current = { ...current, personal_credentials: current.personal_credentials.filter((credential) => credential.id !== credentialID) };
      if (options.loseDelete) {
        removed = true;
        throw new TypeError("connection closed");
      }
      return jsonResponse({ data: { status: "revoked" } });
    }
    if (url === "/ui/api/sso/logout" && method === "POST") {
      if (options.logoutStatus) {
        return jsonResponse({ message: "logout failed" }, options.logoutStatus);
      }
      return jsonResponse({ data: { status: "signed_out" } });
    }
    if (url.startsWith("/ui/api/recall")) {
      return jsonResponse({ data: recallPayloadForHits([]) });
    }
    return jsonResponse({ message: "not found" }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}
