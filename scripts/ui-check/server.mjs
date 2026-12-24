// Our own server for the check, and its other commands.
import { randomBytes } from 'node:crypto';
import { once } from 'node:events';
import { createServer } from 'node:http';

// listen has s listen on a free loopback port, which it returns.
const listen = async s => {
  await once(s.listen(0, '127.0.0.1'), 'listening');
  return s.address().port;
};

// trap stands in for a proxy that our server has no reason to use, and returns
// its URL. used is called for each request that names the user and password made
// here, as Go's clients do with those of the URL (net/http: Proxy-Authorization,
// also on a CONNECT). Anything else on the port comes from another job.
export async function trap(used) {
  const key = randomBytes(24).toString('base64url'), auth = `Basic ${Buffer.from(`ui-check:${key}`).toString('base64')}`;
  const s = createServer(), seen = (req, end) => { if (req.headers['proxy-authorization'] === auth) used(`${req.method} ${req.url}`); end.destroy(); };
  s.on('request', (req, res) => seen(req, res)).on('connect', (req, socket) => seen(req, socket));
  const port = await listen(s);
  s.unref();
  return `http://ui-check:${key}@127.0.0.1:${port}`;
}

// freePort is a port that was free a moment ago: another process can take it.
export const freePort = async () => {
  const s = createServer(), port = await listen(s);
  await new Promise(done => { s.close(done); });
  return port;
};

// lastWords collects the end of what child logs, without secrets.
const lastWords = (child, mask) => {
  let said = '';
  child.stderr.on('data', d => { said = mask(said + d).slice(-4000); });
  return () => said;
};

// finish gives a command its input and waits for its end; it throws when the
// command failed or a signal ended it.
export async function finish(child, input, what, mask) {
  const said = lastWords(child, mask);
  child.stdin.end(input);
  const [code, signal] = await once(child, 'close'); // after its last words
  if (code !== 0) throw new Error(`${what} ended with ${code ?? signal}: ${said()}`);
}

// serve starts the server on a free port and returns its origin. The server
// takes no port 0, so between freePort and its start another process can take
// the port, also a server of this same code: jobs on one machine share the
// loopback. So an answer on the port proves nothing. Only our child's own log
// does, which says that it listens once it has the port. A port that is taken
// means another one, a few times.
// ended is called with a text when the server ends later on.
export async function serve({ start, bin, data, password, env, mask, ended, port = freePort, tries = 5, wait = 20_000 }) {
  for (;;) {
    const address = `127.0.0.1:${await port()}`;
    await finish(start(bin, ['server', 'init', '--force', '--data-dir', data, '--listen', address, '--password-stdin']), password, 'server init', mask);
    const server = start(bin, ['server', 'run', '--data-dir', data], env), said = lastWords(server, mask);
    let ready = false;
    const end = once(server, 'close').then(([code, signal]) => {
      const text = `the server ended with ${code ?? signal}: ${said()}`;
      if (ready) ended(text);
      return text;
    });
    const listening = new Promise(ok => {
      server.stderr.on('data', () => { if (said().includes(`msg="agentsmith server listening" listen=${address} `)) { ready = true; ok(''); } });
    });
    let timer;
    const late = new Promise(ok => { timer = setTimeout(() => ok(`the server does not say that it listens: ${said()}`), wait); });
    const failed = await Promise.race([listening, end, late]);
    clearTimeout(timer);
    if (!failed) return `http://${address}`;
    if (!--tries || !failed.includes('address already in use')) throw new Error(failed);
    console.log(`port taken by another process, trying another: ${address}`);
  }
}
