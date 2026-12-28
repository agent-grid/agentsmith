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
	t.Parallel()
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
	t.Parallel()
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(`globalThis.GH_STATE = "connected";`+"\n"+fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
const c = await import("./js/consent.js");
const on = { state: "on", allow: [{ entry: "acme/web", roles: ["ci", "overflow-ci"] }], repo: "acme/web",
  allow_command: "sudo agentsmith agent provision allow acme/web --labels ci,overflow-ci", deny_commands: ["sudo agentsmith agent provision deny acme/web"] };
const off = { state: "off", allow: [], allow_command: "sudo agentsmith agent provision allow OWNER/REPO --labels <size>" };
const help = o => c.ordersHelp(o).map(n => n.textContent).join(" | ");
console.log([c.ordersWords(on), c.ordersWords(off), c.ordersWords({ state: "root" }), help(off), help(on), c.ordersHelp({ state: "root" }).length,
  c.consentWords({ machine: "mini-2", role: "size-m", reason: "provision_off" }, "acme/web"),
  c.consentWords({ machine: "mini-3", role: "size-m", reason: "role_not_allowed" }, "acme/web")].join("\n"));
process.exit(0);`)
	for _, want := range []string{
		"Accepts new runners from the dashboard for acme/web: roles ci, overflow-ci",
		"Watch only: this machine doesn't accept new runners from the dashboard",
		"Watch only: the agent runs as root, so it doesn't accept new runners from the dashboard",
		"as root: sudo agentsmith agent provision allow OWNER/REPO --labels <size>",
		"Replace <size> with the runners' size, such as size-s.",
		"Replace OWNER/REPO with the repo, never just the owner",
		"To undo it later: sudo agentsmith agent provision deny OWNER/REPO",
		"To undo it: sudo agentsmith agent provision deny acme/web",
		"\n0\n",
		"mini-2 is idle and could host size-m runners for acme/web, but it takes no runner orders yet. On mini-2, as root:",
		"mini-3 is idle and could host size-m runners for acme/web, but it doesn't take the role size-m for this repo yet.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
}

// A server-sent command that fails the re-check is never shown: the fixed
// line instead; invalid runner orders show no command at all.
func TestConsentCommandsRechecked(t *testing.T) {
	t.Parallel()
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
const t3 = c.consentLines({ repo: "acme/web", consent: [{ machine_id: "m1", machine: "mini-1", reason: "provision_off", role: "size-s", command: "sudo agentsmith agent provision allow acme/web --labels $(id)" }] }).map(n => n.textContent).join(" | ");
console.log([t1.includes("curl") || t1.includes("&& id"), t1.includes("machine reported an invalid entry"), t2.includes("sudo"), t2.includes("machine reported an invalid entry"), t3.includes("$(id)"), t3.includes("machine reported an invalid entry")].join(" "));
process.exit(0);`)
	if got != "false true false true false true" {
		t.Fatalf("got %q", got)
	}
}

