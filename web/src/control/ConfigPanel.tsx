import { Button } from "../ui/primitives/button";
import { Label } from "../ui/primitives/label";
import { NativeSelect, NativeSelectOption } from "../ui/primitives/native-select";
import { Switch } from "../ui/primitives/switch";
import { Textarea } from "../ui/primitives/textarea";
import { Input } from "../ui/primitives/input";
import { FormEvent, Fragment, ReactNode, useCallback, useEffect, useRef, useState } from "react";
import { Check, Clock, ListFilter, MessageSquare, Network, RefreshCw, Settings, X } from "lucide-react";
import { ControlApi, DecisionConfig, GeneralConfigItem, OAuthAuthorityMode, OAuthStatus, OperationLogConfigItem, RecallFeedbackConfigItem, SSOConfigItem, TelemetryPricingConfig, TelemetryPricingConfigItem } from "../api";
import { LoadingState, SectionHeading } from "../ui/components";
import { formatCount, formatDate, readError } from "./utils";
import { TopicMaintenancePanel } from "./TopicMaintenancePanel";
import { TopicTeamConcurrencyField } from "./TopicTeamConcurrencyField";
import type { TopicMaintenanceStatus } from "../api";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "../ui/primitives/tabs";
import { useUnsavedChanges, useViewTransition } from "../ui/navigation";

export type ConfigTab = "general" | "sso" | "operation-logs" | "recall-feedback" | "telemetry-pricing" | "decisions";

