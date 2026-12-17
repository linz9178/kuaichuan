//go:build !windows

package hdc

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"
)

const cmdPipeWaitDelay = 500 * time.Millisecond

type osRunner struct{}

func newOSRunner() Runner {
	return &osRunner{}
}

func (r *osRunner) Run(ctx context.Context, exe string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.WaitDelay = cmdPipeWaitDelay
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		err = nil
	}
	return out.String(), err
}

func (r *osRunner) IsProcessRunning(ctx context.Context, processName string) bool {
	checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	name := strings.TrimSuffix(processName, ".exe")
	cmd := exec.CommandContext(checkCtx, "pgrep", "-x", name)
	cmd.WaitDelay = cmdPipeWaitDelay
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		return true
	}
	return err == nil
}
