import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, ControlApi, DirectoryConnector, DirectoryPreview, SSOProvider, Team } from "./api";
import { App } from "./App";
import { requestJson } from "./http";
import { buildOperationLogsPath, buildRememberAttemptDiagnosticPath, buildRememberAttemptDiagnosticsPath } from "./control-observability-api";
import { getEvidenceConflict, listEvidenceConflicts, resolveEvidenceConflict } from "./evidence-conflict-api";
import { SecurityPanel } from "./control/SecurityPanel";
import { DirectoryAutomationPanel } from "./control/DirectoryAutomationPanel";
import { SSOPanel } from "./control/SSOPanel";
import { RecallFeedbackPanel } from "./control/RecallFeedbackPanel";
import { ConfigPanel } from "./control/ConfigPanel";
import { TeamManagementPanel } from "./user/TeamManagementPanel";
import { jsonResponse, ssoSessions } from "./user/App.test-helpers";
import { UserApi, UserSession } from "./user/api";
import { InfoTooltip, PortalShell, SecretBox, writeClipboardText } from "./ui/components";



const team: Team = {
  id: "11111111-1111-4111-8111-111111111111",
  name: "Smoke Team",
  description: "",
  metadata: null,
  config: null,
  created_at: "2026-09-01T00:00:00Z",
  updated_at: "2026-09-01T00:00:00Z",
};

const provider: SSOProvider = {
  id: "22222222-2222-4222-8222-222222222222",
  name: "Smoke OIDC",
  kind: "generic_oidc",
  issuer_url: "https://issuer.example.test",
  tenant_id: "",
  identity_claim: "sub",
  client_id: "client",
  client_secret_env: "CLIENT_SECRET",
  scopes: ["openid"],
  group_claims: ["groups"],
  groups_endpoint: "",
  groups_scopes: [],
  protected_resource: { enabled: false, audiences: [], jwks_source: "discovery", jwks_uri: "", algorithms: ["RS256"], scope_claim: "scope", scope_mappings: [], team_claim: "" },
  enabled: true,
  created_at: "2026-09-01T00:00:00Z",
  updated_at: "2026-09-01T00:00:00Z",
};

beforeEach(() => {
  vi.restoreAllMocks();
  vi.stubGlobal("confirm", vi.fn(() => true));
});

