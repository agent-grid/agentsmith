// The AgentSmith docs site. It is built for its final home,
// https://agentgrid.sh/agentsmith, which agentgrid.sh's host serves through a
// rewrite to the GitHub Pages copy (same base path on both sides). Every page's
// canonical URL is the agentgrid.sh one, even on github.io.
//   DOCS_SITE  origin of the canonical URLs (default https://agentgrid.sh)
//   DOCS_BASE  path the site lives under (default /agentsmith)
import { defineConfig } from 'astro/config'
import starlight from '@astrojs/starlight'
import sitemap from '@astrojs/sitemap'
import { PAGES, REPO_URL } from './scripts/transform.mjs'

const site = process.env.DOCS_SITE ?? 'https://agentgrid.sh'
const base = (process.env.DOCS_BASE ?? '/agentsmith').replace(/\/$/, '')
// brand/social-card-v2.jpg, 1200x630, the size link previews expect. A new card
// gets a new file name: chat apps and social sites cache a card by its URL.
const socialImage = `${site}${base}/social-card-v2.jpg`
const socialAlt = 'AgentSmith: run GitHub Actions on your own hardware. $0 per minute. Open source. Beside the text, the dashboard with fleet jobs, queue time and a chart of busy runners.'

export default defineConfig({
  site,
  base,
  // No trailing slash, one .html file per page ('preserve' keeps links clean):
  // GitHub Pages then serves <base>/docs/<slug> with a 200 and never redirects
  // to add a slash, so a visitor coming through the agentgrid.sh rewrite is
  // never sent to github.io. src/routeData.ts drops .html from canonical URLs.
  trailingSlash: 'never',
  build: { format: 'preserve' },
  // We use no PostCSS plugins. Saying so stops Vite from searching the folders
  // above the checkout for a PostCSS config, which on a shared CI runner
  // another job could have left there.
  vite: { css: { postcss: {} } },
  integrations: [
    // Sitemap URLs match the canonical ones: <base>, not <base>/.
    sitemap({ serialize: (item) => ({ ...item, url: item.url.replace(/\/$/, '') }) }),
    starlight({
      title: 'AgentSmith',
      description: 'Run GitHub Actions on your own hardware: one open-source binary puts self-hosted runners on your machines and shows them on one dashboard.',
      favicon: '/favicon.svg',
      // The compact lockup carries the name, so it replaces the text title.
      logo: { light: '../brand/wordmark-compact-light.svg', dark: '../brand/wordmark-compact-dark.svg', alt: 'AgentSmith', replacesTitle: true },
      social: [{ icon: 'github', label: 'GitHub', href: REPO_URL }],
      editLink: { baseUrl: `${REPO_URL}/edit/main/` },
      lastUpdated: false,
      pagination: true,
      // The bundled OFL fonts the dashboard uses, then the brand theme.
      customCss: ['../web/static/brand/fonts.css', './src/styles/site.css'],
      routeMiddleware: './src/routeData.ts',
      components: { Footer: './src/components/Footer.astro' },
      head: [
        { tag: 'meta', attrs: { property: 'og:type', content: 'website' } },
        { tag: 'meta', attrs: { property: 'og:image', content: socialImage } },
        { tag: 'meta', attrs: { property: 'og:image:secure_url', content: socialImage } },
        { tag: 'meta', attrs: { property: 'og:image:type', content: 'image/jpeg' } },
        { tag: 'meta', attrs: { property: 'og:image:width', content: '1200' } },
        { tag: 'meta', attrs: { property: 'og:image:height', content: '630' } },
        { tag: 'meta', attrs: { property: 'og:image:alt', content: socialAlt } },
        { tag: 'meta', attrs: { name: 'twitter:image', content: socialImage } },
        { tag: 'meta', attrs: { name: 'twitter:image:alt', content: socialAlt } },
        // BRAND.md's recommended icons, next to the adaptive favicon.svg above.
        { tag: 'link', attrs: { rel: 'icon', href: `${base}/favicon.ico`, sizes: '32x32' } },
        { tag: 'link', attrs: { rel: 'apple-touch-icon', href: `${base}/apple-touch-icon.png` } },
      ],
      sidebar: [
        { label: 'Docs', items: PAGES.map((p) => `docs/${p.slug}`) },
        // Room for later: guides/ and compare/ sections get their own groups here.
      ],
    }),
  ],
})
