//go:build !unix

package runner

import (
	"errors"
	"os"
	"os/exec"
)

// apply is unix only; the runner runs on Linux.
func (a *AgentUser) apply(*exec.Cmd) {}

func checkSharedDir(string, uint32, os.FileMode) error { return errors.New("runner: unix only") }
