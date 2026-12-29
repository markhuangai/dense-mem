import { Button } from "../ui/primitives/button";
import { Label } from "../ui/primitives/label";
import { NativeSelect, NativeSelectOption } from "../ui/primitives/native-select";
import { Switch } from "../ui/primitives/switch";
import { Dialog, DialogContent, DialogHeader, DialogTitle, DialogDescription, DialogFooter } from "../ui/primitives/dialog";
import { ResponsiveInspector } from "../ui/inspector";
import { ModelPrices, priceError, priceSummary } from "./ModelPrices";
import { Input } from "../ui/primitives/input";
import { Fragment, ReactNode, useCallback, useEffect, useRef, useState } from "react";
import { Check, ChevronRight, Search, Clock, History, ListFilter, MessageSquare, Network, RefreshCw, Settings, X } from "lucide-react";
import { ControlApi, DecisionConfig, GeneralConfigItem, OAuthAuthorityMode, OAuthStatus, OperationLogConfigItem, RecallFeedbackConfigItem, SSOConfigItem, TelemetryPricingConfig, TelemetryPricingConfigItem } from "../api";
import { LoadingState, SectionHeading } from "../ui/components";
import { formatCount, formatDate, readError } from "./utils";
import { TopicMaintenancePanel } from "./TopicMaintenancePanel";
import { HeadingStatusPanel } from "./HeadingStatusPanel";
import { PromptCachePanel, promptCacheCopy, RecallConfigPanel, recallSettingsCopy } from "./RecallConfigPanel";
import { TopicTeamConcurrencyField } from "./TopicTeamConcurrencyField";
import type { TopicMaintenanceStatus } from "../api";

import { useUnsavedChanges, useViewTransition } from "../ui/navigation";

export type ConfigTab = "general" | "sso" | "operation-logs" | "audit-logs" | "recall" | "prompt-cache" | "recall-feedback" | "telemetry-pricing" | "decisions";

const CONFIG_LABELS: Record<string, string> = {
  APP_TIMEZONE: "Timezone",
  TOPIC_MAINTENANCE_ENABLED: "Enable topic maintenance",
  TOPIC_MAINTENANCE_CADENCE_HOURS: "Topic cadence (hours)",
  TOPIC_MAINTENANCE_START_TIME_LOCAL: "Window start time",
  TOPIC_MAINTENANCE_MODEL: "Maintenance model",
  TOPIC_MAINTENANCE_CONTEXT_WINDOW_TOKENS: "Model context window (tokens)",
  TOPIC_MAINTENANCE_MAX_CONCURRENCY: "Concurrent assessments",
  TOPIC_MAINTENANCE_TEAM_MAX_CONCURRENCY: "Default concurrency per team",
  PUBLIC_BASE_URL: "Public base URL",
  SCIM_PUBLIC_BASE_URL: "SCIM ingress URL",
  CONTROL_PUBLIC_BASE_URL: "Control portal ingress URL",
  SSO_ENTITLEMENT_CACHE_TTL_SECONDS: "Entitlement cache TTL",
  SSO_SESSION_TTL_SECONDS: "Session TTL",
  SSO_STATE_TTL_SECONDS: "OAuth state TTL",
  SSO_HTTP_TIMEOUT_SECONDS: "OIDC HTTP timeout",
  SSO_COOKIE_SECURE: "Secure browser cookies",
  AUDIT_LOG_RETENTION_DAYS: "Audit retention days",
  OPERATION_LOG_RETENTION_DAYS: "Retention days",
  OPERATION_LOG_MAX_MIB: "Storage threshold (MiB)",
  RECALL_FEEDBACK_ENABLED: "Enable recall feedback",
  RECALL_FEEDBACK_RETENTION_DAYS: "Investigation retention days",
  DECISION_DEDUPLICATION_ENABLED: "Evidence deduplication",
  DECISION_MAX_INPUT_TOKENS: "Maximum request input tokens",
  DECISION_MAX_QUESTION_INPUT_TOKENS: "Maximum input tokens per question",
  DECISION_SECURITY_REVIEW_ENABLED: "Security review",
  DECISION_CONFLICT_REVIEW_ENABLED: "Conflict review",
  DECISION_RECALL_RERANKING_ENABLED: "Recall reranking",
  DECISION_TOPIC_ASSIGNMENT_ENABLED: "Topic assignment",
  DECISION_COMMUNITY_PLACEMENT_ENABLED: "Community placement",
  TELEMETRY_COST_VERIFIER_INPUT_USD_PER_MILLION_TOKENS: "Verifier input USD / million tokens",
  TELEMETRY_COST_VERIFIER_OUTPUT_USD_PER_MILLION_TOKENS: "Verifier output USD / million tokens",
  TELEMETRY_COST_EMBEDDING_INPUT_USD_PER_MILLION_TOKENS: "Embedding input USD / million tokens",
  TELEMETRY_COST_MODEL_PRICES_JSON: "Additional model prices",
};

