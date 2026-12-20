package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// LaunchDesktop spawns media-desktop.exe from the same install directory as the caller.
// Uses an argument array (no shell) and detaches stdio so CLI returns immediately.
func LaunchDesktop(rootPath, selectRel string, collection ...string) error {
	desktop, err := DesktopPath()
	if err != nil {
		return err
	}
	args := make([]string, 0, 4)
	if rootPath != "" {
		args = append(args, "--root", rootPath)
	}
	if selectRel != "" {
		norm, err := ValidateRelativePath(selectRel)
		if err != nil {
			return err
		}
		if norm != "" {
			args = append(args, "--select", norm)
		}
	}

	if len(collection) > 0 && collection[0] != "" {
		args = append(args, "--collection="+collection[0])
	}
	cmd := exec.Command(desktop, args...)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return NewError(ErrCodeDesktopMissing, ExitPathOrRegistry, false, "check_desktop", "启动桌面端失败", err)
	}
	_ = cmd.Process.Release()
	return nil
}

func DesktopPath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", NewError(ErrCodeDesktopMissing, ExitPathOrRegistry, false, "reinstall", "无法定位当前程序目录", err)
	}
	name := "media-desktop"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	desktop := filepath.Join(filepath.Dir(exe), name)
	if info, err := os.Stat(desktop); err != nil || info.IsDir() {
		return "", NewError(ErrCodeDesktopMissing, ExitPathOrRegistry, false, "install_desktop", "未找到同目录的桌面端程序 "+name, err)
	}

	return desktop, nil
}
