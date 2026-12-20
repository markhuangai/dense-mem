"use strict";

const fs = require("node:fs");
const path = require("node:path");
const { execFileSync } = require("node:child_process");
const { createInterface } = require("node:readline");
const { digest, validTime, key, readRegistry } = require("./postgres-shards.cjs");
const policy = require("./postgres-coverage.json");

function loadPlan(env = process.env) {
  const bytes = fs.readFileSync(env.PG_PLAN_FILE);
  const plan = JSON.parse(bytes);
  const source = execFileSync("git",["rev-parse","HEAD"],{encoding:"utf8"}).trim();
  if (digest(bytes) !== env.PG_PLAN_HASH || plan.source !== source || plan.run !== env.GITHUB_RUN_ID ||
      plan.lane !== env.PG_LANE || plan.image !== (env.IMAGE || "")) throw Error("wrong PostgreSQL plan, source, run or image");
  return plan;
}

function selection(plan, part) {
  const worker = plan.workers.find(w=>w.part===part);
  if (!worker) throw Error("unknown planned producer");
  const ids = new Set(worker.stages.flat());
  const rows = plan.rows.filter(r=>ids.has(r.id));
  if (ids.size !== rows.length || (part!=="core" && !ids.size)) throw Error("invalid planned producer selection");
  return {worker,rows};
}

function goArgs(plan, part) {
  const {rows} = selection(plan,part);
  const packages = policy.packages.filter(pkg=>rows.some(r=>r.package===pkg) ||
    (part==="postgres-0" && !plan.rows.some(r=>r.package===pkg)));
  if (!rows.length || !packages.length || rows.some(r=>!/^Test\w+$/.test(r.name))) throw Error("unsafe coverage selection");
  return ["^("+rows.map(r=>r.name).join("|")+")$", ...packages];
}

function profileSeal(dir, part, identity) {
  const expected = part==="core" ? {
    ".":["go-root-complete.raw","go-e2e-complete.raw"],
    "postgres-support":["go-evidence-only-complete.raw","go-audit-complete.raw","go-session-complete.raw","go-postgres-parallel.raw"]
  } : {".":["go-postgres-complete.raw"]};
  const sums = {};
  for (const [folder,files] of Object.entries(expected)) {
    const read = name => fs.readFileSync(path.join(dir,folder,name));
    if (String(read("identity.txt"))!==identity) throw Error(`coverage identity mismatch ${part}/${folder}`);
    const hashes = files.map(file=>{
      const bytes = read(file);
      if (bytes.subarray(0,13).toString()!=="mode: atomic\n") throw Error("invalid atomic coverage profile");
      return digest(bytes)+"  "+file;
    }).sort();
    if (String(read("profiles.sha256")).trimEnd().split("\n").sort().join("\n")!==hashes.join("\n"))
      throw Error(`coverage checksum mismatch ${part}/${folder}`);
    sums[folder] = hashes;
  }
  return digest(sums);
}

function validateReceipt(plan, part, attempt, receipt, hash) {
  const {worker,rows} = selection(plan,part);
  const expected = rows.map(key).sort();
  const actual = Object.keys(receipt.times).sort();
  if (receipt.plan!==hash || receipt.source!==plan.source || receipt.run!==plan.run ||
      receipt.image!==plan.image || receipt.part!==part || receipt.attempt!==attempt ||
      receipt.cleanup!==worker.stages.length && plan.lane==="e2e" ||
      digest(expected)!==digest(actual) || !Object.values(receipt.times).every(validTime) ||
      (plan.lane==="coverage" && !/^[a-f0-9]{64}$/.test(receipt.profiles)))
    throw Error(`invalid producer evidence for ${part} attempt ${attempt}, expected ${expected.length} roots, observed ${actual.length}`);
}

async function collect(plan,part,lines,start=Date.now()) {
  const {worker,rows} = selection(plan,part);
  const coverage = plan.lane==="coverage";
  const expected = new Map(rows.map(r=>[key(r),r]));
  const diagnostics = coverage && require("./e2e-redact-diagnostics.mjs").createRedactor(
    [process.env.GITHUB_TOKEN, process.env.GH_TOKEN, process.env.CLOUDFLARE_API_TOKEN],
    chunk => process.stderr.write(chunk));
  const times = {}, subtests = new Set(), passed = new Set(), packages = {};
  let cleanup=0, first, batch;
  for await (const line of lines) {
    if (!coverage) process.stdout.write(line+"\n");
    if (!line.startsWith("{")) continue;
    const event = JSON.parse(line);
    if (coverage && (event.Action==="output" || event.Action==="build-output")) {
      diagnostics.write(event.Output);
      continue;
    }
    if (event.event==="postgres_stage_cleanup" && event.outcome==="passed") {cleanup++;continue;}
    if (event.event==="database_batch_progress") {
      if (event.outcome==="started") {
        if (batch || !event.cases.length || event.cases.length>40) throw Error("invalid batch start");
        batch=event;
      } else {
        if (!batch || event.outcome!=="passed" || event.package!==batch.package ||
            digest(batch.cases)!==digest(event.cases)) throw Error("interrupted PostgreSQL batch");
        for (const id of event.cases) {
          if (passed.has(id) || !worker.stages[cleanup]?.includes(id)) throw Error("unexpected batch assignment");
          passed.add(id);
        }
        batch=undefined;
      }
      continue;
    }
    if (!event.Test) {
      if (event.Package && event.Action==="pass") packages[event.Package]=Math.round(event.Elapsed*1000);
      continue;
    }
    if (event.Action==="run") first ??= Date.now()-start;
    if (!["pass","fail","skip"].includes(event.Action)) continue;
    const [name,...suffix] = event.Test.split("/");
    const matches = rows.filter(r=>r.name===name && (event.Package===r.package || event.Package.endsWith(r.package.slice(1))));
    if (matches.length!==1) throw Error("unexpected PostgreSQL root in Go results");
    const row=matches[0], id=key(row);
    if (suffix.length) {
      if (row.subs?.length && event.Action!=="pass") throw Error(`required subtest failed for ${id}`);
      if (event.Action==="pass") subtests.add(id+"/"+suffix.join("/"));
      continue;
    }
    if (event.Action!=="pass" || Object.hasOwn(times,id)) {
      if (coverage) diagnostics.end();
      throw Error(`duplicate, skipped or failed PostgreSQL root ${id}`);
    }
    times[id]=Math.round(event.Elapsed*1000);
  }
  if (coverage) diagnostics.end();
  for (const [id,row] of expected) {
    if (!validTime(times[id]) || (!coverage && !passed.has(row.id)) ||
        row.subs?.some(s=>!subtests.has(id+"/"+s))) throw Error(`missing required result ${id}`);
  }
  if (batch || (!coverage && cleanup!==worker.stages.length)) throw Error("incomplete PostgreSQL stage cleanup");
  return {times,cleanup,first,packages};
}

