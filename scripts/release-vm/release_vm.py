#!/usr/bin/env python3
"""One new Azure VM for one job of release.yml, deleted afterwards.

  release_vm.py --config FILE run build --run RUN_ID   < token
  release_vm.py --config FILE run publish --run RUN_ID --tested-by NUMBER   < token
  release_vm.py --config FILE run sign --run RUN_ID --tested-by NUMBER --built-by NUMBER
                              --tag TAG --commit SHA --checksums SHA256   < token
  release_vm.py --config FILE run --probe
  release_vm.py --config FILE run --upgrade --run RUN_ID --checksums SHA256   < token
  release_vm.py --config FILE sweep [--older-than MINUTES | --all] [--registrations < token]
  release_vm.py --config FILE status

`run` starts one VM for a job that is already waiting, waits for the job to
end, and deletes the VM with its network interface, address and disk. `sweep`
does the deleting by itself, for when `run` was killed. `status` lists what is
in the resource group. How to use them: packaging/README.md. The settings are
in example.env.

`run --upgrade` tests the upgrade from the last release to the files of a trial
run of release.yml, on a VM without a runner or a secret (upgrade.sh). Its token
only has to read the repository's Actions artifacts.

The token of the other runs registers the runner. It is a fine-grained token with only the
organization permission "Self-hosted runners: read and write", read from
standard input or from the descriptor given with --token-fd. It never leaves
this process except to GitHub. Azure is reached with the login of `az`.

Whoever may register runners in the organization could add one with our labels.
So `run` starts only with an empty runner group, checks until the job has ended
that ours is the only one, and compares the runner of each job with ours by
name and id. If another one is there or had a job, it cancels the run with the
login of `gh`. Between `run build`, `run publish` and `run sign` nothing looks:
the next one finds out what happened then.

`run sign` goes the other way round, because its job gets the release key. It
takes the finished run of the release as --run, makes the VM first, with a label
that only this one run of the workflow will ask for, and starts that run with the
login of `gh` once the runner is online and the only one. So the job never waits
for a runner, and there is no time in which another could take it.

The registration (GitHub's just-in-time config) is a secret, so:

- it is held in memory only: in no argument, file, tag or message. Messages
  are made of fixed text, names, HTTP statuses and Azure's error codes.
- the VM is made with one direct request, not with `az vm create`. That
  command puts custom data in a deployment template, which the resource
  group keeps in its deployment history and shows to anyone who can read it.
- it goes to the VM as custom data. Azure doesn't return that with the VM and
  doesn't serve it from the metadata address, unlike user data:
  https://learn.microsoft.com/en-us/azure/virtual-machines/custom-data
  https://learn.microsoft.com/en-us/azure/virtual-machines/user-data
  boot.sh removes the copies on the VM before the runner starts.
- the activity log has fields for the request and the response of a change:
  https://learn.microsoft.com/en-us/azure/azure-monitor/platform/activity-log-schema
  Microsoft doesn't say what it puts there. `run --probe` sends a harmless
  marker the same way, so that it can be looked for before a real one is sent.
"""

import argparse
import base64
import collections
import datetime
import getpass
import http.client
import json
import math
import os
import re
import resource
import secrets
import signal
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

# GitHub makes a runner update itself when it is not the latest version, to
# something this file has not pinned. So `run` refuses to start when there is
# a newer one: set both lines from https://github.com/actions/runner/releases.
RUNNER_VERSION = "2.339.1"
RUNNER_SHA256 = "54f810059f43463d2caf9d57fec2fc04fab8f57fd207c6d77be57ff7f07ba11f"

UPGRADE_FROM = "v0.1.2"

GROUP = "agentsmith-release"  # the runner group
JOBS = {  # role: (job in release.yml, its label), in the order they run
    "build": ("test", "agentsmith-release-build"),
    "publish": ("release", "agentsmith-release-publish"),
    "sign": ("sign", "agentsmith-release-sign-"),  # and a part for the one run
}
WORKFLOW = ".github/workflows/release.yml"

ROLE_TAG, ROLE = "agentsmith-role", "release"  # on the resource group
VM_TAG = "agentsmith-release-vm"  # on everything made here: the VM's name
EXPIRES_TAG = "agentsmith-release-expires"
NAME = re.compile(r"release-(?:build|publish|sign|probe|upgrade)-[0-9a-f]{12}")

MINUTE = 60
JOB_LIMIT = {"build": 60 * MINUTE, "publish": 20 * MINUTE, "sign": 10 * MINUTE, "probe": 0, "upgrade": 0}  # timeout-minutes in release.yml
LIFE = {"build": 80 * MINUTE, "publish": 40 * MINUTE, "sign": 30 * MINUTE, "probe": 40 * MINUTE, "upgrade": 40 * MINUTE}  # all of a VM's life
AROUND = 15 * MINUTE  # at least, for what comes before and after the job
if any(LIFE[role] < JOB_LIMIT[role] + AROUND for role in LIFE):
    raise SystemExit("release_vm: LIFE is too short for JOB_LIMIT")
# Before the end of its life:
POWER_OFF = 4 * MINUTE  # the VM powers itself off
DELETE = 5 * MINUTE  # this script deletes it, first
ONLINE = 10 * MINUTE  # a runner must be online by then, before its job is started
IDLE = 10 * MINUTE  # and this long after its start, when it took no job
MAX_VMS = 2
POLL = 10

ARM = "https://management.azure.com"
GITHUB = "https://api.github.com"
COMPUTE = "2025-04-01"
NIC_IN_VM = "2022-11-01"
NETWORK = "2026-03-01"
DISK = "2025-01-02"
RESOURCES = "2021-04-01"
VMS = "Microsoft.Compute/virtualMachines"
# In the order they can be deleted.
KINDS = (
    (VMS, COMPUTE),
    ("Microsoft.Network/networkInterfaces", NETWORK),
    ("Microsoft.Network/publicIPAddresses", NETWORK),
    ("Microsoft.Compute/disks", DISK),
)

SETTINGS = {
    "AZURE_SUBSCRIPTION": r"[0-9a-fA-F-]{36}",
    "AZURE_GROUP": r"[\w.()-]{1,90}",
    "AZURE_REGION": r"[a-z0-9]+",
    "AZURE_VM_SIZE": r"\w+",
    "AZURE_SUBNET_ID": r"/subscriptions/[\w-]+/resourceGroups/[\w.()-]+/providers/Microsoft\.Network/virtualNetworks/[\w.-]+/subnets/[\w.-]+",
    "AZURE_IMAGE": r"Canonical:[\w.-]+:[\w.-]+:[0-9.]+",
    "GITHUB_REPO": r"[\w.-]+/[\w.-]+",
}

