// Package web embeds the admin UI templates and static files.
package web

import "embed"

//go:embed templates/*.html static
var FS embed.FS
