// Machines: one row per enrolled machine.
import { h, fmtPct, fmtBytes, fmtNum, isNum, na, ago, pbar, osLabel } from '../dom.js';
import { api } from '../api.js';
import { sparkline } from '../charts.js';
import { machinePill } from '../status.js';
import * as ui from '../ui.js';

export const refreshMs = 30000;
export const title = () => 'Machines';

export async function load() {
  return api.machines();
}

function pctOf(used, total) {
  return isNum(used) && isNum(total) && total > 0 ? (used / total) * 100 : null;
}

function usage(pct, text) {
  if (!isNum(pct)) return na();
  return h('span', { class: 'cellbar', title: text || null },
    h('span', null, fmtPct(pct, 0)),
    pbar(pct, pct > 90 ? 'fail' : pct > 75 ? 'warn' : null));
}

export function view(ctx, data) {
  const main = ctx.main;
  const items = data.items || [];
  main.appendChild(ui.pageHead(ctx, 'Machines', h('a', { href: '#/settings?add=1', class: 'btn' }, 'Add machine')));
  if (!items.length) {
    main.appendChild(ui.panel('No machines yet', ui.stateBox({
      title: 'No machines have enrolled',
      body: ['Go to Settings → Add machine to create a one-line join command, then paste it on the CI machine. It appears here within 15 s.', 'No agents in the field yet. Run agentsmith join on a machine you own.'],
      actions: [h('a', { href: '#/settings?add=1', class: 'btn primary' }, 'Add machine')],
    })));
    return;
  }
  const online = items.filter(m => m.status !== 'offline').length;
  const cols = [
    { label: 'Name', cls: 'nowrap', cell: m => h('a', { href: `#/machines/${encodeURIComponent(m.id)}` }, m.display_name || m.host.hostname || m.id) },
    { label: 'OS / arch', cell: m => h('span', { class: 'mono nowrap' }, `${osLabel(m.host.os)} ${m.host.arch || ''}`) },
    { label: 'Status', cell: m => machinePill(m.status) },
    { label: 'Runners', num: true, title: 'busy / online / total', cell: m => h('span', { class: 'nowrap' }, `${m.runners.busy} / ${m.runners.online} / ${m.runners.total}`) },
    { label: 'CPU', num: true, cell: m => (m.latest ? usage(m.latest.cpu_pct, m.status === 'offline' ? 'last sample before going offline' : null) : na()) },
    { label: 'RAM', num: true, cell: m => (m.latest ? usage(pctOf(m.latest.mem_used, m.host.mem_total), `${fmtBytes(m.latest.mem_used)} of ${fmtBytes(m.host.mem_total)}`) : na()) },
    { label: 'Disk', num: true, cell: m => (m.latest ? usage(pctOf(m.latest.disk_used, m.latest.disk_total), `${fmtBytes(m.latest.disk_used)} of ${fmtBytes(m.latest.disk_total)}`) : na()) },
    { label: 'Load 1/5/15', num: true, cell: m => (m.latest ? h('span', { class: 'nowrap', title: `${m.host.cores} cores` }, `${fmtNum(m.latest.load1, 1)} ${fmtNum(m.latest.load5, 1)} ${fmtNum(m.latest.load15, 1)}`) : na()) },
    { label: 'Util 24h', num: true, title: 'busy runner-seconds ÷ online runner-seconds, last 24 h', cell: m => (isNum(m.utilization_pct) ? usage(m.utilization_pct) : na()) },
    { label: 'Last seen', num: true, cell: m => ago(m.last_seen_at) },
    { label: 'CPU 24h', title: 'hourly averages, oldest first', cell: m => (m.cpu_spark && m.cpu_spark.length > 1 ? sparkline(m.cpu_spark, { width: 72 }) : na()) },
  ];
  main.appendChild(ui.panel(`${items.length} machines · ${online} online`,
    ui.table(cols, items, { rowHref: m => `#/machines/${encodeURIComponent(m.id)}` }), { flush: true }));
}
