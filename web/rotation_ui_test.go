package web

import (
	"regexp"
	"testing"
)

// #588: with more open runs than one sync re-reads, the Overview states every
// waiting and running job, and only a note says how many were read earlier
// and when. Nothing is marked outdated or unconfirmed.
func TestRotationNote(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+staleHarness+`
const say = main => console.log(["tile:Waiting for a runner", "tile:Running", "stale"].map(k => k + ": " + scopeText(main, k)).join("\n") + "\n" + livePanel(main).slice(0, 160));
say(await overview("rotation"));
console.log("--");
say(await overview("backlog"));
process.exit(0);`)
	// Just after midnight the time carries its date: "23 Dec, 23:48 PT".
	const note = `last read (?:\d+ \w+, )?\d\d:\d\d \S+`
	want := regexp.MustCompile(`(?s)^tile:Waiting for a runner: .*Read earlier 92 ` + note + ` .*167 Oldest .*GitHub read \d\ds ago · 92 read earlier
tile:Running: .*Read earlier 8 ` + note + ` .*30 All with agent GitHub read \d\ds ago · 8 read earlier
stale: 
Live jobs 30 running · 8 ` + note + ` · 167 waiting · 92 ` + note + ` .*
--
[^\n]*
[^\n]*
stale: 
Live jobs 30 running · 218 waiting Showing`)
	if !want.MatchString(got) {
		t.Fatalf("got\n%s", got)
	}
}

// The mock's dry run works from all waiting jobs and says which it read
// earlier, for the whole fleet under a project filter too.
func TestMockRotationDryRun(t *testing.T) {
	t.Parallel()
	got := runJS(t, `
const store = new Map([["agentsmith.mock", "rotation"], ["agentsmith.mock.authed", "1"]]);
globalThis.sessionStorage = { getItem: k => (store.has(k) ? store.get(k) : null), setItem: (k, v) => store.set(k, String(v)) };
globalThis.location = { search: "" };
const { handle } = await import("./js/mock.js");
for (const q of ["", "&repos=acme/api"]) {
  const d = await handle("GET", "/api/ui/overview?window=24h" + q, null, "rotation");
  console.log(d.live.waiting, d.live.waiting_earlier_read.jobs, d.burst.groups.reduce((a, g) => a + g.waiting, 0), d.burst.earlier_read.jobs, d.burst.wanted, d.burst.unserved > 0);
}`)
	if want := regexp.MustCompile(`^167 92 167 92 20 true\n5\d 3\d 167 92 20 true$`); !want.MatchString(got) {
		t.Fatalf("got\n%s", got)
	}
}
