import { useEffect, useState } from "react";
import type { ControlApi } from "../api";
import type { TopicWorkPage } from "../topic-maintenance-api-types";
import { Button } from "../ui/primitives/button";
import { formatDate, readError } from "./utils";

type Props = {
  api: ControlApi;
  stage: string;
  state: string;
  observed: string;
  blocked: boolean;
  batches: number;
  diagnostics: (id: string, trigger: HTMLButtonElement) => void;
  retry: (run: string) => void;
};

export function TopicWork({ api, stage, state, observed, blocked, batches, diagnostics, retry }: Props) {
  const [offset, setOffset] = useState(0);
  const [page, setPage] = useState<TopicWorkPage>();
  const [error, setError] = useState("");
  useEffect(() => {
    let current = true;
    setError("");
    setPage(undefined);
    api.listTopicWork(stage, offset, state).then(
      (value) => { if (current) setPage(value); },
      (err) => { if (current) setError(readError(err)); },
    );
    return () => { current = false; };
  }, [api, stage, state, offset, observed]);

  const eligible = new Set(page?.items.flatMap((item) => item.run_id && item.state === "failed" ? [item.run_id] : []));
  return <section aria-label="Unresolved Topic work" className="surface">
    <h3>Unresolved work · {stage.replaceAll("_", " ")}</h3>
    {error ? <p role="alert">{error}</p> : !page ? <p role="status">Loading items…</p> :
      !page.items.length && <p>No unresolved items on this page.</p>}
    {page?.items.map((item) => <article key={[item.team_id, item.id, item.peer].join(":")}>
      <h4>{item.state === "ambiguous" ? "Ambiguous" : item.state === "active" ? "In progress" : item.state === "pending" ? "Pending" : item.state === "waiting" ? "Waiting for assignment" : item.next_at ? "Retry scheduled" : "Automatic processing stopped"} · {item.reason.replaceAll("_", " ")}</h4>
      {item.stored_state && <p>Counted as {item.stored_state} until this batch finishes.</p>}
      <p>{item.remedy}</p>
      {item.provider && <p>Last provider {item.provider} · {item.model}</p>}
      {item.embedding && <p>Embedding contract {item.embedding.id} · {item.embedding.model} · {item.embedding.dimensions} dimensions</p>}
      {item.batch_failure && <p>Batch-level problem · {item.batch_failure.replaceAll("_", " ")}</p>}
      {item.conflict_parent && <p>Rejected parent Topic · {item.conflict_parent}</p>}
      {item.blocker && !item.next_at && <p>Current prerequisite · {item.blocker.replaceAll("_", " ")}</p>}
      {item.limit_failures?.map((over, index) => over.scope ? <p key={index}>
        Before dispatch · {over.scope === "request" ? "Request" : "Per-question (shared state plus question)"} input limit. Estimated {over.estimated} tokens, allowed {over.limit}.
      </p> : <p key={index}>
        HTTP 200 on exchange {over.exchange}. Estimated {over.estimated} input tokens, reported {over.reported}, allowed {over.limit}. The whole task was rejected. {over.affected ? "This item was in the rejected exchange." : "This exchange blocked sibling items."}
      </p>)}
      {item.retry_scope && <p>Eligible failures in this run · {Object.entries(item.retry_scope).map(([name, count]) => count + " " + name.replaceAll("_", " ")).join(", ")}</p>}
      {item.next_at && Date.parse(item.next_at) <= Date.parse(observed) && <p>Retry due. {item.blocker ? item.blocker.replaceAll("_", " ") : "Awaiting admission."}</p>}
      {item.next_at && <p>Eligible no earlier than {formatDate(item.next_at)}, subject to maintenance windows and capacity.</p>}
      <p>Team {item.team_id} · {item.id}{item.peer && <> and {item.peer}</>}</p>
      <p>{item.updated_at ? formatDate(item.updated_at) : "Time unknown"} · Provider contact {item.dispatch} · Assessments {item.attempts != null ? `${item.attempts} of 3` : "unknown"} · Batch attempts {item.batch_attempts ?? "unknown"}</p>
      {item.dependency && <p>Assignment {item.dependency} · {item.dependency_run ?
        <Button type="button" variant="outline" onClick={(event) => diagnostics(item.dependency_run!, event.currentTarget)}>View assignment {item.dependency} in failed run {item.dependency_run}</Button>
        : "No failed run available"}</p>}
      <p>Batch {item.batch_id ?? "unknown"} · Run {item.run_id ?? "unknown. Retry unavailable without a verified run."}</p>
      {item.run_id && item.state !== "active" && <Button type="button" variant="outline" onClick={(event) => diagnostics(item.run_id!, event.currentTarget)}>View failure diagnostics</Button>}
    </article>)}
    <div className="button-row">
      <Button type="button" disabled={!offset} onClick={() => setOffset(offset - 25)}>Previous items</Button>
      <Button type="button" disabled={!page?.more} onClick={() => setOffset(offset + 25)}>Next items</Button>
    </div>
    {eligible.size > 0 && <p>Retry applies to all eligible stages in the selected run, up to {batches} batches. Provider charges may apply.</p>}
    {[...eligible].map((run) => <Button type="button" key={run} disabled={blocked} onClick={() => retry(run)}>Retry failed Topic work for run {run}</Button>)}
  </section>;
}
