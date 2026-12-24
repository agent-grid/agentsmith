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

const ID = '00000000-0000-0000-0000-000000000000', GROUP = `/subscriptions/${ID}/resourceGroups/burst-rg/providers`;
const AZURE = { subscription_id: ID, tenant_id: ID, client_id: ID, resource_group: 'burst-rg', region: 'westeurope', vm_size: 'Standard_D8ads_v6',
  subnet_id: `${GROUP}/Microsoft.Network/virtualNetworks/burst/subnets/vms`, image_id: `${GROUP}/Microsoft.Compute/galleries/burst/images/runner/versions/1.0.0` };

// The states of the VMs themselves, one ?mock= each. Beside them ?mock=burst has
// none, as in this version.
const SCENES = {
  burston: { mode: 'on', vms: ['busy', 'booting'] },
  burstheld: { mode: 'on', vms: ['busy', 'busy'], held: 'max_vms' },
  burstblocked: { mode: 'on', vms: [], blocked: ['azure_secret_missing', 'sync_stale'] },
  burstpaused: { mode: 'on', vms: [], pause: 'failures' },
  burstrefused: { mode: 'on', vms: ['busy', 'busy'], pause: 'credential', listed: 3 },
  burststuck: { mode: 'off', vms: ['busy', 'idle', 'deleting'], blocked: ['azure_secret_missing'] },
  burstleft: { mode: 'dry_run', vms: [], listed: 2 },
  burstoff: { mode: 'off', vms: ['busy', 'idle'] },
  burstfail: { mode: 'on', vms: [] },
};
export const burstSettings = name => (SCENES[name] ? { ...BURST_DEMO, mode: SCENES[name].mode, azure: AZURE } : name === 'burst' ? BURST_DEMO : name === 'rotation' ? BURST_ROTATION : name === 'noagent' ? BURST_NO_AGENT : BURST_DEFAULT);
export const burstCredentials = name => {
  const x = SCENES[name], lacks = code => !x || (x.blocked || []).includes(code);
  return { burst_azure_secret_set: !lacks('azure_secret_missing'), burst_github_token_set: !lacks('github_token_missing') };
};

const refOf = p => ({ org: p.repos[0].split('/')[0], group: p.group, labels: p.labels });

// burstScene is what the mock remembers of a state, as it began at now.
export function burstScene(name, now) {
  const x = SCENES[name], at = min => new Date(now + min * 60e3).toISOString(), pool = refOf(BURST_DEMO.pools[0]);
  if (!x) return { vms: [], day: { vm_hours: 0, usd: 0 } };
  return { blocked: x.blocked || [], held: x.held, ...(x.pause ? { pause: { since: at(-25), reason: x.pause, ...(x.pause === 'failures' ? { pool } : {}) } } : {}), last_list: { at: at(-3), vms: x.listed || x.vms.length },
    vms: x.vms.map((state, i) => ({ ...pool, name: `asb-mock-${i + 1}`, state, repo: 'acme/web', state_since: at(-5), created_at: at(-40 + 15 * i), expires_at: at(140 + 15 * i) })),
    day: { vm_hours: 3.21, usd: 1.47 } };
}

// burstStatus is GET /api/ui/burst.
export function burstStatus(set, x, stale) {
  const states = {};
  for (const v of x.vms) states[v.state] = (states[v.state] || 0) + 1;
  return { as_of: new Date().toISOString(), mode: set.mode,
    blocked: x.blocked || ['unavailable', ...(set.azure ? [] : ['azure_unset']), 'azure_secret_missing', 'github_token_missing', ...(stale ? ['sync_stale'] : []), ...(set.pools.length ? [] : ['no_pools'])],
    ...(x.pause ? { pause: x.pause } : {}), states, vms: x.vms,
    pools: set.pools.map(p => ({ ...refOf(p), ...(x.pause ? { reason: 'paused' } : set.mode !== 'on' ? { reason: 'off' } : x.held ? { reason: x.held } : {}) })),
    day: x.day, ...(x.last_list ? { last_list: x.last_list } : {}) };
}

// burstAct is Resume, or Delete all: its VMs stay in deletion.
export function burstAct(set, x, all, stale) {
  if (!all) delete x.pause;
  else {
    x.pause ||= { since: new Date().toISOString(), reason: 'delete_all' };
    x.vms = x.vms.map(v => ({ ...v, state: 'deleting', end_reason: v.end_reason || 'delete_all' }));
  }
  const status = burstStatus(set, x, stale), known = x.vms.length || x.last_list?.vms;
  if (!all) return status;
  return { result: !known ? 'nothing' : status.blocked.some(c => c !== 'sync_stale' && c !== 'no_pools') ? 'unreachable' : x.vms.length ? 'deleting' : 'leftover', status };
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
