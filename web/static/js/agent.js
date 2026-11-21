// Agent version drift and refusals (SPEC.md §9.1): the marker words, the
// "Upgrade required" status, and the upgrade command or the one line that
// says why no command applies. Shared by Machines, machine detail and
// Overview. Every string here is written with textContent.
import { h, fmtAgo, fmtISO } from './dom.js';
import { pill } from './status.js';
import { withIcon, setLabel } from './icons/lucide.js';

// Marker words, never colour alone. No marker when current.
const DRIFT = {
  behind: ['warn', 'behind server'],
  ahead: ['neutral', 'ahead of server'],
  different: ['neutral', 'different build'],
  unknown: ['neutral', 'unknown build'],
};

const REASON = {
  agent_too_old: 'agent too old',
  agent_too_new: 'agent too new',
};

export const agentOf = m => m.agent || {};
export const rejectionOf = m => agentOf(m).rejected || null;
export const isRefused = m => !!rejectionOf(m);
export const isBehind = m => agentOf(m).drift === 'behind';

export function driftMarker(m) {
  const d = DRIFT[agentOf(m).drift];
  return d ? pill(d[0], d[1]) : null;
}

export function reasonWord(reason) {
  return REASON[reason] || 'outside the protocol window';
}

// The machine's status pill: "Upgrade required" replaces "offline" for a
// refused machine (its status is offline by the one "current" rule).
export function refusedPill(m) {
  const r = rejectionOf(m);
  return pill('fail', 'Upgrade required', r ? reasonWord(r.reason) : null);
}

// Two separate times: the last accepted heartbeat and the last refused
// contact.
export function refusedTimes(m) {
  const r = rejectionOf(m);
  return [
    h('span', { class: 'seen-badge', title: m.last_seen_at ? fmtISO(m.last_seen_at) : null },
      m.last_seen_at ? `last accepted ${fmtAgo(m.last_seen_at)}` : 'never accepted'),
    r ? h('span', { class: 'seen-badge', title: fmtISO(r.last_at) }, `refused ${fmtAgo(r.last_at)}`) : null,
  ];
}

const target = m => `${(m.host && m.host.os) || '?'}/${(m.host && m.host.arch) || '?'}`;
const distReady = rel => rel && rel.dist === 'current' && rel.installer === 'ok';

// What fixes this machine: { command } when the installer line works for it,
// { text } when it cannot, null when nothing is needed or the release is
// unknown. agent_too_new: the installer would refuse the downgrade.
export function remedyFor(m, rel) {
  const r = rejectionOf(m);
  if (r && r.reason === 'agent_too_new') return { text: downgradeText() };
  if (!r && !isBehind(m)) return null;
  if (!rel) return null;
  if (!distReady(rel)) return { text: distText(rel) };
  if (!hasTarget(m, rel)) return { text: [`No ${target(m)} build in `, code('<data-dir>/dist')] };
  if (!rel.upgrade_command) return { text: noCommandText() };
  return { command: rel.upgrade_command };
}

const hasTarget = (m, rel) => (rel.targets || []).includes(target(m));

// A code phrase never breaks inside a token (not at "--" either); the line
// wraps only between its words.
const code = text => h('code', null, text.split(' ').map((w, i) => [i ? ' ' : null, h('span', { class: 'nobr' }, w)]));

function downgradeText() {
  return ['Upgrade this server, or run ', code('agentsmith upgrade --allow-downgrade'), ' on the machine'];
}

// dist current and installer ok, but the server built no command: its
// public_url cannot be used in a shell command.
function noCommandText() {
  return ['No upgrade command: ', code('public_url'), ' can’t be used in a shell command'];
}

// dist not current or installer not ok: what to copy where, in one line.
export function distText(rel) {
  if (rel && rel.dist === 'current' && rel.installer !== 'ok') {
    return ['Copy the release ', code('install.sh'), ' into ', code('<data-dir>/dist')];
  }
  return ['Copy the release into ', code('<data-dir>/dist')];
}

// The banner's remedy. The installer line is offered only when at least one
// machine can use it: behind or refused as too old, with its target in the
// release. Machines that are only too new get the downgrade line instead.
export function fleetRemedy(items, rel) {
  const fixable = items.filter(m => isBehind(m) || (isRefused(m) && rejectionOf(m).reason === 'agent_too_old'));
  if (!fixable.length) {
    return items.some(m => isRefused(m) && rejectionOf(m).reason === 'agent_too_new') ? { text: downgradeText() } : null;
  }
  if (!rel) return null;
  if (!distReady(rel)) return { text: distText(rel) };
  if (!fixable.some(m => hasTarget(m, rel))) return { text: ['No matching build in ', code('<data-dir>/dist')] };
  if (!rel.upgrade_command) return { text: noCommandText() };
  return { command: rel.upgrade_command };
}

// The command with a copy button (same pattern as the join command).
export function commandBox(command, id) {
  const pre = h('pre', { class: 'mono', id }, command);
  const copy = h('button', { class: 'btn', type: 'button', 'aria-describedby': id }, withIcon('copy', 'Copy command'));
  copy.addEventListener('click', async () => {
    try {
      await navigator.clipboard.writeText(command);
      setLabel(copy, 'Copied');
    } catch {
      const r = document.createRange();
      r.selectNodeContents(pre);
      const sel = window.getSelection();
      sel.removeAllRanges(); sel.addRange(r);
      setLabel(copy, 'Selected: press Ctrl+C or ⌘C');
    }
    setTimeout(() => { setLabel(copy, 'Copy command'); }, 2500);
  });
  return h('div', { class: 'cmd' }, pre, copy);
}

export function remedyNode(rem, id) {
  if (!rem) return null;
  if (rem.command) return commandBox(rem.command, id);
  return h('div', { class: 'remedy-line small' }, rem.text);
}
