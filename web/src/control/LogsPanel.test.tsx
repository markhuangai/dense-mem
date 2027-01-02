import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";
import { ApiError, ControlApi } from "../api";
import { LogsPanel } from "./LogsPanel";

describe("LogsPanel", () => {
  it("shows the persisted-history warning for empty results and clears it on recovery", async () => {
    const listOperationLogs = vi.fn()
      .mockResolvedValueOnce({ data: [], pagination: { limit: 100, offset: 0, total: 0 }, recent_events_may_be_missing: true })
      .mockResolvedValueOnce({ data: [], pagination: { limit: 100, offset: 0, total: 0 } });
    render(<LogsPanel api={{ listOperationLogs } as unknown as ControlApi} teams={[]} />);
    expect(await screen.findByText("Recent events may be missing.")).toBeVisible();
    expect(listOperationLogs).toHaveBeenCalledWith(expect.objectContaining({ allow_persisted: true }), expect.any(AbortSignal));
    await userEvent.click(screen.getByRole("button", { name: "Refresh logs" }));
    await waitFor(() => expect(screen.queryByText("Recent events may be missing.")).not.toBeInTheDocument());
  });

  it("renders omitted and empty sources from the API without changing raw records", async () => {
    const common = { timestamp: "2026-08-18T01:05:00Z", severity: "INFO", severity_rank: 20, attrs: {} };
    const rows = [
      { ...common, id: "missing-source", message: "source omitted" },
      { ...common, id: "empty-source", message: "source empty", source: "" },
      { ...common, id: "recorded-source", message: "source recorded", source: "/app/dense-mem/internal/worker.go:42" },
    ];
    const fetcher = vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(JSON.stringify({
      data: rows, pagination: { limit: 100, offset: 0, total: rows.length },
    }), { status: 200 }));
    try {
      render(<LogsPanel api={new ControlApi("test-token")} teams={[]} />);
      await screen.findByText("source omitted");
      expect(screen.getAllByText("Not recorded")).toHaveLength(2);
      expect(screen.getByText("internal/worker.go:42")).toBeVisible();
      await userEvent.click(screen.getByRole("button", { name: "Inspect log source omitted" }));
      const raw = JSON.parse(screen.getByLabelText("Raw log body source omitted").textContent!);
      expect(raw).toMatchObject({ id: "missing-source", msg: "source omitted" });
      expect(raw).not.toHaveProperty("source");
    } finally {
      fetcher.mockRestore();
    }
  });

  it("offers every supported operation-log severity", async () => {
    const api = {
      listOperationLogs: vi.fn().mockResolvedValue({
        data: [],
        pagination: { limit: 100, offset: 0, total: 0 },
      }),
    } as unknown as ControlApi;

    render(<LogsPanel api={api} teams={[]} />);

    const severity = await screen.findByLabelText("Severity");
    for (const level of ["TRACE", "DEBUG", "INFO", "WARN", "ERROR", "FATAL"]) {
      expect(within(severity).getByRole("option", { name: level })).toBeInTheDocument();
    }
  });

  it("distinguishes fatal and trace log rows", async () => {
    const api = {
      listOperationLogs: vi.fn().mockResolvedValue({
        data: [
          {
            id: "fatal-log",
            timestamp: "2026-08-18T01:05:00Z",
            severity: "FATAL",
            severity_rank: 60,
            message: "fatal event",
            source: "worker",
            team_id: null,
            profile_id: null,
            correlation_id: "",
            error: "",
            attrs: {},
          },
          {
            id: "trace-log",
            timestamp: "2026-08-18T01:06:00Z",
            severity: "TRACE",
            severity_rank: 5,
            message: "trace event",
            source: "worker",
            team_id: null,
            profile_id: null,
            correlation_id: "",
            error: "",
            attrs: {},
          },
        ],
        pagination: { limit: 100, offset: 0, total: 2 },
      }),
    } as unknown as ControlApi;

    render(<LogsPanel api={api} teams={[]} />);

    const fatalRow = (await screen.findByText("fatal event")).closest("tr");
    const traceRow = screen.getByText("trace event").closest("tr");
    expect(fatalRow).not.toBeNull();
    expect(traceRow).not.toBeNull();
    expect(within(fatalRow as HTMLElement).getByText("FATAL")).toHaveClass("status-pill", "error");
    expect(within(traceRow as HTMLElement).getByText("TRACE")).toHaveClass("status-pill", "neutral");
  });

  it("keeps the next retry time in a full compact lifecycle summary", async () => {
    const api = {
      listOperationLogs: vi.fn().mockResolvedValue({
        data: [{
          id: "log-1",
          timestamp: "2026-08-18T01:05:00Z",
          severity: "WARN",
          severity_rank: 30,
          message: "submission_retry_scheduled",
          source: "worker",
          team_id: "team-1",
          profile_id: "owner-1",
          correlation_id: "corr-1",
          error: "",
          attrs: {
            reference_type: "submission",
            reference_id: "submission-1",
            stage: "assessment",
            reason_code: "provider_unavailable",
            from: "processing",
            to: "queued",
            attempts: 2,
            max_attempts: 5,
            next_attempt_at: "2026-08-18T01:06:00Z",
          },
        }],
        pagination: { limit: 100, offset: 0, total: 1 },
      }),
    } as unknown as ControlApi;

    render(<LogsPanel api={api} teams={[]} />);

    await userEvent.click(await screen.findByText("submission_retry_scheduled"));
    expect(await screen.findByText("2026-08-18T01:06:00Z")).toBeInTheDocument();
  });

  it("renders bounded worker failure context in the visible summary", async () => {
    const api = {
      listOperationLogs: vi.fn().mockResolvedValue({
        data: [{
          id: "log-2",
          timestamp: "2026-08-18T01:05:00Z",
          severity: "ERROR",
          severity_rank: 50,
          message: "active team worker failed",
          source: "worker",
          team_id: "team-1",
          profile_id: null,
          correlation_id: "",
          error: "semantic placement worker failed; submission_id=submission-1; stage=assessment; reason=assessor_provider_failed; class=timeout",
          attrs: {
            worker_kind: "semantic-placement",
            submission_id: "submission-1",
            failure_stage: "assessment",
            failure_reason_code: "assessor_provider_failed",
            failure_class: "timeout",
          },
        }],
        pagination: { limit: 100, offset: 0, total: 1 },
      }),
    } as unknown as ControlApi;

    render(<LogsPanel api={api} teams={[]} />);

    await userEvent.click(await screen.findByText("active team worker failed"));
    expect(await screen.findByText("submission-1", { exact: true })).toBeInTheDocument();
    expect(screen.getByText("assessor_provider_failed")).toBeInTheDocument();
    expect(screen.getByText("timeout")).toBeInTheDocument();
  });

  it("retains diagnostic metadata and expands the raw record", async () => {
    const user = userEvent.setup();
    const listOperationLogs = vi.fn().mockResolvedValue({
      data: [{
        id: "http-log",
        timestamp: "2026-08-18T01:05:00Z",
        severity: "INFO",
        severity_rank: 20,
        message: "http_request",
        source: "control",
        team_id: "team-1",
        profile_id: null,
        correlation_id: "corr-1",
        error: "",
        attrs: {
          method: "GET", uri: "/control/api/remember-invocations", status: 200,
          invocation_id: "invocation-1", request_hash: "hash-1", attempt_id: "attempt-1",
          classification: "replay", retryable: true, delivery_stage: "write_observed",
        },
      }],
      pagination: { limit: 100, offset: 0, total: 101 },
    });
    const api = { listOperationLogs } as unknown as ControlApi;

    render(<LogsPanel api={api} teams={[{ id: "team-1", name: "Staging", description: "", metadata: null, config: null, created_at: "", updated_at: "" }]} />);
    expect(await screen.findByText("GET /control/api/remember-invocations status 200")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Filters" }));
    for (const label of ["Request hash", "Invocation ID", "Attempt ID", "Call classification", "Retryable"]) {
      expect(screen.queryByLabelText(label)).toBeNull();
    }
    await user.type(screen.getByLabelText("Correlation ID"), "corr-1");
    await user.click(screen.getByRole("button", { name: "Apply filters" }));
    await waitFor(() => expect(listOperationLogs).toHaveBeenLastCalledWith(expect.objectContaining({ correlation_id: "corr-1" }), expect.any(AbortSignal)));
    const trigger = await screen.findByRole("button", { name: "Inspect log http_request" });
    trigger.focus();
    await user.keyboard("{Enter}");
    await user.click(screen.getByText("Raw log"));
    expect(screen.getByLabelText(/Raw log body/)).toHaveTextContent("delivery_stage");
    await user.keyboard("{Escape}");
    await waitFor(() => expect(trigger).toHaveFocus());
  });

  it("submits literal text explicitly and freezes time across pages", async () => {
    const listOperationLogs = vi.fn().mockResolvedValue({
      data: [{ id: "entry", message: "literal %_.*", severity: "INFO", timestamp: "2026-06-01T00:00:00Z" }],
      pagination: { offset: 0, limit: 100, total: 101 },
    });
    render(<LogsPanel api={{ listOperationLogs } as unknown as ControlApi} teams={[]} />);
    const input = screen.getByLabelText("Search log messages");
    await userEvent.type(input, "  %_.* ");
    expect(listOperationLogs).toHaveBeenCalledTimes(1);
    await userEvent.keyboard("{Enter}");
    const [query] = listOperationLogs.mock.calls[1];
    expect(query.message).toBe("%_.*");
    expect(Date.parse(query.to) - Date.parse(query.from)).toBe(3600000);
    expect(await screen.findByText("%_.*", { selector: "mark" })).toBeVisible();
    await userEvent.click(screen.getByRole("button", { name: "Next" }));
    expect(listOperationLogs.mock.calls[2][0]).toEqual({ ...query, offset: 100 });
    expect(listOperationLogs.mock.calls[1][1].aborted).toBe(true);
  });

  it("keeps the original event separate from its error and stage", async () => {
    const api = {
      listOperationLogs: vi.fn().mockResolvedValue({
        data: [{
          id: "equiv-log",
          timestamp: "2026-11-27T20:43:53Z",
          severity: "ERROR",
          severity_rank: 40,
          message: "evidence_equivalence.batch_completed",
          source: "internal/equivalence/equivalence_maintenance.go:57",
          team_id: "team-1",
          profile_id: null,
          correlation_id: "",
          error: "equivalence maintenance failed: accounting_unavailable",
          attrs: { stage: "equivalence", failure_code: "accounting_unavailable" },
        }],
        pagination: { limit: 100, offset: 0, total: 1 },
      }),
    } as unknown as ControlApi;

    render(<LogsPanel api={api} teams={[]} />);
    await userEvent.click(await screen.findByText("evidence_equivalence.batch_completed"));
    const drawer = await screen.findByRole("dialog", { name: "Event details" });
    expect(drawer).toHaveTextContent("equivalence maintenance failed: accounting_unavailable");
    expect(within(drawer).getByText("equivalence")).toBeVisible();
  });
});

