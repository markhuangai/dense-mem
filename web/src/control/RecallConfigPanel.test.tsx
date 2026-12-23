import { act, fireEvent, render, screen } from "@testing-library/react";
import { StrictMode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ControlApi, type RecallConfig } from "../api";
import { jsonResponse } from "../App.test-helpers";
import { ConfigPanel } from "./ConfigPanel";
import { RecallConfigPanel } from "./RecallConfigPanel";

const key = "RECALL_MULTI_HOP_ENABLED";
const path = "/control/api/config/recall";
function snapshot(stored: "" | "true" | "false", invalid = false): RecallConfig {
  const enabled = stored === "true";
  return { update_time: "", effective: { multi_hop_enabled: enabled }, invalid_stored_value: invalid,
    items: [{ key, value: stored, effective_value: String(enabled), updated_at: "" }] };
}
function save() {
  fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
  fireEvent.click(screen.getByRole("button", { name: "Save config" }));
}
afterEach(() => {
  document.cookie = "dense_mem_control_csrf=; Max-Age=0; path=/";
  vi.unstubAllGlobals(); vi.restoreAllMocks();
});

describe("service-wide Recall settings", () => {
  it("opens the dedicated settings section, distinguishes missing from saved off, and saves off/on/off through the signed-in API", async () => {
    let current = snapshot("");
    const writes: string[] = [];
    document.cookie = "dense_mem_control_csrf=fixture-csrf; path=/";
    const fetcher = vi.fn(async (url: unknown, init?: RequestInit) => {
      expect(url).toBe(path);
      expect(init?.credentials).toBe("include");
      if (init?.method === "PATCH") {
        expect(init.headers).toMatchObject({ "X-Dense-Mem-Control-CSRF": "fixture-csrf" });
        const parsed = JSON.parse(String(init.body));
        const value = parsed.items[0].value;
        expect(parsed).toEqual({ items: [{ key, value }] });
        writes.push(value);
        current = snapshot(value);
      }
      return jsonResponse({ data: current });
    });
    vi.stubGlobal("fetch", fetcher);
    render(<ConfigPanel api={new ControlApi()} />);
    fireEvent.click(screen.getByRole("button", { name: /^Recall\s*Manage evidence-led follow-up searches\.$/ }));
    expect(await screen.findByText("Default: off (no saved value).")).toBeVisible();
    expect(screen.getByRole("switch", { name: "Multi-hop Recall" })).toHaveAttribute("aria-checked", "false");
    expect(writes).toHaveLength(0);
    save(); // Explicitly storing off is different from no row.
    expect(await screen.findByText("Saved: off.")).toBeVisible();
    expect(screen.getByRole("button", { name: "Review changes" })).toBeDisabled();
    for (const expected of ["on", "off"]) {
      fireEvent.click(screen.getByRole("switch", { name: "Multi-hop Recall" }));
      save();
      expect(await screen.findByText(`Saved: ${expected}.`)).toBeVisible();
      expect(screen.getByRole("status")).toHaveTextContent("Changes saved");
      fireEvent.click(screen.getByRole("button", { name: "Refresh Recall settings" }));
      expect(await screen.findByRole("switch")).toHaveAttribute("aria-checked", String(expected === "on"));
    }
    expect(writes).toEqual(["false", "true", "false"]);
  });

  it.each([false, true])("can explicitly repair an invalid stored entry as %s", async (enabled) => {
    const fetcher = vi.fn()
      .mockResolvedValueOnce(jsonResponse({ data: snapshot("", true) }))
      .mockResolvedValueOnce(jsonResponse({ data: snapshot(enabled ? "true" : "false") }));
    vi.stubGlobal("fetch", fetcher);
    render(<RecallConfigPanel api={new ControlApi("synthetic-admin")} />);
    expect(await screen.findByRole("alert")).toHaveTextContent("saved setting is invalid");
    expect(screen.getByRole("switch")).toHaveAttribute("aria-checked", "false");
    if (enabled) fireEvent.click(screen.getByRole("switch"));
    save();
    expect(await screen.findByText("Changes saved", { exact: true })).toBeVisible();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    expect(fetcher).toHaveBeenLastCalledWith(path, expect.objectContaining({ method: "PATCH",
      headers: expect.objectContaining({ Authorization: "Bearer synthetic-admin" }),
      body: JSON.stringify({ items: [{ key, value: String(enabled) }] }) }));
  });

  it("removes the previous snapshot after refresh or save fails; only a fresh read reopens editing", async () => {
    const fetcher = vi.fn()
      .mockResolvedValueOnce(jsonResponse({ data: snapshot("true") }))
      .mockResolvedValueOnce(jsonResponse({ message: "unavailable" }, 503))
      .mockResolvedValueOnce(jsonResponse({ data: snapshot("false") }))
      .mockResolvedValueOnce(jsonResponse({ message: "write unavailable" }, 503))
      .mockResolvedValueOnce(jsonResponse({ data: snapshot("false") }));
    vi.stubGlobal("fetch", fetcher);
    render(<RecallConfigPanel api={new ControlApi()} />);
    expect(await screen.findByRole("switch")).toHaveAttribute("aria-checked", "true");
    const refresh = () => fireEvent.click(screen.getByRole("button", { name: "Refresh Recall settings" }));
    refresh();
    expect(await screen.findByRole("alert")).toHaveTextContent("Could not verify");
    expect(screen.queryByRole("switch")).not.toBeInTheDocument();
    refresh();
    fireEvent.click(await screen.findByRole("switch"));
    save();
    expect(await screen.findByRole("alert")).toHaveTextContent("Could not confirm the save");
    expect(screen.queryByRole("button", { name: "Review changes" })).not.toBeInTheDocument();
    refresh();
    expect(await screen.findByRole("switch")).toHaveAttribute("aria-checked", "false");
  });

  it("ignores a stale StrictMode load while the replayed effect is still loading", async () => {
    let completeOld: (response: Response) => void = () => {};
    let completeCurrent: (response: Response) => void = () => {};
    const fetcher = vi.fn()
      .mockReturnValueOnce(new Promise<Response>((resolve) => { completeOld = resolve; }))
      .mockReturnValueOnce(new Promise<Response>((resolve) => { completeCurrent = resolve; }));
    vi.stubGlobal("fetch", fetcher);
    render(<StrictMode><RecallConfigPanel api={new ControlApi()} /></StrictMode>);
    expect(fetcher).toHaveBeenCalledTimes(2);

    await act(async () => { completeOld(jsonResponse({ data: snapshot("true") })); });
    expect(screen.getByRole("status")).toHaveTextContent("Loading Recall settings");
    expect(screen.getByRole("button", { name: "Refresh Recall settings" })).toBeDisabled();
    expect(screen.queryByRole("switch")).not.toBeInTheDocument();

    await act(async () => { completeCurrent(jsonResponse({ data: snapshot("false") })); });
    expect(screen.getByRole("switch")).toHaveAttribute("aria-checked", "false");
    expect(screen.getByText("Saved: off.")).toBeVisible();
  });

  it.each([true, false])("ignores a previous API client's save after replacement (success: %s)", async (success) => {
    let completeOld: (response: Response) => void = () => {};
    const fetcher = vi.fn()
      .mockResolvedValueOnce(jsonResponse({ data: snapshot("false") }))
      .mockReturnValueOnce(new Promise<Response>((resolve) => { completeOld = resolve; }))
      .mockResolvedValueOnce(jsonResponse({ data: snapshot("false") }));
    vi.stubGlobal("fetch", fetcher);
    const { rerender } = render(<RecallConfigPanel api={new ControlApi("first-session")} />);
    fireEvent.click(await screen.findByRole("switch"));
    save();
    expect(screen.getByRole("status")).toHaveTextContent("Saving Recall settings");
    expect(fetcher).toHaveBeenNthCalledWith(2, path, expect.objectContaining({
      method: "PATCH", headers: expect.objectContaining({ Authorization: "Bearer first-session" }) }));

    rerender(<RecallConfigPanel api={new ControlApi("replacement-session")} />);
    expect(await screen.findByText("Saved: off.")).toBeVisible();
    expect(fetcher).toHaveBeenNthCalledWith(3, path, expect.objectContaining({
      method: "GET", headers: expect.objectContaining({ Authorization: "Bearer replacement-session" }) }));
    await act(async () => {
      completeOld(success ? jsonResponse({ data: snapshot("true") }) : jsonResponse({ message: "Previous session failed" }, 503));
    });
    expect(screen.getByRole("switch")).toHaveAttribute("aria-checked", "false");
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    expect(screen.queryByText("Changes saved", { exact: true })).not.toBeInTheDocument();
  });

  it("shows the Recall-specific instructions and repair action in Chinese", async () => {
    vi.spyOn(window.navigator, "language", "get").mockReturnValue("zh-CN");
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(jsonResponse({ data: snapshot("", true) })));
    render(<ConfigPanel api={new ControlApi()} />);
    fireEvent.click(screen.getByRole("button", { name: /召回（Recall）/ }));
    expect(await screen.findByRole("switch", { name: "多跳召回" })).toHaveAttribute("aria-checked", "false");
    expect(screen.getByRole("alert")).toHaveTextContent("核对并保存以修复");
    expect(screen.getByRole("button", { name: "核对更改" })).toBeEnabled();
  });

  it.each([
    { ...snapshot(""), effective: {} }, { ...snapshot(""), effective: { multi_hop_enabled: null } },
    { ...snapshot(""), effective: { multi_hop_enabled: "false" } }, { ...snapshot(""), invalid_stored_value: undefined },
    { ...snapshot(""), items: [] }, { ...snapshot(""), items: [snapshot("").items[0], snapshot("").items[0]] },
    { ...snapshot("true"), invalid_stored_value: true },
    { ...snapshot(""), items: [{ ...snapshot("").items[0], value: "corrupt-original" }] },
  ])("does not offer a switch for an unverified response", async (data) => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(jsonResponse({ data })));
    render(<RecallConfigPanel api={new ControlApi()} />);
    expect(await screen.findByRole("alert")).toHaveTextContent("Could not verify");
    expect(screen.queryByRole("switch")).not.toBeInTheDocument();
    expect(screen.queryByText(/corrupt-original/)).not.toBeInTheDocument();
  });

  it.each([snapshot(""), snapshot("", true), snapshot("true")])("does not confirm a false write without canonical saved false", async (data) => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(jsonResponse({ data })));
    await expect(new ControlApi().updateRecallConfig(false)).rejects.toMatchObject({ status: 502 });
  });
});

