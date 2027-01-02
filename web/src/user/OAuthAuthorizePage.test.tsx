import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { OAuthAuthorizePage } from "./OAuthAuthorizePage";
import { OAUTH_DENIAL_MESSAGE, OAuthConsentApi, oauthAuthorizeBasePath, oauthSSOStartUrl } from "./api";
import { jsonResponse } from "./App.test-helpers";
import oauthBasePaths from "./oauth-base-paths.json";

const REQUEST_ID = "req-123";
const CSRF = "oauth-csrf-1";
const TEAM_KEY = "dm_team_secret_value";
const INVALID_MESSAGE = "This authorization request is invalid or has expired. Return to your application and start the connection again.";

const requestView = {
  request_id: REQUEST_ID,
  client: {
    client_id: "dmc_abcdefghijklmnopqrstuv",
    client_name: "Claude Desktop",
    registration_kind: "dcr",
    redirect_uri: "http://127.0.0.1:33418/callback",
  },
  resource: "https://memory.example.test/mcp/c/team-a",
  resource_kind: "alias",
  connection_alias: "team-a",
  requested_scopes: ["read", "write"],
  expires_at: "2026-11-29T16:00:00Z",
  csrf_token: CSRF,
  sso_providers: [] as Array<{ id: string; name: string }>,
};

const keyPreview = {
  preview_id: "22222222-2222-4222-8222-222222222222",
  team_id: "11111111-1111-4111-8111-111111111111",
  team_name: "Research Team",
  credential_name: "Laptop key",
  role: "manager",
  scopes: ["read", "write"],
  private_memory: true,
  team_shared_access: "read",
};

const ssoIdentity = {
  provider_id: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
  display_name: "Ada Lovelace",
  email: "ada@example.test",
  teams: [
    { team_id: "11111111-1111-4111-8111-111111111111", team_name: "Research Team", role: "manager", scopes: ["read", "write"], team_shared_access: "write" },
    { team_id: "55555555-5555-4555-8555-555555555555", team_name: "Analytics Team", role: "member", scopes: ["read"], team_shared_access: "read" },
  ],
};

type Handler = (init: RequestInit | undefined) => Response | Promise<Response>;

