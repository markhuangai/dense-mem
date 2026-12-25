"use strict";

const fs = require("node:fs");
const path = require("node:path");
const { execFileSync } = require("node:child_process");
const { isDeepStrictEqual } = require("node:util");
const { SOURCE_RUNNER, schedule, digest, readRegistry, validTime, TARGET, joinInventory, sampleKey } = require("../../scripts/postgres-shards.cjs");
const { validateReceipt } = require("../../scripts/postgres-proof.cjs");
const { jobsThroughAttempt } = require("./prerelease-history.cjs");
const { loggedGate } = require("./workflow-events.cjs");

const environment = "linux-amd64-go1.26.12-clones-v3";
const positive = n => Number.isSafeInteger(n) && n > 0;
const sourceSHA = s => /^[0-9a-f]{40}$/.test(s);
const support = require("../../scripts/postgres-support.json");
const policyPath = path.resolve(__dirname,"../../scripts/postgres-coverage.json");
const files = (github,context,run_id) => github.paginate(github.rest.actions.listWorkflowRunArtifacts,
  {...context.repo,run_id,per_page:100});

async function readArtifact(github,context,artifact,file,run) {
  if (!artifact || artifact.expired || !positive(artifact.id) || !positive(artifact.size_in_bytes) ||
      artifact.size_in_bytes>4_000_000 || artifact.workflow_run?.id!==run) throw Error("missing or invalid "+file+" artifact");
  const {data}=await github.rest.actions.downloadArtifact({...context.repo,artifact_id:artifact.id,archive_format:"zip"});
  const bytes=Buffer.from(data);
  if (artifact.digest!=="sha256:"+digest(bytes)) throw Error("artifact digest mismatch for "+file);
  // Read one bounded member in memory. No archive path is ever extracted into the policy checkout.
  const raw=execFileSync("python3",["-c",`import sys,io,zipfile
with zipfile.ZipFile(io.BytesIO(sys.stdin.buffer.read())) as z:
 if z.namelist()!=[sys.argv[1]] or z.infolist()[0].file_size>4000000: sys.exit(1)
 sys.stdout.buffer.write(z.read(sys.argv[1]))`,file],{input:bytes,maxBuffer:4_000_000});
  return JSON.parse(raw);
}

function validateSample(sample,run,source,lane,attempt) {
  if (sample.environment!==environment || sample.lane!==lane || sample.run!==String(run) || sample.source!==source ||
      sample.attempt!==attempt || !sourceSHA(source) || !sample.times || Array.isArray(sample.times) ||
      !Object.keys(sample.times).length || Object.keys(sample.times).length>10000 ||
      !Object.entries(sample.times).every(([id,t])=>/^(?:(?:ordinary|evidence_only|session|audit|parallel):)?\.\/[\w/-]{1,400}\/Test\w+$/.test(id)&&validTime(t)) ||
      !Array.isArray(sample.overheads) || !sample.overheads.length || sample.overheads.length>510 ||
      !sample.overheads.every(validTime) ||
      lane==="combined" && (!Array.isArray(sample.coverageOverheads) || !sample.coverageOverheads.length ||
        sample.coverageOverheads.length>255 || !sample.coverageOverheads.every(validTime))) throw Error("incompatible PostgreSQL timing sample");
  return sample;
}

