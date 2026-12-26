import { ResponsiveInspector } from "../ui/inspector";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle, DialogFooter, DialogTrigger } from "../ui/primitives/dialog";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "../ui/primitives/tabs";
import { useConfirmation } from "../ui/confirmation";
import { useUnsavedChanges } from "../ui/navigation";
import { Button } from "../ui/primitives/button";
import { Label } from "../ui/primitives/label";
import { NativeSelect, NativeSelectOption } from "../ui/primitives/native-select";
import { Table, TableHeader, TableRow, TableHead, TableBody, TableCell } from "../ui/primitives/table";
import { Input } from "../ui/primitives/input";
import { Textarea } from "../ui/primitives/textarea";
import { useCallback, useEffect, useEffectEvent, useMemo, useRef, useState } from "react";
import { FieldRow, LoadingState, SectionHeading, UsageMeter } from "../ui/components";
import { ApiError, HistoryWorkspaceError, newIdempotencyKey, UserApi, UserSession } from "./api";
import { TopicEditor } from "./TopicEditor";
import { type TopicDefinition, type TopicCoverage, type TopicDraftPage, type TopicPublicationPage, type TopicEdit, type TopicKind, type TopicPublication, type TopicRecord, type TopicSource, type SourceHandle, type SourceKind } from "./topic-types";

const sourceKey = (source: SourceHandle) => `${source.kind}:${source.id}`;
const recordLabel = (record: TopicRecord) => record.definition?.label ?? (record.group ? `${record.group.members.length} ${"evidence"} sources` : record.override?.action.replaceAll("_", " ") ?? record.kind.replaceAll("_", " "));

