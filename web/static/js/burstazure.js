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
  if (stored) return h('p', { class: 'small' }, `${what}: stored`);
  return h('div', null, h('p', { class: 'small' }, `${what}: not stored. Put it in a file on the server, run this there, then delete the file.`),
    kit.commandBox({ text: `agentsmith server burst set-credential ${name} < ${file}` }));
}

// azureFold is { el, value, reset, mark }. value() is what a save sends:
// undefined when nothing was edited, null to remove, else every field.
export function azureFold(st) {
  const el = h('div', { 'data-scope': 'burst-azure' });
  let stored, inputs, removing, fold;

  // reset shows what is stored; saved: azure as it is now.
  function reset(saved) {
    stored = saved || null;
    removing = false;
    inputs = {};
    const fields = FIELDS.map(([name, label, example]) => {
      const input = inputs[name] = h('input', { id: `burst-azure-${name}`, class: 'mono', type: 'text', value: stored ? stored[name] : '', placeholder: example, autocomplete: 'off', spellcheck: 'false' });
      return h('div', { class: 'field' }, h('label', { for: `burst-azure-${name}` }, label), input);
    });
    const note = h('span', { class: 'small', role: 'status' });
    const remove = h('button', { class: 'btn small', type: 'button', id: 'burst-azure-remove' }, 'Remove');
    remove.addEventListener('click', () => {
      removing = !removing;
      for (const i of Object.values(inputs)) i.disabled = removing;
      remove.textContent = removing ? 'Undo' : 'Remove';
      note.textContent = removing ? 'Removed when you save.' : '';
    });
    fold = kit.fold({ key: 'settings:burst-azure', label: stored ? 'Azure: set' : 'Azure: not set', body: [
      h('div', { class: 'burst-nums' }, fields), stored ? h('div', { class: 'row' }, remove, note) : null,
      credential('Client secret', st.burst_azure_secret_set, 'azure', 'azure-secret.txt'),
      credential('GitHub token', st.burst_github_token_set, 'github', 'github-token.txt')] });
    el.replaceChildren(fold);
  }

  function value() {
    for (const i of Object.values(inputs)) i.setAttribute('aria-invalid', 'false'); // a new try
    if (removing) return null;
    const now = Object.fromEntries(FIELDS.map(([name]) => [name, inputs[name].value.trim()]));
    if (FIELDS.every(([name]) => now[name] === (stored ? stored[name] : ''))) return undefined;
    if (!now.vm_size) delete now.vm_size; // the server's default
    return now;
  }

  // mark opens the fold, and shows which field was refused.
  function mark(name) {
    const toggle = fold.firstChild;
    if (toggle.getAttribute('aria-expanded') !== 'true') toggle.click();
    for (const [k, i] of Object.entries(inputs)) i.setAttribute('aria-invalid', String(k === name));
    if (inputs[name]) inputs[name].focus();
  }

  reset(st.burst.azure);
  return { el, value, reset, mark };
}
