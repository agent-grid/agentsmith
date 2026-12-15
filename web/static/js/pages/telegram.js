// Settings → Telegram notifications (SPEC.md §5.6): write-only bot token,
// chat ID, outbound event toggles, read-only bot commands toggle, and test delivery.
import { h } from '../dom.js';
import { api } from '../api.js';
import { pill } from '../status.js';
import { confirmPassword } from '../confirmpw.js';
import { withIcon } from '../icons/lucide.js';

const EVENT_TOGGLES = [
  { key: 'notify_ci_start', id: 'tg-notify-ci-start', label: 'CI started' },
  { key: 'notify_ci_end', id: 'tg-notify-ci-end', label: 'CI finished' },
  { key: 'notify_machine_down', id: 'tg-notify-machine-down', label: 'Machine offline' },
  { key: 'notify_machine_up', id: 'tg-notify-machine-up', label: 'Machine back online' },
  { key: 'notify_machine_added', id: 'tg-notify-machine-added', label: 'Machine enrolled' },
  { key: 'notify_repo_added', id: 'tg-notify-repo-added', label: 'Repository added' },
  { key: 'notify_pressure', id: 'tg-notify-pressure', label: 'Machine pressure' },
  { key: 'notify_runner_failing', id: 'tg-notify-runner-failing', label: 'Runner failing' },
  { key: 'notify_poller_paused', id: 'tg-notify-poller-paused', label: 'GitHub sync paused' },
];

const DEFAULT_TELEGRAM = {
  enabled: false,
  chat_id: '',
  token_set: false,
  commands_enabled: false,
  backup_enabled: false,
  backup_hour: 3,
  notify_ci_start: false,
  notify_ci_end: false,
  ci_granularity: 'run',
  notify_machine_down: false,
  notify_machine_up: false,
  notify_machine_added: false,
  notify_repo_added: false,
  notify_pressure: false,
  notify_runner_failing: false,
  notify_poller_paused: false,
};

function msgEl(id) {
  return h('div', { class: 'msg', id, role: 'status', 'aria-live': 'polite' });
}

function say(el, kind, text) {
  el.className = kind ? `msg ${kind}` : 'msg';
  el.textContent = text;
}

function isSignedInt(s) {
  return /^-?\d{1,20}$/.test(s);
}

