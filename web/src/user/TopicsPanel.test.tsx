import userEvent from "@testing-library/user-event";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { PortalEnvironment } from "../ui/navigation";
import { UserApi, type UserSession } from "./api";
import { TopicsPanel } from "./TopicsPanel";
import { TopicEditor } from "./TopicEditor";
import type { TopicCoverage, TopicDraft, TopicRecord, TopicSource } from "./topic-types";

const session = { team: { id: "team-a" }, membership: { role: "manager", grants: ["read", "write"] } } as UserSession;
const edit = { action: "define" as const, expected_version: 0, kind: "topic" as const, definition: { key: "storage", label: "Storage", description: "Durable storage", aliases: [] } };
const draft: TopicDraft = { id: "draft-a", version: 1, state: "open", base_revision: 1, reason: "Storage correction", edits: [edit], updated_at: "2026-10-11T00:00:00Z" };

const coverage: TopicCoverage = { observed_at: "2026-10-18T12:00:00Z", revision: 1, discovery_complete: false, coverage_complete: false, pending_markers: 0, counts: { eligible: 2, organized: 0, pending: 2, ambiguous: 0, failed: 0 } };

function topicResponse(data: unknown, teamID = session.team.id) {
  return new Response(JSON.stringify({ data }), { headers: teamID ? { "X-Dense-Mem-Team-ID": teamID } : {} });
}

function install(saved: TopicDraft[] = [], mutation?: (url: string, body: Record<string, unknown>) => Response, coverageStatus = coverage) {
  const fetcher = vi.fn(async (url: string, options?: RequestInit) => {
    const body = options?.body ? JSON.parse(options.body as string) : {};
    if (options?.method && options.method !== "GET") return mutation?.(url, body) ?? topicResponse(draft);
    if (url === "/ui/api/session") return topicResponse(session);
    if (url.includes("/records")) return topicResponse({ records: [], revision: 1 });
    if (url.includes("/status")) return topicResponse(coverageStatus);
    if (url.includes("/publications")) return topicResponse({ publications: [] });
    if (url.includes("/sources")) return topicResponse({ sources: [] });
    if (new URL(url, "http://localhost").pathname.endsWith("/drafts")) return topicResponse({ drafts: saved });
    return topicResponse(draft);
  });
  vi.stubGlobal("fetch", fetcher);
  return fetcher;
}

