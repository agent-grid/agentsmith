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


class Refusal(Exception):
    """Only fixed diagnostics may reach the console."""


def check(reviewed):
    if not re.fullmatch("[0-9a-f]{40}", reviewed):
        raise Refusal("Supply the full reviewed cloud-ui commit.")

    with tempfile.TemporaryDirectory() as tmp, ExitStack() as cleanup:
        # No deployment settings, Docker contexts, registry config or proxy
        # variables inherited from the caller. Use a private local engine.
        env = {k: os.environ[k] for k in ("PATH", "SYSTEMROOT", "WINDIR", "PATHEXT", "COMSPEC")
               if k in os.environ}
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
                run("git", "symbolic-ref", "HEAD").strip() != b"refs/heads/cloud-ui" or
                run("git", "rev-parse", "HEAD").strip() != reviewed.encode() or
                run("git", "status", "--porcelain=v1", "--untracked-files=all")):
            raise Refusal("Use the root of a clean cloud-ui checkout at the reviewed commit.")

        archive = run("git", "-c", "core.autocrlf=false", "archive", "--format=tar", reviewed)
        with tarfile.open(fileobj=io.BytesIO(archive), mode="r:") as tar:
            for name in ("Dockerfile.cloud", "Dockerfile.cloud.dockerignore",
                         "cmd/cloud-bootstrap/main_linux.go", "web/cloud/app.js"):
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

        # Exercise the non-root bootstrap and write to the prepared child
        # without generating signing keys or starting a listener.
        fixture = Path(tmp) / "example.json"
        fixture.write_text('{"version":1,"workspace":"Lab","exported_at":1700000000,'
                           '"fleet":{"devices":[]},"github":{"connected":false,"stale":false,'
                           '"last_sync":0,"error":"","repos":[],"jobs":[]}}', encoding="ascii")
        fixture.chmod(0o644)  # Public synthetic input, readable by the container UID.
        common += ["--tmpfs", "/tmp:rw,noexec,nosuid,nodev,mode=1777"]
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
    print("Local image metadata, volume preparation and isolated service checks passed.")
