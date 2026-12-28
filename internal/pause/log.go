package pause

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"syscall"
)

// The look into the listeners' own logs, in the folder _diag of a runner, is in
// the files log*.go and nowhere else. It has one caller, look.

// Whether the log of a listener shows a job that it has taken and not
// finished. The runner's account can write to that log, so a yes and an
// unknown refuse, and a no allows nothing.
const (
	acceptedYes     = "yes"
	acceptedNo      = "no"
	acceptedUnknown = "unknown"

	codeAccepted = "accepted_unknown" // the log does not say
)

// logs notes what the log of each listener shows. A stopped listener may hold a
// job of which no process is there yet. The first one that shows a job, or does
// not say, is the refusal. The others are not read then, as each may take until
// its time limit and the timer needs the lock too.
func (e *engine) logs(o owner, runners []sight) error {
	for i := range runners {
		s := &runners[i]
		n := slices.IndexFunc(s.procs, func(q proc) bool { return listenerRE.MatchString(q.Exe) })
		if n < 0 {
			continue // idle says that it is missing
		}
		log, err := e.sys.Log(s.procs[n])
		if err == nil {
			s.accepted = lastEntry(log)
		} else {
			s.accepted = acceptedUnknown
		}
		switch s.accepted {
		case acceptedYes:
			return refuse(codeRunnerBusy).of(o.Runners[i].ID).because(errors.New("its log shows a job"))
		case acceptedUnknown:
			if err == nil {
				err = errors.New("its log shows neither a job nor the end of one")
			}
			return refuse(codeAccepted).of(o.Runners[i].ID).because(err)
		}
	}
	return nil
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

// maxLog is how much of a listener's log is read. The runner begins a new file
// after 8 MB.
const maxLog = 8 << 20

var logRE = regexp.MustCompile(`^(/.+)/_diag/Runner_[0-9]{8}-[0-9]{6}-utc\.log$`)

// readLog reads the end of the log that a listener has open. The runner's
// account owns the file and the folders above it. So the file is found and
// opened through the process itself, in /proc: no name and no link that this
// account can change leads anywhere, and it must be a plain file.
func readLog(procfs string, listener proc) ([]byte, error) {
	exe := listenerRE.FindStringSubmatch(listener.Exe)
	dir := filepath.Join(procfs, strconv.Itoa(listener.PID), "fd")
	open, err := os.ReadDir(dir)
	if exe == nil || err != nil {
		return nil, errors.New("the listener's open files can't be read")
	}
	var logs []string
	for _, o := range open {
		file := filepath.Join(dir, o.Name())
		to, _ := os.Readlink(file)
		if m := logRE.FindStringSubmatch(to); m != nil && m[1] == exe[1] {
			logs = append(logs, file)
		}
	}
	if len(logs) != 1 {
		return nil, fmt.Errorf("the listener has %d logs open", len(logs))
	}
	f, err := os.OpenFile(logs[0], os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, errors.New("the listener's log can't be opened")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("the listener's log is not a file")
	}
	from := max(0, info.Size()-maxLog)
	data, err := io.ReadAll(io.NewSectionReader(f, from, maxLog))
	if err != nil {
		return nil, errors.New("the listener's log can't be read")
	}
	if from > 0 { // that is in the middle of a line
		_, data, _ = bytes.Cut(data, []byte("\n"))
	}
	return data, nil
}
