// Settings → Connect an agent (SPEC §5.5): the MCP URL and scoped API
// tokens. Creation and the operate opt-in use the shared password dialog.
// The token is shown once with the client setup. The snippets never
// hold the token: the stdio bridge keeps it in a 0600 file, and the direct
// HTTP form reads it from an environment variable.
import { h, ago, fmtISO, fmtTime } from '../dom.js';
import { api, OPERATE_TOOLS } from '../api.js';
import { pill } from '../status.js';
import * as kit from '../kit/index.js';
import { lucide, withIcon, setLabel } from '../icons/lucide.js';
import { confirmPassword } from '../confirmpw.js';
import { connectSetup, snippets } from '../connectsetup.js';

export const EXPIRIES = [
  { days: 30, label: '30 days' },
  { days: 90, label: '90 days' },
  { days: 365, label: '1 year' },
];
const OPERATE_EXPIRIES = [{ days: 7, label: '7 days' }, { days: 30, label: '30 days' }];
const NAME_MAX = 64;

function msgEl() {
  return h('div', { class: 'msg', role: 'status', 'aria-live': 'polite' });
}
function say(el, kind, text) {
  el.className = `msg ${kind}`;
  el.textContent = text;
}

// The dashboard address the snippets use: public_url, else this page's origin.
function dashboardURL(st) {
  return String((st && st.public_url) || location.origin).replace(/\/+$/, '');
}

// The setup commands live in connectsetup.js, shared with the card.
export { snippets };

const STATE_PILL = {
  active: () => null,
  expired: () => pill('warn', 'Expired'),
  revoked: () => pill('cancelled', 'Revoked'),
};

function expiryCell(t) {
  if (t.state !== 'active') return STATE_PILL[t.state] ? STATE_PILL[t.state]() : t.state;
  return h('span', { class: 'mono nowrap', title: fmtISO(t.expires_at) }, fmtTime(t.expires_at));
}

// Revoke with a second click to confirm.
function revokeButton(t, onDone, msg) {
  const b = h('button', { class: 'btn danger small', type: 'button', 'aria-label': `Revoke ${t.name}` }, withIcon('trash-2', 'Revoke'));
  let armed = false, timer = null;
  b.addEventListener('click', async () => {
    if (!armed) {
      armed = true;
      b.classList.add('armed');
      setLabel(b, 'Click again to revoke');
      timer = setTimeout(() => { armed = false; b.classList.remove('armed'); setLabel(b, 'Revoke'); }, 6000);
      return;
    }
    clearTimeout(timer);
    b.disabled = true;
    try {
      await api.revokeAPIToken(t.id);
      onDone();
    } catch (err) {
      armed = false;
      b.classList.remove('armed');
      setLabel(b, 'Revoke');
      b.disabled = false;
      say(msg, 'err', err.message);
    }
  });
  return b;
}

// Show stored grants even while the server-wide switch is off. Older rows
// without scope predate operate and are read-only.
function scopeLabel(t) {
  return t.scope === 'operate' ? pill('warn', 'Operate') : 'Read only';
}

function tokenTable(list, reload, msg) {
  const rows = list.map(t => h('tr', { 'data-scope': `token:${t.id}`, class: t.state !== 'active' ? 'ca-dim' : null },
    h('td', null, h('span', { class: 'row', style: 'gap:6px' }, h('span', { class: 'ca-name' }, t.name),
      t.new && t.state === 'active' ? h('span', { class: 'tag ca-new', title: 'Created in the last 24 hours' }, 'New') : null)),
    h('td', { class: 'small ca-scope' }, scopeLabel(t),
      t.scope === 'operate' ? (t.tools || []).map(tool => h('code', null, tool)) : null),
    h('td', { 'data-label': 'Created' }, ago(t.created_at)),
    h('td', { 'data-label': 'Last used' }, t.last_used_at ? ago(t.last_used_at) : h('span', { class: 'muted small' }, 'Never')),
    h('td', { 'data-label': 'Expires' }, expiryCell(t)),
    h('td', { class: 'num' }, t.state === 'active' ? revokeButton(t, reload, msg) : null)));
  return h('div', { class: 'table-wrap' }, h('table', { class: 't ca-tokens' },
    h('thead', null, h('tr', null, ['Name', 'Access', 'Created', 'Last used', 'Expires', ''].map(c => h('th', null, c)))),
    h('tbody', null, rows)));
}

function operateButton(ctx, store, lead) {
  const button = store.button(h('button', { class: 'btn small', type: 'button', id: 'ca-operate' }));
  const label = enable => enable ? 'Enable operate' : 'Disable operate';
  function update() {
    button.textContent = label(!store.st.mcp_operate);
    lead.textContent = store.st.mcp_operate
      ? 'Operate is on. Grants let agents manage machine drains and single-use join commands.'
      : 'Operate is off. All MCP tokens are limited to read access.';
  }
  update();
  store.onChange(update);
  button.addEventListener('click', () => {
    // A settings refresh can repaint the card while confirmation is open.
    // Keep the dialog and every attempt bound to the action the admin saw.
    const enable = !store.st.mcp_operate;
    return confirmPassword({
      ctx, opener: button, confirmLabel: label(enable),
      detail: enable
        ? 'Allow new operate tokens and restore grants on existing valid tokens. Depending on their grants, agents can drain machines or issue single-use join commands.'
        : 'Block new operate tokens. Existing tokens keep read access on their next request. Enabling operate again restores their grants.',
      why: 'Asked again because this affects all operate tokens.',
      action: password => store.setMCPOperate(enable, password),
    });
  });
  return button;
}

