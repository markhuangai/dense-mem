import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ControlApi, type TransferHistoryEntry, type TransferHostCheck, type TransferJob, type TransferPairing, type TransferPrivacyOperation, type TransferReview } from "../api";
import { PortalEnvironment } from "../ui/navigation";
import { TeamTransferPanel } from "./TeamTransferPanel";

const sourceIdentity = { id: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", signing_key: { kty: "OKP", crv: "Ed25519", x: "source-public" }, encryption_key: { kty: "EC", crv: "P-256", x: "source-public-x", y: "source-public-y" }, fingerprint: "source-public-fingerprint" };
const destinationIdentity = { ...sourceIdentity, id: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", fingerprint: "destination-public-fingerprint" };
const pairing: TransferPairing = {
  request: { protocol: "dense-mem.instance-transfer.v1", id: "11111111-1111-4111-8111-111111111111", destination: destinationIdentity, source_base: "https://source.example/memory", challenge: "public-challenge", purpose: "preview", expires_at: future(5) },
  direction: "destination", choices: [], verified: false, revoked: false, expires_at: future(1440),
};
const review: TransferReview = {
  id: "22222222-2222-4222-8222-222222222222", pairing_id: pairing.request.id, choice: "opaque-one", source: sourceIdentity, destination: destinationIdentity,
  inventory: { team_name: "Source research", categories: [{ name: "canonical_evidence", rows: 12, bytes: 452 }], rows: 12, bytes: 452, source_staging_bytes: 875, retention_days: 30,
    search: { provider: "fixture", model: "embed-model", dimensions: 4, requires_rebuild: true, shared_documents: 2, private_documents: 4, topic_documents: 1, input_bytes: 452,
      input_tokens: 113, token_estimate_method: "cl100k_base", estimated_cost: null, cost_currency: "", unpriced_reason: "No embedding price is configured on B.",
      disclosure: "Private text will be sent to B's configured provider only after separate consent." },
    exclusions: ["Sessions and OAuth consent stay local."], },
  destination_name: "Source research", destination_staging_bytes: 943, mappings: [], findings: [{ code: "disabled_sso", level: "warning", message: "Some imported SSO access stays disabled.", remedy: "Configure the provider on B." }],
  status: "needs_acknowledgement", version: "opaque-review-version", expires_at: future(10),
};

beforeEach(() => { vi.restoreAllMocks(); document.cookie = "dense_mem_control_csrf=transfer-test-csrf; path=/"; });
afterEach(() => { vi.useRealTimers(); document.cookie = "dense_mem_control_csrf=; max-age=0; path=/"; });

it.each([0, 1, 2])("requires manual selection for %s approved choices and keeps preview read-only", async (count) => {
  const traffic = setup(count);
  await connectAndPin();
  expect(screen.getByLabelText("Source team")).toHaveValue("");
  expect(screen.getByRole("button", { name: "Check compatibility" })).toBeDisabled();
  expect(screen.queryByRole("button", { name: "Confirm and start import" })).not.toBeInTheDocument();
  expect(traffic.filter((call) => ["preview", "confirm", "pause", "rebuild", "resume"].includes(call.action))).toEqual([]);
  expect(traffic.every((call) => call.options.credentials === "include" && call.options.cache === "no-store")).toBe(true);
  for (const call of traffic) {
    expect(call.options.headers).not.toHaveProperty("Authorization");
    expect(call.options.headers).toHaveProperty("X-Dense-Mem-Control-CSRF", "transfer-test-csrf");
  }
  if (!count) expect(screen.getByText(/A has approved no teams/)).toBeVisible();
});

it("requires the current compatibility result, every warning and complete scope before a separate confirmation", async () => {
  const traffic = setup(); await connectAndPin(); await checkCompatibility();
  expect(screen.getByRole("region", { name: "Will move" })).toHaveTextContent("12 rows");
  expect(screen.getByRole("region", { name: "Will move" })).toHaveTextContent("875 bytes on A and 943 bytes on B");
  expect(screen.getByRole("region", { name: "Will stay on each host" })).toHaveTextContent("Sessions and OAuth consent stay local.");
  const attention = screen.getByRole("region", { name: "Needs attention" });
  expect(attention).toHaveTextContent("Search estimates are preliminary");
  expect(attention).toHaveTextContent("Estimated cost is Unknown. No embedding price is configured on B.");
  expect(attention).toHaveTextContent("113 tokens using cl100k_base. Provider billing may differ.");
  expectRebuildWarning(attention);
  const start = screen.getByRole("button", { name: "Confirm and start import" });
  expect(start).toBeDisabled();
  await userEvent.click(screen.getByRole("checkbox", { name: "I accept the displayed compatibility result." }));
  await userEvent.click(screen.getByRole("checkbox", { name: /I confirm the complete move/ }));
  expect(start).toBeDisabled();
  await userEvent.click(screen.getByRole("checkbox", { name: /I acknowledge: Some imported SSO/ }));
  await userEvent.click(start);
  expect(traffic.some((call) => call.action === "confirm")).toBe(false);
  const dialog = screen.getByRole("alertdialog");
  expect(dialog).toHaveTextContent("Source research");
  await userEvent.click(within(dialog).getByRole("button", { name: "Confirm and start import" }));
  await screen.findByRole("region", { name: "Transfer progress" });
  const confirmations = traffic.filter((call) => call.action === "confirm"); expect(confirmations).toHaveLength(1);
  expect(confirmations[0].body).toMatchObject({ review_id: review.id, version: review.version, compatibility_accepted: true, scope_accepted: true, warnings: ["disabled_sso"] });
  expect(traffic.filter((call) => ["pause", "rebuild", "release"].includes(call.action))).toHaveLength(0);
});

it("clears a reviewed version and every acceptance when the destination name changes", async () => {
  const traffic = setup(); await connectAndPin(); await checkCompatibility();
  await userEvent.click(screen.getByRole("checkbox", { name: "I accept the displayed compatibility result." }));
  await userEvent.type(screen.getByLabelText("Destination team name"), " renamed");
  expect(screen.queryByRole("region", { name: "Transfer review" })).not.toBeInTheDocument();
  await userEvent.click(screen.getByRole("button", { name: "Check compatibility" }));
  await screen.findByRole("region", { name: "Transfer review" });
  expect(screen.getByRole("checkbox", { name: "I accept the displayed compatibility result." })).not.toBeChecked();
  expect(screen.getByRole("checkbox", { name: /I confirm the complete move/ })).not.toBeChecked();
  expect(screen.getByRole("checkbox", { name: /I acknowledge/ })).not.toBeChecked();
  expect(traffic.filter((call) => call.action === "preview").at(-1)?.body).toHaveProperty("destination_name", "Source research renamed");
  expect(traffic.some((call) => call.action === "confirm")).toBe(false);
});

it("keeps blocked and expired reviews from creating a job", async () => {
  setup(1, { ...review, status: "blocked", findings: [{ code: "collision", level: "blocked", message: "An identifier is already in use.", remedy: "Resolve the collision." }], expires_at: new Date(Date.now() - 1000).toISOString() });
  await connectAndPin(); await checkCompatibility();
  expect(screen.getByRole("button", { name: "Confirm and start import" })).toBeDisabled();
  expect(screen.getByText(/This review has expired/)).toBeVisible();
  expect(screen.queryByRole("checkbox", { name: /I accept/ })).not.toBeInTheDocument();
});

it("can discard preview authorization without starting a move", async () => {
  const traffic = setup(); await connectAndPin();
  await userEvent.click(screen.getByRole("button", { name: "Discard preview" }));
  await screen.findByText(/Preview discarded and its authorization revoked/);
  expect(traffic.find((call) => call.action === "revoke-pairing")?.body).toEqual({ pairing_id: pairing.request.id });
  expect(traffic.some((call) => ["confirm", "pause", "rebuild"].includes(call.action))).toBe(false);
  expect(screen.queryByLabelText("Source team")).not.toBeInTheDocument();
});

it("retries a lost confirmation response with the same logical operation", async () => {
  const traffic = setup(); await connectAndPin(); await checkCompatibility();
  const original = vi.mocked(fetch).getMockImplementation()!;
  let failed = false;
  vi.mocked(fetch).mockImplementation(async (url, options) => {
    if (String(url).endsWith("/confirm") && !failed) {
      failed = true;
      traffic.push({ action: "confirm", body: JSON.parse(String(options?.body)), options: options! });
      return new Response(JSON.stringify({ message: "service unavailable", correlation_id: "55555555-5555-4555-8555-555555555555" }), { status: 503 });
    }
    return original(url, options);
  });
  await userEvent.click(screen.getByRole("checkbox", { name: "I accept the displayed compatibility result." }));
  await userEvent.click(screen.getByRole("checkbox", { name: /I acknowledge:/ }));
  await userEvent.click(screen.getByRole("checkbox", { name: /I confirm the complete move/ }));
  for (let attempt = 0; attempt < 2; attempt += 1) {
    await userEvent.click(screen.getByRole("button", { name: "Confirm and start import" }));
    await userEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Confirm and start import" }));
    if (!attempt) {
      const failure = await screen.findByRole("alert");
      expect(failure).toHaveTextContent("Check the transfer status before trying again.");
      expect(failure).toHaveTextContent("Correlation ID 55555555-5555-4555-8555-555555555555");
    }
  }
  await screen.findByRole("region", { name: "Transfer progress" });
  const confirmations = traffic.filter((call) => call.action === "confirm");
  expect(confirmations).toHaveLength(2);
  expect(confirmations[0].body.operation_id).toBe(confirmations[1].body.operation_id);
  expect(confirmations[0].body.version).toBe(confirmations[1].body.version);
});

it("shows a safe action and correlation reference when background refresh loses authorization", async () => {
  setup(1, review, [], { list: new Response(JSON.stringify({
    message: "invalid control portal credentials", correlation_id: "77777777-7777-4777-8777-777777777777",
  }), { status: 401 }) });
  await userEvent.click(screen.getByRole("button", { name: /^Transfers/ }));
  const failure = await screen.findByRole("alert");
  expect(failure).toHaveTextContent("Status unavailable");
  expect(failure).toHaveTextContent("Sign in again and verify administrator access");
  expect(failure).toHaveTextContent("Correlation ID 77777777-7777-4777-8777-777777777777");
  expect(screen.queryByText("No confirmed transfers.")).toBeNull();
});

it("discloses the reviewed provider, irreversible effects and unknown charges again at the separate rebuild decision", async () => {
  const waiting = job({ phase: "awaiting_rebuild_approval", rebuild_review: {
    version: "separate-rebuild-consent", search: { ...review.inventory.search, model: "B-model", input_tokens: 45 },
    unpriced_reason: "B has no rate for this deployment.", unknown_batches: 1, completed_results_to_rebuild: 0, contract_changed: false,
  } });
  const traffic = setup(1, review, [waiting], { rebuild: { ...waiting, phase: "rebuilding" } });
  await openTransfer(waiting);
  const details = screen.getByRole("region", { name: "Search rebuild review" });
  expect(details).toHaveTextContent("45 tokens using cl100k_base");
  expect(details).toHaveTextContent("Estimated cost is Unknown. B has no rate for this deployment.");
  expect(details).toHaveTextContent("uncertain charges");
  expectRebuildWarning(details);
  await userEvent.click(screen.getByRole("button", { name: "Rebuild search" }));
  const dialog = screen.getByRole("alertdialog");
  expect(dialog).toHaveTextContent("fixture using B-model");
  expect(dialog).toHaveTextContent("Estimated cost is Unknown");
  expectRebuildWarning(dialog);
  expect(traffic.some((call) => call.action === "rebuild")).toBe(false);
  await userEvent.click(within(dialog).getByRole("button", { name: "Rebuild search" }));
  await screen.findByText("Rebuilding search");
  expect(traffic.filter((call) => call.action === "rebuild").map((call) => call.body)).toEqual([
    { job_id: waiting.id, version: "separate-rebuild-consent" },
  ]);
});

it("stops a declined rebuild without granting provider permission or reopening A", async () => {
  const waiting = job({ phase: "awaiting_rebuild_approval", rebuild_review: { version: "separate-rebuild-consent", search: { ...review.inventory.search, model: "B-model", estimated_cost: 0.12, cost_currency: "USD", unpriced_reason: "" }, unpriced_reason: "", unknown_batches: 0, completed_results_to_rebuild: 3, contract_changed: true } });
  const traffic = setup(1, review, [waiting]);
  await userEvent.click(await screen.findByRole("button", { name: "Transfers (1)" }));
  await userEvent.selectOptions(screen.getByLabelText("Transfer", { exact: true }), waiting.id);
  expect(screen.getByRole("region", { name: "Search rebuild review" })).toHaveTextContent("B-model");
  expect(screen.getByRole("region", { name: "Search rebuild review" })).toHaveTextContent("0.120000 USD");
  expect(screen.getByRole("region", { name: "Search rebuild review" })).toHaveTextContent("3 previously completed results");
  await userEvent.click(screen.getByRole("button", { name: "Decline rebuild" }));
  expect(screen.getByRole("alertdialog")).toHaveTextContent("A stays paused");
  await userEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Cancel transfer" }));
  await waitFor(() => expect(traffic.find((call) => call.action === "cancel")?.body).toEqual({ job_id: waiting.id }));
  expect(traffic.some((call) => call.action === "rebuild" || call.action === "release")).toBe(false);
});

it("rejects malformed pasted pairing data locally and authorizes only explicitly checked source teams", async () => {
  const traffic = setup();
  await userEvent.click(screen.getByRole("button", { name: "Allow preview" }));
  const input = screen.getByLabelText("Public pairing request from B");
  fireEvent.change(input, { target: { value: JSON.stringify({ destination: {}, source_base: "x", expires_at: "bad-date" }) } });
  expect(screen.getByRole("button", { name: "Authorize preview only" })).toBeDisabled();
  fireEvent.change(input, { target: { value: JSON.stringify(pairing.request) } });
  expect(screen.getByRole("checkbox", { name: "Local team" })).not.toBeChecked();
  await userEvent.click(screen.getByRole("checkbox", { name: /I compared B's fingerprint/ }));
  await userEvent.click(screen.getByRole("checkbox", { name: /I understand that B's administrators/ }));
  await userEvent.click(screen.getByRole("button", { name: "Authorize preview only" }));
  await screen.findByRole("region", { name: "Preview authorization" });
  expect(traffic.find((call) => call.action === "allow-preview")?.body).toMatchObject({ team_ids: [] });
  expect(traffic.some((call) => ["confirm", "pause"].includes(call.action))).toBe(false);
});

it.each(["destination", "source"] as const)("shows durable progress and a manual resume for the existing %s job", async (direction) => {
  const interrupted = job({ direction, phase: "interrupted", verified_parts: 2, verified_bytes: 345, attempts: 10, next_attempt_at: future(1), last_reason: "incomplete_response" });
  const resumed = { ...interrupted, phase: direction === "source" ? "snapshotting" : "downloading" };
  const traffic = setup(1, review, [interrupted], { resume: resumed });
  await userEvent.click(await screen.findByRole("button", { name: "Transfers (1)" }));
  await userEvent.selectOptions(screen.getByLabelText("Transfer", { exact: true }), interrupted.id);
  expect(screen.getByText("Connection interrupted")).toBeVisible();
  expect(screen.getByText(/2 verified parts/)).toHaveTextContent("345 bytes verified");
  expect(screen.getByText(/Next retry:/)).toBeVisible();
  await userEvent.click(screen.getByRole("button", { name: "Resume" }));
  await userEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Resume" }));
  await waitFor(() => expect(traffic.find((call) => call.action === "resume")?.body).toEqual({ job_id: interrupted.id }));
  await waitFor(() => expect(screen.queryByRole("button", { name: "Resume" })).toBeNull());
});

it("offers a first rebuild review after contract drift without starting provider work", async () => {
  const blocked = job({ phase: "needs_attention", last_reason: "review_changed", rebuild_review: undefined, prepared: true });
  const refreshed = { ...blocked, phase: "awaiting_rebuild_approval", rebuild_review: {
    version: "first-rebuild-review", search: { ...review.inventory.search, model: "replacement-model" },
    unpriced_reason: "No configured price", unknown_batches: 0, completed_results_to_rebuild: 0, contract_changed: true,
  } };
  const traffic = setup(1, review, [blocked], { "refresh-rebuild-review": refreshed });
  await openTransfer(blocked);
  expect(screen.queryByRole("button", { name: "Rebuild search" })).toBeNull();
  await userEvent.click(screen.getByRole("button", { name: "Refresh search rebuild review" }));
  const details = await screen.findByRole("region", { name: "Search rebuild review" });
  expect(details).toHaveTextContent("replacement-model");
  expectRebuildWarning(details);
  expect(screen.getByRole("button", { name: "Rebuild search" })).toBeEnabled();
  expect(screen.queryByRole("button", { name: "Decline rebuild" })).toBeNull();
  expect(traffic.filter((call) => call.action === "refresh-rebuild-review").map((call) => call.body)).toEqual([{ job_id: blocked.id }]);
  expect(traffic.some((call) => ["rebuild", "resume", "release"].includes(call.action))).toBe(false);
});

it.each(["awaiting_handoff", "interrupted", "rebuilding"])("keeps cancellation on A while B retains prepared custody in %s", async (phase) => {
  const prepared = job({ phase, prepared: true });
  const traffic = setup(1, review, [prepared]);
  await openTransfer(prepared);
  expect(screen.getByText(/Cancel on A before handoff/)).toBeVisible();
  expect(screen.queryByRole("button", { name: "Stop importing" })).toBeNull();
  expect(traffic.some((call) => call.action === "cancel")).toBe(false);
});

it.each([
  { phase: "needs_attention", last_reason: "integrity_failed" },
  { phase: "needs_attention", last_reason: "authorization_expired" },
  { phase: "released", last_reason: "review_changed" },
  { direction: "source" as const, phase: "needs_attention", last_reason: "review_changed" },
])("keeps first rebuild recovery unavailable outside its recoverable state: %j", async (state) => {
  const blocked = job({ ...state, rebuild_review: undefined });
  setup(1, review, [blocked]);
  await openTransfer(blocked);
  expect(screen.queryByRole("button", { name: "Refresh search rebuild review" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Resume" })).toBeNull();
});

it("finds older transfers beyond 100 without carrying the previous job or privacy review across pages", async () => {
  const transfers = Array.from({ length: 101 }, (_, index) => job({
    id: `bbbbbbbb-bbbb-4bbb-8bbb-${String(index).padStart(12, "0")}`,
    review: { ...review, destination_name: `Destination ${index}` },
    phase: "completed", activated: true,
  }));
  const request = privacyOperation({ job_id: transfers[0].id });
  const traffic = setup(1, review, transfers, {
    "privacy-list": [request], "privacy-review": { ...request, version: "first-job-version" },
  });
  await openTransfer(transfers[0]);
  expect(screen.getByRole("button", { name: "Previous transfers" })).toBeDisabled();
  expect(screen.queryByRole("option", { name: /Destination 20 / })).toBeNull();
  await selectPrivacyOperation(request);
  await userEvent.click(screen.getByRole("button", { name: "Review privacy operation" }));
  expect(await screen.findByRole("button", { name: "Approve erasure on B" })).toBeEnabled();
  for (const offset of [20, 40, 60, 80, 100]) {
    await userEvent.click(screen.getByRole("button", { name: "Next transfers" }));
    await waitFor(() => expect(screen.getByLabelText("Transfer")).toHaveTextContent(`Destination ${offset}`));
    expect(screen.getByLabelText("Transfer")).toHaveValue("");
    expect(screen.queryByRole("region", { name: "Transfer progress" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Approve erasure on B" })).toBeNull();
  }
  expect(screen.getByRole("button", { name: "Next transfers" })).toBeDisabled();
  await userEvent.selectOptions(screen.getByLabelText("Transfer"), transfers[100].id);
  expect(screen.getByRole("region", { name: "Transfer progress" })).toHaveTextContent(transfers[100].id);
  expect(screen.getByRole("button", { name: "View privacy operations" })).toBeEnabled();
  await userEvent.click(screen.getByRole("button", { name: "Previous transfers" }));
  await waitFor(() => expect(screen.getByLabelText("Transfer")).toHaveTextContent("Destination 80"));
  expect(screen.getByLabelText("Transfer")).toHaveValue("");
  expect(traffic.filter((call) => call.action === "list").map((call) => call.body)).toEqual(
    expect.arrayContaining([0, 20, 40, 60, 80, 100].map((offset) => ({ limit: 21, offset }))),
  );
  expect(traffic.filter((call) => call.action === "list").at(-1)?.body).toEqual({ limit: 21, offset: 80 });
  expect(traffic.some((call) => call.action === "privacy-approve")).toBe(false);
});

it("shows original events only on an activated destination and requests bounded pages for the selected job", async () => {
  const destination = job({ phase: "completed", activated: true });
  const source = job({ id: "55555555-5555-4555-8555-555555555555", direction: "source", phase: "completed" });
  const pending = job({ id: "66666666-6666-4666-8666-666666666666", phase: "released" });
  const events: TransferHistoryEntry[] = Array.from({ length: 21 }, (_, index) => ({
    source_event_id: `77777777-7777-4777-8777-${String(index).padStart(12, "0")}`, team_id: "source-team",
    occurred_at: future(-index), operation: "remember", entity_type: "evidence", actor_id: "source-actor",
    memory_space_id: "source-space", entity_reference_omitted: index === 0,
  }));
  const responses = { history: events };
  const traffic = setup(1, review, [destination, source, pending], responses);
  await openTransfer(source);
  expect(screen.queryByRole("region", { name: "Imported history" })).toBeNull();
  await userEvent.selectOptions(screen.getByLabelText("Transfer"), pending.id);
  expect(screen.queryByRole("region", { name: "Imported history" })).toBeNull();
  await userEvent.selectOptions(screen.getByLabelText("Transfer"), destination.id);
  expect(traffic.some((call) => call.action === "history")).toBe(false);
  await userEvent.click(screen.getByRole("button", { name: "View imported history" }));
  const table = await screen.findByRole("table", { name: "Events recorded on A" });
  expect(table).toHaveTextContent("Reference omitted");
  expect(table).toHaveTextContent("source-actor");
  expect(table).toHaveTextContent(events[0].source_event_id);
  expect(table).not.toHaveTextContent(events[20].source_event_id);
  responses.history = events.slice(20);
  await userEvent.click(screen.getByRole("button", { name: "Older events" }));
  await screen.findByText(events[20].source_event_id);
  expect(screen.getByRole("button", { name: "Older events" })).toBeDisabled();
  expect(traffic.filter((call) => call.action === "history").map((call) => call.body)).toEqual([
    { job_id: destination.id, limit: 21, offset: 0 }, { job_id: destination.id, limit: 21, offset: 20 },
  ]);
  await userEvent.selectOptions(screen.getByLabelText("Transfer"), source.id);
  expect(screen.queryByText(events[20].source_event_id)).toBeNull();
});

it("reaches privacy operations past 100 and clears the reviewed version on each page change", async () => {
  const destination = job({ phase: "completed", activated: true });
  const requests = Array.from({ length: 101 }, (_, index) => privacyOperation({
    id: `aaaaaaaa-aaaa-4aaa-8aaa-${String(index).padStart(12, "0")}`,
  }));
  const responses = {
    "privacy-list": requests.slice(0, 21),
    "privacy-review": { ...requests[0], version: "first-review" },
  };
  const traffic = setup(1, review, [destination], responses);
  await openTransfer(destination);
  await selectPrivacyOperation(requests[0]);
  expect(screen.getByRole("button", { name: "Previous privacy operations" })).toBeDisabled();
  expect(screen.getByLabelText("Privacy operation")).not.toHaveTextContent(requests[20].id);
  await userEvent.click(screen.getByRole("button", { name: "Review privacy operation" }));
  expect(await screen.findByRole("button", { name: "Approve erasure on B" })).toBeEnabled();
  for (const offset of [20, 40, 60, 80, 100]) {
    responses["privacy-list"] = requests.slice(offset, offset + 21);
    await userEvent.click(screen.getByRole("button", { name: "Next privacy operations" }));
    await waitFor(() => expect(screen.getByLabelText("Privacy operation")).toHaveTextContent(requests[offset].id));
    expect(screen.getByLabelText("Privacy operation")).toHaveValue("");
    expect(screen.queryByRole("button", { name: "Approve erasure on B" })).toBeNull();
  }
  expect(screen.getByRole("button", { name: "Next privacy operations" })).toBeDisabled();
  await userEvent.selectOptions(screen.getByLabelText("Privacy operation"), requests[100].id);
  expect(screen.queryByRole("button", { name: "Approve erasure on B" })).toBeNull();
  responses["privacy-list"] = requests.slice(80);
  await userEvent.click(screen.getByRole("button", { name: "Previous privacy operations" }));
  await waitFor(() => expect(screen.getByLabelText("Privacy operation")).toHaveTextContent(requests[80].id));
  expect(screen.getByLabelText("Privacy operation")).toHaveValue("");
  expect(traffic.filter((call) => call.action === "privacy-list").map((call) => call.body)).toEqual(
    [0, 20, 40, 60, 80, 100, 80].map((offset) => ({ job_id: destination.id, limit: 21, offset })),
  );
  expect(traffic.some((call) => call.action === "privacy-approve")).toBe(false);
});

it("requires a fresh erasure review, names the retirement consequences and confirms only the local host", async () => {
  const destination = job({ phase: "completed", activated: true });
  const request = privacyOperation({ retire_space: true, retire_credential: true });
  const responses = {
    "privacy-list": [request],
    "privacy-review": { ...request, version: "fresh-review" },
    "privacy-approve": { ...request, local_approved: true },
  };
  const traffic = setup(1, review, [destination], responses);
  await openTransfer(destination);
  await selectPrivacyOperation(request);
  expect(screen.queryByRole("button", { name: "Approve erasure on B" })).toBeNull();
  await userEvent.click(screen.getByRole("button", { name: "Review privacy operation" }));
  const approve = await screen.findByRole("button", { name: "Approve erasure on B" });
  await userEvent.click(approve);
  const dialog = screen.getByRole("alertdialog");
  expect(dialog).toHaveTextContent(request.id);
  expect(dialog).toHaveTextContent("The private space will be retired.");
  expect(dialog).toHaveTextContent("The linked credential will be retired.");
  expect(dialog).toHaveTextContent("7 local records and 4 local transfer copies");
  await userEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
  expect(traffic.some((call) => call.action === "privacy-approve")).toBe(false);
  await userEvent.click(approve);
  await userEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Approve erasure on B" }));
  await waitFor(() => expect(screen.getByRole("table", { name: "Privacy status by host" })).toHaveTextContent("Approved"));
  expect(screen.queryByText(/Both hosts verified removal/)).toBeNull();
  expect(traffic.filter((call) => call.action.startsWith("privacy-")).map((call) => [call.action, call.body])).toEqual([
    ["privacy-list", { job_id: destination.id, limit: 21, offset: 0 }], ["privacy-review", { privacy_id: request.id }],
    ["privacy-approve", { privacy_id: request.id, version: "fresh-review" }],
  ]);
  for (const call of traffic.filter((call) => call.action.startsWith("privacy-"))) {
    expect(call.options).toMatchObject({ method: "POST", credentials: "include", cache: "no-store" });
    expect(call.options.headers).toHaveProperty("X-Dense-Mem-Control-CSRF", "transfer-test-csrf");
    expect(call.options.headers).not.toHaveProperty("Authorization");
  }
});

it.each([true, false])("submits an explicit local hold choice (%s) and cannot release another host's hold", async (place) => {
  const source = job({ direction: "source", phase: "aborted" });
  const held = privacyOperation({ kind: "staging_disposal", phase: "held", space_id: null, owner_membership_id: null, canonical_rows: 0,
    held: true, peer_held: true, local_copy_held: !place, local_held: !place });
  const traffic = setup(1, review, [source], {
    "privacy-list": [held], "privacy-review": { ...held, version: "hold-review" },
    "privacy-hold": { ...held, local_copy_held: place, local_held: place },
  });
  await openTransfer(source);
  await selectPrivacyOperation(held);
  await userEvent.click(screen.getByRole("button", { name: "Review privacy operation" }));
  expect(await screen.findByRole("button", { name: "Approve staging disposal on A" })).toBeDisabled();
  const label = place ? "Place copy hold on A" : "Release copy hold on A";
  expect(screen.queryByRole("button", { name: /Release copy hold on B/ })).toBeNull();
  if (place) expect(screen.queryByRole("button", { name: "Release copy hold on A" })).toBeNull();
  await userEvent.click(screen.getByRole("button", { name: label }));
  const dialog = screen.getByRole("alertdialog");
  expect(dialog).toHaveTextContent("Temporary staging");
  if (!place) expect(dialog).toHaveTextContent("All legal holds and the other host's holds stay in effect.");
  expect(traffic.some((call) => call.action === "privacy-hold")).toBe(false);
  await userEvent.click(within(dialog).getByRole("button", { name: label }));
  await waitFor(() => expect(traffic.find((call) => call.action === "privacy-hold")?.body).toEqual({ privacy_id: held.id, version: "hold-review", place }));
  expect(screen.getByText(/A hold blocks deletion on both hosts/)).toBeVisible();
  expect(traffic.some((call) => call.action === "privacy-approve")).toBe(false);
});

it("clears stale approvals and blocks incomplete reviews and hold changes once a decision is frozen", async () => {
  const destination = job({ phase: "completed", activated: true });
  const request = privacyOperation();
  const responses = {
    "privacy-list": [request], "privacy-review": { ...request, version: "" },
    "privacy-approve": new Response(JSON.stringify({ message: "Privacy review changed. Review again." }), { status: 409 }),
  };
  const traffic = setup(1, review, [destination], responses);
  await openTransfer(destination);
  await selectPrivacyOperation(request);
  await userEvent.click(screen.getByRole("button", { name: "Review privacy operation" }));
  await screen.findByText(/The review is incomplete/);
  expect(screen.queryByRole("button", { name: "Approve erasure on B" })).toBeNull();
  responses["privacy-review"].version = "opaque-reviewed-version";
  await userEvent.click(screen.getByRole("button", { name: "Review privacy operation" }));
  await userEvent.click(await screen.findByRole("button", { name: "Approve erasure on B" }));
  await userEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Approve erasure on B" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("Privacy review changed");
  expect(screen.queryByRole("button", { name: "Approve erasure on B" })).toBeNull();
  responses["privacy-list"] = [{ ...request, phase: "prepared" }];
  await userEvent.click(screen.getByRole("button", { name: "Refresh privacy operations" }));
  await screen.findByText(/The removal set is frozen/);
  expect(screen.queryByRole("button", { name: "Review privacy operation" })).toBeNull();
  expect(screen.queryByRole("button", { name: /copy hold on B/ })).toBeNull();
  expect(traffic.filter((call) => call.action === "privacy-approve")).toHaveLength(1);
});

it.each(["prepared", "purging"])("renews %s local authority only after a fresh review and keeps holds frozen", async (phase) => {
  const destination = job({ phase: "completed", activated: true });
  const request = privacyOperation({ phase, local_approved: true, peer_approved: true,
    peer_purged: phase === "purging", last_reason: "fresh_local_approval_required" });
  const responses = {
    "privacy-list": [request], "privacy-review": { ...request, version: "new-authority-review" },
    "privacy-approve": { ...request, last_reason: "" },
  };
  const traffic = setup(1, review, [destination], responses);
  await openTransfer(destination);
  await selectPrivacyOperation(request);
  expect(screen.getByText(/This host needs fresh approval/)).toBeVisible();
  expect(screen.queryByRole("button", { name: "Renew approval on B" })).toBeNull();
  await userEvent.click(screen.getByRole("button", { name: "Review privacy operation" }));
  const renew = await screen.findByRole("button", { name: "Renew approval on B" });
  expect(screen.queryByRole("button", { name: /copy hold on B/ })).toBeNull();
  await userEvent.click(renew);
  const dialog = screen.getByRole("alertdialog");
  expect(dialog).toHaveTextContent("This renews local permission for the same operation.");
  expect(dialog).toHaveTextContent(request.id);
  expect(traffic.some((call) => call.action === "privacy-approve")).toBe(false);
  await userEvent.click(within(dialog).getByRole("button", { name: "Renew approval on B" }));
  await waitFor(() => expect(screen.queryByText(/This host needs fresh approval/)).toBeNull());
  expect(traffic.filter((call) => call.action === "privacy-approve").map((call) => call.body)).toEqual([
    { privacy_id: request.id, version: "new-authority-review" },
  ]);
  responses["privacy-list"] = [{ ...request, phase: "pending_peer", local_purged: true }];
  await userEvent.click(screen.getByRole("button", { name: "Refresh privacy operations" }));
  await within(screen.getByRole("region", { name: "Privacy operation details" })).findByText(/pending peer/);
  expect(screen.queryByRole("button", { name: "Review privacy operation" })).toBeNull();
  expect(traffic.some((call) => call.action === "privacy-hold")).toBe(false);
});

it("requires a separate decision on A before reopening a team after invalidation", async () => {
  const source = job({ direction: "source", phase: "aborted", last_reason: "snapshot_invalidated" });
  const traffic = setup(1, review, [source], { cancel: { ...source, last_reason: "source_reopened" } });
  await openTransfer(source);
  expect(screen.getByText(/snapshot was invalidated and A remains paused/)).toBeVisible();
  await userEvent.click(screen.getByRole("button", { name: "Reopen source team" }));
  expect(traffic.some((call) => call.action === "cancel")).toBe(false);
  await userEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Reopen source team" }));
  await waitFor(() => expect(screen.queryByRole("button", { name: "Reopen source team" })).toBeNull());
  expect(traffic.find((call) => call.action === "cancel")?.body).toEqual({ job_id: source.id });
});

function expectRebuildWarning(element: HTMLElement) {
  expect(element).toHaveTextContent("private text leaves B for its embedding provider");
  expect(element).toHaveTextContent("Search rankings may change");
  expect(element).toHaveTextContent("Cancellation cannot recall disclosed text or reverse charges already incurred.");
}

async function openTransfer(transfer: TransferJob) {
  await userEvent.click(await screen.findByRole("button", { name: /^Transfers \([1-9]/ }));
  await userEvent.selectOptions(screen.getByLabelText("Transfer"), transfer.id);
}

async function selectPrivacyOperation(operation: TransferPrivacyOperation) {
  await userEvent.click(screen.getByRole("button", { name: "View privacy operations" }));
  await userEvent.selectOptions(await screen.findByLabelText("Privacy operation"), operation.id);
}

function privacyOperation(overrides: Partial<TransferPrivacyOperation> = {}): TransferPrivacyOperation {
  return {
    id: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaab", job_id: job().id, kind: "erasure", retire_space: false, retire_credential: false,
    local_operation_id: null, owner_membership_id: "aaaaaaab-aaaa-4aaa-8aaa-aaaaaaaaaaab", space_id: "aaaaaaac-aaaa-4aaa-8aaa-aaaaaaaaaaab",
    generation: 2, local_generation: 2, peer_generation: 2, phase: "approval_required", version: "previous-list-version",
    local_approved: false, peer_approved: false, held: false, local_held: false, peer_held: false, local_copy_held: false,
    local_purged: false, peer_purged: false, canonical_rows: 7, copies: 4, last_reason: "", ...overrides,
  };
}

type Call = { action: string; body: Record<string, unknown>; options: RequestInit };
function setup(count = 1, currentReview = review, initialJobs: TransferJob[] = [], responses: Record<string, unknown> = {}) {
  const traffic: Call[] = [];
  let currentJobs = initialJobs;
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, options = {}) => {
    const action = String(url).split("/").at(-1)!;
    const body = JSON.parse(String(options.body ?? "{}")) as Record<string, unknown>;
    traffic.push({ action, body, options });
    const host: TransferHostCheck = { identity: sourceIdentity, protocol: pairing.request.protocol, schema: "compatible-schema", choices: Array.from({ length: count }, (_, index) => ({ reference: index ? "opaque-two" : "opaque-one", name: index ? "Another team" : "Source research" })), findings: [] };
    let data: unknown;
    if (Object.hasOwn(responses, action)) {
      data = responses[action];
      if (data instanceof Response) return data.clone();
    }
    else if (action === "connect") data = pairing;
    else if (action === "check-host") data = { ...host, choices: [] };
    else if (action === "pin-source") data = host;
    else if (action === "preview") data = { ...currentReview, destination_name: body.destination_name };
    else if (action === "allow-preview") data = { ...pairing, direction: "source", source: sourceIdentity, choices: [] };
    else if (action === "revoke-pairing") data = { revoked: true };
    else if (action === "list") data = currentJobs.slice(Number(body.offset), Number(body.offset) + Number(body.limit));
    else if (action === "confirm") { const created = job(); currentJobs = [created]; data = created; }
    else if (action === "resume") data = job({ phase: "downloading" });
    else if (action === "cancel") data = job({ phase: "needs_attention", last_reason: "destination_declined" });
    else throw new Error(`Unexpected transfer action ${action}`);
    return new Response(JSON.stringify({ data }), { status: 200, headers: { "Content-Type": "application/json" } });
  });
  render(<PortalEnvironment><TeamTransferPanel api={new ControlApi("legacy-token-must-not-be-sent")} teams={[{ id: "33333333-3333-4333-8333-333333333333", name: "Local team", description: "", config: null, metadata: null, created_at: future(0), updated_at: future(0) }]} /></PortalEnvironment>);
  return traffic;
}

async function connectAndPin() {
  await userEvent.type(screen.getByLabelText("Source HTTPS service base"), pairing.request.source_base);
  await userEvent.click(screen.getByRole("button", { name: "Connect to source" }));
  await userEvent.click(await screen.findByRole("button", { name: "Check source connection" }));
  await userEvent.click(await screen.findByRole("checkbox", { name: /I compared A's fingerprint/ }));
  await userEvent.click(screen.getByRole("button", { name: "Verify source identity" }));
  await screen.findByLabelText("Source team");
}

async function checkCompatibility() {
  await userEvent.selectOptions(screen.getByLabelText("Source team"), "opaque-one");
  await userEvent.click(screen.getByRole("button", { name: "Check compatibility" }));
  await screen.findByRole("region", { name: "Transfer review" });
}

function job(overrides: Partial<TransferJob> = {}): TransferJob {
  return { id: "44444444-4444-4444-8444-444444444444", pairing_id: pairing.request.id, direction: "destination", review, phase: "awaiting_source_approval", verified_parts: 0, verified_bytes: 0, attempts: 0, expires_at: future(1440), activated: false, created_at: future(0), updated_at: future(0), ...overrides };
}

function future(minutes: number) { return new Date(Date.now() + minutes * 60000).toISOString(); }
