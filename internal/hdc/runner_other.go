//go:build !windows

package hdc

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
)

type osRunner struct{}

func newOSRunner() Runner {
	return &osRunner{}
}

func (r *osRunner) Run(ctx context.Context, exe string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, exe, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}

func (r *osRunner) IsProcessRunning(ctx context.Context, processName string) bool {
	name := strings.TrimSuffix(processName, ".exe")
	cmd := exec.CommandContext(ctx, "pgrep", "-x", name)
	return cmd.Run() == nil
}
