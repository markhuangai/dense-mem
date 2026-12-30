import type { ControlOAuthGrantPage, ControlOAuthGrantQuery, DecisionConfig, GeneralConfig, GeneralConfigInput, OAuthGrantRevocation, OAuthStatus, PromptCacheConfig, RecallConfig, SSOConfigInput } from "./configuration-api-types";
import type { ControlOnboarding, ProviderTestResult } from "./onboarding-types";
import type { MemoryAccess } from "./credentialPermissions";
import type { TransferConfirmation, TransferHistoryEntry, TransferHostCheck, TransferIdentity, TransferJob, TransferPairing, TransferPairingRequest, TransferPrivacyOperation, TransferReview } from "./team-transfer-api-types";
export type { TransferChoice, TransferConfirmation, TransferFinding, TransferHistoryEntry, TransferHostCheck, TransferIdentity, TransferJob, TransferPairing, TransferPairingRequest, TransferPrivacyOperation, TransferReview, TransferSearch } from "./team-transfer-api-types";
export type { MemoryAccess, MemoryPermission } from "./credentialPermissions";
export type { ControlOAuthGrant, ControlOAuthGrantPage, ControlOAuthGrantQuery, DecisionConfig, DecisionTasks, GeneralConfig, GeneralConfigInput, GeneralConfigItem, OAuthAuthorityMode, OAuthGrantRevocation, OAuthStatus, PromptCacheConfig, RecallConfig, SSOConfigInput } from "./configuration-api-types";
import type { TopicMaintenanceConfig, TopicMaintenanceRun, TopicMaintenanceStatus, TopicMaintenanceRunPage } from "./topic-maintenance-api-types";
export type { TopicMaintenanceConfig, TopicMaintenanceRun, TopicMaintenanceStatus, TopicMaintenanceRunPage } from "./topic-maintenance-api-types";
import type { ControlTelemetryQuery, TelemetrySnapshot } from "./telemetry/types";
import type { OAuthProtectedResourceConfig } from "./oauth-protected-resource-types";
import type { SearchConvergence } from "./search-convergence-types";
import type { EvidenceConflictDetail, EvidenceConflictListPage, EvidenceConflictListQuery, EvidenceConflict } from "./evidence-conflict-api-types";
import { getEvidenceConflict as getEvidenceConflictRequest, listEvidenceConflicts as listEvidenceConflictsRequest, resolveEvidenceConflict as resolveEvidenceConflictRequest } from "./evidence-conflict-api";
import { promptCacheConfig, getRecallConfig as getRecallConfigRequest, updateRecallConfig as updateRecallConfigRequest } from "./recall-config-api";
import { ApiError, collectAllPages, requestJson } from "./http";
import {
  buildRememberAttemptDiagnosticPath, buildRememberAttemptDiagnosticsPath,
  buildRememberInvocationDiagnosticPath, buildRememberInvocationDiagnosticsPath,
  buildOperationLogsPath,
  type RememberAttemptDiagnosticDetail, type RememberAttemptDiagnosticQuery, type RememberAttemptDiagnosticSummary,
  type RememberInvocationDiagnosticDetail, type RememberInvocationDiagnosticQuery, type RememberInvocationDiagnosticSummary,
  type OperationLog, type OperationLogQuery,
} from "./control-observability-api";
export { ApiError } from "./http";
export { listControlIdentityProviders, type ControlIdentityProvider } from "./control-auth-api";
export type {
  OperationLog, OperationLogQuery,
  RememberError,
  RememberAttemptDiagnosticDetail, RememberAttemptDiagnosticEvent, RememberAttemptDiagnosticQuery,
  RememberAttemptDiagnosticSummary, RememberAttemptOutcome, RememberAttemptPublicResult, RememberDiagnosticExchange,
  RememberInvocationDiagnosticDetail, RememberInvocationDiagnosticQuery, RememberInvocationDiagnosticSummary,
} from "./control-observability-api";
export type { OAuthProtectedResourceConfig, OAuthScopeMapping } from "./oauth-protected-resource-types";
export type { SearchConvergence } from "./search-convergence-types";
export type Team = {
  id: string;
  name: string;
  description: string;
  metadata: Record<string, unknown> | null;
  config: Record<string, unknown> | null;
  created_at: string;
  updated_at: string;
};

export type Credential = {
  id: string;
  team_id: string;
  name: string;
  key_suffix: string | null;
  memory_access: MemoryAccess;
  scopes: string[] | null;
  role: CredentialRole;
  rate_limit: number;
  last_used_at: string | null;
  expires_at: string | null;
  created_at: string;
};

export type CredentialRole = "manager" | "member";
export type MembershipRole = "manager" | "member";

export type Pagination = {
  limit: number;
  offset: number;
  total: number;
};

export type Page<T> = {
  data: T[];
  pagination: Pagination;
};

export type CreateTeamInput = {
  name: string;
  description: string;
  config?: Record<string, unknown>;
};

export type UpdateTeamInput = CreateTeamInput;

