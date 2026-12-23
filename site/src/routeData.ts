import { defineRouteMiddleware } from '@astrojs/starlight/route-data'
import { getCollection } from 'astro:content'

// Pages are built as .html files (build.format 'preserve') so GitHub Pages serves
// <base>/docs/<slug> with a 200 and never a slash redirect. Astro's page URL at
// build time still ends in .html, so the canonical URL and og:url are cleaned
// here: <base>/docs/setup.html -> <base>/docs/setup, <base>/index.html -> <base>.
const clean = (href: string) => href.replace(/\/index\.html$/, '').replace(/\.html$/, '')

// The sidebar shows short labels (sidebar.label in each page's front matter),
// and Starlight reuses them for the Previous / Next links under a page. Those
// links name the page they open, so they get its full title back.
let titles: Promise<Map<string, string>> | undefined
const pageTitles = (base: string) =>
  (titles ??= getCollection('docs').then((entries) => new Map(entries.map((e) => [`${base}/${e.id}`, e.data.title]))))

export const onRequest = defineRouteMiddleware(async (context) => {
  const route = context.locals.starlightRoute
  const base = import.meta.env.BASE_URL.replace(/\/$/, '')
  const byHref = await pageTitles(base)
  for (const link of [route.pagination.prev, route.pagination.next]) {
    const title = link && byHref.get(clean(link.href).replace(/\/$/, ''))
    if (link && title) link.label = title
  }
  const path = clean(context.url.pathname).replace(/\/$/, '')
  if (path === base || path === `${base}/docs/self-hosted-runners-in-5-minutes`) {
    route.head.push({ tag: 'script', attrs: { type: 'module', src: `${base}/demo-video.js` } })
  }
  // The Product Hunt launch banner on the landing page counts down (public/ph-banner.js).
  if (path === base) {
    route.head.push({ tag: 'script', attrs: { type: 'module', src: `${base}/ph-banner.js` } })
  }
  // The 404 page answers any missing URL, so it has no canonical URL of its own.
  if (route.id === '404') {
    route.head = route.head.filter((e) => !(e.tag === 'link' && e.attrs?.rel === 'canonical') && e.attrs?.property !== 'og:url')
  }
  for (const entry of route.head) {
    if (entry.tag === 'link' && entry.attrs?.rel === 'canonical' && typeof entry.attrs.href === 'string') {
      entry.attrs.href = clean(entry.attrs.href)
    }
    if (entry.tag === 'meta' && entry.attrs?.property === 'og:url' && typeof entry.attrs.content === 'string') {
      entry.attrs.content = clean(entry.attrs.content)
    }
  }
})
