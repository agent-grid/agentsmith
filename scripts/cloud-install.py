"""Install one explicitly chosen, attested AgentSmith release for this user."""

from contextlib import ExitStack
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import stat
import subprocess
import sys
import tempfile


REPO = "agent-grid/agentsmith"
WORKFLOW = f"https://github.com/{REPO}/.github/workflows/release.yml"
PREDICATE = "https://slsa.dev/provenance/v1"
ISSUER = "https://token.actions.githubusercontent.com"


class Refusal(Exception):
    """An error safe to show without echoing inputs, paths or CLI output."""


if os.name == "nt":
    import ctypes as ct
    import msvcrt
    import struct
    from ctypes.wintypes import BOOL, DWORD, HANDLE, LPCWSTR, LPVOID, WORD, FILETIME

    kernel = ct.WinDLL("kernel32", winmode=0x800)  # LOAD_LIBRARY_SEARCH_SYSTEM32
    security = ct.WinDLL("advapi32", winmode=0x800)

    def api(dll, name, result, *args):
        return ct.WINFUNCTYPE(result, *args, use_last_error=True)((name, dll))

    # Explicit pointer-sized handles on both amd64 and arm64. Security
    # descriptors and SID strings returned by Windows belong to LocalFree.
    close = api(kernel, "CloseHandle", BOOL, HANDLE)
    free = api(kernel, "LocalFree", LPVOID, LPVOID)
    open_token = api(security, "OpenProcessToken", BOOL, HANDLE, DWORD, LPVOID)
    token_info = api(security, "GetTokenInformation", BOOL, HANDLE, DWORD, LPVOID, DWORD, LPVOID)
    sid_string = api(security, "ConvertSidToStringSidW", BOOL, LPVOID, LPVOID)
    get_security = api(security, "GetSecurityInfo", DWORD, HANDLE, DWORD, DWORD,
                       LPVOID, LPVOID, LPVOID, LPVOID, LPVOID)
    valid_acl = api(security, "IsValidAcl", BOOL, LPVOID)
    valid_sid = api(security, "IsValidSid", BOOL, LPVOID)
    get_ace = api(security, "GetAce", BOOL, LPVOID, DWORD, LPVOID)
    drive_type = api(kernel, "GetDriveTypeW", DWORD, LPCWSTR)
    volume_info = api(kernel, "GetVolumeInformationW", BOOL, LPCWSTR, LPVOID, DWORD,
                      LPVOID, LPVOID, LPVOID, LPVOID, DWORD)
    open_object = api(kernel, "CreateFileW", HANDLE, LPCWSTR, DWORD, DWORD, LPVOID, DWORD, DWORD, HANDLE)
    file_info = api(kernel, "GetFileInformationByHandle", BOOL, HANDLE, LPVOID)
    from_sddl = api(security, "ConvertStringSecurityDescriptorToSecurityDescriptorW",
                    BOOL, LPCWSTR, DWORD, LPVOID, LPVOID)
    create_dir = api(kernel, "CreateDirectoryW", BOOL, LPCWSTR, LPVOID)

    class FileInfo(ct.Structure):  # BY_HANDLE_FILE_INFORMATION
        _fields_ = [("attributes", DWORD), ("times", FILETIME * 3),
                    ("volume", DWORD), ("size", DWORD * 2), ("links", DWORD),
                    ("index", DWORD * 2)]

    class SecurityAttributes(ct.Structure):
        _fields_ = [("length", DWORD), ("descriptor", LPVOID), ("inherit", BOOL)]

    def require(ok):
        if not ok:
            raise Refusal("cannot establish safe Windows ownership and permissions")

    def sid(pointer):
        text = LPVOID()
        require(pointer and valid_sid(pointer) and sid_string(pointer, ct.byref(text)))
        try:
            return ct.wstring_at(text)
        finally:
            free(text)

    def process_user():
        token, size = HANDLE(), DWORD()
        require(open_token(-1, 8, ct.byref(token)))  # Current process, TOKEN_QUERY
        try:
            buf = ct.create_string_buffer(128)  # TOKEN_USER and maximum SID
            require(token_info(token, 1, buf, len(buf), ct.byref(size)))
            return sid(LPVOID.from_buffer(buf).value)
        finally:
            close(token)

    def check_acl(owner, acl, scope):
        trusted = {process_user(), "S-1-5-18", "S-1-5-32-544"}  # user, SYSTEM, Administrators
        if scope == "ancestor":
            trusted.add("S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464")  # TrustedInstaller
        require(sid(owner) in trusted and acl and valid_acl(acl))
        # Python's Windows mkdir(0700) uses OWNER RIGHTS. This ACE refers
        # to the object owner just checked, never an independent account.
        trusted.add("S-1-3-4")
        # FILE_GENERIC_READ | FILE_GENERIC_EXECUTE plus their generic forms.
        # Above the home, permit creation of unrelated siblings on the drive.
        allowed = 0 if scope == "private" else 0xA01200A9
        if scope == "ancestor":
            allowed |= 0x6
        for index in range(WORD.from_address(acl + 4).value):  # ACL.AceCount
            entry = LPVOID()
            require(get_ace(acl, index, ct.byref(entry)) and entry.value)
            kind, flags, size = struct.unpack("<BBH", ct.string_at(entry, 4))  # ACE_HEADER
            require(kind in (0, 1) and not flags & ~0x1f)  # basic allow or deny
            if kind == 1 or (scope == "ancestor" and flags & 0x08):
                continue
            # Inherit-only grants matter on the home and private directories:
            # the next object we create could inherit them. Never skip inherited ACEs.
            # A basic ACE is a four-byte header, a mask and exactly one SID.
            # Bound the SID by its subauthority count before passing it to Windows.
            require(size >= 16)
            trustee_ptr = entry.value + 8
            count = ct.c_ubyte.from_address(trustee_ptr + 1).value
            require(size == 16 + 4 * count)
            mask = DWORD.from_address(entry.value + 4).value
            trustee = sid(trustee_ptr)
            if flags & 0x08 and trustee == "S-1-3-0":  # CREATOR OWNER
                continue
            require(trustee in trusted or not mask & ~allowed)

    def check_handle(handle, directory=False, scope="private"):
        info = FileInfo()
        require(file_info(handle, ct.byref(info)))
        if (info.attributes & stat.FILE_ATTRIBUTE_REPARSE_POINT
                or bool(info.attributes & stat.FILE_ATTRIBUTE_DIRECTORY) != directory
                or not directory and info.links != 1):
            raise Refusal("unexpected file type or link in install directory")
        owner, acl, descriptor = LPVOID(), LPVOID(), LPVOID()
        # SE_FILE_OBJECT, OWNER_SECURITY_INFORMATION | DACL_SECURITY_INFORMATION
        require(get_security(handle, 1, 5, ct.byref(owner), None, ct.byref(acl),
                             None, ct.byref(descriptor)) == 0)
        try:
            check_acl(owner.value, acl.value, scope)
        finally:
            free(descriptor)

    def pin(path, guards, directory=False, scope="private"):
        # READ_CONTROL | FILE_READ_ATTRIBUTES, share read/write but not delete.
        # BACKUP_SEMANTICS permits directories. OPEN_REPARSE_POINT never follows
        # the final component. Check each parent before opening its child.
        handle = open_object(str(path), 0x20080, 3, None, 3, 0x02200000, None)
        require(handle != HANDLE(-1).value)
        guards.callback(close, handle)
        check_handle(handle, directory, scope)
        return handle

    def windows_root(root, guards):
        require(re.fullmatch(r"[A-Za-z]:\\", root.anchor) and len(root.parts) >= 3
                and all(":" not in part and not part.endswith((".", " ")) for part in root.parts[1:]))
        flags = DWORD()
        require(drive_type(root.anchor) == 3 and
                volume_info(root.anchor, None, 0, None, None, ct.byref(flags), None, 0)
                and flags.value & 8)  # DRIVE_FIXED, FILE_PERSISTENT_ACLS
        for parent in reversed(root.parents):
            pin(parent, guards, True, "home" if parent == root.parent else "ancestor")

        # Python before 3.13 ignores 0700 on Windows. Set a protected,
        # inheritable DACL at creation. Never repair an existing directory.
        descriptor = LPVOID()
        dacl = f"D:P(A;OICI;FA;;;{process_user()})(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"
        require(from_sddl(dacl, 1, ct.byref(descriptor), None))
        try:
            attrs = SecurityAttributes(ct.sizeof(SecurityAttributes), descriptor, False)
            require(create_dir(str(root), ct.byref(attrs)) or ct.get_last_error() == 183)  # already exists
        finally:
            free(descriptor)
        return pin(root, guards, True)


