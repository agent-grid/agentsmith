import {
  h, div, actions, row, section, panel, api, button, submit, form, field, secretField,
  muted, mono, date, tag, dialog, confirmAction, copyBox, alert, empty,
  status, icon, validVersion, uncertain, sessionEnded, rememberFocus,
} from './ui.js';

const direct = new Map([['google', 'Google'], ['github', 'GitHub']]);

// Discovery selects a complete flow. Never infer the mode from a session,
// callback parameter or a failed request, or use response data as a URL.
export async function authMode(signal, account) {
  const info = await api('auth/providers', 'GET', {}, signal).catch(() => null);
  const keys = info?.providers;
  if (!Array.isArray(keys) || Object.keys(info).length !== 1) return null;
  if (account !== undefined) {
    const linked = account?.providers;
    if (!Array.isArray(linked) || !linked.length || new Set(linked).size !== linked.length ||
        !linked.every(key => keys.includes(key))) return null;
  }
  if (keys.length === 1 && keys[0] === 'agentgrid') return 'agentgrid';
  if (keys.length === direct.size && [...direct.keys()].every(key => keys.includes(key))) return 'direct';
  return null;
}

function identityLink(provider, intent, label, ctx) {
  const a = h('a', { class: provider === 'agentgrid' ? 'button primary' : 'button',
    onclick: () => ctx?.remember() }, label, icon('arrow-right'));
  a.href = '/auth/' + provider + '/start?intent=' + intent;
  return a;
}

function recovery(done) {
  const input = secretField();
  const action = submit('Recover account');
  const error = div('problem');
  async function check() {
    error.replaceChildren();
    try {
      await api('account');
      if (input.isConnected) done(true);
    } catch (failure) {
      if (sessionEnded(failure)) {
        error.replaceChildren(alert('Recovery failed. The code may have been used. Check your sign-in methods before using another code.'));
        action.disabled = false;
      } else {
        error.replaceChildren(alert('Could not verify the recovery result.', button('Check sign-in', check)));
      }
    }
  }
  return form(async () => {
    if (action.disabled) return;
    action.disabled = true;
    error.replaceChildren();
    try {
      await api('recovery', 'POST', { code: input.value.trim() });
      if (input.isConnected) done();
    } catch (failure) {
      input.value = '';
      if (uncertain(failure)) return check();
      error.replaceChildren(alert('Recovery failed. Check your connection and use an unused recovery code.'));
      action.disabled = false;
    }
  }, field('Recovery code', input, 'Each code works once. Recovery ends all existing sessions.'), action, error);
}

export function authUnavailable(brand, retry, signout, problem) {
  return h('main', { class: 'center' }, div('login stack', brand,
    h('h1', { tabindex: '-1' }, 'Sign-in options unavailable'),
    h('p', { role: 'alert', class: 'muted' }, 'Cloud couldn’t verify the sign-in settings. Try again in a moment.'),
    button('Retry', retry, 'primary', 'refresh-cw'),
    signout && button('Sign out', signout), problem));
}

export function login(brand, mode, message, done) {
  const shared = mode === 'agentgrid';
  return h('main', { class: 'center' }, div('login stack', brand,
    h('h1', { tabindex: '-1' }, 'Sign in to your dashboard'),
    muted('Your first sign-in creates a private workspace for your devices and team.'),
    message && h('p', { role: 'status', class: 'login-message' }, message),
    shared && identityLink('agentgrid', 'login', 'Continue with AgentGrid'),
    shared && div('login-notes',
      div('', icon('log-in'), muted('AgentGrid handles account recovery. Signing in grants no access to your desktop or repositories.')),
      div('', icon('server'), muted('Free includes 3 devices per account, with no trial required. AgentGrid Pro includes 25.')),
      div('', icon('folder-git-2'), muted('To see Actions jobs, connect the read-only GitHub App separately after sign-in.'))),
    mode === 'direct' && [
      [...direct].map(([key, name]) => identityLink(key, 'login', 'Continue with ' + name)),
      muted('Google shares your account ID and email. We keep the ID and discard the email. GitHub sign-in grants no repository access.'),
      h('details', {}, h('summary', {}, 'Use a recovery code'), recovery(done)),
    ]));
}

