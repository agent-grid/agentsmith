import {
  h, div, actions, row, section, panel, api, button, submit, form, field, secretField,
  muted, mono, date, tag, dialog, confirmAction, copyBox, alert, empty,
  status, icon,
} from './ui.js';

const providers = new Map([['google', 'Google'], ['github', 'GitHub']]);

function identityLink(provider, intent, label, ctx) {
  const a = h('a', { class: 'button', onclick: () => ctx?.remember() }, label, icon('arrow-right'));
  a.href = '/auth/' + provider + '/start?intent=' + intent;
  return a;
}

function recovery(done) {
  const input = secretField();
  const action = submit('Recover account');
  const error = div('problem');
  return form(async () => {
    if (action.disabled) return;
    action.disabled = true;
    error.replaceChildren();
    try {
      await api('recovery', 'POST', { code: input.value.trim() });
      done();
    } catch {
      error.replaceChildren(alert('Recovery failed. Check your connection and use an unused recovery code.'));
    } finally {
      input.value = '';
      action.disabled = false;
    }
  }, field('Recovery code', input, 'Each code works once. Recovery ends all existing sessions.'), action, error);
}

export function login(brand, message, done) {
  return h('main', { class: 'center' }, div('login stack',
    brand, h('h1', {}, 'Sign in to your dashboard'),
    muted('Your first sign-in creates a private workspace. You can add devices and invite viewers there.'),
    message && alert(message),
    [...providers].map(([key, name]) => identityLink(key, 'login', 'Continue with ' + name)),
    muted('Google shares your account ID and email. We keep the ID and discard the email. GitHub sign-in grants no repository access.'),
    h('details', {}, h('summary', {}, 'Use a recovery code'), recovery(done))));
}

export function reauth(ctx) {
  dialog('Verify your identity', 'Sign in again with a linked account. When you return, repeat the action to confirm it.',
    ctx.account.providers.map(key => providers.has(key) &&
      identityLink(key, 'reauth', 'Verify with ' + providers.get(key), ctx)));
}

function identities(ctx) {
  const keys = ctx.account.providers;
  // A link can sit on the screen longer than the verification window.
  // Check again before navigating to the provider's start endpoint.
  function linkAccount(key) {
    ctx.mutate('GET', 'account', {}, account => {
      if (account.id !== ctx.account.id) return ctx.reload('Your account changed.');
      if (!account.fresh) return reauth(ctx);
      ctx.remember();
      location.assign('/auth/' + key + '/start?intent=link');
    });
  }
  return section('Sign-in methods',
    [...providers].map(([key, name]) => {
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

function sessions(ctx) {
  return section('Sessions', ctx.account.sessions.map(session =>
    row([session.current ? tag('This session') : 'Other session', ' · ', date(session.created_at)],
      'Expires ' + date(session.expires_at),
      session.current ? button('Sign out', ctx.signout) :
        button('Revoke session', () => confirmAction('Revoke session',
          'End the session started ' + date(session.created_at) + '?',
          () => ctx.mutate('DELETE', 'sessions/' + session.id, {}, 'Session revoked.'))))));
}

export function accountPage(ctx) {
  const owned = ctx.workspaces.filter(w => w.role === 'owner');
  const erase = () => ctx.fresh(() => confirmAction('Delete account',
    div('stack', 'Permanently remove your account and all workspaces you own. Their viewers will lose access.',
      owned.length > 0 && h('ul', {}, owned.map(w => h('li', {}, w.name))),
      'Export any data you need from each workspace first.'),
    () => ctx.mutate('DELETE', 'account', {}, () => ctx.logout('Account deleted.')), 'DELETE'));
  return [
    section('Account security', row(mono(ctx.account.id),
      ctx.account.fresh ? status('Recently verified', 'pass') : 'Verification required for sensitive actions',
      button('Verify identity', () => reauth(ctx)))),
    identities(ctx), recoveryCodes(ctx), sessions(ctx),
    section('Delete account', row('Remove your account', 'This also deletes every workspace you own.',
      button('Delete account', erase, 'danger'))),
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
    join ? 'Get a single-use code from the owner.' : 'Only you have access until you invite viewers.'),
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
    section('Members', row('Share this workspace', 'Viewers see device metrics and runner counts. To see jobs and runner details, they must connect GitHub and have repository access.',
      button('Invite viewer', () => invite(ctx), 'primary', 'plus')),
    data.members.map(m => row(mono(m.id), m.id === ctx.account.id ? 'You' : null,
      tag(m.role), m.role === 'viewer' && remove('Remove viewer',
        ['Remove workspace access for ', mono(m.id), '?'], '/members/' + m.id)))),
    section('Invitations', invites.length ? invites.map(i =>
      row(mono(i.id), 'Expires ' + date(i.expires_at),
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
    section('Workspaces', panel(workspaceActions(ctx)),
      ctx.workspaces.length ? ctx.workspaces.map(w => row(w.name, mono(w.id), tag(w.role),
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