const CONFIG_DESCRIPTIONS: Record<string, string> = {
  TOPIC_MAINTENANCE_ENABLED: "Admit new work on the maintenance schedule.",
  TOPIC_MAINTENANCE_CADENCE_HOURS: "Hours between maintenance windows.",
  TOPIC_MAINTENANCE_START_TIME_LOCAL: "Start time in the service timezone.",
  TOPIC_MAINTENANCE_MODEL: "Leave blank to use the semantic assessor model.",
  TOPIC_MAINTENANCE_CONTEXT_WINDOW_TOKENS: "Capacity for one complete request and response. Set the selected model’s supported context size before processing.",
  TOPIC_MAINTENANCE_MAX_CONCURRENCY: "Assessments that can run at the same time.",
  TOPIC_MAINTENANCE_TEAM_MAX_CONCURRENCY: "Work slots per team (1–8), bounded by global capacity. Applies at the next window.",
  APP_TIMEZONE: "Timezone used to display service activity.",
  PUBLIC_BASE_URL: "Public address used for MCP discovery and the employee sign-in callback.",
  AUDIT_LOG_RETENTION_DAYS: "Keep team and system audit events for 1–365 days. Clear to reset to 30 days.",
  OPERATION_LOG_RETENTION_DAYS: "Keep operational records for 1–365 days.",
  OPERATION_LOG_MAX_MIB: "16–1,048,576 MiB. Pause database logging if pruning completed days cannot bring storage below this threshold.",
  RECALL_FEEDBACK_RETENTION_DAYS: "Days to retain recall investigations.",
};

const CONFIG_PLACEHOLDERS: Record<string, string> = {
  APP_TIMEZONE: "Local",
  TOPIC_MAINTENANCE_CADENCE_HOURS: "12",
  TOPIC_MAINTENANCE_START_TIME_LOCAL: "03:00",
  TOPIC_MAINTENANCE_MODEL: "Use the semantic assessor model",
  TOPIC_MAINTENANCE_CONTEXT_WINDOW_TOKENS: "Required before model processing",
  TOPIC_MAINTENANCE_MAX_CONCURRENCY: "1",
  TOPIC_MAINTENANCE_TEAM_MAX_CONCURRENCY: "1",
  PUBLIC_BASE_URL: "https://memory.example.org",
  SCIM_PUBLIC_BASE_URL: "https://memory.example.org",
  CONTROL_PUBLIC_BASE_URL: "https://control.example.org",
  SSO_ENTITLEMENT_CACHE_TTL_SECONDS: "300",
  SSO_SESSION_TTL_SECONDS: "28800",
  SSO_STATE_TTL_SECONDS: "600",
  SSO_HTTP_TIMEOUT_SECONDS: "10",
  AUDIT_LOG_RETENTION_DAYS: "30",
  OPERATION_LOG_RETENTION_DAYS: "30",
  OPERATION_LOG_MAX_MIB: "1024",
  RECALL_FEEDBACK_RETENTION_DAYS: "30",
  TELEMETRY_COST_VERIFIER_INPUT_USD_PER_MILLION_TOKENS: "Leave blank to mark as unpriced",
  TELEMETRY_COST_VERIFIER_OUTPUT_USD_PER_MILLION_TOKENS: "Leave blank to mark as unpriced",
  TELEMETRY_COST_EMBEDDING_INPUT_USD_PER_MILLION_TOKENS: "Leave blank to mark as unpriced",
  TELEMETRY_COST_MODEL_PRICES_JSON: '[{"component":"verifier","model":"model-name","input_usd_per_million_tokens":1,"output_usd_per_million_tokens":2}]',
};

const FALLBACK_TIMEZONES = [
  "UTC",
  "America/New_York",
  "America/Chicago",
  "America/Denver",
  "America/Los_Angeles",
  "America/Phoenix",
  "America/Anchorage",
  "America/Honolulu",
  "Europe/London",
  "Europe/Berlin",
  "Europe/Paris",
  "Europe/Madrid",
  "Asia/Tokyo",
  "Asia/Shanghai",
  "Asia/Singapore",
  "Asia/Kolkata",
  "Australia/Sydney",
];

const SUPPORTED_TIMEZONES = getSupportedTimezones();