def version(tag):
    if not re.fullmatch(r"v(?:0|[1-9][0-9]*)(?:\.(?:0|[1-9][0-9]*)){2}", tag):
        raise Refusal("choose an exact stable release tag (vMAJOR.MINOR.PATCH)")
    # Numeric ordering, even for components larger than a machine integer.
    return tuple((len(part), part) for part in tag[1:].split("."))


def asset_name(system, machine):
    os_name = system.lower()
    arch = {"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64",
            "arm64": "arm64"}.get(machine.lower())
    if not arch or os_name not in ("darwin", "linux", "windows"):
        raise Refusal("expected macOS, Linux or Windows on amd64 or arm64")
    suffix = ".exe" if os_name == "windows" else ""
    return f"agentsmith-{os_name}-{arch}{suffix}"


def require_user():
    if os.name == "nt":
        token, size, elevated = HANDLE(), DWORD(), DWORD()
        require(open_token(-1, 8, ct.byref(token)))
        try:
            require(token_info(token, 20, ct.byref(elevated), ct.sizeof(elevated), ct.byref(size)))
            privileged = bool(elevated.value)
        finally:
            close(token)
    else:
        privileged = os.geteuid() == 0 or os.getuid() != os.geteuid()
    if privileged:
        raise Refusal("run the installer as a normal user without elevation")


