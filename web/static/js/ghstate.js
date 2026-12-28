// Which view the Settings → GitHub card shows, from Settings alone (SPEC §7).
// No imports, so the rule runs under Node in web/settings_ui_test.go.
//
//   demo       server run --demo: Connect GitHub is disabled
//   connected  a GitHub App connection: account, repo picker, Disconnect
//   reconnect  the app connection needs a reconnect
//   apptoken   nothing connected, but a GitHub App token source is configured (SPEC §4.1.1)
//   token      no app connection, but a poll token is set ("Connected with a token")
//   connect    an app is configured and nothing is connected: one Connect GitHub button
//   setup      no app and no token: Connect GitHub opens the "Set up GitHub" step
export function cardState(st) {
  const s = st || {};
  const app = s.github_app || { state: 'not_configured' };
  if (app.state === 'demo_disabled') return 'demo';
  if (app.state === 'connected') return 'connected';
  if (app.state === 'reconnect_needed') return 'reconnect';
  if (s.github_token_set) return 'token';
  if (s.github_token_source) return 'apptoken';
  if (app.state === 'not_configured') return 'setup';
  return 'connect';
}

// True when an app is configured, so the device flow can start.
export function appConfigured(st) {
  const app = (st && st.github_app) || { state: 'not_configured' };
  return app.state !== 'not_configured' && app.state !== 'demo_disabled';
}

// True when a device flow this session started may be pending: an app is
// configured, a pasted Client ID (candidate) is waiting, or a connection is
// active with a saved own app (Connect with this app can start a flow while
// connected, and the server shows that flow to the session that started it).
// The card then asks the server and shows the code or the confirm step again;
// with no flow it keeps the view it already painted.
export function shouldResume(st) {
  const view = cardState(st);
  if (view === 'demo') return false;
  const app = (st && st.github_app) || {};
  if (view === 'connected') return !!app.candidate;
  return appConfigured(st) || !!app.candidate;
}

// The token state's GitHub action: connect the configured app, or set one up.
// The poll token keeps working until a connection is confirmed.
export function tokenAction(st) {
  return appConfigured(st) ? 'Connect GitHub' : 'Set up GitHub';
}

// True when jobs can be read from GitHub: an app connection, a poll token or
// a GitHub App token source (one that fails has its own warning).
export function githubReady(st) {
  const s = st || {};
  return !!s.github_token_set || !!s.github_token_source || (!!s.github_app && s.github_app.state === 'connected');
}

// The links other pages use to reach the one Connect GitHub button.
export const CONNECT_HREF = '#/settings?connect=1';
export const WATCH_HREF = '#/settings?watch=1';
export const ADD_MACHINE_HREF = '#/machines?add=1';

// Set up GitHub (SPEC §4.1): the prefilled app registration link and the
// shapes the dashboard accepts. The server checks the Client ID again.
const PROJECT_URL = 'https://github.com/agent-grid/agentsmith';
export const CLIENT_ID_RE = /^Iv[0-9A-Za-z.]{1,64}$/;
export const ORG_RE = /^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$/;

// createURL(name, org): the github.com registration link, prefilled: a
// private app with Actions, Administration and Metadata read, and no
// webhook, callback or setup URL. '' when org is not an organization login.
export function createURL(name, org) {
  if (org && !ORG_RE.test(org)) return '';
  const base = org ? `https://github.com/organizations/${encodeURIComponent(org)}/settings/apps/new` : 'https://github.com/settings/apps/new';
  const q = new URLSearchParams({ name, url: PROJECT_URL, public: 'false', actions: 'read', administration: 'read', metadata: 'read' });
  return `${base}?${q}`;
}
