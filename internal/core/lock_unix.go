//go:build !windows

package core

import (
	"golang.org/x/sys/unix"
	"os"
)

func lockFile(f *os.File, exclusive bool) error {
	flags := unix.LOCK_SH
	if exclusive {
		flags = unix.LOCK_EX
	}
	return unix.Flock(int(f.Fd()), flags|unix.LOCK_NB)
}
