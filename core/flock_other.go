//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package core

import (
	"errors"
	"os"
)

func flock(*os.File) (held bool, err error) {
	return false, errors.New("ubx cannot lock a file on this system, so it cannot keep a second apply out")
}
