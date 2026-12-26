// Clock times in the viewer's own time zone. Every clock time the dashboard
// shows names its zone ("14:42 PT"), so a local time never reads as UTC;
// charts keep bare tick labels and say the zone once (zoneCaption). UTC-day
// views (queuetrend.js, capacity_demand.js) say UTC themselves.

const HM = { hour: '2-digit', minute: '2-digit', hour12: false };

// The zone's offset at t: "UTC−8", "UTC+5:30", "UTC".
function offsetName(d) {
  const min = -d.getTimezoneOffset();
  if (!min) return 'UTC';
  const abs = Math.abs(min), rest = abs % 60;
  return `UTC${min < 0 ? '\u2212' : '+'}${Math.floor(abs / 60)}${rest ? `:${String(rest).padStart(2, '0')}` : ''}`;
}

// Which short names a browser knows depends on the locale: "PST" in en-US,
// "CET" in en-GB, "AEDT" in en-AU; the others read "GMT+1".
const LOCALES = ['en-US', 'en-GB', 'en-AU'];
const formats = {};

// The browser's all-caps name of its zone at d, or '' when it has none.
// style: 'short' ("PST", "PDT") or 'shortGeneric' ("PT"; an older browser
// throws RangeError for it, and many zones only have "Germany Time").
function browserName(d, style) {
  try {
    formats[style] = formats[style] || LOCALES.map(l => new Intl.DateTimeFormat(l, { timeZoneName: style }));
    for (const f of formats[style]) {
      const p = f.formatToParts(d).find(x => x.type === 'timeZoneName');
      if (p && /^[A-Z]{1,5}$/.test(p.value)) return p.value;
    }
  } catch { /* no such names */ }
  return '';
}

// The generic names no other zone goes by. Not every one is safe: Adelaide's
// is "ACT", which reads as Canberra, and Berlin's is its winter name, CET.
const GENERIC = new Set(['PT', 'MT', 'CT', 'ET', 'AKT', 'HT']);

// Whether the clock shows d's time twice: the hour the clocks go back over.
const repeated = d => [-1, 1].some(h => new Date(d.getTime() + h * 3600e3).getTimezoneOffset() === d.getTimezoneOffset() + h * 60);

// The viewer's zone at t: its short name, or its offset, "UTC−8", when it has
// none. Where the browser has a GENERIC name, that one: a zone that stopped
// changing its clocks can read "PDT" in December. In a repeated hour the short
// name stays, since only PDT or PST tells the two apart.
export function zoneName(t = Date.now()) {
  const d = new Date(t);
  if (Number.isNaN(d.getTime())) return '';
  const generic = repeated(d) ? '' : browserName(d, 'shortGeneric');
  return (GENERIC.has(generic) && generic) || browserName(d, 'short') || offsetName(d);
}

function zoneWithOffset(t) {
  const name = zoneName(t), off = offsetName(new Date(t));
  return name === off ? name : `${name} (${off})`;
}

// A chart's one line about its times: "Times in PT (UTC−8)", or both zones
// when the clocks change between from and to.
export function zoneCaption(from = Date.now(), to = from) {
  const a = zoneWithOffset(from), b = zoneWithOffset(to);
  return a === b ? `Times in ${b}` : `Times in ${a}, then ${b}`;
}

const valid = t => t !== null && t !== undefined && t !== '' && !Number.isNaN(new Date(t).getTime());

// "14:42", without the zone: only for a chart's ticks and the first end of a
// range that names the zone at its other end.
export function bareTime(t, seconds = false) {
  return valid(t) ? new Date(t).toLocaleTimeString('en-GB', seconds ? { ...HM, second: '2-digit' } : HM) : '';
}

// "14:42 PT"; '' without a time.
export function clock(t) {
  return valid(t) ? `${bareTime(t)} ${zoneName(t)}` : '';
}

// "14:42–14:47 PT".
export function clockRange(from, to) {
  return `${bareTime(from)}\u2013${clock(to)}`;
}

// "02 Dec, 14:42 PT": the day in two digits, so table cells line up.
export function stamp(t, day = '2-digit', seconds = false) {
  const opts = { month: 'short', day, ...HM, second: seconds ? '2-digit' : undefined };
  return valid(t) ? `${new Date(t).toLocaleString('en-GB', opts)} ${zoneName(t)}` : '';
}

// Use the chart's zone, naming both offsets across a clock change. Include
// seconds when a boundary would otherwise name a different instant.
export function timeSlot(from, to) {
  const a = new Date(from), b = new Date(to);
  const date = { month: 'short', day: 'numeric' };
  if (a.getFullYear() !== b.getFullYear() || a.getFullYear() !== new Date().getFullYear()) date.year = 'numeric';
  const seconds = !!(a.getSeconds() || b.getSeconds());
  const changes = a.getTimezoneOffset() !== b.getTimezoneOffset();
  const start = `${a.toLocaleDateString('en-GB', date)} ${bareTime(a, seconds)}`;
  const end = a.toDateString() === b.toDateString() ? '' : b.toLocaleDateString('en-GB', date) + ' ';
  return `${start}${changes ? ' ' + zoneWithOffset(a) : ''} to ${end}${bareTime(b, seconds)} ${changes ? zoneWithOffset(b) : zoneName(b)}`;
}

// "92 last read 14:42 PT": of a count, the jobs an earlier sync read
// (EarlierRead, SPEC.md §3.1), beside it as a note; '' with none.
export const lastRead = e => (e && e.jobs ? `${e.jobs} last read ${clockOrStamp(e.read_at)}` : '');

// "14:42 PT" today, else "2 Dec, 14:42 PT".
export function clockOrStamp(t, now = Date.now()) {
  if (!valid(t)) return '';
  return new Date(now).toDateString() === new Date(t).toDateString() ? clock(t) : stamp(t, 'numeric');
}