export function reauth(ctx) {
  const shared = ctx.authMode === 'agentgrid';
  dialog('Verify your identity',
    shared ? 'Sign in again and confirm your identity in AgentGrid. Use the same account you used for Cloud.' :
      'Sign in again with a linked account.',
    muted(ctx.page === 'setup' ?
      'Keep the terminal open. When you return, enter the pairing code again to check its status or withdraw approval. If pairing finished, check Devices.' :
      'When you return, repeat the action to confirm it.'),
    shared && identityLink('agentgrid', 'reauth', 'Verify with AgentGrid', ctx),
    ctx.authMode === 'direct' && ctx.account.providers.map(key =>
      identityLink(key, 'reauth', 'Verify with ' + direct.get(key), ctx)));
}

function identities(ctx) {
  const keys = ctx.account.providers;
  // A link can sit on the screen longer than the verification window.
  // Check again before navigating to the provider's start endpoint.
  function linkAccount(key) {
    ctx.mutate('GET', 'account', {}, account => {
      if (account.id !== ctx.account.id) return ctx.reload('Your account changed.');
      if (account.fresh !== true) return reauth(ctx);
      ctx.remember();
      location.assign('/auth/' + key + '/start?intent=link');
    });
  }
  return section('Sign-in methods',
    [...direct].map(([key, name]) => {
      if (!keys.includes(key)) {
        return row(name, 'Available for sign-in', button('Link ' + name, () => linkAccount(key)));
      }
      return row(name, keys.length === 1 ? 'Only sign-in method' : 'Linked',
        keys.length > 1 && button('Unlink ' + name, () => ctx.fresh(() =>
          confirmAction('Unlink ' + name, 'This ends other sessions and disables sign-in through this provider.',
            () => ctx.mutate('DELETE', 'identities/' + key, {}, name + ' unlinked.')))));
    }),
    panel(muted('Signing in with GitHub is separate from granting read access to Actions.')));
}

function recoveryCodes(ctx) {
  const generate = () => ctx.mutate('POST', 'recovery/codes', {}, ({ codes }) => {
    dialog('Save your recovery codes',
      'Keep these single-use codes in your password manager. They will disappear when you close this window.',
      copyBox(codes.join('\n'), 'Copy codes'),
      button('I’ve saved my codes', () => ctx.reload('Recovery codes updated.'), 'primary'));
  });
  return section('Recovery codes', row('Keep a backup way in',
    'Use a code if you lose access to your sign-in methods.',
    button('Generate codes', () => ctx.fresh(() => confirmAction('Generate codes',
      'This invalidates all previous recovery codes. Have a secure place ready to store the new set.', generate)))));
}

// The same-origin plan API supplies the configured issuer. Comparing the
// original string with origin + path excludes userinfo, query, fragment
// and noncanonical forms that the URL parser would silently normalize.
function planURL(data) {
  const path = data.plan === 'free' ? '/pricing' : '/account/billing';
  try {
    const url = new URL(data.upgrade_url);
    if (url.protocol !== 'https:' || url.port === '0') return '';
    const expected = url.origin + path;
    return data.upgrade_url === expected ? expected : '';
  } catch {
    return '';
  }
}

function validPlan(data) {
  return (data?.plan === 'free' || data?.plan === 'pro') &&
    data.limit === (data.plan === 'free' ? 3 : 25) &&
    Number.isSafeInteger(data.used) && data.used >= 0 &&
    typeof data.verified === 'boolean' && (data.verified || data.plan === 'free') &&
    typeof data.upgrade_url === 'string';
}

