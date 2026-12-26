import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import proof from "../../scripts/postgres-proof.cjs";

const tool=fileURLToPath(new URL("../../scripts/go-coverage.cjs",import.meta.url));
test("shipped compiler spans cover testless commands, an unimported dependency and ordinary adapters", t=>{
  const cwd=mkdtempSync(join(tmpdir(),"go-projection-"));
  t.after(()=>rmSync(cwd,{recursive:true,force:true}));
  const put=(file,content)=>{
    mkdirSync(dirname(join(cwd,file)),{recursive:true});
    writeFileSync(join(cwd,file),content);
  };
  const run=(cmd,...args)=>execFileSync(cmd,args,{cwd,encoding:"utf8",stdio:"pipe"}).trim();
  const invoke=(...args)=>run("node",tool,...args);
  put("go.mod","module example.test/fixture\n\ngo 1.26\n");
  // Six statements here, one in the adapter and one per command. Missing is the tenth.
  put("internal/example/value.go","package example\nfunc Value() int { i:=0; i++; i++; i--; i--; return i+1 }\n");
  put("internal/untested/unused.go","package untested\nfunc Missing() int { return Default }\n");
  put("internal/untested/declarations.go","package untested\nconst Default = 2\n");
  put("internal/storage/redis/adapter.go",'package redis\nimport "example.test/fixture/internal/example"\nfunc Check() int { return example.Value() }\n');
  put("internal/storage/redis/adapter_test.go",'package redis\nimport "testing"\nfunc TestCheck(t *testing.T) { if Check()!=1 { t.Fatal() } }\n');
  put("cmd/server/main.go",'package main\nimport ("os"; _ "example.test/fixture/internal/untested")\nfunc main() { os.Exit(1) }\n');
  put("cmd/demo-server/main.go",'package main\nimport ("os"; _ "example.test/fixture/internal/storage/redis")\nfunc main() { os.Exit(1) }\n');
  put("tests/integration/doc_test.go","package integration\n");
  const packages=invoke("targets").split("\n");
  assert.equal(packages.length,5);
  assert.ok(!packages.some(p=>p.endsWith("/tests/integration")));
  invoke("startup",cwd);
  const legacy=run("bash",join(dirname(tool),"go-packages.sh"),"--root",cwd,"--coverage")
    .split("\n").filter(p=>!p.endsWith("/cmd/server"));
  run("go","test","-coverpkg="+legacy.join(","),"-coverprofile=before.raw","-covermode=atomic","./internal/storage/redis");
  run("go","test","-coverpkg="+packages.join(","),"-coverprofile=unit.raw","-covermode=atomic","./internal/storage/redis");
  const input=join(cwd,"unit.raw");
  const raw=readFileSync(input,"utf8");
  invoke("project",input,cwd);
  proof.compareProfiles(readFileSync(join(cwd,"before.raw")),readFileSync(input));
  assert.doesNotMatch(readFileSync(input,"utf8"),/storage\/redis|cmd\/server/);
  const output=readFileSync(join(cwd,"go-shipped.out"),"utf8");
  assert.match(output,/untested\/unused.go:.* 0$/m);
  assert.match(output,/storage\/redis\/adapter.go:.* [1-9]/);
  assert.match(output,/cmd\/server\/main.go:.* [1-9]/);
  assert.match(output,/cmd\/demo-server\/main.go:.* [1-9]/);
  const driver=readFileSync(join(dirname(tool),"coverage-report.sh"),"utf8");
  const helpers=driver.slice(driver.indexOf("profile_totals() {"),driver.indexOf("merge_profiles() {"));
  assert.throws(()=>run("bash","-c",helpers+"\nenforce_profile_threshold go-shipped.out shipped"),
    /shipped coverage 9\/10 does not exceed 90%/);
  put("unit.raw",raw.replace("adapter.go:","adapter.go:9"));
  assert.throws(()=>invoke("project",input,cwd),/incompatible test span/);
  put("unit.raw",raw);
  const meta="go-server.raw";
  const compiled=readFileSync(join(cwd,meta),"utf8");
  put(meta,compiled.replace(/^.*unused.go:.*\n/m,""));
  assert.throws(()=>invoke("project",input,cwd),/coverage denominator changed/);
  const omitted=compiled.split("\n").filter(s=>!s.includes("unused.go")).join("\n");
  put(meta,omitted);
  put("go-server-zero.raw",omitted.replace(/ \d+$/gm," 0"));
  assert.throws(()=>invoke("project",input,cwd),/missing shipped Go coverage file/);
  put("internal/untested/extra_arm64.go","package untested\nfunc Arm() {}\n");
  assert.throws(()=>invoke("targets"),/amd64 and arm64/);
});
