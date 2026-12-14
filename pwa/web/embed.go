// Package web holds the built app, so that the gateway is one file. `npm run build` in this folder
// puts it in dist/app; without that the gateway still builds, and says what is missing.
package web

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var dist embed.FS

// Built is the app as `npm run build` left it, and false when it has not run.
func Built() (fs.FS, bool) {
	app, err := fs.Sub(dist, "dist/app")
	if err != nil {
		return nil, false
	}
	if _, err := fs.Stat(app, "index.html"); err != nil {
		return nil, false
	}
	return app, true
}
