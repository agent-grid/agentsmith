// Machine detail: charts, runners, recent jobs, rename, revoke.
import { h, fmtPct, fmtBytes, fmtNum, fmtDur, isNum, na, ago, osLabel, elapsed } from '../dom.js';
import { api } from '../api.js';
import { lineChart, chartSlot, dataToggle } from '../charts.js';
import { machinePill, runnerPill, pill } from '../status.js';
import * as ui from '../ui.js';
import { withIcon, setLabel } from '../icons/lucide.js';
import { osIcon } from '../icons/platform.js';

export const refreshMs = 30000;
export const title = ctx => (ctx.data ? ctx.data.display_name : 'Machine');

export async function load(ctx) {
  return api.machine(ctx.params.id, ui.windowOf(ctx, '24h', ui.SAMPLE_WINDOWS));
}

// One chart per series. Each gets its own accessible name (the panel label),
// an aria-live line for the keyboard cursor's value, and a View data table.
function chartPanel(main, label, points, opts) {
  const box = h('div');
  const tip = h('div', { class: 'chart-tip', 'aria-live': 'polite' }, ' ');
  const fmtT = t => new Date(t).toLocaleString('en-GB', { month: 'short', day: '2-digit', hour: '2-digit', minute: '2-digit', hour12: false });
  const data = points.length ? dataToggle(points, [
    { label: 'Time', cell: pt => fmtT(pt.t) },
    { label, num: true, cell: pt => (isNum(pt.v) ? opts.cell(pt.v) : na()) },
  ], { name: label, key: `machine-chart:${label}` }) : null;
  const p = ui.panel(label, data ? [box, tip, data.box] : [box, tip], { right: data ? data.button : null });
  main.appendChild(p);
  if (!points.length) {
    box.appendChild(ui.stateBox({ title: 'No samples in this window', body: 'The agent sends stats every 10 s while it is running.' }));
    return p;
  }
  chartSlot(box, b => b.appendChild(lineChart(b, points, {
    height: 130,
    ...opts,
    label,
    onHover: pt => { tip.textContent = `${fmtT(pt.t)}  ${opts.tip(pt)}`; },
  })));
  return p;
}

