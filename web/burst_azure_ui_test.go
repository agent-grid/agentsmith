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
let sent = [], blocked = [], reads = 0, kept = AZ, answer = async p => { if (p.burst.azure !== undefined) kept = p.burst.azure; return { burst: { ...BURST_DEMO, ...p.burst, azure: kept } }; };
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
field(c, "max").value = "3";
await say("on, a limit", c);
await confirm("pw1");
console.log(took());
c = await open({ azure: AZ });
field(c, "mode").value = "on";
await say("turned on", c);
console.log(text(byId("confirm-password")).includes("At most 2 VMs at once, $10.00 and 48 VM-hours a day. VMs still running when that is reached can add up to $2.74."), !!button(byId("confirm-password"), "Turn on"));
await confirm("pw2");
console.log(took());`)
	want := strings.Join([]string{
		`the mode alone: [{"mode":"off"},{}]`,
		`a limit: [{"whole":"off"},{}]`,
		`the mode again: [{"mode":"dry_run"},{}]`,
		`a field: [{"whole":"dry_run","azure":"8 northeurope"},{}]`,
		`saved, so not edited: [{"whole":"dry_run"},{}]`,
		`put back: [{"whole":"dry_run"},{}]`,
		`no size: [{"whole":"dry_run","azure":"7 northeurope"},{}]`,
		"true true nothing",
		"false",
		`removed: [{"whole":"dry_run","azure":null},{}]`,
		`the mode and a limit: [{"whole":"off"},{}]`,
		`the mode and a field: [{"whole":"off","azure":"8 eastus"},{}]`,
		`the mode and a pool: [{"whole":"off"},{}]`,
		`off from on: [{"mode":"off"},{}]`,
		"on, a limit: nothing asks",
		`[{"whole":"on"},{"password":"pw1"}]`,
		"turned on: nothing asks",
		"true true",
		`[{"whole":"on"},{"password":"pw2","confirm_limits":true}]`,
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// What each refusal does. Nothing typed is lost, and nothing is sent again.
func TestBurstAzureRefused(t *testing.T) {
	got := runConnectJS(t, azureCard+`
let c = await open({ azure: AZ });
const max = field(c, "max");
max.value = "4";
const say = async what => { await save(c); console.log(what + ": " + said(c) + " | " + sent.splice(0).length + " sent, " + max.value + (byId("confirm-password") ? ", asks" : "")); };
refuse(401, "wrong_password", "Wrong admin password.");
await say("turned on elsewhere");
refuse(429, "rate_limited", "too many wrong passwords; try again later");
await say("the same, limited");
refuse(500, "internal", "internal error");
await say("500");
refuse(0, "network", "Could not reach the server.");
await say("no answer");
refuse(409, "burst_public_repo", "pool 1: acme/web is public. Public repositories get no on-demand VMs.");
await say("public");

const toggle = find(c, n => n.classList.contains("fold-toggle") && text(n).includes("Azure"));
field(c, "azure-tenant_id").value = "x";
refuse(400, "bad_request", "burst azure.tenant_id is missing or not valid");
await say("a field");
const bad = () => ["tenant_id", "region"].map(k => field(c, "azure-" + k).attrs["aria-invalid"]).join();
console.log(toggle.attrs["aria-expanded"], bad());
refuse(400, "bad_request", "pool 1: name 1–20 repos");
await say("no field");
console.log(bad());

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
console.log(JSON.stringify(said(c)));`)
	want := strings.Join([]string{
		"turned on elsewhere: On-demand VMs were turned on elsewhere, so nothing was saved. Reload to see the current settings. | 1 sent, 4",
		"the same, limited: On-demand VMs were turned on elsewhere, so nothing was saved. Reload to see the current settings. | 1 sent, 4",
		"500: internal error | 1 sent, 4",
		"no answer: Could not reach the server. The change may have been saved. Reload to see what is stored. | 1 sent, 4",
		"public: pool 1: acme/web is public. Public repositories get no on-demand VMs. | 1 sent, 4",
		"a field: Tenant ID is missing or not valid. | 1 sent, 4",
		"true true,false",
		"no field: pool 1: name 1–20 repos | 1 sent, 4",
		"false,false",
		"VMs exist: On-demand VMs still exist. Nothing was saved, also not your other changes. Undo Azure changes | 1 sent, 4",
		"1 x",
		`true "" 4`,
		"true true",
		"true",
		"Tenant ID is missing or not valid. true,false",
		`""`,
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
const show = c => console.log(["Azure: set", "Azure: not set", "Client secret: stored", "Client secret: not stored", "GitHub token: stored", "GitHub token: not stored", "then delete the file", "set-credential azure < azure-secret.txt", "set-credential github < github-token.txt"].filter(x => text(fold(c)).includes(x)).join(" | "), !!field(c, "azure-remove"));
blocked = ["unavailable"];
let c = await open({});
show(c);
console.log(inputs(c) === `+string(names)+`.sort().join(), [...field(c, "mode").children].map(o => o.value).join());
show(await open({ azure: AZ }, { burst_azure_secret_set: true, burst_github_token_set: true }));
blocked = ["azure_unset"];
c = await open({});
console.log([...field(c, "mode").children].map(o => o.value).join());
const { burstCredentials } = await import("./js/mock_burst.js");
console.log(["burst", "burston", "burstblocked"].map(n => Object.values(burstCredentials(n)).join()).join(" "));`)
	want := strings.Join([]string{
		"Azure: not set | Client secret: not stored | GitHub token: not stored | then delete the file | set-credential azure < azure-secret.txt | set-credential github < github-token.txt false",
		"true off,dry_run",
		"Azure: set | Client secret: stored | GitHub token: stored true",
		"off,dry_run,on",
		"false,false true,true false,true",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
