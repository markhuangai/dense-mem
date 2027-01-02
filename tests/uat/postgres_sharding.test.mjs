import { createRequire } from "node:module";
const require=createRequire(new URL("../../package.json",import.meta.url));
import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { mkdtempSync, writeFileSync, mkdirSync, rmSync, readFileSync, symlinkSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import scheduler from "../../scripts/postgres-shards.cjs";
import proof from "../../scripts/postgres-proof.cjs";
import actions from "../../.github/scripts/postgres-matrix.cjs";
import events from "../../.github/scripts/workflow-events.cjs";
import { readWorkflow } from "./workflow_helpers.mjs";

const {schedule,readRegistry,key,digest,TARGET}=scheduler;
const rows=readRegistry(".");
const cold=schedule("e2e",rows);
const root=process.cwd();

test("only an automatic PR with a pre-migration trusted driver uses the original coverage gate",async t=>{
  const {jobs}=await readWorkflow("ci-shared.yml");
  const planner=jobs["coverage-plan"];
  const script=planner.steps.find(step=>step.id==="plan").with.script;
  const dir=mkdtempSync(join(tmpdir(),"pg-bootstrap-"));
  t.after(()=>rmSync(dir,{recursive:true,force:true}));
  for (const tree of [".ci-policy",".ci-source"]) mkdirSync(join(dir,tree,"scripts"),{recursive:true});
  const legacy="usage: scripts/coverage-report.sh --transitional | --complete | --complete-part core|postgres|postgres-support | --merge-complete\n";
  const driver=join(dir,".ci-policy/scripts/coverage-report.sh");
  writeFileSync(driver,legacy);
  for(const name of ["go-packages.sh","ci-resource-report.mjs"]) writeFileSync(join(dir,".ci-policy/scripts",name),"trusted");
  const invoke=eventName=>spawnSync(process.execPath,["-e",`
    const context={eventName:process.argv[1]};
    const core={info:()=>{},setOutput:(k,v)=>console.log(JSON.stringify([k,v]))};
    (async()=>{${script}})();
  `,eventName],{cwd:dir,encoding:"utf8"});
  const result=invoke("pull_request");
  assert.equal(result.status,0,result.stderr);
  const outputs=Object.fromEntries(result.stdout.trim().split("\n").map(line=>JSON.parse(line)));
  assert.equal(outputs.bootstrap,"true");
  assert.deepEqual(JSON.parse(outputs.matrix).include.map(w=>w.part),["core","postgres"]);
  for(const name of ["coverage","coverage-merge"]) {
    const steps=jobs[name].steps;
    const install=steps.find(s=>s.run?.includes("cp --remove-destination"));
    assert.equal(install.if,"needs.coverage-plan.outputs.bootstrap == 'true'");
    execFileSync("bash",["-ec",install.run],{cwd:dir});
    assert.equal(readFileSync(join(dir,".ci-source/scripts/coverage-report.sh"),"utf8"),legacy);
    const legacyStep=steps.find(s=>s.run?.includes(name==="coverage"?"--complete-part":"--merge-complete"));
    assert.equal(legacyStep.if,install.if);
    assert.equal(legacyStep["working-directory"],".ci-source");
    assert.ok(legacyStep.run.startsWith("scripts/coverage-report.sh "));
    for (const step of steps.filter(s=>s.with?.["artifact-ids"] || s.run?.includes("--planned-part") || s.run?.includes("--merge-planned"))) {
      assert.equal(step.if,"needs.coverage-plan.outputs.bootstrap != 'true'");
    }
  }
  for(const event of ["push","workflow_dispatch","pull_request_target"]) assert.match(invoke(event).stderr,/Cannot find module.*postgres-matrix/);
  writeFileSync(driver,readFileSync("scripts/coverage-report.sh"));
  assert.match(invoke("pull_request").stderr,/Cannot find module.*postgres-matrix/);
});

test("automatic PR negotiates the trusted pre-combined plan before issuance",async()=>{
  const workflow=await readWorkflow("ci-shared.yml");
  const code=workflow.jobs["coverage-plan"].steps.find(s=>s.id==="plan").with.script;
  const run=new Function("require","process","context","core","github",`return (async()=>{${code}})()`);
  const channels=[];
  for (const previous of [true,false]) {
    const outputs={};
    const trusted={
      coverageInputs:()=>root,
      prepare:({lane,root})=>{
        const inventory=previous?actions.coverageRows(root):actions.inventoryFor(lane,root);
        const plan=schedule(lane,inventory);
        channels.push(plan.lane);
        assert.deepEqual(plan.workers.flatMap(w=>w.stages.flat()).sort(),inventory.map(r=>r.id).sort());
      },
      ...(previous ? {} : {profileRows:actions.profileRows}),
    };
    const imports=name=>name==="node:fs"?{readFileSync:()=>"--planned-part"}:trusted;
    await run(imports,{env:{SOURCE_REPOSITORY:"example/repo",FULL_POSTGRES:"false"}},{eventName:"pull_request"},
      {setOutput:(k,v)=>outputs[k]=v},{});
    if (previous) {
      assert.equal(outputs.lane,"coverage");
      assert.deepEqual(JSON.parse(outputs.source_matrix),{include:[]});
    }
  }
  assert.deepEqual(channels,["coverage","instrumented"]);
});

test("bootstrap partitions the exact current Go inventory and automatically resizes",()=>{
  assert.deepEqual(cold,schedule("e2e",rows.toReversed()));
  const ids=execFileSync("go",["-C","cmd/e2e","run",".","--phase","precheck","--list"],{encoding:"utf8"}).trim().split("\n");
  assert.deepEqual(cold.workers.flatMap(w=>w.stages.flat()).sort(),ids.sort());
  assert.ok(cold.workers.length>=8 && cold.workers.length<=10);
  assert.ok(cold.peak<schedule("e2e",rows,[],true).peak);
  for(const w of cold.workers) {
    assert.equal(w.stages.length,1);
    for(const stage of w.stages) {
      const selected=execFileSync("go",["-C","cmd/e2e","run",".","--phase","precheck","--case",stage.join(","),"--list"],{encoding:"utf8"});
      assert.deepEqual(selected.trim().split("\n").sort(),stage);
    }
  }
  const timings=Object.fromEntries(rows.map(r=>[key(r),1000]));
  const fresh={...rows[0],name:"TestPreviouslyUnseen",id:"new/TestPreviouslyUnseen"};
  const smaller=schedule("e2e",[...rows,fresh],[{times:timings}]);
  assert.equal(smaller.workers.length,7);
  assert.equal(smaller.times[fresh.id],11000);
  // Saturate ten workers even when old conversion cases leave the registry.
  const saturated=Math.ceil(10*TARGET/rows.length);
  const slow={times:Object.fromEntries(rows.map(r=>[key(r),saturated]))};
  const larger=schedule("e2e",rows,[slow]);
  assert.equal(larger.workers.length,10);
  assert.ok(larger.peak>TARGET);
  assert.deepEqual(larger.workers.flatMap(w=>w.stages.flat()).sort(),ids);
  assert.deepEqual(schedule("e2e",rows,[slow,{times:timings},{times:timings}]).times,timingsByID(rows,1000));
  assert.throws(()=>schedule("e2e",[...rows,rows[0]]));
  assert.throws(()=>schedule("e2e",[]),/invalid or incomplete/);
});

function timingsByID(inventory,time) {
  return Object.fromEntries(inventory.map(r=>[r.id,time]));
}

test("source planning accepts a registry without dedicated measurement stages",t=>{
  const dir=mkdtempSync(join(tmpdir(),"pg-selection-"));
  t.after(()=>rmSync(dir,{recursive:true,force:true}));
  const db=join(dir,"scripts/e2e-db-cases");
  mkdirSync(db,{recursive:true});
  const cases=["TestCheck","TestMeasurement"].map(name=>({
    id:"fixture/"+name,run:"^"+name+"$",package:"./fixture",phase:"precheck",area:"database",purpose:"load",
  }));
  writeFileSync(join(db,"fixture.json"),JSON.stringify({version:1,capability:"fixture",cases}));
  const inventory=scheduler.selectCases(dir,["all"],true);
  for(const lane of ["precheck","fork","development"]) {
    const plan=schedule(lane,inventory);
    // Development fits both in one group. The other lanes can finish sooner in parallel.
    assert.equal(plan.workers.length,lane==="development"?1:2);
    assert.deepEqual(plan.workers.flatMap(w=>w.stages.flat()).sort(),cases.map(r=>r.id));
    for (const w of plan.workers) {
      assert.equal(w.stages.length,1);
      assert.equal(w.batchSetup,4000);
    }
  }
});

test("fixed seven-way prechecks charge actual package and batch startup once per worker",()=>{
  const inventory=Array.from({length:7*126},(_,i)=>({id:"fixture/Test"+i,name:"Test"+i,package:"./fixture"}));
  const times=Object.fromEntries(inventory.map(row=>[key(row),11000]));
  const plan=schedule("e2e",inventory,[{times}],true);
  assert.equal(plan.workers.length,7);
  assert.deepEqual(plan.workers.flatMap(w=>w.stages.flat()).sort(),inventory.map(r=>r.id).sort());
  for(const worker of plan.workers) {
    assert.equal(worker.stages.length,1);
    assert.equal(worker.stages[0].length,126);
    // The initial package startup and three further batches of at most 40 cases.
    assert.equal(worker.predicted,plan.overhead+4000+3*2000+126*11000);
    assert.ok(worker.predicted<27*60_000);
  }
});

test("coverage planner reads only pinned Go test data and rejects missing or linked inputs",t=>{
  fixture(t);
  const source=execFileSync("git",["rev-parse","HEAD"],{encoding:"utf8"}).trim();
  const input=actions.coverageInputs(root,source);
  assert.deepEqual(actions.coverageRows(input),actions.coverageRows(root));
  for(const name of ["go.mod","scripts/coverage-report.sh",".github/scripts/postgres-matrix.cjs"]) {
    assert.throws(()=>readFileSync(join(input,name)),{code:"ENOENT"});
  }
  assert.throws(()=>actions.coverageInputs(root,"main"),/invalid coverage source revision/);
  assert.throws(()=>actions.coverageInputs(root,"0".repeat(40)),/git .*fetch/);

  const dir=join(process.env.RUNNER_TEMP,"candidate");
  mkdirSync(join(dir,"scripts"),{recursive:true});
  symlinkSync("../untrusted",join(dir,"scripts/postgres-coverage.json"));
  const git=(...args)=>execFileSync("git",args,{cwd:dir,encoding:"utf8"}).trim();
  git("init","-q");
  git("add","scripts");
  const tree=git("write-tree");
  assert.throws(()=>actions.readCoverageTree(join(dir,".git"),tree,join(dir,"snapshot")),/unsafe or oversized/);
});

test("coverage discovers both package forms, skips measurements and preserves shared names",t=>{
  const dir=mkdtempSync(join(tmpdir(),"pg-inventory-"));
  t.after(()=>rmSync(dir,{recursive:true,force:true}));
  const {packages}=JSON.parse(readFileSync("scripts/postgres-coverage.json"));
  for(const pkg of packages) mkdirSync(join(dir,pkg),{recursive:true});
  for (const pkg of packages.slice(0,2)) writeFileSync(join(dir,pkg,"plain_test.go"),
    'package fixture\nimport "testing"\nfunc TestRuntimeLogShared(t *testing.T) {}\n');
  writeFileSync(join(dir,packages[0],"external_test.go"),
    '//go:build integration\n\npackage fixture_test\nimport "testing"\nfunc TestRuntimeLogOther(t *testing.T) {}\nfunc TestRuntimeLogMeasurement(t *testing.T) {}');
  writeFileSync(join(dir,packages[1],"inactive_test.go"),
    '//go:build !integration\n\npackage fixture\nfunc TestRuntimeLogInactive() {}');
  const inventory=actions.coverageRows(dir);
  assert.deepEqual(inventory.map(r=>r.name).sort(),["TestRuntimeLogOther","TestRuntimeLogShared","TestRuntimeLogShared"]);
  const plan=schedule("coverage",inventory);
  const args=plan.workers.slice(1).map(w=>proof.goArgs(plan,w.part));
  assert.equal(args.filter(a=>a[0].includes("TestRuntimeLogShared")).length,1);
  assert.deepEqual([...new Set(args.flatMap(a=>a.slice(1)))].sort(),packages.sort());
  symlinkSync("plain_test.go",join(dir,packages[0],"unsafe_test.go"));
  assert.throws(()=>actions.coverageRows(dir),/unsafe coverage/);
  const current=actions.coverageRows(root);
  assert.ok(current.some(r=>r.name==="TestEquivalenceAtomicReplayAndIsolation"));
  const actual=schedule("coverage",current);
  assert.deepEqual(actual.workers.slice(1).flatMap(w=>proof.selection(actual,w.part).rows.map(key)).sort(),current.map(key).sort());
});

test("actual plan reader checks source and stage membership before dispatch",t=>{
  const directory=mkdtempSync(join(tmpdir(),"pg-plan-"));
  t.after(()=>rmSync(directory,{recursive:true,force:true}));
  const plan={...cold,run:"77",image:"fixture",source:execFileSync("git",["rev-parse","HEAD"],{encoding:"utf8"}).trim()};
  const file=join(directory,"plan.json");
  writeFileSync(file,JSON.stringify(plan));
  const env={...process.env,PG_PLAN_FILE:file,PG_PLAN_HASH:digest(plan),PG_LANE:"e2e",PG_PART:"0",GITHUB_RUN_ID:"77",IMAGE:"fixture"};
  const select=options=>execFileSync("node",["scripts/postgres-proof.cjs","select","0"],{encoding:"utf8",stdio:"pipe",env:{...env,...options}});
  assert.equal(select({}).trim(),plan.workers[0].stages.map(ids=>"cases:"+ids.join(",")).join("|"));
  for(const options of [{IMAGE:"wrong"},{PG_PART:"1"},{GITHUB_RUN_ID:"78"},{PG_PLAN_HASH:"invalid"}]) assert.throws(()=>select(options));
});

test("collected evidence rejects skipped, duplicated, missing, interrupted or unclean stages",async()=>{
  const row={id:"fixture/TestRoot",package:"./test",name:"TestRoot",subs:["required"]};
  const plan={lane:"e2e",rows:[row],workers:[{part:"0",stages:[[row.id]]}]};
  const event={event:"database_batch_progress",package:row.package,cases:[row.id]};
  const pass={Action:"pass",Package:"example/test",Test:"TestRoot",Elapsed:1};
  const lines=[{...event,outcome:"started"},{...pass,Test:"TestRoot/required"},pass,{...event,outcome:"passed"},{event:"postgres_stage_cleanup",outcome:"passed"}];
  const collect=list=>proof.collect(plan,"0",list.map(x=>JSON.stringify(x)));
  assert.equal((await collect(lines)).times[key(row)],1000);
  for(const list of [lines.slice(0,-1),lines.filter(x=>x!==pass),lines.filter(x=>x!==lines[1]),[...lines,pass],
      lines.map(x=>x===pass?{...pass,Action:"skip"}:x),lines.slice(0,2)]) await assert.rejects(collect(list));
});

test("coverage logs a real failed Go assertion without leaking credentials or issuing proof",t=>{
  const dir=mkdtempSync(join(tmpdir(),"pg-failure-"));
  t.after(()=>rmSync(dir,{recursive:true,force:true}));
  writeFileSync(join(dir,"go.mod"),"module example/fixture\n\ngo 1.26\n");
  writeFileSync(join(dir,"failure_test.go"),'package fixture\nimport "testing"\nfunc TestBroken(t *testing.T) { t.Fatal("expected three rows, got two marker-private") }\n');
  const go=spawnSync("go",["test","-json","-count=1","."],{cwd:dir,encoding:"utf8"});
  assert.equal(go.status,1,go.stderr);
  const row={name:"TestBroken",package:"./fixture",id:"./fixture/TestBroken"};
  const plan={source:execFileSync("git",["rev-parse","HEAD"],{encoding:"utf8"}).trim(),lane:"coverage",
    run:"77",image:"",rows:[row],workers:[{part:"postgres-0",stages:[[row.id]]}]};
  const file=join(dir,"plan.json");
  writeFileSync(file,JSON.stringify(plan));
  const result=spawnSync(process.execPath,["scripts/postgres-proof.cjs","collect",dir],{input:go.stdout,encoding:"utf8",
    env:{...process.env,PG_LANE:"coverage",PG_PART:"postgres-0",PG_PLAN_FILE:file,PG_PLAN_HASH:digest(plan),
      GITHUB_RUN_ID:"77",GITHUB_RUN_ATTEMPT:"1",GH_TOKEN:"marker-private",IMAGE:""}});
  assert.equal(result.status,1);
  assert.match(result.stderr,/failure_test.go:3: expected three rows, got two \[REDACTED\]/);
  assert.match(result.stderr,/inspect the Go test diagnostics/);
  assert.doesNotMatch(result.stderr+result.stdout,/marker-private/);
  assert.throws(()=>readFileSync(join(dir,"receipt.json")),{code:"ENOENT"});
});

test("copied successes retain the real producer and a newer failure blocks reuse",async()=>{
  const original={name:"CI / Go coverage core",status:"completed",id:1,runner_id:2,run_id:15,run_attempt:1,conclusion:"success",
    started_at:"2026-12-01T00:00:00Z",completed_at:"2026-12-01T00:20:00Z",steps:[{name:"tests",conclusion:"success"}]};
  const copy={...original,id:2,run_attempt:2,created_at:"2026-12-01T00:30:00Z"};
  const rows=[[original],[copy],[{...copy,id:3,run_attempt:3,conclusion:"failure"}]];
  const github={rest:{actions:{listJobsForWorkflowRunAttempt:"jobs"}},paginate:async(_,params)=>rows[params.attempt_number-1]};
  const plan={lane:"coverage",issued:1,workers:[{part:"core"}]};
  const jobs=await actions.executions(github,{repo:{}},15,2);
  assert.deepEqual(actions.producerAttempts(plan,jobs),{core:1});
  assert.throws(()=>actions.producerAttempts(plan,[]),/missing/);
  assert.throws(()=>actions.producerAttempts(plan,[...jobs,...jobs]));
  assert.throws(()=>actions.producerAttempts({...plan,issued:2},jobs),/stale/);
  const failed=await actions.executions(github,{repo:{}},15,3);
  assert.throws(()=>actions.producerAttempts(plan,failed),/unsuccessful/);
  rows.push([original]);
  assert.deepEqual(await actions.executions(github,{repo:{}},15,4),failed);
});

test("trusted history admission, policy permissions and real log-only failure evidence",async()=>{
  const source="a".repeat(40);
  const sample={environment:"linux-amd64-go1.26.12-expanded-v1",source,lane:"e2e",run:"7",attempt:1,times:{[key(rows[0])]:100},overheads:[100]};
  assert.equal(actions.validateSample(sample,7,source,"e2e",1),sample);
  for(const change of [{source:"b".repeat(40)},{attempt:2},{lane:"coverage"},{environment:"old"},{times:{[key(rows[0])]:-1}},{overheads:[Infinity]}])
    assert.throws(()=>actions.validateSample({...sample,...change},7,source,"e2e",1));
  const workflow=await readWorkflow("ci-shared.yml");
  assert.deepEqual(workflow.permissions,{contents:"read"});
  const retention=name=>workflow.jobs.coverage.steps.find(step=>step.name===name).with["retention-days"];
  assert.equal(retention("Upload execution receipt"),"${{ inputs.full-postgres && 30 || 7 }}");
  assert.equal(retention("Upload source-bound coverage profiles"),7);
  const sourceWorkflow=await readWorkflow("postgres-source.yml");
  const receipt=Object.values(sourceWorkflow.jobs).flatMap(job=>job.steps).find(step=>step.with?.name?.startsWith("pg-proof-"));
  assert.equal(receipt.with["retention-days"],30);
  for(const id of ["coverage-plan","coverage-proof","result"]) assert.equal(workflow.jobs[id].permissions.actions,"read");
  assert.ok(!(await readWorkflow("production-image-e2e.yml")).jobs.report.steps.some(s=>s.id==="timing"));
  for(const job of [workflow.jobs.result]) {
    const timing=job.steps.find(s=>s.id==="timing");
    assert.equal(timing["continue-on-error"],true);
    assert.equal(timing.with["if-no-files-found"],"warn");
    assert.ok(job.steps.some(s=>s.if==="steps.timing.outcome == 'failure'" && s.run.includes("::warning::")));
    assert.ok(job.steps.filter(s=>s!==timing).every(s=>!s["continue-on-error"]));
  }
  for(const id of ["coverage","coverage-merge"]) assert.equal(workflow.jobs[id].permissions,undefined);
  const entries=[],context={repo:{owner:"example",repo:"repo"},runId:7,runAttempt:2};
  const core={info:s=>entries.push(JSON.parse(s)),error:s=>entries.push(JSON.parse(s))};
  const env={GH_TOKEN:"synthetic-credential",GITHUB_JOB:"receipt"};
  await assert.rejects(events.loggedGate({context,core,env,name:"coverage_proof",operation:async log=>{
    log("postgres_result",{part:"core",attempt:2,detail:env.GH_TOKEN});
    actions.producerAttempts({lane:"coverage",workers:[{part:"core"}]},[]);
  }}));
  assert.match(entries.at(-1).reason,/missing producer core/);
  assert.equal(entries.at(-1).run_id,7);
  assert.doesNotMatch(JSON.stringify(entries),/synthetic-credential/);
});

test("package startup, batch boundaries, stable affinity ties and an indivisible root",()=>{
  const items=Array.from({length:41},(_,i)=>({id:"r"+i,name:"Test"+i,package:"./p"}));
  const times=timingsByID(items,1000);
  const packed=n=>scheduler.pack(items.slice(0,n),times,1,false,0)[0].predicted;
  assert.equal(packed(1),5000);
  assert.equal(packed(40),44000);
  assert.equal(packed(41),47000);
  // Worker 1 is 4s behind but saves 4s by reusing the package.
  const tie=scheduler.pack([{...items[0],package:"./q"},items[1],items[2],items[3]],
    {r0:10000,r1:8000,r2:6000,r3:1000},2,false,0);
  assert.deepEqual(tie[1].stages,[["r1","r2","r3"]]);
  const slow=rows[0];
  const plan=schedule("e2e",rows,[{times:{[key(slow)]:TARGET}}]);
  assert.equal(plan.cause,"indivisible: "+slow.id);
  assert.equal(plan.cap,10);
  assert.equal(plan.workers.flatMap(w=>w.stages.flat()).length,rows.length);
});

test("unsafe registry and ambiguous test declarations fail before scheduling",t=>{
  const dir=mkdtempSync(join(tmpdir(),"inventory-"));
  t.after(()=>rmSync(dir,{force:true,recursive:true}));
  const db=join(dir,"scripts/e2e-db-cases");
  mkdirSync(db,{recursive:true});
  const item={phase:"precheck",id:"fixture/TestRoot",package:"./pkg",run:"^TestRoot$"};
  for(const cases of [[item,item],[{...item,phase:"invalid"}],[{...item,package:"../other"}],[{...item,run:".*"}]]) {
    writeFileSync(join(db,"fixture.json"),JSON.stringify({version:1,capability:"fixture",cases}));
    assert.throws(()=>readRegistry(dir));
  }
  writeFileSync(join(db,"fixture.json"),JSON.stringify({version:1,capability:"fixture",cases:[item]}));
  symlinkSync("fixture.json",join(db,"other.json"));
  assert.throws(()=>readRegistry(dir),/unsafe/);
  const {packages}=JSON.parse(readFileSync("scripts/postgres-coverage.json"));
  for(const pkg of packages) mkdirSync(join(dir,pkg),{recursive:true});
  const write=(file,body)=>writeFileSync(join(dir,packages[0],file),body);
  for(const prefix of [".","_"]) write(prefix+"bad_test.go","invalid");
  write("valid_test.go",'package p\nimport tt "testing"\nfunc TestRuntimeLogValid(t *tt.T) {}');
  assert.equal(actions.coverageRows(dir).length,1);
  for(const decl of ["Bad()","Bad(t int)","Bad(t,u *testing.T)","Bad(t *testing.B)",
      "Bad(t *testing.T) int","Bad[T any](t *testing.T)","Valid(t *testing.T)"]) {
    write("extra_test.go",'package p_test\nimport "testing"\nfunc TestRuntimeLog'+decl+' {}');
    assert.throws(()=>actions.coverageRows(dir),/ambiguous or invalid/);
  }
  for(const imports of ['. "testing"','testing "other"','"testing"; testing "other"']) {
    write("extra_test.go",`package p\nimport (${imports})\nfunc TestRuntimeLogBad(t *testing.T) {}`);
    assert.throws(()=>actions.coverageRows(dir),/ambiguous or invalid/);
  }
});

function offlineRun() {
  const {execFileSync}=require("node:child_process");
  const {digest,key}=require("./scripts/postgres-shards.cjs");
  const {workflowEvents}=require("./.github/scripts/workflow-events.cjs");
  const {prepare,verify}=require("./.github/scripts/postgres-matrix.cjs");
  const context={runId:77,runAttempt:1,repo:{owner:"example",repo:"repo"}};
  const artifacts=[],jobs=[],runs=[],archives=new Map(),outputs={};
  const core={info:console.log,error:console.error,setOutput:(k,v)=>outputs[k]=v};
  const log=(...args)=>workflowEvents({context,core})(...args);
  const github={rest:{actions:{listWorkflowRunArtifacts:"files",listJobsForWorkflowRunAttempt:"jobs",
    listWorkflowRuns:async()=>({data:{workflow_runs:runs}}),
    downloadArtifact:async({artifact_id})=>({data:archives.get(artifact_id)})}},
    paginate:async(endpoint,{run_id,attempt_number})=>endpoint==="files"?
      artifacts.filter(a=>a.workflow_run.id===run_id):jobs.filter(j=>j.run_id===run_id&&j.run_attempt===attempt_number)};
  function upload(name,file,data,run=context.runId) {
    const bytes=execFileSync("python3",["-c",`import sys,io,zipfile
b=io.BytesIO()
with zipfile.ZipFile(b,"w") as z: z.writestr(sys.argv[1],sys.stdin.buffer.read())
sys.stdout.buffer.write(b.getvalue())`,file],{input:JSON.stringify(data)});
    const id=archives.size+1;
    archives.set(id,bytes);
    const artifact={name,id,workflow_run:{id:run},digest:"sha256:"+digest(bytes),size_in_bytes:bytes.length};
    artifacts.push(artifact);
    return artifact;
  }
  function job(name,attempt,run=context.runId) {
    const j={id:jobs.length+1,name,run_id:run,run_attempt:attempt,status:"completed",runner_id:attempt,conclusion:"success",
      steps:[{name:"tests",conclusion:"success"}],started_at:"2026-12-10T00:01:00Z",completed_at:"2026-12-10T00:21:00Z",
      created_at:"2026-12-10T00:00:00Z"};
    jobs.push(j);
    return j;
  }
  const options={github,context,core,log,lane:"e2e",source:"a".repeat(40),candidate:'{"run_attempt":1}',image:"fixture",root:"."};
  const issue=async overrides=>{
    await prepare({...options,...overrides});
    return JSON.parse(require("node:fs").readFileSync(process.env.RUNNER_TEMP+"/plan.json"));
  };
  const receipts=[];
  function produce(plan,w,attempt) {
    const {part,stages}=w;
    const name=plan.lane==="e2e"?"PostgreSQL precheck shard "+part:
      part.startsWith("source-")?"CI / PostgreSQL source "+part:"CI / Go coverage "+part;
    const producer=job(name,attempt);
    const receipt={part,attempt,run:plan.run,source:plan.source,image:plan.image,plan:digest(plan),cleanup:stages.length,
      profiles:digest(part),times:Object.fromEntries(plan.rows.filter(r=>stages.flat().includes(r.id)).map(r=>[key(r),100])),packages:{p:100}};
    if (part.startsWith("source-") || part.startsWith("postgres-") && plan.lane!=="coverage") {
      if (part.startsWith("source-")) receipt.runner=plan.runner;
      receipt.required=plan.rows.filter(r=>stages.flat().includes(r.id)).flatMap(r=>r.subs.map(s=>key(r)+"/"+s)).sort();
    }
    receipts[plan.workers.indexOf(w)]=digest(receipt);
    const artifact=upload(`pg-proof-${plan.lane}-${part}-${attempt}`,"receipt.json",receipt);
    return {producer,artifact};
  }
  const freeze=plan=>JSON.stringify({hash:digest(plan),id:upload(outputs.name,"plan.json",plan).id,count:plan.workers.length});
  const check=(ref,overrides)=>verify({...options,ref,...overrides});
  return {context,options,outputs,artifacts,jobs,runs,receipts,job,upload,issue,produce,freeze,check,log};
}

function fixture(t) {
  const old=process.env.RUNNER_TEMP;
  const temp=mkdtempSync(join(tmpdir(),"offline-actions-"));
  process.env.RUNNER_TEMP=temp;
  t.after(()=>{
    if(old===undefined) delete process.env.RUNNER_TEMP;
    else process.env.RUNNER_TEMP=old;
    rmSync(temp,{recursive:true,force:true});
  });
  return offlineRun();
}

test("approved same-repository prechecks complete the verified automatic plan exactly once",async t=>{
  const f=fixture(t);
  const {github,core}=f.options;
  core.info=()=>{};
  const source=execFileSync("git",["rev-parse","HEAD"],{encoding:"utf8"}).trim();
  const trusted="a".repeat(40),repository={full_name:"example/repo"};
  const old=process.env.GITHUB_WORKFLOW_SHA;
  process.env.GITHUB_WORKFLOW_SHA=trusted;
  t.after(()=>{if(old===undefined) delete process.env.GITHUB_WORKFLOW_SHA; else process.env.GITHUB_WORKFLOW_SHA=old;});
  const pull={number:14,head:{sha:source,repo:repository},base:{ref:"main"}};
  Object.assign(f.context,{eventName:"pull_request_target",serverUrl:"https://github.com",payload:{pull_request:pull}});
  const automatic=await f.issue({lane:"instrumented",source,image:"",candidate:""});
  const ref=f.freeze(automatic);
  for(const w of automatic.workers) f.produce(automatic,w,1);
  const steps=(await readWorkflow("ci-shared.yml")).jobs.result.steps;
  const code=steps.find(s=>s.id==="verify").with.script;
  const execute=new Function("require","process","context","core","github",`return (async()=>{${code}})()`);
  await execute(name=>require(name.replace("./.ci-policy/","./")),{env:{...process.env,
    SOURCE:source,PLAN_REF:ref,PG_LANE:automatic.lane,FULL_POSTGRES:"false",MERGED:digest(f.receipts),
    GITHUB_REPOSITORY:repository.full_name}},f.context,core,github);
  const upload=steps.find(s=>s.with?.name?.startsWith("pg-pr-"));
  assert.match(upload.if,/pull_request_target/);
  assert.match(upload.if,/head.repo.full_name == github.repository/);
  const evidence=JSON.parse(readFileSync(join(process.env.RUNNER_TEMP,"source.json")));
  const receipt=f.upload("pg-pr-1","source.json",evidence);
  const aggregate=f.job("CI / Aggregate repository CI",1);
  aggregate.steps.push({name:upload.name,status:"completed",conclusion:"success"});
  const report=f.job("Report repository CI",1);
  const run={id:77,run_attempt:1,event:"pull_request_target",path:".github/workflows/ci-pr.yml",
    head_sha:trusted,repository,head_repository:repository,status:"completed",conclusion:"success"};
  const status={id:12,context:"Repository CI",creator:{login:"github-actions[bot]"},state:"success",
    target_url:"https://github.com/example/repo/actions/runs/77"};
  github.rest.actions.getWorkflowRun=async({run_id})=>({data:run_id===77?run:{}});
  github.rest.repos={listCommitStatusesForRef:"statuses"};
  const paginate=github.paginate;
  const statuses=[status];
  github.paginate=async(method,args)=>method==="statuses"?(args.ref===source?statuses:[]):paginate(method,args);
  f.context.runId=78;
  const opts={lane:"precheck",candidate:"",source};
  const plan=await f.issue(opts);
  assert.equal(plan.reused?.artifact,receipt.id);
  const combined=actions.inventoryFor("combined",root);
  const signature=r=>scheduler.sampleKey(r)+":"+r.id;
  assert.deepEqual([...automatic.rows,...plan.rows].map(signature).sort(),combined.map(signature).sort());
  assert.deepEqual([...automatic.rows.filter(r=>r.precheck),...plan.rows].map(r=>r.id).sort(),rows.map(r=>r.id).sort());
  assert.equal(plan.rows.filter(r=>r.name.startsWith("TestTeamService")).length,0);
  const select=(input,part)=>{
    const file=join(process.env.RUNNER_TEMP,"selection.json");
    writeFileSync(file,JSON.stringify(input));
    return spawnSync(process.execPath,["scripts/postgres-proof.cjs","select",part],{encoding:"utf8",env:{...process.env,
      PG_PLAN_FILE:file,PG_PLAN_HASH:digest(input),PG_LANE:input.lane,PG_PART:part,GITHUB_RUN_ID:input.run,IMAGE:input.image}});
  };
  const planned=f.freeze(plan);
  for(const w of plan.workers) {
    const result=select(plan,w.part);
    assert.equal(result.status,0,result.stderr);
    assert.equal(result.stdout.trim(),w.stages.map(s=>"cases:"+s.join(",")).join("|"));
    f.produce(plan,w,1);
  }
  assert.notEqual(select({...plan,reused:{...plan.reused,covered:digest([])}},plan.workers[0].part).status,0);
  assert.equal(await f.check(planned,opts),plan.workers.length);
  // A different PR on the same commit publishes its own successful status.
  // Neither verification nor a retry may switch away from our frozen run.
  statuses.unshift({...status,id:13,target_url:"https://github.com/example/repo/actions/runs/99"});
  assert.equal(await f.check(planned,opts),plan.workers.length);
  f.context.runAttempt=2;
  assert.deepEqual(await f.issue(opts),plan);
  assert.equal(f.outputs.existing,String(JSON.parse(planned).id));
  run.conclusion="failure";
  await assert.rejects(f.check(planned,opts),/automatic CI proof changed/);
  await assert.rejects(f.issue(opts),/automatic CI proof changed/);
  run.conclusion="success";
  const original=f.artifacts.indexOf(receipt);
  f.artifacts.splice(original,1);
  f.upload("pg-pr-1","source.json",evidence,77);
  await assert.rejects(f.check(planned,opts),/automatic CI proof changed/);
  f.artifacts.pop();
  f.artifacts.splice(original,0,receipt);
  f.context.runAttempt=1;
  pull.number=15;
  await assert.rejects(f.check(planned,opts),/automatic CI proof changed/);
  pull.number=14;
  f.context.runId=79;
  const fallback=async()=>{
    const full=await f.issue(opts);
    assert.equal(full.reused,undefined);
    assert.deepEqual(full.rows.map(r=>r.id),rows.map(r=>r.id).sort());
    return full;
  };
  await fallback();
  statuses.shift();
  for(const [target,field,value] of [
    [status,"state","pending"],[status,"creator",{login:"other"}],[run,"event","pull_request"],
    [run,"run_attempt",2],[run,"path",".github/workflows/ci-push.yml"],[run,"conclusion","cancelled"],
    [pull,"number",15],[pull.head,"repo",{full_name:"fork/repo"}],[pull.head,"sha",trusted],
    [process.env,"GITHUB_WORKFLOW_SHA","b".repeat(40)],[aggregate.steps.at(-1),"conclusion","skipped"],
    [f.artifacts.find(a=>a.name.startsWith("pg-proof-instrumented-postgres-")),"digest","invalid"],
    [receipt,"expired",true],
  ]) {
    const previous=target[field];
    target[field]=value;
    await fallback();
    target[field]=previous;
  }
  f.upload("pg-pr-1","source.json",evidence,77);
  await fallback();
  f.artifacts.pop();
  // Only the status publication failed. GitHub may copy successful jobs
  // into the retry without running them or producing new artifacts.
  run.run_attempt=2;
  report.conclusion="failure";
  const retry=f.job("Report repository CI",2,77);
  f.jobs.push({...aggregate,id:1001,run_attempt:2,created_at:"2026-12-10T00:30:00Z"});
  const retried=await f.issue(opts);
  assert.deepEqual(retried.reused,plan.reused);
  assert.deepEqual(retried.rows,plan.rows);
  f.context.runId=78;
  assert.equal(await f.check(planned,opts),plan.workers.length);
  f.context.runId=79;
  retry.conclusion="failure";
  await fallback();
  retry.conclusion="success";
  f.job("CI / Go coverage core",2,77);
  await fallback();
  f.jobs.pop();
  f.artifacts.splice(f.artifacts.indexOf(receipt),1);
  const full=await fallback();
  f.freeze(full);
  f.artifacts.push(receipt);
  f.context.runAttempt=2;
  assert.deepEqual(await f.issue(opts),full);
});

test("freeze once, distinguish lost plans from failed planning and require fresh candidate proof",async t=>{
  const f=fixture(t);
  f.options.core.info=()=>{};
  const old=join(process.env.RUNNER_TEMP,"old");
  mkdirSync(join(old,"scripts"),{recursive:true});
  writeFileSync(join(old,"scripts/e2e-host-controller.sh"),"old");
  await assert.rejects(f.issue({root:old}),/sync main/);
  const plan=await f.issue();
  const ref=f.freeze(plan);
  for(const w of plan.workers) f.produce(plan,w,1);
  assert.equal(await f.check(ref),plan.workers.length);
  f.context.runAttempt=2;
  assert.deepEqual(await f.issue(),plan);
  assert.equal(f.outputs.existing,String(JSON.parse(ref).id));
  for(const override of [{source:"b".repeat(40)},{image:"other"},{candidate:"other"}])
    await assert.rejects(f.check(ref,override),/generation/);
  for(const change of [{hash:digest("other")},{count:2}])
    await assert.rejects(f.check(JSON.stringify({...JSON.parse(ref),...change})),/generation/);
  const rebuilt={candidate:'{"run_attempt":2}',image:"other"};
  const next=await f.issue(rebuilt);
  assert.equal(next.issued,2);
  const rebuiltRef=f.freeze(next);
  await assert.rejects(f.check(rebuiltRef,rebuilt),/stale/);
  const count=next.workers.length;
  f.job(`PostgreSQL precheck shard ${count}`,1);
  f.job(`PostgreSQL precheck shard ${count+1}`,1);
  for (const worker of next.workers) f.produce(next,worker,2);
  assert.equal(await f.check(rebuiltRef,rebuilt),count);
  f.job(`PostgreSQL precheck shard ${count}`,2);
  await assert.rejects(f.check(rebuiltRef,rebuilt),/unexpected/);
  f.artifacts.shift();
  await assert.rejects(f.issue(),/plan lost/);
  f.jobs.length=0;
  const planner=f.job("Authorize and resolve production image",1);
  planner.conclusion="failure";
  planner.steps=[{name:"Freeze PostgreSQL plan",conclusion:"success"}];
  await assert.rejects(f.issue(),/plan lost/);
  planner.steps[0].conclusion="failure";
  assert.equal((await f.issue()).issued,2);
});

test("merge-only retries require latest real attempts, including 2 and 10, and intact receipts",async t=>{
  const f=fixture(t);
  f.options.core.info=()=>{};
  Object.assign(f.options,{lane:"coverage",image:"",candidate:""});
  f.context.runAttempt=2;
  const plan=await f.issue();
  const ref=f.freeze(plan);
  const originals=plan.workers.map(w=>f.produce(plan,w,2));
  const earlier=digest(f.receipts);
  f.context.runAttempt=10;
  for(const {producer} of originals.slice(1)) f.jobs.push({...producer,id:producer.id+100,run_attempt:10,created_at:"2026-12-10T00:30:00Z"});
  const {artifact}=f.produce(plan,plan.workers[0],10);
  f.context.runAttempt=11;
  const merged=digest(f.receipts);
  assert.equal(await f.check(ref,{merged}),plan.workers.length);
  mkdirSync(join(process.env.RUNNER_TEMP,"timings.json"));
  const warnings=[];
  assert.equal(await f.check(ref,{merged,write:true,log:(event,data)=>warnings.push({event,...data})}),plan.workers.length);
  assert.equal(warnings.at(-1).event,"postgres_timing_unavailable");
  assert.equal(warnings.at(-1).reason,"EISDIR");
  assert.equal(warnings.at(-1).level,"WARN");
  await assert.rejects(f.check(ref,{merged:earlier}),/merged profiles/);
  f.artifacts.pop();
  await assert.rejects(f.check(ref,{merged}),/missing or ambiguous/);
  f.artifacts.push(artifact,{...artifact,id:99});
  await assert.rejects(f.check(ref,{merged}),/missing or ambiguous/);
  f.artifacts.pop();
  artifact.digest="bad";
  await assert.rejects(f.check(ref,{merged}),/digest mismatch/);
});

test("normal stdout and stderr identify rejected history, failed selection and a corrupt retry",t=>{
  fixture(t);
  const child=spawnSync(process.execPath,["-e",`(async()=>{
    const f=(${offlineRun.toString()})();
    const repo={full_name:"example/repo"};
    f.runs.push({id:12,run_attempt:1,event:"workflow_run",conclusion:"success",head_branch:"main",
      path:".github/workflows/release-rc.yml",repository:repo,head_repository:repo,display_title:"Release prerelease: "+f.options.source});
    f.job("Verify complete production candidate / Aggregate production E2E results",1,12);
    f.upload("pg-times-e2e-1","timings.json",{bad:process.env.GH_TOKEN},12);
    const plan=await f.issue();
    const ref=f.freeze(plan);
    const hash=JSON.parse(ref).hash;
    f.log("selection_manifest",{lane:"e2e",hash,stage:0,expected:plan.workers.flatMap(w=>w.stages.flat()),detail:process.env.GH_TOKEN});
    const {spawnSync}=require("node:child_process");
    const result=spawnSync(process.execPath,["scripts/postgres-proof.cjs","select","0"],{encoding:"utf8",
      env:{...process.env,PG_LANE:"e2e",PG_PART:"0",PG_PLAN_HASH:hash,PG_PLAN_FILE:process.env.RUNNER_TEMP+"/plan.json",
        GITHUB_RUN_ID:"77",GITHUB_RUN_ATTEMPT:"1",IMAGE:"wrong"}});
    if(!result.status) throw Error("selection unexpectedly passed");
    process.stderr.write(result.stderr);
    for(const w of plan.workers) f.produce(plan,w,1);
    f.context.runAttempt=2;
    f.produce(plan,plan.workers[0],2).artifact.digest="bad";
    await require("node:assert/strict").rejects(f.check(ref),/digest mismatch/);
  })()`],{encoding:"utf8",env:{...process.env,RUNNER_DEBUG:"0",ACTIONS_STEP_DEBUG:"false",GH_TOKEN:"marker-secret"}});
  assert.equal(child.status,0,child.stderr);
  const raw=child.stdout+"\n"+child.stderr;
  assert.doesNotMatch(raw,/marker-secret/);
  const records=raw.trim().split(/\n+/).map(line=>JSON.parse(line)).filter(r=>Number(r.run_id)===77);
  const chunks=Map.groupBy(records.filter(r=>r.event==="diagnostic_chunk"),r=>r.digest);
  assert.ok(chunks.size>0);
  for(const [hash,parts] of chunks) {
    parts.sort((a,b)=>a.index-b.index);
    assert.equal(parts.length,parts[0].count);
    parts.forEach((p,i)=>{assert.equal(p.index,i);assert.equal(p.count,parts.length)});
    const encoded=parts.map(p=>p.payload).join("");
    assert.equal(digest(encoded),hash);
    records.push(JSON.parse(encoded));
  }
  const warnings=records.filter(r=>r.event==="postgres_history"&&r.level==="WARN");
  assert.equal(warnings[0].history_run,12);
  assert.equal(warnings[0].artifact_name,"pg-times-e2e-1");
  assert.deepEqual(warnings[0].artifact_ids,[1]);
  assert.equal(warnings[0].reason,"incompatible timing sample");
  assert.match(warnings.at(-1).reason,/bootstrap/);
  const assignment=records.find(r=>r.event==="postgres_assignment");
  assert.equal(assignment.cap,10);
  assert.equal(assignment.count,cold.workers.length);
  const selected=records.filter(r=>r.lane==="e2e"&&r.hash===assignment.hash)
    .sort((a,b)=>a.attempt-b.attempt||Number(a.stage)-Number(b.stage));
  assert.deepEqual(selected.find(r=>r.event==="selection_manifest").expected.sort(),
    selected.filter(r=>r.event==="postgres_estimates").flatMap(r=>r.assigned.map(([id])=>id)).sort());
  const failures=selected.filter(r=>r.level==="ERROR");
  assert.deepEqual(failures.map(r=>[Number(r.attempt),r.stage,r.part]),[[1,"select","0"],[2,"receipt","0"]]);
  assert.match(failures[0].reason,/wrong PostgreSQL plan/);
  assert.match(failures[0].action,/restore the frozen plan/);
  assert.equal(failures[1].producer,2);
  assert.match(failures[1].reason,/corrupt/);
  assert.match(failures[1].action,/rerun producer 0/);
});

test("one exact package/root join preserves the full registry and all five PostgreSQL coverage groups",()=>{
  const profiles=actions.profileRows(root);
  const inventory=readRegistry(root,true);
  const joined=scheduler.joinInventory(inventory,profiles);
  const policyGroups=Object.groupBy(profiles,r=>r.profile);
  const selected=Object.fromEntries(Object.entries(policyGroups).map(([name,list])=>[name,list.length]));
  assert.deepEqual(selected,{ordinary:39,evidence_only:22,audit:18,session:37,parallel:5});
  const cases=new Set(inventory.map(key));
  const registered=profiles.filter(r=>cases.has(key(r))).length;
  assert.equal(registered,97);
  assert.equal(policyGroups.ordinary.filter(r=>cases.has(key(r))).length,21);
  assert.equal(inventory.length,432);
  assert.equal(inventory.flatMap(r=>r.subs).length,104);
  assert.deepEqual(joined.filter(r=>!r.coverageOnly).map(({profile,...row})=>row),inventory);
  const signature=r=>r.profile+":"+key(r);
  assert.deepEqual(joined.filter(r=>r.profile).map(signature).sort(),profiles.map(signature).sort());
  const combined=actions.inventoryFor("combined",root);
  const split=actions.inventoryFor("instrumented",root);
  assert.deepEqual(combined.filter(r=>r.profile),split);
  const team = combined.filter(r=>r.package==="./internal/service" && r.name.startsWith("TestTeamService"));
  assert.equal(team.length,7);
  assert.ok(team.every(r=>r.precheck && r.profile==="audit"));
  for (const name of [
    "TestHeadingAtomicRemember","TestHeadingLifecycleAndErasure","TestHeadingRecallAccessPaths",
    "TestRunUpAutomaticallyMigratesLegacyPrivateHistory","TestRunUpBlocksAmbiguousPrivateWriter",
    "TestFeatureStoragePostgresRestrictedRuntimeReceipt",
  ]) {
    const rows=combined.filter(r=>r.name===name);
    assert.equal(rows.length,1,name);
    assert.ok(rows[0].precheck && rows[0].profile==="evidence_only",name);
  }
  assert.ok(split.some(r=>r.name==="TestFixtureCloneIsolation" && r.subs.includes("roles")));
  assert.equal(split.filter(r=>r.package==="./internal/storage/redis").length,7);
  assert.deepEqual(combined.filter(r=>!r.coverageOnly||r.precheck).map(r=>r.id).sort(),inventory.map(r=>r.id).sort());
  const plan=schedule("combined",combined);
  const workers=p=>p.workers.filter(w=>w.part.startsWith("postgres-"));
  assert.deepEqual(workers(plan),workers(schedule("instrumented",split)));
  assert.ok(workers(plan).length>3);
  assert.ok(plan.peak<27*60_000);
  assert.deepEqual(plan.workers.flatMap(w=>w.stages.flat()).sort(),combined.map(r=>r.id).sort());
  assert.equal(plan.workers.filter(w=>w.part==="core").length,1);
  const shared=joined.filter(r=>r.profile&&!r.coverageOnly);
  console.log({shared:shared.length,separate:registered-shared.length,peak:plan.peak,waves:plan.waves});
  assert.ok(shared.every(r=>!(/Measurement|Pacing/).test(r.name)));
  const pair=joined.filter(r=>key(r)==="./cmd/eval-runner/TestBootstrapSeedIdentityAndCredentialRejection");
  assert.equal(pair.length,2);
  assert.ok(pair.some(r=>!r.profile && !r.coverageOnly));
  assert.ok(pair.some(r=>r.profile && r.coverageOnly));
  const a=inventory[0],other={...a,id:"foreign",package:"./foreign",profile:"ordinary"};
  assert.equal(scheduler.joinInventory([a],[other]).length,2);
  assert.throws(()=>scheduler.joinInventory([a],[other,other]));
});

test("named subsets create only selected stages and isolate expensive roots",()=>{
  const migrations=["migration/TestV3Installer","migration/TestPostgresSchemaEquivalence"];
  for (const ids of [[migrations[0]],[migrations[1]],migrations]) {
    const {plan}=scheduler.manualPlan(root,"development",ids);
    assert.equal(plan.workers.length,1);
    assert.deepEqual(plan.workers.flatMap(w=>w.stages.flat()).sort(),ids.toSorted());
    assert.ok(plan.workers.every(w=>w.stages.length===1));
  }
  const items=readRegistry(root,true,true).slice(0,3);
  const plan=schedule("development",items,[{times:{[key(items[0])]:TARGET}}]);
  assert.deepEqual(plan.workers[0].stages,[[items[0].id]]);
  assert.match(plan.cause,/indivisible/);
  const growth=Array.from({length:1120},(_,i)=>({area:"equivalence",purpose:"functional",package:"./fixture",id:"fixture/Test"+i,name:"Test"+i}));
  const sample=ms=>({times:Object.fromEntries(growth.map(r=>[key(r),Math.ceil(ms/112)]))});
  const slow=schedule("development",growth,[sample(1058000),sample(1348000),sample(1446000)]);
  assert.ok(slow.workers.length>10 && slow.peak<=TARGET && slow.waves[0]>1);
  assert.ok(slow.finish>slow.peak);
  assert.equal(new Set(slow.workers.flatMap(w=>w.stages.flat())).size,growth.length);
});

test("chronological held-out replay preserves all 788 cases and whole runs",()=>{
  const replay=require("./tests/uat/postgres-replay.json");
  // Preserve the exact historical key digest. New cases run in the current
  // plan at their forecast cost without borrowing an older case's timing.
  const unobserved=new Set(replay.unobserved);
  // Recover historical keys from the timing seed. An observed case added
  // after that seed keeps its original identity in the replay fixture.
  const seed=require("./scripts/postgres-timing-seed.json").milliseconds;
  const live=new Set(rows.map(r=>r.id));
  const archived=Object.entries(seed).filter(([id])=>!live.has(id))
    .map(([id,[pkg]])=>({id,name:id.split("/")[1],package:pkg,subs:[]}));
  for(const [id,pkg] of Object.entries(replay.archived)) archived.push({id,name:id.split("/")[1],package:pkg,subs:[]});
  assert.equal(archived.length,390);
  const original=[...rows.filter(r=>!unobserved.has(r.id)),...archived];
  assert.equal(original.length,788);
  const keys=original.map(key).sort();
  assert.equal(digest(keys),replay.keys);
  // Freeze placement on the 788 historical cases, independent of the live inventory.
  assert.equal(digest(schedule("fork",original).workers),
    "94e8a09c9ab1865cdc6b964c31110f90c7423c0142e33afe6edf4a492379d063");
  const lookup=new Map(original.map(r=>[r.id,key(r)])),history=[];
  const pinned=scheduler.manualPlan(root,"development",["all"]).plan;
  const fork=scheduler.manualPlan(root,"fork",["all"]).plan;
  assert.deepEqual(fork.workers,schedule("fork",rows).workers);
  assert.deepEqual(pinned.rows.map(({area,purpose,...identity})=>identity),fork.rows);
  assert.deepEqual(pinned.times,fork.times);
  for (const [run,values] of Object.entries(replay.runs)) {
    assert.equal(values.length,keys.length);
    const times=Object.fromEntries(keys.map((id,i)=>[id,values[i]]));
    const forecast=(plan,expected=original)=>{
      const observed=plan.workers.map(worker=>{
        const assigned=worker.stages.flat();
        // Reserve the forecast cost of new tests absent from the historical
        // inventory. Never give an unobserved case a zero duration.
        const overhead=plan.lane==="e2e"
          ? worker.predicted-assigned.reduce((n,id)=>n+plan.times[id],0)
          : worker.setup;
        return overhead+assigned.reduce((n,id)=>n+(lookup.has(id)?times[lookup.get(id)]:plan.times[id]),0);
      });
      const matched=plan.workers.flatMap(w=>w.stages.flat());
      assert.deepEqual(matched.sort(),expected.map(r=>r.id).sort());
      assert.ok(observed.every(Number.isFinite));
      return {jobs:plan.workers.length,predicted:plan.peak,observed:Math.max(...observed),waves:plan.waves,
        finish:plan.finish,runner_ms:observed.reduce((a,b)=>a+b,0)};
    };
    const before=forecast(schedule("e2e",original,[],true));
    const manual=forecast(pinned,rows);
    const production=forecast(schedule("precheck",original,history.slice(-3)));
    const forkReplay=forecast(fork,rows);
    console.log({run,before,manual,forkReplay,production});
    assert.ok(manual.observed<27*60000 && forkReplay.observed<27*60000 && production.observed<27*60000);
    history.push({times,overheads:[109000]});
  }
  assert.equal(history.length,6);
});

for (const lane of ["combined","instrumented","precheck"]) {
  test("issued "+lane+" plan verifies its original execution and rejects changed inventory or generation",async t=>{
    const f=fixture(t);
    f.options.core.info=()=>{};
    const opts={lane,candidate:"",image:lane==="precheck"?"fixture":""};
    const created="2026-12-10T00:00:00Z";
    const repository={full_name:"example/repo"};
    f.runs.push({id:12,run_attempt:1,event:"push",head_branch:"main",head_sha:f.options.source,created_at:created,
      path:".github/workflows/ci-push.yml",conclusion:"success",repository,head_repository:repository});
    f.job("CI / Aggregate repository CI",1,12);
    f.upload("pg-times-combined-1","timings.json",{environment:"linux-amd64-go1.26.12-expanded-v1",lane:"combined",source:f.options.source,
      run:"12",attempt:1,times:{[key(rows[0])]:1000},overheads:[109000],coverageOverheads:[150000]},12);
    const plan=await f.issue(opts);
    assert.equal(plan.history[0].created,created);
    assert.equal(plan.inventory,digest(plan.rows));
    assert.equal(plan.generation,1);
    const ref=f.freeze(plan);
    for(const w of plan.workers) f.produce(plan,w,1);
    const check=reference=>f.check(reference,{...opts,merged:digest(f.receipts)});
    assert.equal(await check(ref),plan.workers.length);
    if (lane==="combined") {
      await f.check(ref,{...opts,merged:digest(f.receipts),write:true});
      const timing=JSON.parse(readFileSync(join(process.env.RUNNER_TEMP,"timings.json")));
      const expected=prefix=>plan.workers.filter(w=>w.part.startsWith(prefix))
        .map(w=>1200000-w.stages.flat().length*100-w.batchSetup);
      assert.deepEqual(timing.overheads,expected("source-"));
      assert.deepEqual(timing.coverageOverheads,expected("postgres-"));
      const forecast=coverageOverheads=>schedule(lane,plan.rows,[{...timing,overheads:[110000],coverageOverheads}]);
      const normal=forecast([150000]),slow=forecast([850000]);
      assert.equal(slow.coverageOverhead,850000);
      const sources=p=>p.workers.filter(w=>w.part.startsWith("source-"));
      assert.deepEqual(sources(normal),sources(slow));
      assert.equal(normal.waves[0],slow.waves[0]);
    }
    for(const change of [{generation:2},{inventory:digest([])},{runner:"golang:latest"}])
      await assert.rejects(check(f.freeze({...plan,...change})),/invalid frozen source inventory/);
    for (const change of [{environment:undefined},{environment:"linux-amd64-go1.26.12-clones-v3"},
        {policy:undefined},{policy:digest("wrong")}]) {
      const altered={...plan,...change};
      await assert.rejects(check(f.freeze(altered)),/wrong frozen plan generation/);
      if (lane==="precheck") continue;
      const part=plan.workers.find(w=>w.part.startsWith("postgres-")).part;
      assert.throws(()=>proof.plannedFiles(altered,"core"),/incompatible expanded coverage policy/);
      assert.throws(()=>proof.validateReceipt(altered,part,1,{},digest(altered)),/incompatible expanded coverage policy/);
      await assert.rejects(proof.collect(altered,part,[]),/incompatible expanded coverage policy/);
      const file=join(process.env.RUNNER_TEMP,"altered.json");
      altered.source=execFileSync("git",["rev-parse","HEAD"],{encoding:"utf8"}).trim();
      writeFileSync(file,JSON.stringify(altered));
      const env={...process.env,PG_PLAN_FILE:file,PG_PLAN_HASH:digest(altered),GITHUB_RUN_ID:plan.run,
        PG_LANE:lane,PG_PART:part,IMAGE:""};
      for (const command of ["expanded","merge"]) {
        const result=spawnSync(process.execPath,["scripts/postgres-proof.cjs",command],{env,encoding:"utf8"});
        assert.notEqual(result.status,0);
        assert.match(result.stderr,/incompatible expanded coverage policy/);
      }
    }
  });
}

test("split Go diagnostics preserve interleaved test lines and report interrupted capture",t=>{
  const temp=mkdtempSync(join(tmpdir(),"pg-output-"));
  t.after(()=>rmSync(temp,{recursive:true,force:true}));
  const row={name:"TestLog",package:"./fixture",id:"./fixture/TestLog"};
  const plan={source:execFileSync("git",["rev-parse","HEAD"],{encoding:"utf8"}).trim(),lane:"coverage",
    run:"77",image:"",rows:[row],workers:[{part:"postgres-0",stages:[[row.id]]}]};
  const file=join(temp,"plan.json");
  writeFileSync(file,JSON.stringify(plan));
  const collect=lines=>spawnSync(process.execPath,["scripts/postgres-proof.cjs","collect",temp],{encoding:"utf8",
    input:lines.map(([Package,Test,Output])=>JSON.stringify({Action:"output",Package,Test,Output})).join("\n")+"\n"+
      JSON.stringify({Action:"pass",Package:row.package,Test:row.name,Elapsed:1})+"\n",
    env:{...process.env,PG_LANE:"coverage",PG_PART:"postgres-0",PG_PLAN_FILE:file,PG_PLAN_HASH:digest(plan),
      GITHUB_RUN_ID:"77",GITHUB_RUN_ATTEMPT:"1",GH_TOKEN:"marker-private",IMAGE:""}});
  const result=collect([["a","TestLog","first marker-"],["b","TestLog","second "],["a","TestChild","child\n"],
    ["a","TestLog","private line\n"],["b","TestLog","line\nunfinished"]]);
  assert.equal(result.status,0,result.stderr);
  assert.match(result.stderr,/first \[REDACTED\] line/);
  assert.match(result.stderr,/second line/);
  assert.match(result.stderr,/diagnostic_capture_incomplete/);
  assert.doesNotMatch(result.stderr,/marker-private|unfinished/);
  assert.notEqual(collect([["a","TestLog","x".repeat(262145)]]).status,0);
});

test("source receipts bind every attempt to the frozen Go runner",()=>{
  const row=readRegistry(root,true,true)[0];
  const plan=schedule("development",[row]);
  const part=plan.workers[0].part;
  const receipt={part,attempt:2,plan:digest(plan),runner:plan.runner,cleanup:1,times:{[key(row)]:10},
    required:(row.subs||[]).map(s=>key(row)+"/"+s).sort()};
  proof.validateReceipt(plan,part,2,receipt,digest(plan));
  for (const runner of ["golang:1.26.12-bookworm","golang@sha256:"+"b".repeat(64),undefined])
    assert.throws(()=>proof.validateReceipt(plan,part,2,{...receipt,runner},digest(plan)),/runner/);
});

test("each package and mode pays setup once per forty roots",()=>{
  const mixed=Array.from({length:700},(_,i)=>({area:"memory",purpose:"functional",id:"fixture/Test"+i,package:"./fixture",name:"Test"+i,
    ...(i<350?{profile:"session"}:{})}));
  const times=Object.fromEntries(mixed.map(r=>[scheduler.sampleKey(r),1]));
  const plan=schedule("development",mixed,[{times,overheads:[109000]}]);
  assert.ok(plan.workers.some(w=>w.stages.flat().length>40));
  for (const w of plan.workers) {
    const ids=w.stages.flat();
    const profiled=mixed.filter(r=>r.profile && ids.includes(r.id)).length;
    assert.equal(w.batchSetup,Math.ceil(profiled/40)*9000+Math.ceil((ids.length-profiled)/40)*4000);
  }
});

test("combined and instrumented plans extract bounded support inputs from bare Git",t=>{
  fixture(t);
  const source=execFileSync("git",["rev-parse","HEAD"],{encoding:"utf8"}).trim();
  const input=actions.coverageInputs(root,source,"combined");
  const objects=join(input,"objects.git");
  const git=(args,data)=>execFileSync("git",["--git-dir",objects,...args],{input:data,encoding:"utf8"}).trim();
  const registry="scripts/e2e-db-cases/postgres.json";
  const support="internal/service/example_test.go";
  const snapshot=(tree,lane)=>actions.readCoverageTree(objects,tree,mkdtempSync(join(process.env.RUNNER_TEMP,"tree-")),lane);
  const change=(file,mode,data)=>{
    git(["read-tree",source]);
    const blob=git(["hash-object","-w","--stdin"],data);
    git(["update-index","--add","--cacheinfo",mode,blob,file]);
    return git(["write-tree"]);
  };
  const unregistered=change("internal/newpackage/ordinary_test.go","100644",
    '//go:build integration\n\npackage newpackage\nimport "testing"\nfunc TestUnregistered(t *testing.T) {}\n');
  const tree=change(support,"100644","package service");
  for (const lane of ["combined","instrumented"]) {
    const dir=snapshot(tree,lane);
    // An earlier checkout can have other unregistered roots. Prove that a new
    // package is checked before selecting the mode-specific coverage rows.
    const added=snapshot(unregistered,lane);
    assert.throws(()=>actions.inventoryFor(lane,added),/no entry for TestUnregistered/);
    assert.equal(readFileSync(join(dir,support),"utf8"),"package service");
    assert.deepEqual(readFileSync(join(dir,registry)),readFileSync(join(input,registry)));
    for (const bad of [change(support,"120000","../../outside"),change(support,"100644",Buffer.alloc((8<<20)+1)),
        change("internal/service/bad\\name_test.go","100644","unsafe")])
      assert.throws(()=>snapshot(bad,lane),/unsafe or oversized/);
  }
  assert.throws(()=>snapshot(change(registry,"120000","../outside"),"combined"),/unsafe or oversized/);
});

test("source workers must seal their empty profile inventory alongside instrumented workers",t=>{
  const temp=mkdtempSync(join(tmpdir(),"combined-seals-"));
  t.after(()=>rmSync(temp,{recursive:true,force:true}));
  const service=rows.find(r=>r.name==="TestFixtureCloneIsolation");
  const standalone=rows.find(r=>r.name==="TestV3Installer");
  const plan={source:"a".repeat(40),run:"77",image:"",issued:1,runner:scheduler.SOURCE_RUNNER,
    lane:"combined",environment:actions.environment,policy:actions.policyDigest(),rows:[standalone,{...service,profile:"storage"}],
    workers:[{part:"core",stages:[]},{part:"source-0",stages:[[standalone.id]]},
      {part:"postgres-1",stages:[[service.id]]}]};
  const hash=digest(plan), producers={};
  for(const {part} of plan.workers) {
    const dir=join(temp,"go-coverage-"+part+"-77-1");
    mkdirSync(dir);
    producers[part]=1;
    for(const file of proof.plannedFiles(plan,part))
      writeFileSync(join(dir,file),"mode: atomic\nexample/pkg/main.go:1.1,2.1 1 0\n");
    const profiles=proof.sealedProfiles(plan,part,dir,plan.source+"\n77\n1\n",true);
    const selected=proof.selection(plan,part).rows;
    writeFileSync(join(dir,"receipt.json"),JSON.stringify({part,source:plan.source,run:"77",image:"",
      attempt:1,runner:plan.runner,cleanup:1,profiles,plan:hash,
      times:Object.fromEntries(selected.map(r=>[key(r),1])),
      required:selected.flatMap(r=>r.subs.map(s=>key(r)+"/"+s)).sort()}));
  }
  const source=join(temp,"go-coverage-source-0-77-1");
  const verify=()=>proof.selectArtifacts(plan,hash,temp,1,producers);
  assert.equal(verify().length,3);
  assert.equal(readFileSync(join(source,"profiles.sha256"),"utf8"),"");
  writeFileSync(join(source,"profiles.sha256"),"foreign");
  assert.throws(verify,/checksum mismatch/);
  writeFileSync(join(source,"foreign.raw"),"mode: atomic\n");
  assert.throws(verify,/unexpected or missing raw profile/);
});

test("hosted service workers require every named child and completed teardown",async()=>{
  const row={id:"service/TestRoot",name:"TestRoot",package:"./service",subs:["required"]};
  const part="postgres-1";
  const plan={lane:"instrumented",environment:actions.environment,policy:actions.policyDigest(),rows:[row],workers:[{part,stages:[[row.id]]}]};
  const pass={Package:"example/service",Action:"pass",Test:"TestRoot",Elapsed:1};
  const lines=[{...pass,Test:"TestRoot/required"},pass,{event:"postgres_stage_cleanup",outcome:"passed"}];
  const read=items=>proof.collect(plan,part,items.map(e=>JSON.stringify(e)));
  const receipt={...await read(lines),part,plan:digest(plan),profiles:digest(part),attempt:1};
  proof.validateReceipt(plan,part,1,receipt,digest(plan));
  for (const change of [{cleanup:0},{required:[]}])
    assert.throws(()=>proof.validateReceipt(plan,part,1,{...receipt,...change},digest(plan)));
  for (const items of [lines.slice(1),lines.slice(0,-1),[...lines,lines.at(-1)],
      [{...lines[0],Action:"skip"},...lines.slice(1)]]) await assert.rejects(read(items));
});
