// Manage providers: the provider rule editor, in a small dialog opened from
// the Jobs page's Provider filter. Same API (PATCH {provider_rules}), same
// validation and the same serialised saves as before (#135).
import { h } from './dom.js';
import { api } from './api.js';
import { withIcon } from './icons/lucide.js';
import * as kit from './kit/index.js';
import { makeStore } from './settingsstore.js';

function msgEl() {
  return h('div', { class: 'msg', role: 'status', 'aria-live': 'polite' });
}
function say(el, kind, text) {
  el.className = `msg ${kind}`;
  el.textContent = text;
}

// Runner provider rules (SPEC.md §3.1.1): label rules checked before the
// maintained mapping. On the Jobs page, Provider filter → Manage providers. A job outside the fleet whose label or runner name
// starts with the prefix is shown as the named provider. The list is saved
// whole with PATCH {provider_rules}.
const MAX_RULES = 50;
export function providerRulesSection(store) {
  const msg = msgEl();
  const list = h('div', { class: 'rules' });
  const row = (r = { prefix: '', name: '' }) => {
    const n = list.children.length + 1;
    const prefix = h('input', { type: 'text', class: 'mono rule-prefix', value: r.prefix, placeholder: 'acme-runner-', autocomplete: 'off', spellcheck: 'false', 'aria-label': `Rule ${n}: label or runner name prefix` });
    const name = h('input', { type: 'text', class: 'rule-name', value: r.name, placeholder: 'Provider name', autocomplete: 'off', maxlength: 40, 'aria-label': `Rule ${n}: provider name` });
    const remove = h('button', { class: 'btn ghost small', type: 'button', 'aria-label': `Remove rule ${n}` }, withIcon('trash-2', 'Remove'));
    const el = h('div', { class: 'row rule' }, prefix, h('span', { class: 'muted', 'aria-hidden': 'true' }, '→'), name, remove);
    remove.addEventListener('click', () => { el.remove(); addBtn.disabled = false; syncHint(); });
    list.appendChild(el);
    return prefix;
  };
  for (const r of store.st.provider_rules || []) row(r);
  // One line while the list is empty; it goes once a rule row exists.
  const hint = h('p', { class: 'muted small rules-hint' }, 'No rules: built-in providers only.');
  const syncHint = () => { hint.hidden = list.children.length > 0; };
  syncHint();
  const addBtn = h('button', { class: 'btn small', type: 'button' }, withIcon('plus', 'Add rule'));
  addBtn.disabled = list.children.length >= MAX_RULES;
  addBtn.addEventListener('click', () => {
    row().focus();
    addBtn.disabled = list.children.length >= MAX_RULES;
    syncHint();
  });
  const save = store.button(h('button', { class: 'btn', type: 'submit' }, 'Save rules'));
  const form = h('form', null, list, h('div', { class: 'row' }, addBtn, save));
  form.addEventListener('submit', async e => {
    e.preventDefault();
    const rules = [...list.querySelectorAll('.rule')].map(el => ({
      prefix: el.querySelector('.rule-prefix').value.trim(),
      name: el.querySelector('.rule-name').value.trim(),
    })).filter(r => r.prefix || r.name);
    const bad = rules.findIndex(r => !r.prefix || !r.name);
    if (bad >= 0) { say(msg, 'err', `Rule ${bad + 1}: fill in both the prefix and the name.`); return; }
    try {
      await store.rules(rules);
      say(msg, 'ok', rules.length ? 'Saved. Jobs are reclassified on the next refresh.' : 'Rules cleared.');
    } catch (err) {
      say(msg, 'err', err.message);
    }
  });
  return h('div', { class: 'adv-section' },
    h('div', { class: 'row' }, h('h3', null, 'Runner providers'),
      kit.infoTip([
        'A job outside the fleet whose label or runner name starts with a prefix is shown as that provider, before the built-in ones (Blacksmith, Depot, GitHub-hosted and others). A self-hosted runner that matches none counts as yours: if a service runs it, add a rule with that service\'s name.',
        'A built-in name works too. "GitHub larger runners" is for larger runners with a name, label and group of their own, which otherwise count as yours. "Your runners without an agent" is for your own runners shown as Other.',
        'Pick a prefix only those runners have: ubuntu- would match GitHub-hosted jobs as well.',
      ],
        { label: 'About runner provider rules', key: 'settings:provider-rules' })),
    hint, form, msg);
}

// openProviderRules(ctx, opener): loads Settings, opens the dialog, and
// reloads the page after a save so jobs are reclassified.
export async function openProviderRules(ctx, opener) {
  let st;
  try { st = await api.settings(); } catch (err) {
    if (opener) opener.title = `Couldn't load providers: ${err.message}`;
    return;
  }
  const store = makeStore(st);
  let saved = false;
  store.onChange(() => { saved = true; });
  const close = h('button', { class: 'btn', type: 'button' }, 'Done');
  const d = h('dialog', { class: 'dlg', id: 'provider-rules', 'aria-label': 'Manage providers' },
    h('h2', null, 'Manage providers'),
    providerRulesSection(store),
    h('div', { class: 'dlg-actions' }, close));
  close.addEventListener('click', () => d.close());
  d.addEventListener('close', () => {
    ctx.paused = false;
    d.remove();
    if (saved) ctx.reload({ quiet: true, force: true });
    if (opener && opener.isConnected) opener.focus();
  });
  document.body.appendChild(d);
  ctx.paused = true;
  d.showModal();
  const first = d.querySelector('input, button');
  if (first) first.focus();
}
