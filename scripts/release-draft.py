#!/usr/bin/env python3
"""Publishes the draft that GoReleaser made, once its files are proven.

  release-draft.py clear             fail if the tag has a release; delete the
                                     drafts that an earlier run left
  release-draft.py check FILES       fail unless the tag's draft holds exactly
                                     the files in FILES
  release-draft.py publish FILES SHA256
                                     check, and publish the draft if FILES are
                                     what the job proved and the tag is still
                                     RELEASE_COMMIT's; delete it if the tag
                                     isn't. SHA256 is that of checksums.txt in
                                     the job's log
  release-draft.py delete            delete the tag's drafts, never a release

GoReleaser builds and uploads in one go, and its free version has no step in
between. So release.yml uploads to a draft, which only people who can write to
the repository see, proves it with release-proof.py and leaves it. No workflow
publishes: an operator does, with a fresh download of the draft, after checking
that the job ran on our own runner (packaging/README.md). The next run for the
tag removes a draft that was left, or an operator does with `delete`. Reads
GITHUB_TOKEN, GITHUB_REPOSITORY and RELEASE_TAG, and for `publish` also
RELEASE_COMMIT.
"""

import hashlib
import json
import os
import re
import sys
import urllib.error
import urllib.request

API = "https://api.github.com"


def call(method, path, body=None):
    request = urllib.request.Request(API + path, method=method)
    request.add_header("Authorization", "Bearer " + os.environ["GITHUB_TOKEN"])
    request.add_header("Accept", "application/vnd.github+json")
    request.data = json.dumps(body).encode() if body else None
    try:
        with urllib.request.urlopen(request, timeout=60) as answer:
            return json.loads(answer.read() or b"null")
    except urllib.error.HTTPError as e:
        sys.exit(f"release-draft: {method} {path}: HTTP {e.code}")
    except (OSError, ValueError):
        sys.exit(f"release-draft: {method} {path}: no answer")


def all_releases(repo):
    found = []
    for number in range(1, 101):  # GitHub gives 10000 at most
        page = call("GET", f"/repos/{repo}/releases?per_page=100&page={number}")
        found += page
        if len(page) < 100:
            return found
    sys.exit("release-draft: the list of releases does not end")


def check_tag(repo, tag, commit):
    """The job read the tag when it began. On GitHub it must still be the same."""
    found = call("GET", f"/repos/{repo}/git/ref/tags/{tag}")["object"]
    if found["type"] != "tag":
        sys.exit(f"release-draft: {tag} is not annotated any more")
    for _ in range(5):  # a tag can point to a tag
        found = call("GET", f"/repos/{repo}/git/tags/{found['sha']}")["object"]
        if found["type"] != "tag":
            break
    if (found["type"], found["sha"]) != ("commit", commit):
        sys.exit(f"release-draft: {tag} does not resolve to the released commit any more")


def is_latest(tag, releases):
    """Whether tag is to become `releases/latest`, which the one-line install
    uses: only the highest version, so that a later v0.1.x never replaces
    v0.2.0. Left out, GitHub takes the newest. Its "legacy" goes by version and
    by the commit's date, and does not say which wins."""
    def version(name):
        found = re.fullmatch(r"v(\d+)\.(\d+)\.(\d+)", name)  # no pre-release
        return tuple(map(int, found.groups())) if found else ()

    public = [version(r["tag_name"]) for r in releases if not r["draft"] and not r.get("prerelease")]
    return bool(version(tag)) and version(tag) >= max(public, default=())


def digests(directory):
    """The files as a draft lists them: {name: digest}."""
    found = {}
    for name in sorted(os.listdir(directory)):
        with open(os.path.join(directory, name), "rb") as f:
            # GitHub puts a dot for the ~ in a pre-release's package names.
            found[name.replace("~", ".")] = "sha256:" + hashlib.sha256(f.read()).hexdigest()
    return found


def check_proven(directory, files, checksums):
    """checksums.txt is the one that the job proved, and names all the others."""
    if files.get("checksums.txt") != "sha256:" + checksums:
        sys.exit("release-draft: checksums.txt is not the one that the job proved")
    with open(os.path.join(directory, "checksums.txt")) as f:
        lines = [line.split() for line in f.read().splitlines()]
    listed = {name.lstrip("*").replace("~", "."): "sha256:" + digest for digest, name in lines}
    if listed != {n: d for n, d in files.items() if n != "checksums.txt"}:
        sys.exit("release-draft: the files are not those in checksums.txt")


def main():
    repo, tag = os.environ["GITHUB_REPOSITORY"], os.environ["RELEASE_TAG"]
    if not re.fullmatch(r"v[0-9A-Za-z.-]+", tag):
        sys.exit("release-draft: no tag")
    # By tag, GitHub finds no drafts.
    everything = all_releases(repo)
    releases = [r for r in everything if r["tag_name"] == tag]
    drafts = [r for r in releases if r["draft"]]

    command = sys.argv[1] if len(sys.argv) > 1 else ""
    if command in ("clear", "delete") and len(sys.argv) == 2:
        if command == "clear" and len(releases) > len(drafts):
            sys.exit(f"release-draft: {tag} is released already")
        for draft in drafts:
            call("DELETE", f"/repos/{repo}/releases/{draft['id']}")
            print(f"release-draft: deleted a draft of {tag}")
        print(f"release-draft: {tag} has no draft")
    elif (command, len(sys.argv)) in (("check", 3), ("publish", 4)):
        if len(releases) != 1 or len(drafts) != 1:
            sys.exit(f"release-draft: {tag} should have one draft and no release")
        uploaded = {a["name"]: a.get("digest") for a in drafts[0]["assets"]}
        proven = digests(sys.argv[2])
        for name in sorted(uploaded.keys() | proven.keys()):
            if uploaded.get(name) != proven.get(name):
                sys.exit(f"release-draft: {name} in the draft is not the file that was proven")
        if command == "check":
            print(f"release-draft: the draft of {tag} holds the {len(proven)} proven files. It is not public")
            return
        check_proven(sys.argv[2], proven, sys.argv[3])
        try:  # the last thing before it is public
            check_tag(repo, tag, os.environ["RELEASE_COMMIT"])
        except (SystemExit, KeyError, TypeError):
            call("DELETE", f"/repos/{repo}/releases/{drafts[0]['id']}")
            print(f"release-draft: deleted the draft of {tag}")
            raise
        latest = "true" if is_latest(tag, everything) else "false"
        call("PATCH", f"/repos/{repo}/releases/{drafts[0]['id']}", {"draft": False, "make_latest": latest})
        print(f"release-draft: published {tag} with {len(proven)} files, latest: {latest}")
    else:
        sys.exit("usage: release-draft.py clear | check FILES | publish FILES SHA256 | delete")


if __name__ == "__main__":
    main()
