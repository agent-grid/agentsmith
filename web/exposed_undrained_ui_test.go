package web

import (
	"strings"
	"testing"
)

// #683: the exposed repo's warning offers to drain a machine that was undrained
// on the machine itself, and the button really starts a new drain: after it the
// machine is under Draining, the row says so, and there is nothing to press.
func TestExposedRepoOffersUndrainedMachine(t *testing.T) {
	t.Parallel()
	got := runJS(t, strings.Replace(cardHarness, `const ov = await import`, mockScenario("undrainedexposed")+`const ov = await import`, 1)+`
const { api } = await import("./js/api.js");
const text = n => n.textContent.replace(/\s+/g, " ").trim();
async function show(when) {
  const main = new Node("main"), ctx = { main, query: new URLSearchParams("window=24h"), params: {}, reload() {}, repaint() {}, setQuery() {} };
  ov.view(ctx, await ov.load(ctx));
  let row = null, button = null;
  walk(main, n => { if (n.classList && n.classList.contains("attention-item") && /acme\/web is public/.test(text(n))) row = n; });
  walk(row, n => { if (n.tag === "button" && /^Drain/.test(text(n))) button = n; });
  const m = (await api.machines()).items.find(x => x.display_name === "build-1");
  console.log([when, text(row).match(/On build-1( \(draining\))?/)[0], button ? text(button) : "no button", m.drain.state === "overridden" ? "undrained locally" : "drains"].join(" | "));
  return button;
}
const b = await show("before");
b.listeners.click[0]();
console.log("asks: " + text(b));
b.listeners.click[0]();
await new Promise(r => setTimeout(r, 1000));
await show("after");
process.exit(0);`)
	want := `before | On build-1 | Drain these machines | undrained locally
asks: Drain build-1?
after | On build-1 (draining) | no button | drains`
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}
