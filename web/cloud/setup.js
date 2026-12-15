import {
  h, div, actions, form, field, button, submit, copyBox, dialog, muted, mono, select,
  panel, row, section, alert, link, uncertain,
} from './ui.js';

const guide = 'https://github.com/agent-grid/agentsmith/blob/main/docs/cloud-install.md';
const command = (os, action) => (os === 'windows' ? '.\\agentsmith.exe' : './agentsmith') + ' report ' + action;
const aliasPattern = /^[a-zA-Z0-9][a-zA-Z0-9._ -]{0,63}$/;
const repoPattern = /^[a-z0-9][a-z0-9-]{0,38}\/(?!\.{1,2}$)[\w.-]{1,100}$/i;
const longIdentifier = /[\w-]{43,}/;
const secretHint = 'To protect secrets, the reporter rejects 43 consecutive letters, digits, underscores or dashes, even in a real name. ';

// Keep local runner paths on this page. Only generate literal arguments that
// can be safely quoted in both PowerShell and POSIX shells.
function pairBuilder(os) {
  const alias = h('input', { value: 'build-1', maxlength: 64, autocomplete: 'off' });
  const mode = select('Reporting mode', [['personal', 'Personal'], ['ci', 'CI']], 'personal', update);
  const output = div('stack');
  const runners = div('stack');
  const mappings = [];
  const advanced = div('stack',
    alert('Start with a dedicated private test repository. Run workflows under an isolated account that cannot read reporter state. ' +
      'Register the runner locally in GitHub. Use an owner-reviewed manual workflow without secrets, checkout or untrusted inputs. ' +
      'A unique label routes jobs but provides no isolation.'),
    muted('Use the GitHub runner ID and absolute installation directory. Paths stay in this browser.'),
    runners, actions(button('Add runner', addRunner, '', 'plus')));

  function addRunner() {
    const repo = h('input', { placeholder: 'acme/web', autocomplete: 'off' });
    const id = h('input', { placeholder: '42', inputmode: 'numeric', autocomplete: 'off' });
    const path = h('input', { autocomplete: 'off', spellcheck: 'false' });
    const mapping = { repo, id, path };
    mappings.push(mapping);
    const entry = div('mapping', field('Repository', repo), field('Runner ID', id),
      field('Local directory', path), button('Remove', () => {
        mappings.splice(mappings.indexOf(mapping), 1);
        entry.remove();
        update();
      }));
    runners.append(entry);
    update();
  }

  function update() {
    const ci = mode.value === 'ci';
    advanced.hidden = !ci;
    const windows = os.value === 'windows';
    for (const { path } of mappings) path.placeholder = windows ? 'C:\\runner' : '/opt/runner';
    const name = alias.value.trim();
    if (longIdentifier.test(name)) {
      output.replaceChildren(alert(secretHint + 'Choose a shorter neutral alias.'));
      return;
    }
    if (!aliasPattern.test(name)) {
      output.replaceChildren(muted('Start with a letter or number. Use letters, numbers, spaces, dots, underscores or dashes.'));
      return;
    }
    const args = [command(os.value, 'pair'), '--origin', location.origin, '--alias', "'" + name + "'", '--mode', mode.value];
    const seen = new Set();
    const roots = new Set();
    for (const { repo, id, path } of ci ? mappings : []) {
      const key = repo.value + ':' + id.value;
      const root = path.value.trim();
      const rootKey = windows ? root.toLowerCase() : root;
      const absolute = windows ? /^[a-z]:\\[\w .\\-]+$/i : /^\/[\w ./-]+$/;
      if (longIdentifier.test(repo.value)) {
        output.replaceChildren(alert(secretHint + 'Select another repository or remove this mapping.'));
        return;
      }
      if (!repoPattern.test(repo.value) ||
          !/^[1-9]\d*$/.test(id.value) || !Number.isSafeInteger(Number(id.value)) ||
          !absolute.test(root) || /[\\/](?:\.{1,2})?(?:[\\/]|$)/.test(root) ||
          seen.has(key.toLowerCase()) || roots.has(rootKey)) {
        output.replaceChildren(muted('Use a unique owner/repository and numeric ID, plus a unique absolute directory for the selected system. For special characters, build the command in your terminal.'));
        return;
      }
      seen.add(key.toLowerCase());
      roots.add(rootKey);
      args.push('--runner', "'" + key + '=' + root + "'");
    }
    const box = copyBox(args.join(' '), 'Copy command');
    if (ci && !mappings.length) box.prepend(muted('No runner mappings selected. Only resource usage will be visible.'));
    output.replaceChildren(box);
  }
  addRunner();
  const content = div('stack',
    div('columns', field('Alias', alias, 'Choose a neutral label.'), field('Mode', mode, 'CI adds runner activity.')),
    advanced, output);
  content.addEventListener('input', update);
  os.addEventListener('change', update);
  return content;
}

