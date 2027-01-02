"use strict";

const fs = require("node:fs");
const path = require("node:path");
const { execFileSync } = require("node:child_process");
const { createInterface } = require("node:readline");
const { SOURCE_RUNNER, digest, validTime, key, readRegistry } = require("./postgres-shards.cjs");
const policy = require("./postgres-coverage.json");
const environment = "linux-amd64-go1.26.12-expanded-v1";
const modern = plan => ["combined","instrumented"].includes(plan.lane);

// Each trusted checkout computes its own digest. A missing policy is never
// evidence that a current combined or instrumented job can run the old gate.
function policyDigest() {
  return digest([policy,require("./postgres-support.json"),require("./go-expanded.json"),
    ...["postgres-shards.cjs","postgres-proof.cjs","coverage-report.sh","coverage-services.sh",
      "go-coverage.cjs","../.github/scripts/postgres-inventory.go"]
      .map(name=>fs.readFileSync(path.resolve(__dirname,name),"utf8"))]);
}

function requirePolicy(plan) {
  if ((modern(plan) || plan.reused) && (plan.environment!==environment || plan.policy!==policyDigest()))
    throw Error("incompatible expanded coverage policy");
}

function loadPlan(env = process.env) {
  const bytes = fs.readFileSync(env.PG_PLAN_FILE);
  const plan = JSON.parse(bytes);
  const source = execFileSync("git",["rev-parse","HEAD"],{encoding:"utf8"}).trim();
  if (digest(bytes) !== env.PG_PLAN_HASH || plan.source !== source || plan.run !== env.GITHUB_RUN_ID ||
      plan.lane !== env.PG_LANE || plan.image !== (env.IMAGE || "")) throw Error("wrong PostgreSQL plan, source, run or image");
  requirePolicy(plan);
  return plan;
}

