"""Record installed-wheel behavior and combine statements across isolated environments."""

import base64
import csv
import hashlib
import importlib.metadata as md
import io
import json
import os
import platform
import re
import subprocess
import sys
import tarfile
import tomllib
import zipfile
from pathlib import Path

SUITES = ("installed", "adk", "langchain", "langchain-full")
SOURCE = "https://github.com/markhuangai/dense-mem/tree/"


def digest(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def fingerprint(data: object) -> str:
    return digest(json.dumps(data, sort_keys=True, separators=(",", ":")).encode())


def metadata(raw: bytes, version: str, source: str) -> bytes:
    header, sep, body = raw.partition(b"\n\n")
    lines = header.decode().splitlines()
    versions = [line for line in lines if line.startswith("Version: ")]
    urls = [line for line in lines if line.startswith("Project-URL: Source, ")]
    expected = ["Project-URL: Source, " + SOURCE + source] if source else []
    if versions != ["Version: " + version] or urls != expected:
        raise ValueError("distribution metadata conflicts with the selected release")
    return "\n".join(line for line in lines if line not in versions + urls).encode() + sep + body


def wheel_payload(path: Path, version: str, source: str) -> dict[str, str]:
    prefix = f"densemem-{version}.dist-info/"
    with zipfile.ZipFile(path) as archive:
        names = archive.namelist()
        record = prefix + "RECORD"
        records = list(csv.reader(io.StringIO(archive.read(record).decode())))
        if sorted(row[0] for row in records) != sorted(names) or len(names) != len(set(names)):
            raise ValueError("ambiguous wheel inventory")
        result = {}
        for name, checksum, size in records:
            raw = archive.read(name)
            if name == record:
                if checksum or size:
                    raise ValueError("invalid RECORD entry")
                continue
            actual = base64.urlsafe_b64encode(hashlib.sha256(raw).digest()).rstrip(b"=").decode()
            if checksum != "sha256=" + actual or size != str(len(raw)):
                raise ValueError("wheel payload differs from RECORD")
            if name == prefix + "METADATA":
                raw = metadata(raw, version, source)
            result[name.replace(prefix, "dist-info/", 1)] = digest(raw)
        if "dist-info/METADATA" not in result:
            raise ValueError("missing wheel metadata")
        return result


def source_payload(path: Path, version: str, source: str) -> dict[str, str]:
    result = {}
    prefix = f"densemem-{version}/"
    with tarfile.open(path) as archive:
        for member in archive:
            name = member.name.removeprefix(prefix)
            if not member.isfile() or name == member.name or name in result:
                raise ValueError("invalid sdist member")
            raw = archive.extractfile(member).read()
            if name == "PKG-INFO":
                raw = metadata(raw, version, source)
            if name == "pyproject.toml":
                data = tomllib.loads(raw.decode())
                project = data["project"]
                if project.pop("version") != version or project["urls"].pop("Source", "") != (
                    SOURCE + source if source else ""
                ):
                    raise ValueError("sdist stamp differs from the selected source")
                result[name] = fingerprint(data)
            else:
                result[name] = digest(raw)
    if not {"PKG-INFO", "pyproject.toml"} <= result.keys():
        raise ValueError("incomplete sdist")
    return result


def package_inputs(output: Path, package: Path) -> dict:
    project = tomllib.loads((package / "pyproject.toml").read_text())["project"]
    source = os.environ.get("DENSEMEM_STAMP_SOURCE", "")
    version = project["version"]
    if md.version("densemem") != version:
        raise ValueError("installed version mismatch")
    wheel, = (output / "dist").glob("*.whl")
    sdist, = (output / "dist").glob("*.tar.gz")
    payload = wheel_payload(wheel, version, source)
    archive = source_payload(sdist, version, source)
    root = Path(md.distribution("densemem").locate_file("densemem")).resolve()
    installed = {
        "densemem/" + file.relative_to(root).as_posix(): digest(file.read_bytes())
        for file in root.rglob("*.py")
    }
    if not installed or installed != {
        name: sha for name, sha in payload.items() if name.endswith(".py")
    }:
        raise ValueError("installed modules differ from the selected wheel")
    driver = Path(__file__).parent
    tests = {
        path.relative_to(package).as_posix(): digest(path.read_bytes())
        for path in (package / "tests").rglob("*")
        if path.is_file() and "__pycache__" not in path.parts
    }
    return {
        "tests": fingerprint(tests),
        "payload": fingerprint([payload, archive]),
        "modules": installed,
        "policy": digest((package.parents[1] / "dependency-exceptions.json").read_bytes()),
        "driver": [digest((driver / f).read_bytes()) for f in (
            "check.sh", "matrix.sh", "suites.py",
        )],
        "system": digest(subprocess.check_output(["dpkg-query", "-W"]))
        if os.environ.get("DENSEMEM_MATRIX_IMAGE") else "",
        "python": sys.version,
        "platform": [platform.machine(), platform.libc_ver(), platform.freedesktop_os_release()],
        "image": os.environ.get("DENSEMEM_MATRIX_IMAGE", ""),
        "tools": json.loads((output / "tools.json").read_text()),
        "dependencies": distributions(),
    }


def distributions() -> list:
    packages = []
    for dist in md.distributions():
        name = dist.metadata["Name"].lower()
        if name == "densemem":
            continue
        # Exclude generated console wrappers containing random venv paths.
        files = sorted(
            (str(file), file.hash.mode, file.hash.value)
            for file in dist.files or ()
            if file.hash and ".." not in file.parts
        )
        packages.append([name, dist.version, fingerprint(files)])
    return sorted(packages)


def reusable(proof: dict, suite: str, inputs: dict) -> bool:
    if not proof or not re.fullmatch(r"sha256:[a-f0-9]{64}", inputs["image"]):
        return False
    if (
        proof.get("source") != os.environ.get("DENSEMEM_STAMP_SOURCE")
        or proof.get("python") != f"{sys.version_info.major}.{sys.version_info.minor}"
        or proof.get("sdk") != inputs["sdk"]
    ):
        raise ValueError("foreign Python suite evidence")
    record = proof.get("suites", {}).get(suite)
    if not record:
        return False
    if record.get("passed") is not True or not re.fullmatch("[0-9a-f]{64}", record["inputs"]):
        raise ValueError("invalid Python suite evidence")
    return record["inputs"] == fingerprint(inputs)


def run_suite(output: Path, package: Path, suite: str, sdk: str) -> None:
    import coverage
    import pytest

    inputs = package_inputs(output, package)
    inputs["sdk"] = sdk
    proof = json.loads(os.environ.get("DENSEMEM_SUITE_PROOF") or "{}") if inputs["image"] else {}
    reuse = reusable(proof, suite, inputs)
    print(f"Python suite {suite} {'reused' if reuse else 'running'} {fingerprint(inputs)}")
    if not reuse:
        root = Path(md.distribution("densemem").locate_file("densemem")).resolve()
        meter = coverage.Coverage(data_file=None, config_file=False, source=[str(root)])
        tests = "tests/test_langchain.py" if suite == "langchain-full" else "tests"
        meter.start()
        status = pytest.main(["-c", str(package / "pyproject.toml"), str(Path.cwd() / tests),
                              "-p", "no:cacheprovider"])
        meter.stop()
        if status:
            raise SystemExit(status)
        results = {}
        for name in inputs["modules"]:
            _, statements, _, missing, _ = meter.analysis2(str(root.parent / name))
            results[name] = [statements, missing]
        (output / f"{suite}-lines.json").write_text(json.dumps(results))
    result = {"passed": True, "inputs": fingerprint(inputs), "reused": reuse}
    (output / f"{suite}-proof.json").write_text(json.dumps(result))


def totals(reports: list[dict]) -> tuple[int, int]:
    if not reports or not reports[0]:
        raise ValueError("empty statement inventory")
    covered = total = 0
    for report in reports:
        if report.keys() != reports[0].keys():
            raise ValueError("module inventory mismatch")
    for name, (statements, _) in reports[0].items():
        missed = set(statements)
        for report in reports:
            observed, missing = report[name]
            if statements != observed or not set(missing) <= set(statements):
                raise ValueError("statement inventory mismatch")
            missed.intersection_update(missing)
        total += len(statements)
        covered += len(statements) - len(missed)
        print(f"{name} missed lines {sorted(missed)}")
    if not total:
        raise ValueError("empty Python statement report")
    return covered, total


def exceeds_threshold(covered: int, total: int) -> bool:
    return 0 < total and covered <= total and 10 * covered > 9 * total


def finish(output: Path, sdk: str) -> None:
    suites = {name: json.loads((output / f"{name}-proof.json").read_text()) for name in SUITES}
    reused = [name for name, result in suites.items() if result.pop("reused")]
    if reused:
        if not os.environ.get("DENSEMEM_STAMP_SOURCE"):
            raise ValueError("reuse outside stamped verification")
        print(f"Reused successful main suites {reused}")
        return
    reports = [json.loads((output / f"{name}-lines.json").read_text()) for name in SUITES]
    covered, total = totals(reports)
    if not exceeds_threshold(covered, total):
        raise ValueError(f"installed Python coverage {covered}/{total} does not exceed 90%")
    print(f"Installed Python coverage {covered}/{total} exceeds 90% ({100 * covered / total:.2f}%)")
    proof = {
        "schema": 1,
        "source": os.environ.get("DENSEMEM_SOURCE_SHA", ""),
        "python": f"{sys.version_info.major}.{sys.version_info.minor}",
        "sdk": sdk,
        "run": os.environ.get("GITHUB_RUN_ID", ""),
        "attempt": os.environ.get("GITHUB_RUN_ATTEMPT", ""),
        "suites": suites,
        "covered": covered,
        "total": total,
    }
    (output / "proof.json").write_text(json.dumps(proof))


if __name__ == "__main__":
    command, dest, *args = sys.argv[1:]
    if command == "tools":
        Path(dest, "tools.json").write_text(json.dumps(distributions()))
    elif command == "run":
        run_suite(Path(dest), Path(args[0]), args[1], args[2])
    elif command == "finish":
        finish(Path(dest), args[0])
    else:
        raise ValueError(command)
