package web

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

// azureCard is the card over a server that answers each save with answer, and
// keeps what was sent in sent.
const azureCard = confirmDOM + `
Node.prototype.querySelector = function (sel) { return find(this, n => n.classList.contains(sel.slice(1))) || null; }; // .class only
Node.prototype.click = function () { fire(this, "click"); };
const { burstCard, costWords } = await import("./js/burst.js");
const { ApiError } = await import("./js/api.js");
const { BURST_DEMO, burstSettings } = await import("./js/mock_burst.js");
const AZ = burstSettings("burston").azure;
let sent = [], blocked = [], reads = 0, kept = AZ, flags = {}, answer = async p => { if (p.burst.azure !== undefined) kept = p.burst.azure && { vm_size: AZ.vm_size, ...p.burst.azure }; return { ...flags, burst: { ...BURST_DEMO, ...p.burst, azure: kept } }; };
api.burst = async () => { reads++; return { as_of: "2026-01-02T22:00:00Z", mode: "off", blocked, states: {}, vms: [], pools: [], day: { vm_hours: 0 } }; };
api.patchSettings = async p => { sent.push(p); return answer(p); };
const open = async (burst, st = {}) => { const c = burstCard(makeStore({ burst: { ...BURST_DEMO, ...burst }, ...st }), ctx); field(c, "mode").value = burst.mode || "dry_run"; await tick(20); return c; }; // the fake select has no value of its own
const field = (c, id) => find(c, n => n.attrs.id === "burst-" + id);
const save = async c => { fire(byTag(c, "form"), "submit"); await tick(20); };
const confirm = async pw => { pwInput().value = pw; fire(byTag(byId("confirm-password"), "form"), "submit"); await tick(20); };
const said = c => text(find(byTag(c, "form"), n => n.classList.contains("msg")));
// What was sent, short: azure as its keys.
const took = () => sent.splice(0).map(p => { const { burst: b, ...top } = p; return JSON.stringify([Object.keys(b).length === 1 ? b : { whole: b.mode, azure: b.azure ? Object.keys(b.azure).length + " " + b.azure.region : b.azure }, top]); }).join(";") || "nothing";
const refuse = (status, code, msg) => { answer = async () => { throw new ApiError(status, code, msg); }; };
`

