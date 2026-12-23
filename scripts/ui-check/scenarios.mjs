// What the browser check looks at. A scenario is { name, views, run }: run(page,
// env) acts on a new page and throws when something is wrong. env is { password,
// shot(name) }. The mock (?mock=…) answers in the page; without it the real
// server does, whose state is kept from one run to the next.
import { deepStrictEqual as same, ok } from 'node:assert/strict';
import { VIEWS } from './browser.mjs';

const only = (...names) => VIEWS.filter(v => names.includes(v.name));
const DIALOG = '#confirm-password';

async function settings(page, mock) {
  await page.goto(`/?mock=${mock}#/settings`);
  await page.see('#burst h2', 'On-demand runners');
  await page.see('.ca-tokens tbody tr'); // the list comes with a second answer
}

async function signIn(page, password) {
  page.statuses = [401]; // not signed in yet
  await page.goto('/#/settings');
  await page.click('#pw');
  await page.type(password);
  await page.press('Enter', 13);
  await page.see('.ca-list', 'No tokens.');
  page.statuses = [];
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
    await page.see('#burst .msg', 'Nothing was changed.');
  } },

  // The real server: a save that asks for the password, and "on" refused. The
  // button turns operate on in the first view and off again in the second.
  { name: 'password', views: only('desktop-light', 'phone-dark'), async run(page, env) {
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
];
