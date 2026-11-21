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
  if (!(rel.targets || []).includes(target(m))) return { text: [`No ${target(m)} build in `, h('code', null, '<data-dir>/dist')] };
  if (!rel.upgrade_command) return { text: distText(rel) };
  return { command: rel.upgrade_command };
}

function downgradeText() {
  return ['Upgrade this server, or run ', h('code', null, 'agentsmith upgrade --allow-downgrade'), ' on the machine'];
}

// dist not current or installer not ok: what to copy where, in one line.
export function distText(rel) {
  if (rel && rel.dist === 'current' && rel.installer !== 'ok') {
    return ['Copy the release ', h('code', null, 'install.sh'), ' into ', h('code', null, '<data-dir>/dist')];
  }
  return ['Copy the release into ', h('code', null, '<data-dir>/dist')];
}

// Whether the fleet-wide command applies to any of these machines.
export function fleetRemedy(items, rel) {
  const needs = items.filter(m => isBehind(m) || (isRefused(m) && rejectionOf(m).reason !== 'agent_too_new'));
  if (!needs.length || !rel) return null;
  if (!distReady(rel) || !rel.upgrade_command) return { text: distText(rel) };
  if (!needs.some(m => (rel.targets || []).includes(target(m)))) return { text: ['No matching build in ', h('code', null, '<data-dir>/dist')] };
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