def github_cli():
    # Never let implicit current-directory lookup or a command shim supply
    # the verifier. Like Python itself the user's toolchain must be trusted.
    name = "gh.exe" if os.name == "nt" else "gh"
    for entry in os.get_exec_path():
        folder = Path(entry)
        if not folder.is_absolute() or folder.resolve() == Path.cwd().resolve():
            continue
        candidate = folder / name
        if candidate.is_file() and os.access(candidate, os.X_OK):
            return str(candidate)
    raise Refusal("install the GitHub CLI (gh) in a trusted absolute PATH directory")


def gh(*args, stdout=subprocess.PIPE):
    # Do not invoke a shell, prompt for authentication, or relay raw output.
    try:
        return subprocess.run(
            [github_cli(), *args], stdin=subprocess.DEVNULL, stdout=stdout,
            stderr=subprocess.DEVNULL, check=True, timeout=300,
        ).stdout
    except FileNotFoundError:
        raise Refusal("install the GitHub CLI (gh) first") from None
    except (subprocess.CalledProcessError, subprocess.TimeoutExpired):
        operation = "download" if args[0] == "release" else "attestation verification"
        raise Refusal(f"GitHub {operation} failed. Check gh, access and release tag") from None


# Keep this call independent of the gh transport (also in offline tests).
run_acl = subprocess.run


def acl_listing(path):
    try:
        return run_acl(
            ["/bin/ls", "-ldeq", str(path)], env={"LC_ALL": "C", "PATH": "/usr/bin:/bin"},
            stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
            timeout=5, check=True,
        ).stdout
    except (OSError, subprocess.SubprocessError):
        raise Refusal("cannot verify directory or file ACL") from None


def check_acl_posix(path, *, parent=False):
    # Linux POSIX ACL masks are reflected by the group mode bits. Darwin
    # extended ACLs are independent. Permit the default home deletion guard.
    if sys.platform == "darwin":
        lines = acl_listing(path).splitlines()
        if not lines or not lines[0] or any(
                not parent or not re.fullmatch(rb"\s*\d+: group:everyone deny delete", line)
                for line in lines[1:]):
            raise Refusal("unexpected extended ACL in install path")


def check_parents(root):
    if not root.is_absolute() or len(root.parts) < 3 or ".." in root.parts or os.getuid() != os.geteuid():
        raise Refusal("expected an absolute user install path")
    chain = []
    for path in reversed(root.parents):
        info = path.lstat()
        home = path == root.parent
        # A root-owned sticky temporary ancestor protects existing children.
        sticky = not home and info.st_uid == 0 and info.st_mode & stat.S_ISVTX
        if (not stat.S_ISDIR(info.st_mode) or info.st_uid not in (0, os.geteuid())
                or (home and info.st_uid != os.geteuid())
                or (info.st_mode & 0o022 and not sticky)):
            raise Refusal("unsafe install parent ownership or permissions")
        check_acl_posix(path, parent=True)
        chain.append((info.st_dev, info.st_ino))
    return chain


