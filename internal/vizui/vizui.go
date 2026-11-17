// Package vizui holds the built visualizer front end.
//
// The source lives in viz/ (React, TypeScript, Canvas). `npm run build` there
// writes into dist/, and the result is committed so that
//
//	go run ./cmd/anvil-viz
//
// works on a machine with no Node installed.
package vizui

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var dist embed.FS

// FS returns the built front end, rooted at its index.html.
func FS() fs.FS {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err) // the directory is embedded at compile time; this cannot fail
	}
	return sub
}