const sections = [
  { id: "operation-logs", label: "Log retention", info: "Set how long to keep operation logs and when to pause database logging.", icon: ListFilter, Panel: OperationLogConfigPanel },
  { id: "audit-logs", label: "Audit log retention", info: "Set how long to keep audit events across all teams.", icon: History, Panel: AuditLogConfigPanel },
  { id: "decisions", label: "Model decisions", info: "Choose model-assisted tasks and token limits.", icon: Network, Panel: DecisionConfigPanel },
  { id: "telemetry-pricing", label: "Model pricing", info: "Estimate verifier and embedding costs per million tokens.", icon: Settings, Panel: TelemetryPricingConfigPanel },
  { id: "prompt-cache", get label() { return promptCacheCopy().section; }, get info() { return promptCacheCopy().summary; }, icon: Search, Panel: PromptCachePanel },
  { id: "recall", get label() { return recallSettingsCopy().section; }, get info() { return recallSettingsCopy().summary; }, icon: Search, Panel: RecallConfigPanel },
  { id: "recall-feedback", label: "Feedback collection & retention", info: "Collect feedback and set the lifetime of investigations.", icon: MessageSquare, Panel: RecallFeedbackConfigPanel },
  { id: "sso", label: "Sign-in & endpoints", info: "Manage SSO, public URLs, OAuth callbacks and session duration.", icon: Settings, Panel: SSOConfigPanel },
  { id: "general", label: "Service time", info: "Set the timezone used for service activity.", icon: Clock, Panel: GeneralConfigPanel },
] as const;

export function ConfigDrawer({ api, tab, onClose, guarded }: { guarded?: boolean; api: ControlApi; tab: ConfigTab; onClose: () => void }) {
  const transition = useViewTransition();
  const section = sections.find((item) => item.id === tab);
  if (!section) return null;
  return <ResponsiveInspector compact title={section.label} open onOpenChange={(open) => { if (!open) { if (guarded) onClose(); else void transition(onClose); } }}>
    <p className="scope-note">Service-wide · All teams</p>
    <section.Panel api={api} />
  </ResponsiveInspector>;
}

export function ConfigPanel({ api, tab, onTabChange }: { api: ControlApi; tab?: string; onTabChange?: (tab?: ConfigTab) => void }) {
  const [local, setLocal] = useState<ConfigTab>();
  const [filter, setFilter] = useState("");
  const active = sections.find((section) => section.id === (tab ?? local));
  const matches = sections.filter((item) => [item.label, item.info, item.id].join(" ").toLowerCase().includes(filter.toLowerCase().trim()));
  return <div className="settings-directory"><SectionHeading page title="Service settings" subtitle="Changes here apply to every team." />
    <label className="workspace-input"><Search size={17}/><Input type="search" aria-label="Find a setting" placeholder="Find a setting" value={filter} onChange={(event) => setFilter(event.target.value)} /></label>
    {matches.map(({ id, label, info, icon: Icon }) => <button key={id} className="directory-row" aria-haspopup="dialog" onClick={() => (onTabChange ?? setLocal)(id)}>
      <Icon size={19} /><span><strong>{label}</strong><small>{info}</small></span><ChevronRight size={16} />
    </button>)}
    {!matches.length && <p role="status">No matching settings. Try another name.</p>}
    {active && <ConfigDrawer guarded={Boolean(onTabChange)} key={active.id} api={api} tab={active.id} onClose={() => (onTabChange ?? setLocal)(undefined)} />}
  </div>;
}

type ConfigItem = GeneralConfigItem | SSOConfigItem | OperationLogConfigItem | RecallFeedbackConfigItem | TelemetryPricingConfigItem;
type RuntimeConfig = {
  update_time: string;
  items: ConfigItem[];
  invalid_stored_value?: boolean;
};
type RuntimeConfigInput = {
  items: Array<{
    key: string;
    value: string;
  }>;
};

export function TopicMaintenanceConfigPanel({ api }: { api: ControlApi }) {
  const load = useCallback(() => api.getTopicMaintenanceConfig(), [api]);
  const [status, setStatus] = useState<TopicMaintenanceStatus | null>(null);
  return <><div className="page-intro"><h1>Memory housekeeping</h1><p>Search headings run automatically for private and shared memories. Topic settings apply only to shared Evidence.</p></div><HeadingStatusPanel api={api} /><div className="topic-maintenance-layout"><div className="topic-policy">
    <RuntimeConfigPanel title="Topic maintenance policy" refreshLabel="Refresh topic config" load={load} save={(input) => api.updateTopicMaintenanceConfig(input)} detail={() => <p>Policy changes apply at the next window. Disabling stops new Topic work immediately.</p>}
      renderItem={(item, value, onChange) => item.key === "TOPIC_MAINTENANCE_TEAM_OVERRIDES_JSON" ? <TopicTeamConcurrencyField api={api} value={value} onChange={onChange} status={status} /> : undefined} />
    </div><TopicMaintenancePanel api={api} onStatus={setStatus} /></div>
  </>;
}

function GeneralConfigPanel({ api }: { api: ControlApi }) {
  const load = useCallback(() => api.getGeneralConfig(), [api]);
  return (
    <RuntimeConfigPanel
      title="General"
      refreshLabel="Refresh general config"
      load={load}
      save={(input) => api.updateGeneralConfig(input)}
    />
  );
}

