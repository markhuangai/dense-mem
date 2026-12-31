import type { UserOnboarding } from "../onboarding-types";
import type { MemoryAccess } from "../credentialPermissions";
import { ApiError, collectAllPages, readCookie, requestJson, type JsonRequestOptions } from "../http";
import type { TopicCoverage, TopicDraftPage, TopicKind, TopicPublication, TopicPublicationPage, TopicRecord, TopicRecordPage, TopicSourcePage, SaveTopicEdits, SourceKind } from "./topic-types";
export { ApiError } from "../http";

export type UserTeam = {
  id: string;
  name: string;
  description: string;
  config?: Record<string, unknown> | null;
  created_at: string;
  updated_at: string;
};

export type CleanupItem = {
  credential_id: string;
  operation_id?: string;
  status: string;
  can_retry: boolean;
};

export type UserCredential = {
  management?: "personal" | "team";
  read_owner_notes?: boolean;
  read_revision?: number;
  id: string;
  team_id: string;
  name: string;
  key_suffix: string;
  scopes: string[];
  role: "manager" | "member";
  rate_limit: number;
  last_used_at: string | null;
  expires_at: string | null;
  created_at: string;
  memory_access: MemoryAccess;
};

export type UserSession = {
  memory_access: MemoryAccess;
  team: UserTeam;
  membership: UserMembership;
  credential: UserCredential | null;
  teams: UserTeamOption[];
  personal_credentials: UserCredential[];
  public_base_url: string;
};

export type UserTeamOption = {
  team: UserTeam;
  membership: UserMembership;
};

export type UserMembership = {
  membership_id?: string;
  team_id: string;
  name: string;
  grants: string[];
  role: "manager" | "member";
};

export type SSOProvider = {
  id: string;
  name: string;
  kind: string;
};

export type RotateResponse = {
  api_key: string;
  credential: UserCredential;
};

export type CreatedCredential = RotateResponse;

export type Page<T> = {
  data: T[];
  pagination: {
    limit: number;
    offset: number;
    total: number;
  };
};

export type UpdateTeamInput = {
  name: string;
  description: string;
  config?: Record<string, unknown>;
};

export type CreateCredentialInput = {
  expected_membership_id?: string;
  expected_team_id?: string;
  name: string;
  scopes?: string[];
  rate_limit: number;
  expires_at?: string;
};

export type UpdateCredentialInput =
  | { name: string; scopes?: never }
  | { name?: never; scopes: string[] };

export type RecallEvidenceContext = {
  evidence_id: string;
  rank: number;
  context: string;
  context_truncated?: boolean;
  source?: string;
  source_type?: string;
  created_at?: string;
  space_kind?: "private" | "team_shared";
  equivalent_evidence_ids: string[];
  equivalents_truncated: boolean;
};

export type RelatedTopic = {
  topic_id: string;
  name: string;
  description: string;
  eligible_evidence_count: number;
  rank: number;
};

export type RecallPayload = {
  recall_id: string;
  results: RecallEvidenceContext[];
  related_topics: RelatedTopic[];
  topics_truncated: boolean;
  conflicts: Array<{ conflict_id: string; status: string }>;
  search_states: { evidence: string };
  degradations: Array<{ code: string; message: string }>;
};

export type RecallOptions = {
  topicIDs?: string[];
  topicLimit?: number;
  knownEvidenceIDs?: string[];
  knownAt?: string;
};

type RequestOptions = Pick<JsonRequestOptions, "method" | "body" | "headers" | "signal" | "cache" | "validateHeaders">;

export type UserAuthMode = "anonymous" | "api_key" | "api_key_session" | "sso";

type Envelope<T> = {
  data: T;
};

function portalSessionCSRF() { return { cookieName: document.querySelector<HTMLMetaElement>('meta[name="dense-mem-portal-csrf"]')?.content ?? "dense_mem_ui_csrf", headerName: "X-Dense-Mem-CSRF" }; }
function ssoSessionCSRF() { return { cookieName: document.querySelector<HTMLMetaElement>('meta[name="dense-mem-sso-csrf"]')?.content ?? "dense_mem_sso_csrf", headerName: "X-Dense-Mem-CSRF" }; }

