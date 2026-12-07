// How it works: the diagrams of docs/how-it-works.md, pre-rendered to static
// SVG by scripts/render-diagrams.sh and served same-origin from
// docs/diagrams/ (no Mermaid runtime, no CDN). Each diagram has a light and a
// dark file; css/app.css shows the one for the current theme. One title and
// one caption per diagram; details sit behind InfoTips.
import { h } from '../dom.js';
import * as ui from '../ui.js';
import * as kit from '../kit/index.js';
import { lucide } from '../icons/lucide.js';

export const title = () => 'How it works';

// Absolute: dom.js allows exactly /docs/diagrams/NN-name.light|dark.svg as a link.
const DIR = '/docs/diagrams';

// file: the NN-name stem of docs/diagrams/NN-name.{light,dark}.svg.
// docs/docs_test.go checks that every rendered diagram is listed here.
const SECTIONS = [
  ['Overview', [
    {
      file: '01-architecture', title: 'Architecture',
      caption: 'One binary, two roles: a server for the fleet and an agent on each CI machine.',
      tip: [
        'The agent only makes outbound calls: heartbeats to the server. It has no listening port.',
        'Job data never comes from agents: the server polls GitHub, then matches jobs to machines.',
        'Runners talk to GitHub themselves; Agent Smith is never in the job path.',
      ],
    },
  ]],
  ['One machine', [
    {
      file: '02-one-machine', title: 'Processes and accounts',
      caption: 'Server, agent and runners each run under their own OS account.',
      tip: [
        'Server and agent run as launchd or systemd services; managed runners are started by the agent.',
        'Managed runners survive an agent restart (AbandonProcessGroup, KillMode=process).',
        'Existing runners are observed only: never restarted, reconfigured or removed.',
      ],
    },
  ]],
  ['Agent', [
    {
      file: '03-agent-tick', title: 'One tick, every 10 s',
      caption: 'Scan runners, restart dead managed ones, sample stats, send one heartbeat.',
      tip: [
        'Up to 60 samples queue while the server is unreachable; the oldest is dropped first.',
        'Revoked (401): the agent keeps sampling and supervising, and skips the POST.',
        'A managed runner gets at most 5 start attempts per hour, then shows as failing.',
      ],
    },
    {
      file: '04-heartbeat', title: 'Heartbeat',
      caption: 'The credential names the machine; samples and runners land in one transaction.',
      tip: [
        'Never sent: runner paths (only a short hash), process args, .credentials, .env, job logs.',
        'A machine is online while its last heartbeat is under 30 s old.',
        'A new or changed runner retries attribution of recent unattributed jobs.',
      ],
    },
  ]],
  ['Storage', [
    {
      file: '05-storage', title: 'Where things are stored',
      caption: 'Server data dir and agent home: 0700 dirs, credential files 0600.',
      tip: [
        'Session, join and agent tokens are stored as SHA-256 hashes; the admin password as bcrypt.',
        'GitHub tokens are write-only: sent only to GitHub, never returned by the UI or API.',
        'Samples are kept 7 days; runs, jobs and repos are not cleaned up.',
      ],
    },
  ]],
  ['Fleet', [
    {
      file: '06-topology', title: 'Topology',
      caption: 'Agents report to one server over an encrypted overlay; runners poll GitHub.',
      tip: [
        'Plain HTTP only over Tailscale or WireGuard; a plain LAN needs TLS.',
        'After 30 s without a heartbeat a machine shows offline; its jobs keep their machine.',
      ],
    },
    {
      file: '07-join', title: 'Joining a machine',
      caption: 'One pasted command installs, enrolls, adds an optional runner and starts the service.',
      tip: [
        'The join token is shown once; a runner spec makes it single-use and at most 1 hour.',
        'A GitHub refusal to mint a registration token answers 502 and does not use up the join token.',
        'Choose macOS/Linux or Windows in Machines → Add machine and copy its command. Windows requires elevated Windows PowerShell (Run as administrator).',
        'The Windows /join/<code>.ps1 link shares the same single-use token and expiry. Fetching either script spends nothing; enrollment does.',
        'The Windows tab explains missing or outdated release files. Refresh the dashboard’s dist directory from the same release.',
      ],
    },
    {
      file: '08-job', title: 'A job, end to end',
      caption: 'GitHub runs the job; the server learns about it by polling.',
      tip: [
        'Poll cycle: 60 s by default (30–3600 s); saving settings or a token wakes the poller.',
        'Rate limits pause the poller until GitHub’s reset time.',
      ],
    },
    {
      file: '09-attribution', title: 'Which machine ran a job',
      caption: 'Runner id first, then an unambiguous name; else hosted, other or unknown.',
      tip: [
        'Name matches only count for machines seen in the last 72 hours.',
        'A job keeps its machine when that machine goes offline.',
      ],
    },
  ]],
  ['Security', [
    {
      file: '10-security', title: 'Credentials and boundaries',
      caption: 'Who holds which credential, and what each one can reach.',
      tip: [
        'Agent account = runner account = one trust domain: a job there can rewrite agent.json.',
        'From Agent Smith itself, a job gains at most forged heartbeats for its own machine.',
        'Never attach runners to public repos that run workflows on fork PRs.',
      ],
    },
  ]],
];

// Version drift: today's behaviour, as short facts.
const DRIFT = [
  ['Compatibility check', 'None: the server accepts any agent version'],
  ['Agent version', 'Stored per machine, shown on the machine page'],
  ['Unknown fields', 'Ignored by server and agent'],
  ['Missing fields', 'Zero or null; no runners_ok drops that runner list'],
  ['Upgrade', 'Re-run the install command: new binary, enrolled as a new machine'],
];

