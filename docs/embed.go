// Package docs embeds the diagrams of how-it-works.md, pre-rendered to SVG by
// scripts/render-diagrams.sh, for the dashboard's "How it works" page. The
// server serves them under /docs/diagrams/.
package docs

import "embed"

// Diagrams holds diagrams/NN-name.{light,dark}.svg.
//
//go:embed diagrams/*.svg
var Diagrams embed.FS
