// The operator's own GitHub App as the polling credential (SPEC.md §4.1.1):
// which credential is in use, and the warning while its token can't be
// renewed or isn't used. src is Settings.github_token_source or GitHubStatus.token_source.
import { h } from './dom.js';
import { icon } from './status.js';
import * as kit from './kit/index.js';
import { CONNECT_HREF } from './ghstate.js';
import { clock } from './clock.js';

// Why renewing fails, by code (api.TokenErr*).
const WHY = {
  failed: 'The token source answered with an error',
  timeout: 'The token source did not answer in time',
  unreachable: 'The token URL could not be reached',
  bad_answer: 'The token source gave an answer in another form than expected',
  expired: 'The token source gave a token that has expired',
  refused: 'GitHub did not accept the token',
  no_credential: 'No credential is stored for the token URL',
  not_installed: 'Its token reads none of them',
  restart_needed: 'The token source was changed on the server',
};

// What is wrong, when it is not the renewal.
const TITLE = {
  not_installed: 'GitHub App is not installed on the watched repositories',
  restart_needed: 'Restart the server to use the new token source',
};

// What polls, in words, by GitHubStatus.source.
export const CREDENTIAL_WORD = { app_token: 'GitHub App token', app: 'connected GitHub account', poll_token: 'stored token' };

// tokenWords(src): { kind, title, detail } of the source, null without one.
// kind: pass (in use), warn (failing; the login covers it), fail (failing and
// nothing polls once it has expired) or queued (the first token is not here).
export function tokenWords(src) {
  if (!src) return null;
  const login = CREDENTIAL_WORD[src.fallback];
  if (!src.error) {
    if (!src.in_use) return { kind: 'queued', title: 'Getting the first GitHub App token', detail: '' };
    return { kind: 'pass', title: 'Syncing with a GitHub App token',
      detail: `Renews at ${clock(src.renews_at)}, expires at ${clock(src.expires_at)}.${login ? ` The ${login} takes over if it can't be renewed.` : ''}` };
  }
  const why = `${WHY[src.error] || 'Unknown reason'}, since ${clock(src.failing_since)}.`;
  const next = src.next_attempt_at ? ` Next try ${clock(src.next_attempt_at)}.` : '';
  const title = TITLE[src.error] || 'GitHub App token can\'t be renewed';
  const until = { not_installed: 'until it is', restart_needed: 'until then' }[src.error] || 'until it works again';
  if (src.in_use) {
    return { kind: login ? 'warn' : 'fail', title,
      detail: `${why} The current token works until ${clock(src.expires_at)}; then ${login ? `the ${login} takes over` : 'sync stops, because no GitHub login is connected'}.${next}` };
  }
  return login
    ? { kind: 'warn', title, detail: `${why} AgentSmith syncs with the ${login} ${until}.${next}` }
    : { kind: 'fail', title, detail: `${why} Sync has stopped, because no GitHub login is connected.${next}` };
}

// canTryAgain: asking the source again can help. A server that still runs with
// the old source does not ask it.
export const canTryAgain = src => !!src.error && src.error !== 'restart_needed';

// The Overview warning: a row while a login covers the token, null otherwise.
// Dismissed, it comes back when the reason or what covers it changes.
export function tokenWarning(g) {
  const src = g.token_source;
  if (!src || !src.error || !g.configured) return null;
  const w = tokenWords(src);
  return { kind: w.kind, what: w.title, key: 'github-token-source', sig: `${w.kind}:${src.error}:${src.in_use}`, info: w.detail,
    meta: src.in_use ? `Works until ${clock(src.expires_at)}` : `Syncing with the ${CREDENTIAL_WORD[src.fallback]}`,
    action: { label: 'GitHub settings', href: CONNECT_HREF, small: true } };
}

// The Overview banner while nothing polls, instead of "GitHub disconnected".
export function tokenBanner(src) {
  const w = tokenWords(src);
  return h('div', { class: 'statusline', role: 'status', 'data-scope': 'github-token-source' },
    icon(w.kind), h('span', { class: 'statusline-text' }, h('strong', null, w.title), w.detail ? ` · ${w.detail}` : ''),
    kit.action({ label: 'GitHub settings', href: CONNECT_HREF, small: true }));
}