function selection(plan, part) {
  requirePolicy(plan);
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

const profiles = () => ({storage:require("./go-expanded.json").storage,ordinary:{...policy,timeout:"30m",require:true},...require("./postgres-support.json")});

// Each raw file has one profile family and one package batch. Derive its name
// from the approved plan, never from an artifact's directory listing.
function profileBatches(rows) {
  const groups=new Map(), batches=[], counts={};
  for (const row of rows.filter(r=>r.profile)) {
    const group=row.package+"|"+row.profile;
    if (!groups.has(group)) groups.set(group,[]);
    groups.get(group).push(row);
  }
  for (const group of [...groups.keys()].sort()) {
    const entries=groups.get(group).sort((a,b)=>a.id<b.id?-1:1);
    const {profile,package:pkg}=entries[0];
    const rule=profiles()[profile];
    if (!rule?.packages.includes(pkg)) throw Error("invalid coverage package");
    for(let i=0;i<entries.length;i+=40) {
      const chunk=entries.slice(i,i+40);
      const index=counts[profile]||0;
      counts[profile]=index+1;
      batches.push({pkg,profile,file:profile+"-"+index+".raw",timeout:rule.timeout,
        filter:"^("+chunk.map(r=>r.name).join("|")+")$",ids:chunk.map(r=>r.id)});
    }
  }
  return batches;
}

// Keep packages in the coverage denominator even if no test matches a selector.
function coverageBatches(plan,part) {
  const batches=profileBatches(selection(plan,part).rows);
  if (part==="postgres-0") {
    for (const [profile,rule] of Object.entries(profiles())) {
      if (profile==="storage") continue; // binaries own the shipped denominator
      for (const pkg of rule.packages) {
        if (plan.rows.some(row=>row.profile===profile && row.package===pkg)) continue;
        batches.push({pkg,profile,file:profile+"-"+batches.filter(b=>b.profile===profile).length+".raw",
          timeout:rule.timeout,filter:"^$",ids:[]});
      }
    }
  }
  return batches;
}

function plannedFiles(plan, part) {
  requirePolicy(plan);
  if (part==="core") return ["go-root-complete.raw","go-e2e-complete.raw",
    "go-server.raw","go-server-zero.raw"];
  return [...new Set(coverageBatches(plan,part).map(b=>b.profile+".raw"))];
}

function profileBlocks(bytes, blocks=new Map()) {
  const lines=bytes.toString().trimEnd().split("\n");
  if (lines.shift()!=="mode: atomic" || !lines.length) throw Error("empty or invalid atomic profile");
  for (const line of lines) {
    const match=/^(.+:\d+\.\d+,\d+\.\d+ \d+) (\d+)$/.exec(line);
    if (!match || !Number.isSafeInteger(Number(match[2]))) throw Error("invalid Go coverage span");
    blocks.set(match[1],Math.max(blocks.get(match[1])||0,Number(match[2])));
  }
  return blocks;
}

function compareProfiles(before, after) {
  const expected=profileBlocks(before), actual=profileBlocks(after);
  if (expected.size!==actual.size) throw Error("coverage denominator changed");
  for (const [block,hits] of expected)
    if (!actual.has(block) || hits>0 && !actual.get(block)) throw Error("lost coverage span "+block);
}

function compactProfiles(plan,part,dir) {
  const batches=coverageBatches(plan,part);
  const raw=fs.readdirSync(dir).filter(f=>f.endsWith(".raw")).sort();
  if (digest(raw)!==digest(batches.map(b=>b.file).sort())) throw Error("unexpected or missing profile batch");
  for (const [profile,group] of Map.groupBy(batches,b=>b.profile)) {
    const blocks=new Map();
    for (const {file} of group) {
      const name=path.join(dir,file), info=fs.lstatSync(name);
      if (!info.isFile() || info.size>67108864) throw Error("unsafe batch profile");
      profileBlocks(fs.readFileSync(name),blocks);
    }
    const data=[...blocks].map(([block,hits])=>block+" "+hits+"\n").sort();
    fs.writeFileSync(path.join(dir,profile+".raw"),"mode: atomic\n"+data.join(""),{flag:"wx"});
    for (const {file} of group) fs.unlinkSync(path.join(dir,file));
  }
}

function sealedProfiles(plan,part,dir,identity,write=false) {
  if (!modern(plan)) return profileSeal(dir,part,identity);
  const files=plannedFiles(plan,part).sort();
  const actual=fs.readdirSync(dir).filter(f=>f.endsWith(".raw")).sort();
  if (digest(files)!==digest(actual)) throw Error("unexpected or missing raw profile for "+part);
  const sums=files.map(name=>{
    const file=path.join(dir,name);
    const info=fs.lstatSync(file);
    if (!info.isFile() || info.size>67108864) throw Error("unsafe profile");
    const bytes=fs.readFileSync(file);
    if (bytes.subarray(0,13).toString()!=="mode: atomic\n" || bytes.length<=13) throw Error("empty or invalid atomic profile");
    return digest(bytes)+"  "+name+"\n";
  }).join("");
  for (const [name,value] of [["identity.txt",identity],["profiles.sha256",sums]]) {
    const file=path.join(dir,name);
    if (write) fs.writeFileSync(file,value);
    else if (fs.readFileSync(file,"utf8")!==value) throw Error("coverage identity or checksum mismatch "+part);
  }
  return digest([identity,sums]);
}

function manualWorker(lane,root,selectors,shard,expected,env=process.env) {
  const {plan,hash}=require("./postgres-shards.cjs").manualPlan(root,lane,selectors);
  if (hash!==expected || !/^(0|[1-9]\d*)$/.test(shard)) throw Error("wrong manual PostgreSQL plan");
  const part="source-"+shard;
  const {worker}=selection(plan,part);
  if (lane==="development" && (worker.name!==env.INTEGRATION_NAME || env.PG_PART!==part))
    throw Error("wrong Development integration job or part");
  const actual=execFileSync("git",["-C",root,"rev-parse","HEAD"],{encoding:"utf8"}).trim();
  if (actual!==env.SOURCE || !/@sha256:[0-9a-f]{64}$/.test(env.IMAGE)) throw Error("manual source or image mismatch");
  const frozen={...plan,image:env.IMAGE,source:actual,run:env.GITHUB_RUN_ID};
  fs.writeFileSync(env.PG_PLAN_FILE,JSON.stringify(frozen),{flag:"wx"});
  const frozenHash=digest(frozen);
  console.error(JSON.stringify({event:"postgres_assignment",lane,hash,part,source:actual,image:env.IMAGE,selectors,
    ...(lane==="development" ? {level:plan.cause?"WARN":"INFO",job:worker.name,plan:frozenHash,runner:plan.runner,
      run_id:env.GITHUB_RUN_ID,attempt:env.GITHUB_RUN_ATTEMPT,workflow_sha:env.GITHUB_WORKFLOW_SHA,
      peak_ms:plan.peak,finish_ms:plan.finish,runner_ms:plan.cost,setup_ms:worker.setup} : {}),
    jobs:plan.workers.length,waves:plan.waves,estimated:worker.predicted,count:worker.stages.flat().length,cause:plan.cause}));
  return frozenHash;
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
  if (part.startsWith("source-") || modern(plan) && part.startsWith("postgres-")) {
    const required=rows.flatMap(row=>(row.subs||[]).map(s=>key(row)+"/"+s)).sort();
    if (digest(receipt.required||[])!==digest(required)) throw Error("required subtest evidence differs");
    if (part.startsWith("source-") && (plan.runner!==SOURCE_RUNNER || receipt.runner!==plan.runner))
      throw Error("missing pinned source test runner");
  }
  if (receipt.plan!==hash || receipt.source!==plan.source || receipt.run!==plan.run ||
      receipt.image!==plan.image || receipt.part!==part || receipt.attempt!==attempt ||
      receipt.cleanup!==worker.stages.length && (plan.lane==="e2e" || part.startsWith("source-")) ||
      modern(plan) && part.startsWith("postgres-") && receipt.cleanup!==1 ||
      digest(expected)!==digest(actual) || !Object.values(receipt.times).every(validTime) ||
      ((modern(plan)||plan.lane==="coverage") && !/^[a-f0-9]{64}$/.test(receipt.profiles)))
    throw Error(`invalid producer evidence for ${part} attempt ${attempt}, expected ${expected.length} roots, observed ${actual.length}`);
}

async function collect(plan,part,lines,start=Date.now()) {
  const {worker,rows} = selection(plan,part);
  const coverage = plan.lane==="coverage" || part.startsWith("postgres-");
  const expected = new Map(rows.map(r=>[key(r),r]));
  const diagnostics = coverage && require("./e2e-redact-diagnostics.mjs").createRedactor(
    [process.env.GITHUB_TOKEN, process.env.GH_TOKEN, process.env.CLOUDFLARE_API_TOKEN],
    chunk => process.stderr.write(chunk));
  const times = {}, subtests = new Set(), passed = new Set(), packages = {};
  const planned=modern(plan)&&!coverage ? profileBatches(rows) : [];
  const emitted=new Set();
  const fragments=new Map();
  // Go can split a diagnostic across many JSON Output records, interleaved
  // with output from a second test. Keep only the incomplete line per test.
  function output(event) {
    const id=event.Package+"/"+(event.Test||"");
    const value=(fragments.get(id)||"")+event.Output;
    const end=value.lastIndexOf("\n")+1;
    if (end && diagnostics) diagnostics.write(value.slice(0,end));
    if (value.length-end>262144 || fragments.size>1024) throw Error("incomplete diagnostic capture exceeds bound");
    if (end===value.length) fragments.delete(id);
    else fragments.set(id,value.slice(end));
  }
  let cleanup=0, first, batch;
  for await (const line of lines) {
    if (!coverage) process.stdout.write(line+"\n");
    if (!line.startsWith("{")) continue;
    const event = JSON.parse(line);
    if (event.Action==="output" || event.Action==="build-output") {
      output(event);
      continue;
    }
    if (event.event==="postgres_stage_cleanup" && event.outcome==="passed") {cleanup++;continue;}
    if (event.event==="database_batch_progress") {
      if (event.outcome==="started") {
        if (batch || !event.cases.length || event.cases.length>40) throw Error("invalid batch start");
        if (planned.length || event.profile) {
          const expectedBatch=planned.find(b=>b.file===event.profile);
          if (event.profile && (!expectedBatch || emitted.has(event.profile) || event.package!==expectedBatch.pkg ||
              digest(event.cases)!==digest(expectedBatch.ids))) throw Error("wrong PostgreSQL profile batch");
          if (event.profile) emitted.add(event.profile);
        }
        batch=event;
      } else {
        if (!batch || event.outcome!=="passed" || event.package!==batch.package || event.profile!==batch.profile ||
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
    if (!coverage && (!batch || batch.package!==row.package || !batch.cases.includes(row.id))) throw Error("Go result outside assigned batch");
    if (!coverage && event.Action==="fail") {
      console.error(JSON.stringify({event:"postgres_failure",level:"ERROR",reason:"Go test failed",
        job:worker.name,part,stage:cleanup+1,elapsed_ms:Date.now()-start,package:row.package,case_id:row.id,
        test:event.Test.slice(0,512),action:"request integration="+row.id+" on a fresh dispatch"}));
    }
    if (suffix.length) {
      if (event.Action!=="pass") throw Error(`required subtest failed for ${id}`);
      const child=id+"/"+suffix.join("/");
      if (subtests.has(child)) throw Error("duplicate subtest "+child);
      if (event.Action==="pass") subtests.add(child);
      continue;
    }
    if (event.Action!=="pass" || Object.hasOwn(times,id)) {
      if (coverage) diagnostics.end();
      throw Error(`duplicate, skipped or failed PostgreSQL root ${id}`);
    }
    times[id]=Math.round(event.Elapsed*1000);
  }
  if (fragments.size) console.error(JSON.stringify({event:"diagnostic_capture_incomplete",level:"WARN",count:fragments.size}));
  if (coverage) diagnostics.end();
  for (const [id,row] of expected) {
    if (!validTime(times[id]) || (!coverage && !passed.has(row.id)) ||
        row.subs?.some(s=>!subtests.has(id+"/"+s))) throw Error(`missing required result ${id}`);
  }
  if (batch || (!coverage && cleanup!==worker.stages.length) ||
      coverage && modern(plan) && cleanup!==1) throw Error("incomplete PostgreSQL stage cleanup");
  if (emitted.size!==planned.length) throw Error("missing coverage batch");
  const required=rows.flatMap(row=>(row.subs||[]).map(s=>key(row)+"/"+s)).sort();
  return {times,cleanup,first,packages,required};
}

function selectArtifacts(plan, hash, root, attempt, producers) {
  const selected = new Map();
  for (const dir of fs.readdirSync(root)) {
    const m=/^go-coverage-(core|(?:postgres|source)-\d+)-([1-9]\d*)-([1-9]\d*)$/.exec(dir);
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
    const seal=sealedProfiles(plan,part,item.dir,[plan.source,plan.run,item.attempt,""].join("\n"));
    if (receipt.profiles!==seal) throw Error("changed profile seal "+part);
    console.error(JSON.stringify({event:"coverage_selected",part,attempt:item.attempt,plan:hash,profiles:seal}));
    return item.dir;
  });
}

async function main() {
  const env=process.env, part=env.PG_PART, command=process.argv[2];
  if (command==="manual") {
    console.log(manualWorker(env.PG_LANE,process.cwd(),JSON.parse(env.PG_SELECTORS),env.SHARD,env.EXPECTED_PLAN));
    return;
  }
  const plan=loadPlan();
  if (command==="merge") {
    const dirs=selectArtifacts(plan,env.PG_PLAN_HASH,env.COVERAGE_ARTIFACT_DIR,Number(env.GITHUB_RUN_ATTEMPT),
      JSON.parse(env.PG_PRODUCER_ATTEMPTS));
    const seals=dirs.map(d=>digest(JSON.parse(fs.readFileSync(path.join(d,"receipt.json")))));
    if (env.GITHUB_OUTPUT) fs.appendFileSync(env.GITHUB_OUTPUT,"merged="+digest(seals)+"\n");
    if (modern(plan)) {
      const files=dirs.flatMap((dir,i)=>plannedFiles(plan,plan.workers[i].part).map(f=>path.join(dir,f)));
      console.log(files.join("\n"));
    } else console.log(dirs.join("\n"));
    return;
  }
  if (command==="expanded") return console.log(modern(plan) ? "yes" : "no");
  const {worker,rows}=selection(plan,part);
  if (command==="runner") {
    if (!part.startsWith("source-") || plan.runner!==SOURCE_RUNNER) throw Error("invalid source runner");
    return console.log(plan.runner);
  }
  if (command==="check") return;
  if (command==="batches") {
    if (!rows.length || rows.some(r=>!r.coverageOnly || !r.profile)) throw Error("invalid coverage-only assignment");
    for (const b of coverageBatches(plan,part)) console.log([b.file,b.timeout,b.pkg,b.filter,Number(profiles()[b.profile].require)].join("\t"));
    return;
  }
  if (command==="profiles") {
    const cases=process.argv[3].split(",");
    if (!worker.stages.some(s=>digest(s)===digest(cases))) throw Error("unexpected source stage");
    const pairs=rows.filter(r=>r.profile && cases.includes(r.id)).map(r=>[r.id,{Group:r.profile,Timeout:profiles()[r.profile].timeout}]);
    if (pairs.length) console.log(JSON.stringify(Object.fromEntries(pairs)));
    return;
  }
  if (command==="select") {
    const actual=readRegistry(process.cwd()).sort((a,b)=>a.id<b.id?-1:1);
    const wanted=plan.rows.filter(r=>!r.coverageOnly || r.precheck).map(({id,name,package:pkg,subs})=>({id,name,package:pkg,subs}));
    const selected=new Set(wanted.map(r=>r.id));
    if (plan.reused && (plan.lane!=="precheck" ||
        digest(actual.filter(r=>!selected.has(r.id)))!==plan.reused.covered)) throw Error("reused precheck inventory changed");
    const present=plan.lane==="development" || plan.reused ? actual.filter(r=>selected.has(r.id)) : actual;
    if (part!==process.argv[3] || digest(present)!==digest(wanted)) throw Error("precheck inventory changed");
    console.log(worker.stages.map(s=>"cases:"+s.join(",")).join("|"));
    return;
  }
  if (command==="args") return console.log(goArgs(plan,part).join("\n"));
  const attempt=Number(env.GITHUB_RUN_ATTEMPT);
  const base={part,attempt,runner:env.PG_RUNNER,source:plan.source,image:plan.image,run:plan.run,plan:env.PG_PLAN_HASH};
  const dir=process.argv[3];
  if (command==="collect") {
    const observed=await collect(plan,part,createInterface({input:process.stdin}),Number(env.PG_START_MS));
    fs.writeFileSync(path.join(dir,"receipt.json"),JSON.stringify({...base,...observed}));
    if (plan.lane==="coverage" || modern(plan)) return;
  } else if (command==="seal") {
    const receipt=part==="core"?{...base,times:{}}:JSON.parse(fs.readFileSync(path.join(dir,"receipt.json")));
    if (modern(plan) && part!=="core") compactProfiles(plan,part,dir);
    receipt.profiles=sealedProfiles(plan,part,dir,[plan.source,plan.run,attempt,""].join("\n"),true);
    fs.writeFileSync(path.join(dir,"receipt.json"),JSON.stringify(receipt));
  } else throw Error("unknown PostgreSQL proof action");
  const result=JSON.parse(fs.readFileSync(path.join(dir,"receipt.json")));
  validateReceipt(plan,part,attempt,result,env.PG_PLAN_HASH);
  console.log(JSON.stringify({event:"postgres_producer",part,job:worker.name,passed:Object.keys(result.times).length,
    elapsed_ms:Date.now()-Number(env.PG_START_MS),cleanup:result.cleanup,plan:result.plan,source:result.source,runner:result.runner}));
}

module.exports={environment,policyDigest,profileBlocks,compareProfiles,compactProfiles,coverageBatches,profileBatches,sealedProfiles,plannedFiles,selection,goArgs,validateReceipt,selectArtifacts,collect};
if(require.main===module) main().catch(error=>{
  console.error(JSON.stringify({event:"postgres_proof",level:"ERROR",part:process.env.PG_PART,hash:process.env.PG_PLAN_HASH,
    lane:process.env.PG_LANE,run_id:process.env.GITHUB_RUN_ID,attempt:process.env.GITHUB_RUN_ATTEMPT,
    job:process.env.INTEGRATION_NAME,stage:process.argv[2],
    action:process.env.PG_LANE==="development" ? "inspect the failed stage and cleanup before a fresh Development dispatch" :
      process.argv[2]==="collect" ? "inspect the Go test diagnostics and rerun the failed producer" :
      "restore the frozen plan and rerun the failed producer",reason:error.message}));
  process.exitCode=1;
});
