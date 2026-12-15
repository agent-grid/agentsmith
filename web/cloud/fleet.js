import {
  h, s, div, icon, muted, mono, status, tag, section, row, panel, actions, button,
  alert, link, empty, table, stat, select, count, ago, date, confirmAction,
} from './ui.js';
import { jobsOf, queued, running, jobTable, syncInfo, registrationIndex } from './github.js';

const metrics = [['cpu_pct', 'CPU'], ['mem_pct', 'Memory'], ['disk_pct', 'Disk']];
const platforms = new Map([['linux', 'Linux'], ['darwin', 'macOS'], ['windows', 'Windows']]);
const pct = value => Number.isFinite(value) ? Math.round(value) + '%' : '—';
const valid = value => Number.isFinite(value) && value >= 0 && value <= 100;
const platform = d => (platforms.get(d.os) || d.os) + ' · ' + d.arch;

function availability(d) {
  if (!d.last_seen) return status('Awaiting report', 'queued');
  if (!d.online) return status('Offline');
  return status('Online', 'pass');
}

function meter(value, label = true) {
  if (!valid(value)) return label && muted('—');
  return div('meter', s('svg', { viewBox: '0 0 100 6', 'aria-hidden': true, preserveAspectRatio: 'none' },
    s('rect', { width: value, height: 6, rx: 2 })), label && mono(pct(value)));
}

function activity(d) {
  if (d.mode === 'personal') return muted('Personal');
  if (d.discovery !== 'known' || d.runner_count == null || d.busy_count == null) return muted('Unknown');
  return [mono(d.busy_count + ' / ' + d.runner_count), ' busy'];
}

function deviceList(ctx, devices) {
  if (!devices.length) return empty('No devices yet',
    ctx.owner ? 'Pair a personal computer or a CI machine to start seeing resource usage.' :
      'The workspace owner can pair a device to start reporting.',
    ctx.owner && link('Add device', ctx.href('setup'), 'button primary'));
  return table('Devices', ['Device', 'Status', 'CPU', 'Memory', 'Disk', 'Runners', 'Last seen'],
    devices.map(d => [
      [link(d.alias, ctx.href('device/' + d.id)), div('secondary', platform(d))],
      availability(d), ...metrics.map(([key]) => meter(d[key])), activity(d), ago(d.last_seen, ctx.asOf),
    ]));
}

function devicesPanel(ctx, devices) {
  return section(ctx.page === 'overview' ? 'Devices' : 'All devices', deviceList(ctx, devices),
    devices.some(d => !d.online && d.last_seen) && panel(muted(
      'Offline rows show last known values. A personal device may be asleep.')));
}

function summary(devices) {
  const online = devices.filter(d => d.online);
  const ci = online.filter(d => d.mode === 'ci');
  const known = ci.filter(d => d.discovery === 'known' && d.runner_count != null && d.busy_count != null);
  const runners = known.reduce((sum, d) => sum + d.runner_count, 0);
  const busy = known.reduce((sum, d) => sum + d.busy_count, 0);
  return [
    stat('Devices online', online.length + ' / ' + devices.length,
      count(devices.filter(d => d.mode === 'personal').length, 'personal device')),
    stat('Runners busy', known.length ? busy + ' / ' + runners : '—',
      ci.length !== known.length ? count(ci.length - known.length, 'CI device') + ' with unknown activity' :
        count(ci.length, 'online CI device')),
  ];
}

export function devicesPage(ctx, devices) {
  return [div('stats two', summary(devices)), devicesPanel(ctx, devices)];
}

export function overview(ctx, devices, gh) {
  const jobs = jobsOf(gh);
  const active = jobs.filter(running);
  const queue = jobs.filter(queued).reverse();
  const hasJobs = gh?.connected;
  const note = !hasJobs ? 'GitHub data unavailable' : gh.stale || gh.error ? 'At last sync' : null;
  return [
    div('stats', summary(devices), stat('Jobs running', hasJobs ? active.length : '—', note),
      stat('In queue', hasJobs ? queue.length : '—', note)),
    devicesPanel(ctx, devices),
    section('Actions', panel(syncInfo(ctx, gh)),
      jobs.length ? [
        jobTable(ctx, gh, [...queue, ...active, ...jobs.filter(j => !queued(j) && !running(j))].slice(0, 8), devices),
        panel(link('View queue and history', ctx.href('jobs'))),
      ] : empty('No jobs to display', hasJobs ? 'Check repository selection and the latest sync.' :
        'Connect GitHub to follow queued and running jobs alongside your devices.')),
  ];
}

