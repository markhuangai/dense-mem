import { portalBasePath } from "./api";
import { Button } from "../ui/primitives/button";
import { Label } from "../ui/primitives/label";
import { Input } from "../ui/primitives/input";
import { Checkbox } from "../ui/primitives/checkbox";
import { NativeSelect, NativeSelectOption } from "../ui/primitives/native-select";
import { FormEvent, lazy, Suspense, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import type { ReactNode } from "react";
import {
  KeyRound,
  LogOut,
  Network,
  Plug,
  RefreshCw,
  Search,
  ShieldCheck,
  Trash2,
  Users,
} from "lucide-react";
import {
  ApiError,
  oauthAuthorizeBasePath,
  RotateResponse,
  SSOProvider,
  UserApi,
  UserCredential,
  UserSession,
} from "./api";
import { PanelErrorBoundary, FieldRow, AuthShell, LoadingState, PortalShell, CreatedCredentialNotice, SectionHeading } from "../ui/components";
import { DenseMemMark } from "../ui/motion";
import { SearchPanel } from "./SearchPanel";
import { PersonalCleanup } from "./PersonalCleanup";
import { OnboardingConnection } from "./OnboardingConnection";
import { MemoryAccessSummary, memoryPermissionLabel } from "../credentialPermissions";
import { credentialExpiryInput } from "../credentialExpiry";
import { ResponsiveInspector } from "../ui/inspector";
import { useViewTransition, PortalEnvironment, portalHref, usePortalNavigation, useUnsavedChanges } from "../ui/navigation";
import { ThemeControl, usePortalTheme } from "../ui/theme";
import type { ThemeName } from "../ui/theme";
import { WorkspacePicker } from "../ui/workspace-picker";
import { useConfirmation } from "../ui/confirmation";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle, DialogTrigger } from "../ui/primitives/dialog";

const TeamManagementPanel = lazy(() => import("./TeamManagementPanel").then((module) => ({ default: module.TeamManagementPanel })));
const TopicsPanel = lazy(() => import("./TopicsPanel").then((module) => ({ default: module.TopicsPanel })));
const ConnectedAppsPanel = lazy(() => import("./ConnectedAppsPanel").then((module) => ({ default: module.ConnectedAppsPanel })));
const OAuthAuthorizePage = lazy(() => import("./OAuthAuthorizePage").then((module) => ({ default: module.OAuthAuthorizePage })));

const TOKEN_STORAGE_KEY = "denseMem.userApiKey";
const THEME_STORAGE_KEY = "denseMem.userTheme";

type Theme = ThemeName;
type AuthMode = "none" | "api_key" | "api_key_session" | "sso";
type UserTab = "search" | "team" | "credential" | "topics" | "connected-apps";


function sessionAuthMode(session: UserSession, token: string): AuthMode {
  if (!session.credential) {
    return "sso";
  }
  return token ? "api_key" : "api_key_session";
}

function canManageTeam(session: UserSession | null): boolean {
  return session?.membership.role === "manager";
}

function canShowMyCredential(session: UserSession | null): boolean {
  if (!session) {
    return false;
  }
  if (session.credential) {
    return true;
  }
  return session.membership.grants.includes("read");
}

export function UserPortalApp() {
  const oauthBasePath = oauthAuthorizeBasePath(window.location.pathname);
  if (oauthBasePath !== null) {
    return <OAuthAuthorizeRoute basePath={oauthBasePath} />;
  }
  return <PortalEnvironment><UserAuth /></PortalEnvironment>;
}

function OAuthAuthorizeRoute({ basePath }: { basePath: string }) {
  const { theme, preference, setPreference } = usePortalTheme(THEME_STORAGE_KEY);
  const requestId = new URLSearchParams(window.location.search).get("request") ?? "";
  return (
    <PanelErrorBoundary>
      <Suspense fallback={<LoadingState label="Loading authorization request" />}>
        <OAuthAuthorizePage
          basePath={basePath}
          requestId={requestId}
          theme={theme}
          themeMenu={<ThemeControl preference={preference} onChange={setPreference} />}
        />
      </Suspense>
    </PanelErrorBoundary>
  );
}

