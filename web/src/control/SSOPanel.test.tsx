import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, ControlApi, ControlOAuthGrant, SSOGroupMapping, SSOProvider, SSOProviderInput, Team } from "../api";
import { jsonResponse } from "../App.test-helpers";
import { SSOPanel } from "./SSOPanel";
import { PortalEnvironment, usePortalNavigation } from "../ui/navigation";

const team: Team = {
  id: "11111111-1111-4111-8111-111111111111",
  name: "Default",
  description: "",
  metadata: null,
  config: null,
  created_at: "2026-05-01T12:00:00Z",
  updated_at: "2026-05-01T12:00:00Z",
};

const providerA = ssoProvider("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "Provider A");
const providerB = ssoProvider("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "Provider B");
const secondTeam = { ...team, id: "22222222-2222-4222-8222-222222222222", name: "Research" };

beforeEach(() => {
  vi.restoreAllMocks();
});

describe("SSOPanel", () => {
  it.each(["", "https://employees.example.test/ui/api/sso/callback"])("shows the Entra callback or the setting to fix (%s)", async (callback) => {
    const api = {
      getSSOConfig: vi.fn(async () => ({
        user_portal_callback_url: callback,
        items: [{ key: "PUBLIC_BASE_URL", effective_value: callback ? "https://employees.example.test" : "" }],
      })),
      listSSOProviders: vi.fn(async () => []),
    } as unknown as ControlApi;
    render(<PortalEnvironment><SSOPanel api={api} teams={[team]} /></PortalEnvironment>);
    if (!callback) {
      expect(await screen.findByText("Settings → SSO runtime")).toBeVisible();
      expect(screen.queryByRole("link", { name: "User Portal" })).not.toBeInTheDocument();
      return;
    }
    expect(await screen.findByLabelText("User Portal callback URL")).toHaveValue(callback);
    expect(screen.getByRole("link", { name: "User Portal" })).toHaveAttribute("href", "https://employees.example.test/ui");
    await userEvent.click(screen.getByRole("button", { name: "Copy callback URL" }));
    expect(navigator.clipboard.writeText).toHaveBeenCalledWith(callback);
  });

  it.each([false, true])("keeps a non-first team mapping clean after selection or save (save=%s)", async (save) => {
    const api = await renderMappingWorkspace();
    await userEvent.click(screen.getByRole("tab", { name: "Mappings" }));
    await userEvent.selectOptions(screen.getByLabelText("Team", { exact: true }), secondTeam.id);
    if (save) {
      await userEvent.type(screen.getByLabelText("Group ID"), "saved-group");
      await userEvent.click(screen.getByRole("button", { name: "Add" }));
      await waitFor(() => expect(screen.getByLabelText("Group ID")).toHaveValue(""));
      expect(api.createSSOGroupMapping).toHaveBeenCalledWith(providerA.id, expect.objectContaining({ team_id: secondTeam.id, group_id: "saved-group" }));
    }
    expect(screen.getByLabelText("Team", { exact: true })).toHaveValue(secondTeam.id);
    await userEvent.click(screen.getByRole("button", { name: "Leave mappings" }));
    expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
  });

  it.each([false, true])("guards a provider switch with unsaved mapping fields (discard=%s)", async (discard) => {
    await renderMappingWorkspace();
    await userEvent.click(screen.getByRole("tab", { name: "Mappings" }));
    await userEvent.type(screen.getByLabelText("Group ID"), "unsaved-group");
    await userEvent.click(screen.getByRole("tab", { name: "Providers" }));
    await userEvent.click(screen.getByRole("button", { name: "Edit Provider B" }));
    await userEvent.click(await screen.findByRole("button", { name: discard ? "Discard changes" : "Cancel" }));
    await waitFor(() => expect(screen.getByLabelText("Name", { exact: true })).toHaveValue(discard ? providerB.name : providerA.name));
    await userEvent.click(screen.getByRole("tab", { name: "Mappings" }));
    expect(screen.getByLabelText("Group ID")).toHaveValue(discard ? "" : "unsaved-group");
  });

  it("shows a mapping failure while the Mappings tab is open", async () => {
    const api = await renderMappingWorkspace();
    (api as unknown as { createSSOGroupMapping: unknown }).createSSOGroupMapping = vi.fn(async () => { throw new ApiError(500, "mapping store unavailable"); });
    await userEvent.click(screen.getByRole("tab", { name: "Mappings" }));
    await userEvent.type(screen.getByLabelText("Group ID"), "failing-group");
    await userEvent.click(screen.getByRole("button", { name: "Add" }));
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("mapping store unavailable");
    expect(alert).toBeVisible();
  });

  it("loads a ZITADEL provider and clears its lookup when returning to default or changing kind", async () => {
    const native: SSOProvider = { ...providerA, kind: "generic_oidc", entitlement_lookup: { mode: "zitadel_project_roles", project_id: "p", organization_id: "o", credential_alias: "CORPORATE" }, renewal_source: "zitadel_project_roles" };
    const api = await renderMappingWorkspace([native]);
    expect(screen.getByLabelText("ZITADEL project ID")).toHaveValue("p");
    expect(screen.getByLabelText("Effective membership source")).toHaveTextContent("Current ZITADEL project roles");
    await userEvent.selectOptions(screen.getByLabelText("Membership source"), "");
    await userEvent.click(screen.getByRole("button", { name: "Save provider" }));
    await waitFor(() => expect(api.updateSSOProvider).toHaveBeenCalledWith(native.id, expect.objectContaining({ entitlement_lookup: { mode: "", project_id: "", organization_id: "", credential_alias: "" } })));
    await userEvent.selectOptions(screen.getByLabelText("Membership source"), "zitadel_project_roles");
    await userEvent.selectOptions(screen.getByLabelText("Kind"), "pingone");
    expect(screen.queryByLabelText("ZITADEL project ID")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Save provider" }));
    await waitFor(() => expect(api.updateSSOProvider).toHaveBeenLastCalledWith(native.id, expect.objectContaining({ entitlement_lookup: null })));
    expect(screen.getByLabelText("Effective membership source")).toHaveTextContent("Interactive sign-in evidence");
  });

  it("only advertises background renewal for a subject-bound request with credentials and scopes", async () => {
    await renderMappingWorkspace([{ ...providerA, client_secret_env: "", groups_scopes: [] }]);
    const notice = screen.getByLabelText("Effective membership source");
    const set = (label: string, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } });
    const endpoint = (path: string) => set("Groups endpoint", `https://example.org/${path}`);
    endpoint("{subject}");
    set("Groups scopes", "groups");
    expect(notice).toHaveTextContent("Interactive sign-in evidence");
    set("Groups scopes", "");
    set("Client secret env", "GROUPS_SECRET");
    expect(notice).toHaveTextContent("Interactive sign-in evidence");
    set("Groups scopes", "groups");
    for (const path of ["{subject}/groups", "{{subject}}", "?user={subject}", "?id=1&user={{subject}}"]) {
      endpoint(path);
      expect(notice).toHaveTextContent("Background group verification configured");
    }
    for (const path of ["me", "prefix{subject}", "{subject}x", "#{subject}", "?{subject}=x", "?user=a{{subject}}",
      "SSOSUBJECT/#{subject}", "?user=%53SOSUBJECT#{subject}", "%7Bsubject%7D", "%xx/{subject}"]) {
      endpoint(path);
      expect(notice).toHaveTextContent("Interactive sign-in evidence");
    }
  });

  it("shows directory precedence for an Entra provider", async () => {
    await renderMappingWorkspace([{ ...providerA, kind: "azure_ad", renewal_source: "directory" }]);
    expect(screen.getByLabelText("Effective membership source")).toHaveTextContent("Current SCIM directory membership");
  });

  it("saves the ZITADEL membership source and enables renewal without a separate toggle", async () => {
    const api = await renderMappingWorkspace();
    await userEvent.selectOptions(screen.getByLabelText("Kind"), "generic_oidc");
    await userEvent.selectOptions(screen.getByLabelText("Membership source"), "zitadel_project_roles");
    await userEvent.type(screen.getByLabelText("ZITADEL project ID"), "project");
    await userEvent.type(screen.getByLabelText("ZITADEL organization ID"), "org");
    await userEvent.type(screen.getByLabelText("Service credential alias"), "CORPORATE");
    await userEvent.click(screen.getByRole("button", { name: "Save provider" }));
    await waitFor(() => expect(api.updateSSOProvider).toHaveBeenCalledWith(providerA.id, expect.objectContaining({ entitlement_lookup: { mode: "zitadel_project_roles", project_id: "project", organization_id: "org", credential_alias: "CORPORATE" } })));
  });

  it("keeps a typed trailing comma and saves the parsed scope list", async () => {
    const api = await renderMappingWorkspace();
    const updateSSOProvider = vi.fn(async (_providerId: string, input: object) => ({ ...providerA, ...input }));
    (api as unknown as { updateSSOProvider: unknown }).updateSSOProvider = updateSSOProvider;
    const scopes = screen.getByLabelText("Scopes");
    expect(scopes).toHaveValue("openid, profile, email");
    await userEvent.type(scopes, ",");
    expect(scopes).toHaveValue("openid, profile, email,");
    await userEvent.type(scopes, " groups");
    expect(scopes).toHaveValue("openid, profile, email, groups");
    await userEvent.click(screen.getByRole("button", { name: "Save provider" }));
    await waitFor(() => expect(updateSSOProvider).toHaveBeenCalledWith(providerA.id, expect.objectContaining({ scopes: ["openid", "profile", "email", "groups"] })));
  });

  it("still guards navigation when provider fields are dirty", async () => {
    await renderMappingWorkspace();
    await userEvent.type(screen.getByLabelText("Name", { exact: true }), " edited");
    await userEvent.click(screen.getByRole("button", { name: "Leave mappings" }));
    expect(await screen.findByRole("alertdialog")).toBeInTheDocument();
  });

  it("keeps the selected provider's unsaved draft when another provider is deleted", async () => {
    const api = await renderMappingWorkspace();
    const deleteSSOProvider = vi.fn(async () => ({ status: "deleted" }));
    (api as unknown as { deleteSSOProvider: unknown }).deleteSSOProvider = deleteSSOProvider;
    await userEvent.type(screen.getByLabelText("Name", { exact: true }), " edited");
    vi.mocked(api.listSSOProviders).mockResolvedValue([providerA]);

    await userEvent.click(screen.getByRole("button", { name: "Delete Provider B" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).not.toHaveTextContent("Discard unsaved changes?");
    await userEvent.click(within(dialog).getByRole("button", { name: "Delete" }));

    await waitFor(() => expect(screen.queryByText("Provider B")).not.toBeInTheDocument());
    expect(deleteSSOProvider).toHaveBeenCalledWith(providerB.id);
    expect(screen.getByLabelText("Name", { exact: true })).toHaveValue("Provider A edited");
  });

  it("asks before deleting the selected provider with an unsaved draft", async () => {
    const api = await renderMappingWorkspace();
    const deleteSSOProvider = vi.fn(async () => ({ status: "deleted" }));
    (api as unknown as { deleteSSOProvider: unknown }).deleteSSOProvider = deleteSSOProvider;
    await userEvent.type(screen.getByLabelText("Name", { exact: true }), " edited");

    await userEvent.click(screen.getByRole("button", { name: "Delete Provider A" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent("Discard unsaved changes?");
    await userEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));

    await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
    expect(deleteSSOProvider).not.toHaveBeenCalled();
    expect(screen.getByLabelText("Name", { exact: true })).toHaveValue("Provider A edited");
  });
	it("renders and saves the protected-resource contract", async () => {
		const oauthProvider: SSOProvider = {
			...providerA,
			protected_resource: {
				enabled: true,
				audiences: ["api://dense-mem"],
				jwks_source: "static",
				jwks_uri: "https://provider-a.example.com/jwks.json",
				algorithms: ["RS256", "ES256"],
				scope_claim: "scp",
				scope_mappings: [{ external_scope: "densemem.read", internal_scopes: ["read"] }],
				team_claim: "dense_mem_team_id",
			},
		};
		const api = {
			getSSOConfig: vi.fn(async () => ({ items: [], update_time: "" })),
    listSSOProviders: vi.fn(async () => [oauthProvider]),
			listSSOGroupMappings: vi.fn(async () => []),
			updateSSOProvider: vi.fn(async (_providerId, input) => ({ ...oauthProvider, ...input })),
			getDirectoryConnector: vi.fn(async () => { throw new ApiError(404, "not found"); }),
			listControlAdminGroups: vi.fn(async () => []),
		} as unknown as ControlApi;

		render(<SSOPanel api={api} teams={[team]} />);

		await waitFor(() => expect(screen.getByLabelText("Accept OAuth JWTs on MCP")).toBeChecked());
		expect(screen.getByLabelText("Allowed audiences")).toHaveValue("api://dense-mem");
		expect(screen.getByLabelText("JWKS source")).toHaveValue("static");
		expect(screen.getByLabelText("JWKS URL")).toHaveValue("https://provider-a.example.com/jwks.json");
		expect(screen.getByLabelText("Signature algorithms")).toHaveValue("RS256, ES256");
		expect(screen.getByLabelText("Scope claim")).toHaveValue("scp");
		expect(screen.getByLabelText("Team claim")).toHaveValue("dense_mem_team_id");
		expect(screen.getByLabelText("External scope")).toHaveValue("densemem.read");

		await userEvent.clear(screen.getByLabelText("Allowed audiences"));
		await userEvent.type(screen.getByLabelText("Allowed audiences"), "api://dense-mem-v2");
		await userEvent.click(screen.getByRole("button", { name: "Save provider" }));
		await waitFor(() => expect(api.updateSSOProvider).toHaveBeenCalledWith(providerA.id, expect.objectContaining({
			protected_resource: expect.objectContaining({
				enabled: true,
				audiences: ["api://dense-mem-v2"],
				scope_mappings: [{ external_scope: "densemem.read", internal_scopes: ["read"] }],
			}),
		})));
	});

	it("keeps OAuth scope mapping inputs mounted while editing and removing rows", async () => {
		const api = {
			getSSOConfig: vi.fn(async () => ({ items: [], update_time: "" })),
    listSSOProviders: vi.fn(async () => [providerA]),
			listSSOGroupMappings: vi.fn(async () => []),
			getDirectoryConnector: vi.fn(async () => { throw new ApiError(404, "not found"); }),
			listControlAdminGroups: vi.fn(async () => []),
		} as unknown as ControlApi;

		render(<SSOPanel api={api} teams={[team]} />);
		await screen.findByText("Provider A");

		await userEvent.click(screen.getByRole("button", { name: "Add mapping" }));
		await userEvent.click(screen.getByRole("button", { name: "Add mapping" }));
		const inputs = screen.getAllByLabelText("External scope");
		await userEvent.type(inputs[0], "memory.read");
		await userEvent.type(inputs[1], "memory.write");
		expect(inputs[0]).toHaveValue("memory.read");
		expect(inputs[1]).toHaveValue("memory.write");

		await userEvent.click(screen.getByRole("button", { name: "Remove OAuth scope mapping 1" }));
		expect(screen.getByLabelText("External scope")).toBe(inputs[1]);
		expect(inputs[1]).toHaveValue("memory.write");
	});

	it("ignores stale mapping responses after switching providers", async () => {
    const providerAMappings = deferred<SSOGroupMapping[]>();
    const api = {
      getSSOConfig: vi.fn(async () => ({ items: [], update_time: "" })),
      listSSOProviders: vi.fn(async () => [providerA, providerB]),
      listSSOGroupMappings: vi.fn((providerId: string) => {
        if (providerId === providerA.id) {
          return providerAMappings.promise;
        }
        return Promise.resolve([ssoMapping(providerB, "group-b")]);
      }),
      getDirectoryConnector: vi.fn(async () => {
        throw new ApiError(404, "not found");
      }),
      listControlAdminGroups: vi.fn(async () => []),
    } as unknown as ControlApi;

    render(<SSOPanel api={api} teams={[team]} />);

    await screen.findByText("Provider A");
    await waitFor(() => expect(api.listSSOGroupMappings).toHaveBeenCalledWith(providerA.id));
    await userEvent.click(screen.getByRole("button", { name: "Edit Provider B" }));

    await userEvent.click(screen.getByRole("tab", { name: "Mappings" }));
    expect(await screen.findByText("group-b")).toBeInTheDocument();
    await act(async () => {
      providerAMappings.resolve([ssoMapping(providerA, "group-a")]);
      await providerAMappings.promise;
    });

    expect(screen.getByText("group-b")).toBeInTheDocument();
    expect(screen.queryByText("group-a")).not.toBeInTheDocument();
  });
});

describe("SSOPanel OAuth connections", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("loads grants only when opened, filters by team, and revokes after confirmation", async () => {
    const keyGrant = oauthGrant("grant-key", "Claude Desktop", team, "team_key", "Laptop key");
    const ssoGrant = oauthGrant("grant-sso", "Claude Code", secondTeam, "sso", "Ada Lovelace");
    let keyRevoked = false;
    const teamGrants = () => (keyRevoked ? [] : [keyGrant]);
    const fetchMock = mockOAuthGrantFetch({
      "GET /control/api/oauth/grants?limit=50&offset=0": () => jsonResponse({ data: { grants: [...teamGrants(), ssoGrant], total: teamGrants().length + 1 } }),
      [`GET /control/api/oauth/grants?team_id=${team.id}&limit=50&offset=0`]: () => jsonResponse({ data: { grants: teamGrants(), total: teamGrants().length } }),
      [`DELETE /control/api/oauth/grants/${keyGrant.id}`]: () => {
        keyRevoked = true;
        return jsonResponse({ data: { id: keyGrant.id, revoked: true } });
      },
    });
    render(<PortalEnvironment><SSOPanel api={new ControlApi("control-token")} teams={[team, secondTeam]} /></PortalEnvironment>);
    await screen.findByRole("heading", { name: "SSO providers" });
    expect(grantCalls(fetchMock)).toHaveLength(0);

    await userEvent.click(screen.getByRole("tab", { name: "OAuth connections" }));

    const keyRow = (await screen.findByText("Claude Desktop")).closest("tr")!;
    expect(within(keyRow).getByText("Default")).toBeInTheDocument();
    expect(within(keyRow).getByText("Laptop key")).toBeInTheDocument();
    expect(within(keyRow).getByText("Team key")).toBeInTheDocument();
    expect(within(keyRow).getByText(keyGrant.resource)).toBeInTheDocument();
    expect(within(keyRow).getByText("Never")).toBeInTheDocument();
    expect(within(screen.getByText("Claude Code").closest("tr")!).getByText("SSO")).toBeInTheDocument();
    expect(screen.getByText("2 active")).toBeInTheDocument();

    await userEvent.selectOptions(screen.getByLabelText("Team"), team.id);
    await waitFor(() => expect(screen.queryByText("Claude Code")).not.toBeInTheDocument());
    expect(screen.getByText("1 active")).toBeInTheDocument();

    const revokeButton = screen.getByRole("button", { name: "Revoke Claude Desktop for Default" });
    await userEvent.click(revokeButton);
    await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Cancel" }));
    expect(fetchMock.mock.calls.some(([, init]) => init?.method === "DELETE")).toBe(false);

    await userEvent.click(revokeButton);
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent("This action is audited.");
    await userEvent.click(within(dialog).getByRole("button", { name: "Revoke" }));

    expect(await screen.findByText("Revoked Claude Desktop for Default.")).toBeInTheDocument();
    expect(await screen.findByText("No active OAuth connections")).toBeInTheDocument();
    expect(screen.getByText("0 active")).toBeInTheDocument();
    const deleteCall = fetchMock.mock.calls.find(([, init]) => init?.method === "DELETE")!;
    expect((deleteCall[1]?.headers as Record<string, string>).Authorization).toBe("Bearer control-token");
  });

  it("pages through grants and reports revoke and load failures", async () => {
    const firstPage = Array.from({ length: 50 }, (_, index) => oauthGrant(`grant-${index}`, `Client ${index}`, team, "team_key", "Shared key"));
    let secondPage = [oauthGrant("grant-50", "Client 50", team, "sso", "Ada"), oauthGrant("grant-51", "Client 51", team, "sso", "Ada")];
    let failNextLoad = false;
    mockOAuthGrantFetch({
      "GET /control/api/oauth/grants?limit=50&offset=0": () => failNextLoad
        ? jsonResponse({ message: "Grant listing failed" }, 503)
        : jsonResponse({ data: { grants: firstPage, total: 50 + secondPage.length } }),
      "GET /control/api/oauth/grants?limit=50&offset=50": () => jsonResponse({ data: { grants: secondPage, total: 50 + secondPage.length } }),
      "DELETE /control/api/oauth/grants/grant-50": () => {
        // Another operator already revoked it.
        secondPage = secondPage.filter((grant) => grant.id !== "grant-50");
        return jsonResponse({ error: { code: "NOT_FOUND", message: "not found" } }, 404);
      },
      "DELETE /control/api/oauth/grants/grant-51": () => jsonResponse({ message: "Revocation failed" }, 500),
    });
    render(<PortalEnvironment><SSOPanel api={new ControlApi("control-token")} teams={[team]} /></PortalEnvironment>);
    await userEvent.click(await screen.findByRole("tab", { name: "OAuth connections" }));

    expect(await screen.findByText("1–50 of 52")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Previous" })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: "Next" }));
    expect(await screen.findByText("51–52 of 52")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Next" })).toBeDisabled();

    await userEvent.click(screen.getByRole("button", { name: "Revoke Client 50 for Default" }));
    await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Revoke" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("This connection was already revoked or has expired.");
    expect(await screen.findByText("51–51 of 51")).toBeInTheDocument();
    expect(screen.queryByText("Client 50")).not.toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "Revoke Client 51 for Default" }));
    await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Revoke" }));
    await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent("Revocation failed"));
    expect(screen.getByText("Client 51")).toBeInTheDocument();

    failNextLoad = true;
    await userEvent.click(screen.getByRole("button", { name: "Previous" }));
    await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent("Grant listing failed"));
  });

  it("returns to the last remaining page when the final row of a later page is revoked", async () => {
    let grants = Array.from({ length: 51 }, (_, index) => oauthGrant(`grant-${index}`, `Client ${index}`, team, "team_key", "Shared key"));
    mockOAuthGrantFetch(statefulGrantRoutes(() => grants, (id) => {
      grants = grants.filter((grant) => grant.id !== id);
    }));
    render(<PortalEnvironment><SSOPanel api={new ControlApi("control-token")} teams={[team]} /></PortalEnvironment>);
    await userEvent.click(await screen.findByRole("tab", { name: "OAuth connections" }));
    expect(await screen.findByText("1–50 of 51")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Next" }));
    expect(await screen.findByText("51–51 of 51")).toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "Revoke Client 50 for Default" }));
    await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Revoke" }));

    expect(await screen.findByText("Client 0")).toBeInTheDocument();
    expect(screen.getByText("50 active")).toBeInTheDocument();
    expect(screen.queryByText("No active OAuth connections")).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Next" })).not.toBeInTheDocument();
    expect(screen.getByRole("status")).toHaveTextContent("Revoked Client 50 for Default.");
  });

  it("keeps the selected team's list and total when a revocation finishes after the filter changes", async () => {
    let grants = [
      oauthGrant("grant-key", "Claude Desktop", team, "team_key", "Laptop key"),
      oauthGrant("grant-sso", "Claude Code", secondTeam, "sso", "Ada Lovelace"),
    ];
    const deletion = deferred<Response>();
    mockOAuthGrantFetch(statefulGrantRoutes(() => grants, (id) => {
      grants = grants.filter((grant) => grant.id !== id);
    }, deletion.promise));
    render(<PortalEnvironment><SSOPanel api={new ControlApi("control-token")} teams={[team, secondTeam]} /></PortalEnvironment>);
    await userEvent.click(await screen.findByRole("tab", { name: "OAuth connections" }));
    expect(await screen.findByText("2 active")).toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "Revoke Claude Desktop for Default" }));
    await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Revoke" }));
    await userEvent.selectOptions(screen.getByLabelText("Team"), secondTeam.id);
    expect(await screen.findByText("1 active")).toBeInTheDocument();

    await act(async () => {
      deletion.resolve(jsonResponse({ data: { id: "grant-key", revoked: true } }));
      await deletion.promise;
    });

    expect(await screen.findByText("Revoked Claude Desktop for Default.")).toBeInTheDocument();
    await waitFor(() => expect(screen.getByRole("button", { name: "Refresh OAuth connections" })).toBeEnabled());
    expect(screen.getByText("1 active")).toBeInTheDocument();
    expect(screen.getByText("Claude Code")).toBeInTheDocument();
  });

  it("keeps the next page's range when a revocation finishes after a page change", async () => {
    let grants = Array.from({ length: 52 }, (_, index) => oauthGrant(`grant-${index}`, `Client ${index}`, team, "team_key", "Shared key"));
    const deletion = deferred<Response>();
    mockOAuthGrantFetch(statefulGrantRoutes(() => grants, (id) => {
      grants = grants.filter((grant) => grant.id !== id);
    }, deletion.promise));
    render(<PortalEnvironment><SSOPanel api={new ControlApi("control-token")} teams={[team]} /></PortalEnvironment>);
    await userEvent.click(await screen.findByRole("tab", { name: "OAuth connections" }));
    expect(await screen.findByText("1–50 of 52")).toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "Revoke Client 0 for Default" }));
    await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Revoke" }));
    await userEvent.click(screen.getByRole("button", { name: "Next" }));
    expect(await screen.findByText("51–52 of 52")).toBeInTheDocument();

    await act(async () => {
      deletion.resolve(jsonResponse({ data: { id: "grant-0", revoked: true } }));
      await deletion.promise;
    });

    expect(await screen.findByText("51–51 of 51")).toBeInTheDocument();
    expect(screen.getByText("Client 51")).toBeInTheDocument();
    expect(screen.queryByText("Client 50")).not.toBeInTheDocument();
  });

  it("keeps the revocation notice when the follow-up reload fails", async () => {
    let grants = [
      oauthGrant("grant-key", "Claude Desktop", team, "team_key", "Laptop key"),
      ...Array.from({ length: 51 }, (_, index) => oauthGrant(`grant-${index}`, `Client ${index}`, team, "team_key", `Key ${index}`)),
    ];
    let failLoads = false;
    const routes = statefulGrantRoutes(() => grants, (id) => {
      grants = grants.filter((grant) => grant.id !== id);
      failLoads = true;
    });
    const listFirstPage = routes["GET /control/api/oauth/grants?limit=50&offset=0"];
    routes["GET /control/api/oauth/grants?limit=50&offset=0"] = () => failLoads
      ? jsonResponse({ message: "Grant listing failed" }, 503)
      : listFirstPage();
    mockOAuthGrantFetch(routes);
    render(<PortalEnvironment><SSOPanel api={new ControlApi("control-token")} teams={[team]} /></PortalEnvironment>);
    await userEvent.click(await screen.findByRole("tab", { name: "OAuth connections" }));
    expect(await screen.findByText("1–50 of 52")).toBeVisible();
    await userEvent.click(await screen.findByRole("button", { name: "Revoke Claude Desktop for Default" }));
    await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Revoke" }));

    expect(await screen.findByRole("alert")).toHaveTextContent("Grant listing failed");
    expect(screen.getByRole("status")).toHaveTextContent("Revoked Claude Desktop for Default.");
    expect(screen.queryByRole("button", { name: "Revoke Claude Desktop for Default" })).not.toBeInTheDocument();
    expect(screen.queryByText("52 active")).not.toBeInTheDocument();
    expect(screen.queryByText("1–50 of 52")).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Next" })).not.toBeInTheDocument();
    failLoads = false;
    await userEvent.click(screen.getByRole("button", { name: "Refresh OAuth connections" }));
    expect(await screen.findByText("Client 0")).toBeVisible();
    expect(screen.getByText("51 active")).toBeVisible();
    expect(screen.getByText("1–50 of 51")).toBeVisible();
  });
});

