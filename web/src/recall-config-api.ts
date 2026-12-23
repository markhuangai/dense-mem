import type { PromptCacheConfig, RecallConfig } from "./configuration-api-types";
import { ApiError } from "./http";

type RequestEnvelope = <T>(path: string, options?: { method?: string; body?: unknown }) => Promise<T>;

const recallMultiHopKey = "RECALL_MULTI_HOP_ENABLED";

function verifiedRecallConfig(config: RecallConfig | null | undefined, written?: boolean, key = recallMultiHopKey): RecallConfig {
  const enabled = config?.effective?.multi_hop_enabled;
  const item = Array.isArray(config?.items) && config.items.length === 1 ? config.items[0] : undefined;
  // Missing and invalid both fail off. An acknowledgement of a write must instead
  // show its canonical stored value, even when we explicitly saved false.
  if (!config || typeof enabled !== "boolean" || typeof config.invalid_stored_value !== "boolean" ||
      typeof config.update_time !== "string" || !item || item.key !== key ||
      typeof item.updated_at !== "string" || item.effective_value !== String(enabled) ||
      (item.value !== String(enabled) && !(item.value === "" && !enabled)) ||
      (config.invalid_stored_value && enabled) ||
      (written !== undefined && (config.invalid_stored_value || enabled !== written || item.value !== String(written)))) {
    throw new ApiError(502, "Unverified Recall settings response");
  }
  return config;
}

export async function promptCacheConfig(request: RequestEnvelope, enabled?: boolean): Promise<PromptCacheConfig> {
  const key = "PROMPT_CACHE_ENABLED";
  const config = await request<PromptCacheConfig>("/config/prompt-cache", enabled === undefined ? undefined :
    { method: "PATCH", body: { items: [{ key, value: String(enabled) }] } });
  if (!config || typeof config.decision_supported !== "boolean" || typeof config.generation_supported !== "boolean") {
    throw new ApiError(502, "Unverified prompt caching settings response");
  }
  verifiedRecallConfig({ ...config, effective: { multi_hop_enabled: config.enabled } }, enabled, key);
  return config;
}

export async function getRecallConfig(request: RequestEnvelope): Promise<RecallConfig> {
  return verifiedRecallConfig(await request<RecallConfig>("/config/recall"));
}

export async function updateRecallConfig(request: RequestEnvelope, enabled: boolean): Promise<RecallConfig> {
  const body = { items: [{ key: recallMultiHopKey, value: String(enabled) }] };
  const result = await request<RecallConfig>("/config/recall", { method: "PATCH", body });
  return verifiedRecallConfig(result, enabled);
}
