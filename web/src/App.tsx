import { Label } from "./ui/primitives/label";
import { Input } from "./ui/primitives/input";
import { Button } from "./ui/primitives/button";
import { Textarea } from "./ui/primitives/textarea";
import { FormEvent, lazy, ReactNode, Suspense, useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  Activity,
  AlertTriangle,
  Ban,
  KeyRound,
  ListFilter,
  LogOut,
  MessageSquare,
  Pencil,
  Plus,
  RefreshCw,
  Search,
  Settings,
  ShieldCheck,
  Trash2,
  Users,
} from "lucide-react";
import {
  ControlApi,
  ControlIdentityProvider,
  Team,
  listControlIdentityProviders,
} from "./api";
import type { OperationLogQuery } from "./api";
import { TeamCredentialsPanel } from "./control/TeamCredentialsPanel";
import { TeamOverviewPanel, TeamWorkspaceShell } from "./control/TeamWorkspace";
import type { TeamWorkspaceTab } from "./control/TeamWorkspace";
import { readError } from "./control/utils";
import { isAbortError } from "./http";
import { TeamDirectory } from "./control/TeamDirectory";
import { OnboardingPanel } from "./control/OnboardingPanel";
import type { LogReturn } from "./control/LogsPanel";
import type { ConfigTab } from "./control/ConfigPanel";
import { ApiError } from "./http";
import { NavigationPatch, PortalEnvironment, portalHref, usePortalNavigation, useUnsavedChanges } from "./ui/navigation";
import { useConfirmation } from "./ui/confirmation";
import { ThemeControl, usePortalTheme } from "./ui/theme";
import type { ThemeName } from "./ui/theme";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "./ui/primitives/dialog";
import { PanelErrorBoundary, FieldRow, AuthShell, LoadingState, PortalShell, SectionHeading } from "./ui/components";
import { DenseMemMark } from "./ui/motion";

const SecurityPanel = lazy(() => import("./control/SecurityPanel").then((module) => ({ default: module.SecurityPanel })));
const TeamTransferPanel = lazy(() => import("./control/TeamTransferPanel").then((module) => ({ default: module.TeamTransferPanel })));
const SSOPanel = lazy(() => import("./control/SSOPanel").then((module) => ({ default: module.SSOPanel })));
const ConfigDrawer = lazy(() => import("./control/ConfigPanel").then((module) => ({ default: module.ConfigDrawer })));
const ConfigPanel = lazy(() => import("./control/ConfigPanel").then((module) => ({ default: module.ConfigPanel })));
const TopicMaintenanceConfigPanel = lazy(() => import("./control/ConfigPanel").then((module) => ({ default: module.TopicMaintenanceConfigPanel })));
const LogsPanel = lazy(() => import("./control/LogsPanel").then((module) => ({ default: module.LogsPanel })));
const RecallFeedbackPanel = lazy(() => import("./control/RecallFeedbackPanel").then((module) => ({ default: module.RecallFeedbackPanel })));
const SearchConvergencePanel = lazy(() => import("./control/SearchConvergencePanel").then((module) => ({ default: module.SearchConvergencePanel })));
const ConflictQueuePanel = lazy(() => import("./control/ConflictQueuePanel").then(module => ({ default: module.ConflictQueuePanel })));
const RememberAttemptsPanel = lazy(() => import("./control/RememberAttemptsPanel").then((module) => ({ default: module.RememberAttemptsPanel })));

const TOKEN_STORAGE_KEY = "denseMem.controlToken";
const THEME_STORAGE_KEY = "denseMem.controlTheme";

type LoadState = "idle" | "loading" | "error";
type Theme = ThemeName;
type PortalTab = "all-teams" | "teams" | "transfers" | "recall-feedback" | "search" | "logs" | "security" | "sso" | "config" | "maintenance";
type RememberLink = { teamID: string; view: "calls" | "attempts"; attemptID: string; invocationID: string };

function normalizedTeamID(value: string | null) {
  return value && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(value) ? value.toLowerCase() : "";
}