async function history({github,context,lane,log}) {
  const coverage=lane!=="e2e", event=coverage?"push":"workflow_run";
  if (["instrumented","precheck"].includes(lane)) lane="combined";
  const file=coverage?"ci-push.yml":"release-rc.yml";
  const repository=context.repo.owner+"/"+context.repo.repo;
  const samples=[];
  const warn=(reason,run,name,ids)=>log("postgres_history",{level:"WARN",lane,reason,history_run:run,
    artifact_name:name,artifact_ids:ids});
  try {
    const {data}=await github.rest.actions.listWorkflowRuns({...context.repo,workflow_id:file,event,branch:"main",
      status:"completed",per_page:10,created:">="+new Date(Date.now()-14*86400000).toISOString()});
    for (const run of data.workflow_runs) {
      if (samples.length===3) break;
      if (run.id===context.runId || run.conclusion!=="success" || run.head_branch!=="main" || run.event!==event ||
          run.path!==".github/workflows/"+file || run.repository?.full_name!==repository || run.head_repository?.full_name!==repository) continue;
      const source=coverage?run.head_sha:require("./prerelease-history.cjs").releaseTargetSha(run,repository);
      let artifactName,ids,reason="artifact listing unavailable";
      try {
        const entries=await files(github,context,run.id);
        const name=coverage?"CI / Aggregate repository CI":"Verify complete production candidate / Aggregate production E2E results";
        reason="aggregate job history unavailable";
        const jobs=await executions(github,context,run.id,run.run_attempt);
        const producer=jobs.filter(j=>j.name===name);
        reason="no successful aggregate";
        if (producer.length!==1 || producer[0].conclusion!=="success") throw Error("no successful aggregate");
        const attempt=producer[0].run_attempt;
        artifactName=`pg-times-${lane}-${attempt}`;
        const found=entries.filter(a=>a.name===artifactName);
        ids=found.map(a=>a.id).filter(positive).slice(0,10);
        reason=found.length?"ambiguous timing summary":"missing timing summary";
        if (found.length!==1) throw Error("missing timing summary");
        reason=found[0].expired?"expired timing summary":"invalid timing archive or metadata";
        const sample=await readArtifact(github,context,found[0],"timings.json",run.id);
        reason="incompatible timing sample";
        validateSample(sample,run.id,source,lane,attempt);
        samples.push({run:sample.run,artifact:found[0].id,created:run.created_at,times:sample.times,overheads:sample.overheads,...(lane==="combined"?{coverageOverheads:sample.coverageOverheads}:{})});
      } catch (err) { warn(err.message==="artifact digest mismatch for timings.json" ? "timing digest mismatch" :
        positive(err.status) ? "HTTP "+err.status : reason,run.id,artifactName,ids); }
    }
  } catch (err) { warn("history lookup unavailable"); }
  if (!samples.length) warn("using pinned bootstrap");
  return samples;
}

// Read raw blobs without checking out candidate scripts, filters or Go module files in the planner.
function coverageInputs(remote, source, lane) {
  if (!sourceSHA(source)) throw Error("invalid coverage source revision");
  const root = fs.mkdtempSync(path.join(process.env.RUNNER_TEMP, "coverage-inputs-"));
  const objects = path.join(root, "objects.git");
  execFileSync("git", ["init", "--quiet", "--bare", objects]);
  execFileSync("git", ["--git-dir", objects, "fetch", "--quiet", "--depth=1", "--no-tags",
    "--no-recurse-submodules", "--", remote, source], {stdio:"pipe", env:{...process.env, GIT_TERMINAL_PROMPT:"0"}});
  const fetched = execFileSync("git", ["--git-dir", objects, "rev-parse", "FETCH_HEAD^{commit}"], {encoding:"utf8"});
  if (fetched.trim() !== source) throw Error("wrong coverage revision");
  return readCoverageTree(objects, source, root, lane);
}

function readCoverageTree(objects, source, root, lane) {
  const git = (...args) => execFileSync("git", ["--git-dir", objects, ...args], {maxBuffer: 8 << 20, stdio: "pipe"});
  let remaining = 32 << 20;
  const packages = [...require(policyPath).packages];
  if (lane==="combined" || lane==="instrumented") packages.push(...Object.values(support).flatMap(p=>p.packages));
  const registry = "scripts/e2e-db-cases";
  const dirs = ["scripts",...packages.map(pkg=>pkg.slice(2))];
  if (lane==="combined") dirs.push(registry);
  for (const dir of new Set(dirs)) {
    const target = path.join(root, dir);
    fs.mkdirSync(target, {recursive:true});
    const entries = git("ls-tree", "-zl", source+":"+dir).toString().split("\0");
    for (const entry of entries) {
      if (!entry) continue;
      const tab = entry.indexOf("\t");
      const name = entry.slice(tab+1);
      if (dir==="scripts" ? name!=="postgres-coverage.json" : dir===registry ? !name.endsWith(".json") : !name.endsWith("_test.go")) continue;
      const [mode, type, oid, size] = entry.slice(0,tab).split(/ +/);
      if (!["100644","100755"].includes(mode) || type!=="blob" || /[\/\\\uFFFD]/.test(name) ||
          Number(size) > (dir==="scripts" ? 64000 : 8 << 20) || (remaining -= Number(size)) < 0)
        throw Error("unsafe or oversized coverage input");
      fs.writeFileSync(path.join(target, name), git("cat-file", "blob", oid), {flag:"wx"});
    }
  }
  return root;
}