export type OAuthGrant = {
  id: string;
  client_id: string;
  client_name: string;
  resource: string;
  scopes: string[];
  auth_source: "team_key" | "sso";
  created_at: string;
  last_used_at: string | null;
  expires_at: string;
};

export type OAuthGrantRevocation = {
  id: string;
  revoked: true;
};

export const OAUTH_AUTHORIZE_PATH = "/ui/oauth/authorize";
export const OAUTH_CSRF_HEADER = "X-Dense-Mem-OAuth-CSRF";
export const OAUTH_DENIAL_MESSAGE = "This sign-in cannot authorize the requested connection.";

export type OAuthTeamSharedAccess = "write" | "read" | "none";

export type OAuthConsentRequest = {
  request_id: string;
  client: {
    client_id: string;
    client_name: string;
    registration_kind: "dcr" | "cimd";
    redirect_uri: string;
  };
  resource: string;
  resource_kind: "default" | "alias";
  connection_alias: string | null;
  requested_scopes: string[];
  expires_at: string;
  sso_unavailable?: boolean;
  sso_providers: Array<{ id: string; name: string }>;
};

export type OAuthKeyPreview = {
  personal?: boolean;
  read_owner_notes?: boolean;
  preview_id: string;
  team_id: string;
  team_name: string;
  credential_name: string;
  role: string;
  scopes: string[];
  private_memory: boolean;
  team_shared_access: OAuthTeamSharedAccess;
};

export type OAuthSSOTeam = {
  team_id: string;
  team_name: string;
  role: string;
  scopes: string[];
  team_shared_access: OAuthTeamSharedAccess;
};

export type OAuthSSOConsent = {
  provider_id: string;
  display_name: string;
  email: string;
  teams: OAuthSSOTeam[];
};

export type OAuthRedirect = {
  redirect_url: string;
};

// The base path is the pathname prefix before /ui/oauth/authorize. Each segment
// must be non-empty so a crafted "//host" prefix can never become a
// protocol-relative request target. Segments admit exactly the characters
// PUBLIC_BASE_URL accepts; oauth-base-paths.json tests both rules.
const OAUTH_AUTHORIZE_ROUTE = /^((?:\/[A-Za-z0-9._~-]+)*)\/ui\/oauth\/authorize\/?$/;

export function oauthAuthorizeBasePath(pathname: string): string | null {
  return OAUTH_AUTHORIZE_ROUTE.exec(pathname)?.[1] ?? null;
}

export function oauthSSOStartUrl(basePath: string, providerId: string, requestId: string): string {
  const returnPath = `${basePath}${OAUTH_AUTHORIZE_PATH}?request=${encodeURIComponent(requestId)}`;
  return `${portalPath(`/ui/api/sso/start/${encodeURIComponent(providerId)}`)}?redirect=${encodeURIComponent(returnPath)}`;
}

// OAuthConsentApi calls the browser-bound consent endpoints for one
// authorization request. The per-request CSRF token stays in this instance's
// memory. Every GET rotates it server-side, so only the most recently started
// load() may replace it.
export class OAuthConsentApi {
  private readonly path: string;
  private csrfToken = "";
  private loadSequence = 0;

  constructor(basePath: string, requestId: string) {
    this.path = `${basePath}/oauth/requests/${encodeURIComponent(requestId)}`;
  }

  async load(): Promise<OAuthConsentRequest> {
    const sequence = ++this.loadSequence;
    const { csrf_token: csrfToken, ...request } = (await this.request<Envelope<OAuthConsentRequest & { csrf_token: string }>>("", "GET")).data;
    if (sequence === this.loadSequence) {
      this.csrfToken = csrfToken;
    }
    return request;
  }

  async ssoIdentity(): Promise<OAuthSSOConsent> {
    return (await this.request<Envelope<OAuthSSOConsent>>("/sso", "GET")).data;
  }

  async previewKey(teamKey: string): Promise<OAuthKeyPreview> {
    return (await this.request<Envelope<OAuthKeyPreview>>("/preview-key", "POST", { team_key: teamKey })).data;
  }

  async approveWithTeamKey(teamKey: string, previewId: string): Promise<OAuthRedirect> {
    return (await this.request<Envelope<OAuthRedirect>>("/approve", "POST", { method: "team_key", team_key: teamKey, preview_id: previewId })).data;
  }