function readRememberLink(params = new URLSearchParams(window.location.search)): RememberLink {
  const teamID = normalizedTeamID(params.get("team_id"));
  const view = params.get("remember_view") === "calls" || (!params.has("remember_view") && params.has("invocation_id")) ? "calls" : "attempts";
  return {
    teamID,
    view,
    attemptID: params.get("attempt_id") ?? "",
    invocationID: params.get("invocation_id") ?? "",
  };
}

export function App() { return <PortalEnvironment><ControlApp /></PortalEnvironment>; }

function ControlApp() {
  const [draftToken, setDraftToken] = useState("");
  const [api, setApi] = useState<ControlApi | null>(null);
  const activeClient = useRef<ControlApi | null>(null);
  const [ssoProviders, setSSOProviders] = useState<ControlIdentityProvider[]>([]);
  const [authError, setAuthError] = useState("");
  // Without a stored token the SSO session probe decides; do not flash the form first.
  const [probingSession, setProbingSession] = useState(true);
  const { theme, preference, setPreference } = usePortalTheme(THEME_STORAGE_KEY);
  const { transition } = usePortalNavigation();
  const themeMenu = <ThemeControl preference={preference} onChange={setPreference} />;

  const beginSession = useCallback(() => {
    const client = new ControlApi("", "/control/api", () => {
      if (activeClient.current !== client) return;
      activeClient.current = null;
      setApi(null);
      setAuthError("Your session expired. Sign in again.");
    });
    activeClient.current = client;
    setApi(client);
  }, []);

  useEffect(() => {
    let cancelled = false;
    void listControlIdentityProviders()
      .then((providers) => {
        if (!cancelled) {
          setSSOProviders(providers);
        }
      })
      .catch(() => {
        if (!cancelled) {
          setSSOProviders([]);
        }
      });
    sessionStorage.removeItem(TOKEN_STORAGE_KEY);
      void new ControlApi().session()
        .then(() => {
          if (!cancelled) beginSession();
        })
        .catch((failure) => {
          if (!cancelled && !(failure instanceof ApiError && failure.status === 401)) setAuthError("Session check failed. Reload to retry or sign in again.");
        })
        .finally(() => {
          if (!cancelled) setProbingSession(false);
        });
    return () => {
      cancelled = true;
    };
  }, [beginSession]);

  async function submitToken(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const nextToken = draftToken.trim();
    if (!nextToken) {
      setAuthError("Token is required.");
      return;
    }
    const nextApi = new ControlApi();
    try {
      await nextApi.createControlTokenSession(nextToken);
      setDraftToken("");
      beginSession();
      setAuthError("");
    } catch (error) {
      setAuthError(error instanceof Error ? error.message : "Authentication failed.");
    } finally {
      setDraftToken("");
    }
  }

  async function signOut() {
    setAuthError("");
    if (api) {
      try {
        await new ControlApi().logoutControlSSO();
      } catch {
        if (activeClient.current !== api) return;
        setAuthError("Sign-out could not be confirmed. Please retry.");
        return;
      }
    }
    if (activeClient.current !== api) return;
    activeClient.current = null;
    sessionStorage.removeItem(TOKEN_STORAGE_KEY);
    setDraftToken("");
    setApi(null);
  }

  if (!api && probingSession) {
    return (
      <AuthShell theme={theme} title="Dense-Mem Control" icon={<DenseMemMark />} onSubmit={(event) => event.preventDefault()} actions={themeMenu}>
        <LoadingState label="Checking sign-in" />
      </AuthShell>
    );
  }

  if (!api) {
    return (
      <AuthShell
        theme={theme}
        title="Dense-Mem Control"
        icon={<DenseMemMark />}
        onSubmit={submitToken}
        actions={themeMenu}
      >
        <Label htmlFor="portal-token">Control token</Label>
        <Input
          id="portal-token"
          type="password"
          value={draftToken}
          onChange={(event) => setDraftToken(event.target.value)}
          autoComplete="current-password"
        />
        {authError && <p className="field-error" role="alert">{authError}</p>}
        <Button variant="default" className="primary-button" type="submit">
          <ShieldCheck size={17} aria-hidden="true" />
          Unlock
        </Button>
        {ssoProviders.length > 0 && (
          <div className="button-row">
            {ssoProviders.map((provider) => (
              <Button variant="outline"
                className="ghost-button"
                key={provider.id}
                type="button"
                onClick={() => window.location.assign(`/control/auth/start/${encodeURIComponent(provider.id)}`)}
              >
                <ShieldCheck size={17} aria-hidden="true" />
                Sign in with {provider.name}
              </Button>
            ))}
          </div>
        )}
      </AuthShell>
    );
  }

  return <Portal api={api} theme={theme} themeMenu={themeMenu} authError={authError} onSignOut={() => void transition(signOut)} />;
}

