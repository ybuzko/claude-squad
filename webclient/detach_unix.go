//go:build !windows

package webclient

import (
	"os/exec"
	"syscall"
)

// detach keeps the server running when cs or its terminal goes away.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
