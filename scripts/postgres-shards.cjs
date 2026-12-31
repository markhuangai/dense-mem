"use strict";

const fs = require("node:fs");
const path = require("node:path");
const { createHash } = require("node:crypto");
const seed = require("./postgres-timing-seed.json");
const measurements = ["Coalescing", "RevalidationDiscovery"].map(
  name => `repository/TestOntologyMaintenance${name}Measurement`);
const TARGET = 22 * 60_000;
const digest = value => createHash("sha256").update(typeof value === "string" || Buffer.isBuffer(value) ? value : JSON.stringify(value)).digest("hex");
const compare = (a, b) => a < b ? -1 : a > b ? 1 : 0;
const key = row => row.package + "/" + row.name;
const validTime = n => Number.isSafeInteger(n) && n >= 0 && n <= 1_800_000;

const areas = {
  topics: "Topics", access: "Access & privacy", database: "Database & upgrades",
  memory: "Memory writes & sessions", recall: "Recall & search",
  operations: "Server & operations", transfer: "Team transfer", redis: "Redis coordination",
};
const purposes = {functional:"Functional", recovery:"Concurrency & recovery", load:"Measurements & load"};

function classification({id,area,purpose}) {
  if (typeof area !== "string" || !Object.hasOwn(areas,area) ||
      typeof purpose !== "string" || !Object.hasOwn(purposes,purpose))
    throw Error("Missing or invalid integration classification for " + id + ". Update the source branch from main and classify every precheck.");
  return {area,purpose};
}

function readRegistry(root, includeCapability=false, development=false) {
  const dir = path.resolve(root, "scripts/e2e-db-cases");
  if (development && !fs.existsSync(dir)) throw Error("Missing integration registry. Update the source branch from main.");
  if (fs.realpathSync(dir) !== dir) throw Error("unsafe registry directory");
  const rows = [], ids = new Set();
  for (const file of fs.readdirSync(dir).filter(f => f.endsWith(".json")).sort()) {
    const entry = path.join(dir, file);
    const info = fs.lstatSync(entry);
    if (!/^[a-z0-9_-]+\.json$/.test(file) || !info.isFile() || info.size > 2_000_000) throw Error("unsafe registry entry");
    const fragment = JSON.parse(fs.readFileSync(entry));
    if (fragment.version !== 1 || fragment.capability !== file.slice(0, -5) || !Array.isArray(fragment.cases)) throw Error("invalid registry");
    for (const item of fragment.cases) {
      if (ids.has(item.id) || ids.size >= 10000 || !["precheck", "scenario"].includes(item.phase)) throw Error("duplicate or invalid registry entry");
      ids.add(item.id);
      if (item.phase !== "precheck") continue;
      const name = typeof item.id === "string" && /^[-\w]+\/(Test\w+)$/.exec(item.id)?.[1];
      const subs = item.required_subtests ?? [];
      if (!name || item.id.length > 320 || item.run !== "^" + name + "$" || !/^\.\/[\w/-]+$/.test(item.package) ||
          !Array.isArray(subs) || subs.length > 128 || subs.some(s => !/^[\w/-]{1,256}$/.test(s)) ||
          new Set(subs).size !== subs.length) throw Error("invalid precheck identity");
      // Automatic coverage and fork proofs retain their original execution identity.
      rows.push({id:item.id, name, package:item.package, subs,
        ...(includeCapability ? {capability:fragment.capability} : {}),
        ...(development ? classification(item) : {})});
    }
  }
  return rows;
}

function percentile(values, p) {
  return values.toSorted((a,b) => a-b)[Math.ceil(values.length*p)-1];
}

function median(values) {
  const ordered = values.toSorted((a,b) => a-b);
  const middle = Math.floor(values.length/2);
  return values.length % 2 ? ordered[middle] : Math.round((ordered[middle-1]+ordered[middle])/2);
}