function coverageRows(root) {
  const candidate=path.resolve(root,"scripts/postgres-coverage.json");
  if (fs.existsSync(candidate) && (fs.realpathSync(candidate)!==candidate || !fs.lstatSync(candidate).isFile() ||
      fs.statSync(candidate).size>64000 || !isDeepStrictEqual(JSON.parse(fs.readFileSync(candidate)),require(policyPath))))
    throw Error("coverage selection policy differs from trusted baseline");
  const rows=JSON.parse(execFileSync("go",["run","postgres-inventory.go",policyPath,path.resolve(root)],{
    cwd:__dirname,env:{...process.env,GOWORK:"off",GO111MODULE:"off",GOTOOLCHAIN:"local"},maxBuffer:2_000_000}));
  if (rows.length>10000 || rows.some(r=>!/^Test\w{1,300}$/.test(r.name))) throw Error("invalid coverage inventory");
  return rows;
}

function profileRows(root) {
  const rows=coverageRows(root).map(row=>({...row,profile:"ordinary"}));
  for (const [profile,policy] of Object.entries(support)) {
    const selected=JSON.parse(execFileSync("go",["run","postgres-inventory.go","-",path.resolve(root)],{
      cwd:__dirname,input:JSON.stringify(policy),env:{...process.env,GOWORK:"off",GO111MODULE:"off",GOTOOLCHAIN:"local"},maxBuffer:2_000_000}));
    if (!selected.length || selected.some(r=>!/^Test\w{1,300}$/.test(r.name))) throw Error("invalid coverage group "+profile);
    rows.push(...selected.map(row=>({...row,profile})));
  }
  return rows;
}

function inventoryFor(lane,root) {
  if (lane==="combined" || lane==="instrumented") {
    const cases=lane==="combined"?readRegistry(root,true):[];
    return joinInventory(cases,profileRows(root));
  }
  if (lane==="coverage") return coverageRows(root);
  const controller=path.resolve(root,"scripts/e2e-host-controller.sh");
  if (fs.realpathSync(controller)!==controller || !fs.lstatSync(controller).isFile() || fs.statSync(controller).size>500000 ||
      !fs.readFileSync(controller,"utf8").includes("postgres-proof.cjs")) throw Error("planned precheck unavailable, sync main");
  return readRegistry(root);
}

function jobPart(name,lane) {
  if (["combined","precheck","instrumented"].includes(lane)) {
    const source=/(?:^| \/ )PostgreSQL source (.+)$/.exec(name);
    if (source && lane!=="instrumented") return source[1];
    if (lane==="precheck") return;
  }
  const re=lane==="e2e"?/(?:^| \/ )PostgreSQL precheck shard (.+)$/:/(?:^| \/ )Go coverage (.+)$/;
  return re.exec(name)?.[1];
}

async function executions(github,context,run,attempt) {
  return jobsThroughAttempt(github,context.repo,run,attempt,undefined, (job,n)=>{
    if (job.run_id!==run || !positive(job.run_attempt) || job.run_attempt>n) throw Error("invalid job identity");
  });
}

