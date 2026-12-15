import { act, fireEvent, render, screen } from "@testing-library/react";
import { lazy, Suspense } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LoadingState, PanelErrorBoundary, PortalShell, SecretBox, UsageMeter } from "./components";

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("PanelErrorBoundary", () => {
  it("offers Reload when a lazy chunk fails to load", async () => {
    vi.spyOn(console, "error").mockImplementation(() => {});
    const reload = vi.fn();
    vi.stubGlobal("location", { ...window.location, reload });
    const Broken = lazy(() => Promise.reject(new TypeError("Failed to fetch dynamically imported module")));

    render(<PanelErrorBoundary><Suspense fallback={<LoadingState label="Loading panel" />}><Broken /></Suspense></PanelErrorBoundary>);

    expect(await screen.findByRole("heading", { name: "Panel unavailable" })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Reload" }));
    expect(reload).toHaveBeenCalledTimes(1);
  });

  it("renders a loaded lazy panel unchanged", async () => {
    const Loaded = lazy(async () => ({ default: () => <p>Panel content</p> }));

    render(<PanelErrorBoundary><Suspense fallback={<LoadingState label="Loading panel" />}><Loaded /></Suspense></PanelErrorBoundary>);

    expect(await screen.findByText("Panel content")).toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "Panel unavailable" })).not.toBeInTheDocument();
  });
});

describe("SecretBox", () => {
  it("resets copied feedback after a short delay", async () => {
    vi.useFakeTimers();
    vi.mocked(navigator.clipboard.writeText).mockResolvedValue(undefined);

    render(
      <SecretBox
        value=" dm_secret "
        valueLabel="Generated secret"
        copyLabel="Copy secret"
        dismissLabel="Dismiss secret"
        onDismiss={() => {}}
      />,
    );

    const copyButton = screen.getByRole("button", { name: "Copy secret" });
    await act(async () => {
      fireEvent.click(copyButton);
    });

    expect(navigator.clipboard.writeText).toHaveBeenCalledWith("dm_secret");
    expect(copyButton.querySelector(".lucide-check")).toBeInTheDocument();

    act(() => {
      vi.advanceTimersByTime(2000);
    });

    expect(copyButton.querySelector(".lucide-copy")).toBeInTheDocument();
  });
});

describe("LoadingState", () => {
  it("announces the loading label and renders animation parts", () => {
    render(<LoadingState label="Loading telemetry" compact />);

    const status = screen.getByRole("status");
    expect(status).toHaveTextContent("Loading telemetry");
    expect(status).toHaveClass("loading-state");
    expect(status).toHaveClass("compact");
    expect(status.querySelector(".loading-orbit")).toBeInTheDocument();
    expect(status.querySelectorAll(".loading-skeleton span")).toHaveLength(3);
  });
});

it("keeps collapsed links named and opens the shell command palette", async () => {
  const { container } = render(<PortalShell theme="light" title="Dense-Mem Control" icon={null} topbarActions={null}
    navLabel="Control navigation" navItemsLabel="Sections" detailLabel="Control workspace"
    navItems={[{ id: "logs", label: "Logs", active: true, icon: null, onClick: () => {} }]}><p>Log entries</p></PortalShell>);
  try {
    fireEvent.click(screen.getByRole("button", { name: "Collapse navigation" }));
    const expand = screen.getByRole("button", { name: "Expand navigation" });
    const link = screen.getByRole("link", { name: "Logs" });
    expect(expand).toHaveAttribute("aria-expanded", "false");
    expect(container.querySelector(".app-shell")).toHaveAttribute("data-sidebar-collapsed", "true");
    expect(link).not.toHaveAttribute("title");
    expect(link.querySelector("span")).toHaveClass("sr-only");
    fireEvent.keyDown(window, { key: "k", metaKey: true });
    expect(await screen.findByRole("combobox", { name: "Find a section or team" })).toHaveFocus();
  } finally {
    localStorage.removeItem("denseMem.controlSidebar");
  }
});

describe("UsageMeter", () => {
  it("preserves exact overrun counts while bounding the visual progress", () => {
    render(<UsageMeter label="Charged input" value={1200} limit={1000} detail="900 reported · 300 reserved" />);
    const meter = screen.getByRole("progressbar", { name: "Charged input" });
    expect(meter).toHaveAttribute("aria-valuenow", "100");
    expect(meter).toHaveAttribute("aria-valuetext", "1,200 of 1,000");
    expect(screen.getByText("900 reported · 300 reserved")).toBeVisible();
  });

  it("shows zero counts without inventing a coverage percentage", () => {
    render(<UsageMeter label="Organized / eligible" value={0} limit={0} detail="No eligible records discovered" />);
    expect(screen.queryByRole("progressbar")).not.toBeInTheDocument();
    expect(screen.getByText("No eligible records discovered")).toBeVisible();
    expect(screen.getByText("/ 0").parentElement).toHaveTextContent("0 / 0");
  });
});

it.each(["/ui?section=connected-apps", "/lab/ui?section=connected-apps", "/lab/ui/?section=connected-apps"])("keeps the skip link on %s when HTML sets a base", (location) => {
  const previous = window.location.pathname + window.location.search + window.location.hash;
  const base = document.createElement("base");
  base.href = location.startsWith("/lab/") ? "/lab/ui/" : "/ui/";
  document.head.append(base);
  window.history.replaceState({}, "", location);
  try {
    render(<PortalShell theme="light" title="Knowledge" icon={null} topbarActions={null} navLabel="Knowledge navigation" navItemsLabel="Sections" detailLabel="Content" navItems={[]}><p>Content</p></PortalShell>);
    const link = screen.getByRole("link", { name: "Skip to content" });
    expect(link.getAttribute("href")).toBe(`${location}#portal-content`);
    const target = new URL((link as HTMLAnchorElement).href);
    expect(target.pathname + target.search).toBe(location);
    expect(target.hash).toBe("#portal-content");
  } finally {
    base.remove();
    window.history.replaceState({}, "", previous);
  }
});
