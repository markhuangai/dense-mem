import { CSSProperties, ReactNode, useEffect, useRef, useState } from "react";
import { Activity, CheckCircle2, Users } from "lucide-react";
import { ControlApi, Credential, Team } from "../api";
import { isAbortError } from "../http";
import type { TelemetrySnapshot, TelemetryWindowKey } from "../telemetry/types";
import { useVisiblePolling } from "../telemetry/useVisiblePolling";
import { InfoTooltip, SectionHeading, SummaryCard } from "../ui/components";
import { TelemetryChart, useLaserIndicator } from "../ui/motion";
import { credentialPermissionLabel, credentialRoleLabel, formatDate } from "./utils";

export type TeamWorkspaceTab = "overview" | "remember-attempts" | "credentials" | "evidence-conflicts" | "settings";
const telemetryWindows = ["15m", "1h", "12h", "1d"] as const satisfies readonly TelemetryWindowKey[];
type TeamTelemetry = { teamID: string; window: TelemetryWindowKey; snapshot: TelemetrySnapshot | null };

export function TeamWorkspaceShell({ team, activeTab, children }: { team: Team; activeTab: TeamWorkspaceTab; children: ReactNode }) {
  const labels: Record<TeamWorkspaceTab, string> = { overview: "Overview", credentials: "Credentials", "remember-attempts": "Remember history", "evidence-conflicts":"Evidence conflicts", settings: "Team settings" };
  return <section className="team-workspace">
    <header className="team-workspace-header">
      <SectionHeading title={team.name} subtitle={labels[activeTab]} meta={<>
        <span className="status-pill neutral">Active team</span>
        <InfoTooltip key={team.id} label="Show full team name">
          <span className="team-workspace-full-name">{team.name}</span>
        </InfoTooltip>
      </>} />
    </header>
    <div className="team-workspace-body">{children}</div>
  </section>;
}