it("reviews the global prompt caching preference and shows route support", async () => {
  const key = "PROMPT_CACHE_ENABLED";
  let enabled = false;
  const fetcher = vi.fn(async (url: unknown, init?: RequestInit) => {
    expect(url).toBe("/control/api/config/prompt-cache");
    if (init?.method === "PATCH") {
      expect(JSON.parse(String(init.body))).toEqual({ items: [{ key, value: "true" }] });
      enabled = true;
    }
    return jsonResponse({data: {update_time: "current", enabled, decision_supported: true,
      generation_supported: false, invalid_stored_value: false,
      items: [{key, value: String(enabled), effective_value: String(enabled), updated_at: "now"}]}});
  });
  vi.stubGlobal("fetch", fetcher);
  render(<ConfigPanel api={new ControlApi("synthetic-admin")} />);
  fireEvent.click(screen.getByRole("button", {name: /^Prompt caching/}));
  expect(await screen.findByText("switch applies")).toBeVisible();
  expect(screen.getByText("provider-managed")).toBeVisible();
  fireEvent.click(screen.getByRole("switch"));
  save();
  expect(await screen.findByText("Saved: on.")).toBeVisible();
  fireEvent.click(screen.getByRole("button", {name: "Refresh prompt caching settings"}));
  expect(await screen.findByRole("switch")).toHaveAttribute("aria-checked","true");
});

