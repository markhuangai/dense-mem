"use strict";

// The historical gate includes tools. The shipped gate is defined by the two
// real link targets and the compiler's coverage metadata, including zero hits.
const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");
const { execFileSync, spawnSync } = require("node:child_process");
const { isDeepStrictEqual } = require("node:util");
const { profileBlocks, compareProfiles } = require("./postgres-proof.cjs");

const commands = ["server", "demo-server"];
const options = { encoding:"utf8", maxBuffer:16<<20 };
const linux = arch => ({...process.env, GOOS:"linux", GOARCH:arch, CGO_ENABLED:"0"});
const go = (...args) => execFileSync("go",args,options).trim();
const legacy = () => execFileSync("bash",[path.join(__dirname,"go-packages.sh"),"--root",process.cwd(),"--coverage"],options)
  .trim().split("\n").filter(pkg=>!pkg.endsWith("/cmd/server"));

function inventory(arch, env = linux(arch)) {
  const lines = execFileSync("go",["list","-deps","-f",
    "{{if and .Module .Module.Main}}{{.ImportPath}} {{join .GoFiles \" \"}}{{end}}",
    ...commands.map(name=>"./cmd/"+name)],{...options,env}).trim().split("\n");
  const result = new Map();
  for (const row of lines) {
    const [pkg,...files] = row.split(" ");
    if (!pkg || result.has(pkg) || !files.length || files.some(f=>!f.endsWith(".go"))) throw Error("invalid shipped inventory");
    result.set(pkg,files.sort());
  }
  return result;
}

function shipped() {
  const files = inventory("amd64");
  if (!isDeepStrictEqual(files,inventory("arm64"))) throw Error("shipped amd64 and arm64 Go files differ");
  if (!isDeepStrictEqual(files,inventory("amd64",process.env))) throw Error("Go test and shipping source inventories differ");
  return files;
}

function targets() {
  return [...new Set([...legacy(),...shipped().keys()])].sort();
}

function startup(out) {
  const work=fs.mkdtempSync(path.join(os.tmpdir(),"go-startup-"));
  try {
    for (const name of commands) {
      const data=path.join(work,name+"-data"), bin=path.join(work,name);
      fs.mkdirSync(data);
      execFileSync("go",["build","-cover","-covermode=atomic","-trimpath","-o",bin,"./cmd/"+name],
        {...options,env:linux("amd64"),timeout:600000});
      // Fail at config admission, before opening a listener or dialing a service.
      const file=path.join(work,"config.yaml");
      fs.writeFileSync(file,"version: 2\ninvalid_fixture_key: true\n");
      const run=spawnSync(bin,[],{cwd:work,timeout:15000,env:{GOCOVERDIR:data,DENSE_MEM_CONFIG_FILE:file}});
      if (run.status!==1 || run.error || !fs.readdirSync(data).some(f=>f.startsWith("covcounters.")))
        throw Error("missing bounded startup/exit evidence for "+name);
      const raw=path.join(out,"go-"+name+".raw");
      go("tool","covdata","textfmt","-i="+data,"-o="+raw);
      // Decode the compiler's full inventory a second time without counters.
      // Missing zero-hit spans cannot be detected from test hits alone.
      const metadata=path.join(work,name+"-metadata");
      fs.mkdirSync(metadata);
      const files=fs.readdirSync(data).filter(f=>f.startsWith("covmeta."));
      if (files.length!==1) throw Error("ambiguous compiler metadata for "+name);
      fs.copyFileSync(path.join(data,files[0]),path.join(metadata,files[0]));
      go("tool","covdata","textfmt","-i="+metadata,"-o="+path.join(out,"go-"+name+"-zero.raw"));
      const blocks=profileBlocks(fs.readFileSync(raw));
      if (![...blocks].some(([k,h])=>k.includes("/cmd/"+name+"/main.go:") && h))
        throw Error("no startup hits for "+name);
    }
  } finally { fs.rmSync(work,{recursive:true,force:true}); }
}

function save(file,blocks) {
  if (!blocks.size) throw Error("empty Go projection");
  fs.writeFileSync(file,"mode: atomic\n"+[...blocks].map(([k,h])=>k+" "+h+"\n").sort().join(""));
}

function project(input,dir) {
  const packages=shipped(), module=go("list","-m","-f","{{.Path}}");
  const files=new Set([...packages].flatMap(([pkg,names])=>names.map(f=>pkg+"/"+f)));
  const compiler=new Map();
  for (const name of commands) {
    const raw=fs.readFileSync(path.join(dir,"go-"+name+".raw"));
    const zero=fs.readFileSync(path.join(dir,"go-"+name+"-zero.raw"));
    if ([...profileBlocks(zero).values()].some(Boolean)) throw Error("unexpected compiler inventory hits");
    compareProfiles(zero,raw);
    profileBlocks(raw,compiler);
  }
  const seen=new Set(),positions=new Set();
  for (const block of compiler.keys()) {
    const file=block.split(":")[0], pos=block.split(" ")[0];
    if (!files.has(file) || positions.has(pos)) throw Error("incompatible compiler span "+block);
    positions.add(pos);
    seen.add(file);
  }
  for (const file of files) {
    if (seen.has(file)) continue;
    // Interfaces, declarations and constants may have no instrumentable block.
    const source=file.slice(module.length+1);
    if (!file.startsWith(module+"/") || !/NumStmt:\s*\[0\]uint16/.test(go("tool","cover","-mode=atomic",source)))
      throw Error("missing shipped Go coverage file "+file);
  }
  const historical=new Set(legacy());
  const original=new Map();
  for (const [block,hits] of profileBlocks(fs.readFileSync(input))) {
    const file=block.split(":")[0],pkg=path.posix.dirname(file);
    if (historical.has(pkg) || pkg===module+"/cmd/e2e" || pkg.startsWith(module+"/cmd/e2e/")) original.set(block,hits);
    if (!files.has(file)) continue;
    if (!compiler.has(block)) throw Error("incompatible test span "+block);
    compiler.set(block,Math.max(hits,compiler.get(block)));
  }
  save(path.join(path.dirname(input),"go-shipped.out"),compiler);
  save(input,original);
}

module.exports={targets,shipped,startup,project};
if (require.main===module) {
  const [action,...args]=process.argv.slice(2);
  if (action==="targets") console.log(targets().join("\n"));
  else if (action==="startup") startup(...args);
  else if (action==="project") project(...args);
  else throw Error("unknown coverage action");
}
