// Overview: is the fleet healthy, how busy is it, are jobs waiting.
import { h, fmtPct, fmtDur, fmtUSD, fmtMinutes, fmtNum, isNum, na, ago, pbar, elapsed } from '../dom.js';
import { api } from '../api.js';
import { utilBars, legend, chartSlot } from '../charts.js';
import { pill } from '../status.js';
import * as ui from '../ui.js';
import { osIcon } from '../icons/platform.js';

export const refreshMs = 10000;
export const title = () => 'Overview';

// A job waiting longer than this makes the attention strip.
const WAIT_ALERT_S = 60;
// Overview.running is the live list: active jobs from the last 72 h,
// independent of the window, capped by the server at this many.
const LIVE_CAP = 200;

// "12", or "200+" when the live list hit the cap and counts are lower bounds.
function liveCount(n, capped) {
  return capped ? `${n}+` : String(n);
}
// Machine details are only fetched for online machines with runners down,
// to name failing runners; a healthy fleet costs no extra requests.
const MAX_DETAIL_FETCHES = 8;

export async function load(ctx) {
  const [ov, machines] = await Promise.all([
    api.overview(ui.windowOf(ctx, '24h', ui.SAMPLE_WINDOWS)),
    api.machines().then(r => r.items || [], () => null),
  ]);
  const suspects = (machines || []).filter(m => m.status !== 'offline' && m.runners.offline > 0).slice(0, MAX_DETAIL_FETCHES);
  const details = await Promise.all(suspects.map(m => api.machine(m.id, '1h').catch(() => null)));
  return { ov, machines, details: details.filter(Boolean) };
}

function n(v, digits = 0) {
  return isNum(v) ? fmtNum(v, digits) : na();
}

function countWord(count, word) {
  return count > 0 ? pill('offline', `${count} ${word}`) : h('span', null, `${count} ${word}`);
}

// Everything wrong right now, worst first. Empty for a healthy fleet.
function attentionItems(d, machines, details) {
  const items = [];
  for (const m of machines || []) {
    if (m.status !== 'offline') continue;
    const gone = m.last_seen_at ? fmtDur(elapsed(m.last_seen_at)) : null;
    items.push([pill('offline', 'offline'), osIcon(m.host && m.host.os), h('a', { href: `#/machines/${encodeURIComponent(m.id)}` }, m.display_name),
      gone ? ` has been offline for ${gone}` : ' is offline (never checked in)']);
  }
  if (!machines && d.machines.offline > 0) {
    items.push([pill('offline', 'offline'), `${d.machines.offline} machine${d.machines.offline > 1 ? 's' : ''} offline`]);
  }
  for (const md of details) {
    for (const r of md.runner_list || []) {
      const name = r.name || 'unnamed runner';
      if (r.failing) {
        items.push([pill('fail', 'failing'), h('span', { class: 'mono' }, name), ' on ',
          osIcon(md.host && md.host.os), h('a', { href: `#/machines/${encodeURIComponent(md.id)}` }, md.display_name),
          ': the agent gave up restarting it']);
      } else if (!r.listener) {
        items.push([pill('offline', 'not listening'), h('span', { class: 'mono' }, name), ' on ',
          osIcon(md.host && md.host.os), h('a', { href: `#/machines/${encodeURIComponent(md.id)}` }, md.display_name)]);
      }
    }
  }
  const live = d.running || [];
  const capped = live.length >= LIVE_CAP;
  const waiting = live.filter(j => j.status !== 'in_progress');
  const oldest = waiting.reduce((a, j) => Math.max(a, elapsed(j.created_at) || 0), 0);
  if (waiting.length && oldest > WAIT_ALERT_S) {
    const words = `${liveCount(waiting.length, capped)} job${waiting.length > 1 ? 's' : ''} waiting for a runner`;
    // The Jobs status filter takes one value; link only when it covers all of them.
    const allQueued = waiting.every(j => j.status === 'queued');
    items.push([pill('queued', 'waiting'), allQueued ? h('a', { href: '#/jobs?status=queued' }, words) : words,
      `, oldest ${fmtDur(oldest)}`]);
  }
  if (d.github.configured && d.github.last_error) {
    items.push([pill('fail', 'GitHub poll'), d.github.last_error]);
  }
  return items;
}

