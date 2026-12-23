// run.mjs AGENTSMITH CHROME TMPDIR SHOTSDIR: start our server on loopback with a
// new data dir and a password made here, open the dashboard in headless
// Chromium, and go through scenarios.mjs. Screenshots go to SHOTSDIR, also of
// what failed. Neither the server nor the browser can reach another machine.
import { spawn } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { once } from 'node:events';
import { mkdir } from 'node:fs/promises';
import { createServer } from 'node:net';
import { join, resolve } from 'node:path';
import { launch, until } from './browser.mjs';
import { SCENARIOS } from './scenarios.mjs';

const [bin, chrome, tmp, shots] = process.argv.slice(2).map(p => resolve(p));
const children = [];
let failed = 0;
const fail = text => { failed++; console.log(`FAIL ${text}`); };

// Each child leads its own process group, so that its helpers stop with it.
const start = (cmd, args, env = {}) => {
  const c = spawn(cmd, args, { detached: true, stdio: ['pipe', 'pipe', 'pipe'], env: { ...process.env, ...env } });
  c.stdout.resume();
  c.on('error', e => fail(`${cmd}: ${e.message}`));
  children.push(c);
  return c;
};
const stop = () => { for (const c of children) try { process.kill(-c.pid, 'SIGKILL'); } catch { /* gone already */ } };
process.on('exit', stop);
for (const s of ['SIGTERM', 'SIGINT', 'SIGHUP']) process.on(s, () => process.exit(1));
setTimeout(() => { console.log('FAIL the check took longer than 3 minutes'); process.exit(1); }, 180_000).unref();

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
  const proxy = `http://127.0.0.1:${trap.address().port}`, data = join(tmp, 'data');

  const init = start(bin, ['server', 'init', '--data-dir', data, '--listen', address, '--password-stdin']);
  init.stdin.end(password);
  const [code] = await once(init, 'exit');
  if (code) throw new Error(`server init ended with ${code}`);

  const server = start(bin, ['server', 'run', '--data-dir', data], { HTTP_PROXY: proxy, HTTPS_PROXY: proxy });
  let log = '';
  server.stderr.on('data', d => { log = (log + d).slice(-4000); });
  await until(() => {
    if (server.exitCode !== null) throw new Error(`the server stopped: ${log}`);
    return fetch(`http://${address}/`).then(r => r.ok, () => false);
  }, 'the server starts', 20_000);
  return `http://${address}`;
}

async function main() {
  await mkdir(shots, { recursive: true });
  const password = randomBytes(24).toString('base64url');
  const origin = await serve(password);
  const browser = await launch(chrome, join(tmp, 'profile'), origin, start);
  for (const s of SCENARIOS) {
    for (const view of s.views) {
      const name = `${s.name} ${view.name}`, began = Date.now();
      const page = await browser.open(view);
      const shot = what => page.shot(join(shots, `${s.name}-${what}-${view.name}.png`));
      try {
        await s.run(page, { password, shot });
      } catch (e) {
        page.problems.unshift(e.message);
        await shot('failed').catch(e2 => page.problems.push(`no screenshot: ${e2.message}`));
      }
      for (const p of page.problems) fail(`${name}: ${p.replaceAll(password, '***')}`);
      if (!page.problems.length) console.log(`ok   ${name} (${Date.now() - began} ms)`);
      await page.close();
    }
  }
}

await main().catch(e => fail(e.message));
console.log(failed ? `ui-check: ${failed} problems` : 'ui-check: ok');
process.exit(failed ? 1 : 0);