// Keep this independent of fleet refreshes. A failed plan check must never
// hide existing devices or replace an in-progress pairing form.
export function planPanel(ctx) {
  const { signal } = ctx.controller;
  const shared = ctx.authMode === 'agentgrid';
  const info = h('div', { class: 'grow', role: 'status' }, 'Checking your plan…');
  const refresh = button('Refresh plan', () => check(true), '', 'refresh-cw');
  const action = h('a', { target: '_blank', rel: 'noopener noreferrer',
    hidden: true, onclick: () => { returning = true; } });
  const panel = h('section', { class: 'panel plan', 'aria-label': 'Your plan' },
    div('item', info, actions(action, refresh)));
  let returning = false;
  let request = 0;

  function pairing(reason) {
    ctx.pairReason = reason;
    ctx.canPair = !reason;
    ctx.updateLookup?.();
    ctx.updateReview?.();
    if (ctx.canPair) ctx.limitWarning?.remove();
  }

  function show(data) {
    const valid = validPlan(data) && (shared || data.plan === 'free');
    pairing(!valid ? 'Plan unavailable. Refresh your plan before pairing.' :
      data.used >= data.limit ? 'Device limit reached. Make space before pairing another device.' : '');
    const url = valid && shared && planURL(data);
    action.hidden = !url;
    if (url) {
      action.className = data.plan === 'free' ? 'button primary' : 'button';
      action.href = url;
      action.replaceChildren(data.plan === 'free' ? 'Upgrade to AgentGrid Pro' : 'Manage AgentGrid Pro', icon('arrow-right'));
    } else {
      action.removeAttribute('href');
      action.replaceChildren();
    }
    if (!valid) {
      info.replaceChildren(h('strong', {}, 'Plan unavailable'),
        div('muted', 'Refresh your plan before adding a device. You can still view and remove devices.'));
      return;
    }
    const { used, limit, verified } = data;
    const title = data.plan === 'free' ? 'Free' : 'AgentGrid Pro';
    const message = used > limit ? 'Over the device limit. Your existing devices are kept.' :
      used === limit ? 'Device limit reached.' : '';
    info.replaceChildren(div('actions', h('strong', {}, title), mono(used + ' of ' + limit + ' devices'),
      h('meter', { min: 0, max: limit, value: Math.min(used, limit), 'aria-hidden': 'true' })),
    div('muted', 'Across all workspaces you own, including offline devices.'));
    if (shared && !verified) info.append(div('warn', 'Plan verification unavailable. The Free limit applies until verification succeeds.'));
    if (message) {
      const needed = used - limit + 1;
      info.append(div('', h('strong', { class: 'warn' }, message),
        ' To add another device, remove ' + needed + (needed === 1 ? ' device' : ' devices'),
        url && limit === 3 && used < 25 ? ' or upgrade to Pro for 25 devices.' : '.'));
    }
    if (shared && ctx.page === 'account') info.append(div('secondary', data.plan === 'free' ?
      'Upgrade in either product for 25 devices in Cloud and Pro on AgentGrid desktop.' :
      'Your AgentGrid Pro plan covers both AgentGrid desktop and AgentSmith Cloud.'));
    if (url) info.append(div('secondary', 'Use the same AgentGrid account. Return here to check your plan.'));
    return verified;
  }

  async function check(recheck) {
    const id = ++request;
    const restore = rememberFocus(refresh);
    pairing('Checking your device allowance…');
    info.setAttribute('aria-live', !recheck && ctx.view ? 'off' : 'polite');
    refresh.disabled = true;
    panel.setAttribute('aria-busy', 'true');
    try {
      const data = await api(recheck ? 'plan/refresh' : 'plan', recheck ? 'POST' : 'GET', {}, signal, ctx.account.id);
      if (ctx.active() && id === request) {
        const verified = show(data);
        if (recheck && verified) info.append(div('secondary', 'Plan refreshed.'));
      }
    } catch (error) {
      if (!ctx.active()) return;
      if (ctx.sessionFailure(error)) return;
      if (id === request) show(null);
    } finally {
      if (id === request) {
        refresh.disabled = false;
        restore();
        panel.removeAttribute('aria-busy');
      }
    }
  }

  function onReturn() {
    if (returning && !document.hidden && ctx.active()) {
      returning = false;
      check(true);
    }
  }
  window.addEventListener('focus', onReturn, { signal });
  document.addEventListener('visibilitychange', onReturn, { signal });
  ctx.readPlan = () => { if (!refresh.disabled) check(false); };
  ctx.readPlan();
  return panel;
}

