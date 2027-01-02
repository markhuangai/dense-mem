// Authenticated production-image Recall against the disposable scenario's
// own Decision endpoint. This does not invoke a reader or a live model.
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { isDeepStrictEqual } from "node:util";

const digest = s => createHash("sha256").update(s).digest("hex");
const same = (a,b,msg) => assert(isDeepStrictEqual(a,b),msg);
const ids = r => r.results.map(row => row.evidence_id);

async function json(url, {method="GET", token, value}={}) {
  const r = await fetch(url,{method,redirect:"error",signal:AbortSignal.timeout(15000),
    headers:{...(token && {Authorization:"Bearer "+token}),...(value && {"Content-Type":"application/json"})},
    ...(value && {body:JSON.stringify(value)})});
  assert(r.ok,"controlled scenario endpoint returned HTTP "+r.status);
  return r.json();
}

// Batching may split a task, but it cannot drop, duplicate or renumber its
// questions. Indices, not asynchronous request arrival, define local order.
function scoringBatches(capture) {
  assert(Array.isArray(capture?.scored_batches) && capture.scored_batches.length>0,"no admitted scoring request was observed");
  return capture.scored_batches.map(batch => {
    assert(batch.recordedOnly, "scoring must use only the recorded-time field and instructions");
    assert(batch.vendor==="openai" && Array.isArray(batch.groups) && batch.groups.length>0 &&
      batch.groups.every(g=>g.type==="score" && /^evidence_(0|[1-9]\d*)$/.test(g.name) &&
        /^[a-f0-9]{64}$/.test(g.id_hash) && g.query_hash===batch.groups[0].query_hash && /^[a-f0-9]{64}$/.test(g.query_hash)),
      "admitted scoring batch was not bound to its Evidence and query");
    return batch.groups;
  });
}
function ordered(groups) {
  const indexed=groups.slice().sort((a,b)=>Number(a.name.slice(9))-Number(b.name.slice(9)));
  assert(indexed.length>0 && indexed.every((g,i)=>g.name==="evidence_"+i) &&
    new Set(indexed.map(g=>g.id_hash)).size===indexed.length, "scoring task lost, repeated or renumbered a candidate");
  return indexed.map(g=>g.id_hash);
}
// Evidence rank is its public array position.
// A duplicate equivalent uses the best public rank, not an extra row.
function finalRefs(result) {
  const refs = new Map();
  const add = (type,id,rank) => {
    assert(typeof id==="string" && id && Number.isInteger(rank) && rank>0,"invalid declared public reference");
    const key=type+":"+id;
    refs.set(key,Math.min(refs.get(key)??Infinity,rank));
  };
  result.results.forEach((row,i)=>{
    assert(Array.isArray(row.equivalent_evidence_ids) && typeof row.equivalents_truncated === "boolean", "missing Evidence equivalence fields");
    for (const id of [row.evidence_id,...row.equivalent_evidence_ids]) add("evidence",id,i+1);
  });
  return refs;
}

