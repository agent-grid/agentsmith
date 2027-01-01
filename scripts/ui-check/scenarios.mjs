// What the browser check looks at. A scenario is { name, views, server, run }: run(page,
// env) acts on a new page and throws when something is wrong. env is { password,
// shot(name), credential(name, value) }. The mock (?mock=…) answers in the page; without it the real
// server does, whose state is kept from one run to the next: those have server
// set and run in this order, one at a time. The others run beside them and each other.
import { deepStrictEqual as same, ok } from 'node:assert/strict';
import { VIEWS } from './browser.mjs';

const only = (...names) => VIEWS.filter(v => names.includes(v.name));
const DIALOG = '#confirm-password';

async function settings(page, mock) {
  await page.goto(`/?mock=${mock}#/settings`);
  await page.see('#burst h2', 'On-demand runners');
  await page.see('.ca-tokens tbody tr'); // the list comes with a second answer
  await page.check(); // late answers move the page, and a click then misses
}

async function signIn(page, password) {
  page.statuses = [401]; // not signed in yet
  await page.goto('/#/settings');
  await page.click('#pw');
  await page.type(password);
  await page.press('Enter', 13);
  await page.see('.ca-list', 'No tokens.');
  await page.check();
  page.statuses = [];
}

// The card of on-demand VMs: the state on top, the form with its Azure fold,
// and at the end the fold that is there while no VM is known.
const STATE = '#burst [data-scope=burst-state]', SAID = `${STATE} .msg`, RESUME = `${STATE} .row button:first-child`, DELETE = `${STATE} button.danger`;
const LINE = '[data-scope=on-demand-line]', DRY_RUN = '#burst-dry-run';
const AZURE = '#burst [data-scope=burst-azure]', FORM_SAID = '#burst-said', NONE = '#burst .panel-body > div:last-child';

// Start and stop of machines: each ?mock= state with words of the card's first
// part and its buttons, in the order they are on the page.
const SCALER = '#scaler', SCALER_STATE = `${SCALER} [data-scope=scaler-state]`;
const TURN_ON = ['Turn on stops…', 'Turn on starts…'], OFF = 'Switch off';
const SCALER_STATES = [
  ['scaleroff', 'Off', ['Start the dry run', ...TURN_ON.map(b => `${b} (off)`)], 'desktop-light'],
  ['scalerdry', 'Dry run · nothing is started or stopped · 3 machines on, at most 3', [OFF, ...TURN_ON], ...VIEWS.map(v => v.name)],
  ['scaleron', 'On · stops only · 3 machines on, at most 3', [OFF, 'Turn off stops', TURN_ON[1]], 'phone-dark'],
  ['scalerboth', 'On · starts and stops · 3 machines on, at most 3', [OFF, 'Turn off stops', 'Turn off starts'], ...VIEWS.map(v => v.name)],
  ['scalerhold', 'On · starts and stops · 4 machines on, at most 4', [OFF, 'Turn off stops', 'Turn off starts'], 'desktop-light', 'phone-dark'],
  ['scalerremoved', 'VM stopped but allocated at last check.', [OFF, 'Turn off stops', 'Turn off starts'], 'desktop-light', 'phone-dark'],
  ['scalerlimit', 'Jobs wait and no machine is started: the daily limit is reached.', [OFF, 'Turn off stops', 'Turn off starts'], 'phone-light'],
  ['scalerstale', 'GitHub\'s list is too old, nothing is started or stopped.', [OFF, 'Turn off stops', TURN_ON[1]], 'desktop-dark'],
  ['scalerfail', 'Not known now', ['Try again', OFF, 'Turn off stops', 'Turn off starts'], 'phone-dark'],
];

// Each state of ?mock=, with the words that its first line must have. burst has
// no VM and no line: on-demand-dry-run takes its pictures.
const STATES = [
  ['burston', 'On: 2 cloud VMs: 1 busy, 1 starting.', 'phone-dark'],
  ['burstheld', 'On: No new VM starts now.', 'phone-dark'],
  ['burstblocked', 'On, but blocked: No VM can start.', 'phone-light'],
  ['burstpaused', 'Paused: No new VM starts since ', 'phone-dark'],
  ['burstrefused', 'Problem: 2 cloud VMs may cost money, and deleting may not work.', ...VIEWS.map(v => v.name)],
  ['burststuck', 'Problem: 3 cloud VMs may cost money, and deleting may not work.', ...VIEWS.map(v => v.name)],
  ['burstleft', 'Cleaning up: The cloud\'s list of ', 'phone-light'],
  ['burstoff', 'Off: No new VM starts. Still there: 2 cloud VMs: 1 busy, 1 idle.', 'phone-dark'],
  ['burstfail', 'Unknown: Can\'t read whether cloud VMs are running.', 'phone-light'],
];

// unreadable is what of the VM table can't be read without scrolling: a cell
// that is cut or has no column name in view, or a name on more than two lines.
// Runs in the page.
function unreadable(sel) {
  const out = [], box = document.querySelector(sel).parentElement.getBoundingClientRect(), right = Math.min(box.right, innerWidth) + 1;
  const heads = [...document.querySelectorAll(`${sel} th`)];
  if (heads.at(-1).textContent !== 'Should end by') out.push('the last column is another one');
  for (const td of document.querySelectorAll(`${sel} td`)) {
    const text = document.createRange();
    text.selectNodeContents(td);
    const r = text.getBoundingClientRect(), head = heads[td.cellIndex], stacked = head.closest('thead').offsetWidth < 2;
    if (r.left < box.left || r.right > right) out.push(`${td.textContent} is cut`);
    if (stacked ? getComputedStyle(td, '::before').content !== `"${head.textContent}"` : head.getBoundingClientRect().right > right) out.push(`${td.textContent} has no column name`);
    if (td.cellIndex) continue;
    text.selectNodeContents(td.firstChild); // now one box a line
    if (text.getClientRects().length > 2) out.push(`${td.textContent} is on more than two lines`);
  }
  return out;
}

// Made-up settings that the server accepts, and made-up credentials.
const ID = '00000000-0000-0000-0000-000000000000', GROUP = `/subscriptions/${ID}/resourceGroups/burst-rg/providers`;
const FIELDS = { subscription_id: ID, tenant_id: ID, client_id: ID, resource_group: 'burst-rg', region: 'westeurope', vm_size: 'Standard_D8ads_v6',
  subnet_id: `${GROUP}/Microsoft.Network/virtualNetworks/burst/subnets/vms`, image_id: `${GROUP}/Microsoft.Compute/galleries/burst/images/runner/versions/1.0.0` };
const SECRETS = { azure: 'asa_TESTTOKEN-azure', github: 'asa_TESTTOKEN-github' };

