// The mock's GET /api/ui/costs (SPEC.md §3.9). ?mock=costs has made-up prices;
// elsewhere there are none until they are saved in Settings.
export const COST_SETTINGS = {
  vm_prices: [
    { names: ['box-*'], compute_usd_per_hour: 0.4, disks: [{ size_gb: 128, tier: 'Premium P10', usd_per_month: 20 }], address_usd_per_month: 4 },
    { names: ['build-1'], compute_usd_per_hour: 0.125, disks: [{ size_gb: 256, tier: 'Standard SSD E15', usd_per_month: 21 }, { name: 'data', size_gb: 1024, tier: 'Premium P30', usd_per_month: 130 }] },
    { names: ['mini-1', 'mini-2'], compute_usd_per_hour: 0, purchase_usd: 1200, lifetime_months: 48 },
    { names: ['old build disk'], unattached: true, disks: [{ size_gb: 256, tier: 'Premium P15', usd_per_month: 38 }] },
    { names: ['spare-1'], compute_usd_per_hour: 0.2 },
  ],
  vm_limit: { usd_per_day: 25 },
  scaler: { mode: 'off', machines: [{ machine_id: 'm-c41d8e09' }, { machine_id: 'm-1c5e9a37' }] },
};

const matches = (n, name) => (n.endsWith('*') ? name.startsWith(n.slice(0, -1)) : n === name);
const NONE = { compute_usd: 0, idle_usd: 0, disk_usd: 0, address_usd: 0, owned_usd: 0, total_usd: 0, on_hours: 0, idle_hours: 0, unpriced: 0 };

export function costs({ vm_prices: prices = [], vm_limit: limit, scaler }, machines, now) {
  const day = Math.floor(now / 864e5) * 864e5, d = new Date(now), month = Date.UTC(d.getUTCFullYear(), d.getUTCMonth(), 1);
  const since = Math.max(month, day - 6 * 864e5);
  const disk = p => (p.disks || []).reduce((a, x) => a + x.usd_per_month, 0);
  const owned = p => (p.purchase_usd ? p.purchase_usd / p.lifetime_months : 0);
  const shown = p => ({ compute_usd_per_hour: p.compute_usd_per_hour, disks: p.disks || [], address_usd_per_month: p.address_usd_per_month, ...(p.purchase_usd ? { owned_usd_per_month: owned(p) } : {}) });
  const period = (p, from, on) => {
    const hours = (now - from) / 36e5, onH = hours * on, idleH = onH * 0.4, known = typeof p.compute_usd_per_hour === 'number';
    const t = { ...NONE, on_hours: onH, idle_hours: idleH, compute_usd: known ? onH * p.compute_usd_per_hour : 0, idle_usd: known ? idleH * p.compute_usd_per_hour : 0,
      disk_usd: hours / 730 * disk(p), address_usd: hours / 730 * (p.address_usd_per_month || 0), owned_usd: hours / 730 * owned(p), unpriced: !known && onH > 0 ? 1 : 0 };
    return { ...t, total_usd: t.compute_usd + t.disk_usd + t.address_usd + t.owned_usd };
  };
  const out = { as_of: new Date(now).toISOString(), since: new Date(since).toISOString(), day_start: new Date(day).toISOString(), month_start: new Date(month).toISOString(), day_starts: '00:00 UTC',
    now: { compute_usd_per_hour: 0, fixed_usd_per_hour: 0, on: 0, off: 0, no_price: 0 }, today: { ...NONE }, month: { ...NONE }, machines: [], unattached: [], no_agent: [], runs_today: 0 };
  const add = (a, b) => { for (const k of Object.keys(NONE)) a[k] += b[k]; };
  const count = (p, today, all) => { add(out.today, today); add(out.month, all); out.now.fixed_usd_per_hour += (disk(p) + (p.address_usd_per_month || 0) + owned(p)) / 730; };
  for (const m of [...machines].sort((a, b) => (a.display_name < b.display_name ? -1 : 1))) {
    const row = prices.find(p => !p.unattached && p.names.some(n => matches(n, m.display_name))), p = row || {}, on = m.status !== 'offline';
    const x = { id: m.id, name: m.display_name, on, ...(row ? { price: shown(p) } : {}), today: period(p, day, on ? 1 : 0), month: period(p, since, on ? 0.7 : 0.3) };
    out.machines.push(x);
    count(p, x.today, x.month);
    out.now[on ? 'on' : 'off']++;
    if (on && typeof p.compute_usd_per_hour === 'number') out.now.compute_usd_per_hour += p.compute_usd_per_hour;
    else if (on) out.now.no_price++;
  }
  for (const p of prices) for (const name of p.names) {
    if (p.unattached) { out.unattached.push({ name, price: shown(p) }); count(p, period(p, day, 0), period(p, since, 0)); }
    else if (!name.includes('*') && !machines.some(m => m.display_name === name)) out.no_agent.push({ name, price: shown(p) });
  }
  const covered = out.machines.filter(m => scaler.machines.some(x => x.machine_id === m.id));
  const spent = covered.reduce((a, m) => a + m.today.compute_usd, 0);
  if (covered.length && limit.usd_per_day) out.limit = { usd_per_day: limit.usd_per_day, usd: spent, machines: covered.length, reached: spent >= limit.usd_per_day };
  return out;
}

// The mock's GET and PUT /api/ui/cloud-costs, with made-up amounts. Only
// ?mock=costs starts with some.
const bill = [];
export function seedBill(now) {
  for (let i = 1; i <= 9; i++) {
    const day = new Date(now - i * 864e5).toISOString().slice(0, 10);
    putBill([['Virtual Machines', 'eastus', 9 + i % 3], ['Storage', 'eastus', 2.5], ['Bandwidth', 'eastus', 0.4 * i % 2], ['Virtual Machines', 'westeurope', 1.25]].map(([service, region, usd]) => ({ day, service, region, usd })));
  }
}
export function putBill(rows) {
  const days = new Set(rows.map(r => r.day));
  bill.splice(0, bill.length, ...bill.filter(r => !days.has(r.day)), ...rows);
}
export function cloudCosts(estimate) {
  const out = { month: '', month_usd: 0, year_usd: 0, days: [], services: [], regions: [] };
  if (!bill.length) return out;
  const last = bill.map(r => r.day).sort().pop(), rows = bill.filter(r => r.day.startsWith(last.slice(0, 7))), all = l => l.reduce((a, r) => a + r.usd, 0);
  const by = k => [...new Set(rows.map(r => r[k]))].map(name => ({ name, usd: all(rows.filter(r => r[k] === name)) }));
  return { imported_at: new Date().toISOString(), month: last.slice(0, 7), month_usd: all(rows), year_usd: all(bill.filter(r => r.day.startsWith(last.slice(0, 4)))),
    days: by('day').sort((a, b) => (a.name < b.name ? 1 : -1)).map((d, i) => ({ day: d.name, usd: d.usd, provisional: d.name >= new Date(Date.now() - 864e5).toISOString().slice(0, 10), ...(estimate && i < 6 ? { estimate_usd: estimate } : {}) })),
    services: by('service').sort((a, b) => b.usd - a.usd), regions: by('region').sort((a, b) => b.usd - a.usd) };
}