// What Save sends for each kind of change.
func TestBurstAzureSends(t *testing.T) {
	got := runConnectJS(t, azureCard+`
const say = async (what, c) => { await save(c); console.log(what + ": " + took() + (byId("confirm-password") ? " asks" : "")); };
let c = await open({ azure: AZ });
field(c, "mode").value = "off";
await say("the mode alone", c);
field(c, "max").value = "3";
await say("a limit", c);
field(c, "mode").value = "dry_run";
await say("the mode again", c);
field(c, "azure-region").value = " northeurope ";
await say("a field", c);
await say("saved, so not edited", c);
console.log(said(c));
field(c, "azure-region").value = "westeurope";
field(c, "azure-region").value = "northeurope";
await say("put back", c);
field(c, "azure-vm_size").value = "";
await say("no size", c);
fire(field(c, "azure-remove"), "click");
console.log(field(c, "azure-region").disabled, text(c).includes("Removed when you save."), took());
fire(field(c, "azure-remove"), "click");
console.log(field(c, "azure-region").disabled);
fire(field(c, "azure-remove"), "click");
await say("removed", c);

for (const [what, id, v] of [["a limit", "max", "7"], ["a field", "azure-region", "eastus"], ["a pool", "group-1", "other"]]) {
  c = await open({ azure: AZ });
  field(c, "mode").value = "off";
  field(c, id).value = v;
  await say("the mode and " + what, c);
}
c = await open({ mode: "on", azure: AZ });
field(c, "mode").value = "off";
await say("off from on", c);
c = await open({ mode: "on", azure: AZ });
await say("on, nothing", c);
field(c, "max").value = "3";
field(c, "hours").value = "47.5";
await say("on, a limit", c);
console.log(text(byId("confirm-password")).includes("At most 3 VMs at once, $10.00 and 47.5 VM-hours a day."), !!button(byId("confirm-password"), "Save"));
await confirm("pw1");
console.log(took(), said(c));
c = await open({ azure: AZ });
field(c, "mode").value = "on";
await say("turned on", c);
console.log(text(byId("confirm-password")).includes("At most 2 VMs at once, $10.00 and 48 VM-hours a day. VMs still running when that is reached can add, at your price of $0.456 an hour, up to $2.74."), !!button(byId("confirm-password"), "Turn on"));
await confirm("pw2");
console.log(took());
console.log(costWords({ ...BURST_DEMO, max_vms: 1, max_usd_per_day: 1.5, max_vm_hours_per_day: 1.4, vm_usd_per_hour: 0.5 }));`)
	want := strings.Join([]string{
		`the mode alone: [{"mode":"off"},{}]`,
		`a limit: [{"whole":"off"},{}]`,
		`the mode again: [{"mode":"dry_run"},{}]`,
		`a field: [{"whole":"dry_run","azure":"8 northeurope"},{}]`,
		"saved, so not edited: nothing",
		"Nothing was changed.",
		"put back: nothing",
		`no size: [{"whole":"dry_run","azure":"7 northeurope"},{}]`,
		"true true nothing",
		"false",
		`removed: [{"whole":"dry_run","azure":null},{}]`,
		`the mode and a limit: [{"whole":"off"},{}]`,
		`the mode and a field: [{"whole":"off","azure":"8 eastus"},{}]`,
		`the mode and a pool: [{"whole":"off"},{}]`,
		`off from on: [{"mode":"off"},{}]`,
		"on, nothing: nothing",
		"on, a limit: nothing asks",
		"true true",
		`[{"whole":"on"},{"password":"pw1"}] Saved.`,
		"turned on: nothing asks",
		"true true",
		`[{"whole":"on"},{"password":"pw2","confirm_limits":true}]`,
		"At most 1 VM at once, $1.50 and 1.4 VM-hours a day. VMs still running when that is reached can add, at your price of $0.50 an hour, up to $1.50.",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// What each refusal does. Nothing typed is lost, and nothing is sent again.
func TestBurstAzureRefused(t *testing.T) {
	got := runConnectJS(t, azureCard+`
let c = await open({ azure: AZ });
let max = field(c, "max");
max.value = "4";
const fresh = async () => { c = await open({ azure: AZ }); max = field(c, "max"); max.value = "4"; };
const say = async what => { await save(c); console.log(what + ": " + said(c) + " | " + sent.splice(0).length + " sent, " + max.value + (byId("confirm-password") ? ", asks" : "")); };
refuse(401, "wrong_password", "Wrong admin password.");
await say("turned on elsewhere");
await fresh();
refuse(429, "rate_limited", "too many wrong passwords; try again later");
await say("the same, limited");
await fresh();
refuse(500, "internal", "internal error");
await say("500");
await fresh();
refuse(0, "network", "Could not reach the server.");
await say("no answer");
await fresh();
refuse(409, "burst_public_repo", "pool 1: acme/web is public. Public repositories get no on-demand VMs.");
await say("public");

const toggle = find(c, n => n.classList.contains("fold-toggle") && text(n).includes("Azure"));
field(c, "azure-tenant_id").value = "x";
refuse(400, "bad_request", "burst azure.tenant_id is missing or not valid");
await say("a field");
const bad = () => ["tenant_id", "region"].map(k => { const a = field(c, "azure-" + k).attrs; return a["aria-invalid"] + (a["aria-describedby"] ? " by " + (find(c, n => n.attrs.id === a["aria-describedby"]) === find(byTag(c, "form"), n => n.classList.contains("msg"))) : ""); }).join();
const box = () => text(field(c, "azure-tenant_id").parent);
console.log(toggle.attrs["aria-expanded"], bad(), box());
refuse(400, "bad_request", "pool 1: name 1–20 repos");
await say("no field");
console.log(bad(), box());

const before = reads;
refuse(409, "burst_vms_exist", "On-demand VMs still exist.");
await say("VMs exist");
console.log(reads - before, field(c, "azure-tenant_id").value);
fire(button(c, "Undo Azure changes"), "click");
console.log(field(c, "azure-tenant_id").value === AZ.tenant_id, JSON.stringify(said(c)), max.value);

// The same from the dialog: it stays open, and Cancel leaves the words in the card.
c = await open({ mode: "on", azure: AZ });
field(c, "azure-tenant_id").value = "x";
await save(c);
await confirm("pw");
console.log(text(byId("confirm-password")).includes("On-demand VMs still exist."), said(c) === "");
refuse(400, "bad_request", "burst azure.tenant_id is missing or not valid");
await confirm("pw");
console.log(text(byId("confirm-password")).includes("Tenant ID is missing or not valid."));
fire(button(byId("confirm-password"), "Cancel"), "click");
await tick(20);
console.log(said(c), bad());
refuse(401, "wrong_password", "Wrong admin password.");
await save(c);
await confirm("pw");
fire(button(byId("confirm-password"), "Cancel"), "click");
await tick(20);
console.log(JSON.stringify(said(c)));

// Turned off elsewhere: the page sent no agreement to the limits. When it did,
// the server's own words stand.
refuse(409, "burst_limits", "To turn on-demand VMs on, send confirm_limits: true.");
for (const mode of ["on", "dry_run"]) {
  c = await open({ mode, azure: AZ });
  field(c, "mode").value = "on";
  field(c, "max").value = "3";
  await save(c);
  await confirm("pw");
  const inDialog = text(byId("confirm-password")).includes("turned off elsewhere, so nothing was saved.");
  fire(button(byId("confirm-password"), "Cancel"), "click");
  await tick(20);
  console.log(inDialog, said(c), field(c, "max").value);
}`)
	want := strings.Join([]string{
		"turned on elsewhere: On-demand VMs were turned on elsewhere, so nothing was saved. Reload to see the current settings. | 1 sent, 4",
		"the same, limited: On-demand VMs were turned on elsewhere, so nothing was saved. Reload to see the current settings. | 1 sent, 4",
		"500: internal error. The change may have been saved. Reload to see what is stored. | 1 sent, 4",
		"no answer: Could not reach the server. The change may have been saved. Reload to see what is stored. | 1 sent, 4",
		"public: pool 1: acme/web is public. Public repositories get no on-demand VMs. | 1 sent, 4",
		"a field: Tenant ID is missing or not valid. | 1 sent, 4",
		"true true by true,false Tenant ID Tenant ID is missing or not valid.",
		"no field: pool 1: name 1–20 repos | 1 sent, 4",
		"false,false Tenant ID",
		"VMs exist: On-demand VMs still exist. Nothing was saved, also not your other changes. Undo Azure changes | 1 sent, 4",
		"1 x",
		`true "" 4`,
		"true true",
		"true",
		"Tenant ID is missing or not valid. true by true,false",
		`""`,
		"true On-demand VMs were turned off elsewhere, so nothing was saved. Reload to see the current settings. 3",
		"false To turn on-demand VMs on, send confirm_limits: true. 3",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The fold: what is stored, the commands, no input for a credential, and every
// field of the API. On is offered once the server can make VMs.
func TestBurstAzureFold(t *testing.T) {
	fields := []string{}
	for f := range reflect.TypeFor[api.AzureSettings]().Fields() {
		fields = append(fields, strings.Split(f.Tag.Get("json"), ",")[0])
	}
	names, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	got := runConnectJS(t, azureCard+`
const fold = c => find(c, n => n.attrs["data-scope"] === "burst-azure");
const inputs = c => { const out = []; const walk = n => { if (n.tag === "input" || n.tag === "textarea") out.push(n.attrs.id.replace("burst-azure-", "")); n.kids.forEach(walk); }; walk(fold(c)); return out.sort().join(); };
const show = c => console.log(["Azure: set", "Azure: not set", "Client secret: stored", "Client secret: not stored", "GitHub token: stored", "GitHub token: not stored", "that only you can read, run this there, then delete the file", "set-credential azure < azure-secret.txt", "set-credential github < github-token.txt"].filter(x => text(fold(c)).includes(x)).join(" | "), !field(c, "azure-remove").parent.classList.contains("hidden"));
blocked = ["unavailable", "azure_secret_missing", "github_token_missing"];
let c = await open({});
show(c);
console.log(inputs(c) === `+string(names)+`.sort().join(), [...field(c, "mode").children].map(o => o.value).join());
blocked = ["unavailable"];
show(await open({ azure: AZ }, { burst_azure_secret_set: true, burst_github_token_set: true }));
blocked = ["azure_unset"];
c = await open({});
console.log([...field(c, "mode").children].map(o => o.value).join());
const { burstCredentials } = await import("./js/mock_burst.js");
console.log(["burst", "burston", "burstblocked"].map(n => Object.values(burstCredentials(n)).join()).join(" "));`)
	want := strings.Join([]string{
		"Azure: not set | Client secret: not stored | GitHub token: not stored | that only you can read, run this there, then delete the file | set-credential azure < azure-secret.txt | set-credential github < github-token.txt false",
		"true off,dry_run",
		"Azure: set | Client secret: stored | GitHub token: stored true",
		"off,dry_run,on",
		"false,false true,true false,true",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The credential lines follow each read and each save, both ways.
func TestBurstAzureCredentials(t *testing.T) {
	got := runConnectJS(t, azureCard+`
const lines = c => console.log(["Client secret: stored", "Client secret: not stored", "GitHub token: stored", "GitHub token: not stored"].filter(x => text(c).includes(x)).join(", ") + " | " + text(find(c, n => n.classList.contains("fold-toggle") && text(n).includes("Azure"))));
const again = async () => { fire(button(c, "Check again"), "click"); await tick(20); lines(c); };
blocked = ["azure_secret_missing", "github_token_missing"];
let c = await open({ azure: AZ });
lines(c);
blocked = ["github_token_missing"];
await again();
blocked = ["azure_secret_missing"];
await again();
// From the reply of a save, also of the mode alone, when the read then fails.
api.burst = async () => { throw new ApiError(500, "internal", "internal error"); };
flags = { burst_azure_secret_set: true, burst_github_token_set: false };
field(c, "max").value = "3";
await save(c);
lines(c);
flags = { burst_azure_secret_set: false, burst_github_token_set: true };
field(c, "mode").value = "off";
await save(c);
lines(c);`)
	want := strings.Join([]string{
		"Client secret: not stored, GitHub token: not stored | › Azure: set, credentials not stored",
		"Client secret: stored, GitHub token: not stored | › Azure: set, GitHub token not stored",
		"Client secret: not stored, GitHub token: stored | › Azure: set, client secret not stored",
		"Client secret: stored, GitHub token: not stored | › Azure: set, GitHub token not stored",
		"Client secret: not stored, GitHub token: stored | › Azure: set, client secret not stored",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Nothing that has the focus goes away without passing it on, and what is
// typed while a save runs stays.
func TestBurstAzureFocus(t *testing.T) {
	got := runConnectJS(t, azureCard+`
// As a browser does it: what leaves the page, is hidden or is disabled loses the focus.
let c;
const hidden = n => !!n && (n.hidden || n.classList.contains("hidden") || hidden(n.parent));
const inPage = n => { for (; n; n = n.parent) if (n === c || n.attrs.id === "confirm-password") return true; return false; };
Node.prototype.focus = function () { if (!hidden(this) && !this.disabled) document.activeElement = this; };
const settle = () => { const a = document.activeElement; if (!a || !inPage(a) || hidden(a) || a.disabled) document.activeElement = document.body; };
const at = () => { settle(); const a = document.activeElement; return a === document.body ? "LOST" : a.attrs.id || text(a); };
const azure = () => find(c, n => n.classList.contains("fold-toggle") && text(n).includes("Azure"));
const slow = () => { let go; const was = answer; answer = async p => { settle(); await new Promise(r => { go = r; }); answer = was; return was(p); }; return async () => { go(); await tick(20); }; };

c = await open({ azure: AZ });
fire(azure(), "click");
const region = field(c, "azure-region"), group = field(c, "azure-resource_group");
region.value = " northeurope ";
region.focus();
await save(c);
console.log("Enter in a field:", at(), field(c, "azure-region") === region, region.value);

region.value = "eastus";
let end = slow();
await save(c);
group.value = "typed-rg";
await end();
console.log("typed meanwhile:", group.value, region.value, took().split(";").pop());
await save(c);
console.log("sent next:", took());

field(c, "max").value = "3";
field(c, "save").focus();
end = slow();
await save(c);
await end();
console.log("Save:", at());

group.value = "other-rg";
const good = answer;
refuse(409, "burst_vms_exist", "On-demand VMs still exist.");
await save(c);
const undo = button(c, "Undo Azure changes");
undo.focus();
fire(undo, "click");
console.log("Undo:", at().includes("Azure: set"), group.value);
answer = good;

// Remove, and Undo of it while the save runs: the fields keep their text.
sent = [];
fire(field(c, "azure-remove"), "click");
end = slow();
await save(c);
fire(field(c, "azure-remove"), "click");
field(c, "azure-remove").focus();
await end();
console.log("undone meanwhile:", took(), at().includes("Azure: not set"), group.value, group.disabled);
await save(c);
console.log("sent next:", took());
fire(field(c, "azure-remove"), "click");
await save(c);
console.log("removed:", took(), JSON.stringify(group.value), group.disabled);

// Remove pressed while a save runs that finds Azure already removed.
kept = AZ;
c = await open({ azure: AZ });
field(c, "max").value = "3";
kept = null;
end = slow();
await save(c);
fire(field(c, "azure-remove"), "click");
await end();
console.log("removed elsewhere:", field(c, "azure-region").disabled);

// A read replaces the buttons and the copy box.
kept = AZ;
blocked = ["azure_secret_missing"];
c = await open({ azure: AZ });
const pre = find(c, n => n.tag === "pre");
pre.focus();
blocked = [];
field(c, "max").value = "3";
flags = { burst_azure_secret_set: true, burst_github_token_set: true };
await save(c);
console.log("copy box:", at());
const none = find(c, n => n.classList.contains("fold-toggle") && text(n).includes("Cloud VMs"));
fire(none, "click");
button(c, "Check again").focus();
field(c, "max").value = "4";
await save(c);
console.log("a button in the state:", at());`)
	want := strings.Join([]string{
		"Enter in a field: burst-azure-region true northeurope",
		`typed meanwhile: typed-rg eastus [{"whole":"dry_run","azure":"8 eastus"},{}]`,
		`sent next: [{"whole":"dry_run","azure":"8 eastus"},{}]`,
		"Save: burst-save",
		"Undo: true typed-rg",
		`undone meanwhile: [{"whole":"dry_run","azure":null},{}] true typed-rg false`,
		`sent next: [{"whole":"dry_run","azure":"8 eastus"},{}]`,
		`removed: [{"whole":"dry_run","azure":null},{}] "" false`,
		"removed elsewhere: false",
		"copy box: › Azure: set",
		"a button in the state: › Cloud VMs",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// After a save whose result is not known, or a change elsewhere: Off or dry run
// still gets out, nothing else does, and no edit is called no change.
func TestBurstAzureUnsure(t *testing.T) {
	got := runConnectJS(t, azureCard+`
const good = answer;
let c;
const say = async (what, set = {}) => { for (const [id, v] of Object.entries(set)) field(c, id).value = v; await save(c); console.log(what + ": " + took() + (byId("confirm-password") ? " asks" : "") + " | " + said(c)); };
const lose = async (what, burst, set) => { c = await open({ azure: AZ, ...burst }); await say(what, set); if (byId("confirm-password")) { await confirm("pw"); fire(button(byId("confirm-password"), "Cancel"), "click"); await tick(20); console.log(took() + " | " + said(c)); } };
const lost = () => refuse(0, "network", "Could not reach the server.");

lost();
let before = reads;
await lose("lost, dry run", { mode: "off" }, { mode: "dry_run" });
console.log(reads - before, "reads"); // the card opens, and the lost answer
answer = good;
await say("back to Off", { mode: "off" });
await say("again", {});
await say("then a limit", { max: "3" });
await say("then dry run", { mode: "dry_run" });

lost();
await lose("lost, on and a limit", { mode: "off" }, { mode: "on", max: "3" });
await say("on again");
await say("Off, lost too", { mode: "off" });
answer = good;
await say("Off, not a number beside it", { max: "x" });

lost();
await lose("lost, a limit", {}, { max: "3" });
answer = good;
await say("another limit", { max: "5" });
await say("put back", { max: "2" });

for (const [what, no] of [["502", async () => { throw new ApiError(502, "http_502", "Request failed (502)."); }], ["not readable", async () => null], ["no settings", async () => ({})]]) {
  answer = no;
  await lose(what, {}, { max: "3" });
  answer = good;
  await say("then back", { max: "2" });
}

refuse(401, "wrong_password", "Wrong admin password.");
await lose("on elsewhere", {}, { max: "3" });
answer = good;
await say("the same again");
await say("then Off", { mode: "off" });
refuse(409, "burst_limits", "send confirm_limits: true.");
await lose("off elsewhere", { mode: "on" }, { max: "3" });
answer = good;
await say("nothing edited", { max: "2" });

// Lost in the dialog, then a wrong password there: the card still says so.
c = await open({ mode: "on", azure: AZ });
field(c, "max").value = "3";
await save(c);
lost();
await confirm("pw");
refuse(401, "wrong_password", "Wrong admin password.");
await confirm("pw");
fire(button(byId("confirm-password"), "Cancel"), "click");
await tick(20);
console.log(said(c));
// Lost in the dialog, then saved there: known again.
c = await open({ mode: "on", azure: AZ });
field(c, "max").value = "3";
await save(c);
lost();
await confirm("pw");
answer = good;
await confirm("pw");
sent = [];
await say("saved in the end");

// A refusal is an answer, and so is "another save is still running".
refuse(400, "bad_request", "pool 1: name 1–20 repos");
await lose("refused", {}, { max: "3" });
answer = good;
await say("put back", { max: "2" });
const store = makeStore({ burst: { ...BURST_DEMO, mode: "dry_run" } });
c = burstCard(store, ctx);
field(c, "mode").value = "dry_run";
let go;
answer = () => new Promise(r => { go = r; });
const other = store.burst({ mode: "dry_run" });
await say("busy", { max: "3" });
go({ burst: { ...BURST_DEMO, mode: "dry_run" } });
await other;
answer = good;
await say("put back", { max: "2" });`)
	const mayBe, unknown, mode = "The change may have been saved. Reload to see what is stored.", "It is not known what is stored. Reload to see it.", "Only the mode was saved. Reload to see the other settings."
	want := strings.Join([]string{
		`lost, dry run: [{"mode":"dry_run"},{}] | Could not reach the server. ` + mayBe,
		"2 reads",
		`back to Off: [{"mode":"off"},{}] | ` + mode,
		`again: [{"mode":"off"},{}] | ` + mode,
		"then a limit: nothing | " + unknown,
		`then dry run: [{"mode":"dry_run"},{}] | ` + mode,
		"lost, on and a limit: nothing asks | ",
		`[{"whole":"on"},{"password":"pw","confirm_limits":true}] | Could not reach the server. ` + mayBe,
		"on again: nothing | " + unknown,
		`Off, lost too: [{"mode":"off"},{}] | Could not reach the server. ` + mayBe,
		`Off, not a number beside it: [{"mode":"off"},{}] | ` + mode,
		`lost, a limit: [{"whole":"dry_run"},{}] | Could not reach the server. ` + mayBe,
		"another limit: nothing | " + unknown,
		`put back: [{"mode":"dry_run"},{}] | ` + mode,
		`502: [{"whole":"dry_run"},{}] | Request failed (502). ` + mayBe,
		`then back: [{"mode":"dry_run"},{}] | ` + mode,
		`not readable: [{"whole":"dry_run"},{}] | The answer could not be read. ` + mayBe,
		`then back: [{"mode":"dry_run"},{}] | ` + mode,
		`no settings: [{"whole":"dry_run"},{}] | The answer could not be read. ` + mayBe,
		`then back: [{"mode":"dry_run"},{}] | ` + mode,
		`on elsewhere: [{"whole":"dry_run"},{}] | On-demand VMs were turned on elsewhere, so nothing was saved. Reload to see the current settings.`,
		"the same again: nothing | " + unknown,
		`then Off: [{"mode":"off"},{}] | ` + mode,
		"off elsewhere: nothing asks | ",
		`[{"whole":"on"},{"password":"pw"}] | On-demand VMs were turned off elsewhere, so nothing was saved. Reload to see the current settings.`,
		"nothing edited: nothing | " + unknown,
		unknown,
		"saved in the end: nothing | Nothing was changed.",
		`refused: [{"whole":"dry_run"},{}] | pool 1: name 1–20 repos`,
		"put back: nothing | Nothing was changed.",
		`busy: [{"mode":"dry_run"},{}] | Another save is still running. Try again in a moment.`,
		"put back: nothing | Nothing was changed.",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