function mockConsent(routes: Record<string, Handler>) {
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const handler = routes[`${init?.method ?? "GET"} ${String(input)}`];
    return handler ? handler(init) : jsonResponse({ error: { code: "NOT_FOUND", message: "not found" } }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

function callsTo(fetchMock: ReturnType<typeof mockConsent>, method: string, url: string) {
  return fetchMock.mock.calls.filter(([input, init]) => String(input) === url && (init?.method ?? "GET") === method);
}

function headerOf(init: RequestInit | undefined, name: string): string | undefined {
  return (init?.headers as Record<string, string> | undefined)?.[name];
}

function bodyOf(init: RequestInit | undefined): unknown {
  return JSON.parse(String(init?.body));
}

function renderPage(overrides: Partial<{ basePath: string; requestId: string }> = {}) {
  const onRedirect = vi.fn();
  render(<OAuthAuthorizePage basePath={overrides.basePath ?? ""} requestId={overrides.requestId ?? REQUEST_ID} theme="light" onRedirect={onRedirect} />);
  return onRedirect;
}

const base = `/oauth/requests/${REQUEST_ID}`;

beforeEach(() => {
  sessionStorage.clear();
  localStorage.clear();
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  document.cookie = "dense_mem_sso_csrf=; expires=Thu, 01 Jan 1970 00:00:00 GMT; path=/";
});

describe("OAuthAuthorizePage team key consent", () => {
  it("keeps key consent available when company sign-in cannot load", async () => {
    const fetchMock = mockConsent({
      ["GET " + base]: () => jsonResponse({ data: { ...requestView, sso_unavailable: true } }),
    });
    renderPage();
    expect(await screen.findByRole("alert")).toHaveTextContent("Company sign-in is temporarily unavailable");
    expect(screen.getByLabelText("Team key")).toBeEnabled();
    expect(screen.queryByRole("link", { name: /Sign in with/ })).not.toBeInTheDocument();
    expect(callsTo(fetchMock, "GET", base)).toHaveLength(1);
  });

  it("shows the request, previews a team key, and connects without persisting the key", async () => {
    const fetchMock = mockConsent({
      [`GET ${base}`]: () => jsonResponse({ data: requestView }),
      [`POST ${base}/preview-key`]: () => jsonResponse({ data: keyPreview }),
      [`POST ${base}/approve`]: () => jsonResponse({ data: { redirect_url: "http://127.0.0.1:33418/callback?code=abc&state=xyz" } }),
    });
    const onRedirect = renderPage();

    expect(await screen.findByRole("heading", { name: "Connect Claude Desktop" })).toBeInTheDocument();
    const details = screen.getByLabelText("Connection details");
    expect(within(details).getByText("127.0.0.1:33418")).toBeInTheDocument();
    expect(within(details).getByText(requestView.resource)).toBeInTheDocument();
    expect(within(details).getByText("team-a")).toBeInTheDocument();
    expect(within(details).getByText("read, write")).toBeInTheDocument();
    expect(within(details).getByText("From your team key or SSO selection")).toBeInTheDocument();
    expect(screen.queryByText(CSRF)).not.toBeInTheDocument();
    expect(headerOf(callsTo(fetchMock, "GET", base)[0][1], "X-Dense-Mem-OAuth-CSRF")).toBeUndefined();

    const keyInput = screen.getByLabelText("Team key");
    expect(keyInput).toHaveAttribute("type", "password");
    expect(keyInput).toHaveAttribute("autocomplete", "off");
    expect(screen.queryByRole("button", { name: "Connect" })).not.toBeInTheDocument();

    await userEvent.type(keyInput, TEAM_KEY);
    await userEvent.click(screen.getByRole("button", { name: "Verify key" }));

    const preview = await screen.findByLabelText("Access preview");
    expect(within(preview).getByText("Research Team")).toBeInTheDocument();
    expect(within(preview).getByText("Laptop key")).toBeInTheDocument();
    expect(within(preview).getByText("Manager")).toBeInTheDocument();
    expect(within(preview).getByText("read, write")).toBeInTheDocument();
    expect(within(preview).getByText("Read/write")).toBeInTheDocument();
    expect(within(preview).getByText("Team-read-only")).toBeInTheDocument();
    const [, previewInit] = callsTo(fetchMock, "POST", `${base}/preview-key`)[0];
    expect(headerOf(previewInit, "X-Dense-Mem-OAuth-CSRF")).toBe(CSRF);
    expect(headerOf(previewInit, "X-Dense-Mem-CSRF")).toBeUndefined();
    expect(previewInit?.credentials).toBe("same-origin");
    expect(bodyOf(previewInit)).toEqual({ team_key: TEAM_KEY });

    await userEvent.click(screen.getByRole("button", { name: "Connect" }));

    await waitFor(() => expect(onRedirect).toHaveBeenCalledWith("http://127.0.0.1:33418/callback?code=abc&state=xyz"));
    const [, approveInit] = callsTo(fetchMock, "POST", `${base}/approve`)[0];
    expect(headerOf(approveInit, "X-Dense-Mem-OAuth-CSRF")).toBe(CSRF);
    expect(bodyOf(approveInit)).toEqual({ method: "team_key", team_key: TEAM_KEY, preview_id: keyPreview.preview_id });
    expect(screen.getByRole("heading", { name: "Returning to Claude Desktop" })).toBeInTheDocument();
    expect(screen.queryByLabelText("Team key")).not.toBeInTheDocument();
    expect(fetchMock.mock.calls.every(([input]) => !String(input).includes(TEAM_KEY))).toBe(true);
    expect(window.location.href).not.toContain(TEAM_KEY);
    expect(JSON.stringify({ ...sessionStorage })).not.toContain(TEAM_KEY);
    expect(JSON.stringify({ ...localStorage })).not.toContain(TEAM_KEY);
  });

  it("requires a key and clears the preview when the key changes", async () => {
    const fetchMock = mockConsent({
      [`GET ${base}`]: () => jsonResponse({ data: requestView }),
      [`POST ${base}/preview-key`]: () => jsonResponse({ data: keyPreview }),
    });
    renderPage();

    await userEvent.click(await screen.findByRole("button", { name: "Verify key" }));
    expect(screen.getByRole("alert")).toHaveTextContent("Enter a team key.");
    expect(callsTo(fetchMock, "POST", `${base}/preview-key`)).toHaveLength(0);

    await userEvent.type(screen.getByLabelText("Team key"), TEAM_KEY);
    await userEvent.click(screen.getByRole("button", { name: "Verify key" }));
    expect(await screen.findByLabelText("Access preview")).toBeInTheDocument();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();

    await userEvent.type(screen.getByLabelText("Team key"), "x");
    expect(screen.queryByLabelText("Access preview")).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Connect" })).not.toBeInTheDocument();
  });

  it.each([
    [401, { error: { code: "AUTH_INVALID", message: "invalid key" } }, "This team key was not accepted."],
    [403, { error: { code: "FORBIDDEN", message: OAUTH_DENIAL_MESSAGE } }, OAUTH_DENIAL_MESSAGE],
    [429, { error: { code: "RATE_LIMITED", message: "slow down" } }, "Too many attempts. Wait a moment, then try again."],
    [500, { message: "Preview backend failed" }, "Preview backend failed"],
  ])("shows an inline message when key preview returns %i", async (status, payload, message) => {
    mockConsent({
      [`GET ${base}`]: () => jsonResponse({ data: requestView }),
      [`POST ${base}/preview-key`]: () => jsonResponse(payload, status),
    });
    renderPage();

    await userEvent.type(await screen.findByLabelText("Team key"), TEAM_KEY);
    await userEvent.click(screen.getByRole("button", { name: "Verify key" }));

    expect(await screen.findByRole("alert")).toHaveTextContent(message);
    expect(screen.getByLabelText("Team key")).toBeEnabled();
    expect(screen.queryByLabelText("Access preview")).not.toBeInTheDocument();
  });

  it("shows the common MCP resource and a rejected key without disclosing a team", async () => {
    mockConsent({
      [`GET ${base}`]: () => jsonResponse({ data: { ...requestView, resource: "https://memory.example.test/mcp", resource_kind: "default", connection_alias: null, requested_scopes: [] } }),
      [`POST ${base}/preview-key`]: () => jsonResponse({ error: { code: "FORBIDDEN", message: OAUTH_DENIAL_MESSAGE } }, 403),
    });
    renderPage();

    const details = await screen.findByLabelText("Connection details");
    expect(within(details).getByText("https://memory.example.test/mcp")).toBeInTheDocument();
    expect(within(details).getByText("From your team key or SSO selection")).toBeInTheDocument();
    expect(within(details).getByText("Your available access")).toBeInTheDocument();
    expect(within(details).queryByText("Connection alias")).not.toBeInTheDocument();

    await userEvent.type(screen.getByLabelText("Team key"), TEAM_KEY);
    await userEvent.click(screen.getByRole("button", { name: "Verify key" }));

    expect(await screen.findByRole("alert")).toHaveTextContent(OAUTH_DENIAL_MESSAGE);
    expect(screen.getByRole("button", { name: "Deny" })).toBeEnabled();
  });

  it("describes custom-scheme redirects and metadata-document clients", async () => {
    mockConsent({
      [`GET ${base}`]: () => jsonResponse({ data: { ...requestView, client: { ...requestView.client, client_id: "https://client.example.test/oauth/metadata.json", registration_kind: "cimd", redirect_uri: "com.example.app:/callback" } } }),
    });
    renderPage();

    const details = await screen.findByLabelText("Connection details");
    expect(within(details).getByText("https://client.example.test/oauth/metadata.json")).toBeInTheDocument();
    expect(within(details).getByText("com.example.app")).toBeInTheDocument();
  });
});

describe("OAuthAuthorizePage request lifecycle", () => {
  it("reports a missing request without calling the server", async () => {
    const fetchMock = mockConsent({});
    renderPage({ requestId: "" });

    expect(await screen.findByRole("alert")).toHaveTextContent(INVALID_MESSAGE);
    expect(fetchMock).not.toHaveBeenCalled();
    expect(screen.queryByRole("button", { name: "Deny" })).not.toBeInTheDocument();
  });

  it("reports an expired or foreign-browser request", async () => {
    mockConsent({ [`GET ${base}`]: () => jsonResponse({ error: { code: "VALIDATION_ERROR", message: "invalid request" } }, 400) });
    renderPage();

    expect(await screen.findByRole("alert")).toHaveTextContent(INVALID_MESSAGE);
    expect(screen.queryByLabelText("Team key")).not.toBeInTheDocument();
  });

  it("switches to the expired state when approval finds the request gone", async () => {
    mockConsent({
      [`GET ${base}`]: () => jsonResponse({ data: requestView }),
      [`POST ${base}/preview-key`]: () => jsonResponse({ data: keyPreview }),
      [`POST ${base}/approve`]: () => jsonResponse({ error: { code: "VALIDATION_ERROR", message: "expired" } }, 400),
    });
    renderPage();

    await userEvent.type(await screen.findByLabelText("Team key"), TEAM_KEY);
    await userEvent.click(screen.getByRole("button", { name: "Verify key" }));
    await userEvent.click(await screen.findByRole("button", { name: "Connect" }));

    expect(await screen.findByRole("alert")).toHaveTextContent(INVALID_MESSAGE);
    expect(screen.queryByLabelText("Connection details")).not.toBeInTheDocument();
  });

  it("retries a failed load and mints a fresh CSRF token", async () => {
    let attempts = 0;
    const fetchMock = mockConsent({
      [`GET ${base}`]: () => {
        attempts += 1;
        return attempts === 1 ? jsonResponse({ message: "Service unavailable" }, 503) : jsonResponse({ data: { ...requestView, csrf_token: "oauth-csrf-2" } });
      },
      [`POST ${base}/deny`]: () => jsonResponse({ data: { redirect_url: "http://127.0.0.1:33418/callback?error=access_denied" } }),
    });
    const onRedirect = renderPage();

    expect(await screen.findByRole("alert")).toHaveTextContent("Service unavailable");
    await userEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("heading", { name: "Connect Claude Desktop" })).toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "Deny" }));

    await waitFor(() => expect(onRedirect).toHaveBeenCalledWith("http://127.0.0.1:33418/callback?error=access_denied"));
    expect(headerOf(callsTo(fetchMock, "POST", `${base}/deny`)[0][1], "X-Dense-Mem-OAuth-CSRF")).toBe("oauth-csrf-2");
  });

  it("keeps the page when denial is rejected", async () => {
    const fetchMock = mockConsent({
      [`GET ${base}`]: () => jsonResponse({ data: requestView }),
      [`POST ${base}/deny`]: () => jsonResponse({ error: { code: "FORBIDDEN", message: "csrf invalid" } }, 403),
    });
    const onRedirect = renderPage();

    await userEvent.click(await screen.findByRole("button", { name: "Deny" }));

    expect(await screen.findByRole("alert")).toHaveTextContent(OAUTH_DENIAL_MESSAGE);
    expect(onRedirect).not.toHaveBeenCalled();
    expect(callsTo(fetchMock, "POST", `${base}/deny`)).toHaveLength(1);
  });
});

