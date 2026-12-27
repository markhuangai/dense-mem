"use strict";

const fs = require("node:fs");
const path = require("node:path");
const { execFileSync } = require("node:child_process");
const { isDeepStrictEqual } = require("node:util");
const { SOURCE_RUNNER, schedule, digest, readRegistry, validTime, TARGET, joinInventory, sampleKey } = require("../../scripts/postgres-shards.cjs");
const { environment, policyDigest, validateReceipt } = require("../../scripts/postgres-proof.cjs");
const { executions, oneSuccess } = require("./prerelease-history.cjs");
const { loggedGate } = require("./workflow-events.cjs");

const expanded = require("../../scripts/go-expanded.json");
const profiled = lane => ["combined","instrumented"].includes(lane);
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
      !Object.entries(sample.times).every(([id,t])=>/^(?:(?:ordinary|evidence_only|session|audit|parallel|storage):)?\.\/[\w/-]{1,400}\/Test\w+$/.test(id)&&validTime(t)) ||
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
  const packages = new Set(require(policyPath).packages.map(pkg=>pkg.slice(2)));
  const entries = git("ls-tree","-rzl",source).toString().split("\0");
  for (const entry of entries) {
    if (!entry) continue;
    const tab=entry.indexOf("\t"), name=entry.slice(tab+1);
    const selector=name==="scripts/postgres-coverage.json";
    const registry=profiled(lane) && /^scripts\/e2e-db-cases\/[^/]+\.json$/.test(name);
    const test=name.endsWith("_test.go") && (profiled(lane) || packages.has(path.posix.dirname(name)));
    if (!selector && !registry && !test) continue;
    const [mode,type,oid,size]=entry.slice(0,tab).split(/ +/);
    if (!["100644","100755"].includes(mode) || type!=="blob" || /[\\\uFFFD]/.test(name) ||
        name.split("/").some(part=>["",".","..",".git","objects.git"].includes(part)) ||
        Number(size)>(selector?64000:8<<20) || (remaining-=Number(size))<0)
      throw Error("unsafe or oversized coverage input");
    const file=path.join(root,name);
    fs.mkdirSync(path.dirname(file),{recursive:true});
    fs.writeFileSync(file,git("cat-file","blob",oid),{flag:"wx"});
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

function testRoots(root,policy) {
  return JSON.parse(execFileSync("go",["run","postgres-inventory.go","-",path.resolve(root)],{
    cwd:__dirname,input:JSON.stringify(policy),env:{...process.env,GOWORK:"off",GO111MODULE:"off",GOTOOLCHAIN:"local"},maxBuffer:2_000_000}));
}

function profileRows(root) {
  const rows=coverageRows(root).map(row=>({...row,profile:"ordinary"}));
  for (const [profile,policy] of Object.entries(support)) {
    const selected=testRoots(root,policy);
    if (!selected.length || selected.some(r=>!/^Test\w{1,300}$/.test(r.name))) throw Error("invalid coverage group "+profile);
    rows.push(...selected.map(row=>({...row,profile})));
  }
  return rows;
}

// Use the same hosted workers for every instrumented root. A joined result
// also satisfies its registered precheck. Keep distinct modes on source workers.
function instrumentedInventory(root) {
  const cases=readRegistry(root,true);
  // Reconcile every integration-only declaration with the very same runner
  // as source workers, including ordinary-looking *_test.go in new packages.
  // Build the trusted, standard-library-only runner outside the snapshot.
  const listed=execFileSync("go",["run","main.go","--root",path.resolve(root),"--phase","precheck","--list"],{
    cwd:path.resolve(__dirname,"../../cmd/e2e"),encoding:"utf8",maxBuffer:2_000_000,
    env:{...process.env,GOWORK:"off",GO111MODULE:"off",GOTOOLCHAIN:"local"}}).trim().split("\n");
  if (!isDeepStrictEqual(listed.sort(),cases.map(r=>r.id).sort())) throw Error("precheck runner inventory differs");
  const key=r=>r.package+"/"+r.name;
  const registered=new Map(cases.map(r=>[key(r),r]));
  const storage=cases.filter(r=>expanded.storage.packages.includes(r.package));
  const declared=testRoots(root,expanded.storage);
  if (registered.size!==cases.length || expanded.version!==1 ||
      !isDeepStrictEqual(declared.map(key).sort(), [...storage.map(key),...expanded.imageOwned].sort()))
    throw Error("storage test declarations differ from registered integration and image cases");
  const profiles=profileRows(root).map(r=>({...r,subs:registered.get(key(r))?.subs||[]}));
  const existing=new Set(profiles.map(key));
  const sensitive=new RegExp(expanded.standalone);
  for (const r of storage) {
    if (!existing.has(key(r)) && !sensitive.test(r.name))
      profiles.push({...r,id:key(r),profile:"storage"});
  }
  return joinInventory(cases,profiles).map(r=>r.profile && !r.coverageOnly
    ? {...r,coverageOnly:true,precheck:true} : r);
}

function inventoryFor(lane,root) {
  if (profiled(lane)) {
    const rows=instrumentedInventory(root);
    return lane==="combined" ? rows : rows.filter(r=>r.coverageOnly);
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

// Commit statuses are shared by all PRs at the same SHA. Use them only to
// discover a run before the approval plan pins its own producer.
async function discoverAutomaticRun(github,context,source,repository) {
  const statuses=await github.paginate(github.rest.repos.listCommitStatusesForRef,{...context.repo,ref:source,per_page:100});
  const latest=statuses.filter(s=>s.context==="Repository CI").sort((a,b)=>b.id-a.id)[0];
  if (latest?.state!=="success" || latest.creator?.login!=="github-actions[bot]") return;
  const runId=Number(latest.target_url?.split("/").at(-1));
  if (latest.target_url===`${context.serverUrl}/${repository}/actions/runs/${runId}`) return runId;
}

// Always recheck the trusted aggregate, frozen plan, merge and producer receipts.
async function automaticPrechecks({github,context,source,log,reused}) {
  const pull=context.payload?.pull_request, repository=context.repo.owner+"/"+context.repo.repo;
  const trusted=process.env.GITHUB_WORKFLOW_SHA;
  if (context.eventName!=="pull_request_target" || pull?.base?.ref!=="main" ||
      pull.head?.repo?.full_name!==repository || pull.head.sha!==source || !positive(pull.number) ||
      !sourceSHA(trusted)) return;
  const runId=reused ? reused.run : await discoverAutomaticRun(github,context,source,repository);
  if (!positive(runId)) return;
  const getRun=async()=>{
    const {data:run}=await github.rest.actions.getWorkflowRun({...context.repo,run_id:runId});
    if (run.id!==runId || run.event!=="pull_request_target" || run.path!==".github/workflows/ci-pr.yml" ||
        run.repository?.full_name!==repository || run.head_repository?.full_name!==repository ||
        run.status!=="completed" || run.conclusion!=="success" || !positive(run.run_attempt)) return;
    return run.run_attempt;
  };
  const attempt=await getRun();
  if (!attempt) return;
  const jobs=await executions(github,context,runId,attempt);
  const aggregate="CI / Aggregate repository CI", report="Report repository CI";
  if (!oneSuccess(jobs,aggregate) || !oneSuccess(jobs,report) || jobs.find(j=>j.name===report).run_attempt!==attempt) return;
  // A retry can publish the status without rerunning the aggregate. Pin its
  // actual artifact, but verify all producers through the current attempt.
  const job=jobs.find(j=>j.name===aggregate);
  if (!oneSuccess(job.steps||[],"Retain verified PR PostgreSQL reference")) return;
  const matches=(await files(github,context,runId)).filter(a=>a.name==="pg-pr-"+job.run_attempt);
  if (matches.length!==1) return;
  const proof=await readArtifact(github,context,matches[0],"source.json",runId);
  if (proof.run!==runId || proof.attempt!==job.run_attempt || proof.source!==source ||
      proof.trusted!==trusted || proof.pull!==pull.number) return;
  const plan=await verifyResults({github,context:{repo:context.repo,runId,runAttempt:attempt},
    ref:proof.ref,lane:"instrumented",source,log,merged:proof.merged},{});
  if (await getRun()!==attempt) return;
  const joined=plan.rows.filter(r=>r.precheck && r.coverageOnly && r.profile)
    .map(({id,name,package:pkg,subs})=>({id,name,package:pkg,subs}));
  if (!joined.length) return;
  const ref={run:runId,attempt:job.run_attempt,artifact:matches[0].id,hash:digest(plan),covered:digest(joined)};
  if (reused && !isDeepStrictEqual(reused,ref)) return;
  return {joined,ref};
}

function prepare({github,context,core,lane,root,source,image="",candidate=""}) {
  return loggedGate({context,core,name:"postgres_plan",fields:{lane,source},operation:async log=>{
    const run=String(context.runId), attempt=Number(context.runAttempt);
    if (!sourceSHA(source) || !positive(attempt)) throw Error("invalid planning source");
    const generation=candidate?Number(JSON.parse(candidate).run_attempt):1;
    let rows=inventoryFor(lane,root);
    const inventory=entries=>digest(entries.toSorted((a,b)=>a.id<b.id?-1:1));
    const identity={environment,lane,source,run,image,generation,candidate:digest(candidate),inventory:inventory(rows),policy:policyDigest()};
    const artifacts=await files(github,context,context.runId);
    // Find a retry by its original inventory. The plan hash below also binds
    // the exact selected rows and any evidence used to omit rows.
    const name="pg-plan-"+lane+"-"+digest(identity);
    const existing=artifacts.filter(a=>a.name===name);
    if (existing.length>1) throw Error("ambiguous frozen plan");
    let plan;
    if (existing.length) plan=await readArtifact(github,context,existing[0],"plan.json",context.runId);
    if (lane==="precheck" && !candidate && (!plan || plan.reused)) {
      let prior,reason="missing or incompatible automatic CI";
      try { prior=await automaticPrechecks({github,context,source,log,reused:plan?.reused}); }
      catch { reason="could not verify automatic CI evidence"; }
      if (plan && !prior) throw Error("automatic CI proof changed, request a fresh validation");
      const ids=new Set(prior?.joined.map(r=>r.id));
      if (prior && inventory(rows.filter(r=>ids.has(r.id)))===prior.ref.covered) {
        rows=rows.filter(r=>!ids.has(r.id));
        identity.inventory=inventory(rows);
        identity.reused=prior.ref;
        log("postgres_reuse",{source,...prior.ref,joined:ids.size,remaining:rows.length});
      } else {
        log("postgres_reuse_unavailable",{level:"WARN",source,reason:prior?"joined registry changed":reason,action:"require all prechecks"});
      }
    }
    if (existing.length) {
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
    return (await verifyResults(options,fields)).workers.length;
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
      plan.image!==image || plan.candidate!==digest(candidate) || plan.environment!==environment || plan.policy!==policyDigest() ||
      plan.workers.length!==count || !positive(plan.issued) || plan.issued>attempt ||
      !isDeepStrictEqual(schedule(lane,plan.rows,plan.history).workers,plan.workers)) throw Error("wrong frozen plan generation");
  if (plan.reused) {
    Object.assign(fields,{stage:"reuse",reason:"automatic CI proof changed",action:"request a fresh validation"});
    if (lane!=="precheck" || candidate || !await automaticPrechecks({github,context,source,log,reused:plan.reused}))
      throw Error("automatic CI proof changed");
  }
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
  return plan;
}

module.exports={policyDigest,environment,files,inventoryFor,profileRows,readArtifact,prepare,verify,executions,producerAttempts,validateSample,coverageRows,coverageInputs,readCoverageTree};