function estimates(rows, history, coverage) {
  const timings = new Map(), packages = new Map(), counts = new Map();
  for (const row of rows) {
    const pkg = row.package;
    counts.set(pkg, (counts.get(pkg) || 0) + 1);
    const values = history.map(h => h.times[key(row)]).filter(validTime);
    const initial = !coverage && seed.milliseconds[row.id];
    const time = values.length ? median(values) : initial && initial[0] === pkg ? initial[1] : undefined;
    if (!validTime(time)) continue;
    timings.set(row.id, Math.max(1,time));
    if (!packages.has(pkg)) packages.set(pkg, []);
    packages.get(pkg).push(time);
  }
  const global = percentile([...timings.values()], .9) || 30_000;
  for (const row of rows) {
    if (timings.has(row.id)) continue;
    const local = packages.get(row.package);
    const cold = coverage && !local && (row.package === "./internal/topics/postgres" || row.package === "./internal/transfer/postgres");
    const estimate = cold ? Math.ceil(1_334_000/counts.get(row.package)) : local ? percentile(local,.9) : global;
    timings.set(row.id, Math.max(11000, estimate));
  }
  return Object.fromEntries(timings);
}

// A worker pays for a new package once, then only for each additional Go batch.
function pack(rows, times, count, coverage, overhead) {
  const bins = Array.from({length:count}, (_,i) => ({
    part: coverage ? "postgres-"+i : String(i), stages:[[]], loads:new Map(), counts:new Map(),
    total:0, peak:0, setup:overhead, predicted:overhead,
  }));
  const units = new Map();
  for (const row of rows) {
    const isolated = coverage ? -1 : measurements.indexOf(row.id);
    if (isolated >= 0) {
      const bin = bins[isolated];
      bin.stages.unshift([row.id]);
      bin.setup += 95000 + times[row.id];
      bin.predicted = bin.setup;
      continue;
    }
    // One -run expression is shared by all packages in a coverage invocation.
    if (!units.has(row.name)) units.set(row.name, []);
    units.get(row.name).push(row);
  }
  const ordered = Array.from(units.values(), group => ({group, cost:group.reduce((s,r)=>s+times[r.id],0)}))
    .sort((a,b) => b.cost-a.cost || compare(a.group[0].id,b.group[0].id));
  for (const {group, cost} of ordered) {
    let best;
    for (const bin of bins) {
      let extra = 0, affinity = 0, peak = bin.peak;
      for (const row of group) {
        const n = bin.counts.get(row.package) || 0;
        if (n) affinity++;
        if (!coverage) extra += n === 0 ? 4000 : n%40 === 0 ? 2000 : 0;
        peak = Math.max(peak, (bin.loads.get(row.package) || 0) + times[row.id]);
      }
      const total = bin.total + cost + extra;
      const predicted = bin.setup + (coverage ? Math.max(peak,Math.ceil(total/4)) : total);
      if (!best || predicted < best.predicted || (predicted === best.predicted && affinity > best.affinity))
        best = {bin, total, peak, predicted, affinity};
    }
    const {bin, total, peak, predicted} = best;
    Object.assign(bin,{total,peak,predicted});
    for (const row of group) {
      bin.stages.at(-1).push(row.id);
      bin.loads.set(row.package, (bin.loads.get(row.package) || 0) + times[row.id]);
      bin.counts.set(row.package, (bin.counts.get(row.package) || 0) + 1);
    }
  }
  return bins.map(({part,stages,predicted}) => ({part,stages:stages.map(s=>s.sort()),predicted}));
}

