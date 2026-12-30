// What the machines cost (SPEC.md §3.9): the Overview's Cost card, the cost
// and storage tables on Capacity, and the prices in Settings. All of it is an
// estimate at the prices entered there.
import { h, clear, fmtNum, isNum } from './dom.js';
import { icon } from './status.js';
import { withIcon } from './icons/lucide.js';
import * as kit from './kit/index.js';
import * as ui from './ui.js';
import { confirmPassword } from './confirmpw.js';
import { mono, line, fig, figures, row, facts } from './cardparts.js';

export const usd = v => `${v < 0 ? '-' : ''}$${fmtNum(Math.abs(v), Math.abs(v) >= 1000 ? 0 : 2)}`;
// An hourly price keeps its third digit.
const rate = v => `$${v.toLocaleString('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 3 })}`;
const money = v => (isNum(v) ? mono(usd(v)) : kit.dash());
const estimate = c => `An estimate at the prices in Settings, not a bill. Today began at ${c.day_starts}, the server's time.`;
const PRICES_HREF = '#/settings?costs=1';
const sum = (list, f) => list.reduce((a, x) => a + (f(x) || 0), 0);

// Whether any price applies: without one there is nothing to show.
export const priced = c => !!c && (c.machines.some(m => m.price) || c.unattached.length > 0);
// The server writes since in its own time zone, so its first ten characters are
// the day there.
const sinceWords = c => (c.since && Date.parse(c.since) > Date.parse(c.month_start)
  ? `This month counts from ${new Date(`${c.since.slice(0, 10)}T00:00:00Z`).toLocaleDateString('en-GB', { day: 'numeric', month: 'short', timeZone: 'UTC' })}, when the hours start.` : null);

// The Overview's card, or null. c: VMCosts, or null when it could not be read.
// tag: says that the figures are fleet-wide.
export function costTile(c, { tag = null } = {}) {
  if (!c) return kit.statTile({ label: 'Cost', value: null, tag, sub: line('Could not be read') });
  if (!priced(c)) return null;
  const n = c.now, l = c.limit;
  return kit.statTile({
    label: 'Cost', value: usd(n.compute_usd_per_hour + n.fixed_usd_per_hour), unit: '/h', tag, href: '#/capacity',
    flag: l && l.reached ? h('span', { class: 'flag warn', title: `${usd(l.usd)} of ${usd(l.usd_per_day)} today` }, icon('warn'), ' daily limit') : null,
    bar: l ? kit.gauge({ value: l.usd, max: l.usd_per_day, label: 'Daily limit', format: usd, tone: l.reached ? 'warn' : 'busy' }) : null,
    sub: [figures([fig('today', usd(c.today.total_usd), 'today'), fig('idle', usd(c.today.idle_usd), 'idle'), fig('month', usd(c.month.total_usd), 'month')]),
      l ? line(mono(usd(l.usd)), ' of ', mono(usd(l.usd_per_day)), ' limit') : null,
      c.runs_today ? line(mono(usd(c.today.total_usd / c.runs_today)), ' a CI run today') : null,
      c.today.unpriced ? h('div', { class: 'stat-line warn' }, icon('warn'), h('span', null, mono(fmtNum(c.today.unpriced)), ' without a price')) : null],
    info: [estimate(c), facts([
      row('compute', `Machines on (${fmtNum(n.on)})`, mono(`${usd(n.compute_usd_per_hour)}/h`)),
      row('fixed', 'Disks, addresses, owned hardware', mono(`${usd(n.fixed_usd_per_hour)}/h`)),
      c.runs_today ? row('runs', 'CI runs today', mono(fmtNum(c.runs_today))) : null,
      l ? row('limit', 'Machines under the limit', mono(fmtNum(l.machines))) : null,
      l && l.no_price ? row('limit-price', 'of them, without a price', l.no_price.join(', ')) : null,
      l && l.not_recorded ? row('limit-hours', 'of them, hours not up to date', l.not_recorded.join(', ')) : null,
    ]), 'Idle: on, with no job running.', l ? 'The limit counts compute only, and starts again with the day. It holds back only what AgentSmith itself would start.' : null, sinceWords(c)].filter(Boolean),
  });
}

