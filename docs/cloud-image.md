# Private Cloud image check

Use this recipe to check the two Linux amd64 images from one reviewed
revision. Keep the builder private and disposable. This check never signs
in to a registry, publishes images, deploys a service or opens ingress.

## Test the recipe offline

With Python 3.10 or newer, run the command fixtures from the checkout root.
Use `py` in place of `python3` on Windows.

```sh
python3 -I -B scripts/cloud-image-context.test.py
python3 -I -B scripts/cloud-image-check.test.py
```

The context test requires the repository Go toolchain on PATH and a populated offline module cache. It checks both Linux entry points and their actual embedded inputs against the default-deny rules, including sensitive-file exclusions.

The command fixtures replace every subprocess with a fake command. They exercise the
revision checks, archive handoff, image metadata, container options and
failure cleanup without Git, Docker or network access. A passing fixture
test provides no evidence that the images themselves work.

## Build and check locally

Run this step only on an approved, isolated builder with Git, Python and
a local Docker Engine using Linux containers and BuildKit. It must support
Linux amd64, named volumes, Linux mount-root reporting and read-only file
bind mounts. Use an engine with no registry credentials, proxy secrets,
remote contexts or deployment variables. The build may need the pinned Go
base image and module downloads. For a disconnected build, stage the
reviewed base and required build cache on the isolated builder first.
Stop if anything is missing.

1. Use a separate, clean **integrated** `cloud-ui` or `cloud-local-check` worktree. Review its
   full commit ID independently, including [Dockerfile.cloud](../Dockerfile.cloud),
   its [ignore file](../Dockerfile.cloud.dockerignore), the
   [bootstrap](../cmd/cloud-bootstrap/), application, embedded UI and
   check script. Preload the exact pinned builder locally for the network-isolated synthetic helper. Verify the builder digest and review all tracked inputs
   for sensitive material. Do not use a feature branch, dirty tree or
   automatically substitute the current HEAD for the approved ID.
2. From that worktree's root, replace `REVIEWED_COMMIT` with the approved
   full 40-character commit ID and run the check.

```sh
python3 -I -B scripts/cloud-image-check.py REVIEWED_COMMIT
```

The script requires the local branch and HEAD to match, rejects tracked
changes and untracked files, and feeds the same `git archive --format=tar`
bytes to both builds. Ignored local files and checkout metadata stay out.
The Docker client gets a temporary home and empty configuration. Neither
build receives deployment settings, build arguments, SSH forwarding or
credential mounts.

| Target | Required user | Required entry point |
| --- | --- | --- |
| Default service | `65532:65532` | `/cloud-bootstrap` |
| `prepare` | `0:0` | `/cloud-bootstrap prepare` |

The script inspects both images for the platform, exact user and entry
point, empty command and distinct local image IDs. It then runs these
checks by ID with `--rm`, `--pull=never`, a read-only
root filesystem, no published ports and `--network=none`.

1. Run `prepare` once on a fresh disposable volume at `/data`. Only this
   step receives the chown, setgid and setuid capabilities. Require exit
   zero after the bootstrap checks the private child as the service user.
2. Use the pinned builder as a non-root helper to create a synthetic configuration and a disposable signing fixture inside the new private volume. Neither leaves the volume. Start the production entry point in file mode with all capabilities dropped. Require both health and readiness to return HTTP 204. The probe joins only the isolated service network namespace, with no volume or published ports. Stop the attached service cleanly and repeat on the same volume to check restart.
3. Run the service image with all capabilities dropped and fresh temporary
   storage. Its `history` command reads a synthetic, read-only export and
   must write a new report inside `/data/private`. This exercises the
   non-root entry point and access to the prepared volume.
4. Require startup to reject both a missing file configuration and a
   partial runtime configuration containing only a synthetic origin.
   The script checks the expected failure messages and exit codes so a
   Docker error cannot count as a successful rejection.

The check removes its volume, temporary files and unique local tags on
exit. On a client timeout it attempts to stop only the container recorded
for that run. Build cache can remain. After an interrupted check, discard
the disposable builder if cleanup is uncertain. Never attach existing
data or prune a shared engine.

## Release boundary

A local image ID identifies content in the local engine. Deployment
requires the **registry manifest digest** for each published image.
Independently verify both signed subjects against the expected package
names, release workflow, protected tag and reviewed commit. Record the
two verified `package@sha256:…` references with their roles. A local ID,
a mutable tag or this script's success cannot authorize deployment.

This check exercises file-mode startup only. Verify sealed runtime settings,
identity, ingress isolation, backup, restore and rollback separately under
the [Cloud operations guide](cloud-operations.md) and [SPEC §14](../SPEC.md).
Keep public access closed until all required drills pass.
