//go:build !noui

// Package web embeds the built frontend assets.
package web

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var embeddedFiles embed.FS

// Files contains the production frontend build. The dist directory is kept in
// the repository with a .gitkeep placeholder so this package always compiles.
var Files fs.FS = embeddedFiles
