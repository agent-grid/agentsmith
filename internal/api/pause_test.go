package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Every code and state of the command is known here: one that is missing would
// be shown as "other", or as no answer.
func TestPauseKnowsWhatTheCommandSays(t *testing.T) {
	codes, states := 0, 0
	for _, file := range []string{"pause.go", "main_linux.go"} {
		f, err := parser.ParseFile(token.NewFileSet(), "../pause/"+file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			v, ok := n.(*ast.ValueSpec)
			if !ok || len(v.Values) != 1 {
				return true
			}
			lit, ok := v.Values[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			value, _ := strconv.Unquote(lit.Value)
			switch name := v.Names[0].Name; {
			case strings.HasPrefix(name, "code"):
				codes++
				if !slices.Contains(pauseCodes, value) {
					t.Errorf("code %q is not known", value)
				}
			case strings.HasPrefix(name, "state") && name != "stateDir":
				states++
				look := goodLook(value)
				if got := look.Checked(); got != look {
					t.Errorf("state %q: %+v", value, got)
				}
			}
			return true
		})
	}
	if codes < 40 || states != 4 {
		t.Fatalf("found only %d codes and %d states of the command", codes, states)
	}
}

func goodLook(state string) PauseLook {
	killed := ""
	if (PauseLook{State: state}).Open() {
		killed = PauseKilledNo
	}
	return PauseLook{State: state, Killed: killed, ID: strings.Repeat("a", 32), Boot: "0123456789ab", UptimeS: 100, At: time.Unix(1_800_000_000, 0)}
}

func TestPauseLookChecked(t *testing.T) {
	with := func(state string, change func(*PauseLook)) PauseLook {
		l := goodLook(state)
		change(&l)
		return l
	}
	unknown := func(reason string) PauseLook {
		return PauseLook{State: PauseUnknown, Reason: reason, Boot: "0123456789ab", UptimeS: 100, At: goodLook("").At}
	}
	noBoot := unknown(PauseBadAnswer)
	noBoot.Boot = ""
	noUptime := unknown(PauseBadAnswer)
	noUptime.UptimeS = 0
	for name, tc := range map[string]struct{ in, want PauseLook }{
		"first state, no pause yet": {with(PauseIdle, func(l *PauseLook) { l.ID = "" }), with(PauseIdle, func(l *PauseLook) { l.ID = "" })},
		"sealed, state lost": {with(PauseSealed, func(l *PauseLook) { l.ID, l.Code = "", "thaw_failed" }),
			with(PauseSealed, func(l *PauseLook) { l.ID, l.Code = "", "thaw_failed" })},
		"a new code is kept as other": {with(PauseSealed, func(l *PauseLook) { l.Code = "new_code" }), with(PauseSealed, func(l *PauseLook) { l.Code = PauseOtherCode })},
		"a new state":                 {goodLook("melting"), unknown(PauseBadAnswer)},
		"not a wire state":            {goodLook(PauseNotReported), unknown(PauseBadAnswer)},
		"no state":                    {goodLook(""), unknown(PauseBadAnswer)},
		"idle with a code":            {with(PauseIdle, func(l *PauseLook) { l.Code = "thaw_failed" }), unknown(PauseBadAnswer)},
		"idle and frozen":             {with(PauseIdle, func(l *PauseLook) { l.FrozenFor = 1 }), unknown(PauseBadAnswer)},
		"paused without an id":        {with(PausePaused, func(l *PauseLook) { l.ID = "" }), unknown(PauseBadAnswer)},
		"an id that is text":          {with(PausePaused, func(l *PauseLook) { l.ID = "../../x" }), unknown(PauseBadAnswer)},
		"a negative time":             {with(PausePaused, func(l *PauseLook) { l.FrozenFor = -1 }), unknown(PauseBadAnswer)},
		"a huge time":                 {with(PausePaused, func(l *PauseLook) { l.FrozenFor = 1 << 60 }), unknown(PauseBadAnswer)},
		"idle of no boot":             {with(PauseIdle, func(l *PauseLook) { l.Boot = "somewhere" }), noBoot},
		"idle of no time":             {with(PauseIdle, func(l *PauseLook) { l.UptimeS = 0 }), noUptime},
		"unknown for a new reason":    {with(PauseUnknown, func(l *PauseLook) { l.Reason = "because" }), unknown(PauseBadAnswer)},
		"unknown carries nothing":     {with(PauseUnknown, func(l *PauseLook) { l.Reason, l.Code, l.FrozenFor = PauseTimeout, "busy", 7 }), unknown(PauseTimeout)},
		"a pause may be about to begin": {with(PauseIdle, func(l *PauseLook) { l.Code = PauseWorking }), func() PauseLook {
			l := unknown(PauseNoState)
			l.Code, l.Killed = PauseWorking, PauseKilledUnknown
			return l
		}()},
		"an older command doesn't say whether they were ended": {with(PauseSealed, func(l *PauseLook) { l.Killed = "" }), with(PauseSealed, func(l *PauseLook) { l.Killed = PauseKilledUnknown })},
		"a new word for ended":                                 {with(PauseSealed, func(l *PauseLook) { l.Killed = "maybe" }), with(PauseSealed, func(l *PauseLook) { l.Killed = PauseKilledUnknown })},
		"not ended, but then":                                  {with(PausePaused, func(l *PauseLook) { l.KilledAgo = 5 }), with(PausePaused, func(l *PauseLook) { l.Killed = PauseKilledUnknown })},
		"idle, and runners ended":                              {with(PauseIdle, func(l *PauseLook) { l.Killed = PauseKilledYes }), unknown(PauseBadAnswer)},
		"the way back only undoing":                            {with(PausePaused, func(l *PauseLook) { l.UndoingFor = 3 }), goodLook(PausePaused)},
		"undoing":                                              {with(PauseUndoing, func(l *PauseLook) { l.UndoingFor = 3 }), with(PauseUndoing, func(l *PauseLook) { l.UndoingFor = 3 })},
		"a huge time of the way back":                          {with(PauseUndoing, func(l *PauseLook) { l.UndoingFor = 1 << 60 }), goodLook(PauseUndoing)},
		"no command carries nothing": {with(PauseNoCommand, func(l *PauseLook) { l.Reason, l.Code, l.FrozenFor = "x", "busy", 7 }),
			with(PauseNoCommand, func(l *PauseLook) { l.ID = "" })},
	} {
		if got := tc.in.Checked(); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, tc.want)
		}
	}
}

