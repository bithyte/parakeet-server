//go:build !windows

package integration

import (
	"os/exec"
	"syscall"
)

func prepareStop(*exec.Cmd) {}

// askToStop sends SIGTERM.
func askToStop(cmd *exec.Cmd) error { return cmd.Process.Signal(syscall.SIGTERM) }
