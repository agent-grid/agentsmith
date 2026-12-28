package pause

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

const (
	logAt    = "2026-01-02 03:04:05Z"
	logFree  = "[" + logAt + " INFO Terminal] WRITE LINE: " + logAt + ": Listening for Jobs\n"
	logTaken = "[" + logAt + " INFO JobDispatcher] Job request 7 for plan 1-2 job 3-4 received.\n"
	logOver  = "[" + logAt + " INFO BrokerMessageListener] Received job status event. JobState: Online\n"
)

func init() {
	events["a job is accepted"] = func(f *fake) { f.accept(serviceB) }
	events["the log goes"] = func(f *fake) { f.writes(serviceB, "") }
	looks = append(looks, "Log")
}

// writes gives the listener of a service another log. An empty one can't be
// read. Until then it has just started.
func (f *fake) writes(service, log string) {
	if l := f.listener(service); l.PID != 0 {
		if f.logs == nil {
			f.logs = map[int]string{}
		}
		f.logs[l.PID] = log
	}
}

func (f *fake) Log(listener proc) ([]byte, error) {
	log, other := f.logs[listener.PID]
	if err := f.step("Log"); err != nil || other && log == "" {
		return nil, errors.Join(err, errors.New("no log"))
	}
	if !other {
		log = logFree
	}
	return []byte(log), nil
}

// accept lets the listener take a job whose worker is not there yet.
func (f *fake) accept(service string) {
	if f.awake(f.listener(service)) {
		f.writes(service, logFree+logTaken)
	}
}

func (f *fake) took(service string) bool {
	return strings.HasSuffix(f.logs[f.listener(service).PID], logTaken)
}

// A pause is refused at the first look, before anything has an effect.
func TestTheLogBeforeAPause(t *testing.T) {
	refused(t, func(f *fake) { f.accept(serviceB) }, codeRunnerBusy)
	refused(t, func(f *fake) { f.writes(serviceB, "") }, codeAccepted)
	refused(t, func(f *fake) { f.writes(serviceB, "["+logAt+" INFO Runner] x\n") }, codeAccepted)
	refused(t, func(f *fake) { f.fail["Log"] = errors.New("no answer in time") }, codeAccepted)

	f := newFake(t)
	f.accept(serviceB)
	if a := f.ask(doPause); a.Runner != 12 {
		t.Fatalf("%+v", a)
	}
	f = newFake(t)
	f.writes(serviceB, logFree+logTaken+logOver) // a job that is over
	f.want(f.ask(doPause), statePaused, "")
}

// A job that is accepted right before the stop is seen after it, and the
// listener goes on before anything is frozen.
func TestTheLogAfterTheStop(t *testing.T) {
	for code, do := range map[string]func(*fake){
		codeRunnerBusy: at("Stop", func(f *fake) { f.accept(serviceA) }),
		codeAccepted:   at("Freeze", events["the log goes"]),
	} {
		f := newFake(t)
		do(f)
		f.want(f.ask(doPause), stateIdle, code)
		f.hook = nil
		if code == codeRunnerBusy && slices.Contains(f.steps, "Freeze") {
			t.Fatal("something was frozen")
		}
		f.works(code)
	}
}

// What the log shows is said in a status, and rules out a seal.
func TestTheLogDuringAPause(t *testing.T) {
	for log, want := range map[string]struct{ accepted, code string }{
		logFree:                      {acceptedNo, ""},
		logFree + logTaken:           {acceptedYes, codeRunnerBusy},
		"":                           {acceptedUnknown, codeAccepted},
		logFree + logTaken + logOver: {acceptedNo, ""},
	} {
		f := newFake(t)
		f.ask(doPause)
		f.writes(serviceB, log)
		a := f.status()
		f.want(a, statePaused, want.code)
		if does(a) != "11 frozen, 12 frozen" || a.Runners[0].Accepted != acceptedNo || a.Runners[1].Accepted != want.accepted {
			t.Fatalf("%q: %+v", log, a)
		}
		if want.code == "" {
			f.want(f.ask(doSeal), stateSealed, "")
			continue
		}
		f.want(f.ask(doSeal), stateIdle, want.code)
		if slices.Contains(f.steps, "Hold") {
			t.Fatal("a hold was written")
		}
		f.works("not sealed")
	}

	// Nothing is said of a runner that has no listener.
	f := newFake(t)
	f.ask(doPause)
	f.end(serviceB)
	if a := f.status(); a.Runners[0].Accepted != acceptedNo || a.Runners[1].Accepted != "" {
		t.Fatalf("%+v", a)
	}
}