function sessions(ctx) {
  const shared = ctx.authMode === 'agentgrid';
  return section(shared ? 'Cloud sessions' : 'Sessions',
    shared && panel(muted('Signing out ends only this Cloud session. Your AgentGrid session is unchanged.')),
    ctx.account.sessions.map(session =>
      row([session.current ? tag('This session') : 'Other session', ' · ', date(session.created_at)],
        'Expires ' + date(session.expires_at),
        session.current ? button('Sign out', ctx.signout) :
          button('Revoke session', () => confirmAction('Revoke session',
            'End the session started ' + date(session.created_at) + '?',
            () => ctx.mutate('DELETE', 'sessions/' + session.id, {}, 'Session revoked.'))))));
}

export function validInventory(workspaces) {
  return Array.isArray(workspaces) && workspaces.every(w =>
    typeof w?.id === 'string' && /^[a-f0-9]{32}$/.test(w.id) &&
    typeof w.name === 'string' && w.name.trim() && ['owner', 'viewer'].includes(w.role)) &&
    new Set(workspaces.map(w => w.id)).size === workspaces.length;
}

export function accountPage(ctx) {
  const shared = ctx.authMode === 'agentgrid';
  const label = shared ? 'Delete Cloud account' : 'Delete account';
  const scope = shared ? 'This deletes your Cloud account and all data in workspaces you own. Your shared AgentGrid account stays intact.' :
    'This deletes your account and every workspace you own.';
  const erase = () => ctx.fresh(() => ctx.mutate('GET', 'workspaces', {}, list => {
    const { workspaces, deletion_version } = list;
    if (!validInventory(workspaces) || !validVersion(deletion_version)) {
      ctx.problem.replaceChildren(alert('Could not verify the workspace list. Try again before deleting your account.'));
      ctx.problem.scrollIntoView({ block: 'nearest' });
      return;
    }
    // Bind the confirmation to this exact response, even if another tab
    // changes membership while the user is typing.
    ctx.deletionVersion = deletion_version;
    confirmAction(label,
      div('stack', scope + ' This is permanent. Viewers will lose access to workspaces you own.',
        workspaces.length ? h('ul', { class: 'scope' }, workspaces.map(w => h('li', {},
          w.role === 'owner' ? 'Delete ' : 'Leave ', h('strong', {}, w.name), div('secondary', mono(w.id))))) :
          'You have no workspaces.',
        'Export any data you need from each workspace first.'),
      () => ctx.mutate('DELETE', 'account', { deletion_version }, () => ctx.logout(shared ?
        'Cloud account deleted. Your AgentGrid account is unchanged.' : 'Account deleted.')), 'DELETE');
  }));
  return [
    section('Account security',
      shared && row('AgentGrid', 'Manage sign-in and recovery in AgentGrid. Connect the read-only GitHub App separately to view Actions jobs.'),
      row(h('details', { 'data-disclosure': 'account' }, h('summary', {}, 'Cloud ID'), mono(ctx.account.id)),
        ctx.account.fresh === true ? status('Recently verified', 'pass') : 'Verification required for sensitive actions',
        button('Verify identity', () => reauth(ctx)))),
    ctx.authMode === 'direct' && [identities(ctx), recoveryCodes(ctx)],
    sessions(ctx),
    section(label, row('Permanent removal', scope, button(label, erase, 'danger'))),
  ];
}

function workspaceForm(ctx, join) {
  const input = join ? secretField() : h('input', {
    required: true, placeholder: 'Build team', autocomplete: 'off', pattern: '.*\\S.*',
  });
  const label = join ? 'Join workspace' : 'Create workspace';
  dialog(label, form(() => {
    const value = input.value.trim();
    ctx.mutate('POST', join ? 'invites/accept' : 'workspaces', join ? { code: value } : { name: value },
      ({ id }) => ctx.reload(join ? 'Joined as a viewer.' : 'Workspace created.', '#/' + id + '/overview'));
  }, field(join ? 'Invitation code' : 'Workspace name', input,
    join ? 'Get a single-use code from the owner.' : 'Use a short, recognizable name without credentials, tokens or keys. Only you have access until you invite viewers.'),
  actions(submit(label))));
}

