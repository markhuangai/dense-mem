import { act, fireEvent, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";
import type { UserOnboarding } from "../onboarding-types";
import { OnboardingConnection } from "./OnboardingConnection";
import { UserPortalApp } from "./App";
import { jsonResponse } from "./App.test-helpers";
import type { UserApi } from "./api";

const base = "https://memory.example.test";
const view:UserOnboarding={viewer:"key",memory_access:{private:{read:true,write:true},team_shared:{read:true,write:false}},
  can_manage_personal:false,can_manage_team:true,can_rotate_key:false,
  steps:[{id:"employee_sso",required:false,state:"missing",reason:"no_employee_provider",next_action:"Ask your private Control operator for a team credential."}],
  connection:{contract:"dense-mem.v2.8.0",resource:base+"/mcp",allow_browser_key_fallback:false,allow_oauth:false,oauth_mode:"unavailable",
    requests:{ recall_memory:{query:"test"},trace_memory:{evidence_id:"<returned_evidence_id>"} }}};

describe("user onboarding connection",()=>{
  it("guides a signed-out first-time user to their private operator without a Control URL", async () => {
    sessionStorage.clear();
    const fetch = vi.fn(async (input: RequestInfo | URL) => String(input).endsWith("/sso/providers")
      ? jsonResponse({ data: [] })
      : jsonResponse({ message: "Authentication required" }, 401));
    vi.stubGlobal("fetch", fetch);
    try {
      render(<UserPortalApp />);
      const guidance = await screen.findByText(/No key yet.*private Control operator for a team key/);
      expect(guidance.querySelector("a")).toBeNull();
      expect(guidance.textContent).not.toMatch(/https?:\/\/|\/control/);
      await userEvent.type(screen.getByLabelText("API key"), "fixture-entry");
      expect(screen.queryByText(/No key yet/)).not.toBeInTheDocument();
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("keeps an SSO manager in team administration rather than directing them to personal credentials", async () => {
    const api={onboarding:vi.fn().mockResolvedValue({...view,viewer:"sso",can_manage_team:true})} as unknown as UserApi;
    render(<OnboardingConnection api={api} ordinaryBase={base} canShowCredential onClose={vi.fn()}/>);
    expect(await screen.findByRole("link",{name:"Open ordinary team administration"})).toBeVisible();
    expect(screen.queryByRole("link",{name:"Open My credentials"})).not.toBeInTheDocument();
  });

  it("shows ordinary manager administration but never grants personal setup to a key",async()=>{
    const api={onboarding:vi.fn().mockResolvedValue(view)} as unknown as UserApi;
    render(<OnboardingConnection api={api} ordinaryBase={base} canShowCredential={true} onClose={vi.fn()}/>);
    expect(await screen.findByRole("link",{name:"Open ordinary team administration"})).toHaveAttribute("href","?section=team");
    expect(screen.queryByRole("link",{name:"Open My credentials"})).not.toBeInTheDocument();
    expect(screen.getByRole("option",{name:"Caller OAuth access token"})).toBeDisabled();
    const copy=screen.getByTestId("onboarding-copy-text").textContent;
    await userEvent.click(screen.getByRole("button",{name:"Copy client example"}));
    expect(navigator.clipboard.writeText).toHaveBeenCalledWith(copy);
    expect(copy).not.toContain("dmoa_");
    expect(screen.getByText(/ask your private Control operator/i)).toHaveTextContent("team credential");
  });

  it("copies the exact named resource and distinguishes the external OAuth audience", async () => {
    const configured = "https://Memory.Example.test:443";
    const resource = configured + "/mcp";
    const named = resource + "/c/dense-mem-setup";
    const api = { onboarding: vi.fn().mockResolvedValue({
      ...view,
      connection: { ...view.connection, resource, named_resource: named, allow_oauth: true, oauth_mode: "external" },
    }) } as unknown as UserApi;
    render(<OnboardingConnection api={api} ordinaryBase={configured} canShowCredential onClose={vi.fn()} />);

    expect(await screen.findByText(/A named path does not create a separate audience/)).toHaveTextContent("configured issuer");
    expect(screen.queryByText(/Each alias signs in separately/)).not.toBeInTheDocument();
    await userEvent.selectOptions(screen.getByLabelText("Integration authorization"), "oauth");
    await userEvent.selectOptions(screen.getByLabelText("Integration resource"), "named");
    const copy = screen.getByTestId("onboarding-copy-text").textContent;
    expect(copy).toContain(`const endpoint = new URL("${named}");`);
    await userEvent.click(screen.getByRole("button", { name: "Copy client example" }));
    expect(navigator.clipboard.writeText).toHaveBeenCalledWith(copy);
  });

  it("only prompts for keys that the selected example can use", async () => {
    const requests = {
      ...view.connection.requests,
      remember: { target_space: "private" },
      ingest_session: { events: [{ text: "Ari uses Go." }] },
    };
    const api = { onboarding: vi.fn().mockResolvedValue({
      ...view, connection: { ...view.connection, requests },
    }) } as unknown as UserApi;
    render(<OnboardingConnection api={api} ordinaryBase={base} canShowCredential onClose={vi.fn()} />);

    expect(await screen.findByText(/set and retain DENSEMEM_REMEMBER_KEY/)).toHaveTextContent("DENSEMEM_SESSION_KEY");
    await userEvent.selectOptions(screen.getByLabelText("Integration client"), "adk");
    expect(screen.getByText(/set and retain DENSEMEM_SESSION_KEY/)).not.toHaveTextContent("DENSEMEM_REMEMBER_KEY");
    await userEvent.selectOptions(screen.getByLabelText("Integration client"), "langchain");
    expect(screen.getByText(/This example only reads/)).not.toHaveTextContent(/DENSEMEM_(REMEMBER|SESSION)_KEY/);
  });

  it("copies a configured HTTP localhost URL but hides aliases and runnable auth choices", async () => {
    const local = "http://localhost:80/mcp";
    const api = { onboarding: vi.fn().mockResolvedValue({
      ...view,
      connection: { ...view.connection, resource: local, named_resource: local + "/c/dense-mem-setup", allow_oauth: true },
    }) } as unknown as UserApi;
    render(<OnboardingConnection api={api} ordinaryBase="http://localhost:80" canShowCredential onClose={vi.fn()} />);

    expect(await screen.findByText("Runnable client examples require HTTPS or a literal loopback IP address.")).toBeVisible();
    expect(screen.getByLabelText("MCP URL")).toHaveTextContent(local);
    await userEvent.click(screen.getByRole("button", { name: "Copy MCP URL" }));
    expect(navigator.clipboard.writeText).toHaveBeenCalledWith(local);
    expect(screen.queryByLabelText("MCP connection alias URL")).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Integration authorization")).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Copy client example" })).not.toBeInTheDocument();
  });

  it("copies the exact escaped hostname from the signed-in session when the setup read fails", async () => {
    const configured = "https://b%C3%BCcher.example";
    const api = { onboarding: vi.fn().mockRejectedValue(new Error("status unavailable")) } as unknown as UserApi;
    render(<OnboardingConnection api={api} ordinaryBase={configured} canShowCredential onClose={vi.fn()} />);
    expect(await screen.findByRole("alert")).toHaveTextContent("Setup status unavailable");
    expect(screen.getByLabelText("MCP URL")).toHaveTextContent(configured + "/mcp");
    await userEvent.click(screen.getByRole("button", { name: "Copy MCP URL" }));
    expect(navigator.clipboard.writeText).toHaveBeenCalledWith(configured + "/mcp");
    expect(screen.queryByRole("button", { name: "Copy client example" })).not.toBeInTheDocument();
  });

  it.each([
    "", "http://memory.example.test", "https://memory.example.test/other/../lab", "https://memory.example.test/lab?query",
  ])(
    "does not invent a browser URL when setup fails and the authenticated session base is %j",
    async (ordinaryBase) => {
      const api = { onboarding: vi.fn().mockRejectedValue(new Error("status unavailable")) } as unknown as UserApi;
      render(<OnboardingConnection api={api} ordinaryBase={ordinaryBase} canShowCredential onClose={vi.fn()} />);

      expect(await screen.findByRole("alert")).toHaveTextContent("Setup status unavailable");
      expect(screen.queryByLabelText("MCP URL")).not.toBeInTheDocument();
      expect(screen.queryByRole("button", { name: "Copy MCP URL" })).not.toBeInTheDocument();
      expect(screen.queryByText(/This browser address supports/)).not.toBeInTheDocument();
    },
  );

  it("copies exact multiline code by selection and shows manual instructions if neither copy method works", async () => {
    const api = { onboarding: vi.fn().mockResolvedValue(view) } as unknown as UserApi;
    const clipboard = vi.spyOn(navigator.clipboard, "writeText").mockRejectedValue(new Error("clipboard unavailable"));
    const priorCommand = Object.getOwnPropertyDescriptor(document, "execCommand");
    const selected: string[] = [];
    const fallback = vi.fn((_command: string) => {
      const active = document.activeElement;
      selected.push(active instanceof HTMLTextAreaElement
        ? active.value.slice(active.selectionStart, active.selectionEnd)
        : "");
      return selected.length === 1;
    });
    Object.defineProperty(document, "execCommand", { configurable: true, value: fallback });
    try {
      render(<OnboardingConnection api={api} ordinaryBase={base} canShowCredential onClose={vi.fn()} />);
      const displayed = await screen.findByTestId("onboarding-copy-text");
      const example = displayed.textContent ?? "";
      expect(example).toContain("\n\nconst endpoint");
      expect(example).toMatch(/\n +await client\.connect\(/);
      const button = screen.getByRole("button", { name: "Copy client example" });

      fireEvent.click(button);
      expect(await screen.findByText("Client example copied.")).toBeVisible();
      expect(clipboard).toHaveBeenNthCalledWith(1, example);
      expect(fallback).toHaveBeenNthCalledWith(1, "copy");
      expect(selected).toEqual([example]);
      expect(document.querySelector("textarea")).toBeNull();

      fireEvent.click(button);
      expect(await screen.findByRole("alert")).toHaveTextContent("Could not copy the client example. Select the code above and copy it manually.");
      expect(clipboard).toHaveBeenNthCalledWith(2, example);
      expect(fallback).toHaveBeenNthCalledWith(2, "copy");
      expect(selected).toEqual([example, example]);
      expect(screen.queryByText("Client example copied.")).not.toBeInTheDocument();
      expect(displayed.textContent).toBe(example);
      expect(document.querySelector("textarea")).toBeNull();
    } finally {
      clipboard.mockRestore();
      if (priorCommand) Object.defineProperty(document, "execCommand", priorCommand);
      else Reflect.deleteProperty(document, "execCommand");
    }
  });

  it("clears pending state on actor/API change and shows SSO personal links only after the fresh result",async()=>{
    let resolveOld:(value:UserOnboarding)=>void=()=>{};
    const old=vi.fn((_signal:AbortSignal)=>new Promise<UserOnboarding>(resolve=>{resolveOld=resolve;}));
    const api={onboarding:old} as unknown as UserApi;
    const changed={onboarding:vi.fn().mockResolvedValue({...view,viewer:"sso",can_manage_team:false,can_manage_personal:true,
      connection:{...view.connection,resource:undefined}})} as unknown as UserApi;
    const {rerender}=render(<OnboardingConnection api={api} ordinaryBase={base} canShowCredential onClose={vi.fn()}/>);
    await screen.findByRole("status");
    rerender(<OnboardingConnection api={changed} ordinaryBase={base} canShowCredential onClose={vi.fn()}/>);
    expect(old.mock.calls[0][0].aborted).toBe(true);
    await act(async()=>resolveOld(view));
    expect(await screen.findByRole("link",{name:"Open My credentials"})).toBeVisible();
    expect(screen.queryByRole("link",{name:"Open ordinary team administration"})).not.toBeInTheDocument();
    expect(screen.queryByRole("button",{name:"Copy client example"})).not.toBeInTheDocument();
    expect(screen.queryByRole("button",{name:"Copy MCP URL"})).not.toBeInTheDocument();
  });
});
