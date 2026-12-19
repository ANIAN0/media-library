//go:build windows

package core

import (
	"os/exec"
	"path/filepath"
)

// RevealInExplorer opens Windows Explorer with absPath selected (no shell concatenation).
func RevealInExplorer(absPath string) error {
	clean := filepath.Clean(absPath)
	cmd := exec.Command("explorer.exe", "/select,"+clean)
	return cmd.Start()
}

// OpenWithSystem opens absPath using the Windows default associated application.
func OpenWithSystem(absPath string) error {
	clean := filepath.Clean(absPath)
	cmd := exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", clean)
	return cmd.Start()
}