function SSOConfigPanel({ api }: { api: ControlApi }) {
  const [oauthStatus, setOAuthStatus] = useState<OAuthStatus | null>(null);
  const [oauthStatusError, setOAuthStatusError] = useState("");
  const oauthStatusRequest = useRef(0);
  const loadOAuthStatus = useCallback(async () => {
    const request = ++oauthStatusRequest.current;
    setOAuthStatusError("");
    try {
      const next = await api.oauthStatus();
      if (request === oauthStatusRequest.current) setOAuthStatus(next);
    } catch (err) {
      if (request === oauthStatusRequest.current) {
        setOAuthStatus(null);
        setOAuthStatusError(readError(err));
      }
    }
  }, [api]);
  const load = useCallback(() => {
    void loadOAuthStatus();
    return api.getSSOConfig();
  }, [api, loadOAuthStatus]);
  return (
    <RuntimeConfigPanel
      title="SSO"
      refreshLabel="Refresh SSO config"
      load={load}
      save={async (input) => {
        const saved = await api.updateSSOConfig(input);
        void loadOAuthStatus();
        return saved;
      }}
      detail={(config) => <OAuthStatusSummary status={oauthStatus} error={oauthStatusError} callbackURL={config.user_portal_callback_url} />}
    />
  );
}

const OAUTH_AUTHORITY_MODES: Record<OAuthAuthorityMode, { label: string; tone: string; detail: string }> = {
  builtin: { label: "Active", tone: "success", detail: "The built-in authorization server lets MCP clients sign in through the browser." },
  dormant: { label: "Dormant", tone: "neutral", detail: "Set the public base URL to let MCP clients sign in through the browser." },
  unavailable: { label: "Unavailable", tone: "danger", detail: "OAuth discovery fails closed until the configuration problem is fixed." },
};

function OAuthStatusSummary({ status, error, callbackURL }: { status: OAuthStatus | null; error: string; callbackURL?: string }) {
  if (error) {
    return <div className="banner error" role="alert">MCP OAuth status unavailable: {error}</div>;
  }
  if (!status) {
    return <p className="form-meta">Loading MCP OAuth status</p>;
  }
  const mode = OAUTH_AUTHORITY_MODES[status.authority_mode] ?? { label: String(status.authority_mode), tone: "warning", detail: "" };
  return (
    <div aria-label="MCP OAuth status" role="group">
      <dl className="key-detail-grid">
        <div><dt>MCP OAuth</dt><dd><span className={`status-pill ${mode.tone}`}>{mode.label}</span>{status.reason_code && <> <code>{status.reason_code}</code></>}</dd></div>
        <div><dt>Active grants</dt><dd>{formatCount(status.active_grant_count)}</dd></div>
        <div><dt>Employee sign-in callback</dt><dd>{callbackURL ? <code>{callbackURL}</code> : "Not configured"}</dd></div>
      </dl>
      {mode.detail && <p className="form-meta">{mode.detail}</p>}
      <div role="status">
        {status.portal_base_mismatch && (
          <div className="banner warning">
            The public base URL must use the configured portal path for employee sign-in and SSO consent. Check PUBLIC_BASE_URL and USER_PORTAL_BASE_PATH.
          </div>
        )}
      </div>
    </div>
  );
}

function AuditLogConfigPanel({ api }: { api: ControlApi }) {
  const load = useCallback(() => api.auditLogConfig(), [api]);
  return <RuntimeConfigPanel
    title="Audit events"
    refreshLabel="Refresh audit retention"
    load={load}
    save={(input) => api.auditLogConfig(input)}
    detail={(config) => config.invalid_stored_value
      ? <p className="banner warning" role="alert">Cleanup is paused because the saved value is invalid. Save a new value or leave it blank to restore 30 days.</p>
      : <p className="form-meta">Cleanup runs at startup and hourly. Holds and active privacy work can delay removal.</p>}
  />;
}

function OperationLogConfigPanel({ api }: { api: ControlApi }) {
  const load = useCallback(() => api.getOperationLogConfig(), [api]);
  return (
    <RuntimeConfigPanel
      title="Operation Logs"
      refreshLabel="Refresh operation log config"
      load={load}
      save={(input) => api.updateOperationLogConfig(input)}
    />
  );
}

function RecallFeedbackConfigPanel({ api }: { api: ControlApi }) {
  const load = useCallback(() => api.getRecallFeedbackConfig(), [api]);
  return (
    <RuntimeConfigPanel
      title="Recall Feedback"
      refreshLabel="Refresh recall feedback config"
      load={load}
      save={(input) => api.updateRecallFeedbackConfig(input)}
    />
  );
}

