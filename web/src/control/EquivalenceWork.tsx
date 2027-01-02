import { useEffect, useState } from "react";
import type { ControlApi } from "../api";
import type { EquivalenceWorkPage } from "../equivalence-maintenance-api-types";
import { Button } from "../ui/primitives/button";
import { formatDate, readError } from "./utils";

type Props = {
  api: ControlApi;
  state: string;
  observed: string;
  blocked: boolean;
  batches: number;
  diagnostics: (id: string, trigger: HTMLButtonElement) => void;
  retry: (run: string) => void;
};

export function EquivalenceWork({ api, state, observed, blocked, batches, diagnostics, retry }: Props) {
  const [offset, setOffset] = useState(0);
  const [page, setPage] = useState<EquivalenceWorkPage>();
  const [error, setError] = useState("");
  useEffect(() => {
    let current = true;
    setError("");
    setPage(undefined);
    api.listEquivalenceWork(offset, state).then(
      (value) => { if (current) setPage(value); },
      (err) => { if (current) setError(readError(err)); },
    );
    return () => { current = false; };
  }, [api, state, offset, observed]);

  const eligible = new Set(page?.items.flatMap((item) => item.run_id && item.state === "failed" ? [item.run_id] : []));
  return <section aria-label="Unresolved equivalence work" className="surface">
    <h3>Unresolved equivalence work</h3>
    {error ? <p role="alert">{error}</p> : !page ? <p role="status">Loading items…</p> :
      !page.items.length && <p>No unresolved items on this page.</p>}
    {page?.items.map((item) => <article key={[item.team_id, item.id].join(":")}>
      <h4>{item.state === "active" ? "In progress" : item.state === "pending" ? "Pending" : "Automatic processing stopped"} · {item.reason.replaceAll("_", " ")}</h4>
      {item.stored_state && <p>Counted as {item.stored_state} until this batch finishes.</p>}
      <p>{item.remedy}</p>
      {item.provider && <p>Last provider {item.provider} · {item.model}</p>}
      {item.batch_failure && <p>Batch-level problem · {item.batch_failure.replaceAll("_", " ")}</p>}
      {item.limit_failures?.map((over, index) => over.scope ? <p key={index}>
        Before dispatch · {over.scope === "request" ? "Request" : "Per-question (shared state plus question)"} input limit. Estimated {over.estimated} tokens, allowed {over.limit}.
      </p> : <p key={index}>
        HTTP 200 on exchange {over.exchange}. Estimated {over.estimated} input tokens, reported {over.reported}, allowed {over.limit}. The whole task was rejected. {over.affected ? "This item was in the rejected exchange." : "This exchange blocked sibling items."}
      </p>)}
      {item.retry_scope && <p>Eligible failures in this run · {Object.entries(item.retry_scope).map(([name, count]) => count + " " + name.replaceAll("_", " ")).join(", ")}</p>}
      <p>Team {item.team_id} · {item.id}</p>
      <p>{item.updated_at ? formatDate(item.updated_at) : "Time unknown"} · Provider contact {item.dispatch} · Assessments {item.attempts != null ? `${item.attempts} of 3` : "unknown"} · Batch attempts {item.batch_attempts ?? "unknown"}</p>
      <p>Batch {item.batch_id ?? "unknown"} · Run {item.run_id ?? "unknown. Retry unavailable without a verified run."}</p>
      {item.run_id && item.state !== "active" && <Button type="button" variant="outline" onClick={(event) => diagnostics(item.run_id!, event.currentTarget)}>View failure diagnostics</Button>}
    </article>)}
    <div className="button-row">
      <Button type="button" disabled={!offset} onClick={() => setOffset(offset - 25)}>Previous items</Button>
      <Button type="button" disabled={!page?.more} onClick={() => setOffset(offset + 25)}>Next items</Button>
    </div>
    {eligible.size > 0 && <p>Retry applies to all eligible failures in the selected run, up to {batches} batches. Provider charges may apply.</p>}
    {[...eligible].map((run) => <Button type="button" key={run} disabled={blocked} onClick={() => retry(run)}>Retry failed equivalence work for run {run}</Button>)}
  </section>;
}
