import argparse
import hashlib
import json
import os
import re
import subprocess
import time
import tomllib
import urllib.error
import urllib.request
from pathlib import Path

SOURCE_URL = "https://github.com/markhuangai/dense-mem/tree/"
PYPI_URL = "https://pypi.org/pypi/densemem"
NUMBER = r"(0|[1-9][0-9]*)"
PUBLICATION_WAIT_SECONDS = 300
PUBLICATION_POLL_SECONDS = 5


def package_version(tag: str) -> str:
    if not re.fullmatch(rf"v{NUMBER}\.{NUMBER}\.{NUMBER}(?:-rc\.{NUMBER})?", tag):
        raise ValueError("release tag must be a canonical shared vX.Y.Z or vX.Y.Z-rc.N tag")
    return tag[1:].replace("-rc.", "rc")


def version_key(version: str) -> tuple[int, ...]:
    match = re.fullmatch(rf"{NUMBER}\.{NUMBER}\.{NUMBER}(?:rc{NUMBER})?", version)
    if not match:
        raise ValueError("unsupported published Python version")
    major, minor, patch, rc = match.groups()
    return int(major), int(minor), int(patch), int(rc is None), int(rc or 0)


def git(*args: str) -> str:
    return subprocess.check_output(["git", *args], text=True).strip()


def require_merged(source: str) -> None:
    if (
        not re.fullmatch(r"[0-9a-f]{40}", source)
        or subprocess.run(
            ["git", "merge-base", "--is-ancestor", source, "origin/main"],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        ).returncode
    ):
        raise ValueError("Python release source must belong to merged main")


def fetch_json(url: str, timeout: float = 30) -> dict | None:
    try:
        # PyPI JSON caches can retain partial uploads while a publication retry completes.
        with urllib.request.urlopen(
            f"{url}?release_check={time.time_ns()}", timeout=timeout
        ) as response:
            return json.load(response)
    except urllib.error.HTTPError as error:
        if error.code != 404:
            raise
        return None


def artifact_names(version: str) -> set[str]:
    version_key(version)
    return {f"densemem-{version}-py3-none-any.whl", f"densemem-{version}.tar.gz"}


def published_source(data: dict) -> str:
    url = data["info"]["project_urls"].get("Source", "")
    if not re.fullmatch(re.escape(SOURCE_URL) + r"[0-9a-f]{40}", url):
        raise ValueError("published package has no verified Dense-Mem source URL")
    return url[len(SOURCE_URL) :]


def prepare_release(
    tag: str, workflow_ref: str, expected_source: str = "", candidate: bool = False
) -> dict:
    if workflow_ref != "refs/heads/main":
        raise ValueError("publishing workflow must run from trusted main")
    version = package_version(tag)
    if candidate:
        if (
            os.environ.get("GITHUB_EVENT_NAME") != "workflow_run"
            or os.environ.get("GITHUB_WORKFLOW") != "Release prerelease"
            or "-rc." not in tag
            or not re.fullmatch(r"[0-9a-f]{40}", expected_source)
        ):
            raise ValueError("proposed Python versions require the trusted automatic prerelease")
        source = expected_source
    else:
        source = git("rev-parse", f"refs/tags/{tag}^{{commit}}")
    require_merged(source)
    if expected_source and source != expected_source:
        raise ValueError("release tag does not match the expected source")
    tree = git("rev-parse", f"{source}:packages/python")
    receipt = {
        "tag": tag,
        "version": version,
        "source_sha": source,
        "package_tree": tree,
        "should_publish": True,
        "reason": "first publication",
    }
    index = fetch_json(PYPI_URL + "/json")
    releases = index["releases"] if index is not None else {}
    if releases.get(version):
        existing = fetch_json(f"{PYPI_URL}/{version}/json")
        if existing is None or published_source(existing) != source:
            raise ValueError("existing Python version identifies a different source")
        receipt["reason"] = "verify or resume existing version"
        return receipt
    completed = []
    for previous, files in releases.items():
        if {item["filename"] for item in files if not item.get("yanked", False)} == (
            artifact_names(previous)
        ) and version_key(previous) < version_key(version):
            completed.append(previous)
    if "rc" not in version and any(item.startswith(version + "rc") for item in completed):
        receipt["reason"] = "promote Python prerelease to stable"
        return receipt
    candidates = [item for item in completed if "rc" in version or "rc" not in item]
    if candidates:
        baseline = max(candidates, key=version_key)
        previous = fetch_json(f"{PYPI_URL}/{baseline}/json")
        if previous is None:
            raise ValueError("published Python baseline disappeared")
        baseline_source = published_source(previous)
        require_merged(baseline_source)
        receipt["baseline_version"] = baseline
        receipt["should_publish"] = tree != git("rev-parse", f"{baseline_source}:packages/python")
        receipt["reason"] = "package changed" if receipt["should_publish"] else "package unchanged"
    return receipt


def stamp_version(path: Path, version: str, source: str) -> None:
    version_key(version)
    if not re.fullmatch(r"[0-9a-f]{40}", source):
        raise ValueError("invalid package source")
    text = path.read_text()
    metadata = tomllib.loads(text)
    text, count = re.subn(r'(?m)^version = "[^"]+"$', f'version = "{version}"', text)
    if count != 1:
        raise ValueError("package must have exactly one static version field")
    line = f'Source = "{SOURCE_URL}{source}"\n'
    if "Source" in metadata["project"]["urls"]:
        text = re.sub(r'(?m)^Source = "[^"]+"\n', line, text)
    else:
        text = text.replace("[project.urls]\n", "[project.urls]\n" + line)
    parsed = tomllib.loads(text)["project"]
    if parsed["version"] != version or parsed["urls"].get("Source") != SOURCE_URL + source:
        raise ValueError("failed to stamp package release metadata")
    path.write_text(text)


