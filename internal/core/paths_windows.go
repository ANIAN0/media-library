//go:build windows

package core

import (
	"fmt"
	"golang.org/x/sys/windows"
	"os"
	"path/filepath"
	"syscall"
)

const fileAttributeReparsePoint = 0x0400

func isPlatformReparsePoint(info os.FileInfo) bool {
	if sys, ok := info.Sys().(*syscall.Win32FileAttributeData); ok && sys != nil {
		return sys.FileAttributes&fileAttributeReparsePoint != 0
	}
	return false
}
func localVolume(p string) bool {
	v := filepath.VolumeName(p)
	if len(v) != 2 {
		return false
	}
	name, err := windows.UTF16PtrFromString(v + "\\")
	if err != nil {
		return false
	}
	switch windows.GetDriveType(name) {
	case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE, windows.DRIVE_RAMDISK:
		return true
	}
	return false
}
func mediaFileIdentity(p string, _ os.FileInfo) (string, error) { return rootIdentity(p) }
func rootIdentity(p string) (string, error) {
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return "", err
	}
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(h, &info); err != nil {
		return "", err
	}
	if info.FileAttributes&fileAttributeReparsePoint != 0 {
		return "", os.ErrPermission
	}
	return fmt.Sprintf("%x:%x:%x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow), nil
}