function selectArtifacts(plan, hash, root, attempt, producers) {
  const selected = new Map();
  for (const dir of fs.readdirSync(root)) {
    const m=/^go-coverage-(core|postgres-[0-2])-([1-9]\d*)-([1-9]\d*)$/.exec(dir);
    if (!m || m[2]!==plan.run || Number(m[3])>attempt || !plan.workers.some(w=>w.part===m[1]))
      throw Error("invalid coverage artifact generation");
    if ((selected.get(m[1])?.attempt || 0)<Number(m[3])) selected.set(m[1],{attempt:Number(m[3]),dir:path.join(root,dir)});
  }
  return plan.workers.map(({part})=>{
    const item=selected.get(part);
    if (!item) throw Error("missing coverage producer "+part);
    if (item.attempt!==producers[part] || item.attempt<plan.issued)
      throw Error(`coverage producer mismatch for ${part}: expected ${producers[part]}, found ${item.attempt}`);
    const receipt=JSON.parse(fs.readFileSync(path.join(item.dir,"receipt.json")));
    validateReceipt(plan,part,item.attempt,receipt,hash);
    const seal=profileSeal(item.dir,part,[plan.source,plan.run,item.attempt,""].join("\n"));
    if (receipt.profiles!==seal) throw Error("changed profile seal "+part);
    console.error(JSON.stringify({event:"coverage_selected",part,attempt:item.attempt,plan:hash,profiles:seal}));
    return item.dir;
  });
}

async function main() {
  const env=process.env, plan=loadPlan(), part=env.PG_PART, command=process.argv[2];
  if (command==="merge") {
    const dirs=selectArtifacts(plan,env.PG_PLAN_HASH,env.COVERAGE_ARTIFACT_DIR,Number(env.GITHUB_RUN_ATTEMPT),
      JSON.parse(env.PG_PRODUCER_ATTEMPTS));
    const seals=dirs.map(d=>digest(JSON.parse(fs.readFileSync(path.join(d,"receipt.json")))));
    if (env.GITHUB_OUTPUT) fs.appendFileSync(env.GITHUB_OUTPUT,"merged="+digest(seals)+"\n");
    console.log(dirs.join("\n"));
    return;
  }
  const {worker}=selection(plan,part);
  if (command==="check") return;
  if (command==="select") {
    const actual=readRegistry(process.cwd()).sort((a,b)=>a.id<b.id?-1:1);
    if (part!==process.argv[3] || digest(actual)!==digest(plan.rows)) throw Error("precheck inventory changed");
    console.log(worker.stages.map(s=>"cases:"+s.join(",")).join("|"));
    return;
  }
  if (command==="args") return console.log(goArgs(plan,part).join("\n"));
  const attempt=Number(env.GITHUB_RUN_ATTEMPT);
  const base={part,attempt,source:plan.source,image:plan.image,run:plan.run,plan:env.PG_PLAN_HASH};
  const dir=process.argv[3];
  if (command==="collect") {
    const observed=await collect(plan,part,createInterface({input:process.stdin}),Number(env.PG_START_MS));
    fs.writeFileSync(path.join(dir,"receipt.json"),JSON.stringify({...base,...observed}));
    if (plan.lane==="coverage") return;
  } else if (command==="seal") {
    const receipt=part==="core"?{...base,times:{}}:JSON.parse(fs.readFileSync(path.join(dir,"receipt.json")));
    receipt.profiles=profileSeal(dir,part,[plan.source,plan.run,attempt,""].join("\n"));
    fs.writeFileSync(path.join(dir,"receipt.json"),JSON.stringify(receipt));
  } else throw Error("unknown PostgreSQL proof action");
  const result=JSON.parse(fs.readFileSync(path.join(dir,"receipt.json")));
  validateReceipt(plan,part,attempt,result,env.PG_PLAN_HASH);
  console.log(JSON.stringify({event:"postgres_producer",...result}));
}

module.exports={selection,goArgs,validateReceipt,selectArtifacts,collect};
if(require.main===module) main().catch(error=>{
  console.error(JSON.stringify({event:"postgres_proof",level:"ERROR",part:process.env.PG_PART,hash:process.env.PG_PLAN_HASH,
    lane:process.env.PG_LANE,run_id:process.env.GITHUB_RUN_ID,attempt:process.env.GITHUB_RUN_ATTEMPT,
    stage:process.argv[2],action:process.argv[2]==="collect" ? "inspect the Go test diagnostics and rerun the failed producer" :
      "restore the frozen plan and rerun the failed producer",reason:error.message}));
  process.exitCode=1;
});