function UserAuth() {
  const [token, setToken] = useState(() => portalBasePath() ? "" : sessionStorage.getItem(TOKEN_STORAGE_KEY) ?? "");
  const [draftToken, setDraftToken] = useState(token);
  const [authMode, setAuthMode] = useState<AuthMode>(() => token ? "api_key" : "none");
  const [initialSession, setInitialSession] = useState<UserSession | null>(null);
  const [replacement, setReplacement] = useState("");
  const replacementInput = useRef<HTMLInputElement>(null);
  const [rememberSession, setRememberSession] = useState(false);
  const [signingIn, setSigningIn] = useState(false);
  const [ssoProviders, setSSOProviders] = useState<SSOProvider[]>([]);
  const [providersError, setProvidersError] = useState("");
  const [authError, setAuthError] = useState("");
  const [sessionCheckFailed, setSessionCheckFailed] = useState(false);
  // A probe runs once per version while signed out; Retry asks for a new version.
  const [probeVersion, setProbeVersion] = useState(0);
  const [settledProbe, setSettledProbe] = useState<number | null>(null);
  const { theme, preference, setPreference } = usePortalTheme(THEME_STORAGE_KEY);
  const themeMenu = <ThemeControl preference={preference} onChange={setPreference} />;
  const signedOut = !token && authMode === "none";
  const probing = signedOut && settledProbe !== probeVersion;

  useEffect(() => {
    if (!portalBasePath()) sessionStorage.removeItem(TOKEN_STORAGE_KEY);
  }, []);

  // Provider discovery is optional, so it never delays the sign-in decision below.
  useEffect(() => {
    if (!signedOut) {
      return;
    }
    let active = true;
    new UserApi("").ssoProviders().then((providers) => {
      if (!active) return;
      setSSOProviders(providers);
      setProvidersError("");
    }, (reason: unknown) => {
      if (!active) return;
      setSSOProviders([]);
      setProvidersError(isApiStatus(reason, 401, 404) ? "" : readError(reason));
    });
    return () => {
      active = false;
    };
  }, [signedOut, probeVersion]);

  useEffect(() => {
    if (!signedOut || settledProbe === probeVersion) {
      return;
    }
    let active = true;
    new UserApi("").session().then((session) => {
      if (!active) return;
      setInitialSession(session);
      setAuthMode(sessionAuthMode(session, ""));
      setAuthError("");
      setSessionCheckFailed(false);
      setSettledProbe(probeVersion);
    }, (reason: unknown) => {
      if (!active) return;
      if (isApiStatus(reason, 401)) {
        setAuthError("");
        setSessionCheckFailed(false);
      } else if (isApiStatus(reason, 403)) {
        setAuthError(readError(reason));
        setSessionCheckFailed(false);
      } else {
        setAuthError(`Could not check your sign-in: ${readError(reason)}`);
        setSessionCheckFailed(true);
      }
      setSettledProbe(probeVersion);
    });
    return () => {
      active = false;
    };
  }, [signedOut, probeVersion, settledProbe]);

  const expireSession = useCallback(() => {
    setToken("");
    setDraftToken("");
    if (!portalBasePath()) sessionStorage.removeItem(TOKEN_STORAGE_KEY);
    setInitialSession(null);
    setAuthMode("none");
    setAuthError("Session expired. Sign in again.");
  }, []);

  async function submitToken(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (signingIn) {
      return;
    }
    setReplacement("");
    const nextToken = draftToken.trim();
    if (!nextToken) {
      setAuthError("API key is required.");
      return;
    }
    setSigningIn(true);
    setSessionCheckFailed(false);
    try {
      await new UserApi(nextToken).createPortalSession(rememberSession);
      let cookieSession: UserSession;
      try {
        cookieSession = await new UserApi("", "api_key_session").session();
      } catch (error) {
        await new UserApi("", "api_key_session").logoutPortalSession().catch(() => undefined);
        throw error;
      }
      if (!portalBasePath()) sessionStorage.removeItem(TOKEN_STORAGE_KEY);
      setToken("");
      setDraftToken("");
      setInitialSession(cookieSession);
      setAuthMode(sessionAuthMode(cookieSession, ""));
      setAuthError("");
    } catch (error) {
      setAuthError(error instanceof Error ? error.message : "Authentication failed.");
    } finally {
      setSigningIn(false);
    }
  }

  async function signOut() {
    try {
      if (authMode === "sso") {
        await new UserApi("").logoutSSO();
      } else if (authMode === "api_key_session") {
        await new UserApi("", "api_key_session").logoutPortalSession();
      }
    } catch (error) {
      setAuthError(readError(error));
      throw error;
    }
    if (!portalBasePath()) sessionStorage.removeItem(TOKEN_STORAGE_KEY);
    setToken("");
    setDraftToken("");
    setRememberSession(false);
    setInitialSession(null);
    setAuthMode("none");
    setAuthError("");
  }

  if (probing) {
    return (
      <AuthShell theme={theme} title="Dense-Mem Knowledge" icon={<DenseMemMark />} onSubmit={(event) => event.preventDefault()} actions={themeMenu}>
        <LoadingState label="Checking sign-in" />
      </AuthShell>
    );
  }

  if (signedOut) {
    return (
      <AuthShell
        theme={theme}
        title="Dense-Mem Knowledge"
        icon={<DenseMemMark />}
        onSubmit={submitToken}
        actions={themeMenu}
      >
        {replacement && <>
          <p>All browsers using this key have been signed out. Copy the new key now and sign in again.</p>
          <CreatedCredentialNotice inputRef={replacementInput} apiKey={replacement} onDismiss={() => setReplacement("")} />
        </>}
        <Label htmlFor="user-api-key">API key</Label>
        <Input
          id="user-api-key"
          type="password"
          value={draftToken}
          onChange={(event) => setDraftToken(event.target.value)}
          autoComplete="current-password"
        />
        <Label className="checkbox-row" htmlFor="remember-user-session">
          <Checkbox
            id="remember-user-session"
            checked={rememberSession}
            onCheckedChange={(event) => setRememberSession((event === true))}
          />
          Keep me signed in for 7 days
        </Label>
        {authError && <p className="field-error" role="alert">{authError}</p>}
        {providersError && <p className="field-error" role="alert">Single sign-on options are unavailable: {providersError}</p>}
        {(sessionCheckFailed || providersError) && (
          <Button variant="outline" className="ghost-button" type="button" onClick={() => setProbeVersion((version) => version + 1)}>
            <RefreshCw size={17} aria-hidden="true" />
            Retry
          </Button>
        )}
        <Button variant="default" className="primary-button" type="submit" disabled={signingIn}>
          <KeyRound size={17} aria-hidden="true" />
          Sign in
        </Button>
        {ssoProviders.length === 0 && !draftToken.trim() && (
          <p className="form-meta">No key yet? If your team doesn't offer single sign-on, ask your private Control operator for a team key.</p>
        )}
        {ssoProviders.length > 0 && (
          <div className="sso-provider-list">
            {ssoProviders.map((provider) => (
              <Button variant="outline"
                className="ghost-button"
                type="button"
                key={provider.id}
                onClick={() => {
                  window.location.href = new UserApi("").ssoStartUrl(provider.id);
                }}
              >
                <ShieldCheck size={17} aria-hidden="true" />
                {provider.name}
              </Button>
            ))}
          </div>
        )}
      </AuthShell>
    );
  }

  return (
    <UserPortal
      token={token}
      authMode={authMode}
      initialSession={initialSession}
      theme={theme}
      onSelfRotation={(key) => {
        if (!portalBasePath()) sessionStorage.removeItem(TOKEN_STORAGE_KEY);
        setInitialSession(null);
        setRememberSession(false);
        setSettledProbe(probeVersion);
        setDraftToken("");
        setToken("");
        setAuthMode("none");
        setReplacement(key);
      }}
      onAuthModeChange={setAuthMode}
      onSessionExpired={expireSession}
      themeMenu={themeMenu}
      onSignOut={signOut}
    />
  );
}