function schedule(lane, inventory, history = [], fixedSeven = false) {
  if (["combined","instrumented","precheck","development","fork"].includes(lane)) return sourcePlan(lane,inventory,history);
  const coverage = lane === "coverage";
  const rows = inventory.toSorted((a,b)=>compare(a.id,b.id));
  if (!["coverage","e2e"].includes(lane) || !rows.length || new Set(rows.map(key)).size !== rows.length ||
      new Set(rows.map(r=>r.id)).size !== rows.length || (!coverage && !measurements.every(id=>rows.some(r=>r.id===id))))
    throw Error("invalid or incomplete PostgreSQL inventory");
  const times = estimates(rows,history,coverage);
  const start = coverage ? (history.length ? 1 : 2) : (fixedSeven || history.length ? 7 : 8);
  const limit = coverage ? 3 : fixedSeven ? 7 : 10;
  const residuals = history.flatMap(h=>h.overheads || []).filter(validTime);
  const overhead = residuals.length ? median(residuals) : coverage ? 150000 : 109000;
  let choice;
  for (let count=start;count<=limit;count++) {
    const workers = pack(rows,times,count,coverage,overhead);
    if (workers.some(w=>w.stages.some(s=>!s.length))) continue;
    const peak = Math.max(...workers.map(w=>w.predicted));
    if (!choice || peak < choice.peak) choice={workers,peak};
    if (peak<=TARGET) break;
  }
  if (!choice || JSON.stringify(choice.workers.flatMap(w=>w.stages.flat()).sort()) !== JSON.stringify(rows.map(r=>r.id)))
    throw Error("no complete PostgreSQL assignment");
  if (coverage) choice.workers.unshift({part:"core",stages:[]});
  const indivisible = rows.find(r=>overhead + times[r.id] +
    (coverage ? 0 : measurements.includes(r.id) ? 95000 : 4000) > TARGET);
  const cause = choice.peak <= TARGET ? null : indivisible ? "indivisible: "+indivisible.id : "worker cap";
  return {lane, rows, times, overhead, cap:limit, cause, ...choice};
}


// Keep legacy plan decoding separate. All newly issued plans use this packer.
function selectCases(root, selectors, development=false) {
  const inventory = readRegistry(root, true, development);
  if (development && !inventory.length) throw Error("No integration prechecks. Update the source branch from main.");
  if (selectors.length === 1 && selectors[0] === "all") {
    if (!measurements.every(id=>inventory.some(r=>r.id===id))) throw Error("incomplete measurement inventory");
    return inventory;
  }
  const selected = new Set();
  for (const selector of selectors) {
    if (/^\d+$/.test(selector)) throw Error("Numbered selections retired. Use topics, an exact case ID or all.");
    const matches = inventory.filter(r => r.capability === selector || r.id === selector ||
      development && (selector === "area:"+r.area || selector === "purpose:"+r.purpose ||
        selector === "area:"+r.area+"/"+r.purpose));
    if (!matches.length) throw Error("unknown integration selector or empty group: " + selector.slice(0,320));
    for (const row of matches) {
      if (selected.has(row.id)) throw Error("duplicate integration case: " + row.id);
      selected.add(row.id);
    }
  }
  if (!selected.size) throw Error("empty PostgreSQL selection");
  return inventory.filter(r => selected.has(r.id));
}

const separateModes = new Set([
  // Only the coverage host has the Docker CLI for owned-container stats.
  "./cmd/eval-runner/TestBootstrapSeedIdentityAndCredentialRejection",
  // Both lock recovery tests assert sub-second completion.
  "./internal/topics/postgres/TestOntologyMaintenanceFinalizationCancellationAndDiscovery",
  "./internal/topics/postgres/TestOntologyMaintenanceRevalidationRecovery",
]);

function joinInventory(prechecks, profiles) {
  const available = new Map(profiles.map(row => [key(row),row]));
  if (available.size !== profiles.length) throw Error("overlapping coverage policies");
  const rows = prechecks.map(row => {
    const match = available.get(key(row));
    // Instrumentation changes the workload for measurements and pacing assertions.
    if (!match || separateModes.has(key(row)) || /Measurement|Pacing/.test(row.name)) return row;
    available.delete(key(row));
    return {...row, profile:match.profile};
  });
  return rows.concat([...available.values()].map(row => ({...row, coverageOnly:true})));
}

