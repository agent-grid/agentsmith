#!/usr/bin/env python3
"""Tests of release_vm.py and boot.sh. Nothing here reaches Azure or GitHub:
the script runs as its own process against a fake of both on localhost, with a
fake az and ssh-keygen, and a clock that jumps instead of waiting."""

import base64
import fcntl
import http.server
import json
import os
import re
import resource
import signal
import subprocess
import sys
import tempfile
import termios
import threading
import time
import unittest
import urllib.parse

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import release_vm  # noqa: E402

TOKEN = "FAKETOKEN"
JIT = base64.b64encode(b'{"fake": "registration"}' * 8).decode()
LINK = "https://files.example.com/trial.zip?signature=FAKELINK"
RUN = 7
REPO = "acme/web"
SUB = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/example-release"
NET = SUB + "/providers/Microsoft.Network/virtualNetworks/example-net"
NSG = SUB + "/providers/Microsoft.Network/networkSecurityGroups/example-nsg"

# Runs release_vm.py with its addresses and its clock replaced.
WRAPPER = """
import sys, time
sys.dont_write_bytecode = True
base, sys.argv = sys.argv[1], sys.argv[2:]
sys.path.insert(0, sys.argv[0])
import release_vm as m
m.GITHUB_WAIT = 0.2
m.ARM, m.GITHUB = base + "/arm", base + "/github"
skipped = [0]
def sleep(s):
    skipped[0] += s
    time.sleep(0.001)
m.sleep, m.clock = sleep, lambda: time.time() + skipped[0]
call = m.http_call
m.http_call = lambda what, method, url, *a, **k: call(what, method, url.replace("https://console.example.com", base), *a, **k)
sys.exit(m.main())
"""

FAKE_TOOL = """#!/bin/sh
echo "$0 $*" >>"$FAKE_LOG"
echo "core files: $(ulimit -c)" >>"$FAKE_LOG"
case "$0" in
*/gh) if [ -e "$HOME/gh-fails" ]; then exit 1; fi ;;
*/az) if rm "$HOME/az-fails-once" 2>/dev/null; then exit 1; fi; echo azure-token ;;
*) for file; do :; done; echo private >"$file"; echo "ssh-rsa AAAA" >"$file.pub" ;;
esac
"""

PUBLISH = ("run", "publish", "--run", str(RUN), "--tested-by", "39")
SIGN = ("run", "sign", "--run", str(RUN), "--tested-by", "39", "--built-by", "38")
SIGN += ("--tag", "v0.2.0", "--commit", "c" * 40, "--checksums", "d" * 64)
SIGN_RUN = 8


def vm_name(role="build"):
    return f"release-{role}-0123456789ab"


