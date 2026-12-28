package api

import (
	"go/ast"
	"go/parser"
	"go/token"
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
	if codes != len(pauseCodes)-1 || states != 4 { // one of them is ours: other
		t.Fatalf("the command has %d codes and %d states, known are %d codes", codes, states, len(pauseCodes)-1)
	}
}

func goodLook(state string) PauseLook {
	return PauseLook{State: state, ID: strings.Repeat("a", 32), Boot: "0123456789ab", UptimeS: 100, At: time.Unix(1_800_000_000, 0)}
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
		"no command carries nothing": {with(PauseNoCommand, func(l *PauseLook) { l.Reason, l.Code, l.FrozenFor = "x", "busy", 7 }),
			with(PauseNoCommand, func(l *PauseLook) { l.ID = "" })},
	} {
		if got := tc.in.Checked(); got != tc.want {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, tc.want)
		}
	}
}