export type CreateCredentialInput = {
  name: string;
  scopes?: string[];
  role?: CredentialRole;
  rate_limit: number;
  expires_at?: string;
};

export type UpdateCredentialInput =
  | { name: string; role?: never; scopes?: never }
  | { name?: never; role: CredentialRole; scopes?: never }
  | { name?: never; role?: never; scopes: string[] };

export type CreatedCredential = {
  api_key: string;
  credential: Credential;
};

export type SecuritySettings = {
  enabled: boolean;
  failure_threshold: number;
  failure_window_seconds: number;
  ban_duration_seconds: number;
  updated_at: string;
};

export type SecurityBan = {
  ip: string;
  reason: string;
  source: "auto" | "manual";
  failure_count: number;
  banned_at: string;
  expires_at: string | null;
  last_failed_at: string | null;
  metadata: (Record<string, unknown> & { last_request?: SecurityRequestSnapshot }) | null;
  revoked_at: string | null;
};

export type SecurityRequestCapture = {
  state: "captured" | "unavailable";
  reason?: string;
  bytes: number;
  limit: number;
};

export type SecurityRequestSnapshot = {
  id: string;
  captured_at: string;
  method: string;
  url: string;
  route: string;
  reason: string;
  message: string;
  auth_scheme: string;
  credential_prefix?: string;
  credential_fingerprint?: string;
  headers?: Record<string, string[]>;
  body: string;
  header_capture: SecurityRequestCapture;
  body_capture: SecurityRequestCapture;
  url_capture: SecurityRequestCapture;
};

export type CreateSecurityBanInput = {
  ip: string;
  reason: string;
  expires_at?: string;
};

export type MetricsTotal = {
  requests: number;
  errors: number;
  mcp_tool_calls?: number;
  mcp_tool_failures?: number;
  avg_latency_ms: number;
  max_latency_ms: number;
};

export type MetricsWindow = {
  from: string;
  to: string;
  bucket_seconds: number;
  retention_days: number;
};

export type MetricsDependency = {
  name: string;
  status: "ok" | "error" | "degraded";
  latency_ms: number | null;
  message?: string; reason_code?: string;
};

export type MetricsTeam = MetricsTotal & {
  team_id: string;
  team_name: string;
};

export type MetricsKey = MetricsTotal & {
  team_id: string;
  team_name: string;
  key_id: string;
  key_name: string;
  key_suffix: string;
};

export type MetricsRoute = MetricsTotal & {
  route: string;
  method: string;
  status_class: string;
};

export type ControlMetrics = {
  window: MetricsWindow; dependencies_checked_at?: string;
  system: MetricsTotal;
  dependencies: MetricsDependency[];
  teams: MetricsTeam[];
  keys: MetricsKey[];
  routes: MetricsRoute[];
};

export type MetricsQuery = {
  window_minutes?: number;
  team_id?: string;
};

export type SSOEntitlementLookup = {
 mode: "" | "zitadel_project_roles";
 project_id: string;
 organization_id: string;
 credential_alias: string;
};

export type SSOProvider = {
 renewal_source?: "directory" | "zitadel_project_roles" | "groups_endpoint" | "interactive";
  id: string;
  name: string;
  kind: "azure_ad" | "pingone" | "generic_oidc";
  issuer_url: string;
  tenant_id: string;
  identity_claim: string;
  client_id: string;
  client_secret_env: string;
  scopes: string[];
  group_claims: string[];
  groups_endpoint: string;
  groups_scopes: string[];
  entitlement_lookup?: SSOEntitlementLookup | null;
  protected_resource: OAuthProtectedResourceConfig;
  enabled: boolean;
  created_at: string;
  updated_at: string;
};

export type SSOGroupMapping = {
  id: string;
  provider_id: string;
  team_id: string;
  team_name: string;
  group_id: string;
  group_name: string;
  scopes: string[];
  role: MembershipRole;
  enabled: boolean;
  origin: string;
  retired_at: string | null;
  created_at: string;
  updated_at: string;
};

export type SSOProviderInput = {
  name: string;
  kind: SSOProvider["kind"];
  issuer_url: string;
  tenant_id: string;
  identity_claim: string;
  client_id: string;
  client_secret_env: string;
  scopes: string[];
  group_claims: string[];
  groups_endpoint: string;
  groups_scopes: string[];
  entitlement_lookup?: SSOEntitlementLookup | null;
  protected_resource: OAuthProtectedResourceConfig;
  enabled: boolean;
};

export type SSOGroupMappingInput = {
  team_id: string;
  group_id: string;
  scopes: string[];
  role: MembershipRole;
  enabled: boolean;
};

export type DirectoryRoleEntitlement = {
  role: MembershipRole;
  scopes: string[];
};

export type DirectoryConnector = {
  id: string;
  provider_id: string;
  status: "disabled" | "observe" | "active";
  group_pattern: string;
  role_entitlements: Record<string, DirectoryRoleEntitlement>;
  max_auto_teams: number;
  credential_version: number;
  scim_path: string;
  last_activation_at: string | null;
  created_at: string;
  updated_at: string;
};

