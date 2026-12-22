import { useState } from "react";
import type { ControlApi, SearchConvergence } from "../api";
import { useVisiblePolling } from "../telemetry/useVisiblePolling";
import { SectionHeading } from "../ui/components";
import { formatDate } from "./utils";

export function HeadingStatusPanel({ api }: { api: ControlApi }) {
  const [status, setStatus] = useState<SearchConvergence["headings"] | null>(null);
  useVisiblePolling(async (signal) => {
    try {
      const result = await api.getSearchConvergence(signal);
      if (!signal.aborted) setStatus(result.headings);
    } catch {
      if (!signal.aborted) setStatus(undefined);
    }
  }, [api]);

  return <section className="surface" aria-label="Search headings">
    <SectionHeading title="Search headings" />
    {status ? <>
      {status.discovered ? <p>Of the multi-part items, {status.completed} are complete, {status.remaining} remain, {status.skipped} were skipped and {status.failed} failed.</p> : <p>Discovering multi-part items. The remaining total is unknown.</p>}
      <p>{status.vectors} passage vectors saved · {status.retrying} items waiting to retry</p>
      <p className="form-meta">{status.last_run ? `Last run ${formatDate(status.last_run)}` : "Awaiting a completed pass"}</p>
      <p className="form-meta">{status.last_checked ? `Last checked ${formatDate(status.last_checked)}` : "No multi-part items checked yet"}</p>
    </> : <p>{status === null ? "Loading heading progress…" : "Heading progress unavailable"}</p>}
  </section>;
}
