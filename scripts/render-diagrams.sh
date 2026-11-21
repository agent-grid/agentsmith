#!/usr/bin/env bash
# Re-render the Mermaid diagrams in docs/how-it-works.md to static SVGs in
# docs/diagrams/, one light and one dark variant each. The dashboard serves
# these files (docs/embed.go) on its "How it works" page; GitHub renders the
# Mermaid source in the .md itself.
#
#   scripts/render-diagrams.sh
#
# Needs Node.js (npx) and Go. Uses a pinned @mermaid-js/mermaid-cli, which
# drives a headless Chromium. The output is staged in a temporary directory
# and goes through the same SVG check CI runs (go test ./docs -run
# TestDiagramsAreSafe: an XML parse with an element allowlist, no event
# handlers, fragment-only references). Only a set that passes replaces
# docs/diagrams/; on failure docs/diagrams/ is left as it was.
# scripts/render-diagrams_test.sh tests both outcomes.
set -euo pipefail

MMDC_VERSION="12.2.0"

root="$(cd "$(dirname "$0")/.." && pwd)"
doc="$root/docs/how-it-works.md"
out="$root/docs/diagrams"

# One name per ```mermaid block, in document order. Adding a diagram to the
# doc means adding its name here and an entry in web/static/js/pages/docs.js.
names=(
  architecture
  one-machine
  agent-tick
  heartbeat
  storage
  topology
  join
  job
  attribution
  security
)

command -v npx >/dev/null || { echo "render-diagrams: npx (Node.js) is required" >&2; exit 1; }
command -v go >/dev/null || { echo "render-diagrams: go is required for the SVG check" >&2; exit 1; }

