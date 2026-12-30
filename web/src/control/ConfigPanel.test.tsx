import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ControlApi, type OAuthStatus, type SSOConfig } from "../api";
import { jsonResponse, operationLogConfigSnapshot } from "../App.test-helpers";
import { ConfigPanel } from "./ConfigPanel";

const ssoConfig: SSOConfig = {
  update_time: "2026-11-29T12:00:00Z",
  items: [{ key: "PUBLIC_BASE_URL", value: "", effective_value: "", updated_at: "2026-11-29T12:00:00Z" }],
};

const activeStatus: OAuthStatus = {
  authority_mode: "builtin",
  reason_code: "",
  public_base_url: "https://memory.example.test",
  active_grant_count: 3,
};

function mockConfigFetch(statuses: Array<() => Response | Promise<Response>>, initialConfig = ssoConfig) {
  let config = initialConfig;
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
  it("shows the saved public base, employee callback, authority mode and active grant count", async () => {
    const base = "https://memory.example.test/lab";
    const callback = base + "/ui/api/sso/callback";
    const fetchMock = mockConfigFetch([() => jsonResponse({ data: { ...activeStatus, public_base_url: base } })], {
      ...ssoConfig, items: [{ ...ssoConfig.items[0], value: base, effective_value: base }], user_portal_callback_url: callback,
    });
    render(<ConfigPanel api={new ControlApi("control-token")} tab="sso" />);

    const status = await screen.findByRole("group", { name: "MCP OAuth status" });
    expect(within(status).getByText("Active")).toBeInTheDocument();
    expect(screen.getByRole("textbox", { name: "Public base URL" })).toHaveValue(base);
    expect(within(status).getByText(callback)).toBeInTheDocument();
    expect(within(status).getByText("3")).toBeInTheDocument();
    expect((statusCalls(fetchMock)[0][1]?.headers as Record<string, string>).Authorization).toBe("Bearer control-token");
  });

  it("refreshes the effective OAuth mode after saving the shared base URL", async () => {
    const fetchMock = mockConfigFetch([
      () => jsonResponse({ data: { ...activeStatus, authority_mode: "dormant", public_base_url: "", active_grant_count: 0 } }),
      () => jsonResponse({ data: activeStatus }),
    ]);
    render(<ConfigPanel api={new ControlApi("control-token")} tab="sso" />);

    const status = await screen.findByRole("group", { name: "MCP OAuth status" });
    expect(within(status).getByText("Dormant")).toBeInTheDocument();
    expect(within(status).getByText("Not configured")).toBeInTheDocument();

    await userEvent.type(screen.getByRole("textbox", { name: /^Public base URL$/ }), "https://memory.example.test");
    await userEvent.click(screen.getByRole("button", { name: "Review changes" }));
    await userEvent.click(screen.getByRole("button", { name: "Save config" }));

    expect(await screen.findByText("Changes saved")).toBeInTheDocument();
    await waitFor(() => expect(within(screen.getByRole("group", { name: "MCP OAuth status" })).getByText("Active")).toBeInTheDocument());
    const patch = fetchMock.mock.calls.find(([, init]) => init?.method === "PATCH");
    expect(JSON.parse(String(patch?.[1]?.body)).items).toEqual([{ key: "PUBLIC_BASE_URL", value: "https://memory.example.test" }]);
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
    expect(screen.getByRole("button", { name: "Review changes" })).toBeDisabled();
  });
});

it("announces a portal path mismatch when OAuth status arrives after saving", async () => {
  const base = "https://memory.example.test/other";
  let resolveStatus!: (response: Response) => void;
  const refreshed = new Promise<Response>((resolve) => { resolveStatus = resolve; });
  mockConfigFetch([() => jsonResponse({ data: activeStatus }), () => refreshed]);
  render(<ConfigPanel api={new ControlApi("control-token")} tab="sso" />);
  const group = await screen.findByRole("group", { name: "MCP OAuth status" });
  const warning = within(group).getByRole("status");
  await userEvent.type(screen.getByRole("textbox", { name: "Public base URL" }), base);
  await userEvent.click(screen.getByRole("button", { name: "Review changes" }));
  await userEvent.click(screen.getByRole("button", { name: "Save config" }));
  expect(await screen.findByText("Changes saved")).toBeInTheDocument();
  expect(warning).toBeEmptyDOMElement();
  resolveStatus(jsonResponse({ data: { ...activeStatus, public_base_url: base, portal_base_mismatch: true } }));
  expect(await within(warning).findByText(/must use the configured portal path/)).toBeInTheDocument();
});

