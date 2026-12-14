# Agent Smith brand kit: Redacted

## Concept
One shape: a black slab whose top edge dips toward the nose like a stern brow, whose outer ends taper back like wraparound lenses, and whose rounded notch sits on the nose. It reads as sunglasses first and a redaction bar second. **The identity is classified; the costs are not.**

The big lockup is the same object, scaled: each lens is stretched to hold one word, and AGENT and SMITH are knocked out of the slab, so the name wears the shades.

### The three references
- **Hosted CI (the comparison).** Agent Smith is CI on hardware you already own. The comparison is with per-minute hosted CI in general: don't name the hosted-CI providers we compare with (GitHub Actions, the platform we run on, is fine), and the only claim we make is that hosted CI bills by the minute. Keep it witty and never mean, and never use another brand's marks, colours or imagery.
- **AgentGrid (the lineage).** "Agent" comes from AgentGrid, the agent tool Agent Smith grew out of. Say so in the README hero and the About text.
- **The Matrix (the nod).** The shades do this work alone. No film stills, logos, typefaces, green code rain or quotes, and no "Matrix" in the repo description or metadata.

## Files
| File | Use |
|---|---|
| `mark.svg` / `mark-white.svg` | Standalone mark on light / dark surfaces |
| `mark-mono.svg` | `currentColor` mark: inline it to inherit text colour (also works as a pinned-tab mask) |
| `favicon.svg` | Adaptive 16px favicon: black, flips to off-white when the OS is in dark mode |
| `favicon-keyline.svg` | Opt-in: black slab with a 1px off-white keyline, for tab bars whose colour does not match the OS scheme |
| `favicon-16.png`, `favicon-32.png`, `favicon.ico` | Static fallbacks (keyline version, so they read on any tab bar) |
| `apple-touch-icon.png` | 180×180, off-white mark on Redaction black |
| `wordmark-light.svg` / `wordmark-dark.svg` | Primary lockup (name knocked out of the shades) |
| `wordmark-compact-light.svg` / `-dark.svg` | One-line lockup for README badges, sidebars and narrow headers |
| `hero.svg`, `README-hero.md` | README hero; it carries its own dark card, so it reads on GitHub light and dark |
| `social-card.svg` / `.png` | 1280×640 GitHub social preview, monochrome. Caption: **No more $1k/mo CI bills. Run on your hardware.** / *Free and open source forever by design.* |
| `tokens.css` | Colour, type and spacing tokens, light and dark |
| `kit.html` | Self-contained preview of the whole kit |

Recommended `<head>`:
```html
<link rel="icon" href="/favicon.ico" sizes="32x32">
<link rel="icon" href="/favicon.svg" type="image/svg+xml">
<link rel="apple-touch-icon" href="/apple-touch-icon.png">
```
If your app forces a dark tab bar regardless of the OS scheme, serve `favicon-keyline.svg` instead of `favicon.svg`.

