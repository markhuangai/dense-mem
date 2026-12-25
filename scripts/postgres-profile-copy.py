"""Read stopped-driver output without extracting paths, links or metadata."""
import pathlib
import re
import sys
import tarfile

target = pathlib.Path(sys.argv[1])
remaining = 512 << 20
with tarfile.open(mode="r|", fileobj=sys.stdin.buffer) as archive:
    for entry in archive:
        if entry.isdir() and entry.name in (".", "postgres-profiles"):
            continue
        name = entry.name.removeprefix("./").removeprefix("postgres-profiles/")
        if (not re.fullmatch(r"[a-z_]+-[0-9]+\.raw", name) or not entry.isreg()
                or entry.sparse or not 0 < entry.size <= min(remaining, 64 << 20)):
            raise ValueError("invalid PostgreSQL profile archive member")
        remaining -= entry.size
        data = archive.extractfile(entry).read()
        if len(data) != entry.size or not data.startswith(b"mode: atomic\n"):
            raise ValueError("incomplete PostgreSQL coverage profile")
        with (target / name).open("xb") as output:
            output.write(data)
