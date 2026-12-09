//go:build noui

// Package web omits embedded frontend assets for API-only builds.
package web

import "io/fs"

// Files is nil when built with the noui tag so the server serves API routes only.
var Files fs.FS