export type DirectoryConnectorInput = {
  group_pattern: string;
  role_entitlements: Record<string, DirectoryRoleEntitlement>;
  max_auto_teams: number;
};

export type DirectoryCredential = {
  connector_id: string;
  credential_version: number;
  bearer_token: string;
  oauth_client_id: string;
  oauth_client_secret: string;
};

export type DirectoryConnectorCreateResult = {
  connector: DirectoryConnector;
  credential: DirectoryCredential;
};

export type DirectoryPreview = {
  version: string;
  candidates: Array<{
    group_id: string;
    external_id: string;
    display_name: string;
    team_id: string;
    team_name: string;
    entitlement: DirectoryRoleEntitlement;
    binding_origin: string;
  }>;
  issues: Array<{
    kind: string;
    detail: string;
    active: boolean;
  }>;
};

export type ControlAdminGroup = {
  id: string;
  provider_id: string;
  group_id: string;
  group_name: string;
  enabled: boolean;
  retired_at: string | null;
  created_at: string;
  updated_at: string;
};

export type ControlAdminGroupInput = {
  group_id: string;
  group_name: string;
  enabled: boolean;
};

export type ControlSession = {
  authenticated: boolean;
  auth_method: "token" | "sso";
};

export type SSOConfigItem = {
  key: string;
  value: string;
  effective_value: string;
  validation_error?: string;
  updated_at: string;
};

export type SSOConfig = {
  update_time: string;
  user_portal_callback_url?: string;
  items: SSOConfigItem[];
};

export type GeneralRuntimeConfig = {
  timezone: string;
};

export type OperationLogRuntimeConfig = {
  retention_days: number;
  max_mib: number;
};

export type OperationLogConfigItem = SSOConfigItem;

export type OperationLogConfig = {
  update_time: string;
  items: OperationLogConfigItem[];
  effective: OperationLogRuntimeConfig;
};

export type OperationLogConfigInput = {
  items: Array<{
    key: string;
    value: string;
  }>;
};

export type RecallFeedbackRuntimeConfig = {
  enabled: boolean;
  retention_days: number;
};

export type RecallFeedbackConfigItem = SSOConfigItem;

export type RecallFeedbackConfig = {
  update_time: string;
  items: RecallFeedbackConfigItem[];
  effective: RecallFeedbackRuntimeConfig;
};

export type RecallFeedbackConfigInput = {
  items: Array<{
    key: string;
    value: string;
  }>;
};

export type TelemetryPricingRuntimeConfig = {
  verifier_model: string;
  embedding_model: string;
  verifier_input_usd_per_million_tokens: number | null;
  verifier_output_usd_per_million_tokens: number | null;
  embedding_input_usd_per_million_tokens: number | null;
  model_prices: Array<{ component: "verifier" | "embedding"; model: string; input_usd_per_million_tokens: number; output_usd_per_million_tokens?: number }>;
};
export type TelemetryPricingConfigItem = SSOConfigItem;

export type TelemetryPricingConfig = {
  update_time: string;
  items: TelemetryPricingConfigItem[];
  effective: TelemetryPricingRuntimeConfig;
};

export type TelemetryPricingConfigInput = {
  items: Array<{
    key: string;
    value: string;
  }>;
};

export type RecallFeedbackResultRef = {
  type: string;
  id: string;
  rank: number;
  tier?: string;
  score?: number;
  final_score?: number;
  semantic_rank?: number;
  keyword_rank?: number;
  status_at_recall?: string;
  recorded_at?: string;
  created_at?: string;
  updated_at?: string;
  valid_from?: string;
  valid_to?: string;
  retracted_at?: string;
};

export type RecallFeedbackJudgedResultRef = {
  type: string;
  id: string;
  rank?: number;
};



export type RecallFeedbackResolvedResult = {
  type: string;
  id: string;
  rank: number;
  resolution_status: "found" | "missing" | string;
  current_status?: string;
  current?: Record<string, unknown>;
  ref: RecallFeedbackResultRef;
};

export type RecallFeedbackEvent = {
  recall_id: string;
  created_at: string;
  updated_at: string;
  feedback_at?: string | null;
  team_id?: string | null;
  profile_id?: string | null;
  key_id?: string | null;
  auth_method: string;
  tool_name: string;
  query: string;
  tool_args: Record<string, unknown> | null;
  result_refs: RecallFeedbackResultRef[] | null;
  result_count: number;
  snapshot_state: "captured" | "feedback_only" | string;
  used?: boolean | null;
  answer_supported?: boolean | null;
  quality?: "high" | "medium" | "low" | string;
  missing_context?: boolean | null;
  irrelevant?: boolean | null;
  feedback_comment?: string;
  irrelevant_result_refs?: RecallFeedbackJudgedResultRef[] | null;

  resolved_results?: RecallFeedbackResolvedResult[] | null;
};

export type RecallFeedbackEventQuery = {
  limit?: number;
  offset?: number;
  team_id?: string;
  profile_id?: string;
  quality?: RecallFeedbackEvent["quality"] | "";
  include_pending?: boolean;
  missing_context?: boolean | "";
  irrelevant?: boolean | "";
  from?: string;
  to?: string;
};