function Portal({ api, theme, themeMenu, authError, onSignOut }: { api: ControlApi; theme: Theme; themeMenu: ReactNode; authError: string; onSignOut: () => void }) {
  const { parameters, entryIndex, navigate: navigateTo, transition } = usePortalNavigation();
  const sections: PortalTab[] = ["all-teams", "teams", "transfers", "recall-feedback", "search", "logs", "security", "sso", "config", "maintenance"];
  const requestedSection = parameters.get("section");
  const legacyRemember = parameters.has("remember_view") || parameters.has("attempt_id") || parameters.has("invocation_id");
  const activeTab: PortalTab = sections.includes(requestedSection as PortalTab) ? requestedSection as PortalTab : legacyRemember ? "teams" : "all-teams";
  const workspaceTabs: TeamWorkspaceTab[] = ["overview", "credentials", "remember-attempts", "evidence-conflicts", "settings"];
  const requestedWorkspace = parameters.get("team_tab");
  const teamWorkspaceTab = workspaceTabs.includes(requestedWorkspace as TeamWorkspaceTab) ? requestedWorkspace as TeamWorkspaceTab : legacyRemember ? "remember-attempts" : "overview";
  const [teams, setTeams] = useState<Team[]>([]);
  const [totalTeams, setTotalTeams] = useState(0);
  const linkedTeamID = normalizedTeamID(parameters.get("team_id"));
  const selectedTeamId = activeTab === "teams" ? linkedTeamID : "";
  const selectedTeam = teams.find((team) => team.id === selectedTeamId) ?? null;
  const [creatingTeam, setCreatingTeam] = useState(false);
  const [loadState, setLoadState] = useState<LoadState>("loading");
  const [error, setError] = useState("");
  const [teamEditorResetVersion, setTeamEditorResetVersion] = useState(0);
  const [logsResetVersion, setLogsResetVersion] = useState(0);
  const investigations = useRef(new Map<number, LogReturn>());
  function navigate(patch: NavigationPatch, replace = false, origin?: LogReturn) {
    return navigateTo(patch, replace, (index) => {
      // A new branch reuses the discarded forward entries' indices.
      for (const source of investigations.current.keys()) {
        if (source >= index) investigations.current.delete(source);
      }
      if (origin) investigations.current.set(index - 1, origin);
    });
  }
  const [editor, setEditor] = useState<ConfigTab>();
  useEffect(() => setEditor(undefined), [entryIndex]);
  const logsScope = parameters.get("logs_scope");
  const logsCorrelationID = parameters.get("correlation_id");
  const logsInvocationID = parameters.get("invocation_id");
  const logsQuery = useMemo<OperationLogQuery>(() => ({ team_id: logsScope === "all" ? undefined : linkedTeamID || undefined, correlation_id: logsCorrelationID || undefined, invocation_id: logsInvocationID || undefined }), [logsScope, linkedTeamID, logsCorrelationID, logsInvocationID]);
  const loadRequest = useRef(0);
  const loadController = useRef<AbortController | null>(null);
  const teamIDs = useRef(new Set<string>());
  teamIDs.current = new Set(teams.map((team) => team.id));

  // Every page is loaded, so pickers, filters and name lookups see all teams.
  const loadTeams = useCallback(async () => {
    const request = ++loadRequest.current;
    loadController.current?.abort();
    const controller = new AbortController();
    loadController.current = controller;
    setLoadState("loading"); setError("");
    try {
      const page = await api.listAllTeams(controller.signal);
      if (request !== loadRequest.current) return;
      setTeams(page.data); setTotalTeams(page.pagination.total); setLoadState("idle");
    } catch (err) {
      if (request === loadRequest.current && !isAbortError(err)) { setLoadState("error"); setError(readError(err)); }
    }
  }, [api]);

  useEffect(() => {
    if (!teamIDs.current.size || (linkedTeamID && !teamIDs.current.has(linkedTeamID))) void loadTeams();
    else setLoadState("idle");
    return () => { loadRequest.current += 1; loadController.current?.abort(); };
  }, [loadTeams, linkedTeamID]);

  async function openSection(section: PortalTab) {
    const patch = { section, team_id: null, logs_scope: section === "logs" ? "all" : null, team_tab: null, tab: null, remember_view: null, attempt_id: null, invocation_id: null, correlation_id: null };
    // A new history entry already remounts Logs; only a same-entry click needs a reset.
    const sameEntry = new URL(portalHref(patch), window.location.origin).href === window.location.href;
    const accepted = await navigate(patch);
    if (accepted && section === "logs" && sameEntry) {
      investigations.current.delete(entryIndex);
      setLogsResetVersion((version) => version + 1);
    }
    return accepted;
  }
  function openTeamWorkspace(tab: TeamWorkspaceTab, teamID = selectedTeamId) {
    return navigate({ section: "teams", logs_scope: null, team_id: teamID, team_tab: tab, tab: null, remember_view: tab === "remember-attempts" ? "attempts" : null, attempt_id: null, invocation_id: null, correlation_id: null });
  }

  const [deletionWarning, setDeletionWarning] = useState<{ retained: number; degraded: boolean }>();
  const teamPages = [
    ["overview", "Overview", Activity], ["credentials", "Credentials", KeyRound],
    ["remember-attempts", "Remember history", Activity], ["evidence-conflicts", "Evidence conflicts", AlertTriangle],
    ["settings", "Team settings", Settings],
  ] as const;
  const navItems = ([
    ["all-teams", "All teams", "Workspace", Users], ["transfers", "Team transfers", "Workspace", Users],
    ["logs", "Logs", "Operations", ListFilter], ["search", "Search readiness", "Operations", Search],
    ["recall-feedback", "Recall feedback", "Operations", MessageSquare], ["maintenance", "Memory housekeeping", "Operations", Activity],
    ["sso", "Identity & access", "Administration", ShieldCheck], ["security", "IP bans", "Administration", Ban],
    ["config", "Service settings", "Administration", Settings],
  ] as const).map(([id, label, group, Icon]) => ({ id, label, icon: <Icon size={17} aria-hidden="true" />, group,
    active: activeTab === id || (id === "all-teams" && activeTab === "teams"),
    href: portalHref({ section: id, team_id: null, team_tab: null, tab: null, logs_scope: id === "logs" ? "all" : null, correlation_id: null, invocation_id: null, remember_view: null, attempt_id: null }),
    onClick: () => openSection(id),
  }));
  function changeLogScope(scope: OperationLogQuery, origin?: LogReturn) {
    void navigate({ section: "logs", logs_scope: scope.team_id ? "team" : "all", team_id: scope.team_id ?? null,
      correlation_id: scope.correlation_id ?? null, invocation_id: scope.invocation_id ?? null }, !origin, origin);
  }
  const rememberLink = readRememberLink(parameters);
  const unavailableTeam = activeTab === "teams" && !selectedTeam && loadState !== "loading";
  const selectTeam = (id: string) => openTeamWorkspace(activeTab === "teams" ? teamWorkspaceTab : "overview", id);
  return <PortalShell theme={theme} title="Dense-Mem Control" icon={<DenseMemMark />}
    navLabel="Control navigation" navItemsLabel="Control sections" navItems={navItems}
    commandItems={teams.map((team) => ({ id: `team-${team.id}`, label: team.name, group: "Team", onSelect: () => selectTeam(team.id) }))}
    contextBar={<span className="current-team" aria-label="Current workspace">{activeTab === "teams" ? selectedTeam?.name ?? "Team unavailable" : "Service"}</span>}
    topbarActions={<>{themeMenu}{(activeTab === "all-teams" || activeTab === "teams" || loadState === "error") && <Button variant="ghost" size="icon" className="icon-button" type="button" aria-label="Refresh teams" disabled={loadState === "loading"} onClick={() => void transition(() => { setTeamEditorResetVersion((version) => version + 1); return loadTeams(); })}><RefreshCw size={17} aria-hidden="true" /></Button>}<Button variant="ghost" className="ghost-button max-md:size-8.5 max-md:p-0" type="button" aria-label="Sign out" onClick={onSignOut}><LogOut size={17} aria-hidden="true" /><span className="sign-out-label">Sign out</span></Button></>}
    detailLabel="Control details" error={authError || error || (unavailableTeam ? "Linked team is unavailable or you do not have access." : requestedSection && !sections.includes(requestedSection as PortalTab) ? "This section is unavailable. Choose a destination from navigation." : "")}>
    {deletionWarning && <div role="alert">
      Team deleted.{" "}
      {deletionWarning.retained > 0 && <span>Sealed records retained: {deletionWarning.retained}. They contain inseparable SSO and key text and cannot be accessed. </span>}
      {deletionWarning.degraded && <span>Cache cleanup could not be confirmed. Check the service logs. </span>}
      <Button variant="ghost" onClick={() => setDeletionWarning(undefined)}>Dismiss</Button>
    </div>}
    <PanelErrorBoundary key={activeTab}>
    <Suspense fallback={<LazyPanelFallback />}>
      {(activeTab === "all-teams" || (activeTab === "teams" && selectedTeam)) && <OnboardingPanel key={activeTab + ":" + (selectedTeam?.id ?? "all")} api={api} teamID={activeTab === "teams" ? selectedTeam?.id : undefined} onOpen={(section) => void openSection(section)} />}
      {activeTab === "all-teams" && loadState === "error" ? <Button variant="outline" onClick={() => void loadTeams()}>Retry loading teams</Button> : activeTab === "all-teams" && <TeamDirectory teams={teams} loading={loadState === "loading"} total={totalTeams} onCreate={() => setCreatingTeam(true)} onSelect={(id) => void openTeamWorkspace("overview", id)} />}
      {activeTab === "transfers" && <TeamTransferPanel api={api} teams={teams} />}
      {activeTab === "teams" && (selectedTeam ? <><nav aria-label="Team sections" className="team-pages">{teamPages.map(([id, name, Icon]) =>
        <a key={id} aria-current={teamWorkspaceTab === id ? "page" : undefined}
          href={portalHref({ section: "teams", team_id: selectedTeam.id, team_tab: id, tab: null, correlation_id: null, invocation_id: null, attempt_id: null, remember_view: id === "remember-attempts" ? "attempts" : null })}
          onClick={(event) => { if (!event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey) { event.preventDefault(); void openTeamWorkspace(id); } }}><Icon size={16} />{name}</a>
      )}</nav><TeamWorkspace key={selectedTeam.id + ":" + teamWorkspaceTab + ":" + entryIndex} api={api} team={selectedTeam} activeTab={teamWorkspaceTab} resetVersion={teamEditorResetVersion} refreshing={loadState === "loading"}
        onOpenLogs={(query) => { void navigate({ section: "logs", logs_scope: query?.team_id ? "team" : "all", team_id: query?.team_id ?? selectedTeamId, team_tab: null, tab: null, remember_view: null, attempt_id: null, correlation_id: query?.correlation_id ?? null, invocation_id: query?.invocation_id ?? null }); }}
        onUpdated={(team) => setTeams((current) => current.map((item) => item.id === team.id ? team : item))}
        onDeleted={(degraded, retained) => { setDeletionWarning(degraded || retained ? { retained, degraded } : undefined); setTeams((current) => current.filter((team) => team.id !== selectedTeam.id)); void navigate({ section: "all-teams", team_id: null, team_tab: null }); void loadTeams(); }}
        rememberLink={rememberLink.teamID === selectedTeam.id ? rememberLink : undefined}
        onRememberSelection={(view, id) => void navigate({ remember_view: view, attempt_id: view === "attempts" ? id : null, invocation_id: view === "calls" ? id : null }, true)}
      /></> : loadState === "loading" ? <LoadingState label="Loading teams" /> : <div className="empty-state">Choose an available team from All teams.</div>)}
      {activeTab === "search" && <SearchConvergencePanel api={api} />}
      {activeTab === "recall-feedback" && <><div className="section-tools"><Button variant="outline" onClick={() => setEditor("recall-feedback")}>Feedback retention</Button></div><RecallFeedbackPanel api={api} teams={teams} /></>}
      {activeTab === "logs" && <LogsPanel key={entryIndex + ":" + logsResetVersion} api={api} teams={teams} initialQuery={logsQuery}
        restore={investigations.current.get(entryIndex)}
        canReturn={investigations.current.has(entryIndex - 1)} onScope={changeLogScope} onRetention={() => setEditor("operation-logs")} />}
      {activeTab === "security" && <SecurityPanel api={api} />}
      {activeTab === "sso" && <><div className="section-tools"><Button variant="outline" onClick={() => setEditor("sso")}>Sign-in settings</Button></div><SSOPanel api={api} teams={teams} /></>}
      {activeTab === "config" && <ConfigPanel api={api} tab={parameters.get("tab") ?? undefined} onTabChange={(tab) => void navigate({ tab: tab ?? null }, !tab)} />}
      {activeTab === "maintenance" && <TopicMaintenanceConfigPanel api={api} />}
      {editor && <ConfigDrawer api={api} tab={editor} onClose={() => setEditor(undefined)} />}
    </Suspense>
    </PanelErrorBoundary>
    <Dialog open={creatingTeam} onOpenChange={(open) => { if (open) setCreatingTeam(true); else void transition(() => setCreatingTeam(false)); }}>
      <DialogContent><DialogHeader><DialogTitle>Create team</DialogTitle><DialogDescription>Give the team a name and an optional description.</DialogDescription></DialogHeader><TeamCreateForm api={api} onCreated={(team) => { setCreatingTeam(false); setTeams((current) => [...current, team]); setTotalTeams((current) => current + 1); void openTeamWorkspace("overview", team.id); }} /></DialogContent>
    </Dialog>
  </PortalShell>;
}

