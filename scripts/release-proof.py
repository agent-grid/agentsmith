#!/usr/bin/env python3
"""Proves that GoReleaser built what was asked for, and prints the proof.

  release-proof.py DIST FILES [--tag TAG] [--govulncheck PATH]

Run it in the released tree. For release.yml, which takes this file from
main's tree, so it must work for older trees too. It copies the release's files
from DIST to the new directory FILES, under the names that a release gives
them, and checks:

- checksums.txt names exactly those files, with their SHA-256
- the six binaries are there. Each was built with the Go version of the tree's
  go.mod, from the commit that is checked out, without local changes, for the
  system in its name, and holds the version that `git describe` gives
- govulncheck finds no known vulnerability in the code that each contains
- the binary for this machine prints that version. With --tag it is the tag

It checks everything before it fails. It publishes nothing.
"""

import argparse
import hashlib
import json
import os
import platform
import re
import shutil
import subprocess
import sys

SYSTEMS = [(goos, arch) for goos in ("darwin", "linux", "windows") for arch in ("amd64", "arm64")]
INSTALLERS = ("install.sh", "install.ps1")
# What GoReleaser puts in a release, by its name in artifacts.json.
RELEASED = ("Archive", "Binary", "Linux Package", "Checksum")

problems = []


def check(ok, text):
    print(("ok    " if ok else "WRONG ") + text, flush=True)
    if not ok:
        problems.append(text)


def output(*command):
    return subprocess.run(command, check=True, stdout=subprocess.PIPE, text=True).stdout.strip()


def sha256(path):
    digest = hashlib.sha256()
    with open(path, "rb") as f:
        for block in iter(lambda: f.read(1 << 20), b""):
            digest.update(block)
    return digest.hexdigest()


def collect(dist, files):
    """Copies the release's files to one directory under their release names."""
    os.mkdir(files)
    with open(os.path.join(dist, "artifacts.json")) as f:
        artifacts = [a for a in json.load(f) if a["type"] in RELEASED]
    # Before the archives, the plain build output has the type Binary too.
    artifacts = [a for a in artifacts if a["type"] != "Binary" or a["name"].startswith("agentsmith-")]
    sources = [(a["name"], a["path"]) for a in artifacts] + [(n, os.path.join("scripts", n)) for n in INSTALLERS]
    for name, path in sources:
        target = os.path.join(files, name)
        if os.path.basename(name) != name or os.path.exists(target):
            sys.exit(f"release-proof: two files, or none, for the name {name!r}")
        shutil.copyfile(path, target)


def check_checksums(files):
    listed = {}
    with open(os.path.join(files, "checksums.txt")) as f:
        for line in f.read().splitlines():
            found = re.fullmatch(r"([0-9a-f]{64}) [ *](\S+)", line)
            if not found or found.group(2) in listed:
                check(False, f"checksums.txt has a bad line: {line!r}")
                continue
            listed[found.group(2)] = found.group(1)
    there = {n: sha256(os.path.join(files, n)) for n in sorted(os.listdir(files)) if n != "checksums.txt"}
    for name in sorted(there.keys() | listed.keys()):
        if name not in there:
            check(False, f"{name} is in checksums.txt and not in the release")
        elif name not in listed:
            check(False, f"{name} is not in checksums.txt")
        else:
            check(there[name] == listed[name], f"{there[name]}  {name}")
    print(f"      {sha256(os.path.join(files, 'checksums.txt'))}  checksums.txt")


def check_binary(path, goos, arch, want_go, commit, version, govulncheck):
    lines = output("go", "version", "-m", path).splitlines()
    built = dict(line.split("\t")[2].split("=", 1) for line in lines if line.startswith("\tbuild\t") and "=" in line)
    check(lines[0].endswith(": " + want_go), f"Go version: {lines[0].rsplit(': ', 1)[-1]}, go.mod says {want_go}")
    check(built.get("vcs.revision") == commit, f"commit: {built.get('vcs.revision')}")
    check(built.get("vcs.modified") == "false", f"local changes: {built.get('vcs.modified')}")
    check((built.get("GOOS"), built.get("GOARCH")) == (goos, arch), f"system: {built.get('GOOS')}/{built.get('GOARCH')}")
    with open(path, "rb") as f:
        check(version.encode() in f.read(), f"holds the version {version}")
    # 0: nothing in the code it contains. 3: something. Else it did not work.
    done = subprocess.run([govulncheck, "-mode", "binary", path], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    for line in done.stdout.strip().splitlines():
        print("      | " + line)
    check(done.returncode == 0, f"govulncheck: exit code {done.returncode}")


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("dist")
    parser.add_argument("files")
    parser.add_argument("--tag", default="")
    parser.add_argument("--govulncheck", default="govulncheck")
    args = parser.parse_args()

    commit = output("git", "rev-parse", "HEAD")
    # As GoReleaser does for .Summary, which .goreleaser.yaml stamps.
    version = output("git", "describe", "--tags", "--always", "--dirty")
    with open("go.mod") as f:
        pinned = re.search(r"^toolchain (go[0-9.]+)$", f.read(), re.M)
    if not pinned:
        sys.exit("release-proof: go.mod has no toolchain line")
    print(f"commit {commit}\nversion {version}")
    if args.tag:
        check(version == args.tag, f"the version is the tag {args.tag}")

    print("\nchecksums.txt")
    collect(args.dist, args.files)
    check_checksums(args.files)

    here = (platform.system().lower(), {"x86_64": "amd64", "aarch64": "arm64"}.get(platform.machine(), platform.machine()))
    ran = False
    for goos, arch in SYSTEMS:
        name = f"agentsmith-{goos}-{arch}" + (".exe" if goos == "windows" else "")
        path = os.path.join(args.files, name)
        print("\n" + name)
        if not os.path.exists(path):
            check(False, "it is missing")
            continue
        check_binary(path, goos, arch, pinned.group(1), commit, version, args.govulncheck)
        if (goos, arch) == here:
            os.chmod(path, 0o755)
            printed = output(os.path.abspath(path), "version")
            check(printed == "agentsmith " + version, f"prints: {printed}")
            ran = True
    names = {n for n in os.listdir(args.files) if n.startswith("agentsmith-") and not n.endswith((".rpm", ".deb"))}
    check(len(names) == len(SYSTEMS), f"{len(names)} binaries")
    check(ran, "one of them ran on this machine")

    if problems:
        print(f"\nrelease-proof: {len(problems)} WRONG:")
        for text in problems:
            print("  " + text)
        return 1
    print("\nrelease-proof: all of it is as it should be")
    return 0


if __name__ == "__main__":
    sys.exit(main())