  async approveWithSSO(teamId: string): Promise<OAuthRedirect> {
    return (await this.request<Envelope<OAuthRedirect>>("/approve", "POST", { method: "sso", team_id: teamId }, true)).data;
  }

  async deny(): Promise<OAuthRedirect> {
    return (await this.request<Envelope<OAuthRedirect>>("/deny", "POST")).data;
  }

  private request<T>(suffix: string, method: string, body?: unknown, ssoCSRF = false): Promise<T> {
    if (suffix && !this.csrfToken) {
      return Promise.reject(new Error("Authorization request is not loaded."));
    }
    return requestJson<T>(this.path + suffix, {
      method,
      body,
      credentials: "same-origin",
      cache: "no-store",
      headers: this.csrfToken ? { [OAUTH_CSRF_HEADER]: this.csrfToken } : undefined,
      csrf: ssoCSRF ? ssoSessionCSRF() : undefined,
    });
  }
}

// A sign-in replaces the CSRF cookie even when the team and grants are
// identical. Keep cookie values in memory, outside the session response.
const browserSessions = new WeakMap<UserMembership, { cookie: string; teamChange: string | null }>();
const teamChangeKey = () => "denseMem.ssoTeamChange:" + portalBasePath();

function teamChangeMarker() {
  try { return localStorage.getItem(teamChangeKey()); }
  catch { return null; } // The response team and live session are checked even without storage.
}

export class HistoryWorkspaceError extends Error {
  constructor(readonly missingTeam: boolean) {
    super("Could not verify the workspace for this response.");
  }
}

export class UserApi {
  private readonly token: string;
  private readonly authMode: UserAuthMode;
  private readonly pendingCredentialRevocations = new Map<string, string>();
  private readonly onUnauthorized?: () => void;
  private activeSession: UserSession | null = null;
  private sessionLifetime = new AbortController();

  // onUnauthorized runs when a cookie session (SSO or remembered API key) answers 401, which means it expired.
  constructor(token: string, authMode: UserAuthMode = token ? "api_key" : "anonymous", onUnauthorized?: () => void) {
    this.token = token;
    this.authMode = authMode;
    this.onUnauthorized = onUnauthorized;
  }

  // Closing a view or refreshing the same identity must not hide a real 401.
  // Only an accepted replacement can retire the previous session's requests.
  setActiveSession(next: UserSession | null) {
    const previous = this.activeSession;
    if (previous && (!next || previous.team.id !== next.team.id || previous.credential?.id !== next.credential?.id ||
      browserSessions.get(previous.membership)?.cookie !== browserSessions.get(next.membership)?.cookie)) {
      this.sessionLifetime.abort();
      this.sessionLifetime = new AbortController();
    }
    this.activeSession = next;
  }

  async topicRecords(kind: TopicKind | "" = "", cursor = ""): Promise<TopicRecordPage> {
    return (await this.request<Envelope<TopicRecordPage>>(`/ui/api/topics/records?${new URLSearchParams({ kind, cursor, limit: "50" })}`)).data;
  }
  async topicRecord(id: string, version = 0): Promise<TopicRecord> {
    return (await this.request<Envelope<TopicRecord>>(`/ui/api/topics/records/${encodeURIComponent(id)}?version=${version}`)).data;
  }
  async topicSources(kind: SourceKind = "evidence", cursor = "", query = ""): Promise<TopicSourcePage> {
    return (await this.request<Envelope<TopicSourcePage>>(`/ui/api/topics/sources?${new URLSearchParams({ kind, cursor, q: query, limit: "50" })}`)).data;
  }
  async topicStatus(): Promise<TopicCoverage> { return (await this.request<Envelope<TopicCoverage>>("/ui/api/topics/status")).data; }
  // A tab can switch away and back before /session returns. Check every
  // response against the workspace that initiated the read.
  private async history<T>(path: string, teamID: string, signal: AbortSignal): Promise<T> {
    const result = await this.request<Envelope<T>>(path, {
      signal: this.historySignal(signal),
      validateHeaders(headers) {
        const actual = headers.get("X-Dense-Mem-Team-ID");
        if (!actual || actual !== teamID) throw new HistoryWorkspaceError(!actual);
      },
    });
    return result.data;
  }

