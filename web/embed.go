// Package web has the built dashboard.
package web

import (
	"embed"
	"io/fs"
)

// "npm run build" fills dist. In a fresh clone it only has .gitkeep, without which
// this would not compile; the build brings that file back from public.
//
//go:embed all:dist
var dist embed.FS

// Files returns the files of the dashboard. Without a build there is no index.html.
func Files() fs.FS {
	files, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err) // the name is not valid
	}
	return files
}
