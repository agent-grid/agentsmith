"""Private local image QA. See docs/cloud-image.md before use."""

from contextlib import ExitStack
import io
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import sys
import tarfile
import tempfile
import time


class Refusal(Exception):
    """Only fixed diagnostics may reach the console."""


# The tool image is the same pinned Linux builder as the production Dockerfile.
# It runs only in disposable namespaces. No provider keys or host settings enter.
TOOLS = "golang:1.27.4@sha256:6c84d962396dfb090cedb41e7ec9e9f979888641bb159a317a2bcb11c4f99bd5"

# Generate a throwaway signing fixture inside the anonymous volume. It never
# appears in an argument, environment, build layer, host file or service log.
FIXTURE = """
import json, os, pathlib, subprocess
p = pathlib.Path('/data/private')
st = p.stat()
if (st.st_uid, st.st_gid, st.st_mode & 0o7777) != (65532, 65532, 0o700):
    raise SystemExit(1)
os.umask(0o077)
def write(name, value):
    with (p / name).open('x') as f:
        f.write(value)
    return str(p / name)
with (p / 'test.pem').open('xb') as f:
    subprocess.run(['openssl', 'genpkey', '-algorithm', 'RSA', '-pkeyopt',
                    'rsa_keygen_bits:2048'], stdout=f, stderr=subprocess.DEVNULL,
                   timeout=10, check=True)
write('fixture.json', json.dumps(dict(
    listen=':7878', origin='https://example.com', data_dir=str(p / 'instance'),
    agentgrid_issuer='https://id.example.com', agentgrid_client_id='example-login',
    agentgrid_client_secret_file=write('login', 'TEST-LOGIN'),
    app_id='1', app_slug='example', app_client_id='example-app',
    app_client_secret_file=write('app', 'TEST-APP'),
    app_private_key_file=str(p / 'test.pem'),
    webhook_secret_file=write('webhook', 'TEST-ONLY-' * 4))))
"""

# No network interface except the service container's isolated loopback.
PROBE = """
import http.client, socket, time
peer = socket.getaddrinfo(None, 7878, socket.AF_INET, socket.SOCK_STREAM)[0][4]
deadline = time.monotonic() + 12
for endpoint in ('/healthz', '/readyz'):
    while True:
        c = http.client.HTTPConnection(*peer, timeout=1)
        try:
            c.request('GET', endpoint)
            r = c.getresponse()
            if r.status == 204 and not r.read():
                break
        except (OSError, http.client.HTTPException):
            pass
        finally:
            c.close()
        if time.monotonic() >= deadline:
            raise SystemExit(1)
        time.sleep(0.1)
"""