  // A closed view drops results immediately. Let cookie requests deliver a
  // possible 401 until the portal actually replaces the session.
  private historySignal(view: AbortSignal) {
    return this.token ? view : this.sessionLifetime.signal;
  }

  topicDrafts(teamID: string, cursor: string, signal: AbortSignal): Promise<TopicDraftPage> {
    return this.history(`/ui/api/topics/drafts?${new URLSearchParams({ cursor, limit: "50" })}`, teamID, signal);
  }
  async saveTopicEdits(input: SaveTopicEdits): Promise<TopicPublication> {
    return (await this.request<Envelope<TopicPublication>>("/ui/api/topics/edits", { method: "POST", body: input })).data;
  }
  topicPublications(teamID: string, after: number, signal: AbortSignal): Promise<TopicPublicationPage> {
    return this.history(`/ui/api/topics/publications?after=${after}&limit=50`, teamID, signal);
  }
  topicPublication(teamID: string, id: string, signal: AbortSignal): Promise<TopicPublication> {
    return this.history(`/ui/api/topics/publications/${encodeURIComponent(id)}`, teamID, signal);
  }

  async session(signal?: AbortSignal): Promise<UserSession> {
    const portal = readCookie(portalSessionCSRF().cookieName);
    const sso = readCookie(ssoSessionCSRF().cookieName);
    const teamChange = teamChangeMarker();
    const { data } = await this.request<Envelope<UserSession>>("/ui/api/session", { cache: "no-store", signal });
    if (!this.token) browserSessions.set(data.membership, { cookie: data.credential ? portal : sso, teamChange });
    return data;
  }

  matchesBrowserSession(expected: UserSession): boolean {
    if (this.token) return true;
    const original = browserSessions.get(expected.membership);
    if (expected.credential) return original?.cookie === readCookie(portalSessionCSRF().cookieName);
    return original?.cookie === readCookie(ssoSessionCSRF().cookieName) &&
      original.teamChange === teamChangeMarker();
  }

  async matchesSession(expected: UserSession, signal: AbortSignal): Promise<boolean> {
    // A role or grant can change without rotating the credential or cookie.
    const current = await this.session(this.historySignal(signal));
    const { grants, role } = current.membership;
    return this.matchesBrowserSession(expected) &&
      current.team.id === expected.team.id && current.credential?.id === expected.credential?.id &&
      role === expected.membership.role && grants.length === expected.membership.grants.length &&
      grants.every((grant) => expected.membership.grants.includes(grant));
  }

  async onboarding(signal: AbortSignal): Promise<UserOnboarding> {
    return (await this.request<Envelope<UserOnboarding>>("/ui/api/onboarding", { cache: "no-store", signal })).data;
  }

  async ssoProviders(): Promise<SSOProvider[]> {
    const payload = await this.request<Envelope<SSOProvider[]>>("/ui/api/sso/providers");
    return payload.data;
  }

  ssoStartUrl(providerId: string): string {
    return portalPath(`/ui/api/sso/start/${encodeURIComponent(providerId)}`);
  }

  async switchSSOTeam(teamId: string): Promise<UserSession> {
    const cookie = readCookie(ssoSessionCSRF().cookieName);
    const { data } = await this.request<Envelope<UserSession>>("/ui/api/sso/team", { method: "POST", body: { team_id: teamId } });
    // Only a successful switch invalidates other tabs' cached pages.
    try { localStorage.setItem(teamChangeKey(), newIdempotencyKey("switch")); }
    catch { /* Storage can be unavailable even when the switch succeeded. */ }
    browserSessions.set(data.membership, { cookie, teamChange: teamChangeMarker() });
    return data;
  }

  async logoutSSO(): Promise<{ status: string }> {
    const payload = await this.request<Envelope<{ status: string }>>("/ui/api/sso/logout", { method: "POST" });
    return payload.data;
  }

  async createPortalSession(remember: boolean): Promise<{ status: string }> {
    const payload = await this.request<Envelope<{ status: string }>>("/ui/api/session", {
      method: "POST",
      body: { remember },
    });
    return payload.data;
  }