def distribution_hashes(receipt: dict, dist: Path, complete: bool = False) -> dict[str, str]:
    names = artifact_names(receipt["version"])
    local_names = {path.name for path in dist.iterdir()}
    if complete:
        local_names -= {name + ".publish.attestation" for name in names}
    if local_names != names:
        raise ValueError("release must contain exactly the selected wheel and sdist")
    if any((dist / name).is_symlink() or not (dist / name).is_file() for name in names):
        raise ValueError("expected regular distribution files")
    return {name: hashlib.sha256((dist / name).read_bytes()).hexdigest() for name in names}


def pair_digest(receipt: dict, dist: Path, tag: str, source: str) -> str:
    if (
        receipt["tag"] != tag
        or receipt["version"] != package_version(tag)
        or receipt["source_sha"] != source
        or not re.fullmatch("[0-9a-f]{40}", source)
        or receipt["should_publish"] is not True
    ):
        raise ValueError("distribution source or release tag changed")
    pair = [tag, source, distribution_hashes(receipt, dist)]
    return hashlib.sha256(json.dumps(pair, sort_keys=True).encode()).hexdigest()


def require_installs(installs: Path, expected: str) -> None:
    environments = {f"3.{minor}-latest" for minor in range(11, 15)} | {"3.12-minimum"}
    for name in environments:
        proofs = list(installs.glob(name + "-*.txt"))
        if not proofs or any(proof.read_text().strip() != expected for proof in proofs):
            raise ValueError(f"missing or mismatched stamped install for {name}")


def verify_artifacts(receipt: dict, dist: Path, complete: bool = False) -> None:
    hashes = distribution_hashes(receipt, dist, complete)
    names = set(hashes)
    deadline = time.monotonic() + PUBLICATION_WAIT_SECONDS
    missing: set[str] = set()
    timeout_error = None
    while True:
        timeout = min(30, max(0.001, deadline - time.monotonic())) if complete else 30
        try:
            data = fetch_json(f"{PYPI_URL}/{receipt['version']}/json", timeout=timeout)
        except TimeoutError as error:
            if not complete or not missing or time.monotonic() < deadline:
                raise
            timeout_error = error
            break
        files = data["urls"] if data is not None else []
        if data is not None and published_source(data) != receipt["source_sha"]:
            raise ValueError("existing Python version identifies a different source")
        for item in files:
            name = item["filename"]
            if name not in names or hashes[name] != item["digests"]["sha256"]:
                raise ValueError("published artifact differs from verified release artifact")
        missing = names - {item["filename"] for item in files}
        if not complete or not missing:
            return
        remaining = deadline - time.monotonic()
        if remaining > 0:
            time.sleep(min(PUBLICATION_POLL_SECONDS, remaining))
            if time.monotonic() < deadline:
                continue
        break
    raise ValueError(
        f"Python publication is incomplete after {PUBLICATION_WAIT_SECONDS}s: "
        f"version {receipt['version']} is missing {', '.join(sorted(missing))}"
    ) from timeout_error


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument(
        "command", choices=["prepare", "checkout", "stamp", "pair", "verify", "verify-tag"]
    )
    parser.add_argument("--expect")
    parser.add_argument("--installs", type=Path)
    parser.add_argument("--tag")
    parser.add_argument("--workflow-ref")
    parser.add_argument("--source-sha", default="")
    parser.add_argument("--candidate", action="store_true")
    parser.add_argument("--receipt", type=Path, required=True)
    parser.add_argument("--output", type=Path)
    parser.add_argument("--dist", type=Path)
    parser.add_argument("--complete", action="store_true")
    args = parser.parse_args()
    if args.command == "prepare":
        if not args.tag or not args.workflow_ref:
            parser.error("prepare requires --tag and --workflow-ref")
        receipt = prepare_release(args.tag, args.workflow_ref, args.source_sha, args.candidate)
        args.receipt.write_text(json.dumps(receipt, indent=2) + "\n")
        if args.output:
            with args.output.open("a") as output:
                for key in ("source_sha", "should_publish"):
                    output.write(f"{key}={str(receipt[key]).lower()}\n")
        print(receipt["reason"])
    else:
        receipt = json.loads(args.receipt.read_text())
        if args.command == "pair":
            if not args.tag or not args.dist:
                parser.error("pair requires --tag and --dist")
            pair = pair_digest(receipt, args.dist, args.tag, args.source_sha)
            if args.expect is not None and pair != args.expect:
                raise ValueError("distribution bytes differ from the verified pair")
            if args.installs:
                require_installs(args.installs, pair)
            if args.output:
                with args.output.open("a") as output:
                    output.write(f"pair={pair}\n")
            print(f"Verified distribution pair {pair}")
        elif args.command == "checkout":
            require_merged(receipt["source_sha"])
            git("switch", "--quiet", "--detach", receipt["source_sha"])
            print(f"Selected merged Python source {receipt['source_sha']}")
        elif args.command == "verify-tag":
            require_merged(receipt["source_sha"])
            if git("rev-parse", f"refs/tags/{receipt['tag']}^{{commit}}") != receipt["source_sha"]:
                raise ValueError("published tag does not match verified Python source")
        elif args.command == "stamp":
            if git("rev-parse", "HEAD") != receipt["source_sha"]:
                raise ValueError("artifact checkout must match the selected source")
            stamp_version(
                Path("packages/python/pyproject.toml"), receipt["version"], receipt["source_sha"]
            )
        else:
            if args.dist is None:
                parser.error("verify requires --dist")
            verify_artifacts(receipt, args.dist, args.complete)


if __name__ == "__main__":
    main()