def readiness(run, env, tmp, common, service):
    run(*common, "--user=65532:65532", TOOLS, "python3", "-I", "-B", "-c", FIXTURE)
    # Remain attached and reap the client before releasing the volume. Probe
    # twice across a clean restart with fresh tmpfs and the same data.
    for _ in range(2):
        cid = Path(tmp) / secrets.token_hex(12)
        args = [*common, "--cidfile", str(cid), service, "serve",
                "--config", "/data/private/fixture.json"]
        child = subprocess.Popen(args, env=env, stdin=subprocess.DEVNULL,
                                 stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            deadline = time.monotonic() + 10
            while not cid.exists() or not cid.stat().st_size:
                if child.poll() is not None or time.monotonic() >= deadline:
                    raise Refusal("Service failed to start.")
                time.sleep(0.05)
            container = cid.read_text(encoding="ascii").strip()
            if not re.fullmatch("[0-9a-f]{64}", container):
                raise Refusal("Unexpected container identity.")
            run("docker", "run", "--rm", "--pull=never", "--platform=linux/amd64",
                "--network=container:" + container, "--user=65532:65532",
                "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges",
                "--log-driver=none", TOOLS, "python3", "-I", "-B", "-c", PROBE)
            if child.poll() is not None:
                raise Refusal("Service exited during readiness.")
        finally:
            try:
                if child.poll() is None and cid.is_file():
                    owned = cid.read_text(encoding="ascii").strip()
                    if re.fullmatch("[0-9a-f]{64}", owned):
                        run("docker", "stop", "--time=10", owned)
            finally:
                try:
                    status = child.wait(timeout=12)
                except subprocess.TimeoutExpired:
                    child.kill()
                    child.wait(timeout=3)
                    raise
        if status != 0:
            raise Refusal("Service did not shut down cleanly.")


def check(reviewed):
    if not re.fullmatch("[0-9a-f]{40}", reviewed):
        raise Refusal("Supply the full reviewed cloud-ui commit.")

    with tempfile.TemporaryDirectory() as tmp, ExitStack() as cleanup:
        # No deployment settings, Docker contexts, registry config or proxy
        # variables inherited from the caller. Use a private local engine.
        env = {k: os.environ[k] for k in ("PATH", "SYSTEMROOT", "WINDIR", "PATHEXT", "COMSPEC")
               if k in os.environ}
        # Let the Windows client find its system Buildx plugin without
        # inheriting a user profile or registry credentials.
        if os.name == "nt" and "ProgramFiles" in os.environ:
            env["ProgramFiles"] = os.environ["ProgramFiles"]
        env.update(HOME=tmp, USERPROFILE=tmp, TMP=tmp, TEMP=tmp, TMPDIR=tmp,
                   DOCKER_CONFIG=tmp, GIT_NO_REPLACE_OBJECTS="1")

        def run(*args, data=None, failure=None):
            cid = None
            if args[:2] == ("docker", "run"):
                cid = Path(tmp) / secrets.token_hex(12)
                args = (*args[:2], "--cidfile", str(cid), *args[2:])
            try:
                result = subprocess.run(args, env=env, input=data, capture_output=True,
                                        timeout=900 if data else 30)
            except (subprocess.TimeoutExpired, KeyboardInterrupt):
                # A killed client may leave the container running. Stop only
                # our own container and let --rm handle its removal.
                if cid and cid.is_file():
                    container = cid.read_text(encoding="ascii").strip()
                    if re.fullmatch("[0-9a-f]{64}", container):
                        run("docker", "stop", "--time=2", container)
                raise
            if failure is not None:
                if result.returncode != 1 or failure not in result.stderr.splitlines():
                    raise Refusal("The service did not reject invalid configuration as expected.")
            elif result.returncode:
                raise Refusal(f"Local {args[0]} {args[1]} step failed.")
            return result.stdout

        if (run("git", "rev-parse", "--show-prefix").strip() or
                run("git", "symbolic-ref", "HEAD").strip() not in
                (b"refs/heads/cloud-ui", b"refs/heads/cloud-local-check") or
                run("git", "rev-parse", "HEAD").strip() != reviewed.encode() or
                run("git", "status", "--porcelain=v1", "--untracked-files=all")):
            raise Refusal("Use a clean approved integration checkout at the reviewed commit.")

        archive = run("git", "-c", "core.autocrlf=false", "archive", "--format=tar", reviewed)
        with tarfile.open(fileobj=io.BytesIO(archive), mode="r:") as tar:
            for name in ("Dockerfile.cloud", "Dockerfile.cloud.dockerignore",
                         "cmd/cloud-bootstrap/main_linux.go", "web/cloud/app.js",
                         "internal/cloud/historyview/report.html"):
                if not tar.getmember(name).isfile():
                    raise Refusal("Missing integrated image inputs.")

        def build(target, user, entrypoint):
            tag = "cloud-check-" + secrets.token_hex(12) + ":" + target
            options = ["--target", "prepare"] if target == "prepare" else []
            run("docker", "build", "--load", "--platform=linux/amd64", "--provenance=false",
                "--file", "Dockerfile.cloud", "--tag", tag, *options, "-", data=archive)
            cleanup.callback(run, "docker", "image", "rm", "--no-prune", tag)
            image, = json.loads(run("docker", "image", "inspect", tag))
            config = image["Config"]
            if (image["Os"] != "linux" or image["Architecture"] != "amd64" or
                    config["User"] != user or config["Entrypoint"] != entrypoint or
                    config.get("Cmd") or not re.fullmatch("sha256:[0-9a-f]{64}", image["Id"])):
                raise Refusal(f"Unexpected {target} image metadata.")
            return image["Id"]

        service = build("service", "65532:65532", ["/cloud-bootstrap"])
        prepare = build("prepare", "0:0", ["/cloud-bootstrap", "prepare"])
        if service == prepare:
            raise Refusal("Expected distinct local image IDs.")

        volume = run("docker", "volume", "create").strip().decode("ascii")
        if not re.fullmatch("[0-9a-f]{64}", volume):
            raise Refusal("Expected a new anonymous Docker volume.")
        cleanup.callback(run, "docker", "volume", "rm", volume)
        common = ["docker", "run", "--rm", "--pull=never", "--platform=linux/amd64",
                  "--network=none", "--read-only", "--cap-drop=ALL",
                  "--security-opt=no-new-privileges", "--log-driver=none",
                  "--mount", f"type=volume,src={volume},dst=/data,volume-nocopy"]
        run(*common, "--cap-add=CHOWN", "--cap-add=SETGID", "--cap-add=SETUID", prepare)

        # Verify the offline reader separately from the server.
        fixture = Path(tmp) / "example.json"
        fixture.write_text('{"version":1,"workspace":"Lab","exported_at":1700000000,'
                           '"fleet":{"devices":[]},"github":{"connected":false,"stale":false,'
                           '"last_sync":0,"error":"","repos":[],"jobs":[]}}', encoding="ascii")
        fixture.chmod(0o644)  # Public synthetic input, readable by the container UID.
        common += ["--tmpfs", "/tmp:rw,noexec,nosuid,nodev,mode=1777"]
        readiness(run, env, tmp, common, service)
        run(*common, "--mount", f"type=bind,src={fixture},dst=/example.json,readonly",
            service, "history", "--file", "/example.json", "--out", "/data/private/history.html")
        run(*common, service,
            failure=b"agentsmith: error: invalid cloud configuration or unsafe file permissions")
        run(*common, "--env", "CLOUD_ORIGIN=https://example.com", service, failure=b"cloud bootstrap failed")


if __name__ == "__main__":
    try:
        check(sys.argv[1] if len(sys.argv) == 2 else "")
    except Refusal as exc:
        sys.exit(str(exc))
    except (OSError, subprocess.SubprocessError, tarfile.TarError, KeyError, TypeError, ValueError):
        sys.exit("Local image check failed. Check the reviewed inputs and disposable builder.")
    print("Both Cloud images, volume handoff, readiness, restart and offline report passed.")