def pin_directory(path, guards):
    metadata(path, directory=True)
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    guards.callback(os.close, fd)
    info = os.fstat(fd)
    same_object(path, info, directory=True)
    return info


def same_object(path, expected, *, directory=False):
    info = metadata(path, directory=directory)
    if info is None or not os.path.samestat(expected, info):
        raise Refusal("install path changed during verification")


def private_file(path, flags):
    # A shared-group umask must not make new files group-writable.
    if os.name == "posix":
        flags |= os.O_NOFOLLOW | os.O_NONBLOCK
    fd = os.open(path, flags, 0o600)
    if os.name == "nt":
        try:
            check_handle(msvcrt.get_osfhandle(fd))
        except BaseException:
            os.close(fd)
            raise
    return fd


def signed_digest(output, name):
    # gh authenticates the digest. A multi-subject attestation can include
    # another platform's digest, so also bind it to its *signed* asset name.
    try:
        results = json.loads(output)
        if not isinstance(results, list) or not results:
            raise ValueError
        digests = set()
        for result in results:
            statement = result["verificationResult"]["statement"]
            if statement["predicateType"] != PREDICATE:
                raise ValueError
            subjects = statement["subject"]
            if not isinstance(subjects, list):
                raise ValueError
            matches = [s for s in subjects if s["name"] == name]
            if len(matches) != 1:
                raise ValueError
            digest = matches[0]["digest"]["sha256"]
            if not re.fullmatch("[a-f0-9]{64}", digest):
                raise ValueError
            digests.add(digest)
        if len(digests) != 1:
            raise ValueError
        return digests.pop()
    except (ValueError, KeyError, TypeError):
        raise Refusal("missing or ambiguous signed subject for this platform") from None


def fetch(tag, staged, recheck):
    # Direct the exact asset to a private file we created. No archive
    # extraction, download-provided path, latest lookup or install script.
    with open(staged, "xb", opener=private_file) as binary:
        original = os.fstat(binary.fileno())
        gh("release", "download", tag, "--repo", f"github.com/{REPO}",
           "--pattern", staged.name, "--output", "-", stdout=binary)
    recheck()
    same_object(staged, original)
    if staged.stat().st_size == 0:
        raise Refusal("empty release asset")
    ref = f"refs/tags/{tag}"
    output = gh(
        "attestation", "verify", str(staged), "--hostname", "github.com",
        "--repo", REPO, "--cert-identity", f"{WORKFLOW}@{ref}",
        "--cert-oidc-issuer", ISSUER, "--source-ref", ref,
        "--deny-self-hosted-runners", "--predicate-type", PREDICATE,
        "--digest-alg", "sha256", "--format", "json",
    )
    recheck()
    same_object(staged, original)
    return signed_digest(output, staged.name), original


def metadata(path, *, directory=False):
    try:
        info = path.lstat()
    except FileNotFoundError:
        return None
    expected = stat.S_ISDIR if directory else stat.S_ISREG
    if (not expected(info.st_mode)
            or getattr(info, "st_file_attributes", 0) & stat.FILE_ATTRIBUTE_REPARSE_POINT
            or (not directory and info.st_nlink != 1)):
        raise Refusal("unexpected file type or link in install directory")
    if os.name == "nt":
        with ExitStack() as guards:
            pin(path, guards, directory)
    if os.name == "posix":
        check_acl_posix(path)
        forbidden = 0o7077
        if info.st_uid != os.geteuid() or info.st_mode & forbidden:
            raise Refusal("install directory or file has unsafe ownership or permissions")
    return info


