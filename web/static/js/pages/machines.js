// Machines: one row per enrolled machine.
import { h, fmtPct, fmtBytes, fmtNum, isNum, na, ago, pbar, osLabel } from '../dom.js';
import { api } from '../api.js';
import { sparkline } from '../charts.js';
import { machinePill } from '../status.js';
import * as ui from '../ui.js';
import { withIcon } from '../icons/lucide.js';
import { osIcon } from '../icons/platform.js';

export const refreshMs = 30000;
export const title = () => 'Machines';

export async function load() {
  return api.machines();
}

function pctOf(used, total) {
  return isNum(used) && isNum(total) && total > 0 ? (used / total) * 100 : null;
}

// Percent with a thin bar. Above 75% warns, above 90% is bad; both get the
// shape next to the value. Offline rows show the last check-in, unjudged.
function usage(pct, text, offline) {
  if (!isNum(pct)) return na();
  const level = offline ? null : ui.levelOf(pct, 75, 90);
  return h('span', { class: 'cellbar', title: text || null },
    h('span', null, fmtPct(pct, 0), level ? ui.flag(level, level === 'fail' ? 'above 90%' : 'above 75%') : null),
    pbar(pct, level));
}

export function view(ctx, data) {
  const main = ctx.main;
  const items = data.items || [];
  main.appendChild(ui.pageHead(ctx, 'Machines', h('a', { href: '#/settings?add=1', class: 'btn' }, withIcon('plus', 'Add machine'))));
  if (!items.length) {
    main.appendChild(ui.panel('No machines yet', ui.stateBox({
      title: 'No machines have enrolled',
      body: ['Go to Settings → Add machine to create a one-line join command, then paste it on the CI machine. It appears here within 15 s.', 'No agents in the field yet.'],
      actions: [h('a', { href: '#/settings?add=1', class: 'btn primary' }, withIcon('plus', 'Add machine'))],
    })));
    return;
  }
  const online = items.filter(m => m.status !== 'offline').length;
  const cols = [
    { label: 'Machine', cls: 'nowrap', cell: m => h('span', null,
      h('a', { href: `#/machines/${encodeURIComponent(m.id)}` }, m.display_name || m.host.hostname || m.id),
      h('div', { class: 'small faint mono machine-os' }, osIcon(m.host.os, { labelled: false }), `${osLabel(m.host.os)} ${m.host.arch || ''}`),
      m.status === 'offline' ? h('div', { class: 'small faint' }, 'CPU, RAM, disk, load: last check-in') : null) },
    { label: 'Status', cell: m => machinePill(m.status) },
    { label: ['Runners', h('div', { class: 'faint' }, 'busy / online / total')], num: true, title: 'online includes busy', cell: m => h('span', { class: 'nowrap' }, `${m.runners.busy} / ${m.runners.online} / ${m.runners.total}`) },
    { label: 'CPU', num: true, cell: m => (m.latest ? usage(m.latest.cpu_pct, null, m.status === 'offline') : na()) },
    { label: 'RAM', num: true, cell: m => (m.latest ? usage(pctOf(m.latest.mem_used, m.host.mem_total), `${fmtBytes(m.latest.mem_used)} of ${fmtBytes(m.host.mem_total)}`, m.status === 'offline') : na()) },
    { label: 'Disk', num: true, cell: m => (m.latest ? usage(pctOf(m.latest.disk_used, m.latest.disk_total), `${fmtBytes(m.latest.disk_used)} of ${fmtBytes(m.latest.disk_total)}`, m.status === 'offline') : na()) },
    { label: 'Load 1/5/15', num: true, opt: true, cell: m => (m.latest ? h('span', { class: 'nowrap', title: `${m.host.cores} cores` }, `${fmtNum(m.latest.load1, 1)} ${fmtNum(m.latest.load5, 1)} ${fmtNum(m.latest.load15, 1)}`) : na()) },
    { label: 'Util 24h', num: true, title: 'busy runner-seconds ÷ online runner-seconds, last 24 h', cell: m => (isNum(m.utilization_pct) ? usage(m.utilization_pct, null, m.status === 'offline') : na()) },
    { label: 'Last seen', num: true, cell: m => ago(m.last_seen_at) },
    { label: 'CPU 24h', title: 'hourly averages, oldest first', cell: m => (m.cpu_spark && m.cpu_spark.length > 1 ? sparkline(m.cpu_spark, { width: 72 }) : na()) },
  ];
  main.appendChild(ui.panel(`${items.length} machines · ${online} online`,
    ui.table(cols, items, { rowHref: m => `#/machines/${encodeURIComponent(m.id)}`, rowClass: m => (m.status === 'offline' ? 'offline-row' : null) }), { flush: true }));
}
