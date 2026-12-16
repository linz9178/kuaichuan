//go:build windows

package desktop

import (
	"os/exec"
	"path/filepath"
	"syscall"
)

func openFolderInExplorer(dir string) error {
	cmd := exec.Command("explorer.exe", filepath.Clean(dir))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Start()
}

func revealFileInExplorer(path string) error {
	cmd := exec.Command("explorer.exe", "/select,"+filepath.Clean(path))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Start()
}
