import {
  h, div, muted, mono, row, section, panel, actions, button, submit, form, alert,
  empty, confirmAction, status, table, link, select, ago, count, duration, stat, validVersion,
} from './ui.js';

const messages = new Map([
  ['capacity', 'Cloud is at capacity. Only disconnect is available until service resumes.'],
  ['approval_pending', 'Installation is awaiting organization approval. Reconnect after approval.'],
  ['invalid_state', 'The GitHub request expired or was already used. Connect again.'],
  ['reauth_required', 'GitHub authorization expired. Reconnect GitHub to restore repository access.'],
  ['saml_required', 'Sign in through your organization’s SSO, then reconnect GitHub.'],
  ['admin_required', 'Have an organization administrator authorize the installation.'],
  ['selected_required', 'Choose “Only select repositories” when installing the app.'],
  ['permission_denied', 'GitHub access was denied. Check repository permissions.'],
  ['installation_unavailable', 'Check the installation and reconnect GitHub.'],
  ['already_bound', 'This installation is already bound. Use the existing workspace or disconnect it there first.'],
  ['rate_limited', 'GitHub has limited requests. Sync will retry later.'],
  ['github_unavailable', 'GitHub is temporarily unavailable. Try again later.'],
]);

export function githubError(code) {
  return messages.get(code) || 'GitHub could not verify access. Check the installation and try again.';
}

const denied = new Set(['reauth_required', 'permission_denied', 'saml_required',
  'installation_unavailable', 'admin_required', 'selected_required']);

// An access failure takes precedence over leftover payload fields. Keep
// the owner's disconnect version even when there are no verified choices.
export function githubAccess(gh) {
  if (gh.connected === false || denied.has(gh.error)) {
    return { ...gh, connected: false, jobs: [], repos: [], last_sync: 0 };
  }
  return gh;
}

export function syncInfo(ctx, gh) {
  if (!gh) return alert('GitHub data is unavailable.', button('Retry', ctx.refresh));
  const warning = gh.error || gh.stale;
  const limited = gh.error === 'capacity';
  return div('stack',
    warning && alert([gh.last_sync > 0 && 'Showing the last known job states. ',
      gh.error ? githubError(gh.error) : 'GitHub sync is delayed.']),
    div('actions', status(limited ? 'GitHub access limited' : gh.connected ? 'GitHub connected' : 'GitHub disconnected',
      warning ? 'warn' : gh.connected ? 'pass' : 'offline'),
    gh.connected && muted('Last sync · ', ago(gh.last_sync, ctx.asOf)),
    ctx.page !== 'github' && link(limited ? 'GitHub settings' : gh.connected ? 'Repositories' : 'Connect GitHub', ctx.href('github'))),
    gh.jobs?.length >= 250 && muted('Counts and history cover the latest 250 visible jobs.'));
}

