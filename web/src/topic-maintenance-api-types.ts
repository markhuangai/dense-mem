import type { GeneralConfigItem } from "./configuration-api-types";

export type TopicMaintenancePolicy = {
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
export type TopicMaintenanceConfig = {
  update_time: string;
  items: GeneralConfigItem[];
  effective: TopicMaintenancePolicy;
};
export type TopicMaintenanceRun = {
  stages?: { stage: string; logical?: number | null; skipped?: number | null; held?: number | null; failed?: number | null; vector_calls?: number; calls: number; input: number; output: number; missing: number }[];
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
export type TopicMaintenanceStatus = {
  work?: Record<"missing_vectors" | "pending_seeds" | "ready_pairs" | "active_pairs" | "failed_vectors" | "failed_pairs" | "waiting_pairs" | "delayed", number>;
  observed_at: string;
  paused: boolean;
  enabled: boolean;
  discovery_complete: boolean;
  coverage_complete: boolean;
  communities?: { placed: number; standalone: number; pending: number; failed: number };
  equivalence?: { pending: number; completed: number; failed: number };
  counts: Record<"eligible" | "organized" | "pending" | "ambiguous" | "failed", number> & { uncategorized?: number };
  oldest_pending_at?: string;
  last_successful_progress?: string;
  pending_policy: TopicMaintenancePolicy;
  window?: {
    stages?: TopicMaintenanceRun["stages"];
    id: string;
    starts_at: string;
    ends_at: string;
    policy: TopicMaintenancePolicy;
    usage: TopicMaintenanceUsage;
  };
  configuration_error?: string;
  runnable?: boolean;
  active_work: number;
  usage: TopicMaintenanceUsage;
  historical_usage: TopicMaintenanceUsage;
  latest_run?: TopicMaintenanceRun;
};
export type TopicMaintenanceRunPage = { runs: TopicMaintenanceRun[]; next_cursor?: string };

export type TopicMaintenanceUsage = {
  attempts: number;
  unreconciled_attempts: number;
  unavailable_usage_attempts: number;
  partial_usage_attempts: number;
  reported_input_tokens: number;
  reported_output_tokens: number;
  reported_total_tokens: number;
};

export type TopicWorkPage = {
  more: boolean;
  items: {
    blocker?: string; stage: string; state: string; stored_state?: string; team_id: string; id: string; peer?: string;
    run_id?: string; batch_id?: string; updated_at: string; reason: string; remedy: string;
    dispatch: string; attempts?: number; next_at?: string; batch_attempts?: number;
    retry_scope?: Record<string, number>;
    batch_failure?: string; conflict_parent?: string;
    limit_failures?: { scope?: string; affected: boolean; exchange: number; estimated: number; reported: number; limit: number }[];
    dependency?: string; dependency_run?: string;
    provider?: string;
    model?: string;
    embedding?: { id: string; model: string; dimensions: number };
  }[];
};