export function TeamOverviewPanel({
  api,
  team,
}: {
  api: ControlApi;
  team: Team;
}) {
  const [credentials, setCredentials] = useState<Credential[]>([]);
  const [credentialsFailed, setCredentialsFailed] = useState(false);
  const [metrics, setMetrics] = useState<Awaited<ReturnType<ControlApi["getMetrics"]>> | null>(null);
  const [metricsUnavailable, setMetricsUnavailable] = useState(false);

  const [loading, setLoading] = useState(false);
  const [metricsLoading, setMetricsLoading] = useState(false);
  const metricsRequestRef = useRef(0);
  const telemetryRequestRef = useRef(0);
  const [window, setWindow] = useState<TelemetryWindowKey>("1h");
  const [telemetry, setTelemetry] = useState<TeamTelemetry | null>(null);
  const rangeLaser = useLaserIndicator<HTMLDivElement>('[aria-pressed="true"]');

  useEffect(() => {
    let active = true;
    const controller = new AbortController();
    setLoading(true);
    setMetricsUnavailable(false);
    setCredentialsFailed(false);
    api.listTeamCredentials(team.id, controller.signal)
      .then((page) => {
        if (active) setCredentials(page.data);
      })
      .catch(() => {
        // A failed load is shown as unavailable, never as zero credentials.
        if (active) {
          setCredentials([]);
          setCredentialsFailed(true);
        }
      })
      .finally(() => {
        if (active) {
          setLoading(false);
        }
      });
    return () => {
      active = false;
      controller.abort();
    };
  }, [api, team.id]);

  useVisiblePolling(async (signal) => {
    const requestID = ++metricsRequestRef.current;
    setMetricsLoading(true);
    setMetricsUnavailable(false);
    try {
      setMetrics(await api.getMetrics({ team_id: team.id, window_minutes: 60 }, signal));
    } catch (error) {
      if (!isAbortError(error)) {
        setMetricsUnavailable(true);
      }
    } finally {
      if (metricsRequestRef.current === requestID) {
        setMetricsLoading(false);
      }
    }
  }, [api, team.id]);

  useVisiblePolling(async (signal) => {
    const requestID = ++telemetryRequestRef.current;
    try {
      // Only the request-rate chart is shown, so ask for that one series.
      const snapshot = await api.getTelemetry({ scope: "team", team_id: team.id, window, series: ["http_rps"] }, signal);
      if (requestID === telemetryRequestRef.current && !signal.aborted) setTelemetry({ teamID: team.id, window, snapshot });
    } catch (error) {
      if (requestID === telemetryRequestRef.current && !signal.aborted && !isAbortError(error)) {
        setTelemetry({ teamID: team.id, window, snapshot: null });
      }
    }
  }, [api, team.id, window]);

  const currentTelemetry = telemetry?.teamID === team.id && telemetry.window === window ? telemetry : null;
  const snapshot = currentTelemetry?.snapshot;
  const series = snapshot?.series.find(({ id }) => id === "http_rps");
  const metricsReady = metrics !== null && !metricsUnavailable;
  const metricsFailed = metricsUnavailable && !metricsLoading;
  const teamMetrics = metricsReady ? metrics.teams.find((item) => item.team_id === team.id) : undefined;
  const requests = metricsReady ? teamMetrics?.requests ?? metrics.system.requests : 0;
  const errors = metricsReady ? teamMetrics?.errors ?? metrics.system.errors : 0;
  const health = requests === 0 ? 100 : Math.max(0, 100 - (errors / requests) * 100);
  const dependencies = metricsReady ? metrics.dependencies : [];
  const degradedDependencies = dependencies.filter((dependency) => dependency.status !== "ok");
  const healthyDependencies = dependencies.filter((dependency) => dependency.status === "ok");
  const dependencyDetail = degradedDependencies.length > 0
    ? degradedDependencies.map((dependency) => `${dependency.name} · ${dependency.reason_code ?? dependency.status} · ${dependency.latency_ms === null || dependency.latency_ms === undefined ? "latency n/a" : `${Math.round(dependency.latency_ms)} ms`}`).join(", ")
    : metrics?.dependencies_checked_at ? `Observed ${formatDate(metrics.dependencies_checked_at)}` : "Operational";
  const managerCount = credentials.filter((credential) => credential.role === "manager").length;
  const readWriteCount = credentials.filter((credential) => credential.scopes?.includes("write")).length;
  const recentCredentials = [...credentials].sort((left, right) => right.created_at.localeCompare(left.created_at)).slice(0, 5);
  const requestValue = metricsReady ? compactNumber(requests) : loading || metricsLoading ? "..." : "n/a";
  const errorValue = metricsReady ? compactNumber(errors) : loading || metricsLoading ? "..." : "n/a";
  const healthValue = metricsReady ? `${health.toFixed(1)}%` : loading || metricsLoading ? "..." : "n/a";
  const healthDetail = loading || metricsLoading ? <span className="inline-loading">Loading</span> : metricsFailed ? "Metrics unavailable" : "Operational";
  const latencyValue = metricsReady ? `${Math.round(teamMetrics?.avg_latency_ms ?? metrics.system.avg_latency_ms)} ms` : "n/a";
  const maxLatencyValue = metricsReady ? `${Math.round(teamMetrics?.max_latency_ms ?? metrics.system.max_latency_ms)} ms` : "n/a";

  return (
    <div className="team-overview" aria-label="Team overview">
      <div className="summary-strip" aria-label="Summary">
        <SummaryCard label="Credentials" value={credentialsFailed ? "n/a" : credentials.length} detail={credentialsFailed ? "Credentials unavailable" : `${managerCount} managers`} tone={credentialsFailed ? "warning" : "neutral"} />
        <SummaryCard label="Requests" value={requestValue} detail="Last hour" tone={metricsFailed ? "warning" : "neutral"} />
        <SummaryCard label="Recall health" value={healthValue} detail={healthDetail} tone={metricsFailed ? "warning" : "neutral"} />
        <div className="health-stack" aria-label="Health summary">
          <HealthLine label="Healthy" value={metricsReady ? Math.max(0, dependencies.length - degradedDependencies.length) : "n/a"} tone={metricsFailed ? "warning" : "healthy"} live={healthyDependencies.length > 0} />
          <HealthLine label="Degraded" value={metricsReady ? degradedDependencies.length : "n/a"} tone={metricsFailed || degradedDependencies.length > 0 ? "warning" : "healthy"} />
          <HealthLine label="Errors" value={metricsReady ? errors : "n/a"} tone={errors > 0 ? "danger" : metricsFailed ? "warning" : "healthy"} />
        </div>
      </div>

      <section className="overview-panel" aria-label="Team telemetry">
        <SectionHeading title="Team telemetry" actions={<div ref={rangeLaser.containerRef} className="laser-range-group" role="group" aria-label="Telemetry window">
          {telemetryWindows.map((range) => <button key={range} type="button" aria-pressed={range === window} onClick={() => setWindow(range)}>{range}</button>)}
          <span ref={rangeLaser.indicatorRef} className="laser-indicator laser-horizontal" aria-hidden="true" hidden />
        </div>} />
        {!currentTelemetry ? <p className="form-meta" role="status">Loading telemetry</p>
          : !snapshot?.available || snapshot.status === "unavailable" ? <p className="banner warning" role="status">Telemetry unavailable</p>
          : <>
            {snapshot.status === "degraded" && <p className="banner warning" role="status">Telemetry degraded{snapshot.message ? ` · ${snapshot.message}` : ""}</p>}
            {series ? <TelemetryChart key={`${team.id}-${window}`} series={series} /> : <p className="form-meta" role="status">No samples recorded in this window.</p>}
          </>}
      </section>

      <div className="overview-grid">
        <section className="overview-panel" aria-label="Team activity">
          <SectionHeading title="Team Activity (1h)" meta={loading || metricsLoading ? <span className="inline-loading">Loading</span> : metricsFailed ? "metrics unavailable" : undefined} />
          <MetricRow icon={<Activity size={15} aria-hidden="true" />} label="HTTP requests" value={requestValue} trend={metricsReady ? requests > 0 ? "+ active" : "idle" : "unavailable"} tone={metricsFailed ? "warning" : "neutral"} />
          <MetricRow icon={<Activity size={15} aria-hidden="true" />} label="Errors" value={errorValue} trend={metricsReady ? errors > 0 ? "review" : "clear" : "unavailable"} tone={errors > 0 ? "danger" : metricsFailed ? "warning" : "neutral"} />
          <MetricRow icon={<Users size={15} aria-hidden="true" />} label="Writable credentials" value={credentialsFailed ? "n/a" : readWriteCount} trend={credentialsFailed ? "unavailable" : `${credentials.length} total`} tone={credentialsFailed ? "warning" : "neutral"} />
        </section>

        <section className="overview-panel" aria-label="Top signals">
          <SectionHeading title="Top Signals" />
          <MetricRow icon={<CheckCircle2 size={15} aria-hidden="true" />} label="Average latency" value={latencyValue} trend={metricsReady ? "p95 proxy" : "unavailable"} tone={metricsFailed ? "warning" : "neutral"} />
          <MetricRow icon={<CheckCircle2 size={15} aria-hidden="true" />} label="Max latency" value={maxLatencyValue} trend={metricsReady ? "last hour" : "unavailable"} tone={metricsFailed ? "warning" : "neutral"} />
          <MetricRow icon={<CheckCircle2 size={15} aria-hidden="true" />} label="Dependency checks" value={metricsReady ? `${healthyDependencies.length}/${dependencies.length}` : "n/a"} trend={metricsReady ? degradedDependencies.length ? dependencyDetail : "healthy" : "unavailable"} tone={metricsFailed || degradedDependencies.length ? "warning" : "neutral"} />
          <MetricRow icon={<CheckCircle2 size={15} aria-hidden="true" />} label="Credential freshness" value={credentialsFailed ? "n/a" : recentCredentials[0] ? formatDate(recentCredentials[0].created_at) : "No credentials"} trend={credentialsFailed ? "unavailable" : "latest"} tone={credentialsFailed ? "warning" : "neutral"} />
        </section>
      </div>

      <section className="overview-panel" aria-label="Recent alerts">
        <SectionHeading title="Recent Alerts" />
        <div className="mini-table">
          <MiniTableRow columns={["Time", "Severity", "Alert", "Scope", "Status"]} heading />
          {metricsFailed && <MiniTableRow columns={["Now", "Medium", "Metrics unavailable", "Team", "Open"]} />}
          {!metricsFailed && errors > 0 && <MiniTableRow columns={["Now", "High", "Request errors detected", "Team", "Open"]} />}
          {degradedDependencies.map((dependency) => (
            <MiniTableRow
              key={dependency.name}
              columns={["Now", "Medium", `${dependency.name} ${dependency.status}${dependency.reason_code ? ` · ${dependency.reason_code}` : ""}`, "Dependency", "Open"]}
            />
          ))}
          {!metricsFailed && errors === 0 && degradedDependencies.length === 0 && (
            <MiniTableRow columns={[formatDate(team.updated_at), "Low", "No active alerts", "Team", "Clear"]} />
          )}
        </div>
      </section>

      <section className="overview-panel" aria-label="Recent credential changes">
        <SectionHeading title="Recent Credential Changes" meta={credentialsFailed ? "unavailable" : credentials.length} />
        <div className="mini-table">
          <MiniTableRow columns={["Credential", "Permission", "Role", "Created"]} heading />
          {recentCredentials.length > 0 ? recentCredentials.map((credential) => (
            <MiniTableRow
              key={credential.id}
              columns={[
                credential.name,
                credentialPermissionLabel(credential.scopes),
                credentialRoleLabel(credential.role),
                formatDate(credential.created_at),
              ]}
            />
          )) : (
            <MiniTableRow columns={[credentialsFailed ? "Credentials unavailable" : "No credentials", "-", "-", "-"]} />
          )}
        </div>
      </section>
    </div>
  );
}

