package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"github.com/agent-grid/agentsmith/internal/agent/config"

	"github.com/agent-grid/agentsmith/internal/service"
	"golang.org/x/sys/windows"
)

func configRoot(root string) string {
	return filepath.Join(filepath.Dir(filepath.Dir(root)), "runner-host", ".registration-"+filepath.Base(root))
}

// The registration layout is separate from run.cmd's writable layout. Its
// inheritable High label denies jobs both reads and writes, including to
// the credentials and libraries used later by config.cmd remove.
func createRegistration(root, archive string) error {
	dir := configRoot(root)
	sid, _, _, err := windows.LookupSID("", `NT SERVICE\`+runnerService)
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + sid.String() + ")S:(ML;OICI;NWNR;;;HI)")
	if err != nil {
		return err
	}
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	if err := windows.CreateDirectory(p, &sa); err != nil {
		return err
	}
	return extractZIP(archive, dir)
}

func readPrivateDirectory(dir string) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	h, err := windows.CreateFile(p, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return 0, err
	}
	var info windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(h, &info); err != nil || info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != windows.FILE_ATTRIBUTE_DIRECTORY {
		windows.CloseHandle(h)
		return 0, errors.New("invalid private registration directory")
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.LABEL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err == nil {
		err = verifyPrivateDACL(sd)
	}
	if err != nil {
		windows.CloseHandle(h)
		return 0, err
	}
	acl, _, e := sd.SACL()
	if e == nil && acl != nil {
		for i := uint32(0); i < uint32(acl.AceCount); i++ {
			var ace *windows.ACCESS_ALLOWED_ACE
			if e = windows.GetAce(acl, i, &ace); e != nil {
				break
			}
			if ace.Header.AceType == 0x11 && ace.Header.AceFlags&0x0b == 3 && ace.Mask&3 == 3 && privateIntegrity((*windows.SID)(unsafe.Pointer(&ace.SidStart))) {
				return h, nil
			}
		}
	}
	windows.CloseHandle(h)
	return 0, errors.New("registration tree lacks an inheritable High integrity label")
}

func verifyPrivateDACL(sd *windows.SECURITY_DESCRIPTOR) error {
	control, _, err := sd.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		return errors.New("unprotected runner host DACL")
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return errors.New("missing runner host directory owner")
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	trusted := func(sid *windows.SID) bool {
		return sid.IsWellKnown(windows.WinLocalSystemSid) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) || sid.String() == service.RunnerHostSID()
	}
	if !trusted(owner) && !owner.Equals(user.User.Sid) {
		return errors.New("unexpected runner host directory owner")
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return errors.New("missing runner host directory DACL")
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return err
		}
		if ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceSize < 16 || !trusted((*windows.SID)(unsafe.Pointer(&ace.SidStart))) {
			return errors.New("foreign grant on runner host directory")
		}
	}
	return nil
}

func privateIntegrity(sid *windows.SID) bool {
	return sid.IsWellKnown(windows.WinHighLabelSid) || sid.IsWellKnown(windows.WinSystemLabelSid)
}

func publishSettings(root string) error {
	// Copy only the runner's own registration records. Each destination must
	// be a new regular file beneath the opened job layout.
	release, err := pinDirectories(root)
	if err != nil {
		return err
	}
	defer release()
	live, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer live.Close()
	for _, name := range []string{".runner", ".credentials", ".credentials_rsaparams"} {
		in, err := openRunnerFile(filepath.Join(configRoot(root), name), os.O_RDONLY, 0)
		if err != nil {
			return err
		}
		out, err := live.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			in.Close()
			return err
		}
		n, e := io.Copy(out, io.LimitReader(in, (1<<20)+1))
		if err := errors.Join(e, in.Close(), out.Close()); err != nil {
			return err
		}
		if n > 1<<20 {
			return errors.New("registration record exceeds size limit")
		}
	}
	return nil
}
func removeRegistration(root string) error {
	dir := configRoot(root)
	h, err := readPrivateDirectory(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	windows.CloseHandle(h)
	// Only a clean, private layout is eligible for removal.
	return os.RemoveAll(dir)
}
func pinArchive(archive string) (func(), error) {
	unpin, err := pinDirectories(filepath.Dir(archive))
	if err != nil {
		return nil, err
	}
	pinned := false
	defer func() {
		if !pinned {
			unpin()
		}
	}()
	p, err := windows.UTF16PtrFromString(archive)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	var info windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(h, &info); err != nil || info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 || info.NumberOfLinks != 1 {
		windows.CloseHandle(h)
		return nil, errors.New("untrusted cached release")
	}
	pinned = true
	return func() { windows.CloseHandle(h); unpin() }, nil
}

const configScriptName = "config.cmd"

func configCommand(ctx context.Context, script string, args []string) (*exec.Cmd, error) {
	root := filepath.Dir(script)
	// Upstream's batch preamble inserts its own directory into a single-quoted
	// PowerShell literal. Only pass directory spellings safe in both shells.
	if !windowsBatchDirectory.MatchString(root) {
		return nil, errors.New("runner directory contains batch metacharacters")
	}
	if err := config.SystemTrust().CheckPath(script); err != nil {
		return nil, err
	}
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	args, err = windowsConfigArgs(args, filepath.VolumeName(sys))
	if err != nil {
		return nil, err
	}
	for i, arg := range args {
		if arg == "--work" {
			if err := config.SystemTrust().CheckPath(filepath.Dir(args[i+1])); err != nil {
				return nil, err
			}
			if err := config.SystemTrust().CheckPath(args[i+1]); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
	}
	cmd := exec.CommandContext(ctx, filepath.Join(sys, "cmd.exe"), append([]string{"/d", "/v:off", "/c", `.\config.cmd`}, args...)...)
	return cmd, nil
}

func restrictConfig(cmd *exec.Cmd) (func(), error) {
	if !insideHost() {
		return nil, errors.New("registration requires the runner host")
	}
	// Run only from the verified private configuration tree, which carries
	// the host integrity label. Every script and DLL there was extracted by
	// the host; CI jobs have never had write access.
	unpin, err := pinDirectories(cmd.Dir)
	if err != nil {
		return nil, err
	}
	pinned := false
	defer func() {
		if !pinned {
			unpin()
		}
	}()
	h, err := readPrivateDirectory(cmd.Dir)
	if err != nil {
		return nil, err
	}
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	profile := filepath.Join(cmd.Dir, ".agentsmith-config-profile")
	if err := os.MkdirAll(profile, 0700); err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	win, err := windows.GetWindowsDirectory()
	if err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	ps := filepath.Join(sys, "WindowsPowerShell", "v1.0")
	cmd.Env = []string{"SYSTEMROOT=" + win, "WINDIR=" + win, "SYSTEMDRIVE=" + filepath.VolumeName(win), "COMSPEC=" + filepath.Join(sys, "cmd.exe"), "PATH=" + sys + ";" + ps, "PATHEXT=.COM;.EXE;.BAT;.CMD", "PSModulePath=" + filepath.Join(ps, "Modules"), "USERPROFILE=" + profile, "APPDATA=" + profile, "LOCALAPPDATA=" + profile, "HOME=" + profile, "TEMP=" + profile, "TMP=" + profile}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW, CmdLine: windows.EscapeArg(cmd.Path) + ` /d /v:off /s /c ""` + filepath.Join(cmd.Dir, configScriptName) + `" ` + strings.Join(cmd.Args[5:], " ") + `"`}
	pinned = true
	return func() { windows.CloseHandle(h); unpin() }, nil
}
