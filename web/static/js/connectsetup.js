// Connect your agent (SPEC §5.5): the one setup block that both the Create
// token "Created" view and the Settings "Connect an agent" card show, so the
// two can't drift.
//
//   connectSetup(url, { primary, insecure }) → <div class="cs">
//     card      the Settings card: no token yet, so step 1 says to create one
//     insecure  warn about plain http above the steps (default: plainHTTP())
//     primary  style the Copy prompt button as the view's primary action
//              (the Created view); Settings keeps one primary per page.
//
// The lead option is a setup prompt the user pastes into their agent. The
// token is never in it, and never reaches this module at all: the user saves
// it in a terminal on the agent's machine with `agentsmith mcp login` (a hidden prompt), and
// the bridge reads the saved file itself, so the token never lands in the
// agent's transcript or history. Agent shells have no terminal the user can
// type into, so the agent can't run that login for them.
//
// "Set up by hand" keeps the per-client commands behind a picker (Claude
// Code, Codex, AgentGrid, HTTP): two numbered steps each, one copy box per
// step. The last choice is remembered in localStorage (just the client name).
import { h } from './dom.js';
import * as kit from './kit/index.js';
import { copyText } from './copy.js';
import { lucide } from './icons/lucide.js';

export const CLIENT_KEY = 'agentsmith.connect.client';
const COPIED_MS = 2000;

// The URL as one single-quoted shell argument, always: zsh treats an
// unquoted bracketed IPv6 host (http://[fd00::1]:7878) as a glob and fails
// with "no matches found", and ?, # and & are special too.
export function q(s) {
  return `'${String(s).replace(/'/g, `'\\''`)}'`;
}

export const EVENT_CLIENT = 'as:connect-client';
let seq = 0;

// True when `agentsmith mcp` and `mcp login` need --allow-http for url:
// plain http to anything but loopback. Mirrors loopback() in
// internal/mcpbridge (localhost, or a loopback IP, IPv4-mapped included).
export function needsAllowHTTP(url) {
  let u;
  try { u = new URL(url); } catch { return false; }
  if (u.protocol !== 'http:') return false;
  const host = u.hostname.replace(/^\[|\]$/g, '').toLowerCase();
  if (host === 'localhost') return false;
  if (/^127\.\d+\.\d+\.\d+$/.test(host)) return false;
  if (host === '::1' || /^(0:){7}1$/.test(host)) return false;
  // IPv4-mapped loopback; URL normalises ::ffff:127.0.0.1 to ::ffff:7f00:1.
  if (/^::ffff:7f[0-9a-f]{2}:[0-9a-f]{1,4}$/.test(host) || /^::ffff:127\./.test(host)) return false;
  return true;
}

// The commands per client. The bridge (`agentsmith mcp <url>`) reads the
// saved token; the HTTP form reads AGENTSMITH_MCP_TOKEN. None holds a token.
// A plain-http, non-loopback url (a dashboard on a tailnet) gets
// --allow-http on every agentsmith command, which refuses it otherwise.
export function snippets(url) {
  const u = q(url);
  const allow = needsAllowHTTP(url);
  const flag = allow ? ' --allow-http' : '';
  return {
    allowHTTP: allow,
    login: `agentsmith mcp login ${u}${flag}`,
    clients: [
      { name: 'Claude Code', bridge: `claude mcp add --scope user agentsmith -- agentsmith mcp ${u}${flag}` },
      { name: 'Codex', bridge: `codex mcp add agentsmith -- agentsmith mcp ${u}${flag}` },
      {
        name: 'AgentGrid',
        // A Claude worker loads mcpServers only with the SDK backend: an
        // Interactive CLI worker discards the field (docs/connect-an-agent.md).
        note: 'Leads and Codex workers use the Claude Code or Codex command. A Claude worker: add this role to .agent-grid/roles.json ("backend": "sdk" is required; Interactive CLI workers ignore mcpServers), then start a worker with that role.',
        bridge: JSON.stringify({ fleet_watcher: { backend: 'sdk', mcpServers: { agentsmith: { command: 'agentsmith', args: allow ? ['mcp', url, '--allow-http'] : ['mcp', url] } } } }),
      },
    ],
    // Read the token into the shell without echo; it never goes in a file
    // the agent's config holds.
    httpEnv: 'read -rs AGENTSMITH_MCP_TOKEN && export AGENTSMITH_MCP_TOKEN',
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

// The prompt an agent follows to connect itself. It never holds the token.
export function setupPrompt(url) {
  const sn = snippets(url);
  const [claude, codex, grid] = sn.clients;
  return [
    `Connect yourself to the Agent Smith dashboard at ${url} over MCP. Use only read tools for setup.`,
    '',
    'Rules: never ask me for the API token in chat; never print, log or echo it; never pass it as a command argument; never read the token file\'s contents.',
    sn.allowHTTP ? 'This dashboard is plain HTTP on a network I trust to encrypt it (such as a tailnet): keep `--allow-http` on every `agentsmith mcp` command below, exactly as written.' : null,
    '',
    '1. Find `agentsmith` with `command -v agentsmith`. If it is missing, download ' +
      `${url}/dl/agentsmith-<os>-<arch>` + ' (os: darwin or linux; arch: amd64 or arm64) and ' +
      `${url}/dl/checksums.txt` + ', check the SHA-256 against checksums.txt, and install it as ~/.local/bin/agentsmith (mode 755).',
    '2. Check whether a token is saved: `test -f ~/.config/agentsmith/mcp-token` (existence only; do not open it). ' +
      `If it is missing, stop and ask me to run \`${sn.login}\` in a terminal on this machine (the one you run on), paste the token at its hidden prompt, and reply "done".`,
    '3. Work out which client you are and add the server with its command. The bridge reads the saved token itself.',
    `   - Claude Code: \`${claude.bridge}\``,
    `   - Codex: \`${codex.bridge}\``,
    `   - AgentGrid: leads and Codex workers use the command above for their client. For a Claude worker, add the role ${grid.bridge} to .agent-grid/roles.json ("backend": "sdk" is required: Interactive CLI workers ignore mcpServers), then ask me to start a worker with that role and run step 4 from that worker.`,
    '4. Load the new server (restart or reload MCP servers if your client needs it), call the agentsmith `fleet_summary` tool once, and tell me the result in one line. ' +
      `If it says the token is missing, refused or saved for another dashboard, ask me to run \`${sn.login}\` again.`,
  ].filter(x => x !== null).join('\n');
}

