"""Check every layer, including migrations hidden by a later whiteout."""

import hashlib
import json
import sys
import tarfile
from pathlib import Path


def digest(stream):
    return hashlib.file_digest(stream, "sha256").hexdigest()


def check(image):
    root = Path("migrations/postgres")
    manifest = root / "v3.sha256"
    expected = {"app/" + str(manifest): hashlib.sha256(manifest.read_bytes()).hexdigest()}
    for line in manifest.read_text().splitlines():
        checksum, path = line.split("  ")
        expected["app/" + str(root / path)] = checksum
    actual = {}
    with tarfile.open(image) as archive:
        [entry] = json.load(archive.extractfile("manifest.json"))
        for layer in entry["Layers"]:
            with tarfile.open(fileobj=archive.extractfile(layer), mode="r|*") as files:
                for item in files:
                    path = str(Path(item.name))
                    if item.isdir() or not (path.startswith("app/migrations/") or path.endswith(".sql")):
                        continue
                    if not item.isfile() or path in actual or path not in expected:
                        raise ValueError(f"unexpected migration in {layer}: {path}")
                    actual[path] = digest(files.extractfile(item))
        if actual != expected:
            raise ValueError("image contents differ from the checked v3 manifest")
        print(f"{len(entry['Layers'])} layers, {len(actual) - 1} SQL files, "
              f"manifest {actual['app/' + str(manifest)]}")


if __name__ == "__main__":
    check(sys.argv[1])
