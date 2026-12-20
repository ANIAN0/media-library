//go:build !windows

package core

import (
	"fmt"
	"os"
	"syscall"
)

func mediaFileIdentity(p string, info os.FileInfo) (string, error) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Ino != 0 {
		return fmt.Sprintf("%x:%x", st.Dev, st.Ino), nil
	}
	return "", nil
}

func isPlatformReparsePoint(_ os.FileInfo) bool {
	return false
}
func localVolume(string) bool               { return true }
func rootIdentity(p string) (string, error) { return CanonicalRootKey(p), nil }
