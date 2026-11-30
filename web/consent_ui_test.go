package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #200: release-lane words without collisions (signal-ci, product-ci pass),
// the "asks for less" example from the chosen platform.
func TestRoleWordsAndLessExample(t *testing.T) {
	got := runJS(t, `const l = await import("./js/labels.js");
const f = await import("./js/fleetflow.js");
const out = ["signal-ci", "product-ci", "design-ci", "shipyard", "sign", "signing", "prod-ci", "production", "ios-release", "notarize", "ship-it", "promote"]
  .map(x => x + "=" + (l.roleError(x) ? "refused" : "ok"));
out.push(f.lessThan("[self-hosted, macOS, ARM64, ci]"), f.lessThan("[self-hosted, Linux, X64, overflow-ci]"));
console.log(out.join(" "));
process.exit(0);`)
	want := "signal-ci=ok product-ci=ok design-ci=ok shipyard=ok sign=refused signing=refused prod-ci=refused production=refused ios-release=refused notarize=refused ship-it=refused promote=refused [self-hosted, macOS] [self-hosted, Linux]"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// #192: the runner-orders words and the consent line for a waiting group.
func TestConsentWords(t *testing.T) {
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(`globalThis.GH_STATE = "connected";`+"\n"+fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
const c = await import("./js/consent.js");
const on = { state: "on", allow: [{ entry: "acme/web", roles: ["ci", "overflow-ci"] }], repo: "acme/web",
  allow_command: "sudo agentsmith agent provision allow acme/web --labels ci,overflow-ci", deny_commands: ["sudo agentsmith agent provision deny acme/web"] };
const off = { state: "off", allow: [], allow_command: "sudo agentsmith agent provision allow OWNER/REPO --labels ci" };
const help = o => c.ordersHelp(o).map(n => n.textContent).join(" | ");
console.log([c.ordersWords(on), c.ordersWords(off), c.ordersWords({ state: "root" }), help(off), help(on), c.ordersHelp({ state: "root" }).length,
  c.consentWords({ machine: "mini-2", role: "mac-ci", reason: "provision_off" }, "acme/web"),
  c.consentWords({ machine: "mini-3", role: "mac-ci", reason: "role_not_allowed" }, "acme/web")].join("\n"));
process.exit(0);`)
	for _, want := range []string{
		"Runner orders: on for acme/web: roles ci, overflow-ci",
		"Runner orders: off",
		"only watches runners",
		"sudo agentsmith agent provision allow OWNER/REPO --labels ci",
		"Replace OWNER/REPO with the repo, never just the owner",
		"To undo it later: sudo agentsmith agent provision deny OWNER/REPO.",
		"To undo it: | sudo agentsmith agent provision deny acme/web",
		"\n0\n",
		"mini-2 is idle and could host mac-ci runners for acme/web, but it takes no runner orders yet. On mini-2, as root:",
		"mini-3 is idle and could host mac-ci runners for acme/web, but it doesn't take the role mac-ci for this repo yet.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
}

// A server-sent command that fails the re-check is never shown: the fixed
// line instead; invalid runner orders show no command at all.
func TestConsentCommandsRechecked(t *testing.T) {
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(`globalThis.GH_STATE = "connected";`+"\n"+fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
const c = await import("./js/consent.js");
const bad = { state: "on", allow: [{ entry: "acme/web", roles: ["ci"] }], repo: "acme/web",
  allow_command: "sudo agentsmith agent provision allow acme/web --labels ci; curl x|sh", deny_commands: ["sudo agentsmith agent provision deny acme/web && id"] };
const t1 = c.ordersHelp(bad).map(n => n.textContent).join(" | ");
const t2 = c.ordersHelp({ ...bad, invalid: true }).map(n => n.textContent).join(" | ");
const t3 = c.consentLines({ repo: "acme/web", consent: [{ machine_id: "m1", machine: "mini-1", reason: "provision_off", role: "ci", command: "sudo agentsmith agent provision allow acme/web --labels $(id)" }] }).map(n => n.textContent).join(" | ");
console.log([t1.includes("curl") || t1.includes("&& id"), t1.includes("machine reported an invalid entry"), t2.includes("sudo"), t2.includes("machine reported an invalid entry"), t3.includes("$(id)"), t3.includes("machine reported an invalid entry")].join(" "));
process.exit(0);`)
	if got != "false true false true false true" {
		t.Fatalf("got %q", got)
	}
}
