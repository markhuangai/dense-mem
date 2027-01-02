import { render, screen, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import type { ControlApi } from "../api";
import { HeadingStatusPanel } from "./HeadingStatusPanel";

it("shows counted items separately from vectors without Equivalence controls", async () => {
  const getSearchConvergence = vi.fn().mockResolvedValue({ headings: {
    discovered: true, completed: 2, remaining: 3, skipped: 4, failed: 1, vectors: 9, retrying: 2,
  } });
  render(<HeadingStatusPanel api={{ getSearchConvergence } as unknown as ControlApi} />);
  const panel = within(screen.getByRole("region", { name: "Search headings" }));
  expect(await panel.findByText(/2 are complete, 3 remain/)).toBeVisible();
  expect(panel.getByText(/9 passage vectors saved/)).toBeVisible();
  expect(panel.queryByRole("button")).toBeNull();
});

it("does not claim zero outstanding items when status fails", async () => {
  const getSearchConvergence = vi.fn().mockRejectedValue(new Error("offline"));
  render(<HeadingStatusPanel api={{ getSearchConvergence } as unknown as ControlApi} />);
  expect(await screen.findByText("Heading progress unavailable")).toBeVisible();
});

it("distinguishes incomplete discovery from zero", async () => {
  const getSearchConvergence = vi.fn().mockResolvedValue({ headings: { discovered: false, remaining: 0, vectors: 0, retrying: 0 } });
  render(<HeadingStatusPanel api={{ getSearchConvergence } as unknown as ControlApi} />);
  expect(await screen.findByText(/remaining total is unknown/)).toBeVisible();
  expect(screen.queryByText(/0 remain/)).toBeNull();
});
