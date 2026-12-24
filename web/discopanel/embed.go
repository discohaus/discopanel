package web

import (
	"embed"
	"io/fs"
)

//go:embed all:build
var files embed.FS

// Returns the embedded built frontend filesystem
func BuildFS() (fs.FS, error) {
	return fs.Sub(files, "build")
}