describe("coverage contracts", () => {
  it("covers bounded request and path conversion branches", async () => {
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(new Response(JSON.stringify({ ok: true }), { status: 200 }))
      .mockResolvedValueOnce(new Response("not-json", { status: 200 }))
      .mockResolvedValueOnce(new Response(JSON.stringify({ message: "bad request" }), { status: 400, statusText: "Bad" }));
    vi.stubGlobal("fetch", fetchMock);

    await expect(requestJson("/ok", { token: "secret", method: "POST", body: { value: 1 } })).resolves.toEqual({ ok: true });
    await expect(requestJson("/invalid-json")).rejects.toMatchObject({ status: 200 });
    await expect(requestJson("/bad")).rejects.toMatchObject({ status: 400, message: "bad request" });
    expect(buildOperationLogsPath({ limit: 10, offset: 2, severity: "ERROR", sort: "severity", direction: "asc", event: "x", team_id: "team", reference_type: "kind", reference_id: "ref", from: "a", to: "b" })).toContain("limit=10");
    expect(buildRememberAttemptDiagnosticsPath({ team_id: "team", outcome: "failed", limit: 10, offset: 2 })).toContain("outcome=failed");
    expect(buildRememberAttemptDiagnosticPath("team/a", "attempt/b")).toContain("team%2Fa");
    const request = vi.fn().mockResolvedValue({});
    await listEvidenceConflicts(request, "team/a", { status: "open", limit: 10, cursor: "next" });
    await getEvidenceConflict(request, "team/a", "conflict/b", 25, "cursor");
    await resolveEvidenceConflict(request, "team/a", "conflict/b", { expected_version: 1, decision: "dismiss", reason: "done" });
    expect(request).toHaveBeenCalledTimes(3);
  });

  it("covers the ControlApi request surface and encoded filters", async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => new Response(JSON.stringify({ data: String(input).includes("/credentials?") ? [] : {}, pagination: { limit: 25, offset: 0, total: 0 } }), { status: 200 }));
    vi.stubGlobal("fetch", fetchMock);
    const api = new ControlApi("token", "/control/api");
    await api.session(); await api.listTeams(); await api.createTeam({ name: "x", description: "" }); await api.updateTeam("team/a", { name: "x", description: "" }); await api.deleteTeam("team/a");
    await api.listTeamCredentials("team/a"); await api.createTeamCredential("team/a", { name: "x", rate_limit: 1 }); await api.updateTeamCredential("team/a", "key/a", { name: "x" }); await api.rotateTeamCredential("team/a", "key/a", { name: "x", rate_limit: 1 }); await api.deleteTeamCredential("team/a", "key/a");
    await api.getSecuritySettings(); await api.listSecurityBans(true); await api.createSecurityBan({ ip: "127.0.0.1", reason: "smoke test" }); await api.deleteSecurityBan("127.0.0.1");
    await api.getMetrics({ window_minutes: 60, team_id: "team/a" }); await api.listEvidenceConflicts("team/a", { status: "open", limit: 5, cursor: "c" }); await api.getEvidenceConflict("team/a", "conflict/a", 5, "cursor"); await api.resolveEvidenceConflict("team/a", "conflict/a", { expected_version: 1, decision: "resolve", reason: "ok" }); await api.getSearchConvergence(); await api.getTelemetry({ window: "1h", scope: "team", team_id: "team/a", profile_id: "profile/a" });
    await api.listSSOProviders(); await api.createSSOProvider({ name: "x", kind: "generic_oidc", issuer_url: "https://issuer", tenant_id: "", identity_claim: "sub", client_id: "id", client_secret_env: "secret", scopes: [], group_claims: [], groups_endpoint: "", groups_scopes: [], protected_resource: provider.protected_resource, enabled: true }); await api.updateSSOProvider("provider/a", {} as never); await api.deleteSSOProvider("provider/a"); await api.listSSOGroupMappings("provider/a"); await api.createSSOGroupMapping("provider/a", {} as never); await api.deleteSSOGroupMapping("provider/a", "mapping/a");
    await api.getDirectoryConnector("provider/a"); await api.createDirectoryConnector("provider/a", { group_pattern: "", role_entitlements: {}, max_auto_teams: 1 }); await api.updateDirectoryConnector("connector/a", { group_pattern: "", role_entitlements: {}, max_auto_teams: 1 }); await api.rotateDirectoryCredentials("connector/a"); await api.previewDirectoryConnector("connector/a"); await api.setDirectoryConnectorStatus("connector/a", "observe", ""); await api.adoptDirectoryGroupTeam("connector/a", "group/a", "team/a"); await api.listControlAdminGroups("provider/a"); await api.createControlAdminGroup("provider/a", { group_id: "g", group_name: "G", enabled: true }); await api.deleteControlAdminGroup("provider/a", "group/a");
    await api.getGeneralConfig(); await api.updateGeneralConfig({ items: [] }); await api.getSSOConfig(); await api.updateSSOConfig({ items: [] }); await api.getOperationLogConfig(); await api.updateOperationLogConfig({ items: [] }); await api.getRecallFeedbackConfig(); await api.updateRecallFeedbackConfig({ items: [] }); await api.getTelemetryPricingConfig(); await api.updateTelemetryPricingConfig({ items: [] });
    await api.listOperationLogs({ limit: 5, offset: 1, severity: "ERROR", event: "x" }); await api.listRememberAttemptDiagnostics({ limit: 5, offset: 1, outcome: "failed" }); await api.getRememberAttemptDiagnostic("team/a", "attempt/a"); await api.listRecallFeedbackEvents({ limit: 5, offset: 1, team_id: "team/a", profile_id: "profile/a", quality: "low", include_pending: true, missing_context: false, irrelevant: true, from: "2026-09-01T00:00:00Z", to: "2026-09-02T00:00:00Z" }); await api.getRecallFeedbackEvent("recall/a"); expect(fetchMock.mock.calls.length).toBeGreaterThan(50);
  });

  it("covers UserApi authentication modes, recall normalization, and request builders", async () => {
    const { initial, switched } = ssoSessions({
      team, membership: { team_id: team.id, name: "Manager", grants: ["read", "write"], role: "manager" },
      memory_access: { private: { read: true, write: true }, team_shared: { read: true, write: true } },
      credential: null, teams: [], personal_credentials: [], public_base_url: "",
    });
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === "/ui/api/session" && init?.method === "GET") return jsonResponse({ data: initial });
      if (url === "/ui/api/sso/team" && init?.method === "POST") return jsonResponse({ data: switched });
      const data = url.includes("/recall?") ? { recall_id:"smoke", results: [], related_topics: [], topics_truncated:false, conflicts:[],degradations:[],search_states:{evidence:"current"} } : url.includes("/credentials?") ? [] : {};
      return new Response(JSON.stringify({ data, pagination: { limit: 25, offset: 0, total: 0 } }), { status: 200 });
    });
    vi.stubGlobal("fetch", fetchMock);
    const sso = new UserApi("", "sso");
    await sso.ssoProviders();
    expect(sso.ssoStartUrl("provider/a")).toContain("provider%2Fa");
    const previous = await sso.session();
    expect(sso.matchesBrowserSession(previous)).toBe(true);
    const current = await sso.switchSSOTeam(switched.team.id);
    expect(sso.matchesBrowserSession(previous)).toBe(false);
    expect(sso.matchesBrowserSession(current)).toBe(true);
    await sso.logoutSSO();

    const api = new UserApi("token");
    await api.createPortalSession(true); await api.logoutPortalSession(); await api.createSSOCredential({ name: "x", rate_limit: 1 }); await api.rotateSSOCredential("key/a"); await api.revokeSSOCredential("key/a", "idem"); await api.rotateCredential(); await api.updateTeam({ name: "x", description: "" }); await api.listTeamCredentials(); await api.createTeamCredential({ name: "x", rate_limit: 1 }); await api.updateTeamCredential("key/a", { name: "x" }); await api.rotateTeamCredential("key/a", { name: "x", rate_limit: 1 }); await api.deleteTeamCredential("key/a"); await api.recall("query", 5); const anonymous = new UserApi("", "api_key_session");
    await anonymous.createPortalSession(false);
    expect(fetchMock).toHaveBeenCalled();
  });

  it("rejects malformed recall payloads", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify({ data: { evidences: [] } }), { status: 200 })));
    await expect(new UserApi("token").recall("malformed")).rejects.toMatchObject({ status: 500 });
  });


  it("covers shared UI fallbacks and credential copying", async () => {

    const input = document.createElement("input");
    const execCommand = vi.fn(() => true);
    Object.defineProperty(document, "execCommand", { configurable: true, value: execCommand });
    const clipboard = navigator.clipboard;
    vi.spyOn(clipboard, "writeText").mockRejectedValueOnce(new Error("clipboard denied"));
    await expect(writeClipboardText("secret", input)).resolves.toBe(true);
    expect(execCommand).toHaveBeenCalledWith("copy");
    vi.spyOn(clipboard, "writeText").mockRejectedValueOnce(new Error("clipboard denied"));
    execCommand.mockImplementationOnce(() => { throw new Error("copy failed"); });
    await expect(writeClipboardText("secret", input)).resolves.toBe(false);
    vi.spyOn(clipboard, "writeText").mockRejectedValueOnce(new Error("clipboard denied"));
    await expect(writeClipboardText("secret", null)).resolves.toBe(false);

    const user = userEvent.setup();
    render(<>
      <SecretBox value=" secret " valueLabel="Secret" copyLabel="Copy secret" dismissLabel="Dismiss secret" onDismiss={vi.fn()} />
      <InfoTooltip label="Meaning">Details</InfoTooltip>
      <PortalShell theme="dark" title="Portal" icon={<span>icon</span>} topbarActions={<span>actions</span>} navLabel="Navigation" navItemsLabel="Sections" contextBar={<span>context</span>} workspacePicker={<span>resources</span>} detailLabel="Details" error="portal error" navItems={[{ id: "one", label: "One", icon: <span>one</span>, active: true, onClick: vi.fn() }, { id: "two", label: "Two", icon: <span>two</span>, active: false, disabled: true, onClick: vi.fn() }]}><span>content</span></PortalShell>
    </>);
    expect(screen.getByRole("alert")).toHaveTextContent("portal error");
    const meaning = screen.getByRole("button", { name: "Meaning" });
    await user.click(meaning);
    expect(await screen.findByRole("tooltip", { name: "Details" })).toBeInTheDocument();
    await user.keyboard("{Escape}");
    await waitFor(() => expect(screen.queryByRole("tooltip", { name: "Details" })).not.toBeInTheDocument());
    await user.unhover(meaning);
    await user.tab();
    await user.hover(meaning);
    expect(await screen.findByRole("tooltip", { name: "Details" })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Copy secret" }));
    expect(await screen.findByRole("button", { name: "Copy secret" })).toBeInTheDocument();
  });

  it("keeps workspace errors accessible while mobile navigation is open", async () => {
    const shell = (error = "") => <PortalShell theme="light" title="Knowledge" icon={null} topbarActions={null} navLabel="Navigation" navItemsLabel="Sections" navItems={[]} detailLabel="Details" error={error}>Workspace</PortalShell>;
    const user = userEvent.setup();
    const view = render(shell());
    await user.click(screen.getByRole("button", { name: "Open navigation" }));
    view.rerender(shell("Team switch unavailable"));
    const navigation = screen.getByRole("dialog", { name: "Navigation" });
    expect(within(navigation).getByRole("alert")).toHaveTextContent("Team switch unavailable");
    expect(screen.getAllByRole("alert")).toHaveLength(1);
    await user.keyboard("{Escape}");
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(screen.getByRole("alert")).toHaveTextContent("Team switch unavailable");
  });

  it("covers security loading, filtering, creation, refresh, and deletion", async () => {
    const api = {
      getSecuritySettings: vi.fn(async () => ({ enabled: true, failure_threshold: 3, failure_window_seconds: 60, ban_duration_seconds: 0, updated_at: "2026-09-01T00:00:00Z" })),
      listSecurityBans: vi.fn(async () => ({ data: [{ ip: "192.0.2.1", reason: "manual", source: "manual", failure_count: 2, banned_at: "2026-09-01T00:00:00Z", expires_at: null, last_failed_at: null, metadata: {}, revoked_at: null }], pagination: { limit: 25, offset: 0, total: 1 } })),
      createSecurityBan: vi.fn(async () => ({})),
      deleteSecurityBan: vi.fn(async () => ({ status: "ok" })),
    } as unknown as ControlApi;
    const user = userEvent.setup();
    render(<SecurityPanel api={api} />);
    expect(await screen.findByText("192.0.2.1")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Add ban" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("IP address is required");
    await user.type(screen.getByLabelText("IP address"), "198.51.100.4");
    await user.type(screen.getByLabelText("Reason"), "test");
    await user.click(screen.getByRole("button", { name: "Add ban" }));
    await waitFor(() => expect(api.createSecurityBan).toHaveBeenCalled());
    await user.click(screen.getByLabelText("Include expired"));
    await waitFor(() => expect(api.listSecurityBans).toHaveBeenLastCalledWith(true, 20, 0));
    await user.click(screen.getByRole("button", { name: "Clear IP ban and reset strikes for 192.0.2.1" }));
    await waitFor(() => expect(api.deleteSecurityBan).toHaveBeenCalledWith("192.0.2.1"));
  });

  it("covers directory connector creation, preview activation, credentials, and admin groups", async () => {
    const connector: DirectoryConnector = {
      id: "connector-1", provider_id: provider.id, status: "disabled", group_pattern: "^group$",
      role_entitlements: { Member: { role: "member", scopes: ["read"] } }, max_auto_teams: 10,
      credential_version: 1, scim_path: "/scim/connector-1", last_activation_at: null,
      created_at: "2026-09-01T00:00:00Z", updated_at: "2026-09-01T00:00:00Z",
    };
    const preview: DirectoryPreview = {
      version: "preview-1",
      candidates: [{ group_id: "group-1", external_id: "external-1", display_name: "Member group", team_id: team.id, team_name: team.name, entitlement: { role: "member", scopes: ["read"] }, binding_origin: "directory_created" }],
      issues: [{ kind: "warning", detail: "one issue", active: true }],
    };
    const createdCredential = { connector_id: connector.id, credential_version: 1, bearer_token: "bearer", oauth_client_id: "oauth-id", oauth_client_secret: "oauth-secret" };
    let current = { ...connector };
    const api = {
      getDirectoryConnector: vi.fn(async () => { throw new ApiError(404, "not found"); }),
      listControlAdminGroups: vi.fn(async () => []),
      createDirectoryConnector: vi.fn(async () => ({ connector: current, credential: createdCredential })),
      updateDirectoryConnector: vi.fn(async () => current),
      previewDirectoryConnector: vi.fn(async () => preview),
      setDirectoryConnectorStatus: vi.fn(async (_id: string, status: DirectoryConnector["status"]) => { current = { ...current, status }; return current; }),
      rotateDirectoryCredentials: vi.fn(async () => ({ ...createdCredential, credential_version: 2 })),
      createControlAdminGroup: vi.fn(async (_id: string, input: { group_id: string; group_name: string; enabled: boolean }) => ({ id: "admin-1", provider_id: provider.id, ...input, retired_at: null, created_at: "", updated_at: "" })),
      deleteControlAdminGroup: vi.fn(async () => ({ status: "ok" })),
      adoptDirectoryGroupTeam: vi.fn(async () => ({ status: "ok" })),
    } as unknown as ControlApi;
    const user = userEvent.setup();
    render(<DirectoryAutomationPanel api={api} provider={provider} teams={[team]} />);
    expect(await screen.findByRole("button", { name: "Create connector" })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Create connector" }));
    expect(await screen.findByText(/Connector created disabled/)).toBeInTheDocument();
    await user.click(screen.getAllByRole("button", { name: "Dismiss directory credentials" })[0]);
    await user.type(screen.getByLabelText("Entra group ID"), "admin-group");
    await user.type(screen.getByLabelText("Display name"), "Admins");
    await user.click(screen.getByRole("button", { name: "Add control admin group" }));
    expect(await screen.findByText("Control-admin group added.")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Start observe" }));
    await user.click(await screen.findByRole("button", { name: "Preview" }));
    expect(await screen.findByText("Member group")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Activate preview" }));
    await waitFor(() => expect(api.setDirectoryConnectorStatus).toHaveBeenCalledWith(connector.id, "active", "preview-1"));
    await user.click(screen.getByRole("button", { name: "Rotate credentials" }));
    expect(await screen.findByText(/Directory credentials rotated/)).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: /Adopt team/ }));
    await waitFor(() => expect(api.adoptDirectoryGroupTeam).toHaveBeenCalledWith(connector.id, "group-1", team.id));
    await user.click(screen.getByRole("button", { name: /Remove Admins from control access/ }));
    await waitFor(() => expect(api.deleteControlAdminGroup).toHaveBeenCalledWith(provider.id, "admin-1"));
  });

  it("covers directory validation, disabled actions, and operation errors", async () => {
    const connector: DirectoryConnector = {
      id: "connector-errors", provider_id: provider.id, status: "observe", group_pattern: "^group$",
      role_entitlements: { Member: { role: "member", scopes: ["read"] } }, max_auto_teams: 2,
      credential_version: 1, scim_path: "/scim/connector-errors", last_activation_at: null,
      created_at: "2026-09-01T00:00:00Z", updated_at: "2026-09-01T00:00:00Z",
    };
    const admin = { id: "admin-1", provider_id: provider.id, group_id: "admins", group_name: "Admins", enabled: false, retired_at: null, created_at: "", updated_at: "" };
    const api = {
      getDirectoryConnector: vi.fn(async () => connector), listControlAdminGroups: vi.fn(async () => [admin]),
      updateDirectoryConnector: vi.fn(async () => { throw new Error("policy failed"); }),
      previewDirectoryConnector: vi.fn(async () => { throw new Error("preview failed"); }),
      rotateDirectoryCredentials: vi.fn(async () => { throw new Error("rotation failed"); }),
      setDirectoryConnectorStatus: vi.fn(), deleteControlAdminGroup: vi.fn(),
    } as unknown as ControlApi;
    const user = userEvent.setup();
    render(<DirectoryAutomationPanel api={api} provider={provider} teams={[]} />);
    expect(await screen.findByText("Admins")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Preview" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("preview failed");
    vi.mocked(window.confirm).mockReturnValue(false);
    await user.click(screen.getByRole("button", { name: "Disable" }));
    await user.click(screen.getByRole("button", { name: "Rotate credentials" }));
    expect(api.setDirectoryConnectorStatus).not.toHaveBeenCalled();
    expect(api.rotateDirectoryCredentials).not.toHaveBeenCalled();
    await user.click(screen.getByRole("button", { name: "Add control admin group" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("group ID is required");
    await user.click(screen.getByRole("button", { name: "Add mapping" }));
    const captures = screen.getAllByLabelText("Role capture");
    await user.type(captures[1], " Member ");
    await user.click(screen.getByRole("button", { name: "Save directory policy" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Duplicate role capture");
    await user.clear(captures[1]);
    await user.type(captures[1], "Analyst");
    await user.clear(screen.getByLabelText("Maximum auto-created teams"));
    await user.type(screen.getByLabelText("Maximum auto-created teams"), "no");
    await user.click(screen.getByRole("button", { name: "Save directory policy" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("must be an integer");
    await user.clear(screen.getByLabelText("Maximum auto-created teams"));
    await user.type(screen.getByLabelText("Maximum auto-created teams"), "1");
    await user.click(screen.getByRole("button", { name: "Save directory policy" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("policy failed");
  });

  it("covers team management validation and member credential failures", async () => {
    const member = { id: "member-key", team_id: team.id, name: "Member key", key_suffix: "xyz", scopes: ["read", "write"], role: "member", rate_limit: 60, last_used_at: null, expires_at: null, created_at: "2026-09-01T00:00:00Z", memory_access: { private: { read: true, write: true }, team_shared: { read: true, write: true } } };
    const session: UserSession = { memory_access: { private: { read: true, write: true }, team_shared: { read: true, write: true } }, public_base_url: "", team: { id: team.id, name: team.name, description: "desc", created_at: team.created_at, updated_at: team.updated_at }, membership: { team_id: team.id, name: "Manager", grants: ["read", "write"], role: "manager" }, credential: { ...member, id: "manager-key", name: "Manager key", role: "manager" }, teams: [], personal_credentials: [] };
    const api = {
      listTeamCredentials: vi.fn(async () => ({ data: [member], pagination: { limit: 25, offset: 0, total: 1 } })),
      updateTeam: vi.fn(async () => { throw new Error("team update failed"); }),
      createTeamCredential: vi.fn(async () => { throw new Error("credential create failed"); }),
      updateTeamCredential: vi.fn(async () => { throw new Error("credential update failed"); }),
      rotateTeamCredential: vi.fn(async () => { throw new Error("credential rotate failed"); }),
      deleteTeamCredential: vi.fn(async () => { throw new Error("credential delete failed"); }),
    } as unknown as UserApi;
    const user = userEvent.setup();
    render(<TeamManagementPanel api={api} session={session} onTeamUpdated={vi.fn()} />);
    expect(await screen.findByDisplayValue("Member key")).toBeInTheDocument();
    vi.spyOn(window, "confirm").mockReturnValue(true);
    await user.click(screen.getByRole("button", {name:"Edit team"}));
    const teamName = screen.getByLabelText("Name", { selector: "#user-team-name" });
    await user.clear(teamName);
    await user.type(teamName, "ab");
    await user.click(screen.getByRole("button", { name: "Save team" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("at least 3");
    await user.clear(teamName);
    await user.type(teamName, "Updated");
    await user.click(screen.getByRole("button", { name: "Save team" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("team update failed");

    await user.keyboard("{Escape}");
    await user.click(screen.getByRole("button", {name:"New member credential"}));
    const createForm = screen.getByRole("button", { name: "Create member credential" }).closest("form") as HTMLElement;
    const createName = within(createForm).getByLabelText("Credential name");
    await user.clear(createName);
    await user.click(within(createForm).getByRole("button", { name: "Create member credential" }));
    expect(await within(createForm).findByRole("alert")).toHaveTextContent("Credential name is required");
    await user.type(createName, "new");
    await user.clear(within(createForm).getByLabelText("Rate limit"));
    await user.type(within(createForm).getByLabelText("Rate limit"), "0");
    await user.click(within(createForm).getByRole("button", { name: "Create member credential" }));
    expect(await within(createForm).findByRole("alert")).toHaveTextContent("Rate limit must be greater");
    await user.clear(within(createForm).getByLabelText("Rate limit"));
    await user.type(within(createForm).getByLabelText("Rate limit"), "10");
    await user.click(within(createForm).getByRole("button", { name: "Create member credential" }));
    expect(await within(createForm).findByRole("alert")).toHaveTextContent("credential create failed");

    await user.keyboard("{Escape}");
    const row = screen.getByDisplayValue("Member key").closest("tr") as HTMLElement;
    const rowName = within(row).getByLabelText("Credential name Member key");
    await user.clear(rowName);
    await user.type(rowName, "Renamed");
    await user.click(within(row).getByRole("button", { name: "Save credential Member key" }));
    expect(await screen.findByText("credential update failed")).toBeInTheDocument();
    await user.click(within(row).getByLabelText("Recall feedback"));
    expect(await screen.findByText("credential update failed")).toBeInTheDocument();
    vi.mocked(window.confirm).mockReturnValue(false);
    await user.click(within(row).getByRole("button", { name: /Regenerate API key/ }));
    await user.click(within(row).getByRole("button", { name: /Delete credential/ }));
    vi.mocked(window.confirm).mockReturnValue(true);
    await user.click(within(row).getByRole("button", { name: /Regenerate API key/ }));
    expect(await screen.findByText("credential rotate failed")).toBeInTheDocument();
    await user.click(within(row).getByRole("button", { name: /Delete credential/ }));
    expect(await screen.findByText("credential delete failed")).toBeInTheDocument();
  });



  it("covers control auth discovery, theme switching, and token validation", async () => {
    sessionStorage.clear();
    localStorage.clear();
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === "/control/auth/providers") {
        return new Response(JSON.stringify({ data: [{ id: provider.id, name: provider.name, kind: provider.kind }] }), { status: 200 });
      }
      return new Response(JSON.stringify({ message: "invalid control token" }), { status: 401, statusText: "Unauthorized" });
    });
    vi.stubGlobal("fetch", fetchMock);
    const user = userEvent.setup();
    render(<App />);
    expect(await screen.findByRole("button", { name: "Sign in with Smoke OIDC" })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Choose theme" }));
    await user.click(screen.getByRole("menuitem", { name: "Dark" }));
    expect(localStorage.getItem("denseMem.controlTheme")).toBe("dark");
    await user.click(screen.getByRole("button", { name: "Unlock" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Token is required");
    await user.type(screen.getByLabelText("Control token"), "bad");
    await user.click(screen.getByRole("button", { name: "Unlock" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("invalid control token");
  });

  it("covers SSO provider and group mapping CRUD controls", async () => {
    const mapping = { id: "mapping-1", provider_id: provider.id, team_id: team.id, team_name: team.name, group_id: "group-1", group_name: "Group", scopes: ["read"], role: "member", enabled: false, origin: "manual", retired_at: null, created_at: "", updated_at: "" };
    const api = {
      getSSOConfig: vi.fn(async () => ({ items: [], update_time: "" })),
      listSSOProviders: vi.fn(async () => [provider]), listSSOGroupMappings: vi.fn(async () => [mapping]),
      createSSOProvider: vi.fn(async (input) => ({ ...provider, ...input })), updateSSOProvider: vi.fn(async (_id, input) => ({ ...provider, ...input })), deleteSSOProvider: vi.fn(async () => ({ status: "ok" })),
      createSSOGroupMapping: vi.fn(async () => mapping), deleteSSOGroupMapping: vi.fn(async () => ({ status: "ok" })),
      getDirectoryConnector: vi.fn(async () => { throw new ApiError(404, "not found"); }), listControlAdminGroups: vi.fn(async () => []),
    } as unknown as ControlApi;
    const user = userEvent.setup();
    render(<SSOPanel api={api} teams={[team]} />);
    expect(await screen.findByText("Smoke OIDC")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "New" }));
    await user.type(screen.getByLabelText("Name"), "New provider");
    await user.selectOptions(screen.getByLabelText("Kind"), "pingone");
    await user.selectOptions(screen.getByLabelText("JWKS source"), "static");
    await user.click(screen.getByLabelText("Accept OAuth JWTs on MCP"));
    await user.click(screen.getByRole("button", { name: "Save provider" }));
    await waitFor(() => expect(api.createSSOProvider).toHaveBeenCalled());
    await user.click(screen.getByRole("button", { name: "Edit Smoke OIDC" }));
    await user.click(screen.getByRole("tab", { name: "Mappings" }));
    await user.selectOptions(screen.getByLabelText("Role"), "manager");
    await user.click(screen.getByLabelText("Recall feedback access"));
    await user.click(screen.getByRole("button", { name: "Add" }));
    await waitFor(() => expect(api.createSSOGroupMapping).toHaveBeenCalled());
    await user.click(screen.getByRole("button", { name: "Delete group mapping" }));
    await waitFor(() => expect(api.deleteSSOGroupMapping).toHaveBeenCalledWith(provider.id, mapping.id));
    await user.click(screen.getByRole("tab", { name: "Providers" }));
    await user.click(screen.getByRole("button", { name: "Refresh SSO providers" }));
    await user.click(screen.getByRole("button", { name: "Delete Smoke OIDC" }));
    await waitFor(() => expect(api.deleteSSOProvider).toHaveBeenCalledWith(provider.id));
  });

  it("covers SSO load and save failures with provider form defaults", async () => {
    const api = {
      getSSOConfig: vi.fn(async () => { throw new Error("SSO config unavailable"); }),
      listSSOProviders: vi.fn(async () => [provider]),
      listSSOGroupMappings: vi.fn(async () => { throw new Error("mapping load failed"); }),
      createSSOProvider: vi.fn(async () => { throw new Error("provider save failed"); }),
      updateSSOProvider: vi.fn(), deleteSSOProvider: vi.fn(),
      getDirectoryConnector: vi.fn(async () => { throw new ApiError(404, "not found"); }),
      listControlAdminGroups: vi.fn(async () => []),
    } as unknown as ControlApi;
    const user = userEvent.setup();
    render(<SSOPanel api={api} teams={[team]} />);
    expect(await screen.findByRole("alert")).toHaveTextContent("mapping load failed");
    await user.click(screen.getByRole("button", { name: "New" }));
    await user.selectOptions(screen.getByLabelText("Kind"), "azure_ad");
    expect(screen.getByLabelText("Stable identity claim")).toHaveValue("oid");
    expect(await screen.findByText(/Could not load the callback URL/)).toHaveTextContent("SSO config unavailable");
    await user.click(screen.getByLabelText("Enabled"));
    await user.click(screen.getByRole("button", { name: "Save provider" }));
    expect(await screen.findByText("provider save failed")).toBeInTheDocument();
    vi.mocked(window.confirm).mockReturnValue(false);
    await user.click(screen.getByRole("button", { name: "Delete Smoke OIDC" }));
    expect(api.deleteSSOProvider).not.toHaveBeenCalled();
  });










  it("covers runtime config load and save failures", async () => {
    const api = { getGeneralConfig: vi.fn(async () => ({ update_time: "2026-09-01T00:00:00Z", items: [{ key: "APP_TIMEZONE", value: "UTC", effective_value: "UTC", updated_at: "" }] })), updateGeneralConfig: vi.fn(async () => { throw new Error("config save failed"); }) } as unknown as ControlApi;
    const user = userEvent.setup();
    const view = render(<ConfigPanel api={api} tab="general" />);
    await user.selectOptions(await screen.findByLabelText("Timezone"), "America/New_York");
    await user.click(screen.getByRole("button", { name: "Review changes" }));
    await user.click(screen.getByRole("button", { name: "Save config" }));
    expect(await screen.findByText("config save failed")).toBeInTheDocument();
    const failingApi = { getGeneralConfig: vi.fn(async () => { throw new Error("config load failed"); }) } as unknown as ControlApi;
    view.unmount();
    render(<ConfigPanel api={failingApi} tab="general" />);
    expect(await screen.findByText("config load failed")).toBeInTheDocument();
  });

  it("covers recall feedback filters and detail resolution", async () => {
    const event = { recall_id: "rec-1", created_at: "2026-09-01T00:00:00Z", updated_at: "2026-09-01T00:00:00Z", feedback_at: "2026-09-01T00:01:00Z", team_id: team.id, profile_id: "profile-1", key_id: "key-1", auth_method: "api_key", tool_name: "recall_memory", query: "why", tool_args: {}, result_refs: [{ type: "evidence", id: "e1", rank: 1, tier: "evidence", status_at_recall: "active" }], result_count: 1, snapshot_state: "captured", used: true, answer_supported: true, quality: "medium", missing_context: false, irrelevant: true, feedback_comment: "comment", irrelevant_result_refs: [{ type: "evidence", id: "e1", rank: 1 }], resolved_results: [{ type: "evidence", id: "e1", rank: 1, resolution_status: "found", current_status: "retracted", current: { content: "current" }, ref: { type: "evidence", id: "e1", rank: 1, tier: "evidence", status_at_recall: "active" } }] };
    const pendingEvent = { ...event, recall_id: "rec-2", profile_id: "", key_id: "", auth_method: "", query: "", snapshot_state: "", result_refs: [], resolved_results: [], used: undefined, answer_supported: undefined, missing_context: undefined, irrelevant: undefined, quality: undefined, feedback_comment: "", irrelevant_result_refs: [] };
    const edgeEvent = { ...pendingEvent, recall_id: "rec-3", result_refs: [{ type: "evidence", id: "missing", rank: 1, status_at_recall: "active" }, { type: "topic", id: "topic", rank: 2, status_at_recall: "active" }, { type: "evidence", id: "empty", rank: 3, status_at_recall: "active" }], resolved_results: [
      { type: "evidence", id: "missing", rank: 1, resolution_status: "missing", ref: { type: "evidence", id: "missing", rank: 1, status_at_recall: "active" } },
      { type: "topic", id: "topic", rank: 2, resolution_status: "found", current: { content: "Topic description" }, ref: { type: "topic", id: "topic", rank: 2, status_at_recall: "active" } },
      { type: "evidence", id: "empty", rank: 3, resolution_status: "found", current: {}, ref: { type: "evidence", id: "empty", rank: 3, status_at_recall: "active" } },
    ] };
    const api = { listRecallFeedbackEvents: vi.fn(async () => ({ data: [event, pendingEvent, edgeEvent], pagination: { limit: 1, offset: 0, total: 3 } })), getRecallFeedbackEvent: vi.fn(async (id: string) => id === "rec-2" ? pendingEvent : id === "rec-3" ? edgeEvent : event) } as unknown as ControlApi;
    const user = userEvent.setup();
    const view = render(<RecallFeedbackPanel api={api} teams={[team]} />);
    expect(await screen.findByText("why")).toBeInTheDocument();
    await user.selectOptions(screen.getByLabelText("Quality"), "low");
    await user.selectOptions(screen.getByLabelText("Missing context"), "true");
    await user.click(screen.getByLabelText("Include pending"));
    await user.selectOptions(screen.getByLabelText("Irrelevant"), "false");
    await user.clear(screen.getByLabelText("From"));
    await user.type(screen.getByLabelText("From"), "2026-09-01T00:00");
    await user.clear(screen.getByLabelText("To"));
    await user.type(screen.getByLabelText("To"), "2026-09-02T00:00");
    await user.click(screen.getByRole("button", { name: /View recall feedback rec-1/ }));
    expect(await screen.findByText("comment")).toBeInTheDocument();
    expect(screen.getByText("current")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Close details panel" }));
    await user.click(screen.getByRole("button", { name: /View recall feedback rec-2/ }));
    expect(await screen.findByText("No result refs")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Close details panel" }));
    await user.click(screen.getByRole("button", { name: /View recall feedback rec-3/ }));
    expect(await screen.findByText("Evidence unavailable")).toBeInTheDocument();
    expect(screen.getByText("Topic description")).toBeInTheDocument();
    expect(screen.getByText("Resolved")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Close details panel" }));
    await user.selectOptions(screen.getByLabelText("Rows"), "50");
    await user.click(screen.getByRole("button", { name: "Next" }));
    await user.click(screen.getByRole("button", { name: "Previous" }));
    await waitFor(() => expect(api.listRecallFeedbackEvents).toHaveBeenCalled());

    view.unmount();
    const failingApi = { listRecallFeedbackEvents: vi.fn(async () => { throw new Error("feedback unavailable"); }), getRecallFeedbackEvent: vi.fn() } as unknown as ControlApi;
    render(<RecallFeedbackPanel api={failingApi} teams={[]} />);
    expect(await screen.findByRole("alert")).toHaveTextContent("feedback unavailable");
  });
});