describe("OAuthAuthorizePage SSO consent", () => {
  const ssoRequest = { ...requestView, sso_providers: [{ id: "prov-1", name: "Entra ID" }] };

  it("links SSO sign-in back to this request under the base path", async () => {
    const fetchMock = mockConsent({
      [`GET /base${base}`]: () => jsonResponse({ data: ssoRequest }),
      [`GET /base${base}/sso`]: () => jsonResponse({ error: { code: "AUTH_MISSING", message: "authentication required" } }, 401),
    });
    renderPage({ basePath: "/base" });

    const link = await screen.findByRole("link", { name: "Sign in with Entra ID" });
    expect(link).toHaveAttribute("href", `/ui/api/sso/start/prov-1?redirect=${encodeURIComponent(`/base/ui/oauth/authorize?request=${REQUEST_ID}`)}`);
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    expect(screen.getByLabelText("Team key")).toBeInTheDocument();
    await waitFor(() => expect(callsTo(fetchMock, "GET", `/base${base}/sso`)).toHaveLength(1));
    expect(headerOf(callsTo(fetchMock, "GET", `/base${base}/sso`)[0][1], "X-Dense-Mem-OAuth-CSRF")).toBe(CSRF);
  });

  it("connects exactly one entitled team with both CSRF headers", async () => {
    document.cookie = "dense_mem_sso_csrf=sso-csrf-value; path=/";
    const fetchMock = mockConsent({
      [`GET ${base}`]: () => jsonResponse({ data: ssoRequest }),
      [`GET ${base}/sso`]: () => jsonResponse({ data: ssoIdentity }),
      [`POST ${base}/approve`]: () => jsonResponse({ data: { redirect_url: "http://127.0.0.1:33418/callback?code=sso-code" } }),
    });
    const onRedirect = renderPage();

    expect(await screen.findByText("Signed in as Ada Lovelace (ada@example.test)")).toBeInTheDocument();
    const research = screen.getByRole("radio", { name: /Research Team/ });
    const analytics = screen.getByRole("radio", { name: /Analytics Team/ });
    expect(screen.getByRole("button", { name: "Connect" })).toBeDisabled();
    expect(screen.getByText(/Member · read · Team memory: Team-read-only/)).toBeInTheDocument();

    await userEvent.click(research);
    await userEvent.click(analytics);
    expect(research).not.toBeChecked();
    expect(analytics).toBeChecked();
    await userEvent.click(screen.getByRole("button", { name: "Connect" }));

    await waitFor(() => expect(onRedirect).toHaveBeenCalledWith("http://127.0.0.1:33418/callback?code=sso-code"));
    const [, approveInit] = callsTo(fetchMock, "POST", `${base}/approve`)[0];
    expect(bodyOf(approveInit)).toEqual({ method: "sso", team_id: ssoIdentity.teams[1].team_id });
    expect(headerOf(approveInit, "X-Dense-Mem-OAuth-CSRF")).toBe(CSRF);
    expect(headerOf(approveInit, "X-Dense-Mem-CSRF")).toBe("sso-csrf-value");
  });

  it("keeps loading until the SSO check settles, so a signed-in user never sees the team-key form", async () => {
    let finish!: (response: Response) => void;
    const fetchMock = mockConsent({
      [`GET ${base}`]: () => jsonResponse({ data: ssoRequest }),
      [`GET ${base}/sso`]: () => new Promise<Response>((resolve) => { finish = resolve; }),
    });
    renderPage();

    await waitFor(() => expect(callsTo(fetchMock, "GET", `${base}/sso`)).toHaveLength(1));
    expect(screen.getByText("Loading authorization request")).toBeInTheDocument();
    expect(screen.queryByLabelText("Team key")).not.toBeInTheDocument();

    finish(jsonResponse({ data: { ...ssoIdentity, teams: [ssoIdentity.teams[0]] } }));
    expect(await screen.findByText(/Signed in as/)).toBeInTheDocument();
    expect(screen.queryByLabelText("Team key")).not.toBeInTheDocument();
  });

  it("switches between the signed-in SSO account and a team key", async () => {
    mockConsent({
      [`GET ${base}`]: () => jsonResponse({ data: ssoRequest }),
      [`GET ${base}/sso`]: () => jsonResponse({ data: { ...ssoIdentity, display_name: "", teams: [ssoIdentity.teams[0]] } }),
    });
    renderPage();

    expect(await screen.findByText("Signed in as ada@example.test")).toBeInTheDocument();
    expect(screen.getByRole("radio", { name: /Research Team/ })).toBeChecked();
    expect(screen.getByRole("button", { name: "Connect" })).toBeEnabled();

    await userEvent.click(screen.getByRole("button", { name: "Use another account / team key" }));
    expect(screen.getByLabelText("Team key")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Sign in with Entra ID" })).toBeInTheDocument();
    expect(screen.queryByRole("radio")).not.toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "Continue as ada@example.test" }));
    expect(screen.getByRole("radio", { name: /Research Team/ })).toBeChecked();
  });

  it("shows the uniform denial when the SSO account has no eligible team", async () => {
    mockConsent({
      [`GET ${base}`]: () => jsonResponse({ data: ssoRequest }),
      [`GET ${base}/sso`]: () => jsonResponse({ data: { ...ssoIdentity, teams: [] } }),
    });
    renderPage();

    expect(await screen.findByRole("alert")).toHaveTextContent(OAUTH_DENIAL_MESSAGE);
    expect(screen.getByRole("button", { name: "Connect" })).toBeDisabled();
    expect(screen.queryByText("Research Team")).not.toBeInTheDocument();
  });

  it("shows the uniform denial when the server refuses SSO options for the current identity", async () => {
    mockConsent({
      [`GET ${base}`]: () => jsonResponse({ data: ssoRequest }),
      [`GET ${base}/sso`]: () => jsonResponse({ code: "FORBIDDEN", message: "This sign-in cannot authorize the requested connection." }, 403),
    });
    renderPage();

    expect(await screen.findByRole("alert")).toHaveTextContent(OAUTH_DENIAL_MESSAGE);
    expect(screen.queryByRole("radio")).not.toBeInTheDocument();
    expect(screen.queryByText("Research Team")).not.toBeInTheDocument();
  });

  it("returns to sign-in choices when the SSO session ends before approval", async () => {
    mockConsent({
      [`GET ${base}`]: () => jsonResponse({ data: ssoRequest }),
      [`GET ${base}/sso`]: () => jsonResponse({ data: { ...ssoIdentity, teams: [ssoIdentity.teams[0]] } }),
      [`POST ${base}/approve`]: () => jsonResponse({ error: { code: "AUTH_MISSING", message: "authentication required" } }, 401),
    });
    const onRedirect = renderPage();

    await userEvent.click(await screen.findByRole("button", { name: "Connect" }));

    expect(await screen.findByRole("alert")).toHaveTextContent("Your SSO session has ended. Sign in again to continue.");
    expect(screen.getByLabelText("Team key")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Sign in with Entra ID" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Continue as/ })).not.toBeInTheDocument();
    expect(onRedirect).not.toHaveBeenCalled();
  });

  it.each([
    [500, "Your SSO session could not be checked. Sign in again or use a team key."],
    [400, INVALID_MESSAGE],
  ])("reports an SSO session check that returns %i", async (status, message) => {
    mockConsent({
      [`GET ${base}`]: () => jsonResponse({ data: ssoRequest }),
      [`GET ${base}/sso`]: () => jsonResponse({ error: { code: "FAILED", message: "failed" } }, status),
    });
    renderPage();

    expect(await screen.findByRole("alert")).toHaveTextContent(message);
  });
});