export function view(ctx, data) {
  const { ov: d, machines, details } = data;
  const main = ctx.main;
  const win = d.window || ui.windowOf(ctx, '24h', ui.SAMPLE_WINDOWS);
  main.appendChild(ui.pageHead(ctx, 'Overview', ui.windowPicker(ctx, win, ui.SAMPLE_WINDOWS)));

  // Empty / setup states first: they tell the operator what to do next.
  if (!d.github.configured) {
    main.appendChild(h('div', { class: 'banner warn' }, pill('warn', 'No GitHub token'),
      h('span', null, 'Jobs come from the GitHub API. Paste a token in ', h('a', { href: '#/settings' }, 'Settings → GitHub token'), '.')));
  }
  if (d.machines.total === 0) {
    main.appendChild(ui.panel('No machines yet', ui.stateBox({
      title: 'Add your first machine',
      body: ['Create a join command in Settings → Add machine and paste it on the CI machine. It appears here within 15 s.', 'No agents in the field yet.'],
      actions: [h('a', { href: '#/settings?add=1', class: 'btn primary' }, 'Add machine')],
    })));
  }

  // Attention strip: only when something is wrong.
  const items = attentionItems(d, machines, details);
  if (items.length) {
    main.appendChild(h('section', { class: 'attention', 'aria-label': 'Needs attention' },
      items.map(([shape, ...words]) => h('div', { class: 'attention-item' }, shape, h('span', null, words)))));
  }

  const m = d.machines, r = d.runners, j = d.jobs;
  const live = d.running || [];
  const capped = live.length >= LIVE_CAP;
  const waiting = live.filter(x => x.status !== 'in_progress');
  const running = live.length - waiting.length;
  const oldest = waiting.reduce((a, x) => Math.max(a, elapsed(x.created_at) || 0), 0);
  const utilHot = isNum(d.utilization_pct) && d.utilization_pct > 70;

  const cards = h('div', { class: 'cards' },
    ui.card({
      label: 'Machines online',
      big: [String(m.online), h('span', { class: 'of' }, ` / ${m.total}`)],
      sub: [h('span', null, `${m.busy} busy`), countWord(m.offline, 'offline')],
    }),
    ui.card({
      label: 'Runners busy',
      big: [String(r.busy), h('span', { class: 'of' }, ` / ${r.online}`)],
      sub: [h('span', null, `${r.online} online`), countWord(r.offline, 'offline')],
      extra: h('div', { class: 'bar' }, pbar(r.online ? (r.busy / r.online) * 100 : 0, 'busy')),
    }),
    ui.card({
      label: 'Waiting now',
      big: liveCount(waiting.length, capped),
      sub: waiting.length ? [pill('queued', 'oldest'), h('span', null, fmtDur(oldest))] : [h('span', null, 'none waiting')],
      note: `${liveCount(running, capped)} running · live`,
      title: 'Live: active jobs right now, whatever window is picked.',
    }),
    ui.card({
      label: 'Queue time p50',
      big: isNum(j.queue_p50_s) ? fmtDur(j.queue_p50_s) : na(),
      sub: [h('span', null, `p95 ${fmtDur(j.queue_p95_s)}`)],
      note: 'Time from GitHub creating the job to a runner starting it.',
    }),
    ui.card({
      label: `Utilization · ${win}`,
      big: isNum(d.utilization_pct) ? [fmtNum(d.utilization_pct, 0), h('span', { class: 'unit' }, '%'), utilHot ? ui.flag('warn', 'above 70%') : null] : na(),
      sub: [h('span', null, `coverage ${fmtPct(d.coverage_pct, 0)}`)],
      extra: h('div', { class: 'bar' }, pbar(d.utilization_pct, utilHot ? 'warn' : 'busy')),
      title: 'Busy runner-seconds divided by online runner-seconds. Coverage is the share of machine-time with samples.',
    }),
    ui.card({
      label: `Jobs · ${win}`,
      big: n(j.count),
      sub: [h('span', null, isNum(j.success_pct) ? `${fmtPct(j.success_pct, 1)} success` : 'success n/a'), h('span', null, fmtMinutes(j.minutes))],
    }),
    ui.card({
      label: 'Est. cloud cost',
      big: fmtUSD(d.est_cloud_cost_usd),
      sub: [h('a', { href: '#/settings' }, 'price table')],
      note: 'Estimate: fleet minutes at the per-minute prices in Settings.',
    }),
    ui.card({
      label: 'Hosted + other minutes',
      big: [fmtNum((d.hosted_minutes || 0) + (d.other_minutes || 0), 0), h('span', { class: 'unit' }, 'min')],
      sub: [h('span', null, `${fmtNum(d.hosted_minutes, 0)} hosted`), h('span', null, `${fmtNum(d.other_minutes, 0)} other`)],
      note: 'Hosted minutes are billed per minute. Other runners are ones we cannot see.',
    }),
  );
  main.appendChild(cards);
  const gl = githubLine(d.github);
  if (gl) main.appendChild(gl);

  // Utilization over time
  const tip = h('div', { class: 'chart-tip' }, ' ');
  const chartBox = h('div');
  main.appendChild(ui.panel('Runners over time', [chartBox, tip], {
    right: legend([['online', 'online'], ['busy', 'busy']]),
  }));
  if (d.timeseries && d.timeseries.some(p => p.online_runners > 0)) {
    chartSlot(chartBox, box => box.appendChild(utilBars(box, d.timeseries, {
      height: 170,
      onHover: pt => {
        const t = new Date(pt.t).toLocaleString('en-GB', { month: 'short', day: '2-digit', hour: '2-digit', minute: '2-digit', hour12: false });
        tip.textContent = `${t}  busy ${fmtNum(pt.busy_runners, 1)} of ${fmtNum(pt.online_runners, 1)} online  ·  ${pt.jobs_started} jobs started  ·  cpu ${isNum(pt.cpu_pct) ? fmtPct(pt.cpu_pct, 0) : 'n/a'}`;
      },
    })));
  } else {
    chartBox.appendChild(ui.stateBox({ title: 'No samples in this window', body: 'Machines send stats every 10 s once the agent is running.' }));
  }

  // Running now: live, independent of the window.
  main.appendChild(ui.panel(`Live now · ${liveCount(running, capped)} running, ${liveCount(waiting.length, capped)} waiting${capped ? ` (first ${LIVE_CAP} shown)` : ''}`,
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
    { flush: true, right: h('a', { href: `#/jobs?window=${encodeURIComponent(win)}`, class: 'small' }, 'All jobs') }));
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
