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

function readRegistry(root) {
  const dir = path.resolve(root, "scripts/e2e-db-cases");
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
      const name = /^[-\w]+\/(Test\w+)$/.exec(item.id)?.[1];
      const subs = item.required_subtests ?? [];
      if (!name || item.id.length > 320 || item.run !== "^" + name + "$" || !/^\.\/[\w/-]+$/.test(item.package) ||
          !Array.isArray(subs) || subs.length > 128 || subs.some(s => !/^[\w/-]{1,256}$/.test(s)) ||
          new Set(subs).size !== subs.length) throw Error("invalid precheck identity");
      rows.push({ id: item.id, name, package: item.package, subs });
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

module.exports = { pack, schedule, readRegistry, digest, validTime, key, TARGET, measurements };

if (require.main === module) {
  const plan = schedule("e2e", readRegistry(process.argv[2]), [], true);
  if (plan.peak>TARGET) console.error(JSON.stringify({event:"postgres_capacity",level:"WARN",peak:plan.peak,target:TARGET}));
  for (const worker of plan.workers) console.log(worker.stages.map(stage=>"cases:"+stage.join(",")).join("|"));
}