// Slot 2 on #205: the machine page says it in a sentence, the row stays
// short, the undo command has its own box (no trailing period copied), and
// a consent suggestion ends with a link to add the runners.
func TestConsentSlot2Notes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(`globalThis.GH_STATE = "connected";`+"\n"+fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
const c = await import("./js/consent.js");
const off = { state: "off", allow: [], repo: "acme/web", allow_command: "sudo agentsmith agent provision allow acme/web --labels size-s" };
const on = { state: "on", allow: [{ entry: "acme/web", roles: ["ci"] }, { entry: "acme/api", roles: ["ci"] }], repo: "acme/web",
  allow_command: "sudo agentsmith agent provision allow acme/web --labels size-s", deny_commands: [] };
const boxes = n => (function all(x) { return [x, ...(x.kids || []).flatMap(all)]; })(n).filter(x => x.tag === "pre").map(x => x.textContent);
const help = c.ordersHelp(off)[0];
const lines = c.consentLines({ repo: "acme/web", consent: [{ machine_id: "m1", machine: "mini-1", reason: "provision_off", role: "size-s", command: "sudo agentsmith agent provision allow acme/web --labels size-s" }] });
const link = (function find(x) { return x.tag === "a" ? x : (x.kids || []).map(find).find(Boolean); })(lines[lines.length - 1]);
console.log([c.ordersSentence(off), c.ordersShort(on), c.ordersShort(off), JSON.stringify(boxes(help)),
  link && link.attrs.href, link && link.textContent, c.addRunnersLink("acme/web; id") === null, c.consentLines({ repo: "acme/web" }).length].join("\n"));
process.exit(0);`)
	want := strings.Join([]string{
		"Watch only: this machine doesn't accept new runners from the dashboard yet. A person at the machine has to allow it first.",
		"Accepts new runners from the dashboard · 2 entries", "Watch only: this machine doesn't accept new runners from the dashboard",
		`["sudo agentsmith agent provision allow acme/web --labels size-s","sudo agentsmith agent provision deny acme/web"]`,
		"#/repos/acme/web?fleet=1&role=size-s", "Repos → acme/web → Run this repo on my fleet", "true", "0",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The word rule (#205 security Low): trailing digits, prd, a fixed word
// with a platform word, and look-alike letters in job names.
func TestReleaseWordsLow(t *testing.T) {
	t.Parallel()
	got := runJS(t, `const l = await import("./js/labels.js");
const roles = ["prod1", "ship2", "sign2", "promote2", "prd", "prd-ci", "prodmac", "shipios", "signmac", "productionmac", "signal-ci", "product-ci", "shipyard", "design-ci"]
  .map(x => x + "=" + (l.roleError(x) ? "refused" : "ok")).join(" ");
const names = ["R\u0435lease", "\uff32\uff25\uff2c\uff25\uff21\uff33\uff25", "Pr\u043ed deploy", "Rel\u00e9ase x", "CI / test", "\u65e5\u672c \u30c6\u30b9\u30c8",
  "Caf\u00e9 build", "Re\u200blease", "Rel\u00adease", "Cafe\u0301 build", "Rel\u05d0ase"]
  .map(x => l.releaseLane(x) || "-").join(" ");
console.log(roles + "\n" + names);
process.exit(0);`)
	want := "prod1=refused ship2=refused sign2=refused promote2=refused prd=refused prd-ci=refused prodmac=refused shipios=refused signmac=refused productionmac=refused signal-ci=ok product-ci=ok shipyard=ok design-ci=ok\n" +
		"release release prod release - non-ascii - hidden-char hidden-char hidden-char mixed-script"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// ?mock=waiting machines carry runner_orders too (Devin slot 1 on #205).
func TestMockWaitingMachinesHaveRunnerOrders(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.sessionStorage = { getItem: () => null, setItem() {}, removeItem() {} };
const w = await import("./js/mock_waiting.js");
w.useFixture("waiting");
const ms = w.waitingMachines(Date.now()).items;
console.log(ms.length > 0 && ms.every(m => m.runner_orders && m.runner_orders.state === "off" && /^sudo agentsmith agent provision allow ([a-z/-]+|OWNER\/REPO) --labels <size>$/.test(m.runner_orders.allow_command)));
process.exit(0);`)
	if got != "true" {
		t.Fatalf("got %q", got)
	}
}

