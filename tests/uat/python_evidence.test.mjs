import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { readdirSync } from "node:fs";
import { test } from "node:test";
import evidence from "../../.github/scripts/python-evidence.cjs";
import { readWorkflow } from "./workflow_helpers.mjs";

const source="c".repeat(40);
const context={repo:{owner:"example",repo:"dense-mem"}};

function fixture() {
  const repository={full_name:"example/dense-mem"};
  const run={id:10,workflow_id:12,head_sha:source,run_attempt:2,path:".github/workflows/ci-push.yml",
    head_branch:"main",event:"push",repository,head_repository:repository,status:"completed",conclusion:"success"};
  const artifacts=[], jobs=[], archives=new Map(), events=[];
  const github={rest:{actions:{
    listWorkflowRuns:async params=>{
      assert.equal(params.head_sha,source);
      assert.equal(params.workflow_id,"ci-push.yml");
      return {data:{workflow_runs:[run]}};
    },
    listJobsForWorkflowRunAttempt:"jobs",
    listWorkflowRunArtifacts:"files",
    getWorkflowRun:async()=>({data:run}),
    downloadArtifact:async params=>({data:archives.get(params.artifact_id)}),
  }},paginate:async(endpoint,args)=>endpoint==="jobs"?jobs.filter(j=>j.run_attempt===args.attempt_number):artifacts};
  const success=name=>({status:"completed",conclusion:"success",name});
  function job(name,attempt) {
    const record={...success(name),run_attempt:attempt,run_id:run.id,id:jobs.length+1,steps:[
      success("Validate installed Python package"), success("Retain verified Python suite evidence"),
    ]};
    jobs.push(record);
    return record;
  }
  function upload(python,attempt,change={},file="proof.json") {
    const raw={schema:1,source,run:"10",attempt:String(attempt),python,sdk:"latest",covered:90,total:100,
      suites:{installed:{passed:true,inputs:String(attempt).repeat(64)}},...change};
    const data=execFileSync("python3",["-c",`import io,sys,zipfile
b=io.BytesIO()
with zipfile.ZipFile(b,"w") as z: z.writestr(sys.argv[1],sys.stdin.buffer.read())
sys.stdout.buffer.write(b.getvalue())`,file],{input:JSON.stringify(raw)});
    const id=artifacts.length+1;
    archives.set(id,data);
    const record={name:"python-proof-"+python+"-latest-"+attempt,id,size_in_bytes:data.length,
      digest:"sha256:"+createHash("sha256").update(data).digest("hex"),workflow_run:{id:run.id}};
    artifacts.push(record);
    return record;
  }
  job("CI / Aggregate repository CI",2);
  job("CI / Python 3.12 (latest)",1);
  job("CI / Python 3.14 (latest)",1);
  job("CI / Python 3.14 (latest)",2);
  const lookup=()=>evidence.lookup({github,context,source,log:(event,data)=>events.push({event,...data})});
  return {github,jobs,run,job,upload,lookup,events};
}

test("suite reuse requires the actual latest successful attempt of each environment",async()=>{
  const f=fixture();
  f.upload("3.12",1);
  f.upload("3.14",1);
  const newest=f.upload("3.14",2);
  const results=await f.lookup();
  assert.deepEqual(Object.keys(results),["3.12-latest","3.14-latest"]);
  assert.equal(results["3.12-latest"].attempt,1);
  assert.equal(results["3.14-latest"].suites.installed.inputs,"2".repeat(64));
  newest.expired=true;
  assert.deepEqual(Object.keys(await f.lookup()),["3.12-latest"]);
  newest.expired=false;
  for (const state of ["cancelled","failure","skipped"]) {
    f.jobs.at(-1).conclusion=state;
    assert.deepEqual(Object.keys(await f.lookup()),["3.12-latest"]);
    f.run.conclusion=state;
    assert.deepEqual(await f.lookup(),{});
    f.run.conclusion="success";
  }
  f.github.rest.actions.getWorkflowRun=async()=>({data:{...f.run,run_attempt:3}});
  assert.deepEqual(await f.lookup(),{});
  f.github.rest.actions.listWorkflowRuns=async()=>{throw Object.assign(Error(),{status:503})};
  assert.deepEqual(await f.lookup(),{});
  assert.equal(f.events.at(-1).reason,"Actions history unavailable");
});

test("foreign, tampered and ambiguous Python proofs cannot authorize reuse",async()=>{
  for (const change of [{source:"b".repeat(40)},{python:"3.11"},{sdk:"minimum"},{run:"11"},{attempt:"2"},
      {suites:{installed:{passed:false}}}]) {
    const f=fixture();
    f.upload("3.12",1,change);
    await assert.rejects(f.lookup(),/Python suite/);
  }
  const f=fixture();
  const artifact=f.upload("3.12",1);
  artifact.digest="sha256:"+"0".repeat(64);
  await assert.rejects(f.lookup(),/digest mismatch/);
  f.upload("3.12",1);
  await assert.rejects(f.lookup(),/ambiguous/);
  f.run.head_repository={full_name:"untrusted/fork"};
  await assert.rejects(f.lookup(),/untrusted main/);
  const foreign=fixture();
  foreign.upload("3.12",1,{},"foreign.py");
  await assert.rejects(foreign.lookup());
});

