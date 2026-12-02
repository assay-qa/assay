//go:build !embed_studio

// Package studioassets exposes optional //go:embed Studio SPA assets for the static assay binary (ADR-002).
package studioassets

import "io/fs"

// DistFS returns nil when built without `-tags embed_studio`.
func DistFS() fs.FS {
	return nil
}