function LazyPanelFallback() {
  return <LoadingState label="Loading panel" />;
}
function TeamCreateForm({ api, onCreated }: { api: ControlApi; onCreated: (team: Team) => void }) {
  const [name, setName] = useState("");
  const [description, setDescription] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const clearDirty = useUnsavedChanges(Boolean(name || description));

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (name.trim().length < 3) {
      setError("Name must be at least 3 characters.");
      return;
    }
    setBusy(true);
    setError("");
    try {
      const team = await api.createTeam({ name: name.trim(), description: description.trim() });
      setName("");
      setDescription("");
      clearDirty();
      onCreated(team);
    } catch (err) {
      setError(readError(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <form className="inline-form" onSubmit={submit}>
      <FieldRow label="Name" htmlFor="new-team-name">
        <Input id="new-team-name" value={name} onChange={(event) => setName(event.target.value)} />
      </FieldRow>
      <FieldRow label="Description" htmlFor="new-team-description">
        <Input id="new-team-description" value={description} onChange={(event) => setDescription(event.target.value)} />
      </FieldRow>
      {error && <p className="field-error" role="alert">{error}</p>}
      <Button variant="default" className="primary-button compact" type="submit" disabled={busy}>
        <Plus size={16} aria-hidden="true" />
        Create
      </Button>
    </form>
  );
}

function TeamWorkspace({
  api,
  team,
  activeTab,
  onOpenLogs,
  onUpdated,
  onDeleted,
  rememberLink,
  onRememberSelection,
  resetVersion,
  refreshing,
}: {
  api: ControlApi;
  team: Team;
  activeTab: TeamWorkspaceTab;
  onOpenLogs: (query?: OperationLogQuery) => void;
  onUpdated: (team: Team) => void;
  onDeleted: (degraded: boolean, retained: number) => void;
  rememberLink?: RememberLink;
  onRememberSelection: (view: "calls" | "attempts", id: string) => void;
  resetVersion: number;
  refreshing: boolean;
}) {
  // Selection replaces the current URL; only a new history entry reinitializes the list.
  const initialRememberLink = useRef(rememberLink).current;
  return (
    <TeamWorkspaceShell team={team} activeTab={activeTab}>
      {activeTab === "overview" && <TeamOverviewPanel api={api} team={team} />}
      {activeTab === "credentials" && <TeamCredentialsPanel api={api} team={team} embedded />}
      {activeTab === "evidence-conflicts" && <ConflictQueuePanel api={api} team={team} /> }
      {activeTab === "remember-attempts" && (
        <PanelErrorBoundary>
        <Suspense fallback={<div className="team-embedded-panel"><LoadingState label="Loading Remember attempts" /></div>}>
          <RememberAttemptsPanel
            api={api} team={team} onOpenLogs={onOpenLogs}
            initialView={initialRememberLink?.view ?? "attempts"}
            initialAttemptID={initialRememberLink?.attemptID}
            initialInvocationID={initialRememberLink?.invocationID}
            onSelectionChange={onRememberSelection}
          />
        </Suspense>
        </PanelErrorBoundary>
      )}
      {activeTab === "settings" && (
        <TeamEditor
          api={api}
          team={team}
          resetVersion={resetVersion}
          refreshing={refreshing}
          onUpdated={onUpdated}
          onDeleted={onDeleted}
        />
      )}
    </TeamWorkspaceShell>
  );
}

function TeamEditor({
  api,
  team,
  onUpdated,
  onDeleted,
  resetVersion,
  refreshing,
}: {
  api: ControlApi;
  team: Team;
  onUpdated: (team: Team) => void;
  onDeleted: (degraded: boolean, retained: number) => void;
  resetVersion: number;
  refreshing: boolean;
}) {
  const [name, setName] = useState(team.name);
  const [description, setDescription] = useState(team.description ?? "");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    setName(team.name);
    setDescription(team.description ?? "");
    setError("");
  }, [team.id, team.name, team.description, resetVersion]);

  const clearDirty = useUnsavedChanges(name !== team.name || description !== (team.description ?? ""));
  const confirm = useConfirmation();

  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (name.trim().length < 3) {
      setError("Name must be at least 3 characters.");
      return;
    }
    setBusy(true);
    setError("");
    try {
      onUpdated(await api.updateTeam(team.id, { name: name.trim(), description: description.trim() }));
    } catch (err) {
      setError(readError(err));
    } finally {
      setBusy(false);
    }
  }

  async function remove() {
    if (!await confirm({ title: "Delete team?", confirmLabel: "Delete team", destructive: true, description: `Delete team "${team.name}"? This permanently erases shared memory, topics, all API keys and each key’s private memory on this installation. SSO members’ own notes and audit history are preserved. Inseparable legacy records stay sealed and may retain some key text. You cannot undo this.` })) {
      return;
    }
    setBusy(true);
    setError("");
    try {
      const result = await api.deleteTeam(team.id);
      clearDirty();
      onDeleted(Boolean(result.degradation), result.retained_sealed_records ?? 0);
    } catch (err) {
      setError(readError(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="team-detail-surface">
      <SectionHeading title="Team settings" />
      <form className="edit-grid" onSubmit={save}>
        <FieldRow label="Name" htmlFor="team-name">
          <Input id="team-name" value={name} disabled={busy || refreshing} onChange={(event) => setName(event.target.value)} />
        </FieldRow>
        <FieldRow label="Description" htmlFor="team-description">
          <Textarea id="team-description" value={description} disabled={busy || refreshing} onChange={(event) => setDescription(event.target.value)} />
        </FieldRow>
        {error && <p className="field-error span" role="alert">{error}</p>}
        <div className="button-row span">
          <Button variant="default" className="primary-button" type="submit" disabled={busy || refreshing}>
            <Pencil size={16} aria-hidden="true" />
            Save
          </Button>
          <Button variant="destructive" className="danger-button" type="button" disabled={busy || refreshing} onClick={remove}>
            <Trash2 size={16} aria-hidden="true" />
            Delete
          </Button>
        </div>
      </form>
    </section>
  );
}