function HealthLine({
  label,
  value,
  tone,
  live = false,
}: {
  label: string;
  value: ReactNode;
  tone: "healthy" | "warning" | "danger";
  live?: boolean;
}) {
  return (
    <div className={`health-line ${tone}`}>
      <span className={live ? "dependency-radar" : undefined} aria-hidden="true" />
      <small>{label}</small>
      <strong>{value}</strong>
    </div>
  );
}

function MetricRow({
  icon,
  label,
  value,
  trend,
  tone = "neutral",
}: {
  icon: ReactNode;
  label: string;
  value: ReactNode;
  trend: string;
  tone?: "neutral" | "warning" | "danger";
}) {
  return (
    <div className={`metric-row ${tone}`}>
      <span className="metric-icon">{icon}</span>
      <span className="metric-label">{label}</span>
      <strong>{value}</strong>
      <small className="metric-detail">{trend}</small>
    </div>
  );
}

function MiniTableRow({ columns, heading = false }: { columns: ReactNode[]; heading?: boolean }) {
  return (
    <div
      className={heading ? "mini-table-row heading" : "mini-table-row"}
      style={{ "--mini-cols": columns.length } as CSSProperties}
    >
      {columns.map((column, index) => <span key={index}>{column}</span>)}
    </div>
  );
}

function compactNumber(value: number): string {
  return new Intl.NumberFormat("en", { notation: "compact", maximumFractionDigits: 1 }).format(value);
}

