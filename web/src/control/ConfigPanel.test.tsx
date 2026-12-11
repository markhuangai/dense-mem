import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ControlApi, type OAuthStatus, type SSOConfig } from "../api";
import { jsonResponse, operationLogConfigSnapshot } from "../App.test-helpers";
import { ConfigPanel } from "./ConfigPanel";

const ssoConfig: SSOConfig = {
  update_time: "2026-11-29T12:00:00Z",
  items: ["SSO_PUBLIC_BASE_URL", "MCP_PUBLIC_BASE_URL"].map((key) => ({ key, value: "", effective_value: "", updated_at: "2026-11-29T12:00:00Z" })),
};

const activeStatus: OAuthStatus = {
  authority_mode: "builtin",
  reason_code: "",
  mcp_public_base_url: "https://memory.example.test",
  sso_public_base_url: "https://memory.example.test",
  origins_match: true,
  active_grant_count: 3,
};

const ORIGIN_WARNING = /incompatible with each other or the configured portal path/;

function mockConfigFetch(statuses: Array<() => Response>) {
  let config = ssoConfig;
  let statusCalls = 0;
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    const method = init?.method ?? "GET";
    if (url === "/control/api/config/sso" && method === "GET") return jsonResponse({ data: config });
    if (url === "/control/api/config/sso" && method === "PATCH") {
      const body = JSON.parse(String(init?.body)) as { items: Array<{ key: string; value: string }> };
      config = { ...config, items: config.items.map((item) => ({ ...item, value: body.items.find((next) => next.key === item.key)?.value ?? item.value })) };
      return jsonResponse({ data: config });
    }
    if (url === "/control/api/oauth/status" && method === "GET") {
      const respond = statuses[Math.min(statusCalls, statuses.length - 1)];
      statusCalls += 1;
      return respond();
    }
    return jsonResponse({ message: "not found" }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

function statusCalls(fetchMock: ReturnType<typeof mockConfigFetch>) {
  return fetchMock.mock.calls.filter(([input]) => String(input) === "/control/api/oauth/status");
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("SSO runtime OAuth status", () => {
  it("shows built-in authority mode, public base URLs, and active grants", async () => {
    const fetchMock = mockConfigFetch([() => jsonResponse({ data: activeStatus })]);
    render(<ConfigPanel api={new ControlApi("control-token")} tab="sso" />);

    const status = await screen.findByRole("group", { name: "MCP OAuth status" });
    expect(within(status).getByText("Active")).toBeInTheDocument();
    expect(within(status).getAllByText("https://memory.example.test")).toHaveLength(2);
    expect(within(status).getByText("3")).toBeInTheDocument();
    expect(screen.queryByText(ORIGIN_WARNING)).not.toBeInTheDocument();
    expect((statusCalls(fetchMock)[0][1]?.headers as Record<string, string>).Authorization).toBe("Bearer control-token");
  });

  it("warns about mismatched origins and re-fetches status after saving SSO config", async () => {
    const fetchMock = mockConfigFetch([
      () => jsonResponse({ data: { ...activeStatus, authority_mode: "dormant", mcp_public_base_url: "", sso_public_base_url: "https://sso.example.test", origins_match: false, active_grant_count: 0 } }),
      () => jsonResponse({ data: { ...activeStatus, sso_public_base_url: "https://memory.example.test" } }),
    ]);
    render(<ConfigPanel api={new ControlApi("control-token")} tab="sso" />);

    const status = await screen.findByRole("group", { name: "MCP OAuth status" });
    expect(within(status).getByText("Dormant")).toBeInTheDocument();
    expect(within(status).getByText("Not configured")).toBeInTheDocument();
    expect(within(status).getByText(ORIGIN_WARNING)).toBeInTheDocument();

    await userEvent.type(screen.getByLabelText("MCP public base URL"), "https://memory.example.test");
    await userEvent.click(screen.getByRole("button", { name: "Save config" }));

    expect(await screen.findByText("Changes saved")).toBeInTheDocument();
    await waitFor(() => expect(within(screen.getByRole("group", { name: "MCP OAuth status" })).getByText("Active")).toBeInTheDocument());
    expect(screen.queryByText(ORIGIN_WARNING)).not.toBeInTheDocument();
    expect(statusCalls(fetchMock)).toHaveLength(2);
  });

  it("shows the unavailable reason code and keeps SSO settings editable when status fails", async () => {
    mockConfigFetch([
      () => jsonResponse({ data: { ...activeStatus, authority_mode: "unavailable", reason_code: "public_base_url_invalid" } }),
      () => jsonResponse({ message: "Status backend failed" }, 503),
    ]);
    render(<ConfigPanel api={new ControlApi("control-token")} tab="sso" />);

    const status = await screen.findByRole("group", { name: "MCP OAuth status" });
    expect(within(status).getByText("Unavailable")).toBeInTheDocument();
    expect(within(status).getByText("public_base_url_invalid")).toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "Refresh SSO config" }));

    expect(await screen.findByRole("alert")).toHaveTextContent("MCP OAuth status unavailable: Status backend failed");
    expect(screen.getByRole("button", { name: "Save config" })).toBeEnabled();
  });
});

it("warns when equal public bases do not match the configured portal mount", async () => {
  mockConfigFetch([() => jsonResponse({ data: { ...activeStatus, mcp_public_base_url: "https://memory.example.test/other", sso_public_base_url: "https://memory.example.test/other", origins_match: false } })]);
  render(<ConfigPanel api={new ControlApi("control-token")} tab="sso" />);
  expect(await screen.findByText(ORIGIN_WARNING)).toBeInTheDocument();
});

it("shows the effective storage threshold from control settings", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => jsonResponse({ data: operationLogConfigSnapshot })));
  render(<ConfigPanel api={new ControlApi("control-token")} tab="operation-logs" />);
  expect(await screen.findByLabelText("Storage threshold (MiB)")).toHaveValue(1024);
});
