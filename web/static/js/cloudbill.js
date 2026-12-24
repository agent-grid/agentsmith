// What the cloud billed (SPEC.md §3.9): the table on Capacity and the import
// in Settings. The export is read in this browser, and only the day, service,
// region and amount of each line leave it: no subscription, resource group or
// resource name ever reaches the server.
import { h, isNum } from './dom.js';
import * as kit from './kit/index.js';
import * as ui from './ui.js';
import { mono } from './cardparts.js';
import { api } from './api.js';
import { usd } from './costs.js';

// Column names, without case, spaces or punctuation; the first that is there
// wins.
const COLUMNS = {
  day: ['usagedate', 'date', 'usagedatetime'],
  service: ['servicename', 'metercategory', 'service'],
  region: ['resourcelocation', 'resourcelocationname', 'resourceregion', 'region', 'location'],
  dollars: ['costusd', 'costinusd', 'pretaxcostusd'],
  amount: ['cost', 'pretaxcost', 'costinbillingcurrency'],
  currency: ['currency', 'billingcurrency', 'billingcurrencycode'],
};

// The records of a CSV text, as lists of cells.
export function parseCSV(text) {
  const out = [];
  let row = [], cell = '', quoted = false;
  const endRow = () => { row.push(cell); cell = ''; if (row.some(c => c.trim())) out.push(row); row = []; };
  for (let i = 0; i < text.length; i++) {
    const c = text[i];
    if (quoted) {
      if (c !== '"') cell += c;
      else if (text[i + 1] === '"') { cell += c; i++; } else quoted = false;
    } else if (c === '"') quoted = true;
    else if (c === ',') { row.push(cell); cell = ''; }
    else if (c === '\n') endRow();
    else if (c !== '\r' && c !== '\ufeff') cell += c;
  }
  if (quoted) throw new Error('The file ends inside a quoted cell. Is it complete?');
  endRow();
  return out;
}

// 2026-05-10, 2026-05-10T00:00:00Z, 20260510 or Azure's 05/10/2026 as
// 2026-05-10; null for anything else, and for a day no calendar has.
function dayOf(v) {
  const iso = /^(\d{4})-?(\d{2})-?(\d{2})(?:$|[T ])/.exec(v), us = /^(\d{1,2})\/(\d{1,2})\/(\d{4})(?:$| )/.exec(v);
  if (!iso && !us) return null;
  const [y, m, d] = iso ? iso.slice(1) : [us[3], us[1].padStart(2, '0'), us[2].padStart(2, '0')];
  const day = `${y}-${m}-${d}`, at = new Date(`${day}T00:00:00Z`);
  return !Number.isNaN(at.getTime()) && at.toISOString().startsWith(day) ? day : null;
}

// The rows to send: the amounts per day, service and region.
export function billRows(text) {
  const [head, ...lines] = parseCSV(text);
  if (!head || !lines.length) throw new Error('The file has no rows.');
  const names = head.map(c => c.toLowerCase().replace(/[^a-z]/g, ''));
  const col = Object.fromEntries(Object.entries(COLUMNS).map(([k, list]) => [k, list.map(n => names.indexOf(n)).find(i => i >= 0) ?? -1]));
  const cost = col.dollars >= 0 ? col.dollars : col.amount;
  const missing = [[col.day, 'Date'], [col.service, 'ServiceName'], [col.region, 'ResourceLocation'], [cost, 'CostUSD']].filter(([i]) => i < 0).map(([, n]) => n);
  if (missing.length) throw new Error(`Missing: ${missing.join(', ')}.`);
  if (col.dollars < 0 && col.currency < 0) throw new Error('Missing: CostUSD, or Currency beside Cost.');
  const sums = new Map();
  lines.forEach((r, i) => {
    const at = k => (r[k] || '').trim(), bad = what => new Error(`Row ${i + 2}: ${what}.`);
    const day = dayOf(at(col.day)), amount = at(cost);
    if (!day) throw bad('the date can\'t be read, use 2026-05-10 or 05/10/2026 (month first)');
    if (amount === '' || !Number.isFinite(Number(amount))) throw bad('the cost is not a number');
    if (col.dollars < 0 && at(col.currency).toUpperCase() !== 'USD') throw bad('the currency is not USD');
    const row = { day, service: at(col.service) || 'Unassigned', region: at(col.region).toLowerCase() || 'unassigned', usd: 0 };
    const key = JSON.stringify([row.day, row.service, row.region]);
    if (!sums.has(key)) sums.set(key, row);
    sums.get(key).usd += Number(amount);
  });
  return [...sums.values()];
}