// connectCard shares the Settings store with the GitHub card.
// create: a name to open the Create token form with at once (the
// ?mock=createtoken state). created: a created token to open the dialog's
// Created view with at once (the ?mock=created state).
export function connectCard(ctx, store, { demo = false, create = '', created = null } = {}) {
  const body = h('div', { class: 'ca-panel' });
  const lead = h('p', { class: 'panel-lead', 'aria-live': 'polite' });
  const msg = msgEl();
  const url = dashboardURL(store.st);
  // Secondary: Settings keeps one primary button per state (Connect GitHub).
  const createBtn = h('button', { class: 'btn', type: 'button', id: 'ca-create' }, withIcon('plus', 'Create token'));
  const list = h('div', { class: 'ca-list' }, kit.dash());

  const reload = async () => {
    try {
      const out = await api.apiTokens();
      const items = (out && out.items) || [];
      list.replaceChildren(items.length
        ? tokenTable(items, reload, msg)
        : kit.emptyState({ text: 'No tokens. An agent with a read-only token can see machines, jobs, queue times and what needs attention.', inline: true }));
    } catch (err) {
      list.replaceChildren(kit.errorState({ what: 'the tokens', err, retry: reload, inline: true }));
    }
  };
  const open = preset => openCreate(ctx, { url, demo, opener: createBtn, onCreated: reload, canOperate: store.st.mcp_operate, ...preset });
  createBtn.addEventListener('click', () => open());
  if (create || created) requestAnimationFrame(() => open({ name: create, created }));

  // append() would turn a null child into the text "null": filter first.
  body.append(...[
    lead,
    h('div', { class: 'field' },
      h('div', { class: 'flabel' }, 'MCP URL'),
      kit.commandBox({ text: `${url}/mcp`, label: 'Copy the MCP URL', id: 'ca-url' })),
    demo ? h('p', { class: 'small muted' }, 'Demo mode: at most 3 tokens, each expiring in a day. The agent sees the demo\'s fake fleet.') : null,
    h('div', { class: 'row ca-head' }, h('h3', null, 'API tokens'), h('span', { class: 'spacer', style: 'flex:1' }), createBtn),
    list, msg,
    connectSetup(url, { primary: false, card: true })].filter(Boolean));
  const loaded = reload();
  const section = h('section', { class: 'panel', id: 'connect-agent', 'data-scope': 'panel:Connect an agent' },
    h('div', { class: 'panel-head' }, h('h2', null, 'Connect an agent'), h('span', { class: 'spacer' }), operateButton(ctx, store, lead)),
    h('div', { class: 'panel-body' }, body));
  // Resolves once the first token list (or its error) has rendered; tests
  // await it instead of guessing a delay (#147).
  section.loaded = loaded;
  return section;
}