## Mark usage
- **Clear space:** keep at least the slab's height (h) clear on every side of the mark, and at least ½h around a lockup.
- **Minimum sizes:** mark 16px wide (use `favicon.svg` at 16–31px, which is pixel-snapped); primary lockup 120px wide; compact lockup 16px tall.
- **Colour:** the mark is Redaction black `#0B0C0E` or Document off-white `#F6F7F8`, nothing else. Clearance Blue never touches the mark.
- **Don't:**
  - recolour the mark with the accent or a status colour,
  - add gloss, a shine streak, gradients, glows or drop shadows,
  - add arms, an earpiece or a reflection,
  - set the wordmark in a mono font or add a cursor or underscore,
  - rotate, skew, outline or stretch the mark (only the lockup's lenses stretch, and only as drawn),
  - retype AGENT SMITH inside the bar yourself: use the supplied files,
  - put the mark on a busy photo, or on orange.

## Palette
Neutrals plus one UI-only accent. Statuses are separate and are always paired with a shape.

| Token | Light | Dark | Role |
|---|---|---|---|
| `--as-bg` | `#F6F7F8` Document | `#121418` Night File | page |
| `--as-surface` | `#FFFFFF` | `#1A1D23` | cards, tables |
| `--as-sunken` | `#ECEEF1` Folder | `#0D0F12` | wells, code |
| `--as-border` | `#D5D9DF` | `#2A2F38` | hairlines |
| `--as-text` | `#0B0C0E` Redaction | `#ECEEF1` | body |
| `--as-muted` | `#555A63` Carbon | `#9AA0AA` | secondary |
| `--as-accent` | `#2B45F0` Clearance Blue | `#8C9BFF` | links and focus only |

### Job statuses
| Status | Light | Dark | Shape |
|---|---|---|---|
| pass | `#0B7A55` | `#3CCB95` | check in a circle |
| fail | `#C0263F` | `#FF6E6E` | cross in a square |
| running | `#6B3FD0` | `#C79BFF` | half-filled ring |
| queued | `#3F6587` | `#8FB0D0` | hollow circle |
| offline | `#6A6F78` | `#7F858F` | dash in a square |
| warn | `#866A00` | `#DDBE45` | triangle with a bang |

Every status and text colour meets WCAG AA (≥ 4.5:1) as text on `--as-bg` and `--as-surface` in its theme. Statuses were checked for separation under simulated deuteranopia, protanopia and tritanopia (worst pair ΔE ≈ 11 in light and 20 in dark), and the shape always carries the meaning on its own. No orange anywhere.

## Type (all SIL OFL)
- **Display: Bricolage Grotesque**, condensed (wdth 75), weight 700. Use it for the lockup lettering (already outlined in the SVGs) and big headings only.
- **UI: IBM Plex Sans**, at 12–13px in dense tables, weights 400, 500 and 600. It has tall x-height, open apertures and clear tabular figures.
- **Mono: IBM Plex Mono**, for data only: hostnames (`build-1`), run IDs, durations, logs. Never use it for the wordmark or headings.

## Taglines
1. **Classified compute. Declassified costs.** (primary)
2. Your runners. Your rack. Your bill: [REDACTED].
3. CI that works for you, not the meter.
4. Own the compute. Cap the costs.
5. The agents are yours. So is the hardware.

Always pair the tagline with the plain product line: **Run GitHub Actions on your own hardware.** One open-source binary supervises self-hosted runners on your Mac minis, Hetzner and VPS boxes, with one fleet dashboard.

Repo description (no film wording): *Open-source CI on your own hardware: supervise GitHub Actions self-hosted runners from one fleet dashboard. Classified compute, declassified costs.*

## Voice
Dry, clipped and need-to-know, like a dossier with jokes in the margins. Say the plain fact first and put the wit second. Never let a joke hide an error. Punch at the per-minute meter, not at people. The one fact we use about hosted CI is that it bills by the minute.

**README**
- Hosted CI bills by the minute; Agent Smith bills you [REDACTED]. It is zero.
- Grown out of AgentGrid for teams whose agents merge a hundred PRs a day, and whose invoices noticed.
- One binary. Your Mac minis. Your VPS boxes. No meter running.

**CLI output**
- `agentsmith up` → `3 machines enrolled · 12 runners · 0 minutes billed`
- `agentsmith join` → `mac-1 enrolled. Details on a need-to-know basis.`
- `run 4812 passed on build-1 in 3m12s. Cost: classified (it's your electricity).`
- `vps-1 replicated: 4 runners now report for acme/web.`

**Empty states**
- *Job queue empty:* Queue empty. Nothing to report. Nothing at all.
- *Machine offline:* build-1 has gone dark. Last check-in 6m ago. Check power and network, then run `agentsmith doctor`.
- *No runners yet:* No agents in the field yet. Run `agentsmith join` on a machine you own.
- *All green:* All runners green. This briefing is over.

## Publish-safety checklist
- [ ] No real hostnames, IPs (including `100.x`), `*.ts.net` names or MAC addresses: use `build-1`, `mac-1`, `vps-1`.
- [ ] No real usernames or home paths: use `/home/runner`.
- [ ] Repos are placeholders such as `acme/web`.
- [ ] No tokens or secrets, even fake-looking ones beyond `asa_TESTTOKEN`.
- [ ] No hosted-CI provider names in copy; the only hosted-CI claim is per-minute billing. No other brand's marks, colours or imagery.
- [ ] No Matrix stills, logos, typefaces, green code rain, actor likeness or quotes, and no "Matrix" in repo metadata.
- [ ] Fonts are OFL (Bricolage Grotesque, IBM Plex Sans, IBM Plex Mono), and lockup lettering is outlined.
- [ ] SVGs validate with `xmllint --noout` and contain no raster images, embedded fonts or filters.
- [ ] Screenshots show placeholder fleets only.
