import { FormEvent, useEffect, useMemo, useRef, useState } from "react";
import { FileText, Search } from "lucide-react";
import { Button } from "../ui/primitives/button";
import { Label } from "../ui/primitives/label";
import { Input } from "../ui/primitives/input";
import { NativeSelect, NativeSelectOption } from "../ui/primitives/native-select";
import { LoadingState } from "../ui/components";
import { ResponsiveInspector, useCompactWorkspace } from "../ui/inspector";
import { RecallEvidenceContext, RecallPayload, RelatedTopic, UserApi } from "./api";

export function SearchPanel({ api }: { api: UserApi }) {
  const sequence = useRef(0);
  useEffect(() => () => { sequence.current += 1; }, [api]);
  const [query, setQuery] = useState("");
  const [payload, setPayload] = useState<RecallPayload | null>(null);
  const [topic, setTopic] = useState<RelatedTopic | null>(null);
  const [selectedID, setSelectedID] = useState("");
  const [source, setSource] = useState("all");
  const [sort, setSort] = useState("relevance");
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(false);
  const [inspectorOpen, setInspectorOpen] = useState(false);
  // What opened the inspector: the details trigger, a result item (recorded at the click or key press), or a search.
  const [opener, setOpener] = useState<HTMLElement | "trigger" | "search">("search");
  const triggerRef = useRef<HTMLButtonElement>(null);
  const { ref, compact } = useCompactWorkspace();

  function openInspector(from: HTMLElement | "trigger") {
    setOpener(from);
    setInspectorOpen(true);
  }

  // The side panel's Close always returns to the trigger; the sheet returns to whatever opened it.
  function restoreFocus() {
    if (compact && opener instanceof HTMLElement && opener.isConnected) opener.focus();
    else triggerRef.current?.focus();
  }

  async function recall(selectedTopic: RelatedTopic | null) {
    const text = selectedTopic ? "" : query.trim();
    if (!text && !selectedTopic) { setError("Query is required."); return; }
    const request = ++sequence.current;
    setLoading(true);
    setError("");
    try {
      const result = await api.recall(text, 10, selectedTopic ? { topicIDs: [selectedTopic.topic_id] } : {});
      if (request !== sequence.current) return;
      setPayload(result);
      setTopic(selectedTopic);
      setSelectedID(result.results[0]?.evidence_id ?? "");
      setSource("all");
      setOpener("search");
      setInspectorOpen(!compact);
    } catch (cause) {
      if (request === sequence.current) setError(cause instanceof Error ? cause.message : "Recall failed.");
    } finally {
      if (request === sequence.current) setLoading(false);
    }
  }

  function submit(event: FormEvent<HTMLFormElement>) { event.preventDefault(); void recall(null); }
  const sources = useMemo(() => [...new Set((payload?.results ?? []).map(sourceLabel))].sort(), [payload]);
  const results = useMemo(() => {
    const items = (payload?.results ?? []).filter((item) => source === "all" || sourceLabel(item) === source);
    return sort === "date" ? items.sort((a, b) => {
      // Recall emits UTC timestamps with optional fractional seconds, so retain every digit.
      const first = a.created_at?.replace(/Z$/, "") ?? "";
      const second = b.created_at?.replace(/Z$/, "") ?? "";
      return first < second ? 1 : first > second ? -1 : 0;
    }) : items;
  }, [payload, source, sort]);
  const selected = results.find((item) => item.evidence_id === selectedID) ?? results[0];

  return <section ref={ref} className={inspectorOpen && !compact ? "knowledge-explorer has-inspector" : "knowledge-explorer"} aria-label="Knowledge explorer">
    <section className="knowledge-results-panel" aria-label="Recall results">
      <form className="knowledge-commandbar" onSubmit={submit}>
        <Label className="sr-only" htmlFor="recall-query">Keyword</Label>
        <div className="search-input-wrap large"><Search size={17} aria-hidden="true" /><Input className="border-0 bg-transparent px-0 focus-visible:outline-none" id="recall-query" aria-label="Keyword" placeholder="Search evidence..." value={query} onChange={(event) => setQuery(event.target.value)} /></div>
        <Button type="submit" disabled={loading}><Search size={16} aria-hidden="true" />Search</Button>
      </form>
      <div className="knowledge-results-toolbar">
        <div><h2>{results.length} results</h2>{topic && <p className="section-subtitle">Topic: {topic.name}</p>}</div>
        <div className="toolbar-actions">
          <NativeSelect aria-label="Source" value={source} onChange={(event) => setSource(event.target.value)}><NativeSelectOption value="all">All sources</NativeSelectOption>{sources.map((value) => <NativeSelectOption key={value} value={value}>{value}</NativeSelectOption>)}</NativeSelect>
          <NativeSelect aria-label="Sort" value={sort} onChange={(event) => setSort(event.target.value)}><NativeSelectOption value="relevance">Relevance</NativeSelectOption><NativeSelectOption value="date">Date</NativeSelectOption></NativeSelect>
          {!inspectorOpen && <Button ref={triggerRef} variant="outline" type="button" disabled={!selected} onClick={() => openInspector("trigger")}>Open details</Button>}
        </div>
      </div>
      {error && <div className="banner error" role="alert">{error}</div>}
      {payload?.degradations.map((item, index) => <div className="banner warning" role="status" key={`${item.code}-${index}`}>{item.message}</div>)}
      {payload && payload.conflicts.length > 0 && <div className="banner warning" role="status">{payload.conflicts.length} Evidence conflicts are included in this recall.</div>}
      {loading ? <LoadingState label="Searching evidence" /> : results.length === 0 ? <div className="table-placeholder">No recall results</div> :
        <div className="knowledge-list compact-list" role="listbox" aria-label="Recall result list">{results.map((item) =>
          <article key={item.evidence_id} role="option" aria-selected={item.evidence_id === selected?.evidence_id} tabIndex={0}
            className={item.evidence_id === selected?.evidence_id ? "knowledge-item knowledge-result-option selected" : "knowledge-item knowledge-result-option"}
            onClick={(event) => { setSelectedID(item.evidence_id); openInspector(event.currentTarget); }}
            onKeyDown={(event) => { if (event.key === "Enter" || event.key === " ") { event.preventDefault(); setSelectedID(item.evidence_id); openInspector(event.currentTarget); } }}>
            <div className="result-kicker"><FileText size={15} aria-hidden="true" /><span className="status-pill neutral">Evidence</span></div>
            <p>{item.context}</p><div className="result-meta-row"><span>Source: {sourceLabel(item)}</span><time>{item.created_at ? new Date(item.created_at).toLocaleString() : "Unknown date"}</time></div>
          </article>)}</div>}
      {payload && payload.related_topics.length > 0 && <section className="inspector-section" aria-label="Related topics"><h3>Related topics</h3>{payload.related_topics.map((item) =>
        <div key={item.topic_id}><Button variant="outline" type="button" disabled={loading} onClick={() => void recall(item)}>{item.name} · {item.eligible_evidence_count} Evidence</Button><p>{item.description}</p></div>)}</section>}
      {payload?.topics_truncated && <p role="status">More related topics are available.</p>}
    </section>
    <ResponsiveInspector compact={compact} open={inspectorOpen} onOpenChange={setInspectorOpen} title="Evidence details" focusCloseOnOpen={opener === "trigger"} restoreFocus={restoreFocus}>
      {selected ? <div className="inspector-card"><h3>Evidence</h3><p>{selected.context}</p><dl className="evidence-list">
        <div><dt>ID</dt><dd className="font-mono break-all">{selected.evidence_id}</dd></div><div><dt>Source</dt><dd>{sourceLabel(selected)}</dd></div>
        <div><dt>Destination</dt><dd>{selected.space_kind ?? "Unknown"}</dd></div><div><dt>Rank</dt><dd>{selected.rank}</dd></div>
        <div><dt>Equivalent Evidence</dt><dd>{selected.equivalent_evidence_ids.join(", ") || "None"}{selected.equivalents_truncated ? " (truncated)" : ""}</dd></div>
      </dl></div> : <div className="table-placeholder compact">Select a result</div>}
    </ResponsiveInspector>
  </section>;
}

function sourceLabel(item: RecallEvidenceContext) { return item.source || item.source_type || "Unknown source"; }