type RequestOptions = {
  method?: string;
  body?: unknown;
  signal?: AbortSignal;
};

export class ControlApi {
  private readonly token: string;
  private readonly baseUrl: string;

  constructor(token = "", baseUrl = "/control/api", private readonly onExpired?: () => void) {
    this.token = token;
    this.baseUrl = baseUrl;
  }

  session(): Promise<ControlSession> {
    return this.requestEnvelope<ControlSession>("/session");
  }

  onboarding(teamID: string | undefined, signal: AbortSignal): Promise<ControlOnboarding> {
    const query = teamID ? "?" + new URLSearchParams({ team_id: teamID }) : "";
    return this.requestEnvelope<ControlOnboarding>("/onboarding" + query, { signal });
  }

  testOnboardingProvider(signal: AbortSignal): Promise<ProviderTestResult> {
    return this.requestEnvelope<ProviderTestResult>("/onboarding/provider-test", { method: "POST", body: {}, signal });
  }

  connectTeamTransfer(sourceBase: string, signal?: AbortSignal): Promise<TransferPairing> {
    return this.transferRequest("connect", { source_base: sourceBase }, signal);
  }

  allowTeamTransferPreview(request: TransferPairingRequest, teamIDs: string[], signal?: AbortSignal): Promise<TransferPairing> {
    return this.transferRequest("allow-preview", { request, team_ids: teamIDs }, signal);
  }

  checkTeamTransferHost(pairingID: string, signal?: AbortSignal): Promise<TransferHostCheck> {
    return this.transferRequest("check-host", { pairing_id: pairingID }, signal);
  }

  pinTeamTransferSource(pairingID: string, source: TransferIdentity, signal?: AbortSignal): Promise<TransferHostCheck> {
    return this.transferRequest("pin-source", { pairing_id: pairingID, source }, signal);
  }

  previewTeamTransfer(pairingID: string, choice: string, destinationName: string, signal?: AbortSignal): Promise<TransferReview> {
    return this.transferRequest("preview", { pairing_id: pairingID, choice, destination_name: destinationName }, signal);
  }

  confirmTeamTransfer(input: TransferConfirmation, signal?: AbortSignal): Promise<TransferJob> {
    return this.transferRequest("confirm", input, signal);
  }

  getTeamTransferReview(reviewID: string, signal?: AbortSignal): Promise<TransferReview> {
    return this.transferRequest("review", { review_id: reviewID }, signal);
  }

  refreshTeamTransferReview(jobID: string, signal?: AbortSignal): Promise<TransferReview> {
    return this.transferRequest("refresh-review", { job_id: jobID }, signal);
  }

  revokeTeamTransferPairing(pairingID: string, signal?: AbortSignal): Promise<{ revoked: boolean }> {
    return this.transferRequest("revoke-pairing", { pairing_id: pairingID }, signal);
  }

  listTeamTransfers(limit: number, offset: number, signal?: AbortSignal): Promise<TransferJob[]> {
    return this.transferRequest("list", { limit, offset }, signal);
  }

  getTeamTransfer(jobID: string, signal?: AbortSignal): Promise<TransferJob> {
    return this.transferRequest("job", { job_id: jobID }, signal);
  }

  getTeamTransferHistory(jobID: string, limit: number, offset: number, signal?: AbortSignal): Promise<TransferHistoryEntry[]> {
    return this.transferRequest("history", { job_id: jobID, limit, offset }, signal);
  }

  listTeamTransferPrivacy(jobID: string, limit: number, offset: number, signal?: AbortSignal): Promise<TransferPrivacyOperation[]> {
    return this.transferRequest("privacy-list", { job_id: jobID, limit, offset }, signal);
  }

  reviewTeamTransferPrivacy(privacyID: string, signal?: AbortSignal): Promise<TransferPrivacyOperation> {
    return this.transferRequest("privacy-review", { privacy_id: privacyID }, signal);
  }

  approveTeamTransferPrivacy(privacyID: string, version: string, signal?: AbortSignal): Promise<TransferPrivacyOperation> {
    return this.transferRequest("privacy-approve", { privacy_id: privacyID, version }, signal);
  }

  setTeamTransferPrivacyHold(privacyID: string, place: boolean, version: string, signal?: AbortSignal): Promise<TransferPrivacyOperation> {
    return this.transferRequest("privacy-hold", { privacy_id: privacyID, place, version }, signal);
  }

  refreshTeamTransferRebuildReview(jobID: string, signal?: AbortSignal): Promise<TransferJob> {
    return this.transferRequest("refresh-rebuild-review", { job_id: jobID }, signal);
  }

  teamTransferAction(action: "pause" | "rebuild" | "release" | "resume" | "renew" | "cancel", jobID: string, version?: string, signal?: AbortSignal): Promise<TransferJob> {
    return this.transferRequest(action, { job_id: jobID, ...(version ? { version } : {}) }, signal);
  }