const sampleKey = row => (row.profile ? row.profile + ":" : "") + key(row);
const batchKey = row => row.package + ":" + (row.profile || "plain");
const setupCost = (row,n) => n % 40 ? 0 : (row.profile ? 9000 : 4000);
const stageCost = 95000;
// Official golang:1.26.12-bookworm multi-platform index.
const SOURCE_RUNNER = "golang@sha256:d82c8c8dab5c865232fec0667bc1d1e7796800739ec1cac0c9ba88dd744adeb0";
const residual = (sample,coverage) => medianOrZero((coverage ? sample.coverageOverheads : sample.overheads) || []);

function assign(rows, times, count, overhead, prefix, samples) {
  const bins = Array.from({length:count}, (_,i) => ({
    part:prefix+i, stages:[], predicted:overhead, setup:overhead, cases:[], batches:new Map(),
    replay:samples.map(s=>Math.max(prefix==="postgres-"?150000:109000,residual(s,prefix==="postgres-"))),
  }));
  const selected = measurements.filter(id => rows.some(r=>r.id===id));
  function charge(bin, row, extra) {
    bin.setup += extra;
    bin.predicted += times[row.id] + extra;
    samples.forEach((s,i) => {
      const t = s.times[sampleKey(row)];
      bin.replay[i] += (validTime(t) ? t : times[row.id]) + extra;
    });
  }
  for (const [i,id] of selected.entries()) {
    bins[i].stages.push([id]);
    charge(bins[i],rows.find(r=>r.id===id),stageCost);
  }
  const ordered = rows.filter(r=>!selected.includes(r.id))
    .sort((a,b)=>times[b.id]-times[a.id] || compare(a.id,b.id));
  for (const row of ordered) {
    let best, cost=Infinity;
    const batch = batchKey(row);
    for (const bin of bins) {
      const next = Math.max(bin.predicted,...bin.replay) + setupCost(row,bin.batches.get(batch)||0);
      if (next<cost || (next===cost && bin.batches.has(batch) && !best.batches.has(batch))) {
        best=bin;
        cost=next;
      }
    }
    const n=best.batches.get(batch)||0;
    charge(best,row,setupCost(row,n));
    best.batches.set(batch,n+1);
    best.cases.push(row.id);
  }
  return bins.map(({part,stages,cases,predicted,setup,replay})=>({
    part, setup, batchSetup:setup-overhead, stages:cases.length ? [...stages,cases.sort()] : stages,
    predicted:Math.max(predicted,...replay),
  }));
}

function minimumJobs(rows) {
  return Math.max(1,rows.filter(r=>measurements.includes(r.id)).length);
}

