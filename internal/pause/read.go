package pause

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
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

const unitProperties = "Id,LoadState,ActiveState,SubState,User,MainPID,ControlGroup,Job," +
	"NeedDaemonReload,ExecConditionEx,Conflicts,ConflictedBy,StopPropagatedFrom,PartOf,BindsTo"

// loadedCondition begins what systemctl show says of the start condition in
// ExecConditionEx: the program, its arguments and no flags. One of those lets
// the service start whatever the program says, another runs it as root.
const loadedCondition = "{ path=/usr/bin/test ; argv[]=" + startCondition + " ; flags= ; "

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
		main, err := strconv.Atoi(v["MainPID"])
		if err != nil || v["Id"] == "" || v["ActiveState"] == "" {
			return nil, errors.New("systemctl show: not in the known form")
		}
		units[v["Id"]] = unit{Active: v["ActiveState"], Sub: v["SubState"], User: v["User"], Main: main, Cgroup: v["ControlGroup"],
			Job: v["Job"] != "", Guarded: guarded && v["NeedDaemonReload"] == "no", Tied: tied(v)}
	}
	return units, nil
}

// tied tells whether systemd would stop a service because another unit stops,
// or because one starts. That it has to end with the machine is normal. What
// systemctl show does not know is not taken for "none".
func tied(v map[string]string) bool {
	for _, link := range []string{"ConflictedBy", "StopPropagatedFrom", "PartOf", "BindsTo"} {
		if names, known := v[link]; !known || names != "" {
			return true
		}
	}
	return v["Conflicts"] != "" && v["Conflicts"] != "shutdown.target"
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

// parseSudo reads `sudo -l -U`. Only a clear no counts as one.
func parseSudo(out string) (bool, error) {
	switch {
	case strings.Contains(out, "may run the following"):
		return true, nil
	case strings.Contains(out, "not allowed to run sudo"):
		return false, nil
	}
	return false, errors.New("sudo -l: not in the known form")
}