  private async transferRequest<T>(action: string, body: unknown, signal?: AbortSignal): Promise<T> {
    const result = await requestJson<{ data: T }>(`${this.baseUrl}/team-transfers/${action}`, {
      method: "POST", body, signal, credentials: "include", cache: "no-store",
      csrf: { cookieName: "dense_mem_control_csrf", headerName: "X-Dense-Mem-Control-CSRF" },
    });
    return result.data;
  }

  listTeams(limit?: number, offset = 0, signal?: AbortSignal): Promise<Page<Team>> {
    return this.request<Page<Team>>(`/teams${limit ? `?limit=${limit}&offset=${offset}` : ""}`, { signal });
  }

  listAllTeams(signal?: AbortSignal): Promise<Page<Team>> {
    return collectAllPages((limit, offset) => this.listTeams(limit, offset, signal), signal);
  }

  createTeam(input: CreateTeamInput): Promise<Team> {
    return this.requestEnvelope<Team>("/teams", { method: "POST", body: input });
  }

  updateTeam(teamId: string, input: UpdateTeamInput): Promise<Team> {
    return this.requestEnvelope<Team>(`/teams/${teamId}`, { method: "PATCH", body: input });
  }

  deleteTeam(teamId: string): Promise<{ status: string; degradation?: string; retained_sealed_records?: number }> {
    return this.requestEnvelope<{ status: string; degradation?: string }>(`/teams/${teamId}`, { method: "DELETE" });
  }

  listTeamCredentials(teamId: string, signal?: AbortSignal): Promise<Page<Credential>> {
    return collectAllPages((limit, offset) => this.request<Page<Credential>>(`/teams/${teamId}/credentials?limit=${limit}&offset=${offset}`, { signal }), signal);
  }

  createTeamCredential(teamId: string, input: CreateCredentialInput): Promise<CreatedCredential> {
    return this.requestEnvelope<CreatedCredential>(`/teams/${teamId}/credentials`, { method: "POST", body: input });
  }

  updateTeamCredential(teamId: string, credentialId: string, input: UpdateCredentialInput): Promise<Credential> {
    return this.requestEnvelope<Credential>(`/teams/${teamId}/credentials/${credentialId}`, { method: "PATCH", body: input });
  }

  rotateTeamCredential(teamId: string, credentialId: string, input: CreateCredentialInput): Promise<CreatedCredential> {
    return this.requestEnvelope<CreatedCredential>(`/teams/${teamId}/credentials/${credentialId}/rotate`, { method: "POST", body: input });
  }

  deleteTeamCredential(teamId: string, credentialId: string): Promise<{ status: string }> {
    return this.requestEnvelope<{ status: string }>(`/teams/${teamId}/credentials/${credentialId}`, { method: "DELETE" });
  }

  getSecuritySettings(): Promise<SecuritySettings> {
    return this.requestEnvelope<SecuritySettings>("/security/settings");
  }

  listSecurityBans(includeExpired = false, limit = 20, offset = 0): Promise<Page<SecurityBan>> {
    const params = new URLSearchParams({ limit: String(limit), offset: String(offset) });
    if (includeExpired) params.set("include_expired", "true");
    return this.request<Page<SecurityBan>>(`/security/bans?${params.toString()}`);
  }

  createSecurityBan(input: CreateSecurityBanInput): Promise<SecurityBan> {
    return this.requestEnvelope<SecurityBan>("/security/bans", { method: "POST", body: input });
  }

  deleteSecurityBan(ip: string): Promise<{ status: string }> {
    return this.requestEnvelope<{ status: string }>(`/security/bans/${encodeURIComponent(ip)}`, { method: "DELETE" });
  }

  getMetrics(query: MetricsQuery = {}, signal?: AbortSignal): Promise<ControlMetrics> {
    const params = new URLSearchParams();
    if (query.window_minutes !== undefined) {
      params.set("window_minutes", String(query.window_minutes));
    }
    if (query.team_id) {
      params.set("team_id", query.team_id);
    }
    const suffix = params.toString() ? `?${params.toString()}` : "";
    return this.requestEnvelope<ControlMetrics>(`/metrics${suffix}`, { signal });
  }



  listEvidenceConflicts(teamId: string, query: EvidenceConflictListQuery = {}): Promise<EvidenceConflictListPage> { return listEvidenceConflictsRequest(this.requestEnvelope.bind(this), teamId, query); }

  getEvidenceConflict(teamId: string, conflictId: string, eventLimit?: number, eventCursor?: string): Promise<EvidenceConflictDetail> { return getEvidenceConflictRequest(this.requestEnvelope.bind(this), teamId, conflictId, eventLimit, eventCursor); }

  resolveEvidenceConflict(teamId: string, conflictId: string, input: { expected_version: number; decision: "resolve" | "dismiss"; reason: string; preferred_position_id?: string }): Promise<{ conflict: EvidenceConflict }> { return resolveEvidenceConflictRequest(this.requestEnvelope.bind(this), teamId, conflictId, input); }

  getSearchConvergence(signal?: AbortSignal): Promise<SearchConvergence> {
    return this.requestEnvelope<SearchConvergence>("/search/convergence", { signal });
  }