async function fill(page, id, text) {
  await page.click(`#burst-${id}`);
  await page.run(s => document.querySelector(s).select(), `#burst-${id}`);
  await page.type(text);
}
const value = (page, id) => page.run(s => document.querySelector(s).value, `#burst-${id}`);
const azureValues = page => page.run(names => Object.fromEntries(names.map(n => [n, document.querySelector(`#burst-azure-${n}`).value])), Object.keys(FIELDS));

// focused is the text of what has the focus once the page is settled.
async function focused(page, after) {
  await page.check();
  await page.focus(after);
  return page.run(() => document.activeElement.textContent.trim());
}
const closed = page => page.wait('the dialog closes', s => !document.querySelector(s), DIALOG);
async function escape(page) {
  await page.see(DIALOG);
  await page.press('Escape', 27);
  await closed(page);
}
async function confirm(page, password) {
  await page.see(DIALOG);
  await page.type(password);
  await page.press('Enter', 13);
}

// noSecret: none of them is in the page, in a field, or in what the page can read.
async function noSecret(page, ...secrets) {
  const all = await page.run(async () => [document.documentElement.outerHTML, ...[...document.querySelectorAll('input, textarea')].map(i => i.value),
    ...await Promise.all(['settings', 'burst'].map(p => fetch(`/api/ui/${p}`).then(r => r.text())))].join('\n'));
  ok(all.includes('burst_azure_secret_set'), 'the settings were read');
  secrets.forEach((s, i) => ok(!all.includes(s), `secret ${i + 1} is in the page`));
}