export function view(ctx, m) {
  const main = ctx.main;
  const win = m.window || ui.windowOf(ctx, '24h', ui.SAMPLE_WINDOWS);
  document.title = `${m.display_name} · Agent Smith`;
  const host = m.host || {};
  main.appendChild(ui.pageHead(ctx,
    h('div', { class: 'row' }, ui.crumbs([['Machines', '#/machines'], [m.display_name]]),
      host.os ? h('span', { class: 'small muted mono machine-os' }, osIcon(host.os, { labelled: false }), `${osLabel(host.os)} ${host.arch || ''}`) : null,
      machinePill(m.status)),
    ui.windowPicker(ctx, win, ui.SAMPLE_WINDOWS)));

  if (m.status === 'offline') {
    const gone = m.last_seen_at ? fmtDur(elapsed(m.last_seen_at)) : null;
    main.appendChild(h('div', { class: 'banner warn' }, pill('offline', 'offline'),
      h('span', null,
        gone ? [`${m.display_name} has been offline for ${gone} (last check-in `, ago(m.last_seen_at), '). '] : `${m.display_name} has never checked in. `,
        'Check power and network, then run ', h('code', null, 'agentsmith status'), ' on the machine.')));
  }

  // Facts + actions
  const latest = m.latest;
  const facts = [
    ['Hostname', host.hostname],
    ['OS / arch', h('span', { class: 'machine-os' }, osIcon(host.os, { labelled: false }), `${osLabel(host.os)} ${host.arch || ''}`)],
    ['CPU', host.cpu_model ? `${host.cpu_model} · ${host.cores} cores` : `${host.cores} cores`],
    ['Memory', fmtBytes(host.mem_total)],
    ['Kernel', host.kernel || null],
    ['Uptime', isNum(host.uptime_s) ? fmtDur(host.uptime_s) : null],
    ['Agent', host.agent_version],
    ['Enrolled', ago(m.created_at)],
    ['Last seen', ago(m.last_seen_at)],
    ['Disk', latest ? `${fmtBytes(latest.disk_used)} of ${fmtBytes(latest.disk_total)}` : null],
    [m.status === 'offline' ? 'Runners at last check-in' : 'Runners now', !latest
      ? h('span', { class: 'na' }, 'n/a (no sample yet)')
      : isNum(latest.runners_online) && isNum(latest.runners_busy)
        ? `${latest.runners_busy} busy of ${latest.runners_online} online`
        : h('span', { class: 'na' }, 'unknown: runner discovery failed at the last sample')],
    ['Utilization 24h', isNum(m.utilization_pct) ? fmtPct(m.utilization_pct, 1) : null],
  ];
  const dl = h('dl', { class: 'kv' }, facts.map(([k, v]) => [h('dt', null, k), h('dd', null, v === null || v === undefined || v === '' ? na() : v)]));
  const grid = h('div', { class: 'grid-2' });
  main.appendChild(grid);
  grid.appendChild(ui.panel('Host', dl));
  grid.appendChild(ui.panel('Manage', manageBox(ctx, m)));

  // Charts
  const series = m.series || [];
  const spanS = { '1h': 3600, '24h': 86400, '7d': 7 * 86400 }[win] || 86400;
  const to = Date.now(), from = to - spanS * 1000;
  const charts = h('div', { class: 'grid-even' });
  main.appendChild(charts);
  chartPanel(charts, 'CPU %', series.map(p => ({ t: p.t, v: p.cpu_pct, max: p.cpu_max_pct })), {
    from, to, max: 100, fmt: v => v.toFixed(0), cell: v => fmtPct(v, 0), tip: p => `cpu ${fmtPct(p.v, 0)}  max ${fmtPct(p.max, 0)}`,
  });
  chartPanel(charts, 'Memory %', series.map(p => ({ t: p.t, v: p.mem_pct })), {
    from, to, max: 100, fmt: v => v.toFixed(0), cell: v => fmtPct(v, 0), tip: p => `memory ${fmtPct(p.v, 0)}`,
  });
  chartPanel(charts, `Load (1 min) · ${host.cores || '?'} cores`, series.map(p => ({ t: p.t, v: p.load1 })), {
    from, to, fmt: v => v.toFixed(1), cell: v => fmtNum(v, 2), tip: p => `load ${fmtNum(p.v, 2)}`,
  });
  chartPanel(charts, 'Busy runners', series.map(p => ({ t: p.t, v: p.busy_runners })), {
    from, to, max: Math.max(1, m.runners.total), fmt: v => v.toFixed(v < 2 ? 1 : 0), cell: v => fmtNum(v, 2), tip: p => `busy ${fmtNum(p.v, 2)}`,
  });

  // Runners
  const runners = m.runner_list || [];
  const machineOnline = m.status !== 'offline';
  const rcols = [
    { label: 'Runner', cell: r => r.name ? h('span', { class: 'mono' }, r.name) : h('span', { class: 'muted', title: 'The agent could not read this runner\'s name. Map it with: agentsmith runner observe <root> --name NAME' }, 'unnamed runner') },
    { label: 'State', cell: r => runnerPill(r, machineOnline) },
    { label: 'Kind', cell: r => r.managed ? h('span', { title: 'created and kept alive by agentsmith' }, 'managed') : h('span', { class: 'muted', title: 'found on the machine; read-only' }, 'observed') },
    { label: 'Scope', cell: r => r.scope ? h('span', { class: 'mono' }, r.scope) : null, cls: 'trunc' },
    { label: 'Listener', title: machineOnline ? null : 'at the last heartbeat', cell: r => h('span', { class: machineOnline ? null : 'muted' }, r.listener ? 'yes' : 'no') },
    { label: 'Busy', title: machineOnline ? null : 'at the last heartbeat', cell: r => h('span', { class: machineOnline ? null : 'muted' }, r.busy ? 'yes' : 'no') },
    { label: 'Labels', cell: r => {
      const labels = (r.labels && r.labels.length ? r.labels : r.github_labels) || [];
      return labels.length ? h('span', null, labels.map(l => h('span', { class: 'tag' }, l))) : null;
    } },
    { label: 'GitHub', cell: r => r.github_status || null },
    { label: 'Version', cell: r => r.version ? h('span', { class: 'mono' }, r.version) : null },
    { label: 'Root', cell: r => h('span', { class: 'mono faint', title: 'first 12 hex of the SHA-256 of the runner directory; the path never leaves the machine' }, r.root_hash) },
  ];
  const unnamed = runners.filter(r => !r.name).length;
  main.appendChild(ui.panel(`Runners · ${runners.length}`,
    runners.length
      ? [ui.table(rcols, runners), unnamed ? h('p', { class: 'small muted', style: 'padding:8px 14px;margin:0' },
        `${unnamed} unnamed runner${unnamed > 1 ? 's' : ''}: the agent could not read the name. On the machine, run `,
        h('code', null, 'agentsmith runner observe <root> --name NAME'), ' to map it.') : null]
      : ui.stateBox({ title: 'No runners on this machine', body: ['Add a managed runner on the machine with agentsmith runner add --repo owner/repo, or create a join token with a runner spec in Settings.'] }),
    { flush: true }));

  // Recent jobs
  const jobs = m.recent_jobs || [];
  main.appendChild(ui.panel('Recent jobs',
    jobs.length ? ui.jobsTable(jobs) : ui.stateBox({ title: 'No jobs on this machine yet', body: 'Jobs show up here once a runner on this machine picks one up and the next GitHub poll attributes it.' }),
    { flush: true, right: h('a', { href: `#/jobs?machine=${encodeURIComponent(m.id)}`, class: 'small' }, 'All jobs on this machine') }));
}