export async function verifyRerankedPolicyPair({control,controlToken,fixtureURL,inspect,args,initial,parent,descendant,
  excluded,clue,read,assessments,toggleHop,proveHop,proveFailure,seedTie,verifyScoreWithdrawal}) {
  const admin=(path,options={})=>json(control+"/control/api"+path,{token:controlToken,...options});
  const setting=async (path,key,value) => (await admin(path,value===undefined?{}:{method:"PATCH",value:{items:[{key,value}]}})).data;
  const rankKey="DECISION_RECALL_RERANKING_ENABLED";
  const ranking=v=>setting("/config/decisions",rankKey,v);
  const before=await ranking(), stored=before.items.find(row=>row.key===rankKey)?.value;
  assert(["","false","true"].includes(stored) && before.effective?.effective?.recall_reranking===false,
    "isolated Decision child did not start on the declared ordinary baseline");
  const scoreState=()=>json(fixtureURL+"/decision-fixture");
  const capture=(mode,preferred=[])=>json(fixtureURL+"/decision-fixture",{method:"POST",
    value:{mode,preferred_ids:preferred,capture_scored_groups:true}});
  const clear=()=>json(fixtureURL+"/decision-fixture",{method:"POST",value:{mode:"normal"}});
  const measured=async (extra={}, {hop=false}={})=>{
    const out=await read(extra);
    assert(!Object.hasOwn(out.result,"suggested_actions"));
    assert(typeof out.result.recall_id==="string" && /^rec_[a-f0-9-]{36}$/.test(out.result.recall_id),"invalid final Recall identifier");
    const refs=finalRefs(out.result);
    const records=inspect(out.correlationID);
    const selected=records.find(r=>r.msg==="recall_selected" && r.recall_id===out.result.recall_id);
    same(selected?.evidence_ids,ids(out.result),"protected selection differs from the public order");
    // Hop projection discards optional stages. Its final ranking is checked by proveHop.
    if (!hop) {
      const decision=records.find(r=>r.msg==="decision.reranking.selected" && r.recall_id===out.result.recall_id);
      assert(decision,"missing protected final reranking selection");
      assert(decision.selected_results.length===refs.size && decision.selected_results.every(r=>{
        const key=r.type+":"+r.id, equal=refs.get(key)===r.rank;
        return equal && refs.delete(key);
      }) && refs.size===0,"protected selection was not exactly the final public Evidence at its returned ranks");
    }
    const receipt=await scoreState();
    return {...out,batches:scoringBatches(receipt),receipt};
  };
  const question=digest(args.query), expected=[...initial,descendant].map(digest), denied=excluded.map(digest);
  assert(expected.length===11 && new Set(expected).size===11 && !initial.includes(descendant),"wrong seed for position-eleven control");
  const oneSlate=({batches},queryHash=question)=>{
    const groups=batches.flat();
    assert(groups.every(g=>g.query_hash===queryHash && !denied.includes(g.id_hash)),"scoring admitted the wrong query or an ineligible source");
    return ordered(groups);
  };
  try {
    await toggleHop(false);
    assert((await ranking("true")).effective?.effective?.recall_reranking===true,"scoring did not become effective in the serving child");
    let offset;
    await verifyScoreWithdrawal({
      arm: async () => { offset = (await capture("hold-owner-score")).exchanges.length; },
      wait: async (_round, employeeID) => {
        const until = Date.now() + 12000;
        while (Date.now() < until) {
          const state = await scoreState();
          if (state.exchanges.slice(offset).some(item => item.held && item.mode === "hold-owner-score"
            && item.candidate_hashes?.includes(digest(employeeID)))) return;
          await new Promise(resolve => setTimeout(resolve, 50));
        }
        assert.fail("no held scoring request for owner withdrawal");
      },
      release: () => capture("release-owner-score"),
    });
    assert(!(await scoreState()).exchanges.slice(offset).some(item => item.expired || item.mode === "release-owner-score"),
      "scoring expired or dispatched a new request after withdrawal");
    const initialSequence=(await assessments()).sequence;
    await capture("normal");
    const ties=await measured();
    same(oneSlate(ties),expected,"equal scores were not applied to all eleven authorized groups in order");
    same(ids(ties.result),initial,"equal scores must preserve the ordinary ten");
    await capture("ranking",[descendant]);
    const promoted=await measured();
    same(oneSlate(promoted),expected,"changing only scores changed the underlying shortlist");
    same(ids(promoted.result),[descendant,...initial.slice(0,9)],"position eleven failed to enter first or changed the stable tied suffix");
    // Later ordinary request from the same authenticated caller. A source
    // already delivered is now known, and cannot be scored or returned.
    await capture("ranking",[descendant]);
    const later=await measured({known_evidence_ids:[...args.known_evidence_ids,descendant]});
    same(oneSlate(later),initial.map(digest),"later ordinary Recall did not independently score the remaining eligible slate");
    same(ids(later.result),initial,"the later ordinary turn returned a known source or changed tie order");

    // A well-typed but incomplete batch is not a usable task, even if its
    // partial answers include the high score for the otherwise excluded item.
    await capture("partial-rerank",[descendant]);
    const incomplete=await measured();
    same(ids(incomplete.result),initial,"partial responses changed the retained authorized ordinary order");
    assert(incomplete.result.degradations?.some(d=>d.code==="decision_reranking_unavailable" && d.optional===true && d.frontier==="evidence") &&
      incomplete.receipt.scored_batches.every(b=>b.partial_answers===b.groups.length-1) &&
      incomplete.receipt.scored_batches.some(b=>b.partial_answers>0) &&
      incomplete.batches.flat().every(g=>g.query_hash===question && !denied.includes(g.id_hash)),
      "incomplete response did not preserve optional rollback, eligibility and last-good order");
    const waves=incomplete.batches.map(b=>b.map(g=>g.name+":"+g.id_hash).join(","));
    assert(new Set(waves).size<waves.length,"partial response did not exercise an actual repeat of the eligible batch");
    proveFailure(incomplete.correlationID);

    // Each space is scored separately. Inter-space RRF keeps private first
    // when each branch has rank one, even when the shared item has the answer.
    const tie=await seedTie();
    await capture("ranking",[tie.sharedID]);
    const tied=await measured({metadata_filter:tie.metadata_filter,limit:2});
    const wire=tied.batches.flat(), wantTie=[tie.privateID,tie.sharedID];
    assert(tied.batches.length===2 && tied.batches.every(b=>b.length===1 && b[0].name==="evidence_0" && b[0].query_hash===question) &&
      wantTie.every(id=>wire.some(g=>g.id_hash===digest(id))),"two eligible singleton spaces were not scored independently");
    same(ids(tied.result),wantTie,"private-first cross-space tie changed or shared answer disappeared");
    assert((await assessments()).sequence===initialSequence,"ordinary requests made a hop assessment");

    await toggleHop(true);
    await capture("normal");
    const hop=await measured({},{hop:true}), got=ids(hop.result);
    const seq=(await assessments()).events.filter(e=>e.sequence>initialSequence);
    assert(seq.length===2 && seq.every((e,i)=>e.route==="decision" && e.round===i+1) && seq[0].ids.includes(parent) &&
      seq[1].ids.includes(descendant) && seq.every(e=>excluded.every(id=>!e.ids.includes(id))),"actual assessments did not stay on one grounded eligible route");
    const target=proveHop(hop.correlationID,hop.result), targetHash=digest(target);
    assert(target!==args.query && target.includes(clue),"target query did not contain the selected grounding clue");
    const groups=hop.batches.flat();
    assert(groups.every(g=>[question,targetHash].includes(g.query_hash) && !denied.includes(g.id_hash)),
      "unexpected scoring task or disallowed group during the combined route");
    same(ordered(groups.filter(g=>g.query_hash===question)),expected,"combined initial lookup did not score the same verified local pool");
    const targets=ordered(groups.filter(g=>g.query_hash===targetHash));
    assert(targets.includes(digest(descendant)) && got.length===10 && got[0]===initial[0] && got.includes(descendant) &&
      excluded.every(id=>!got.includes(id)),"targeted lookup did not score and return eligible grounded support at the final cutoff");
  } finally {
    try { await clear(); }
    finally {
      try {
        const restored=await ranking(stored);
        assert(restored.effective?.effective?.recall_reranking===false && restored.items.find(row=>row.key===rankKey)?.value===stored,
          "reranking preference was not restored");
      } finally { await toggleHop(true); }
    }
  }
  console.log(JSON.stringify({case:"reranked_policy_pair",ordinary_turns:2,position_before:11,position_after:1,
    scored_initial_and_targeted:true,space_tie:true,final_selection_verified:true,route:"decision"}));
}
