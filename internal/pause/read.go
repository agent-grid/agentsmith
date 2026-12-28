package pause

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// This file reads what Linux and systemd say. What isn't in the known form is
// an error, not a guess.

// readProcs reads every process from /proc. One that ends meanwhile is left
// out.
func readProcs(procfs fs.FS) ([]proc, error) {
	entries, err := fs.ReadDir(procfs, ".")
	if err != nil {
		return nil, err
	}
	var all []proc
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		p, err := readProc(procfs, pid)
		if ended(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("process %d: %w", pid, err)
		}
		all = append(all, p)
	}
	if len(all) == 0 {
		return nil, errors.New("no processes")
	}
	return all, nil
}

func ended(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) || errors.Is(err, errGone)
}

func readProc(procfs fs.FS, pid int) (proc, error) {
	dir := strconv.Itoa(pid)
	letter, parent, start, err := readStat(procfs, dir)
	if err != nil {
		return proc{}, err
	}
	p := proc{PID: pid, Parent: parent, Start: start, Dead: letter == "Z" || letter == "X"}
	if letter == "T" {
		if p.Stopped, err = allStopped(procfs, dir); err != nil {
			return proc{}, err
		}
	}
	if p.UIDs, p.Groups, err = readIDs(procfs, dir); err != nil {
		return proc{}, err
	}
	cgroups, err := fs.ReadFile(procfs, dir+"/cgroup")
	if err != nil {
		return proc{}, err
	}
	for _, line := range strings.Split(string(cgroups), "\n") {
		if name, ok := strings.CutPrefix(line, "0::"); ok {
			p.Cgroup = name
		}
	}
	// A kernel thread and an ended process have none.
	if p.Exe, err = fs.ReadLink(procfs, dir+"/exe"); err != nil && !ended(err) {
		return proc{}, err
	}
	// All of that must have been the same process.
	if _, _, again, err := readStat(procfs, dir); err != nil || again != start {
		return proc{}, errors.Join(errGone, err)
	}
	return p, nil
}

// readStat reads the state, the parent and the start time of a process or
// thread. The name in brackets before them can hold anything, brackets too.
func readStat(procfs fs.FS, dir string) (letter string, parent int, start uint64, err error) {
	data, err := fs.ReadFile(procfs, dir+"/stat")
	if err != nil {
		return "", 0, 0, err
	}
	fields := strings.Fields(string(data[bytes.LastIndexByte(data, ')')+1:]))
	if len(fields) < 20 {
		return "", 0, 0, errors.New("stat is not in the known form")
	}
	parent, err1 := strconv.Atoi(fields[1])
	start, err2 := strconv.ParseUint(fields[19], 10, 64)
	return fields[0], parent, start, errors.Join(err1, err2)
}

func allStopped(procfs fs.FS, dir string) (bool, error) {
	threads, err := fs.ReadDir(procfs, dir+"/task")
	if err != nil {
		return false, err
	}
	for _, t := range threads {
		letter, _, _, err := readStat(procfs, dir+"/task/"+t.Name())
		if err != nil && !ended(err) {
			return false, err
		}
		if err == nil && letter != "T" {
			return false, nil
		}
	}
	return len(threads) > 0, nil
}

func readIDs(procfs fs.FS, dir string) (uids, groups []int, err error) {
	data, err := fs.ReadFile(procfs, dir+"/status")
	if err != nil {
		return nil, nil, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		name, rest, _ := strings.Cut(line, ":")
		if name != "Uid" && name != "Gid" && name != "Groups" {
			continue
		}
		for _, field := range strings.Fields(rest) {
			id, err := strconv.Atoi(field)
			if err != nil {
				return nil, nil, err
			}
			if name == "Uid" {
				uids = append(uids, id)
			} else {
				groups = append(groups, id)
			}
		}
	}
	if len(uids) != 4 || len(groups) < 4 {
		return nil, nil, errors.New("status is not in the known form")
	}
	return uids, groups, nil
}

