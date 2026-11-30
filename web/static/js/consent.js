// Runner-order consent, made visible (#192, SPEC.md §3.5, §7). The consent
// is an on-machine root command; these only say where it stands and show
// the exact command (repo form, never the owner form) and how to undo it.
import { h } from './dom.js';
import * as kit from './kit/index.js';
import { INVALID_ENTRY, safeProvisionCommand } from './labels.js';

const PLACEHOLDER_ALLOW = 'sudo agentsmith agent provision allow OWNER/REPO --labels ci';
// checked: a server-sent provision command, re-checked (the placeholder is
// a constant), else ''.
const checked = cmd => (cmd === PLACEHOLDER_ALLOW ? cmd : safeProvisionCommand(cmd));
const box = (cmd, opts) => (checked(cmd) ? kit.commandBox({ ...opts, text: cmd }) : h('p', { class: 'small msg warn' }, INVALID_ENTRY));

// ordersWords is the short state: "Runner orders: off", "Runner orders: on
// for acme/web: roles ci, overflow-ci".
export function ordersWords(o) {
  if (!o) return '';
  switch (o.state) {
    case 'on':
      return `Runner orders: on for ${(o.allow || []).map(e => `${e.entry}: roles ${(e.roles || []).join(', ')}`).join('; ')}`;
    case 'root':
      return 'Runner orders: no (the agent runs as root, so it only watches runners)';
    case 'too_old':
      return 'Runner orders: upgrade the agent first';
    default:
      return 'Runner orders: off';
  }
}

// ordersHelp is the detail: what the command allows, the command with
// Copy, and the ones that undo it. Nothing for a root or too-old agent.
export function ordersHelp(o, { id } = {}) {
  if (!o || o.state === 'root' || o.state === 'too_old') return [];
  if (o.invalid) return [h('p', { class: 'small msg warn' }, `This ${INVALID_ENTRY}, so no command is shown. Check the allowlist on the machine: agentsmith agent provision list.`)];
  const out = [
    h('p', { class: 'small' }, o.state === 'on'
      ? 'To allow another repo or role, run this on the machine as root. --labels lists every role the repo accepts:'
      : 'The dashboard can add runners to this machine only after a person at the machine allows it. On the machine, as root:'),
    box(o.allow_command, { label: 'Copy the allow command', id: id ? `${id}-allow` : undefined }),
  ];
  if (!o.repo) out.push(h('p', { class: 'small muted' }, 'Replace OWNER/REPO with the repo, never just the owner: an owner trusts every repo admin in it.'));
  if ((o.deny_commands || []).length) {
    out.push(h('p', { class: 'small' }, 'To undo it:'));
    o.deny_commands.forEach((c, i) => out.push(box(c, { label: 'Copy the deny command', id: id ? `${id}-deny-${i}` : undefined })));
  } else {
    out.push(h('p', { class: 'small muted' }, `To undo it later: sudo agentsmith agent provision deny ${o.repo || 'OWNER/REPO'}.`));
  }
  return out;
}

const CONSENT_REASON = {
  provision_off: 'takes no runner orders yet',
  repo_not_allowed: "doesn't take runner orders for this repo yet",
};

// consentWords: one machine that could host a waiting group's runners.
export function consentWords(c, repo) {
  const why = CONSENT_REASON[c.reason] || `doesn't take the role ${c.role} for this repo yet`;
  return `${c.machine} is idle and could host ${c.role} runners for ${repo}, but it ${why}. On ${c.machine}, as root:`;
}

// consentLines: at most max machines, each its words and the command.
export function consentLines(g, max = 2) {
  return (g.consent || []).slice(0, max).map((c, i) =>
    h('div', { class: 'consent-line' }, h('span', { class: 'small' }, consentWords(c, g.repo)),
      box(c.command, { label: `Copy the allow command for ${c.machine}`, id: `consent-${c.machine_id}-${i}` })));
}