export const SCENARIOS = [
  // The check itself: each kind of problem must be seen, or a green run means nothing.
  { name: 'self-test', views: only('phone-light'), async run(page) {
    await settings(page, '1');
    page.drop = '/dropped';
    await page.run(() => { for (const p of ['/js/none.js', '/dropped']) fetch(p).catch(() => {}); });
    await page.check();
    await page.goto('about:blank');
    // All of it late, as after a slow answer.
    await page.run(() => {
      setTimeout(() => {
        document.body.innerHTML = '<div style="width:900px">wide</div>';
        console.error('made up');
        fetch('https://example.com/').catch(() => {});
        throw new Error('made up');
      }, 200);
    });
    await page.check();
    await page.focus('nothing');
    const seen = page.problems.splice(0);
    await page.goto('about:blank');
    for (const want of ['HTTP 404: ', 'no answer (net::ERR_CONNECTION_REFUSED): ', 'console.error: made up', 'exception: Error: made up', 'request to elsewhere: https://example.com/', 'no visible element has the focus', 'scrolls sideways: 9']) {
      ok(seen.some(p => p.startsWith(want)), `not noticed: ${want}`);
    }
  } },

  { name: 'on-demand-off', views: VIEWS, async run(page, env) {
    await settings(page, '1');
    same(await page.run(() => document.querySelector('#burst-mode').value), 'off');
    ok(!await page.run(s => document.querySelector(s).checkVisibility(), DRY_RUN), 'nothing says what would start');
    await env.shot('settings');
  } },

  { name: 'on-demand-dry-run', views: VIEWS, async run(page, env) {
    await settings(page, 'burst');
    same(await page.run(() => document.querySelector('#burst-mode').value), 'dry_run');
    await env.shot('settings');
    await page.click('#burst-add');
    ok((await page.focus('Add jobs')).startsWith('input#burst-repos-'), 'Add jobs puts the focus in the new row');
    await page.click('.burst-pool:last-child button');
    same(await page.focus('Remove'), 'button#burst-add');
    await page.click('#burst-save'); // the row came and went
    await page.see(FORM_SAID, 'Nothing was changed.');
    await fill(page, 'max', '3');
    await page.click('#burst-save');
    await page.see(FORM_SAID, 'Saved. See below what would start.');
    await page.see(DRY_RUN, 'would start now');
  } },

  // The five cards of the picked window: figures, no sentences, and the cards
  // that stand side by side are equally tall. The other figures open from the info button.
  { name: 'overview-live-cards', views: VIEWS, async run(page, env) {
    const ROW = '[data-scope="row:Live now"]', CARD = `${ROW} .stat-grid > .stat`, OFFLINE = '[data-scope="tile:Machines online"] .infotip-btn.text';
    const tall = () => page.run(s => {
      const h = [...document.querySelectorAll(s)].map(e => e.getBoundingClientRect().height);
      return [h.length, innerWidth <= 600 || Math.max(...h) - Math.min(...h) < 1];
    }, CARD);
    const toggles = () => page.run(s => document.querySelectorAll(`${s} .fold`).length, CARD);
    await page.goto('/?mock=waiting#/overview');
    await page.see('[data-scope="tile:Busy runners"] .stat-ladder', 'no runner');
    await page.see('[data-scope="tile:Machines online"] .stat-ladder', 'with busy runners');
    await page.see('[data-scope="tile:Running"] .stat-sub', 'GitHub');
    await page.check();
    same([await tall(), await toggles()], [[4, true], 0]);
    await env.shot('cards');
    // The same mock with machines that are down: a state of the mock alone, not a ?mock= name.
    await page.run(() => sessionStorage.setItem('agentsmith.mock', 'offline'));
    await page.goto('/#/overview');
    await page.see(OFFLINE, 'offline');
    await page.check();
    same([await tall(), await toggles()], [[4, true], 0]);
    await page.run(s => document.querySelector(s).click(), OFFLINE);
    await page.see('[data-scope="tile:Machines online"] .infotip-pop:not([hidden]) .tip-list a');
    const [count, listed] = await page.run(s => [parseInt(document.querySelector(s).textContent, 10), document.querySelectorAll('[data-scope="tile:Machines online"] .tip-list')[0].children.length], OFFLINE);
    same(listed, count);
  } },
  { name: 'overview-lanes', views: only('desktop-light', 'phone-dark'), async run(page) {
    for (const period of ['7d', '14d', '1h', '24h', '30d', '90d']) {
      await page.goto('/?mock=1#/overview?window=' + period);
      await page.see('main:not([aria-busy]) h2', 'Runners · last ' + (period === '1h' ? 'hour' : period.replace('d', ' days')));
      await page.see('.runner-states .queue-time-lane', 'Queue time');
      await page.check();
      same(await page.run(() => {
        const chart = document.querySelector('.runner-states');
        const waiting = chart.querySelector('.waiting-lane').getBoundingClientRect();
        const queue = chart.querySelector('.queue-time-lane').getBoundingClientRect();
        chart.showPoint(0);
        return [waiting.bottom <= queue.top, !!document.querySelector('.queue-trend'),
          document.querySelector('.spark-tip').textContent.includes('Queue time')];
      }), [true, false, true]);
    }
    ok(await page.run(() => innerWidth > 600 || document.querySelector('[data-key="runners-chart:toggle"]').getBoundingClientRect().height >= 44));
    await page.click('[data-key="runners-chart:toggle"]');
    await page.see('.runner-data table caption', 'Queue time');
    await page.check();
    same(await page.run(() => {
      const data = document.querySelector('.runner-data');
      const [queue, runners] = data.querySelectorAll('table');
      // Read the rightmost runner column, then scroll straight back up.
      // The narrower queue table must still be on screen.
      const box = data.getBoundingClientRect();
      data.scrollTop = runners.offsetTop;
      data.scrollLeft = data.scrollWidth;
      const last = runners.querySelector('tbody td:last-child').getBoundingClientRect();
      data.scrollTop = 0;
      const q = queue.getBoundingClientRect();
      return [last.right <= box.right + 1, q.left >= box.left - 1 && q.right <= box.right + 1, document.documentElement.scrollWidth <= innerWidth];
    }), [true, true, true]);
  } },

  // Past the raw week the demo has job records only: a pale run of its own,
  // which has room for its label on a wide page only.
  { name: 'overview-rebuilt', views: only('desktop-light', 'phone-dark'), async run(page, { shot }) {
    await page.goto('/?mock=1#/overview?window=14d');
    await page.see('main:not([aria-busy]) .legend', 'From job records');
    await page.check();
    same(await page.run(() => {
      const fill = c => getComputedStyle(document.querySelector('.runner-states ' + c)).fill;
      return [fill('path.busy.rebuilt') !== fill('path.busy:not(.rebuilt)'), document.querySelectorAll('.rebuilt-run .online').length,
        document.querySelectorAll('.runner-states .waiting.rebuilt').length > 0, !!document.querySelector('.legend .swatch.rebuilt')];
    }), [true, 0, true, true]);
    await page.run(() => document.querySelector('.runner-states').scrollIntoView({ block: 'center' }));
    await shot('14d');
  } },

  // A real browser refuses focus inside a hidden tip. Exercise the same
  // snapshot and restore as a quiet refresh, without racing the page timer.
  { name: 'overview-machine-lists', views: only('desktop-light', 'phone-dark'), async run(page) {
    await page.goto('/?mock=heldmachine#/overview');
    await page.see('[data-tip-key="machines:stopped"]');
    const problems = await page.run(async () => {
      const { liveTiles } = await import('/js/livecards.js');
      const { snapshot, restore } = await import('/js/kit/preserve.js');
      const root = document.querySelector('[data-scope="row:Live now"] .stat-grid');
      const kinds = ['offline', 'draining', 'stopped'], errors = [];
      const machines = kinds.flatMap(kind => Array.from({ length: 16 }, (_, i) => ({
        id: kind + i, display_name: 'build-' + i, status: 'offline',
        drain: kind === 'draining' && { state: 'drained' },
        stopped: kind === 'stopped' && { by: 'user', at: new Date().toISOString() },
      })));
      const data = { machines: { online: 0, total: 48, offline: 16, draining: 16, stopped: 16 }, runners: { online: 0, busy: 0, offline: 0 } };
      const draw = items => root.replaceChildren(liveTiles(data, { waiting: 0, running: 0 }, { machines: items })[0]);
      draw(machines);
      const boxes = [...root.querySelectorAll('.infotip-btn.text')].map(b => b.getBoundingClientRect());
      if (innerWidth <= 600 && boxes.some((r, i) => r.height < 44 || (i && r.top < boxes[i - 1].bottom))) errors.push('mobile targets');
      for (const items of [machines, null]) for (const kind of kinds) {
        const tip = () => root.querySelector(`[data-tip-key="machines:${kind}"]`);
        draw(items);
        tip().querySelector('button').click();
        const link = () => tip().querySelector(items ? 'li:nth-last-child(3) a' : 'a');
        link().focus({ preventScroll: true });
        const list = tip().querySelector('ul');
        if (list) list.scrollTop = list.scrollHeight;
        const top = list?.scrollTop;
        const state = snapshot(root);
        draw(items);
        restore(root, state);
        const name = items ? kind : kind + ' fallback';
        if (document.activeElement !== link() || !link().checkVisibility()) errors.push(name + ' focus');
        if (items && (!top || tip().querySelector('ul').scrollTop !== top)) errors.push(name + ' scroll');
        const change = snapshot(root);
        draw(items ? null : machines);
        restore(root, change);
        if (document.activeElement !== tip().querySelector('button')) errors.push(name + ' replacement');
      }
      return errors;
    });
    same(problems, []);
  } },
  { name: 'overview-zoom', views: only('desktop-light', 'phone-dark'), async run(page) {
    const chart = 'main:not([aria-busy]) .runner-states', undo = '.custom .stat-row-head > button';
    const zoom = (start = 'Home', commit = true) => page.run((start, commit) => {
      const svg = document.querySelector('.runner-states');
      svg.focus();
      const keys = [start, start === 'Home' ? 'ArrowRight' : 'ArrowLeft'];
      if (commit) keys.push('Enter');
      for (const key of keys) {
        svg.dispatchEvent(new KeyboardEvent('keydown', { key, shiftKey: key.startsWith('Arrow'), cancelable: true }));
      }
    }, start, commit);
    const hidden = () => page.run(() => !document.querySelector('.spark-tip:not([hidden])'));
    await page.goto('/?mock=waiting#/overview?window=7d');
    await page.see(chart);
    // Focus scrolls the chart into view. Let that scroll finish before the
    // selection keys show a tooltip, since scrolling dismisses the tooltip.
    await page.run(s => document.querySelector(s).focus(), chart);
    await page.check();
    await page.focus('focusing the Runners chart');
    // A refresh requested before the selection must not replace its scale
    // or dismiss its readout when the answer arrives. Resize cancels it.
    await page.run(async () => {
      const { api } = await import('/js/api.js');
      const load = api.overview;
      api.overview = async (...args) => {
        api.overview = load;
        const data = await load(...args);
        await new Promise(done => { window.resumeRefresh = done; });
        return data;
      };
      document.dispatchEvent(new Event('visibilitychange'));
    });
    await page.wait('pending refresh', () => !!window.resumeRefresh);
    await zoom('Home', false);
    const selected = () => page.run(() => document.querySelector('.runner-states[data-selecting]') &&
      document.querySelector('.spark-tip:not([hidden])')?.textContent);
    const range = await selected();
    ok(range);
    await page.run(() => window.resumeRefresh());
    await page.check();
    same(await selected(), range);
    await page.run(() => window.dispatchEvent(new Event('resize')));
    same(await selected(), null);
    same(await page.run(() => location.hash), '#/overview?window=7d');
    await zoom();
    await page.see(undo, 'Back to 7d');
    const parent = await page.run(() => location.hash);
    // Hold the inner zoom. Another selection and either return button on
    // the old view cannot add or remove a level before the new one renders.
    await page.run(async () => {
      const { api } = await import('/js/api.js');
      const load = api.overview;
      api.overview = async (...args) => {
        api.overview = load;
        await new Promise(done => { window.releaseZoom = done; });
        return load(...args);
      };
    });
    await zoom();
    await page.wait('pending zoom', () => !!window.releaseZoom);
    await zoom('End');
    same(await page.run(() => history.state.zoom.length), 1);
    for (const button of [undo, '.chart-back button']) {
      await page.run(s => document.querySelector(s).click(), button);
      same(await page.run(() => history.state.zoom.length), 1);
    }
    ok(await hidden());
    await page.run(() => window.releaseZoom());
    await page.see(undo, 'Zoom out');
    await page.click(undo);
    await page.see(chart);
    same(await page.run(() => location.hash), parent);
    // A failed zoom drops the old plot and tip. Retry the exact child.
    await page.run(async () => {
      const { api, ApiError } = await import('/js/api.js');
      const load = api.overview;
      api.overview = async () => { api.overview = load; throw new ApiError(500); };
    });
    await zoom();
    await page.see('main button', 'Retry');
    const failed = await page.run(() => location.hash);
    ok(await hidden());
    await page.run(() => [...document.querySelectorAll('main button')].find(b => b.textContent.includes('Retry')).click());
    await page.see(undo, 'Zoom out');
    same(await page.run(() => location.hash), failed);
    await page.click(undo);
    await page.see(undo, 'Back to 7d');
    await page.click(undo);
    await page.see('main:not([aria-busy]) .seg button.on', '7d');
    same(await page.run(() => location.hash), '#/overview?window=7d');
  } },

  // Let the retained tail of one fixed URL expire with a tooltip open.
  { name: 'overview-zoom-expiry', views: only('desktop-dark'), async run(page) {
    await page.goto('/?mock=waiting#/overview');
    await page.see('.runner-states');
    const hash = await page.run(() => {
      const cutoff = Math.floor(Date.now() / 1000) * 1000 - 7 * 86400000;
      const iso = t => new Date(t).toISOString().replace('.000Z', 'Z');
      location.hash = '#/overview?' + new URLSearchParams({ window: '7d', from: iso(cutoff - 3600000), to: iso(cutoff + 60000) });
      return location.hash;
    });
    await page.see('.samples-kept-line');
    const jobs = () => page.run(() => document.querySelector('.custom .stat-value').textContent);
    const before = await jobs();
    ok(parseInt(before, 10) > 0);
    await page.run(() => document.querySelector('.runner-states').showPoint(0));
    await page.see('.spark-tip');
    await page.run(() => {
      const now = Date.now();
      Date.now = () => now + 120000;
      document.dispatchEvent(new Event('visibilitychange'));
    });
    await page.see('main', 'Samples expired');
    same(await page.run(() => location.hash), hash);
    same(await jobs(), before);
    ok(await page.run(() => !document.querySelector('.spark-tip:not([hidden])')));
  } },

  { name: 'overview-window-cards', views: VIEWS, async run(page, env) {
    const CARD = '.stat-grid.five > .stat';
    const level = () => page.run(s => {
      const rows = Object.values(Object.groupBy([...document.querySelectorAll(s)].map(e => e.getBoundingClientRect()), r => Math.round(r.top)));
      return [rows.map(r => r.length).join('+'), rows.every(r => Math.max(...r.map(x => x.height)) - Math.min(...r.map(x => x.height)) < 1)];
    }, CARD);
    const want = innerWidth => [innerWidth > 600 ? '3+2' : '1+1+1+1+1', true];
    await page.goto('/?mock=waiting#/overview');
    await page.see('[data-scope="tile:Job length"] .stat-ladder', 'p99');
    await page.check();
    same(await level(), want(await page.run(() => innerWidth)));
    same(await page.run(s => document.querySelectorAll(`${s} .fold`).length, CARD), 0);
    await env.shot('cards');
    await page.run(s => document.querySelector(`${s}[data-scope="tile:Queue time"] .infotip-btn`).click(), CARD);
    await page.see(`${CARD}[data-scope="tile:Queue time"] .infotip-pop:not([hidden]) .stat-fact`, 'Average');
  } },

  // Costs: the card, the tables, and a price added, saved and removed.
  { name: 'costs', views: VIEWS, async run(page, env) {
    const SAID = '#costs-said', ROWS = '#costs .cost-row', LAST = `${ROWS}:last-child`;
    await page.goto('/?mock=costs#/overview');
    await page.see('[data-scope="tile:Cost"] .stat-ladder', 'month');
    await page.see('main', 'Daily cost limit reached');
    await page.check();
    await env.shot('overview');
    await page.click('[data-scope="tile:Cost"] a.stat-value');
    await page.see('[data-scope="panel:Storage"]', 'attached to nothing');
    await page.check();
    await page.run(() => document.querySelector('[data-scope="panel:Cost by machine"]').scrollIntoView());
    await env.shot('capacity');
    await page.run(() => document.querySelector('[data-scope="panel:Cloud bill"]').scrollIntoView());
    await env.shot('bill');
    await page.click('[data-scope="panel:Cost by machine"] .panel-head a');
    await page.see(`${ROWS} summary`, 'box-*');
    await page.see('.ca-tokens tbody tr');
    await page.check();
    const count = () => page.run(s => document.querySelectorAll(s).length, ROWS);
    const had = await count();
    await page.click('#costs .cost-rows + .row button');
    ok((await page.focus('Add price')).startsWith('input#cost-f'), 'Add price puts the focus in the new row');
    await page.click('#costs-save');
    await page.see(SAID, `price row ${had + 1}: name at least one machine`);
    await page.click(`${LAST} input`);
    await page.type('new-1, new-2');
    await env.shot('settings');
    await page.click('#costs-save');
    await page.see(SAID, 'Saved.');
    same([await count(), await page.run(s => document.querySelector(s).textContent, `${LAST} summary .mono`)], [had + 1, 'new-1, new-2']);
    await page.click(`${LAST} summary`);
    await page.click(`${LAST} > .row:last-child button:last-child`);
    await page.click('#costs-save');
    await page.see(SAID, 'Saved.');
    same(await count(), had);
    // The import takes four columns of an export and says what it read.
    const choose = text => page.run((s, t) => {
      const d = new DataTransfer(), e = document.querySelector(s);
      d.items.add(new File([t], 'costs.csv', { type: 'text/csv' }));
      e.files = d.files;
      e.dispatchEvent(new Event('change', { bubbles: true }));
    }, '#bill-file', text);
    await choose('Date,ServiceName\n2026-05-09,Storage\n');
    await page.see('#bill-said', 'Missing: ResourceLocation, CostUSD.');
    await choose('Date,ServiceName,ResourceLocation,CostUSD\n2026-05-08,Storage,eastus,1.5\n2026-05-09,Storage,eastus,2\n');
    await page.see('#bill-said', 'Imported 2 days, 8 May to 9 May: $3.50.');
    await page.run(s => document.querySelector(s).scrollIntoView({ block: 'center' }), '#bill-said');
    await env.shot('import');
  } },

  // Alarms: the steps from nothing to alarms that are on, each with what the
  // card says after it, and the states that need something.
  { name: 'alarms', views: VIEWS, async run(page, env) {
    const SAID = '#alarms-said', NEXT = '#alarms-next';
    await settings(page, '1');
    const shot = async name => {
      await page.check();
      await page.run(() => document.querySelector('#alarms').scrollIntoView({ block: 'start' }));
      await env.shot(name);
    };
    await page.see('#alarms-not-yet', 'No alarms are sent yet.');
    await page.see(NEXT, 'Next: the bot.');
    await shot('start');
    await page.click('#alarms-token');
    await page.type(`1234567890:${'OBVIOUSLY-FAKE-'.repeat(2)}`);
    await page.click('#alarms-save');
    await page.see(SAID, 'Telegram knows this token.');
    await page.see(NEXT, 'Next: the group.');
    await shot('bot');
    await page.click('#alarms-group');
    await page.see('#alarms-link', 'Open Telegram');
    await page.see(SAID, 'Found the group “CI alarms”.');
    await page.see(NEXT, 'Next: the test message.');
    await shot('group');
    await page.click('#alarms-test');
    await page.see(SAID, 'Telegram confirmed the message.');
    await page.see(NEXT, 'Next: switch the alarms on.');
    await shot('tested');
    await page.click('#alarms-on');
    await page.see('#alarms-not-yet', 'Alarms are on.');
    await page.see(NEXT, 'Alarms go to the group.');
    await page.click('#alarms-names summary');
    await page.click('#alarms-name-m_2');
    await page.type('Long one');
    await page.click('#alarms-names-save');
    await page.see('#alarms-names-said', 'Saved.');
    await shot('on');
    // With a group, turning the alarms away asks for the password.
    await page.click('#alarms-group');
    await page.see(DIALOG, 'and no longer to “CI alarms”.');
    await env.shot('password');
    await escape(page);
    await page.click('#alarms-off');
    await page.see(DIALOG, 'Nobody is told of an alarm any more');
    await env.shot('switch-off');
    await escape(page);
    await page.click('#alarms-remove');
    await page.see(DIALOG, 'The server forgets the token and the group.');
    await page.type('demo');
    await page.press('Enter', 13);
    await page.see(SAID, 'To end it, send /revoke to @BotFather.');
    await page.see(NEXT, 'Next: the bot.');
  } },
  ...[['alarmsgroup', '#alarms-link', 'Open Telegram'], ['alarmsfail', '#alarms-check', 'The bot isn\'t in the group any more'], ['alarmsmoved', '#alarms-moved', 'Telegram gave it a new ID'],
    ['alarmstoken', '#alarms-refused', 'Telegram doesn\'t accept the token'], ['alarmstest', '#alarms-untold', 'not confirmed: Telegram refused the message, though the bot is in the group'], ['alarmswaiting', '#alarms-late-step', 'The last message wasn\'t confirmed.'], ['alarmslate', '#alarms-late', 'Alarms may be missing.'], ['alarmsexpired', '#alarms-ended', 'The link has expired.'], ['alarmschannel', '#alarms-ended', 'posted in a channel']].map(([mock, part, words]) => ({ name: `alarms-${mock}`, views: VIEWS, async run(page, env) {
    await settings(page, mock);
    await page.see(part, words);
    await page.check();
    await page.run(() => document.querySelector('#alarms').scrollIntoView({ block: 'start' }));
    await env.shot('settings');
  } })),

  // The dry run on the Overview is one line at its end, which leads to the panel.
  { name: 'overview-dry-run', views: VIEWS, async run(page, env) {
    await page.goto('/?mock=burst#/overview');
    await page.see(LINE, 'Dry run: nothing is started.');
    await page.check();
    same(await page.run(s => { const e = document.querySelector(s); return [e.parentElement.id, e.nextElementSibling, [...document.querySelectorAll('h2')].filter(x => /on-demand|would start/i.test(x.textContent)).length]; }, LINE), ['main', null, 0]);
    await env.shot('overview');
    await page.click(`${LINE} a`);
    await page.see(`${DRY_RUN} table`, 'Would start');
    await page.see('.ca-tokens tbody tr');
    await page.check();
    same(await page.focus('Details'), 'section#burst-dry-run');
    ok(await page.run(s => { const y = document.querySelector(s).getBoundingClientRect().top; return y > -1 && y < innerHeight / 2; }, DRY_RUN), 'the panel is in view');
    await env.shot('settings');
  } },

  // Jobs that GitHub gave up on, and a repository where it won't say (#910).
  { name: 'overview-job-not-taken', views: VIEWS, async run(page, env) {
    await page.goto('/?mock=nottaken#/overview');
    await page.see('main', 'GitHub gave up on a job: no runner took it');
    await page.see('main', "Can't tell when GitHub gives up on a job: the GitHub App needs Checks: read");
    await page.see('main', '3 jobs not checked');
    await page.check();
    same(await page.run(() => ['41', '42'].map(id => document.querySelectorAll(`main a[href="#/jobs/${id}"]`).length)), [1, 1]);
    await env.shot('warnings');
  } },

  // Make it run suggests the line that the repo's runners take: their own label
  // alone when they have none of GitHub's defaults.
  ...[['fleetbare', '[size-s]'], ['fleetdone', '[self-hosted, macOS, ARM64, size-s]']].map(([mock, line]) => ({ name: `make-it-run-${mock}`, views: only('desktop-light', 'phone-dark'), async run(page, env) {
    await page.goto(`/?mock=${mock}#/repos/acme/web`);
    await page.see('.fleet-make', `runs-on: ${line}`);
    await page.check();
    const lines = await page.run(() => [...new Set(document.querySelector('.fleet-make').textContent.match(/runs-on: \[[^\]]*\]/g))]);
    same(lines.filter(l => l !== 'runs-on: [self-hosted, agentsmith]'), [`runs-on: ${line}`]);
    await env.shot('line');
  } })),

  // A job's page, by a click on its row, and back to the list as it was.
  { name: 'job-details', views: VIEWS, async run(page, env) {
    const ROW = '[data-scope^="job:"]', FACTS = '.job-facts';
    const hash = () => page.run(() => location.hash);
    const job = async (list, words) => {
      await page.goto('about:blank'); // only the hash would change
      await page.goto(`/?mock=1${list}`);
      await page.see(`${ROW} .job-name`);
      await page.check();
      same(await page.run(s => { const a = document.querySelector(s).getBoundingClientRect(), td = document.querySelector(s).closest('td').getBoundingClientRect(); return a.width > 0 && a.right <= td.right + 1; }, `${ROW} .job-gh`), true, 'the link to GitHub is not cut off');
      const name = await page.run(s => document.querySelector(s).textContent, `${ROW} .job-name`);
      await page.click(`${ROW} td:nth-child(${list.includes('#/overview') ? 1 : 4})`); // no link there
      await page.see('.mhead h1', name);
      for (const w of words) await page.see(FACTS, w);
      await page.check();
    };
    await job('#/jobs?status=queued&window=7d', ['No runner yet: it waits for one with its labels.', 'Not started yet']);
    await env.shot('waiting');
    await page.run(() => history.back());
    await page.see(`${ROW} .job-name`);
    same(await hash(), '#/jobs?status=queued&window=7d');
    // 'Started by', or 'First started by' when the newest mock job is a re-run: the mock follows the clock.
    await job('#/jobs?conclusion=success&provider=fleet&window=7d', ['tarted by', 'Finished', 'Duration']);
    await page.click('.why-here summary');
    await page.see('.why-body', '.');
    await page.run(() => { // what the 30 s refresh does, at once
      document.querySelector('.why-here').old = true;
      document.dispatchEvent(new Event('visibilitychange'));
    });
    await page.wait('the refresh', () => !document.querySelector('.why-here').old);
    await page.see('.why-body', '.');
    same(await page.run(() => document.activeElement.textContent), 'Why here?', 'a refresh keeps the focus');
    await env.shot('finished');
    await job('#/overview', ['Labels asked for']);
    for (const [id, words] of [[7, 'did not run again'], [10, 'GitHub sync paused'], [99, 'Job not found.']]) {
      await page.run(i => { location.hash = `#/jobs/${i}`; }, id);
      await page.see('#main', words);
      await env.shot(`job-${id}`);
    }
    // Removed while its page is open: the next refresh says so.
    await page.run(() => { location.hash = '#/jobs/3'; });
    await page.see(FACTS, 'from a fork');
    await page.run(() => import('/js/api.js').then(({ api, ApiError }) => {
      api.job = () => Promise.reject(new ApiError(404, 'not_found', 'not found'));
      document.dispatchEvent(new Event('visibilitychange'));
    }));
    await page.see('#main', 'Job not found.');
  } },

  // The real server: a save that asks for the password, and "on" refused. The
  // button turns operate on in the first view and off again in the second.
  { name: 'password', server: true, views: only('desktop-light', 'phone-dark'), async run(page, env) {
    await signIn(page, env.password);
    await env.shot('settings');
    const button = () => page.run(() => document.querySelector('#ca-operate').textContent);
    const stored = () => page.run(() => fetch('/api/ui/settings').then(r => r.json()).then(s => s.mcp_operate));
    const was = await stored(), label = on => (on ? 'Disable operate' : 'Enable operate');
    same(await button(), label(was));

    await page.click('#ca-operate');
    await page.see(DIALOG);
    await page.press('Escape', 27);
    await page.wait('the dialog closes', s => !document.querySelector(s), DIALOG);
    same(await page.focus('Esc'), 'button#ca-operate');

    await page.click('#ca-operate');
    await page.see(DIALOG);
    page.statuses = [401]; // the wrong password
    await page.type('not-the-password');
    await page.press('Enter', 13);
    await page.see(`${DIALOG} [role=alert]`, 'Wrong admin password.');
    page.statuses = [];
    ok((await page.focus('a wrong password')).startsWith('input#cpw-'), 'a wrong password puts the focus back in the field');
    same([await stored(), await button()], [was, label(was)]);
    await env.shot('wrong-password');

    await page.type(env.password);
    await page.click(`${DIALOG} button[type=submit]`);
    await page.wait('the dialog closes', s => !document.querySelector(s), DIALOG);
    same(await page.focus('the right password'), 'button#ca-operate');
    same([await stored(), await button()], [!was, label(!was)]);

    same(await page.run(() => [...document.querySelector('#burst-mode').options].map(o => o.value)), ['off', 'dry_run']);
    page.statuses = [409];
    same(await page.run(async password => {
      const call = (method, body) => fetch('/api/ui/settings', { method, headers: { 'Content-Type': 'application/json' }, body: body && JSON.stringify(body) }).then(async r => [r.status, await r.json()]);
      const [, { burst }] = await call('GET');
      const [status, out] = await call('PATCH', { burst: { ...burst, mode: 'on' }, password, confirm_limits: true });
      return [status, out.error?.code, (await call('GET'))[1].burst.mode];
    }, env.password), [409, 'burst_unavailable', 'off']);
    page.statuses = [];

    await page.run(() => { window.before = true; location.reload(); });
    await page.wait('the reload', () => !window.before);
    await page.see('.ca-list', 'No tokens.');
    same(await button(), label(!was));
  } },

  // The card that starts and stops machines: each state of ?mock= with the words
  // its first part must have, its buttons, and the folded part open. The dry run
  // and both switches on are looked at in every view, the other states in one
  // each, so that the whole check stays inside its time. The pictures are the
  // card's screenshots.
  ...SCALER_STATES.map(([mock, words, buttons, ...views]) => ({ name: `scaler-${mock}`, views: only(...views), async run(page, env) {
    await settings(page, mock);
    await page.see(SCALER_STATE, words);
    await page.check();
    same(await page.run(s => [...document.querySelectorAll(`${s} button[id^=scaler-]`)].filter(b => b.checkVisibility()).map(b => b.textContent + (b.disabled ? ' (off)' : '')), SCALER), buttons);
    await page.click(`${SCALER} .fold-toggle`);
    await page.see(`${SCALER} [data-scope=scaler-wait]`, 'Wait before a start');
    // Removed machines are called by their last name, each by itself.
    if (mock === 'scalerremoved') same(await page.run(s => [...document.querySelectorAll(`${s} [data-scope=scaler-alerts] strong`)].filter(e => e.checkVisibility()).map(e => e.textContent), SCALER), ['build-5 (removed): ', 'build-5 (removed): ']);
    // No table is cut off at the side: on a phone its rows stack.
    same(await page.run(s => [...document.querySelectorAll(`${s} .table-wrap`)].filter(w => w.scrollWidth > w.clientWidth + 1).length, SCALER), 0);
    // Actions from yesterday show their date visibly.
    if (!['scaleroff', 'scalerfail'].includes(mock)) {
      same(await page.run(s => [...document.querySelectorAll(`${s} .scaler-actions .scaler-day`)].some(e => e.checkVisibility() && /\S/.test(e.textContent)), SCALER), true);
    }
    await env.shot('settings');
  } })),

  // Offset timezone (e.g. UTC+13:45) wraps clock and zone cleanly on desktop.
  { name: 'scaler-offset-zone', views: only('desktop-light'), async run(page, env) {
    await page.tz('Pacific/Chatham');
    await settings(page, 'scalerboth');
    await page.click(`${SCALER} .fold-toggle`);
    await page.see(`${SCALER} [data-scope=scaler-wait]`, 'Wait before a start');
    same(await page.run(s => [...document.querySelectorAll(`${s} .table-wrap`)].filter(w => w.scrollWidth > w.clientWidth + 1).length, SCALER), 0);
    same(await page.run(s => [...document.querySelectorAll(`${s} .scaler-actions .scaler-day`)].some(e => e.checkVisibility() && /\S/.test(e.textContent)), SCALER), true);
    await env.shot('settings');
  } },

  // A gate that fails: the server's reason is in the dialog and then in the
  // card, with what to do, and nothing is turned on.
  { name: 'scaler-gate-refused', views: only('desktop-dark', 'phone-light'), async run(page, env) {
    await settings(page, 'scalergate');
    await page.see(SCALER_STATE, 'Dry run');
    await page.check();
    await page.click('#scaler-stops-on');
    await page.see(DIALOG, 'Turn on stops');
    await page.type('made-up');
    await page.press('Enter', 13);
    await page.see(`${DIALOG} .cpw-err`, 'GitHub is read with a personal login or token.');
    await env.shot('dialog');
    await page.click(`${DIALOG} .dlg-actions button:first-child`);
    await page.see('#scaler-said', 'Not turned on: GitHub is read with a personal login or token. Set up the GitHub App token source first.');
    same(await page.run(s => document.querySelectorAll(`${s} [data-scope=scaler-gates]`).length, SCALER), 0); // the reason is said once
    await page.see(SCALER_STATE, 'Dry run');
    await page.check();
    same(await page.focus('Cancel'), 'button#scaler-stops-on'); // back on the button that opened the dialog
    await env.shot('settings');
  } },

  // Switch off is one click, without a dialog, and the focus stays in the card.
  { name: 'scaler-switch-off', views: only('desktop-light', 'phone-dark'), async run(page, env) {
    await settings(page, 'scalerboth');
    await page.see(`${SCALER} [data-scope=scaler-off-help]`, 'Nothing new is started or stopped. What was already sent to Azure finishes.');
    await page.check();
    await page.click('#scaler-off');
    await page.see('#scaler-said', 'Switched off. Nothing new is started or stopped.');
    await page.see(SCALER_STATE, 'Off');
    await page.check();
    same(await page.run(() => !!document.querySelector('dialog[open]') || !!document.querySelector('#scaler-off')), false);
    same(await page.focus('Switch off'), 'div#scaler-said');
    await env.shot('settings');
  } },

  ...STATES.map(([mock, line, ...views]) => ({ name: `vm-state-${mock}`, views: only(...views), async run(page, env) {
    await settings(page, mock);
    await page.see(`${STATE} .burst-line`, line);
    if (/\d cloud VM/.test(line)) {
      await page.click(`${STATE} .fold-toggle`);
      await page.see(`${STATE} table`, 'asb-mock-1');
      same(await page.run(unreadable, `${STATE} table`), []);
    }
    await env.shot('settings');
  } })),

  // The check itself, on the real card: when nothing sets the focus after
  // Resume, whose button is then gone, that must be noticed.
  { name: 'self-test-focus', views: only('phone-light'), async run(page) {
    await settings(page, 'burstpaused');
    await page.click(RESUME);
    await page.see(DIALOG);
    await page.type('made-up');
    await page.run(() => { HTMLElement.prototype.focus = () => {}; });
    await page.press('Enter', 13);
    await page.see(SAID, 'Resumed.');
    await page.check();
    await page.focus('Resume');
    same(page.problems.splice(0), ['no visible element has the focus after Resume']);
  } },

  { name: 'vm-actions', views: only('phone-light'), async run(page, env) {
    await settings(page, 'burstpaused');
    await page.click(RESUME);
    await page.see(DIALOG, 'New cloud VMs may start again');
    await env.shot('resume');
    await escape(page);
    same(await focused(page, 'Resume, Esc'), 'Resume…');
    await page.click(RESUME);
    await confirm(page, 'wrong');
    await page.see(`${DIALOG} [role=alert]`, 'Wrong admin password.');
    await confirm(page, 'made-up');
    await page.see(SAID, 'Resumed.');
    same(await focused(page, 'Resume'), 'Resumed.');

    await settings(page, 'burston');
    await page.click(DELETE);
    await page.see(DIALOG, 'Every cloud VM is to be deleted');
    await env.shot('delete-all');
    await escape(page);
    same(await focused(page, 'Delete all, Esc'), 'Delete all…');
    await page.click(DELETE);
    await confirm(page, 'made-up');
    await page.see(SAID, 'Deleting 2 cloud VMs.');
    ok((await focused(page, 'Delete all')).startsWith('Deleting 2 cloud VMs.'));
    await page.see(`${STATE} .burst-line`, 'Paused: No new VM starts since ');
    await env.shot('deleting');

    // The answer is an error: the state is read again, so the button is gone.
    await settings(page, 'burstfail');
    await page.click(DELETE);
    await confirm(page, 'made-up');
    await page.see(`${DIALOG} [role=alert]`, 'could not be read');
    await escape(page);
    ok((await focused(page, 'Delete all failed')).startsWith('Unknown: '));

    // Nothing to say: the button that was pressed is drawn anew in a fold.
    await settings(page, 'burst');
    await page.click(`${NONE} .fold-toggle`);
    await page.click(`${NONE} button.link`);
    ok((await focused(page, 'Check again')).endsWith('Cloud VMs'));
  } },

  // In the usual case of no VM, the first answer moves nothing that can be clicked.
  { name: 'on-demand-first-answer', views: only('phone-light'), async run(page) {
    await settings(page, 'burst');
    await page.run(() => { location.hash = '#/repos'; });
    await page.wait('the card is gone', () => !document.querySelector('#burst'));
    const [before, after] = await page.run(async none => {
      Math.random = () => 0.99; // the mock's slowest answer: 230 ms
      const at = async want => {
        for (const end = Date.now() + 5000; Date.now() < end; await new Promise(r => setTimeout(r, 5))) {
          const last = document.querySelector(`${none} .fold-toggle`);
          if (!last || !want(last.textContent)) continue;
          const card = document.querySelector('#burst'), y = card.getBoundingClientRect().top;
          return { height: card.offsetHeight, tops: [...card.querySelectorAll('button, input, select')].filter(e => e.checkVisibility())
            .map(e => [e.id || (e === last ? 'last' : e.textContent), e.getBoundingClientRect().top - y]) };
        }
        return null;
      };
      location.hash = '#/settings';
      return [await at(t => t.includes('Reading whether')), await at(t => t.includes('Cloud VMs'))];
    }, NONE);
    ok(before?.tops.some(([name]) => name.includes('Azure')), 'seen before the first answer');
    same(after, before);
  } },

  { name: 'azure-form', views: only('desktop-dark', 'phone-light'), async run(page, env) {
    await settings(page, 'burst');
    await page.run(() => { Math.random = () => 0.99; }); // the mock's slowest answer: 230 ms
    await page.click(`${AZURE} .fold-toggle`);
    await page.see(AZURE, 'Client secret: not stored.');
    await page.see(AZURE, 'set-credential github < github-token.txt');
    // What differs between the two commands is in view, and Save keeps off them.
    same(await page.run(sel => [...document.querySelectorAll(`${sel} pre`)].map(pre => {
      const word = /(?<=set-credential )\w+/.exec(pre.textContent), text = document.createRange(), box = pre.getBoundingClientRect();
      text.setStart(pre.firstChild, word.index);
      text.setEnd(pre.firstChild, word.index + word[0].length);
      const r = text.getBoundingClientRect();
      return [word[0], r.left >= box.left && r.right <= box.right && r.top >= box.top && r.bottom <= box.bottom];
    }), AZURE), [['azure', true], ['github', true]]);
    const gap = await page.run(sel => document.querySelector('#burst-save').getBoundingClientRect().top - document.querySelector(sel).getBoundingClientRect().bottom, AZURE);
    ok(gap >= 8, `Save is ${gap} px below the Azure fold`);
    for (const [name, text] of Object.entries(FIELDS)) await fill(page, `azure-${name}`, text);

    // Enter saves; what is typed while that runs stays, in the same field.
    // The answer to it takes 790 ms, so that a busy machine is not too slow.
    await page.run(() => { document.activeElement.mine = true; Math.random = () => 5; });
    await page.press('Enter', 13);
    await page.type('9');
    ok(await page.run(() => document.querySelector('#burst-save').disabled), 'the save was still running');
    await page.run(() => { Math.random = () => 0.99; });
    await page.see(FORM_SAID, 'Saved.');
    await page.check();
    same(await page.focus('Enter in a field'), 'input#burst-azure-image_id');
    ok(await page.run(() => document.activeElement.mine), 'the field was rebuilt');
    same(await azureValues(page), { ...FIELDS, image_id: `${FIELDS.image_id}9` });
    await page.see(AZURE, 'Azure: set');

    await fill(page, 'azure-image_id', FIELDS.image_id);
    await page.click('#burst-save'); // back to what is stored
    await page.see(FORM_SAID, 'Nothing was changed.');
    await fill(page, 'azure-region', 'northeurope');
    await page.click('#burst-save');
    await page.see(FORM_SAID, 'Saved.');
    await page.check();
    same(await page.focus('Save'), 'button#burst-save');
    await env.shot('saved');

    // Remove, taken back, then for good: that empties the fields.
    await page.click('#burst-azure-remove');
    await page.see(AZURE, 'Removed when you save.');
    await page.click('#burst-azure-remove');
    same(await azureValues(page), { ...FIELDS, region: 'northeurope' });
    await page.click('#burst-azure-remove');
    await page.click('#burst-save');
    await page.see(AZURE, 'Azure: not set');
    same([...new Set(Object.values(await azureValues(page)))], ['']);
    await page.check();
    same(await page.focus('Remove and Save'), 'button#burst-save');

    // While it is on, a save asks for the password and shows the cost.
    await settings(page, 'burston');
    await page.click(`${AZURE} .fold-toggle`);
    await page.see(AZURE, 'Client secret: stored');
    await page.see(AZURE, 'GitHub token: stored');
    await fill(page, 'max', '5');
    await page.click('#burst-save');
    await page.see(DIALOG, 'At most 5 VMs at once');
    await env.shot('save-while-on');
    await escape(page);
    same([await page.focus('Save, Esc'), await value(page, 'max')], ['button#burst-save', '5']);
  } },

  // The form over the real server. Last, as it leaves settings there.
  { name: 'azure-form-server', server: true, views: only('phone-light'), async run(page, env) {
    await signIn(page, env.password);
    await page.click(`${AZURE} .fold-toggle`);
    await page.see(AZURE, 'Client secret: not stored.');
    for (const [name, text] of Object.entries(FIELDS)) await fill(page, `azure-${name}`, name === 'tenant_id' ? 'example.com' : text);
    page.statuses = [400];
    await page.click('#burst-save');
    await page.see(FORM_SAID, 'Tenant ID is missing or not valid.');
    await page.see(`${AZURE} .field .msg`, 'Tenant ID is missing or not valid.');
    await page.check();
    same(await page.focus('a refused field'), 'input#burst-azure-tenant_id');
    same(await azureValues(page), { ...FIELDS, tenant_id: 'example.com' });
    await env.shot('refused');
    page.statuses = [];
    await fill(page, 'azure-tenant_id', ID);
    await page.click('#burst-save');
    await page.see(FORM_SAID, 'Saved.');

    for (const [name, secret] of Object.entries(SECRETS)) await env.credential(name, secret);
    await page.click(`${NONE} .fold-toggle`);
    await page.click(`${NONE} button.link`); // Check again
    await page.see(AZURE, 'Client secret: stored');
    await page.see(AZURE, 'GitHub token: stored');
    await noSecret(page, ...Object.values(SECRETS), env.password);
    await env.shot('stored');

    // This version does not offer "On", so the check adds it to the list: the
    // password and the refusal are then the server's own.
    await page.run(() => { const s = document.querySelector('#burst-mode'); s.add(new Option('On', 'on')); s.value = 'on'; });
    await fill(page, 'max', '3');
    await page.click('#burst-save');
    await page.see(DIALOG, 'At most 3 VMs at once');
    page.statuses = [401];
    await confirm(page, 'not-the-password');
    await page.see(`${DIALOG} [role=alert]`, 'Wrong admin password.');
    page.statuses = [409];
    await confirm(page, env.password);
    await page.see(`${DIALOG} [role=alert]`, 'can only show what it would start');
    page.statuses = [];
    await escape(page);
    await page.see(FORM_SAID, 'can only show what it would start');
    await page.check();
    same(await page.focus('a refused save'), 'button#burst-save');
    same([await value(page, 'mode'), await value(page, 'max'), await azureValues(page)], ['on', '3', FIELDS]);
    await noSecret(page, ...Object.values(SECRETS), env.password);
    await env.shot('on-refused');

    await page.run(() => { window.before = true; location.reload(); });
    await page.wait('the reload', () => !window.before);
    await page.see(AZURE, 'Azure: set');
    same([await value(page, 'mode'), await value(page, 'max'), await azureValues(page)], ['off', '6', FIELDS]);
    await noSecret(page, ...Object.values(SECRETS), env.password);
  } },
];