export function TopicsPanel({ api, session }: { api: UserApi; session: UserSession }) {
  const confirm = useConfirmation();
  const [activeTab, setActiveTab] = useState("catalog");
  const [editing, setEditing] = useState(false);
  const [review, setReview] = useState(false);
  const [reason, setReason] = useState("");
  const [editorDirty, setEditorDirty] = useState(false);
  const [editorEpoch, setEditorEpoch] = useState(0);
  const [records, setRecords] = useState<TopicRecord[]>([]);
  const [recordKind, setRecordKind] = useState<TopicKind | "">("");
  const [recordCursor, setRecordCursor] = useState("");
  const [sources, setSources] = useState<TopicSource[]>([]);
  const [sourceKind, setSourceKind] = useState<SourceKind>("evidence");
  // The query of the inspected page; the field's draft text lives in SourceQueryField.
  const [sourceQuery, setSourceQuery] = useState("");
  const [sourceCursor, setSourceCursor] = useState("");
  const sourcesRequested = useRef(false);
  const sourceRequest = useRef(0);
  const [sourceBusy, setSourceBusy] = useState(false);
  const [target, setTarget] = useState<TopicRecord | null>(null);
  const [coverage, setCoverage] = useState<TopicCoverage | null>(null);
  const [edits, setEdits] = useState<TopicEdit[]>([]);
  const [history, setHistory] = useState({ api, session, version: 0 });
  // SSO sessions have no public owner ID. Never reuse private drafts across
  // session snapshots, even for two managers with the same team and grants.
  function invalidateHistory() {
    setHistory((previous) => ({ api, session, version: previous.version + 1 }));
  }
  if (history.api !== api || history.session !== session) invalidateHistory();
  const [error, setError] = useState("");
  const [message, setMessage] = useState("");
  const [busy, setBusy] = useState(false);
  const [loading, setLoading] = useState(true);
  const [stale, setStale] = useState(false);
  useUnsavedChanges(edits.length > 0 || editorDirty || Boolean(reason));
  const operationKeys = useRef(new Map<string, string>());
  const canWrite = session.membership.role === "manager" && session.membership.grants.includes("write");
  const labels = useMemo(() => definitionLabels(records), [records]);

  const loadCatalog = useCallback(async (kind: TopicKind | "", current: () => boolean = () => true) => {
    const [catalog, status] = await Promise.all([api.topicRecords(kind), api.topicStatus()]);
    if (!current()) return;
    setRecords(catalog.records);
    setRecordCursor(catalog.next_cursor ?? "");
    setCoverage(status);
  }, [api]);

  function load() {
    invalidateHistory();
    return loadCatalog(recordKind);
  }

  useEffect(() => {
    let active = true;
    setSourceBusy(false);
    loadCatalog("", () => active)
      .catch((err) => { if (active) setError(readError(err)); })
      .finally(() => { if (active) setLoading(false); });
    return () => { active = false; sourceRequest.current += 1; };
  }, [loadCatalog, session.team.id]);

  async function perform(work: () => Promise<void>) {
    setBusy(true); setError(""); setMessage("");
    try { await work(); } catch (err) { if (err instanceof ApiError && err.status === 409) setStale(true); setError(readError(err)); } finally { setBusy(false); }
  }

  function add(edit: TopicEdit) {
    setEditing(false);
    setEdits((current) => {
      const index = edit.record_id ? current.findIndex((item) => item.record_id === edit.record_id) : -1;
      return index < 0 ? [...current, edit] : current.map((item, position) => position === index ? edit : item);
    });
  }

  function removeCorrection(index: number) {
    if (edits.length === 1) setReason("");
    setEdits(edits.filter((_, position) => position !== index));
  }

  async function selectTarget(record: TopicRecord | null) {
    if (editorDirty && !await confirm({
      title: "Discard editor changes?",
      description: "Changes already added to the Save list will be kept.",
      confirmLabel: "Discard changes",
      destructive: true,
    })) return;
    setEditorDirty(false);
    setEditorEpoch((value) => value + 1);
    setTarget(record);
    setEditing(true);
  }

  async function save(reason: string) {
    const body = { reason, edits };
    const signature = JSON.stringify(body);
    let key = operationKeys.current.get(signature);
    if (!key) {
      key = newIdempotencyKey("topics");
      operationKeys.current.set(signature, key);
    }
    await api.saveTopicEdits({ ...body, operation_key: key });
    operationKeys.current.clear();
    setReason("");
    setReview(false);
    setEdits([]);
    setTarget(null);
    setEditorEpoch((value) => value + 1);
    setMessage("Topic changes saved.");
    await load();
  }

  async function refreshEdits() {
    if (!await confirm({ title: "Discard queued changes?", description: "Reloading current records removes your queued edits and reason.", confirmLabel: "Discard and refresh", destructive: true })) return;
    const selected = target;
    const [current] = await Promise.all([selected ? api.topicRecord(selected.id) : Promise.resolve(null), load()]);
    setTarget(current);
    setReason("");
    setEdits([]);
    setEditorDirty(false);
    setEditorEpoch((value) => value + 1);
    operationKeys.current.clear();
    setStale(false);
    setMessage("Topic records refreshed. Review the current details and add your changes again.");
  }

  async function catalog(kind: TopicKind | "", more = false) {
    const page = await api.topicRecords(kind, more ? recordCursor : "");
    setRecords((current) => more ? [...current, ...page.records] : page.records); setRecordCursor(page.next_cursor ?? ""); setRecordKind(kind);
  }

  async function sourcePage(more = false, query = sourceQuery) {
    const request = ++sourceRequest.current;
    setSourceBusy(true);
    setError("");
    try {
      const page = await api.topicSources(sourceKind, more ? sourceCursor : "", query);
      if (request !== sourceRequest.current) return;
      setSources((current) => more ? [...current, ...page.sources] : page.sources);
      setSourceCursor(page.next_cursor ?? "");
      setSourceQuery(query);
    } catch (err) {
      if (request === sourceRequest.current) setError(readError(err));
    } finally {
      if (request === sourceRequest.current) setSourceBusy(false);
    }
  }

  function openTab(tab: string) {
    setActiveTab(tab);
    if (tab === "sources" && !sourcesRequested.current) {
      sourcesRequested.current = true;
      void sourcePage();
    }
  }

  if (loading) return <LoadingState label="Loading topic" />;
  return <div className="stack">
    <SectionHeading page title="Topics" subtitle="Browse and edit shared Topics." actions={<Button variant="outline" className="ghost-button" disabled={busy} onClick={() => void perform(load)}>Refresh topics</Button>} />
    {error && <p className="field-error" role="alert">{error}</p>}{message && <p role="status">{message}</p>}
    {coverage && <section className="topic-team-coverage" aria-label="Team topic coverage">
      <SectionHeading title="Team processing coverage" actions={<span className={`status-pill ${coverage.coverage_complete ? "success" : "warning"}`}>{coverage.coverage_complete ? "Current" : "Reassessment pending"}</span>} />
      <UsageMeter label="Assigned / eligible" value={coverage.counts.organized} limit={coverage.counts.eligible} detail={`Revision ${coverage.revision} · ${coverage.counts.eligible ? "discovered shared records" : "no eligible shared records discovered"}`} />
      <dl className="summary-grid"><div><dt>Pending</dt><dd>{coverage.counts.pending.toLocaleString()}</dd></div><div><dt>Failed</dt><dd>{coverage.counts.failed.toLocaleString()}</dd></div><div><dt>Uncategorized</dt><dd>{(coverage.counts.uncategorized ?? 0).toLocaleString()}</dd></div><div><dt>Ambiguous</dt><dd>{coverage.counts.ambiguous.toLocaleString()}</dd></div></dl>
      {!coverage.discovery_complete && <p className="banner warning">Discovery is in progress. Counts cover discovered shared records.</p>}
      <p className="form-meta">Processing runs under the operator’s maintenance schedule. Refresh to check progress.</p>
    </section>}
    <Tabs className="panel-tabs topic-tabs" value={activeTab} onValueChange={openTab}>
      <TabsList aria-label="Topic sections"><TabsTrigger value="catalog">Catalog</TabsTrigger><TabsTrigger value="sources">Sources</TabsTrigger><TabsTrigger value="history">History</TabsTrigger></TabsList>
    <TabsContent value="catalog"><section className="surface" aria-label="Topic catalog"><SectionHeading title="Catalog and groups" actions={canWrite && <Button variant="outline" disabled={busy} onClick={() => void selectTarget(null)}>New topic</Button>} />
      <Label>Catalog type<NativeSelect aria-label="Catalog type" value={recordKind} disabled={busy} onChange={(event) => void perform(() => catalog(event.target.value as TopicKind | ""))}><NativeSelectOption value="">All records</NativeSelectOption>{["topic", "assignment", "evidence_group"].map((kind) => <NativeSelectOption key={kind} value={kind}>{kind.replaceAll("_", " ")}</NativeSelectOption>)}</NativeSelect></Label>
      <div className="table-wrap"><Table className="data-table"><TableHeader><TableRow><TableHead>Organization</TableHead><TableHead>Status</TableHead><TableHead>Sources or classification</TableHead><TableHead>Actions</TableHead></TableRow></TableHeader><TableBody>{records.map((record) => <TableRow key={record.id}>
        <TableCell><strong>{recordLabel(record)}</strong>{record.definition && <p>{record.definition.description}</p>}<small title={record.id}>{record.id.slice(0, 8)} · revision {record.version}</small></TableCell>
        <TableCell><span className={`status-pill ${record.retired ? "neutral" : record.current ? "success" : "warning"}`}>{record.retired ? "Retired" : record.current ? "Current" : "Needs reassessment"}</span></TableCell>
        <TableCell><RecordDetails record={record} labels={labels} /></TableCell>
        <TableCell>{!record.retired && record.definition && <Button variant="outline" disabled={busy || !canWrite} onClick={() => void selectTarget(record)}>Edit {record.definition.label}</Button>}
        </TableCell></TableRow>)}</TableBody></Table></div>
      {!records.length && <p>No catalog records yet.</p>}{recordCursor && <Button variant="outline" disabled={busy} onClick={() => void perform(() => catalog(recordKind, true))}>Load more catalog records</Button>}
    </section></TabsContent>
    <TabsContent value="sources"><section className="surface"><h3>Shared sources</h3>
      <Label>Source type<NativeSelect aria-label="Source type" value={sourceKind} disabled={busy} onChange={(event) => { setSourceKind(event.target.value as SourceKind); setSources([]); setSourceCursor(""); }}>{["evidence"].map((kind) => <NativeSelectOption key={kind}>{kind}</NativeSelectOption>)}</NativeSelect></Label>
      <SourceQueryField disabled={busy} onInspect={(query) => void sourcePage(false, query)} />
      {sources.map((source) => <p key={sourceKey(source)}>{source.text}{source.truncated && " … (excerpt)"}</p>)}
      {sourceCursor && <Button variant="outline" disabled={busy || sourceBusy} onClick={() => void sourcePage(true)}>Load more sources</Button>}<p>Text filtering applies to each inspected page. Load more sources to continue searching. A source ID looks up that shared source directly.</p>
    </section></TabsContent>
    <TabsContent value="history" forceMount hidden={activeTab !== "history"}>
      <TopicHistory key={history.version} api={api} session={session} active={activeTab === "history"} labels={labels} busy={busy} />
    </TabsContent>
    </Tabs>
    {canWrite && <>
      <ResponsiveInspector compact title={target?.definition ? `Edit ${target.definition.label}` : "New topic"} open={editing}
        onOpenChange={async (open) => {
          if (open || (editorDirty && !await confirm({ title: "Discard editor changes?", description: "Queued changes will be kept.", confirmLabel: "Discard changes", destructive: true }))) return;
          setEditorDirty(false);
          setEditing(false);
        }}>
      <TopicEditor key={editorEpoch} onDirtyChange={setEditorDirty} records={records} target={target} disabled={busy || stale || edits.length >= 64} onAdd={add} />
      </ResponsiveInspector>
      <section className="surface topic-queue">
        <SectionHeading title="Queued changes" meta={`${edits.length} / 64`} />
        {stale && <Button variant="outline" disabled={busy} onClick={() => void perform(refreshEdits)}>Refresh records</Button>}
      <ol>{edits.map((edit, index) => <li key={index}>
        <EditDetails edit={edit} labels={labels} />
        <Button variant="ghost-destructive" aria-label={`Remove correction ${index + 1}`} disabled={busy} onClick={() => removeCorrection(index)}>Remove</Button>
      </li>)}</ol>
        <Dialog open={review} onOpenChange={setReview}>
          <DialogTrigger asChild><Button disabled={!edits.length || busy || stale || editorDirty}>Review changes</Button></DialogTrigger>
          <DialogContent className="change-review">
            <DialogHeader><DialogTitle>Review topic changes</DialogTitle><DialogDescription>{session.team.name} · Shared topics</DialogDescription></DialogHeader>
            <ol>{edits.map((edit, i) => <li key={i}><EditDetails edit={edit} labels={labels} /></li>)}</ol>
            <FieldRow label="Audit reason" htmlFor="topic-audit-reason"><Textarea id="topic-audit-reason" value={reason} maxLength={512} disabled={busy} onChange={(event) => setReason(event.target.value)} /></FieldRow>
            <DialogFooter>
              <Button variant="outline" onClick={() => setReview(false)}>Keep editing</Button>
              <Button disabled={busy || !reason.trim() || stale} onClick={() => { setReview(false); void perform(() => save(reason)); }}>Save</Button>
            </DialogFooter>
          </DialogContent>
        </Dialog>
      </section>
    </>}
  </div>;
}

