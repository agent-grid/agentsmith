// Add machine → Also create a runner, without a remembered token: ask for a
// short-lived fine-grained token for that one repo (SPEC §4). The server
// uses it once to mint the runner registration token and drops it, unless
// "Remember for next time" is ticked. No imports beyond dom.js, so the URL
// rule runs under Node in web/runnertoken_ui_test.go.
import { h } from './dom.js';

const OWNER_RE = /^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$/;

// tokenURL(repo): GitHub's new fine-grained token page, prefilled where
// GitHub supports it (name, description, owner, a 1-day expiry and
// Administration: write); GitHub ignores what it doesn't know. The repo
// itself is picked on that page.
export function tokenURL(repo) {
  const owner = String(repo || '').split('/')[0];
  const q = new URLSearchParams({
    name: 'Agent Smith runners',
    description: `Create runners on ${repo || 'one repo'}. Used once by Agent Smith.`,
    expires_in: '1',
    administration: 'write',
  });
  if (OWNER_RE.test(owner)) q.set('target_name', owner);
  return `https://github.com/settings/personal-access-tokens/new?${q}`;
}

// needsToken(st): true when no remembered token can create runners.
export function needsToken(st) {
  const reg = (((st || {}).github_app || {}).sources || {}).registration;
  return !reg || reg === 'none';
}

// runnerTokenBox({ onInput }) → { el, setRepo(repo), value(), remember(), clear() }
export function runnerTokenBox({ onInput } = {}) {
  const link = h('a', { href: tokenURL(''), target: '_blank', rel: 'noopener noreferrer' }, 'Create one on GitHub');
  const input = h('input', { id: 'jt-runner-token', type: 'password', class: 'mono', autocomplete: 'off', spellcheck: 'false', placeholder: 'github_pat_…', style: 'width:100%' });
  const remember = h('input', { type: 'checkbox', id: 'jt-remember' });
  input.addEventListener('input', () => onInput && onInput());
  const el = h('div', { class: 'runner-token', 'data-scope': 'am-runner-token' },
    h('p', { class: 'small' }, 'To create runners, add a token with Administration: write on this repo. ', link, '. Pick this repository on GitHub\'s page.'),
    h('div', { class: 'field', style: 'margin:0 0 6px' }, h('label', { for: 'jt-runner-token', class: 'vh' }, 'Token'), input),
    h('label', { class: 'row small', style: 'gap:6px' }, remember, 'Remember for next time'));
  return {
    el,
    setRepo(repo) { link.href = tokenURL(repo); },
    value: () => input.value.trim(),
    remember: () => remember.checked,
    clear() { input.value = ''; },
  };
}
