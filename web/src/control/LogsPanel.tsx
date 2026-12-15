import { ResponsiveInspector } from "../ui/inspector";
import { Button } from "../ui/primitives/button";
import { Label } from "../ui/primitives/label";
import { NativeSelect, NativeSelectOption } from "../ui/primitives/native-select";
import { Input } from "../ui/primitives/input";
import { Table, TableHeader, TableRow, TableHead, TableBody, TableCell } from "../ui/primitives/table";
import { useEffect, useRef, useState } from "react";
import { ChevronRight, RefreshCw, Search, Settings2, SlidersHorizontal } from "lucide-react";
import { ApiError, ControlApi, OperationLog, OperationLogQuery, Team } from "../api";
import { LoadingState, SectionHeading } from "../ui/components";
import { formatDate, readError } from "./utils";

const SEVERITIES = ["", "TRACE", "DEBUG", "INFO", "WARN", "ERROR", "FATAL"];
const PAGE_SIZES = [25, 50, 100, 250, 500];
const DETAIL_KEYS = [
  "route",
  "remote_ip",
  "request_id",
  "correlation_id",
  "worker_kind",
  "submission_id",
  "reference_type",
  "reference_id",
  "stage",
  "reason_code",
  "failure_stage",
  "failure_reason_code",
  "failure_class",
  "validation_stage",
  "provider_status",
  "assessor_turns",
  "from",
  "to",
  "attempts",
  "max_attempts",
  "next_attempt_at",
  "provider_kind",
  "provider_found",
  "provider_enabled",
  "groups_from_userinfo",
  "group_count",
  "configured_group_claim_count",
  "id_token_claim_count",
  "userinfo_claim_count",
  "status",
  "latency",
  "delivery_stage",
];
const RAW_DUPLICATE_KEYS = new Set(["time", "timestamp", "level", "severity", "msg", "message"]);
const EMPTY_LOG_QUERY: OperationLogQuery = {};

type LogPage = Awaited<ReturnType<ControlApi["listOperationLogs"]>>;
export type LogReturn = { query: OperationLogQuery; minutes: number; draft: string; row: string; scroll: number };
const defaults: OperationLogQuery = { limit: 100, offset: 0, sort: "timestamp", direction: "desc" };

function windowBounds(minutes: number) {
  const now = Date.now();
  return minutes ? { from: new Date(now - minutes * 60000).toISOString(), to: new Date(now).toISOString() } : { from: undefined, to: undefined };
}

function highlight(text: string, keyword?: string) {
  if (!keyword) return text;
  const escaped = keyword.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  return text.split(new RegExp(`(${escaped})`, "iu")).map((part, index) => index % 2 ? <mark key={index}>{part}</mark> : part);
}

function historyQuery(log: OperationLog, invocation?: string): OperationLogQuery | null {
  const id = log.correlation_id;
  if (!id?.trim() || id.trim() !== id || new TextEncoder().encode(id).length > 128 || id.includes("\0")) return null;
  return { correlation_id: id, team_id: log.team_id || undefined, invocation_id: invocation };
}

function RequestHistory({ api, scope, teamName }: { api: ControlApi; scope: OperationLogQuery; teamName: (log: OperationLog) => string }) {
  const [page, setPage] = useState<LogPage>();
  const [error, setError] = useState("");
  const { correlation_id, invocation_id, team_id } = scope;
  useEffect(() => {
    const controller = new AbortController();
    api.listOperationLogs({ correlation_id, invocation_id, team_id, limit: 5, sort: "timestamp", direction: "desc", allow_persisted: true }, controller.signal)
      .then((data) => { if (!controller.signal.aborted) setPage(data); })
      .catch((cause) => { if (!controller.signal.aborted) setError(readError(cause)); });
    return () => controller.abort();
  }, [api, correlation_id, invocation_id, team_id]);
  return <section className="request-history"><h3>Request history · {team_id ? "This team" : "Service-wide"}</h3>
    {error ? <p role="alert">History unavailable. {error}</p> : !page ? <LoadingState compact label="Loading request history" /> : <>
      {page.recent_events_may_be_missing && <p className="banner warning">Recent events may be missing.</p>}
      <ol>{[...page.data].reverse().map((item) => <li key={item.id}><time>{formatDate(item.timestamp)}</time> {teamName(item)} · {item.message}</li>)}</ol>
      {!page.data.length && <p>No related events found.</p>}
      {page.pagination.total > page.data.length && <small>Latest {page.data.length} of {page.pagination.total} events</small>}
    </>}
  </section>;
}

