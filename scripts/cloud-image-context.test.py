"""Check Linux build inputs against the restricted Cloud Docker context.

Run from a clean tracked checkout with an offline, populated Go module cache.
Only the deliberately small glob language used by this policy is supported.
"""

import os
from pathlib import Path
import re
import subprocess
import unittest


def policy():
    rules = []
    for raw in Path("Dockerfile.cloud.dockerignore").read_text(encoding="utf-8").splitlines():
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        pattern = line.removeprefix("!")
        if not re.fullmatch(r"[\w./*-]+", pattern) or ".." in pattern:
            raise ValueError("unsupported Docker context pattern")
        # **/ includes zero directories. Excluding a directory excludes its tree.
        expr = re.escape(pattern).replace(r"\*\*/", "(?:.*/)?")
        expr = expr.replace(r"\*\*", ".*").replace(r"\*", "[^/]*")
        rules.append((line.startswith("!"), re.compile(expr + "(?:/.*)?")))
    if rules[0][0] or rules[0][1].pattern != ".*(?:/.*)?":
        raise ValueError("context must default to deny")
    return rules


def included(rules, name):
    keep = False
    for include, pattern in rules:
        if pattern.fullmatch(name):
            keep = include
    return keep


class CloudContext(unittest.TestCase):
    def test_actual_inputs(self):
        # Ask the compiler's package loader to expand directories, globs,
        # all: patterns and build constraints. Missing modules fail this test.
        template = ('{{if .Module}}{{if .Module.Main}}'
                    '{{range .GoFiles}}{{$.Dir}}/{{.}}{{"\\n"}}{{end}}'
                    '{{range .EmbedFiles}}{{$.Dir}}/{{.}}{{"\\n"}}{{end}}'
                    '{{end}}{{end}}')
        env = dict(os.environ, GOOS="linux", GOARCH="amd64", CGO_ENABLED="0",
                   GOTOOLCHAIN="local", GOPROXY="off", GOWORK="off", GOFLAGS="")
        result = subprocess.run(
            ["go", "list", "-mod=readonly", "-deps", "-f", template,
             "./cmd/agentsmith", "./cmd/cloud-bootstrap"],
            capture_output=True, env=env, timeout=25)
        self.assertEqual(result.returncode, 0, "offline Go input discovery failed")
        paths = {Path(p).relative_to(Path.cwd()).as_posix()
                 for p in result.stdout.decode().splitlines() if p}
        self.assertIn("internal/cloud/historyview/report.html", paths)
        self.assertIn("web/cloud/app.js", paths)
        self.assertIn("cmd/cloud-bootstrap/main_linux.go", paths)
        rules = policy()
        for name in sorted(paths | {"go.mod", "go.sum"}):
            self.assertTrue(included(rules, name), "required build input excluded: " + name)

    def test_private_files(self):
        rules = policy()
        for prefix in ("", "web/static/", "web/cloud/", "internal/cloud/historyview/"):
            for name in (".env", ".env.test", ".credentials", ".credentials.tmp",
                         "sample.key", "sample.pem", "sample.pfx", "sample.p12",
                         "control.db-wal", "config.json", "secrets/session", "testdata/sample.go"):
                self.assertFalse(included(rules, prefix + name))
        for path in ("internal/cloud/historyview/other.html", "internal/cloud/store_test.go",
                     "docs/unrelated.html", ".git/config", "cmd/agentsmith/unrelated.txt"):
            self.assertFalse(included(rules, path))


if __name__ == "__main__":
    unittest.main()
