package pause

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestParseOwner(t *testing.T) {
	want := newFake(t).file
	want.Reviewed = []reviewed{{Path: "/etc/cron.daily/logs", SHA256: strings.Repeat("0a", 32)}, {"/etc/firewall.conf", strings.Repeat("1b", 32), true}}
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
		"a review of no path":         func(o *owner) { o.Reviewed[0].Path = "logs" },
		"one of a path that goes up":  func(o *owner) { o.Reviewed[0].Path = "/etc/cron.daily/../passwd" },
		"one without a checksum":      func(o *owner) { o.Reviewed[1].SHA256 = "" },
		"one in capital letters":      func(o *owner) { o.Reviewed[1].SHA256 = strings.Repeat("1B", 32) },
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

// A pause keeps a copy of the owner's file in its state. A seal compares that
// with the file, so it must come back as it was, however the file puts it.
func TestTheCopyOfTheOwnersFileIsEqual(t *testing.T) {
	data, err := json.Marshal(newFake(t).file)
	if err != nil {
		t.Fatal(err)
	}
	good := strings.Replace(string(data), `,"reviewed":null`, "", 1)
	sum := strings.Repeat("0a", 32)
	for name, list := range map[string]string{
		"no list":       "",
		"null":          `,"reviewed":null`,
		"an empty list": `,"reviewed":[]`,
		"files":         `,"reviewed":[{"path":"/etc/a","sha256":"` + sum + `"},{"path":"/etc/b","sha256":"` + sum + `","metadata":true}]`,
	} {
		o, err := parseOwner([]byte(strings.Replace(good, `"v":1`, `"v":1`+list, 1)))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		data, err := json.Marshal(state{V: 1, Open: &pause{Owner: o}})
		if err != nil {
			t.Fatal(err)
		}
		var back state
		if err := strict(data, &back); err != nil || !reflect.DeepEqual(back.Open.Owner, o) {
			t.Errorf("%s: %+v, %v; want %+v", name, back.Open, err, o)
		}
	}
}
