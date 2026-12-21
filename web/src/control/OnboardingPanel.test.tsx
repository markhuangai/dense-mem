import { act, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";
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

  it("aborts an in-flight result when leaving that team and never paints it into another",async()=>{
    let release:(value:ProviderTestResult)=>void=()=>{};
    const probe=vi.fn((_signal:AbortSignal)=>new Promise<ProviderTestResult>((resolve)=>{release=resolve;}));
    const api={onboarding:vi.fn().mockResolvedValue(ready),testOnboardingProvider:probe} as unknown as ControlApi;
    const {rerender}=render(<OnboardingPanel key="a" api={api} teamID="a" onOpen={vi.fn()}/>);
    await userEvent.click(screen.getByText("Check provider compatibility"));
    await userEvent.click(screen.getByRole("button",{name:"Test providers"}));
    expect(screen.getByRole("button",{name:"Test providers"})).toBeDisabled();
    rerender(<OnboardingPanel key="b" api={api} teamID="b" onOpen={vi.fn()}/>);
    expect(probe.mock.calls[0][0].aborted).toBe(true);
    await act(async()=>release(result));
    expect(screen.queryByText("fixture-run")).not.toBeInTheDocument();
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