test("successful historical Python publication jobs cannot authorize a new release", async()=>{
  const f=fixture();
  const job=name=>f.job("Verify changed Python prerelease / "+name,1);
  job("Resolve Python release source");
  for (const [version,sdk] of evidence.environments) job("Verify stamped Python "+version+" ("+sdk+")");
  job("Verify Python release artifacts");
  const python={source_sha:source,decision_attempt:1,producer_attempt:1,artifact_id:1,artifact_hash:"sha256:"+"b".repeat(64)};
  const verify=()=>evidence.verifyRelease({github:f.github,context,jobs:f.jobs,python});
  await assert.rejects(verify(),/Build stamped Python distributions/);
  job("Build stamped Python distributions");
  await assert.rejects(verify(),/Python package or producer attempt is stale/);
  Object.assign(python,{package_attempt:1,package_id:2,pair:"c".repeat(64)});
  await assert.rejects(verify(),/missing or ambiguous Python distribution artifact python-install-/);
});

test("every Python caller binds the same package without executing a downloaded release script",async()=>{
  const workflow=await readWorkflow("publish-python.yml");
  const {jobs,on}=workflow;
  const callers=[];
  const runs=job=>job.steps.map(step=>step.run || "").join("\n");
  const permissions=job=>job.permissions || workflow.permissions;
  const readers=caller=>Object.keys(caller.jobs).filter(id=>
    (caller.jobs[id].permissions ?? caller.permissions)?.actions==="read").sort();
  assert.deepEqual(readers(workflow),["evidence"]);
  const privileged=(job,publish)=>{
    const expected={contents:"read","id-token":"write"};
    if (!publish) expected.attestations="write";
    assert.deepEqual(permissions(job),expected);
    const checkout=job.steps.find(s=>s.uses?.startsWith("actions/checkout@"));
    assert.equal(checkout.with.ref,"${{ github.workflow_sha }}");
    assert.equal(checkout.with["persist-credentials"],false);
    assert.doesNotMatch(runs(job),/policy\.py|check\.sh|matrix\.sh| -m pip | checkout | stamp /);
    assert.match(runs(job),/python -I packages\/python\/scripts\/release\.py pair[\s\S]*--expect/);
    const download=job.steps.find(s=>s.with?.["artifact-ids"]);
    assert.match(download.with["artifact-ids"],/needs\.[\w-]+\.outputs\.artifact_id/);
    if (!publish) return;
    assert.match(runs(job),/verify-tag[\s\S]+verify --receipt[\s\S]+--complete/);
    assert.equal(job.environment,"pypi");
    assert.equal(job.steps.find(s=>s.uses?.startsWith("pypa/")).with["skip-existing"],true);
  };
  for(const name of readdirSync(".github/workflows").filter(name=>/\.ya?ml$/.test(name))) {
    const caller=await readWorkflow(name);
    for(const job of Object.values(caller.jobs)) {
      if(job.uses!=="./.github/workflows/publish-python.yml") continue;
      callers.push(name);
      assert.deepEqual(readers(caller),name==="release.yml"?["verify-python"]:
        ["classify-release","prepare-prerelease","publish-candidates","verify-demo","verify-production","verify-python"]);
      assert.deepEqual(job.permissions,{actions:"read",contents:"read","id-token":"write",attestations:"write"});
      for(const [key,input] of Object.entries(on.workflow_call.inputs)) {
        if(input.required) assert.ok(Object.hasOwn(job.with,key));
      }
      for(const key of Object.keys(job.with)) assert.ok(on.workflow_call.inputs[key]);
      for(const match of JSON.stringify(caller).matchAll(/needs\.verify-python\.outputs\.(\w+)/g))
        assert.ok(on.workflow_call.outputs[match[1]],match[1]);
      privileged(caller.jobs["publish-python"],true);
    }
  }
  assert.deepEqual(callers.sort(),["release-rc.yml","release.yml"]);
  for(const {value} of Object.values(on.workflow_call.outputs)) {
    const [,job,output]=value.match(/jobs\.(\w+)\.outputs\.(\w+)/);
    assert.ok(jobs[job].outputs[output]);
  }
  assert.deepEqual(permissions(jobs.evidence),{actions:"read",contents:"read"});
  for(const job of [jobs.source,jobs.package,jobs.matrix]) assert.deepEqual(permissions(job),{contents:"read"});
  assert.match(runs(jobs.package),/driver\/check\.sh/);
  assert.match(runs(jobs.matrix),/driver\/matrix\.sh/);
  assert.ok(jobs.matrix.needs.includes("package") && jobs.matrix.needs.includes("evidence"));
  assert.match(jobs.build.if,/!cancelled\(\)[\s\S]*needs\.matrix\.result == 'success'/);
  assert.match(runs(jobs.build),/--installs/);
  assert.equal(jobs.matrix.steps.find(s=>s.with?.["artifact-ids"]?.includes("needs.package.")).with["artifact-ids"],
    jobs.build.steps.find(s=>s.with?.["artifact-ids"]).with["artifact-ids"]);
  const ci=await readWorkflow("ci-shared.yml");
  assert.deepEqual(ci.jobs.python.strategy.matrix,jobs.matrix.strategy.matrix);
  const upload=ci.jobs.python.steps.find(s=>s.uses?.includes("upload-artifact"));
  assert.match(upload.if,/success\(\) && !cancelled\(\) && github\.event_name == 'push'/);
  assert.match(upload.with.path,/\/proof\.json$/);
  privileged(jobs.build,false);
  privileged(jobs.publish,true);
});