function isApiStatus(error: unknown, ...statuses: number[]): boolean {
  return error instanceof ApiError && statuses.includes(error.status);
}

function UserPortal({
  token,
  authMode,
  initialSession,
  theme,
  onSelfRotation,
  onAuthModeChange,
  onSessionExpired,
  themeMenu,
  onSignOut,
}: {
  token: string;
  authMode: AuthMode;
  initialSession: UserSession | null;
  theme: Theme;
  onSelfRotation: (token: string) => void;
  onAuthModeChange: (mode: AuthMode) => void;
  onSessionExpired: () => void;
  themeMenu: ReactNode;
  onSignOut: () => Promise<void>;
}) {
  const api = useMemo(() => new UserApi(token, authMode === "none" ? "anonymous" : authMode, onSessionExpired), [token, authMode, onSessionExpired]);
  const [session, setSession] = useState<UserSession | null>(initialSession);
  useLayoutEffect(() => api.setActiveSession(session), [api, session]);
  useLayoutEffect(() => () => api.setActiveSession(null), [api]);
  const skipInitialLoad = useRef(initialSession !== null);
  const { parameters, navigate, transition } = usePortalNavigation();
  const requestedTab = parameters.get("section");
  const allowedTabs: UserTab[] = ["search", ...(canManageTeam(session) ? ["topics", "team"] as const : []), ...(canShowMyCredential(session) ? ["credential"] as const : []), ...(session ? ["connected-apps"] as const : [])];
  const activeTab: UserTab = allowedTabs.includes(requestedTab as UserTab) ? requestedTab as UserTab : "search";
  function setActiveTab(section: UserTab) { return navigate({ section, tab: null, team_id: null, team_tab: null, remember_view: null, attempt_id: null, invocation_id: null }); }
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(initialSession === null);
  const [switchingTeam, setSwitchingTeam] = useState(false);
  const [teamEditorResetVersion, setTeamEditorResetVersion] = useState(0);
  const switchRequestId = useRef(0);

  const loadSession = useCallback(async () => {
    const requestId = ++switchRequestId.current;
    setLoading(true);
    setError("");
    try {
      const next = await api.session();
      if (requestId !== switchRequestId.current) return;
      setSession(next);
      onAuthModeChange(sessionAuthMode(next, token));
    } catch (err) {
      if (requestId === switchRequestId.current) setError(readError(err));
    } finally {
      if (requestId === switchRequestId.current) setLoading(false);
    }
  }, [api, token, onAuthModeChange]);

  async function switchSSOTeam(teamId: string) {
    const requestId = switchRequestId.current + 1;
    switchRequestId.current = requestId;
    setSwitchingTeam(true);
    setError("");
    try {
      const next = await api.switchSSOTeam(teamId);
      if (switchRequestId.current === requestId) {
        setSession(next);
        onAuthModeChange(sessionAuthMode(next, token));
        return true;
      }
      return false;
    } catch (err) {
      if (switchRequestId.current !== requestId) return false;
      try {
        const verified = await api.session();
        if (switchRequestId.current !== requestId) return false;
        setSession(verified);
        onAuthModeChange(sessionAuthMode(verified, token));
        if (verified.team.id === teamId) return true;
        setError(readError(err));
      } catch (verificationError) {
        if (switchRequestId.current === requestId) {
          setSession(null);
          setError(`Could not verify the active team. Refresh your session. ${readError(verificationError)}`);
        }
      }
      return false;
    } finally {
      if (switchRequestId.current === requestId) {
        setSwitchingTeam(false);
        // A switch supersedes an in-flight session load, whose own cleanup is then skipped.
        setLoading(false);
      }
    }
  }

  useEffect(() => {
    // The sign-in probe already fetched this session; a later api change still reloads.
    if (skipInitialLoad.current) {
      skipInitialLoad.current = false;
      return;
    }
    void loadSession();
    return () => { switchRequestId.current += 1; };
  }, [loadSession]);

  const navItems = [
    { id: "search", label: "Search memory", group: "Explore", icon: <Search size={17} aria-hidden="true" />, active: activeTab === "search", href: portalHref({ section: "search", tab: null }), disabled: !session || switchingTeam, onClick: () => setActiveTab("search") },

    ...(canManageTeam(session) ? [
      { id: "topics", label: "Topics", group: "Manage", icon: <Network size={17} aria-hidden="true" />, active: activeTab === "topics", href: portalHref({ section: "topics", tab: null }), disabled: !session || switchingTeam, onClick: () => setActiveTab("topics") },
      { id: "team", label: "Team", group: "Manage", icon: <Users size={17} aria-hidden="true" />, active: activeTab === "team", href: portalHref({ section: "team", tab: null }), disabled: !session || switchingTeam, onClick: () => setActiveTab("team") },
    ] : []),
    ...(canShowMyCredential(session) ? [
      { id: "credential", label: "My credentials", group: "Account", icon: <KeyRound size={17} aria-hidden="true" />, active: activeTab === "credential", href: portalHref({ section: "credential", tab: null }), disabled: !session || switchingTeam, onClick: () => setActiveTab("credential") },
    ] : []),
    ...(session ? [
      { id: "connected-apps", label: "Connected apps", group: "Account", icon: <Plug size={17} aria-hidden="true" />, active: activeTab === "connected-apps", href: portalHref({ section: "connected-apps", tab: null }), disabled: switchingTeam, onClick: () => setActiveTab("connected-apps") },
    ] : []),
  ];
  const ssoTeamOptions = session?.teams ?? [];
  const canSwitchTeams = authMode === "sso" && ssoTeamOptions.length > 1;
  async function selectTeam(id: string) {
    const changed = await transition(() => switchSSOTeam(id));
    if (changed) await navigate({ section: "search", tab: null });
    return changed;
  }

  return (
    <PortalShell
      theme={theme}
      title="Knowledge"
      icon={<DenseMemMark />}
      topbarActions={<>{session && !switchingTeam && <UserContextBar key={[session.team.id, session.credential?.id ?? "sso", session.membership.role, ...session.membership.grants].join(":")} api={api} session={session} />}{themeMenu}
        <Button variant="ghost" size="icon" className="icon-button" type="button" aria-label="Refresh session" disabled={switchingTeam || loading} onClick={() => void transition(() => { setTeamEditorResetVersion((version) => version + 1); return loadSession(); })}><RefreshCw size={17} aria-hidden="true" /></Button>
        <Button variant="ghost" className="ghost-button max-md:size-8.5 max-md:has-[>svg]:px-0" type="button" aria-label="Sign out" onClick={() => void transition(async () => { try { await onSignOut(); return true; } catch (err) { setError(readError(err)); return false; } })}><LogOut size={17} aria-hidden="true" /><span className="sign-out-label">Sign out</span></Button>
      </>}
      navLabel="Knowledge navigation"
      navItemsLabel="Knowledge sections"
      navItems={navItems}
      commandItems={canSwitchTeams && !switchingTeam ? ssoTeamOptions.filter(({ team }) => team.id !== session?.team.id).map(({ team }) => ({ id: `team-${team.id}`, label: team.name, group: "Team", onSelect: () => selectTeam(team.id) })) : []}
      workspacePicker={session && <WorkspacePicker options={authMode === "sso" ? ssoTeamOptions.map((item) => item.team) : [session.team]} selectedID={session.team.id} disabled={!canSwitchTeams} loading={switchingTeam} onSelect={selectTeam} />}
      contextBar={<>
        <span className="current-team" aria-label="Current workspace">{session?.team.name ?? "Knowledge"}</span>
        {session && <span className="form-meta whitespace-nowrap">· {credentialRoleLabel(session.membership.role)}</span>}
      </>}
      detailLabel="Knowledge details"
      error={error || (session && requestedTab && !allowedTabs.includes(requestedTab as UserTab) ? "This section is unavailable for your current access." : "")}
    >
      {(!session || switchingTeam) ? <LoadingState label={switchingTeam ? "Switching team" : loading ? "Loading workspace" : "Workspace unavailable. Refresh your session to retry."} /> : <PanelErrorBoundary key={[session.team.id, session.membership.role, ...session.membership.grants, activeTab].join(":")}>
        <Suspense fallback={<LazyPanelFallback />}>
          {activeTab === "search" && <SearchPanel api={api} />}
          {activeTab === "connected-apps" && <ConnectedAppsPanel api={api} />}
          {activeTab === "topics" && session && canManageTeam(session) && <TopicsPanel key={session.team.id} api={api} session={session} />}
          {activeTab === "team" && session && canManageTeam(session) && (
            <TeamManagementPanel
              api={api}
              session={session}
              onRefresh={() => void transition(() => { setTeamEditorResetVersion((version) => version + 1); return loadSession(); })}
              resetVersion={teamEditorResetVersion}
              refreshError={error}
              refreshing={loading}
              onTeamUpdated={(team) => setSession((current) => current ? { ...current, team } : current)}
            />
          )}
          {activeTab === "credential" && session && (
            <CredentialPanel
              key={session.team.id}
              api={api}
              session={session}
              onRotated={(rotated) => onSelfRotation(rotated.api_key)}
              onSSOCredentialsChanged={(credentials) => {
                setSession((current) => current?.team.id === session.team.id ? {
                  ...current,
                  personal_credentials: credentials,
                } : current);
              }}
            />
          )}
        </Suspense>
      </PanelErrorBoundary>}
    </PortalShell>
  );
}