// #205 round 2: the link prefills the suggested role; a 9th role says the
// maximum is reached; the machine page doesn't repeat its sentence.
func TestConsentRound2(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(`globalThis.GH_STATE = "connected";`+"\n"+fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
const c = await import("./js/consent.js");
const find = (x, p) => p(x) ? x : (x.kids || []).map(k => find(k, p)).find(Boolean);
const g = { repo: "acme/web", consent: [
  { machine_id: "m1", machine: "mini-1", reason: "roles_full", role: "size-m", command: "" },
  { machine_id: "m2", machine: "mini-2", reason: "provision_off", role: "size-m", command: "sudo agentsmith agent provision allow acme/web --labels size-m" }] };
const lines = c.consentLines(g);
const link = find(lines[lines.length - 1], x => x.tag === "a");
const off = { state: "off", allow: [], repo: "acme/web", role: "size-s", allow_command: "sudo agentsmith agent provision allow acme/web --labels size-s" };
const page = c.ordersHelp(off, { lead: false })[0].textContent;
const full = c.ordersHelp({ state: "on", allow: [], repo: "acme/web", role: "size-m", roles_full: true, allow_command: "" })[0].textContent;
console.log([link.attrs.href, lines[0].textContent.includes("already has the maximum of 8 roles"), find(lines[0], x => x.tag === "pre") === undefined,
  page.includes("only after a person at the machine allows it"), page.startsWith("On the machine, as root:"),
  full.includes("already has the maximum of 8 roles for acme/web"), full.includes("invalid entry"),
  c.addRunnersLink("acme/web", "x; id").kids[1].attrs.href].join("\n"));
process.exit(0);`)
	want := strings.Join([]string{"#/repos/acme/web?fleet=1&role=size-m", "true", "true", "false", "true", "true", "false", "#/repos/acme/web?fleet=1"}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// A custom waiting label is explained without an enable suggestion.
// An explicit size from a consent link still prefills the dialog.
func TestMockWaitingOneSuggestionAndPrefill(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.sessionStorage = { getItem: () => null, setItem() {}, removeItem() {} };
const w = await import("./js/mock_waiting.js");
w.useFixture("labels");
const now = Date.now();
const ov = w.waitingOverview("1h", now);
const m = w.waitingMachines(now).items.find(x => x.display_name === "build-1");
const detail = w.waitingMachineDetail(m.id, now);
const ready = w.waitingMachines(now).items.find(x => x.display_name === "ready-1");
const readyOrders = ready.runner_orders;
const readyDetail = w.waitingMachineDetail(ready.id, now);
if (readyOrders.state !== "on" || readyOrders.repo || readyOrders.allow_command ||
    readyOrders.allow[0].roles.join(",") !== "ci,overflow-ci" || readyDetail.runner_list.length ||
    JSON.stringify(readyOrders) !== JSON.stringify(readyDetail.runner_orders)) {
  throw new Error("Unexpected enabled machine fixture: " + JSON.stringify(readyOrders));
}
const observedIdle = detail.runner_list.filter(r => !r.managed && !r.busy && r.github_labels.includes("size-s"));
console.log([ov.waiting.groups.flatMap(g => g.consent || []).length, m.runner_orders.allow_command, m.runner_orders.role, observedIdle.length].join("|"));
process.exit(0);`)
	if got != "0|sudo agentsmith agent provision allow acme/web --labels <size>||3" {
		t.Fatalf("got %q", got)
	}
	got = runFleetDialog(t, "fleet", `
const d2 = f.openRunOnFleet(ctx, "acme/web", { role: "size-m" });
await waitFor(() => find(d2, "fleet-extra-label"), "the prefilled role");
const d3 = f.openRunOnFleet(ctx, "acme/web", { role: "x; id" });
await waitFor(() => find(d3, "fleet-extra-label"), "the role field for an invalid preset");
console.log([find(d2, "fleet-extra-label") && find(d2, "fleet-extra-label").value, find(d3, "fleet-extra-label") && find(d3, "fleet-extra-label").value].join("|"));
d2.close(); d3.close();`)
	if !strings.HasSuffix(got, "size-m|") {
		t.Fatalf("prefill: %q", got)
	}
}

func TestInfrastructureLabelsStayOutOfDashboardSuggestions(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+`
const { addConsent, classify } = await import("./js/mock_waiting.js");
const { ordersHelp, poolLabels } = await import("./js/consent.js");
const labels = ["self-hosted", "linux", "x64", "hetzner"];
const runner = { machine_id: "m1", machine: "build-1", scope: "acme/api",
  os: "Linux", arch: "X64", busy: false, labels: [...labels, "shard-bench"] };
const waiting = classify([runner], [{ repo: "acme/web", labels, created: Date.now() - 240000 }]).waiting;
addConsent(waiting, [{ ...runner, idle: true, scopes: [runner.scope], orders: null }]);
const g = waiting.groups[0];
if (g.cause !== "no_match" || g.idle[0].scope !== runner.scope || (g.consent || []).length) {
  throw new Error("Unexpected mock waiting group: " + JSON.stringify(g));
}

// Exercise the Overview renderer even if an older server sends a custom-role hint.
const roles = ["hetzner", "shard-bench", "ci"];
g.consent = roles.map(role => ({ machine_id: runner.machine_id, machine: runner.machine, role,
  reason: "provision_off", command: "sudo agentsmith agent provision allow acme/web --labels " + role }));
const main = new Node("main");
const ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
const data = await ov.load(ctx);
data.ov.waiting = waiting;
ov.view(ctx, data);
let row;
let suggestedLink = false;
walk(main, n => {
  if (n.attrs?.["data-scope"] === "queue:acme/web:" + labels.join(",")) row = n;
  if (n.attrs?.href?.includes("fleet=1&role=")) suggestedLink = true;
});
if (!row || !row.textContent.includes("hetzner") || !row.textContent.includes("registered to acme/api") ||
    suggestedLink || /could host|provision allow|shard-bench/.test(row.textContent)) {
  throw new Error("Unexpected Overview waiting row: " + row?.textContent);
}

const allow = "sudo agentsmith agent provision allow acme/api --labels ";
const pool = poolLabels({ os: "linux", arch: "amd64" });
for (const role of ["<size>", ...roles, "size-s,shard-bench"]) {
  const commands = [];
  const help = ordersHelp({ state: "off", repo: runner.scope, allow_command: allow + role }, { pool })[0];
  walk(help, n => { if (n.tag === "pre") commands.push(n.textContent); });
  const want = [...(role === "<size>" ? [allow + role] : []), "sudo agentsmith agent provision deny acme/api"];
  if (JSON.stringify(commands) !== JSON.stringify(want)) throw new Error("Unexpected commands: " + commands.join(" | "));
}
console.log("ok");
process.exit(0);`)
	if got != "ok" {
		t.Fatalf("got %q", got)
	}
}

