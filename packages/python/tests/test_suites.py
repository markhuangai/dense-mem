import base64
import hashlib
import importlib.util
import io
import json
import runpy
import sys
import tarfile
import zipfile
from pathlib import Path

import pytest


def script(name):
    spec = importlib.util.spec_from_file_location(
        name, Path(__file__).parents[1] / "scripts" / f"{name}.py"
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


suites = script("suites")
release = script("release")
SHA = "a" * 40


def archives(path, version, source="", module=b"import sys", corrupt=False):
    path.mkdir()
    info = f"Name: densemem\nVersion: {version}\n"
    project = f'[project]\nversion = "{version}"\n[project.urls]\n'
    if source:
        info += f"Project-URL: Source, {suites.SOURCE}{source}\n"
        project += f'Source = "{suites.SOURCE}{source}"\n'
    prefix = f"densemem-{version}"
    wheel = path / f"{prefix}-py3-none-any.whl"
    sdist = path / f"{prefix}.tar.gz"
    records = []
    with zipfile.ZipFile(wheel, "w") as archive:
        for name, data in [
            ("densemem/client.py", module),
            (prefix + ".dist-info/METADATA", info.encode()),
        ]:
            checksum = base64.urlsafe_b64encode(hashlib.sha256(data).digest()).rstrip(b"=")
            records.append(f"{name},sha256={checksum.decode()},{len(data)}\n")
            archive.writestr(name, data + b"x" if corrupt else data)
        name = prefix + ".dist-info/RECORD"
        archive.writestr(name, "".join(records) + name + ",,\n")
    with tarfile.open(sdist, "w:gz") as archive:
        for name, data in [("pyproject.toml", project), ("PKG-INFO", info)]:
            member = tarfile.TarInfo(prefix + "/" + name)
            member.size = len(data.encode())
            archive.addfile(member, io.BytesIO(data.encode()))
    return wheel, sdist


def test_verified_stamps_and_wheel_records(tmp_path):
    version = "2.9.8rc1"
    before, base = archives(tmp_path / "main", "0.0.0")
    wheel, sdist = archives(tmp_path / "selected", version, SHA)
    payload = suites.wheel_payload(wheel, version, SHA)
    assert payload == suites.wheel_payload(before, "0.0.0", "")
    assert suites.source_payload(sdist, version, SHA) == suites.source_payload(base, "0.0.0", "")
    changed, _ = archives(tmp_path / "other", version, SHA, b"raise Exception()")
    assert suites.wheel_payload(changed, version, SHA) != payload
    corrupt, _ = archives(tmp_path / "bad", version, SHA, corrupt=True)
    with pytest.raises(ValueError, match="RECORD"):
        suites.wheel_payload(corrupt, version, SHA)
    with pytest.raises(ValueError, match="metadata"):
        suites.wheel_payload(wheel, version, "b" * 40)
    with pytest.raises(ValueError, match="stamp"):
        suites.source_payload(sdist, version, "b" * 40)


def test_pair_binds_names_bytes_source_and_every_install(tmp_path):
    tag = "v2.9.8-rc.1"
    receipt = {"should_publish": True, "source_sha": SHA, "version": "2.9.8rc1", "tag": tag}
    dist = tmp_path / "dist"
    wheel, sdist = archives(dist, receipt["version"], SHA)
    pair = release.pair_digest(receipt, dist, tag, SHA)
    for key in ["3.11-latest", "3.12-latest", "3.13-latest", "3.14-latest"]:
        (tmp_path / f"{key}-1.txt").write_text(pair)
    with pytest.raises(ValueError, match="3.12-minimum"):
        release.require_installs(tmp_path, pair)
    (tmp_path / "3.12-minimum-2.txt").write_text(pair)
    release.require_installs(tmp_path, pair)
    for file in (wheel, sdist):
        original = file.read_bytes()
        file.write_bytes(b"substitution")
        with pytest.raises(ValueError, match="mismatched"):
            release.require_installs(tmp_path, release.pair_digest(receipt, dist, tag, SHA))
        file.write_bytes(original)
    with pytest.raises(ValueError, match="source"):
        release.pair_digest(receipt, dist, tag, "c" * 40)
    with pytest.raises(ValueError, match="tag"):
        release.pair_digest(receipt, dist, "v2.9.8", SHA)
    (dist / "unexpected.py").write_text("raise Exception()")
    with pytest.raises(ValueError, match="exactly"):
        release.pair_digest(receipt, dist, tag, SHA)


def test_missing_or_changed_inputs_force_local_suite(monkeypatch):
    inputs = {
        "image": "sha256:" + "d" * 64,
        "payload": "data",
        "dependencies": [["httpx", "0.28.1"]],
        "tests": "source",
        "tools": "inventory",
        "driver": "policy",
        "system": "debian",
        "sdk": "latest",
        "python": sys.version,
    }
    monkeypatch.setenv("DENSEMEM_STAMP_SOURCE", SHA)
    proof = {
        "source": SHA,
        "python": f"{sys.version_info.major}.{sys.version_info.minor}",
        "sdk": "latest",
        "suites": {"adk": {"passed": True, "inputs": suites.fingerprint(inputs)}},
    }
    assert suites.reusable(proof, "adk", inputs)
    assert not suites.reusable({}, "adk", inputs)
    assert not suites.reusable(proof, "installed", inputs)
    for key in inputs.keys() - {"sdk"}:
        assert not suites.reusable(proof, "adk", {**inputs, key: "changed"})
    with pytest.raises(ValueError, match="foreign"):
        suites.reusable({**proof, "source": "b" * 40}, "adk", inputs)


def test_installed_statements_include_never_imported_modules_and_strict_gate(tmp_path):
    import coverage

    path = tmp_path / "never.py"
    path.write_text("def unused():\n    return 1\n")
    used = tmp_path / "used.py"
    used.write_text("value = 1\n")
    meter = coverage.Coverage(config_file=False, data_file=None)
    meter.start()
    runpy.run_path(str(used))
    meter.stop()
    assert meter.analysis2(str(used))[3] == []
    _, lines, _, missed, _ = meter.analysis2(str(path))
    assert lines == missed == [1, 2]
    first = {"never.py": (lines, missed), "client.py": ([1, 2, 3], [1, 2])}
    second = {**first, "client.py": ([1, 2, 3], [3])}
    assert suites.totals([first, second]) == (3, 5)
    with pytest.raises(ValueError, match="inventory"):
        suites.totals([first, {"client.py": ([1], [])}])
    assert not suites.exceeds_threshold(90, 100)
    assert suites.exceeds_threshold(91, 100)


@pytest.mark.parametrize("covered", [89, 90, 91])
def test_installed_gate_precedes_proof(tmp_path, covered):
    statements = list(range(1, 101))
    report = {"densemem/module.py": [statements, statements[covered:]]}
    for suite in suites.SUITES:
        (tmp_path / f"{suite}-lines.json").write_text(json.dumps(report))
        (tmp_path / f"{suite}-proof.json").write_text(json.dumps({"passed": True, "reused": False}))
    proof = tmp_path / "proof.json"
    if covered <= 90:
        with pytest.raises(ValueError, match=f"{covered}/100 does not exceed 90%"):
            suites.finish(tmp_path, "latest")
        assert not proof.exists()
    else:
        suites.finish(tmp_path, "latest")
        assert json.loads(proof.read_text())["covered"] == covered
