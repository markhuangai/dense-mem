import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { UserPortalApp } from "./App";
import { expectCurrentWorkspace, jsonResponse } from "./App.test-helpers";
import type { UserSession } from "./api";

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

beforeEach(() => {
  sessionStorage.clear();
  localStorage.clear();
  vi.restoreAllMocks();
  vi.mocked(navigator.clipboard.writeText).mockClear();
});

describe("UserPortalApp MCP context", () => {
  it("shows the signed-in employee’s actual role beside the team", async () => {
    mockUserSession({ ...baseSession, credential: null, membership: { ...baseSession.membership, role: "manager" } });
    render(<UserPortalApp />);
    await expectCurrentWorkspace("Research Team");
    expect(screen.getByText(/· Manager/)).toBeVisible();
  });

  it("shows the current team and copies the shared MCP URL", async () => {
    mockUserSession(baseSession);

    render(<UserPortalApp />);

    await expectCurrentWorkspace("Research Team");
    await userEvent.click(screen.getByRole("button", { name: "Connect" }));
    expect(screen.getByText(baseSession.team.id)).toBeInTheDocument();
    const expectedURL = "https://memory.example.test/mcp";
    expect(screen.getByText(expectedURL)).toBeInTheDocument();
    await waitFor(() => expect(screen.getByRole("button", { name: "Copy MCP URL" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: "Copy MCP URL" }));
    expect(navigator.clipboard.writeText).toHaveBeenCalledWith(expectedURL);
    expect(screen.queryByText(/directly configured API key/i)).not.toBeInTheDocument();
  });

  it("explains per-connection alias URLs without adding another copy target", async () => {
    mockUserSession(baseSession);

    render(<UserPortalApp />);

    await expectCurrentWorkspace("Research Team");
    await userEvent.click(screen.getByRole("button", { name: "Connect" }));
    const dialog = screen.getByRole("dialog", { name: "Connect to Dense-Mem" });
    expect(await within(dialog).findByLabelText("MCP connection alias URL")).toHaveTextContent("https://memory.example.test/mcp/c/<alias>");
    expect(within(dialog).getByText(/Each alias signs in separately for one team/)).toBeInTheDocument();
    expect(document.querySelectorAll('input[aria-hidden="true"]')).toHaveLength(1);
    expect(within(dialog).getAllByRole("button", { name: "Copy MCP URL" })).toHaveLength(1);
  });

  it("labels the browser-origin fallback without treating an unsafe origin as copyable", async () => {
    mockUserSession({ ...baseSession, public_base_url: "" });
    render(<UserPortalApp />);
    await expectCurrentWorkspace("Research Team");
    await userEvent.click(screen.getByRole("button", { name: "Connect" }));
    await screen.findByRole("list", { name: "Setup checklist" });
    const origin = window.location.origin;
    if (/^https:\/\/|^http:\/\/127\./.test(origin)) {
      expect(screen.getByText(`${origin}/mcp`)).toBeInTheDocument();
      expect(screen.getByText(/This browser address supports a directly configured API key/)).toBeInTheDocument();
    } else {
      expect(screen.getByText(/No verified configuration to copy/)).toBeVisible();
      expect(screen.queryByRole("button", { name: "Copy MCP URL" })).not.toBeInTheDocument();
    }
    expect(screen.queryByLabelText("MCP connection alias URL")).not.toBeInTheDocument();
  });

  it("preserves the checked mounted public base when rendering and copying", async () => {
    const meta = document.createElement("meta");
    meta.name = "dense-mem-portal-base";
    meta.content = "/lab";
    document.head.append(meta);
    try {
      mockUserSession({ ...baseSession, public_base_url: "https://memory.example.test/lab" }, "/lab");
      render(<UserPortalApp />);
      await expectCurrentWorkspace("Research Team");
      await userEvent.click(screen.getByRole("button", { name: "Connect" }));
      const expectedURL = "https://memory.example.test/lab/mcp";
      expect(screen.getByText(expectedURL)).toBeInTheDocument();
      const copy = await screen.findByRole("button", { name: "Copy MCP URL" });
      await waitFor(() => expect(copy).toBeEnabled());
      await userEvent.click(copy);
      expect(navigator.clipboard.writeText).toHaveBeenCalledWith(expectedURL);
    } finally {
      meta.remove();
    }
  });

});

function mockUserSession(session: UserSession, mount = "") {
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    const method = init?.method ?? "GET";
    if (url === `${mount}/ui/api/sso/providers` && method === "GET") {
      return jsonResponse({ data: [] });
    }
    if (url === `${mount}/ui/api/session` && method === "GET") {
      return jsonResponse({ data: session });
    }
    if (url === `${mount}/ui/api/onboarding` && method === "GET") {
      return jsonResponse({data:{viewer:session.credential?"key":"sso",memory_access:session.memory_access,
        can_manage_team:false,can_manage_personal:!session.credential,can_rotate_key:false,steps:[],
        connection:{contract:"dense-mem.v2.8.0",requests:{},resource:session.public_base_url?session.public_base_url+"/mcp":undefined,
          named_resource:session.public_base_url?session.public_base_url+"/mcp/c/dense-mem-setup":undefined,
          allow_browser_key_fallback:!session.public_base_url,allow_oauth:Boolean(session.public_base_url),oauth_mode:"builtin"}}});
    }
    return jsonResponse({ message: "not found" }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
}