function review(ctx, code, result) {
  if (result.approved === true) return approval(ctx, code, result, 'existing');
  const { alias, os, arch, mode, match } = result;
  const approve = submit('Approve device');
  const hint = h('span', { id: 'approval-hint', role: 'status', class: 'muted' });
  approve.setAttribute('aria-describedby', hint.id);
  const check = h('input', { type: 'checkbox', required: true, onchange: update });
  function update() {
    approve.disabled = !check.checked || !ctx.canPair;
    hint.textContent = ctx.pairReason;
  }
  ctx.updateReview = update;
  update();
  const deny = () => ctx.fresh(async () => {
    const error = await ctx.mutate('POST', ctx.path + '/pair/deny', { code }, 'Pairing denied.');
    if (!error || !ctx.active() || !dlg.open) return;
    dialog(uncertain(error) ? 'Denial unconfirmed' : 'Denial rejected',
      'Stop pairing in the terminal. Enter the code again to check its status. If pairing finished, revoke the device in Devices.');
  });
  const dlg = dialog('Check the match', row(alias, [os, ' · ', arch, ' · ', mode]),
    div('match', mono(match)), 'Compare all six digits with the terminal on the device you are adding.',
    form(() => {
      if (check.checked && ctx.canPair) ctx.fresh(async () => {
        const error = await ctx.mutate('POST', ctx.path + '/pair/approve', { code, match },
          () => approval(ctx, code, result, 'new'));
        if (!error || !ctx.active() || !dlg.open) return;
        if (uncertain(error)) return approval(ctx, code, result, 'uncertain');
        dialog('Approval rejected', 'Cloud rejected this request. Do not confirm in the terminal. ' +
          'Enter the code again to check for another approval or start a new pairing.');
      });
    }, h('label', { class: 'choice' }, check, 'The digits match and I started this request.'),
    hint, actions(button('Deny', deny, 'danger'), approve)));
  dlg.addEventListener('close', () => {
    if (ctx.updateReview === update) delete ctx.updateReview;
  });
}

function approval(ctx, code, { alias, os, arch, mode }, state) {
  // Only this dialog holds the code. Cloud cannot observe the terminal's result here.
  let dlg;
  const controls = label => actions(label && button(label, withdraw, 'danger'),
    button('View devices', () => ctx.reload(null, ctx.href('devices')), 'primary'));
  const withdraw = () => ctx.fresh(async () => {
    const error = await ctx.mutate('POST', ctx.path + '/pair/deny', { code }, 'Approval withdrawn.');
    if (!error || !ctx.active() || !dlg.open) return;
    // Inspect this already bound code only. Never resend a decision. A
    // matching live approval is required before offering another withdrawal.
    let approved = false;
    if (uncertain(error)) {
      await ctx.mutate('POST', ctx.path + '/pair/lookup', { code }, current => {
        approved = current.approved === true && current.alias === alias && current.mode === mode &&
          current.os === os && current.arch === arch;
      });
      if (!ctx.active() || !dlg.open) return;
    }
    dlg = dialog('Withdrawal unconfirmed',
      'Stop pairing in the terminal. The code may have expired, another device may have taken the last slot, or this device may already be paired.',
      h('p', {}, 'Check Devices and revoke the device if it paired. ', approved ?
        'Cloud still shows this approval. You can retry withdrawal.' : 'Enter the code again to check its status.'),
      controls(approved && 'Retry withdrawal'));
  });
  if (state === 'uncertain') {
    dlg = dialog('Approval unconfirmed',
      'Cloud may have approved this device. Do not confirm in the terminal until you check its status.',
      row(alias, [os, ' · ', arch, ' · ', mode]),
      'Withdraw approval now or enter the same code again to check. If the device already paired, check Devices and revoke it there.',
      controls('Withdraw approval'));
    return;
  }
  if (state === 'existing') {
    dlg = dialog('Already approved', row(alias, [os, ' · ', arch, ' · ', mode]),
      row(ctx.ws.name, mono(ctx.ws.id)),
      'This lookup cannot renew an approval. Verifying again may have ended the original session.',
      h('p', {}, 'Withdraw this approval before pairing again. If the device already paired, revoke it in Devices.'),
      controls('Withdraw approval'));
    return;
  }
  dlg = dialog('Confirm on the device',
    'Check the workspace name and ID in the terminal.',
    row(ctx.ws.name, mono(ctx.ws.id)),
    'If both match, type “yes” there. Once confirmed, start reporting and leave it running.',
    copyBox(command(os, 'run')),
    muted('The device limit is checked again at confirmation. If you hit the limit, free a slot and pair again. If the code expires, start a new pairing.'),
    'You can withdraw approval here until the device confirms. Closing this dialog won’t cancel pairing. To remove a confirmed device, revoke it in Devices.',
    controls('Withdraw approval'));
}

