import type { APIRoute } from 'astro'

// Crawlers only read /robots.txt at the root of a host, so on agentgrid.sh this
// file's Sitemap line also belongs in agentgrid.sh's own robots.txt (see the PR).
export const GET: APIRoute = ({ site }) => {
  const sitemap = new URL(`${import.meta.env.BASE_URL.replace(/\/$/, '')}/sitemap-index.xml`, site)
  return new Response(`User-agent: *\nAllow: /\n\nSitemap: ${sitemap.href}\n`, {
    headers: { 'Content-Type': 'text/plain; charset=utf-8' },
  })
}