export function connect(ctx) {
  ctx.fresh(() => ctx.mutate('POST', ctx.path + '/github/connect', {}, result => {
    if (!/^https:\/\/github\.com\/(?:apps\/[^/?#]+\/installations\/new|login\/oauth\/authorize)(?:[?#]|$)/.test(result.url)) {
      throw new Error('Invalid authorization destination');
    }
    ctx.remember();
    location.assign(result.url);
  }));
}

function validChoices(repos) {
  if (!Array.isArray(repos)) return false;
  const ids = new Set();
  const names = new Set();
  for (const repo of repos) {
    if (!Number.isSafeInteger(repo?.id) || repo.id <= 0 || ids.has(repo.id) ||
        typeof repo.enabled !== 'boolean' || typeof repo.name !== 'string' ||
        !/^[a-z0-9][\w-]*\/(?!\.{1,2}$)[\w.-]+$/i.test(repo.name) ||
        names.has(repo.name.toLowerCase())) return false;
    ids.add(repo.id);
    names.add(repo.name.toLowerCase());
  }
  return true;
}

function repositoryPicker(ctx, repos, selection_version, verify) {
  const checks = repos.map(repo => h('input', { type: 'checkbox', checked: repo.enabled }));
  const summary = h('span', { class: 'muted', role: 'status' });
  const save = submit('Save repositories');
  function update() {
    summary.textContent = checks.filter(c => c.checked).length + ' of ' + checks.length + ' selected';
    save.disabled = !repos.some((repo, i) => repo.enabled !== checks[i].checked);
  }
  const choices = repos.map((repo, i) => h('label', { class: 'choice' }, checks[i], mono(repo.name)));
  const search = h('input', { type: 'search', placeholder: 'Filter repositories', 'aria-label': 'Filter repositories',
    oninput() {
      const term = search.value.trim().toLowerCase();
      choices.forEach((choice, i) => { choice.hidden = !repos[i].name.toLowerCase().includes(term); });
    },
  });
  checks.forEach(c => { c.onchange = update; });
  update();
  return form(() => ctx.fresh(() => {
    const ids = repos.filter((_, i) => checks[i].checked).map(repo => repo.id);
    const persist = () => ctx.mutate('POST', ctx.path + '/github/repos', { ids, selection_version }, 'Repository selection saved.');
    const removed = repos.filter((repo, i) => repo.enabled && !checks[i].checked);
    if (!removed.length) return persist();
    const single = removed.length === 1;
    verify(() => confirmAction('Stop tracking', div('stack',
      h('p', {}, 'Stop tracking ', single ? mono(removed[0].name) : removed.length + ' repositories',
        '? This permanently deletes ', single ? 'its' : 'their', ' job history for everyone in this workspace.'),
      !single && h('ul', { class: 'scope' }, removed.map(repo => h('li', {}, mono(repo.name)))),
      muted('Repositories outside this list keep their history.')), persist));
  }), search, div('choices', choices), actions(save, summary));
}

export function githubPage(ctx, gh) {
  const { owner } = ctx;
  const { connected, selection_version } = gh;
  if (typeof connected !== 'boolean' || !validChoices(gh.repos)) {
    ctx.checkSelection = () => ctx.selectionChanged();
    return [alert('Could not verify repository selection. Refresh before changing it.', button('Retry', ctx.refresh))];
  }
  const repos = gh.repos.filter(repo => owner || repo.enabled);
  const editable = !owner || validVersion(selection_version);
  ctx.checkSelection = current => {
    if (current.selection_version === selection_version && current.connected === connected &&
        current.error === gh.error && JSON.stringify(current.repos) === JSON.stringify(gh.repos)) return true;
    ctx.selectionChanged();
    return false;
  };
  const verify = show => {
    if (!owner) return show();
    ctx.mutate('GET', ctx.path + '/github', {}, current => {
      if (ctx.checkSelection(githubAccess(current))) show();
    });
  };
  const disconnect = () => ctx.fresh(() => verify(() => confirmAction('Disconnect GitHub',
    owner ? ['Disconnect ', h('strong', {}, ctx.ws.name), ' for all members? This permanently deletes all GitHub job history in this workspace, including repositories you cannot see.'] :
      'Remove your own GitHub grant. Other members keep their connections. Workspace job history is preserved.',
    () => ctx.mutate('DELETE', ctx.path + '/github', owner ? { selection_version } : {}, 'GitHub disconnected.'))));
  return [
    section('GitHub App', panel(syncInfo(ctx, gh),
      owner ? 'Select repositories from one personal account or organization.' :
        'Connect your own GitHub account to see authorized jobs.',
      muted('Read-only access to Actions and repository metadata. ',
        ctx.authMode === 'agentgrid' ? 'AgentGrid sign-in grants no repository access.' :
          'This connection is separate from signing in.'),
      actions(gh.error !== 'capacity' && button(connected ? 'Reconnect GitHub' : 'Connect GitHub', () => connect(ctx), 'primary', 'plug'),
        editable && (connected || gh.error) && button('Disconnect GitHub', disconnect, 'danger')),
      !editable && (connected || gh.error) && alert('Could not verify repository selection. Refresh before changing it.',
        button('Retry', ctx.refresh)),
      connected && owner && muted('To switch installations, disconnect this one first.'))),
    connected && section('Repositories', !repos.length ?
      empty('No available repositories', owner ? 'Check your installation and repository access in GitHub.' :
        'Ask the owner which repositories are tracked and check your GitHub access.') :
      owner && editable ? panel(repositoryPicker(ctx, repos, selection_version, verify)) :
        repos.map(repo => row(mono(repo.name), repo.enabled ? 'Tracking' : 'Not tracked'))),
  ];
}

// A registration is scoped to the repo. Never guess from the alias or prefer
// an online machine when more than one device claims the same registration.
export function registrationIndex(devices) {
  const index = new Map();
  for (const device of devices) {
    if (device.mode !== 'ci' || device.discovery !== 'known') continue;
    for (const runner of device.runners || []) {
      if (!Number.isSafeInteger(runner.id) || runner.id <= 0) continue;
      const key = runner.repo.toLowerCase() + ':' + runner.id;
      index.set(key, index.has(key) ? null : device);
    }
  }
  return job => Number.isSafeInteger(job.runner_id) && job.runner_id > 0 ?
    index.get(job.repo.toLowerCase() + ':' + job.runner_id) : undefined;
}

const queueStates = new Set(['queued', 'waiting', 'pending', 'requested']);
export const queued = j => queueStates.has(j.status);
export const running = j => j.status === 'in_progress';
export const jobsOf = gh => gh?.connected ? [...(gh.jobs || [])].sort((a, b) => b.queued_at - a.queued_at) : [];

function jobStatus(job) {
  if (queued(job)) return status('Queued', 'queued');
  if (running(job)) return status('Running', 'running');
  const result = job.conclusion || job.status || 'unknown';
  const tone = result === 'success' ? 'pass' : ['failure', 'timed_out'].includes(result) ? 'fail' : 'offline';
  return status(result[0].toUpperCase() + result.slice(1).replaceAll('_', ' '), tone);
}

function jobLink(job) {
  const name = 'Job ' + job.id;
  if (!/^https:\/\/github\.com\/[\w.-]+\/[\w.-]+\/actions\/runs\/\d+/.test(job.url)) return name;
  return h('a', { href: job.url, target: '_blank', rel: 'noopener noreferrer' }, name, ' ↗');
}

function elapsed(start, end) {
  return start > 0 && end >= start ? duration(end - start) : '—';
}

export function jobTable(ctx, gh, jobs, devices) {
  const match = registrationIndex(devices);
  const current = gh.stale || gh.error ? gh.last_sync : ctx.asOf;
  const columns = ['Repository', 'State', 'Queued', 'Wait', 'Duration', 'Device'];
  return table('Jobs', columns, jobs.map(job => {
    const device = match(job);
    const assignment = device ? link(device.alias, ctx.href('device/' + device.id)) :
      device === null ? 'Ambiguous' : queued(job) ? 'Waiting' : 'Unattributed';
    return [
      [h('strong', {}, job.repo), div('secondary', jobLink(job))], jobStatus(job), ago(job.queued_at, ctx.asOf),
      mono(elapsed(job.queued_at, queued(job) ? current : job.started_at)),
      mono(queued(job) ? '—' : elapsed(job.started_at, running(job) ? current : job.completed_at)),
      [assignment, job.runner_id > 0 && div('secondary', 'Runner ', mono(job.runner_id))],
    ];
  }));
}

export function jobsPage(ctx, gh, devices) {
  const jobs = jobsOf(gh);
  const waiting = jobs.filter(queued).reverse();
  const oldest = waiting.find(j => j.queued_at > 0);
  const stale = gh.stale || gh.error;
  const current = stale ? gh.last_sync : ctx.asOf;
  const filters = ctx.filters;
  // Only the latest visible jobs can supply names, including after reconnect.
  const repos = new Set(jobs.map(j => j.repo));
  if (!repos.has(filters.repo)) filters.repo = '';
  const matching = jobs.filter(job => !filters.repo || filters.repo === job.repo);
  const kinds = new Map([
    ['all', ['All jobs', matching]],
    ['queue', ['Queue', matching.filter(queued).reverse()]],
    ['running', ['Running', matching.filter(running)]],
    ['done', ['Completed', matching.filter(j => j.status === 'completed')]],
  ]);
  const change = key => value => {
    filters[key] = value;
    ctx.redraw();
  };
  const rows = kinds.get(filters.kind)[1];
  return [
    syncInfo(ctx, gh),
    gh.connected && div('stats three',
      stat('In queue', waiting.length, stale ? 'At last sync' : 'Across visible repositories'),
      stat('Longest wait', oldest ? elapsed(oldest.queued_at, current) : '—', oldest?.repo || 'No timed waits'),
      stat('Running', jobs.filter(running).length, stale ? 'At last sync' : 'In progress')),
    section('Job history',
      div('tools', select('Job state', [...kinds].map(([key, [title]]) => [key, title]), filters.kind, change('kind')),
        select('Repository', [['', 'All repositories'], ...[...repos].sort().map(r => [r, r])], filters.repo, change('repo')),
        muted(count(rows.length, 'job'))),
      rows.length ? jobTable(ctx, gh, rows, devices) :
        empty('No matching jobs', gh.connected ? 'Check filters, repository selection and sync status.' :
          'Connect your GitHub account to see Actions jobs.', link('GitHub settings', ctx.href('github'))),
      panel(muted('Attribution requires one visible device with a matching repository and runner ID. Times exclude unknown starts.'))),
  ];
}
