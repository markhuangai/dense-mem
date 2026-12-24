import { Button } from "../ui/primitives/button";
import { Table, TableHeader, TableRow, TableHead, TableBody, TableCell } from "../ui/primitives/table";
import { Label } from "../ui/primitives/label";
import { Input } from "../ui/primitives/input";
import { Textarea } from "../ui/primitives/textarea";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "../ui/primitives/sheet";
import { useCallback, useEffect, useRef, useState } from "react";
import { RefreshCw, X } from "lucide-react";
import type { ControlApi, TopicMaintenanceRunPage, TopicMaintenanceStatus } from "../api";
import { LoadingState, SectionHeading, UsageMeter } from "../ui/components";
import { formatDate, readError } from "./utils";
import { TopicWork } from "./TopicWork";
import { TopicFailureDiagnostics } from "./TopicFailureDiagnostics";

const TOPIC_MAINTENANCE_ACTIVE_POLL_MS = 10_000;
const TOPIC_MAINTENANCE_IDLE_POLL_MS = 60_000;

// Each status call runs whole-table aggregates, so poll quickly only while a
// run is open or work is leased.
function topicMaintenancePollInterval(status: TopicMaintenanceStatus | null): number {
  if (!status || status.active_work > 0) return TOPIC_MAINTENANCE_ACTIVE_POLL_MS;
  const latest = status.latest_run?.status;
  if (status.enabled && !status.paused && (latest === "pending" || latest === "running")) return TOPIC_MAINTENANCE_ACTIVE_POLL_MS;
  return TOPIC_MAINTENANCE_IDLE_POLL_MS;
}

