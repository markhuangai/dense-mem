import { act, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ControlApi } from "../api";
import type { ProviderTestResult } from "../onboarding-types";
import { OnboardingPanel } from "./OnboardingPanel";

const ready = { viewer:"token_session",selection:"none",steps:[{
  id:"team",required:true,state:"missing",reason:"no_teams",next_action:"Create a team in the team directory.",
}] } as const;
const result: ProviderTestResult = {
  run_id:"fixture-run",completed_at:"2026-12-20T03:00:00Z",
  steps:[{id:"embedding",state:"verified",reason:"validated",next_action:"Continue",attempts:1}],
};

describe("Control onboarding panel",()=>{
  afterEach(() => {
    vi.restoreAllMocks();
    localStorage.removeItem("denseMem.controlGuidedSetup");
  });

  it("keeps keyboard focus when dismissing an incomplete checklist and reopening it", async () => {
    const user = userEvent.setup();
    const api = { onboarding: vi.fn().mockResolvedValue(ready), testOnboardingProvider: vi.fn() } as unknown as ControlApi;
    render(<OnboardingPanel api={api} onOpen={vi.fn()} />);
    await screen.findByText("Create a team in the team directory.");
    await user.tab();
    expect(screen.getByRole("button", { name: "Dismiss guided setup" })).toHaveFocus();
    await user.keyboard("{Enter}");
    expect(screen.queryByRole("region", { name: "Guided setup" })).not.toBeInTheDocument();
    expect(screen.queryByText("Check provider compatibility")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Show guided setup" })).toHaveFocus();
    expect(localStorage.getItem("denseMem.controlGuidedSetup")).toBe("dismissed");

    await user.keyboard(" ");
    expect(screen.getByRole("button", { name: "Dismiss guided setup" })).toHaveFocus();
    await screen.findByText("Create a team in the team directory.");
    expect(localStorage.getItem("denseMem.controlGuidedSetup")).toBeNull();
    expect(api.onboarding).toHaveBeenCalledTimes(2);
    expect(api.testOnboardingProvider).not.toHaveBeenCalled();
  });

  it("warns about quota and ignores a provider result after explicit cancellation", async () => {
    let finish!: (value: ProviderTestResult) => void;
    const probe = vi.fn((_signal: AbortSignal) => new Promise<ProviderTestResult>((resolve) => { finish = resolve; }));
    const api = { onboarding: vi.fn().mockResolvedValue(ready), testOnboardingProvider: probe } as unknown as ControlApi;
    render(<OnboardingPanel api={api} onOpen={vi.fn()} />);
    await userEvent.click(screen.getByText("Check provider compatibility"));
    expect(screen.getByText(/It can use provider quota/)).toBeVisible();
    expect(probe).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole("button", { name: "Test providers" }));
    await userEvent.click(screen.getByRole("button", { name: "Cancel provider test" }));
    expect(probe.mock.calls[0][0].aborted).toBe(true);
    await act(async () => finish(result));
    expect(screen.queryByText(result.run_id)).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Test providers" })).toBeEnabled();
  });

  it.each(["dismiss and reopen", "switch teams"])("cancels both requests and ignores late results on %s", async (action) => {
    let finishRead!: (value: typeof ready) => void;
    let finishProbe!: (value: ProviderTestResult) => void;
    const onboarding = vi.fn().mockReturnValueOnce(new Promise<typeof ready>((resolve) => { finishRead = resolve; }))
      .mockResolvedValue({ ...ready, steps: [{ ...ready.steps[0], state: "configured", next_action: "Check current credentials." }] });
    const probe = vi.fn().mockReturnValue(new Promise<ProviderTestResult>((resolve) => { finishProbe = resolve; }));
    const api = { onboarding, testOnboardingProvider: probe } as unknown as ControlApi;
    const { rerender } = render(<OnboardingPanel key="a" api={api} teamID="a" onOpen={vi.fn()} />);
    await userEvent.click(screen.getByText("Check provider compatibility"));
    await userEvent.click(screen.getByRole("button", { name: "Test providers" }));
    expect(screen.getByRole("button", { name: "Test providers" })).toBeDisabled();
    if (action === "switch teams") {
      rerender(<OnboardingPanel key="b" api={api} teamID="b" onOpen={vi.fn()} />);
    } else {
      await userEvent.click(screen.getByRole("button", { name: "Dismiss guided setup" }));
      await userEvent.click(screen.getByRole("button", { name: "Show guided setup" }));
    }
    expect(onboarding.mock.calls.map(([team]) => team)).toEqual(["a", action === "switch teams" ? "b" : "a"]);
    expect(onboarding.mock.calls[0][1].aborted).toBe(true);
    expect(probe.mock.calls[0][0].aborted).toBe(true);
    await screen.findByText("Check current credentials.");
    await act(async () => { finishRead(ready); finishProbe(result); });
    expect(screen.getByText("Check current credentials.")).toBeVisible();
    expect(screen.queryByText(ready.steps[0].next_action)).not.toBeInTheDocument();
    expect(screen.queryByText("fixture-run")).not.toBeInTheDocument();
    expect(probe).toHaveBeenCalledTimes(1);
  });

  it("keeps the toggle usable and reports when a choice cannot be saved", async () => {
    const blocked = () => { throw new DOMException("Storage unavailable", "SecurityError"); };
    vi.spyOn(Storage.prototype, "getItem").mockImplementationOnce(blocked);
    const api = { onboarding: vi.fn().mockRejectedValue(new Error("offline")) } as unknown as ControlApi;
    render(<OnboardingPanel api={api} onOpen={vi.fn()} />);
    await screen.findByText(/Setup status unavailable/);
    vi.spyOn(Storage.prototype, "setItem").mockImplementationOnce(blocked);
    await userEvent.click(screen.getByRole("button", { name: "Dismiss guided setup" }));
    expect(screen.getByRole("status")).toHaveTextContent(/may reset/);
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Show guided setup" }));
    await screen.findByText(/Setup status unavailable/);
    expect(screen.queryByText(/may reset/)).not.toBeInTheDocument();
  });

  it("shows missing setup without sending any provider request and uses existing navigation",async()=>{
    const api={onboarding:vi.fn().mockResolvedValue(ready),testOnboardingProvider:vi.fn().mockResolvedValue(result)} as unknown as ControlApi;
    const onOpen=vi.fn();
    render(<OnboardingPanel api={api} onOpen={onOpen}/>);
    await screen.findByText("Create a team in the team directory.");
    expect(api.testOnboardingProvider).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole("button",{name:"Private diagnostics"}));
    expect(onOpen).toHaveBeenCalledWith("logs");
    const guide=screen.getByRole("region",{name:"Guided setup"});
    await userEvent.click(within(guide).getByText("Check provider compatibility"));
    await userEvent.click(within(guide).getByRole("button",{name:"Test providers"}));
    await screen.findByText("fixture-run");
    expect(api.testOnboardingProvider).toHaveBeenCalledTimes(1);
  });

  it.each([
    ["sso", "Administrator SSO session"],
    ["token_session", "Control token session"],
    ["control_token", "Direct Control token"],
  ])("shows authenticated %s access separately from configured identity providers", async (viewer, label) => {
    const api = { onboarding: vi.fn().mockResolvedValue({ ...ready, viewer, steps: [{
      id: "admin_sso", required: false, state: "configured", reason: "configured", next_action: "SSO is configured.",
    }] }) } as unknown as ControlApi;
    render(<OnboardingPanel api={api} onOpen={vi.fn()} />);
    expect(await screen.findByText(`Control access: ${label}`)).toBeVisible();
    expect(screen.getByText("SSO is configured.")).toBeVisible();
  });

  it("reports optional read failure and retries on request",async()=>{
    const onboarding=vi.fn().mockRejectedValueOnce(new Error("network fixture")).mockResolvedValueOnce(ready);
    const api={onboarding} as unknown as ControlApi;
    render(<OnboardingPanel api={api} onOpen={vi.fn()}/>);
    expect(await screen.findByRole("alert")).toHaveTextContent("You can still use Control administration.");
    await userEvent.click(screen.getByRole("button",{name:"Retry setup status"}));
    await screen.findByText("Create a team in the team directory.");
    expect(onboarding).toHaveBeenCalledTimes(2);
  });
});