const CONFIG_LABELS: Record<string, string> = {
  APP_TIMEZONE: "Timezone",
  TOPIC_MAINTENANCE_ENABLED: "Enable topic maintenance",
  TOPIC_MAINTENANCE_CADENCE_HOURS: "Cadence (hours)",
  TOPIC_MAINTENANCE_START_TIME_LOCAL: "Window start time",
  TOPIC_MAINTENANCE_MODEL: "Maintenance model",
  TOPIC_MAINTENANCE_CONTEXT_WINDOW_TOKENS: "Model context window (tokens)",
  TOPIC_MAINTENANCE_MAX_CONCURRENCY: "Concurrent assessments",
  TOPIC_MAINTENANCE_TEAM_MAX_CONCURRENCY: "Default concurrency per team",
	SSO_PUBLIC_BASE_URL: "Public base URL",
	MCP_PUBLIC_BASE_URL: "MCP public base URL",
  SCIM_PUBLIC_BASE_URL: "SCIM ingress URL",
  CONTROL_PUBLIC_BASE_URL: "Control portal ingress URL",
  SSO_ENTITLEMENT_CACHE_TTL_SECONDS: "Entitlement cache TTL",
  SSO_SESSION_TTL_SECONDS: "Session TTL",
  SSO_STATE_TTL_SECONDS: "OAuth state TTL",
  SSO_HTTP_TIMEOUT_SECONDS: "OIDC HTTP timeout",
  SSO_COOKIE_SECURE: "Secure browser cookies",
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
  TELEMETRY_COST_MODEL_PRICES_JSON: "Additional model prices (JSON)",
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
  OPERATION_LOG_RETENTION_DAYS: "Days to retain operational records.",
  OPERATION_LOG_MAX_MIB: "Pause database logging if pruning completed days cannot bring storage below this threshold.",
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
	MCP_PUBLIC_BASE_URL: "https://memory.example.com",
  SCIM_PUBLIC_BASE_URL: "https://memory.example.com",
  CONTROL_PUBLIC_BASE_URL: "https://control.example.com",
  SSO_ENTITLEMENT_CACHE_TTL_SECONDS: "300",
  SSO_SESSION_TTL_SECONDS: "28800",
  SSO_STATE_TTL_SECONDS: "600",
  SSO_HTTP_TIMEOUT_SECONDS: "10",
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

export function ConfigPanel({ api, tab, onTabChange }: { api: ControlApi; tab?: string; onTabChange?: (tab: ConfigTab) => void }) {
  const transition = useViewTransition();
  const [localTab, setLocalTab] = useState<ConfigTab>("general");
  const tabs = [
    { id: "general", label: "General", icon: Clock },
    { id: "sso", label: "SSO runtime", icon: Settings },
    { id: "operation-logs", label: "Operation logs", icon: ListFilter },
    { id: "recall-feedback", label: "Recall feedback", icon: MessageSquare },
    { id: "telemetry-pricing", label: "Pricing", icon: Settings },
    { id: "decisions", label: "Decisions", icon: Network },
  ] as const;
  const activeTab = tab && tabs.some((item) => item.id === tab) ? tab : localTab;
  return <div className="stack"><SectionHeading title="Settings" subtitle="Configure service behavior, retention, and model pricing." />
    <Tabs className="panel-tabs" value={activeTab} onValueChange={(next) => { if (onTabChange) onTabChange(next as ConfigTab); else void transition(() => setLocalTab(next as ConfigTab)); }}>
      <TabsList aria-label="Settings sections">{tabs.map((item) => <TabsTrigger value={item.id} key={item.id}><item.icon size={16} aria-hidden="true" />{item.label}</TabsTrigger>)}</TabsList>
      <TabsContent value="general"><GeneralConfigPanel api={api} /></TabsContent>
      <TabsContent value="sso"><SSOConfigPanel api={api} /></TabsContent>
      <TabsContent value="operation-logs"><OperationLogConfigPanel api={api} /></TabsContent>
      <TabsContent value="recall-feedback"><RecallFeedbackConfigPanel api={api} /></TabsContent>
      <TabsContent value="telemetry-pricing"><TelemetryPricingConfigPanel api={api} /></TabsContent>
      <TabsContent value="decisions"><DecisionConfigPanel api={api} /></TabsContent>
    </Tabs>
  </div>;
}

type ConfigItem = GeneralConfigItem | SSOConfigItem | OperationLogConfigItem | RecallFeedbackConfigItem | TelemetryPricingConfigItem;
type RuntimeConfig = {
  update_time: string;
  items: ConfigItem[];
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
  return <><div className="page-intro"><h1>Topic maintenance</h1><p>Assign shared Evidence to Topics and place Topics in Communities.</p></div><div className="topic-maintenance-layout"><div className="topic-policy">
    <RuntimeConfigPanel title="Maintenance policy" refreshLabel="Refresh topic config" load={load} save={(input) => api.updateTopicMaintenanceConfig(input)} detail={() => <p>Policy changes apply at the next window. Disabling stops new work immediately.</p>}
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
      detail={() => <OAuthStatusSummary status={oauthStatus} error={oauthStatusError} />}
    />
  );
}

const OAUTH_AUTHORITY_MODES: Record<OAuthAuthorityMode, { label: string; tone: string; detail: string }> = {
  builtin: { label: "Active", tone: "success", detail: "The built-in authorization server lets MCP clients sign in through the browser." },
  dormant: { label: "Dormant", tone: "neutral", detail: "Set the MCP public base URL to let MCP clients sign in through the browser." },
  external: { label: "Deferred to external IdP", tone: "neutral", detail: "An SSO provider accepts OAuth JWTs on MCP, so that provider issues MCP access tokens." },
  unavailable: { label: "Unavailable", tone: "danger", detail: "OAuth discovery fails closed until the configuration problem is fixed." },
};

function OAuthStatusSummary({ status, error }: { status: OAuthStatus | null; error: string }) {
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
        <div><dt>MCP public base URL</dt><dd>{status.mcp_public_base_url ? <code>{status.mcp_public_base_url}</code> : "Not configured"}</dd></div>
        <div><dt>SSO public base URL</dt><dd>{status.sso_public_base_url ? <code>{status.sso_public_base_url}</code> : "Not configured"}</dd></div>
      </dl>
      {mode.detail && <p className="form-meta">{mode.detail}</p>}
      {!status.origins_match && (
        <div className="banner warning">
          The MCP and SSO public base URLs are incompatible with each other or the configured portal path. The MCP authorization page cannot use the SSO session, so SSO users cannot approve MCP connections there. Team keys still work.
        </div>
      )}
    </div>
  );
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
    save={(input) => api.updateDecisionConfig(input)} changedOnly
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