  getTelemetry(query: ControlTelemetryQuery = {}, signal?: AbortSignal): Promise<TelemetrySnapshot> {
    const params = new URLSearchParams();
    if (query.window) {
      params.set("window", query.window);
    }
    if (query.scope) {
      params.set("scope", query.scope);
    }
    if (query.team_id) {
      params.set("team_id", query.team_id);
    }
    if (query.profile_id) {
      params.set("profile_id", query.profile_id);
    }
    if (query.series?.length) {
      params.set("series", query.series.join(","));
    }
    const suffix = params.toString() ? `?${params.toString()}` : "";
    return this.requestEnvelope<TelemetrySnapshot>(`/telemetry${suffix}`, { signal });
  }

  listSSOProviders(): Promise<SSOProvider[]> {
    return this.requestEnvelope<SSOProvider[]>("/sso/providers");
  }

  createSSOProvider(input: SSOProviderInput): Promise<SSOProvider> {
    return this.requestEnvelope<SSOProvider>("/sso/providers", { method: "POST", body: input });
  }

  updateSSOProvider(providerId: string, input: SSOProviderInput): Promise<SSOProvider> {
    return this.requestEnvelope<SSOProvider>(`/sso/providers/${providerId}`, { method: "PATCH", body: input });
  }

  deleteSSOProvider(providerId: string): Promise<{ status: string }> {
    return this.requestEnvelope<{ status: string }>(`/sso/providers/${providerId}`, { method: "DELETE" });
  }

  listSSOGroupMappings(providerId: string): Promise<SSOGroupMapping[]> {
    return this.requestEnvelope<SSOGroupMapping[]>(`/sso/providers/${providerId}/mappings`);
  }

  createSSOGroupMapping(providerId: string, input: SSOGroupMappingInput): Promise<SSOGroupMapping> {
    return this.requestEnvelope<SSOGroupMapping>(`/sso/providers/${providerId}/mappings`, { method: "POST", body: input });
  }

  deleteSSOGroupMapping(providerId: string, mappingId: string): Promise<{ status: string }> {
    return this.requestEnvelope<{ status: string }>(`/sso/providers/${providerId}/mappings/${mappingId}`, { method: "DELETE" });
  }

  getDirectoryConnector(providerId: string): Promise<DirectoryConnector> {
    return this.requestEnvelope<DirectoryConnector>(`/sso/providers/${providerId}/directory-connector`);
  }

  createDirectoryConnector(providerId: string, input: DirectoryConnectorInput): Promise<DirectoryConnectorCreateResult> {
    return this.requestEnvelope<DirectoryConnectorCreateResult>(`/sso/providers/${providerId}/directory-connector`, { method: "POST", body: input });
  }

  updateDirectoryConnector(connectorId: string, input: DirectoryConnectorInput): Promise<DirectoryConnector> {
    return this.requestEnvelope<DirectoryConnector>(`/sso/directory/connectors/${connectorId}`, { method: "PATCH", body: input });
  }

  rotateDirectoryCredentials(connectorId: string): Promise<DirectoryCredential> {
    return this.requestEnvelope<DirectoryCredential>(`/sso/directory/connectors/${connectorId}/credentials/rotate`, { method: "POST" });
  }

  previewDirectoryConnector(connectorId: string): Promise<DirectoryPreview> {
    return this.requestEnvelope<DirectoryPreview>(`/sso/directory/connectors/${connectorId}/preview`);
  }

  setDirectoryConnectorStatus(connectorId: string, status: DirectoryConnector["status"], previewVersion = ""): Promise<DirectoryConnector> {
    return this.requestEnvelope<DirectoryConnector>(`/sso/directory/connectors/${connectorId}/status`, { method: "POST", body: { status, preview_version: previewVersion } });
  }

  adoptDirectoryGroupTeam(connectorId: string, groupId: string, teamId: string): Promise<{ status: string }> {
    return this.requestEnvelope<{ status: string }>(`/sso/directory/connectors/${connectorId}/groups/${groupId}/adopt`, { method: "POST", body: { team_id: teamId } });
  }

  listControlAdminGroups(providerId: string): Promise<ControlAdminGroup[]> {
    return this.requestEnvelope<ControlAdminGroup[]>(`/sso/providers/${providerId}/control-admin-groups`);
  }

  createControlAdminGroup(providerId: string, input: ControlAdminGroupInput): Promise<ControlAdminGroup> {
    return this.requestEnvelope<ControlAdminGroup>(`/sso/providers/${providerId}/control-admin-groups`, { method: "POST", body: input });
  }

  deleteControlAdminGroup(providerId: string, groupId: string): Promise<{ status: string }> {
    return this.requestEnvelope<{ status: string }>(`/sso/providers/${providerId}/control-admin-groups/${groupId}`, { method: "DELETE" });
  }

  logoutControlSSO(): Promise<void> {
    return requestJson<void>("/control/auth/logout", {
      method: "POST",
      credentials: "include",
      csrf: { cookieName: "dense_mem_control_csrf", headerName: "X-Dense-Mem-Control-CSRF" },
    });
  }