// readEvent asks the kernel, in /sys/fs/cgroup, about a cgroup and all below
// it: whether it is frozen, or populated, which means that something in it still
// lives. One that is gone is neither, nor is the one of a service that has none.
func readEvent(cgroupfs fs.FS, cgroup, what string) (bool, error) {
	if cgroup == "" {
		return false, nil
	}
	data, err := fs.ReadFile(cgroupfs, strings.TrimPrefix(cgroup, "/")+"/cgroup.events")
	if ended(err) || errors.Is(err, syscall.ENODEV) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, what+" "); ok {
			return value != "0", nil
		}
	}
	return false, errors.New("the kernel does not say " + what)
}

// readUptime reads /proc/uptime, which counts the time asleep too. The timer
// does not, so a pause never lasts longer than its state says.
func readUptime(data []byte) (float64, error) {
	first, _, _ := strings.Cut(string(data), " ")
	return strconv.ParseFloat(first, 64)
}

// parseVersion reads the version of systemd that runs, as in
// Version=255.4-1ubuntu8.
func parseVersion(out string) (int, error) {
	var v int
	_, err := fmt.Sscanf(out, "Version=%d", &v)
	return v, err
}

const unitProperties = "Id,LoadState,ActiveState,SubState,User,MainPID,ControlGroup,Job,NeedDaemonReload," +
	"ExecConditionEx,Conflicts,ConflictedBy,StopPropagatedFrom,PartOf,BindsTo,Requires,Requisite"

// loadedCondition begins what systemctl show says of the start condition in
// ExecConditionEx: the program, its arguments and no flags. One of those lets
// the service start whatever the program says, another runs it as root.
const loadedCondition = "{ path=" + testProgram + " ; argv[]=" + startCondition + " ; flags= ; "

// parseUnits reads the output of systemctl show for unitProperties: lines of
// name=value, and an empty one between two units. A service with several
// conditions has a line for each and needs them all.
func parseUnits(out []byte) (map[string]unit, error) {
	units := map[string]unit{}
	for _, block := range strings.Split(strings.TrimSpace(string(out)), "\n\n") {
		v, guarded := map[string]string{}, false
		for _, line := range strings.Split(block, "\n") {
			name, value, _ := strings.Cut(line, "=")
			v[name] = value
			guarded = guarded || name == "ExecConditionEx" && strings.HasPrefix(value, loadedCondition)
		}
		if v["LoadState"] == "not-found" && v["ActiveState"] == "inactive" {
			continue // only named by another unit
		}
		var main int
		var err error
		if strings.HasSuffix(v["Id"], ".service") { // no other type has one
			main, err = strconv.Atoi(v["MainPID"])
		}
		// What systemctl show does not say is not taken for "none".
		var needs []string
		known := true
		for _, link := range []string{"Requires", "Requisite", "BindsTo", "Job"} {
			names, ok := v[link]
			if known = known && ok; link != "Job" {
				needs = append(needs, unitNames(names)...)
			}
		}
		if err != nil || v["Id"] == "" || v["ActiveState"] == "" || !known {
			return nil, errors.New("systemctl show: not in the known form")
		}
		units[v["Id"]] = unit{Active: v["ActiveState"], Sub: v["SubState"], User: v["User"], Main: main, Cgroup: v["ControlGroup"],
			Job: v["Job"] != "", Guarded: guarded && v["NeedDaemonReload"] == "no", Tied: tied(v), Needs: needs}
	}
	return units, nil
}

