import { useEffect, useRef, useState, type ReactNode } from "react";
import { ApiError, ControlApi, type Team, type TransferFinding, type TransferHistoryEntry, type TransferHostCheck, type TransferJob, type TransferPairing, type TransferPairingRequest, type TransferPrivacyOperation, type TransferReview, type TransferSearch } from "../api";
import { FieldRow, SectionHeading, writeClipboardText } from "../ui/components";
import { useConfirmation } from "../ui/confirmation";
import { Button } from "../ui/primitives/button";
import { Input } from "../ui/primitives/input";
import { Label } from "../ui/primitives/label";
import { Textarea } from "../ui/primitives/textarea";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../ui/primitives/table";
import { isAbortError } from "../http";
import { formatDate, readError } from "./utils";

const phaseLabels: Record<string, string> = {
  awaiting_source_approval: "Waiting for A to approve the pause", review_required: "Compatibility review required",
  snapshotting: "Preparing the source snapshot", downloading: "Downloading verified parts", validating: "Checking the complete copy",
  awaiting_rebuild_approval: "Search rebuild needs approval", rebuilding: "Rebuilding search", preparing: "Preparing for handoff",
  awaiting_handoff: "Waiting for A to confirm handoff", released: "A is inactive; B is activating", completed: "Transfer complete",
  aborted: "Cancelled before handoff", interrupted: "Connection interrupted", needs_attention: "Operator attention required",
};

const rebuildWarning = "If you approve a rebuild, any included private text leaves B for its embedding provider. Search rankings may change. Cancellation cannot recall disclosed text or reverse charges already incurred.";

function transferError(error: unknown) {
  const status = error instanceof ApiError ? error.status : undefined;
  const id = error instanceof ApiError ? error.correlation_id : undefined;
  const reference = id && /^[A-Za-z0-9-]+$/.test(id) ? ` Correlation ID ${id}.` : "";
  let guidance = "Check the transfer status before trying again.";
  if (status === 401 || status === 403) guidance = "Sign in again and verify administrator access on this host.";
  if (status === 409) guidance = "Refresh the transfer status and review the current decision before retrying.";
  if (status === 422 || status === 413) guidance = "Check the submitted fields and request size before retrying.";
  if (status === 429) guidance = "Wait for the rate limit to reset, then check the transfer status.";
  const message = readError(error);
  return `${message}${/[.!?]$/.test(message) ? "" : "."} ${guidance}${reference}`;
}