it("repairs the prompt cache preference in Chinese and rejects an unverified route on refresh", async () => {
  vi.spyOn(window.navigator, "language", "get").mockReturnValue("zh-CN");
  const config = { update_time: "now", enabled: false, invalid_stored_value: true, generation_supported: true, decision_supported: false,
    items: [{ key: "PROMPT_CACHE_ENABLED", value: "", effective_value: "false", updated_at: "now" }] };
  const repaired = { ...config, invalid_stored_value: false, items: [{...config.items[0], value: "false"}] };
  vi.stubGlobal("fetch", vi.fn().mockResolvedValueOnce(jsonResponse({data: config}))
    .mockResolvedValueOnce(jsonResponse({data: repaired})).mockResolvedValueOnce(jsonResponse({data: {...repaired, decision_supported: null}})));
  render(<ConfigPanel api={new ControlApi("synthetic-admin")} />);
  fireEvent.click(screen.getByRole("button", {name: /^提示缓存/}));
  expect(await screen.findByRole("alert")).toHaveTextContent("保存的值无效");
  fireEvent.click(screen.getByRole("button", {name: "核对更改"}));
  fireEvent.click(screen.getByRole("button", {name: "保存设置"}));
  expect(await screen.findByText("设置已保存")).toHaveAttribute("role", "status");
  fireEvent.click(screen.getByRole("button", {name: "刷新提示缓存设置"}));
  expect(await screen.findByRole("alert")).toHaveTextContent("无法确认当前设置");
  expect(screen.queryByRole("switch")).not.toBeInTheDocument();
});
