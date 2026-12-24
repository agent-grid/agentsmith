// run.mjs AGENTSMITH CHROME TMPDIR SHOTSDIR: start our server on loopback with a
// new data dir and a password made here, open the dashboard in headless
// Chromium, and go through scenarios.mjs, several at a time. Screenshots go to SHOTSDIR, also of
// what failed. The browser's only way out is a proxy that does not exist; a
// server that calls another machine through a proxy fails the check.
import { spawn } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { mkdir } from 'node:fs/promises';
import { join, resolve } from 'node:path';
import { setTimeout as sleep } from 'node:timers/promises';
import { lanes, launch } from './browser.mjs';
import { SCENARIOS } from './scenarios.mjs';
import { finish, serve, trap } from './server.mjs';

const [bin, chrome, tmp, shots] = process.argv.slice(2).map(p => resolve(p));
const data = join(tmp, 'data');
const children = [];
const AT_ONCE = 3; // pages
let failed = 0; // problems of the whole run
const secrets = new Set(); // what is made here to sign in or to be stored: never printed
const mask = text => [...secrets].reduce((t, s) => t.replaceAll(s, '***'), text);
const fail = text => { failed++; console.log(`FAIL ${mask(text)}`); };

// quit ends the run, and all that it started.
const quit = () => {
  console.log(failed ? `ui-check: ${failed} problems` : 'ui-check: ok');
  process.exit(failed ? 1 : 0);
};

// Each child leads its own process group, so that its helpers stop with it.
const start = (cmd, args, env = {}) => {
  const c = spawn(cmd, args, { detached: true, stdio: ['pipe', 'pipe', 'pipe'], env: { ...process.env, ...env } });
  c.stdout.resume();
  c.stdin.on('error', () => {}); // it ended before it read all: its exit code says so
  c.on('error', e => fail(`${cmd}: ${e.message}`));
  children.push(c);
  return c;
};
const stop = () => { for (const c of children) try { process.kill(-c.pid, 'SIGKILL'); } catch { /* gone already */ } };
process.on('exit', stop);
for (const s of ['SIGTERM', 'SIGINT', 'SIGHUP']) process.on(s, () => process.exit(1));
const reports = new Set(); // each names one page that is open, and what is wrong with it
setTimeout(() => { for (const r of reports) r(); console.log('FAIL the check took longer than 3 minutes'); process.exit(1); }, 180_000).unref();

// ourServer is the origin of our server. When that ends, so does the run: every
// page would only wait for it until its time is up.
async function ourServer(password) {
  const proxy = await trap(what => fail(`the server called another machine: ${what}`));
  secrets.add(new URL(proxy).password);
  return serve({ start, bin, data, password, mask, env: { HTTP_PROXY: proxy, HTTPS_PROXY: proxy },
    ended: text => { fail(text); quit(); } });
}

// credential stores a made-up credential of on-demand VMs, name azure or
// github, as an admin does: with the command on the server.
async function credential(name, value) {
  secrets.add(value);
  await finish(start(bin, ['server', 'burst', 'set-credential', name, '--data-dir', data]), value, `set-credential ${name}`, mask);
}

// check goes through one scenario in one view, in a page of its own. It never
// rejects: what is wrong is reported under its own name, and the others go on.
async function check(browser, s, view, env) {
  const name = `${s.name} ${view.name}`, began = Date.now();
  let page = { problems: [] }, bad = 0;
  const report = () => { for (const p of page.problems.splice(0)) { bad++; fail(`${name}: ${p}`); } };
  const shot = (what, checked) => page.shot(join(shots, `${s.name}-${what}-${view.name}.png`), checked);
  const late = () => { page.problems.push('still running at the time limit'); report(); };
  reports.add(late);
  try {
    page = await browser.open(view);
    await s.run(page, { ...env, shot });
    await page.check(); // also what came after the last step
  } catch (e) {
    page.problems.unshift(e.message);
    report(); // first: the picture may never come
    if (page.shot && !browser.dead) await shot('failed', false).catch(e2 => page.problems.push(`no screenshot: ${e2.message}`));
  }
  report();
  if (!bad) console.log(`ok   ${name} (${Date.now() - began} ms)`);
  if (page.close && !browser.dead) await page.close().catch(e => page.problems.push(`not closed: ${e.message}`));
  report();
  reports.delete(late);
}

async function main() {
  await mkdir(shots, { recursive: true });
  const password = randomBytes(24).toString('base64url');
  secrets.add(password);
  const origin = await ourServer(password);
  const browser = await launch(chrome, join(tmp, 'profile'), origin, start, mask);
  const all = SCENARIOS.flatMap(s => s.views.map(view => [s, view]));
  let waiting = all.length;
  const run = async ([s, view]) => { waiting--; await check(browser, s, view, { password, credential }); };
  const alive = () => !browser.dead;
  // Those on the real server share its state: one after another, in one lane.
  const server = all.filter(([s]) => s.server), mock = all.filter(([s]) => !s.server);
  await lanes(AT_ONCE, [() => lanes(1, server.map(x => () => run(x)), alive), ...mock.map(x => () => run(x))], alive);
  if (browser.dead) fail(await Promise.race([browser.ended, sleep(5000, 'the browser hung up, but did not end')]));
  if (waiting) fail(`the browser is gone, ${waiting} runs were not started`);
}

await main().catch(e => fail(e.message));
quit();