export function TeamTransferPanel({ api, teams }: { api: ControlApi; teams: Team[] }) {
  const confirm = useConfirmation();
  const [mode, setMode] = useState<"import" | "allow" | "jobs">("import");
  const [sourceBase, setSourceBase] = useState("");
  const [pairing, setPairing] = useState<TransferPairing | null>(null);
  const [host, setHost] = useState<TransferHostCheck | null>(null);
  const [sourceMatches, setSourceMatches] = useState(false);
  const [choice, setChoice] = useState("");
  const [destinationName, setDestinationName] = useState("");
  const [review, setReview] = useState<TransferReview | null>(null);
  const [compatibilityAccepted, setCompatibilityAccepted] = useState(false);
  const [scopeAccepted, setScopeAccepted] = useState(false);
  const [warnings, setWarnings] = useState<string[]>([]);
  const [pairingText, setPairingText] = useState("");
  const [approvedTeams, setApprovedTeams] = useState<string[]>([]);
  const [destinationMatches, setDestinationMatches] = useState(false);
  const [custodyAccepted, setCustodyAccepted] = useState(false);
  const [allowed, setAllowed] = useState<TransferPairing | null>(null);
  const [jobPage, setJobPage] = useState<TransferJob[] | null>(null);
  const [jobOffset, setJobOffset] = useState(0);
  const jobs = jobPage?.slice(0, transferPageSize) ?? [];
  const moreJobs = (jobPage?.length ?? 0) > transferPageSize;
  const jobRevision = useRef(0);
  const [jobID, setJobID] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [statusError, setStatusError] = useState("");
  const [message, setMessage] = useState("");
  const [now, setNow] = useState(Date.now());
  const request = useRef(0);
  const controller = useRef<AbortController | null>(null);
  const confirmationID = useRef("");

  useEffect(() => {
    const timer = window.setInterval(() => setNow(Date.now()), 1000);
    return () => { window.clearInterval(timer); request.current += 1; controller.current?.abort(); };
  }, []);

  useEffect(() => {
    const abort = new AbortController();
    let inFlight = false;
    async function refresh() {
      if (inFlight) return;
      inFlight = true;
      const revision = jobRevision.current;
      try {
        const next = await api.listTeamTransfers(transferPageSize + 1, jobOffset, abort.signal);
        if (!abort.signal.aborted && revision === jobRevision.current) {
          setJobPage(next);
          setJobID((id) => next.slice(0, transferPageSize).some((item) => item.id === id) ? id : "");
          setStatusError("");
        }
      } catch (err) {
        if (!abort.signal.aborted && revision === jobRevision.current && !isAbortError(err)) setStatusError(transferError(err));
      } finally { inFlight = false; }
    }
    void refresh();
    const timer = window.setInterval(() => void refresh(), 3000);
    return () => { abort.abort(); window.clearInterval(timer); };
  }, [api, jobOffset]);

  function clearAcceptance() { setCompatibilityAccepted(false); setScopeAccepted(false); setWarnings([]); }
  function invalidateReview() {
    request.current += 1; controller.current?.abort(); setBusy(false);
    setReview(null); clearAcceptance(); confirmationID.current = ""; setError(""); setMessage("");
  }
  function changeSource(value: string) {
    invalidateReview(); setSourceBase(value); setPairing(null); setHost(null); setSourceMatches(false); setChoice(""); setDestinationName("");
  }

  async function run<T>(work: (signal: AbortSignal) => Promise<T>, accept: (value: T) => void) {
    controller.current?.abort();
    const abort = new AbortController(); controller.current = abort;
    const current = ++request.current;
    setBusy(true); setError(""); setMessage("");
    try {
      const value = await work(abort.signal);
      if (request.current === current && !abort.signal.aborted) accept(value);
    } catch (err) {
      if (request.current === current && !isAbortError(err)) {
        setError(transferError(err));
        if (err instanceof ApiError && err.status === 409) { setReview(null); clearAcceptance(); confirmationID.current = ""; }
      }
    } finally { if (request.current === current) setBusy(false); }
  }

  function changeJobPage(offset: number) {
    jobRevision.current += 1;
    setJobOffset(offset); setJobPage(null); setJobID("");
    setError(""); setStatusError(""); setMessage("");
  }
  function upsertJob(job: TransferJob) {
    jobRevision.current += 1;
    if (jobPage && jobs.some((item) => item.id === job.id)) {
      setJobPage(jobPage.map((item) => item.id === job.id ? job : item));
    } else {
      setJobOffset(0);
      setJobPage([job, ...(jobOffset === 0 ? jobs : [])]);
    }
    setJobID(job.id);
  }
  function checkTeam() {
    if (!pairing || !choice || !destinationName.trim()) return;
    setReview(null); clearAcceptance(); confirmationID.current = "";
    void run((signal) => api.previewTeamTransfer(pairing.request.id, choice, destinationName.trim(), signal), (next) => {
      setReview(next); confirmationID.current = crypto.randomUUID();
    });
  }

  async function startImport() {
    if (!review || !canConfirm) return;
    const accepted = await confirm({ title: `Import ${review.inventory.team_name}?`,
      description: `Move the complete team into “${review.destination_name}” on this host, including private memories and eligible API keys. A must separately approve the pause and handoff and will retain an inactive copy.`,
      confirmLabel: "Confirm and start import" });
    if (!accepted) return;
    void run((signal) => api.confirmTeamTransfer({ review_id: review.id, version: review.version, operation_id: confirmationID.current,
      compatibility_accepted: compatibilityAccepted, scope_accepted: scopeAccepted, warnings }, signal), (job) => {
      upsertJob(job); setReview(null); clearAcceptance(); setMode("jobs");
      setMessage("Import confirmed. A remains available until its operator approves the pause.");
    });
  }

  async function jobAction(action: "pause" | "release" | "rebuild" | "resume" | "renew" | "cancel", job: TransferJob) {
    const reopen = sourceNeedsReopening(job);
    const labels = { pause: "Approve pause", release: "Confirm handoff", rebuild: "Rebuild search", resume: "Resume", renew: "Renew authorization", cancel: reopen ? "Reopen source team" : "Cancel transfer" };
    const descriptions = {
      pause: `Pause only “${job.review.inventory.team_name}” on A, drain its writers and recheck this exact review. The team stays paused until cancellation or handoff.`,
      release: `Keep “${job.review.inventory.team_name}” inactive on A and authorize B to activate “${job.review.destination_name}”. This decision cannot reopen A.`,
      rebuild: `Send the reviewed documents to ${job.rebuild_review?.search.provider} using ${job.rebuild_review?.search.model}. ${rebuildWarning} ${rebuildImpact(job.rebuild_review)} Estimated cost is ${searchCost(job.rebuild_review?.search)}. Check any uncertain charges before approving another attempt.`,
      resume: "Resume this existing confirmed move from its verified checkpoint. A remains paused. Pending approvals still apply.",
      renew: "Renew access for the same peers and unchanged snapshot. This does not approve changed compatibility, a search rebuild or handoff.",
      cancel: reopen ? `Reopen “${job.review.inventory.team_name}” on A after the snapshot was invalidated. The transfer stays cancelled. Privacy restrictions and holds remain in effect.` :
        job.direction === "source" ? "Record an abort on A before handoff and reopen the source team. Retained staging remains governed by holds and verified disposal." : "Stop importing on B without approving further provider work. A stays paused until its operator records cancellation. Staging remains governed by holds and verified disposal.",
    };
    if (!await confirm({ title: `${labels[action]}?`, description: descriptions[action], confirmLabel: labels[action], destructive: action === "release" || action === "cancel" })) return;
    void run((signal) => api.teamTransferAction(action, job.id, action === "rebuild" ? job.rebuild_review?.version : ["pause", "release"].includes(action) ? job.review.version : undefined, signal), upsertJob);
  }

  const pasted = parsePairingRequest(pairingText);
  const requiredWarnings = review?.findings.filter((finding) => finding.level === "warning") ?? [];
  const expired = review ? now >= Date.parse(review.expires_at) : false;
  const canConfirm = Boolean(review && !expired && ["compatible", "needs_acknowledgement"].includes(review.status) &&
    compatibilityAccepted && scopeAccepted && requiredWarnings.every((finding) => warnings.includes(finding.code)) && !busy);
  const selectedJob = jobs.find((job) => job.id === jobID);

  return <section aria-label="Team transfers" className="min-w-0 space-y-6 [overflow-wrap:anywhere]">
    <SectionHeading title="Team transfers" subtitle="Move a complete team between independently managed hosts. Both control portals stay private." />
    <div className="flex flex-wrap gap-2" aria-label="Transfer views">
      <Button variant={mode === "import" ? "default" : "outline"} onClick={() => setMode("import")}>Import from another host</Button>
      <Button variant={mode === "allow" ? "default" : "outline"} onClick={() => setMode("allow")}>Allow preview</Button>
      <Button variant={mode === "jobs" ? "default" : "outline"} onClick={() => setMode("jobs")}>Transfers ({jobPage ? `${jobOffset + jobs.length}${moreJobs ? "+" : ""}` : "…"})</Button>
    </div>
    {error && <p role="alert" className="break-words">{error}</p>}
    {message && <p role="status">{message}</p>}
    {mode === "import" && <div className="space-y-5">
      <p>Use this host as B. The receiving administrators become custodians of the team's private data. Review checks and the complete scope before creating a job.</p>
      <FieldRow label="Source HTTPS service base" htmlFor="transfer-source-base"><Input id="transfer-source-base" type="url" placeholder="https://source.example/memory" value={sourceBase} onChange={(event) => changeSource(event.target.value)} /></FieldRow>
      <p className="form-meta">Use A's regular HTTPS service, including its mount prefix. Its ingress must forward the transfer route without a login challenge.</p>
      <Button disabled={busy || !sourceBase.trim() || Boolean(pairing)} onClick={() => void run((signal) => api.connectTeamTransfer(sourceBase.trim(), signal), setPairing)}>Connect to source</Button>
      {pairing && <section aria-label="Public pairing request" className="space-y-3">
        <FieldRow label="Public pairing request for A" htmlFor="transfer-public-pairing"><Textarea id="transfer-public-pairing" readOnly value={JSON.stringify(pairing.request, null, 2)} /></FieldRow>
        <Button variant="outline" onClick={(event) => void writeClipboardText(JSON.stringify(pairing.request), event.currentTarget.parentElement).then((copied) => copied ? setMessage("Public pairing request copied.") : setError("Copy failed. Select and copy the public pairing request."))}>Copy public pairing request</Button>
        <p>B fingerprint: <code className="break-all">{pairing.request.destination.fingerprint}</code></p>
        <p>Pairing request expires {formatDate(pairing.request.expires_at)}. Sign in on A, choose Allow preview and compare this fingerprint.</p>
        <Button disabled={busy} onClick={() => { setHost(null); setSourceMatches(false); setChoice(""); invalidateReview(); void run((signal) => api.checkTeamTransferHost(pairing.request.id, signal), setHost); }}>Check source connection</Button>
        <Button variant="outline" disabled={busy} onClick={() => void run((signal) => api.revokeTeamTransferPairing(pairing.request.id, signal), () => { invalidateReview(); setPairing(null); setHost(null); setChoice(""); setMessage("Preview discarded and its authorization revoked. No import job was created."); })}>Discard preview</Button>
      </section>}
      {host && <section aria-label="Host compatibility" className="space-y-3">
        <h3>Host compatibility</h3><p>Protocol: {host.protocol}</p><p>A fingerprint: <code className="break-all">{host.identity.fingerprint}</code></p>
        <Findings findings={host.findings} />
        {!pairing?.verified && <><CheckField checked={sourceMatches} onChange={setSourceMatches}>I compared A's fingerprint with A's authenticated control portal.</CheckField>
          <Button disabled={busy || !sourceMatches || host.findings.some((finding) => finding.level === "blocked")} onClick={() => pairing && void run((signal) => api.pinTeamTransferSource(pairing.request.id, host.identity, signal), (checked) => { setHost(checked); setPairing({ ...pairing, verified: true, source: checked.identity }); setChoice(""); })}>Verify source identity</Button></>}
      </section>}
      {pairing?.verified && host && !host.findings.some((finding) => finding.level === "blocked") && <section aria-label="Select a team to transfer" className="space-y-3">
        <FieldRow label="Source team" htmlFor="transfer-team"><select id="transfer-team" className="min-w-0 w-full" value={choice} disabled={busy} onChange={(event) => { invalidateReview(); setChoice(event.target.value); setDestinationName(host.choices.find((item) => item.reference === event.target.value)?.name ?? ""); }}>
          <option value="">Choose a team…</option>{host.choices.map((item) => <option key={item.reference} value={item.reference}>{item.name}</option>)}
        </select></FieldRow>
        {!host.choices.length && <p>A has approved no teams for preview. Ask its operator to authorize the intended team.</p>}
        <FieldRow label="Destination team name" htmlFor="transfer-destination-name"><Input id="transfer-destination-name" value={destinationName} maxLength={100} disabled={busy || !choice} onChange={(event) => { invalidateReview(); setDestinationName(event.target.value); }} /></FieldRow>
        <Button disabled={busy || !choice || !destinationName.trim()} onClick={checkTeam}>Check compatibility</Button>
      </section>}
      {review && <section aria-label="Transfer review" className="space-y-4">
        <TransferScope review={review} />
        <p>Review expires {formatDate(review.expires_at)}.{expired && " This review has expired. Check compatibility again."}</p>
        {review.status !== "blocked" && <fieldset disabled={busy || expired} className="min-w-0 space-y-3">
          <legend>Accept this review</legend>
          <CheckField checked={compatibilityAccepted} onChange={setCompatibilityAccepted}>I accept the displayed compatibility result.</CheckField>
          {requiredWarnings.map((finding) => <CheckField key={finding.code} checked={warnings.includes(finding.code)} onChange={(checked) => setWarnings((current) => checked ? [...current, finding.code] : current.filter((code) => code !== finding.code))}>I acknowledge: {finding.message}</CheckField>)}
          <CheckField checked={scopeAccepted} onChange={setScopeAccepted}>I confirm the complete move into “{review.destination_name}”, including private data, permissions and eligible keys, with the listed exclusions.</CheckField>
        </fieldset>}
        <Button disabled={!canConfirm} onClick={() => void startImport()}>Confirm and start import</Button>
        <Button variant="outline" disabled={busy} onClick={() => { invalidateReview(); setMessage("Review discarded. No import job was created."); }}>Back to selection</Button>
      </section>}
    </div>}
    {mode === "allow" && <div className="space-y-4">
      <p>Use this host as A. Authorize only preview here. B's administrators will become custodians if you later approve the move. This action does not pause a team.</p>
      <FieldRow label="Public pairing request from B" htmlFor="transfer-pasted-pairing"><Textarea id="transfer-pasted-pairing" value={pairingText} maxLength={16384} onChange={(event) => { setPairingText(event.target.value); setDestinationMatches(false); setCustodyAccepted(false); setApprovedTeams([]); setAllowed(null); }} /></FieldRow>
      {pasted && <><p>Expected source: {String(pasted.source_base)}</p><p>B fingerprint: <code className="break-all">{String(pasted.destination?.fingerprint ?? "")}</code></p><p>Expires {formatDate(pasted.expires_at)}</p></>}
      <fieldset disabled={busy} className="min-w-0"><legend>Teams B may preview</legend>{teams.map((team) => <CheckField key={team.id} checked={approvedTeams.includes(team.id)} onChange={(checked) => setApprovedTeams((current) => checked ? [...current, team.id] : current.filter((id) => id !== team.id))}>{team.name}</CheckField>)}</fieldset>
      <CheckField checked={destinationMatches} onChange={setDestinationMatches}>I compared B's fingerprint with B's authenticated control portal.</CheckField>
      <CheckField checked={custodyAccepted} onChange={setCustodyAccepted}>I understand that B's administrators will receive the complete selected team, including private data, only after further approvals.</CheckField>
      <Button disabled={busy || !pasted || now >= Date.parse(pasted.expires_at) || !destinationMatches || !custodyAccepted || Boolean(allowed)} onClick={() => pasted && void run((signal) => api.allowTeamTransferPreview(pasted, approvedTeams, signal), setAllowed)}>Authorize preview only</Button>
      {allowed && <section aria-label="Preview authorization"><p>Preview authorized for {allowed.choices.length} team(s). A remains available.</p><p>A fingerprint: <code className="break-all">{allowed.source?.fingerprint}</code></p><p>Compare this fingerprint on B, then select a team and check compatibility there.</p><Button variant="outline" disabled={busy} onClick={() => void run((signal) => api.revokeTeamTransferPairing(allowed.request.id, signal), () => { setAllowed(null); setDestinationMatches(false); setCustodyAccepted(false); setMessage("Preview authorization revoked."); })}>Revoke preview authorization</Button></section>}
    </div>}
    {mode === "jobs" && <div className="space-y-4">
      <p>Approved jobs continue with both portals closed. Verified progress comes from the servers. A remains paused during recovery.</p>
      {statusError && <p role="alert" className="break-words">Status unavailable: {statusError}</p>}
      {(jobOffset > 0 || moreJobs) && <nav aria-label="Transfer pages" className="flex flex-wrap items-center gap-2">
        <Button variant="outline" disabled={busy || jobOffset === 0} onClick={() => changeJobPage(jobOffset - transferPageSize)}>Previous transfers</Button>
        <span>Page {jobOffset / transferPageSize + 1}</span>
        <Button variant="outline" disabled={busy || !moreJobs || jobOffset >= 500000} onClick={() => changeJobPage(jobOffset + transferPageSize)}>Next transfers</Button>
      </nav>}
      <FieldRow label="Transfer" htmlFor="transfer-job"><select id="transfer-job" className="min-w-0 w-full" value={jobID} disabled={busy} onChange={(event) => { setJobID(event.target.value); setError(""); setMessage(""); }}><option value="">Choose a transfer…</option>{jobs.map((job) => <option value={job.id} key={job.id}>{job.review.inventory.team_name} → {job.review.destination_name} ({job.direction})</option>)}</select></FieldRow>
      {!jobPage && !statusError && <p>Loading transfers…</p>}
      {jobPage && !jobs.length && !statusError && <p>{jobOffset ? "No transfers on this page." : "No confirmed transfers."}</p>}
      {selectedJob && <section aria-label="Transfer progress" className="space-y-4">
        <h3>{phaseLabels[selectedJob.phase] ?? selectedJob.phase}</h3>
        <p>Job: <code>{selectedJob.id}</code></p>
        <progress aria-label="Verified transfer bytes" max={Math.max(1, selectedJob.review.inventory.bytes)} value={selectedJob.verified_bytes} />
        <p>{selectedJob.verified_parts} verified parts · {bytes(selectedJob.verified_bytes)} verified · {selectedJob.attempts} consecutive retries</p>
        {selectedJob.last_reason && <p>Reason: {selectedJob.last_reason}</p>}
        {selectedJob.next_attempt_at && <p>Next retry: {formatDate(selectedJob.next_attempt_at)}</p>}
        <p>Download authorization expires {formatDate(selectedJob.expires_at)}. Unprepared staging may be retired after 24 hours without progress. Prepared copies wait for A's durable decision.</p>
        <TransferScope review={selectedJob.review} />
        {selectedJob.rebuild_review && <section aria-label="Search rebuild review" className="space-y-2">
          <h4>Rebuild search using B's provider</h4>
          <p>{selectedJob.rebuild_review.search.provider} / {selectedJob.rebuild_review.search.model} / {selectedJob.rebuild_review.search.dimensions} dimensions.</p>
          <SearchEstimate search={selectedJob.rebuild_review.search} unpricedReason={selectedJob.rebuild_review.unpriced_reason} />
          {selectedJob.rebuild_review.contract_changed && <p>{rebuildImpact(selectedJob.rebuild_review)}</p>}
          {selectedJob.rebuild_review.unknown_batches > 0 && <p>{selectedJob.rebuild_review.unknown_batches} batches have uncertain charges. Review the provider's billing before authorizing another attempt.</p>}
        </section>}
        {sourceNeedsReopening(selectedJob) && <p>The snapshot was invalidated and A remains paused. Review privacy operations before reopening the team.</p>}
        <div className="flex flex-wrap gap-2">
          {selectedJob.direction === "source" && selectedJob.phase === "awaiting_source_approval" && <Button disabled={busy} onClick={() => void jobAction("pause", selectedJob)}>Approve pause</Button>}
          {selectedJob.direction === "source" && selectedJob.phase === "awaiting_handoff" && <Button disabled={busy} onClick={() => void jobAction("release", selectedJob)}>Confirm handoff</Button>}
          {selectedJob.direction === "destination" && selectedJob.phase === "awaiting_rebuild_approval" && <><Button disabled={busy || !selectedJob.rebuild_review} onClick={() => void jobAction("rebuild", selectedJob)}>Rebuild search</Button>{!selectedJob.prepared && <Button variant="outline" disabled={busy} onClick={() => void jobAction("cancel", selectedJob)}>Decline rebuild</Button>}</>}
          {selectedJob.phase === "interrupted" && <Button disabled={busy} onClick={() => void jobAction("resume", selectedJob)}>Resume</Button>}
          {selectedJob.direction === "destination" && ["awaiting_rebuild_approval", "needs_attention", "interrupted"].includes(selectedJob.phase) && (selectedJob.rebuild_review || (selectedJob.phase === "needs_attention" && selectedJob.last_reason === "review_changed")) && <Button variant="outline" disabled={busy} onClick={() => void run((signal) => api.refreshTeamTransferRebuildReview(selectedJob.id, signal), (next) => { upsertJob(next); setMessage("Search review refreshed. Review the provider, private disclosure, cost and uncertain charges before approving any further provider work."); })}>Refresh search rebuild review</Button>}
          {!["completed", "aborted"].includes(selectedJob.phase) && <Button variant="outline" disabled={busy} onClick={() => void jobAction("renew", selectedJob)}>Renew authorization</Button>}
          {selectedJob.direction === "source" && !["released", "completed", "aborted"].includes(selectedJob.phase) && <Button variant="outline" disabled={busy} onClick={() => void jobAction("cancel", selectedJob)}>Cancel transfer</Button>}
          {sourceNeedsReopening(selectedJob) && <Button variant="outline" disabled={busy} onClick={() => void jobAction("cancel", selectedJob)}>Reopen source team</Button>}
          {selectedJob.direction === "destination" && selectedJob.phase === "review_required" && <Button disabled={busy} onClick={() => void run((signal) => api.refreshTeamTransferReview(selectedJob.id, signal), (next) => { setReview(next); clearAcceptance(); confirmationID.current = crypto.randomUUID(); setMode("import"); setMessage("Review the changed terms for the same paused move. Confirmation updates the existing job."); })}>Refresh compatibility review</Button>}
          {selectedJob.direction === "destination" && !selectedJob.prepared && !["awaiting_handoff", "released", "completed", "aborted", "needs_attention"].includes(selectedJob.phase) && <Button variant="outline" disabled={busy} onClick={() => void jobAction("cancel", selectedJob)}>Stop importing</Button>}
        </div>
        {selectedJob.direction === "destination" && selectedJob.prepared && !["completed", "aborted"].includes(selectedJob.phase) && <p>This import is prepared for handoff. Cancel on A before handoff, or continue recovery on B after release.</p>}
        {selectedJob.phase === "review_required" && <p>The team stays paused. Refresh compatibility for this same move and confirm the new scope, or cancel on A. Resume cannot approve changed terms.</p>}
        {selectedJob.phase === "completed" && <p>Point clients at B's server URL. Eligible keys keep their permissions. Sign in and grant OAuth consent again. Complete disabled SSO setup on B. A retains an inactive copy; copy holds and coordinated erasure still apply.</p>}
        <TransferPrivacy key={`privacy-${selectedJob.id}`} api={api} job={selectedJob} busy={busy} run={run} />
        {selectedJob.direction === "destination" && selectedJob.activated &&
          <ImportedHistory key={selectedJob.id} api={api} job={selectedJob} busy={busy} run={run} />}
      </section>}
    </div>}
  </section>;
}

type TransferDetailsProps = {
  api: ControlApi;
  job: TransferJob;
  busy: boolean;
  run: <T>(work: (signal: AbortSignal) => Promise<T>, accept: (value: T) => void) => Promise<void>;
};

const transferPageSize = 20;

function ImportedHistory({ api, job, busy, run }: TransferDetailsProps) {
  const [page, setPage] = useState<{ entries: TransferHistoryEntry[]; offset: number } | null>(null);

  function load(offset: number) {
    void run((signal) => api.getTeamTransferHistory(job.id, transferPageSize + 1, offset, signal),
      (entries) => setPage({ entries, offset }));
  }

  return <section aria-label="Imported history" className="space-y-3">
    <h4>Imported history</h4>
    <p>These events occurred on A before the move. B shows only source event metadata, with private content omitted.</p>
    {!page && <Button variant="outline" disabled={busy} onClick={() => load(0)}>View imported history</Button>}
    {page && <>
      {page.entries.length === 0 ? <p>No imported events on this page.</p> :
        <Table aria-label="Events recorded on A">
          <TableHeader><TableRow><TableHead>Source event</TableHead><TableHead>Operation</TableHead><TableHead>Original attribution</TableHead></TableRow></TableHeader>
          <TableBody>{page.entries.slice(0, transferPageSize).map((event) => <TableRow key={event.source_event_id}>
            <TableCell>
              <time dateTime={event.occurred_at}>{new Date(event.occurred_at).toLocaleString()}</time>
              <code className="block break-all">{event.source_event_id}</code>
            </TableCell>
            <TableCell>{event.operation} · {event.entity_type}
              {event.entity_reference_omitted ? <p>Reference omitted</p> : event.entity_id && <code className="block break-all">{event.entity_id}</code>}
            </TableCell>
            <TableCell className="break-all">
              <p>Actor {event.actor_id ?? "unavailable"}</p>
              <p>Space {event.memory_space_id ?? "unavailable"}</p>
            </TableCell>
          </TableRow>)}</TableBody>
        </Table>}
      <div className="flex flex-wrap items-center gap-2">
        <Button variant="outline" disabled={busy || page.offset === 0} onClick={() => load(page.offset - transferPageSize)}>Newer events</Button>
        <span>Page {page.offset / transferPageSize + 1}</span>
        <Button variant="outline" disabled={busy || page.entries.length <= transferPageSize} onClick={() => load(page.offset + transferPageSize)}>Older events</Button>
        <Button variant="outline" disabled={busy} onClick={() => setPage(null)}>Hide history</Button>
      </div>
    </>}
  </section>;
}

function TransferPrivacy({ api, job, busy, run }: TransferDetailsProps) {
  const confirm = useConfirmation();
  const [page, setPage] = useState<{ operations: TransferPrivacyOperation[]; offset: number; hasMore: boolean } | null>(null);
  const operations = page?.operations;
  const [selected, setSelected] = useState("");
  const [reviewVersion, setReviewVersion] = useState<string | null>(null);
  const operation = operations?.find((item) => item.id === selected && item.job_id === job.id);
  const local = job.direction === "source" ? "A" : "B";
  const peer = local === "A" ? "B" : "A";
  const localName = local === "A" ? job.review.inventory.team_name : job.review.destination_name;
  const mutable = operation && ["approval_required", "checking_holds", "held"].includes(operation.phase) &&
    !operation.local_purged && !operation.peer_purged;
  const renew = operation && !operation.local_purged && operation.last_reason === "fresh_local_approval_required" &&
    ["checking_holds", "prepared", "purging"].includes(operation.phase);
  const disposal = operation?.kind === "staging_disposal";
  const retirement = [operation?.retire_space && "The private space will be retired.", operation?.retire_credential && "The linked credential will be retired."].filter(Boolean).join(" ");
  const approvalLabel = renew ? `Renew approval on ${local}` : disposal ? `Approve staging disposal on ${local}` : `Approve erasure on ${local}`;
  const holdLabel = operation?.local_copy_held ? `Release copy hold on ${local}` : `Place copy hold on ${local}`;

  function load(offset: number) {
    setReviewVersion(null);
    if (offset !== page?.offset) setSelected("");
    void run((signal) => api.listTeamTransferPrivacy(job.id, transferPageSize + 1, offset, signal), (next) => {
      const visible = next.slice(0, transferPageSize);
      setPage({ operations: visible, offset, hasMore: next.length > transferPageSize });
      if (!visible.some((item) => item.id === selected)) setSelected("");
    });
  }

  function updateOperation(next: TransferPrivacyOperation) {
    setPage((current) => current && { ...current, operations: current.operations.map((item) => item.id === next.id ? next : item) });
  }

  function reviewOperation() {
    setReviewVersion(null);
    void run(async (signal) => {
      const current = await api.reviewTeamTransferPrivacy(selected, signal);
      if (current.job_id !== job.id || current.id !== selected) throw new Error("The privacy review does not match this transfer. Refresh the operation list.");
      return current;
    }, (current) => { updateOperation(current); setReviewVersion(current.version); });
  }

  async function decide(action: "approve" | "hold") {
    if (!operation || !reviewVersion || busy || (!mutable && !(renew && action === "approve"))) return;
    const approve = action === "approve";
    const place = !operation.local_copy_held;
    const label = approve ? approvalLabel : holdLabel;
    const effect = approve
      ? (disposal ? "Permanently remove the reviewed temporary transfer copies. The original team records remain intact." :
        `Permanently erase the reviewed private records and associated copies. ${retirement} Both hosts must approve this operation.`)
      : (place ? "Keep the reviewed transfer copies on this host. This blocks deletion on both hosts." :
        "Release only this host's transfer-copy hold. The other host’s copy holds stay in effect. This does not approve deletion.");
    const scope = disposal ? "Temporary staging" : `Private space ${operation.space_id}, generation ${operation.generation}`;
    if (!await confirm({
      title: `${label}?`,
      description: `“${localName}” on ${local}. ${scope}. ${operation.canonical_rows} local records and ${operation.copies} local transfer copies. ${effect} ${approve && renew ? "This renews local permission for the same operation. " : ""}Operation ${operation.id}.`,
      confirmLabel: label,
      destructive: approve || !place,
    })) return;
    setReviewVersion(null);
    void run((signal) => approve ? api.approveTeamTransferPrivacy(operation.id, reviewVersion, signal) :
      api.setTeamTransferPrivacyHold(operation.id, place, reviewVersion, signal), updateOperation);
  }

  return <section aria-label="Transfer privacy" className="space-y-3">
    <h4>Privacy operations</h4>
    <p>This portal controls {local}. Review each request separately on A and B. Deletion stays pending until both hosts verify removal.</p>
    <Button variant="outline" disabled={busy} onClick={() => load(page?.offset ?? 0)}>{page ? "Refresh privacy operations" : "View privacy operations"}</Button>
    {operations?.length === 0 && <p>{page?.offset ? "No privacy operations on this page." : "No privacy operations are recorded for this transfer."}</p>}
    {page && (page.offset > 0 || page.hasMore) && <nav aria-label="Privacy operation pages" className="flex flex-wrap items-center gap-2">
      <Button variant="outline" disabled={busy || page.offset === 0} onClick={() => load(page.offset - transferPageSize)}>Previous privacy operations</Button>
      <span>Page {page.offset / transferPageSize + 1}</span>
      <Button variant="outline" disabled={busy || !page.hasMore || page.offset >= 500000} onClick={() => load(page.offset + transferPageSize)}>Next privacy operations</Button>
    </nav>}
    {operations && operations.length > 0 && <>
      <FieldRow label="Privacy operation" htmlFor="transfer-privacy">
        <select id="transfer-privacy" className="min-w-0 w-full" disabled={busy} value={selected} onChange={(event) => { setSelected(event.target.value); setReviewVersion(null); }}>
          <option value="">Choose a privacy operation…</option>
          {operations.map((item) => <option key={item.id} value={item.id}>
            {item.kind === "staging_disposal" ? "Staging disposal" : "Private erasure"} · {item.phase.replaceAll("_", " ")} · {item.id}
          </option>)}
        </select>
      </FieldRow>
    </>}
    {operation && <section aria-label="Privacy operation details" className="space-y-3">
      <p className="break-all">Operation {operation.id} · {operation.phase.replaceAll("_", " ")}</p>
      {operation.local_operation_id && <p className="break-all">Local request {operation.local_operation_id}</p>}
      {disposal ? <p>Only temporary transfer copies are in scope. This leaves the original records and the retained source intact.</p> : <>
        <p className="break-all">Private space {operation.space_id} · Requested generation {operation.generation}</p>
        {operation.owner_membership_id && <p className="break-all">Owner membership {operation.owner_membership_id}</p>}
        {retirement && <p>{retirement}</p>}
      </>}
      <Table aria-label="Privacy status by host">
        <TableHeader><TableRow><TableHead>Host</TableHead>{!disposal && <TableHead>Generation</TableHead>}<TableHead>Approval</TableHead><TableHead>Hold</TableHead><TableHead>Removal</TableHead></TableRow></TableHeader>
        <TableBody>
          <TableRow><TableCell>{local} (this host)</TableCell>{!disposal && <TableCell>{operation.local_generation || "Pending"}</TableCell>}
            <TableCell>{operation.local_approved ? "Approved" : "Pending"}</TableCell><TableCell>{operation.local_held ? "Held" : "None reported"}</TableCell>
            <TableCell>{operation.local_purged ? "Verified" : "Pending"}</TableCell></TableRow>
          <TableRow><TableCell>{peer}</TableCell>{!disposal && <TableCell>{operation.peer_generation || "Pending"}</TableCell>}
            <TableCell>{operation.peer_approved ? "Approved" : "Pending"}</TableCell><TableCell>{operation.peer_held ? "Held" : "None reported"}</TableCell>
            <TableCell>{operation.peer_purged ? "Verified" : "Pending"}</TableCell></TableRow>
        </TableBody>
      </Table>
      {operation.last_reason && <p>Last update — {operation.last_reason.replaceAll("_", " ")}</p>}
      {operation.next_attempt_at && operation.phase !== "completed" && <p>Next privacy retry at {formatDate(operation.next_attempt_at)}</p>}
      {operation.held && <p>A hold blocks deletion on both hosts. Resolve each hold on the host that placed it.</p>}
      {operation.local_copy_held && <p>This host has a separate hold on its transfer copies. Releasing it does not approve deletion.</p>}
      {renew && <p>This host needs fresh approval. Review the same operation before renewing local permission.</p>}
      {operation.phase === "completed" && operation.local_purged && operation.peer_purged ?
        <p>Both hosts verified removal for this operation.</p> :
        !mutable && <p>The removal set is frozen. Refresh for the latest decision and receipts. Holds cannot change here.</p>}
      {(mutable || renew) && <Button variant="outline" disabled={busy} onClick={reviewOperation}>Review privacy operation</Button>}
      {reviewVersion === "" && <p>The review is incomplete. Check both hosts and review again when their inventories are ready.</p>}
      {(mutable || renew) && reviewVersion && <>
        <p>The current review covers {operation.canonical_rows.toLocaleString()} local records and {operation.copies.toLocaleString()} local transfer copies.</p>
        <div className="flex flex-wrap gap-2">
          {(!operation.local_approved || renew) && <Button disabled={busy || operation.held} onClick={() => void decide("approve")}>{approvalLabel}</Button>}
          {mutable && (operation.copies > 0 || operation.local_copy_held) && <Button variant="outline" disabled={busy} onClick={() => void decide("hold")}>{holdLabel}</Button>}
        </div>
      </>}
    </section>}
  </section>;
}

function CheckField({ checked, onChange, children }: { checked: boolean; onChange: (checked: boolean) => void; children: ReactNode }) {
  return <Label className="flex items-start gap-2 py-1"><input type="checkbox" checked={checked} onChange={(event) => onChange(event.target.checked)} /><span>{children}</span></Label>;
}

function Findings({ findings }: { findings: TransferFinding[] }) {
  return <div className="space-y-2">{findings.map((finding) => <p key={finding.code}><strong>{finding.level === "blocked" ? "Blocked" : finding.level === "warning" ? "Needs acknowledgement" : "Check"}: </strong>{finding.message} {finding.remedy}</p>)}</div>;
}

function TransferScope({ review }: { review: TransferReview }) {
  const search = review.destination_search ?? review.inventory.search;
  return <div className="space-y-4">
    <h3>{review.status === "blocked" ? "Blocked" : review.status === "compatible" ? "Compatible" : "Needs acknowledgement"}</h3>
    <p>{review.inventory.team_name} → {review.destination_name} · Source {review.source.id} · Destination {review.destination.id}</p>
    <section aria-label="Will move"><h4>Will move</h4>
      <p>Complete canonical memory, exact provenance and history, shared and private spaces, users, memberships, permissions, eligible key verifiers, scoped settings, Topics and privacy obligations.</p>
      <p>Estimated {review.inventory.rows.toLocaleString()} rows, {bytes(review.inventory.bytes)}. The limit is 500,000 rows and 512 MiB per team.</p>
      <p>Estimated staging space is {bytes(review.inventory.source_staging_bytes)} on A and {bytes(review.destination_staging_bytes)} on B. Each host allows up to 2 GiB across transfers.</p>
      <p>Expected downtime and throughput are unknown. The team pauses on A until cancellation or handoff.</p>
      {Boolean(review.inventory.summary?.length) && <dl className="grid gap-2 sm:grid-cols-2">{review.inventory.summary?.map((counter) => <div key={counter.name}><dt>{counter.name.replaceAll("_", " ")}</dt><dd>{counter.count.toLocaleString()}</dd></div>)}</dl>}
      <Table><TableHeader><TableRow><TableHead>Category</TableHead><TableHead>Rows</TableHead><TableHead>Estimated bytes</TableHead></TableRow></TableHeader><TableBody>{review.inventory.categories.map((category) => <TableRow key={category.name}><TableCell>{category.name}</TableCell><TableCell>{category.rows}</TableCell><TableCell>{bytes(category.bytes)}</TableCell></TableRow>)}</TableBody></Table>
      <p>Private retention: {review.inventory.retention_days === 0 ? "No age-based expiry" : `${review.inventory.retention_days} days`}. Original ages are preserved. Transfer copy holds stay on their local host.</p>
      <p>Team maintenance concurrency: {review.inventory.maintenance_concurrency ?? "Use B's host capacity"}.</p>
    </section>
    <section aria-label="Will stay on each host"><h4>Will stay on each host</h4>
      <ul>{review.inventory.exclusions.map((item) => <li key={item}>{item}</li>)}</ul>
      <p>Host authority, control administrators, sessions, OAuth consent, upstream secrets, deployment policy and public URLs stay local. A keeps an inactive source copy after handoff.</p>
    </section>
    <section aria-label="Needs attention"><h4>Needs attention</h4><Findings findings={review.findings} />
      {review.mappings.map((provider, index) => <p key={`${provider.name}-${index}`}>{provider.name}: {provider.disabled ? "Added disabled; configure and verify before sign-in" : "Reuse compatible provider"}. {provider.issuer} {provider.tenant} · Identity claim {provider.identity_claim}</p>)}
      <p>Search on B: {search.requires_rebuild ? "A separate rebuild approval is required" : "Compatible vectors may be reused after validation"}. {search.provider} / {search.model} / {search.dimensions} dimensions.</p>
      <p>Search estimates are preliminary until B validates the snapshot.</p>
      <SearchEstimate search={search} />
      <p>Change clients to B's URL after handoff. Users sign in and grant OAuth consent again. Suspended, revoked, expired and ineligible access stays denied.</p>
    </section>
  </div>;
}

function bytes(value: number) { return value >= 1048576 ? `${(value / 1048576).toFixed(2)} MiB` : `${value.toLocaleString()} bytes`; }
function sourceNeedsReopening(job: TransferJob) { return job.direction === "source" && job.phase === "aborted" && job.last_reason === "snapshot_invalidated"; }
function rebuildImpact(review: TransferJob["rebuild_review"]) {
  return review?.contract_changed ? `B's embedding configuration changed. This will rebuild ${review.completed_results_to_rebuild.toLocaleString()} previously completed results and may incur additional charges.` : "";
}
function SearchEstimate({ search, unpricedReason }: { search: TransferSearch; unpricedReason?: string }) {
  const reason = unpricedReason || search.unpriced_reason;
  return <>
    <p>{search.shared_documents} shared, {search.private_documents} private and {search.topic_documents} Topic documents. Input is {bytes(search.input_bytes)}.</p>
    {search.token_estimate_method && <p>Estimated input is {search.input_tokens.toLocaleString()} tokens using {search.token_estimate_method}. Provider billing may differ.</p>}
    <p>Estimated cost is {searchCost(search)}. {search.estimated_cost === null && (reason || "Review provider pricing before approval.")}</p>
    <p>{rebuildWarning}</p>
    {search.disclosure && <details><summary>Provider and billing details</summary><p>{search.disclosure}</p></details>}
  </>;
}

function searchCost(search?: TransferSearch) {
  if (!search || search.estimated_cost === null) return "Unknown";
  const amount = search.estimated_cost > 0 && search.estimated_cost < 0.000001 ? "<0.000001" : search.estimated_cost.toFixed(6);
  return `${amount} ${search.cost_currency}`;
}

function parsePairingRequest(text: string): TransferPairingRequest | null {
  try {
    const value = JSON.parse(text) as Partial<TransferPairingRequest> | null;
    if (!value || typeof value !== "object" || typeof value.protocol !== "string" || typeof value.id !== "string" ||
      typeof value.source_base !== "string" || typeof value.challenge !== "string" || typeof value.purpose !== "string" ||
      typeof value.expires_at !== "string" || !Number.isFinite(Date.parse(value.expires_at)) ||
      !value.destination || typeof value.destination !== "object" || typeof value.destination.fingerprint !== "string") return null;
    return value as TransferPairingRequest;
  } catch { return null; }
}