MAX_ANSWER = 16 << 20
GITHUB_WAIT = 30  # seconds that the clean-up gives GitHub before it deletes the VM
SCRIPT_HEAD = "#!/bin/bash\n# agentsmith release VM: scripts/release-vm/boot.sh\n"

clock = time.time
sleep = time.sleep


class Fail(Exception):
    """A failure whose text is safe to print."""


class HTTPFail(Fail):
    def __init__(self, what, status, code=""):
        self.status = status
        super().__init__(f"{what}: " + (f"HTTP {status} {code}".strip() if status else "no answer"))


class Intruder(Fail):
    """A runner that is not ours has the job, or can get it."""


def taken_by_another(job):
    who = f"{job.get('runner_name')!r}, runner {job.get('runner_id')}"
    ours = NAME.fullmatch(str(job.get("runner_name")))
    unless = " (unless that is the VM of an earlier command for this run, by name and number)" if ours else ""
    return Intruder(f"ANOTHER RUNNER TOOK THE JOB {job.get('name')}: {who}{unless}. All that the job could read counts as exposed. Stop the release")


class Stopped(BaseException):
    """A signal asked this process to end."""


def say(text):
    """Prints, and never raises: a closed terminal, or a pipe that nobody reads
    any more, must not keep anything from being deleted."""
    for stream in (sys.stdout, sys.stderr):
        try:
            print(text, file=stream, flush=True)
            return
        except (OSError, ValueError):
            pass


def reason(error):
    """What can be printed of any exception: the text of others than ours could
    hold what was sent."""
    if isinstance(error, Fail):
        return str(error)
    line = error.__traceback__
    while line.tb_next:
        line = line.tb_next
    return f"{type(error).__name__} at line {line.tb_lineno}"


def minutes(seconds):
    return math.ceil(max(seconds, 0) / 60)


# --- HTTP ---


class NoRedirect(urllib.request.HTTPRedirectHandler):
    """urllib would send the Authorization header on to the new address."""

    def redirect_request(self, *_):
        return None


OPENER = urllib.request.build_opener(NoRedirect)


def read_in_time(answer):
    """The whole answer. The timeout of a request is for each piece of it, so
    one that comes in drops needs another."""
    data, end = b"", time.monotonic() + 120
    while True:
        piece = answer.read1(1 << 16)
        if not piece:
            break
        data += piece
        if len(data) > MAX_ANSWER or time.monotonic() > end:
            raise OSError("too long")
    if answer.length:
        raise OSError("cut off")
    return data


def http_call(what, method, url, bearer=None, body=None, headers=None, want_link=False):
    """Sends one request and returns the answer's bytes, or raises HTTPFail.
    With want_link the answer is the address that it redirects to."""
    request = urllib.request.Request(url, method=method, headers=headers or {})
    request.add_header("User-Agent", "agentsmith-release-vm")
    if bearer:
        request.add_header("Authorization", "Bearer " + bearer)
    if body is not None:
        request.data = json.dumps(body).encode()
        request.add_header("Content-Type", "application/json")
    try:
        with OPENER.open(request, timeout=60) as answer:
            data = read_in_time(answer)
    except urllib.error.HTTPError as e:
        if want_link and e.code == 302:
            return e.headers.get("Location") or ""
        code = ""
        try:
            code = str(json.loads(read_in_time(e))["error"]["code"])
        except (OSError, ValueError, KeyError, TypeError, http.client.HTTPException):
            pass
        # Only Azure's own short codes: nothing that could repeat what was sent.
        raise HTTPFail(what, e.code, code if re.fullmatch(r"[A-Za-z]{1,60}", code) else "") from None
    except (OSError, ValueError, http.client.HTTPException):
        raise HTTPFail(what, 0) from None
    return "" if want_link else data


def http_json(what, method, *args, **more):
    """http_call, decoded. A read is tried three times."""
    for left in (2, 1, 0):
        try:
            data = http_call(what, method, *args, **more)
            return json.loads(data) if data else {}
        except HTTPFail as e:
            if method != "GET" or not left or (0 < e.status < 500 and e.status != 429):
                raise
        except ValueError:
            if method != "GET" or not left:
                raise HTTPFail(what, 0) from None
        sleep(5)


# --- Azure ---

Resource = collections.namedtuple("Resource", "id kind name tags fixed")


def tag(tags, name):
    # Azure ignores the case of tag names, and may change it.
    return next((v for k, v in (tags or {}).items() if k.lower() == name.lower()), "")


def owner(resource):
    """The VM that a resource was made for, or "" when it is not ours."""
    vm = tag(resource.tags, VM_TAG)
    return vm if NAME.fullmatch(vm) else ""


def expires(resource):
    """When the life of one of ours ends, or 0 when its tag doesn't say."""
    try:
        end = datetime.datetime.strptime(tag(resource.tags, EXPIRES_TAG), "%Y-%m-%dT%H:%M:%SZ")
    except ValueError:
        return 0
    return end.replace(tzinfo=datetime.timezone.utc).timestamp()


def created(resource):
    end = expires(resource)
    return end and end - LIFE[owner(resource).split("-")[1]]


