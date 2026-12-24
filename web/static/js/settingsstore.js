// The one current settings object a page edits (Settings, the Jobs page's
// Manage providers dialog). Shared so every editor keeps the same rules:
// one save at a time, repo ticks merged per repo, provider rules saved
// whole and serialised.
import { api } from './api.js';
import { mergeWatch } from './ticks.js';

// One current settings object for the page. Full saves and opt-in changes run one
// at a time (every save button is disabled while one is in flight), and the
// saved result is what every part repaints from.
export function makeStore(st) {
  const buttons = new Set();
  const listeners = new Set();
  let busy = false;
  // One save at a time: every save button stays disabled until it ends.
  async function serial(fn) {
    if (busy) throw new Error('Another save is still running. Try again in a moment.');
    busy = true;
    for (const b of buttons) b.disabled = true;
    try {
      return await fn();
    } finally {
      busy = false;
      for (const b of buttons) b.disabled = false;
      for (const fn2 of listeners) fn2(st);
    }
  }
  return {
    st,
    button(b) { buttons.add(b); b.disabled = b.disabled || busy; return b; },
    onChange(fn) { listeners.add(fn); },
    get busy() { return busy; },
    // watch: one repo tick, PATCH /api/ui/settings {watch}. The server
    // merges it; ticks on other rows may be in flight and their responses
    // can arrive in any order, so only this repo's saved state is taken
    // from the response. An older response never rewrites other rows.
    async watch(repo, want) {
      const out = await api.patchSettings({ watch: { repo, watch: want } });
      st.watched_repos = mergeWatch(st.watched_repos, repo, out.watched_repos);
      for (const fn of listeners) fn(st);
    },
    async write(patch) {
      return serial(async () => Object.assign(st, await api.saveSettings({ ...st, ...patch })));
    },
    // A full Settings save also returns mcp_operate. Serialize both paths
    // so an older response cannot undo a confirmed change in the UI.
    async setMCPOperate(enabled, password) {
      return serial(async () => {
        await api.setMCPOperate(enabled, password);
        st.mcp_operate = enabled;
      });
    },
    // sync: the sync interval and the hourly request caps, PATCH. The response
    // also says what is in effect (github_sync).
    async sync(patch) {
      return serial(async () => {
        const out = await api.patchSettings(patch);
        for (const k of ['poll_interval_s', 'github_requests_per_hour', 'github_app_requests_per_hour', 'github_sync']) st[k] = out[k];
        return st;
      });
    },
    // burst: the on-demand runners object, or only its mode, PATCH {burst}.
    // extra goes beside it: password, confirm_limits.
    async burst(value, extra = {}) {
      return serial(async () => {
        const out = await api.patchSettings({ burst: value, ...extra });
        if (!out || !out.burst) throw new Error('The answer could not be read.');
        for (const k of ['burst', 'burst_azure_secret_set', 'burst_github_token_set']) st[k] = out[k];
        return st;
      });
    },
    // costs: vm_prices, the whole price list, and vm_limit, PATCH.
    async costs(patch) {
      return serial(async () => {
        const out = await api.patchSettings(patch);
        for (const k of ['vm_prices', 'vm_limit']) st[k] = out[k];
        return st;
      });
    },
    // rules: the whole provider rule list, PATCH {provider_rules}. Held by
    // the same one-at-a-time guard as write() for the whole request, so an
    // older list can never land after a newer one, and only the rules are
    // taken from the response.
    async rules(list) {
      return serial(async () => {
        const out = await api.patchSettings({ provider_rules: list });
        st.provider_rules = out.provider_rules || [];
        return st;
      });
    },
  };
}
