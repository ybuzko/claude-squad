//go:build windows

package webclient

import "os/exec"

func detach(*exec.Cmd) {}