describe("TopicsPanel", () => {
  beforeEach(() => { vi.restoreAllMocks(); vi.spyOn(window, "confirm").mockReturnValue(true); });

  it.each([false, true])("shows zero-record coverage without a percentage (discovery complete: %s)", async (complete) => {
    install([], undefined, { ...coverage, discovery_complete: complete, coverage_complete: complete, counts: { eligible: 0, organized: 0, pending: 0, ambiguous: 0, failed: 0 } });
    render(<TopicsPanel api={new UserApi("key")} session={session} />);
    const summary = await screen.findByRole("region", { name: "Team topic coverage" });
    expect(within(summary).queryByRole("progressbar")).not.toBeInTheDocument();
    expect(within(summary).getByText(/no eligible shared records discovered/)).toBeVisible();
    expect(within(summary).queryByText("Discovery is in progress. Counts cover discovered shared records.") !== null).toBe(!complete);
  });

  it("saves a current definition with its effective version and audit reason", async () => {
    const record = { id: "topic-a", kind: "topic", version: 3, edit_version: 5, current: true, definition: edit.definition };
    const sent: Record<string, unknown>[] = [];
    const response = (data: unknown) => new Response(JSON.stringify({ data }), { status: 200 });
    const fetcher = vi.fn(async (url: string, options?: RequestInit) => {
      if (options?.method === "POST") {
        expect(url).toBe("/ui/api/topics/edits");
        sent.push(JSON.parse(options.body as string));
        return response({ id: "publication", revision: 9 });
      }
      if (url.includes("/records")) return response({ records: [record], revision: 8 });
      if (url.includes("/status")) return response(coverage);
      if (url.includes("/publications")) return response({ publications: [] });
      if (url.includes("/sources")) return response({ sources: [] });
      return response({ drafts: [] });
    });
    vi.stubGlobal("fetch", fetcher);
    render(<TopicsPanel api={new UserApi("key")} session={session} />);
    fireEvent.click(await screen.findByRole("button", { name: "Edit Storage" }));
    await waitFor(() => expect(screen.getByLabelText("Definition label")).toHaveValue("Storage"));
    fireEvent.change(screen.getByLabelText("Definition label"), { target: { value: "PostgreSQL storage" } });
    fireEvent.click(screen.getByRole("button", { name: "Add topic change" }));
    fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
    fireEvent.change(screen.getByLabelText("Audit reason"), { target: { value: "Clarify the database" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await screen.findByText("Topic changes saved.");
    expect(sent).toEqual([{
      operation_key: expect.any(String),
      reason: "Clarify the database",
      edits: [{ ...edit, record_id: "topic-a", expected_version: 5, definition: { ...edit.definition, label: "PostgreSQL storage" } }],
    }]);
  });

  it("requests sources only when the Sources tab first opens", async () => {
    const fetcher = install();
    const sourceRequests = () => fetcher.mock.calls.filter(([url]) => url.includes("/sources")).length;
    render(<TopicsPanel api={new UserApi("key")} session={session} />);
    await screen.findByRole("region", { name: "Team topic coverage" });
    expect(sourceRequests()).toBe(0);

    await selectTab("Sources");
    await waitFor(() => expect(sourceRequests()).toBe(1));
    await selectTab("Catalog");
    await selectTab("Sources");
    expect(sourceRequests()).toBe(1);
  });

  it("keeps an inspected query when the initial Sources response arrives late", async () => {
    install();
    const api = new UserApi("key");
    let resolveInitial!: (value: Awaited<ReturnType<UserApi["topicSources"]>>) => void;
    const initial = new Promise<Awaited<ReturnType<UserApi["topicSources"]>>>((resolve) => { resolveInitial = resolve; });
    const source = { kind: "evidence" as const, id: "source-a", version: 1, text: "Selected source", truncated: false };
    const requests = vi.spyOn(api, "topicSources")
      .mockReturnValueOnce(initial)
      .mockResolvedValueOnce({ sources: [source], revision: 1, next_cursor: "selected-next" })
      .mockResolvedValueOnce({ sources: [{ ...source, id: "source-b", text: "Selected second page" }], revision: 1 });
    render(<TopicsPanel api={api} session={session} />);
    await selectTab("Sources");
    await userEvent.type(screen.getByLabelText("Source text or ID"), "selected");
    await userEvent.click(screen.getByRole("button", { name: "Inspect sources" }));
    expect(await screen.findByText("Selected source")).toBeVisible();
    await act(async () => resolveInitial({ sources: [{ ...source, text: "Stale source" }], revision: 1, next_cursor: "stale-next" }));
    expect(screen.queryByText("Stale source")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Load more sources" }));
    expect(await screen.findByText("Selected second page")).toBeVisible();
    expect(requests).toHaveBeenLastCalledWith("evidence", "selected-next", "selected");
  });

  it("ignores an older Sources error but displays the current error", async () => {
    install();
    const api = new UserApi("key");
    let rejectInitial!: (error: Error) => void;
    const initial = new Promise<Awaited<ReturnType<UserApi["topicSources"]>>>((_, reject) => { rejectInitial = reject; });
    vi.spyOn(api, "topicSources").mockReturnValueOnce(initial)
      .mockResolvedValueOnce({ sources: [], revision: 1 })
      .mockRejectedValueOnce(new Error("Current request failed"));
    render(<TopicsPanel api={api} session={session} />);
    await selectTab("Sources");
    await userEvent.type(screen.getByLabelText("Source text or ID"), "query");
    await userEvent.click(screen.getByRole("button", { name: "Inspect sources" }));
    await waitFor(() => expect(api.topicSources).toHaveBeenCalledTimes(2));
    rejectInitial(new Error("Stale request failed"));
    await waitFor(() => expect(screen.queryByText("Stale request failed")).not.toBeInTheDocument());
    await userEvent.click(screen.getByRole("button", { name: "Inspect sources" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Current request failed");
  });

  it("keeps the inspected request current when the initial response arrives first", async () => {
    install();
    const api = new UserApi("key");
    type SourcePage = Awaited<ReturnType<UserApi["topicSources"]>>;
    let resolveInitial!: (value: SourcePage) => void;
    let resolveInspection!: (value: SourcePage) => void;
    const initial = new Promise<SourcePage>((resolve) => { resolveInitial = resolve; });
    const inspection = new Promise<SourcePage>((resolve) => { resolveInspection = resolve; });
    const source = { kind: "evidence" as const, id: "source-a", version: 1, text: "Selected source", truncated: false };
    const requests = vi.spyOn(api, "topicSources")
      .mockReturnValueOnce(initial)
      .mockReturnValueOnce(inspection)
      .mockResolvedValueOnce({ sources: [{ ...source, id: "source-b", text: "Selected second page" }], revision: 1 });
    render(<TopicsPanel api={api} session={session} />);
    await selectTab("Sources");
    await userEvent.type(screen.getByLabelText("Source text or ID"), "selected");
    await userEvent.click(screen.getByRole("button", { name: "Inspect sources" }));
    await waitFor(() => expect(requests).toHaveBeenCalledTimes(2));
    await act(async () => resolveInitial({ sources: [{ ...source, text: "Stale source" }], revision: 1, next_cursor: "stale-next" }));
    expect(screen.queryByText("Stale source")).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Load more sources" })).not.toBeInTheDocument();
    resolveInspection({ sources: [source], revision: 1, next_cursor: "selected-next" });
    expect(await screen.findByText("Selected source")).toBeVisible();
    await userEvent.click(screen.getByRole("button", { name: "Load more sources" }));
    expect(await screen.findByText("Selected second page")).toBeVisible();
    expect(requests).toHaveBeenLastCalledWith("evidence", "selected-next", "selected");
  });

  it.each(["resolve", "reject"])("restores pagination when the API changes and the stale request can %s", async (settlement) => {
    install();
    const firstAPI = new UserApi("key", "api_key");
    const nextAPI = new UserApi("", "sso");
    type SourcePage = Awaited<ReturnType<UserApi["topicSources"]>>;
    let resolveOld!: (value: SourcePage) => void;
    let rejectOld!: (error: Error) => void;
    const pending = new Promise<SourcePage>((resolve, reject) => { resolveOld = resolve; rejectOld = reject; });
    const source = (id: string, text: string) => ({ kind: "evidence" as const, id, version: 1, text, truncated: false });
    vi.spyOn(firstAPI, "topicSources")
      .mockResolvedValueOnce({ sources: [source("previous", "Previous page")], revision: 1, next_cursor: "previous-next" })
      .mockReturnValueOnce(pending);
    const nextRequests = vi.spyOn(nextAPI, "topicSources")
      .mockResolvedValueOnce({ sources: [source("new", "New inspection")], revision: 1, next_cursor: "new-next" })
      .mockResolvedValueOnce({ sources: [source("second", "New second page")], revision: 1 });
    const view = render(<TopicsPanel api={firstAPI} session={session} />);
    await selectTab("Sources");
    await screen.findByText("Previous page");
    const loadMore = screen.getByRole("button", { name: "Load more sources" });
    await userEvent.click(loadMore);
    expect(loadMore).toBeDisabled();
    view.rerender(<TopicsPanel api={nextAPI} session={session} />);
    expect(loadMore).toBeEnabled();

    await userEvent.type(screen.getByLabelText("Source text or ID"), "new");
    await userEvent.click(screen.getByRole("button", { name: "Inspect sources" }));
    await screen.findByText("New inspection");
    await act(async () => {
      if (settlement === "resolve") resolveOld({ sources: [source("stale", "Stale row")], revision: 1, next_cursor: "stale-next" });
      else rejectOld(new Error("Stale request failed"));
    });
    expect(screen.queryByText("Stale row")).not.toBeInTheDocument();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    await userEvent.click(loadMore);
    expect(await screen.findByText("New second page")).toBeVisible();
    expect(nextRequests.mock.calls).toEqual([["evidence", "", "new"], ["evidence", "new-next", "new"]]);
  });

  it("reuses the operation key when a Save response is lost", async () => {
    const keys: unknown[] = [];
    install([], (url, body) => {
      expect(url).toBe("/ui/api/topics/edits");
      keys.push(body.operation_key);
      if (keys.length === 1) throw new Error("Response lost");
      return new Response(JSON.stringify({ data: { id: "publication" } }), { status: 200 });
    });
    render(<TopicsPanel api={new UserApi("key")} session={session} />);
    fireEvent.click(await screen.findByRole("button", { name: "New topic" }));
    fillNewTopic();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await screen.findByText("Response lost");
    fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await screen.findByText("Topic changes saved.");
    expect(keys).toEqual([expect.any(String), keys[0]]);
  });

  it("requires refresh and review after a conflict", async () => {
    const fetcher = install([], () => new Response(JSON.stringify({ error: { message: "Topic state changed" } }), { status: 409 }));
    render(<TopicsPanel api={new UserApi("key")} session={session} />);
    fireEvent.click(await screen.findByRole("button", { name: "New topic" }));
    fillNewTopic();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await screen.findByRole("button", { name: "Refresh records" });
    expect(screen.getByRole("button", { name: "Review changes" })).toBeDisabled();
    vi.spyOn(window, "confirm").mockReturnValueOnce(true);
    fireEvent.click(screen.getByRole("button", { name: "Refresh records" }));
    await screen.findByText(/Topic records refreshed/);
    expect(screen.queryByLabelText("Audit reason")).toBeNull();
    expect(screen.getByRole("button", { name: "Review changes" })).toBeDisabled();
    expect(fetcher.mock.calls.filter(([, options]) => options?.method === "POST")).toHaveLength(1);
  });

  it("loads history once on demand and discards hidden pages on refresh", async () => {
    const fetcher = install([draft]);
    const paths = () => fetcher.mock.calls.filter(([url]) => url.startsWith("/ui/api/topics/"))
      .map(([url]) => new URL(url, "http://localhost").pathname.split("/").pop());
    render(<TopicsPanel api={new UserApi("key")} session={session} />);
    await screen.findByRole("region", { name: "Team topic coverage" });
    expect(paths()).toEqual(["records", "status"]);
    await selectTab("History");
    await screen.findByText(/Storage correction/);
    await selectTab("Catalog");
    await selectTab("History");
    expect(await screen.findByText(/Storage correction/)).toBeVisible();
    expect(paths()).toEqual(["records", "status", "drafts", "publications"]);
    expect(fetcher.mock.calls.filter(([url]) => url === "/ui/api/session")).toHaveLength(2);
    await selectTab("Catalog");
    await userEvent.click(screen.getByRole("button", { name: "Refresh topics" }));
    expect(screen.queryByText(/Storage correction/)).toBeNull();
    expect(paths().slice(4)).toEqual(["records", "status"]);
    await selectTab("History");
    await screen.findByText(/Storage correction/);
    expect(paths().slice(6)).toEqual(["drafts", "publications"]);
  });

  it("refreshes visible history after Save and retries a failed read without another edit", async () => {
    const fetcher = install();
    const api = new UserApi("key");
    const publication = { id: "saved", revision: 2, reason: "Saved revision", records: [], existing: false };
    vi.spyOn(api, "topicPublications").mockResolvedValueOnce({ publications: [] })
      .mockRejectedValueOnce(new Error("History interrupted")).mockResolvedValue({ publications: [publication] });
    render(<TopicsPanel api={api} session={session} />);
    await userEvent.click(await screen.findByRole("button", { name: "New topic" }));
    fillNewTopic();
    fireEvent.click(screen.getByRole("button", { name: "Keep editing" }));
    await selectTab("History");
    await userEvent.click(screen.getByRole("button", { name: "Review changes" }));
    await userEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("History interrupted");
    expect(screen.getByText("Topic changes saved.")).toBeVisible();
    await userEvent.click(screen.getByRole("button", { name: "Retry history" }));
    expect(await screen.findByRole("button", { name: /Saved revision/ })).toBeVisible();
    expect(screen.queryByRole("alert")).toBeNull();
    expect(fetcher.mock.calls.filter(([, options]) => options?.method === "POST")).toHaveLength(1);
  });

  it.each(["owner", "team", "grants", "api"])("drops cached pages, detail and late results after a change of %s", async (change) => {
    install();
    const api = new UserApi("key");
    const old = { id: "old", revision: 1, reason: "Old revision", existing: false, records: [] };
    type Page = Awaited<ReturnType<UserApi["topicDrafts"]>>;
    let resolve!: (page: Page) => void;
    let reject!: (error: Error) => void;
    const delayed = new Promise<Page>((ok, fail) => { resolve = ok; reject = fail; });
    const drafts = vi.spyOn(api, "topicDrafts").mockResolvedValueOnce({ drafts: [draft], next_cursor: "old-cursor" })
      .mockReturnValueOnce(delayed).mockResolvedValue({ drafts: [] });
    vi.spyOn(api, "topicPublications").mockResolvedValueOnce({ publications: [old], next_revision: 1 })
      .mockResolvedValue({ publications: [] });
    vi.spyOn(api, "topicPublication").mockResolvedValue(old);
    const view = render(<TopicsPanel api={api} session={session} />);
    await selectTab("History");
    await userEvent.click(await screen.findByRole("button", { name: /Old revision/ }));
    await screen.findByText("Publication revision 1");
    await userEvent.click(screen.getByRole("button", { name: "Load more previous drafts" }));
    const next = change === "team" ? { ...session, team: { ...session.team, id: "team-b" } }
      : change === "grants" ? { ...session, membership: { ...session.membership, grants: ["read"] } }
      : change === "owner" ? { ...session } : session;
    vi.spyOn(api, "session").mockResolvedValue(next);
    view.rerender(<TopicsPanel api={change === "api" ? new UserApi("other") : api} session={next} />);
    expect(drafts.mock.calls[1][2].aborted).toBe(true);
    await act(async () => {
      if (change === "api" || change === "grants") reject(new Error("Old failure"));
      else resolve({ drafts: [{ ...draft, id: "late", reason: "Late draft" }], next_cursor: "late" });
    });
    expect(screen.queryByText(/Old revision|Storage correction|Late draft|Publication revision 1/)).toBeNull();
    expect(screen.queryByRole("button", { name: /Load more/ })).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.getByRole("tab", { name: "History" })).toHaveAttribute("aria-selected", "true");
  });

  it.each(["drafts", "publications", "detail"])("discards History when a %s response belongs to another workspace", async (read) => {
    const old = { id: "old", revision: 1, reason: "Original revision" };
    vi.stubGlobal("fetch", async (url: string) => {
      if (url === "/ui/api/session") return topicResponse(session);
      if (url.includes("/records")) return topicResponse({ records: [] });
      if (url.includes("/status")) return topicResponse(coverage);
      if (url.includes("cursor=older")) return topicResponse({ drafts: [{ ...draft, reason: "Foreign draft" }] }, "team-b");
      if (url.includes("after=1")) return topicResponse({ publications: [{ ...old, reason: "Foreign page" }] }, "team-b");
      if (url.includes("/publications/old")) return topicResponse({ ...old, reason: "Foreign detail" }, "team-b");
      if (url.includes("/drafts")) return topicResponse({ drafts: [draft], next_cursor: "older" });
      return topicResponse({ publications: [old], next_revision: 1 });
    });
    render(<TopicsPanel api={new UserApi("key")} session={session} />);
    await selectTab("History");
    const action = read === "detail" ? /Original revision/ : read === "drafts" ? /Load more previous drafts/ : /Load more publications/;
    await userEvent.click(await screen.findByRole("button", { name: action }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Workspace changed");
    expect(screen.queryByText(/Foreign|Original revision|Storage correction/)).toBeNull();
    expect(screen.queryByRole("button", { name: /Load more/ })).toBeNull();
  });

  it("withholds both lists when one team header is missing and recovers on retry", async () => {
    const requests = install([draft]);
    requests.mockImplementationOnce(async () => topicResponse({ records: [] }))
      .mockImplementationOnce(async () => topicResponse(coverage))
      .mockImplementationOnce(async () => topicResponse({ drafts: [draft] }))
      .mockImplementationOnce(async () => topicResponse({ publications: [] }, ""));
    render(<TopicsPanel api={new UserApi("key")} session={session} />);
    await selectTab("History");
    expect(await screen.findByRole("alert")).toHaveTextContent("Could not verify the workspace");
    expect(screen.queryByText(/Storage correction/)).toBeNull();
    await userEvent.click(screen.getByRole("button", { name: "Retry history" }));
    expect(await screen.findByText(/Storage correction/)).toBeVisible();
  });

  it.each([401, 403])("drops all cached History after a page request returns %s", async (status) => {
    const old = { id: "old", revision: 1, reason: "Old revision", existing: false, records: [] };
    vi.stubGlobal("fetch", async (url: string) => {
      if (url === "/ui/api/session") return topicResponse(session);
      if (url.includes("/records")) return topicResponse({ records: [] });
      if (url.includes("/status")) return topicResponse(coverage);
      if (url.includes("cursor=older")) return new Response("{}", { status });
      if (url.includes("/drafts")) return topicResponse({ drafts: [draft], next_cursor: "older" });
      if (url.includes("/publications/old")) return topicResponse(old);
      return topicResponse({ publications: [old], next_revision: 1 });
    });
    render(<TopicsPanel api={new UserApi("key")} session={session} />);
    await selectTab("History");
    await userEvent.click(await screen.findByRole("button", { name: /Old revision/ }));
    await screen.findByText("Publication revision 1");
    await userEvent.click(screen.getByRole("button", { name: "Load more previous drafts" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Refresh session");
    expect(screen.queryByText(/Old revision|Storage correction|Publication revision 1/)).toBeNull();
    expect(screen.queryByRole("button", { name: /Load more|Retry history/ })).toBeNull();
  });

  it("invalidates detail and pagination on visible refresh even if drafts fail", async () => {
    install();
    const api = new UserApi("key");
    const old = { id: "old", revision: 1, reason: "Old revision", existing: false, records: [] };
    vi.spyOn(api, "topicDrafts").mockResolvedValueOnce({ drafts: [draft], next_cursor: "old" })
      .mockRejectedValueOnce(new Error("Drafts unavailable")).mockResolvedValue({ drafts: [] });
    vi.spyOn(api, "topicPublications").mockResolvedValueOnce({ publications: [old], next_revision: 1 })
      .mockResolvedValue({ publications: [] });
    vi.spyOn(api, "topicPublication").mockResolvedValue(old);
    render(<TopicsPanel api={api} session={session} />);
    await selectTab("History");
    await userEvent.click(await screen.findByRole("button", { name: /Old revision/ }));
    await screen.findByText("Publication revision 1");
    await userEvent.click(screen.getByRole("button", { name: "Refresh topics" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Drafts unavailable");
    expect(screen.queryByText(/Publication revision 1|Storage correction/)).toBeNull();
    expect(screen.queryByRole("button", { name: /Load more/ })).toBeNull();
    await userEvent.click(screen.getByRole("button", { name: "Retry history" }));
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
  });

  it("shows previous drafts as read-only history to a read-only manager", async () => {
    install([draft]);
    const readOnly = { ...session, membership: { ...session.membership, grants: ["read"] } };
    const api = new UserApi("key");
    vi.spyOn(api, "session").mockResolvedValue(readOnly);
    render(<TopicsPanel api={api} session={readOnly} />);
    await selectTab("History");
    expect(screen.getByRole("region", { name: "Previous drafts" })).toBeInTheDocument();
    expect(screen.getByText(/Storage correction/)).toBeVisible();
    expect(screen.queryByRole("tab", { name: "Edit" })).not.toBeInTheDocument();
  });

  it("keeps catalog, shared Evidence, and history pagination independent", async () => {
    const storage: TopicRecord = { id: "topic-a", kind: "topic", version: 1, retired: false, current: true, definition: edit.definition };
    const archive = { ...storage, id: "topic-b", definition: { ...edit.definition, key: "archive", label: "Archive" } };
    const source: TopicSource = { kind: "evidence", id: "source-a", version: 2, text: "Primary database source", truncated: true };
    const olderDraft: TopicDraft = {
      ...draft, id: "draft-b", reason: "Earlier grouping",
      edits: [{ action: "group_together", expected_version: 1, members: [{ kind: "evidence", id: source.id, version: source.version }] }],
    };
    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const { pathname, searchParams } = new URL(url, "http://localhost");
      const cursor = searchParams.get("cursor");
      switch (pathname) {
        case "/ui/api/session":
          return topicResponse(session);
        case "/ui/api/topics/records":
          if (searchParams.get("kind") !== "topic") return topicResponse({ records: [storage], revision: 1 });
          return topicResponse(cursor === "catalog-next"
            ? { records: [archive], revision: 1 }
            : { records: [storage], revision: 1, next_cursor: "catalog-next" });
        case "/ui/api/topics/sources":
          if (searchParams.get("kind") !== "evidence") throw new Error("Expected shared Evidence");
          if (searchParams.get("q") !== "database") {
            return topicResponse({ sources: [{ ...source, text: "Unfiltered source" }] });
          }
          return topicResponse(cursor === "source-next"
            ? { sources: [{ ...source, id: "source-b", text: "Additional database source", truncated: false }] }
            : { sources: [source], next_cursor: "source-next" });
        case "/ui/api/topics/publications":
          return topicResponse(searchParams.get("after") === "3"
            ? { publications: [{ id: "publication-b", revision: 2, origin: "manager", reason: "Earlier review" }] }
            : { publications: [{ id: "publication-a", revision: 3, origin: "manager", reason: "Current review" }], next_revision: 3 });
        case "/ui/api/topics/drafts":
          return topicResponse(cursor === "draft-next"
            ? { drafts: [olderDraft] }
            : { drafts: [draft], next_cursor: "draft-next" });
        case "/ui/api/topics/status":
          return topicResponse(coverage);
        default:
          throw new Error("Unexpected Topic request: " + pathname);
      }
    }));
    render(<TopicsPanel api={new UserApi("key")} session={session} />);

    await userEvent.selectOptions(await screen.findByLabelText("Catalog type"), "topic");
    await userEvent.click(await screen.findByRole("button", { name: "Load more catalog records" }));
    expect(await screen.findByText("Archive", { selector: "strong" })).toBeVisible();
    expect(screen.getByText("Storage", { selector: "strong" })).toBeVisible();

    await selectTab("Sources");
    expect(screen.getByText(/Unfiltered source/)).toBeVisible();
    await userEvent.type(screen.getByLabelText("Source text or ID"), "database");
    await userEvent.click(screen.getByRole("button", { name: "Inspect sources" }));
    expect(await screen.findByText(/Primary database source.*excerpt/)).toBeVisible();
    expect(screen.queryByText(/Unfiltered source/)).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Load more sources" }));
    expect(await screen.findByText("Additional database source")).toBeVisible();
    expect(screen.getByText(/Primary database source/)).toBeVisible();

    await selectTab("History");
    await userEvent.click(screen.getByRole("button", { name: "Load more publications" }));
    expect(await screen.findByRole("button", { name: /Earlier review/ })).toBeVisible();
    expect(screen.getByRole("button", { name: /Current review/ })).toBeVisible();
    await userEvent.click(screen.getByRole("button", { name: "Load more previous drafts" }));
    const drafts = screen.getByRole("region", { name: "Previous drafts" });
    expect(within(drafts).getByText(/Storage correction/)).toBeVisible();
    await userEvent.click(await within(drafts).findByText(/Earlier grouping/));
    expect(within(drafts).getByText("evidence source-a · version 2")).toBeVisible();
  });

  it("protects unfinished edits and lets a manager replace or remove a queued correction", async () => {
    const storage: TopicRecord = { id: "topic-a", kind: "topic", version: 1, retired: false, current: true, definition: edit.definition };
    const archive = { ...storage, id: "topic-b", definition: { ...edit.definition, key: "archive", label: "Archive" } };
    const pages: Record<string, unknown> = {
      "/ui/api/topics/records": { records: [storage, archive], revision: 1 },
      "/ui/api/topics/status": coverage,
      "/ui/api/topics/publications": { publications: [] },
      "/ui/api/topics/sources": { sources: [] },
      "/ui/api/topics/drafts": { drafts: [] },
    };
    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const { pathname } = new URL(url, "http://localhost");
      if (!(pathname in pages)) throw new Error("Unexpected Topic request: " + pathname);
      return topicResponse(pages[pathname]);
    }));
    render(<PortalEnvironment><TopicsPanel api={new UserApi("key")} session={session} /></PortalEnvironment>);

    await userEvent.click(await screen.findByRole("button", { name: "Edit Storage" }));
    fireEvent.change(screen.getByLabelText("Definition label"), { target: { value: "Queued Storage" } });
    fireEvent.change(screen.getByLabelText("Definition aliases"), { target: { value: "Database, Archive" } });
    await userEvent.click(screen.getByRole("button", { name: "Add topic change" }));
    expect(screen.getByText(/Queued Storage.*Database, Archive/)).toBeVisible();

    await userEvent.click(screen.getByRole("button", { name: "Edit Storage" }));
    fireEvent.change(screen.getByLabelText("Definition label"), { target: { value: "Revised Storage" } });
    fireEvent.change(screen.getByLabelText("Definition aliases"), { target: { value: "Database, Archive" } });
    await userEvent.keyboard("{Escape}");
    const confirm = await screen.findByRole("alertdialog", { name: "Discard editor changes?" });
    await userEvent.click(within(confirm).getByRole("button", { name: "Cancel" }));

    expect(screen.getByLabelText("Definition label")).toHaveValue("Revised Storage");
    expect(screen.getByText(/Queued Storage.*Database, Archive/)).toBeVisible();

    await userEvent.click(screen.getByRole("button", { name: "Add topic change" }));
    expect(screen.getByText(/Revised Storage.*Database, Archive/)).toBeVisible();
    expect(screen.queryByText(/Queued Storage.*Database, Archive/)).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
    fireEvent.change(screen.getByLabelText("Audit reason"), { target: { value: "Clarify storage" } });
    expect(screen.getByRole("button", { name: "Save" })).toBeEnabled();
    await userEvent.click(screen.getByRole("button", { name: "Keep editing" }));
    const review = screen.getByRole("button", { name: "Review changes" });
    await waitFor(() => expect(review).toHaveFocus());
    await userEvent.click(screen.getByRole("button", { name: "Edit Archive" }));
    fireEvent.change(screen.getByLabelText("Definition label"), { target: { value: "New Archive" } });
    await userEvent.click(screen.getByRole("button", { name: "Add topic change" }));
    await userEvent.click(screen.getByRole("button", { name: "Remove correction 2" }));
    await userEvent.click(review);
    expect(screen.getByLabelText("Audit reason")).toHaveValue("Clarify storage");
    await userEvent.keyboard("{Escape}");
    await waitFor(() => expect(review).toHaveFocus());
    await userEvent.click(screen.getByRole("button", { name: "Remove correction 1" }));
    expect(screen.queryByText(/Revised Storage.*Database, Archive/)).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Review changes" })).toBeDisabled();

    expect(window.dispatchEvent(new Event("beforeunload", { cancelable: true }))).toBe(true);
    await userEvent.click(screen.getByRole("button", { name: "Edit Storage" }));
    fireEvent.change(screen.getByLabelText("Definition label"), { target: { value: "New Storage" } });
    await userEvent.click(screen.getByRole("button", { name: "Add topic change" }));
    await userEvent.click(review);
    expect(screen.getByLabelText("Audit reason")).toHaveValue("");
    await userEvent.click(screen.getByRole("button", { name: "Keep editing" }));

    await selectTab("Catalog");
    await userEvent.click(screen.getByRole("button", { name: "New topic" }));
    expect(screen.getByLabelText("Definition key")).toHaveValue("");
  });

  it("keeps historical override records readable in publication details", async () => {
	const response = topicResponse;
	const records = [
		{ id:"definition-a",kind:"topic",version:1,definition:{key:"a",label:"First classification",description:"A"} },
		{ id:"definition-b",kind:"topic",version:1,definition:{key:"b",label:"Second classification",description:"B"} },
		{ id:"assignment-a",kind:"assignment",version:1,assignment:{source:{kind:"evidence",id:"source-a",version:1},definition_id:"definition-a"} },
		{ id:"assignment-b",kind:"assignment",version:1,assignment:{source:{kind:"evidence",id:"source-b",version:1},definition_id:"definition-b"} },
		{ id:"correction-a",kind:"override",version:1,override:{action:"set_classification",definition_id:"definition-a",members:[{kind:"evidence",id:"source-a",version:1}]} },
		{ id:"correction-b",kind:"override",version:1,override:{action:"pin_definition",target_id:"definition-b"} },
	];
	vi.stubGlobal("fetch",vi.fn(async (url:string) => {
		if(url==="/ui/api/session")return response(session);
		if(url.includes("/records"))return response({records:records.filter(({kind})=>kind!=="override"),revision:1});
		if(url.includes("/status"))return response(coverage);
		if(url.endsWith("/publications/history-a"))return response({id:"history-a",revision:1,record_views:records});
		if(url.includes("/publications"))return response({publications:[{id:"history-a",revision:1,origin:"manager",reason:"Inspection history"}]});
		if(url.includes("/sources"))return response({sources:[]});return response({drafts:[]});
	}));
	render(<TopicsPanel api={new UserApi("key")} session={session} />);
	await screen.findByText("First classification", { selector: "strong" });
	expect(screen.queryByText("Target: Second classification (definition-b)")).toBeNull();
	await selectTab("History");
	fireEvent.click(screen.getByRole("button",{name:/Inspection history/}));
	await screen.findByText("Classification: First classification (definition-a)");
	expect(screen.getByText("Target: Second classification (definition-b)")).toBeVisible();
	expect(screen.queryByRole("button",{name:"Unpin definition"})).toBeNull();
  });

  it("preserves and clears an organizational topic parent outside the catalog page", () => {
    const onAdd=vi.fn();
    const target={id:"topic-child",kind:"topic" as const,version:3,retired:false,current:true,definition:{key:"child",label:"Child",description:"Organizational topic",parent_id:"outside-page"}};
    render(<TopicEditor records={[]} target={target} disabled={false} onAdd={onAdd}/>);
    expect(screen.getByLabelText("Definition parent")).toHaveValue("outside-page");
    expect(screen.queryByLabelText("Parent meaning")).not.toBeInTheDocument();
    fireEvent.change(screen.getByLabelText("Definition label"),{target:{value:"Revised"}});
    fireEvent.click(screen.getByRole("button",{name:"Add topic change"}));
    expect(onAdd.mock.calls[0][0].definition).toMatchObject({label:"Revised",parent_id:"outside-page"});
    fireEvent.change(screen.getByLabelText("Definition parent"),{target:{value:""}});
    fireEvent.click(screen.getByRole("button",{name:"Add topic change"}));
    expect(onAdd.mock.calls[1][0].definition).not.toHaveProperty("parent_id");
  });

});

function fillNewTopic() {
  fireEvent.change(screen.getByLabelText("Definition key"), { target: { value: "storage" } });
  fireEvent.change(screen.getByLabelText("Definition label"), { target: { value: "Storage" } });
  fireEvent.change(screen.getByLabelText("Definition description"), { target: { value: "Durable storage" } });
  fireEvent.click(screen.getByRole("button", { name: "Add topic change" }));
  fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
    fireEvent.change(screen.getByLabelText("Audit reason"), { target: { value: "Add storage vocabulary" } });
}

async function selectTab(name: string) {
  await userEvent.click(await screen.findByRole("tab", { name }));
}
