//go:build windows

package hdc

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const cmdPipeWaitDelay = 500 * time.Millisecond

type osRunner struct {
	mu      sync.Mutex
	adbProc *os.Process
}

func newOSRunner() Runner {
	return &osRunner{}
}

func (r *osRunner) Run(ctx context.Context, exe string, args ...string) (string, error) {
	if isADBExecutable(exe) && len(args) > 0 {
		switch args[0] {
		case "start-server":
			return r.startADBServerDetached(ctx, exe)
		case "kill-server":
			return r.killADBServer(ctx, exe)
		}
	}

	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.WaitDelay = cmdPipeWaitDelay
	if isADBExecutable(exe) {
		cmd.Env = adbEnv()
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		// Direct child exited cleanly while a spawned daemon inherited stdio handles; WaitDelay cleanly broke the pipe wait.
		err = nil
	}
	return out.String(), err
}

// startADBServerDetached launches `adb nodaemon server` directly with nil stdio pipes so Go's exec.Cmd
// never hangs waiting for a forked daemon to close inherited stdout/stderr handles on Windows.
func (r *osRunner) startADBServerDetached(ctx context.Context, exe string) (string, error) {
	if probeADBServerProtocol("127.0.0.1:5037") {
		return "already running", nil
	}

	cmd := exec.Command(exe, "nodaemon", "server")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Env = adbEnv()
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return "", err
	}

	proc := cmd.Process
	r.mu.Lock()
	r.adbProc = proc
	r.mu.Unlock()

	go func() {
		_ = cmd.Wait()
		r.mu.Lock()
		if r.adbProc == proc {
			r.adbProc = nil
		}
		r.mu.Unlock()
	}()

	cleanupSpawned := func() {
		r.mu.Lock()
		if r.adbProc == proc {
			r.adbProc = nil
		}
		r.mu.Unlock()
		if proc != nil {
			_ = proc.Kill()
		}
	}

	// Wait until adb server opens TCP 127.0.0.1:5037.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if isTCPPortOpen("127.0.0.1:5037") {
			// adb v37 libusb on Windows executes its initial in-house USB bus scan ~2s after server start.
			select {
			case <-ctx.Done():
				cleanupSpawned()
				return "", ctx.Err()
			case <-time.After(2200 * time.Millisecond):
			}
			return "daemon started", nil
		}
		select {
		case <-ctx.Done():
			cleanupSpawned()
			return "", ctx.Err()
		case <-time.After(120 * time.Millisecond):
		}
	}
	cleanupSpawned()
	return "", context.DeadlineExceeded
}

func (r *osRunner) killADBServer(ctx context.Context, exe string) (string, error) {
	killCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	cmd := exec.CommandContext(killCtx, exe, "kill-server")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.WaitDelay = cmdPipeWaitDelay
	cmd.Env = adbEnv()
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		err = nil
	}
	cancel()

	r.mu.Lock()
	proc := r.adbProc
	r.adbProc = nil
	r.mu.Unlock()
	if proc != nil {
		_ = proc.Kill()
	}

	// Wait briefly until port 5037 closes cleanly before restarting, honoring ctx cancellation.
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) && isTCPPortOpen("127.0.0.1:5037") {
		select {
		case <-ctx.Done():
			return out.String(), ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return out.String(), err
}

func adbEnv() []string {
	// Windows 11 built-in winusb.inf devices (Honor / Huawei / Android MS OS Descriptors)
	// often expose custom DeviceInterfaceGUIDs; ADB_LIBUSB=1 discovers them by USB class 0xFF/0x42/0x01.
	if _, exists := os.LookupEnv("ADB_LIBUSB"); !exists {
		return append(os.Environ(), "ADB_LIBUSB=1")
	}
	return os.Environ()
}

func isADBExecutable(exe string) bool {
	base := strings.ToLower(filepath.Base(exe))
	return base == "adb.exe" || base == "adb"
}

func isTCPPortOpen(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 150*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func (r *osRunner) IsProcessRunning(ctx context.Context, processName string) bool {
	if strings.EqualFold(processName, "adb.exe") || strings.EqualFold(processName, "adb") {
		return probeADBServerProtocol("127.0.0.1:5037")
	}
	checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(checkCtx, "tasklist", "/FI", "IMAGENAME eq "+processName, "/NH")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.WaitDelay = cmdPipeWaitDelay
	out, err := cmd.Output()
	if err != nil && !(errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success()) {
		return false
	}
	return strings.Contains(strings.ToLower(string(out)), strings.ToLower(processName))
}