export async function load() {
  return SECTIONS;
}

function variant(d, theme, body, onChange) {
  const src = `${DIR}/${d.file}.${theme}.svg`;
  const img = h('img', { src, alt: `${d.title} diagram`, loading: 'lazy', decoding: 'async' });
  // --w is the natural width: the fitted figure never grows past 1:1, and a
  // zoomed one shows at exactly 1:1 (app.css).
  img.addEventListener('load', () => {
    img.style.setProperty('--w', `${img.naturalWidth}px`);
    onChange();
  });
  // Its accessible name is the image's alt text; the title says what a
  // click does (update()).
  const zoom = h('button', { type: 'button', class: 'docs-zoom', 'aria-pressed': 'false' }, img);
  zoom.addEventListener('click', () => {
    const on = body.classList.toggle('zoomed');
    body.querySelectorAll('.docs-zoom').forEach(b => b.setAttribute('aria-pressed', on ? 'true' : 'false'));
    onChange();
  });
  return h('div', { class: ['docs-v', theme] }, zoom);
}

// A figure fits its panel; one wider than the panel can be zoomed to 1:1 and
// then scrolls sideways. Overlay scrollbars are often invisible, so the edge
// with more to show fades out.
function update(body) {
  const img = [...body.querySelectorAll('img')].find(i => i.offsetParent && i.naturalWidth);
  const zoomable = !!img && img.naturalWidth > body.clientWidth + 1;
  body.classList.toggle('zoomable', zoomable);
  // Nothing to zoom: no focus stop. A zoomed figure can always zoom back out.
  const zoomed = body.classList.contains('zoomed');
  body.querySelectorAll('.docs-zoom').forEach(b => {
    b.disabled = !zoomable && !zoomed;
    b.title = b.disabled ? '' : zoomed ? 'Fit to width' : 'Zoom to full size';
  });
  const max = body.scrollWidth - body.clientWidth;
  body.classList.toggle('more-right', max > 1 && body.scrollLeft < max - 1);
  body.classList.toggle('more-left', max > 1 && body.scrollLeft > 1);
}

// Figures of a page left behind report a 0 size once removed; drop them then.
const resized = typeof ResizeObserver === 'function' ? new ResizeObserver(es => es.forEach(e => {
  if (e.target.isConnected) update(e.target); else resized.unobserve(e.target);
})) : null;

function openLink(d, theme) {
  return h('a', {
    class: ['btn', 'ghost', 'small', 'docs-v', theme], href: `${DIR}/${d.file}.${theme}.svg`,
    target: '_blank', rel: 'noopener', 'aria-label': `Open ${d.title} full size`, title: 'Open full size',
  }, lucide('maximize-2'));
}

function figure(d) {
  const body = h('div', { class: 'panel-body docs-body' });
  const upd = () => update(body);
  body.append(variant(d, 'light', body, upd), variant(d, 'dark', body, upd));
  body.addEventListener('scroll', upd, { passive: true });
  if (resized) resized.observe(body);
  const name = h('span', { class: 'docs-title' }, d.title,
    kit.infoTip(d.tip, { label: `About ${d.title}`, key: `docs:${d.file}` }));
  return h('section', { class: 'panel docs-fig', id: `docs-${d.file}`, 'data-scope': `docs:${d.file}` },
    h('div', { class: 'panel-head' },
      h('h3', null, name),
      h('span', { class: 'muted small docs-cap' }, d.caption),
      h('span', { class: 'spacer' }),
      openLink(d, 'light'), openLink(d, 'dark')),
    body);
}

function contents(sections) {
  return h('nav', { class: 'docs-toc', 'aria-label': 'Diagrams' }, sections.flatMap(([, figs]) => figs).map(d => {
    const b = h('button', { type: 'button', class: 'btn ghost small' }, d.title);
    b.addEventListener('click', () => {
      const el = document.getElementById(`docs-${d.file}`);
      if (el) el.scrollIntoView({ behavior: 'smooth', block: 'start' });
    });
    return b;
  }));
}

export function view(ctx, sections) {
  const head = h('div', { class: 'cap-title' },
    h('h1', null, 'How it works'),
    kit.infoTip([
      'Diagrams are simplified; the code is the reference for exact limits and edge cases.',
      'Example fleet (placeholders): mac-1 runs the dashboard and an agent; build-1 and vps-1 run agents; repos acme/web and acme/api.',
      'Source: docs/how-it-works.md in the repository.',
    ], { label: 'About these diagrams', key: 'docs:about' }));
  ctx.main.appendChild(ui.pageHead(ctx, head));
  ctx.main.appendChild(contents(sections));
  for (const [label, figs] of sections) {
    ctx.main.appendChild(h('h2', { class: 'docs-section' }, label));
    for (const d of figs) ctx.main.appendChild(figure(d));
  }
  const table = h('table', { class: 't docs-drift', 'aria-label': 'Version drift' },
    h('tbody', null, DRIFT.map(([k, v]) => h('tr', null, h('th', { scope: 'row' }, k), h('td', null, v)))));
  ctx.main.appendChild(h('section', { class: 'panel docs-drift-panel', 'data-scope': 'docs:drift' },
    h('div', { class: 'panel-head' },
      h('h3', null, h('span', { class: 'docs-title' }, 'Version drift',
        kit.infoTip('Today’s behaviour; agent and server versions are not negotiated.', { label: 'About version drift', key: 'docs:drift' }))),
      h('span', { class: 'muted small docs-cap' }, 'Agents of any version can report to any server.')),
    h('div', { class: 'panel-body flush' }, h('div', { class: 'table-wrap' }, table))));
}
