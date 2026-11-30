import { Button } from "../ui/primitives/button";
import { useRef, useState } from "react";
import { RefreshCw, Search } from "lucide-react";
import { ControlApi, SearchConvergence } from "../api";
import { isAbortError } from "../http";
import { useVisiblePolling } from "../telemetry/useVisiblePolling";
import { LoadingState, SectionHeading, SummaryCard } from "../ui/components";
import { formatDate, readError } from "./utils";

// Each poll reads every search document, and drift changes slowly.
const SEARCH_CONVERGENCE_POLL_MS = 5 * 60_000;

export function SearchConvergencePanel({ api }: { api: ControlApi }) {
  const [snapshot, setSnapshot] = useState<SearchConvergence | null>(null);
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(false);
  const requestRef = useRef(0);

  const load = useVisiblePolling(async (signal) => {
    const request = ++requestRef.current;
    setLoading(true);
    setError("");
    try {
      const next = await api.getSearchConvergence(signal);
      if (request === requestRef.current) setSnapshot(next);
    } catch (err) {
      if (request === requestRef.current && !isAbortError(err)) setError(readError(err));
    } finally {
      if (request === requestRef.current) setLoading(false);
    }
  }, [api], SEARCH_CONVERGENCE_POLL_MS);

  if (!snapshot && loading) {
    return <LoadingState label="Loading search convergence" />;
  }

  return (
    <section className="surface" aria-label="Search convergence">
      <SectionHeading
        title={
          <span className="inline-flex items-center gap-2">
            <Search size={18} aria-hidden="true" /> Search convergence
          </span>
        }
        actions={
          <div className="button-row">
            {snapshot?.observed_at && (
              <span className="form-meta">
                Observed {formatDate(snapshot.observed_at)}
              </span>
            )}
            <Button variant="ghost" size="icon"
              className="icon-button"
              type="button"
              aria-label="Refresh search convergence"
              onClick={() => void load()}
              disabled={loading}
            >
              <RefreshCw size={16} aria-hidden="true" />
            </Button>
          </div>
        }
      />
      {error && (
        <div className="banner error" role="alert">
          {error}
        </div>
      )}
      {snapshot && (
        <>
          <div
            className="summary-strip"
            aria-label="Search convergence summary"
          >
            <SummaryCard
              label="Status"
              value={snapshot.status.replaceAll("_", " ")}
              detail="Canonical documents"
              tone={snapshot.status === "converged" ? "neutral" : "warning"}
            />
            <SummaryCard
              label="Expected"
              value={snapshot.expected_documents}
              detail="Canonical sources"
            />
            <SummaryCard
              label="Current"
              value={snapshot.current_documents}
              detail="Active-contract vectors"
            />
            <SummaryCard
              label="Drifted"
              value={snapshot.drifted_documents}
              detail={`${snapshot.affected_team_count} affected teams`}
              tone={snapshot.drifted_documents > 0 ? "warning" : "neutral"}
            />
          </div>
          <p className="form-meta">
            Convergence compares canonical documents with active-contract
            vectors. Drift repair is bounded and document-fenced.
          </p>
          {snapshot.contract && (
            <p className="form-meta">
              {snapshot.contract.provider} · {snapshot.contract.model} ·{" "}
              {snapshot.contract.dimensions} dimensions · index generation{" "}
              {snapshot.contract.index_generation}
            </p>
          )}
          <section
            className="overview-panel"
            aria-label="Document drift classes"
          >
            <SectionHeading
              title="Document drift"
              meta={
                snapshot.oldest_drift_age_seconds > 0
                  ? `Oldest ${Math.floor(snapshot.oldest_drift_age_seconds)} seconds`
                  : "No outstanding drift"
              }
            />
            <div className="mini-table">
              {snapshot.drift_classes.map((drift) => (
                <div className="mini-table-row" key={drift.class}>
                  <span>{drift.class.replaceAll("_", " ")}</span>
                  <strong>{drift.count}</strong>
                </div>
              ))}
            </div>
          </section>
          {snapshot.latest_run && (
            <section
              className="overview-panel"
              aria-label="Latest reconciliation run"
            >
              <SectionHeading title="Latest reconciliation run" />
              <div className="mini-table">
                <div className="mini-table-row">
                  <span>Status</span>
                  <strong>{snapshot.latest_run.status}</strong>
                </div>
                <div className="mini-table-row">
                  <span>Local run date</span>
                  <strong>{snapshot.latest_run.local_run_date}</strong>
                </div>
                <div className="mini-table-row">
                  <span>Selected / embedded</span>
                  <strong>
                    {snapshot.latest_run.selected_count} /{" "}
                    {snapshot.latest_run.embedded_count}
                  </strong>
                </div>
                <div className="mini-table-row">
                  <span>Updated / remaining drift</span>
                  <strong>
                    {snapshot.latest_run.updated_count} /{" "}
                    {snapshot.latest_run.drifted_count}
                  </strong>
                </div>
                {snapshot.latest_run.last_error && (
                  <div className="mini-table-row">
                    <span>Last error</span>
                    <strong>{snapshot.latest_run.last_error}</strong>
                  </div>
                )}
              </div>
            </section>
          )}
        </>
      )}
    </section>
  );
}
