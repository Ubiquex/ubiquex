//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package provider

import (
	"os/exec"
	"syscall"
)

func setOwnProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