class Azure:
    def __init__(self, config):
        self.config = config
        self.group = f"/subscriptions/{config['AZURE_SUBSCRIPTION']}/resourceGroups/{config['AZURE_GROUP']}"
        self.token = ""
        self.fixed = None

    def login(self):
        """A short-lived token from `az`, over a pipe."""
        command = ["az", "account", "get-access-token", "--subscription", self.config["AZURE_SUBSCRIPTION"]]
        command += ["--resource", ARM + "/", "--query", "accessToken", "--output", "tsv"]
        quiet = dict(os.environ, AZURE_LOGGING_ENABLE_LOG_FILE="false")
        try:
            # In a session of its own: Ctrl-C and a closed terminal are for this
            # process, which may need the token to clean up.
            done = subprocess.run(command, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=120, env=quiet, start_new_session=True)
        except (OSError, subprocess.SubprocessError):
            raise Fail("az did not run") from None
        self.token = done.stdout.strip()
        if done.returncode or not self.token:
            raise Fail("az gave no access: log in with `az login`")

    def call(self, what, method, path, version, query="", **more):
        url = path if path.startswith(ARM + "/") else f"{ARM}{path}?api-version={version}{query}"
        if not self.token:
            self.login()
        try:
            return http_json(what, method, url, bearer=self.token, **more)
        except HTTPFail as e:
            if e.status != 401:
                raise
        self.login()  # it has expired
        return http_json(what, method, url, bearer=self.token, **more)

    def pages(self, what, path, version):
        found = []
        for _ in range(100):
            page = self.call(what, "GET", path, version)
            if not isinstance(page.get("value"), list):
                raise HTTPFail(what, 0)
            found += page["value"]
            path = page.get("nextLink")
            if not path:
                return found
            if not path.startswith(ARM + "/"):  # the token goes with it
                break
        raise Fail(f"{what}: the list does not end")

    def check_group(self):
        """Refuses any group that isn't tagged as the release group."""
        group = self.call("reading the resource group", "GET", self.group, RESOURCES)
        if tag(group.get("tags"), ROLE_TAG) != ROLE:
            raise Fail(f"the resource group is not tagged {ROLE_TAG}={ROLE}: refusing to touch it")

    def network(self):
        """The ids of the fixed network parts."""
        if self.fixed is None:
            subnet_id = self.config["AZURE_SUBNET_ID"]
            subnet = self.call("reading the subnet", "GET", subnet_id, NETWORK)
            security = ((subnet.get("properties") or {}).get("networkSecurityGroup") or {}).get("id") or ""
            self.fixed = (subnet_id.rsplit("/subnets/", 1)[0].lower(), security.lower())
        return self.fixed

    def check_network(self):
        """Refuses a subnet that lets anything in. Azure's default rules, which
        come last, let in the machines of the same network."""
        security = self.network()[1]
        if not security:
            raise Fail("the subnet has no network security group")
        group = self.call("reading the network security group", "GET", security, NETWORK)
        rules = [r.get("properties") or {} for r in (group.get("properties") or {}).get("securityRules") or []]
        inbound = [r for r in rules if r.get("direction") == "Inbound"]
        everything = ("protocol", "sourceAddressPrefix", "sourcePortRange", "destinationAddressPrefix", "destinationPortRange")
        if any(r.get("access") != "Deny" for r in inbound) or not any(all(r.get(k) == "*" for k in everything) for r in inbound):
            raise Fail("the network security group must deny all inbound traffic and allow none")

    def inventory(self):
        """Everything in the resource group. Raises when any part of it can't be read."""
        fixed = self.network()
        found = []
        for kind, version in KINDS:
            # The group's own list, read below, can be minutes behind.
            for r in self.pages(f"listing {kind}", f"{self.group}/providers/{kind}", version):
                found.append((kind, r))
        known = {kind.lower() for kind, _ in KINDS}
        for r in self.pages("listing the resource group", f"{self.group}/resources", RESOURCES):
            if str(r.get("type")).lower() not in known:
                found.append((str(r.get("type")), r))
        if any(not r.get("id") or not r.get("name") for _, r in found):
            raise Fail("Azure listed a resource without its name")
        return [Resource(r["id"], kind, r["name"], r.get("tags") or {}, r["id"].lower() in fixed) for kind, r in found]

    def vm_path(self, name):
        return f"{self.group}/providers/{VMS}/{name}"

    def create(self, name, script, end, probe):
        config = self.config
        tags = {VM_TAG: name, EXPIRES_TAG: end}
        publisher, offer, sku, version = config["AZURE_IMAGE"].split(":")
        address = {
            "name": name + "-ip",
            "tags": tags,
            "sku": {"name": "Standard", "tier": "Regional"},
            # For outbound traffic only: the subnet lets nothing in.
            "properties": {"deleteOption": "Delete", "publicIPAllocationMethod": "Static"},
        }
        interface = {
            "name": name + "-nic",
            "tags": tags,
            "properties": {
                "primary": True,
                "deleteOption": "Delete",
                "ipConfigurations": [
                    {
                        "name": "ip",
                        "properties": {
                            "primary": True,
                            "subnet": {"id": config["AZURE_SUBNET_ID"]},
                            "publicIPAddressConfiguration": address,
                        },
                    }
                ],
            },
        }
        admin = "releaseadmin"  # Azure wants one. Nobody can sign in as it.
        body = {
            "location": config["AZURE_REGION"],
            "tags": tags,
            "properties": {
                "hardwareProfile": {"vmSize": config["AZURE_VM_SIZE"]},
                "storageProfile": {
                    "imageReference": {"publisher": publisher, "offer": offer, "sku": sku, "version": version},
                    "osDisk": {
                        "name": name + "-os",
                        "createOption": "FromImage",
                        "deleteOption": "Delete",
                        "managedDisk": {"storageAccountType": "StandardSSD_LRS"},
                    },
                },
                "osProfile": {
                    "computerName": name,
                    "adminUsername": admin,
                    "customData": base64.b64encode(script.encode()).decode(),
                    "allowExtensionOperations": False,
                    "linuxConfiguration": {
                        "provisionVMAgent": False,
                        "disablePasswordAuthentication": True,
                        "ssh": {"publicKeys": [{"path": f"/home/{admin}/.ssh/authorized_keys", "keyData": public_key()}]},
                    },
                },
                "networkProfile": {"networkApiVersion": NIC_IN_VM, "networkInterfaceConfigurations": [interface]},
                # Without a runner the VM reports over the serial console. With one
                # there is no console log.
                "diagnosticsProfile": {"bootDiagnostics": {"enabled": probe}},
            },
        }
        # Only ever create: never change a VM that is there already.
        self.call("creating the VM", "PUT", self.vm_path(name), COMPUTE, body=body, headers={"If-None-Match": "*"})

    def tag_disk(self, name):
        """The VM's request can't tag the disk. An orphan has to be ours to be
        swept, so this gives it the tags; until then it goes with its VM."""
        path = f"{self.group}/providers/Microsoft.Compute/disks/{name}-os"
        end = clock() + 5 * 60
        while True:
            try:
                tags = self.call("reading the disk", "GET", path, DISK).get("tags") or {}
                if tag(tags, VM_TAG) == name:
                    return
                want = {t: tag(self.call("reading the VM", "GET", self.vm_path(name), COMPUTE).get("tags"), t) for t in (VM_TAG, EXPIRES_TAG)}
                self.call("tagging the disk", "PATCH", path, DISK, body={"tags": dict(tags, **want)})
            except HTTPFail as e:
                if clock() >= end:
                    raise
                if e.status not in (0, 404, 409, 429) and e.status < 500:
                    raise
            sleep(POLL)

    def give_link(self, name, link):
        """Puts a link in the VM's user data, which the VM can read."""
        body = {"properties": {"userData": base64.b64encode(link.encode()).decode()}}
        self.call("passing the download link", "PATCH", self.vm_path(name), COMPUTE, body=body)

    def state(self, name):
        """"running", "stopped", "failed" or "gone"."""
        try:
            vm = self.call("reading the VM", "GET", self.vm_path(name), COMPUTE, "&$expand=instanceView")
        except HTTPFail as e:
            if e.status == 404:
                return "gone"
            raise
        properties = vm.get("properties") or {}
        if properties.get("provisioningState") in ("Failed", "Canceled"):
            return "failed"
        codes = [s.get("code") for s in (properties.get("instanceView") or {}).get("statuses") or []]
        return "stopped" if {"PowerState/stopped", "PowerState/deallocated"} & set(codes) else "running"

    def delete_vm(self, name):
        """Deletes a VM without the lists, for when one of them can't be read."""
        path = self.vm_path(name)
        if tag(self.call("reading the VM", "GET", path, COMPUTE).get("tags"), VM_TAG) == name:
            self.call(f"deleting {name}", "DELETE", path, COMPUTE)

    def purge(self, mine, limit, settled=2, vm=None):
        """Deletes what mine() picks and has our tag, and reads the lists until
        they show nothing that mine() picks `settled` times in a row. Returns
        what is left at the end, or None when that could not be read. vm is a
        VM to delete first, and even then. Nothing in here may raise."""
        end, clear, last, last_vm, stuck, left = clock() + limit, 0, "", "", 0, None
        while True:
            if left is None and vm:
                try:
                    self.delete_vm(vm)
                except Exception as e:
                    if getattr(e, "status", 0) != 404:
                        last_vm = note(e, last_vm)
            left = None
            try:
                left = [r for r in self.inventory() if mine(r)]
            except Exception as e:
                last = note(e, last)
            clear = clear + 1 if left == [] else 0
            if clear == settled:
                return []
            # What has no tag of ours can only go by itself, soon after its VM.
            stuck = (stuck or clock()) if left and not any(map(owner, left)) else 0
            if stuck and clock() - stuck >= 2 * MINUTE:
                return left
            # A VM holds the rest, which goes with it.
            vms = [r for r in left or [] if r.kind == VMS]
            for r in vms or left or []:
                version = dict(KINDS).get(r.kind)
                try:
                    # Only the four kinds that `run` makes; owner() has seen the tag.
                    if version and owner(r):
                        self.call(f"deleting {r.name}", "DELETE", r.id, version)
                except Exception as e:  # `az` can fail here too, when the token has expired
                    if getattr(e, "status", 0) != 404:
                        last = note(e, last)
            if clock() >= end:
                return left
            sleep(POLL)

    def console(self, name):
        """What the VM wrote to its serial console. Probes only."""
        found = self.call("asking for the console log", "POST", self.vm_path(name) + "/retrieveBootDiagnosticsData", COMPUTE)
        url = str(found.get("serialConsoleLogBlobUri"))
        if not url.startswith("https://"):
            raise Fail("there is no console log")
        return http_call("reading the console log", "GET", url).decode(errors="replace")

    def answers(self, name):
        """All that Azure answers about a VM, as text."""
        return "".join(
            json.dumps(self.call("reading the VM", "GET", self.vm_path(name), COMPUTE, query))
            for query in ("", "&$expand=instanceView", "&$expand=userData")
        )


