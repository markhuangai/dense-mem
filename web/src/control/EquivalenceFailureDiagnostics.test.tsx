import { fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ControlApi, OperationLog } from "../api";
import { EquivalenceFailureDiagnostics, reconstructEquivalenceExchanges } from "./EquivalenceFailureDiagnostics";

const { createHash, webcrypto } = await vi.importActual<{
  createHash(algorithm: "sha256"): { update(value: string): { digest(encoding: "hex"): string } };
  webcrypto: Crypto;
}>("node:crypto");

beforeEach(() => vi.stubGlobal("crypto", webcrypto));
afterEach(() => vi.unstubAllGlobals());

function fixture() {
  const base: OperationLog = { id: "manifest", timestamp: "2026-11-02T22:00:00Z", severity: "DEBUG", severity_rank: 10, message: "equivalence_failure_capture", team_id: "team-a", profile_id: null, correlation_id: "", error: "", attrs: { record_count: 3, exchange_count: 1, attempt_id: "capture", reference_id: "run", assessment_id: "assessment", batch_id: "batch", failure_code: "provider_response_invalid", attempts: [{ validation: { code: "item_locked_classification" } }] } };
  const request = ` {"secret":"ordinary admitted fact", "messages":["original context α😀"]} `;
  const response = ` {"choices":[{"message":{"content":"malformed response"}}]} `;
  const chunks = [request.slice(0, 20), request.slice(20), response];
  const rows: OperationLog[] = chunks.map((body, index) => ({ ...base, id: `payload-${index}`, message: "equivalence_failure_payload", attrs: { ...base.attrs, exchange: 0, direction: index === 2 ? "response" : "request", component: "assessor", model: "configured-model", status_code: 200, capture_state: "captured", payload_chunk: { index: index === 2 ? 0 : index, count: index === 2 ? 1 : 2, body, state: "captured", sha256: createHash("sha256").update(index === 2 ? response : request).digest("hex") } } }));
  return { manifest: base, rows, request, response };
}