  createControlTokenSession(token: string): Promise<void> {
    return requestJson<void>("/control/auth/session", {
      method: "POST",
      credentials: "include",
      headers: { "X-Control-Portal-Token": token },
    });
  }

  getGeneralConfig(): Promise<GeneralConfig> {
    return this.requestEnvelope<GeneralConfig>("/config/general");
  }

  getTopicMaintenanceConfig(): Promise<TopicMaintenanceConfig> { return this.requestEnvelope<TopicMaintenanceConfig>("/config/topic-maintenance"); }

  updateTopicMaintenanceConfig(input: GeneralConfigInput): Promise<TopicMaintenanceConfig> { return this.requestEnvelope<TopicMaintenanceConfig>("/config/topic-maintenance", { method: "PATCH", body: input }); }

  getTopicMaintenanceStatus(): Promise<TopicMaintenanceStatus> { return this.requestEnvelope<TopicMaintenanceStatus>("/topic-maintenance/status"); }

  listTopicWork(stage: string, offset: number, state: string, run = "") {
    const query = new URLSearchParams({ limit: "25", offset: String(offset) });
    if (stage) query.set("stage", stage);
    if (state) query.set("state", state);
    if (run) query.set("run", run);
    return this.requestEnvelope<import("./topic-maintenance-api-types").TopicWorkPage>(`/topic-maintenance/work?${query}`);
  }

  listTopicMaintenanceRuns(cursor = ""): Promise<TopicMaintenanceRunPage> { return this.requestEnvelope<TopicMaintenanceRunPage>(`/topic-maintenance/runs?limit=50${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ""}`); }

  runTopicMaintenance(operationKey: string, maxBatches: number, retryRunId?: string): Promise<TopicMaintenanceRun> {
    const path = retryRunId ? `/topic-maintenance/runs/${encodeURIComponent(retryRunId)}/retry` : "/topic-maintenance/runs";
    return this.requestEnvelope<TopicMaintenanceRun>(path, { method: "POST", body: { operation_key: operationKey, max_batches: maxBatches } });
  }

  reassessUncategorizedEvidence(teamId: string, operationKey: string, evidenceIds: string[]): Promise<TopicMaintenanceRun> {
    return this.requestEnvelope<TopicMaintenanceRun>(`/teams/${encodeURIComponent(teamId)}/topic-maintenance/reassess`, {
      method: "POST", body: { operation_key: operationKey, evidence_ids: evidenceIds },
    });
  }

  pauseTopicMaintenance(operationKey: string, paused: boolean): Promise<TopicMaintenanceRun> { return this.requestEnvelope<TopicMaintenanceRun>(`/topic-maintenance/${paused ? "pause" : "resume"}`, { method: "POST", body: { operation_key: operationKey } }); }



  updateGeneralConfig(input: GeneralConfigInput): Promise<GeneralConfig> {
    return this.requestEnvelope<GeneralConfig>("/config/general", { method: "PATCH", body: input });
  }

  getSSOConfig(): Promise<SSOConfig> {
    return this.requestEnvelope<SSOConfig>("/config/sso");
  }

  updateSSOConfig(input: SSOConfigInput): Promise<SSOConfig> {
    return this.requestEnvelope<SSOConfig>("/config/sso", { method: "PATCH", body: input });
  }

  oauthStatus(): Promise<OAuthStatus> {
    return this.requestEnvelope<OAuthStatus>("/oauth/status");
  }

  listOAuthGrants(query: ControlOAuthGrantQuery = {}): Promise<ControlOAuthGrantPage> {
    const params = new URLSearchParams();
    if (query.team_id) {
      params.set("team_id", query.team_id);
    }
    if (query.limit !== undefined) {
      params.set("limit", String(query.limit));
    }
    if (query.offset !== undefined) {
      params.set("offset", String(query.offset));
    }
    const suffix = params.toString() ? `?${params.toString()}` : "";
    return this.requestEnvelope<ControlOAuthGrantPage>(`/oauth/grants${suffix}`);
  }

  revokeOAuthGrant(grantId: string): Promise<OAuthGrantRevocation> {
    return this.requestEnvelope<OAuthGrantRevocation>(`/oauth/grants/${encodeURIComponent(grantId)}`, { method: "DELETE" });
  }

  getOperationLogConfig(): Promise<OperationLogConfig> {
    return this.requestEnvelope<OperationLogConfig>("/config/operation-logs");
  }

  updateOperationLogConfig(input: OperationLogConfigInput): Promise<OperationLogConfig> {
    return this.requestEnvelope<OperationLogConfig>("/config/operation-logs", { method: "PATCH", body: input });
  }

  promptCacheConfig(enabled?: boolean): Promise<PromptCacheConfig> {
    return promptCacheConfig(this.requestEnvelope.bind(this), enabled);
  }

  getRecallConfig(): Promise<RecallConfig> {
    return getRecallConfigRequest(this.requestEnvelope.bind(this));
  }