export function workspaceActions(ctx) {
  return actions(button('Create workspace', () => workspaceForm(ctx, false), 'primary', 'plus'),
    button('Join workspace', () => workspaceForm(ctx, true)));
}

function invite(ctx) {
  ctx.fresh(() => ctx.mutate('POST', ctx.path + '/invites', {}, result => {
    const dlg = dialog('Invite a viewer',
      'Send this code privately. Anyone with it can join once from “Join workspace”.',
      copyBox(result.code, 'Copy invitation'), muted('Expires ' + date(result.expires_at)),
      button('Done', () => dlg.close(), 'primary'));
    dlg.addEventListener('close', () => { if (ctx.active()) ctx.reload(); });
  }));
}

function members(ctx, data) {
  const remove = (label, detail, path) => button(label, () => ctx.fresh(() =>
    confirmAction(label, detail, () => ctx.mutate('DELETE', ctx.path + path, {}, 'Access updated.'))));
  const invites = data.invites || [];
  return [
    section('Members', row('Share this workspace', 'Viewers see device metrics and runner counts. Job details require their own GitHub access.',
      button('Invite viewer', () => invite(ctx), 'primary', 'plus')),
    data.members.map(m => row(m.id === ctx.account.id ? 'You' : 'Viewer ' + m.id.slice(0, 8),
      h('details', {}, h('summary', {}, 'Cloud ID'), mono(m.id)),
      tag(m.role), m.role === 'viewer' && remove('Remove viewer',
        ['Remove workspace access for ', mono(m.id), '?'], '/members/' + m.id)))),
    section('Invitations', invites.length ? invites.map(i =>
      row('Invitation ' + i.id.slice(0, 8), 'Expires ' + date(i.expires_at),
        remove('Revoke invitation', 'This code will stop working immediately.', '/invites/' + i.id))) :
      panel(muted('No outstanding invitations.'))),
  ];
}

function exportData(ctx) {
  ctx.fresh(() => ctx.mutate('GET', ctx.path + '/export', {}, data => {
    const url = URL.createObjectURL(data);
    const file = h('a', { download: 'agentsmith-history.json' });
    file.href = url;
    file.click();
    setTimeout(() => URL.revokeObjectURL(url), 30000);
  }));
}

export function teamPage(ctx, data) {
  const { ws, owner, path, account } = ctx;
  const label = owner ? 'Delete workspace' : 'Leave workspace';
  const remove = () => ctx.fresh(() => confirmAction(label, owner ?
    ['Permanently delete ', h('strong', {}, ws.name), ' and its fleet data for everyone. Export first if you need a copy.'] :
    ['You will need a new invitation to return to ', h('strong', {}, ws.name), '.'],
  () => ctx.mutate('DELETE', owner ? path : path + '/members/' + account.id, {},
    () => ctx.reload(owner ? 'Workspace deleted.' : 'You left the workspace.', '#/workspaces')),
  owner ? ws.name : null));

  return [
    section('Your teams', panel(workspaceActions(ctx)),
      ctx.workspaces.length ? ctx.workspaces.map(w => row(w.name, h('details', {}, h('summary', {}, 'Workspace ID'), mono(w.id)), tag(w.role),
        w === ws ? tag('Current') : h('a', { href: '#/' + w.id + '/overview', class: 'button' }, 'Switch'))) :
        empty('No workspaces yet', 'Create your own or use an invitation to join a team.')),
    ws && (owner ? members(ctx, data) : panel(muted('You have read-only access. The owner manages devices, repositories and invitations.'))),
    owner && section('Export', row('Download workspace data', 'Keep the JSON file private. It can contain sensitive fleet and repository data.',
      button('Export JSON', () => exportData(ctx))),
    panel(h('details', {}, h('summary', {}, 'Read the history offline'),
      'From a private directory containing the export, create a new local report. Keep both files private.',
      copyBox('agentsmith cloud history --file agentsmith-history.json --out history.html')))),
    ws && section(label, row(ws.name, owner ? 'This permanently removes the workspace.' : 'This ends your access.',
      button(label, remove, 'danger'))),
  ];
}