const CLIENTS = [
  { key: 'claude', label: 'Claude Code' },
  { key: 'codex', label: 'Codex' },
  { key: 'agentgrid', label: 'AgentGrid' },
  { key: 'http', label: 'HTTP' },
];

function remembered() {
  try {
    const v = localStorage.getItem(CLIENT_KEY);
    return CLIENTS.some(c => c.key === v) ? v : 'claude';
  } catch { return 'claude'; }
}
function remember(key) {
  try { localStorage.setItem(CLIENT_KEY, key); } catch { /* not kept */ }
}

function step(n, label, ...body) {
  return h('li', { class: 'cs-step' },
    h('span', { class: 'cs-num', 'aria-hidden': 'true' }, String(n)),
    h('div', { class: 'cs-step-body' }, h('div', { class: 'cs-label' }, label), body));
}

// True when this page came over plain http from anywhere but this machine.
// The dashboard then warns once, above every choice: the bridge and the HTTP
// form alike send the token to this address, so it is unencrypted unless the
// network is (a tailnet). Plain http is allowed only when the operator
// approved it at server start, so nothing is hidden.
export function plainHTTP(loc = globalThis.location) {
  if (!loc || loc.protocol !== 'http:') return false;
  const host = String(loc.hostname || '').replace(/^\[|\]$/g, '');
  return !(host === 'localhost' || host === '::1' || /^127\./.test(host));
}

// One client by hand. Step 1 above (mcp login) is shown once: the bridge
// clients replace only step 2. HTTP needs no login, so it has its own two
// steps.
export function manualSteps(url, key) {
  const sn = snippets(url);
  const [claude, codex, grid] = sn.clients;
  switch (key) {
    case 'codex':
      return [step(2, 'Instead of the prompt, add the server to Codex', kit.commandBox({ text: codex.bridge, label: 'Copy the Codex command' }))];
    case 'agentgrid':
      return [step(2, 'Instead of the prompt, add an SDK role for a Claude worker, then start a worker with it',
        h('div', { class: 'small muted cs-note' }, grid.note),
        kit.commandBox({ text: grid.bridge, label: 'Copy the AgentGrid role' }))];
    case 'http':
      return [
        step(1, 'Instead of step 1 above: in the shell that starts the client, set AGENTSMITH_MCP_TOKEN (asked hidden)', kit.commandBox({ text: sn.httpEnv, label: 'Copy the command' }),
          h('div', { class: 'small muted cs-note' }, 'Every process from that shell can read it, the agent\'s tool shells too; when you are done, ',
            h('code', null, 'unset AGENTSMITH_MCP_TOKEN'), '.')),
        step(2, 'Add the server to the client', sn.http.map(x => kit.commandBox({ text: x.text, label: `Copy the ${x.name} setup`, title: x.name }))),
      ];
    default:
      return [step(2, 'Instead of the prompt, add the server to Claude Code', kit.commandBox({ text: claude.bridge, label: 'Copy the Claude Code command' }))];
  }
}