const entry = {id:"first", message:"first message", timestamp:"2026-12-01T18:00:00Z",severity:"INFO"};
const firstPage = {data:[entry],pagination:{total:2,limit:1,offset:0}};
const secondPage = {data:[{...entry,id:"second",message:"second message"}],pagination:{total:2,limit:1,offset:1}};

it("ignores stale responses and offers a smaller time range on timeout", async () => {
  let resolve!: (value: typeof firstPage) => void;
  const listOperationLogs = vi.fn().mockReturnValueOnce(new Promise(done => {resolve=done;}))
    .mockRejectedValueOnce(new ApiError(503, "service unavailable", undefined, "operation_log_search_timeout"))
    .mockResolvedValueOnce({data:[], pagination:{total:0,limit:100,offset:0}})
    .mockResolvedValue(secondPage);
  render(<LogsPanel api={{listOperationLogs} as unknown as ControlApi} teams={[]} />);
  await userEvent.type(screen.getByLabelText("Search log messages"), "message{Enter}");
  await userEvent.click(await screen.findByRole("button", {name:"Search last 15 minutes"}));
  const query = listOperationLogs.mock.calls[2][0];
  expect(Date.parse(query.to)-Date.parse(query.from)).toBe(900000);
  expect(query.message).toBe("message");
  await userEvent.click(await screen.findByRole("button",{name:"Clear filters"}));
  resolve(firstPage);
  await screen.findByText("second message");
  expect(screen.queryByText("first message")).toBeNull();
});