function sizeJobs(rows, times, overhead, slots, prefix, history, capacity=255, firstFit=false) {
  if (!rows.length) return {workers:[],peak:0,waves:0,finish:0};
  const limit = Math.min(capacity,rows.length);
  const minimum = minimumJobs(rows);
  // Leave indivisible tests alone even if the other work could fit beside them.
  const pinned = rows.filter(r=>times[r.id]+overhead+(measurements.includes(r.id)?stageCost:setupCost(r,0))>TARGET);
  const rest=pinned.length && pinned.length<limit ? rows.filter(r=>!pinned.includes(r)) : [];
  if (pinned.length && rest.length && limit-pinned.length>=(firstFit ? minimumJobs(rest) : 1)) {
    const smaller=sizeJobs(rest,times,overhead,slots,prefix,history,limit-pinned.length,firstFit);
    const workers=[...pinned.map(row=>assign([row],times,1,overhead,prefix,history)[0]),...smaller.workers];
    const queue=Array(slots).fill(0);
    for (const [i,w] of workers.entries()) {
      w.part=prefix+i;
      queue[queue.indexOf(Math.min(...queue))]+=w.predicted;
    }
    return {workers,peak:Math.max(...workers.map(w=>w.predicted)),finish:Math.max(...queue),waves:Math.ceil(workers.length/slots)};
  }
  if (limit<minimum) throw Error("insufficient capacity for PostgreSQL measurement stages");
  const floor = Math.max(...rows.map(r=>times[r.id]+overhead+
    (measurements.includes(r.id)?stageCost:setupCost(r,0))));
  const total = rows.reduce((sum,r)=>sum+times[r.id],0);
  const lower = Math.min(limit,Math.max(minimum,Math.ceil(total/Math.max(1,TARGET-overhead))));
  let best;
  for (let count=lower;count<=limit;count++) {
    const workers=assign(rows,times,count,overhead,prefix,history);
    if (workers.some(w=>!w.stages.length)) break;
    const queue=Array(slots).fill(0);
    for (const w of workers) queue[queue.indexOf(Math.min(...queue))]+=w.predicted;
    const peak=Math.max(...workers.map(w=>w.predicted));
    const finish=Math.max(...queue), cost=workers.reduce((sum,w)=>sum+w.predicted,0);
    const fit=peak<=Math.max(TARGET,floor);
    if (!best || fit&&!best.fit || fit===best.fit && (
        !fit && peak<best.peak || (fit || peak===best.peak) &&
        (finish<best.finish || finish===best.finish && cost<best.cost))) {
      best={workers,peak,finish,cost,fit,waves:Math.ceil(count/slots)};
    }
    // Development shares its slots across groups. Never optimize one group for all seven slots.
    if (firstFit && fit) break;
    // No larger matrix can finish sooner once its setup alone erases the gain.
    if (best.fit && (total+(count+1)*overhead)/slots>=best.finish) break;
  }
  if (!best) throw Error("no complete PostgreSQL matrix within platform limits");
  return best;
}

function developmentJobs(rows,times,overhead,slots,history,capacity=255) {
  const groups = Object.groupBy(rows, row => {
    const {area,purpose} = classification(row);
    return areas[area]+" · "+purposes[purpose];
  });
  // Reserve a place for every group, including both fresh measurement stages.
  let spare = capacity - Object.values(groups).reduce((n,items)=>n+minimumJobs(items),0);
  if (spare<0) throw Error("insufficient capacity for integration groups");
  const workers = [];
  for (const group of Object.keys(groups).sort()) {
    const items=groups[group], minimum=minimumJobs(items);
    const sized=sizeJobs(items,times,overhead,slots,"source-",history,minimum+spare,true);
    spare -= sized.workers.length-minimum;
    sized.workers.forEach((worker,i)=>{
      const suffix = sized.workers.length===1 ? "" : " · "+(i+1)+"/"+sized.workers.length;
      workers.push({...worker,group,name:"Development integration · "+group+suffix});
    });
  }
  // Stable ties retain the sorted group and local part order.
  workers.sort((a,b)=>b.predicted-a.predicted);
  const queue=Array(slots).fill(0);
  workers.forEach((worker,i)=>{
    worker.part="source-"+i;
    queue[queue.indexOf(Math.min(...queue))]+=worker.predicted;
  });
  return {workers,peak:Math.max(...workers.map(w=>w.predicted)),waves:Math.ceil(workers.length/slots),
    finish:Math.max(...queue),cost:workers.reduce((sum,w)=>sum+w.predicted,0)};
}

