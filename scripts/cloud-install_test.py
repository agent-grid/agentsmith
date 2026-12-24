"""Offline contract tests. Run with python3 -I -B scripts/cloud-install_test.py."""

import hashlib
import importlib.util
import json
import os
from pathlib import Path
import stat
import subprocess
import tempfile
import unittest
from unittest.mock import patch


HERE = Path(__file__).resolve().parent


def load(name):
    spec = importlib.util.spec_from_file_location(name, HERE / f"{name}.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


installer = load("cloud-install")
release = load("cloud-release")

PLATFORMS = [
    ("Linux", "x86_64", "agentsmith-linux-amd64"),
    ("Linux", "aarch64", "agentsmith-linux-arm64"),
    ("Darwin", "x86_64", "agentsmith-darwin-amd64"),
    ("Darwin", "arm64", "agentsmith-darwin-arm64"),
    ("Windows", "AMD64", "agentsmith-windows-amd64.exe"),
    ("Windows", "ARM64", "agentsmith-windows-arm64.exe"),
]


def digest(data):
    return hashlib.sha256(data).hexdigest()


class Fixture(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory(dir=HERE, prefix="cloud-install-test-")
        self.addCleanup(scratch.cleanup)
        self.work = Path(scratch.name)
        self.dist = self.work / "dist"
        self.dist.mkdir()
        self.assets = {}
        self.items = [{"type": "Binary", "name": "agentsmith"}, {"type": "Archive"}]
        for system, _, name in PLATFORMS:
            arch = name.split("-")[-1].split(".")[0]
            folder = self.dist / f"{system}_{arch}"
            folder.mkdir()
            path = folder / ("agentsmith.exe" if system == "Windows" else "agentsmith")
            self.assets[name] = b"offline fixture " + name.encode()
            path.write_bytes(self.assets[name])
            self.items.append({"name": name, "type": "Binary", "path": str(path),
                               "goos": system.lower(), "goarch": arch})
        self.manifest = self.dist / "checksums.txt"
        self.manifest.write_text("".join(
            f"{digest(data)}  {name}\n" for name, data in self.assets.items()
        ) + f"{digest(b'archive')}  agentsmith.tar.gz\n", encoding="ascii")

    def prepare(self):
        (self.dist / "artifacts.json").write_text(json.dumps(self.items), encoding="ascii")
        release.prepare(self.dist)
        lines = (self.dist / "cloud-subjects.txt").read_text(encoding="ascii").splitlines()
        return [dict(name=line[66:], digest={"sha256": line[:64]}) for line in lines]


class ReleaseTests(Fixture):
    def test_verifier_search(self):
        name = "gh.exe" if os.name == "nt" else "gh"
        candidate = self.work / name
        candidate.write_bytes(b"fixture")
        candidate.chmod(0o700)
        with patch.object(os, "get_exec_path", return_value=["", ".", str(Path.cwd())]):
            with self.assertRaises(installer.Refusal):
                installer.github_cli()
        with patch.object(os, "get_exec_path", return_value=[str(self.work)]):
            # The synthetic scratch filesystem may be mounted noexec.
            with patch.object(os, "access", return_value=True):
                self.assertEqual(installer.github_cli(), str(candidate))

    @unittest.skipUnless(os.name == "posix", "POSIX privileges")
    def test_no_elevation(self):
        with patch.object(os, "geteuid", return_value=0):
            with self.assertRaises(installer.Refusal):
                installer.require_user()

    def test_exact_subjects(self):
        subjects = self.prepare()
        expected = dict(self.assets)
        expected["checksums.txt"] = self.manifest.read_bytes()
        self.assertEqual(len(subjects), 7)
        self.assertEqual({s["name"]: s["digest"]["sha256"] for s in subjects},
                         {name: digest(data) for name, data in expected.items()})

    def rejected(self):
        with self.assertRaises((ValueError, OSError)):
            self.prepare()
        self.assertFalse((self.dist / "cloud-subjects.txt").exists())

    def test_missing_or_duplicate_binary(self):
        item = self.items.pop()
        self.rejected()
        self.items.extend([item, item])
        self.rejected()

    def test_mislabeled_metadata(self):
        self.items[-1]["goarch"] = "amd64"
        self.rejected()

    def test_changed_build(self):
        Path(self.items[-1]["path"]).write_bytes(b"corrupt")
        self.rejected()

    def test_missing_duplicate_and_malformed_checksum(self):
        lines = self.manifest.read_bytes().splitlines(keepends=True)
        for replacement in (b"", lines[0] * 2, b"bad  agentsmith-linux-amd64\n"):
            self.manifest.write_bytes(replacement + b"".join(lines[1:]))
            self.rejected()

    def test_outside_dist(self):
        outside = self.work / "unexpected"
        outside.write_bytes(self.assets[self.items[-1]["name"]])
        self.items[-1]["path"] = str(outside)
        self.rejected()


class InstallTests(Fixture):
    def setUp(self):
        super().setUp()
        self.subjects = self.prepare()
        self.root = self.work / "install"
        self.receipt = self.root / "release.txt"
        self.tag = "v1.10.0"
        self.asset = PLATFORMS[0][2]
        self.target = self.root / "agentsmith"
        self.output = None
        self.fail = None
        self.resolver = self.mock(installer, "github_cli", return_value="gh")
        self.run = self.mock(subprocess, "run", side_effect=self.fake_gh)
        self.system = self.mock(installer.platform, "system", return_value="Linux")
        self.machine = self.mock(installer.platform, "machine", return_value="x86_64")

    def mock(self, module, attr, **kwargs):
        mock = patch.object(module, attr, **kwargs)
        self.addCleanup(mock.stop)
        return mock.start()

    def verified(self, subjects):
        return {"verificationResult": {"statement": {
            "subject": subjects, "predicateType": "https://slsa.dev/provenance/v1",
        }}}

    def fake_gh(self, args, **kwargs):
        self.assertTrue(kwargs["check"])
        self.assertEqual(kwargs["stdin"], subprocess.DEVNULL)
        self.assertEqual(kwargs["stderr"], subprocess.DEVNULL)
        self.assertGreater(kwargs["timeout"], 0)
        self.assertFalse(kwargs.get("shell"))
        repo = "agent-grid/agentsmith"
        if args[1] == "release":
            self.assertEqual(args, [
                "gh", "release", "download", self.tag, "--repo", f"github.com/{repo}",
                "--pattern", self.asset, "--output", "-",
            ])
            kwargs["stdout"].write(self.assets[self.asset])
            output = None
        else:
            ref = f"refs/tags/{self.tag}"
            self.assertEqual(args, [
                "gh", "attestation", "verify", args[3], "--hostname", "github.com",
                "--repo", repo, "--cert-identity",
                f"https://github.com/{repo}/.github/workflows/release.yml@{ref}",
                "--cert-oidc-issuer", "https://token.actions.githubusercontent.com",
                "--source-ref", ref, "--deny-self-hosted-runners",
                "--predicate-type", "https://slsa.dev/provenance/v1",
                "--digest-alg", "sha256", "--format", "json",
            ])
            staged = Path(args[3])
            self.assertEqual(staged.name, self.asset)
            self.assertEqual(staged.parent.parent, self.root)
            self.assertEqual(staged.read_bytes(), self.assets[self.asset])
            if os.name == "posix":
                self.assertFalse(staged.stat().st_mode & 0o111)
            output = self.output
            if output is None:
                output = json.dumps([self.verified(self.subjects)]).encode()
        if args[1] == self.fail:
            raise subprocess.CalledProcessError(1, args, output=output)
        return subprocess.CompletedProcess(args, 0, stdout=output)

    def install(self):
        return installer.install(self.root, self.tag)

    def assert_rejected(self):
        with self.assertRaises(installer.Refusal):
            self.install()
        self.assertFalse(self.target.exists())
        self.assertFalse(self.receipt.exists())
        if self.root.exists():
            self.assertFalse([p for p in self.root.iterdir() if p.name != "install.lock"])

    def test_all_platforms(self):
        for system, machine, name in PLATFORMS:
            with self.subTest(name=name):
                self.system.return_value = system
                self.machine.return_value = machine
                self.root = self.work / name
                self.asset = name
                binary = self.install()
                self.assertEqual(binary, "agentsmith.exe" if system == "Windows" else "agentsmith")
                path = self.root / binary
                self.assertEqual(path.read_bytes(), self.assets[name])
                if os.name == "posix":
                    self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o700)
                    self.assertEqual(stat.S_IMODE(self.root.stat().st_mode), 0o700)
        self.assertEqual(self.run.call_count, 12)

    def test_unsupported_platform(self):
        self.machine.return_value = "i686"
        self.assert_rejected()
        self.run.assert_not_called()

    def test_no_ambiguous_version(self):
        for tag in ("latest", "v1.0", "v01.0.0", "v1.０.0", "v1.2.3-rc.1",
                    "v1.2.3+build", "v1.2.3\n", "--help", "v1.0.0/other"):
            self.tag = tag
            self.assert_rejected()
        self.run.assert_not_called()

    def test_both_commands_must_succeed(self):
        for self.fail in ("release", "attestation"):
            self.assert_rejected()
        for error in (FileNotFoundError(), subprocess.TimeoutExpired("gh", 1)):
            self.run.side_effect = error
            self.assert_rejected()

    def test_wrong_platform_tampering_or_empty(self):
        for replacement in (self.assets[PLATFORMS[1][2]], b"tampered", b""):
            self.assets[self.asset] = replacement
            self.assert_rejected()

    def test_reject_ambiguous_or_unverified_evidence(self):
        subject = next(s for s in self.subjects if s["name"] == self.asset)
        bad = dict(name=self.asset, digest={"sha256": digest(b"unrelated")})
        wrong_type = self.verified(self.subjects)
        wrong_type["verificationResult"]["statement"]["predicateType"] = "other"
        for result in (
            [], {}, [wrong_type], [self.verified([])], [self.verified([subject, subject])],
            [self.verified([subject]), self.verified([bad])], [self.verified([{}])],
            [{"attestation": self.verified([subject])}],
        ):
            self.output = json.dumps(result).encode()
            self.assert_rejected()
        self.output = b"not JSON"
        self.assert_rejected()

    def test_no_downgrade_or_retag(self):
        self.install()
        self.install()  # Identical repair is allowed.
        self.run.reset_mock()
        original = self.target.read_bytes()
        receipt = self.receipt.read_bytes()
        self.tag = "v1.9.99"
        with self.assertRaisesRegex(installer.Refusal, "downgrade"):
            self.install()
        self.run.assert_not_called()
        self.assets[self.asset] = b"different build"
        self.subjects = [dict(name=self.asset, digest={"sha256": digest(b"different build")})]
        self.tag = "v1.10.0"
        with self.assertRaisesRegex(installer.Refusal, "same tag"):
            self.install()
        self.assertEqual(self.target.read_bytes(), original)
        self.assertEqual(self.receipt.read_bytes(), receipt)
        self.tag = "v1.11.0"
        self.install()
        self.assertEqual(self.target.read_bytes(), b"different build")

    def test_existing_untracked_and_corrupt_state(self):
        self.root.mkdir(mode=0o700)
        self.target.write_bytes(b"existing")
        self.target.chmod(0o600)
        with self.assertRaisesRegex(installer.Refusal, "without release record"):
            self.install()
        self.receipt.write_bytes(b"corrupt")
        self.receipt.chmod(0o600)
        with self.assertRaisesRegex(installer.Refusal, "invalid local"):
            self.install()
        self.assertEqual(self.target.read_bytes(), b"existing")
        self.run.assert_not_called()

    def test_interrupted_upgrade(self):
        self.install()
        original = self.target.read_bytes()
        receipt = self.receipt.read_bytes()
        self.tag = "v2.0.0"
        self.fail = "attestation"
        with self.assertRaises(installer.Refusal):
            self.install()
        self.assertEqual(self.receipt.read_bytes(), receipt)
        self.fail = None
        self.assets[self.asset] = b"new"
        self.subjects = [dict(name=self.asset, digest={"sha256": digest(b"new")})]
        replace = os.replace

        def fail_swap(src, dst):
            if dst == self.target:
                raise PermissionError
            replace(src, dst)

        with patch.object(os, "replace", fail_swap), self.assertRaises(PermissionError):
            self.install()
        self.assertEqual(self.target.read_bytes(), original)
        self.tag = "v1.11.0"
        with self.assertRaisesRegex(installer.Refusal, "downgrade"):
            self.install()
        self.tag = "v2.0.0"
        self.install()
        self.assertEqual(self.target.read_bytes(), b"new")

    def test_concurrent_install(self):
        self.root.mkdir(mode=0o700)
        with open(self.root / "install.lock", "a+b", opener=installer.private_file) as mutex:
            installer.lock(mutex)
            with self.assertRaisesRegex(installer.Refusal, "lock"):
                self.install()
        self.run.assert_not_called()

    def set_test_acl(self, path, ace):
        # Only change objects under this test's disposable directory. NULL
        # SID is an untrusted trustee that grants no real account access.
        self.assertTrue(path.is_relative_to(self.work))
        ct = installer.ct
        set_security = installer.api(installer.security, "SetFileSecurityW", installer.BOOL,
                                     installer.LPCWSTR, installer.DWORD, installer.LPVOID)
        descriptor = installer.LPVOID()
        dacl = f"D:P(A;OICI;FA;;;{installer.process_user()}){ace}"
        self.assertTrue(installer.from_sddl(dacl, 1, ct.byref(descriptor), None))
        try:
            self.assertTrue(set_security(str(path), 0x80000004, descriptor))
        finally:
            installer.free(descriptor)

    @unittest.skipUnless(os.name == "nt", "Windows permissions")
    def test_windows_home_and_inheritance(self):
        home = self.work / "home"
        home.mkdir(mode=0o700)
        self.root = home / "install"
        self.set_test_acl(home, "(A;OICI;FA;;;S-1-0-0)")
        with self.assertRaises(installer.Refusal):
            self.install()
        self.assertFalse(self.root.exists())
        # No write to this directory, but a future file would be writable.
        self.set_test_acl(home, "(A;OIIO;GW;;;S-1-0-0)")
        with self.assertRaises(installer.Refusal):
            self.install()
        self.assertFalse(self.root.exists())
        self.run.assert_not_called()

        # Also reject an effective inherited writer on the child itself.
        self.set_test_acl(home, "(A;OICI;FA;;;S-1-0-0)")
        self.root.mkdir()
        with self.assertRaises(installer.Refusal):
            installer.metadata(self.root, directory=True)

    @unittest.skipUnless(os.name == "nt", "Windows permissions")
    def test_windows_ancestor(self):
        parent = self.work / "ancestor"
        parent.mkdir(mode=0o700)
        self.root = parent / "home" / "install"
        self.root.parent.mkdir(mode=0o700)
        # A delete-child grant on the ancestor could replace the safe home.
        self.set_test_acl(parent, "(A;;0x40;;;S-1-0-0)")
        with self.assertRaises(installer.Refusal):
            self.install()
        self.run.assert_not_called()
        self.assertFalse(self.root.exists())
        # The drive root can allow the creation of unrelated siblings.
        self.set_test_acl(parent, "(A;;0x06;;;S-1-0-0)")
        self.install()

    @unittest.skipUnless(os.name == "nt", "Windows permissions")
    def test_windows_existing_objects(self):
        self.system.return_value = "Windows"
        self.machine.return_value = "AMD64"
        self.asset = "agentsmith-windows-amd64.exe"
        self.target = self.root / "agentsmith.exe"
        self.install()
        self.install()
        self.run.reset_mock()
        for path, rights in ((self.target, "GW"), (self.receipt, "WD"), (self.root / "install.lock", "WO"),
                             (self.root, "0x40")):
            with self.subTest(rights=rights):
                self.set_test_acl(path, f"(A;;{rights};;;S-1-0-0)")
                with self.assertRaises(installer.Refusal):
                    self.install()
                self.run.assert_not_called()
                self.set_test_acl(path, "")

    @unittest.skipUnless(os.name == "nt", "Windows permissions")
    def test_windows_stage(self):
        make_temp = tempfile.TemporaryDirectory

        def unsafe_temp(**kwargs):
            scratch = make_temp(**kwargs)
            self.set_test_acl(Path(scratch.name), "(A;;GW;;;S-1-0-0)")
            return scratch

        with patch.object(tempfile, "TemporaryDirectory", side_effect=unsafe_temp):
            self.assert_rejected()
        self.run.assert_not_called()

        def unsafe_download(args, **kwargs):
            result = self.fake_gh(args, **kwargs)
            if args[1] == "release":
                self.set_test_acl(Path(kwargs["stdout"].name), "(A;;GA;;;S-1-0-0)")
            return result

        self.run.side_effect = unsafe_download
        self.assert_rejected()
        self.assertEqual(self.run.call_count, 1)  # refused before invoking the verifier

        def unsafe_verification(args, **kwargs):
            result = self.fake_gh(args, **kwargs)
            if args[1] == "attestation":
                self.set_test_acl(Path(args[3]).parent, "(A;;GW;;;S-1-0-0)")
            return result

        self.run.side_effect = unsafe_verification
        self.assert_rejected()
        self.run.side_effect = self.fake_gh
        create = installer.private_file

        def unsafe_record(path, flags):
            fd = create(path, flags)
            if Path(path).name == self.receipt.name:
                self.set_test_acl(Path(path), "(A;;GW;;;S-1-0-0)")
            return fd

        with patch.object(installer, "private_file", side_effect=unsafe_record):
            self.assert_rejected()

    @unittest.skipUnless(os.name == "nt", "Windows permissions")
    def test_windows_owner_and_reparse(self):
        # Substitute an unrelated SID for the owner without taking ownership
        # or needing elevation. Simulate a native reparse attribute as well.
        user = installer.process_user()
        with patch.object(installer, "process_user", return_value=user), \
                patch.object(installer, "sid", return_value="S-1-0-0"):
            with self.assertRaises(installer.Refusal):
                installer.metadata(self.work, directory=True)
        read = installer.file_info

        def reparse(handle, info):
            ok = read(handle, info)
            info._obj.attributes |= stat.FILE_ATTRIBUTE_REPARSE_POINT
            return ok

        with patch.object(installer, "file_info", side_effect=reparse):
            with self.assertRaisesRegex(installer.Refusal, "link"):
                self.install()
        self.assertFalse(self.root.exists())
        self.run.assert_not_called()

    @unittest.skipUnless(os.name == "posix", "POSIX directories")
    def test_home_boundary(self):
        home = self.work / "home"
        home.mkdir(mode=0o700)
        self.root = home / "install"
        home.chmod(0o770)
        with self.assertRaises(installer.Refusal):
            self.install()
        self.assertFalse(self.root.exists())
        home.rmdir()
        home.symlink_to(self.dist)
        with self.assertRaises(installer.Refusal):
            self.install()
        self.assertFalse(self.root.exists())
        self.run.assert_not_called()

    @unittest.skipUnless(os.name == "posix", "POSIX directories")
    def test_recheck_after_external_commands(self):
        for step, change in (("release", "home"), ("release", "temp"),
                             ("attestation", "lock"), ("attestation", "stage")):
            def change_state(args, **kwargs):
                result = self.fake_gh(args, **kwargs)
                if args[1] == step:
                    if change == "home":
                        self.work.chmod(0o770)
                    elif change == "temp":
                        Path(kwargs["stdout"].name).parent.chmod(0o755)
                    else:
                        path = self.root / "install.lock" if change == "lock" else Path(args[3])
                        replacement = path.with_suffix(".new")
                        replacement.write_bytes(path.read_bytes())
                        replacement.chmod(0o600)
                        os.replace(replacement, path)
                return result

            with self.subTest(change=change):
                self.run.reset_mock()
                self.run.side_effect = change_state
                try:
                    self.assert_rejected()
                    self.assertEqual(self.run.call_count, 1 if step == "release" else 2)
                finally:
                    self.work.chmod(0o700)

    @unittest.skipUnless(os.name == "posix", "POSIX directories")
    def test_private_install_files(self):
        self.install()
        self.run.reset_mock()
        for path in (self.root / "install.lock", self.receipt, self.target):
            with self.subTest(path=path.name):
                mode = stat.S_IMODE(path.stat().st_mode)
                path.chmod(mode | 0o040)
                with self.assertRaises(installer.Refusal):
                    self.install()
                path.chmod(mode)
        self.run.assert_not_called()

    @unittest.skipUnless(os.name == "posix", "POSIX directories")
    def test_darwin_acl(self):
        with patch.object(installer.sys, "platform", "darwin"), \
                patch.object(installer, "acl_listing") as listing:
            listing.return_value = b"directory\n 0: group:everyone deny delete\n"
            installer.check_acl_posix(self.work, parent=True)
            for output in (b"", b"directory\n 0: user:example allow add_file\n", b"file\nunknown\n"):
                listing.return_value = output
                with self.assertRaises(installer.Refusal):
                    installer.check_acl_posix(self.work, parent=True)
            listing.return_value = b"file\n 0: group:everyone deny delete\n"
            with self.assertRaises(installer.Refusal):
                installer.check_acl_posix(self.work)

    def test_refuse_hard_links(self):
        self.root.mkdir(mode=0o700)
        other = self.work / "other"
        other.write_bytes(b"existing")
        os.link(other, self.target)
        with self.assertRaisesRegex(installer.Refusal, "link"):
            self.install()
        self.run.assert_not_called()

    @unittest.skipUnless(os.name == "posix", "POSIX directories")
    def test_shared_group_umask(self):
        previous = os.umask(0o002)
        try:
            self.install()
            self.install()
        finally:
            os.umask(previous)
        for file in (self.receipt, self.root / "install.lock"):
            self.assertEqual(stat.S_IMODE(file.stat().st_mode), 0o600)

    @unittest.skipUnless(os.name == "posix", "POSIX directories")
    def test_refuse_shared_or_symlinked_directory(self):
        self.root.mkdir(mode=0o700)
        self.root.chmod(0o755)
        with self.assertRaisesRegex(installer.Refusal, "permissions"):
            self.install()
        self.root.rmdir()
        self.root.symlink_to(self.dist)
        with self.assertRaisesRegex(installer.Refusal, "link"):
            self.install()
        self.run.assert_not_called()


if __name__ == "__main__":
    unittest.main()