// The Create token dialog: name, access, expiry. Create checks
// them, then "Confirm it's you" asks for the admin password and sends it with
// the create request. After that: the token once, then the client setup.
// name prefills the Name field (the ?mock=createtoken state).
export function openCreate(ctx, { url, demo, opener, onCreated, canOperate = false, name: preset = '', created: shown = null }) {
  const name = h('input', { id: 'ca-name', type: 'text', maxlength: NAME_MAX, autocomplete: 'off', spellcheck: 'false', placeholder: 'e.g. claude-laptop', required: true, value: preset });
  const expiry = h('select', { id: 'ca-expiry', disabled: demo });
  const submit = h('button', { class: 'btn primary', type: 'submit' }, 'Create');
  const msg = msgEl();
  const read = h('input', { type: 'radio', name: 'ca-scope', value: 'read', checked: true });
  const operate = h('input', { type: 'radio', name: 'ca-scope', value: 'operate', disabled: !canOperate });
  const access = h('fieldset', { class: 'ca-access' },
    h('legend', { class: 'flabel' }, 'Access'),
    h('label', { class: 'row' }, read, 'Read only'),
    h('label', { class: ['row', !canOperate && 'muted'] }, operate, canOperate ? 'Read and operate' : 'Read and operate (off)'));
  const checks = OPERATE_TOOLS.map(value => h('input', { type: 'checkbox', value }));
  const grants = h('fieldset', { class: 'ca-access ca-grants' },
    h('legend', { class: 'flabel' }, 'Grant at least one tool'),
    checks.map(box => h('label', { class: 'row' }, box, h('code', null, box.value))),
    h('p', { class: 'small muted' }, 'Agents can drain machines or issue join commands if granted access. Keep join commands private. Your MCP client settings determine whether you’re asked first.'));
  grants.addEventListener('change', () => say(msg, '', ''));

  function changeScope() {
    const grantTools = canOperate && operate.checked;
    grants.hidden = !grantTools;
    for (const box of checks) box.checked = false;
    const days = grantTools ? 7 : 90;
    // The server validates the requested days before applying its demo limit.
    const choices = demo ? [{ days, label: '1 day (demo)' }] : (grantTools ? OPERATE_EXPIRIES : EXPIRIES);
    expiry.replaceChildren(...choices.map(e => h('option', { value: String(e.days) }, e.label)));
    expiry.value = String(days);
    say(msg, '', '');
  }
  read.addEventListener('change', changeScope);
  operate.addEventListener('change', changeScope);
  changeScope();
  const form = h('form', { class: 'ca-form', novalidate: true },
    h('div', { class: 'field' }, h('label', { for: 'ca-name', class: 'flabel' }, 'Name'), name),
    access, grants,
    h('div', { class: 'field' }, h('label', { for: 'ca-expiry', class: 'flabel' }, 'Expires in'), expiry,
      demo ? h('div', { class: 'small muted' }, 'Demo mode: at most 3 tokens, each expiring in a day.') : null),
    h('div', { class: 'dlg-actions' }, msg, submit));

  const close = h('button', { class: 'btn icon dlg-x', type: 'button', 'aria-label': 'Close', title: 'Close' }, lucide('x'));
  const title = h('h2', null, 'Create token');
  const head = h('div', { class: 'row dlg-head' }, title, h('span', { class: 'spacer', style: 'flex:1' }), close);
  // Once the token exists the dialog says so.
  const showCreated = out => {
    d.classList.add('dlg-wide');
    title.textContent = 'Token created';
    d.setAttribute('aria-label', 'Token created');
    body.replaceChildren(createdView(out, url || String(out.mcp_url || '').replace(/\/mcp$/, ''), () => d.close()));
  };
  const body = h('div', { class: 'ca-body' }, form);
  const d = h('dialog', { class: 'dlg', id: 'ca-dialog', 'aria-label': 'Create token' }, head, body);
  let created = false;
  close.addEventListener('click', () => d.close());
  const onNav = () => d.close();
  window.addEventListener('hashchange', onNav);
  d.addEventListener('close', () => {
    window.removeEventListener('hashchange', onNav);
    ctx.paused = false;
    d.remove();
    if (created && onCreated) onCreated();
    if (opener && opener.isConnected) opener.focus();
  });

  form.addEventListener('submit', async e => {
    e.preventDefault();
    const n = name.value.trim();
    if (!n) { say(msg, 'err', 'Give the token a name, such as the agent or machine that will use it.'); name.focus(); return; }
    if (new TextEncoder().encode(n).length > NAME_MAX) { say(msg, 'err', 'The name is longer than 64 bytes.'); name.focus(); return; }
    const req = { name: n, scope: 'read', expires_days: Number(expiry.value) };
    if (canOperate && operate.checked) {
      req.scope = 'operate';
      req.tools = checks.filter(box => box.checked).map(box => box.value);
      if (!req.tools.length) { say(msg, 'err', 'Choose at least one tool.'); checks[0].focus(); return; }
    }
    say(msg, '', '');
    const out = await confirmPassword({
      ctx, opener: submit, confirmLabel: 'Create token',
      detail: req.tools ? `Grant ${req.tools.join(', ')} to ${n} for ${demo ? '1 day' : req.expires_days + ' days'}.` : '',
      why: 'Asked again so a signed-in browser alone cannot create a token.',
      action: password => api.createAPIToken({ ...req, password }),
    });
    if (!out) return; // Cancel: the form keeps its values.
    created = true;
    showCreated(out.value);
    // The Create button is gone: focus the token's Copy.
    const first = body.querySelector('button');
    if (first) first.focus();
  });

  document.body.appendChild(d);
  ctx.paused = true;
  d.showModal();
  if (shown) {
    created = true;
    showCreated(shown);
    const first = body.querySelector('button');
    if (first) first.focus();
  } else {
    name.focus();
  }
  return d;
}

// After Create: the token first, with "Shown once" beside it, then the same
// setup as the card.
function createdView(out, url, done) {
  const doneBtn = h('button', { class: 'btn', type: 'button' }, 'Done');
  doneBtn.addEventListener('click', done);
  return h('div', { class: 'ca-created' },
    h('div', { class: 'ca-token-head' },
      h('span', { class: 'flabel' }, 'API token'),
      h('span', { class: 'ca-once' }, lucide('circle-alert'), 'Shown once. Store it like a password.'),
      h('span', { class: 'spacer', style: 'flex:1' }),
      h('span', { class: 'small muted' }, scopeLabel(out), ` · expires ${fmtTime(out.expires_at)}`)),
    kit.commandBox({ text: out.token, label: 'Copy the token', id: 'ca-token' }),
    h('h3', { class: 'ca-setup-title' }, 'Connect your agent'),
    connectSetup(url),
    h('div', { class: 'dlg-actions' }, doneBtn));
}
