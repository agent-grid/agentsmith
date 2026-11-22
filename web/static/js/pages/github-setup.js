// Settings → GitHub → "Set up GitHub": what Connect GitHub opens when this
// server has no GitHub App (SPEC §4.1, "Bring your own app from the
// dashboard"). Three steps, one line each; details behind an InfoTip.
//   1. Create the GitHub app: a prefilled github.com link (nothing secret).
//   2. Paste the Client ID: saved as a candidate (PUT /api/ui/github/app).
//   3. Connect: the device flow. The candidate becomes the app on confirm.
//
//   setupStep({ st, back, connect, saved }) → Node
//     st       the current Settings (st.github_app.candidate)
//     back     returns the card to its Connect GitHub button
//     connect  (button, msg) starts the device flow
//     saved    called after the Client ID is saved
import { h } from '../dom.js';
import { api } from '../api.js';
import { withIcon, lucide } from '../icons/lucide.js';
import * as kit from '../kit/index.js';
import { createURL, CLIENT_ID_RE } from '../ghstate.js';

// A unique-enough app name: GitHub App names are global.
function appName() {
  const abc = 'abcdefghijklmnopqrstuvwxyz234567';
  const b = crypto.getRandomValues(new Uint8Array(4));
  return `Agent Smith ${[...b].map(x => abc[x % 32]).join('')}`;
}

function step(n, title, done, tip, ...kids) {
  return h('li', { class: ['gh-step', done ? 'done' : null] },
    h('span', { class: 'gh-step-n', 'aria-hidden': 'true' }, done ? lucide('check') : String(n)),
    h('div', { class: 'gh-step-body' },
      h('div', { class: 'row gh-step-head' }, h('span', { class: 'gh-step-title' }, title), done ? h('span', { class: 'vh' }, '(done)') : null, tip ? kit.infoTip(tip, { label: `About: ${title}` }) : null),
      ...kids));
}

export function setupStep({ st, back, connect, saved }) {
  const cand = (st.github_app && st.github_app.candidate) || null;
  const name = appName();

  // 1. Create the GitHub app, under the user or an organization.
  // One primary action per step: Create app first, then Save Client ID once
  // the field holds one, then Connect GitHub once it is saved.
  const create = h('a', { class: ['btn', cand ? null : 'primary'], target: '_blank', rel: 'noopener noreferrer' }, withIcon('arrow-right', 'Create app on GitHub'));
  const forOrg = h('input', { type: 'checkbox', id: 'gh-for-org' });
  const org = h('input', { type: 'text', id: 'gh-org', class: 'mono hidden', placeholder: 'organization', 'aria-label': 'Organization login', autocomplete: 'off', spellcheck: 'false', style: 'width:160px' });
  const orgErr = h('span', { class: 'gate-reason' });
  const paintLink = () => {
    org.classList.toggle('hidden', !forOrg.checked);
    const o = forOrg.checked ? org.value.trim() : '';
    const href = forOrg.checked && !o ? '' : createURL(name, o);
    if (href) { create.href = href; create.removeAttribute('aria-disabled'); } else { create.removeAttribute('href'); create.setAttribute('aria-disabled', 'true'); }
    orgErr.textContent = forOrg.checked && o && !href ? 'Not an organization name' : '';
  };
  forOrg.addEventListener('change', () => { paintLink(); if (forOrg.checked) org.focus(); });
  org.addEventListener('input', paintLink);
  paintLink();

  // 2. Paste the Client ID.
  const idInput = h('input', { type: 'text', id: 'gh-client-id', class: 'mono', placeholder: 'Iv23li…', 'aria-label': 'Client ID', autocomplete: 'off', spellcheck: 'false', maxlength: 66, style: 'flex:1;min-width:180px' });
  const idSave = h('button', { class: 'btn', type: 'submit', disabled: true }, 'Save Client ID');
  // Save is on only for something shaped like a Client ID, and then it is
  // the one primary action of the form.
  const gateSave = () => {
    const ok = CLIENT_ID_RE.test(idInput.value.trim());
    idSave.disabled = !ok;
    idSave.classList.toggle('primary', ok);
    create.classList.toggle('primary', !ok && !cand);
  };
  idInput.addEventListener('input', () => { idMsg.textContent = ''; gateSave(); });
  const idMsg = h('div', { class: 'msg', role: 'status', 'aria-live': 'polite' });
  const idForm = h('form', { class: 'row', novalidate: true }, idInput, idSave);
  idForm.addEventListener('submit', async e => {
    e.preventDefault();
    const v = idInput.value.trim();
    if (!CLIENT_ID_RE.test(v)) { idMsg.className = 'msg err'; idMsg.textContent = 'Starts with Iv: letters, digits and dots.'; idInput.focus(); return; }
    idSave.disabled = true;
    try {
      await api.githubAppSave({ client_id: v });
      saved();
    } catch (err) {
      idMsg.className = 'msg err';
      idMsg.textContent = err.message;
      idSave.disabled = false;
    }
  });
  let idRow = idForm;
  if (cand) {
    const change = h('button', { class: 'btn link small', type: 'button' }, 'Change');
    idRow = h('div', { class: 'row' }, h('span', { class: 'mono' }, cand.client_id), change);
    change.addEventListener('click', () => {
      idRow.replaceWith(idForm);
      idInput.value = cand.client_id;
      gateSave();
      idInput.focus();
      idInput.select();
    });
  }

  // 3. Connect.
  // Until a Client ID is saved there is nothing to connect: say so instead
  // of showing a dead button.
  const go = h('button', { class: 'btn primary', type: 'button', id: 'gh-setup-connect' }, withIcon('plug', 'Connect GitHub'));
  const goMsg = h('div', { class: 'msg', role: 'status', 'aria-live': 'polite' });
  go.addEventListener('click', () => connect(go, goMsg));
  const goRow = cand ? h('div', { class: 'row' }, go) : h('div', { class: 'small muted' }, 'Client ID required');

  const cancel = h('button', { class: 'btn link small', type: 'button' }, 'Cancel');
  cancel.addEventListener('click', back);

  return h('div', { class: 'gh-setup', 'data-step': 'setup' },
    h('div', { class: 'row gh-line' }, h('h3', { class: 'gh-setup-title' }, 'Set up GitHub'), h('span', { class: 'spacer', style: 'flex:1' }), cancel),
    h('ol', { class: 'gh-steps' },
      step(1, 'Create the GitHub app', !!cand, [
        'A private app on your account or organization: Actions, Administration and Metadata read only.',
        'No webhook, no callback URL. Agent Smith never sees a key or secret: don\'t generate a private key or client secret, and the app can stay without either.',
        'Create it under the organization that owns the repos: a private app installs only on its owner.',
      ],
      h('div', { class: 'row' }, create,
        h('label', { class: 'row small', style: 'gap:6px' }, forOrg, 'for an organization'), org, orgErr),
      h('div', { class: 'gh-step-note small' }, 'Tick Enable Device Flow, then Create.')),
      step(2, 'Paste the Client ID', !!cand, [
        'On the new app\'s page, under About: Client ID.',
        'It is saved as a candidate: it replaces nothing until you connect with it.',
        'A github_app_client_id in server.json wins over it.',
      ], idRow, idMsg),
      step(3, 'Connect', false, null, goRow, goMsg)));
}