class Cloud:
    """The fake Azure and GitHub."""

    def __init__(self):
        self.resources = {}  # lower-case id: resource
        self.add("Microsoft.Network/virtualNetworks", "example-net")
        self.add("Microsoft.Network/networkSecurityGroups", "example-nsg")
        self.group_tags = {"agentsmith-role": "release"}
        deny = {"direction": "Inbound", "access": "Deny", "protocol": "*", "sourceAddressPrefix": "*"}
        deny.update(sourcePortRange="*", destinationAddressPrefix="*", destinationPortRange="*")
        self.rules = [{"properties": deny}]
        self.runner_group = {"id": 3, "name": "agentsmith-release", "visibility": "selected", "allows_public_repositories": True}
        self.runner_group.update(restricted_to_workflows=True, selected_workflows=[REPO + "/.github/workflows/release.yml@refs/heads/main"])
        self.group_repos = [REPO]
        self.runners = {}  # name: id
        self.join = {}  # runners of others that register at the same time as ours
        self.taker = None  # (name, id) of another runner that takes the job
        self.joins_later = {}  # and once the VM is there
        self.joins_during = {}  # and while our runner has the job
        self.latest_runner = "v" + release_vm.RUNNER_VERSION
        self.other_runs = []
        self.test_job = {"name": "test", "status": "queued", "conclusion": None, "runner_name": ""}
        self.release_job = {"name": "release", "status": "queued", "conclusion": None, "runner_name": ""}
        self.sign_job = {"name": "sign", "status": "queued", "conclusion": None, "runner_name": ""}
        self.arguments = None  # the file that the fake tools write to
        self.online_after = 3  # looks at the runner
        self.listed_after = 0  # looks at the runs, once it is started
        self.cancelled = False
        self.vm_comes_online = True
        self.conclusion = "success"
        self.keep_parts = False  # deleting a VM leaves its parts
        self.fail = {}  # (method, part of the path): [status, times, body]
        self.console = "boot\nrelease-vm: started\nrelease-vm: probe ok\n"
        self.vm_answer_extra = {}
        self.artifacts = [{"id": 5, "name": "release-trial-1"}, {"id": 6, "name": "release-trial-2"}, {"id": 7, "name": "other"}]
        self.polls = 0
        self.log = []  # (method, path, headers, body)
        self.kill_at = None  # (request number, "before" or "after" it is answered)
        self.victim = None
        self.stall = self.stalled = None  # a part of the path that is slow
        self.ready = threading.Event()
        self.lock = threading.Lock()

    def add(self, kind, name, tags=None, **more):
        path = f"{SUB}/providers/{kind}/{name}"
        self.resources[path.lower()] = dict({"id": path, "type": kind, "name": name, "tags": tags or {}}, **more)

    def names(self):
        return sorted(r["name"] for r in self.resources.values())

    def answer(self, method, path, headers, body):
        for (m, part), failure in self.fail.items():
            if m == method and part in path and failure[1] > 0:
                failure[1] -= 1
                return failure[0], failure[2]
        parsed = urllib.parse.urlparse(path)
        if parsed.path == "/console":
            assert "Authorization" not in headers, "the console log needs no token"
            return 200, self.console
        side, path = parsed.path[1:].split("/", 1)
        want = {"arm": "Bearer azure-token", "github": "Bearer " + TOKEN}[side]
        assert headers.get("Authorization") == want, "the wrong token, or none"
        return getattr(self, side)(method, "/" + path, body)

    # Azure

    def arm(self, method, path, body):
        key = path.lower()
        if path == SUB:
            return 200, {"tags": self.group_tags}
        if path == NET + "/subnets/example-subnet":
            return 200, {"properties": {"networkSecurityGroup": {"id": NSG}}}
        if key == NSG.lower():
            return 200, {"properties": {"securityRules": self.rules}}
        if path == SUB + "/resources":
            return 200, {"value": list(self.resources.values())}
        if path.endswith("/retrieveBootDiagnosticsData"):
            return 200, {"serialConsoleLogBlobUri": "https://console.example.com/console?signature"}
        if path.count("/") == 7:  # a list
            kind = path.split("/providers/")[1].lower()
            return 200, {"value": [r for r in self.resources.values() if r["type"].lower() == kind]}
        if method == "PUT":
            return self.create(path, body)
        found = self.resources.get(key)
        if not found:
            return 404, {"error": {"code": "ResourceNotFound"}}
        if method == "PATCH" and "tags" in body:
            found["tags"] = body["tags"]
        if method == "DELETE":
            holder = [r for r in self.resources.values() if r["type"].endswith("virtualMachines") and r["name"] in found["name"] and r is not found]
            if holder:
                return 409, {"error": {"code": "InUse", "message": JIT}}
            del self.resources[key]
            if found["type"].endswith("virtualMachines") and not self.keep_parts:
                self.resources = {k: r for k, r in self.resources.items() if not r["name"].startswith(found["name"] + "-")}
        if method == "GET" and found["type"].endswith("virtualMachines"):
            done = "completed" in (self.job(found["name"])["status"], self.polls > 12 and re.search("probe|upgrade", found["name"]) and "completed")
            code = "PowerState/stopped" if done else "PowerState/running"
            return 200, dict(found, properties={"provisioningState": "Succeeded", "instanceView": {"statuses": [{"code": code}]}}, **self.vm_answer_extra)
        return 200, found

    def create(self, path, body):
        name = path.rsplit("/", 1)[1]
        kinds = dict(release_vm.KINDS)
        assert "Microsoft.Compute/virtualMachines" in kinds
        self.add("Microsoft.Compute/virtualMachines", name, body["tags"])
        nic = body["properties"]["networkProfile"]["networkInterfaceConfigurations"][0]
        ip = nic["properties"]["ipConfigurations"][0]["properties"]["publicIPAddressConfiguration"]
        self.add("Microsoft.Network/networkInterfaces", nic["name"], nic["tags"])
        self.add("Microsoft.Network/publicIPAddresses", ip["name"], ip["tags"])
        self.add("Microsoft.Compute/disks", body["properties"]["storageProfile"]["osDisk"]["name"])  # untagged, as in Azure
        self.created = body
        return 201, {}

    # GitHub

    def job(self, vm):
        return {"publish": self.release_job, "sign": self.sign_job}.get(vm.split("-")[1], self.test_job)

    def all_jobs(self):
        return [self.test_job, self.release_job, dict(self.sign_job, status="completed", conclusion="skipped")]

    def sign_run(self):
        """The run that signs, once the fake `gh` was told to start one."""
        with open(self.arguments, "a+") as f:
            f.seek(0)
            label = re.search(r"/dispatches .*inputs\[sign_runner\]=(\w+)", f.read())
            f.seek(0)
            self.cancelled = f"/runs/{SIGN_RUN}/cancel" in f.read() and not os.path.exists(os.path.dirname(self.arguments) + "/gh-fails")
        if not label:
            return []
        self.listed_after -= 1
        if self.listed_after >= 0:
            return []
        status = "completed" if self.cancelled or self.sign_job["status"] == "completed" else "queued"
        other = {"id": 99, "status": "completed", "display_title": "Sign v0.2.0 on 0123456789abcdef"}
        return [other, {"id": SIGN_RUN, "status": status, "display_title": "Sign v0.2.0 on " + label.group(1)}]

    def github(self, method, path, body):
        actions = f"/repos/{REPO}/actions"
        if path == "/repos/actions/runner/releases/latest":
            return 200, {"tag_name": self.latest_runner}
        if path == f"{actions}/runs/{RUN}":
            ended = all(job["status"] == "completed" for job in self.all_jobs())
            conclusion = "success" if ended and all(job["conclusion"] in ("success", "skipped") for job in self.all_jobs()) else None
            status = "completed" if ended else "in_progress"
            return 200, {"path": ".github/workflows/release.yml", "event": "workflow_dispatch", "head_branch": "main", "status": status, "conclusion": conclusion}
        if path == actions + "/workflows/release.yml/runs":
            runs = [{"id": RUN, "status": "in_progress"}] * (self.release_job["status"] != "completed") + self.other_runs + self.sign_run()
            return 200, {"total_count": len(runs), "workflow_runs": runs}
        if path == f"{actions}/runs/{RUN}/jobs":
            self.advance()
            return 200, {"total_count": 3, "jobs": self.all_jobs()}
        if path == f"{actions}/runs/{SIGN_RUN}/jobs":
            self.advance()
            skipped = [{"name": n, "status": "completed", "conclusion": "skipped", "runner_name": ""} for n in ("test", "release")]
            return 200, {"total_count": 3, "jobs": [*skipped, self.sign_job]}
        if path == f"{actions}/runs/{RUN}/artifacts":
            return 200, {"total_count": len(self.artifacts), "artifacts": self.artifacts}
        if path == actions + "/artifacts/6/zip":
            return 302, None
        group = "/orgs/acme/actions/runner-groups"
        if path == group:
            return 200, {"total_count": 1, "runner_groups": [self.runner_group]}
        if path == group + "/3/repositories":
            return 200, {"total_count": len(self.group_repos), "repositories": [{"full_name": r} for r in self.group_repos]}
        if path in (group + "/3/runners", "/orgs/acme/actions/runners"):
            return 200, {"total_count": len(self.runners), "runners": [{"id": i, "name": n} for n, i in self.runners.items()]}
        if path.endswith("/generate-jitconfig"):
            assert body["runner_group_id"] == 3 and len(body["labels"]) == 1
            self.runners[body["name"]] = 40 + len(self.runners)
            self.labels = body["labels"]
            self.runners.update(self.join)
            return 201, {"encoded_jit_config": JIT, "runner": {"id": self.runners[body["name"]], "name": body["name"]}}
        if method == "GET" and path.startswith("/orgs/acme/actions/runners/"):
            self.online_after -= 1
            return 200, {"id": int(path.rsplit("/", 1)[1]), "status": "offline" if self.online_after > 0 else "online", "busy": False}
        if method == "DELETE" and path.startswith("/orgs/acme/actions/runners/"):
            self.runners = {n: i for n, i in self.runners.items() if str(i) != path.rsplit("/", 1)[1]}
            return 204, None
        raise AssertionError("unexpected request: " + method + " " + path)

    def advance(self):
        """The job starts on the VM, then ends, as it is asked about."""
        vm = next((r["name"] for r in self.resources.values() if r["type"].endswith("virtualMachines") and release_vm.NAME.fullmatch(r["name"])), None)
        if not vm or not self.vm_comes_online or vm not in self.runners and self.polls < 2:
            return
        self.polls += 1
        job = self.job(vm)
        self.runners.update(self.joins_later)
        if self.polls == 2 and not self.joins_later:
            name, number = self.taker or (vm, self.runners.get(vm))
            job.update(status="in_progress", runner_name=name, runner_id=number)
        if self.polls == 3:
            self.runners.update(self.joins_during)
        if self.polls == 5:
            job.update(status="completed", conclusion=self.conclusion)
            self.runners.pop(vm, None)


def serve(cloud):
    class Handler(http.server.BaseHTTPRequestHandler):
        def handle_one(self):
            cloud.ready.wait(10)
            if cloud.stall and cloud.stall in self.path and len(cloud.names()) > 2:
                cloud.stalled = True
                for _ in range(1000):  # until the VM is gone
                    if len(cloud.names()) == 2:
                        break
                    time.sleep(0.01)
                else:
                    cloud.error = AssertionError("nothing was deleted during a slow request")
            length = int(self.headers.get("Content-Length") or 0)
            body = json.loads(self.rfile.read(length)) if length else None
            with cloud.lock:
                number = len(cloud.log)
                cloud.log.append((self.command, self.path, dict(self.headers), body))
                if re.search("virtualMachines/release-(probe|upgrade)", self.path):
                    cloud.polls += 1
                kill = cloud.kill_at and cloud.kill_at[0] == number and cloud.kill_at[1]
                if kill == "before":
                    return cloud.victim.kill()
                try:
                    status, answer = cloud.answer(self.command, self.path, dict(self.headers), body)
                except AssertionError as e:
                    cloud.error = e
                    status, answer = 599, None
                if kill == "after":
                    return cloud.victim.kill()
            data = b"" if answer is None else answer.encode() if isinstance(answer, str) else json.dumps(answer).encode()
            self.send_response(status)
            if status == 302:
                self.send_header("Location", LINK)
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        do_GET = do_PUT = do_POST = do_PATCH = do_DELETE = handle_one

        def log_message(self, *_):
            pass

    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    server.daemon_threads = True
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server


class ScriptTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.dir = directory.name
        os.mkdir(self.dir + "/bin")
        os.mkdir(self.dir + "/tmp")
        for tool in ("az", "gh", "ssh-keygen"):
            with open(f"{self.dir}/bin/{tool}", "w") as f:
                f.write(FAKE_TOOL)
            os.chmod(f"{self.dir}/bin/{tool}", 0o755)
        self.config = self.dir + "/release.env"
        with open(HERE + "/example.env") as f, open(self.config, "w") as out:
            out.write(f.read())
        self.use(Cloud())

    def use(self, cloud):
        self.cloud = cloud
        cloud.error = None
        cloud.arguments = self.dir + "/arguments"
        self.server = serve(cloud)
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)

    def script(self, *arguments, token=TOKEN, send_signal=None):
        """Runs release_vm.py and returns its exit code and all of its output."""
        base = f"http://127.0.0.1:{self.server.server_address[1]}"
        env = {"PATH": self.dir + "/bin:/usr/bin:/bin", "HOME": self.dir, "TMPDIR": self.dir + "/tmp", "FAKE_LOG": self.dir + "/arguments", "NO_PROXY": "*"}
        command = [sys.executable, "-c", WRAPPER, base, HERE, "--config", self.config, *arguments]
        process = subprocess.Popen(command, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        self.cloud.victim = process
        self.cloud.ready.set()
        if send_signal:
            threading.Thread(target=self.signal_when, args=(process, *send_signal), daemon=True).start()
        output, _ = process.communicate(token, timeout=60)
        self.assertIsNone(self.cloud.error, output)
        self.check_secrets(output)
        return process.returncode, output

    def signal_when(self, process, number, condition):
        for _ in range(5000):
            if condition():
                return process.send_signal(number)
            time.sleep(0.001)

    def check_secrets(self, output):
        """The registration and the token are only where they have to be."""
        secret = [JIT, *release_vm.forms(JIT), LINK, *release_vm.forms(LINK)]
        places = {"the output": output}
        for root, _, files in os.walk(self.dir):
            for name in files:
                with open(os.path.join(root, name), errors="replace") as f:
                    places[name] = f.read()
        for method, path, headers, body in self.cloud.log:
            sent = json.dumps(body)
            if method == "PUT":
                sent = re.sub(r'"customData": "[^"]*"', "", sent)
            if method == "PATCH":
                sent = re.sub(r'"userData": "[^"]*"', "", sent)
            places[f"{method} {path}"] = path + sent
            if path.startswith("/arm"):
                self.assertNotIn(TOKEN, json.dumps(headers))
        for where, text in places.items():
            for form in [*secret, TOKEN]:
                self.assertNotIn(form, text, where)

    def run_build(self, **more):
        return self.script("run", "build", "--run", str(RUN), **more)

    def assertEmpty(self, *besides):
        self.assertEqual(self.cloud.names(), sorted(["example-net", "example-nsg", *besides]))

    def test_build(self):
        code, output = self.run_build()
        self.assertEqual(code, 0, output)
        self.assertRegex(output, r"VM-minutes used: \d+")
        self.assertEmpty()
        self.assertEqual(self.cloud.runners, {})
        self.assertEqual(self.cloud.labels, ["agentsmith-release-build"])
        vm = self.cloud.created
        custom = base64.b64decode(vm["properties"]["osProfile"]["customData"]).decode()
        self.assertTrue(custom.startswith("#!/bin/bash\n"))
        self.assertEqual(custom.count(JIT), 1)
        self.assertNotIn("userData", json.dumps(vm))
        self.assertNotIn("identity", vm)
        self.assertFalse(vm["properties"]["osProfile"]["allowExtensionOperations"])
        self.assertFalse(vm["properties"]["diagnosticsProfile"]["bootDiagnostics"]["enabled"])
        self.assertEqual(json.dumps(vm).count('"deleteOption": "Delete"'), 3)

    def test_disk_gets_the_tags(self):
        self.run_build()
        patched = [body for method, path, _, body in self.cloud.log if method == "PATCH"]
        self.assertEqual([sorted(b["tags"]) for b in patched], [[release_vm.EXPIRES_TAG, release_vm.VM_TAG]])

    def tested(self, name=vm_name(), number=39):
        self.cloud.test_job.update(status="completed", conclusion="success", runner_name=name, runner_id=number)

    def test_publish(self):
        self.tested()
        code, output = self.script(*PUBLISH)
        self.assertEqual(code, 0, output)
        self.assertEqual(self.cloud.labels, ["agentsmith-release-publish"])
        self.assertEmpty()

    def built(self, name=vm_name("publish"), number=38):
        self.tested()
        self.cloud.release_job.update(status="completed", conclusion="success", runner_name=name, runner_id=number)

    def test_sign(self):
        self.built()
        code, output = self.script(*SIGN)
        self.assertEqual(code, 0, output)
        self.assertEmpty()
        with open(self.dir + "/arguments") as f:
            started = [line for line in f if "/dispatches" in line]
        self.assertEqual(len(started), 1)
        one_run = re.search(r"inputs\[sign_runner\]=(\w{16})$", started[0]).group(1)
        self.assertEqual(self.cloud.labels, ["agentsmith-release-sign-" + one_run])
        for text in ("workflows/release.yml/dispatches -f ref=main", "[release_tag]=v0.2.0", "[release_commit]=" + "c" * 40, "[sign_checksums]=" + "d" * 64):
            self.assertIn(text, started[0])

    def assertNotSigned(self, *text, started=False, cancelled=False):
        """`run sign` fails, and no run is left waiting for a runner."""
        code, output = self.script(*SIGN)
        self.assertEqual(code, 1, output)
        for t in text:
            self.assertIn(t, output)
        with open(self.dir + "/arguments", "a+") as f:
            f.seek(0)
            calls = f.read()
        self.assertEqual("/dispatches" in calls, started, output)
        self.assertEqual(f"/runs/{SIGN_RUN}/cancel" in calls, cancelled, output)
        self.assertNotIn(f"/runs/{RUN}/cancel", calls)
        self.assertEmpty()

    def test_the_job_starts_only_with_our_runner_online_and_alone(self):
        self.built()
        self.cloud.online_after = 10**6
        self.assertNotSigned("the runner did not come online")
        for change in ({"join": {"someone-else": 9}}, {"runners": {"someone-else": 9}}):
            with self.subTest(change):
                self.use(Cloud())
                self.built()
                vars(self.cloud).update(change)
                self.assertNotSigned("the runner group")

    def test_another_runner_joins_while_ours_comes_online(self):
        class Late(Cloud):
            def github(self, method, path, body):
                answer = super().github(method, path, body)
                if method == "GET" and re.search(r"/actions/runners/\d+$", path) and self.online_after <= 0:
                    self.runners["someone-else"] = 9
                return answer

        self.use(Late())
        self.built()
        self.assertNotSigned("another runner is in the runner group")

    def test_a_run_that_signs_is_never_left_waiting(self):
        self.built()
        self.cloud.joins_during = {"someone-else": 9}
        self.assertNotSigned("another runner is in the runner group", started=True, cancelled=True)
        os.remove(self.dir + "/arguments")
        self.use(Cloud())
        self.built()
        self.cloud.taker = ("someone-else", 9)
        self.assertNotSigned("ANOTHER RUNNER TOOK THE JOB sign", started=True, cancelled=True)
        os.remove(self.dir + "/arguments")
        self.use(Cloud())
        self.built()
        self.cloud.listed_after = 15  # longer than it is waited for
        self.assertNotSigned("is not listed", "the run that signs has ended", started=True, cancelled=True)
        os.remove(self.dir + "/arguments")
        self.use(Cloud())
        self.built()
        self.cloud.listed_after = 10**6
        self.assertNotSigned("is not listed", "MAY BE WAITING FOR A RUNNER", started=True)

    def test_a_signal_right_after_the_start_of_the_signing_run(self):
        def dispatched():
            with open(self.dir + "/arguments", "a+") as f:
                f.seek(0)
                return "/dispatches" in f.read()

        for number in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM):
            with self.subTest(number):
                if os.path.exists(self.dir + "/arguments"):
                    os.remove(self.dir + "/arguments")
                self.use(Cloud())
                self.built()
                self.cloud.listed_after = 14
                code, output = self.script(*SIGN, send_signal=(number, dispatched))
                self.assertEqual(code, 1, output)
                self.assertIn("the run that signs has ended", output)
                self.assertTrue(self.cloud.cancelled)
                self.assertEmpty()

    def test_the_list_of_runs_can_not_be_read_for_a_while(self):
        class Unreadable(Cloud):
            def create(self, path, body):
                self.fail[("GET", "/workflows/release.yml/runs")] = [502, 5, {}]
                return super().create(path, body)

        self.use(Unreadable())
        self.built()
        code, output = self.script(*SIGN)
        self.assertEqual(code, 0, output)

    def test_a_busy_runner_is_not_ours_to_use(self):
        class Busy(Cloud):
            def github(self, method, path, body):
                status, answer = super().github(method, path, body)
                if method == "GET" and re.search(r"/actions/runners/\d+$", path):
                    answer["busy"] = True
                return status, answer

        self.use(Busy())
        self.built()
        self.assertNotSigned("the runner did not come online")

    def test_a_runner_that_comes_online_late_has_time_for_its_job(self):
        class Late(Cloud):
            def advance(self):
                self.looks = getattr(self, "looks", 0) + 1
                if self.looks > 20:  # the job comes 200 s after the run
                    super().advance()

        self.use(Late())
        self.built()
        self.cloud.online_after = 50
        code, output = self.script(*SIGN)
        self.assertEqual(code, 0, output)

    def test_sign_finds_an_intruder_in_a_release_that_still_runs(self):
        self.tested()
        self.cloud.release_job.update(status="in_progress", runner_name="someone-else", runner_id=9)
        self.assertStoppedBefore("ANOTHER RUNNER TOOK THE JOB release", arguments=SIGN)

    def test_gh_can_not_start_the_run(self):
        self.built()
        open(self.dir + "/gh-fails", "w").close()
        self.assertNotSigned("`gh` failed", "MAY BE WAITING FOR A RUNNER", "IS NOT CANCELLED", started=True, cancelled=True)

    def test_sign_needs_what_it_signs(self):
        for n in (8, 10, 12):
            for arguments in (SIGN[:n] + SIGN[n + 2 :], SIGN[: n + 1] + ("x y",) + SIGN[n + 2 :]):
                code, output = self.script(*arguments)
                self.assertEqual((code, self.cloud.log), (1, []), output)
        for more in (SIGN[8:10], SIGN[10:12], SIGN[12:]):
            self.assertEqual((self.script(*PUBLISH, *more)[0], self.cloud.log), (1, []))

    def test_sign_waits_for_the_release_job(self):
        self.built()
        for job in (self.cloud.release_job, self.cloud.test_job):
            for conclusion in ("failure", None):
                job.update(conclusion=conclusion)
                code, output = self.script(*SIGN)
                self.assertEqual((code, self.cloud.runners), (1, {}), output)
                self.assertIn("has not ended well", output)
            job.update(conclusion="success")

    def test_another_runner_had_a_job_before_signing(self):
        for name, number in (("someone-else", 9), ("someone-else", 38), (vm_name("publish"), 9), (vm_name(), 38), (vm_name("sign"), 38), (None, None)):
            with self.subTest(name=name, number=number):
                self.built(name, number)
                self.assertStoppedBefore("ANOTHER RUNNER TOOK THE JOB release", "The run has ended", cancelled=False, arguments=SIGN)
        self.built()
        self.tested("someone-else", 39)
        self.assertStoppedBefore("ANOTHER RUNNER TOOK THE JOB test", cancelled=False, arguments=SIGN)

    def test_the_vm_before_is_still_registered(self):
        """GitHub may list our last runner a little longer. Its name alone is not enough."""
        self.built()
        ours = vm_name("publish")
        self.cloud.add("Microsoft.Compute/virtualMachines", ours, {release_vm.VM_TAG: ours})
        self.cloud.vm_comes_online = False
        for number, text in ((38, "a VM of ours is at work"), (9, "somebody else's runner")):
            self.cloud.runners = {ours: number}
            code, output = self.script(*SIGN)
            self.assertEqual(code, 1, output)
            self.assertIn(text, output)

    def test_a_runner_with_the_name_of_a_vm_without_one(self):
        """The VMs of --probe and --upgrade never register a runner."""
        self.tested()
        self.cloud.vm_comes_online = False
        for role in ("probe", "upgrade"):
            name = vm_name(role)
            self.cloud.add("Microsoft.Compute/virtualMachines", name, {release_vm.VM_TAG: name})
            self.cloud.runners = {name: 9}
            code, output = self.script(*PUBLISH)
            self.assertEqual(code, 1, output)
            self.assertIn("somebody else's runner", output)
            del self.cloud.resources[f"{SUB}/providers/Microsoft.Compute/virtualMachines/{name}".lower()]

    def test_publish_waits_for_the_tests(self):
        for conclusion in (None, "failure", "cancelled"):
            self.cloud.test_job.update(conclusion=conclusion)
            code, output = self.script(*PUBLISH)
            self.assertEqual((code, self.cloud.runners), (1, {}), output)
            self.assertIn("has not passed", output)

    def test_publish_needs_the_number_of_the_tester(self):
        for arguments in (PUBLISH[:-2], SIGN[:4] + SIGN[6:], SIGN[:6] + SIGN[8:], PUBLISH + SIGN[6:8], SIGN[:7] + ("0",) + SIGN[8:], ("run", "build", "--run", str(RUN), "--tested-by", "39"), ("run", "--probe", "--tested-by", "39")):
            code, output = self.script(*arguments)
            self.assertEqual((code, self.cloud.log), (1, []), output)
            self.assertIn("--tested-by", output)

    def assertStopped(self, *text, cancelled=True, arguments=("run", "build", "--run", str(RUN))):
        code, output = self.script(*arguments)
        self.assertEqual(code, 1, output)
        for t in text:
            self.assertIn(t, output)
        with open(self.dir + "/arguments", "a+") as f:
            f.seek(0)
            calls = [line for line in f if "/gh " in line]
        self.assertEqual([line.rstrip().endswith(f"-X POST /repos/{REPO}/actions/runs/{RUN}/cancel") for line in calls], [True] * cancelled, output)
        self.assertEmpty()
        self.assertFalse([n for n, i in self.cloud.runners.items() if release_vm.NAME.fullmatch(n) and i != 9])

    def assertStoppedBefore(self, *text, **more):
        """Nothing was made, neither a VM nor a registration."""
        self.use(self.cloud)
        self.cloud.log.clear()
        if os.path.exists(self.dir + "/arguments"):
            os.remove(self.dir + "/arguments")
        self.assertStopped(*text, **more)
        self.assertFalse([entry for entry in self.cloud.log if entry[0] != "GET"])

    def test_group_must_be_empty(self):
        for name in ("someone-else", vm_name()):
            with self.subTest(name):
                self.cloud.runners = {name: 9}
                self.assertStoppedBefore("the runner group is not empty")
                self.assertEqual(self.cloud.runners, {name: 9})

    def test_our_own_vm_is_at_work(self):
        """A second `run` by mistake must not cancel the run."""
        ours = vm_name("publish")
        self.cloud.add("Microsoft.Compute/virtualMachines", ours, {release_vm.VM_TAG: ours})
        self.cloud.runners = {ours: 40}
        for taken in (False, True):
            if taken:
                self.cloud.release_job.update(status="in_progress", runner_name=ours, runner_id=40)
            code, output = self.run_build()
            self.assertEqual((code, self.cloud.runners), (1, {ours: 40}), output)
            self.assertIn("VM of ours", output)
            self.assertNotIn("cancel", output)

    def test_another_runner_joins_during_the_job(self):
        self.cloud.joins_during = {"someone-else": 9}
        self.assertStopped("another runner is in the runner group", "asked GitHub to cancel run 7")

    def test_another_runner_has_the_next_job(self):
        class Next(Cloud):
            def advance(self):
                super().advance()
                if self.polls == 5:
                    self.release_job.update(status="in_progress", runner_name="someone-else", runner_id=9)

        self.use(Next())
        self.assertStopped("ANOTHER RUNNER TOOK THE JOB release: 'someone-else', runner 9")

    def test_another_runner_had_a_job_before(self):
        self.tested()
        self.cloud.release_job.update(status="in_progress", runner_name="someone-else", runner_id=9)
        for status, runners in (("in_progress", {"someone-else": 9}), ("in_progress", {}), ("completed", {})):
            with self.subTest(status=status, runners=runners):
                self.cloud.release_job.update(status=status)
                if status == "completed":
                    self.cloud.sign_job.update(status=status, conclusion="skipped")
                self.cloud.runners = runners
                ended = status == "completed"  # so there is nothing to cancel
                self.assertStoppedBefore("ANOTHER RUNNER TOOK THE JOB release", "counts as exposed", cancelled=not ended, arguments=PUBLISH)

    def test_another_runner_has_the_name_of_our_live_vm(self):
        """The log of the test job shows the name while the VM is being deleted."""
        ours = vm_name()
        self.tested()
        self.cloud.vm_comes_online = False  # it takes no job any more
        self.cloud.add("Microsoft.Compute/virtualMachines", ours, {release_vm.VM_TAG: ours})
        for taken in (False, True):
            self.cloud.runners = {} if taken else {ours: 9}
            if taken:
                self.cloud.release_job.update(status="in_progress", runner_name=ours, runner_id=9)
            code, output = self.script(*PUBLISH)
            self.assertEqual(code, 1, output)
            self.assertIn("ANOTHER RUNNER TOOK THE JOB release" if taken else "somebody else's runner", output)
            self.assertIn("asked GitHub to cancel run 7", output)
        self.cloud.release_job.update(status="queued", runner_name="", runner_id=0)
        self.cloud.runners = {ours: 39}
        code, output = self.script(*PUBLISH)
        self.assertEqual(code, 1, output)
        self.assertIn("a VM of ours is at work", output)
        self.assertNotIn("cancel", output)

    def test_a_trial_that_another_runner_had(self):
        self.cloud.test_job.update(status="completed", conclusion="success", runner_name="someone-else", runner_id=9)
        for job in (self.cloud.release_job, self.cloud.sign_job):
            job.update(status="completed", conclusion="skipped")
        self.assertStoppedBefore("ANOTHER RUNNER TOOK THE JOB test", "The run has ended", cancelled=False)

    def test_another_runner_had_the_test_job(self):
        self.tested("someone-else", 9)
        self.assertStoppedBefore("ANOTHER RUNNER TOOK THE JOB test")
        for name, number in (("someone-else", 9), ("someone-else", 39), (vm_name(), 9), (vm_name("publish"), 39), (vm_name(), None), (None, None)):
            with self.subTest(name=name, number=number):
                self.tested(name, number)
                self.assertStoppedBefore("ANOTHER RUNNER TOOK THE JOB test", arguments=PUBLISH)

    def test_the_run_has_ended(self):
        for job in self.cloud.all_jobs():
            job.update(status="completed", conclusion="cancelled")
        self.assertStoppedBefore("that run has ended", cancelled=False)

    def test_the_group_can_not_be_read_during_the_job(self):
        class Unreadable(Cloud):
            def advance(self):
                super().advance()
                if self.polls == 2:
                    self.fail[("GET", "/runner-groups/3/runners")] = [403, 10**6, {}]

        self.use(Unreadable())
        code, output = self.run_build()
        self.assertEqual(code, 0, output)
        minutes = int(re.search(r"VM-minutes used: (\d+)", output)[1])
        self.assertLess(minutes, 10, output)

    def test_half_of_the_runner_comes_late(self):
        for half in ("runner_id", "runner_name"):
            class Late(Cloud):
                def advance(self):
                    super().advance()
                    if self.polls == 2:
                        self.whole = dict(self.test_job)
                        self.test_job[half] = None
                    if self.polls == 3:
                        self.test_job[half] = self.whole[half]

            with self.subTest(half):
                self.use(Late())
                code, output = self.run_build()
                self.assertEqual(code, 0, output)

    def test_another_runner_takes_the_job(self):
        self.cloud.taker = ("someone-else", 9)
        self.assertStopped("ANOTHER RUNNER TOOK THE JOB test", "asked GitHub to cancel run 7")

    def test_another_runner_with_our_name_takes_the_job(self):
        class Copied(Cloud):
            def advance(self):
                super().advance()
                if self.test_job.get("runner_id"):
                    self.test_job["runner_id"] = 9

        self.use(Copied())
        self.assertStopped("ANOTHER RUNNER TOOK THE JOB test")

    def test_the_run_can_not_be_cancelled(self):
        with open(self.dir + "/gh-fails", "w"):
            pass
        self.cloud.taker = ("someone-else", 9)
        self.assertStopped("RUN 7 IS NOT CANCELLED. Do it now: gh api")

    def test_another_runner_registers_beside_ours(self):
        self.cloud.join = {"someone-else": 9}
        self.assertStopped("another runner is in the runner group")
        self.assertNotIn("PUT", [method for method, _, _, _ in self.cloud.log])  # no VM was made

    def test_another_runner_registers_while_the_job_waits(self):
        self.cloud.joins_later = {"someone-else": 9}
        self.assertStopped("another runner is in the runner group")

    def test_failed_job(self):
        self.cloud.conclusion = "failure"
        code, output = self.run_build()
        self.assertEqual(code, 1, output)
        self.assertEmpty()

    def test_vm_never_comes_online(self):
        self.cloud.vm_comes_online = False
        code, output = self.run_build()
        self.assertEqual(code, 1)
        self.assertIn("no job came", output)
        self.assertEmpty()
        self.assertEqual(self.cloud.runners, {})

    def test_delete_fails_once(self):
        for part in ("/virtualMachines/", "/disks/", "/networkInterfaces/", "/publicIPAddresses/", "/actions/runners/"):
            with self.subTest(part):
                self.use(Cloud())
                self.cloud.keep_parts = True
                self.cloud.vm_comes_online = False
                self.cloud.fail[("DELETE", part)] = [500, 1, {"error": {"code": JIT, "message": JIT}}]
                self.run_build()
                self.assertEqual(self.cloud.fail[("DELETE", part)][1], 0)
                self.assertEmpty()
                self.assertEqual(self.cloud.runners, {})

    def test_delete_never_works(self):
        self.cloud.fail[("DELETE", "/virtualMachines/")] = [409, 10**6, {}]
        code, output = self.run_build()
        self.assertEqual(code, 1)
        self.assertIn("STILL THERE", output)
        self.assertNotIn("all of it is gone", output)

    def test_group_can_not_be_read_afterwards(self):
        def broken():
            if self.cloud.test_job["status"] == "completed":
                self.cloud.fail[("GET", "/disks?")] = [500, 10**6, {}]
            return False

        code, output = self.run_build(send_signal=(signal.SIGTERM, broken))
        self.assertEqual(code, 1)
        self.assertIn("NOT KNOWN TO BE GONE", output)
        self.assertEmpty()  # the VM is deleted all the same, and the rest with it

    def test_create_refused(self):
        self.cloud.fail[("PUT", "")] = [400, 1, {"error": {"code": "QuotaExceeded", "message": JIT}}]
        code, output = self.run_build()
        self.assertEqual(code, 1)
        self.assertIn("HTTP 400 QuotaExceeded", output)
        self.assertEmpty()
        self.assertEqual(self.cloud.runners, {})

    def test_signals_clean_up(self):
        for number in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP, signal.SIGQUIT):
            with self.subTest(number):
                self.use(Cloud())
                self.cloud.vm_comes_online = False
                code, output = self.run_build(send_signal=(number, lambda: len(self.cloud.names()) > 2))
                self.assertEqual(code, 1, output)
                self.assertEmpty()
                self.assertEqual(self.cloud.runners, {})

    def start(self, **more):
        """Starts a build whose job never comes, and waits for its VM."""
        self.use(Cloud())
        self.cloud.vm_comes_online = False
        self.cloud.ready.set()
        base = f"http://127.0.0.1:{self.server.server_address[1]}"
        env = {"PATH": self.dir + "/bin:/usr/bin:/bin", "HOME": self.dir, "TMPDIR": self.dir + "/tmp", "FAKE_LOG": self.dir + "/arguments", "NO_PROXY": "*"}
        command = [sys.executable, "-c", WRAPPER, base, HERE, "--config", self.config, "run", "build", "--run", str(RUN)]
        process = subprocess.Popen(command, env=env, stdin=subprocess.PIPE, **more)
        self.addCleanup(process.kill)
        process.stdin.write(TOKEN.encode())
        process.stdin.close()
        return process

    def wait_for_vm(self):
        for _ in range(5000):
            if len(self.cloud.names()) > 2:
                return
            time.sleep(0.001)
        self.fail("no VM came")

    def assertCleanedUp(self, process):
        self.assertNotEqual(process.wait(60), 0)
        self.assertIsNone(self.cloud.error)
        self.assertEmpty()
        self.assertEqual(self.cloud.runners, {})

    def test_terminal_is_closed(self):
        ours, theirs = os.openpty()

        def take_terminal():
            os.setsid()
            fcntl.ioctl(1, termios.TIOCSCTTY, 0)  # so that closing it sends SIGHUP

        process = self.start(stdout=theirs, stderr=theirs, preexec_fn=take_terminal)
        os.close(theirs)
        self.wait_for_vm()
        os.close(ours)
        self.assertCleanedUp(process)

    def test_pipe_is_closed(self):
        for number in (signal.SIGINT, None):
            for stderr in (subprocess.STDOUT, subprocess.PIPE):
                with self.subTest(number=number, stderr=stderr):
                    process = self.start(stdout=subprocess.PIPE, stderr=stderr)
                    self.wait_for_vm()
                    process.stdout.close()
                    if number:
                        process.send_signal(number)
                    said = process.stderr.read().decode() if process.stderr else ""
                    self.assertCleanedUp(process)
                    if process.stderr:  # what stdout can't take is said there
                        self.assertIn("all of it is gone", said)
                        process.stderr.close()

    def test_many_signals(self):
        process = self.start(stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        self.wait_for_vm()
        turn = 0
        while process.poll() is None:
            process.send_signal(release_vm.SIGNALS[turn % 4])
            turn += 1
            time.sleep(0.0005)
        self.assertGreater(turn, 20)
        self.assertCleanedUp(process)

    def test_only_the_first_signal_raises(self):
        self.addCleanup(setattr, release_vm, "stopping", False)
        self.addCleanup(signal.signal, signal.SIGTSTP, signal.getsignal(signal.SIGTSTP))
        with self.assertRaises(release_vm.Stopped):
            release_vm.stop()
        release_vm.stop()
        release_vm.stopping = False
        release_vm.settle()
        release_vm.stop()

    def test_login_fails_during_the_clean_up(self):
        self.cloud.vm_comes_online = False
        self.cloud.fail[("DELETE", "/virtualMachines/")] = [401, 2, {}]

        def broken():
            if len(self.cloud.names()) > 2:
                open(self.dir + "/az-fails-once", "w").close()
                return True

        _, output = self.run_build(send_signal=(signal.SIGTERM, broken))
        self.assertIn("az gave no access", output)
        self.assertEmpty()

    def test_slow_github_does_not_hold_up_the_deletion(self):
        self.cloud.vm_comes_online = False
        self.cloud.stall = "/orgs/acme/actions/runners"
        code, output = self.run_build(send_signal=(signal.SIGTERM, lambda: len(self.cloud.names()) > 2))
        self.assertTrue(self.cloud.stalled)
        self.assertEmpty()
        self.assertEqual(self.cloud.runners, {}, output)

    def test_disk_without_our_tag_remains(self):
        self.cloud.keep_parts = True
        self.cloud.fail[("PATCH", "/disks/")] = [403, 10**6, {}]
        code, output = self.run_build()
        self.assertEqual(code, 1)
        disk = self.cloud.created["properties"]["osProfile"]["computerName"]
        self.assertEmpty(disk + "-os")
        self.assertIn(f"STILL THERE: Microsoft.Compute/disks {disk}-os. It has no tag of ours", output)
        self.assertNotIn("all of it is gone", output)

    def test_no_core_files(self):
        hard = resource.getrlimit(resource.RLIMIT_CORE)[1]
        process = self.start(stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, preexec_fn=lambda: resource.setrlimit(resource.RLIMIT_CORE, (hard, hard)))
        self.wait_for_vm()
        process.send_signal(signal.SIGTERM)
        self.assertCleanedUp(process)
        with open(self.dir + "/arguments") as f:
            self.assertEqual({line for line in f if line.startswith("core")}, {"core files: 0\n"})

    def test_killed_at_each_stage_then_swept(self):
        self.run_build()
        stages, seen = [], set()
        for number, (method, path, _, _) in enumerate(self.cloud.log):
            stage = method + re.sub(r"[0-9a-f]{12}|\d+$|\?.*", "", path)
            if stage not in seen or method != "GET":
                seen.add(stage)
                stages += [(number, "before"), (number, "after")]
        self.assertGreater(len(stages), 30)
        for stage in stages:
            # Each stage once with parts that outlive their VM, or without.
            for keep_parts in ((stage[0] + (stage[1] == "after")) % 2 == 0,):
                with self.subTest(stage=stage, keep_parts=keep_parts):
                    self.use(Cloud())
                    self.cloud.kill_at, self.cloud.keep_parts = stage, keep_parts
                    code, _ = self.run_build()
                    self.assertEqual(code, -signal.SIGKILL)
                    self.cloud.kill_at = None
                    disk = [r for r in self.cloud.resources.values() if r["type"].endswith("disks") and not r["tags"]]
                    code, output = self.script("sweep", "--all", "--registrations")
                    self.assertEqual(self.cloud.runners, {}, output)
                    if keep_parts and disk:
                        # Azure would have deleted it with the VM. Without our
                        # tag it is only named.
                        self.assertEqual(code, 1)
                        self.assertEmpty(disk[0]["name"])
                        self.assertIn("foreign  Microsoft.Compute/disks " + disk[0]["name"], output)
                    else:
                        self.assertEqual(code, 0, output)
                        self.assertEmpty()

    def leftovers(self, name, minutes_left):
        end = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(time.time() + minutes_left * 60))
        tags = {release_vm.VM_TAG: name, release_vm.EXPIRES_TAG: end}
        for kind, suffix in zip([k for k, _ in release_vm.KINDS], ("", "-nic", "-ip", "-os")):
            self.cloud.add(kind, name + suffix, tags)

    def test_sweep_by_age(self):
        self.leftovers("release-build-aaaaaaaaaaaa", -1)
        self.leftovers("release-publish-bbbbbbbbbbbb", 30)
        code, output = self.script("sweep")
        self.assertEqual(code, 1)  # one is left
        self.assertEqual(len([n for n in self.cloud.names() if "bbbb" in n]), 4)
        self.assertEqual(len([n for n in self.cloud.names() if "aaaa" in n]), 0)
        self.assertIn("release  Microsoft.Compute/virtualMachines release-publish-bbbbbbbbbbbb", output)
        code, _ = self.script("sweep", "--older-than", "11")  # it is 10 minutes old
        self.assertEqual(code, 1)
        code, output = self.script("sweep", "--older-than", "9")
        self.assertEqual(code, 0, output)
        self.assertEmpty()

    def test_sweep_leaves_what_is_not_ours(self):
        other = {"agentsmith-burst": "x", "owner": "someone"}
        for kind, _ in release_vm.KINDS:
            self.cloud.add(kind, "foreign-" + kind[-5:], other)
            self.cloud.add(kind, "release-build-cccccccccccc-" + kind[-5:])  # our name, not our tag
            self.cloud.add(kind, "odd-" + kind[-5:], {release_vm.VM_TAG: "something"})
        self.cloud.add("Microsoft.Storage/storageAccounts", "store", {release_vm.VM_TAG: vm_name()})
        before = self.cloud.names()
        self.leftovers(vm_name(), -1)
        code, output = self.script("sweep", "--all")
        self.assertEqual(code, 1)
        self.assertEqual(self.cloud.names(), before)
        for name in before:
            self.assertIn(name, output)

    def test_sweep_can_not_read(self):
        self.leftovers(vm_name(), -1)
        self.cloud.fail[("GET", "/publicIPAddresses")] = [403, 10**6, {}]
        code, _ = self.script("sweep")
        self.assertEqual(code, 1)

    def test_status(self):
        code, output = self.script("status")
        self.assertEqual(code, 0, output)
        self.assertIn("virtualNetworks example-net", output)
        self.assertIn("networkSecurityGroups example-nsg", output)
        self.cloud.add("Microsoft.Compute/snapshots", "x")
        self.assertEqual(self.script("status")[0], 1)

    def refused(self, why, *command):
        code, output = self.script(*(command or ("run", "build", "--run", str(RUN))))
        self.assertEqual(code, 1)
        self.assertIn(why, output)
        self.assertEqual([m for m, _, _, _ in self.cloud.log if m != "GET"], [], "nothing may be changed")

    def test_refuses_another_resource_group(self):
        self.cloud.group_tags = {"agentsmith-role": "ci"}
        self.leftovers(vm_name(), -1)
        self.refused("refusing to touch it")
        self.refused("refusing to touch it", "sweep", "--all")
        self.refused("refusing to touch it", "status")

    def test_refuses_a_third_vm(self):
        self.leftovers(vm_name(), 30)
        self.cloud.add(release_vm.VMS, "foreign")
        self.refused("2 is the limit")

    def test_refuses_an_open_network(self):
        deny = self.cloud.rules
        self.cloud.rules = []
        self.refused("must deny all inbound")
        self.cloud.rules = deny + [{"properties": {"direction": "Inbound", "access": "Allow"}}]
        self.refused("must deny all inbound")

    def test_refuses_an_open_runner_group(self):
        good = dict(self.cloud.runner_group)
        for change in (
            {"restricted_to_workflows": False},
            {"selected_workflows": []},
            {"selected_workflows": good["selected_workflows"] + [REPO + "/.github/workflows/ci.yml@refs/heads/main"]},
            {"selected_workflows": [REPO + "/.github/workflows/release.yml@refs/heads/dev"]},
            {"visibility": "all"},
            {"allows_public_repositories": False},
            {"name": "another"},
        ):
            self.cloud.runner_group = dict(good, **change)
            self.refused("runner group")
        self.cloud.runner_group = good
        self.cloud.group_repos.append("acme/other")
        self.refused("this one repository")
        self.cloud.group_repos.pop()
        self.cloud.runners["build-1"] = 1
        self.refused("somebody else")

    def test_refuses_an_old_runner(self):
        self.cloud.latest_runner = "v999.0.0"
        self.refused("To raise the pin")

    def test_refuses_when_another_run_is_active(self):
        self.cloud.other_runs = [{"id": 8, "status": "queued"}]
        self.refused("another run of release.yml is active: 8")
        self.cloud.other_runs = []
        self.cloud.test_job["status"] = "in_progress"
        self.refused("not waiting for a runner")

    def test_probe(self):
        self.cloud.vm_comes_online = False
        self.cloud.console = "".join(f"release-vm: {s}\n[   21.5] cloud-init[812]: release-vm: {s}\r\n" for s in ("started", "probe ok"))
        code, output = self.script("run", "--probe", token="")
        self.assertEqual(code, 0, output)
        self.assertEqual(re.findall("VM: (.*)", output), ["started", "probe ok"])
        self.assertRegex(output, r"release-vm-probe-[0-9a-f]{32}")
        self.assertIn("VM: probe ok", output)
        self.assertEqual([p for _, p, _, _ in self.cloud.log if p.startswith("/github")], [])
        self.assertTrue(self.cloud.created["properties"]["diagnosticsProfile"]["bootDiagnostics"]["enabled"])
        self.assertEmpty()

    def test_probe_fails(self):
        self.cloud.console = "release-vm: failed: a reason\n"
        code, output = self.script("run", "--probe", token="")
        self.assertEqual(code, 1)
        self.assertIn("VM: failed: a reason", output)
        self.assertEmpty()

    def test_probe_finds_the_marker(self):
        head = base64.b64encode(release_vm.SCRIPT_HEAD.encode()).decode()
        self.cloud.vm_answer_extra = {"customData": head}
        code, output = self.script("run", "--probe", token="")
        self.assertEqual(code, 1)
        self.assertIn("THE MARKER IS READABLE", output)

    def test_upgrade(self):
        self.cloud.console = "release-vm: ok: upgraded the agent\nrelease-vm: upgrade ok\n"
        code, output = self.script("run", "--upgrade", "--run", str(RUN), "--checksums", "a" * 64)
        self.assertEqual(code, 0, output)
        self.assertIn("VM: ok: upgraded the agent", output)
        links = [b["properties"]["userData"] for m, _, _, b in self.cloud.log if m == "PATCH" and "properties" in b]
        self.assertEqual({base64.b64decode(link).decode() for link in links}, {LINK})
        custom = base64.b64decode(self.cloud.created["properties"]["osProfile"]["customData"]).decode()
        self.assertIn("SUMS_SHA256=" + "a" * 64 + "\n", custom)
        self.assertEqual([p for m, p, _, _ in self.cloud.log if p.startswith("/github") and m != "GET"], [])
        self.assertEmpty()

    def test_upgrade_fails(self):
        self.cloud.console = "release-vm: failed: upgraded the agent\n"
        code, _ = self.script("run", "--upgrade", "--run", str(RUN), "--checksums", "a" * 64)
        self.assertEqual(code, 1)
        self.assertEmpty()

    def test_upgrade_refuses(self):
        self.refused("--checksums", "run", "--upgrade", "--run", str(RUN))
        self.refused("--checksums", "run", "--upgrade", "--run", str(RUN), "--checksums", "a; b")
        self.refused("--run", "run", "--upgrade", "--checksums", "a" * 64)
        self.refused("one of", "run", "build", "--upgrade", "--run", str(RUN), "--checksums", "a" * 64)
        self.cloud.artifacts = [dict(a, expired=True) for a in self.cloud.artifacts]
        self.refused("no trial files", "run", "--upgrade", "--run", str(RUN), "--checksums", "a" * 64)

    def test_no_token(self):
        self.assertEqual(self.script("run", "build", "--run", str(RUN), token="")[0], 1)
        self.assertEqual(self.cloud.log, [])