describe("OAuth consent client helpers", () => {
  it.each([
    ["/ui/oauth/authorize", ""],
    ["/ui/oauth/authorize/", ""],
    ["/base/ui/oauth/authorize", "/base"],
    ["/a/b-c/ui/oauth/authorize", "/a/b-c"],
    ["//evil.example/ui/oauth/authorize", null],
    ["/base//ui/oauth/authorize", null],
    ["/ui/oauth/authorize/extra", null],
    ["/ui/", null],
  ])("derives the base path of %s", (pathname, expected) => {
    expect(oauthAuthorizeBasePath(pathname)).toBe(expected);
  });

  // The Go settings test reads the same fixture, so both path rules stay equal.
  it.each(oauthBasePaths.accepted)("admits configured base path %s", (basePath) => {
    expect(oauthAuthorizeBasePath(`${basePath}/ui/oauth/authorize`)).toBe(basePath);
  });

  it.each(oauthBasePaths.rejected)("rejects base path %s", (basePath) => {
    expect(oauthAuthorizeBasePath(`${basePath}/ui/oauth/authorize`)).toBeNull();
  });

  it("encodes request and provider identifiers", async () => {
    expect(oauthSSOStartUrl("", "prov/1", "a&b")).toBe(`/ui/api/sso/start/prov%2F1?redirect=${encodeURIComponent("/ui/oauth/authorize?request=a%26b")}`);
    const fetchMock = mockConsent({ "GET /oauth/requests/a%2Fb": () => jsonResponse({ data: requestView }) });
    await new OAuthConsentApi("", "a/b").load();
    expect(callsTo(fetchMock, "GET", "/oauth/requests/a%2Fb")).toHaveLength(1);
  });

  it("keeps the CSRF token from the most recently started load", async () => {
    let releaseFirst!: () => void;
    const firstHeld = new Promise<void>((resolve) => { releaseFirst = resolve; });
    let loads = 0;
    const fetchMock = mockConsent({
      [`GET ${base}`]: async () => {
        loads += 1;
        if (loads === 1) {
          await firstHeld;
          return jsonResponse({ data: { ...requestView, csrf_token: "stale-csrf" } });
        }
        return jsonResponse({ data: { ...requestView, csrf_token: "fresh-csrf" } });
      },
      [`POST ${base}/preview-key`]: () => jsonResponse({ data: keyPreview }),
    });
    const api = new OAuthConsentApi("", REQUEST_ID);
    const first = api.load();
    await api.load();
    releaseFirst();
    await first;

    await api.previewKey(TEAM_KEY);
    expect(headerOf(callsTo(fetchMock, "POST", `${base}/preview-key`)[0][1], "X-Dense-Mem-OAuth-CSRF")).toBe("fresh-csrf");
  });

  it("refuses consent mutations before the request is loaded", async () => {
    const fetchMock = mockConsent({});
    await expect(new OAuthConsentApi("", REQUEST_ID).previewKey(TEAM_KEY)).rejects.toThrow("Authorization request is not loaded.");
    expect(fetchMock).not.toHaveBeenCalled();
  });
});