function TelemetryPricingConfigPanel({ api }: { api: ControlApi }) {
  const load = useCallback(() => api.getTelemetryPricingConfig(), [api]);
  return (
    <RuntimeConfigPanel
      title="Telemetry pricing"
      refreshLabel="Refresh telemetry pricing config"
      load={load}
      save={(input) => api.updateTelemetryPricingConfig(input)}
      detail={(config: TelemetryPricingConfig) => (
        <p className="form-meta">
          Verifier model: {config.effective.verifier_model || "Not configured"} · Embedding model: {config.effective.embedding_model || "Not configured"}
        </p>
      )}
    />
  );
}

export function DecisionConfigPanel({ api }: { api: ControlApi }) {
  const load = useCallback(() => api.getDecisionConfig(), [api]);
  return <RuntimeConfigPanel<DecisionConfig>
    title="Decisions" refreshLabel="Refresh decision config" load={load}
    save={(input) => api.updateDecisionConfig(input)}
    detail={(config) => <>
      <p>{config.effective.provider.configured
        ? `Provider configured: ${config.effective.provider.provider} · ${config.effective.provider.model}`
        : "Decision provider is not configured. Saved preferences apply when a provider is configured."}</p>
      <p className="form-meta">All tasks default to on. Saved changes apply to new operations within five seconds.</p>
      <p className="form-meta">Settings revision: <code>{config.effective.revision}</code></p>
      {config.effective.configuration_error && <div className="banner error" role="alert">{config.effective.configuration_error}</div>}
      {config.effective.stale && <div className="banner error" role="alert">Settings refresh failed. Showing the last verified settings from {formatDate(config.effective.last_verified_at)}.</div>}
    </>}
    renderItem={(item, value, onChange, loading) => {
      if (item.key === "DECISION_MAX_INPUT_TOKENS" || item.key === "DECISION_MAX_QUESTION_INPUT_TOKENS") {
        return <>
          <div className="setting-row">
            <div className="setting-label">
              <Label htmlFor={item.key}>{CONFIG_LABELS[item.key]}</Label>
              <p id={`${item.key}-help`}>Effective limit {item.effective_value} tokens</p>
            </div>
            <div className="button-row">
              <Input id={item.key} type="number" min={1} inputMode="numeric" value={value} disabled={loading}
                placeholder={item.effective_value} aria-describedby={`${item.key}-help`}
                aria-invalid={item.validation_error ? true : undefined} onChange={(event) => onChange(event.target.value)} />
              <Button type="button" variant="ghost" onClick={() => onChange("")} disabled={loading || value === ""}>Clear override</Button>
            </div>
          </div>
          {item.validation_error && <p className="field-error span" role="alert">{item.validation_error}</p>}
        </>;
      }
      const checked = (value || "true") === "true";
      return <div className="setting-row">
        <div className="setting-label">
          <Label htmlFor={item.key}>{CONFIG_LABELS[item.key]}</Label>
          <p id={`${item.key}-help`}>{item.value === "" ? "Default on" : `Saved ${item.value === "true" ? "on" : "off"}`} · Effective {item.effective_value === "true" ? "on" : "off"}</p>
        </div>
        <Label className="toggle-row config-toggle" htmlFor={item.key}>
          <span>{checked ? "On" : "Off"}</span>
          <Switch id={item.key} checked={checked} aria-describedby={`${item.key}-help`} onCheckedChange={(next) => onChange(next === true ? "true" : "false")} />
        </Label>
      </div>;
    }}
  />;
}

function fieldProblem(key: string, value: string) {
  if (!value) return "";
  if (key === "AUDIT_LOG_RETENTION_DAYS" && !/^[1-9]\d{0,2}$/.test(value)) return "Use a whole number from 1 to 365.";
  if (key === "TELEMETRY_COST_MODEL_PRICES_JSON") return priceError(value);
  if (key.startsWith("TELEMETRY_COST_")) return value.trim() && Number.isFinite(Number(value)) && Number(value) >= 0 && Number(value) <= 1000000 ? "" : "Use a rate from 0 to 1,000,000.";
  if (key.endsWith("BASE_URL")) {
    try {
      const url = new URL(value);
      const local = url.protocol === "http:" && /^(localhost|127\.\d+\.\d+\.\d+|\[::1\])$/i.test(url.hostname);
      if ((!local && url.protocol !== "https:") || url.username || url.password || url.hash || url.search) return "Use an HTTPS address without credentials, query or fragment.";
    } catch { return "Enter a complete URL."; }
  }
  if (key.endsWith("_LOCAL") && !/^([01]\d|2[0-3]):[0-5]\d$/.test(value)) return "Use HH:MM in 24-hour time.";
  if (key.endsWith("CADENCE_HOURS") && !["12","24"].includes(value)) return "Choose 12 or 24 hours.";
  if (/(_DAYS|_MIB|_SECONDS|_TOKENS|_CONCURRENCY)$/.test(key)) {
    const min = key.endsWith("_MIB") ? 16 : 1;
    const max = key.endsWith("_MIB") ? 1048576 : key.endsWith("_DAYS") ? 365 : key.endsWith("TEAM_MAX_CONCURRENCY") ? 8 : Number.MAX_SAFE_INTEGER;
    if (!/^\d+$/.test(value) || Number(value) < min || Number(value) > max) return max === Number.MAX_SAFE_INTEGER ? "Use a positive whole number." : `Use a whole number from ${min} to ${max}.`;
  }
  return "";
}