// Each log may take until its time limit, and the timer waits for the lock. So
// no further one is read once a pause is out of the question.
func TestLogsThatHang(t *testing.T) {
	f := newFake(t)
	f.ask(doPause)
	f.writes(serviceA, "")
	f.steps = nil
	f.want(f.status(), statePaused, codeAccepted)
	n := 0
	for _, call := range f.steps {
		if call == "Log" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d logs were read", n)
	}
}

// The lines are those of the runner's own source.
func TestLastEntry(t *testing.T) {
	line := func(level, source, text string) string {
		return "[" + logAt + " " + level + " " + source + "] " + text + "\n"
	}
	const free, busy, other = acceptedNo, acceptedYes, acceptedUnknown
	online := line("INFO", "BrokerMessageListener", "Received job status event. JobState: Online")
	taken := line("INFO", "JobDispatcher", "Job request 7 for plan 1-2 job 3-4 received.")
	for text, want := range map[string]string{
		line("INFO", "Terminal", "WRITE LINE: "+logAt+": Listening for Jobs"): free,
		online: free,
		line("INFO", "MessageListener", "Received job status event. JobState: Online"):                              free,
		line("INFO", "Runner", "Skipping message Job. Job not found"):                                               free,
		line("ERR ", "Runner", "Caught exception from acquiring job message: System.Net.Http.HttpRequestException"): free,

		taken: busy,
		line("INFO", "BrokerMessageListener", "Acknowledging runner request '0a-1b'."):                busy,
		line("INFO", "MessageListener", "Acknowledging runner request '0a-1b'."):                      busy,
		line("INFO", "Runner", "Received job message of length 4711 from service, with hash 'ab'"):    busy,
		line("INFO", "BrokerMessageListener", "Received job status event. JobState: Busy"):            busy,
		line("INFO", "MessageListener", "Received job status event. JobState: Busy"):                  busy,
		line("INFO", "Terminal", "WRITE LINE: "+logAt+": Running job: build"):                         busy,
		line("INFO", "Terminal", "WRITE LINE: "+logAt+": Running job: "+logAt+": Listening for Jobs"): busy,

		// None of these says anything.
		"":   other,
		"\n": other,
		line("INFO", "Runner", "Received job status event. JobState: Online"):                                      other,
		line("INFO", "BrokerMessageListener", "Received job status event. JobState: Offline"):                      other,
		line("INFO", "BrokerMessageListener", "Received job status event. JobState: Online or so"):                 other,
		line("INFO", "JobDispatcher", "Job request 3-4 processed succeed."):                                        other,
		line("INFO", "Terminal", "WRITE LINE: "+logAt+": Job Listening for Jobs completed with result: Succeeded"): other,
		line("INFO", "Terminal", "WRITE LINE: "+logAt+": Listening for Jobs or so"):                                other,
		line("INFO", "Terminal", "WRITE LINE: x "+logAt+": Listening for Jobs"):                                    other,
		"x " + online: other,

		// The last one counts, whatever else comes after it.
		online + taken: busy,
		taken + online: free,
		online + taken + line("INFO", "HostContext", "Well known directory") + "   at System.Net\n\n": busy,
		taken + online + "   at " + taken: free,

		// A line that isn't finished could be one of them.
		online + strings.TrimSuffix(taken, "\n"):       other,
		online + "[" + logAt + " INFO JobDispatcher] ": other,
	} {
		if got := lastEntry([]byte(text)); got != want {
			t.Errorf("%q: %s, want %s", text, got, want)
		}
	}
}
