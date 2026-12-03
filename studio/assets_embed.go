//go:build embed_studio

// Package studioassets exposes the Vite-built Studio SPA via //go:embed (ADR-002).
package studioassets

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var embeddedDist embed.FS

// DistFS returns the embedded `studio/dist` filesystem for `assay studio`.
func DistFS() fs.FS {
	sub, err := fs.Sub(embeddedDist, "dist")
	if err != nil {
		return nil
	}
	return sub
}
