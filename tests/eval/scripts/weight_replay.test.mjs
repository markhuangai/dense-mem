import test from "node:test";
import assert from "node:assert/strict";
import { retrievalPasses } from "../../../.github/scripts/evaluation-policy.mjs";
import { selectWeight, nominate, summarizeWeightReplay } from "./weight_replay.mjs";

function fixture(confirm = .545, control = .541, calibration = 400) {
  const passes = [];
  for (const dataset of ["hotpotqa","musique","2wikimultihopqa"]) {
    const counters = {};
    for (const split of ["cal","confirm"]) {
      const n = split === "cal" ? calibration : 1000 - calibration;
      const base = "weight_v1."+split+".";
      counters[base+"questions"]=counters[base+"parity"]=n;
      for (const arm of ["b","l","default","removed","conditional","zero","w16","w8","w4"]) {
        const k=base+arm+".";
        const value=arm==="w8" ? (split==="cal"?.56:confirm) : arm==="b" ? control : .5;
        counters[k+"d10.count"]=n;
        for (const metric of ["r1","r5","r10","text","all5","all10"]) {
          counters[k+"d10."+metric]=Math.round(n*10*(metric==="r5"?value:metric==="r10"?.8:Math.floor(n/5)/n));
        }
        counters[k+"groups"]=n-1;
        counters[k+"size.2"]=1;
        counters[k+"size.1"]=n-2;
        counters[k+"ties"]=n-2*Math.floor(n/4);
        counters[k+"wins"]=counters[k+"losses"]=Math.floor(n/4);
        counters[k+"n2"]=n+2;
        counters[k+"sum_n"]=Math.round((value-.5)*n*1e9);
        counters[k+"sum2"]=n*1e8;
      }
    }
    for (const pass of retrievalPasses) passes.push({pass,dataset,expected:1000,complete:true,
      identity:{dataset,retrieval_pass:pass,workflow_run_id:"1",run_id:"1-"+dataset+"-off-"+pass,image:"image",source_revision:"source",registry_sha256:"registry",canonical_sha256:"canonical",seed_image:"seed"},
      counters:pass.startsWith("default-fixed")?structuredClone(counters):{}});
  }
  return {evaluation_phase:"retrieval",complete:true,failures:[],passes};
}

test("one nomination, distinct groups and confirmation boundaries",()=>{
  assert.equal(retrievalPasses.length,28);
  const result=selectWeight(fixture());
  assert.equal(result.outcome,"independent_test");
  assert.equal(result.confirmation[0].w8.groups,599);
  assert.ok(result.confirmation[0].w8.standardError>0);
  for(const v of [.536,.505]) {
    const failed=selectWeight(fixture(v));
    assert.equal(failed.candidate,"w8");
    assert.equal(failed.outcome,"retain");
  }
  const flag=fixture();
  for(const p of flag.passes.filter(p=>p.dataset==="musique" && p.pass.startsWith("default-fixed"))) p.counters["weight_v1.confirm.w8.d10.text"]-=150;
  assert.equal(selectWeight(flag).outcome,"retain");
  for(const p of flag.passes.filter(p=>p.dataset!=="musique" && p.pass.startsWith("default-fixed"))) p.counters["weight_v1.confirm.w8.d10.text"]+=150;
  assert.equal(selectWeight(flag).outcome,"inconclusive");
});

test("withhold incomplete or mismatched receipts",()=>{
  for(const mutate of [a=>a.passes.splice(0,1),a=>a.passes[0].complete=false,a=>a.passes[1].identity.image="other",
    a=>delete a.passes.find(p=>p.pass==="default-fixed-1").counters["weight_v1.cal.b.d10.count"]]){
    const a=fixture();mutate(a);
    assert.equal(selectWeight(a).outcome,"inconclusive");
  }
});

test("equal pack weight and priority within the band",()=>{
  const rows=selectWeight(fixture()).calibration;
  for (const [i,row] of rows.entries()){
    row.n=i?900:100;
    row.b.r5=row.removed.r5=i?.5:.8;
  }
  assert.equal(nominate(rows),"b");
  rows.forEach(row=>row.default.r5=.5975);
  assert.equal(nominate(rows),"default");
});

function repeats(aggregate, change) {
  for (const item of aggregate.passes) {
    if (item.pass.startsWith("default-fixed")) change(item.counters, item.dataset);
  }
}