  async logoutPortalSession(): Promise<{ status: string }> {
    const payload = await this.request<Envelope<{ status: string }>>("/ui/api/session/logout", { method: "POST" });
    return payload.data;
  }

  async createSSOCredential(input: CreateCredentialInput & { expected_team_id?: string; read_owner_notes?: boolean }): Promise<CreatedCredential> {
    const payload = await this.request<Envelope<CreatedCredential>>("/ui/api/sso/credentials", { method: "POST", body: input });
    return payload.data;
  }

  async changeOwnerReading(key: UserCredential, enabled: boolean): Promise<UserCredential> {
    const payload = await this.request<Envelope<UserCredential>>(`/ui/api/sso/credentials/${key.id}/private-memory`, {
      method: "PATCH",
      body: { expected_team_id: key.team_id, read_revision: key.read_revision, read_owner_notes: enabled },
    });
    return payload.data;
  }

  async rotateSSOCredential(credentialId: string): Promise<RotateResponse> {
    const payload = await this.request<Envelope<RotateResponse>>(`/ui/api/sso/credentials/${credentialId}/rotate`, { method: "POST", body: {} });
    return payload.data;
  }

  async revokeSSOCredential(credentialId: string, idempotencyKey?: string): Promise<unknown> {
    const key = idempotencyKey ?? this.pendingCredentialRevocations.get(credentialId) ?? newIdempotencyKey("sso-credential-delete");
    this.pendingCredentialRevocations.set(credentialId, key);
    const payload = await this.request<Envelope<unknown>>(`/ui/api/sso/credentials/${credentialId}`, {
      method: "DELETE",
      body: { acknowledge_irreversible: true },
      headers: { "Idempotency-Key": key },
    });
    this.pendingCredentialRevocations.delete(credentialId);
    return payload.data;
  }

  async personalCleanup(offset: number, signal: AbortSignal): Promise<CleanupItem[]> {
    return (await this.request<Envelope<CleanupItem[]>>(`/ui/api/private-memory/erasures?limit=20&offset=${offset}`, { signal, cache: "no-store" })).data;
  }

  async cleanupStatus(id: string): Promise<string> {
    return (await this.request<Envelope<{ status: string }>>(`/ui/api/private-memory/erasures/${encodeURIComponent(id)}`, { cache: "no-store" })).data.status;
  }

  async retryCleanup(id: string): Promise<void> {
    const key = this.pendingCredentialRevocations.get(id) ?? newIdempotencyKey("personal-retry");
    this.pendingCredentialRevocations.set(id, key);
    await this.request(`/ui/api/private-memory/erasures/${encodeURIComponent(id)}/retry`, {
      method: "POST", body: { acknowledge_irreversible: true }, headers: { "Idempotency-Key": key },
    });
    this.pendingCredentialRevocations.delete(id);
  }

  async oauthGrants(): Promise<OAuthGrant[]> {
    return (await this.request<Envelope<{ grants: OAuthGrant[] }>>("/ui/api/oauth/grants")).data.grants;
  }

  async revokeOAuthGrant(grantId: string): Promise<OAuthGrantRevocation> {
    return (await this.request<Envelope<OAuthGrantRevocation>>(`/ui/api/oauth/grants/${encodeURIComponent(grantId)}`, { method: "DELETE" })).data;
  }

  async rotateCredential(): Promise<RotateResponse> {
    const payload = await this.request<Envelope<RotateResponse>>("/ui/api/credential/rotate", { method: "POST", body: {} });
    return payload.data;
  }

  async updateTeam(input: UpdateTeamInput): Promise<UserTeam> {
    const payload = await this.request<Envelope<UserTeam>>("/ui/api/team", { method: "PATCH", body: input });
    return payload.data;
  }

  listTeamCredentials(signal?: AbortSignal): Promise<Page<UserCredential>> {
    return collectAllPages((limit, offset) => this.request<Page<UserCredential>>(`/ui/api/team/credentials?limit=${limit}&offset=${offset}`, { signal }), signal);
  }

  async createTeamCredential(input: CreateCredentialInput): Promise<CreatedCredential> {
    const payload = await this.request<Envelope<CreatedCredential>>("/ui/api/team/credentials", { method: "POST", body: input });
    return payload.data;
  }

