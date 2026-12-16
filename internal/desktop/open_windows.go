//go:build windows

package desktop

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"unsafe"
)

const swShowNormal = 1

var (
	shell32Open       = syscall.NewLazyDLL("shell32.dll")
	procShellExecuteW = shell32Open.NewProc("ShellExecuteW")
)

func shellExecuteOpen(verb, target, params string) error {
	vPtr, err := syscall.UTF16PtrFromString(verb)
	if err != nil {
		return err
	}
	tPtr, err := syscall.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	var pPtr *uint16
	if params != "" {
		pPtr, err = syscall.UTF16PtrFromString(params)
		if err != nil {
			return err
		}
	}
	ret, _, callErr := procShellExecuteW.Call(
		0,
		uintptr(unsafe.Pointer(vPtr)),
		uintptr(unsafe.Pointer(tPtr)),
		uintptr(unsafe.Pointer(pPtr)),
		0,
		swShowNormal,
	)
	if ret <= 32 {
		if callErr != nil && callErr != syscall.Errno(0) {
			return callErr
		}
		return fmt.Errorf("ShellExecuteW failed with code %d", ret)
	}
	return nil
}

func openFolderInExplorer(dir string) error {
	clean := filepath.Clean(dir)
	if clean == "" || clean == "." {
		return errors.New("接收目录路径无效")
	}
	if err := os.MkdirAll(clean, 0o755); err != nil {
		return fmt.Errorf("无法访问接收目录 %s: %w", clean, err)
	}
	if err := shellExecuteOpen("open", clean, ""); err == nil {
		return nil
	}
	// Fallback to explorer.exe without SW_HIDE so the window is visible and foregrounded.
	cmd := exec.Command("explorer.exe", clean)
	return cmd.Start()
}

func revealFileInExplorer(path string) error {
	clean := filepath.Clean(path)
	if clean == "" || clean == "." {
		return errors.New("文件路径无效")
	}
	if _, err := os.Stat(clean); err != nil {
		return errors.New("本地文件不存在，可能已被移动或删除")
	}
	params := fmt.Sprintf(`/select,"%s"`, clean)
	if err := shellExecuteOpen("open", "explorer.exe", params); err == nil {
		return nil
	}
	cmd := exec.Command("explorer.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine: fmt.Sprintf(`explorer.exe /select,"%s"`, clean),
	}
	return cmd.Start()
}

func openFileWithDefaultApp(path string) error {
	clean := filepath.Clean(path)
	if clean == "" || clean == "." {
		return errors.New("文件路径无效")
	}
	if _, err := os.Stat(clean); err != nil {
		return errors.New("本地文件不存在，可能已被移动或删除")
	}
	return shellExecuteOpen("open", clean, "")
}

func openExternalURL(rawURL string) error {
	return shellExecuteOpen("open", rawURL, "")
}