test("confirmation cannot replace a nomination and a three in 500 swing does not veto it", () => {
  const a = fixture(.545, .541, 500);
  repeats(a, (c, dataset) => {
    c["weight_v1.confirm.w4.d10.r5"] = 3000;
    if (dataset === "hotpotqa") c["weight_v1.confirm.w8.d10.all10"] -= 3 * 10;
  });
  const decision = selectWeight(a);
  assert.equal(decision.candidate, "w8");
  assert.equal(decision.outcome, "independent_test");
  repeats(a, c => { c["weight_v1.cal.default.d10.r5"] = 2800; });
  assert.equal(selectWeight(a).candidate, "default");
  assert.equal(selectWeight(a).outcome, "retain");
});

test("fractional credit by denominator and differing valid repeats", () => {
  const a = fixture();
  repeats(a, c => {
    const k = "weight_v1.confirm.w8.";
    for (const field of ["count","r1","r5","r10","text","all5","all10"]) delete c[k+"d10."+field];
    for (const d of [2,3]) {
      const prefix = k+"d"+d+".";
      c[prefix+"count"] = 300;
      c[prefix+"r5"] = d === 2 ? 301 : 500;
      c[prefix+"r10"] = 250*d;
      for (const m of ["r1","text","all5","all10"]) c[prefix+m] = 60*d;
    }
  });
  assert.equal(selectWeight(a).confirmation[0].w8.r5, 301/2/600 + 500/3/600);
  const changed = a.passes.find(item => item.pass === "default-fixed-2");
  changed.counters["weight_v1.confirm.w8.d2.r5"]++;
  assert.equal(selectWeight(a).outcome, "inconclusive");
});

test("opposing duplicate and singleton groups can exceed the uncentered second moment", () => {
  const a = fixture(.545,.541,994);
  repeats(a, c => {
    const prefix="weight_v1.confirm.";
    c[prefix+"default.d10.r5"]=20;
    const k=prefix+"w8.";
    c[k+"d10.r5"]=40;
    c[k+"wins"]=4;
    c[k+"losses"]=2;
    c[k+"ties"]=0;
    c[k+"sum_n"]=0;
    c[k+"sum2"]=8e9;
  });
  const se=selectWeight(a).confirmation[0].w8.standardError;
  assert.ok(Math.abs(se-Math.sqrt((8+8/9)*5/4)/6)<1e-12);
  repeats(a,c=>{c["weight_v1.confirm.w8.sum2"]=9e9;});
  assert.equal(selectWeight(a).outcome,"inconclusive");
});

test("split replay counts losses, groups duplicate queries and rejects malformed receipts", () => {
  const row = {
    question_id: "musique:1", policy: "single", completed: true,
    recall_at_1: 0, recall_at_5: 0, recall_at_10: 0, initial_supporting_text_coverage: 0,
    membership: { version: 1, gold_count: 4, ordinal_sha256: "a".repeat(64), candidate_union: [15], returned_top10: [0] },
    weight_replay: { version: 1, query_group: 1, rare_name: true, arms: {
      reduced: { recall: [0,0,0], text: 0, returned: [0] },
      full: { recall: [.25,.5,1], text: 1, returned: [15] },
      zero: { recall: [0,.25,.25], text: .5, returned: [1] },
      removed: { recall: [0,0,0], text: 0, returned: [0] },
    } },
  };
  const rows = [row, { ...row, question_id: "musique:2" },
    { ...row, question_id: "musique:3", weight_replay: { version: 1, excluded: "reranking" } }];
  const summary = summarizeWeightReplay(rows);
  assert.equal(summary.all.groups, 1);
  assert.equal(summary.all.standard_error, null);
  assert.equal(summary.all.displaced, 8);
  assert.equal(summary.rare_name.losses, 2);
  assert.equal(summary.four_sources.removed.r5, 0);
  assert.equal(summary.all.zero.r5, .25);
  assert.equal(summary.excluded.reranking, 1);
  assert.throws(() => summarizeWeightReplay([row,row]));
  for (const corrupt of [s => delete s.weight_replay, s => s.weight_replay.gold = "label",
    s => s.weight_replay.arms.full.returned = [16], s => s.membership.candidate_union = [1],
    s => s.weight_replay.arms.reduced.text = 1, s => s.weight_replay.arms.zero.recall[1] = .6]) {
    const copy = structuredClone(row);
    corrupt(copy);
    assert.throws(() => summarizeWeightReplay([copy]));
  }
});