// statefulGrantRoutes serves the control grant list from current server state.
// A pending deletion holds the DELETE response and applies it on resolution.
function statefulGrantRoutes(
  current: () => ControlOAuthGrant[],
  remove: (id: string) => void,
  pendingDeletion?: Promise<Response>,
): Record<string, () => Response | Promise<Response>> {
  const routes: Record<string, () => Response | Promise<Response>> = {};
  const list = (teamID: string | undefined, offset: number) => () => {
    const matching = current().filter((grant) => teamID === undefined || grant.team_id === teamID);
    return jsonResponse({ data: { grants: matching.slice(offset, offset + 50), total: matching.length } });
  };
  for (const offset of [0, 50]) {
    routes[`GET /control/api/oauth/grants?limit=50&offset=${offset}`] = list(undefined, offset);
    routes[`GET /control/api/oauth/grants?team_id=${team.id}&limit=50&offset=${offset}`] = list(team.id, offset);
    routes[`GET /control/api/oauth/grants?team_id=${secondTeam.id}&limit=50&offset=${offset}`] = list(secondTeam.id, offset);
  }
  for (const grant of current()) {
    routes[`DELETE /control/api/oauth/grants/${grant.id}`] = async () => {
      const response = pendingDeletion ? await pendingDeletion : jsonResponse({ data: { id: grant.id, revoked: true } });
      remove(grant.id);
      return response;
    };
  }
  return routes;
}

