//go:build windows

package core

import (
	"os"
	"syscall"
)

const fileAttributeReparsePoint = 0x0400

func isPlatformReparsePoint(info os.FileInfo) bool {
	if sys, ok := info.Sys().(*syscall.Win32FileAttributeData); ok && sys != nil {
		return sys.FileAttributes&fileAttributeReparsePoint != 0
	}
	return false
}
