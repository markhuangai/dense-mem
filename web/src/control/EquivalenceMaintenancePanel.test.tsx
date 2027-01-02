import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ControlApi, type EquivalenceMaintenanceStatus } from "../api";
import { generalConfigSnapshot, jsonResponse } from "../App.test-helpers";
import { EquivalenceMaintenanceConfigPanel } from "./ConfigPanel";
import { EquivalenceMaintenancePanel } from "./EquivalenceMaintenancePanel";

const policy = { enabled: true, cadence_hours: 12 as const, start_time_local: "03:00", timezone: "UTC", model: "configured-model", max_concurrency: 1, context_window_tokens: 300000, settings_version: "version" };
const usage = { attempts: 3, unreconciled_attempts: 1, unavailable_usage_attempts: 1, partial_usage_attempts: 1, reported_input_tokens: 60, reported_output_tokens: 0, reported_total_tokens: 60 };
const status: EquivalenceMaintenanceStatus = { observed_at: "2026-10-06T12:00:00Z", enabled: true, paused: false, discovery_complete: false, coverage_complete: false, active_work: 1, usage, historical_usage: { ...usage, unreconciled_attempts: 0 }, equivalence: { completed: 1, pending: 1, failed: 1 }, pending_policy: { ...policy, model: "pending-model" }, window: { id: "window", starts_at: "2026-10-06T03:00:00Z", ends_at: "2026-10-06T15:00:00Z", policy, usage } };
const run = { id: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", window_id: "window", kind: "run", status: "incomplete", retryable: true, max_batches: 1, completed_batches: 1, failure_code: "provider_unavailable", created_at: status.observed_at, updated_at: status.observed_at };

afterEach(() => { vi.unstubAllGlobals(); vi.restoreAllMocks(); });

function fixture() {
  const api = new ControlApi("http://localhost", "synthetic-control");
  vi.spyOn(api, "getEquivalenceMaintenanceStatus").mockResolvedValue(status);
  vi.spyOn(api, "listEquivalenceMaintenanceRuns").mockResolvedValue({ runs: [run] });
  return api;
}

describe("Equivalence maintenance controls", () => {
  it("shows the active retry behind a failed equivalence count", async () => {
    const stage = "equivalence";
    const api = fixture();
    vi.mocked(api.getEquivalenceMaintenanceStatus).mockResolvedValue({ ...status, equivalence: { pending: 0, completed: 0, failed: 1 } });
    vi.mocked(api.listEquivalenceMaintenanceRuns).mockResolvedValue({ runs: [{ ...run, retryable: false }] });
    const list = vi.spyOn(api, "listEquivalenceWork").mockResolvedValue({ more: false, items: [{
      id: "source", stage, state: "active", stored_state: "failed", team_id: "team", dispatch: "attempted",
      reason: "in_progress", remedy: "Wait for the current batch to finish.",
      run_id: run.id, batch_id: "retry-batch", batch_attempts: 1, updated_at: status.observed_at,
    }] });
    render(<EquivalenceMaintenancePanel api={api} />);
    fireEvent.click(await screen.findByRole("button", { name: `Inspect 1 unresolved ${stage} items` }));
    expect(await screen.findByText("Counted as failed until this batch finishes.")).toBeVisible();
    expect(list).toHaveBeenCalledWith(0, "failed");
    expect(screen.getByText(/Provider contact attempted.*Batch attempts 1/)).toBeVisible();
    expect(screen.getByText(`Batch retry-batch · Run ${run.id}`)).toBeVisible();
    expect(screen.queryByRole("button", { name: /Retry failed equivalence work/ })).toBeNull();
  });
  it("identifies a local question limit without implying provider contact", async () => {
    const api = fixture();
    vi.spyOn(api, "listEquivalenceWork").mockResolvedValue({ more: false, items: [{
      id: "example", stage: "equivalence", state: "failed", team_id: "team", dispatch: "none",
      reason: "configured_context_limit", remedy: "Review the question limit.", updated_at: status.observed_at,
      limit_failures: [{ scope: "shared state plus question", exchange: 0, estimated: 700, reported: 0, limit: 512, affected: false }],
    }] });
    render(<EquivalenceMaintenancePanel api={api} />);
    fireEvent.click(await screen.findByRole("button", { name: /Inspect 1 unresolved equivalence/ }));
    expect(await screen.findByText(/Before dispatch.*Per-question.*Estimated 700 tokens, allowed 512/)).toBeTruthy();
    expect(screen.queryByText(/HTTP 200 on exchange/)).toBeNull();
  });
  it("shows a rejected exchange and prevents an invalid run retry", async () => {
    const api = fixture();
    vi.spyOn(api, "listEquivalenceWork").mockResolvedValue({ more: false, items: [{
      id: "example", stage: "equivalence", state: "failed", team_id: "team", dispatch: "attempted",
      provider: "openai", model: "fixture", reason: "reported_context_limit", remedy: "Review model settings.", updated_at: status.observed_at,
      limit_failures: [
        { exchange: 1, estimated: 400, reported: 1100, limit: 1000, affected: false },
        { exchange: 2, estimated: 500, reported: 1200, limit: 1000, affected: true },
      ],
      retry_scope: { equivalence: 2 }, run_id: run.id,
    }] });
    render(<EquivalenceMaintenancePanel api={api} />);
    fireEvent.click(await screen.findByRole("button", { name: /Inspect 1 unresolved equivalence/ }));
    expect(await screen.findByText("Last provider openai · fixture")).toBeTruthy();
    expect(await screen.findByText(/reported 1200, allowed 1000.*This item was in the rejected exchange/)).toBeTruthy();
    expect(screen.getByText(/reported 1100, allowed 1000.*blocked sibling items/)).toBeTruthy();
    expect(screen.getByText(/2 equivalence/)).toBeTruthy();
    fireEvent.change(screen.getByLabelText("Maximum batches"), {target: {value:"101"}});
    expect((screen.getByRole("button", {name:/Retry failed equivalence work for run/}) as HTMLButtonElement).disabled).toBe(true);
  });
  it("pages through retries and discards a late reply after switching to pending work", async () => {
    const api = fixture();
    const failed = { id: "due", stage: "equivalence", state: "failed", team_id: "team", dispatch: "attempted",
      reason: "rate_limited", remedy: "Check capacity.", updated_at: status.observed_at };
    let release!: () => void;
    const list = vi.spyOn(api, "listEquivalenceWork").mockResolvedValueOnce({more:true,items:[failed]})
      .mockImplementationOnce(() => new Promise(resolve => { release = () => resolve({more:false,items:[{...failed,id:"stale-result"}]}); }))
      .mockResolvedValueOnce({more:false,items:[{...failed,id:"pending-result",state:"pending"}]});
    render(<EquivalenceMaintenancePanel api={api} />);
    fireEvent.click(await screen.findByRole("button", {name:/Inspect 1 unresolved equivalence/}));
    expect(await screen.findByText(/Check capacity/)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", {name:"Next items"}));
    expect(list).toHaveBeenCalledWith(25, "failed");
    fireEvent.click(screen.getByRole("button", {name:/Inspect 1 pending equivalence/}));
    expect(await screen.findByText(/pending-result/)).toBeTruthy();
    await act(async () => release());
    expect(screen.queryByText(/stale-result/)).toBeNull();
    expect(screen.getByText(/pending-result/)).toBeTruthy();
    expect((screen.getByRole("button",{name:"Previous items"}) as HTMLButtonElement).disabled).toBe(true);
  });
  it("explains unresolved historical work without inventing a run", async () => {
    const api = fixture();
    const list = vi.spyOn(api, "listEquivalenceWork").mockResolvedValue({ more: false, items: [{
      id: "source-1", stage: "equivalence", state: "failed", team_id: "team-1", dispatch: "unknown",
      reason: "history_unavailable", remedy: "Check protected logs.", updated_at: status.observed_at,
    }] });
    render(<EquivalenceMaintenancePanel api={api} />);
    fireEvent.click(await screen.findByRole("button", { name: /Inspect 1 unresolved equivalence/ }));
    expect(await screen.findByText(/Retry unavailable without a verified run/)).toBeTruthy();
    expect(list).toHaveBeenCalledWith(0, "failed");
    expect(screen.queryByRole("button", { name: /Retry failed equivalence work for run/ })).toBeNull();
  });
  it("offers captured exchanges only for runs with a failure", async () => {
    const api = fixture();
    vi.mocked(api.listEquivalenceMaintenanceRuns).mockResolvedValue({ runs: [{ ...run, failure_code: "", status: "completed", retryable: false }, { ...run, id: "failed-run" }] });
    vi.spyOn(api, "listOperationLogs").mockResolvedValue({ data: [], pagination: { limit: 20, offset: 0, total: 0 } });
    render(<EquivalenceMaintenancePanel api={api} />);
    const buttons = await screen.findAllByRole("button", { name: "View failure diagnostics" });
    expect(buttons).toHaveLength(1);
    const retryButton = screen.getByRole("button", { name: "Retry failed equivalence work" });
    expect(retryButton.parentElement).toHaveClass("button-row");
    expect(buttons[0].parentElement).toBe(retryButton.parentElement);
    fireEvent.click(buttons[0]);
    expect(buttons[0].closest("tr")).toHaveClass("selected-row");
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByRole("region", { name: "Equivalence maintenance failure diagnostics" })).toBeVisible();
    expect(await within(dialog).findByText(/No retained failure captures/)).toBeVisible();
    expect(api.listOperationLogs).toHaveBeenCalledWith(expect.objectContaining({ reference_id: "failed-run", event: "equivalence_failure_capture" }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Close failure diagnostics" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    await waitFor(() => expect(buttons[0]).toHaveFocus());
  });

  it("keeps Retry failed equivalence work enabled during background polling refreshes", async () => {
    const api = fixture();
    let resolvePoll!: (value: EquivalenceMaintenanceStatus) => void;
    let calls = 0;
    vi.spyOn(api, "getEquivalenceMaintenanceStatus").mockImplementation(() => {
      calls += 1;
      if (calls === 1) return Promise.resolve(status);
      return new Promise<EquivalenceMaintenanceStatus>((resolve) => { resolvePoll = resolve; });
    });
    let poll: () => void = () => {};
    const interval = window.setInterval.bind(window);
    vi.spyOn(window, "setInterval").mockImplementation((callback, timeout, ...args) => {
      if (timeout === 10000) poll = callback as () => void;
      return interval(callback, timeout, ...args);
    });
    render(<EquivalenceMaintenancePanel api={api} />);
    const retry = await screen.findByRole("button", { name: "Retry failed equivalence work" });
    await waitFor(() => expect(screen.getByRole("button", { name: "Refresh equivalence coverage" })).toBeEnabled());
    act(() => { poll(); });
    await waitFor(() => expect(screen.getByRole("button", { name: "Refresh equivalence coverage" })).toBeDisabled());
    expect(retry).toBeEnabled();
    await act(async () => { resolvePoll(status); });
    await waitFor(() => expect(screen.getByRole("button", { name: "Refresh equivalence coverage" })).toBeEnabled());
    expect(retry).toBeEnabled();
  });
  it("polls every minute when no run is open and no work is active", async () => {
    const api = fixture();
    const getStatus = vi.spyOn(api, "getEquivalenceMaintenanceStatus").mockResolvedValue({ ...status, active_work: 0, latest_run: { ...run, status: "completed" } });
    const timers: number[] = [];
    const interval = window.setInterval.bind(window);
    vi.spyOn(window, "setInterval").mockImplementation((callback, timeout, ...args) => {
      timers.push(Number(timeout));
      return interval(callback, timeout, ...args);
    });
    render(<EquivalenceMaintenancePanel api={api} />);
    await waitFor(() => expect(timers).toContain(60000));
    await waitFor(() => expect(screen.getByRole("button", { name: "Refresh equivalence coverage" })).toBeEnabled());
    expect(getStatus).toHaveBeenCalledTimes(1);
  });

  it("keeps the ten-second poll while the latest run is pending", async () => {
    const api = fixture();
    const getStatus = vi.spyOn(api, "getEquivalenceMaintenanceStatus").mockResolvedValue({ ...status, active_work: 0, latest_run: { ...run, status: "pending" } });
    const timers: number[] = [];
    const interval = window.setInterval.bind(window);
    vi.spyOn(window, "setInterval").mockImplementation((callback, timeout, ...args) => {
      timers.push(Number(timeout));
      return interval(callback, timeout, ...args);
    });
    render(<EquivalenceMaintenancePanel api={api} />);
    await waitFor(() => expect(getStatus).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(screen.getByRole("button", { name: "Refresh equivalence coverage" })).toBeEnabled());
    expect(timers).toContain(10000);
    expect(timers).not.toContain(60000);
  });

  it("pauses polling while the page is hidden and refreshes when it becomes visible", async () => {
    const api = fixture();
    let poll: () => void = () => {};
    const interval = window.setInterval.bind(window);
    vi.spyOn(window, "setInterval").mockImplementation((callback, timeout, ...args) => {
      if (timeout === 10000) poll = callback as () => void;
      return interval(callback, timeout, ...args);
    });
    // jsdom always reports a visible document, so the test controls it.
    let hidden = false;
    vi.spyOn(document, "hidden", "get").mockImplementation(() => hidden);
    const settled = () => waitFor(() => expect(screen.getByRole("button", { name: "Refresh equivalence coverage" })).toBeEnabled());
    render(<EquivalenceMaintenancePanel api={api} />);
    await settled();
    expect(api.getEquivalenceMaintenanceStatus).toHaveBeenCalledTimes(1);

    hidden = true;
    act(() => { poll(); });
    act(() => { document.dispatchEvent(new Event("visibilitychange")); });
    await settled();
    expect(api.getEquivalenceMaintenanceStatus).toHaveBeenCalledTimes(1);

    hidden = false;
    act(() => { document.dispatchEvent(new Event("visibilitychange")); });
    await waitFor(() => expect(api.getEquivalenceMaintenanceStatus).toHaveBeenCalledTimes(2));
    await settled();
    act(() => { poll(); });
    await waitFor(() => expect(api.getEquivalenceMaintenanceStatus).toHaveBeenCalledTimes(3));
  });

  it("keeps empty discovery distinct from completed coverage", async () => {
    const api = fixture();
    vi.mocked(api.getEquivalenceMaintenanceStatus).mockResolvedValue({ ...status, window: undefined, equivalence: { completed: 0, pending: 0, failed: 0 } });
    render(<EquivalenceMaintenancePanel api={api} />);
    const coverage = await screen.findByRole("region", { name: "Evidence equivalence coverage" });
    expect(within(coverage).getByText("Discovery in progress")).toBeVisible();
    expect(within(coverage).getByText("Discovered Evidence records")).toBeVisible();
    expect(within(coverage).queryByRole("progressbar")).not.toBeInTheDocument();
    expect(screen.getByText("No maintenance window has opened.")).toBeVisible();
  });

  it("reports unavailable usage independently from work still in flight", async () => {
    render(<EquivalenceMaintenancePanel api={fixture()} />);
    const current = await screen.findByRole("region", { name: "Current equivalence window" });
    expect(within(current).getByText("Reported token totals exclude unavailable usage.")).toBeVisible();
    expect(within(current).queryByRole("progressbar")).not.toBeInTheDocument();
    const coverage = screen.getByRole("region", { name: "Evidence equivalence coverage" });
    expect(within(coverage).getByText("Active work")).toBeVisible();
    expect(within(coverage).getByText("Unfinished attempts")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Add allowance now" })).not.toBeInTheDocument();
  });

  it("blocks model commands when context capacity needs configuration and keeps pause available", async () => {
    const api = fixture();
    vi.mocked(api.getEquivalenceMaintenanceStatus).mockResolvedValue({ ...status, configuration_error: "configuration_invalid", window: undefined, pending_policy: { ...policy, context_window_tokens: 0 } });
    render(<EquivalenceMaintenancePanel api={api} />);
    expect(await screen.findByRole("alert")).toHaveTextContent("Model processing is blocked");
    expect(screen.getByText("Not configured")).toBeVisible();
    expect(screen.getByRole("button", { name: "Run bounded equivalence maintenance" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Retry failed equivalence work" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Pause equivalence maintenance" })).toBeEnabled();
  });

  it("retains historical allowance amounts without offering a grant action", async () => {
    const api = fixture();
    vi.mocked(api.listEquivalenceMaintenanceRuns).mockResolvedValue({ runs: [{ ...run, kind: "allowance", status: "completed", retryable: false, input_tokens: 1000, output_tokens: 2000 }] });
    render(<EquivalenceMaintenancePanel api={api} />);
    expect(await screen.findByText("Historical allowance")).toBeVisible();
    expect(screen.getByText("1,000 input / 2,000 output")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Add allowance now" })).not.toBeInTheDocument();
  });

  it("shows incomplete coverage, active policy, pending policy, and unknown usage", async () => {
    render(<EquivalenceMaintenancePanel api={fixture()} />);
    expect(await screen.findByText(/Coverage incomplete/)).toBeVisible();
    expect(screen.getByText(/Counts cover discovered records/)).toBeVisible();
    expect(screen.getByText(/configured-model/)).toBeVisible();
    expect(screen.getByText(/Reported token totals exclude unavailable usage/)).toBeVisible();
    expect(screen.getAllByText(/300,000 tokens per call/)).toHaveLength(2);
    expect(screen.getByText("provider_unavailable")).toBeVisible();
  });

  it("reuses the operation key after a command failure and keeps that error during refresh", async () => {
    const api = fixture();
    const command = vi.spyOn(api, "runEquivalenceMaintenance").mockRejectedValueOnce(new Error("accounting unavailable")).mockResolvedValueOnce(run);
    render(<EquivalenceMaintenancePanel api={api} />);
    fireEvent.click(await screen.findByRole("button", { name: "Run bounded equivalence maintenance" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("accounting unavailable");
    fireEvent.click(screen.getByRole("button", { name: "Refresh equivalence coverage" }));
    await waitFor(() => expect(api.getEquivalenceMaintenanceStatus).toHaveBeenCalledTimes(2));
    expect(screen.getByRole("alert")).toHaveTextContent("accounting unavailable");
    fireEvent.click(screen.getByRole("button", { name: "Run bounded equivalence maintenance" }));
    await screen.findByRole("status");
    expect(command.mock.calls[1][0]).toBe(command.mock.calls[0][0]);
    expect(command.mock.calls[0][1]).toBe(1);
  });

  it("offers retry only for the run that owns retryable failures", async () => {
    const api = fixture();
    const unrelated = { ...run, id: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", retryable: false, failure_code: "budget_deferred" };
    vi.mocked(api.listEquivalenceMaintenanceRuns).mockResolvedValue({ runs: [unrelated, { ...run, retry_scope: { equivalence: 2 },
      stages: ["equivalence"].map(stage => ({stage, failed: 2, calls: 1, input: 3, output: 1, missing: 0})) }] });
    const command = vi.spyOn(api, "runEquivalenceMaintenance").mockResolvedValue(run);
    render(<EquivalenceMaintenancePanel api={api} />);
    await screen.findByText("budget_deferred");
    const buttons = screen.getAllByRole("button", { name: "Retry failed equivalence work" });
    expect(buttons).toHaveLength(1);
    expect(screen.getByText("Eligible now · 2 equivalence. Up to 1 batch. Provider charges may apply.")).toBeTruthy();
    expect(command).not.toHaveBeenCalled();
    fireEvent.click(buttons[0]);
    await screen.findByRole("status");
    expect(command).toHaveBeenCalledWith(expect.any(String), 1, run.id);
  });

  it("keeps older run pages after polling and disables invalid batch limits", async () => {
    const api = fixture();
    const older = { ...run, id: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", failure_code: "lease_lost" };
    vi.mocked(api.listEquivalenceMaintenanceRuns).mockImplementation(async (cursor) => cursor ? { runs: [older] } : { runs: [run], next_cursor: run.id });
    render(<EquivalenceMaintenancePanel api={api} />);
    fireEvent.click(await screen.findByRole("button", { name: "Load older runs" }));
    await screen.findByText("lease_lost");
    fireEvent.click(screen.getByRole("button", { name: "Refresh equivalence coverage" }));
    await waitFor(() => expect(api.listEquivalenceMaintenanceRuns).toHaveBeenCalledTimes(4));
    expect(screen.getByText("lease_lost")).toBeVisible();
    fireEvent.change(screen.getByLabelText("Maximum batches"), { target: { value: "101" } });
    expect(screen.getByRole("button", { name: "Run bounded equivalence maintenance" })).toBeDisabled();
  });

  it.each(["command", "poll", "manual"])("refreshes older eligibility and pagination after %s", async (trigger) => {
    const api = fixture();
    const first = Array.from({ length: 50 }, (_, index) => ({ ...run, id: `${(index + 1).toString(16).padStart(8, "0")}-aaaa-4aaa-8aaa-aaaaaaaaaaaa`, retryable: false, failure_code: "" }));
    const older = { ...run, id: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb" };
    let changed = false;
    let poll: () => void = () => {};
    const interval = window.setInterval.bind(window);
    vi.spyOn(window, "setInterval").mockImplementation((callback, timeout, ...args) => {
      if (timeout === 10000) poll = callback as () => void;
      return interval(callback, timeout, ...args);
    });
    vi.mocked(api.listEquivalenceMaintenanceRuns).mockImplementation(async (cursor) => {
      if (!cursor) return { runs: changed ? [{ ...run, id: "cccccccc-cccc-4ccc-8ccc-cccccccccccc", retryable: false }, ...first.slice(0, 49)] : first, next_cursor: changed ? first[48].id : first[49].id };
      return { runs: changed ? [first[49], { ...older, retryable: false }] : [older] };
    });
    const command = vi.spyOn(api, "runEquivalenceMaintenance").mockImplementation(async () => { changed = true; return run; });
    render(<EquivalenceMaintenancePanel api={api} />);
    fireEvent.click(await screen.findByRole("button", { name: "Load older runs" }));
    const retry = await screen.findByRole("button", { name: "Retry failed equivalence work" });
    await waitFor(() => expect(screen.getByRole("button", { name: "Refresh equivalence coverage" })).toBeEnabled());
    if (trigger === "command") fireEvent.click(retry);
    else {
      changed = true;
      if (trigger === "manual") fireEvent.click(screen.getByRole("button", { name: "Refresh equivalence coverage" }));
      else await act(async () => poll());
    }
    await waitFor(() => expect(screen.queryByRole("button", { name: "Retry failed equivalence work" })).not.toBeInTheDocument());
    expect(screen.getByText("bbbbbbbb")).toBeVisible();
    expect(screen.getByText("cccccccc")).toBeVisible();
    expect(screen.getByText(first[49].id.slice(0, 8))).toBeVisible();
    expect(screen.getAllByRole("row").filter((row) => row.textContent?.includes("bbbbbbbb"))).toHaveLength(1);
    expect(screen.queryByRole("button", { name: "Load older runs" })).not.toBeInTheDocument();
    if (trigger === "command") expect(command).toHaveBeenCalledWith(expect.any(String), 1, older.id);
  });

  it("retains history and disables stale retries when an older-page refresh fails", async () => {
    const api = fixture();
    const older = { ...run, id: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb" };
    const oldest = { ...run, id: "cccccccc-cccc-4ccc-8ccc-cccccccccccc", retryable: false };
    let failure = false;
    let recovered = false;
    vi.mocked(api.listEquivalenceMaintenanceRuns).mockImplementation(async (cursor) => {
      if (!cursor) return { runs: [{ ...run, retryable: false }], next_cursor: run.id };
      if (cursor === older.id) return { runs: [oldest] };
      if (failure) throw new Error("older history unavailable");
      return { runs: [{ ...older, retryable: !recovered }], next_cursor: older.id };
    });
    render(<EquivalenceMaintenancePanel api={api} />);
    fireEvent.click(await screen.findByRole("button", { name: "Load older runs" }));
    await screen.findByRole("button", { name: "Retry failed equivalence work" });
    failure = true;
    fireEvent.click(screen.getByRole("button", { name: "Refresh equivalence coverage" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("older history unavailable");
    expect(screen.getByText("bbbbbbbb")).toBeVisible();
    expect(screen.getByRole("button", { name: "Retry failed equivalence work" })).toBeDisabled();
    fireEvent.click(screen.getByRole("button", { name: "Load older runs" }));
    await screen.findByText("cccccccc");
    expect(screen.getByRole("alert")).toHaveTextContent("older history unavailable");
    expect(screen.getByRole("button", { name: "Retry failed equivalence work" })).toBeDisabled();
    failure = false;
    recovered = true;
    fireEvent.click(screen.getByRole("button", { name: "Refresh equivalence coverage" }));
    await waitFor(() => expect(screen.queryByRole("button", { name: "Retry failed equivalence work" })).not.toBeInTheDocument());
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });

  it("coalesces polling during a loaded-page refresh", async () => {
    const api = fixture();
    const older = { ...run, id: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", retryable: false };
    let resolve!: (value: { runs: typeof run[] }) => void;
    const pending = new Promise<{ runs: typeof run[] }>((done) => { resolve = done; });
    let blocked = false;
    let poll: () => void = () => {};
    const interval = window.setInterval.bind(window);
    vi.spyOn(window, "setInterval").mockImplementation((callback, timeout, ...args) => {
      if (timeout === 10000) poll = callback as () => void;
      return interval(callback, timeout, ...args);
    });
    vi.mocked(api.listEquivalenceMaintenanceRuns).mockImplementation(async (cursor) => cursor ? blocked ? pending : { runs: [older] } : { runs: [run], next_cursor: run.id });
    render(<EquivalenceMaintenancePanel api={api} />);
    fireEvent.click(await screen.findByRole("button", { name: "Load older runs" }));
    await screen.findByText("bbbbbbbb");
    await waitFor(() => expect(screen.getByRole("button", { name: "Refresh equivalence coverage" })).toBeEnabled());
    blocked = true;
    fireEvent.click(screen.getByRole("button", { name: "Refresh equivalence coverage" }));
    await waitFor(() => expect(api.listEquivalenceMaintenanceRuns).toHaveBeenCalledTimes(4));
    act(() => { poll(); poll(); });
    expect(api.listEquivalenceMaintenanceRuns).toHaveBeenCalledTimes(4);
    expect(screen.getByRole("button", { name: "Refresh equivalence coverage" })).toBeDisabled();
    await act(async () => resolve({ runs: [older] }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Refresh equivalence coverage" })).toBeEnabled());
    expect(screen.getByText("bbbbbbbb")).toBeVisible();
  });

  it("saves operator policy through the configuration API and shows the saved values", async () => {
    const items = [
      { key: "EQUIVALENCE_MAINTENANCE_ENABLED", value: "false", effective_value: "false" },
      { key: "EQUIVALENCE_MAINTENANCE_CADENCE_HOURS", value: "12", effective_value: "12" },
      { key: "EQUIVALENCE_MAINTENANCE_MODEL", value: "", effective_value: policy.model },
      { key: "EQUIVALENCE_MAINTENANCE_CONTEXT_WINDOW_TOKENS", value: "", effective_value: "" },
    ].map((item) => ({ ...item, updated_at: status.observed_at }));
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.endsWith("/config/general")) return jsonResponse({ data: generalConfigSnapshot });
      if (url.endsWith("/config/equivalence-maintenance")) {
        const saved = init?.method === "PATCH"
          ? items.map((item) => ({ ...item, value: JSON.parse(String(init.body)).items.find((entry: { key: string }) => entry.key === item.key).value }))
          : items;
        return jsonResponse({ data: { update_time: status.observed_at, items: saved, effective: policy } });
      }
      if (url.endsWith("/equivalence-maintenance/status")) return jsonResponse({ data: status });
      if (url.endsWith("/equivalence-maintenance/runs?limit=50")) return jsonResponse({ data: { runs: [run] } });
      throw new Error(`Unexpected request ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);
    render(<EquivalenceMaintenanceConfigPanel api={new ControlApi("synthetic-control", "/control/api")} />);
    const enabled = await screen.findByLabelText("Enable equivalence maintenance");
    expect(enabled).not.toBeChecked();
    fireEvent.click(enabled);
    fireEvent.change(screen.getByLabelText("Equivalence cadence (hours)"), { target: { value: "24" } });
    fireEvent.change(screen.getByLabelText("Maintenance model"), { target: { value: "operator-model" } });
    fireEvent.change(screen.getByLabelText("Model context window (tokens)"), { target: { value: "262144" } });
    fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
    fireEvent.click(screen.getByRole("button", { name: "Save config" }));
    await screen.findByText("Changes saved");
    expect(enabled).toBeChecked();
    expect(screen.getByLabelText("Equivalence cadence (hours)")).toHaveValue("24");
    expect(screen.getByLabelText("Maintenance model")).toHaveValue("operator-model");
    const patch = fetchMock.mock.calls.find(([, init]) => init?.method === "PATCH");
    expect(patch?.[0]).toBe("/control/api/config/equivalence-maintenance");
    expect(JSON.parse(String(patch?.[1]?.body))).toEqual({ items: [
      { key: "EQUIVALENCE_MAINTENANCE_ENABLED", value: "true" },
      { key: "EQUIVALENCE_MAINTENANCE_CADENCE_HOURS", value: "24" },
      { key: "EQUIVALENCE_MAINTENANCE_MODEL", value: "operator-model" },
      { key: "EQUIVALENCE_MAINTENANCE_CONTEXT_WINDOW_TOKENS", value: "262144" },
    ] });
    expect(screen.getByText(/Policy changes apply at the next window/)).toBeVisible();
  });

  it.each([true, false])("pauses, resumes, and retries through distinct HTTP commands (randomUUID available: %s)", async (randomUUIDAvailable) => {
    if (!randomUUIDAvailable) vi.stubGlobal("crypto", { randomUUID: undefined });
    let paused = false;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.endsWith("/equivalence-maintenance/status")) return jsonResponse({ data: { ...status, paused } });
      if (url.endsWith("/equivalence-maintenance/runs?limit=50")) return jsonResponse({ data: { runs: [run] } });
      if (init?.method === "POST") {
        if (url.endsWith("/pause")) paused = true;
        else if (url.endsWith("/resume")) paused = false;
        else if (!url.endsWith(`/runs/${run.id}/retry`)) throw new Error(`Unexpected command ${url}`);
        return jsonResponse({ data: run });
      }
      throw new Error(`Unexpected request ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);
    render(<EquivalenceMaintenancePanel api={new ControlApi("synthetic-control", "/control/api")} />);
    fireEvent.click(await screen.findByRole("button", { name: "Pause equivalence maintenance" }));
    await screen.findByRole("button", { name: "Resume equivalence maintenance" });
    expect(screen.getByRole("status")).toHaveTextContent("Maintenance paused; dispatched work will finish.");
    expect(screen.getByRole("button", { name: "Run bounded equivalence maintenance" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Retry failed equivalence work" })).toBeDisabled();
    fireEvent.click(screen.getByRole("button", { name: "Resume equivalence maintenance" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Retry failed equivalence work" })).toBeEnabled());
    expect(screen.getByRole("status")).toHaveTextContent("Maintenance resumed.");
    fireEvent.change(screen.getByLabelText("Maximum batches"), { target: { value: "3" } });
    fireEvent.click(screen.getByRole("button", { name: "Retry failed equivalence work" }));
    await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent(`Run ${run.id.slice(0, 8)} accepted`));
    const commands = fetchMock.mock.calls.filter(([, init]) => init?.method === "POST");
    expect(commands.map(([url]) => url)).toEqual([
      "/control/api/equivalence-maintenance/pause", "/control/api/equivalence-maintenance/resume", `/control/api/equivalence-maintenance/runs/${run.id}/retry`,
    ]);
    const bodies = commands.map(([, init]) => JSON.parse(String(init?.body)));
    expect(bodies[2]).toEqual({ operation_key: expect.any(String), max_batches: 3 });
    expect(new Set(bodies.map((body) => body.operation_key)).size).toBe(3);
  });
  it("edits team limits with pagination, preserves failed drafts, and separates active from saved policy", async () => {
    const team = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
    const other = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb";
    let saved = { ...policy, max_concurrency: 3, team_max_concurrency: 2, team_concurrency_overrides: [] as Array<{team_id:string;max_concurrency:number}> };
    const active = { ...policy, max_concurrency: 3, team_max_concurrency: 1, team_concurrency_overrides: [] };
    let attempts = 0;
    const items = () => [
      { key: "EQUIVALENCE_MAINTENANCE_TEAM_MAX_CONCURRENCY", value: String(saved.team_max_concurrency), effective_value: String(saved.team_max_concurrency), updated_at: status.observed_at },
      { key: "EQUIVALENCE_MAINTENANCE_TEAM_OVERRIDES_JSON", value: JSON.stringify(saved.team_concurrency_overrides), effective_value: JSON.stringify(saved.team_concurrency_overrides), updated_at: status.observed_at },
    ];
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.endsWith("/config/equivalence-maintenance")) {
        if (init?.method === "PATCH") {
          if (++attempts === 1) return jsonResponse({ message: "save unavailable" }, 503);
          const values = JSON.parse(String(init.body)).items;
          saved = { ...saved, team_max_concurrency: Number(values.find((item:{key:string}) => item.key.endsWith("TEAM_MAX_CONCURRENCY"))?.value ?? saved.team_max_concurrency), team_concurrency_overrides: JSON.parse(values.find((item:{key:string}) => item.key.endsWith("OVERRIDES_JSON")).value) };
        }
        return jsonResponse({ data: { update_time: status.observed_at, items: items(), effective: saved } });
      }
      if (url.includes("/teams?")) {
        const offset = Number(new URL(url, "http://local").searchParams.get("offset"));
        return jsonResponse({ data: [{ id: offset ? other : team, name: offset ? "Other team" : "Parallel team" }], pagination: { offset, limit: 10, total: 11 } });
      }
      if (url.endsWith("/equivalence-maintenance/status")) return jsonResponse({ data: { ...status, pending_policy: saved, window: { ...status.window, policy: active } } });
      if (url.includes("/equivalence-maintenance/runs?")) return jsonResponse({ data: { runs: [] } });
      throw new Error(`Unexpected request ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);
    render(<EquivalenceMaintenanceConfigPanel api={new ControlApi("synthetic", "/control/api")} />);
    await screen.findByRole("option", { name: "Parallel team" });
    fireEvent.change(screen.getByLabelText("Team for override"), { target: { value: team } });
    expect(screen.getByText(/Current window limit: 1.*Saved next-window limit: 2/)).toBeVisible();
    fireEvent.change(screen.getByLabelText("Concurrency override"), { target: { value: "9" } });
    expect(screen.getByRole("button", { name: "Stage team override" })).toBeDisabled();
    fireEvent.change(screen.getByLabelText("Concurrency override"), { target: { value: "8" } });
    fireEvent.click(screen.getByRole("button", { name: "Stage team override" }));
    fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
    fireEvent.click(screen.getByRole("button", { name: "Save config" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("save unavailable");
    expect(screen.getByText(/Staged: 8/)).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
    fireEvent.click(screen.getByRole("button", { name: "Save config" }));
    await screen.findByText("Changes saved");
    fireEvent.click(screen.getByRole("button", { name: "Refresh equivalence coverage" }));
    await waitFor(() => expect(screen.getByText(/Staged: 8.*Saved: 8.*Current effective: 1.*Pending effective: 3/)).toBeVisible());
    fireEvent.click(screen.getByRole("button", { name: "Next teams" }));
    await screen.findByRole("option", { name: "Other team" });
    fireEvent.click(screen.getByRole("button", { name: "Use default for Parallel team" }));
    fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
    fireEvent.click(screen.getByRole("button", { name: "Save config" }));
    await waitFor(() => expect(attempts).toBe(3));
    expect(saved.team_concurrency_overrides).toEqual([]);
  });

});