  updateRecallConfig(enabled: boolean): Promise<RecallConfig> {
    return updateRecallConfigRequest(this.requestEnvelope.bind(this), enabled);
  }

  getRecallFeedbackConfig(): Promise<RecallFeedbackConfig> {
    return this.requestEnvelope<RecallFeedbackConfig>("/config/recall-feedback");
  }

  getDecisionConfig(): Promise<DecisionConfig> {
    return this.requestEnvelope<DecisionConfig>("/config/decisions");
  }

  updateDecisionConfig(input: GeneralConfigInput): Promise<DecisionConfig> {
    return this.requestEnvelope<DecisionConfig>("/config/decisions", { method: "PATCH", body: input });
  }

  updateRecallFeedbackConfig(input: RecallFeedbackConfigInput): Promise<RecallFeedbackConfig> {
    return this.requestEnvelope<RecallFeedbackConfig>("/config/recall-feedback", { method: "PATCH", body: input });
  }

  getTelemetryPricingConfig(): Promise<TelemetryPricingConfig> {
    return this.requestEnvelope<TelemetryPricingConfig>("/config/telemetry-pricing");
  }

  updateTelemetryPricingConfig(input: TelemetryPricingConfigInput): Promise<TelemetryPricingConfig> {
    return this.requestEnvelope<TelemetryPricingConfig>("/config/telemetry-pricing", { method: "PATCH", body: input });
  }

  listOperationLogs(query: OperationLogQuery = {}, signal?: AbortSignal): Promise<Page<OperationLog> & { recent_events_may_be_missing?: boolean }> {
    return this.request<Page<OperationLog> & { recent_events_may_be_missing?: boolean }>(buildOperationLogsPath(query), { signal });
  }

  listRememberAttemptDiagnostics(query: RememberAttemptDiagnosticQuery = {}): Promise<Page<RememberAttemptDiagnosticSummary>> {
    return this.request<Page<RememberAttemptDiagnosticSummary>>(buildRememberAttemptDiagnosticsPath(query));
  }

  getRememberAttemptDiagnostic(teamId: string, attemptId: string): Promise<RememberAttemptDiagnosticDetail> {
    return this.requestEnvelope<RememberAttemptDiagnosticDetail>(buildRememberAttemptDiagnosticPath(teamId, attemptId));
  }

  listRememberInvocationDiagnostics(query: RememberInvocationDiagnosticQuery = {}): Promise<Page<RememberInvocationDiagnosticSummary>> {
    return this.request<Page<RememberInvocationDiagnosticSummary>>(buildRememberInvocationDiagnosticsPath(query));
  }

  getRememberInvocationDiagnostic(teamId: string, invocationID: string): Promise<RememberInvocationDiagnosticDetail> {
    return this.requestEnvelope<RememberInvocationDiagnosticDetail>(buildRememberInvocationDiagnosticPath(teamId, invocationID));
  }

  listRecallFeedbackEvents(query: RecallFeedbackEventQuery = {}): Promise<Page<RecallFeedbackEvent>> {
    const params = new URLSearchParams();
    if (query.limit !== undefined) {
      params.set("limit", String(query.limit));
    }
    if (query.offset !== undefined) {
      params.set("offset", String(query.offset));
    }
    if (query.team_id) {
      params.set("team_id", query.team_id);
    }
    if (query.profile_id) {
      params.set("profile_id", query.profile_id);
    }
    if (query.quality) {
      params.set("quality", query.quality);
    }
    if (query.include_pending !== undefined) {
      params.set("include_pending", String(query.include_pending));
    }
    if (query.missing_context !== undefined && query.missing_context !== "") {
      params.set("missing_context", String(query.missing_context));
    }
    if (query.irrelevant !== undefined && query.irrelevant !== "") {
      params.set("irrelevant", String(query.irrelevant));
    }
    if (query.from) {
      params.set("from", query.from);
    }
    if (query.to) {
      params.set("to", query.to);
    }
    const suffix = params.toString() ? `?${params.toString()}` : "";
    return this.request<Page<RecallFeedbackEvent>>(`/recall-feedback-events${suffix}`);
  }

  getRecallFeedbackEvent(recallId: string): Promise<RecallFeedbackEvent> {
    return this.requestEnvelope<RecallFeedbackEvent>(`/recall-feedback-events/${encodeURIComponent(recallId)}`);
  }

  private async requestEnvelope<T>(path: string, options: RequestOptions = {}): Promise<T> {
    const payload = await this.request<{ data: T }>(path, options);
    return payload.data;
  }
  private async request<T>(path: string, options: RequestOptions = {}): Promise<T> {
    return requestJson<T>(`${this.baseUrl}${path}`, {
      method: options.method ?? "GET",
      token: this.token || undefined,
      body: options.body,
      signal: options.signal,
      credentials: this.token ? undefined : "include",
      csrf: this.token ? undefined : { cookieName: "dense_mem_control_csrf", headerName: "X-Dense-Mem-Control-CSRF" },
    }).catch((error) => {
      if (error instanceof ApiError && error.status === 401) this.onExpired?.();
      throw error;
    });
  }
}