function sourcePlan(lane, inventory, history=[]) {
  const rows=inventory.toSorted((a,b)=>compare(a.id,b.id));
  const source=rows.filter(r=>!r.coverageOnly), coverage=rows.filter(r=>r.coverageOnly);
  if (!rows.length || new Set(rows.map(r=>r.id)).size!==rows.length ||
      new Set(rows.map(r=>sampleKey(r))).size!==rows.length ||
      (lane!=="development" && lane!=="instrumented" && !measurements.every(id=>source.some(r=>r.id===id))) ||
      (lane==="combined" || lane==="instrumented") && (source.some(r=>r.profile) ||
        !["ordinary","evidence_only","audit","session","parallel","storage"].every(p=>coverage.some(r=>r.profile===p))))
    throw Error("incomplete PostgreSQL source or coverage inventory");
  const times={}, cold=[];
  const known=new Map();
  for (const r of rows) {
    const samples=history.map(h=>h.times[sampleKey(r)]).filter(validTime);
    const initial=seed.milliseconds[r.id];
    if (samples.length) times[r.id]=Math.max(1,Math.ceil(median(samples)*1.15));
    else if (initial?.[0]===r.package) times[r.id]=Math.ceil(initial[1]*(r.profile?1.35:1.15));
    else {cold.push(r);continue;}
    if (!known.has(batchKey(r))) known.set(batchKey(r),[]);
    known.get(batchKey(r)).push(times[r.id]);
  }
  for (const r of cold) times[r.id]=Math.max(11000,percentile(known.get(batchKey(r))||[],.9)||30000);
  const overhead=Math.max(109000,medianOrZero(history.map(h=>residual(h,false))));
  const coverageOverhead=Math.max(150000,medianOrZero(history.map(h=>residual(h,true))));
  const slots=["development","fork"].includes(lane)?7:10;
  if (lane==="development" && coverage.length) throw Error("unexpected coverage-only Development case");
  const db=lane==="development" ? developmentJobs(source,times,overhead,slots,history)
    : sizeJobs(source,times,overhead,slots,"source-",history);
  const cov=sizeJobs(coverage,times,coverageOverhead,10,"postgres-",history);
  const workers=[...db.workers,...cov.workers];
  if (digest(workers.flatMap(w=>w.stages.flat()).sort())!==digest(rows.map(r=>r.id)))
    throw Error("PostgreSQL assignment differs from requested inventory");
  if (["combined","instrumented"].includes(lane)) workers.unshift({part:"core",stages:[]});
  const peak=Math.max(db.peak,cov.peak);
  const large=rows.filter(r=>times[r.id]+(r.coverageOnly?coverageOverhead:overhead)+(measurements.includes(r.id)?stageCost:setupCost(r,0))>TARGET);
  return {lane,runner:SOURCE_RUNNER,rows,times,workers,peak,overhead,coverageOverhead,slots,waves:[db.waves,cov.waves],finish:Math.max(db.finish,cov.finish),
    ...(lane==="development" ? {cost:db.cost} : {}),
    cap:255,cold:cold.map(r=>r.id),cause:peak<=TARGET?null:large.length?"indivisible: "+large[0].id:"capacity"};
}
function medianOrZero(values) { return values.length ? median(values) : 0; }

function manualPlan(root, lane, selectors) {
  if (!["fork","development"].includes(lane)) throw Error("invalid manual PostgreSQL lane");
  const development=lane==="development";
  const plan=sourcePlan(lane,selectCases(root,selectors,development));
  const hash=digest(plan);
  const include=plan.workers.map(({part,name,group,stages})=>({
    shard:Number(part.slice(7)),hash,...(development ? {name,group,count:stages.flat().length} : {}),
  }));
  return {plan,hash,matrix:{include}};
}

module.exports = { SOURCE_RUNNER, selectCases, manualPlan, joinInventory, sampleKey, pack, schedule, readRegistry, digest, validTime, key, TARGET, measurements };

if (require.main === module) {
  const plan = schedule("e2e", readRegistry(process.argv[2]), [], true);
  if (plan.peak>TARGET) console.error(JSON.stringify({event:"postgres_capacity",level:"WARN",peak:plan.peak,target:TARGET}));
  for (const worker of plan.workers) console.log(worker.stages.map(stage=>"cases:"+stage.join(",")).join("|"));
}
