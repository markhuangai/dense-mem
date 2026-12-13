export type TransferIdentity = {
  id: string;
  signing_key: Record<string, unknown>;
  encryption_key: Record<string, unknown>;
  fingerprint: string;
};

export type TransferPairingRequest = {
  protocol: string;
  id: string;
  destination: TransferIdentity;
  source_base: string;
  challenge: string;
  purpose: string;
  expires_at: string;
};

export type TransferChoice = { reference: string; name: string };
export type TransferFinding = { code: string; level: string; message: string; remedy: string };
export type TransferPairing = {
  request: TransferPairingRequest;
  source?: TransferIdentity;
  direction: "source" | "destination";
  choices: TransferChoice[];
  verified: boolean;
  revoked: boolean;
  expires_at: string;
};

export type TransferHostCheck = {
  identity: TransferIdentity;
  protocol: string;
  schema: string;
  choices: TransferChoice[];
  findings: TransferFinding[];
};

export type TransferSearch = {
  provider: string;
  model: string;
  dimensions: number;
  requires_rebuild: boolean;
  shared_documents: number;
  private_documents: number;
  topic_documents: number;
  input_bytes: number;
  input_tokens: number;
  token_estimate_method: string;
  unpriced_reason?: string;
  estimated_cost: number | null;
  cost_currency: string;
  disclosure: string;
};

export type TransferReview = {
  id: string;
  pairing_id: string;
  choice: string;
  source: TransferIdentity;
  destination: TransferIdentity;
  inventory: {
    team_name: string;
    categories: { name: string; rows: number; bytes: number }[];
    rows: number;
    bytes: number;
    source_staging_bytes: number;
    search: TransferSearch;
    retention_days: number;
    maintenance_concurrency?: number | null;
    summary?: { name: string; count: number }[];
    exclusions: string[];
  };
  destination_name: string;
  destination_staging_bytes: number;
  destination_search?: TransferSearch;
  mappings: { name: string; kind: string; issuer: string; tenant: string; client_id: string; identity_claim: string; disabled: boolean }[];
  findings: TransferFinding[];
  status: string;
  version: string;
  expires_at: string;
};

export type TransferConfirmation = {
  review_id: string;
  version: string;
  operation_id: string;
  compatibility_accepted: boolean;
  scope_accepted: boolean;
  warnings: string[];
};

export type TransferJob = {
  id: string;
  pairing_id: string;
  direction: "source" | "destination";
  review: TransferReview;
  phase: string;
  prepared?: boolean;
  verified_parts: number;
  verified_bytes: number;
  attempts: number;
  next_attempt_at?: string;
  expires_at: string;
  last_reason?: string;
  rebuild_review?: {
    version: string;
    search: TransferSearch;
    unpriced_reason: string;
    unknown_batches: number;
    completed_results_to_rebuild: number;
    contract_changed: boolean;
  };
  activated: boolean;
  created_at: string;
  updated_at: string;
};

export type TransferHistoryEntry = {
  source_event_id: string;
  team_id: string;
  occurred_at: string;
  operation: string;
  entity_type: string;
  entity_id?: string;
  actor_id?: string;
  memory_space_id?: string;
  entity_reference_omitted: boolean;
};

export type TransferPrivacyOperation = {
  id: string;
  job_id: string;
  kind: "erasure" | "staging_disposal";
  retire_space: boolean;
  retire_credential: boolean;
  local_operation_id: string | null;
  owner_membership_id: string | null;
  space_id: string | null;
  generation: number;
  local_generation: number;
  peer_generation: number;
  phase: string;
  version: string;
  local_approved: boolean;
  peer_approved: boolean;
  held: boolean;
  local_copy_held: boolean;
  local_held: boolean;
  peer_held: boolean;
  local_purged: boolean;
  peer_purged: boolean;
  canonical_rows: number;
  copies: number;
  last_reason: string;
  next_attempt_at?: string;
};
