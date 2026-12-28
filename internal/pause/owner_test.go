package pause

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestParseOwner(t *testing.T) {
	want := newFake(t).file
	good, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := parseOwner(good); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v, %v", got, err)
	}
	for name, change := range map[string]func(*owner){
		"another version":             func(o *owner) { o.V = 2 },
		"no host":                     func(o *owner) { o.Host = "" },
		"no agent account":            func(o *owner) { o.AgentUser = "" },
		"an agent that is root":       func(o *owner) { o.AgentUser = "root" },
		"no scaler":                   func(o *owner) { o.Scaler = signer{} },
		"a key that is too short":     func(o *owner) { o.Scaler.Key = o.Scaler.Key[1:] },
		"no operator":                 func(o *owner) { o.Operators = nil },
		"one name for two":            func(o *owner) { o.Operators[0].Name = o.Scaler.Name },
		"one key for two":             func(o *owner) { o.Operators[0].Key = o.Scaler.Key },
		"no gate":                     func(o *owner) { o.Gate = "" },
		"a gate that isn't a path":    func(o *owner) { o.Gate = "local-work" },
		"a gate through a folder up":  func(o *owner) { o.Gate = "/usr/local/sbin/../x" },
		"no runners":                  func(o *owner) { o.Runners = nil },
		"another service":             func(o *owner) { o.Runners[0].Service = "ssh.service" },
		"a service with a wildcard":   func(o *owner) { o.Runners[0].Service = "actions.runner.*.service" },
		"no id":                       func(o *owner) { o.Runners[0].ID = 0 },
		"no scope":                    func(o *owner) { o.Runners[0].Scope = "" },
		"a service that is twice":     func(o *owner) { o.Runners[1].Service = o.Runners[0].Service },
		"a runner's id that is twice": func(o *owner) { o.Runners[1].ID = o.Runners[0].ID },
	} {
		var o owner
		if err := json.Unmarshal(good, &o); err != nil {
			t.Fatal(err)
		}
		change(&o)
		data, _ := json.Marshal(o)
		if _, err := parseOwner(data); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, data := range map[string]string{
		"empty":              "",
		"an unknown field":   strings.Replace(string(good), `"v":1`, `"v":1,"hands_off":"/x"`, 1),
		"runners twice":      strings.Replace(string(good), `"v":1`, `"v":1,"runners":[]`, 1),
		"a field below it":   strings.Replace(string(good), `"scope"`, `"scope":"a","scope"`, 1),
		"something after it": string(good) + "{}",
	} {
		if _, err := parseOwner([]byte(data)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
