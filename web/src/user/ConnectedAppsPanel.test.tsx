import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ConnectedAppsPanel } from "./ConnectedAppsPanel";
import { OAuthGrant, UserApi } from "./api";
import { authorizationHeader, jsonResponse } from "./App.test-helpers";
import { PortalEnvironment } from "../ui/navigation";

const desktopGrant: OAuthGrant = {
  id: "aaaaaaaa-0000-4000-8000-000000000001",
  client_id: "dmc_desktop",
  client_name: "Claude Desktop",
  resource: "https://memory.example.test/mcp/c/team-a",
  scopes: ["read", "write"],
  auth_source: "team_key",
  created_at: "2026-11-01T10:00:00Z",
  last_used_at: null,
  expires_at: "2026-12-01T10:00:00Z",
};

const codeGrant: OAuthGrant = {
  ...desktopGrant,
  id: "aaaaaaaa-0000-4000-8000-000000000002",
  client_id: "dmc_code",
  client_name: "Claude Code",
  resource: "https://memory.example.test/mcp",
  scopes: ["read"],
  auth_source: "sso",
  last_used_at: "2026-11-28T10:00:00Z",
};

type Handler = (init: RequestInit | undefined) => Response | Promise<Response>;

function mockGrantFetch(routes: Record<string, Handler>) {
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const handler = routes[`${init?.method ?? "GET"} ${String(input)}`];
    return handler ? handler(init) : jsonResponse({ message: "not found" }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

function deletes(fetchMock: ReturnType<typeof mockGrantFetch>) {
  return fetchMock.mock.calls.filter(([, init]) => init?.method === "DELETE");
}

function renderPanel(api: UserApi) {
  render(<PortalEnvironment><ConnectedAppsPanel api={api} /></PortalEnvironment>);
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  document.cookie = "dense_mem_sso_csrf=; expires=Thu, 01 Jan 1970 00:00:00 GMT; path=/";
});

describe("ConnectedAppsPanel", () => {
  it("lists the caller's grants and revokes one only after confirmation", async () => {
    const fetchMock = mockGrantFetch({
      "GET /ui/api/oauth/grants": () => jsonResponse({ data: { grants: [desktopGrant, codeGrant] } }),
      [`DELETE /ui/api/oauth/grants/${desktopGrant.id}`]: () => jsonResponse({ data: { id: desktopGrant.id, revoked: true } }),
    });
    renderPanel(new UserApi("dm_member_key"));

    const desktopRow = (await screen.findByText("Claude Desktop")).closest("tr")!;
    expect(within(desktopRow).getByText(desktopGrant.resource)).toBeInTheDocument();
    expect(within(desktopRow).getByText("read, write")).toBeInTheDocument();
    expect(within(desktopRow).getByText("Team key")).toBeInTheDocument();
    expect(within(desktopRow).getByText("Never")).toBeInTheDocument();
    const codeRow = screen.getByText("Claude Code").closest("tr")!;
    expect(within(codeRow).getByText("SSO")).toBeInTheDocument();
    expect(authorizationHeader(fetchMock.mock.calls[0][1])).toBe("Bearer dm_member_key");

    const revokeButton = screen.getByRole("button", { name: `Revoke Claude Desktop for ${desktopGrant.resource}` });
    await userEvent.click(revokeButton);
    await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Cancel" }));
    expect(deletes(fetchMock)).toHaveLength(0);

    await userEvent.click(revokeButton);
    await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Revoke access" }));

    expect(await screen.findByText("Claude Desktop was revoked.")).toBeInTheDocument();
    expect(screen.queryByText(desktopGrant.resource)).not.toBeInTheDocument();
    expect(screen.getByText("Claude Code")).toBeInTheDocument();
    expect(deletes(fetchMock)).toHaveLength(1);
    expect(authorizationHeader(deletes(fetchMock)[0][1])).toBe("Bearer dm_member_key");
  });

  it("sends the SSO CSRF header when revoking with a cookie session", async () => {
    document.cookie = "dense_mem_sso_csrf=sso-csrf-value; path=/";
    const fetchMock = mockGrantFetch({
      "GET /ui/api/oauth/grants": () => jsonResponse({ data: { grants: [codeGrant] } }),
      [`DELETE /ui/api/oauth/grants/${codeGrant.id}`]: () => jsonResponse({ data: { id: codeGrant.id, revoked: true } }),
    });
    renderPanel(new UserApi("", "sso"));

    await userEvent.click(await screen.findByRole("button", { name: `Revoke Claude Code for ${codeGrant.resource}` }));
    await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Revoke access" }));

    expect(await screen.findByText("No connected apps. Applications you authorize through OAuth appear here.")).toBeInTheDocument();
    const [, init] = deletes(fetchMock)[0];
    expect(init?.credentials).toBe("include");
    expect((init?.headers as Record<string, string>)["X-Dense-Mem-CSRF"]).toBe("sso-csrf-value");
    expect(authorizationHeader(init)).toBe("");
  });

  it("removes a grant that is already gone and keeps rows on other revoke failures", async () => {
    mockGrantFetch({
      "GET /ui/api/oauth/grants": () => jsonResponse({ data: { grants: [desktopGrant, codeGrant] } }),
      [`DELETE /ui/api/oauth/grants/${desktopGrant.id}`]: () => jsonResponse({ error: { code: "NOT_FOUND", message: "not found" } }, 404),
      [`DELETE /ui/api/oauth/grants/${codeGrant.id}`]: () => jsonResponse({ message: "Revocation failed" }, 500),
    });
    renderPanel(new UserApi("dm_member_key"));

    await userEvent.click(await screen.findByRole("button", { name: `Revoke Claude Desktop for ${desktopGrant.resource}` }));
    await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Revoke access" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("This connection was already revoked or has expired.");
    expect(screen.queryByText("Claude Desktop")).not.toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: `Revoke Claude Code for ${codeGrant.resource}` }));
    await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Revoke access" }));
    await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent("Revocation failed"));
    expect(screen.getByText("Claude Code")).toBeInTheDocument();
  });

  it("ignores a refresh response that started before a revocation finished", async () => {
    let listCalls = 0;
    let releaseRefresh!: () => void;
    const heldRefresh = new Promise<void>((resolve) => {
      releaseRefresh = resolve;
    });
    mockGrantFetch({
      "GET /ui/api/oauth/grants": async () => {
        listCalls += 1;
        if (listCalls === 2) await heldRefresh;
        return jsonResponse({ data: { grants: [desktopGrant, codeGrant] } });
      },
      [`DELETE /ui/api/oauth/grants/${desktopGrant.id}`]: () => jsonResponse({ data: { id: desktopGrant.id, revoked: true } }),
    });
    renderPanel(new UserApi("dm_member_key"));
    await screen.findByText("Claude Desktop");

    await userEvent.click(screen.getByRole("button", { name: "Refresh connected apps" }));
    await waitFor(() => expect(listCalls).toBe(2));
    await userEvent.click(screen.getByRole("button", { name: `Revoke Claude Desktop for ${desktopGrant.resource}` }));
    await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Revoke access" }));
    expect(await screen.findByText("Claude Desktop was revoked.")).toBeInTheDocument();

    // Let the stale list response finish and apply, if anything would apply it.
    await act(async () => {
      releaseRefresh();
      await heldRefresh;
      await new Promise((resolve) => setTimeout(resolve, 0));
    });

    expect(screen.queryByText(desktopGrant.resource)).not.toBeInTheDocument();
    expect(screen.getByText("Claude Desktop was revoked.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Refresh connected apps" })).toBeEnabled();
  });

  it("shows load failures and recovers on refresh", async () => {
    let attempts = 0;
    mockGrantFetch({
      "GET /ui/api/oauth/grants": () => {
        attempts += 1;
        return attempts === 1 ? jsonResponse({ message: "Grants unavailable" }, 503) : jsonResponse({ data: { grants: [] } });
      },
    });
    renderPanel(new UserApi("dm_member_key"));

    expect(await screen.findByRole("alert")).toHaveTextContent("Grants unavailable");
    await userEvent.click(screen.getByRole("button", { name: "Refresh connected apps" }));

    expect(await screen.findByText("No connected apps. Applications you authorize through OAuth appear here.")).toBeInTheDocument();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });
});