function UserContextBar({ api, session }: { api: UserApi; session: UserSession }) {
  const [open, setOpen] = useState(false);
  // Replacing the API identity remounts the open connection content even when
  // a new credential still belongs to this team.
  useEffect(() => { setOpen(false); }, [api]);
  return <Dialog open={open} onOpenChange={setOpen}><DialogTrigger asChild><Button variant="outline" size="sm"><Network size={16} aria-hidden="true" /><span>Connect</span></Button></DialogTrigger>
    <DialogContent className="max-h-[85dvh] overflow-auto sm:max-w-2xl"><DialogHeader><DialogTitle>Connect to Dense-Mem</DialogTitle><DialogDescription>Copy the full MCP URL into your remote client and choose Streamable HTTP. No Dense-Mem package is required.</DialogDescription></DialogHeader>
      <div className="connection-details min-w-0">
        {open && <OnboardingConnection api={api} ordinaryBase={session.public_base_url} canShowCredential={canShowMyCredential(session)} onClose={() => setOpen(false)} />}
        <div><h3>Current portal team</h3><strong>{session.team.name}</strong><code className="break-all" aria-label="Team ID">{session.team.id}</code></div>
      </div>
    </DialogContent>
  </Dialog>;
}

function LazyPanelFallback() {
  return <LoadingState label="Loading panel" />;
}