function manageBox(ctx, m) {
  const msg = h('div', { class: 'msg', role: 'status' });
  const input = h('input', { type: 'text', value: m.display_name, maxlength: 64, 'aria-label': 'Display name', style: 'flex:1' });
  const save = h('button', { class: 'btn', type: 'submit' }, withIcon('pencil', 'Rename'));
  const form = h('form', { class: 'row', style: 'margin-bottom:6px' }, input, save);
  form.addEventListener('submit', async e => {
    e.preventDefault();
    const name = input.value.trim();
    if (!name) { msg.className = 'msg err'; msg.textContent = 'Enter a name.'; return; }
    save.disabled = true;
    try {
      // Apply the PATCH response in place: a refresh would be held back by
      // the focus guard while the cursor is still in this field.
      const saved = await api.renameMachine(m.id, name);
      const shown = (saved && saved.display_name) || name;
      m.display_name = shown;
      if (ctx.data) ctx.data.display_name = shown;
      const crumb = ctx.main.querySelector('[data-crumb-current]');
      if (crumb) crumb.textContent = shown;
      document.title = `${shown} · Agent Smith`;
      input.value = shown;
      msg.className = 'msg ok'; msg.textContent = 'Renamed.';
    } catch (err) {
      msg.className = 'msg err'; msg.textContent = err.message;
    } finally { save.disabled = false; }
  });
  input.addEventListener('focus', () => { ctx.paused = true; });
  input.addEventListener('blur', () => { ctx.paused = false; });

  // Two-step revoke; no browser dialogs.
  const rmsg = h('div', { class: 'msg', role: 'status' });
  const revoke = h('button', { class: 'btn danger', type: 'button' }, withIcon('ban', 'Revoke machine'));
  let armed = false, armT = null;
  revoke.addEventListener('click', async () => {
    if (!armed) {
      armed = true;
      revoke.classList.add('armed');
      setLabel(revoke, 'Click again to revoke');
      rmsg.className = 'msg'; rmsg.textContent = 'The agent credential is deleted; the agent gets 401 and stops reporting. Runners on the machine keep running.';
      ctx.paused = true;
      armT = setTimeout(() => { armed = false; revoke.classList.remove('armed'); setLabel(revoke, 'Revoke machine'); rmsg.textContent = ''; ctx.paused = false; }, 6000);
      return;
    }
    clearTimeout(armT);
    revoke.disabled = true;
    try {
      await api.revokeMachine(m.id);
      location.hash = '#/machines';
    } catch (err) {
      // Disarm: a failed revoke must not leave a one-click revoke behind.
      armed = false;
      revoke.classList.remove('armed');
      setLabel(revoke, 'Revoke machine');
      ctx.paused = false;
      rmsg.className = 'msg err'; rmsg.textContent = err.message;
      revoke.disabled = false;
    }
  });
  return h('div', null,
    h('div', { class: 'field' }, h('span', { class: 'flabel' }, 'Display name'), form, msg),
    h('div', { class: 'field', style: 'margin:0' }, h('span', { class: 'flabel' }, 'Revoke'), h('div', null, revoke), rmsg));
}