export function LogsPanel({ api, teams, initialQuery = EMPTY_LOG_QUERY, restore, onScope, onRetention, canReturn }: {
  api: ControlApi; teams: Team[]; initialQuery?: OperationLogQuery; restore?: LogReturn;
  onScope?: (scope: OperationLogQuery, origin?: LogReturn) => void; onRetention?: () => void; canReturn?: boolean;
}) {
  const linked = Boolean(initialQuery.correlation_id || initialQuery.invocation_id || initialQuery.team_id || initialQuery.event || initialQuery.from || initialQuery.to);
  const [minutes, setMinutes] = useState(restore?.minutes ?? (linked ? 0 : 60));
  const [query, setQuery] = useState<OperationLogQuery>(() => restore?.query ?? { ...defaults, ...windowBounds(minutes), ...initialQuery });
  const [draft, setDraft] = useState(restore?.draft ?? initialQuery.message ?? "");
  const [page, setPage] = useState<LogPage>();
  const [error, setError] = useState("");
  const [timedOut, setTimedOut] = useState(false);
  const [filters, setFilters] = useState(false);
  const [correlation, setCorrelation] = useState("");
  const [selected, setSelected] = useState("");
  const sequence = useRef(0);
  const returnRow = useRef(restore);
  const lastSelected = useRef("");
  if (selected) lastSelected.current = selected;
  const pending = useRef<"first" | "last" | null>(null);
  const list = useRef<HTMLDivElement>(null);
  const search = useRef<HTMLInputElement>(null);
  const invalid = [...draft.trim()].length > 128 || draft.includes("\0");
  const logs = page?.data ?? [];
  const total = page?.pagination.total ?? 0;
  const offset = page?.pagination.offset ?? query.offset ?? 0;
  const limit = page?.pagination.limit ?? query.limit ?? 100;
  const index = logs.findIndex((item) => item.id === selected);
  const log = logs[index];
  const related = log && historyQuery(log, query.invocation_id);
  const names = new Map(teams.map((team) => [team.id, team.name]));
  const teamName = (item: OperationLog) => item.team_id ? names.get(item.team_id) ?? item.team_id : "System";
  const focusRow = (id: string) => (Array.from(list.current?.querySelectorAll<HTMLButtonElement>("[data-log]") ?? []).find((el) => el.dataset.log === id) ?? search.current)?.focus({ preventScroll: true });

  useEffect(() => {
    const id = ++sequence.current;
    const controller = new AbortController();
    setPage(undefined);
    setTimedOut(false);
    setError("");
    api.listOperationLogs({ ...query, allow_persisted: true }, controller.signal).then((result) => {
      if (id !== sequence.current || controller.signal.aborted) return;
      setPage(result);
      const move = pending.current;
      pending.current = null;
      setSelected((old) => move ? result.data[move === "first" ? 0 : result.data.length - 1]?.id ?? "" : result.data.some((item) => item.id === old) ? old : "");
    }).catch((cause) => {
      if (id !== sequence.current || controller.signal.aborted) return;
      pending.current = null;
      setSelected("");
      setTimedOut(cause instanceof ApiError && cause.reason_code === "operation_log_search_timeout");
      setError(cause instanceof ApiError && cause.reason_code === "operation_log_search_timeout" ? cause.remediation || "Choose a shorter time range." : readError(cause));
    });
    return () => controller.abort();
  }, [api, query]);

  useEffect(() => {
    const origin = returnRow.current;
    if (!page || !origin) return;
    returnRow.current = undefined;
    window.scrollTo(0, origin.scroll);
    focusRow(origin.row);
  }, [page]);

  function apply(change: OperationLogQuery, period = minutes) {
    setMinutes(period);
    const next = { ...query, ...windowBounds(period), ...change, offset: 0 };
    setQuery(next);
    if ("team_id" in change || "correlation_id" in change) onScope?.(next);
  }
  function clear() {
    setDraft("");
    setMinutes(60);
    setQuery({ ...defaults, ...windowBounds(60) });
    onScope?.({});
  }
  function step(delta: number) {
    if (logs[index + delta]) setSelected(logs[index + delta].id);
    else {
      pending.current = delta > 0 ? "first" : "last";
      setQuery({ ...query, offset: Math.max(0, offset + delta * limit) });
    }
  }
  const scoped = query.correlation_id || query.invocation_id;
  return <section className="surface log-workspace">
    <SectionHeading page title="Operation Logs" actions={<div className="button-row">
      {onRetention && <Button variant="outline" onClick={onRetention}><Settings2 />Log retention</Button>}
      <Button variant="ghost" size="icon" aria-label="Refresh logs" onClick={() => setQuery({ ...query, ...windowBounds(minutes) })}><RefreshCw /></Button>
    </div>} />
    {scoped && <div className="scope-bar">
      {canReturn && <Button variant="ghost" onClick={() => window.history.back()}>Back to results</Button>}
      <span>{query.team_id ? names.get(query.team_id) ?? query.team_id : "Service-wide"}{query.correlation_id && ` · Request ${query.correlation_id}`}{query.invocation_id && ` · Invocation ${query.invocation_id}`}</span>
      <Button variant="outline" onClick={clear}>All logs</Button></div>}
    <div className="severity-tabs" role="group" aria-label="Quick severity">
      {["", "ERROR", "WARN", "INFO"].map((level, i) => <button type="button" key={level} aria-pressed={(query.severity ?? "") === level} onClick={() => apply({ severity: level })}>{["All levels","Errors","Warnings","Info"][i]}</button>)}
      <NativeSelect aria-label="Severity" value={query.severity ?? ""} onChange={(e) => apply({ severity: e.target.value })}>
        {SEVERITIES.map((level) => <NativeSelectOption value={level} key={level}>{level || "All"}</NativeSelectOption>)}
      </NativeSelect>
    </div>
    <form className="log-search" role="search" onSubmit={(e) => { e.preventDefault(); if (!invalid) apply({ message: draft.trim() || undefined }); }}>
      <div className="workspace-input"><Search size={17} /><Input className="border-0 bg-transparent px-0 focus-visible:outline-none" type="search" aria-label="Search log messages" ref={search} autoComplete="off" value={draft} onChange={(e) => setDraft(e.target.value)} aria-invalid={invalid} placeholder="Message or error" /><Button type="submit" disabled={invalid}>Search</Button></div>
      <NativeSelect aria-label="Team" value={query.team_id ?? ""} onChange={(e) => apply({ team_id: e.target.value || undefined, correlation_id: undefined, invocation_id: undefined })}>
        <NativeSelectOption value="">All teams</NativeSelectOption>
        {query.team_id && !names.has(query.team_id) && <NativeSelectOption value={query.team_id}>{query.team_id}</NativeSelectOption>}
        {teams.map((t) => <NativeSelectOption key={t.id} value={t.id}>{t.name}</NativeSelectOption>)}
      </NativeSelect>
      <NativeSelect aria-label="Time range" value={minutes} onChange={(e) => apply({}, Number(e.target.value))}>
        <NativeSelectOption value={15}>Last 15 minutes</NativeSelectOption><NativeSelectOption value={60}>Last hour</NativeSelectOption><NativeSelectOption value={1440}>Last 24 hours</NativeSelectOption><NativeSelectOption value={0}>All retained logs</NativeSelectOption>
      </NativeSelect>
      <Button variant="outline" type="button" aria-label="Filters" onClick={() => { setCorrelation(query.correlation_id ?? ""); setFilters(true); }}><SlidersHorizontal /><span>Filters</span></Button>
    </form>
    {invalid && <p role="alert" className="field-error">Enter up to 128 characters without NUL.</p>}
    <ResponsiveInspector compact open={filters} title="Filter logs" onOpenChange={setFilters}>
      <form className="stack" onSubmit={(e) => { e.preventDefault(); apply({ correlation_id: correlation.trim() || undefined, invocation_id: correlation.trim() === query.correlation_id ? query.invocation_id : undefined }); setFilters(false); }}>
        <Label htmlFor="correlation">Correlation ID</Label><Input id="correlation" maxLength={128} value={correlation} onChange={(e) => setCorrelation(e.target.value)} />
        <Button type="submit">Apply filters</Button>
      </form>
    </ResponsiveInspector>
    <div className="result-tools"><span role="status">{page && `${total} ${total === 1 ? "event" : "events"}`}{query.message && ` for “${query.message}”`}</span>
      <NativeSelect aria-label="Sort logs" value={`${query.sort}-${query.direction}`} onChange={(e) => {
        const [sort, direction] = e.target.value.split("-") as [OperationLogQuery["sort"], OperationLogQuery["direction"]];
        apply({ sort, direction });
      }}>
        <NativeSelectOption value="timestamp-desc">Newest first</NativeSelectOption><NativeSelectOption value="timestamp-asc">Oldest first</NativeSelectOption>
        <NativeSelectOption value="severity-desc">Highest severity</NativeSelectOption><NativeSelectOption value="severity-asc">Lowest severity</NativeSelectOption>
      </NativeSelect>
    </div>
    {page?.recent_events_may_be_missing && <div className="banner warning" role="status">Recent events may be missing.</div>}
    {error ? <div className="banner error" role="alert">{error} {timedOut && minutes !== 15 && <Button onClick={() => apply({}, 15)}>Search last 15 minutes</Button>} <Button variant="outline" onClick={() => setQuery({ ...query })}>Retry</Button></div> :
      !page ? <LoadingState label="Loading logs" /> : !logs.length ? <div className="table-placeholder">No matching logs. <Button variant="ghost" onClick={clear}>Clear filters</Button></div> :
      <div className="table-wrap" ref={list}><Table className="data-table logs-table">
        <TableHeader><TableRow>{["Time", "Severity", "Message", "Source", "Team", ""].map((label) => <TableHead key={label}>{label}</TableHead>)}</TableRow></TableHeader>
        <TableBody>{logs.map((item) => {
          const summary = logSummary(item);
          return <TableRow key={item.id} data-current={item.id === selected} onClick={() => setSelected(item.id)}>
            <TableCell><time dateTime={item.timestamp} title={formatDate(item.timestamp)}>{formatDate(item.timestamp)}</time></TableCell>
            <TableCell><span className={severityClass(item.severity)}>{item.severity}</span></TableCell>
            <TableCell><strong>{highlight(item.message, query.message)}</strong><small>{highlight(item.error || httpLogTitle(item, item.attrs ?? {}) || summary.details.filter((part) => !part.startsWith("event=")).slice(0, 2).join(" · "), query.message)}</small></TableCell>
            <TableCell><code>{compactSource(item.source)}</code></TableCell><TableCell>{teamName(item)}</TableCell>
            <TableCell><Button variant="ghost" size="icon" data-log={item.id} aria-label={`Inspect log ${item.message}`} aria-haspopup="dialog"><ChevronRight /></Button></TableCell>
          </TableRow>;
        })}</TableBody>
      </Table></div>}
    {page && <div className="pagination-bar"><span className="form-meta">{logs.length ? offset + 1 : 0}-{logs.length ? offset + logs.length : 0} of {total}</span>
      <Label className="table-page-size">Rows<NativeSelect value={limit} onChange={(e) => apply({ limit: Number(e.target.value) })}>{PAGE_SIZES.map((n) => <NativeSelectOption key={n} value={n}>{n}</NativeSelectOption>)}</NativeSelect></Label>
      <Button variant="outline" disabled={!offset} onClick={() => setQuery({ ...query, offset: Math.max(0, offset - limit) })}>Previous</Button>
      <Button variant="outline" disabled={offset + limit >= total} onClick={() => setQuery({ ...query, offset: offset + limit })}>Next</Button>
    </div>}
    <ResponsiveInspector compact open={Boolean(selected)} title="Event details" onOpenChange={(open) => { if (!open) { pending.current = null; setSelected(""); } }}
      restoreFocus={() => { if (!document.querySelector('[role="dialog"][data-state="open"]')) focusRow(lastSelected.current); }}>
      {log ? <>
        {page?.recent_events_may_be_missing && <p className="banner warning">Recent events may be missing.</p>}
        <div className="result-tools"><span className={severityClass(log.severity)}>{log.severity}</span><time>{new Date(log.timestamp).toLocaleString(undefined, { timeZoneName: "short" })}</time></div>
        <h3>{logSummary(log).title}</h3>
        {related && <RequestHistory key={log.id} scope={related} api={api} teamName={teamName} />}
        <dl className="workspace-facts">{[["Team",teamName(log)],["Message", log.message],["Error", log.error],["Source",log.source],["Correlation ID",log.correlation_id],...Object.entries(log.attrs ?? {}).map(([key,value]) => [key,displayValue(value)])].map(([key,value],i) => value && <div key={i}><dt>{key}</dt><dd>{value}</dd></div>)}</dl>
        <details><summary>Raw log</summary><pre aria-label={`Raw log body ${log.message}`}>{JSON.stringify(rawLogRecord(log), null, 2)}</pre></details>
        <div className="drawer-footer"><Button variant="outline" disabled={offset + index <= 0} onClick={() => step(-1)}>Previous</Button><span>{offset + index + 1} of {total}</span><Button variant="outline" disabled={offset + index + 1 >= total} onClick={() => step(1)}>Next</Button>
          {related && !query.correlation_id && <Button onClick={() => {
            if (onScope) onScope(related, { query, minutes, draft, row: log.id, scroll: window.scrollY });
            else { setSelected(""); setMinutes(0); setDraft(""); setQuery({ ...defaults, ...related }); }
          }}>View related logs</Button>}
        </div>
      </> : <LoadingState label="Loading event" />}
    </ResponsiveInspector>
  </section>;
}

