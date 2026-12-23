package web

import (
	"os"
	"path/filepath"
	"testing"
)

// An unconfirmed open job (SPEC.md §3.1) never shows an open-ended
// "Running 17h": its pill reads "running?" and its time cell says as of when
// GitHub has not confirmed it. Confirmed jobs keep their usual words.
func TestUnconfirmedJobWords(t *testing.T) {
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(`globalThis.GH_STATE = "connected";`+"\n"+fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
const st = await import("./js/status.js");
const ui = await import("./js/ui.js");
const started = new Date(Date.now() - 17 * 3600e3).toISOString();
const stale = { status: "in_progress", started_at: started, unconfirmed: true, confirmed_at: new Date(2020, 0, 2, 5, 7).toISOString() };
const never = { status: "queued", created_at: started, unconfirmed: true };
const live = { status: "in_progress", started_at: started };
console.log([st.jobState(stale).join(":"), st.unconfirmedCell(stale).textContent, ui.durCell(stale).textContent,
  st.jobState(never).join(":"), ui.queueCell(never).textContent, st.jobState(live).join(":")].join(" | "));
const tip = st.unconfirmedCell(stale).getAttribute("title");
if (!tip.includes("not confirmed since 2 Jan, 05:07 PST")) console.log("tooltip: " + tip);
process.exit(0);`)
	want := "warn:running? | Running? · as of 2 Jan, 05:07 PST | Running? · as of 2 Jan, 05:07 PST | " +
		"warn:waiting? | Waiting? · never confirmed | running:running"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
