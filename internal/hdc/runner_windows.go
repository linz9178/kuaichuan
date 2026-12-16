//go:build windows

package hdc

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

type osRunner struct{}

func newOSRunner() Runner {
	return &osRunner{}
}

func (r *osRunner) Run(ctx context.Context, exe string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if isADBExecutable(exe) {
		// Windows 11 built-in winusb.inf devices (e.g. Honor / Huawei / Android MS OS Descriptors)
		// often use non-Google DeviceInterfaceGUIDs; ADB_LIBUSB=1 discovers them by USB class 0xFF/0x42/0x01.
		if _, exists := os.LookupEnv("ADB_LIBUSB"); !exists {
			cmd.Env = append(os.Environ(), "ADB_LIBUSB=1")
		}
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}

func isADBExecutable(exe string) bool {
	base := strings.ToLower(filepath.Base(exe))
	return base == "adb.exe" || base == "adb"
}

func (r *osRunner) IsProcessRunning(ctx context.Context, processName string) bool {
	cmd := exec.CommandContext(ctx, "tasklist", "/FI", "IMAGENAME eq "+processName, "/NH")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(string(out)), strings.ToLower(processName))
}