function CredentialPanel({
  api,
  session,
  onRotated,
  onSSOCredentialsChanged,
}: {
  api: UserApi;
  session: UserSession;
  onRotated: (rotated: RotateResponse) => void;
  onSSOCredentialsChanged: (credentials: UserCredential[]) => void;
}) {
  const [creating, setCreating] = useState(false);
  const transition = useViewTransition();
  const generatedKey = useRef<HTMLInputElement>(null);
  const createButton = useRef<HTMLButtonElement>(null);
  const [createdAPIKey, setCreatedAPIKey] = useState("");
  const [name, setName] = useState("");
  const [reading, setReading] = useState("");
  const [rateLimit, setRateLimit] = useState("120");
  const [expiresAt, setExpiresAt] = useState("");
  const [selectedCredentialID, setSelectedCredentialID] = useState<string | null>(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const confirm = useConfirmation();
  const isSSO = session.credential === null;
  const personalCredentials = isSSO ? (session.personal_credentials ?? []) : [];
  const selectedPersonalCredential = personalCredentials.find((credential) => credential.id === selectedCredentialID) ?? personalCredentials[0] ?? null;
  const personalCredential = isSSO ? selectedPersonalCredential : session.credential;
  const maxScopes = session.membership.grants;
  const canRotate = isSSO ? maxScopes.includes("read") : Boolean(personalCredential?.scopes.includes("write") && maxScopes.includes("write"));
  const canRevoke = Boolean(personalCredential) && maxScopes.includes("read");
  const clearDirty = useUnsavedChanges(isSSO && Boolean(name || expiresAt || rateLimit !== "120" || reading));
  const warning = `Anyone with this key, including apps and browsers already connected, can search and list your private ${session.team.name} notes and view their history. Your key stays the same. They cannot change those notes. Configured models may process search results. If you've shared this key, rotate it first.`;

  async function changeReading(key: UserCredential) {
    const enable = !key.read_owner_notes;
    if (!await confirm({
      title: enable ? `Allow ${key.name} to read my ${session.team.name} notes?` : `Stop access to my ${session.team.name} notes?`,
      description: enable ? warning : "This takes effect for everyone using this key. It keeps its own notes. Anything already read or copied cannot be recalled.",
      confirmLabel: enable ? "Allow reading my notes" : "Stop access",
    })) return;
    setBusy(true);
    setError("");
    try {
      const changed = await api.changeOwnerReading(key, enable);
      onSSOCredentialsChanged(personalCredentials.map((item) => item.id === changed.id ? changed : item));
    } catch (err) {
      setError(readError(err));
    } finally {
      setBusy(false);
    }
  }

  async function createSSOCredential(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!reading || busy) return;
    const trimmedName = name.trim();
    const parsedRateLimit = Number.parseInt(rateLimit, 10);
    if (!Number.isFinite(parsedRateLimit) || parsedRateLimit <= 0) {
      setError("Rate limit must be greater than zero.");
      return;
    }
    setBusy(true);
    setError("");
    try {
      const created = await api.createSSOCredential({
        name: trimmedName,
        scopes: ["read"],
        expected_team_id: session.team.id,
        expected_membership_id: session.membership.membership_id,
        read_owner_notes: reading === "yes",
        rate_limit: parsedRateLimit,
        expires_at: credentialExpiryInput(expiresAt),
      });
      setCreatedAPIKey(created.api_key);
      setCreating(false);
      const nextCredentials = [...personalCredentials, created.credential];
      setSelectedCredentialID(created.credential.id);
      onSSOCredentialsChanged(nextCredentials);
      setName("");
      setExpiresAt("");
      setRateLimit("120");
      setReading("");
      clearDirty();
    } catch (err) {
      setError(readError(err));
    } finally {
      setBusy(false);
    }
  }

  async function rotate() {
    if (!await confirm({ title: `Rotate ${personalCredential?.name}?`, description: "The old secret will stop working. All browsers and apps connected with this key will need to reconnect. Its notes and permissions will stay the same.", confirmLabel: "Rotate key", destructive: true })) {
      return;
    }
    setBusy(true);
    setError("");
    try {
      const rotated = isSSO && personalCredential
        ? await api.rotateSSOCredential(personalCredential.id)
        : await api.rotateCredential();
      setCreatedAPIKey(rotated.api_key);
      if (isSSO) {
        onSSOCredentialsChanged(personalCredentials.map((credential) => credential.id === rotated.credential.id ? rotated.credential : credential));
      } else {
        onRotated(rotated);
      }
    } catch (err) {
      setError(readError(err));
    } finally {
      setBusy(false);
    }
  }

  async function revoke() {
    if (!personalCredential || !await confirm({ title: `Permanently delete ${personalCredential.name}?`, description: "The key and its connections will stop working now. Its own private notes will be permanently erased. Transfer review or a copy hold may delay completion. The owner’s SSO notes, shared memory and other keys will remain.", confirmLabel: "Delete key and erase its notes", destructive: true })) {
      return;
    }
    setBusy(true);
    setError("");
    try {
      await api.revokeSSOCredential(personalCredential.id);
      const nextCredentials = personalCredentials.filter((credential) => credential.id !== personalCredential.id);
      setSelectedCredentialID(nextCredentials[0]?.id ?? null);
      onSSOCredentialsChanged(nextCredentials);
      setCreatedAPIKey("");
    } catch (err) {
      setError(readError(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="surface">
      <SectionHeading page title="My credentials" meta={memoryPermissionLabel((personalCredential?.memory_access ?? session.memory_access).team_shared, true)} />
      <MemoryAccessSummary access={session.memory_access} />
      <p>Private saves always go to the key’s own notes. A personal key can read team memory and can never write to your SSO notes.</p>
      {createdAPIKey && <CreatedCredentialNotice inputRef={generatedKey} apiKey={createdAPIKey} onDismiss={() => setCreatedAPIKey("")} />}
      {error && <div className="banner error" role="alert">{error}</div>}
      {isSSO && personalCredentials.length > 0 && (
        <div className="credential-list" aria-label="Owned API credentials">
          <h3>Owned API keys</h3>
          <div className="credential-list-items">
            {personalCredentials.map((credential) => (
              <button
                className="interactive-card credential-list-item"
                type="button"
                key={credential.id}
                aria-pressed={credential.id === personalCredential?.id}
                onClick={() => setSelectedCredentialID(credential.id)}
              >
                <span>{credential.name}</span>
                <small>{displayKeySuffix(credential.key_suffix)}</small>
              </button>
            ))}
          </div>
        </div>
      )}
      {personalCredential && (
        <>
          <dl className="key-detail-grid">
            <div><dt>Credential</dt><dd>{personalCredential.name}</dd></div>
            <div><dt>Key</dt><dd><code>{displayKeySuffix(personalCredential.key_suffix)}</code></dd></div>
            <div><dt>Role</dt><dd>{credentialRoleLabel(personalCredential.role)}</dd></div>
            <div><dt>Scopes</dt><dd>{personalCredential.scopes.join(", ") || "none"}</dd></div>
            <div><dt>Rate limit</dt><dd>{personalCredential.rate_limit}</dd></div>
            <div><dt>Private memory</dt><dd>{memoryPermissionLabel(personalCredential.memory_access.private)}</dd></div>
            <div><dt>Team memory</dt><dd>{memoryPermissionLabel(personalCredential.memory_access.team_shared, true)}</dd></div>
            <div><dt>Created</dt><dd>{formatDate(personalCredential.created_at)}</dd></div>
            <div><dt>Last used</dt><dd>{personalCredential.last_used_at ? formatDate(personalCredential.last_used_at) : "Never"}</dd></div>
            <div><dt>Expires</dt><dd>{personalCredential.expires_at ? formatDate(personalCredential.expires_at) : "Never"}</dd></div>
          </dl>
          {isSSO && <div className="button-row">
            <span>My private {session.team.name} notes · {personalCredential.read_owner_notes ? "Read only" : "No access"}</span>
            <Button variant="outline" type="button" disabled={busy || !personalCredential.read_revision} onClick={() => void changeReading(personalCredential)}>
              {personalCredential.read_owner_notes ? "Stop access" : "Allow reading my notes"}
            </Button>
          </div>}
          <div className="button-row">
            <Button variant="default" className="primary-button" type="button" disabled={!canRotate || busy} onClick={() => void rotate()}>
              <RefreshCw size={16} aria-hidden="true" />
              Rotate key
            </Button>
            {isSSO && (
              <Button variant="outline" className="ghost-button" type="button" disabled={!canRevoke || busy} onClick={() => void revoke()}>
                <Trash2 size={16} aria-hidden="true" />
                Permanently delete
              </Button>
            )}
          </div>
        </>
      )}
      {isSSO && <>
        <Button ref={createButton} disabled={Boolean(createdAPIKey)} onClick={() => { setError(""); setCreating(true); }}>New API key</Button>
        <ResponsiveInspector compact open={creating} restoreFocus={() => (generatedKey.current ?? createButton.current)?.focus()} title={`Create API key · ${session.team.name}`} onOpenChange={(open) => {
          if (!open && !busy) void transition(() => {
            setName(""); setExpiresAt(""); setRateLimit("120");
            setReading("");
            setCreating(false);
          });
        }}>
        <p>Personal key · {session.team.name}. This key can read team memory and write only to its own private notes. It stops working if you leave {session.team.name}.</p>
        {error && <p role="alert">{error}</p>}
        <form className={`key-form${personalCredential ? " credential-create-form" : ""}`} onSubmit={createSSOCredential}>
          {personalCredential && <h3>Create another API key</h3>}
          <FieldRow label="Credential name" htmlFor="sso-personal-credential-name">
            <Input id="sso-personal-credential-name" value={name} onChange={(event) => setName(event.target.value)} />
          </FieldRow>
          <FieldRow label={`May this key read your private ${session.team.name} notes?`} htmlFor="sso-personal-credential-permission">
            <NativeSelect id="sso-personal-credential-permission" required value={reading} onChange={(event) => setReading(event.target.value)}>
              <NativeSelectOption value="" disabled>Choose access</NativeSelectOption>
              <NativeSelectOption value="no">No, only its own private notes</NativeSelectOption>
              <NativeSelectOption value="yes">Yes, also read my {session.team.name} notes</NativeSelectOption>
            </NativeSelect>
          </FieldRow>
          {reading === "yes" && <p className="span">{warning}</p>}
          <FieldRow label="Rate limit" htmlFor="sso-personal-credential-rate-limit">
            <Input id="sso-personal-credential-rate-limit" inputMode="numeric" value={rateLimit} onChange={(event) => setRateLimit(event.target.value)} />
          </FieldRow>
          <FieldRow label="Expires (UTC, optional)" htmlFor="sso-personal-credential-expires">
            <Input id="sso-personal-credential-expires" type="datetime-local" value={expiresAt} onChange={(event) => setExpiresAt(event.target.value)} />
          </FieldRow>
          <Button variant="default" className="primary-button span" type="submit" disabled={busy || !reading || !session.membership.grants.includes("read")}>
            <KeyRound size={16} aria-hidden="true" />
            Create API key
          </Button>
        </form>
        </ResponsiveInspector>
        <PersonalCleanup api={api} credentials={personalCredentials} />
      </>}
    </section>
  );
}

function readError(error: unknown): string {
  return error instanceof Error ? error.message : "Request failed.";
}

function displayKeySuffix(suffix: string | null): string {
  return suffix ? `******${suffix}` : "Unavailable";
}

function credentialRoleLabel(role: UserCredential["role"] | null | undefined): string {
  return role === "manager" ? "Manager" : "Member";
}

function formatDate(value: string): string {
  return new Intl.DateTimeFormat(undefined, { dateStyle: "medium", timeStyle: "short" }).format(new Date(value));
}
