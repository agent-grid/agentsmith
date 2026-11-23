// Settings → Connect an agent (SPEC §5.5): the MCP URL and read-only API
// tokens. Create confirms the admin password in its own dialog
// (confirmpw.js); the token is shown once,
// with the setup for Claude Code, Codex and AgentGrid. The snippets never
// hold the token: the stdio bridge keeps it in a 0600 file, and the direct
// HTTP form reads it from an environment variable.
import { h, ago, fmtISO, fmtTime } from '../dom.js';
import { api } from '../api.js';
import { pill } from '../status.js';
import * as kit from '../kit/index.js';
import { lucide, withIcon, setLabel } from '../icons/lucide.js';
import { confirmPassword } from '../confirmpw.js';

export const EXPIRIES = [
  { days: 30, label: '30 days' },
  { days: 90, label: '90 days' },
  { days: 365, label: '1 year' },
];
const DEFAULT_DAYS = 90;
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

// One-line shell quoting for a URL in a snippet.
function q(s) {
  return /^[A-Za-z0-9._~:/?#\[\]@!$&()*+,;=%-]+$/.test(s) ? s : `'${s.replace(/'/g, `'\\''`)}'`;
}

// The setup per client. Bridge first; direct HTTP behind a disclosure.
export function snippets(url) {
  const u = q(url);
  return {
    login: `agentsmith mcp login ${u}`,
    clients: [
      { name: 'Claude Code', bridge: `claude mcp add --scope user agentsmith -- agentsmith mcp ${u}` },
      { name: 'Codex', bridge: `codex mcp add agentsmith -- agentsmith mcp ${u}` },
      {
        name: 'AgentGrid',
        note: 'Leads load the Claude Code or Codex server above. For a Claude worker, add it to the role\'s mcpServers in .agent-grid/roles.json:',
        bridge: JSON.stringify({ agentsmith: { command: 'agentsmith', args: ['mcp', url] } }),
      },
    ],
    http: [
      {
        name: 'Claude Code (.mcp.json)',
        text: JSON.stringify({ mcpServers: { agentsmith: { type: 'http', url: `${url}/mcp`, headers: { Authorization: 'Bearer ${AGENTSMITH_MCP_TOKEN}' } } } }),
      },
      {
        name: 'Codex (~/.codex/config.toml)',
        text: `[mcp_servers.agentsmith]\nurl = "${url}/mcp"\nbearer_token_env_var = "AGENTSMITH_MCP_TOKEN"`,
      },
    ],
  };
}

function setupBlock(url) {
  const sn = snippets(url);
  return h('div', { class: 'ca-setup' },
    h('h3', null, 'Connect a client'),
    h('p', { class: 'small muted' }, '1. Save the token on the agent\'s machine:'),
    kit.commandBox({ text: sn.login, label: 'Copy the login command' }),
    h('p', { class: 'small muted' }, '2. Add the server to the client:'),
    sn.clients.map(c => h('div', { class: 'ca-client' },
      h('div', { class: 'ca-client-name' }, c.name),
      c.note ? h('p', { class: 'small muted' }, c.note) : null,
      kit.commandBox({ text: c.bridge, label: `Copy the ${c.name} setup` }))),
    h('details', { class: 'facts ca-http' },
      h('summary', null, 'Connect over HTTP instead'),
      h('p', { class: 'small muted' }, 'For an https dashboard: put the token in AGENTSMITH_MCP_TOKEN (the bridge above keeps it out of the agent\'s reach).'),
      sn.http.map(x => h('div', { class: 'ca-client' },
        h('div', { class: 'ca-client-name' }, x.name),
        kit.commandBox({ text: x.text, label: `Copy the ${x.name} setup` })))));
}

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

function tokenTable(list, reload, msg) {
  const rows = list.map(t => h('tr', { 'data-scope': `token:${t.id}`, class: t.state !== 'active' ? 'ca-dim' : null },
    h('td', null, h('span', { class: 'row', style: 'gap:6px' }, h('span', { class: 'ca-name' }, t.name),
      t.new && t.state === 'active' ? h('span', { class: 'tag ca-new', title: 'Created in the last 24 hours' }, 'New') : null)),
    h('td', { class: 'small' }, 'Read only'),
    h('td', null, ago(t.created_at)),
    h('td', null, t.last_used_at ? ago(t.last_used_at) : h('span', { class: 'muted small' }, 'Never')),
    h('td', null, expiryCell(t)),
    h('td', { class: 'num' }, t.state === 'active' ? revokeButton(t, reload, msg) : null)));
  return h('div', { class: 'table-wrap' }, h('table', { class: 't ca-tokens' },
    h('thead', null, h('tr', null, ['Name', 'Access', 'Created', 'Last used', 'Expires', ''].map(c => h('th', null, c)))),
    h('tbody', null, rows)));
}

// connectCard is the Settings card. st is the settings object (public_url).
// create: a name to open the Create token form with at once (the
// ?mock=createtoken state).
export function connectCard(ctx, st, { demo = false, create = '' } = {}) {
  const body = h('div', { class: 'ca-panel' });
  const msg = msgEl();
  const url = dashboardURL(st);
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
  createBtn.addEventListener('click', () => openCreate(ctx, { url, demo, opener: createBtn, onCreated: reload }));
  if (create) requestAnimationFrame(() => openCreate(ctx, { url, demo, opener: createBtn, onCreated: reload, name: create }));

  // append() would turn a null child into the text "null": filter first.
  body.append(...[
    h('p', { class: 'panel-lead' }, 'Let an AI agent read the fleet over MCP with a read-only token.'),
    h('div', { class: 'field' },
      h('div', { class: 'flabel' }, 'MCP URL'),
      kit.commandBox({ text: `${url}/mcp`, label: 'Copy the MCP URL', id: 'ca-url' })),
    demo ? h('p', { class: 'small muted' }, 'Demo mode: at most 3 tokens, each expiring in a day. The agent sees the demo\'s fake fleet.') : null,
    h('div', { class: 'row ca-head' }, h('h3', null, 'API tokens'), h('span', { class: 'spacer', style: 'flex:1' }), createBtn),
    list, msg].filter(Boolean));
  const loaded = reload();
  const section = h('section', { class: 'panel', id: 'connect-agent', 'data-scope': 'panel:Connect an agent' },
    h('div', { class: 'panel-head' }, h('h2', null, 'Connect an agent'), h('span', { class: 'spacer' })),
    h('div', { class: 'panel-body' }, body));
  // Resolves once the first token list (or its error) has rendered; tests
  // await it instead of guessing a delay (#147).
  section.loaded = loaded;
  return section;
}

// The Create token dialog: name, expiry, access (read only). Create checks
// them, then "Confirm it's you" asks for the admin password and sends it with
// the create request. After that: the token once, then the client setup.
// name prefills the Name field (the ?mock=createtoken state).
export function openCreate(ctx, { url, demo, opener, onCreated, name: preset = '' }) {
  const name = h('input', { id: 'ca-name', type: 'text', maxlength: NAME_MAX, autocomplete: 'off', spellcheck: 'false', placeholder: 'e.g. claude-laptop', required: true, value: preset });
  // Demo tokens expire in a day whatever is asked: show that, fixed.
  const expiry = demo
    ? h('select', { id: 'ca-expiry', disabled: true }, h('option', { value: String(DEFAULT_DAYS) }, '1 day (demo)'))
    : h('select', { id: 'ca-expiry' }, EXPIRIES.map(e => h('option', { value: String(e.days), selected: e.days === DEFAULT_DAYS }, e.label)));
  const submit = h('button', { class: 'btn primary', type: 'submit' }, 'Create');
  const msg = msgEl();
  const access = h('fieldset', { class: 'ca-access' },
    h('legend', { class: 'flabel' }, 'Access'),
    h('label', { class: 'row' }, h('input', { type: 'radio', name: 'ca-scope', value: 'read', checked: true }), 'Read only'),
    h('label', { class: 'row muted' }, h('input', { type: 'radio', name: 'ca-scope', value: 'operate', disabled: true }), 'Operate: later'));
  const form = h('form', { class: 'ca-form', novalidate: true },
    h('div', { class: 'field' }, h('label', { for: 'ca-name', class: 'flabel' }, 'Name'), name),
    h('div', { class: 'field' }, h('label', { for: 'ca-expiry', class: 'flabel' }, 'Expires in'), expiry,
      demo ? h('div', { class: 'small muted' }, 'Demo mode: at most 3 tokens, each expiring in a day.') : null),
    access,
    h('div', { class: 'dlg-actions' }, msg, submit));

  const close = h('button', { class: 'btn icon dlg-x', type: 'button', 'aria-label': 'Close', title: 'Close' }, lucide('x'));
  const head = h('div', { class: 'row dlg-head' }, h('h2', null, 'Create token'), h('span', { class: 'spacer', style: 'flex:1' }), close);
  const body = h('div', { class: 'ca-body' }, form);
  const d = h('dialog', { class: 'dlg dlg-wide', id: 'ca-dialog', 'aria-label': 'Create token' }, head, body);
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
    say(msg, '', '');
    const out = await confirmPassword({
      ctx, opener: submit, confirmLabel: 'Create token',
      why: 'Asked again so a signed-in browser alone cannot create a token.',
      action: password => api.createAPIToken({ name: n, scope: 'read', expires_days: Number(expiry.value) || DEFAULT_DAYS, password }),
    });
    if (!out) return; // Cancel: the form keeps its values.
    created = true;
    body.replaceChildren(createdView(out.value, url || String(out.value.mcp_url || '').replace(/\/mcp$/, ''), () => d.close()));
    // The Create button is gone: focus the token's Copy.
    const first = body.querySelector('button');
    if (first) first.focus();
  });

  document.body.appendChild(d);
  ctx.paused = true;
  d.showModal();
  name.focus();
  return d;
}

function createdView(out, url, done) {
  const doneBtn = h('button', { class: 'btn', type: 'button' }, 'Done');
  doneBtn.addEventListener('click', done);
  return h('div', { class: 'ca-created' },
    h('div', { class: 'row', style: 'gap:8px' }, pill('pass', 'Created'), h('span', { class: 'small muted' },
      `Read only · expires ${fmtTime(out.expires_at)}`)),
    kit.commandBox({ text: out.token, label: 'Copy the token', id: 'ca-token', title: 'API token' }),
    h('p', { class: 'ca-once' }, h('strong', null, 'Shown once. Store it like a password.'), ' Paste it when ',
      h('code', null, 'agentsmith mcp login'), ' asks for it.'),
    setupBlock(url),
    h('div', { class: 'dlg-actions' }, doneBtn));
}