function displaySetting(key: string, value: string) {
  if (!value) return key === "AUDIT_LOG_RETENTION_DAYS" ? "Default · 30 days" : "Inherited";
  if (key === "TELEMETRY_COST_MODEL_PRICES_JSON") return priceSummary(value);
  const units = key.endsWith("_DAYS") ? " days" : key.endsWith("_MIB") ? " MiB" : key.endsWith("_SECONDS") ? " seconds" : key.endsWith("_TOKENS") ? " tokens" : "";
  return value + units;
}

function RuntimeConfigPanel<T extends RuntimeConfig>({
  title,
  refreshLabel,
  load,
  save,
  detail,
  renderItem,
}: {
  title: string;
  refreshLabel: string;
  load: () => Promise<T>;
  save: (input: RuntimeConfigInput) => Promise<T>;
  detail?: (config: T) => ReactNode;
  renderItem?: (item: ConfigItem, value: string, onChange: (value: string) => void, loading: boolean) => ReactNode;
}) {
  const transition = useViewTransition();
  const [config, setConfig] = useState<T | null>(null);
  const [draft, setDraft] = useState<Record<string, string>>({});
  const [error, setError] = useState("");
  const [message, setMessage] = useState("");
  const [loading, setLoading] = useState(false);
  const [review, setReview] = useState(false);
  const repair = config?.invalid_stored_value && config.items[0]?.key === "AUDIT_LOG_RETENTION_DAYS";
  const changes = config?.items.filter((item) => repair || draft[item.key] !== item.value) ?? [];
  const auditWarning = changes.some((item) => item.key === "AUDIT_LOG_RETENTION_DAYS") &&
    <p className="banner warning">Cleanup permanently deletes older audit events. Increasing retention later cannot recover them.</p>;
  const invalid = changes.some((item) => fieldProblem(item.key, draft[item.key]));
  const clearDirty = useUnsavedChanges(changes.some((item) => draft[item.key] !== item.value));
  const canSave = !loading && !invalid && changes.length > 0;
  const retention = changes.some((item) => item.key.startsWith("OPERATION_LOG_"));

  const loadConfig = useCallback(async () => {
    setLoading(true);
    setError("");
    setMessage("");
    try {
      const next = await load();
      setConfig(next);
      setDraft(Object.fromEntries(next.items.map((item) => [item.key, item.value])));
    } catch (err) {
      setError(readError(err));
    } finally {
      setLoading(false);
    }
  }, [load]);

  useEffect(() => {
    void loadConfig();
  }, [loadConfig]);

  async function saveConfig() {
    if (!canSave) return;
    setReview(false);
    setLoading(true);
    setError("");
    setMessage("");
    try {
      const next = await save({
        items: changes.map(({ key }) => ({ key, value: draft[key] })),
      });
      setConfig(next);
      setDraft(Object.fromEntries(next.items.map((item) => [item.key, item.value])));
      clearDirty();
      setMessage("Changes saved");
    } catch (err) {
      setError(readError(err));
    } finally {
      setLoading(false);
    }
  }

  const groups = new Map<string, ConfigItem[]>();
  for (const item of config?.items ?? []) {
    const group = configGroup(item.key);
    groups.set(group, [...(groups.get(group) ?? []), item]);
  }
  return (
    <section className="surface">
      <SectionHeading
        title={title}
        actions={(
          <div className="button-row">
            {config?.update_time && <span className="form-meta">{formatDate(config.update_time)}</span>}
            <Button variant="ghost" size="icon" className="icon-button" type="button" aria-label={refreshLabel} disabled={loading} onClick={() => void transition(loadConfig)}>
              <RefreshCw size={16} aria-hidden="true" />
            </Button>
          </div>
        )}
      />
      {config && detail?.(config)}
      {error && <div className="banner error" role="alert">{error}</div>}
      {message && <div className="banner neutral" role="status">{message}</div>}
      {loading && !config ? (
        <LoadingState label="Loading config" compact />
      ) : (
        config && <form className="edit-grid runtime-editor" onSubmit={(event) => { event.preventDefault(); if (canSave) setReview(true); }}>
          {[...groups].map(([group, items]) => <fieldset className="setting-group" disabled={loading} key={group}>
            <legend>{group}</legend>
            {items.map((item) => {
              const onChange = (value: string) => setDraft((current) => ({ ...current, [item.key]: value }));
              const problem = fieldProblem(item.key, draft[item.key] ?? "");
              return <Fragment key={item.key}>{renderItem?.(item, draft[item.key] ?? "", onChange, loading) ?? <ConfigField item={item} value={draft[item.key] ?? ""} onChange={onChange} />}
                {item.key === "OPERATION_LOG_RETENTION_DAYS" && <div className="button-row">{[7,14,30,90].map((n) => <Button key={n} type="button" variant="outline" onClick={() => onChange(String(n))}>{n} days</Button>)}</div>}
                <div className="setting-value"><span>{repair ? "Invalid saved value" : item.value ? "Saved" : displaySetting(item.key, "")}{item.value && " · " + displaySetting(item.key, item.value)}</span>
                  <span>Effective · {item.effective_value ? displaySetting(item.key, item.effective_value) : "Not set"}</span></div>
                {problem && <p role="alert" className="field-error">{problem}</p>}
              </Fragment>;
            })}
          </fieldset>)}
          {auditWarning}
          {retention && <p className="banner warning">Shortening retention can permanently remove old logs. Database logging pauses if the storage threshold is still exceeded after pruning.</p>}
          <div className="drawer-footer span">
            <Button type="button" variant="ghost" disabled={!changes.length || loading} onClick={() => void transition(() => setDraft(Object.fromEntries(config.items.map((item) => [item.key, item.value]))))}>Discard</Button>
            <Button type="submit" disabled={!canSave}>Review changes</Button>
          </div>
        </form>
      )}
      <Dialog open={review} onOpenChange={setReview}><DialogContent className="change-review">
        <DialogHeader><DialogTitle>Review changes</DialogTitle><DialogDescription>{title} · Applies to all teams</DialogDescription></DialogHeader>
        <dl>{changes.map(({ key, value }) => <div key={key}><dt>{CONFIG_LABELS[key] ?? key}</dt>
          <dd>Current · {repair ? "Invalid saved value" : displaySetting(key, value)}</dd><dd>Proposed · {displaySetting(key, draft[key])}</dd></div>)}</dl>
        {auditWarning}
        {retention && <p className="banner warning">Old logs may be permanently pruned. Logging can pause if storage remains over the threshold.</p>}
        <DialogFooter><Button variant="outline" onClick={() => setReview(false)}>Keep editing</Button>
          <Button disabled={!canSave} onClick={() => void saveConfig()}><Check />Save config</Button></DialogFooter>
      </DialogContent></Dialog>
    </section>
  );
}

