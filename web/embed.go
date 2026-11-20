// Package web embeds the dashboard UI (SPEC.md §7). Files live in static/.
package web

import "embed"

// Static holds the UI files under the "static" prefix.
//
//go:embed all:static
var Static embed.FS
