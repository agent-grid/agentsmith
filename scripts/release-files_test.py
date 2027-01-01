#!/usr/bin/env python3
"""Tests of release-proof.py and release-draft.py, with small files in place of
the binaries, a fake go and govulncheck, and a fake GitHub."""

import hashlib
import importlib.util
import io
import json
import os
import re
import subprocess
import sys
import tempfile
import unittest
from contextlib import redirect_stdout
from unittest import mock

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))


def load(name):
    spec = importlib.util.spec_from_file_location(name.replace("-", "_"), os.path.join(HERE, name + ".py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


proof, draft = load("release-proof"), load("release-draft")

# `go version -m`: what the fake binary says about itself, after its first line.
FAKE_GO = """#!/bin/sh
[ "$1 $2" = "version -m" ] || exit 9
sed -n 's/^#go //p' "$3" | sed "s|^FILE|$3|" | tr '~' '\\t'
"""
FAKE_GOVULNCHECK = """#!/bin/sh
[ "$1 $2" = "-mode binary" ] || exit 9
if grep -q VULNERABLE "$3"; then echo "Your code is affected"; exit 3; fi
echo "No vulnerabilities found."
"""


class ProofTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.dir = os.path.realpath(directory.name)
        self.tree = self.dir + "/tree"
        os.makedirs(self.tree + "/scripts")
        os.makedirs(self.dir + "/bin")
        self.write(self.dir + "/bin/go", FAKE_GO, 0o755)
        self.write(self.dir + "/bin/govulncheck", FAKE_GOVULNCHECK, 0o755)
        self.write(self.tree + "/go.mod", "module x\n\ngo 1.26.0\n\ntoolchain go1.99.5\n")
        self.write(self.tree + "/.gitignore", "/dist/\n")
        for name in proof.INSTALLERS:
            self.write(f"{self.tree}/scripts/{name}", name)
        self.git("init", "-q")
        self.git("add", ".")
        self.git("commit", "-qm", "x")
        self.git("tag", "-am", "x", "v0.1.3")
        self.commit = self.git("rev-parse", "HEAD")
        self.build()

    def git(self, *command):
        env = dict(os.environ, GIT_CONFIG_GLOBAL="/dev/null", GIT_CONFIG_NOSYSTEM="1")
        who = ["-c", "user.name=t", "-c", "user.email=t@example.com"]
        return subprocess.run(["git", *who, *command], cwd=self.tree, env=env, check=True, capture_output=True, text=True).stdout.strip()

    def write(self, path, text, mode=0o644):
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, "w") as f:
            f.write(text)
        os.chmod(path, mode)

    def binary(self, goos, arch, go="go1.99.5", commit=None, modified="false", version="v0.1.3", prints=None, more=""):
        lines = [f"FILE: {go}", "~path~x", f"~build~GOOS={goos}", f"~build~GOARCH={arch}"]
        lines += [f"~build~vcs.revision={commit or self.commit}", f"~build~vcs.modified={modified}"]
        info = "".join(f"#go {line}\n" for line in lines)
        return f"#!/bin/sh\n{info}# {version} {more}\necho 'agentsmith {prints or version}'\n"

    def build(self, change=None, **how):
        """A dist directory. `how` makes the binary of the system `change` different."""
        artifacts, sums = [{"name": "metadata.json", "path": "dist/metadata.json", "type": "Metadata"}], {}
        artifacts.append({"name": "agentsmith", "path": "dist/raw", "type": "Binary"})
        for goos, arch in proof.SYSTEMS:
            name = f"agentsmith-{goos}-{arch}"
            path = f"dist/agentsmith_{goos}_{arch}/agentsmith"
            self.write(f"{self.tree}/{path}", self.binary(goos, arch, **(how if change in (name, "all") else {})))
            artifacts.append({"name": name + (".exe" if goos == "windows" else ""), "path": path, "type": "Binary"})
        for name, kind in (("agentsmith_0.1.3_linux_amd64.tar.gz", "Archive"), ("agentsmith_0.1.3_amd64.deb", "Linux Package")):
            self.write(f"{self.tree}/dist/{name}", name)
            artifacts.append({"name": name, "path": "dist/" + name, "type": kind})
        for a in artifacts[2:]:
            sums[a["name"]] = proof.sha256(f"{self.tree}/{a['path']}")
        for name in proof.INSTALLERS:
            sums[name] = proof.sha256(f"{self.tree}/scripts/{name}")
        artifacts.append({"name": "checksums.txt", "path": "dist/checksums.txt", "type": "Checksum"})
        self.artifacts, self.sums = artifacts, sums
        self.save()

    def save(self):
        self.write(self.tree + "/dist/artifacts.json", json.dumps(self.artifacts))
        self.write(self.tree + "/dist/checksums.txt", "".join(f"{s}  {n}\n" for n, s in self.sums.items()))

    def prove(self, *more, files="files"):
        command = [sys.executable, "-I", HERE + "/release-proof.py", "dist", f"{self.dir}/{files}", *more]
        env = dict(os.environ, PATH=self.dir + "/bin:" + os.environ["PATH"])
        done = subprocess.run(command, cwd=self.tree, env=env, capture_output=True, text=True)
        subprocess.run(["rm", "-rf", f"{self.dir}/{files}"], check=False) if done.returncode else None
        return done.returncode, done.stdout + done.stderr

    def assertWrong(self, why, *more):
        code, output = self.prove(*more)
        self.assertEqual(code, 1, output)
        self.assertIn("WRONG", output)
        self.assertIn(why, output.split("release-proof:")[-1])

    def test_good(self):
        code, output = self.prove("--tag", "v0.1.3")
        self.assertEqual(code, 0, output)
        self.assertIn("prints: agentsmith v0.1.3", output)
        self.assertEqual(output.count("govulncheck: exit code 0"), 6)
        self.assertEqual(sorted(os.listdir(self.dir + "/files")), sorted([*self.sums, "checksums.txt"]))

    def test_trial_without_a_tag(self):
        self.write(self.tree + "/more", "x")
        self.git("add", ".")
        self.git("commit", "-qm", "y")
        self.commit = self.git("rev-parse", "HEAD")
        version = self.git("describe", "--tags")
        self.build("all", version=version)
        code, output = self.prove()
        self.assertEqual(code, 0, output)
        self.assertRegex(output, r"prints: agentsmith v0\.1\.3-1-g[0-9a-f]+\n")
        self.assertWrong("the version is the tag v0.1.3", "--tag", "v0.1.3")

    def test_each_binary_is_checked(self):
        for goos, arch in proof.SYSTEMS:
            for how, why in (
                ({"go": "go1.99.4"}, "Go version: go1.99.4, go.mod says go1.99.5"),
                ({"commit": "0" * 40}, "commit: 0000"),
                ({"modified": "true"}, "local changes: true"),
                ({"version": "v0.1.2"}, "holds the version v0.1.3"),
                ({"more": "VULNERABLE"}, "govulncheck: exit code 3"),
            ):
                with self.subTest((goos, arch), why=why):
                    self.build(f"agentsmith-{goos}-{arch}", **how)
                    self.assertWrong(why)

    def test_what_it_prints(self):
        self.build("all", prints="v0.1.3-dirty")
        self.assertWrong("prints: agentsmith v0.1.3-dirty")

    def test_checksums(self):
        good = dict(self.sums)
        self.sums["agentsmith-linux-arm64"] = "0" * 64
        self.save()
        self.assertWrong("agentsmith-linux-arm64")
        self.sums = dict(good)
        del self.sums["agentsmith_0.1.3_amd64.deb"]
        self.save()
        self.assertWrong("agentsmith_0.1.3_amd64.deb is not in checksums.txt")
        self.sums = dict(good, other="0" * 64)
        self.save()
        self.assertWrong("other is in checksums.txt and not in the release")

    def test_missing_binary(self):
        self.artifacts = [a for a in self.artifacts if a["name"] != "agentsmith-windows-arm64.exe"]
        self.sums.pop("agentsmith-windows-arm64.exe")
        self.save()
        self.assertWrong("it is missing")

    def test_govulncheck_that_does_not_work(self):
        self.write(self.dir + "/bin/govulncheck", "#!/bin/sh\nexit 1\n", 0o755)
        self.assertWrong("govulncheck: exit code 1")


COMMIT = "a" * 40


class DraftTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.files = directory.name
        self.asset = self.file("a", b"a")
        sums = f"{self.asset['digest'][7:]}  a\n".encode()
        self.sums = self.file("checksums.txt", sums)
        # Most tests are about the files: one that is not signed is enough.
        self.signed = ("publish", self.files, self.sums["digest"][7:])
        self.publish = (*self.signed, "--unsigned")
        self.releases = [{"id": 1, "tag_name": "v0.1.2", "draft": False, "assets": []}]
        self.calls = []
        self.tag = {"type": "tag", "sha": "1" * 40}
        self.tag_objects = {"1" * 40: {"type": "commit", "sha": COMMIT}}

    def file(self, name, data):
        """Writes a file, and gives it as GitHub lists an asset."""
        with open(f"{self.files}/{name}", "wb") as f:
            f.write(data)
        return {"name": name, "digest": "sha256:" + hashlib.sha256(data).hexdigest()}

    def draft(self, **more):
        return dict({"id": 2, "tag_name": "v0.1.3", "draft": True, "assets": [self.asset, self.sums]}, **more)

    def call(self, method, path, body=None, data=None):
        self.calls.append((method, path.split("?")[0] if data is None else path, body if data is None else data))
        if method != "GET":
            return None
        if "/git/ref/tags/" in path:
            self.assertTrue(path.endswith("/v0.1.3"))
            if not self.tag:
                sys.exit("HTTP 404")
            return {"object": self.tag}
        if "/git/tags/" in path:
            return {"object": self.tag_objects[path.rsplit("/", 1)[1]]}
        number = int(re.search(r"[?&]page=(\d+)", path).group(1))
        return self.releases[(number - 1) * 100 : number * 100]

    def run_draft(self, *arguments):
        """The calls that change something, and whether it ended well."""
        self.calls = []
        env = {"GITHUB_TOKEN": "FAKETOKEN", "GITHUB_REPOSITORY": "acme/web", "RELEASE_TAG": "v0.1.3", "RELEASE_COMMIT": COMMIT}
        with mock.patch.dict(os.environ, env), mock.patch.object(draft, "call", self.call), redirect_stdout(io.StringIO()):
            with mock.patch.object(sys, "argv", ["release-draft.py", *arguments]):
                try:
                    draft.main()
                    ok = True
                except (SystemExit, KeyError):
                    ok = False
        return ok, [c for c in self.calls if c[0] != "GET"]

    def test_clear(self):
        self.assertEqual(self.run_draft("clear"), (True, []))
        self.releases += [self.draft(), self.draft(id=3)]
        gone = [("DELETE", f"/repos/acme/web/releases/{n}", None) for n in (2, 3)]
        self.assertEqual(self.run_draft("clear"), (True, gone))
        # With a release nothing is touched, a draft beside it included.
        self.releases.append(self.draft(id=4, draft=False))
        self.assertEqual(self.run_draft("clear"), (False, []))

    def test_publish(self):
        self.releases.append(self.draft())
        self.assertEqual(self.run_draft(*self.publish), (True, [("PATCH", "/repos/acme/web/releases/2", {"draft": False, "make_latest": "true"})]))

    def test_publish_below_the_highest_version(self):
        self.releases += [{"id": 9, "tag_name": "v0.2.0", "draft": False, "assets": []}, self.draft()]
        want = [("PATCH", "/repos/acme/web/releases/2", {"draft": False, "make_latest": "false"})]
        self.assertEqual(self.run_draft(*self.publish), (True, want))

    def test_tag_changed_on_github(self):
        self.releases.append(self.draft())
        again = "2" * 40
        self.tag_objects[again] = {"type": "tag", "sha": "1" * 40}
        self.tag = {"type": "tag", "sha": again}  # a tag of the tag
        self.assertTrue(self.run_draft(*self.publish)[0])
        moved, loop = "3" * 40, "4" * 40
        self.tag_objects[moved] = {"type": "commit", "sha": "c" * 40}
        self.tag_objects[loop] = {"type": "tag", "sha": loop}
        for why, tag in {
            "deleted": None,
            "moved": {"type": "tag", "sha": moved},
            "not annotated": {"type": "commit", "sha": COMMIT},
            "endless": {"type": "tag", "sha": loop},
            "no answer that makes sense": {"type": "tag"},
        }.items():
            with self.subTest(why):
                self.tag = tag
                self.assertEqual(self.run_draft(*self.publish), (False, [("DELETE", "/repos/acme/web/releases/2", None)]))

    def test_all_pages_are_read(self):
        self.releases = [{"id": n, "tag_name": f"v0.0.{n}", "draft": False, "assets": []} for n in range(1000, 1250)]
        self.releases.append(self.draft())
        self.assertEqual(self.run_draft("clear"), (True, [("DELETE", "/repos/acme/web/releases/2", None)]))
        self.releases[-1] = self.draft(draft=False)
        self.assertEqual(self.run_draft("clear"), (False, []))

    def test_only_the_highest_version_is_latest(self):
        public = [{"tag_name": t, "draft": False} for t in ("v0.1.9", "v0.2.0", "odd")]
        public += [{"tag_name": "v0.3.0", "draft": True}, {"tag_name": "v0.4.0", "draft": False, "prerelease": True}]
        want = {"v0.1.10": False, "v0.2.1": True, "v0.10.0": True, "v0.3.0-rc.1": False}
        self.assertEqual({t: draft.is_latest(t, public) for t in want}, want)
        self.assertTrue(draft.is_latest("v0.1.0", []))

    def test_publish_refuses(self):
        other = {"name": "b", "digest": self.asset["digest"]}
        for name, releases in {
            "no draft": [],
            "two drafts": [self.draft(), self.draft(id=3)],
            "published already": [self.draft(draft=False)],
            "a draft beside a release": [self.draft(), self.draft(id=3, draft=False)],
            "other bytes": [self.draft(assets=[dict(self.asset, digest="sha256:0"), self.sums])],
            "no digest": [self.draft(assets=[{"name": "a"}, self.sums])],
            "missing file": [self.draft(assets=[self.sums])],
            "extra file": [self.draft(assets=[self.asset, self.sums, other])],
        }.items():
            with self.subTest(name):
                self.releases = releases
                self.assertEqual(self.run_draft(*self.publish), (False, []))
                self.assertEqual(self.run_draft("check", self.files), (False, []))

    def test_check_changes_nothing(self):
        self.releases.append(self.draft())
        self.assertEqual(self.run_draft("check", self.files), (True, []))

    def test_publish_only_what_the_job_proved(self):
        """The draft and its download agree, but are not what the log names."""
        self.releases.append(self.draft())
        self.assertEqual(self.run_draft("publish", self.files, "0" * 64, "--unsigned"), (False, []))
        self.releases[-1] = self.draft(assets=[self.file("a", b"changed"), self.sums])
        self.assertEqual(self.run_draft(*self.publish), (False, []))
        self.releases[-1] = self.draft(assets=[self.file("a", b"a"), self.sums, self.file("b", b"b")])
        self.assertEqual(self.run_draft(*self.publish), (False, []))

    def test_publish_a_pre_release_with_a_tilde(self):
        package = self.file("p_0.1.3~rc.1.deb", b"p")
        lines = f"{self.asset['digest'][7:]}  a\n{package['digest'][7:]}  {package['name']}\n"
        self.sums = self.file("checksums.txt", lines.encode())
        self.releases.append(self.draft(assets=[self.asset, self.sums, dict(package, name="p_0.1.3.rc.1.deb")]))
        self.assertTrue(self.run_draft("publish", self.files, self.sums["digest"][7:], "--unsigned")[0])

    def signature(self, tag="v0.1.3", commit=COMMIT, sums=None, end="A" * 86 + "==\n"):
        sums = sums or self.sums["digest"][7:]
        return f"agentsmith release signature v1\nversion {tag}\ncommit {commit}\nchecksums {sums}\nsignature {end}".encode()

    def wrong_signatures(self):
        return {
            "another version": self.signature(tag="v0.1.2"),
            "another commit": self.signature(commit="c" * 40),
            "other files": self.signature(sums="0" * 64),
            "cut off": self.signature(end="AAAA\n"),
            "more": self.signature() + b"\n",
            "a dot is no wildcard": self.signature(tag="v0x1.3"),
            "empty": b"",
        }

    def test_publish_wants_a_signature(self):
        self.releases.append(self.draft())
        self.assertEqual(self.run_draft(*self.signed), (False, []))
        self.releases[-1]["assets"].append(self.file("checksums.txt.sig", self.signature()))
        self.assertTrue(self.run_draft(*self.signed)[0])
        for why, text in self.wrong_signatures().items():
            with self.subTest(why):
                self.releases[-1]["assets"][-1] = self.file("checksums.txt.sig", text)
                self.assertEqual(self.run_draft(*self.signed), (False, []))
                self.assertEqual(self.run_draft(*self.publish), (False, []))

    def test_attach(self):
        self.releases.append(self.draft())
        path = f"{self.files}/new.sig"
        attach = ("attach", self.sums["digest"][7:], path)
        for why, text in self.wrong_signatures().items():
            with self.subTest(why):
                self.file("new.sig", text)
                self.assertEqual(self.run_draft(*attach), (False, []))
        good = self.signature()
        self.file("new.sig", good)
        want = [("POST", "/repos/acme/web/releases/2/assets?name=checksums.txt.sig", good)]
        self.assertEqual(self.run_draft(*attach), (True, want))
        self.assertEqual(self.run_draft("attach", "0" * 64, path), (False, []))
        for why, releases in {
            "no draft": [],
            "two drafts": [self.draft(), self.draft(id=3)],
            "public already": [self.draft(draft=False)],
            "signed already": [self.draft(assets=[self.asset, self.sums, {"name": "checksums.txt.sig"}])],
            "other checksums": [self.draft(assets=[self.asset, dict(self.sums, digest="sha256:0")])],
        }.items():
            with self.subTest(why):
                self.releases = releases
                self.assertEqual(self.run_draft(*attach), (False, []))

    def test_the_upload_goes_to_github(self):
        """What is sent, without the fake call()."""
        sent = []

        def urlopen(request, timeout):
            sent.append(request)
            return io.BytesIO(b"{}")

        with mock.patch.dict(os.environ, {"GITHUB_TOKEN": "FAKETOKEN"}), mock.patch.object(draft.urllib.request, "urlopen", urlopen):
            draft.call("POST", "/x", data=b"text")
            draft.call("PATCH", "/y", {"a": 1})
        self.assertEqual([(r.full_url, r.data) for r in sent], [("https://uploads.github.com/x", b"text"), ("https://api.github.com/y", b'{"a": 1}')])
        self.assertEqual(sent[0].get_header("Content-type"), "application/octet-stream")

    def test_delete(self):
        self.releases += [self.draft(), self.draft(id=3, draft=False), self.draft(id=4, tag_name="v0.1.4")]
        self.assertEqual(self.run_draft("delete"), (True, [("DELETE", "/repos/acme/web/releases/2", None)]))

    def test_usage(self):
        self.assertEqual(self.run_draft("publish"), (False, []))
        self.assertEqual(self.run_draft(*self.publish[:2]), (False, []))
        self.assertEqual(self.run_draft(*self.signed, "--other"), (False, []))
        self.assertEqual(self.run_draft("check", self.files, "x", "--unsigned"), (False, []))
        self.assertEqual(self.run_draft(), (False, []))


if __name__ == "__main__":
    unittest.main()