function TopicHistory({ api, session, active, labels, busy }: { api: UserApi; session: UserSession; active: boolean; labels: DefinitionLabels; busy: boolean }) {
  const teamID = session.team.id;
  const [draftPage, setDraftPage] = useState<TopicDraftPage | null>(null);
  const [publicationPage, setPublicationPage] = useState<TopicPublicationPage>({ publications: [] });
  const [publication, setPublication] = useState<TopicPublication | null>(null);
  const [loading, setLoading] = useState(true);
  const [verified, setVerified] = useState(false);
  const [changed, setChanged] = useState(false);
  const [failure, setFailure] = useState<{ message: string; retry: () => void } | null>(null);
  const pending = useRef<AbortController | null>(null);
  const publicationLabels = useMemo(() => definitionLabels(publication?.record_views ?? []), [publication]);
  const disabled = busy || loading;

  // Check the browser before starting. Verify the server's active workspace
  // once before showing new or cached rows, even on a low session quota.
  async function read(work?: (signal: AbortSignal) => Promise<() => void>) {
    const controller = new AbortController();
    pending.current = controller;
    setFailure(null);
    setLoading(true);
    function discard(problem?: HistoryWorkspaceError) {
      setDraftPage(null);
      setPublicationPage({ publications: [] });
      setPublication(null);
      if (problem?.missingTeam) setFailure({ message: problem.message, retry: () => void read(firstPages) });
      else setChanged(true);
    }
    try {
      if (!api.matchesBrowserSession(session)) return discard();
      const apply = await work?.(controller.signal);
      if (controller.signal.aborted) return;
      const matches = await api.matchesSession(session, controller.signal);
      if (controller.signal.aborted) return;
      if (!matches) return discard();
      setVerified(true);
      apply?.();
    } catch (err) {
      if (controller.signal.aborted) return;
      controller.abort();
      if (!api.matchesBrowserSession(session) || (err instanceof ApiError && (err.status === 401 || err.status === 403))) return discard();
      if (err instanceof HistoryWorkspaceError) return discard(err);
      setFailure({ message: readError(err), retry: () => void read(work) });
    } finally {
      if (pending.current === controller) setLoading(false);
    }
  }

  async function firstPages(signal: AbortSignal) {
    const [saved, published] = await Promise.all([api.topicDrafts(teamID, "", signal), api.topicPublications(teamID, 0, signal)]);
    return () => {
      setDraftPage(saved);
      setPublicationPage(published);
    };
  }

  const activate = useEffectEvent(() => {
    if (!changed && !failure) void read(draftPage ? undefined : firstPages);
  });
  useEffect(() => {
    if (!active) return;
    activate();
    return () => {
      pending.current?.abort();
      setVerified(false);
    };
  }, [active]);

  async function morePublications(signal: AbortSignal) {
    const page = await api.topicPublications(teamID, publicationPage.next_revision!, signal);
    return () => setPublicationPage({ ...page, publications: [...publicationPage.publications, ...page.publications] });
  }

  if (!active) return null;
  if (changed) return <p className="field-error" role="alert">Workspace changed. Refresh session before viewing topic history.</p>;
  return <section className="surface">
    <h3>Publication history</h3>
    {loading && <LoadingState label="Loading topic history" />}
    {failure && <div role="alert" className="field-error">
      Could not load topic history. {failure.message}
      <Button variant="outline" disabled={disabled} onClick={failure.retry}>Retry history</Button>
    </div>}
    {verified && draftPage && <>
      {publicationPage.publications.map((item) => <button type="button" className="interactive-card" key={item.id}
        disabled={disabled} onClick={() => void read(async (signal) => {
          setPublication(null);
          const detail = await api.topicPublication(teamID, item.id, signal);
          return () => setPublication(detail);
        })}>Revision {item.revision} · {item.origin} · {item.reason}</button>)}
      {!!publicationPage.next_revision && <Button variant="outline" disabled={disabled} onClick={() => void read(morePublications)}>Load more publications</Button>}
      {publication && <div aria-label="Publication detail"><h3>Publication revision {publication.revision}</h3><p>{publication.reason}</p><ul>{publication.record_views?.map((record) => <li key={record.id}>{recordLabel(record)} · revision {record.version} · {record.current ? "Current" : "Historical or awaiting reassessment"}<RecordDetails record={record} labels={publicationLabels} /></li>)}</ul>
      </div>}
      {draftPage.drafts.length > 0 && <section aria-label="Previous drafts">
        <h3>Previous drafts</h3>
        {draftPage.drafts.map((item) => <details key={item.id}>
          <summary>{item.reason} · {item.state} · revision {item.version}</summary>
          <ul>{item.edits.map((edit, index) => <li key={index}><EditDetails edit={edit} labels={labels} /></li>)}</ul>
        </details>)}
        {draftPage.next_cursor && <Button variant="outline" disabled={disabled} onClick={() => void read(async (signal) => {
          const page = await api.topicDrafts(teamID, draftPage.next_cursor!, signal);
          return () => setDraftPage({ ...page, drafts: [...draftPage.drafts, ...page.drafts] });
        })}>Load more previous drafts</Button>}
      </section>}
    </>}
  </section>;
}

