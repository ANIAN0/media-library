//go:build !windows

package core

import "os"

func isPlatformReparsePoint(_ os.FileInfo) bool {
	return false
}
