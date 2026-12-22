// Package demo holds the sample project `baton demo` creates: a tiny Python program and a
// BACKLOG.md that shows every section of the board (a decision, ready, in progress, blocked,
// done with evidence). The files are embedded so the demo works from the binary alone.
package demo

import "embed"

// Project is the sample project's tree: files under the "project" directory.
//
//go:embed all:project
var Project embed.FS

// Root is the directory in Project that holds the files.
const Root = "project"