// What is new or missing in the last pause becomes unknown, and is shown.
func TestPauseEndedChecked(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	good := func(change func(*PauseEnded)) *PauseEnded {
		e := &PauseEnded{How: "timer", ID: strings.Repeat("b", 32), Boot: "0123456789ab", Runners: []int64{101, 102}, EndedAgo: 12,
			EndedAtUnreliable: at, Killed: PauseKilledYes, KilledAgo: 95, KilledAtUnreliable: at}
		if change != nil {
			change(e)
		}
		return e
	}
	for name, tc := range map[string]struct{ in, want *PauseEnded }{
		"all of it":           {good(nil), good(nil)},
		"missing":             {nil, nil},
		"a new how":           {good(func(e *PauseEnded) { e.How = "melted" }), good(func(e *PauseEnded) { e.How = PauseHowUnknown })},
		"no how":              {good(func(e *PauseEnded) { e.How = "" }), good(func(e *PauseEnded) { e.How = PauseHowUnknown })},
		"none, but one":       {good(func(e *PauseEnded) { e.How = PauseHowNone }), good(func(e *PauseEnded) { e.How = PauseHowUnknown })},
		"none":                {&PauseEnded{How: PauseHowNone}, &PauseEnded{How: PauseHowNone, Killed: PauseKilledNo}},
		"a new code":          {good(func(e *PauseEnded) { e.How, e.Code = "refused", "new_code" }), good(func(e *PauseEnded) { e.How, e.Code = "refused", PauseOtherCode })},
		"a new outcome":       {good(func(e *PauseEnded) { e.Outcome = "exploded" }), good(func(e *PauseEnded) { e.Outcome = PauseHowUnknown })},
		"an id that is text":  {good(func(e *PauseEnded) { e.ID = "/home/runner" }), good(func(e *PauseEnded) { e.ID = "" })},
		"a boot that is text": {good(func(e *PauseEnded) { e.Boot = "/home/runner" }), good(func(e *PauseEnded) { e.Boot = "" })},
		"a runner without id": {good(func(e *PauseEnded) { e.Runners = []int64{101, 0} }), good(func(e *PauseEnded) { e.Runners = nil })},
		"too many runners":    {good(func(e *PauseEnded) { e.Runners = slices.Repeat([]int64{1}, 65) }), good(func(e *PauseEnded) { e.Runners = nil })},
		"times out of range":  {good(func(e *PauseEnded) { e.EndedAgo, e.KilledAgo = -1, 1<<60 }), good(func(e *PauseEnded) { e.EndedAgo, e.KilledAgo = 0, 0 })},
		"killed is missing": {good(func(e *PauseEnded) { e.Killed = "" }), good(func(e *PauseEnded) {
			e.Killed, e.KilledAgo, e.KilledAtUnreliable = PauseKilledUnknown, 0, time.Time{}
		})},
	} {
		if got := goodLook(PauseIdle); true {
			got.Last = tc.in
			if got = got.Checked(); got.State != PauseIdle || !reflect.DeepEqual(got.Last, tc.want) {
				t.Errorf("%s:\n got %+v\nwant %+v", name, got.Last, tc.want)
			}
		}
	}
	l := PauseLook{State: PauseUnknown, Reason: PauseNoState, Code: "state_failed", Last: good(nil), Killed: PauseKilledYes, KilledAgo: 4}
	if got := l.Checked(); !reflect.DeepEqual(got, l) {
		t.Errorf("a lost state keeps what is known: %+v", got)
	}
}