function prepare({github,context,core,lane,root,source,image="",candidate=""}) {
  return loggedGate({context,core,name:"postgres_plan",fields:{lane,source},operation:async log=>{
    const run=String(context.runId), attempt=Number(context.runAttempt);
    if (!sourceSHA(source) || !positive(attempt)) throw Error("invalid planning source");
    const generation=candidate?Number(JSON.parse(candidate).run_attempt):1;
    const rows=inventoryFor(lane,root);
    const identity={environment,lane,source,run,image,generation,candidate:digest(candidate),inventory:digest(rows.toSorted((a,b)=>a.id<b.id?-1:1)),
      policy:digest([require(policyPath),support,fs.readFileSync(path.resolve(__dirname,"../../scripts/postgres-shards.cjs"),"utf8")])};
    const name="pg-plan-"+lane+"-"+digest(identity);
    const existing=(await files(github,context,context.runId)).filter(a=>a.name===name);
    let plan;
    if (existing.length) {
      if (existing.length!==1) throw Error("ambiguous frozen plan");
      plan=await readArtifact(github,context,existing[0],"plan.json",context.runId);
      if (!positive(plan.issued) || plan.issued>=attempt || plan.issued<generation ||
          !isDeepStrictEqual(plan,{...identity,issued:plan.issued,history:plan.history,...schedule(lane,rows,plan.history)}))
        throw Error("previous PostgreSQL plan changed");
      core.setOutput("existing",String(existing[0].id));
    } else {
      if (attempt>generation) {
        const prior=await executions(github,context,context.runId,attempt-1);
        const planner=["e2e","precheck"].includes(lane)?"Authorize and resolve production image":"Plan Go coverage";
        if (prior.some(j=>j.run_attempt>=generation && (jobPart(j.name,lane)&&j.conclusion!=="skipped" ||
            j.name.endsWith(planner)&&j.steps?.some(s=>s.name==="Freeze PostgreSQL plan"&&s.conclusion==="success"))))
          throw Error("issued PostgreSQL plan lost, start a new validation");
      }
      const samples=await history({github,context,lane,log});
      plan={...identity,issued:attempt,history:samples,...schedule(lane,rows,samples)};
    }
    const bytes=JSON.stringify(plan), hash=digest(bytes);
    if (Buffer.byteLength(bytes)>4_000_000) throw Error("plan too large");
    fs.writeFileSync(path.join(process.env.RUNNER_TEMP,"plan.json"),bytes);
    const sourceMatrix={include:plan.workers.filter(w=>w.part.startsWith("source-")).map(({part})=>({part}))};
    core.setOutput("source_matrix",JSON.stringify(sourceMatrix));
    core.setOutput("lane",lane);
    const matrix={include:plan.workers.filter(w=>!w.part.startsWith("source-")).map(({part})=>lane!=="e2e"?{part,directory:part.split("-")[0]}:{shard:Number(part)})};
    for (const [k,v] of Object.entries({matrix:JSON.stringify(matrix),hash,name,count:plan.workers.length,issued:plan.issued})) core.setOutput(k,String(v));
    log("postgres_assignment",{level:plan.peak>TARGET?"WARN":"INFO",lane,source,hash,identity,matrix,sourceMatrix,peak:plan.peak,slots:plan.slots,waves:plan.waves,finish:plan.finish,cold:plan.cold?.length,
      count:plan.workers.filter(w=>w.part!=="core").length,cap:plan.cap,cause:plan.cause,target:TARGET,overhead:plan.overhead,history:plan.history.map(h=>[h.run,h.artifact,h.created])});
    for (const w of plan.workers) {
      for (const [stage,ids] of w.stages.entries()) {
        for (let i=0;i<ids.length;i+=40) log("postgres_estimates",{lane,hash,part:w.part,predicted:w.predicted,stage,
          assigned:ids.slice(i,i+40).map(id=>[id,plan.times[id]])});
      }
    }
  }});
}

function producerAttempts(plan,jobs) {
  const attempts={};
  for (const job of jobs) {
    const part=jobPart(job.name,plan.lane);
    if (part===undefined) continue;
    const required=plan.workers.some(w=>w.part===part);
    if (!required && plan.lane==="e2e" && positive(job.run_attempt) && job.run_attempt<plan.generation) continue;
    if (!required || attempts[part] || !positive(job.run_attempt) ||
        job.run_attempt<plan.issued || job.status!=="completed" || job.conclusion!=="success")
      throw Error(`unexpected, stale or unsuccessful producer ${part}`);
    attempts[part]=job.run_attempt;
  }
  for (const {part} of plan.workers) if (!attempts[part]) throw Error("missing producer "+part);
  return attempts;
}

async function verify(options) {
  const {log,lane,context}=options;
  const fields={lane,stage:"plan",action:"start a new validation with an intact frozen plan"};
  try {
    return await verifyResults(options,fields);
  } catch (error) {
    log("postgres_rejected",{...fields,run_id:context.runId,attempt:Number(context.runAttempt),
      level:"ERROR",outcome:"failure",reason:fields.reason || "invalid frozen plan or generation"});
    throw error;
  }
}