// The <size> placeholder (no label of the machine's own to suggest): the
// command shows, the hint names a size and the machine's pool labels, and
// a command with anything else after --labels < is refused.
func TestConsentSizePlaceholder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(`globalThis.GH_STATE = "connected";`+"\n"+fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
const c = await import("./js/consent.js");
const help = o => c.ordersHelp(o, { pool: c.poolLabels({ os: "linux", arch: "amd64" }) }).map(n => n.textContent).join(" | ");
const ok = { state: "off", allow: [], repo: "acme/web", allow_command: "sudo agentsmith agent provision allow acme/web --labels <size>" };
const bad = { ...ok, allow_command: "sudo agentsmith agent provision allow acme/web; id --labels <size>" };
console.log([help(ok), help(bad), c.poolLabels({ os: "darwin", arch: "arm64" }).join(","), c.poolLabels({ os: "plan9" }).length].join("\n"));
process.exit(0);`)
	for _, want := range []string{
		"as root: sudo agentsmith agent provision allow acme/web --labels <size>",
		"Replace <size> with the runners' size, such as size-s. They also carry this machine's pool labels: self-hosted, linux, x64.",
		"machine reported an invalid entry",
		"self-hosted,macos,arm64\n0",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "allow acme/web; id") {
		t.Errorf("unsafe command shown:\n%s", got)
	}
}

func TestConsentWithNoSuggestedRepo(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+`
const { ordersHelp } = await import("./js/consent.js");
const allow = "sudo agentsmith agent provision allow OWNER/REPO --labels <size>";
const undo = "sudo agentsmith agent provision deny OWNER/REPO";
const pool = ["self-hosted", "linux", "x64"];
const on = { state: "on", allow: [{ entry: "acme/web", roles: ["ci", "overflow-ci"] }],
  deny_commands: ["sudo agentsmith agent provision deny acme/web"] };
for (const lead of [true, false]) {
  const render = o => {
    const nodes = ordersHelp(o, { lead, pool });
    const boxes = [];
    nodes.forEach(n => walk(n, x => { if (x.tag === "pre") boxes.push(x.textContent); }));
    return [nodes.map(n => n.textContent).join(" "), boxes];
  };
  for (const allow_command of ["", allow]) {
    const [text, boxes] = render({ ...on, allow_command });
    if (!text.includes("keep its existing roles") || /OWNER\/REPO|Replace <size>|To undo/.test(text) || boxes.length) {
      throw new Error("Unexpected enabled guidance: " + text);
    }
  }
  const [text, boxes] = render({ state: "off", allow: [], allow_command: allow });
  if (!text.includes("Replace OWNER/REPO") || !text.includes("Replace <size>") ||
      !text.includes(pool.join(", ")) || JSON.stringify(boxes) !== JSON.stringify([allow, undo])) {
    throw new Error("Unexpected watch-only guidance: " + text);
  }
}
console.log("ok");
process.exit(0);`)
	if got != "ok" {
		t.Fatalf("got %q", got)
	}
}
