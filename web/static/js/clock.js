// Clock times in the viewer's own time zone. Every clock time the dashboard
// shows names its zone ("14:42 PST"), so a local time never reads as UTC;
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
let formats = null;

// The viewer's zone at t (summer and winter time differ): its short name,
// "PST", or its offset, "UTC−8", when it has none.
export function zoneName(t = Date.now()) {
  const d = new Date(t);
  if (Number.isNaN(d.getTime())) return '';
  try {
    formats = formats || LOCALES.map(l => new Intl.DateTimeFormat(l, { timeZoneName: 'short' }));
    for (const f of formats) {
      const p = f.formatToParts(d).find(x => x.type === 'timeZoneName');
      if (p && /^[A-Z]+$/.test(p.value)) return p.value;
    }
  } catch { /* no zone names: the offset */ }
  return offsetName(d);
}

function zoneWithOffset(t) {
  const name = zoneName(t), off = offsetName(new Date(t));
  return name === off ? name : `${name} (${off})`;
}

// A chart's one line about its times: "Times in PST (UTC−8)", or both zones
// when the clocks change between from and to.
export function zoneCaption(from = Date.now(), to = from) {
  const a = zoneWithOffset(from), b = zoneWithOffset(to);
  return a === b ? `Times in ${b}` : `Times in ${a}, then ${b}`;
}

const valid = t => t !== null && t !== undefined && t !== '' && !Number.isNaN(new Date(t).getTime());

// "14:42", without the zone: only for a chart's ticks and the first end of a
// range that names the zone at its other end.
export function bareTime(t) {
  return valid(t) ? new Date(t).toLocaleTimeString('en-GB', HM) : '';
}

// "14:42 PST"; '' without a time.
export function clock(t) {
  return valid(t) ? `${bareTime(t)} ${zoneName(t)}` : '';
}

// "14:42–14:47 PST".
export function clockRange(from, to) {
  return `${bareTime(from)}\u2013${clock(to)}`;
}

// "02 Dec, 14:42 PST": the day in two digits, so table cells line up.
export function stamp(t, day = '2-digit') {
  return valid(t) ? `${new Date(t).toLocaleString('en-GB', { month: 'short', day, ...HM })} ${zoneName(t)}` : '';
}

// "14:42 PST" today, else "2 Dec, 14:42 PST".
export function clockOrStamp(t, now = Date.now()) {
  if (!valid(t)) return '';
  return new Date(now).toDateString() === new Date(t).toDateString() ? clock(t) : stamp(t, 'numeric');
}