it("steps across a page boundary and restores focus on the new row", async () => {
  const listOperationLogs = vi.fn().mockResolvedValueOnce(firstPage).mockResolvedValue(secondPage);
  render(<LogsPanel api={{listOperationLogs} as unknown as ControlApi} teams={[]} />);
  await userEvent.click(await screen.findByText("first message"));
  await userEvent.click(within(screen.getByRole("dialog")).getByRole("button",{name:"Next"}));
  await waitFor(() => expect(screen.getByRole("dialog")).toHaveTextContent("second message"));
  expect(listOperationLogs.mock.calls[1][0].offset).toBe(1);
  await userEvent.keyboard("{Escape}");
  await waitFor(() => expect(screen.getByRole("button",{name:"Inspect log second message"})).toHaveFocus());
});

it.each([undefined,"removed-team"])("scopes history by the record and restores the original investigation for %s",async team_id => {
  const record = {...entry,team_id,correlation_id:"request-a"};
  const listOperationLogs = vi.fn().mockResolvedValue({...firstPage,data:[record]});
  const api = {listOperationLogs} as unknown as ControlApi;
  const onScope = vi.fn();
  const view=render(<LogsPanel api={api} teams={[]} initialQuery={{team_id,invocation_id:"call"}} onScope={onScope}/>);
  await userEvent.type(screen.getByLabelText("Search log messages"),"unfinished");
  await userEvent.click(await screen.findByText("first message"));
  expect(screen.getByRole("dialog")).toHaveTextContent(team_id ? "This team":"Service-wide");
  expect(listOperationLogs.mock.calls.at(-1)?.[0]).toMatchObject({correlation_id:"request-a",team_id,invocation_id:"call",limit:5});
  await userEvent.click(screen.getByRole("button",{name:"View related logs"}));
  const [scope,restore]=onScope.mock.calls[0];
  expect(scope).toEqual({team_id,correlation_id:"request-a",invocation_id:"call"});
  view.rerender(<LogsPanel key="linked" api={api} teams={[]} initialQuery={scope} canReturn/>);
  const back = vi.spyOn(window.history,"back").mockImplementation(()=>{});
  await userEvent.click(screen.getByRole("button",{name:"Back to results"}));
  expect(back).toHaveBeenCalled();
  back.mockRestore();
  view.rerender(<LogsPanel key="original" api={api} teams={[]} restore={restore}/>);
  expect(screen.getByLabelText("Search log messages")).toHaveValue("unfinished");
  await waitFor(()=>expect(screen.getByRole("button",{name:"Inspect log first message"})).toHaveFocus());
  if(team_id) expect(screen.getByLabelText("Team")).toHaveValue(team_id);
});