describe("Equivalence failure exchanges", () => {
  it("reconstructs and verifies complete bodies regardless of row ordering", async () => {
    const f = fixture();
    const exchanges = await reconstructEquivalenceExchanges(f.manifest, [...f.rows].reverse());
    expect(exchanges[0].request.body).toBe(f.request);
    expect(exchanges[0].response.body).toBe(f.response);
  });

  it.each([undefined, {}])("verifies bodies and rejects corruption without browser WebCrypto (%j)", async (crypto) => {
    vi.stubGlobal("crypto", crypto);
    const f = fixture();
    const exchanges = await reconstructEquivalenceExchanges(f.manifest, [...f.rows].reverse());
    expect(exchanges[0].request.body).toBe(f.request);
    expect(exchanges[0].response.body).toBe(f.response);
    const altered = structuredClone(f.rows);
    (altered[0].attrs!.payload_chunk as { body: string }).body += "changed";
    await expect(reconstructEquivalenceExchanges(f.manifest, altered)).rejects.toThrow("integrity verification failed");
  });

  it("rejects missing, duplicate, altered and cross-team capture rows", async () => {
    const f = fixture();
    await expect(reconstructEquivalenceExchanges(f.manifest, f.rows.slice(1))).rejects.toThrow("incomplete or expired");
    await expect(reconstructEquivalenceExchanges(f.manifest, [f.rows[0], f.rows[0], f.rows[2]])).rejects.toThrow("missing or inconsistent");
    const altered = structuredClone(f.rows);
    (altered[0].attrs!.payload_chunk as { body: string }).body += "changed";
    await expect(reconstructEquivalenceExchanges(f.manifest, altered)).rejects.toThrow("integrity verification failed");
    await expect(reconstructEquivalenceExchanges(f.manifest, f.rows.map((row) => ({ ...row, team_id: "team-b" })))).rejects.toThrow("identity does not match");
  });

  it.each([{ reason: 2, state: "over_budget", message: "The body exceeded the diagnostic capture budget." }, { reason: 6, state: "unavailable", message: "Capture state: unavailable." }])("preserves and displays capture reason $reason", async ({ reason, state, message }) => {
    const f = fixture();
    const rows = f.rows.map((row, index) => index === 2 ? { ...row, attrs: { ...row.attrs, payload_chunk: { index: 0, count: 1, body: "", state: "unavailable", reason } } } : row);
    const exchanges = await reconstructEquivalenceExchanges(f.manifest, rows);
    expect(exchanges[0].response).toEqual({ body: "", state, reason: `credential_protection_${reason}` });
    const api = { listOperationLogs: vi.fn().mockImplementation((query) => Promise.resolve(query.event === "equivalence_failure_capture" ? { data: [f.manifest], pagination: { total: 1 } } : { data: rows, pagination: { total: 3 } })) } as unknown as ControlApi;
    render(<EquivalenceFailureDiagnostics api={api} runId="run" />);
    fireEvent.click(await screen.findByRole("button", { name: "View failed assessment assessme" }));
    expect(await screen.findByText(new RegExp(message.replaceAll(".", "\\.")))).toHaveTextContent(`credential_protection_${reason}`);
  });

  it("displays a failure's request, raw response and validation diagnostics on demand", async () => {
    const f = fixture();
    const api = { listOperationLogs: vi.fn().mockImplementation((query) => Promise.resolve(query.event === "equivalence_failure_capture" ? { data: [f.manifest], pagination: { total: 1 } } : { data: f.rows, pagination: { total: 3 } })) } as unknown as ControlApi;
    render(<EquivalenceFailureDiagnostics api={api} runId="run" />);
    expect(screen.queryByText(f.request)).not.toBeInTheDocument();
    fireEvent.click(await screen.findByRole("button", { name: "View failed assessment assessme" }));
    expect(await screen.findByText(f.request.trim(), { exact: false })).toBeVisible();
    expect(screen.getByText(f.response.trim(), { exact: false })).toBeVisible();
    expect(screen.getByText(/item_locked_classification/)).toBeInTheDocument();
    expect(api.listOperationLogs).toHaveBeenLastCalledWith(expect.objectContaining({ team_id: "team-a", attempt_id: "capture", reference_id: "run" }));
  });

  it("reports expired captures instead of displaying an empty successful response", async () => {
    const f = fixture();
    const api = { listOperationLogs: vi.fn().mockImplementation((query) => Promise.resolve(query.event === "equivalence_failure_capture" ? { data: [f.manifest], pagination: { total: 1 } } : { data: [], pagination: { total: 0 } })) } as unknown as ControlApi;
    render(<EquivalenceFailureDiagnostics api={api} runId="run" />);
    fireEvent.click(await screen.findByRole("button", { name: "View failed assessment assessme" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("incomplete or expired");
    expect(screen.queryByText("AI response")).not.toBeInTheDocument();
  });

  it("reconstructs multi-item batch captures with more than 3 exchanges and displays stage errors", async () => {
    const base: OperationLog = { id: "manifest-5", timestamp: "2026-11-27T20:00:00Z", severity: "DEBUG", severity_rank: 10, message: "equivalence_failure_capture", team_id: "team-a", profile_id: null, correlation_id: "", error: "", attrs: { record_count: 10, exchange_count: 5, attempt_id: "capture-5", reference_id: "run", assessment_id: "", batch_id: "batch1234", stage: "equivalence", failure_code: "accounting_unavailable", error: "equivalence maintenance accounting unavailable: timeout", attempts: [] } };
    const rows: OperationLog[] = [];
    for (let i = 0; i < 5; i += 1) {
      const req = `{"item":${i}}`;
      const res = `{"ok":false,"item":${i}}`;
      rows.push(
        { ...base, id: `req-${i}`, message: "equivalence_failure_payload", attrs: { ...base.attrs, exchange: i, direction: "request", component: "equivalence", model: "configured-model", status_code: 200, capture_state: "captured", payload_chunk: { index: 0, count: 1, body: req, state: "captured", sha256: createHash("sha256").update(req).digest("hex") } } },
        { ...base, id: `res-${i}`, message: "equivalence_failure_payload", attrs: { ...base.attrs, exchange: i, direction: "response", component: "equivalence", model: "configured-model", status_code: 500, capture_state: "captured", payload_chunk: { index: 0, count: 1, body: res, state: "captured", sha256: createHash("sha256").update(res).digest("hex") } } },
      );
    }
    const exchanges = await reconstructEquivalenceExchanges(base, rows);
    expect(exchanges).toHaveLength(5);
    expect(exchanges[4].response.body).toBe(`{"ok":false,"item":4}`);

    const noExchangeManifest: OperationLog = { ...base, id: "manifest-0", attrs: { ...base.attrs, record_count: 0, exchange_count: 0 } };
    const api = { listOperationLogs: vi.fn().mockResolvedValue({ data: [noExchangeManifest], pagination: { total: 1 } }) } as unknown as ControlApi;
    render(<EquivalenceFailureDiagnostics api={api} runId="run" />);
    expect(await screen.findByText(/accounting_unavailable · equivalence · team-a/)).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "View failed assessment batch123" }));
    expect(await screen.findByText(/Stage equivalence · Assessment unavailable · Batch batch1234/)).toBeVisible();
    expect(screen.getByText("equivalence maintenance accounting unavailable: timeout")).toBeVisible();
    expect(screen.getByText("No provider exchanges were captured for this failed operation.")).toBeVisible();
  });
});
