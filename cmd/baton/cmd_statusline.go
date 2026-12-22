package main

import (
	"context"
	"io"
	"os"
	"time"

	"baton/internal/agents"
	"baton/internal/config"
)

func init() {
	register("statusline", "Claude Code status line: record the plan limits from stdin, then run the previous status line (set by baton hooks install)", cmdStatusLine)
}

// cmdStatusLine never blocks Claude Code: stdin is read for at most 2 s,
// the reading is a small file write, and a broken config only means the
// default data dir.
func cmdStatusLine(_ []string, out io.Writer) int {
	cfg, err := config.Load(config.DefaultPath())
	if err != nil {
		cfg = config.Default()
	}
	sl := agents.StatusLine{DataDir: cfg.DataDir, Stdin: os.Stdin, Stdout: out, Stderr: os.Stderr,
		ReadTimeout: 2 * time.Second, CmdTimeout: 30 * time.Second}
	return sl.Run(context.Background())
}