class PartsTest(unittest.TestCase):
    def test_forms_are_found_in_base64(self):
        marker = "release-vm-probe-" + "0123456789abcdef" * 2
        found = release_vm.forms(marker)
        self.assertEqual(len(found), 6)
        self.assertTrue(all(len(f) >= 30 for f in found))
        for before in range(120):
            for after in range(4):
                data = b"a" * before + marker.encode() + b"z" * after
                encoded = base64.b64encode(data).decode()
                self.assertTrue(any(f in encoded for f in found), before)
                for width in (64, 76):
                    lines = [encoded[n : n + width] for n in range(0, len(encoded), width)]
                    self.assertTrue(any(f in line for f in found for line in lines), (before, width))
        # The same length, other digits: not found.
        other = base64.b64encode(("release-vm-probe-" + "f" * 32).encode()).decode()
        self.assertFalse(any(f in other for f in found))

    def test_lives_fit_the_workflow(self):
        with open(os.path.join(HERE, "../../.github/workflows/release.yml")) as f:
            workflow = f.read()
        for role, (job, label) in release_vm.JOBS.items():
            text = re.search(rf"\n  {job}:\n(.*?)(?=\n  \w+:\n|\Z)", workflow, re.S).group(1)
            limit = int(re.search(r"timeout-minutes: (\d+)", text).group(1)) * 60
            self.assertEqual(release_vm.JOB_LIMIT[role], limit)
            self.assertGreaterEqual(release_vm.LIFE[role], limit + 15 * 60)
            self.assertIn(f"{label}${{{{ inputs.sign_runner }}}}\"]" if role == "sign" else f"labels: [{label}]", text)
        self.assertIn("format('Sign {0} on {1}', inputs.release_tag, inputs.sign_runner)", workflow)  # find_run
        self.assertEqual(release_vm.LIFE["build"], 80 * 60)
        self.assertEqual(release_vm.LIFE["publish"], 40 * 60)
        self.assertEqual(release_vm.LIFE["sign"], 30 * 60)

    def bash(self, text, *arguments):
        return subprocess.run(["bash", "-c", text, "bash", *arguments], capture_output=True, text=True, timeout=60)

    def test_boot_script_is_valid(self):
        script, sent_as = release_vm.boot_script("run", JIT, 1)
        self.assertEqual(self.bash("bash -n <<'END'\n" + script + "END").stderr, "")
        self.assertTrue(base64.b64encode(script.encode()).decode().startswith(sent_as))
        self.assertNotIn(sent_as, script)
        self.assertLess(len(script) + 8000, 65535)  # Azure's limit; a real registration is longer

    def test_upgrade_script_is_valid(self):
        script = release_vm.upgrade_script("a" * 64, 1)
        self.assertEqual(self.bash("bash -n <<'EOS'\n" + script + "EOS").stderr, "")
        self.assertLess(len(script), 65535)

    def test_runner_starts_without_its_files(self):
        """The runner fails on an empty .runner. It gets a private folder instead."""
        script, _ = release_vm.boot_script("run", JIT, 1)
        code = [line for line in script.splitlines() if not line.lstrip().startswith("#")]
        self.assertEqual([line for line in code if re.search(r"\.(runner|credentials)", line)], [])
        with tempfile.TemporaryDirectory() as root:
            for folder in ("bin", "root", "home/runner", "pack/bin"):
                os.makedirs(f"{root}/{folder}")
            tools = {
                "bin/curl": 'while [ "$1" != -o ]; do shift; done; cp "$ROOT/runner.tar.gz" "$2"',
                "bin/sha256sum": "cat >/dev/null",
                "bin/chown": ":",
                "bin/setpriv": 'while [ "$1" != ./run.sh ]; do shift; done; exec "$@"',
                "pack/bin/installdependencies.sh": ":",
                # What the runner finds when it starts, and what it writes then.
                "pack/run.sh": 'umask; ls -A; echo "$ACTIONS_RUNNER_INPUT_JITCONFIG" >.runner',
            }
            for name, text in tools.items():
                with open(f"{root}/{name}", "w") as f:
                    f.write("#!/bin/sh\n" + text + "\n")
                os.chmod(f"{root}/{name}", 0o755)
            os.chmod(root + "/pack", 0o755)  # as in the real archive
            subprocess.run(["tar", "-czf", root + "/runner.tar.gz", "-C", root + "/pack", "."], check=True)
            functions = script.rsplit("main\n", 1)[0].replace("/home/runner", root + "/home/runner")
            functions = functions.replace("/root/", root + "/root/").replace("/usr/local/bin:", root + "/bin:")
            # umask 022: the folder must be private without help from the umask.
            start = '\nset -euo pipefail; umask 022; export ROOT="$1" PATH="$1/bin:$PATH"; install_runner; start_runner'
            done = self.bash(functions + start, root)
            self.assertEqual(done.returncode, 0, done.stderr)
            self.assertEqual(done.stdout.split(), ["0022", "bin", "run.sh"], done.stderr)
            runner = root + "/home/runner/actions-runner"
            self.assertEqual(os.stat(runner).st_mode & 0o777, 0o700)
            with open(runner + "/.runner") as f:
                self.assertEqual(f.read().strip(), JIT)

    def test_boot_removes_the_copies(self):
        script, _ = release_vm.boot_script("run", JIT, 1)
        functions = script.rsplit("main\n", 1)[0]
        encoded = base64.b64encode(script.encode()).decode()
        with tempfile.TemporaryDirectory() as root:
            copies = {
                "var/lib/waagent/ovf-env.xml": f"<CustomData>{encoded}</CustomData>",
                "var/lib/waagent/CustomData": encoded,
                "var/lib/cloud/instances/i/user-data.txt": script,
                "var/lib/cloud/instances/i/user-data.txt.i": script,
                "var/lib/cloud/instances/i/scripts/part-001": script,
                "var/lib/cloud/instances/i/obj.pkl": script,
                "run/cloud-init/instance-data-sensitive.json": json.dumps(script),
            }
            for name, text in dict(copies, **{"var/log/cloud-init.log": "nothing"}).items():
                os.makedirs(os.path.dirname(f"{root}/{name}"), exist_ok=True)
                with open(f"{root}/{name}", "w") as f:
                    f.write(text)
            done = self.bash(functions + '\nno_copies "$1"', root)
            self.assertEqual(done.returncode, 1)
            self.assertEqual(sum(name in done.stdout for name in copies), len(copies), done.stdout)
            done = self.bash(functions + '\nset -euo pipefail; forget_copies "$1"; no_copies "$1"; echo clean', root)
            self.assertEqual((done.returncode, done.stdout), (0, "clean\n"), done.stderr)
            self.assertTrue(os.path.exists(root + "/var/log/cloud-init.log"))
            # A copy in a place nobody thought of is found, in either form.
            wrapped = ["\n".join(encoded[n : n + width] for n in range(0, len(encoded), width)) for width in (64, 76)]
            for text in (script, encoded, *wrapped):
                with open(root + "/var/log/elsewhere", "w") as f:
                    f.write(text)
                done = self.bash(functions + '\nset -euo pipefail; forget_copies "$1"; no_copies "$1"; echo clean', root)
                self.assertEqual(done.returncode, 1)
                self.assertIn("/var/log/elsewhere", done.stdout)
                self.assertNotIn(JIT, done.stdout + done.stderr)


if __name__ == "__main__":
    unittest.main()
