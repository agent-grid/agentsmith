"""Offline command fixtures. Never invoke Git, Docker or a shell."""

import io
import json
import os
from pathlib import Path
import runpy
import subprocess
import tarfile
import unittest
from unittest.mock import patch


check = runpy.run_path(str(Path(__file__).with_name("cloud-image-check.py")))
HEAD = "a" * 40
SERVICE = "sha256:" + "b" * 64
PREPARE = "sha256:" + "c" * 64
VOLUME = "d" * 64
CONTAINER = "e" * 64


def archive():
    data = io.BytesIO()
    with tarfile.open(fileobj=data, mode="w") as tar:
        for name in ("Dockerfile.cloud", "Dockerfile.cloud.dockerignore",
                     "cmd/cloud-bootstrap/main_linux.go", "web/cloud/app.js",
                     "internal/cloud/historyview/report.html"):
            tar.addfile(tarfile.TarInfo(name))
    return data.getvalue()


class ImageCheck(unittest.TestCase):
    def setUp(self):
        self.calls = []
        self.tags = []
        self.tar = archive()
        self.git = {"symbolic-ref": b"refs/heads/cloud-ui\n", "status": b"", "archive": self.tar}
        self.fault = ""
        fake = patch("subprocess.run", side_effect=self.command)
        fake.start()
        self.addCleanup(fake.stop)
        self.children = []
        self.probes = 0
        attached = patch("subprocess.Popen", side_effect=self.attach)
        attached.start()
        self.addCleanup(attached.stop)

    def attach(self, args, *, env, stdin, stdout, stderr):
        self.assertEqual((stdin, stdout, stderr), (subprocess.DEVNULL,) * 3)
        self.assertIn("--network=none", args)
        self.assertIn("--rm", args)
        self.assertIn("--cap-drop=ALL", args)
        self.assertNotIn("--detach", args)
        self.assertEqual(args[-4:], [SERVICE, "serve", "--config", "/data/private/fixture.json"])
        Path(args[args.index("--cidfile") + 1]).write_text(CONTAINER, encoding="ascii")
        child = unittest.mock.Mock()
        child.poll.return_value = None
        child.wait.return_value = 0
        self.children.append(child)
        return child

    def command(self, args, *, env, input, capture_output, timeout):
        self.assertTrue(capture_output and timeout > 0)
        self.assertFalse({"CLOUD_ORIGIN", "GH_TOKEN", "DOCKER_HOST", "PORT"} & env.keys())
        self.assertEqual(env["DOCKER_CONFIG"], env["HOME"])
        if args[:2] == ("docker", "run"):
            cidfile = Path(args[args.index("--cidfile") + 1])
            if "history" in args:
                fixture = Path(env["HOME"]) / "example.json"
                self.assertTrue(f"type=bind,src={fixture},dst=/example.json,readonly" in args)
                self.assertEqual(json.loads(fixture.read_text(encoding="ascii"))["version"], 1)
            if self.fault == "timeout" and SERVICE in args:
                cidfile.write_text(CONTAINER, encoding="ascii")
                raise subprocess.TimeoutExpired("docker", timeout)
            args = tuple(a.replace(env["HOME"], "TEMP") for a in args)
        self.calls.append(args)

        def result(out=b"", code=0, err=b""):
            return subprocess.CompletedProcess(args, code, out, err)

        if args[0] == "git":
            if args[1] == "rev-parse":
                return result(HEAD.encode() if args[2] == "HEAD" else b"")
            if args[1] == "-c":
                self.assertEqual(args[2:], ("core.autocrlf=false", "archive", "--format=tar", HEAD))
                return result(self.tar)
            return result(self.git[args[1]])
        self.assertEqual(args[0], "docker")
        if args[1] == "stop":
            self.assertIn(args[2:], [("--time=2", CONTAINER), ("--time=10", CONTAINER)])
            return result()
        if args[1] == "build":
            self.assertEqual(input, self.tar)
            self.assertEqual(args[-1], "-")
            self.assertIn("--platform=linux/amd64", args)
            self.assertFalse(any(a.startswith(("--secret", "--ssh", "--build-arg", "--push", "--env"))
                                 for a in args))
            tag = args[args.index("--tag") + 1]
            self.assertEqual("--target" in args, tag.endswith(":prepare"))
            if "--target" in args:
                self.assertEqual(args[args.index("--target") + 1], "prepare")
            self.tags.append(tag)
            return result()
        if args[1:3] == ("image", "inspect"):
            prepare = args[-1].endswith(":prepare")
            config = {"User": "0:0" if prepare else "65532:65532",
                      "Entrypoint": ["/cloud-bootstrap"] + (["prepare"] if prepare else [])}
            if self.fault == "root":
                config["User"] = "0:0"
            if self.fault == "entrypoint" and prepare:
                config["Entrypoint"] = ["/cloud-bootstrap"]
            return result(json.dumps([{"Id": PREPARE if prepare else SERVICE, "Os": "linux",
                                       "Architecture": "amd64", "Config": config}]).encode())
        if args[1:3] == ("image", "rm"):
            self.assertEqual(args[3:], ("--no-prune", self.tags.pop()))
            return result()
        if args[1:3] == ("volume", "create"):
            return result(VOLUME.encode())
        if args[1:3] == ("volume", "rm"):
            self.assertEqual(args[3:], (VOLUME,))
            return result()
        self.assertEqual(args[1], "run")
        if check["TOOLS"] in args:
            self.assertIn("--user=65532:65532", args)
            if args[-1] == check["PROBE"]:
                self.assertIn("--network=container:" + CONTAINER, args)
                self.assertNotIn("--mount", args)
                self.probes += 1
                return result(code=int(self.fault == "readiness"))
            self.assertIn("--network=none", args)
            self.assertEqual(args[-1], check["FIXTURE"])
            return result()
        for flag in ("--rm", "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL",
                     "--security-opt=no-new-privileges", f"type=volume,src={VOLUME},dst=/data,volume-nocopy"):
            self.assertIn(flag, args)
        self.assertFalse(any(a.startswith(("-p", "--publish", "--user", "--entrypoint")) for a in args))
        if args[-1] == PREPARE:
            self.assertNotIn("--env", args)
            self.assertEqual({a for a in args if a.startswith("--cap-add=")},
                             {"--cap-add=CHOWN", "--cap-add=SETGID", "--cap-add=SETUID"})
            return result(code=int(self.fault == "prepare"))
        self.assertIn(SERVICE, args)
        self.assertFalse(any(a.startswith("--cap-add") for a in args))
        if "history" in args:
            self.assertEqual(args[-1], "/data/private/history.html")
            return result(code=int(self.fault == "history"))
        if self.fault == "engine-error":
            return result(code=125)
        if self.fault == "unexpected-success":
            return result()
        if "--env" in args:
            self.assertIn("CLOUD_ORIGIN=https://example.com", args)
            return result(code=1, err=b"cloud bootstrap failed\n")
        return result(code=1, err=b"agentsmith: error: invalid cloud configuration or unsafe file permissions\n")

    def test_isolated(self):
        with patch.dict(os.environ, dict(CLOUD_ORIGIN="TEST", GH_TOKEN="TEST", DOCKER_HOST="TEST", PORT="1")):
            check["check"](HEAD)
        runs = [args for args in self.calls if args[:2] == ("docker", "run")]
        self.assertEqual(self.probes, 2)
        self.assertEqual(len(self.children), 2)
        self.assertTrue(all(c.wait.called for c in self.children))
        self.assertEqual(len(runs), 7)
        self.assertEqual(runs[0][-1], PREPARE)
        self.assertTrue(any("history" in args for args in runs))
        self.assertIn("--env", runs[-1])
        self.assertEqual(self.calls[-3][1:], ("volume", "rm", VOLUME))
        self.assertFalse(self.tags)

    def test_integrated_candidate(self):
        self.git["symbolic-ref"] = b"refs/heads/cloud-local-check"
        check["check"](HEAD)
        self.assertEqual(self.probes, 2)

    def test_probe_failure_reaps_service(self):
        self.fault = "readiness"
        with self.assertRaises(check["Refusal"]):
            check["check"](HEAD)
        self.assertEqual(self.probes, 1)
        self.children[0].wait.assert_called_once()
        self.assertIn(("docker", "stop", "--time=10", CONTAINER), self.calls)
        self.assertFalse(self.tags)

    def test_unreviewed(self):
        for revision, key, value in [("b" * 40, "status", b""), (HEAD, "status", b"dirty"),
                                     (HEAD, "symbolic-ref", b"refs/heads/other")]:
            with self.subTest(key=key), patch.dict(self.git, {key: value}):
                with self.assertRaises(check["Refusal"]):
                    check["check"](revision)
                self.assertTrue(all(a[0] == "git" and "archive" not in a for a in self.calls))

    def test_timeout(self):
        self.fault = "timeout"
        with self.assertRaises(subprocess.TimeoutExpired):
            check["check"](HEAD)
        self.assertEqual(self.calls[-4][1:], ("stop", "--time=2", CONTAINER))
        self.assertEqual(self.calls[-3][1:], ("volume", "rm", VOLUME))
        self.assertFalse(self.tags)

    def test_failure_cleanup(self):
        for self.fault in ("root", "entrypoint", "prepare", "history", "readiness", "unexpected-success", "engine-error"):
            self.calls.clear()
            with self.subTest(fault=self.fault), self.assertRaises(check["Refusal"]):
                check["check"](HEAD)
            self.assertFalse(self.tags)
            if self.fault in ("root", "entrypoint"):
                self.assertFalse(any(a[1] == "run" for a in self.calls))
            else:
                self.assertEqual(self.calls[-3][1:], ("volume", "rm", VOLUME))
            if self.fault == "prepare":
                self.assertFalse(any(SERVICE in a for a in self.calls))


if __name__ == "__main__":
    unittest.main()
