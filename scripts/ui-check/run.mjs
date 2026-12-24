// run.mjs AGENTSMITH CHROME TMPDIR SHOTSDIR: start our server on loopback with a
// new data dir and a password made here, open the dashboard in headless
// Chromium, and go through scenarios.mjs, several at a time. Screenshots go to SHOTSDIR, also of
// what failed. The browser's only way out is a proxy that does not exist; a
// server that calls another machine through a proxy fails the check.
import { spawn } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { once } from 'node:events';
import { mkdir } from 'node:fs/promises';
import { createServer } from 'node:net';
import { join, resolve } from 'node:path';
import { lanes, launch, until } from './browser.mjs';
import { SCENARIOS } from './scenarios.mjs';

const [bin, chrome, tmp, shots] = process.argv.slice(2).map(p => resolve(p));
const data = join(tmp, 'data');
const children = [];
const AT_ONCE = 3; // pages
let failed = 0; // problems of the whole run
const fail = text => { failed++; console.log(`FAIL ${text}`); };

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

// listen is a listener on a free loopback port.
const listen = async onConnection => {
  const s = createServer(onConnection).listen(0, '127.0.0.1');
  await once(s, 'listening');
  return s;
};

async function serve(password) {
  // A trap in place of a proxy: the server has no reason to call anybody.
  const trap = await listen(c => { fail('the server called another machine'); c.destroy(); });
  trap.unref();
  const free = await listen();
  const address = `127.0.0.1:${free.address().port}`;
  await new Promise(done => { free.close(done); });
  const proxy = `http://127.0.0.1:${trap.address().port}`;

  const init = start(bin, ['server', 'init', '--data-dir', data, '--listen', address, '--password-stdin']);
  let said = '';
  init.stderr.on('data', d => { said = (said + d).slice(-4000); });
  init.stdin.end(password);
  const [code] = await once(init, 'exit');
  if (code) throw new Error(`server init ended with ${code}: ${said}`);

  const server = start(bin, ['server', 'run', '--data-dir', data], { HTTP_PROXY: proxy, HTTPS_PROXY: proxy });
  let log = '';
  server.stderr.on('data', d => { log = (log + d).slice(-4000); });
  await until(() => {
    if (server.exitCode !== null) throw new Error(`the server stopped: ${log}`);
    return fetch(`http://${address}/`).then(r => r.ok, () => false);
  }, 'the server starts', 20_000);
  return `http://${address}`;
}

// credential stores a made-up credential of on-demand VMs, name azure or
// github, as an admin does: with the command on the server.
async function credential(name, value) {
  const c = start(bin, ['server', 'burst', 'set-credential', name, '--data-dir', data]);
  let said = '';
  c.stderr.on('data', d => { said = (said + d).slice(-4000); });
  c.stdin.end(value);
  const [code, signal] = await once(c, 'close'); // after its last words
  if (code !== 0) throw new Error(`set-credential ${name} ended with ${code ?? signal}: ${said.replaceAll(value, '***')}`);
}

// check goes through one scenario in one view, in a page of its own. It never
// rejects: what is wrong is reported under its own name, and the others go on.
async function check(browser, s, view, env) {
  const name = `${s.name} ${view.name}`, began = Date.now();
  let page = { problems: [] }, bad = 0;
  const report = () => { for (const p of page.problems.splice(0)) { bad++; fail(`${name}: ${p.replaceAll(env.password, '***')}`); } };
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
  const origin = await serve(password);
  const browser = await launch(chrome, join(tmp, 'profile'), origin, start);
  const all = SCENARIOS.flatMap(s => s.views.map(view => [s, view]));
  let waiting = all.length;
  const run = async ([s, view]) => { waiting--; await check(browser, s, view, { password, credential }); };
  const alive = () => !browser.dead;
  // Those on the real server share its state: one after another, in one lane.
  const server = all.filter(([s]) => s.server), mock = all.filter(([s]) => !s.server);
  await lanes(AT_ONCE, [() => lanes(1, server.map(x => () => run(x)), alive), ...mock.map(x => () => run(x))], alive);
  if (waiting) fail(`the browser is gone, ${waiting} runs were not started`);
}

await main().catch(e => fail(e.message));
console.log(failed ? `ui-check: ${failed} problems` : 'ui-check: ok');
process.exit(failed ? 1 : 0);
