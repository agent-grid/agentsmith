package pause

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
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

// readFrozen asks the kernel, in /sys/fs/cgroup. A cgroup that is gone holds
// nothing.
func readFrozen(cgroupfs fs.FS, cgroup string) (bool, error) {
	data, err := fs.ReadFile(cgroupfs, strings.TrimPrefix(cgroup, "/")+"/cgroup.events")
	if ended(err) || errors.Is(err, syscall.ENODEV) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, "frozen "); ok {
			return value != "0", nil
		}
	}
	return false, errors.New("the kernel can't freeze")
}

// readUptime reads /proc/uptime, which counts the time asleep too. The timer
// does not, so a pause never lasts longer than its state says.
func readUptime(data []byte) (float64, error) {
	first, _, _ := strings.Cut(string(data), " ")
	return strconv.ParseFloat(first, 64)
}

const unitProperties = "Id,LoadState,ActiveState,SubState,User,MainPID,ControlGroup,ConditionResult,ConditionTimestampMonotonic"

// parseUnits reads the output of systemctl show for unitProperties: lines of
// name=value, and an empty one between two units.
func parseUnits(out []byte) (map[string]unit, error) {
	units := map[string]unit{}
	for _, block := range strings.Split(strings.TrimSpace(string(out)), "\n\n") {
		v := map[string]string{}
		for _, line := range strings.Split(block, "\n") {
			name, value, _ := strings.Cut(line, "=")
			v[name] = value
		}
		if v["LoadState"] == "not-found" && v["ActiveState"] == "inactive" {
			continue // only named by another unit
		}
		main, err := strconv.Atoi(v["MainPID"])
		if err != nil || v["Id"] == "" || v["ActiveState"] == "" {
			return nil, errors.New("systemctl show: not in the known form")
		}
		units[v["Id"]] = unit{Active: v["ActiveState"], Sub: v["SubState"], User: v["User"], Main: main, Cgroup: v["ControlGroup"],
			Kept: v["ConditionResult"] == "no" && v["ConditionTimestampMonotonic"] != "" && v["ConditionTimestampMonotonic"] != "0"}
	}
	return units, nil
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

// parseCondition reads what busctl says of a unit's properties
// NeedDaemonReload and Conditions. It is nil if systemd, as it works now and
// would after a restart, starts the unit only without the hold.
func parseCondition(out []byte) error {
	d := json.NewDecoder(bytes.NewReader(out))
	var reload struct{ Data *bool }
	var conditions struct{ Data [][]any }
	if err := errors.Join(d.Decode(&reload), d.Decode(&conditions)); err != nil || reload.Data == nil {
		return errors.New("busctl: not in the known form")
	}
	if *reload.Data {
		return errors.New("systemd has not read its unit files again")
	}
	for _, c := range conditions.Data {
		// Type, "one of these is enough", negated, parameter, last result.
		if len(c) == 5 && c[0] == "ConditionPathExists" && c[1] == false && c[2] == true && c[3] == stateDir+"/"+holdName {
			return nil
		}
	}
	return errors.New("the unit does not have the start condition")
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

// What a listener writes when it takes a job or is about to, and when it has
// none any more: at its start, once the end of a job was reported, and when
// GitHub did not give it the job after all. This is from the runner's source, in
// six versions from 2.320.0 to 2.339.1. What follows these words can be
// anybody's text, such as the name of a job, so they count at their place only.
const stamp = `[0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}Z`

var (
	takenRE = regexp.MustCompile(`^\[` + stamp + ` [A-Z ]{4} (?:` +
		`(?:Broker)?MessageListener\] (?:Acknowledging runner request '|Received job status event\. JobState: Busy$)|` +
		`Runner\] Received job message of length |` +
		`JobDispatcher\] Job request [0-9]+ for plan |` +
		`Terminal\] WRITE LINE: ` + stamp + `: Running job: )`)
	freeRE = regexp.MustCompile(`^\[` + stamp + ` [A-Z ]{4} (?:` +
		`(?:Broker)?MessageListener\] Received job status event\. JobState: Online$|` +
		`Runner\] (?:Skipping message Job\. |Caught exception from acquiring job message: )|` +
		`Terminal\] WRITE LINE: ` + stamp + `: Listening for Jobs$)`)
)

// lastEntry tells from the last of these lines whether a listener has a job.
// A line that is not finished may be one of them, so it leaves that open.
func lastEntry(log []byte) string {
	if !bytes.HasSuffix(log, []byte("\n")) {
		return acceptedUnknown
	}
	for len(log) > 0 {
		log = log[:len(log)-1]
		start := bytes.LastIndexByte(log, '\n') + 1
		switch line := log[start:]; {
		case takenRE.Match(line):
			return acceptedYes
		case freeRE.Match(line):
			return acceptedNo
		}
		log = log[:start]
	}
	return acceptedUnknown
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