function readError(error: unknown) { return error instanceof Error ? error.message : "Topic catalog request failed."; }

// Typing in these fields re-renders only the field, not the catalog, edits and history.
function SourceQueryField({ disabled, onInspect }: { disabled: boolean; onInspect: (query: string) => void }) {
  const [query, setQuery] = useState("");
  return <><Label>Source text or ID<Input aria-label="Source text or ID" value={query} maxLength={128} onChange={(event) => setQuery(event.target.value)} /></Label><Button variant="outline" disabled={disabled} onClick={() => onInspect(query)}>Inspect sources</Button></>;
}

type DefinitionLabels = ReadonlyMap<string, string>;

function definitionLabels(records: TopicRecord[]): DefinitionLabels {
  return new Map(records.flatMap((record) => record.definition ? [[record.id, record.definition.label] as const] : []));
}

function definitionLabel(id: string, labels: DefinitionLabels) {
  const label = labels.get(id);
  return label ? `${label} (${id})` : id;
}

function SourceDetails({ source }: { source: SourceHandle }) {
  return <span>{source.kind} {source.id} · version {source.version}</span>;
}

function DefinitionParent({ definition, labels }: { definition: TopicDefinition; labels: DefinitionLabels }) {
  return <p>{definition.parent_id ? `Parent: ${definitionLabel(definition.parent_id, labels)}` : "No parent"}</p>;
}

