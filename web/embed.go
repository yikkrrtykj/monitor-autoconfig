// Package web embeds the V2 frontend build (web/dist/app) into the Go
// binary. The tracked placeholder web/dist/.gitkeep keeps the embed valid
// without a frontend build: `go build` never needs Node, and Dist reports
// that no frontend is present instead of failing.
package web

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var dist embed.FS

// Dist returns the built frontend rooted at its index.html, or nil when
// the binary was built without a frontend build.
func Dist() fs.FS {
	sub, err := fs.Sub(dist, "dist/app")
	if err != nil {
		return nil
	}
	if _, err := fs.Stat(sub, "index.html"); err != nil {
		return nil
	}
	return sub
}