function RuntimeConfigPanel<T extends RuntimeConfig>({
  title,
  refreshLabel,
  load,
  save,
  detail,
  renderItem,
  changedOnly = false,
}: {
  title: string;
  refreshLabel: string;
  load: () => Promise<T>;
  save: (input: RuntimeConfigInput) => Promise<T>;
  detail?: (config: T) => ReactNode;
  renderItem?: (item: ConfigItem, value: string, onChange: (value: string) => void, loading: boolean) => ReactNode;
  changedOnly?: boolean;
}) {
  const transition = useViewTransition();
  const [config, setConfig] = useState<T | null>(null);
  const [draft, setDraft] = useState<Record<string, string>>({});
  const [error, setError] = useState("");
  const [message, setMessage] = useState("");
  const [loading, setLoading] = useState(false);
  const clearDirty = useUnsavedChanges(Boolean(config && config.items.some((item) => (draft[item.key] ?? "") !== item.value)));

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

  async function saveConfig(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setLoading(true);
    setError("");
    setMessage("");
    try {
      const next = await save({
        items: Object.entries(draft).filter(([key, value]) => !changedOnly || config?.items.find((item) => item.key === key)?.value !== value).map(([key, value]) => ({ key, value })),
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
            <Button variant="ghost" size="icon" className="icon-button" type="button" aria-label={refreshLabel} onClick={() => void transition(loadConfig)}>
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
        <form className="edit-grid" onSubmit={saveConfig}>
          {[...groups].map(([group, items]) => <fieldset className="setting-group" key={group}>
            <legend>{group}</legend>
            {items.map((item) => {
              const onChange = (value: string) => setDraft((current) => ({ ...current, [item.key]: value }));
              return <Fragment key={item.key}>{renderItem?.(item, draft[item.key] ?? "", onChange, loading) ?? <ConfigField item={item} value={draft[item.key] ?? ""} onChange={onChange} />}</Fragment>;
            })}
          </fieldset>)}
          <div className="button-row span">
            <Button variant="default" className="primary-button" type="submit" disabled={loading || !config || (changedOnly && !config.items.some((item) => (draft[item.key] ?? "") !== item.value))}>
              <Check size={16} aria-hidden="true" />
              Save config
            </Button>
          </div>
        </form>
      )}
    </section>
  );
}

function configGroup(key: string): string {
  if (key === "DECISION_MAX_INPUT_TOKENS" || key === "DECISION_MAX_QUESTION_INPUT_TOKENS") return "Model capacity";
  if (key.startsWith("TOPIC_MAINTENANCE_")) {
    if (key === "TOPIC_MAINTENANCE_TEAM_OVERRIDES_JSON") return "Team overrides";
    if (key.endsWith("_TOKENS")) return "Model capacity";
    return key.endsWith("_MODEL") || key.endsWith("_CONCURRENCY") ? "Processing" : "Schedule";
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
          <NativeSelectOption value="">Auto from SSO public URL</NativeSelectOption>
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

  if (item.key === "TELEMETRY_COST_MODEL_PRICES_JSON") {
    return (
      <>
        <div className="setting-row">
          {fieldLabel}
        <Textarea
          id={item.key} aria-describedby={description ? `${item.key}-help` : undefined}
          value={value}
          onChange={(event) => onChange(event.target.value)}
          placeholder={CONFIG_PLACEHOLDERS[item.key]}
          aria-invalid={item.validation_error ? true : undefined}
          rows={5}
        />
        </div>
        {item.validation_error && <p className="field-error span" role="alert">{item.validation_error}</p>}
      </>
    );
  }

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
        inputMode={pricing ? "decimal" : topicNumber ? "numeric" : undefined}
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
