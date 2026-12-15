package web

import "embed"

// Cloud is the hosted dashboard. The private dashboard remains separate.
//
//go:embed cloud
var Cloud embed.FS