tmp="$(mktemp -d)"
next="" prev=""
# On any exit, including a signal mid-publish: if the old set was moved aside
# and the new one is not in place, put the old set back; drop leftovers.
cleanup() {
  if [ -n "$prev" ] && [ -d "$prev" ] && [ ! -d "$out" ]; then
    if ! mv "$prev" "$out"; then
      echo "render-diagrams: could not restore docs/diagrams/. The previous set is intact at $prev." >&2
      echo "render-diagrams: restore it with: mv '$prev' '$out'   (or: git checkout -- docs/diagrams)" >&2
      return
    fi
  fi
  [ -n "$next" ] && rm -rf "$next"
  rm -rf "$tmp"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

count="$(grep -c '^```mermaid' "$doc")"
if [ "$count" -ne "${#names[@]}" ]; then
  echo "render-diagrams: $doc has $count mermaid blocks, the script names ${#names[@]}; update names=()" >&2
  exit 1
fi

# Theme variables follow brand/tokens.css. The background is --as-surface so
# a diagram sits on a card and stays legible when opened on its own.
theme_config() { # light|dark
  local bg node border text muted cluster cluster_border note dark
  if [ "$1" = light ]; then
    bg='#FFFFFF' node='#FFFFFF' border='#B4BAC3' text='#0B0C0E' muted='#555A63'
    cluster='#F6F7F8' cluster_border='#D5D9DF' note='#ECEEF1' dark=false
  else
    bg='#1A1D23' node='#22262E' border='#3B414C' text='#ECEEF1' muted='#9AA0AA'
    cluster='#121418' cluster_border='#2A2F38' note='#2A2F38' dark=true
  fi
  cat <<JSON
{
  "theme": "base",
  "securityLevel": "strict",
  "handDrawnSeed": 1,
  "htmlLabels": false,
  "fontFamily": "Helvetica, Arial, sans-serif",
  "flowchart": { "htmlLabels": false, "padding": 12, "wrappingWidth": 260 },
  "sequence": { "mirrorActors": false },
  "themeVariables": {
    "darkMode": $dark,
    "background": "$bg",
    "fontFamily": "Helvetica, Arial, sans-serif",
    "fontSize": "14px",
    "primaryColor": "$node",
    "primaryBorderColor": "$border",
    "primaryTextColor": "$text",
    "secondaryColor": "$note",
    "tertiaryColor": "$cluster",
    "textColor": "$text",
    "lineColor": "$muted",
    "mainBkg": "$node",
    "nodeBorder": "$border",
    "clusterBkg": "$cluster",
    "clusterBorder": "$cluster_border",
    "titleColor": "$text",
    "edgeLabelBackground": "$bg",
    "actorBkg": "$node",
    "actorBorder": "$border",
    "actorTextColor": "$text",
    "actorLineColor": "$border",
    "signalColor": "$muted",
    "signalTextColor": "$text",
    "labelBoxBkgColor": "$cluster",
    "labelBoxBorderColor": "$border",
    "labelTextColor": "$text",
    "loopTextColor": "$text",
    "noteBkgColor": "$note",
    "noteBorderColor": "$border",
    "noteTextColor": "$text",
    "activationBkgColor": "$note",
    "activationBorderColor": "$border",
    "sequenceNumberColor": "$bg"
  }
}
JSON
}

cp "$doc" "$tmp/doc.md"
for t in light dark; do
  mkdir -p "$tmp/$t"
  theme_config "$t" >"$tmp/$t.json"
  bg="$(sed -n 's/.*"background": "\(#[0-9A-Fa-f]*\)".*/\1/p' "$tmp/$t.json" | head -n1)"
  npx -y "@mermaid-js/mermaid-cli@$MMDC_VERSION" --quiet \
    -i "$tmp/doc.md" -o "$tmp/$t/doc.md" -c "$tmp/$t.json" -b "$bg"
done

stage="$tmp/stage"
mkdir -p "$stage"
i=0
for name in "${names[@]}"; do
  i=$((i + 1))
  for t in light dark; do
    src="$tmp/$t/doc-$i.svg"
    dst="$stage/$(printf '%02d' "$i")-$name.$t.svg"
    [ -f "$src" ] || { echo "render-diagrams: missing $src" >&2; exit 1; }
    # Give the SVG its natural size (width/height from the viewBox) instead of
    # width="100%" plus an inline max-width, so <img> can size it, and keep
    # the background on the root so the file stands alone.
    perl -0pe '
      s{<svg([^>]*?)\swidth="100%"}{<svg$1}s;
      s{(<svg[^>]*?)\sstyle="max-width:\s*[0-9.]+px;\s*background-color:\s*([^;"]+);?"}{$1 style="background-color: $2;"}s;
      if (m{<svg[^>]*?viewBox="[-0-9.]+ [-0-9.]+ ([0-9.]+) ([0-9.]+)"}s) {
        my ($w, $h) = (int($1 + 0.999), int($2 + 0.999));
        s{<svg\b}{<svg width="$w" height="$h"};
      }
      # Two decimals are plenty for geometry and keep the files small.
      s{(\s(?:d|transform|points|x|y|x1|x2|y1|y2|cx|cy|r|rx|ry|width|height|viewBox)=")([^"]*)(")}{
        my ($a, $v, $z) = ($1, $2, $3);
        $v =~ s/(-?\d+\.\d{3,})/my $r = sprintf("%.2f", $1); $r =~ s{\.?0+$}{}; $r eq "-0" ? "0" : $r/ge;
        "$a$v$z";
      }ge;
    ' "$src" >"$dst"
  done
done

if ! (cd "$root" && AGENTSMITH_DIAGRAMS_DIR="$stage" go test -count=1 ./docs -run '^TestDiagramsAreSafe$'); then
  echo "render-diagrams: the rendered SVGs failed the safety check; docs/diagrams/ is unchanged" >&2
  exit 1
fi

# The whole set passed: swap the directory in with renames only, so a failure
# at any point leaves either the old set or the new set complete, never a mix.
# The new set is copied next to docs/diagrams/ first so both renames stay on
# one filesystem.
parent=$(dirname "$out")
next="$parent/.diagrams.new.$$"
prev="$parent/.diagrams.old.$$"
rm -rf "$next" "$prev"
mkdir "$next"
cp "$stage"/*.svg "$next"/
if [ -d "$out" ]; then
  mv "$out" "$prev"
fi
if ! mv "$next" "$out"; then
  echo "render-diagrams: could not publish the new SVGs; docs/diagrams/ is unchanged" >&2
  exit 1 # cleanup restores the old set
fi
next=""
rm -rf "$prev" 2>/dev/null || echo "render-diagrams: published; could not remove $prev, delete it by hand" >&2

echo "render-diagrams: wrote $((i * 2)) SVGs to docs/diagrams/"