function RecordDetails({ record, labels }: { record: TopicRecord; labels: DefinitionLabels }) {
  return <div>
    {record.definition && <><p>Key: {record.definition.key}</p><p>Aliases: {record.definition.aliases?.join(", ") || "None"}</p><DefinitionParent definition={record.definition} labels={labels} /></>}
    {record.assignment && <p><SourceDetails source={record.assignment.source} /> → {definitionLabel(record.assignment.definition_id, labels)}</p>}
    {record.community_parent_id && <p>Community: {definitionLabel(record.community_parent_id, labels)}</p>}
    {record.override?.target_id && <p>Target: {definitionLabel(record.override.target_id, labels)}</p>}
    {record.override?.definition_id && <p>Classification: {definitionLabel(record.override.definition_id, labels)}</p>}
    {(record.group?.members ?? record.override?.members)?.map((member) => <p key={sourceKey(member)}><SourceDetails source={member} /></p>)}
  </div>;
}

function EditDetails({ edit, labels }: { edit: TopicEdit; labels: DefinitionLabels }) {
  return <div>{edit.action.replaceAll("_", " ")}
    {edit.definition && <><p>{edit.definition.label} · {edit.definition.description} · aliases: {edit.definition.aliases?.join(", ") || "None"}</p><DefinitionParent definition={edit.definition} labels={labels} /></>}
    {edit.record_id && <p>Target record: {edit.record_id} · expected version {edit.expected_version}</p>}
    {edit.definition_id && <p>Definition: {definitionLabel(edit.definition_id, labels)}</p>}
    {edit.source && <p><SourceDetails source={edit.source} /></p>}
    {edit.members?.map((member) => <p key={sourceKey(member)}><SourceDetails source={member} /></p>)}
  </div>;
}
