import { NO_LISTING, noAgentRead } from './mock_waiting.js';

// Mock answers for on-demand runners (SPEC.md §3.7). ?mock=burst is
// ?mock=labels with the dry run on: four acme/web jobs wait for large runners.
export const BURST_DEFAULT = { mode: 'off', max_vms: 6, wait_s: 600, max_lifetime_s: 10800, idle_timeout_s: 600, max_vm_hours_per_day: 48, max_usd_per_day: 10, vm_usd_per_hour: 0.456, pools: [] };
export const BURST_DEMO = { ...BURST_DEFAULT, mode: 'dry_run', max_vms: 2, wait_s: 60,
  pools: [{ repos: ['acme/web'], labels: ['self-hosted', 'linux', 'x64', 'large'], group: 'ci' }] };
// ?mock=noagent: three VMs of this pool exist already, without an agent, and
// GitHub refuses the runner list of its other repo.
export const BURST_NO_AGENT = { ...BURST_DEMO, max_vms: 5, pools: [{ repos: ['acme/web', 'acme/api'], labels: ['self-hosted', 'linux', 'x64', 'size-s'], group: 'ci' }] };

// ?mock=rotation: enough for its 167 waiting jobs to call for VMs.
export const BURST_ROTATION = { ...BURST_DEFAULT, mode: 'dry_run', max_vms: 20,
  pools: [{ repos: ['acme/web', 'acme/api'], labels: ['self-hosted', 'linux', 'x64', 'size-s', 'size-m'], group: 'ci' }] };

// burstStatus is GET /api/ui/burst: this version makes no VM, so there is none.
export function burstStatus(set, pause, stale) {
  return { as_of: new Date().toISOString(), mode: set.mode,
    blocked: ['unavailable', ...(set.azure ? [] : ['azure_unset']), 'azure_secret_missing', 'github_token_missing', ...(stale ? ['sync_stale'] : []), ...(set.pools.length ? [] : ['no_pools'])],
    ...(pause ? { pause } : {}), states: {}, vms: [],
    pools: set.pools.map(p => ({ org: p.repos[0].split('/')[0], group: p.group, labels: p.labels, reason: pause ? 'paused' : 'off' })), day: { vm_hours: 0, usd: 0 } };
}

// overviewBurst stands in for the server's decision, from the waiting groups:
// it treats a group's jobs as old as its oldest, and counts an idle runner
// that can serve several groups in each. From an old sync it calls for
// nothing, and waits are as they were then. isPublic: the repository is public;
// earlier: the live totals' note; listing: the runners without an agent, of
// which those with a pool's labels exist.
export function overviewBurst(set, waiting, now, isPublic = () => false, earlier = undefined, listing = NO_LISTING) {
  if (set.mode === 'off') return undefined;
  const at = waiting.stale && waiting.as_of ? Date.parse(waiting.as_of) : now;
  const has = (labels, want) => want.every(l => labels.some(x => x.toLowerCase() === l.toLowerCase()));
  const existing = listing.runners.filter(r => set.pools.some(p => has(r.labels, p.labels) && p.repos.some(x => (r.repos || [r.scope]).includes(x)))).length;
  const room = Math.max(set.max_vms - existing, 0);
  let left = room, unserved = 0, reason = waiting.stale ? 'stale' : undefined;
  const groups = waiting.groups.filter(g => !g.hosted && g.labels.length).map(g => {
    const overdue = at - Date.parse(g.oldest_created_at) > set.wait_s * 1000 ? g.jobs : 0;
    const pool = set.pools.find(p => p.repos.includes(g.repo.toLowerCase())
      && g.labels.every(l => p.labels.some(x => x.toLowerCase() === l.toLowerCase())));
    const out = { repo: g.repo, labels: g.labels, waiting: g.jobs, overdue, oldest_created_at: g.oldest_created_at, wanted: 0 };
    if (waiting.stale) out.reason = 'stale';
    else if (!overdue) out.reason = 'not_overdue';
    else if (isPublic(g.repo)) out.reason = 'public_repo';
    else if (!pool) out.reason = 'no_pool';
    else {
      const need = Math.max(overdue - (g.eligible - g.eligible_busy) - ((g.eligible_no_agent || 0) - (g.eligible_busy_no_agent || 0)), 0);
      if (need < overdue) out.reason = 'idle_runner';
      out.wanted = Math.min(need, left);
      left -= out.wanted;
      unserved += need - out.wanted;
      if (out.wanted < need) out.reason = reason = 'max_vms';
    }
    return out;
  });
  const wanted = room - left;
  const repos = set.pools.flatMap(p => p.repos);
  return { mode: set.mode, max_usd_per_day: set.max_usd_per_day, vm_usd_per_hour: set.vm_usd_per_hour, as_of: new Date(now).toISOString(), wanted, unserved, ...(reason ? { reason } : {}), ...(existing ? { existing_no_agent: existing } : {}), ...noAgentRead(listing, repos), groups, ...(earlier ? { earlier_read: earlier } : {}),
    day: { peak_vms: Math.max(wanted, 1), peak_unserved: unserved, vm_hours: 9.4, usd: Math.round(940 * set.vm_usd_per_hour) / 100, hours_covered: 18 } };
}