def note(error, last):
    text = reason(error)
    if text != last:
        say(f"{text} (trying again)")
    return text


def public_key():
    """A new key whose private half is deleted here: Azure wants one when
    passwords are off, and nobody is to sign in."""
    with tempfile.TemporaryDirectory() as directory:
        file = os.path.join(directory, "key")
        try:
            subprocess.run(["ssh-keygen", "-q", "-t", "rsa", "-b", "2048", "-N", "", "-C", "", "-f", file], check=True, stdin=subprocess.DEVNULL, capture_output=True, timeout=60)
            with open(file + ".pub") as f:
                return f.read().strip()
        except (OSError, subprocess.SubprocessError):
            raise Fail("ssh-keygen made no key") from None


# --- GitHub ---


class GitHub:
    def __init__(self, repo, token):
        self.repo, self.org, self.token = repo, repo.split("/")[0], token

    def call(self, what, method, path, **more):
        headers = {"Accept": "application/vnd.github+json", "X-GitHub-Api-Version": "2022-11-28"}
        return http_json(what, method, GITHUB + path, bearer=self.token, headers=headers, **more)

    def pages(self, what, path, key):
        found = []
        for number in range(1, 101):
            page = self.call(what, "GET", f"{path}{'&' if '?' in path else '?'}per_page=100&page={number}")
            if not isinstance(page.get(key), list):
                raise HTTPFail(what, 0)
            found += page[key]
            if len(found) >= page.get("total_count", 0) or not page[key]:
                return found
        raise Fail(f"{what}: the list does not end")

    def check_group(self, vms, earlier):
        """The runner group's id, when only release.yml on main can use it and
        no runner is in it. vms are the names of the VMs that we have. One
        that had an earlier job must also have its id in earlier, {role: id}."""
        found = [g for g in self.pages("reading the runner groups", f"/orgs/{self.org}/actions/runner-groups", "runner_groups") if g.get("name") == GROUP]
        if len(found) != 1:
            raise Fail(f"there is not exactly one runner group named {GROUP}")
        group, path = found[0], f"/orgs/{self.org}/actions/runner-groups/{found[0]['id']}"
        want = f"{self.repo}/{WORKFLOW}@refs/heads/main".lower()
        if group.get("restricted_to_workflows") is not True or [w.lower() for w in group.get("selected_workflows") or []] != [want]:
            raise Fail("the runner group is not limited to release.yml on main")
        repos = self.pages("reading the runner group's repositories", path + "/repositories", "repositories") if group.get("visibility") == "selected" else []
        if [str(r.get("full_name")).lower() for r in repos] != [self.repo.lower()]:
            raise Fail("the runner group is not limited to this one repository")
        if group.get("allows_public_repositories") is not True:
            raise Fail("the runner group refuses public repositories")
        runners = self.group_runners(group["id"])
        def ours(r):
            role = f"{r.get('name')}-".split("-")[1]
            return r.get("name") in vms and role in JOBS and earlier.get(role, r.get("id")) == r.get("id")

        if runners and all(map(ours, runners)):
            raise Fail("the runner group is not empty: a VM of ours is at work")
        if runners:
            raise Intruder("the runner group is not empty: an earlier run left its registration (sweep --registrations), or somebody else's runner is in it")
        return group["id"]

    def wait_until_online(self, group, runner, end):
        """Waits for our new runner. Any other one in the group ends it."""
        while clock() < end:
            self.check_alone(group, runner)
            found = self.call("reading the runner", "GET", f"/orgs/{self.org}/actions/runners/{runner}")
            if found.get("status") == "online" and not found.get("busy"):
                self.check_alone(group, runner)  # once more: the next thing is the job
                return
            sleep(POLL)
        raise Fail("the runner did not come online")

    def find_run(self, label):
        """The run that was started for label, which its name has, or None."""
        runs = self.pages("reading the runs", f"/repos/{self.repo}/actions/workflows/release.yml/runs", "workflow_runs")
        return next((r for r in runs if str(r.get("display_title")).endswith(" on " + label)), None)

    def started_run(self, label):
        last = ""
        for _ in range(12):
            try:
                found = self.find_run(label)
                if found:
                    return found["id"]
            except HTTPFail as e:
                last = note(e, last)
            sleep(POLL)
        raise Fail("the run that signs is not listed")

    def group_runners(self, group):
        return self.pages("reading the runner group's runners", f"/orgs/{self.org}/actions/runner-groups/{group}/runners", "runners")

    def check_alone(self, group, runner):
        """Our runner is the only one that can take the job. GitHub may need a
        moment to list a new one."""
        for _ in range(6):
            found = [r.get("id") for r in self.group_runners(group)]
            if found == [runner]:
                return
            if any(i != runner for i in found):
                raise Intruder("another runner is in the runner group")
            sleep(POLL)
        raise Fail("the runner group does not list the new runner")

    def check_taker(self, job, name, runner):
        """Whether our runner has the job. A name can be copied, an id can't."""
        if not job or not (job.get("runner_name") or job.get("runner_id")):
            return False
        shown = (job.get("runner_name"), job.get("runner_id"))
        if name and shown in ((name, None), (name, 0), (None, runner), ("", runner)):
            return False  # the other half may follow
        if shown != (name, runner):
            raise taken_by_another(job)
        return True

    def check_run(self, run, role, earlier, vms):
        """For signing, run is the release, and has ended well. Otherwise:
        a VM takes any waiting job with its label. So the job that is meant
        must be waiting, and no other run of the workflow may be active. No
        runner but ours may have had a job of this run: earlier has the ids of
        those that were made for the jobs before this one, {role: id}."""
        path = f"/repos/{self.repo}/actions"
        found = self.call("reading the run", "GET", f"{path}/runs/{run}")
        if (str(found.get("path")).split("@")[0], found.get("event"), found.get("head_branch")) != (WORKFLOW, "workflow_dispatch", "main"):
            raise Fail("that is not a manual run of release.yml on main")
        ended = found.get("status") == "completed"
        jobs = self.jobs(run)
        try:
            self.check_takers(jobs, earlier, vms)
        except Intruder as e:
            if ended:  # nothing is left to cancel
                raise Fail(f"{e}. The run has ended") from None
            raise
        if ended and role != "sign":
            raise Fail("that run has ended")
        if role == "sign" and (not ended or found.get("conclusion") != "success"):
            raise Fail("that run has not ended well")
        runs = self.pages("reading the runs", f"{path}/workflows/release.yml/runs", "workflow_runs")
        others = [str(r.get("id")) for r in runs if r.get("status") != "completed" and r.get("id") != run]
        if others:
            raise Fail("another run of release.yml is active: " + ", ".join(others))
        for before in earlier:
            if (jobs.get(JOBS[before][0]) or {}).get("conclusion") != "success":
                raise Fail(f"the {JOBS[before][0]} job of that run has not passed")
        job = jobs.get(JOBS[role][0])
        if role != "sign" and (not job or job.get("status") != "queued"):
            raise Fail(f"the job {JOBS[role][0]} of that run is not waiting for a runner")

    def check_takers(self, jobs, earlier, vms):
        """Raises Intruder when a runner that is not ours had one of the jobs."""
        busy, known = None, [JOBS[before][0] for before in earlier]
        for taken in jobs.values():
            # A name counts only on the job that its VM is for: the log shows it.
            meant = next((f"release-{r}-" for r in JOBS if JOBS[r][0] == taken.get("name")), None)
            name = str(taken.get("runner_name") or "")
            if meant and name.startswith(meant) and name in vms and taken.get("status") != "completed":
                busy = taken
            elif taken.get("name") not in known:
                self.check_taker(taken, None, None)
        if busy:
            raise Fail(f"a VM of ours has the job {busy.get('name')} already")
        for before, number in earlier.items():
            job = jobs.get(JOBS[before][0]) or {}
            passed, name = job.get("conclusion") == "success", str(job.get("runner_name") or "")
            ours = name.startswith(f"release-{before}-") and NAME.fullmatch(name) and job.get("runner_id") == number
            if (passed or name or job.get("runner_id")) and not ours:
                raise taken_by_another(job)

    def jobs(self, run):
        return {j.get("name"): j for j in self.pages("reading the run's jobs", f"/repos/{self.repo}/actions/runs/{run}/jobs", "jobs")}

    def check_runner_version(self):
        latest = self.call("reading the runner's releases", "GET", "/repos/actions/runner/releases/latest")
        if latest.get("tag_name") != "v" + RUNNER_VERSION:
            raise Fail(
                f"the GitHub runner {latest.get('tag_name')} is out and this file pins v{RUNNER_VERSION}, which would update itself on the VM. "
                "To raise the pin, open https://github.com/actions/runner/releases/latest, and at the top of release_vm.py set RUNNER_VERSION "
                "to its version without the v, and RUNNER_SHA256 to the SHA-256 that the page gives for actions-runner-linux-x64"
            )

    def trial_files(self, run):
        """The id of the artifact with a trial's files."""
        path = f"/repos/{self.repo}/actions/runs/{run}/artifacts"
        found = [a for a in self.pages("reading the run's artifacts", path, "artifacts") if str(a.get("name")).startswith("release-trial-") and not a.get("expired")]
        if not found:
            raise Fail("that run has no trial files, or they have expired")
        return max(found, key=lambda a: a["id"])["id"]

    def download_link(self, artifact):
        """GitHub's own link to an artifact. It works without a token, for
        minutes, so it is not printed."""
        path = f"/repos/{self.repo}/actions/artifacts/{artifact}/zip"
        link = http_call("asking for the download link", "GET", GITHUB + path, bearer=self.token, want_link=True)
        if not link.startswith("https://"):
            raise Fail("asking for the download link: GitHub gave none")
        return link

    def register(self, name, group, label):
        body = {"name": name, "runner_group_id": group, "labels": [label], "work_folder": "_work"}
        answer = self.call("registering the runner", "POST", f"/orgs/{self.org}/actions/runners/generate-jitconfig", body=body)
        config = answer.get("encoded_jit_config")
        runner = (answer.get("runner") or {}).get("id")
        # It goes between quotes in a shell script.
        if not isinstance(config, str) or not re.fullmatch(r"[A-Za-z0-9+/=_-]+", config) or not isinstance(runner, int):
            raise Fail("registering the runner: GitHub gave no usable config")
        return config, runner

    def forget(self, mine):
        """Removes the registrations that mine() picks by name. Returns the
        names left: GitHub refuses while it thinks that a job is running."""
        left = []
        for runner in self.pages("reading the runners", f"/orgs/{self.org}/actions/runners", "runners"):
            name = str(runner.get("name"))
            if NAME.fullmatch(name) and mine(name):
                try:
                    self.call("removing the registration", "DELETE", f"/orgs/{self.org}/actions/runners/{runner['id']}")
                except HTTPFail as e:
                    if e.status != 404:
                        left.append(name)
        return left


