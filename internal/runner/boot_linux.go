package runner

import "os"

func bootID() (string, error) {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return string(data), err
}

// ProcHidden reads /proc's mount options: hidepid hides other users'
// processes. Options that cannot be read count as hidden. It is a variable,
// as on darwin (where it is nil), so callers can test it for nil on every OS.
var ProcHidden = procHidden

func procHidden() (bool, error) {
	data, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return true, err
	}
	hidden, ok := ParseProcMounts(data)
	if !ok {
		return true, nil
	}
	return hidden, nil
}

// cwdIs reports whether the process runs in root (/proc/<pid>/cwd).
func cwdIs(pid int, root string) bool {
	cwd, err := os.Readlink("/proc/" + itoa(pid) + "/cwd")
	return err == nil && physicalRoot(cwd) == physicalRoot(root)
}