function configGroup(key: string): string {
  if (key === "DECISION_MAX_INPUT_TOKENS" || key === "DECISION_MAX_QUESTION_INPUT_TOKENS") return "Model capacity";
  if (key.startsWith("TOPIC_MAINTENANCE_")) {
    if (key === "TOPIC_MAINTENANCE_TEAM_OVERRIDES_JSON") return "Team overrides";
    if (key.endsWith("_TOKENS")) return "Model capacity";
    return key.endsWith("_MODEL") || key.endsWith("_CONCURRENCY") ? "Processing" : "Topic schedule";
  }
  if (key.endsWith("BASE_URL")) return "Public endpoints";
  if (key.startsWith("SSO_")) return "Sessions and security";
  if (key.startsWith("TELEMETRY_COST_")) return key.endsWith("_JSON") ? "Additional models" : "Model pricing";
  if (key.endsWith("RETENTION_DAYS") || key === "OPERATION_LOG_MAX_MIB") return "Retention";
  if (key.endsWith("_ENABLED")) return "Availability";
  return "General";
}

function ConfigField({
  item,
  value,
  onChange,
}: {
  item: GeneralConfigItem | SSOConfigItem | OperationLogConfigItem | RecallFeedbackConfigItem | TelemetryPricingConfigItem;
  value: string;
  onChange: (value: string) => void;
}) {
  const label = CONFIG_LABELS[item.key] ?? item.key;
  const description = CONFIG_DESCRIPTIONS[item.key];
  const fieldLabel = <div className="setting-label"><Label htmlFor={item.key}>{label}</Label>{description && <p id={`${item.key}-help`}>{description}</p>}</div>;

  if (item.key === "SSO_COOKIE_SECURE") {
    return (
      <>
        <div className="setting-row">
          {fieldLabel}
        <NativeSelect id={item.key} aria-describedby={description ? `${item.key}-help` : undefined} value={value} onChange={(event) => onChange(event.target.value)}>
          <NativeSelectOption value="">Auto from public base URL</NativeSelectOption>
          <NativeSelectOption value="true">Enabled</NativeSelectOption>
          <NativeSelectOption value="false">Disabled</NativeSelectOption>
        </NativeSelect>
        </div>
      </>
    );
  }

  if ((item.key.startsWith("TOPIC_MAINTENANCE_") || item.key.startsWith("RECALL_FEEDBACK_") || item.key.startsWith("EVALUATION_")) && item.key.endsWith("_ENABLED")) {
    const checked = (value || item.effective_value) === "true";
    return (
      <>
        <div className="setting-row">
          {fieldLabel}
        <div className="button-row">
          <Label className="toggle-row config-toggle" htmlFor={item.key}>
            <span>{checked ? "Enabled" : "Disabled"}</span>
            <Switch
              id={item.key} aria-describedby={description ? `${item.key}-help` : undefined}
              checked={checked}
              onCheckedChange={(event) => onChange((event === true) ? "true" : "false")}
            />
          </Label>
        </div>
        </div>
      </>
    );
  }

  if (item.key === "APP_TIMEZONE") {
    const timezone = value || item.effective_value || "Local";
    return (
      <>
        <div className="setting-row">
          {fieldLabel}
        <div className="button-row">
          <NativeSelect id={item.key} aria-describedby={description ? `${item.key}-help` : undefined} value={timezone} onChange={(event) => onChange(event.target.value)}>
            {timezoneOptions(timezone).map((option) => (
              <NativeSelectOption value={option} key={option}>{option}</NativeSelectOption>
            ))}
          </NativeSelect>
          {value !== "" && (
            <Button variant="ghost" size="icon" className="icon-button" type="button" aria-label={`Clear ${label} override`} title={`Clear ${label} override`} onClick={() => onChange("")}>
              <X size={16} aria-hidden="true" />
            </Button>
          )}
        </div>
        </div>
      </>
    );
  }

  if (item.key === "TELEMETRY_COST_MODEL_PRICES_JSON") return <ModelPrices value={value} onChange={onChange} />;
  if (item.key === "TOPIC_MAINTENANCE_CADENCE_HOURS") return <div className="setting-row">{fieldLabel}
    <NativeSelect id={item.key} value={value || item.effective_value} onChange={(e) => onChange(e.target.value)}>
      <NativeSelectOption value="12">12 hours</NativeSelectOption><NativeSelectOption value="24">24 hours</NativeSelectOption>
    </NativeSelect></div>;

  const pricing = item.key.startsWith("TELEMETRY_COST_");
  const topicNumber = ["TOPIC_MAINTENANCE_CADENCE_HOURS", "TOPIC_MAINTENANCE_MAX_CONCURRENCY", "TOPIC_MAINTENANCE_TEAM_MAX_CONCURRENCY", "TOPIC_MAINTENANCE_CONTEXT_WINDOW_TOKENS"].includes(item.key);
  const storageThreshold = item.key === "OPERATION_LOG_MAX_MIB";
  const retentionDays = item.key === "OPERATION_LOG_RETENTION_DAYS" || item.key === "RECALL_FEEDBACK_RETENTION_DAYS";
  const numeric = pricing || item.key.endsWith("_SECONDS") || storageThreshold || retentionDays;
  const time = item.key === "TOPIC_MAINTENANCE_START_TIME_LOCAL";
  const min = storageThreshold ? 16 : numeric && !pricing ? 1 : undefined;
  const max = storageThreshold ? 1048576 : retentionDays ? 365 : undefined;
  return (
    <>
      <div className="setting-row">
        {fieldLabel}
      <Input
        id={item.key} aria-describedby={description ? `${item.key}-help` : undefined}
        type={numeric && !pricing ? "number" : "text"}
        className={topicNumber ? "motion-reduce:transition-none" : undefined}
        inputMode={pricing ? "decimal" : topicNumber || item.key === "AUDIT_LOG_RETENTION_DAYS" ? "numeric" : undefined}
        {...(time ? { "data-field-size": "time" } : {})}
        min={min}
        max={max}
        placeholder={CONFIG_PLACEHOLDERS[item.key] ?? ""}
        value={value}
        onChange={(event) => onChange(event.target.value)}
        aria-invalid={item.validation_error ? true : undefined}
      />
      </div>
      {item.validation_error && <p className="field-error span" role="alert">{item.validation_error}</p>}
    </>
  );
}

function getSupportedTimezones(): string[] {
  const intl = Intl as typeof Intl & {
    supportedValuesOf?: (key: "timeZone") => string[];
  };
  try {
    return intl.supportedValuesOf?.("timeZone") ?? FALLBACK_TIMEZONES;
  } catch {
    return FALLBACK_TIMEZONES;
  }
}

function timezoneOptions(current: string): string[] {
  const values = new Set<string>(["Local", "UTC", ...SUPPORTED_TIMEZONES, ...FALLBACK_TIMEZONES]);
  if (current.trim()) {
    values.add(current.trim());
  }
  return [...values].sort((left, right) => {
    if (left === "Local") {
      return -1;
    }
    if (right === "Local") {
      return 1;
    }
    if (left === "UTC") {
      return -1;
    }
    if (right === "UTC") {
      return 1;
    }
    return left.localeCompare(right);
  });
}
