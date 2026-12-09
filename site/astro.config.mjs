// The Agent Smith docs site. It is built for its final home,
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
const socialImage = `${site}${base}/social-card.png`

export default defineConfig({
  site,
  base,
  // No trailing slash, one .html file per page ('preserve' keeps links clean):
  // GitHub Pages then serves <base>/docs/<slug> with a 200 and never redirects
  // to add a slash, so a visitor coming through the agentgrid.sh rewrite is
  // never sent to github.io. src/routeData.ts drops .html from canonical URLs.
  trailingSlash: 'never',
  build: { format: 'preserve' },
  integrations: [
    // Sitemap URLs match the canonical ones: <base>, not <base>/.
    sitemap({ serialize: (item) => ({ ...item, url: item.url.replace(/\/$/, '') }) }),
    starlight({
      title: 'Agent Smith',
      description: 'Run GitHub Actions on your own hardware: one open-source binary puts self-hosted runners on your machines and shows them on one dashboard.',
      favicon: '/favicon.svg',
      logo: { light: '../brand/mark.svg', dark: '../brand/mark-white.svg', alt: 'Agent Smith' },
      social: [{ icon: 'github', label: 'GitHub', href: REPO_URL }],
      editLink: { baseUrl: `${REPO_URL}/edit/main/` },
      lastUpdated: false,
      pagination: true,
      customCss: ['./src/styles/site.css'],
      routeMiddleware: './src/routeData.ts',
      components: { Footer: './src/components/Footer.astro' },
      head: [
        { tag: 'meta', attrs: { property: 'og:type', content: 'website' } },
        { tag: 'meta', attrs: { property: 'og:image', content: socialImage } },
        { tag: 'meta', attrs: { property: 'og:image:alt', content: 'Agent Smith: run GitHub Actions on your own hardware' } },
        { tag: 'meta', attrs: { name: 'twitter:image', content: socialImage } },
      ],
      sidebar: [
        { label: 'Docs', items: PAGES.map((p) => `docs/${p.slug}`) },
        // Room for later: guides/ and compare/ sections get their own groups here.
      ],
    }),
  ],
})
