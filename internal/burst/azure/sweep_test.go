package azure

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/burst"
)

func part(name, install, row, properties string) string {
	return fmt.Sprintf(`{"name":%q,"tags":{"Agentsmith-Burst":%q,"agentsmith-vm":%q},"properties":{%s}}`, name, install, row, properties)
}

func untagged(name string) string { return fmt.Sprintf(`{"name":%q}`, name) }

func noneLive(context.Context) (map[string]bool, error) { return nil, nil }

func (f *fake) parts(nics, addrs, disks string) {
	f.on("GET", nicsPath, reply(200, nics))
	f.on("GET", addrsPath, reply(200, addrs))
	f.on("GET", disksPath, reply(200, disks))
}

func sweep(t *testing.T, p *Provider, live func(context.Context) (map[string]bool, error)) error {
	left, complete, err := p.Sweep(t.Context(), live)
	if complete != (left != nil) {
		t.Errorf("complete %v with %v", complete, left)
	}
	return err
}

func (f *fake) deleted() (out []string) {
	for _, r := range f.sent("DELETE") {
		out = append(out, r.Path)
	}
	return out
}

func TestSweepDeletesOnlyOurLeftovers(t *testing.T) {
	live := burst.VMName(testInstall, "bbbbbbbbbbbb")
	f, p := newFake(t)
	f.parts(page(f.url+nicsPath+"?p=2",
		part("renamed-by-azure", testInstall, testRow, ""),
		part(testName+"-nic", otherInst, testRow, ""), // tagged as someone else's
		part(live+"-nic", testInstall, "bbbbbbbbbbbb", ""),
		untagged(burst.VMName(otherInst, testRow)+"-nic"),
		untagged(testName+"x-nic"), untagged("web-1"),
		part("web-2", testInstall, "damaged", ""), // ours, and nothing says which VM
		// In use: it goes with its VM.
		part(testName+"-used", testInstall, testRow, `"virtualMachine":{"id":"x"}`)),
		page("", part(testName+"-ip", testInstall, testRow, ""),
			part(testName+"-ip-used", testInstall, testRow, `"ipConfiguration":{"id":"x"}`)),
		page("", untagged(testName+"-os"), untagged(live+"-os"),
			`{"name":"`+testName+`-used","managedBy":"x"}`))
	f.on("GET", nicsPath, inTurn(f.handlers["GET "+nicsPath], reply(200, page("", untagged(testName+"-nic-1a2b"), part(testName+"-nic-2", testInstall, "damaged", "")))))
	want := []string{nicsPath + "/renamed-by-azure", nicsPath + "/" + testName + "-nic-1a2b", nicsPath + "/" + testName + "-nic-2", addrsPath + "/" + testName + "-ip", disksPath + "/" + testName + "-os"}
	for _, path := range want {
		f.on("DELETE", path, reply(202, ""))
	}
	left, complete, err := p.Sweep(t.Context(), func(context.Context) (map[string]bool, error) {
		return map[string]bool{live: true}, nil
	})
	wantErr(t, err, "", false)
	if !complete {
		t.Error("everything was read, and it does not say so")
	}
	// What is in use is named too, and nothing of a live VM or anyone else's.
	if want := []string{"networkInterfaces/renamed-by-azure", "networkInterfaces/" + testName + "-used",
		"networkInterfaces/" + testName + "-nic-1a2b", "networkInterfaces/" + testName + "-nic-2",
		"publicIPAddresses/" + testName + "-ip", "publicIPAddresses/" + testName + "-ip-used",
		"disks/" + testName + "-os", "disks/" + testName + "-used"}; !slices.Equal(left, want) {
		t.Errorf("left %v, want %v", left, want)
	}
	if got := f.deleted(); !slices.Equal(got, want) {
		t.Errorf("deleted %v, want %v", got, want)
	}
	for _, r := range f.sent("DELETE") {
		if r.Query == "" {
			t.Error("a delete has no API version")
		}
	}
}

// A VM that starts while the lists are read has its parts in them. The rows
// are read after the last list, so it counts as live.
func TestSweepReadsTheRowsAfterTheLists(t *testing.T) {
	f, p := newFake(t)
	f.parts(page("", part(testName+"-nic", testInstall, testRow, "")), page(""), page("", untagged(testName+"-os")))
	calls := 0
	wantErr(t, sweep(t, p, func(context.Context) (map[string]bool, error) {
		calls++
		if n := len(f.sent("GET")); n != 3 {
			t.Errorf("the rows were read after %d lists, want 3", n)
		}
		return map[string]bool{testName: true}, nil
	}), "", false)
	if calls != 1 || len(f.deleted()) != 0 {
		t.Errorf("%d reads of the rows, deleted %v", calls, f.deleted())
	}
}

