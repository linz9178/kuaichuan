//go:build windows

package hdc

import (
	"bytes"
	"context"
	"os/exec"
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
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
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
