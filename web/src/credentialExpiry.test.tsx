import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ControlApi } from "./api";
import { UserApi, type UserCredential, type UserSession } from "./user/api";
import { TeamCredentialsPanel } from "./control/TeamCredentialsPanel";
import { TeamManagementPanel } from "./user/TeamManagementPanel";
import { jsonResponse, keyA, profileA } from "./App.test-helpers";

import { PortalEnvironment, usePortalNavigation } from "./ui/navigation";
import { credentialExpiryInput } from "./credentialExpiry";
import { authorizationHeader } from "./user/App.test-helpers";

function LeaveForm() {
  const { navigate } = usePortalNavigation();
  return <button onClick={() => void navigate({ section: "logs" })}>Leave form</button>;
}

function unloadPrevented() {
  const event = new Event("beforeunload", { cancelable: true });
  window.dispatchEvent(event);
  return event.defaultPrevented;
}

afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

it.each(["not-a-date", "2099-02-30T09:10"])("rejects invalid UTC expiry %s instead of an indefinite credential", (value) => {
  expect(() => credentialExpiryInput(value)).toThrow("Enter a valid expiration date and time in UTC.");
});

for (const portal of ["Control", "Knowledge"] as const) {
  describe(`${portal} team credential expiry`, () => {
    it("serializes UTC, preserves failed drafts, clears success and omits blank expiry", async () => {
      const inputs: Record<string, unknown>[] = [];
      let fail = true;
      const credential: UserCredential = { ...keyA(), key_suffix: "abc123", scopes: ["read", "write"], expires_at: "2099-07-08T09:10:00Z" };
      vi.stubGlobal("fetch", vi.fn(async (_url, init?: RequestInit) => {
        expect(authorizationHeader(init)).toBe(`Bearer ${portal === "Control" ? "test-token" : "test-key"}`);
        if (init?.method === "POST") {
          inputs.push(JSON.parse(String(init.body)));
          if (fail) return jsonResponse({ message: "Creation unavailable" }, 503);
          return jsonResponse({ data: { credential, api_key: "test-only-key" } }, 201);
        }
        return jsonResponse({ data: [credential, { ...keyA(), id: "indefinite", name: "Indefinite", expires_at: null }], pagination: { total: 2, limit: 100, offset: 0 } });
      }));
      if (portal === "Control") {
        render(<PortalEnvironment><LeaveForm /><TeamCredentialsPanel api={new ControlApi("test-token")} team={profileA} /></PortalEnvironment>);
      } else {
        const session: UserSession = {
          team: profileA,
          memory_access: credential.memory_access,
          membership: { team_id: profileA.id, name: "Manager", role: "manager", grants: ["read", "write"] },
          credential,
          teams: [],
          personal_credentials: [],
          public_base_url: "https://memory.example.test",
        };
        render(<PortalEnvironment><LeaveForm /><TeamManagementPanel api={new UserApi("test-key")} session={session} onTeamUpdated={() => {}} /></PortalEnvironment>);
      }
      await screen.findByText("2099-07-08 09:10:00 UTC");
      const column = screen.getAllByRole("columnheader").indexOf(screen.getByRole("columnheader", { name: "Expires (UTC)" }));
      const expiringRow = screen.getByLabelText(`Credential name ${credential.name}`, { exact: true }).closest("tr")!;
      const indefiniteRow = screen.getByLabelText("Credential name Indefinite", { exact: true }).closest("tr")!;
      expect(within(expiringRow).getAllByRole("cell")[column]).toHaveTextContent(/^2099-07-08 09:10:00 UTC$/);
      expect(within(indefiniteRow).getAllByRole("cell")[column]).toHaveTextContent(/^Never$/);
      async function openForm() {
        if (portal === "Knowledge") {
          const open = screen.getByRole("button", { name: "New member credential" });
          await waitFor(() => expect(open).toBeEnabled());
          fireEvent.click(open);
        }
        return screen.findByLabelText("Expiration (UTC, optional)");
      }
      const expiry = await openForm();
      const submitButton = () => screen.getByRole("button", { name: portal === "Control" ? "Create credential" : "Create member credential" });
      const submit = submitButton();
      expect(expiry).toHaveValue("");
      expect(expiry).toHaveAttribute("type", "datetime-local");
      await waitFor(() => expect(submit).toBeEnabled());
      expect(unloadPrevented()).toBe(false);
      fireEvent.change(expiry, { target: { value: "2099-07-08T09:10" } });
      expect(unloadPrevented()).toBe(true);
      fireEvent.click(screen.getByRole("button", { name: portal === "Control" ? "Leave form" : "Close details panel" }));
      expect(await screen.findByRole("alertdialog")).toHaveAccessibleName("Discard unsaved changes?");
      fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
      await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
      expect(expiry).toHaveValue("2099-07-08T09:10");
      expect(window.location.search).toBe("");
      fireEvent.change(expiry, { target: { value: "2000-01-01T00:00" } });
      fireEvent.click(submit);
      expect(await screen.findByRole("alert")).toHaveTextContent("Expiration must be in the future (UTC).");
      expect(inputs).toHaveLength(0);
      fireEvent.change(expiry, { target: { value: "2099-07-08T09:10" } });
      fireEvent.click(submit);
      expect(await screen.findByRole("alert")).toHaveTextContent("Creation unavailable");
      expect(expiry).toHaveValue("2099-07-08T09:10");
      expect(inputs[0].expires_at).toBe("2099-07-08T09:10:00.000Z");
      fail = false;
      fireEvent.click(submit);
      if (portal === "Knowledge") {
        fireEvent.click(await screen.findByRole("button", { name: "Dismiss API key" }));
        expect(expiry).not.toBeInTheDocument();
      }
      const freshExpiry = await openForm();
      await waitFor(() => {
        expect(freshExpiry).toHaveValue("");
        expect(submitButton()).toBeEnabled();
        expect(unloadPrevented()).toBe(false);
      });
      fireEvent.click(submitButton());
      await waitFor(() => expect(inputs).toHaveLength(3));
      expect(inputs[2]).not.toHaveProperty("expires_at");
      if (portal === "Knowledge") await screen.findByRole("button", { name: "Dismiss API key" });
      else await waitFor(() => expect(submit).toBeEnabled());
    });
  });
}
