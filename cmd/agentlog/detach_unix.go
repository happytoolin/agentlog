//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// detach keeps cmd running when the agent ends or kills its hooks.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