const stateWord = m => h('span', { class: 'nowrap' }, icon(m.on ? 'pass' : 'offline'), m.removed ? ' Removed' : m.on ? ' On' : ' Off');
const machineLink = m => (m.removed ? m.name : h('a', { href: `#/machines/${encodeURIComponent(m.id)}` }, m.name));
const panel = (title, tip, right, body) => h('section', { class: 'panel', 'data-scope': `panel:${title}` },
  h('div', { class: 'panel-head' }, h('h2', null, title), kit.infoTip(tip.filter(Boolean), { label: `About ${title.toLowerCase()}`, key: `costs:${title}` }), h('span', { class: 'spacer' }), right),
  h('div', { class: 'panel-body flush' }, body));

function machinesPanel(c, tag) {
  const total = { name: 'All', all: true, today: c.today, month: c.month };
  const rows = [total, ...[...c.machines].sort((a, b) => b.month.total_usd - a.month.total_usd)];
  const of = (m, k) => (!m.all && !m.price ? kit.dash() : money(m[k].total_usd));
  return panel('Cost by machine', [estimate(c),
    'Machine: compute while it is on. Total adds its disks, address and purchase price, on or off. All also has the disks attached to nothing.',
    'Off means its agent is silent. A machine shut down but not released at its cloud still bills.', sinceWords(c),
    c.no_agent.length ? `Not counted, no agent: ${c.no_agent.map(x => x.name).join(', ')}.` : null],
  [tag, kit.action({ label: 'Prices', href: PRICES_HREF, small: true })],
  [ui.table([
    { label: 'Machine', cell: m => (m.all ? h('strong', null, 'All') : machineLink(m)) },
    { label: 'State', cell: m => (m.all ? h('span', { class: 'nowrap' }, `${fmtNum(c.now.on)} on, ${fmtNum(c.now.off)} off`) : stateWord(m)) },
    { label: 'Per hour on', num: true, cell: m => (m.all ? mono(usd(c.now.compute_usd_per_hour)) : m.price && isNum(m.price.compute_usd_per_hour) ? mono(rate(m.price.compute_usd_per_hour)) : h('span', { class: 'muted' }, 'no price')) },
    { label: 'Hours on today', num: true, opt: true, cell: m => mono(fmtNum(m.today.on_hours, 1)) },
    { label: 'Idle today', num: true, cell: m => (m.today.unpriced && !m.all ? kit.dash() : money(m.today.idle_usd)) },
    { label: 'Today', num: true, cell: m => of(m, 'today') },
    { label: 'Month', num: true, cell: m => of(m, 'month') },
  ], rows, { rowKey: m => `cost:${m.all ? 'all' : m.id}`, rowClass: m => (m.all ? 'cap-fleet' : null) }),
  c.no_agent.length ? h('div', { class: 'cap-note muted small', 'data-scope': 'cost-no-agent' }, `${fmtNum(c.no_agent.length)} priced ${c.no_agent.length === 1 ? 'name has' : 'names have'} no agent: not counted`) : null]);
}

// The cloud bills each operation on these, beside the month.
const perOperation = d => /^standard\b/i.test(d.tier);

function storagePanel(c, tag) {
  const disks = (list, more) => list.flatMap(m => ((m.price && m.price.disks) || []).map((d, i) => ({ m, d, key: `${m.id || m.name}:${i}`, ...more })));
  const cost = (a, b) => b.d.usd_per_month - a.d.usd_per_month;
  const rows = [...disks(c.unattached, { loose: true }).sort(cost), ...disks(c.machines.filter(m => !m.removed)).sort(cost)];
  if (!rows.length) return null;
  const all = sum(rows, r => r.d.usd_per_month), off = sum(rows.filter(r => !r.loose && !r.m.on), r => r.d.usd_per_month), loose = sum(rows.filter(r => r.loose), r => r.d.usd_per_month);
  const part = (v, words) => (v > 0 ? [' · ', mono(usd(v)), ` ${words}`] : null);
  return panel('Storage', ['Disks bill whether their machine is on or off.', 'Not in list price: this tier also bills each disk operation.'],
    [tag, h('span', { class: 'muted small', 'data-scope': 'storage-sum' }, mono(usd(all)), ' a month', part(off, 'on machines that are off'), part(loose, 'attached to nothing'))],
    ui.table([
      { label: 'Machine', cell: r => (r.loose ? h('span', { class: 'flag warn' }, icon('warn'), ' attached to nothing') : machineLink(r.m)) },
      { label: 'State', cell: r => (r.loose ? kit.dash() : stateWord(r.m)) },
      { label: 'Disk', cell: r => (r.loose ? [r.m.name, r.d.name].filter(Boolean).join(' · ') : r.d.name || null) },
      { label: 'Size', num: true, cell: r => mono(`${fmtNum(r.d.size_gb)} GB`) },
      { label: 'Tier', cell: r => r.d.tier },
      { label: 'Month', num: true, cell: r => h('span', { class: 'nowrap' }, money(r.d.usd_per_month), perOperation(r.d) ? h('span', { class: 'muted small' }, ' + operations, not in list price') : null) },
    ], rows, { rowKey: r => `disk:${r.key}` }));
}

