// The fold "Azure" of the Settings card for on-demand runners (SPEC.md §3.8):
// where the VMs go, and whether the two credentials are stored. A credential
// is set only on the server, so there is no input for one.
import { h } from './dom.js';
import * as kit from './kit/index.js';

const ID = '00000000-0000-0000-0000-000000000000';
// The API's name, the label, and an example.
const FIELDS = [
  ['subscription_id', 'Subscription ID', ID], ['tenant_id', 'Tenant ID', ID], ['client_id', 'Client ID', ID],
  ['resource_group', 'Resource group', 'burst-rg'], ['region', 'Region', 'westeurope'],
  ['vm_size', 'VM size', 'Standard_D8ads_v6'],
  ['subnet_id', 'Subnet, full resource ID', '/subscriptions/…/subnets/vms'],
  ['image_id', 'Image version, full resource ID', '/subscriptions/…/versions/1.0.0'],
];
export const azureLabel = name => (FIELDS.find(f => f[0] === name) || [])[1];

function credential(what, stored, name, file) {
  if (stored) return [h('p', { class: 'small' }, `${what}: stored`)];
  return [h('p', { class: 'small' }, `${what}: not stored. Put it in a file on the server that only you can read, run this there, then delete the file.`),
    kit.commandBox({ text: `agentsmith server burst set-credential ${name} < ${file}` })];
}

// azureFold is { el, value, saved, undo, mark, credentials }. value() is what
// a save sends: undefined when nothing was edited, null to remove, else every
// field. The inputs stay for good: one can have the focus, or be typed in
// while a save runs. mark(name, why) shows which field was refused.
export function azureFold(st) {
  let stored = null, sent = null, removing = false;
  const inputs = {}, boxes = {}, shown = new Map(); // shown: whether each credential is stored
  const fields = FIELDS.map(([name, label, example]) => {
    const input = inputs[name] = h('input', { id: `burst-azure-${name}`, class: 'mono', type: 'text', value: '', placeholder: example, autocomplete: 'off', spellcheck: 'false' });
    return boxes[name] = h('div', { class: 'field' }, h('label', { for: `burst-azure-${name}` }, label), input);
  });
  const reason = h('div', { class: 'msg err', id: 'burst-azure-why' }); // in the refused field's box
  const note = h('span', { class: 'small', role: 'status' });
  const remove = h('button', { class: 'btn small', type: 'button', id: 'burst-azure-remove' }, 'Remove');
  const row = h('div', { class: 'row' }, remove, note);
  const label = h('span'), secret = h('div'), token = h('div');
  const fold = kit.fold({ key: 'settings:burst-azure', label, body: [h('div', { class: 'burst-nums' }, fields), row, secret, token] });
  const toggle = fold.firstChild;
  const el = h('div', { 'data-scope': 'burst-azure' }, fold);

  // leave moves the focus to the toggle when it is in a box that goes away.
  const leave = box => { if (box.contains(document.activeElement)) toggle.focus(); };

  function setRemoving(on) {
    removing = on;
    for (const i of Object.values(inputs)) i.disabled = on;
    remove.textContent = on ? 'Undo' : 'Remove';
    note.textContent = on ? 'Removed when you save.' : '';
  }
  remove.addEventListener('click', () => setRemoving(!removing));

  // entitle says on the fold what is missing. Whether something is stored it
  // does not say, only that the page knows it is not.
  function entitle() {
    const missing = [[secret, 'client secret'], [token, 'GitHub token']].filter(([box]) => shown.get(box) === false).map(([, what]) => what);
    label.textContent = !stored ? 'Azure: not set' : `Azure: set${missing.length ? `, ${missing.length > 1 ? 'credentials' : missing[0]} not stored` : ''}`;
  }

  // fill shows what is stored in each field that which() picks.
  function fill(now, which) {
    stored = now || null;
    for (const [name] of FIELDS) if (which(name)) inputs[name].value = stored ? stored[name] : '';
    entitle();
    if (!stored) leave(row);
    row.classList.toggle('hidden', !stored);
  }

  // saved: the save that value() was for is done. What was typed since stays.
  function saved(now) {
    fill(now, name => (sent ? inputs[name].value.trim() === sent[name] : removing));
    if (!sent || !stored) setRemoving(false);
  }

  function undo() {
    unmark();
    fill(stored, () => true);
    setRemoving(false);
    toggle.focus();
  }

  // credentials shows whether each is stored.
  function credentials(azure, github) {
    for (const [box, is, ...words] of [[secret, azure, 'Client secret', 'azure', 'azure-secret.txt'], [token, github, 'GitHub token', 'github', 'github-token.txt']]) {
      if (shown.get(box) === is) continue;
      shown.set(box, is);
      leave(box);
      box.replaceChildren(...credential(words[0], is, words[1], words[2]));
    }
    entitle();
  }

  function unmark() {
    reason.remove();
    for (const i of Object.values(inputs)) {
      i.setAttribute('aria-invalid', 'false');
      i.removeAttribute('aria-describedby');
    }
  }

  function value() {
    unmark(); // a new try
    const now = Object.fromEntries(FIELDS.map(([name]) => [name, inputs[name].value.trim()]));
    sent = removing ? null : now;
    if (removing) return null;
    if (FIELDS.every(([name]) => now[name] === (stored ? stored[name] : ''))) return undefined;
    const { vm_size, ...rest } = now;
    return vm_size ? now : rest; // without: the server's default
  }

  // mark opens the fold, and shows which field was refused and why.
  function mark(name, why) {
    if (toggle.getAttribute('aria-expanded') !== 'true') toggle.click();
    unmark();
    if (!inputs[name]) return;
    inputs[name].setAttribute('aria-invalid', 'true');
    reason.textContent = why;
    boxes[name].append(reason);
    inputs[name].setAttribute('aria-describedby', 'burst-azure-why');
    inputs[name].focus();
  }

  fill(st.burst.azure, () => true);
  credentials(!!st.burst_azure_secret_set, !!st.burst_github_token_set);
  return { el, value, saved, undo, mark, credentials };
}