  async updateTeamCredential(credentialId: string, input: UpdateCredentialInput): Promise<UserCredential> {
    const payload = await this.request<Envelope<UserCredential>>(`/ui/api/team/credentials/${credentialId}`, { method: "PATCH", body: input });
    return payload.data;
  }

  async rotateTeamCredential(credentialId: string, input: CreateCredentialInput): Promise<CreatedCredential> {
    const payload = await this.request<Envelope<CreatedCredential>>(`/ui/api/team/credentials/${credentialId}/rotate`, { method: "POST", body: input });
    return payload.data;
  }

  async deleteTeamCredential(credentialId: string): Promise<{ status: string }> {
    const payload = await this.request<Envelope<{ status: string }>>(`/ui/api/team/credentials/${credentialId}`, { method: "DELETE" });
    return payload.data;
  }

  async recall(query: string, limit = 10, options: RecallOptions = {}): Promise<RecallPayload> {
    // Older saved JS options must not become a different, undated search.
    if ("validAt" in options || "valid_at" in options) {
      throw new ApiError(422, "Remove valid_at. Use known_at only for recorded time.", undefined,
        "valid_at_retired", "correct_and_resubmit");
    }
    const params = new URLSearchParams({ query, limit: String(limit) });
    for (const id of options.topicIDs ?? []) params.append("topic_ids", id);
    if (options.topicLimit !== undefined) params.set("topic_limit", String(options.topicLimit));
    for (const id of options.knownEvidenceIDs ?? []) params.append("known_evidence_ids", id);
    if (options.knownAt) params.set("known_at", options.knownAt);
    const payload = await this.request<Envelope<unknown>>(`/ui/api/recall?${params.toString()}`);
    if (!isRecallPayload(payload.data)) throw new ApiError(500, "Unexpected recall response format");
    return payload.data;
  }

  private async request<T>(path: string, options: RequestOptions = {}): Promise<T> {
    const { signal } = this.sessionLifetime;
    try {
      return await requestJson<T>(portalPath(path), {
        ...options,
        token: this.token || undefined,
        credentials: this.token ? "same-origin" : "include",
        csrf: this.token ? undefined : this.authMode === "api_key_session" ? portalSessionCSRF() : ssoSessionCSRF(),
      });
    } catch (error) {
      if (!signal.aborted && error instanceof ApiError && error.status === 401 && !this.token && (this.authMode === "sso" || this.authMode === "api_key_session")) {
        this.onUnauthorized?.();
      }
      throw error;
    }
  }
}

export function newIdempotencyKey(prefix: string): string {
  const randomUUID = globalThis.crypto?.randomUUID?.();
  return `${prefix}-${randomUUID ?? `${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`}`;
}

function isRecallPayload(value: unknown): value is RecallPayload {
  if (!value || typeof value !== "object") return false;
  const payload = value as Partial<RecallPayload>;
  return typeof payload.recall_id === "string" && Array.isArray(payload.results)
    && Array.isArray(payload.related_topics) && typeof payload.topics_truncated === "boolean"
    && Array.isArray(payload.conflicts) && Array.isArray(payload.degradations);
}

export function portalBasePath(): string {
  const value = document.querySelector<HTMLMetaElement>('meta[name="dense-mem-portal-base"]')?.content ?? "";
  if (value === "/") return "";
  if (value.length > 1024 || (value !== "" && !/^(?:\/[A-Za-z0-9_~.-]+)+$/.test(value)) || value.split("/").some((segment) => segment === "." || segment === "..")) {
    throw new Error("Invalid portal base path");
  }
  return value;
}

export function portalPath(path: string): string {
  if (!path.startsWith("/") || path.startsWith("//") || /[\\\r\n]/.test(path)) throw new Error("Invalid portal path");
  const parsed = new URL(path, "https://portal.invalid");
  if (parsed.origin !== "https://portal.invalid" || parsed.pathname !== path.split(/[?#]/, 1)[0]) throw new Error("Invalid portal path");
  const base = portalBasePath();
  return base === "" || parsed.pathname === `${base}/ui` || parsed.pathname.startsWith(`${base}/ui/`) ? path : `${base}${path}`;
}