// The Overview's warning when the daily limit is reached, or null. A dismissal
// ends with the server's day.
export function costWarning(c) {
  const l = c && c.limit;
  if (!l || !l.reached) return null;
  return { key: 'cost-limit', sig: `limit:${c.day_start}`, kind: 'warn', what: 'Daily cost limit reached',
    meta: `${usd(l.usd)} of ${usd(l.usd_per_day)} today`, action: { label: 'View costs', href: '#/capacity', small: true } };
}

// Capacity's two tables, or [] when no price applies. c as for costTile.
export function costPanels(c, tag = () => null) {
  if (!c) return [h('div', { class: 'statusline', role: 'status' }, icon('warn'), h('span', null, 'Costs could not be read'))];
  return priced(c) ? [machinesPanel(c, tag()), storagePanel(c, tag())].filter(Boolean) : [];
}

// ---------------------------------------------------------------------------
// Settings.

const names = v => v.split(',').map(x => x.trim()).filter(Boolean);
let seq = 0;

// A labelled input. get() is its text, or for a number its value, undefined
// when empty; it throws on what is not a number.
function field(label, value, { number = false, whole = false, cls, ...attrs } = {}) {
  const id = `cost-f${++seq}`;
  const input = h('input', { id, type: number ? 'number' : 'text', class: cls || null, value: value ?? '', autocomplete: 'off', spellcheck: 'false', ...(number ? { min: '0', step: 'any' } : {}), ...attrs });
  return { input, el: h('div', { class: 'field' }, h('label', { for: id }, label), input),
    get() {
      const v = input.value.trim();
      if (!number) return v;
      if (input.validity && input.validity.badInput) { input.focus(); throw new Error(`${label}: enter a number.`); }
      if (whole && v !== '' && !Number.isInteger(Number(v))) { input.focus(); throw new Error(`${label}: enter a whole number.`); }
      return v === '' ? undefined : Number(v);
    } };
}
const removeButton = (what, onClick) => {
  const b = h('button', { class: 'btn ghost small', type: 'button', 'aria-label': `Remove ${what}` }, withIcon('trash-2', 'Remove'));
  b.addEventListener('click', onClick);
  return b;
};

function diskEditor(d, gone) {
  const f = { tier: field('Tier', d.tier, { placeholder: 'Premium P10' }), size: field('Size, GB', d.size_gb, { number: true, whole: true }),
    price: field('US$ a month', d.usd_per_month, { number: true }), name: field('Name', d.name) };
  const el = h('div', { class: 'cost-disk' }, Object.values(f).map(x => x.el), removeButton('this disk', () => gone(el)));
  return { el, first: f.tier.input, get: () => {
    const out = { tier: f.tier.get(), size_gb: f.size.get(), usd_per_month: f.price.get() };
    return f.name.get() ? { ...out, name: f.name.get() } : out;
  } };
}

const summaryWords = p => [p.unattached ? 'attached to nothing' : null, isNum(p.compute_usd_per_hour) ? `${rate(p.compute_usd_per_hour)}/h` : null,
  (p.disks || []).length ? `${p.disks.length} ${p.disks.length === 1 ? 'disk' : 'disks'}, ${usd(sum(p.disks, d => d.usd_per_month))}/month` : null].filter(Boolean).join(' · ');

