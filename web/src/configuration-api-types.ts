import type { SSOConfigItem, GeneralRuntimeConfig } from "./api";

export type GeneralConfigItem = SSOConfigItem;

export type GeneralConfig = {
  update_time: string;
  items: GeneralConfigItem[];
  effective: GeneralRuntimeConfig;
};

export type GeneralConfigInput = {
  items: Array<{
    key: string;
    value: string;
  }>;
};

export type SSOConfigInput = {
  items: Array<{
    key: string;
    value: string;
  }>;
};

export type OAuthAuthorityMode = "dormant" | "external" | "builtin" | "unavailable";

export type OAuthStatus = {
  authority_mode: OAuthAuthorityMode;
  reason_code: string;
  public_base_url: string;
  portal_base_mismatch?: boolean;
  active_grant_count: number;
};

export type ControlOAuthGrant = {
  id: string;
  team_id: string;
  team_name: string;
  client_id: string;
  client_name: string;
  auth_source: "team_key" | "sso";
  subject_display_name: string;
  resource: string;
  scopes: string[];
  created_at: string;
  last_used_at: string | null;
  expires_at: string;
};

export type ControlOAuthGrantPage = {
  grants: ControlOAuthGrant[];
  total: number;
};

export type ControlOAuthGrantQuery = {
  team_id?: string;
  limit?: number;
  offset?: number;
};

export type OAuthGrantRevocation = {
  id: string;
  revoked: true;
};

/** Private, service-wide section; an empty stored value is not a stored false. */
export type RecallConfig = {
  update_time: string;
  items: SSOConfigItem[];
  effective: { multi_hop_enabled: boolean };
  invalid_stored_value: boolean;
};

export type PromptCacheConfig = Omit<RecallConfig, "effective"> & {
  enabled: boolean;
  decision_supported: boolean;
  generation_supported: boolean;
};

export type DecisionTasks = {
  deduplication: boolean;
  security_review: boolean;
  conflict_review: boolean;
  recall_reranking: boolean;
  topic_assignment?: boolean;
  community_placement?: boolean;
};

export type DecisionConfig = {
  update_time: string;
  items: Array<SSOConfigItem & { source: "default" | "override" }>;
  effective: {
    revision: string;
    provider: {
      configured: boolean;
      provider: string;
      model: string;
      max_input_tokens: number;
      max_question_input_tokens: number;
      long_context_enabled: boolean;
    };
    preferences: DecisionTasks;
    effective: DecisionTasks;
    overrides: DecisionTasks;
    stale: boolean;
    last_verified_at: string;
    configuration_error?: string;
  };
};
