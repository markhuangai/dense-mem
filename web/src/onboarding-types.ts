import type { MemoryAccess } from "./credentialPermissions";
import type { OAuthAuthorityMode } from "./configuration-api-types";

export type OnboardingStep = {
  id: string;
  required: boolean;
  state: "missing" | "configured" | "unverified" | "unavailable" | "failed" | "verified";
  reason: string;
  next_action: string;
};

export type ControlOnboarding = { viewer: string; selection: string; steps: OnboardingStep[] };
export type OnboardingConnection = {
  contract: string;
  resource?: string;
  named_resource?: string;
  allow_browser_key_fallback: boolean;
  oauth_mode: OAuthAuthorityMode;
  allow_oauth: boolean;
  requests: Partial<Record<"remember" | "ingest_session" | "recall_memory" | "trace_memory", Record<string, unknown>>>;
};
export type UserOnboarding = {
  viewer: "key" | "sso";
  memory_access: MemoryAccess;
  can_manage_team: boolean;
  can_manage_personal: boolean;
  can_rotate_key: boolean;
  steps: OnboardingStep[];
  connection: OnboardingConnection;
};
export type ProviderTestResult = {
  run_id: string;
  completed_at: string;
  steps: Array<{ id: string; state: "untested" | "failed" | "verified"; reason: string; next_action: string; attempts: number }>;
};