function severityClass(severity: string): string {
  switch (severity) {
    case "FATAL":
    case "ERROR":
      return "status-pill error";
    case "WARN":
      return "status-pill warning";
    case "DEBUG":
    case "TRACE":
      return "status-pill neutral";
    default:
      return "status-pill";
  }
}

function compactSource(source?: string): string {
  return source ? source.replace(/^.*\/dense-mem\//, "") : "Not recorded";
}

type LogSummary = {
  title: string;
  details: string[];
};

function logSummary(log: OperationLog): LogSummary {
  const attrs = log.attrs ?? {};
  const httpTitle = httpLogTitle(log, attrs);
  const title = log.error || httpTitle || eventLabel(log.message);
  const details = [
    log.message !== title ? `event=${log.message}` : "",
    ...DETAIL_KEYS.map((key) => detailForKey(key, attrs)),
    log.error && log.error !== title ? `error=${log.error}` : "",
  ].filter(Boolean) as string[];
  const uniqueDetails = uniqueStrings(details);
  const compactDetails = uniqueDetails.slice(0, 8);
  const nextAttempt = detailForKey("next_attempt_at", attrs);
  if (nextAttempt && !compactDetails.includes(nextAttempt)) {
    compactDetails[compactDetails.length - 1] = nextAttempt;
  }
  const remaining = uniqueDetails.length - compactDetails.length;
  if (remaining > 0) {
    compactDetails.push(`+${remaining} more`);
  }
  return { title, details: compactDetails };
}

function httpLogTitle(log: OperationLog, attrs: Record<string, unknown>): string {
  if (log.message !== "http_request" && log.message !== "control_http_request") {
    return "";
  }
  const method = stringValue(attrs.method);
  const uri = stringValue(attrs.uri) || stringValue(attrs.route);
  const status = stringValue(attrs.status);
  const latency = stringValue(attrs.latency);
  const parts = [method, uri, status && `status ${status}`, latency].filter(Boolean);
  return parts.length > 0 ? parts.join(" ") : eventLabel(log.message);
}

function detailForKey(key: string, attrs: Record<string, unknown>): string {
  const value = attrs[key];
  if (value === undefined || value === null || value === "") {
    return "";
  }
  return `${key}=${displayValue(value)}`;
}

function rawLogRecord(log: OperationLog): Record<string, unknown> {
  const attrs = log.attrs ?? {};
  const raw: Record<string, unknown> = {
    time: log.timestamp,
    level: log.severity,
    msg: log.message,
  };
  Object.entries(attrs).forEach(([key, value]) => {
    if (!RAW_DUPLICATE_KEYS.has(key)) {
      raw[key] = value;
    }
  });
  addRawField(raw, "id", log.id);
  addRawField(raw, "source", log.source);
  addRawField(raw, "team_id", log.team_id);
  addRawField(raw, "profile_id", log.profile_id);
  addRawField(raw, "correlation_id", log.correlation_id);
  addRawField(raw, "error", log.error);
  return raw;
}

function addRawField(raw: Record<string, unknown>, key: string, value: unknown) {
  if (value !== undefined && value !== null && value !== "") {
    raw[key] = value;
  }
}

function eventLabel(value: string): string {
  return value.replaceAll("_", " ");
}

function stringValue(value: unknown): string {
  if (typeof value === "string") {
    return value.trim();
  }
  if (typeof value === "number" || typeof value === "boolean") {
    return String(value);
  }
  return "";
}

function displayValue(value: unknown): string {
  if (Array.isArray(value)) {
    return `[${value.length}]`;
  }
  if (typeof value === "object" && value !== null) {
    return "{...}";
  }
  return stringValue(value);
}

function uniqueStrings(values: string[]): string[] {
  return [...new Set(values)];
}