// Split paths at missing samples and time gaps. A solitary reading still
// gets a point, so a short reporting interval never looks like a flat zero.
function chart(samples, key, label, start, end) {
  const points = samples.filter(sample => valid(sample[key]));
  if (!points.length) return div('chart', h('strong', {}, label), muted('No readings in this interval.'));
  const segments = [];
  let previous;
  for (const sample of samples) {
    if (!valid(sample[key])) {
      previous = null;
      continue;
    }
    if (!previous || sample.at - previous.at > 120) segments.push([]);
    const x = 1000 * (sample.at - start) / (end - start);
    segments.at(-1).push([x.toFixed(2), (100 - sample[key]).toFixed(2)]);
    previous = sample;
  }
  const values = points.map(p => p[key]);
  const description = pct(Math.min(...values)) + ' low · ' + pct(Math.max(...values)) + ' high';
  return div('chart', div('actions', h('strong', { class: 'grow' }, label), mono(description)),
    s('svg', { role: 'img', 'aria-label': label + ', ' + description,
      viewBox: '0 0 1000 100', preserveAspectRatio: 'none' },
    s('path', { class: 'grid', d: 'M0 0H1000M0 50H1000M0 100H1000' }),
    segments.map(seg => seg.length === 1 ?
      s('circle', { cx: seg[0][0], cy: seg[0][1], r: 2 }) :
      s('polyline', { points: seg.join(' '), 'vector-effect': 'non-scaling-stroke' }))));
}

function historyPanel(ctx, samples) {
  const end = ctx.asOf;
  const start = end - Number(ctx.filters.range);
  const visible = samples.filter(p => p.at >= start && p.at <= end).sort((a, b) => a.at - b.at);
  const picker = select('History interval', [['3600', '1 hour'], ['86400', '24 hours'], ['604800', '7 days']],
    ctx.filters.range, range => { ctx.filters.range = range; ctx.redraw(); });
  return section('Resource history',
    div('tools', picker, muted(date(start) + ' – ' + date(end))),
    visible.length ? [
      panel(metrics.map(([key, label]) => chart(visible, key, label, start, end)),
        muted('Each plot runs from 0 to 100%. Gaps indicate missing readings.')),
      h('details', { class: 'readings', 'data-disclosure': 'readings' }, h('summary', {}, 'Latest readings · up to 60 samples'),
        table('Latest readings', ['Time', 'CPU', 'Memory', 'Disk'],
          visible.slice(-60).reverse().map(p => [date(p.at), ...metrics.map(([key]) => mono(pct(p[key])))]))),
    ] : empty('No readings in this interval', 'Check that reporting is running or choose a longer interval.'));
}

export function devicePage(ctx, { device: d, samples }, devices, gh) {
  const revoke = () => ctx.fresh(() => confirmAction('Revoke device',
    ['Stop accepting reports from ', h('strong', {}, d.alias),
      '? This permanently deletes its resource history from the workspace. Pair again to resume reporting. Local runners will keep working.'],
    () => ctx.mutate('DELETE', ctx.path + '/devices/' + d.id, {},
      () => ctx.reload('Device revoked.', ctx.href('devices')))));
  const match = registrationIndex(devices);
  const jobs = jobsOf(gh).filter(job => match(job)?.id === d.id);
  return [
    actions(link('All devices', ctx.href('devices')), icon('chevron-right'), tag(d.mode), availability(d)),
    section(d.alias, row(platform(d), h('details', { 'data-disclosure': 'device' }, h('summary', {}, 'Device ID'), mono(d.id)), muted('Last seen · ', ago(d.last_seen, ctx.asOf)),
      ctx.owner && button('Revoke device', revoke, 'danger'))),
    !d.last_seen ? alert(['Waiting for the first report. Start ', mono('agentsmith report run'), ' on the device.']) :
      !d.online && alert('Last known readings. Check the connection or wake the device to resume reporting.'),
    div('stats three', metrics.map(([key, label]) => stat(label, pct(d[key]), meter(d[key], false)))),
    historyPanel(ctx, samples || []),
    d.mode === 'ci' && section('Runner activity', panel(activity(d)),
      d.runners?.length ? table('Runner activity', ['Repository', 'Runner ID', 'State'],
        d.runners.map(r => [r.repo, mono(r.id), status(r.busy ? 'Busy' : 'Idle', r.busy ? 'running' : 'pass')])) :
        panel(muted(d.discovery === 'known' ? 'No visible runner mappings.' : 'Runner discovery is unavailable.'))),
    d.mode === 'ci' && section('Attributed jobs', panel(syncInfo(ctx, gh)),
      jobs.length ? jobTable(ctx, gh, jobs, devices) :
        panel(muted('No visible jobs uniquely match this device’s reported runner IDs and repositories.'))),
  ];
}
