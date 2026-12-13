"""Prepare actions/attest subjects after GoReleaser, from the repository root."""

import hashlib
import json
from pathlib import Path
import re
import stat
import sys


TARGETS = {
    f"agentsmith-{os_name}-{arch}" + (".exe" if os_name == "windows" else ""):
    (os_name, arch)
    for os_name in ("darwin", "linux", "windows")
    for arch in ("amd64", "arm64")
}


class InvalidRelease(ValueError):
    """A release consistency error safe to display in the workflow log."""


def check_file(path, dist):
    info = path.lstat()
    if (not stat.S_ISREG(info.st_mode) or not info.st_size
            or not path.resolve(strict=True).is_relative_to(dist.resolve(strict=True))):
        raise InvalidRelease("expected a nonempty regular release file under dist")


def prepare(dist):
    # artifacts.json records both build outputs and the separately named
    # uploadable binaries. Their paths are relative to the repository root.
    metadata = dist / "artifacts.json"
    manifest = dist / "checksums.txt"
    check_file(metadata, dist)
    check_file(manifest, dist)
    checksums = manifest.read_bytes()
    expected = {}
    for line in checksums.decode("ascii").splitlines():
        match = re.fullmatch(r"([0-9a-fA-F]{64}) [ *](\S+)", line)
        if not match:
            raise InvalidRelease("malformed release checksum")
        digest, name = match.groups()
        if name in expected:
            raise InvalidRelease("duplicate release checksum")
        expected[name] = digest.lower()

    subjects = {}
    items = json.loads(metadata.read_bytes())
    if not isinstance(items, list) or not all(isinstance(item, dict) for item in items):
        raise InvalidRelease("malformed GoReleaser artifact list")
    for item in items:
        name = item.get("name")
        if item.get("type") != "Binary" or name not in TARGETS:
            continue
        if (item["goos"], item["goarch"]) != TARGETS[name] or name in subjects:
            raise InvalidRelease("ambiguous release target")
        path = Path(item["path"])
        check_file(path, dist)
        digest = hashlib.sha256()
        with path.open("rb") as binary:
            for chunk in iter(lambda: binary.read(1024 * 1024), b""):
                digest.update(chunk)
        if digest.hexdigest() != expected.get(name):
            raise InvalidRelease(f"missing or incorrect checksum for {name}")
        subjects[name] = digest.hexdigest()

    if subjects.keys() != TARGETS.keys() or len(set(subjects.values())) != len(TARGETS):
        raise InvalidRelease("expected six distinct release binaries")
    subjects["checksums.txt"] = hashlib.sha256(checksums).hexdigest()
    with (dist / "cloud-subjects.txt").open("x", encoding="ascii", newline="\n") as out:
        for name, digest in sorted(subjects.items()):
            out.write(f"{digest}  {name}\n")


if __name__ == "__main__":
    try:
        prepare(Path("dist"))
    except InvalidRelease as exc:
        sys.exit(f"cloud-release: {exc}")
    except (KeyError, OSError, TypeError, ValueError) as exc:
        sys.exit(f"cloud-release: cannot prepare attestation ({type(exc).__name__})")
