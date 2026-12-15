import { FormEvent, useEffect, useMemo, useRef, useState } from "react";
import { FileText, Search } from "lucide-react";
import { Button } from "../ui/primitives/button";
import { Label } from "../ui/primitives/label";
import { Input } from "../ui/primitives/input";
import { NativeSelect, NativeSelectOption } from "../ui/primitives/native-select";
import { LoadingState } from "../ui/components";
import { ResponsiveInspector } from "../ui/inspector";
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
  const list = useRef<HTMLDivElement>(null);
  const [applied, setApplied] = useState("");
  const [failed, setFailed] = useState<{ topic: RelatedTopic | null; text: string }>();
  const [previous, setPrevious] = useState<{
    payload: RecallPayload; query: string; applied: string; source: string; sort: string; scroll: number; opener: string;
  }>();

  function back() {
    if (!previous) return;
    sequence.current++;
    setLoading(false);
    setFailed(undefined);
    setError("");
    setTopic(null);
    setQuery(previous.query);
    setApplied(previous.applied);
    setSource(previous.source);
    setSort(previous.sort);
    setPayload(previous.payload);
    setPrevious(undefined);
    requestAnimationFrame(() => {
      window.scrollTo(0, previous.scroll);
      document.getElementById(previous.opener)?.focus({ preventScroll: true });
    });
  }

  async function recall(selectedTopic: RelatedTopic | null, text = selectedTopic ? "" : query.trim()) {
    const opener = selectedTopic ? `related-${selectedTopic.topic_id}` : "recall-query";
    const scroll = window.scrollY;
    setFailed(undefined);
    if (!text && !selectedTopic) { setError("Query is required."); return; }
    const request = ++sequence.current;
    setLoading(true);
    setError("");
    try {
      const result = await api.recall(text, 10, selectedTopic ? { topicIDs: [selectedTopic.topic_id] } : {});
      if (request !== sequence.current) return;
      if (!selectedTopic) setPrevious(undefined);
      else if (!previous && payload) setPrevious({ payload, query, applied, sort, source, scroll, opener });
      setApplied(text);
      setPayload(result);
      setTopic(selectedTopic);
      setSelectedID("");
      setSource("all");
      setInspectorOpen(false);
    } catch (cause) {
      if (request !== sequence.current) return;
      setFailed({ topic: selectedTopic, text });
      setError(cause instanceof Error ? cause.message : "Recall failed.");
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
  const selected = results.find((item) => item.evidence_id === selectedID);
  const index = results.indexOf(selected!);

  return <section className="knowledge-explorer workspace-recall" aria-label="Knowledge explorer">
    <section className="knowledge-results-panel" aria-label="Recall results">
      <form className="knowledge-commandbar" onSubmit={submit}>
        <Label className="sr-only" htmlFor="recall-query">Keyword</Label>
        <div className="search-input-wrap large"><Search size={17} aria-hidden="true" /><Input className="border-0 bg-transparent px-0 focus-visible:outline-none" id="recall-query" aria-label="Keyword" placeholder="Search evidence..." value={query} onChange={(event) => setQuery(event.target.value)} /></div>
        <Button type="submit" disabled={loading}><Search size={16} aria-hidden="true" />Search</Button>
      </form>
      <div className="knowledge-results-toolbar">
        <div><h1>{payload ? `${results.length} of ${payload.results.length} returned results` : "Search memory"}</h1>
          {applied && <p className="section-subtitle">Results for “{applied}”</p>}
          {previous && <Button variant="ghost" onClick={back}>Back to search</Button>}{topic && <p className="section-subtitle">Topic: {topic.name}</p>}</div>
        <div className="toolbar-actions">
          <NativeSelect aria-label="Source" value={source} onChange={(event) => setSource(event.target.value)}><NativeSelectOption value="all">All sources</NativeSelectOption>{sources.map((value) => <NativeSelectOption key={value} value={value}>{value}</NativeSelectOption>)}</NativeSelect>
          <NativeSelect aria-label="Sort" value={sort} onChange={(event) => setSort(event.target.value)}><NativeSelectOption value="relevance">Relevance</NativeSelectOption><NativeSelectOption value="date">Date</NativeSelectOption></NativeSelect>

        </div>
      </div>
      {error && <div className="banner error" role="alert">{error} {failed && <Button variant="outline" onClick={() => void recall(failed.topic, failed.text)}>Retry</Button>}</div>
      }{payload && payload.search_states.evidence !== "current" && <p role="status">Evidence search state: {payload.search_states.evidence}</p>}
      {payload?.degradations.map((item, index) => <div className="banner warning" role="status" key={`${item.code}-${index}`}>{item.message}</div>)}
      {payload && payload.conflicts.length > 0 && <div className="banner warning" role="status">{payload.conflicts.length} Evidence conflicts are included in this recall.</div>}
      {loading ? <LoadingState label="Searching evidence" /> : !payload ? (error ? null : <div className="table-placeholder">Enter a question or phrase to find up to ten relevant records.</div>) : results.length === 0 ? <div className="table-placeholder">No recall results</div> :
        <div ref={list} className="knowledge-list compact-list" role="listbox" aria-label="Recall result list">{results.map((item) =>
          <article key={item.evidence_id} role="option" aria-selected={item.evidence_id === selected?.evidence_id} tabIndex={0}
            className={item.evidence_id === selected?.evidence_id ? "knowledge-item knowledge-result-option selected" : "knowledge-item knowledge-result-option"}
            onClick={() => { setSelectedID(item.evidence_id); setInspectorOpen(true); }}
            onKeyDown={(event) => { if (event.key === "Enter" || event.key === " ") { event.preventDefault(); setSelectedID(item.evidence_id); setInspectorOpen(true); } }}>
            <div className="result-kicker"><FileText size={15} aria-hidden="true" /><span className="status-pill neutral">{destination(item)}</span><span>Rank {item.rank}</span></div>
            <p>{item.context}</p>{item.context_truncated && <small>Context truncated</small>}<div className="result-meta-row"><span>Source: {sourceLabel(item)}</span><time>{item.created_at ? new Date(item.created_at).toLocaleString() : "Unknown date"}</time></div>
          </article>)}</div>}
      {payload && payload.related_topics.length > 0 && <section className="inspector-section" aria-label="Related topics"><h3>Related topics</h3>{payload.related_topics.map((item) =>
        <div key={item.topic_id}><Button id={`related-${item.topic_id}`} variant="outline" type="button" disabled={loading} onClick={() => void recall(item)}>{item.name} · {item.eligible_evidence_count} Evidence</Button><p>{item.description}</p></div>)}</section>}
      {payload?.topics_truncated && <p role="status">More related topics are available.</p>}
    </section>
    <ResponsiveInspector compact open={inspectorOpen} onOpenChange={setInspectorOpen} title="Evidence details"
      restoreFocus={() => list.current?.querySelector<HTMLElement>('[aria-selected="true"]')?.focus()}>
      {selected ? <div className="inspector-card"><h3>Evidence</h3><p className="whitespace-pre-wrap">{selected.context}</p>{selected.context_truncated && <p role="status">Context truncated</p>}<dl className="evidence-list">
        <div><dt>ID</dt><dd className="font-mono break-all">{selected.evidence_id}</dd></div><div><dt>Source</dt><dd>{sourceLabel(selected)}</dd></div>
        <div><dt>Destination</dt><dd>{destination(selected)}</dd></div><div><dt>Created</dt><dd>{selected.created_at || "Unknown date"}</dd></div><div><dt>Rank</dt><dd>{selected.rank}</dd></div>
        <div><dt>Equivalent Evidence</dt><dd>{selected.equivalent_evidence_ids.join(", ") || "None"}{selected.equivalents_truncated ? " (truncated)" : ""}</dd></div>
      </dl><div className="drawer-footer">
        <Button variant="outline" disabled={index <= 0} onClick={() => setSelectedID(results[index - 1].evidence_id)}>Previous</Button>
        <Button variant="outline" disabled={index >= results.length - 1} onClick={() => setSelectedID(results[index + 1].evidence_id)}>Next</Button>
      </div></div> : <div className="table-placeholder compact">Select a result</div>}
    </ResponsiveInspector>
  </section>;
}

function sourceLabel(item: RecallEvidenceContext) { return item.source || item.source_type || "Unknown source"; }

function destination(item: RecallEvidenceContext) {
  return item.space_kind === "team_shared" ? "Team shared" : item.space_kind === "private" ? "Private" : "Unknown destination";
}
