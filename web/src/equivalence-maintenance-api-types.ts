import type { GeneralConfigItem } from "./configuration-api-types";

export type EquivalenceMaintenancePolicy = {
  enabled: boolean;
  cadence_hours: 12 | 24;
  start_time_local: string;
  timezone: string;
  model: string;
  max_concurrency: number;
  team_max_concurrency?: number;
  team_concurrency_overrides?: Array<{ team_id: string; max_concurrency: number }>;
  context_window_tokens: number;
  settings_version: string;
};
export type EquivalenceMaintenanceConfig = {
  update_time: string;
  items: GeneralConfigItem[];
  effective: EquivalenceMaintenancePolicy;
};
export type EquivalenceMaintenanceRun = {
  stages?: { stage: string; logical?: number | null; skipped?: number | null; held?: number | null; failed?: number | null; calls: number; input: number; output: number; missing: number }[];
  id: string;
  window_id: string;
  kind: string;
  status: string;
  retryable: boolean;
  retry_scope?: Record<string, number>;
  operation_key?: string;
  max_batches: number;
  completed_batches: number;
  failure_code?: string;
  created_at: string;
  updated_at: string;
  input_tokens?: number;
  output_tokens?: number;
};
export type EquivalenceMaintenanceStatus = {
  observed_at: string;
  paused: boolean;
  enabled: boolean;
  discovery_complete: boolean;
  coverage_complete: boolean;
  equivalence: { pending: number; completed: number; failed: number };
  oldest_pending_at?: string;
  last_successful_progress?: string;
  pending_policy: EquivalenceMaintenancePolicy;
  window?: {
    stages?: EquivalenceMaintenanceRun["stages"];
    id: string;
    starts_at: string;
    ends_at: string;
    policy: EquivalenceMaintenancePolicy;
    usage: EquivalenceMaintenanceUsage;
  };
  configuration_error?: string;
  runnable?: boolean;
  active_work: number;
  usage: EquivalenceMaintenanceUsage;
  historical_usage: EquivalenceMaintenanceUsage;
  latest_run?: EquivalenceMaintenanceRun;
};
export type EquivalenceMaintenanceRunPage = { runs: EquivalenceMaintenanceRun[]; next_cursor?: string };

export type EquivalenceMaintenanceUsage = {
  attempts: number;
  unreconciled_attempts: number;
  unavailable_usage_attempts: number;
  partial_usage_attempts: number;
  reported_input_tokens: number;
  reported_output_tokens: number;
  reported_total_tokens: number;
};

export type EquivalenceWorkPage = {
  more: boolean;
  items: {
    stage: string; state: string; stored_state?: string; team_id: string; id: string;
    run_id?: string; batch_id?: string; updated_at: string | null; reason: string; remedy: string;
    dispatch: string; attempts?: number; batch_attempts?: number;
    retry_scope?: Record<string, number>;
    batch_failure?: string;
    limit_failures?: { scope?: string; affected: boolean; exchange: number; estimated: number; reported: number; limit: number }[];
    provider?: string;
    model?: string;
  }[];
};