function priceEditor(p, gone, open) {
  const f = { names: field(p.unattached ? 'Name' : 'Machines', (p.names || []).join(', '), { cls: 'mono', placeholder: p.unattached ? 'old disk' : 'build-1, build-2, ci-*' }) };
  if (!p.unattached) {
    f.compute = field('US$ an hour, on', p.compute_usd_per_hour, { number: true });
    f.address = field('Address, US$ a month', p.address_usd_per_month, { number: true });
    f.purchase = field('Bought for, US$', p.purchase_usd, { number: true });
    f.months = field('Lifetime, months', p.lifetime_months, { number: true, whole: true });
  }
  const disks = [], list = h('div', { class: 'cost-disks' });
  const add = h('button', { class: 'btn small', type: 'button' }, withIcon('plus', 'Add disk'));
  const addDisk = d => {
    const e = diskEditor(d, el => { disks.splice(disks.indexOf(e), 1); el.remove(); add.focus(); });
    disks.push(e);
    list.appendChild(e.el);
    return e;
  };
  (p.disks || []).forEach(addDisk);
  add.addEventListener('click', () => addDisk({}).first.focus());
  const el = h('details', { class: 'cost-row', open: open || null },
    h('summary', null, h('span', { class: 'mono' }, (p.names || []).join(', ') || 'New price'), h('span', { class: 'muted small' }, summaryWords(p))),
    f.names.el, h('div', { class: 'burst-nums' }, Object.entries(f).filter(([k]) => k !== 'names').map(([, x]) => x.el)),
    list, h('div', { class: 'row' }, add, removeButton('this price', () => gone(el))));
  return { el, first: f.names.input, get() {
    const out = { names: names(f.names.get()), disks: disks.map(d => d.get()) };
    if (p.unattached) return { ...out, unattached: true };
    return { ...out, compute_usd_per_hour: f.compute.get(), address_usd_per_month: f.address.get(), purchase_usd: f.purchase.get(), lifetime_months: f.months.get() };
  } };
}

// The Machine costs card. bill: the import of the cloud's bill, below the prices.
export function costCard(ctx, store, bill) {
  const msg = h('div', { class: 'msg', role: 'status', 'aria-live': 'polite', id: 'costs-said' });
  const say = (kind, text) => { msg.className = `msg ${kind}`; msg.textContent = text; };
  const list = h('div', { class: 'cost-rows' }), body = h('div', { class: 'panel-body' });
  let rows = [], limit;
  const add = (label, p) => {
    const b = h('button', { class: 'btn small', type: 'button' }, withIcon('plus', label));
    b.addEventListener('click', () => addRow(p, true).first.focus());
    return b;
  };
  function addRow(p, open) {
    const e = priceEditor(p, el => { rows = rows.filter(x => x !== e); el.remove(); addPrice.focus(); }, open);
    rows.push(e);
    list.appendChild(e.el);
    return e;
  }
  const addPrice = add('Add price', {}), addLoose = add('Add unattached disk', { unattached: true, disks: [{}] });
  const save = store.button(h('button', { class: 'btn', type: 'submit', id: 'costs-save' }, 'Save'));
  const limits = h('div', { class: 'burst-nums' });
  const fill = () => {
    rows = [];
    clear(list);
    (store.st.vm_prices || []).forEach(p => addRow(p, false));
    const l = store.st.vm_limit || { usd_per_day: 0 }, listed = ((store.st.scaler || {}).machines || []).length;
    limit = field('Daily limit, US$', l.usd_per_day || '', { number: true, placeholder: 'none' });
    clear(limits);
    limits.append(limit.el);
    if (l.usd_per_day && !listed) limits.append(h('div', { class: 'muted small', id: 'cost-limit-note' }, 'No machine is listed for automatic start and stop yet, so the limit counts nothing.'));
  };
  fill();
  const form = h('form', { novalidate: true }, list, h('div', { class: 'row' }, addPrice, addLoose), limits, h('div', { class: 'row' }, save, msg));
  form.addEventListener('submit', async e => {
    e.preventDefault();
    try {
      const patch = { vm_prices: rows.map(r => r.get()), vm_limit: { usd_per_day: limit.get() || 0 } };
      try {
        await store.costs(patch);
      } catch (err) {
        // Machines are started automatically, and this could let them cost more.
        if (err.code !== 'wrong_password') throw err;
        const done = await confirmPassword({ ctx, opener: save, confirmLabel: 'Save', detail: 'The daily limit goes up, or a machine counts for less or gets its first price.',
          why: 'Asked again so a signed-in browser alone cannot raise what automatically started machines may cost.',
          action: password => store.costs({ ...patch, password }) });
        if (!done) return;
      }
      fill();
      say('ok', 'Saved.');
    } catch (err) {
      say('err', err.message);
    }
  });
  body.append(form, bill);
  return h('section', { class: 'panel', id: 'costs' }, h('div', { class: 'panel-head' }, h('h2', null, 'Machine costs'), kit.infoTip([
    'Used for every cost on Overview and Capacity. Take the prices from your cloud\'s price list.',
    'Machines: names as shown on Machines, separated by commas. * is any text. An exact name beats a pattern.',
    'The limit counts today\'s compute, in the server\'s time zone, of the machines listed for automatic start and stop. It stops nothing.',
  ], { label: 'About machine costs', key: 'settings:costs' })), body);
}