it("shows the effective storage threshold from control settings", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => jsonResponse({ data: operationLogConfigSnapshot })));
  render(<ConfigPanel api={new ControlApi("control-token")} tab="operation-logs" />);
  expect(await screen.findByLabelText("Storage threshold (MiB)")).toHaveValue(1024);
});

it("reviews only the changed retention key, keeps a failed draft and permits explicit clearing", async () => {
  const patches: unknown[] = [];
  vi.stubGlobal("fetch", vi.fn(async (_: unknown, init?: RequestInit) => {
    if (init?.method === "PATCH") {
      patches.push(JSON.parse(String(init.body)).items);
      if (patches.length === 1) return jsonResponse({ message: "Update failed" }, 422);
    }
    return jsonResponse({data: operationLogConfigSnapshot});
  }));
  render(<ConfigPanel api={new ControlApi("control-token")} tab="operation-logs" />);
  const days = await screen.findByLabelText("Retention days");
  const review = screen.getByRole("button", { name: "Review changes" });
  expect(review).toBeDisabled();
  await userEvent.clear(days);
  await userEvent.type(days, "366");
  expect(review).toBeDisabled();
  await userEvent.clear(days);
  await userEvent.type(days, "42");
  await userEvent.click(review);
  await userEvent.click(screen.getByRole("button", { name: "Keep editing" }));
  expect(patches).toEqual([]);
  await userEvent.click(review);
  await userEvent.click(screen.getByRole("button", { name: "Save config" }));
  expect(await screen.findByText("Update failed")).toBeVisible();
  expect(days).toHaveValue(42);
  await userEvent.clear(days);
  await userEvent.click(review);
  await userEvent.click(screen.getByRole("button", { name: "Save config" }));
  await screen.findByText("Changes saved");
  expect(patches).toEqual(["42", ""].map(value => [{key:"OPERATION_LOG_RETENTION_DAYS", value}]));
});

it("validates actual pricing rows including zero, duplicate, invalid component and byte limits", async () => {
  const {priceError} = await import("./ModelPrices");
  const price = {component:"embedding", model:"local", input_usd_per_million_tokens:0};
  expect(priceError(JSON.stringify([price]))).toBe("");
  for (const invalid of [[price,price], [{...price, component:"verifier"}], [{...price,output_usd_per_million_tokens:0}], [{...price,model:"界".repeat(50)}], [{...price,input_usd_per_million_tokens:-1}]]) {
    expect(priceError(JSON.stringify(invalid))).toBeTruthy();
  }
});

it("repairs an invalid audit setting with an explicit default and warns before saving", async () => {
  const key = "AUDIT_LOG_RETENTION_DAYS";
  const patches: unknown[] = [];
  vi.stubGlobal("fetch", vi.fn(async (url: RequestInfo | URL, init?: RequestInit) => {
    expect(String(url)).toBe("/control/api/config/audit-logs");
    if (init?.method === "PATCH") patches.push(JSON.parse(String(init.body)).items);
    const value = patches.length ? "30" : "";
    return jsonResponse({data: {update_time: "", invalid_stored_value: !value, items: [{key, value, effective_value: value}]}});
  }));
  render(<ConfigPanel api={new ControlApi("control-token")} tab="audit-logs" />);
  expect(await screen.findByRole("alert")).toHaveTextContent("Cleanup is paused");
  const days = screen.getByLabelText("Audit retention days");
  const review = screen.getByRole("button", {name: "Review changes"});
  expect(review).toBeEnabled();
  for (const bad of ["0", "366", "1.5", "01", "abc"]) {
    await userEvent.clear(days);
    await userEvent.type(days, bad);
    expect(review).toBeDisabled();
  }
  await userEvent.clear(days);
  await userEvent.click(review);
  const dialog = await screen.findByRole("dialog", {name: "Review changes"});
  expect(dialog).toHaveTextContent("Default · 30 days");
  expect(dialog).toHaveTextContent("permanently deletes");
  expect(dialog).not.toHaveTextContent("storage threshold");
  await userEvent.click(within(dialog).getByRole("button", {name: "Save config"}));
  await screen.findByText("Changes saved");
  expect(patches).toEqual([[{key, value: ""}]]);
  expect(days).toHaveValue("30");
  expect(screen.queryByRole("alert")).toBeNull();
});