# --- Commands ---


def read_script(name):
    with open(os.path.join(os.path.dirname(os.path.abspath(__file__)), name)) as f:
        return f.read()


def upgrade_script(sums, power_off):
    values = f"POWER_OFF_AT={int(power_off)}\nFROM={UPGRADE_FROM}\nSUMS_SHA256={sums}\n"
    return f"{SCRIPT_HEAD}{values}{read_script('boot.sh')}\n{read_script('upgrade.sh')}\nupgrade_main\n"


def boot_script(mode, secret, power_off):
    functions = read_script("boot.sh")
    # How the script begins in every copy that Azure keeps encoded. 60
    # characters, so that it is found in base64 with lines of 64 or 76 too.
    sent_as = base64.b64encode(SCRIPT_HEAD.encode()[:45]).decode()
    values = {
        "MODE": mode,
        "POWER_OFF_AT": int(power_off),
        "RUNNER_VERSION": RUNNER_VERSION,
        "RUNNER_SHA256": RUNNER_SHA256,
        # In two parts: written out, the script would find itself.
        "SENT_AS": f"{sent_as[:8]}''{sent_as[8:]}",
    }
    lines = "".join(f"{k}={v}\n" for k, v in values.items())
    return f"{SCRIPT_HEAD}{lines}{functions}\nSECRET='{secret}'\nmain\n", sent_as