export function connectSetup(url, { primary = true, card = false, insecure = plainHTTP() } = {}) {
  const sn = snippets(url);
  const prompt = setupPrompt(url);
  // The card and the Created dialog can both be mounted: unique ids.
  const n = ++seq;

  // Lead: step 1 on the agent's machine, step 2 the prompt. On the card no
  // token exists yet, so step 1 starts with creating one.
  const live = h('span', { class: 'cs-live small muted', 'aria-live': 'polite' });
  const copyPrompt = h('button', { class: [primary ? 'btn primary' : 'btn', 'cs-copy-prompt'], type: 'button', id: `cs-copy-prompt-${n}` }, 'Copy setup prompt for your agent');
  const pre = h('pre', { class: 'cs-prompt-text' }, prompt);
  const show = h('details', { class: 'cs-prompt' }, h('summary', null, 'Show the prompt'), pre);
  let t = null;
  copyPrompt.addEventListener('click', async () => {
    const how = await copyText(prompt, { container: copyPrompt.closest('dialog') || undefined });
    clearTimeout(t);
    if (how) {
      live.textContent = 'Copied. Paste it into your agent.';
      t = setTimeout(() => { live.textContent = ''; }, COPIED_MS * 2);
      return;
    }
    // No clipboard: open the prompt and select it.
    show.open = true;
    const r = document.createRange();
    r.selectNodeContents(pre);
    const s = getSelection();
    s.removeAllRanges();
    s.addRange(r);
    live.textContent = 'Selected: press ⌘C or Ctrl+C.';
  });
  const quick = h('ol', { class: 'cs-steps' },
    step(1, card
      ? 'Create a token above, then save it in a terminal on the machine where your agent runs (it asks for it, hidden)'
      : 'In a terminal on the machine where your agent runs, save the token (it asks for it, hidden)',
    kit.commandBox({ text: sn.login, label: 'Copy the login command' })),
    step(2, 'Paste this prompt into Claude Code, Codex or an AgentGrid agent: it connects itself',
      h('div', { class: 'row cs-prompt-row' }, copyPrompt, live), show));

  // By hand: one client at a time.
  let cur = remembered();
  const panelId = `cs-panel-${n}`;
  const panel = h('ol', { class: 'cs-steps cs-panel', role: 'tabpanel', id: panelId });
  const tabs = CLIENTS.map(c => {
    const b = h('button', { type: 'button', role: 'tab', id: `cs-tab-${n}-${c.key}`, 'aria-controls': panelId, 'data-client': c.key }, c.label);
    b.addEventListener('click', () => pick(c.key, true));
    b.addEventListener('keydown', e => {
      const i = CLIENTS.findIndex(x => x.key === c.key);
      const j = e.key === 'ArrowRight' ? i + 1 : e.key === 'ArrowLeft' ? i - 1 : null;
      if (j === null) return;
      e.preventDefault();
      const next = CLIENTS[(j + CLIENTS.length) % CLIENTS.length].key;
      pick(next, true);
      tabs.find(x => x.getAttribute('data-client') === next).focus();
    });
    return b;
  });
  function pick(key, save) {
    cur = key;
    if (save) {
      remember(key);
      // Other mounted blocks (the card under the dialog) follow the choice.
      try { window.dispatchEvent(new CustomEvent(EVENT_CLIENT, { detail: { key, from: n } })); } catch { /* none */ }
    }
    for (const b of tabs) {
      const on = b.getAttribute('data-client') === key;
      b.classList.toggle('on', on);
      b.setAttribute('aria-selected', on ? 'true' : 'false');
      b.setAttribute('tabindex', on ? '0' : '-1');
    }
    panel.setAttribute('aria-labelledby', `cs-tab-${n}-${key}`);
    panel.replaceChildren(...manualSteps(url, key));
  }
  pick(cur, false);
  const manual = h('details', { class: 'cs-manual' },
    h('summary', null, 'Set up by hand'),
    h('div', { class: 'seg cs-seg', role: 'tablist', 'aria-label': 'Client' }, tabs),
    panel);
  // The prompt and "Set up by hand" are alternatives: one open at a time,
  // which also keeps the tallest view inside 1280x800.
  show.addEventListener('toggle', () => { if (show.open) manual.open = false; });
  manual.addEventListener('toggle', () => { if (manual.open) show.open = false; });

  const warn = insecure
    ? h('p', { class: 'cs-warn', role: 'note' }, lucide('circle-alert'),
      'This dashboard uses plain HTTP: the token is sent unencrypted unless the network itself is encrypted (for example a tailnet).')
    : null;
  const el = h('div', { class: ['cs', card ? 'cs-card' : null] }, warn, quick, manual);
  const onClient = e => {
    if (!el.isConnected && seen) { window.removeEventListener(EVENT_CLIENT, onClient); return; }
    const d = e && e.detail;
    if (d && d.from !== n && d.key !== cur && CLIENTS.some(c => c.key === d.key)) pick(d.key, false);
  };
  let seen = false;
  requestAnimationFrame(() => { seen = el.isConnected; });
  try { window.addEventListener(EVENT_CLIENT, onClient); } catch { /* none */ }
  el.pick = key => pick(key, true);
  el.prompt = prompt;
  return el;
}
