import { act, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";
import { SearchPanel } from "./SearchPanel";
import { RecallPayload, UserApi } from "./api";

function payload(): RecallPayload {
  return {
    recall_id: "recall-1",
    results: [
      { evidence_id: "one", rank: 1, context: "Exact café Evidence.", source: "notes", equivalent_evidence_ids: ["equivalent"], equivalents_truncated: false, space_kind: "private", created_at: "2026-11-01T00:00:00Z" },
      { evidence_id: "two", rank: 2, context: "Another original observation.", source: "journal", equivalent_evidence_ids: [], equivalents_truncated: false, space_kind: "team_shared", created_at: "2026-11-02T00:00:00Z" },
    ],
    conflicts: [], search_states: { evidence: "current" }, degradations: [],
  };
}

async function search() {
  await userEvent.type(screen.getByLabelText("Keyword"), "postgres");
  await userEvent.click(screen.getByRole("button", { name: "Search" }));
  return screen.findByRole("listbox", { name: "Recall result list" });
}

describe("Evidence-only SearchPanel", () => {
  it("requires a query and shows exact Evidence", async () => {
    const recall = vi.fn().mockResolvedValue(payload());
    render(<SearchPanel api={{ recall } as unknown as UserApi} />);
    await userEvent.click(screen.getByRole("button", { name: "Search" }));
    expect(screen.getByRole("alert")).toHaveTextContent("Query is required.");
    expect(recall).not.toHaveBeenCalled();
    const list = await search();
    expect(within(list).getAllByRole("option")).toHaveLength(2);
    expect(list).toHaveTextContent("Exact café Evidence.");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.getByText("Results for “postgres”")).toBeVisible();
    expect(recall).toHaveBeenCalledWith("postgres", 10);
  });

  it("filters by source, sorts by date, and opens Evidence details by keyboard", async () => {
    render(<SearchPanel api={{ recall: vi.fn().mockResolvedValue(payload()) } as unknown as UserApi} />);
    const list = await search();
    await userEvent.selectOptions(screen.getByLabelText("Sort"), "date");
    expect(within(list).getAllByRole("option")[0]).toHaveTextContent("Another original observation.");
    await userEvent.selectOptions(screen.getByLabelText("Source"), "notes");
    const option = within(list).getByRole("option");
    option.focus();
    await userEvent.keyboard("{Enter}");
    const details = await screen.findByRole("dialog", { name: "Evidence details" });
    expect(details).toHaveTextContent("Private");
    expect(details).toHaveTextContent("equivalent");
    expect(details).toHaveTextContent("Exact café Evidence.");
  });

  it("sorts precise UTC dates stably and restores filtered relevance without changing selection", async () => {
    const response = payload();
    const dates = [undefined, "2026-11-01T00:00:00Z", "2026-11-01T00:00:00.1234Z", "2026-11-01T00:00:00.123456Z", "2026-11-01T00:00:00.1Z", "2026-11-01T00:00:00.1234Z"];
    response.results = dates.map((created_at, index) => ({
      ...response.results[0], evidence_id: `date-${index}`, context: `Record ${index}`,
      rank: index + 1, created_at,
    }));
    response.results.push({ ...response.results[0], evidence_id: "other", context: "Other source", source: "journal" });
    const recall = vi.fn().mockResolvedValue(response);
    render(<SearchPanel api={{ recall } as unknown as UserApi} />);
    const list = await search();
    const order = () => within(list).getAllByRole("option").map((option) => option.querySelector("p")?.textContent);
    await userEvent.selectOptions(screen.getByLabelText("Source"), "notes");
    await userEvent.click(within(list).getAllByRole("option")[2]);
    await userEvent.click(within(await screen.findByRole("dialog", { name: "Evidence details" })).getByRole("button", { name: "Close details panel" }));
    await userEvent.selectOptions(screen.getByLabelText("Sort"), "date");
    expect(order()).toEqual(["Record 3", "Record 2", "Record 5", "Record 4", "Record 1", "Record 0"]);
    expect(within(list).getByRole("option", { selected: true })).toHaveTextContent("Record 2");
    await userEvent.selectOptions(screen.getByLabelText("Sort"), "relevance");
    expect(order()).toEqual(dates.map((_, index) => `Record ${index}`));
    expect(screen.getByLabelText("Source")).toHaveValue("notes");
    expect(within(list).getByRole("option", { selected: true })).toHaveTextContent("Record 2");
    expect(recall).toHaveBeenCalledTimes(1);
  });

  it("returns focus to the result that opened the compact sheet by click, Enter or Space", async () => {
    render(<SearchPanel api={{ recall: vi.fn().mockResolvedValue(payload()) } as unknown as UserApi} />);
    const list = await search();
    const [first, second] = within(list).getAllByRole("option");

    await userEvent.click(first);
    await userEvent.click(within(await screen.findByRole("dialog", { name: "Evidence details" })).getByRole("button", { name: "Close details panel" }));
    expect(first).toHaveFocus();

    for (const key of ["{Enter}", " "]) {
      second.focus();
      await userEvent.keyboard(key);
      await screen.findByRole("dialog", { name: "Evidence details" });
      await userEvent.keyboard("{Escape}");
      expect(second).toHaveFocus();
    }
  });

  it("retries the applied query and exposes partial context only on selection", async () => {
    const response = payload();
    response.results[0].context_truncated = true;
    const recall = vi.fn().mockRejectedValueOnce(new Error("Lookup failed")).mockResolvedValue(response);
    render(<SearchPanel api={{ recall } as unknown as UserApi} />);
    await userEvent.type(screen.getByLabelText("Keyword"), "postgres{Enter}");
    await screen.findByText(/Lookup failed/);
    await userEvent.type(screen.getByLabelText("Keyword"), " draft");
    await userEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(recall).toHaveBeenLastCalledWith("postgres", 10);
    const row = within(await screen.findByRole("listbox")).getAllByRole("option")[0];
    expect(row).toHaveTextContent("Context truncated");
    expect(screen.queryByRole("dialog")).toBeNull();
    await userEvent.click(row);
    const details = await screen.findByRole("dialog", { name: "Evidence details" });
    expect(details).toHaveTextContent("Context truncated");
    expect(within(details).getByRole("button", { name: "Close details panel" })).toHaveFocus();
    await userEvent.keyboard("{Escape}");
    expect(row).toHaveFocus();
  });

  it("reports conflicts and optional degradation visibly", async () => {
    const response = payload();
    response.degradations = [{ code: "rerank_unavailable", message: "Reranking is unavailable." }];
    response.conflicts = [{ conflict_id: "conflict", status: "open" }];
    const recall = vi.fn().mockResolvedValue(response);
    render(<SearchPanel api={{ recall } as unknown as UserApi} />);
    const list = await search();
    expect(screen.getByText("Reranking is unavailable.")).toBeInTheDocument();
    expect(screen.getByText("1 Evidence conflicts are included in this recall.")).toBeInTheDocument();
    expect(list).toHaveTextContent("Exact café Evidence.");
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("ignores a late response after the authenticated API changes", async () => {
    let finish!: (value: RecallPayload) => void;
    const pending = new Promise<RecallPayload>((resolve) => { finish = resolve; });
    const first = { recall: vi.fn().mockReturnValue(pending) } as unknown as UserApi;
    const second = { recall: vi.fn().mockResolvedValue({ ...payload(), results: [] }) } as unknown as UserApi;
    const view = render(<SearchPanel api={first} />);
    await userEvent.type(screen.getByLabelText("Keyword"), "first team");
    await userEvent.click(screen.getByRole("button", { name: "Search" }));
    view.rerender(<SearchPanel api={second} />);
    await act(async () => { finish(payload()); await pending; });
    expect(screen.queryByText("Exact café Evidence.")).not.toBeInTheDocument();
  });
});