def forms(text):
    """How text looks inside base64, at each of the three alignments, each in
    two halves: a line break in the base64 can only be in one of them. True
    for a text whose base64 is shorter than a line."""
    out = []
    for shift in range(3):
        encoded = base64.b64encode(b"\0" * shift + text.encode()).decode()
        whole = encoded[(shift * 8 + 5) // 6 : (shift + len(text)) * 8 // 6]
        out += [whole[: len(whole) // 2], whole[len(whole) // 2 :]]
    return out


def cancel(repo, run):
    """Cancels the run, with the login of `gh`: the token for the runners can't."""
    command = ["gh", "api", "--silent", "-X", "POST", f"/repos/{repo}/actions/runs/{run}/cancel"]
    # First, so that a signal can't take it away.
    say(f"cancelling run {run}. If GitHub's answer does not follow here: " + " ".join(command))
    try:
        subprocess.run(command, check=True, stdin=subprocess.DEVNULL, capture_output=True, timeout=30, start_new_session=True)
        say(f"asked GitHub to cancel run {run}. Check that it ended")
    except (OSError, subprocess.SubprocessError):
        say(f"RUN {run} IS NOT CANCELLED. Do it now: " + " ".join(command))


def start_signing(repo, args, label):
    """Starts the run that signs, with the login of `gh`."""
    command = ["gh", "api", "--silent", "-X", "POST", f"/repos/{repo}/actions/workflows/release.yml/dispatches", "-f", "ref=main"]
    inputs = {"release_tag": args.tag, "release_commit": args.commit, "sign_checksums": args.checksums, "sign_runner": label}
    for name, value in inputs.items():
        command += ["-f", f"inputs[{name}]={value}"]
    try:
        subprocess.run(command, check=True, stdin=subprocess.DEVNULL, capture_output=True, timeout=30, start_new_session=True)
    except (OSError, subprocess.SubprocessError):
        raise Fail("starting the run that signs: `gh` failed") from None
    say(f"started the run that signs {args.tag}")


def end_signing(github, label):
    """Cancels the run that signs, also when we never saw it in the list: its
    job has the release key and must not wait for a runner. Does not raise."""
    last = ""
    for _ in range(18):
        try:
            found = github.find_run(label)
            if found and found.get("status") == "completed":
                say("the run that signs has ended")
                return
            if found:
                cancel(github.repo, found["id"])
        except Exception as e:
            last = note(e, last)
        sleep(POLL)
    say(f'THE RUN THAT SIGNS MAY BE WAITING FOR A RUNNER. Look for "on {label}" at https://github.com/{github.repo}/actions and cancel it NOW')


def wait_for_job(azure, github, name, group, runner, run, role, start, end):
    """Returns the finished job, or None with the reason printed. Raises
    Intruder when another runner has the job, or could still get it."""
    last, taken = "", False
    while clock() < end:
        try:
            jobs = github.jobs(run)
            job = jobs.get(JOBS[role][0])
            for later in list(JOBS)[list(JOBS).index(role) + 1 :]:  # none may start before its own VM is there
                github.check_taker(jobs.get(JOBS[later][0]), None, None)
            mine = github.check_taker(job, name, runner)
            # Also while our runner is at work: another could wait for the next job.
            try:
                others = any(r.get("id") != runner for r in github.group_runners(group))
            except HTTPFail as e:  # must not hide that the job has ended
                others, last = False, note(e, last)
            if others:
                raise Intruder("another runner is in the runner group")
            if mine:
                if not taken:
                    say(f"the job {JOBS[role][0]} runs on {name}, runner {runner}")
                taken = True
                if job.get("status") == "completed":
                    return job
            state = azure.state(name)
            if state != "running":
                # GitHub can be a little behind the VM.
                end = min(end, clock() + (120 if taken else 30))
                last = note(Fail(f"the VM is {state}"), last)
            elif not taken and clock() >= start + IDLE and not github.forget(lambda n: n == name):
                say("no job came")
                return None
        except HTTPFail as e:
            last = note(e, last)
        sleep(POLL)
    say("the job did not finish" if taken else "the VM took no job of this run")
    return None


PROBE_OK, UPGRADE_OK = "release-vm: probe ok", "release-vm: upgrade ok"


def wait_for_report(azure, name, end, good, meanwhile=None):
    """The VM's console log once it is off, or once its time is up. Prints
    what the VM reported. good is the last line of a VM that did well."""
    log, last, turn = "", "", 0
    while clock() < end:
        try:
            if azure.state(name) != "running":
                break
            if meanwhile and turn % 6 == 0:  # each minute
                meanwhile()
            turn += 1
        except HTTPFail as e:
            last = note(e, last)
        sleep(POLL)
    else:
        say("the VM did not power itself off")
    for _ in range(12):  # the log is copied out every minute or so
        try:
            log = azure.console(name)
        except Fail as e:
            last = note(e, last)
        if good in log or "release-vm: failed" in log:
            break
        sleep(POLL)
    # The console holds each line twice: from the script, and from cloud-init.
    lines = [line.split("release-vm: ", 1)[1].strip() for line in log.splitlines() if "release-vm: " in line]
    for line in dict.fromkeys(lines):
        say("  VM: " + line)
    return log


def wait_for_probe(azure, name, end, needles):
    """Whether the VM reported that all is well, and Azure shows no marker."""
    log = wait_for_report(azure, name, end, PROBE_OK)
    shown = log + azure.answers(name)
    if any(n in shown for n in needles):
        say("THE MARKER IS READABLE in the VM's console log or in what Azure answers about the VM")
        return False
    say("the marker is neither in the console log nor in what Azure answers about the VM")
    return PROBE_OK in log


def wait_for_upgrade(azure, github, name, end, artifact):
    """Whether the VM reported a good upgrade. The link lasts for minutes, and
    the VM needs it at a time that this can't know: so it gets a new one."""
    log = wait_for_report(azure, name, end, UPGRADE_OK, lambda: azure.give_link(name, github.download_link(artifact)))
    return UPGRADE_OK in log


def run(config, args):
    role = "probe" if args.probe else "upgrade" if args.upgrade else args.role
    if [bool(args.role), args.probe, args.upgrade].count(True) != 1:
        raise Fail("run needs one of: build, publish, sign, --probe, --upgrade")
    if not args.probe and not args.run:
        raise Fail("run needs --run RUN_ID")
    if args.upgrade and not re.fullmatch(r"[0-9a-f]{64}", args.checksums or ""):
        raise Fail("--upgrade needs --checksums, the SHA-256 of checksums.txt in the trial's log")
    reader = github = None  # github only when a runner is registered
    if args.upgrade:
        reader = GitHub(config["GITHUB_REPO"], read_token(args.token_fd))
    elif not args.probe:
        github = GitHub(config["GITHUB_REPO"], read_token(args.token_fd))
    signs = (args.tag, args.commit, args.checksums)
    if role == "sign" and not all(re.fullmatch(p, v or "") for p, v in zip((r"v[0-9A-Za-z.-]+", r"[0-9a-f]{40}", r"[0-9a-f]{64}"), signs)):
        raise Fail("sign needs --tag, --commit with the full SHA, and --checksums, the SHA-256 of checksums.txt in the log of the release job")
    if role != "sign" and any(signs[:2]) or args.checksums and role not in ("sign", "upgrade"):
        raise Fail("--tag and --commit go with sign, --checksums with sign and --upgrade")
    earlier = {"build": args.tested_by, "publish": args.built_by}
    earlier = {before: number for before, number in earlier.items() if number is not None}
    if list(earlier) != {"publish": ["build"], "sign": ["build", "publish"]}.get(role, []) or not all(earlier.values()):
        raise Fail("--tested-by, the runner number that `run build` printed, goes with publish and sign. --built-by, the one that `run publish` printed, goes with sign")
    azure = Azure(config)
    azure.check_group()
    azure.check_network()
    vms = [r for r in azure.inventory() if r.kind == VMS]
    if len(vms) >= MAX_VMS:
        raise Fail(f"there are {len(vms)} VMs already, and {MAX_VMS} is the limit")
    if github:
        github.check_runner_version()
        names = {r.name for r in vms}
        try:
            ended = False
            github.check_run(args.run, role, earlier, names)
            ended = role == "sign"  # so there is nothing to cancel
            group = github.check_group(names, earlier)
        except Intruder as e:
            say(reason(e))
            if not ended:
                cancel(config["GITHUB_REPO"], args.run)
            return 1
    if reader:
        artifact = reader.trial_files(args.run)
        reader.download_link(artifact)  # it may read it

    name, one_run = f"release-{role}-{secrets.token_hex(6)}", secrets.token_hex(8)
    watched, started = None if role == "sign" else args.run, False  # the run whose job our runner is for
    ok, sent, taken = False, 0, False
    # Two layers: a signal raises once at most (stop), but can do so anywhere,
    # also between the end of the inner one and settle().
    try:
        try:
            if github:
                secret, runner = github.register(name, group, JOBS[role][1] + (one_run if role == "sign" else ""))
                github.check_alone(group, runner)
            elif reader:
                secret = ""
            else:
                secret = "release-vm-probe-" + secrets.token_hex(16)
            sent = clock()
            off = sent + LIFE[role] - POWER_OFF
            if reader:
                script = upgrade_script(args.checksums, off)
            else:
                script, sent_as = boot_script("run" if github else "probe", secret, off)
            if args.probe:
                say("the marker, plain and as it can look inside base64. Look for each of these:")
                needles = [secret, *forms(secret), sent_as]
                for needle in needles:
                    say("  " + needle)
            del secret
            end = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(sent + LIFE[role]))
            say(f"creating {name}, which ends by {end}")
            azure.create(name, script, end, probe=not github)
            del script
            azure.tag_disk(name)
            if len([r for r in azure.inventory() if r.kind == VMS]) > MAX_VMS:
                raise Fail(f"another VM was made at the same time, and {MAX_VMS} is the limit")
            if github:
                ready = sent
                if role == "sign":
                    github.wait_until_online(group, runner, sent + ONLINE)
                    started = True  # also when it fails: GitHub may have taken it
                    start_signing(config["GITHUB_REPO"], args, one_run)
                    watched, ready = github.started_run(one_run), clock()
                    say(f"it is run {watched}")
                job = wait_for_job(azure, github, name, group, runner, watched, role, ready, sent + LIFE[role] - DELETE)
                taken = bool(job)
                ok = taken and job.get("conclusion") == "success"
                if job:
                    say(f"the job ended: {job.get('conclusion')}")
            elif reader:
                ok = wait_for_upgrade(azure, reader, name, sent + LIFE[role] - DELETE, artifact)
            else:
                ok = wait_for_probe(azure, name, sent + LIFE[role] - DELETE, needles)
        except Stopped:
            say("stopped by a signal")
        except Intruder as e:
            say(reason(e))
            if role != "sign":  # that one follows below
                cancel(config["GITHUB_REPO"], watched)
        except Exception as e:
            say(reason(e))
        finally:
            settle()
    except Stopped:
        say("stopped by a signal")
    finally:
        try:
            if started and not taken:
                end_signing(github, one_run)
        finally:
            clean = clean_up(azure, github, name, sent, taken)
    return 0 if ok and clean else 1


def try_to_forget(github, name):
    """Names still registered, as far as known. Does not raise."""
    try:
        return github.forget(lambda n: n == name)
    except Exception as e:
        say(reason(e))
        return [name]


def clean_up(azure, github, name, sent, taken):
    """Nothing in here may raise before purge() has ended."""
    if github and not taken:  # so that no job starts on a VM that is about to go
        # Beside the rest, so that a slow GitHub can't hold up the deletion.
        first = threading.Thread(target=try_to_forget, args=(github, name), daemon=True)
        try:
            first.start()
            first.join(GITHUB_WAIT)
        except RuntimeError as e:
            say(reason(e))
    left = []
    if sent:
        say(f"deleting {name}")
        # By name too: the disk has no tag until tag_disk() has run.
        parts = {name, *(name + end for end in ("-nic", "-ip", "-os"))}
        # A minute of empty lists: Azure can still be busy with a request that
        # got no answer.
        left = azure.purge(lambda r: owner(r) == name or r.name.lower() in parts, 20 * 60, settled=6, vm=name)
        say(f"VM-minutes used: {minutes(clock() - sent)}")
    if left is None:
        say("NOT KNOWN TO BE GONE: the resource group could not be read. Run sweep")
    for r in left or []:
        if owner(r):
            say(f"STILL THERE: {r.kind} {r.name}. Run sweep")
        else:
            say(f"STILL THERE: {r.kind} {r.name}. It has no tag of ours, so sweep leaves it too. Delete it by hand")
    registered = []
    for _ in range(30 if github else 0):
        registered = try_to_forget(github, name)
        if not registered:
            break
        sleep(POLL)
    if registered:
        say(f"STILL REGISTERED: {name}. Run sweep --registrations")
    if left == [] and not registered:
        say("all of it is gone")
    return left == [] and not registered


def report(resources):
    """Prints what is in the group. True when only the fixed network is."""
    for r in resources:
        if r.fixed:
            say(f"fixed    {r.kind} {r.name}")
        elif owner(r):
            say(f"release  {r.kind} {r.name}, expires {tag(r.tags, EXPIRES_TAG) or 'unknown'}")
        else:
            say(f"foreign  {r.kind} {r.name}")
    extra = [r for r in resources if not r.fixed]
    say("nothing but the fixed network" if not extra else f"{len(extra)} besides the fixed network")
    return not extra


def sweep(config, args):
    github = GitHub(config["GITHUB_REPO"], read_token(args.token_fd)) if args.registrations else None
    azure = Azure(config)
    azure.check_group()
    old = {}

    def mine(r):
        if r.fixed or not owner(r):
            return False
        if args.older_than is None:
            old_enough = expires(r) <= clock()
        else:
            old_enough = created(r) <= clock() - args.older_than * MINUTE
        if not (args.all or old_enough):
            return False
        if r.kind == VMS:
            old[r.name] = created(r)
        return True

    left = azure.purge(mine, 20 * 60)
    for name, start in sorted(old.items()):
        say(f"VM-minutes used by {name}: " + (f"at most {minutes(clock() - start)}" if start else "unknown"))
    resources = azure.inventory()
    clean = report(resources) and left == []
    if github:
        alive = {owner(r) for r in resources}
        registered = github.forget(lambda n: n not in alive)
        for name in registered:
            say(f"STILL REGISTERED: {name}")
        clean = clean and not registered
    return 0 if clean else 1


def status(config, _):
    azure = Azure(config)
    azure.check_group()
    return 0 if report(azure.inventory()) else 1


# --- Start ---


def read_config(path):
    config = {}
    try:
        with open(path) as f:
            lines = f.read().splitlines()
    except (OSError, ValueError):
        raise Fail("the settings file can't be read") from None
    for line in lines:
        key, _, value = line.partition("=")
        if line.strip() and not line.startswith("#"):
            config[key.strip()] = value.strip()
    for key, pattern in SETTINGS.items():
        if not re.fullmatch(pattern, config.get(key, ""), re.ASCII):
            raise Fail(f"the settings file has no usable {key}")
    return config


def read_token(descriptor):
    if descriptor == 0 and sys.stdin.isatty():
        token = getpass.getpass("GitHub token: ")
    else:
        try:
            with os.fdopen(descriptor, closefd=False) as f:
                token = f.read()
        except (OSError, ValueError):
            raise Fail("the token can't be read") from None
    token = token.strip()
    if not re.fullmatch(r"[A-Za-z0-9_]+", token):
        raise Fail("no usable token came on the descriptor")
    return token


SIGNALS = (signal.SIGINT, signal.SIGTERM, signal.SIGHUP, signal.SIGQUIT)
stopping = False


def settle():
    """From here on no signal of SIGNALS ends the clean-up, and neither does
    Ctrl-Z hold it. `kill -9` still ends it, and `sweep` is for that."""
    global stopping
    stopping = True
    signal.signal(signal.SIGTSTP, signal.SIG_IGN)


def stop(*_):
    """Raises for the first signal only, so that no later one can interrupt what
    the first one started."""
    global stopping
    if not stopping:
        stopping = True
        raise Stopped()


def main(argv=None):
    parser = argparse.ArgumentParser(description="One Azure VM for one release job. See the top of this file.")
    parser.add_argument("--config", required=True, help="settings, like example.env")
    commands = parser.add_subparsers(dest="command", required=True)
    one = commands.add_parser("run", help="make a VM for one waiting job, and delete it afterwards")
    one.add_argument("role", nargs="?", choices=list(JOBS))
    one.add_argument("--run", type=int, metavar="RUN_ID", help="the run of release.yml whose job is waiting; with sign, the finished run of the release; with --upgrade, the trial")
    one.add_argument("--tested-by", type=int, metavar="NUMBER", help="with publish and sign: the runner number that `run build` printed for this run")
    one.add_argument("--built-by", type=int, metavar="NUMBER", help="with sign: the runner number that `run publish` printed for this run")
    one.add_argument("--probe", action="store_true", help="send a harmless marker, and start no runner")
    one.add_argument("--upgrade", action="store_true", help=f"test the upgrade from {UPGRADE_FROM} to the files of the trial --run, without a runner")
    one.add_argument("--checksums", metavar="SHA256", help="of checksums.txt: with --upgrade from the trial's log, with sign from the log of the release job")
    one.add_argument("--tag", help="with sign: the release")
    one.add_argument("--commit", metavar="SHA", help="with sign: its full commit SHA")
    many = commands.add_parser("sweep", help="delete what an earlier run left")
    many.add_argument("--older-than", type=int, metavar="MINUTES", help="by age; without this, what is past its expiry time")
    many.add_argument("--all", action="store_true", help="whatever its age, running jobs included")
    many.add_argument("--registrations", action="store_true", help="also remove runners without a VM from GitHub; needs the token")
    for p in (one, many):
        p.add_argument("--token-fd", type=int, default=0, metavar="N", help="read the GitHub token from this descriptor (default: standard input)")
    commands.add_parser("status", help="list what is in the resource group")
    args = parser.parse_args(argv)

    os.umask(0o077)
    os.environ.pop("SSLKEYLOGFILE", None)  # Python would write the TLS keys there
    resource.setrlimit(resource.RLIMIT_CORE, (0, 0))  # a core file would hold the secrets
    signal.signal(signal.SIGTTOU, signal.SIG_IGN)  # printing from the background must not stop it
    for number in SIGNALS:
        signal.signal(number, stop)
    try:
        return {"run": run, "sweep": sweep, "status": status}[args.command](read_config(args.config), args)
    except Stopped:
        say("release_vm: stopped by a signal")
    except Exception as e:
        say("release_vm: " + reason(e))
    return 1


if __name__ == "__main__":
    sys.exit(main())