const utc = (v, opts) => new Date(`${v}T00:00:00Z`).toLocaleDateString('en-GB', { ...opts, timeZone: 'UTC' });
const dayWord = d => utc(d, { day: 'numeric', month: 'short' });

// Capacity's Cloud bill, or null before the first import.
export function billPanel(b, tag = null) {
  if (!b || !b.days.length) return null;
  const parts = (what, list) => h('div', { class: 'cap-note small', 'data-scope': `bill-${what}` },
    list.map((p, i) => [i ? ' · ' : null, h('span', { class: 'nowrap' }, `${p.name} `, mono(usd(p.usd)))]));
  return h('section', { class: 'panel', 'data-scope': 'panel:Cloud bill' },
    h('div', { class: 'panel-head' }, h('h2', null, 'Cloud bill'), kit.infoTip([
      'What the cloud billed, from the cost export imported in Settings. Days are UTC.',
      'Not final: imported on that day or the next, before the cloud had reported all of it. Import it again later.',
      'Estimate: compute, disks and addresses at the prices in Settings, without owned hardware. Traffic is in the bill only.',
    ], { label: 'About cloud bill', key: 'costs:Cloud bill' }), h('span', { class: 'spacer' }), tag,
    h('span', { class: 'muted small', 'data-scope': 'bill-sum' }, mono(usd(b.month_usd)), ` in ${utc(`${b.month}-01`, { month: 'long' })} · `, mono(usd(b.year_usd)), ` in ${b.month.slice(0, 4)}`)),
    h('div', { class: 'panel-body flush' }, parts('services', b.services), parts('regions', b.regions),
      ui.table([
        { label: 'Day', cell: d => dayWord(d.day) },
        { label: 'Billed', num: true, cell: d => [mono(usd(d.usd)), d.provisional ? h('span', { class: 'muted small nowrap' }, ' not final') : null] },
        { label: 'Estimate', num: true, cell: d => [isNum(d.estimate_usd) ? mono(usd(d.estimate_usd)) : kit.dash(),
          d.unpriced ? h('span', { class: 'muted small nowrap' }, ` + ${d.unpriced} without a price`) : null] },
      ], b.days, { rowKey: d => `bill:${d.day}` })));
}

// The import in Settings: a file, and what came of it.
export function billImport() {
  const input = h('input', { id: 'bill-file', type: 'file', accept: '.csv,text/csv' });
  const msg = h('div', { class: 'msg', role: 'status', 'aria-live': 'polite', id: 'bill-said' });
  const say = (kind, text) => { msg.className = `msg ${kind}`; msg.textContent = text; };
  input.addEventListener('change', async () => {
    const file = input.files && input.files[0];
    if (!file) return;
    input.disabled = true;
    say('', 'Importing…');
    try {
      const rows = billRows(await file.text());
      const saved = await api.saveCloudCosts(rows);
      const days = rows.map(r => r.day).sort(), n = new Set(days).size;
      say('ok', `Imported ${n} ${n === 1 ? 'day' : 'days'}, ${dayWord(days[0])} to ${dayWord(days[days.length - 1])}: ${usd(rows.reduce((a, r) => a + r.usd, 0))}.${saved.days.some(d => d.provisional && days.includes(d.day)) ? ' The newest days are not final.' : ''}`);
    } catch (err) {
      say('err', err.message);
    }
    input.disabled = false;
    input.value = ''; // the same file can be chosen again
  });
  return h('div', { class: 'cost-bill' }, h('div', { class: 'field' }, h('label', { for: 'bill-file' }, 'Cloud bill, cost export (CSV)'), input,
    h('div', { class: 'muted small' }, 'Replaces the days in the file. A day must be in one file only.')), msg);
}
