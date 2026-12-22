//go:build !unix

package gate

import "os/exec"

func setProcGroup(*exec.Cmd) {}
