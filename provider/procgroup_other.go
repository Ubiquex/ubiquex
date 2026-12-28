//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package provider

import "os/exec"

func setOwnProcessGroup(*exec.Cmd) {}
