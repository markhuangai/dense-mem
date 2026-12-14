"""One hosted comparison. Export only numeric observations and classified Playwright events."""

import json
import os
import shutil
import subprocess
import tempfile
import zipfile
from pathlib import Path

ROOT = Path.cwd()
SCREENED = Path(os.environ["RUNNER_TEMP"]) / "comparison-screened"
CASE = "IP ban list and clear reset flow"
BASE = "01394bb5929c8c52a365dc06f67b76bc3b66840f"
OLD = "8a4a55d0726ca9ec45e51858b67556d46269cb57"
SAME_TREE = [
    OLD,
    "0eb1225d15e8eabfd6c958cc9d4b25fc4eedb43e",
    "9dacdb701cf8dae8a222fb960c167d385a114a4b",
    "0c759ec3d38298feaf436452063cc43c809c4af9",
]
OBSERVE = """
  await page.addInitScript(() => {
    let last = "";
    const sample = (event = 0) => {
      const panel = document.querySelector('[aria-label="IP ban requests"]');
      if (!panel) return;
      const close = document.querySelector('[aria-label="Close details panel"]');
      const state = [innerWidth, innerHeight, panel.getBoundingClientRect().width,
        Number(!!document.querySelector(".contextual-sheet")),
        Number(!!document.querySelector(".security-table .log-raw-row")?.getClientRects().length),
        Number(!!close?.getClientRects().length), event];
      if (last !== state.join(",")) {
        last = state.join(",");
        console.debug("layout-probe " + JSON.stringify([performance.now(), ...state]));
      }
    };
    new MutationObserver(() => sample()).observe(document, {subtree:true, childList:true, attributes:true});
    window.addEventListener("resize", () => sample());
    document.addEventListener("pointerdown", () => sample(1), true);
    document.addEventListener("click", () => sample(2), true);
  });
"""


def revision(repo, ref):
    return subprocess.check_output(["git", "rev-parse", ref], cwd=repo, text=True).strip()


def screen(trace):
    events = []
    calls = {}
    with zipfile.ZipFile(trace) as archive:
        for name in archive.namelist():
            if not name.endswith(".trace") or name == "test.trace":
                continue
            for line in archive.open(name):
                event = json.loads(line)
                kind = event["type"]
                if kind == "console" and event.get("text", "").startswith("layout-probe "):
                    values = json.loads(event["text"].removeprefix("layout-probe "))
                    if not isinstance(values, list) or len(values) != 8 or not all(
                        type(v) in (int, float) and 0 <= v <= 1_000_000 for v in values
                    ):
                        raise ValueError("unsafe layout sample")
                    events.append(["layout", float(event["time"]), *values])
                if kind == "before" and event.get("method") in ("click", "screenshot"):
                    action = event["method"]
                    if action == "click" and "Close details panel" in str(event.get("params")):
                        action = "close"
                    calls[event["callId"]] = action
                    events.append([action, float(event["startTime"]), "start"])
                action = calls.get(event.get("callId"))
                if action and kind == "log":
                    for label in ("visible", "stable", "enabled", "detached", "not attached", "retrying", "intercepts"):
                        if label in event["message"]:
                            events.append([action, float(event["time"]), label])
                if action and kind == "after":
                    events.append([action, float(event["endTime"]), "error" if event.get("error") else "end"])
    return events


def historical_checkout(repo, sha):
    subprocess.run(["git", "init", "--quiet", str(repo)], check=True)
    subprocess.run(
        ["git", "fetch", "--depth=1", "--no-tags", "https://github.com/markhuangai/dense-mem.git", sha],
        cwd=repo, check=True,
    )
    subprocess.run(["git", "sparse-checkout", "set", "web"], cwd=repo, check=True)
    subprocess.run(["git", "checkout", "--quiet", "--detach", sha], cwd=repo, check=True)


def compare(repo, name, sha, tree, revisions, project):
    if revision(repo, "HEAD") != sha or revision(repo, "HEAD:web") != tree:
        raise ValueError("unexpected browser revision")
    if revision(repo, "HEAD:web/package-lock.json") != revision(ROOT, "HEAD:web/package-lock.json"):
        raise ValueError("browser dependencies differ")
    with tempfile.TemporaryDirectory() as work:
        web = Path(work) / "web"
        shutil.copytree(repo / "web", web, ignore=shutil.ignore_patterns("node_modules", "test-results", "coverage"))
        (web / "node_modules").symlink_to(ROOT / "web/node_modules")
        spec = web / "tests/control-portal.spec.ts"
        start = 'test("' + CASE + '", async ({ page }, testInfo) => {'
        source = spec.read_text()
        if source.count(start) != 1:
            raise ValueError("browser case changed")
        spec.write_text(source.replace(start, start + OBSERVE))
        output = Path(work) / "results"
        run = subprocess.run(
            ["node_modules/.bin/playwright", "test", "tests/control-portal.spec.ts", "-g", CASE,
             "--project", project, "--retries=0", "--trace", "on", "--output", str(output)],
            cwd=web, capture_output=True, text=True, check=False,
        )
        traces = list(output.rglob("trace.zip"))
        events = screen(traces[0]) if len(traces) == 1 else []
        complete = any(e[0] == "layout" for e in events) and any(
            e[0] == "screenshot" and e[2] == "end" for e in events
        )
        reproduced = (
            name != "head" and project == "chromium" and run.returncode == 1
            and "Close details panel" in run.stdout + run.stderr
            and any(e[0] == "close" and e[2] in ("detached", "not attached") for e in events)
        )
        passed = run.returncode == 0 and "1 passed" in run.stdout
        result = {"sha": sha, "tree": tree, "revisions": revisions, "project": project,
                  "passed": passed, "reproduced": reproduced, "complete": complete,
                  "layout": ["trace_ms", "page_ms", "width", "height", "panel_px", "sheet", "row", "close", "pointer_1_click_2"],
                  "events": events}
        encoded = json.dumps(result, allow_nan=False)
        if len(encoded) > 500_000:
            raise ValueError("oversize evidence")
        (SCREENED / f"{name}-{project}.json").write_text(encoded)
        print(name, project, "passed", passed, "reproduced", reproduced, "complete", complete, flush=True)
        return complete and (passed or reproduced)


SCREENED.mkdir()
head = os.environ["GITHUB_SHA"]
results = []
for name, sha, tree, revisions in [
    ("base", BASE, "cf724f08656bae5febc7aa7e70aa9c4a5442d118", [BASE]),
    ("old", OLD, "abf1ec08713dd9203d49323dfd50680f5bca2aaa", SAME_TREE),
    ("head", head, revision(ROOT, "HEAD:web"), [head]),
]:
    with tempfile.TemporaryDirectory() as work:
        repo = ROOT
        if name != "head":
            repo = Path(work) / name
            historical_checkout(repo, sha)
        for browser in ("chromium", "mobile"):
            results.append(compare(repo, name, sha, tree, revisions, browser))
if not all(results):
    raise SystemExit("Unexpected browser failure or incomplete comparison")