function mockOAuthGrantFetch(routes: Record<string, () => Response | Promise<Response>>) {
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    const method = init?.method ?? "GET";
    if (url === "/control/api/sso/providers" && method === "GET") return jsonResponse({ data: [] });
    const handler = routes[`${method} ${url}`];
    return handler ? handler() : jsonResponse({ message: "not found" }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

function grantCalls(fetchMock: ReturnType<typeof mockOAuthGrantFetch>) {
  return fetchMock.mock.calls.filter(([input]) => String(input).startsWith("/control/api/oauth/grants"));
}

function oauthGrant(id: string, clientName: string, grantTeam: Team, authSource: ControlOAuthGrant["auth_source"], subject: string): ControlOAuthGrant {
  return {
    id,
    team_id: grantTeam.id,
    team_name: grantTeam.name,
    client_id: `dmc_${id}`,
    client_name: clientName,
    auth_source: authSource,
    subject_display_name: subject,
    resource: `https://memory.example.test/mcp/c/${id}`,
    scopes: ["read", "write"],
    created_at: "2026-11-01T10:00:00Z",
    last_used_at: authSource === "sso" ? "2026-11-28T10:00:00Z" : null,
    expires_at: "2026-12-01T10:00:00Z",
  };
}

async function renderMappingWorkspace(providerList: SSOProvider[] = [providerA, providerB]) {
  let listed = [...providerList];
  const api = {
    getSSOConfig: vi.fn(async () => ({ items: [], update_time: "" })),
    listSSOProviders: vi.fn(async () => listed),
    updateSSOProvider: vi.fn(async (id: string, input: SSOProviderInput) => {
      const saved = { ...listed.find(provider => provider.id === id)!, ...input };
      listed = listed.map(provider => provider.id === id ? saved : provider);
      return saved;
    }),
    listSSOGroupMappings: vi.fn(async () => []),
    createSSOGroupMapping: vi.fn(async () => ({ ...ssoMapping(providerA, "saved-group"), team_id: secondTeam.id })),
    getDirectoryConnector: vi.fn(async () => { throw new ApiError(404, "not found"); }),
    listControlAdminGroups: vi.fn(async () => []),
  } as unknown as ControlApi;
  function Workspace() {
    const { navigate, parameters } = usePortalNavigation();
    return <><button onClick={() => void navigate({ section: parameters.get("section") === "logs" ? "config" : "logs" })}>Leave mappings</button><SSOPanel api={api} teams={[team, secondTeam]} /></>;
  }
  render(<PortalEnvironment><Workspace /></PortalEnvironment>);
  await waitFor(() => expect(screen.getByLabelText("Name", { exact: true })).toHaveValue(providerList[0].name));
  return api;
}

function ssoProvider(id: string, name: string): SSOProvider {
  return {
    id,
    name,
    kind: "generic_oidc",
    issuer_url: `https://${name.toLowerCase().split(" ").join("-")}.example.com`,
    tenant_id: "",
    identity_claim: "sub",
    client_id: `${id}-client`,
    client_secret_env: "",
    scopes: ["openid", "profile", "email"],
    group_claims: ["groups"],
		groups_endpoint: "",
		groups_scopes: [],
		protected_resource: {
			enabled: false,
			audiences: [],
			jwks_source: "discovery",
			jwks_uri: "",
			algorithms: ["RS256"],
			scope_claim: "scope",
			scope_mappings: [],
			team_claim: "",
		},
		enabled: true,
    created_at: "2026-05-01T12:00:00Z",
    updated_at: "2026-05-01T12:00:00Z",
  };
}

function ssoMapping(provider: SSOProvider, groupId: string): SSOGroupMapping {
  return {
    id: `${provider.id}-${groupId}`,
    provider_id: provider.id,
    team_id: team.id,
    team_name: team.name,
    group_id: groupId,
    group_name: "",
    scopes: ["read"],
    role: "member",
    enabled: true,
    origin: "manual",
    retired_at: null,
    created_at: "2026-05-01T12:00:00Z",
    updated_at: "2026-05-01T12:00:00Z",
  };
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}
