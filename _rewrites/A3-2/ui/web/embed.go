// Package web embeds the compiled dashboard static assets into the binary.
package web

import "embed"

// DashboardFS contains the embedded dashboard static files.
//
//go:embed static
var DashboardFS embed.FS
