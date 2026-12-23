// Settings → GitHub card: how often AgentSmith syncs and how many GitHub
// requests an hour it may send (SPEC.md §3.1 "Own request budget"). What is
// in effect can differ from what is typed; the line under each field says so.
import { h, fmtNum } from './dom.js';

const INTERVAL = [30, 3600];
const REQUESTS = [60, 5000];

// The two fields as a patch, or an error to show. An empty request field is
// the default (0).
export function syncPatch(interval, requests) {
  const whole = s => (/^\d+$/.test(s.trim()) ? Number(s.trim()) : NaN);
  const i = whole(interval), r = requests.trim() === '' ? 0 : whole(requests);
  if (!(i >= INTERVAL[0] && i <= INTERVAL[1])) return { error: `Sync interval must be ${INTERVAL[0]} to ${fmtNum(INTERVAL[1])} seconds.`, field: 'interval' };
  if (r !== 0 && !(r >= REQUESTS[0] && r <= REQUESTS[1])) return { error: `Requests per hour must be ${REQUESTS[0]} to ${fmtNum(REQUESTS[1])}, or empty for the default.`, field: 'requests' };
  return { patch: { poll_interval_s: i, github_requests_per_hour: r } };
}

export function intervalHelp(st) {
  const g = st.github_sync;
  if (!g || !g.user_login) return 'A busy cycle waits longer, to stay under the request limit.';
  const raised = st.poll_interval_s < g.poll_interval_s ? ` In effect: ${g.poll_interval_s} seconds.` : '';
  return `At least ${g.min_poll_interval_s} seconds while AgentSmith signs in as a GitHub user.${raised}`;
}

export function requestsHelp(st) {
  const g = st.github_sync;
  if (!g) return '';
  const own = `Empty: the default, ${fmtNum(g.default_requests_per_hour)}.`;
  return g.user_login ? `${own} The GitHub user's hourly limit is shared with every other tool using the account.` : own;
}

// The form. store is the page's settings store (settingsstore.js).
export function syncForm(store) {
  const st = store.st;
  const interval = h('input', { id: 'sync-interval', type: 'text', inputmode: 'numeric', class: 'mono', autocomplete: 'off', 'aria-describedby': 'sync-interval-help' });
  const requests = h('input', { id: 'sync-requests', type: 'text', inputmode: 'numeric', class: 'mono', autocomplete: 'off', 'aria-describedby': 'sync-requests-help' });
  const intervalNote = h('div', { class: 'help', id: 'sync-interval-help' });
  const requestsNote = h('div', { class: 'help', id: 'sync-requests-help' });
  const msg = h('div', { class: 'msg', role: 'status', 'aria-live': 'polite' });
  const say = (kind, text) => { msg.className = `msg ${kind}`; msg.textContent = text; };
  const paint = () => {
    interval.value = String(st.poll_interval_s);
    requests.value = st.github_requests_per_hour ? String(st.github_requests_per_hour) : '';
    if (st.github_sync) requests.placeholder = String(st.github_sync.default_requests_per_hour);
    intervalNote.textContent = intervalHelp(st);
    requestsNote.textContent = requestsHelp(st);
  };
  paint();
  const save = store.button(h('button', { class: 'btn', type: 'submit' }, 'Save'));
  const form = h('form', { class: 'sync-form', novalidate: true, 'data-scope': 'sync-settings' },
    h('div', { class: 'field' }, h('label', { for: 'sync-interval' }, 'Sync interval, seconds'), interval, intervalNote),
    h('div', { class: 'field' }, h('label', { for: 'sync-requests' }, 'GitHub requests per hour'), requests, requestsNote),
    h('div', { class: 'row' }, save, msg));
  form.addEventListener('submit', async e => {
    e.preventDefault();
    const { patch, error, field } = syncPatch(interval.value, requests.value);
    interval.setAttribute('aria-invalid', String(field === 'interval'));
    requests.setAttribute('aria-invalid', String(field === 'requests'));
    if (error) {
      say('err', error);
      (field === 'interval' ? interval : requests).focus();
      return;
    }
    say('', 'Saving…');
    try {
      await store.sync(patch);
      paint();
      say('ok', 'Saved. The next sync uses it.');
    } catch (err) {
      say('err', err.message);
    }
  });
  return form;
}