export function TopicMaintenancePanel({ api, onStatus }: { api: ControlApi; onStatus?: (status: TopicMaintenanceStatus) => void }) {
  const [status, setStatus] = useState<TopicMaintenanceStatus | null>(null);
  const [runs, setRuns] = useState<TopicMaintenanceRunPage>({ runs: [] });
  const [batches, setBatches] = useState(1);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [refreshError, setRefreshError] = useState("");
  const [message, setMessage] = useState("");
  const [workStage, setWorkStage] = useState("");
  const [diagnosticRun, setDiagnosticRun] = useState("");
  const [retryKey, setRetryKey] = useState<{ intent: string; key: string } | null>(null);
  const [reassessTeam, setReassessTeam] = useState("");
  const [reassessEvidence, setReassessEvidence] = useState("");
  const diagnosticTrigger = useRef<HTMLButtonElement | null>(null);

  const [refreshing, setRefreshing] = useState(false);
  const [loadingMore, setLoadingMore] = useState(false);
  const historyLoad = useRef<Promise<void> | null>(null);
  const loadedPages = useRef(1);
  const currentRuns = useRef<TopicMaintenanceRunPage>({ runs: [] });

  const loadHistory = useCallback((more = false): Promise<void> => {
    if (historyLoad.current) return more ? historyLoad.current.then(() => loadHistory(true)) : historyLoad.current;
    if (more && !currentRuns.current.next_cursor) return Promise.resolve();
    if (more) setLoadingMore(true);
    else setRefreshing(true);
    const request = Promise.resolve().then(async () => {
      try {
        let nextRuns: TopicMaintenanceRunPage;
        if (more) {
          const page = await api.listTopicMaintenanceRuns(currentRuns.current.next_cursor);
          nextRuns = { runs: [...currentRuns.current.runs, ...page.runs], next_cursor: page.next_cursor };
          loadedPages.current += 1;
        } else {
          const [nextStatus, firstPage] = await Promise.all([api.getTopicMaintenanceStatus(), api.listTopicMaintenanceRuns()]);
          nextRuns = firstPage;
          for (let page = 1; page < loadedPages.current && nextRuns.next_cursor; page += 1) {
            const older = await api.listTopicMaintenanceRuns(nextRuns.next_cursor);
            nextRuns = { runs: [...nextRuns.runs, ...older.runs], next_cursor: older.next_cursor };
          }
          setStatus(nextStatus);
          onStatus?.(nextStatus);
        }
        nextRuns = { ...nextRuns, runs: [...new Map(nextRuns.runs.map((run) => [run.id, run])).values()] };
        currentRuns.current = nextRuns;
        setRuns(nextRuns);
        if (!more) setRefreshError("");
      } catch (err) {
        setRefreshError(readError(err));
      }
    }).finally(() => {
      historyLoad.current = null;
      if (more) setLoadingMore(false);
      else setRefreshing(false);
    });
    historyLoad.current = request;
    return request;
  }, [api, onStatus]);
  const refresh = useCallback(() => loadHistory(), [loadHistory]);

  const pollInterval = topicMaintenancePollInterval(status);

  // Polling pauses while the page is hidden and resumes with an immediate
  // refresh when it becomes visible again.
  useEffect(() => {
    void refresh();
    const refreshVisible = () => {
      if (!document.hidden) void refresh();
    };
    document.addEventListener("visibilitychange", refreshVisible);
    return () => document.removeEventListener("visibilitychange", refreshVisible);
  }, [refresh]);

  // A separate effect, so a cadence change does not trigger an extra fetch.
  useEffect(() => {
    const timer = window.setInterval(() => {
      if (!document.hidden) void refresh();
    }, pollInterval);
    return () => window.clearInterval(timer);
  }, [refresh, pollInterval]);

  async function command(action: "run" | "pause" | "resume", runId?: string) {
    const intent = `${action}:${runId ?? ""}:${batches}`;
    const key = retryKey?.intent === intent ? retryKey.key
      : globalThis.crypto?.randomUUID?.() ?? `${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`;
    setRetryKey({ intent, key });
    setBusy(true);
    setError("");
    setMessage("");
    try {
      const run = action === "run"
        ? await api.runTopicMaintenance(key, batches, runId)
        : await api.pauseTopicMaintenance(key, action === "pause");
      setMessage(action === "run" ? `Run ${run.id.slice(0, 8)} accepted · ${run.status}` : action === "pause" ? "Maintenance paused; dispatched work will finish." : "Maintenance resumed.");
      setRetryKey(null);
      await historyLoad.current;
      await refresh();
    } catch (err) {
      setError(readError(err));
    } finally {
      setBusy(false);
    }
  }

  async function loadMore() {
    await loadHistory(true);
  }

  async function reassess() {
    if (!validReassessment || busy || !status?.enabled || status.paused || status.configuration_error) return;
    const evidenceIds = reassessEvidence.split(/[\s,]+/).filter(Boolean);
    const intent = `reassess:${reassessTeam.trim()}:${evidenceIds.join(",")}`;
    const key = retryKey?.intent === intent ? retryKey.key
      : globalThis.crypto?.randomUUID?.() ?? `${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`;
    setRetryKey({ intent, key });
    setBusy(true);
    setError("");
    setMessage("");
    try {
      const run = await api.reassessUncategorizedEvidence(reassessTeam.trim(), key, evidenceIds);
      setMessage(`Reassessment ${run.id.slice(0, 8)} accepted · ${run.status}`);
      setRetryKey(null);
      await historyLoad.current;
      await refresh();
    } catch (err) {
      setError(readError(err));
    } finally {
      setBusy(false);
    }
  }

  const windowState = status?.window;
  const oldestAge = status?.oldest_pending_at ? Math.max(0, Math.floor((Date.now() - Date.parse(status.oldest_pending_at)) / 60000)) : null;
  const evidenceIds = reassessEvidence.split(/[\s,]+/).filter(Boolean);
  const validUUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
  const validReassessment = validUUID.test(reassessTeam.trim()) && evidenceIds.length > 0 && evidenceIds.length <= 20
    && evidenceIds.every((id) => validUUID.test(id)) && new Set(evidenceIds.map((id) => id.toLowerCase())).size === evidenceIds.length;

  function workCount(stage: string, count: number, kind = "unresolved") {
    const state = kind === "unresolved" ? (stage === "consolidation" ? "blocked" : "failed") : kind === "ambiguous" ? "ambiguous" : "pending";
    const selection = stage + ":" + state;
    return count ? <Button type="button" variant="outline" aria-label={`Inspect ${count} ${kind} ${stage.replaceAll("_", " ")} items`}
      aria-expanded={workStage === selection} onClick={() => setWorkStage(workStage === selection ? "" : selection)}>{count.toLocaleString()}</Button> : "0";
  }

  return <div className="topic-operations">
    <section className="surface topic-coverage" aria-label="Topic assignment coverage">
      <SectionHeading title="Topic assignment coverage" actions={<div className="button-row">
        {status && <span className={`status-pill ${status.paused || !status.enabled ? "neutral" : "success"}`}>{status.paused ? "Paused" : status.enabled ? "Enabled" : "Disabled"}</span>}
        <Button variant="ghost" size="icon" className="icon-button" type="button" aria-label="Refresh topic coverage" disabled={refreshing || loadingMore} onClick={() => void refresh()}><RefreshCw size={16} aria-hidden="true" /></Button>
      </div>} />
      {error && <div className="banner error" role="alert">{error}</div>}
      {refreshError && <div className="banner error" role="alert">{refreshError}</div>}
      {message && <div className="banner neutral" role="status">{message}</div>}
      {status?.configuration_error && <div className="banner warning" role="alert">Configure a model context window large enough for requests, responses, and retries. Model processing is blocked until capacity is configured.</div>}
      {!status ? <LoadingState label="Loading topic coverage" compact /> : <>
        <UsageMeter label="Assigned / eligible" value={status.counts.organized} limit={status.counts.eligible} detail={status.counts.eligible ? "Of discovered eligible records" : "No eligible records discovered"} />
        <dl className="summary-grid">
          <div><dt>Pending</dt><dd>{workCount("assignment", status.counts.pending, "pending")}</dd></div>
          <div><dt>Failed</dt><dd>{workCount("assignment", status.counts.failed)}</dd></div>
          <div><dt>Uncategorized</dt><dd>{(status.counts.uncategorized ?? 0).toLocaleString()}</dd></div>
          <div><dt>Ambiguous</dt><dd>{workCount("assignment", status.counts.ambiguous, "ambiguous")}</dd></div>
          {status.communities && <>
            <div><dt>Placed Topics</dt><dd>{status.communities.placed.toLocaleString()}</dd></div>
            <div><dt>Standalone Topics</dt><dd>{status.communities.standalone.toLocaleString()}</dd></div>
            <div><dt>Pending Topic placement</dt><dd>{workCount("community", status.communities.pending, "pending")}</dd></div>
            <div><dt>Failed Topic placement</dt><dd>{workCount("community", status.communities.failed)}</dd></div>
          </>}
          {status.equivalence && <>
            <div><dt>Pending equivalence</dt><dd>{workCount("equivalence", status.equivalence.pending, "pending")}</dd></div>
            <div><dt>Failed equivalence</dt><dd>{workCount("equivalence", status.equivalence.failed)}</dd></div>
          </>}
          <div><dt>Ready for a maintenance turn</dt><dd>{status.runnable == null ? "Unknown" : status.runnable ? "Yes" : "No"}</dd></div>
          <div><dt>Active work</dt><dd>{status.active_work.toLocaleString()}</dd></div>
          {status.work && <>
            <div><dt>Missing Topic vectors</dt><dd>{workCount("topic_embedding", status.work.missing_vectors, "missing")}</dd></div>
            <div><dt>Failed vectors</dt><dd>{workCount("topic_embedding", status.work.failed_vectors)}</dd></div>
            <div><dt>Pending seeds and repaired pairs</dt><dd>{workCount("consolidation", status.work.pending_seeds + (status.work.ready_pairs ?? 0), "pending")}</dd></div>
            <div><dt>Active consolidation pairs</dt><dd>{status.work.active_pairs ?? 0}</dd></div>
            <div><dt>Failed or waiting pairs</dt><dd>{workCount("consolidation", status.work.failed_pairs + status.work.waiting_pairs)}</dd></div>
            <div><dt>Delayed retries</dt><dd>{status.work.delayed ?? 0}</dd></div>
          </>}
          <div><dt>Unfinished attempts</dt><dd>{status.usage.unreconciled_attempts.toLocaleString()}</dd></div>
          <div><dt>Oldest pending</dt><dd>{oldestAge === null ? "none" : `${oldestAge} min`}</dd></div>
          <div><dt>Last progress</dt><dd className="summary-date">{status.last_successful_progress ? formatDate(status.last_successful_progress) : "none"}</dd></div>
        </dl>
        <div className="button-row"><span className={`status-pill ${status.coverage_complete ? "success" : "warning"}`}>{status.coverage_complete ? "Coverage complete" : "Coverage incomplete"}</span><span className="status-pill neutral">{status.discovery_complete ? "Discovery complete" : "Discovery in progress"}</span></div>
        {!status.discovery_complete && <p className="banner warning">Eligible counts cover discovered records while the remaining corpus is scanned.</p>}
        <p className="form-meta">Snapshot {formatDate(status.observed_at)}</p>
      </>}
    </section>
    {status && <>
      {workStage && <TopicWork key={workStage} api={api} stage={workStage.split(":")[0]} state={workStage.split(":")[1]} observed={status.observed_at} batches={batches}
        blocked={busy || loadingMore || Boolean(refreshError) || !windowState || !status.enabled || status.paused || Boolean(status.configuration_error) || !Number.isInteger(batches) || batches < 1 || batches > 100}
        diagnostics={(id, trigger) => { diagnosticTrigger.current = trigger; setDiagnosticRun(id); }}
        retry={(run) => void command("run", run)} />}
      <section className="surface topic-window" aria-label="Current topic window">
        <SectionHeading title="Current window" subtitle={windowState ? `${formatDate(windowState.starts_at)} – ${formatDate(windowState.ends_at)}` : "No maintenance window has opened."} />
        {windowState && <>
          <div className="window-policy"><span>{windowState.policy.model}</span><span>{windowState.policy.cadence_hours} hours</span><span>{windowState.policy.max_concurrency} concurrent assessment{windowState.policy.max_concurrency === 1 ? "" : "s"}</span></div>
          <p className="form-meta">Current per-team default: {windowState.policy.team_max_concurrency ?? 1} · Effective ceiling: {Math.min(windowState.policy.team_max_concurrency ?? 1, windowState.policy.max_concurrency)} · Team overrides: {windowState.policy.team_concurrency_overrides?.length ?? 0}. Projection turns share these work slots.</p>
          <dl className="summary-grid">
            <div><dt>Model context window</dt><dd>{windowState.policy.context_window_tokens.toLocaleString()} tokens per call</dd></div>
            <div><dt>Reported input tokens</dt><dd>{windowState.usage.reported_input_tokens.toLocaleString()}</dd></div>
            <div><dt>Reported output tokens</dt><dd>{windowState.usage.reported_output_tokens.toLocaleString()}</dd></div>
            <div><dt>Usage unavailable</dt><dd>{windowState.usage.unavailable_usage_attempts.toLocaleString()} attempts</dd></div>
            <div><dt>Partial usage</dt><dd>{windowState.usage.partial_usage_attempts.toLocaleString()} attempts</dd></div>
          </dl>
          {windowState.stages?.map(stage => <p key={stage.stage}>{stage.stage.replaceAll("_", " ")} · {stage.calls} calls ({stage.vector_calls ?? 0} vector) · {stage.logical ?? "unknown"} assessments · {stage.skipped ?? "unknown"} without a call · {stage.held ?? "unknown"} held · {stage.failed ?? "unknown"} failed · {stage.input} input · {stage.output} output</p>)}
          <p className="form-meta">Reported token totals exclude unavailable usage.</p>
        </>}
        <div className="pending-policy"><h3>Pending policy</h3><dl>
          <div><dt>Topic schedule</dt><dd>{status.pending_policy.cadence_hours} hours from {status.pending_policy.start_time_local} ({status.pending_policy.timezone})</dd></div>
          <div><dt>Processing</dt><dd>{status.pending_policy.model} · {status.pending_policy.max_concurrency} concurrent assessment{status.pending_policy.max_concurrency === 1 ? "" : "s"}</dd></div>
          <div><dt>Team concurrency</dt><dd>Default {status.pending_policy.team_max_concurrency ?? 1} · {status.pending_policy.team_concurrency_overrides?.length ?? 0} overrides · effective ceiling {Math.min(status.pending_policy.team_max_concurrency ?? 1, status.pending_policy.max_concurrency)} at the next window</dd></div>
          <div><dt>Model context window</dt><dd>{status.pending_policy.context_window_tokens ? `${status.pending_policy.context_window_tokens.toLocaleString()} tokens per call` : "Not configured"}</dd></div>
        </dl></div>
      </section>
      <section className="surface topic-manual" aria-label="Manual topic maintenance">
        <SectionHeading title="Run Topic maintenance now" subtitle="Manual runs and retries share the configured work capacity." />
        <div className="button-row"><Label htmlFor="topic-batches">Maximum batches</Label><Input id="topic-batches" type="number" min="1" max="100" value={batches} onChange={(event) => setBatches(Number(event.target.value))} />
          <Button variant="default" className="primary-button" type="button" disabled={busy || !status.enabled || status.paused || Boolean(status.configuration_error) || !Number.isInteger(batches) || batches < 1 || batches > 100} onClick={() => void command("run")}>Run bounded Topic maintenance</Button>
          <Button variant="outline" className="secondary-button" type="button" disabled={busy} onClick={() => void command(status.paused ? "resume" : "pause")}>{status.paused ? "Resume Topic maintenance" : "Pause Topic maintenance"}</Button>
        </div>
        <form className="topic-reassess" onSubmit={(event) => { event.preventDefault(); void reassess(); }}>
          <h3>Reassess uncategorized Evidence</h3>
          <Label htmlFor="topic-reassess-team">Team ID</Label>
          <Input id="topic-reassess-team" value={reassessTeam} onChange={(event) => setReassessTeam(event.target.value)} />
          <Label htmlFor="topic-reassess-evidence">Evidence IDs</Label>
          <Textarea id="topic-reassess-evidence" value={reassessEvidence} onChange={(event) => setReassessEvidence(event.target.value)} aria-describedby="topic-reassess-help" />
          <p className="form-meta" id="topic-reassess-help">Enter up to 20 uncategorized Evidence IDs, separated by commas or new lines.</p>
          <Button variant="outline" type="submit" disabled={busy || !status.enabled || status.paused || Boolean(status.configuration_error) || !validReassessment}>Reassess selected Evidence for Topics</Button>
        </form>
      </section>
      <section className="surface topic-usage" aria-label="Topic maintenance usage">
        <SectionHeading title="Recorded model usage" subtitle="Cumulative across recorded windows. Includes recorded vector calls. Missing usage is unknown." />
        <p>{status.usage.reported_input_tokens.toLocaleString()} reported input tokens · {status.usage.reported_output_tokens.toLocaleString()} reported output tokens</p>
        <p className="form-meta">Usage unavailable for {status.usage.unavailable_usage_attempts.toLocaleString()} attempts; partial usage for {status.usage.partial_usage_attempts.toLocaleString()} attempts. Historical budget-era attempts with unavailable usage: {status.historical_usage.unavailable_usage_attempts.toLocaleString()}.</p>
      </section>
      <section className="surface topic-history" aria-label="Topic maintenance runs">
        <SectionHeading title="Recent runs" subtitle="Recorded processing outcomes and historical allowance grants." />
        <div className="table-wrap"><Table className="data-table"><TableHeader><TableRow><TableHead>Run</TableHead><TableHead>Kind</TableHead><TableHead>Status</TableHead><TableHead>Batches / historical tokens</TableHead><TableHead>Reason</TableHead><TableHead>Action</TableHead></TableRow></TableHeader><TableBody>
          {runs.runs.map((run) => <TableRow key={run.id} className={diagnosticRun === run.id ? "selected-row" : undefined}>
            <TableCell title={run.id}>{run.id.slice(0, 8)}{run.stages?.map((stage) => <p className="form-meta" key={stage.stage}>
              {stage.stage.replaceAll("_", " ")} · {stage.calls} calls · {stage.input} reported input · {stage.output} reported output · {stage.missing} without usage · {stage.logical ?? "unknown"} assessments · {stage.skipped ?? "unknown"} without a call · {stage.held ?? "unknown"} held · {stage.failed ?? "unknown"} failed
            </p>)}</TableCell><TableCell>{run.kind === "allowance" ? "Historical allowance" : run.kind}</TableCell><TableCell><span className={`status-pill ${run.status === "completed" ? "success" : run.status === "failed" ? "error" : run.retryable ? "warning" : "neutral"}`}>{run.status}</span></TableCell><TableCell>{run.kind === "allowance" ? `${(run.input_tokens ?? 0).toLocaleString()} input / ${(run.output_tokens ?? 0).toLocaleString()} output` : `${run.completed_batches}${run.max_batches ? ` / ${run.max_batches}` : ""}`}</TableCell><TableCell>{run.failure_code ?? "—"}</TableCell>
            <TableCell>
              {run.retryable && <p className="form-meta">
                Eligible now · {Object.entries(run.retry_scope ?? {}).map(([stage, count]) => count + " " + stage.replaceAll("_", " ")).join(", ") || "scope unavailable"}.
                {" "}Up to {batches} {batches === 1 ? "batch" : "batches"}. Provider charges may apply.
              </p>}
              <div className="button-row">{run.retryable && <Button variant="outline" type="button" disabled={busy || loadingMore || Boolean(refreshError) || !windowState || !status.enabled || status.paused || Boolean(status.configuration_error) || !Number.isInteger(batches) || batches < 1 || batches > 100} onClick={() => void command("run", run.id)}>Retry failed Topic work</Button>}{(run.retryable || run.failure_code || run.status === "failed") && <Button variant="outline" type="button" onClick={(event) => {
              diagnosticTrigger.current = event.currentTarget;
              setDiagnosticRun(run.id);
            }}>View failure diagnostics</Button>}</div></TableCell>
          </TableRow>)}
        </TableBody></Table></div>
        {!runs.runs.length && <p className="form-meta">No maintenance runs recorded.</p>}
        {runs.next_cursor && <Button variant="outline" type="button" disabled={refreshing || loadingMore || busy} onClick={() => void loadMore()}>Load older runs</Button>}
      </section>
      <Sheet open={Boolean(diagnosticRun)} onOpenChange={(open) => { if (!open) setDiagnosticRun(""); }}>
        <SheetContent className="contextual-sheet topic-diagnostics-sheet w-[min(760px,calc(100vw-24px))] overflow-auto sm:max-w-none" showCloseButton={false} onCloseAutoFocus={(event) => {
          event.preventDefault();
          diagnosticTrigger.current?.focus();
          diagnosticTrigger.current = null;
        }}>
          <SheetHeader>
            <div className="inspector-head">
              <SheetTitle>Failure diagnostics{diagnosticRun ? ` · ${diagnosticRun.slice(0, 8)}` : ""}</SheetTitle>
              <Button variant="ghost" size="icon" type="button" aria-label="Close failure diagnostics" onClick={() => setDiagnosticRun("")}>
                <X size={16} aria-hidden="true" />
              </Button>
            </div>
            <SheetDescription className="sr-only">Captured failure metadata and provider exchanges for the selected topic maintenance run.</SheetDescription>
          </SheetHeader>
          <div className="contextual-sheet-body">
            {diagnosticRun && <TopicFailureDiagnostics api={api} runId={diagnosticRun} key={diagnosticRun} />}
          </div>
        </SheetContent>
      </Sheet>
    </>}
  </div>;
}
