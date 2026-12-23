package web

import (
	"os"
	"path/filepath"
	"testing"
)

// A provider-rule save holds the page's one-at-a-time save guard for the
// whole request: while it is pending every save button stays disabled and
// a second rule save or a settings write is refused, so an older rule list
// can never land after a newer one.
func TestProviderRuleSavesAreSerialized(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(`globalThis.GH_STATE = "connected";`+"\n"+fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
const { api } = await import("./js/api.js");
const { makeStore } = await import("./js/settingsstore.js");
let release;
api.patchSettings = body => new Promise(r => { release = () => r({ provider_rules: body.provider_rules }); });
api.saveSettings = async s => s;
const store = makeStore({ watched_repos: [], provider_rules: [] });
const save = store.button(new Node("button")), add = store.button(new Node("button"));
const first = store.rules([{ prefix: "old-", name: "Old" }]);
const held = [save.disabled, add.disabled].join("+");
const second = await store.rules([{ prefix: "new-", name: "New" }]).then(() => "saved", e => "refused");
const write = await store.write({}).then(() => "saved", e => "refused");
const stillHeld = save.disabled;
release();
await first;
const after = [save.disabled, store.st.provider_rules[0].prefix].join("+");
const third = store.rules([{ prefix: "new-", name: "New" }]);
release();
await third;
console.log([held, second, write, stillHeld, after, store.st.provider_rules[0].prefix].join(" "));
process.exit(0);`)
	if want := "true+true refused refused true false+old- new-"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// Custom providers named by user rules join the Jobs Provider filter, once
// each, before Other; a rule named after a built-in extends it instead.
func TestProviderOptionsIncludeCustom(t *testing.T) {
	t.Parallel()
	got := runJS(t, `const p = await import("./js/providers.js");
const opts = p.providerOptions([{ prefix: "a-", name: "Acme CI" }, { prefix: "b-", name: "acme ci" }, { prefix: "bs-", name: "blacksmith" }, { prefix: "c-", name: "Acme CI" }]);
console.log(opts.map(o => o[0]).join(","));
console.log([p.ruleProviderID("Fleet"), p.providerName("custom:Acme CI")].join(","));`)
	want := "fleet,own-no-agent,github,github-larger,blacksmith,depot,namespace,warpbuild,buildjet,ubicloud,custom:Acme CI,custom:acme ci,other\ncustom:Fleet,Acme CI"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The tips name the rules that correct a wrong guess, by names that map to
// the built-in providers.
func TestProviderTipsNameTheRules(t *testing.T) {
	t.Parallel()
	got := runJS(t, `const p = await import("./js/providers.js");
const quoted = s => s.match(/"([^"]+)"/)[1];
console.log([p.OWN_NO_AGENT_LIMITS, p.OTHER_HELP].map(s => p.ruleProviderID(quoted(s))).join(","));`)
	if want := "github-larger,own-no-agent"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// An empty rule list shows one hint line; it hides once a rule exists.
func TestProviderRulesEmptyHint(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(`globalThis.GH_STATE = "connected";`+"\n"+fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
const { makeStore } = await import("./js/settingsstore.js");
const { providerRulesSection } = await import("./js/providerrules.js");
const find = (n, cls) => n.classList && n.classList.contains(cls) ? n : n.kids.map(k => find(k, cls)).find(Boolean);
const empty = find(providerRulesSection(makeStore({ provider_rules: [] })), "rules-hint");
const one = find(providerRulesSection(makeStore({ provider_rules: [{ prefix: "a-", name: "A" }] })), "rules-hint");
console.log([empty.textContent, !!empty.hidden, !!one.hidden].join(" | "));
process.exit(0);`)
	if want := "No rules: built-in providers only. | false | true"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