async function verifyResults({github,context,core,ref,lane,source,image="",candidate="",log,write=false,merged=""},fields) {
  const run=context.runId, attempt=Number(context.runAttempt);
  const {id,hash,count}=JSON.parse(ref);
  if (/^[a-f0-9]{64}$/.test(hash)) fields.hash=hash;
  const artifacts=await files(github,context,run);
  const plan=await readArtifact(github,context,artifacts.find(a=>a.id===id),"plan.json",run);
  if (["combined","instrumented","precheck"].includes(lane) &&
      (plan.runner!==SOURCE_RUNNER || plan.inventory!==digest(plan.rows) || plan.generation!==(candidate?Number(JSON.parse(candidate).run_attempt):1)))
    throw Error("invalid frozen source inventory");
  if (digest(plan)!==hash || plan.run!==String(run) || plan.lane!==lane || plan.source!==source ||
      plan.image!==image || plan.candidate!==digest(candidate) || plan.environment!==environment ||
      plan.workers.length!==count || !positive(plan.issued) || plan.issued>attempt ||
      !isDeepStrictEqual(schedule(lane,plan.rows,plan.history).workers,plan.workers)) throw Error("wrong frozen plan generation");
  Object.assign(fields,{stage:"jobs",reason:"missing or invalid producer execution",action:"rerun failed or missing producers"});
  const jobs=await executions(github,context,run,attempt);
  const attempts=producerAttempts(plan,jobs);
  const times={},overheads=[],coverageOverheads=[],seals=[];
  const covered=["coverage","combined","instrumented"].includes(lane);
  const byID=new Map(plan.rows.map(row=>[row.id,row]));
  for (const {part,stages,batchSetup} of plan.workers) {
    const producer=attempts[part];
    const job=jobs.find(j=>jobPart(j.name,lane)===part);
    const name=`pg-proof-${lane}-${part}-${producer}`;
    const found=artifacts.filter(a=>a.name===name);
    Object.assign(fields,{stage:"receipt",part,producer,reason:found.length===1?"corrupt producer receipt":"missing or ambiguous receipt",
      action:"rerun producer "+part+" and its dependent jobs"});
    log("postgres_result",{lane,hash,part,producer,expected:name,observed:found.map(a=>[a.id,a.digest]),job:job.id});
    if (found.length!==1) throw Error("missing or ambiguous receipt "+name);
    const receipt=await readArtifact(github,context,found[0],"receipt.json",run);
    validateReceipt(plan,part,producer,receipt,hash);
    const elapsed=Date.parse(job.completed_at)-Date.parse(job.started_at);
    const queue=Date.parse(job.started_at)-Date.parse(job.created_at);
    log("postgres_elapsed",{level:elapsed>TARGET?"WARN":"INFO",lane,part,hash,elapsed,queue,
      headroom:27*60000-elapsed,first:receipt.first,runner:receipt.runner,cleanup:receipt.cleanup,
      roots:Object.keys(receipt.times).length,required:receipt.required?.length,profiles:receipt.profiles});
    if (covered) seals.push(digest(receipt));
    if (part==="core") continue;
    for (const id of stages.flat()) {
      const row=byID.get(id);
      times[sampleKey(row)]=receipt.times[row.package+"/"+row.name];
    }
    const setup=batchSetup ?? ((stages.length-1)*95000 +
      new Set(Object.keys(receipt.times).map(k=>k.slice(0,k.lastIndexOf("/")))).size*4000);
    const cost=lane==="coverage"?Math.max(...Object.values(receipt.packages)):
      Object.values(receipt.times).reduce((a,b)=>a+b,0) + setup;
    const residual=Math.max(0,elapsed-cost);
    if (validTime(residual)) (lane==="combined" && part.startsWith("postgres-") ? coverageOverheads : overheads).push(residual);
  }
  Object.assign(fields,{stage:"merge",part:undefined,producer:undefined,reason:"producer set changed",action:"rerun the coverage merge"});
  if (covered && digest(seals)!==merged) throw Error("merged profiles differ from latest successful producers");
  if (write) {
    const sample={environment,lane,source,run:String(run),attempt,times,overheads,...(lane==="combined"?{coverageOverheads}:{})};
    try {
      validateSample(sample,run,source,lane,attempt);
      fs.writeFileSync(path.join(process.env.RUNNER_TEMP,"timings.json"),JSON.stringify(sample));
    } catch (error) {
      log("postgres_timing_unavailable",{level:"WARN",lane,hash,reason:error.code || "incompatible timing sample"});
    }
  }
  return count;
}

module.exports={files,inventoryFor,profileRows,readArtifact,prepare,verify,executions,producerAttempts,validateSample,coverageRows,coverageInputs,readCoverageTree};