function lookup(ctx) {
  const lookupButton = submit('Look up device');
  // A full or unavailable plan must not prevent withdrawal. Even if a
  // lookup returns a pending request, review still gates approval.
  const inspect = button('Check existing approval', () => lookupCode(true));
  const hint = h('span', { id: 'lookup-hint', role: 'status', class: 'muted' });
  lookupButton.setAttribute('aria-describedby', hint.id);
  ctx.updateLookup = () => {
    lookupButton.disabled = !ctx.canPair;
    inspect.hidden = !!ctx.canPair;
    hint.textContent = ctx.pairReason;
  };
  ctx.updateLookup();
  const input = h('input', { required: true, autocomplete: 'off', spellcheck: 'false',
    autocapitalize: 'characters', placeholder: '12 characters', class: 'mono',
    oninput: () => input.setCustomValidity('') });
  function lookupCode(existing) {
    if (!ctx.canPair && !existing) return;
    const code = input.value.trim().toUpperCase();
    if (!/^[A-Z2-7]{12}$/.test(code)) {
      input.setCustomValidity('Enter the 12 letters and digits from the pairing command.');
      input.reportValidity();
      return;
    }
    input.value = '';
    ctx.fresh(() => ctx.mutate('POST', ctx.path + '/pair/lookup', { code }, data => review(ctx, code, data)));
  }
  return form(() => lookupCode(false),
    field('Pairing code', input, 'Valid for 10 minutes. Keep the terminal open. Enter the same code again to check or withdraw an approval.'),
    actions(lookupButton, inspect, hint));
}

function install(os) {
  const output = div('stack');
  const tag = h('input', { placeholder: 'vX.Y.Z', autocomplete: 'off', spellcheck: 'false' });
  function update() {
    const version = tag.value.trim();
    const python = os.value === 'windows' ? 'py -3' : 'python3';
    output.replaceChildren(/^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/.test(version)
      ? copyBox(python + ' -I scripts/cloud-install.py ' + version)
      : muted('Enter the exact stable tag to see the verification command.'));
  }
  tag.addEventListener('input', update);
  os.addEventListener('change', update);
  update();
  return h('details', {}, h('summary', {}, 'Install or upgrade the signed release'),
    div('stack', 'Start in a trusted, reviewed AgentSmith checkout. Use Python 3.10 or newer and a current GitHub CLI signed in with access to releases and attestations.',
      h('a', { href: guide, target: '_blank', rel: 'noopener noreferrer' }, 'Read the independent installation guide ↗'),
      field('Approved release tag', tag, 'Obtain the exact version independently from your administrator or a trusted release announcement.'),
      output, alert('The installer checks GitHub attestations and rejects downgrades. Stop on any error. Never run an unverified download.')));
}

export function setupPage(ctx) {
  const os = select('Operating system', [['posix', 'Linux or macOS'], ['windows', 'Windows PowerShell']], 'posix', () => {});
  const step = action => {
    const box = div('stack');
    const update = () => box.replaceChildren(copyBox(command(os.value, action)));
    os.addEventListener('change', update);
    update();
    return box;
  };
  return [
    section('1 · Pair from the device', panel('Use a regular, non-administrator terminal.',
      field('Operating system', os), install(os),
      'After verification, change to the installation directory printed by the installer. Run the pairing command there.',
      pairBuilder(os), muted('Personal mode shares the alias, platform and resource usage. The reporter cannot receive commands.'))),
    section('2 · Review the request', panel(row(ctx.ws.name, mono(ctx.ws.id)), lookup(ctx))),
    section('3 · Start reporting', panel(
      'After approval, confirm this workspace in the terminal. Run the following command as the same user.',
      step('run'), link('Check for a heartbeat', ctx.href('devices')))),
    panel(h('details', {}, h('summary', {}, 'Troubleshooting'), div('stack',
      'If a code has expired or was denied, start pairing again. Check the local connection with',
      step('status'),
      'To pair again, revoke the old device in Cloud. Stop reporting and clear the local pairing before starting over.',
      step('forget')))),
  ];
}