// unitNames reads the names in a list that systemctl show prints. One with a
// backslash, as most disks have, stands in quotes and has it twice.
func unitNames(list string) []string {
	return strings.Fields(strings.NewReplacer(`"`, "", `\\`, `\`).Replace(list))
}

// tied tells whether systemd would stop a service because another unit starts,
// or because one stops that the service does not need. What it needs is looked
// at by itself. That it has to end with the machine is normal.
func tied(v map[string]string) bool {
	for _, link := range []string{"ConflictedBy", "StopPropagatedFrom", "PartOf"} {
		if names, known := v[link]; !known || names != "" {
			return true
		}
	}
	own, known := v["Conflicts"]
	return !known || own != "" && own != "shutdown.target"
}

// addInstalled adds the runner services that systemd has a unit file for but
// has not loaded. out is the output of systemctl list-unit-files.
func addInstalled(units map[string]unit, out string) {
	for _, line := range strings.Split(out, "\n") {
		name, _, _ := strings.Cut(line, " ")
		if _, loaded := units[name]; !loaded && strings.HasPrefix(name, runnerService) {
			units[name] = unit{Active: "inactive"}
		}
	}
}

// parseUnitNames reads what systemd answers to ListUnits and ListUnitFiles, as
// busctl prints it: all units but those that nobody can start. Of these, unused
// has the ones that are neither loaded nor started by anything but a person.
func parseUnitNames(loaded, files []byte) (names []string, unused map[string]bool, err error) {
	var units struct{ Data [1][][1]string }     // the name, and more
	var installed struct{ Data [1][][2]string } // the file and its state
	if err := errors.Join(json.Unmarshal(loaded, &units), json.Unmarshal(files, &installed)); err != nil ||
		len(units.Data[0]) == 0 || len(installed.Data[0]) == 0 {
		return nil, nil, errors.New("busctl: not in the known form")
	}
	has := map[string]bool{}
	for _, u := range units.Data[0] {
		has[u[0]] = true
	}
	unused = map[string]bool{}
	for _, f := range installed.Data[0] {
		if f[1] == "masked" || f[1] == "masked-runtime" {
			continue
		}
		// Any instance of a template shows what it runs. This one shows also
		// whether the template can be about a runner.
		name := strings.Replace(path.Base(f[0]), "@.", "@"+runnerService+"x.", 1)
		if !has[name] && f[1] == "disabled" {
			unused[name] = true
		}
		has[name] = true
	}
	return slices.Sorted(maps.Keys(has)), unused, nil
}

// These settings of a service can keep its start condition from seeing the
// hold: they change which files are there for it, or which environment its
// program gets.
var blinding = []string{"PassEnvironment", "PAMName", "RootDirectory", "RootImage", "MountImages", "ExtensionImages", "ExtensionDirectories",
	"BindPaths", "BindReadOnlyPaths", "TemporaryFileSystem", "InaccessiblePaths"}

// parseSysUnit reads all properties of a unit, as busctl prints them. It is
// empty for one that is missing or masked.
func parseSysUnit(out []byte) (sysUnit, error) {
	var reply struct {
		Data [1]map[string]struct{ Data json.RawMessage }
	}
	err := json.Unmarshal(out, &reply)
	has := reply.Data[0]
	get := func(name string, to any) { // a unit of another type may not have it
		if p, ok := has[name]; ok {
			err = errors.Join(err, json.Unmarshal(p.Data, to))
		}
	}
	var u sysUnit
	var state, fragment, source string
	get("Id", &u.Name)
	get("LoadState", &state)
	get("User", &u.User)
	get("Restart", &u.Restart)
	get("KillMode", &u.KillMode)
	get("TimeoutStopUSec", &u.Stop)
	get("WatchdogUSec", &u.Watchdog)
	get("RuntimeMaxUSec", &u.RunLimit)
	for _, name := range []string{"Wants", "Requires", "BindsTo", "Upholds", "OnFailure", "OnSuccess", "Triggers"} {
		var to []string
		get(name, &to)
		u.Starts = append(u.Starts, to...)
	}
	for _, name := range []string{"Conflicts", "PropagatesStopTo"} {
		var to []string
		get(name, &to)
		u.Stops = append(u.Stops, to...)
	}
	get("NeedDaemonReload", &u.Stale)
	for _, name := range blinding {
		if set := string(has[name].Data); set != "" && set != `""` && set != "[]" {
			u.Blinding = append(u.Blinding, name+"=")
		}
	}

	var dynamic, onlyStart bool
	get("DynamicUser", &dynamic)
	get("PermissionsStartOnly", &onlyStart)
	root := !dynamic && (u.User == "" || u.User == "root" || u.User == "0") || onlyStart
	for _, name := range []string{"ExecCondition", "ExecStartPre", "ExecStart", "ExecStartPost", "ExecReload",
		"ExecStopPre", "ExecStop", "ExecStopPost"} {
		if _, ok := has[name+"Ex"]; ok { // the same with its prefixes, such as "+"
			name += "Ex"
		}
		var commands [][3]json.RawMessage
		get(name, &commands)
		for _, c := range commands {
			var program string
			var args, prefixes []string
			err = errors.Join(err, json.Unmarshal(c[0], &program), json.Unmarshal(c[1], &args))
			if strings.HasSuffix(name, "Ex") {
				err = errors.Join(err, json.Unmarshal(c[2], &prefixes))
			}
			if root || slices.ContainsFunc(prefixes, func(p string) bool { return p == "privileged" || p == "no-setuid" || p == "ambient" }) {
				// The first argument is only what the program calls itself.
				u.Commands = append(u.Commands, append([]string{program}, args[min(1, len(args)):]...))
			}
		}
	}

	var env [][1]string
	get("DropInPaths", &u.Files)
	get("FragmentPath", &fragment)
	get("SourcePath", &source)
	get("EnvironmentFiles", &env)
	if len(u.Commands) > 0 || strings.HasPrefix(u.Name, runnerService) {
		for _, e := range env {
			u.Files = append(u.Files, e[0])
		}
	}
	for _, f := range []string{fragment, source} {
		if f != "" {
			u.Files = append(u.Files, f)
		}
	}
	switch {
	case err != nil || u.Name == "" || state == "":
		return sysUnit{}, errors.New("busctl: not in the known form")
	case state != "loaded":
		return sysUnit{}, nil
	}
	return u, nil
}

// parseSockets reads /proc/net/unix, tcp and tcp6: the files of the unix
// sockets, and dockerPort if something listens there.
func parseSockets(unix, tcp string) []string {
	var names []string
	for _, line := range strings.Split(unix, "\n") {
		if fields := strings.Fields(line); len(fields) > 7 && strings.HasPrefix(fields[7], "/") {
			names = append(names, strings.Join(fields[7:], " "))
		}
	}
	for _, line := range strings.Split(tcp, "\n") {
		if fields := strings.Fields(line); len(fields) > 3 && fields[3] == "0A" && strings.HasSuffix(fields[1], ":0947") {
			names = append(names, dockerPort)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// countsHere tells whether file capabilities, read from security.capability,
// count outside of a container: in revision 3 they can belong to the user
// namespace whose root has the uid at the end (linux/capability.h).
func countsHere(caps []byte) bool {
	return len(caps) > 0 && !(len(caps) == 24 && caps[3] == 3 && binary.LittleEndian.Uint32(caps[20:]) != 0)
}

// unitObject is the D-Bus path under which systemd has a unit.
func unitObject(name string) string {
	var b strings.Builder
	b.WriteString("/org/freedesktop/systemd1/unit/")
	for i, c := range []byte(name) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || i > 0 && c >= '0' && c <= '9' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "_%02x", c)
		}
	}
	return b.String()
}

// parseSudo reads `sudo -l -U`. Only a clear no counts as one. The rules are
// what it lists, without the backslashes that older versions put before quotes.
func parseSudo(out string) (may bool, rules []string, err error) {
	_, list, may := strings.Cut(out, "may run the following")
	if !may {
		if !strings.Contains(out, "not allowed to run sudo") {
			err = errors.New("sudo -l: not in the known form")
		}
		return false, nil, err
	}
	for _, line := range strings.Split(list, "\n")[1:] {
		if line = strings.TrimSpace(strings.ReplaceAll(line, `\`, "")); line != "" {
			rules = append(rules, line)
		}
	}
	return true, rules, nil
}