func TestSweepDeletesNothingWhenItCannotSeeEverything(t *testing.T) {
	leftover := page("", untagged(testName+"-x"))
	for _, path := range []string{nicsPath, addrsPath, disksPath} {
		f, p := newFake(t)
		f.parts(leftover, leftover, leftover)
		f.on("GET", path, inTurn(reply(200, page(f.url+path+"?p=2", untagged(testName+"-x"))), failure(403, "AuthorizationFailed")))
		wantErr(t, sweep(t, p, noneLive), burst.CloudCredential, true)
		if got := f.deleted(); len(got) != 0 {
			t.Errorf("deleted %v", got)
		}
	}
	f, p := newFake(t)
	f.parts(leftover, leftover, leftover)
	wantErr(t, sweep(t, p, func(context.Context) (map[string]bool, error) {
		return nil, errors.New("database: " + testSecret)
	}), burst.CloudUnavailable, false)
	if got := f.deleted(); len(got) != 0 {
		t.Errorf("deleted %v", got)
	}
}

func TestSweepDeleteAnswers(t *testing.T) {
	for _, row := range []struct {
		answer
		deletes int // of two leftovers
	}{
		{answer{"204", reply(204, ""), "", false}, 2},
		{answer{"404", failure(404, "ResourceNotFound"), "", false}, 2},
		{answer{"in use", failure(400, "NicInUse"), burst.CloudRefused, true}, 2},
		{answer{"500", failure(500, "InternalServerError"), burst.CloudUnavailable, false}, 2},
		// These would only repeat for the rest.
		{answer{"429", failure(429, "TooManyRequests"), burst.CloudRateLimited, true}, 1},
		{answer{"403", failure(403, "AuthorizationFailed"), burst.CloudCredential, true}, 1},
	} {
		t.Run(row.name, func(t *testing.T) {
			f, p := newFake(t)
			f.parts(page("", untagged(testName+"-nic")), page(""), page("", untagged(testName+"-os")))
			f.on("DELETE", nicsPath+"/"+testName+"-nic", row.h)
			f.on("DELETE", disksPath+"/"+testName+"-os", reply(202, ""))
			left, complete, err := p.Sweep(t.Context(), noneLive)
			wantErr(t, err, row.code, row.definite)
			if !complete {
				t.Error("everything was read, and it does not say so")
			}
			// All that was found, also what an early end did not reach.
			if want := []string{"networkInterfaces/" + testName + "-nic", "disks/" + testName + "-os"}; !slices.Equal(left, want) {
				t.Errorf("left %v, want %v", left, want)
			}
			if n := len(f.deleted()); n != row.deletes {
				t.Errorf("%d deletes, want %d", n, row.deletes)
			}
		})
	}
}

// A refused credential is reported, also when another delete failed before it.
func TestSweepReportsARefusedCredential(t *testing.T) {
	f, p := newFake(t)
	f.parts(page("", untagged(testName+"-nic")), page(""), page("", untagged(testName+"-os")))
	f.on("DELETE", nicsPath+"/"+testName+"-nic", failure(500, "InternalServerError"))
	f.on("DELETE", disksPath+"/"+testName+"-os", failure(403, "AuthorizationFailed"))
	wantErr(t, sweep(t, p, noneLive), burst.CloudCredential, true)
}

// A delete that Azure accepts and never does is found again by each sweep,
// under the same name whatever case Azure writes, until it is gone.
func TestSweepNamesAPartUntilItIsGone(t *testing.T) {
	f, p := newFake(t)
	f.parts("", page(""), page(""))
	name := testName + "-nic"
	f.on("GET", nicsPath, inTurn(reply(200, page("", untagged(name))), reply(200, page("", untagged(strings.ToUpper(name)))), reply(200, page(""))))
	f.on("DELETE", nicsPath+"/"+name, reply(202, ""))
	f.on("DELETE", nicsPath+"/"+strings.ToUpper(name), reply(202, ""))
	for _, want := range [][]string{{"networkInterfaces/" + name}, {"networkInterfaces/" + name}, {}} {
		left, complete, err := p.Sweep(t.Context(), noneLive)
		wantErr(t, err, "", false)
		if !complete {
			t.Error("everything was read, and it does not say so")
		}
		if !slices.Equal(left, want) {
			t.Errorf("left %v, want %v", left, want)
		}
	}
}
