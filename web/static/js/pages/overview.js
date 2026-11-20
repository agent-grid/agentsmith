// Overview: is the fleet healthy, how busy is it, are jobs waiting.
import { h, fmtPct, fmtDur, fmtUSD, fmtMinutes, fmtNum, isNum, na, ago, pbar } from '../dom.js';
import { api } from '../api.js';
import { utilBars, legend } from '../charts.js';
import { pill } from '../status.js';
import * as ui from '../ui.js';

export const refreshMs = 10000;
export const title = () => 'Overview';

export async function load(ctx) {
  return api.overview(ui.windowOf(ctx, '24h', ui.SAMPLE_WINDOWS));
}

function n(v, digits = 0) {
  return isNum(v) ? fmtNum(v, digits) : na();
}

export function view(ctx, d) {
  const main = ctx.main;
  const win = d.window || ui.windowOf(ctx, '24h', ui.SAMPLE_WINDOWS);
  main.appendChild(ui.pageHead(ctx, 'Overview', ui.windowPicker(ctx, win, ui.SAMPLE_WINDOWS)));

  // Empty / setup states first: they tell the operator what to do next.
  if (!d.github.configured) {
    main.appendChild(h('div', { class: 'banner warn' }, pill('warn', 'No GitHub token'),
      h('span', null, 'Jobs come from the GitHub API. Paste a token in '),
      h('a', { href: '#/settings' }, 'Settings → GitHub token'),
      h('span', null, '.')));
  }
  if (d.machines.total === 0) {
    main.appendChild(ui.panel('No machines yet', ui.stateBox({
      title: 'Add your first machine',
      body: ['Create a join command in Settings → Add machine and paste it on the CI machine. It appears here within 15 s.', 'No agents in the field yet. Run agentsmith join on a machine you own.'],
      actions: [h('a', { href: '#/settings?add=1', class: 'btn primary' }, 'Add machine')],
    })));
  }

  const m = d.machines, r = d.runners, j = d.jobs;
  const queued = (d.running || []).filter(x => x.status !== 'in_progress').length;
  const running = (d.running || []).length - queued;

  const cards = h('div', { class: 'cards' },
    ui.card({
      label: 'Machines online',
      big: [String(m.online), h('span', { class: 'of' }, ` / ${m.total}`)],
      sub: [h('span', null, `${m.busy} busy`), h('span', null, `${m.offline} offline`)],
    }),
    ui.card({
      label: 'Runners busy',
      big: [String(r.busy), h('span', { class: 'of' }, ` / ${r.online}`)],
      sub: [h('span', null, `${r.online} online`), h('span', null, `${r.offline} offline`)],
      extra: h('div', { class: 'bar' }, pbar(r.online ? (r.busy / r.online) * 100 : 0, 'busy')),
    }),
    ui.card({
      label: `Jobs · ${win}`,
      big: n(j.count),
      sub: [h('span', null, isNum(j.success_pct) ? `${fmtPct(j.success_pct, 1)} success` : 'success n/a'), h('span', null, fmtMinutes(j.minutes))],
      note: `${running} running, ${queued} waiting now`,
    }),
    ui.card({
      label: `Utilization · ${win}`,
      big: isNum(d.utilization_pct) ? [fmtNum(d.utilization_pct, 0), h('span', { class: 'unit' }, '%')] : na(),
      sub: [h('span', null, `coverage ${fmtPct(d.coverage_pct, 0)}`)],
      extra: h('div', { class: 'bar' }, pbar(d.utilization_pct, isNum(d.utilization_pct) && d.utilization_pct > 70 ? 'warn' : 'busy')),
      title: 'Busy runner-seconds divided by online runner-seconds. Coverage is the share of the window with samples.',
    }),
    ui.card({
      label: 'Queue time p50',
      big: isNum(j.queue_p50_s) ? fmtDur(j.queue_p50_s) : na(),
      sub: [h('span', null, `p95 ${fmtDur(j.queue_p95_s)}`)],
      note: 'Time from GitHub creating the job to a runner starting it.',
    }),
    ui.card({
      label: 'Est. cloud cost',
      big: fmtUSD(d.est_cloud_cost_usd),
      sub: [h('a', { href: '#/settings' }, 'price table')],
      note: 'Estimate at GitHub-hosted list prices.',
    }),
    ui.card({
      label: 'Still on a meter',
      big: [fmtNum((d.hosted_minutes || 0) + (d.other_minutes || 0), 0), h('span', { class: 'unit' }, 'min')],
      sub: [h('span', null, `${fmtNum(d.hosted_minutes, 0)} hosted`), h('span', null, `${fmtNum(d.other_minutes, 0)} other`)],
      note: 'Job minutes on GitHub-hosted or unseen runners.',
    }),
  );
  main.appendChild(cards);
  const gl = githubLine(d.github);
  if (gl) main.appendChild(gl);

  // Utilization over time
  const tip = h('div', { class: 'chart-tip' }, ' ');
  const chartBox = h('div');
  const p = ui.panel('Runners over time', [chartBox, tip], {
    right: legend([['online', 'online'], ['busy', 'busy']]),
  });
  main.appendChild(p);
  if (d.timeseries && d.timeseries.length) {
    chartBox.appendChild(utilBars(chartBox, d.timeseries, {
      height: 170,
      onHover: pt => {
        const t = new Date(pt.t).toLocaleString('en-GB', { month: 'short', day: '2-digit', hour: '2-digit', minute: '2-digit', hour12: false });
        tip.textContent = `${t}  busy ${fmtNum(pt.busy_runners, 1)} of ${fmtNum(pt.online_runners, 1)} online  ·  ${pt.jobs_started} jobs started  ·  cpu ${isNum(pt.cpu_pct) ? fmtPct(pt.cpu_pct, 0) : 'n/a'}`;
      },
    }));
    tip.textContent = 'Hover a bar for details. Busy runners are drawn inside online runners.';
  } else {
    chartBox.appendChild(ui.stateBox({ title: 'No samples in this window', body: 'Machines send stats every 10 s once the agent is running.' }));
  }

  // Running now
  const live = d.running || [];
  main.appendChild(ui.panel(`Running now · ${running} running, ${queued} waiting`,
    live.length ? ui.jobsTable(live, { compact: true }) : ui.stateBox({ title: 'Nothing running', body: ['No jobs are running or waiting for a runner right now.', 'Queue empty. Nothing to report. Nothing at all.'] }),
    { flush: true }));

  main.appendChild(ui.panel('Last 20 jobs',
    (d.recent || []).length ? ui.jobsTable(d.recent) : ui.stateBox({
      title: 'No jobs yet',
      body: d.github.configured
        ? (d.github.watched_repos ? 'Jobs from watched repos appear here after the next GitHub poll.' : 'Add a repo to watch in Settings → Watched repos.')
        : 'Connect GitHub in Settings to see jobs.',
      actions: [h('a', { href: '#/settings', class: 'btn' }, 'Open Settings')],
    }),
    { flush: true, right: h('a', { href: '#/jobs', class: 'small' }, 'All jobs') }));
}

// One-line GitHub poll status: stale data must be visible.
function githubLine(g) {
  if (!g.configured) return null;
  const item = (k, v) => h('span', null, k + ' ', v);
  const status = g.last_error ? pill('fail', 'error') : g.next_retry_at ? pill('warn', 'backing off') : pill('pass', 'polling');
  return h('section', { class: 'panel' }, h('div', { class: 'ghline' },
    h('strong', { style: 'color:var(--as-text);font-weight:600' }, 'GitHub poll'),
    status,
    item('watched repos', h('span', { class: 'mono' }, String(g.watched_repos))),
    item('last success', g.last_success_at ? ago(g.last_success_at) : na()),
    item('rate remaining', h('span', { class: 'mono' }, isNum(g.rate_remaining) ? fmtNum(g.rate_remaining) : 'n/a')),
    g.next_retry_at ? item('next retry', h('span', { class: 'mono', title: g.next_retry_at }, new Date(g.next_retry_at).toLocaleTimeString('en-GB', { hour12: false }))) : null,
    g.last_error ? h('span', { style: 'color:var(--as-fail)' }, g.last_error) : null));
}