def lock(file):
    # Locks are released by the OS even on process termination. Never unlink
    # the lock file, which could let another installer lock a different inode.
    try:
        if os.name == "nt":
            msvcrt.locking(file.fileno(), msvcrt.LK_NBLCK, 1)
        else:
            import fcntl
            fcntl.flock(file, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except OSError:
        raise Refusal("cannot lock install directory. Check for another install") from None


def check_floor(receipt, target, tag):
    installed = metadata(target)
    info = metadata(receipt)
    if not info:
        if installed:
            raise Refusal("existing binary without release record. Refusing to overwrite")
        return None
    try:
        with open(receipt, "r", encoding="ascii", opener=private_file) as source:
            same_object(receipt, os.fstat(source.fileno()))
            record = source.read(4097)
            if len(record) > 4096:
                raise ValueError
        match = re.fullmatch(r"(\S+) ([a-f0-9]{64})\n", record)
        if not match:
            raise ValueError
        previous, digest = match.groups()
        floor = version(previous)
    except (Refusal, ValueError):
        raise Refusal("invalid local release record") from None
    if version(tag) < floor:
        raise Refusal("downgrade refused. Select the installed release or a newer tag")
    return digest if previous == tag else None


def sync_directory(root):
    if os.name == "posix":
        fd = os.open(root, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)


def install(root, tag):
    version(tag)
    name = asset_name(platform.system(), platform.machine())
    target = root / ("agentsmith.exe" if name.endswith(".exe") else "agentsmith")
    receipt = root / "release.txt"
    mutex = root / "install.lock"
    with ExitStack() as guards:
        if os.name == "nt":
            root_handle = windows_root(root, guards)
        else:
            parents = check_parents(root)
            root.mkdir(mode=0o700, exist_ok=True)
            root_info = pin_directory(root, guards)
        metadata(mutex)
        file = guards.enter_context(open(mutex, "a+b", opener=private_file))
        lock(file)
        lock_info = os.fstat(file.fileno())
        same_object(mutex, lock_info)
        pinned = check_floor(receipt, target, tag)
        with tempfile.TemporaryDirectory(dir=root) as temp, ExitStack() as stage:
            if os.name == "nt":
                temp_handle = pin(Path(temp), stage, True)
            else:
                temp_info = pin_directory(Path(temp), stage)

            def recheck():
                if os.name == "nt":
                    check_handle(root_handle, directory=True)
                    check_handle(temp_handle, directory=True)
                else:
                    if check_parents(root) != parents:
                        raise Refusal("install parent changed during verification")
                    same_object(root, root_info, directory=True)
                    same_object(Path(temp), temp_info, directory=True)
                same_object(mutex, lock_info)

            staged = Path(temp) / name
            digest, original = fetch(tag, staged, recheck)
            if pinned and digest != pinned:
                raise Refusal("release changed under the same tag")
            with open(staged, "r+b", opener=private_file) as binary:
                same_object(staged, os.fstat(binary.fileno()))
                hashed = hashlib.sha256()
                for chunk in iter(lambda: binary.read(1024 * 1024), b""):
                    hashed.update(chunk)
                if hashed.hexdigest() != digest:
                    raise Refusal("binary does not match this platform's signed digest")
                if os.name == "posix":
                    os.fchmod(binary.fileno(), 0o700)
                os.fsync(binary.fileno())

            # Commit the high-water mark first. Even after an interrupted
            # replacement, only identical bytes or a newer tag can be installed.
            record = Path(temp) / receipt.name
            with open(record, "x", encoding="ascii", newline="\n", opener=private_file) as out:
                out.write(f"{tag} {digest}\n")
                out.flush()
                os.fsync(out.fileno())
                written = os.fstat(out.fileno())
            recheck()
            same_object(record, written)
            same_object(staged, original)
            if check_floor(receipt, target, tag) != pinned:
                raise Refusal("local release record changed during verification")
            os.replace(record, receipt)
            sync_directory(root)
            same_object(receipt, written)
            same_object(staged, original)
            os.replace(staged, target)
            sync_directory(root)
            same_object(target, original)
    return target.name


def main():
    if len(sys.argv) != 2:
        sys.exit("usage: cloud-install.py vMAJOR.MINOR.PATCH")
    if sys.version_info < (3, 10) or not sys.flags.isolated:
        sys.exit("use Python 3.10 or later with -I (isolated mode)")
    try:
        require_user()
        name = install(Path.home() / ".agentsmith-cloud", sys.argv[1])
    except Refusal as exc:
        sys.exit(f"cloud-install: {exc}")
    except (OSError, RuntimeError):
        sys.exit("cloud-install: local file operation failed. Check permissions, "
                 "space and running processes, then retry the same tag")
    print(f"Verified and installed {sys.argv[1]} as ~/.agentsmith-cloud/{name}")


if __name__ == "__main__":
    main()
