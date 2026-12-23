// After `astro build`: check every page in dist/ for what SEO and the
// /agentsmith rewrite need. Fails the build on any miss.
//   - one <h1>, a <title>, a meta description, a canonical URL on DOCS_SITE+DOCS_BASE
//   - og:title, og:description and twitter:card; og:image and twitter:image are the
//     brand social card at its absolute URL on DOCS_SITE, 1280x640, with alt text
//   - alt text on every <img>
//   - every root-relative href/src stays under the base and exists in dist/
//   - sitemap-index.xml, robots.txt and 404.html exist
import { existsSync, readFileSync, readdirSync, statSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const site = dirname(dirname(fileURLToPath(import.meta.url)))
const dist = join(site, 'dist')
const origin = process.env.DOCS_SITE ?? 'https://agentgrid.sh'
const base = (process.env.DOCS_BASE ?? '/agentsmith').replace(/\/$/, '')
const card = `${origin}${base}/social-card-v2.jpg`
const problems = []

function walk(dir) {
  return readdirSync(dir).flatMap((f) => {
    const p = join(dir, f)
    return statSync(p).isDirectory() ? walk(p) : [p]
  })
}
const files = walk(dist)
const html = files.filter((f) => f.endsWith('.html'))

const count = (s, re) => (s.match(re) || []).length
const attr = (s, re) => (s.match(re) || [])[1]

function exists(urlPath) {
  const rel = decodeURIComponent(urlPath.split(/[?#]/)[0]).slice(base.length)
  // As GitHub Pages serves it without a redirect: a file, or <path>.html. A
  // folder would get a redirect (to github.io, through the rewrite), so it
  // counts as broken, except the base itself, served by index.html.
  if (rel === '' || rel === '/') return existsSync(join(dist, 'index.html'))
  const p = join(dist, rel)
  if (existsSync(p) && statSync(p).isFile()) return true
  return existsSync(`${p}.html`)
}

for (const f of html) {
  const name = f.slice(dist.length)
  const s = readFileSync(f, 'utf8')
  const need = (ok, what) => ok || problems.push(`${name}: ${what}`)
  const demoPage = name === '/index.html' || name === '/docs/self-hosted-runners-in-5-minutes.html'
  need(s.includes(`src="${base}/demo-video.js"`) === demoPage, 'unexpected demo player script placement')
  need(!/<iframe\b[^>]*youtube/i.test(s), 'YouTube must load only after video activation')
  // Previous / Next under a page name the page they open by its title, never
  // by its short sidebar label.
  for (const [, href, label] of s.matchAll(/<a href="([^"]+)" rel="(?:prev|next)"[^>]*>[\s\S]*?<span class="link-title"[^>]*>([^<]*)<\/span>/g)) {
    const target = join(dist, `${href.slice(base.length) || '/index'}.html`)
    const h1 = existsSync(target) ? attr(readFileSync(target, 'utf8'), /<h1[^>]*>([^<]*)<\/h1>/) : undefined
    need(h1 !== undefined && label === h1, `pagination link to ${href} reads "${label}", want the page title "${h1}"`)
  }
  // The Product Hunt banner and its countdown script are on the landing page only,
  // and the banner has a text that stands without the script.
  const landingPage = name === '/index.html'
  need(s.includes(`src="${base}/ph-banner.js"`) === landingPage, 'unexpected Product Hunt banner script placement')
  need(/<a id="ph-banner" href="https:\/\/www\.producthunt\.com\/posts\/agentsmith">AgentSmith on Product Hunt →<\/a>/.test(s) === landingPage, 'unexpected Product Hunt banner')
  if (name === '/docs/self-hosted-runners-in-5-minutes.html') {
    need(s.includes('src="images/demo-video.jpg"'), 'missing local demo poster')
  }
  need(count(s, /<h1[\s>]/g) === 1, `${count(s, /<h1[\s>]/g)} h1 elements, want 1`)
  need(/<title>[^<]{3,}<\/title>/.test(s), 'no <title>')
  need(/<meta name="description" content="[^"]{20,}"/.test(s), 'no meta description')
  for (const p of ['og:title', 'og:description', 'og:image']) need(s.includes(`property="${p}"`), `no ${p}`)
  need(s.includes('name="twitter:card" content="summary_large_image"'), 'no summary_large_image twitter:card')
  // Scrapers need an absolute URL; the card is the one in brand/.
  for (const re of [/<meta property="og:image" content="([^"]+)"/, /<meta name="twitter:image" content="([^"]+)"/]) {
    need(attr(s, re) === card, `${re.source.match(/(og|twitter):image/)[0]} is ${attr(s, re)}, want ${card}`)
  }
  need(/<meta property="og:image:width" content="1200"/.test(s) && /<meta property="og:image:height" content="630"/.test(s), 'og:image has no 1200x630 size')
  need(attr(s, /<meta property="og:image:secure_url" content="([^"]+)"/) === card, 'og:image:secure_url is not the card')
  need(/<meta property="og:image:type" content="image\/jpeg"/.test(s), 'og:image:type is not image/jpeg')
  need(/<meta property="og:image:alt" content="[^"]{10,}"/.test(s) && /<meta name="twitter:image:alt" content="[^"]{10,}"/.test(s), 'social image has no alt text')
  if (name.endsWith('/404.html')) {
    need(!s.includes('rel="canonical"'), 'the 404 page has a canonical URL')
  } else {
    const canonical = attr(s, /<link rel="canonical" href="([^"]+)"/)
    need(canonical === `${origin}${base}` || canonical?.startsWith(`${origin}${base}/`), `canonical ${canonical} is not on ${origin}${base}`)
    need(!canonical?.endsWith('/') && !canonical?.endsWith('.html'), `canonical ${canonical} must be a clean URL (no trailing slash, no .html)`)
    need(attr(s, /<meta property="og:url" content="([^"]+)"/) === canonical, 'og:url differs from the canonical URL')
  }
  for (const img of s.match(/<img\b[^>]*>/g) || []) need(/\balt="[^"]+"/.test(img), `img without alt: ${img.slice(0, 80)}`)
  // A link the sync failed to rewrite still points at a .md file.
  for (const [, url] of s.matchAll(/\bhref="([^"]+)"/g)) {
    need(!/^(?![a-z]+:)[^"]*\.md(#|$)/i.test(url), `unrewritten .md link: ${url}`)
  }
  for (const [, url] of s.matchAll(/\b(?:href|src)="(\/[^"/][^"]*)"/g)) {
    need(url === base || url.startsWith(`${base}/`), `link outside the base: ${url}`)
    if (url.startsWith(`${base}/`)) need(exists(url), `broken link: ${url}`)
  }
  // Relative links (the synced docs link to siblings by slug), resolved from the
  // URL a visitor sees: <base>/docs/<slug>, and <base> for the landing page.
  const page = name === '/index.html' ? base : `${base}${name.replace(/\.html$/, '')}`
  // Every href that isn't absolute, root-relative, a fragment or a scheme.
  for (const [, url] of s.matchAll(/\b(?:href|src)="(?![a-z][a-z0-9+.-]*:|\/|#)([^"]+)"/gi)) {
    const resolved = new URL(url, `https://x${page}`).pathname
    need(resolved.startsWith(`${base}/`) && exists(resolved), `broken relative link: ${url}`)
  }
}
for (const f of ['sitemap-index.xml', 'robots.txt', '404.html', 'index.html', 'social-card-v2.jpg', 'social-card.png', 'favicon.svg', 'favicon.ico', 'apple-touch-icon.png']) {
  if (!existsSync(join(dist, f))) problems.push(`missing ${f}`)
}
const robots = existsSync(join(dist, 'robots.txt')) ? readFileSync(join(dist, 'robots.txt'), 'utf8') : ''
if (!robots.includes(`Sitemap: ${origin}${base}/sitemap-index.xml`)) problems.push('robots.txt has no Sitemap line on the canonical host')
const canonicals = new Set(html.filter((f) => !f.endsWith('/404.html')).map((f) => attr(readFileSync(f, 'utf8'), /<link rel="canonical" href="([^"]+)"/)).filter(Boolean))
const sitemap = existsSync(join(dist, 'sitemap-0.xml')) ? readFileSync(join(dist, 'sitemap-0.xml'), 'utf8') : ''
const locs = [...sitemap.matchAll(/<loc>([^<]+)<\/loc>/g)].map((m) => m[1])
if (locs.length !== canonicals.size || locs.some((l) => !canonicals.has(l))) problems.push(`sitemap URLs ${locs.join(' ')} differ from the canonical URLs`)
// The link-preview card is brand/social-card-v2.jpg itself, a 1200x630 JPEG of
// at most 300 KB. Its size is in the first start-of-frame segment (FFC0-FFCF,
// but not FFC4, FFC8 or FFCC): height then width, after one byte of precision.
if (existsSync(join(dist, 'social-card-v2.jpg'))) {
  const jpg = readFileSync(join(dist, 'social-card-v2.jpg'))
  if (!jpg.equals(readFileSync(join(dirname(site), 'brand/social-card-v2.jpg')))) problems.push('social-card-v2.jpg is not brand/social-card-v2.jpg')
  if (jpg.length > 300 * 1024) problems.push(`social-card-v2.jpg is ${jpg.length} bytes, want at most 300 KB`)
  let size = 'unreadable'
  for (let i = 2; i + 9 < jpg.length && jpg[i] === 0xff; i += 2 + jpg.readUInt16BE(i + 2)) {
    const m = jpg[i + 1]
    if (m >= 0xc0 && m <= 0xcf && m !== 0xc4 && m !== 0xc8 && m !== 0xcc) { size = `${jpg.readUInt16BE(i + 7)}x${jpg.readUInt16BE(i + 5)}`; break }
  }
  if (size !== '1200x630') problems.push(`social-card-v2.jpg is ${size}, want 1200x630`)
}
// The old card stays published for pages that still link to it: brand/social-card.png,
// a 1280x640 PNG (width and height sit at bytes 16-23).
if (existsSync(join(dist, 'social-card.png'))) {
  const png = readFileSync(join(dist, 'social-card.png'))
  if (!png.equals(readFileSync(join(dirname(site), 'brand/social-card.png')))) problems.push('social-card.png is not brand/social-card.png')
  if (png.readUInt32BE(16) !== 1280 || png.readUInt32BE(20) !== 640) problems.push(`social-card.png is ${png.readUInt32BE(16)}x${png.readUInt32BE(20)}, want 1280x640`)
}
const landing = existsSync(join(dist, 'index.html')) ? readFileSync(join(dist, 'index.html'), 'utf8') : ''
const ld = [...landing.matchAll(/<script type="application\/ld\+json">([\s\S]*?)<\/script>/g)].map((m) => {
  try { return JSON.parse(m[1]) } catch (e) { problems.push(`landing page JSON-LD doesn't parse: ${e.message}`); return {} }
})
const nodes = ld.flatMap((d) => (d && typeof d === 'object' ? d['@graph'] ?? [d] : [])).filter((n) => n && typeof n === 'object')
const app = nodes.find((n) => n['@type'] === 'SoftwareApplication')
if (!app) problems.push('landing page has no SoftwareApplication JSON-LD')
else for (const k of ['name', 'description', 'license', 'operatingSystem', 'url']) if (!app[k]) problems.push(`SoftwareApplication JSON-LD has no ${k}`)
if (!nodes.some((n) => n['@type'] === 'Organization' && n.url === 'https://agentgrid.sh')) problems.push('landing page JSON-LD has no AgentGrid Organization')
if (!nodes.some((n) => n['@type'] === 'SoftwareSourceCode' && n.codeRepository)) problems.push('landing page JSON-LD has no codeRepository')
if (!/[Ss]ponsored by <a href="https:\/\/agentgrid\.sh">AgentGrid<\/a>/.test(landing)) problems.push('landing page has no "Sponsored by AgentGrid" link')
for (const f of html) {
  if (!/Sponsored by <a href="https:\/\/agentgrid\.sh">AgentGrid<\/a>/.test(readFileSync(f, 'utf8'))) problems.push(`${f.slice(dist.length)}: no sponsor link in the footer`)
}

if (problems.length) {
  console.error(problems.map((p) => `check-dist: ${p}`).join('\n'))
  process.exit(1)
}
console.log(`check-dist: ${html.length} pages ok`)