export function telegramCard(ctx, stOrStore) {
  const store = stOrStore && stOrStore.st ? stOrStore : null;
  const st = store ? store.st : (stOrStore || {});
  const demo = !!(st.github_app && st.github_app.state === 'demo_disabled');
  const tg = { ...DEFAULT_TELEGRAM, ...(st.telegram || {}) };
  if (!st.telegram) st.telegram = { ...tg };

  const headerPill = h('span', { class: 'tg-head-pill' });
  const tokenStatus = h('span', { class: 'small tg-token-status', id: 'tg-token-status' });
  const tokenMsg = msgEl('tg-token-msg');
  const formMsg = msgEl('tg-msg');

  const tokenInput = h('input', {
    id: 'tg-token',
    type: 'password',
    autocomplete: 'off',
    spellcheck: 'false',
    placeholder: tg.token_set ? 'Token stored (paste a new one to replace)' : 'Bot token from @BotFather',
    disabled: demo,
  });
  const saveTokenBtn = h('button', { class: 'btn small', type: 'button', id: 'tg-token-save', disabled: demo }, 'Save token');
  const clearTokenBtn = h('button', { class: 'btn danger small', type: 'button', id: 'tg-token-clear', disabled: demo || !tg.token_set },
    withIcon('trash-2', 'Clear token'));

  const enabledBox = h('input', { id: 'tg-enabled', type: 'checkbox', checked: !!tg.enabled, disabled: demo });
  const commandsBox = h('input', { id: 'tg-commands', type: 'checkbox', checked: !!tg.commands_enabled, disabled: demo });
  const backupEnabledBox = h('input', { id: 'tg-backup-enabled', type: 'checkbox', checked: !!tg.backup_enabled, disabled: demo });
  const initialBackupHour = Number.isInteger(tg.backup_hour) && tg.backup_hour >= 0 && tg.backup_hour <= 23 ? tg.backup_hour : 3;
  const hourOptions = Array.from({ length: 24 }, (_, hr) => {
    const label = `${String(hr).padStart(2, '0')}:00`;
    return h('option', { value: String(hr), selected: initialBackupHour === hr }, label);
  });
  const backupHourSelect = h('select', { id: 'tg-backup-hour', disabled: demo }, hourOptions);
  backupHourSelect.value = String(initialBackupHour);

  const chatIDInput = h('input', {
    id: 'tg-chat-id',
    type: 'text',
    autocomplete: 'off',
    spellcheck: 'false',
    placeholder: '-1001234567890',
    value: tg.chat_id || '',
    disabled: demo,
  });
  const granularitySelect = h('select', { id: 'tg-ci-granularity', disabled: demo },
    h('option', { value: 'run', selected: tg.ci_granularity === 'run' }, 'Per workflow run'),
    h('option', { value: 'job', selected: tg.ci_granularity === 'job' }, 'Per job'),
    h('option', { value: 'both', selected: tg.ci_granularity === 'both' }, 'Both runs and jobs'),
  );
  granularitySelect.value = tg.ci_granularity || 'run';

  const eventBoxes = new Map();
  const eventRows = EVENT_TOGGLES.map(ev => {
    const box = h('input', { id: ev.id, type: 'checkbox', checked: !!tg[ev.key], disabled: demo });
    eventBoxes.set(ev.key, box);
    return h('label', { class: 'row tg-toggle', for: ev.id }, box, h('span', null, ev.label));
  });

  const saveBtnRaw = h('button', { class: 'btn primary', type: 'submit', id: 'tg-save', disabled: demo },
    withIcon('save', 'Save settings'));
  const saveBtn = store ? store.button(saveBtnRaw) : saveBtnRaw;
  const testBtn = h('button', { class: 'btn', type: 'button', id: 'tg-test', disabled: demo }, 'Send test message');
  const backupNowBtn = h('button', { class: 'btn', type: 'button', id: 'tg-backup-now', disabled: demo }, 'Send backup now');

  function currentPayload() {
    const parsedHour = Number.parseInt(backupHourSelect.value, 10);
    const out = {
      enabled: !!enabledBox.checked,
      chat_id: chatIDInput.value.trim(),
      token_set: !!tg.token_set,
      commands_enabled: !!commandsBox.checked,
      backup_enabled: !!backupEnabledBox.checked,
      backup_hour: Number.isInteger(parsedHour) && parsedHour >= 0 && parsedHour <= 23 ? parsedHour : 3,
      ci_granularity: granularitySelect.value || 'run',
    };
    for (const ev of EVENT_TOGGLES) {
      out[ev.key] = !!eventBoxes.get(ev.key).checked;
    }
    return out;
  }

  function refreshStatus() {
    const active = st.telegram || tg;
    tg.token_set = !!active.token_set;
    tg.enabled = !!active.enabled;
    tokenStatus.replaceChildren(
      active.token_set
        ? pill('ok', 'Bot token configured')
        : pill('warn', 'No bot token saved'),
    );
    tokenInput.setAttribute('placeholder', active.token_set
      ? 'Token stored (paste a new one to replace)'
      : 'Bot token from @BotFather');
    clearTokenBtn.disabled = demo || !active.token_set;
    headerPill.replaceChildren(
      demo
        ? pill('warn', 'Demo disabled')
        : active.enabled
          ? pill('ok', 'Enabled')
          : pill('idle', 'Off'),
    );
  }
  refreshStatus();

  if (store) {
    store.onChange(() => refreshStatus());
  }

  saveTokenBtn.addEventListener('click', async () => {
    const tok = tokenInput.value.trim();
    if (!tok) {
      say(tokenMsg, 'err', 'Paste the bot token first.');
      tokenInput.focus();
      return;
    }
    saveTokenBtn.disabled = true;
    say(tokenMsg, '', '');
    try {
      await api.setTelegramToken(tok);
      tokenInput.value = '';
      tg.token_set = true;
      if (st.telegram) st.telegram.token_set = true;
      refreshStatus();
      say(tokenMsg, 'ok', 'Bot token saved.');
    } catch (err) {
      say(tokenMsg, 'err', err.message);
    } finally {
      saveTokenBtn.disabled = demo;
    }
  });

  clearTokenBtn.addEventListener('click', () => confirmPassword({
    ctx,
    opener: clearTokenBtn,
    confirmLabel: 'Clear token',
    detail: 'Remove the stored Telegram bot token. Outbound notifications and bot commands will stop until a new token is saved.',
    why: 'Asked again because this removes a stored credential.',
    danger: true,
    action: async password => {
      await api.clearTelegramToken(password);
      tg.token_set = false;
      if (st.telegram) st.telegram.token_set = false;
      refreshStatus();
      say(tokenMsg, 'ok', 'Bot token removed.');
    },
  }));

  const form = h('form', { class: 'tg-form', novalidate: true },
    h('div', { class: 'tg-switches' },
      h('label', { class: 'row tg-toggle', for: 'tg-enabled' }, enabledBox, h('span', null, 'Enable Telegram notifications')),
      h('label', { class: 'row tg-toggle', for: 'tg-commands' }, commandsBox, h('span', null, 'Allow read-only bot commands from this chat (/status, /machines, /ci, /alerts)')),
      h('label', { class: 'row tg-toggle', for: 'tg-backup-enabled' }, backupEnabledBox, h('span', null, 'Daily compressed DB backup')),
    ),
    h('div', { class: 'tg-row-2' },
      h('div', { class: 'field' },
        h('label', { class: 'flabel', for: 'tg-chat-id' }, 'Chat ID'),
        chatIDInput,
        h('div', { class: 'help' }, 'Signed integer ID for a user, group, or channel (e.g. 123456789 or -1001234567890).'),
      ),
      h('div', { class: 'field' },
        h('label', { class: 'flabel', for: 'tg-ci-granularity' }, 'CI notification granularity'),
        granularitySelect,
        h('div', { class: 'help' }, 'Applies when CI started or CI finished is enabled.'),
      ),
    ),
    h('div', { class: 'field tg-backup-field' },
      h('label', { class: 'flabel', for: 'tg-backup-hour' }, 'Daily backup time'),
      backupHourSelect,
      h('div', { class: 'help' }, 'Local server time. Strips ', h('code', null, 'secrets'), ', ', h('code', null, 'sessions'), ', ', h('code', null, 'join_tokens'), ', ', h('code', null, 'api_tokens'), ', and the admin password hash (', h('code', null, 'admin_password_bcrypt'), '); the ', h('code', null, '.db.gz'), ' file is unencrypted.'),
    ),
    h('fieldset', { class: 'tg-events' },
      h('legend', { class: 'flabel' }, 'Notification events'),
      h('div', { class: 'tg-events-grid' }, eventRows),
    ),
    h('div', { class: 'row tg-actions' }, saveBtn, testBtn, backupNowBtn, formMsg),
  );

  form.addEventListener('submit', async e => {
    e.preventDefault();
    const payload = currentPayload();
    if ((payload.enabled || payload.commands_enabled || payload.backup_enabled) && !payload.chat_id) {
      say(formMsg, 'err', 'Enter a Telegram chat ID before enabling notifications, commands, or daily backups.');
      chatIDInput.focus();
      return;
    }
    if (payload.chat_id && !isSignedInt(payload.chat_id)) {
      say(formMsg, 'err', 'Chat ID must be a signed integer (e.g. 123456789 or -1001234567890).');
      chatIDInput.focus();
      return;
    }
    say(formMsg, '', '');
    if (!store) saveBtn.disabled = true;
    try {
      const saved = store
        ? await store.telegram(payload)
        : await api.patchSettings({ telegram: payload });
      const next = (saved && saved.telegram) || payload;
      Object.assign(tg, next);
      st.telegram = { ...next };
      chatIDInput.value = next.chat_id || '';
      granularitySelect.value = next.ci_granularity || 'run';
      backupEnabledBox.checked = !!next.backup_enabled;
      const savedHour = Number.isInteger(next.backup_hour) && next.backup_hour >= 0 && next.backup_hour <= 23 ? next.backup_hour : 3;
      backupHourSelect.value = String(savedHour);
      refreshStatus();
      say(formMsg, 'ok', 'Telegram settings saved.');
    } catch (err) {
      say(formMsg, 'err', err.message);
    } finally {
      if (!store) saveBtn.disabled = demo;
    }
  });

  testBtn.addEventListener('click', async () => {
    testBtn.disabled = true;
    say(formMsg, '', '');
    try {
      const res = await api.testTelegram();
      if (res && res.ok) {
        say(formMsg, 'ok', 'Test message sent.');
      } else {
        say(formMsg, 'err', (res && res.error) || 'Telegram test failed.');
      }
    } catch (err) {
      say(formMsg, 'err', err.message);
    } finally {
      testBtn.disabled = demo;
    }
  });

  backupNowBtn.addEventListener('click', async () => {
    backupNowBtn.disabled = true;
    say(formMsg, '', '');
    try {
      const res = await api.backupTelegram();
      if (res && res.ok) {
        const name = res.filename || 'backup.db.gz';
        say(formMsg, 'ok', `Database backup sent (${name}).`);
      } else {
        say(formMsg, 'err', (res && res.error) || 'Telegram backup failed.');
      }
    } catch (err) {
      say(formMsg, 'err', err.message);
    } finally {
      backupNowBtn.disabled = demo;
    }
  });

  const setupGuide = h('details', { class: 'facts tg-setup', id: 'tg-setup-guide' },
    h('summary', null, 'How to get a bot token and chat ID'),
    h('ol', { class: 'tg-setup-steps small muted' },
      h('li', null, 'Message ', h('code', null, '@BotFather'), ' in Telegram, run ', h('code', null, '/newbot'), ', copy the bot token, and click ', h('strong', null, 'Save token'), '.'),
      h('li', null, 'Open your new bot in Telegram and send ', h('code', null, '/start'), ' (or add it to a group/channel).'),
      h('li', null, 'Get your Chat ID (do not use the bot\'s own ID): for a 1-on-1 DM, send ', h('code', null, '/start'), ' to ', h('code', null, '@userinfobot'), ' and copy ', h('code', null, 'Id:'), '; for a group or channel, forward a message from it to ', h('code', null, '@userinfobot'), ' (or ', h('code', null, '@RawDataBot'), ') or open ', h('code', null, 'https://api.telegram.org/bot<TOKEN>/getUpdates'), ' after messaging the chat and copy ', h('code', null, '"chat":{"id":...}'), ' (group/channel IDs start with ', h('code', null, '-100'), ').'),
      h('li', null, 'Enter the Chat ID, enable notifications and/or bot commands, click ', h('strong', null, 'Save settings'), ', then ', h('strong', null, 'Send test message'), '.'),
    ),
  );

  const body = h('div', { class: 'tg-panel' },
    demo ? h('p', { class: 'small muted' }, 'Demo mode: Telegram notifications are disabled.') : null,
    h('div', { class: 'field tg-token-field' },
      h('div', { class: 'row tg-token-head' },
        h('label', { class: 'flabel', for: 'tg-token' }, 'Bot token'),
        tokenStatus,
      ),
      h('div', { class: 'row tg-token-row' }, tokenInput, saveTokenBtn, clearTokenBtn),
      tokenMsg,
      setupGuide,
    ),
    form,
  );

  return h('section', { class: 'panel', id: 'telegram-settings', 'data-scope': 'panel:Telegram notifications' },
    h('div', { class: 'panel-head' }, h('h2', null, 'Telegram notifications'), h('span', { class: 'spacer' }), headerPill),
    h('div', { class: 'panel-body' }, body),
  );
}
