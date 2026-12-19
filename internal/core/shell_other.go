//go:build !windows

package core

import "os/exec"

// RevealInExplorer is a stub on non-Windows hosts.
func RevealInExplorer(absPath string) error {
	return exec.Command("xdg-open", absPath).Start()
}

// OpenWithSystem opens a file via the OS handler.
func OpenWithSystem(absPath string) error {
	return exec.Command("xdg-open", absPath).Start()
}
