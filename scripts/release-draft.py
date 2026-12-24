#!/usr/bin/env python3
"""Publishes the draft that GoReleaser made, once its files are proven.

  release-draft.py unused            fail if the tag has a release or a draft
  release-draft.py publish FILES     publish the tag's draft, if it holds
                                     exactly the files in FILES
  release-draft.py delete            delete the tag's drafts, never a release

For release.yml. GoReleaser builds and uploads in one go, and its free version
has no step in between. So it uploads to a draft, which only people who can
write to the repository see, and this makes the draft public after
release-proof.py has passed. Reads GITHUB_TOKEN, GITHUB_REPOSITORY and
RELEASE_TAG.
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


def main():
    repo, tag = os.environ["GITHUB_REPOSITORY"], os.environ["RELEASE_TAG"]
    if not re.fullmatch(r"v[0-9A-Za-z.-]+", tag):
        sys.exit("release-draft: no tag")
    # By tag, GitHub finds no drafts. A draft of this run is among the newest.
    releases = [r for r in call("GET", f"/repos/{repo}/releases?per_page=100") if r["tag_name"] == tag]
    drafts = [r for r in releases if r["draft"]]

    command = sys.argv[1] if len(sys.argv) > 1 else ""
    if command == "unused" and len(sys.argv) == 2:
        if releases:
            sys.exit(f"release-draft: {tag} already has a release or a draft")
        print(f"release-draft: {tag} has no release yet")
    elif command == "delete" and len(sys.argv) == 2:
        for draft in drafts:
            call("DELETE", f"/repos/{repo}/releases/{draft['id']}")
            print(f"release-draft: deleted a draft of {tag}")
    elif command == "publish" and len(sys.argv) == 3:
        if len(releases) != 1 or len(drafts) != 1:
            sys.exit(f"release-draft: {tag} should have one draft and no release")
        uploaded = {a["name"]: a.get("digest") for a in drafts[0]["assets"]}
        proven = {}
        for name in sorted(os.listdir(sys.argv[2])):
            with open(os.path.join(sys.argv[2], name), "rb") as f:
                # GitHub puts a dot for the ~ in a pre-release's package names.
                proven[name.replace("~", ".")] = "sha256:" + hashlib.sha256(f.read()).hexdigest()
        for name in sorted(uploaded.keys() | proven.keys()):
            if uploaded.get(name) != proven.get(name):
                sys.exit(f"release-draft: {name} in the draft is not the file that was proven")
        call("PATCH", f"/repos/{repo}/releases/{drafts[0]['id']}", {"draft": False})
        print(f"release-draft: published {tag} with {len(proven)} files")
    else:
        sys.exit("usage: release-draft.py unused | publish FILES | delete")


if __name__ == "__main__":
    main()
