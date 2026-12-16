package hdc

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
)

type mockCall struct {
	exe  string
	args []string
}

type mockRunner struct {
	mu      sync.Mutex
	running bool
	calls   []mockCall
	handler func(exe string, args []string) (string, error)
}

func (r *mockRunner) Run(ctx context.Context, exe string, args ...string) (string, error) {
	r.mu.Lock()
	r.calls = append(r.calls, mockCall{exe: exe, args: append([]string(nil), args...)})
	h := r.handler
	r.mu.Unlock()
	if h != nil {
		return h(exe, args)
	}
	return "", nil
}

func (r *mockRunner) IsProcessRunning(ctx context.Context, processName string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running
}

func TestParseTargetsAndFportLS(t *testing.T) {
	if got := ParseTargets("[Empty]\r\n"); len(got) != 0 {
		t.Fatalf("expected empty targets, got %+v", got)
	}

	got := ParseTargets("6YB0226912024754\tUnauthorized\r\n")
	if len(got) != 1 || got[0].Serial != "6YB0226912024754" || got[0].State != "unauthorized" {
		t.Fatalf("unexpected unauthorized parse: %+v", got)
	}

	got = ParseTargets("6YB0226912024754\r\n")
	if len(got) != 1 || got[0].Serial != "6YB0226912024754" || got[0].State != "connected" {
		t.Fatalf("unexpected connected parse: %+v", got)
	}

	ls := "6YB0226912024754    tcp:18899 tcp:18899    [Reverse]\r\n"
	if !ParseFportLS(ls, 18899) {
		t.Fatalf("expected ParseFportLS true for %q", ls)
	}
	if ParseFportLS(ls, 18900) {
		t.Fatalf("expected ParseFportLS false for wrong port")
	}
	if ParseFportLS("6YB0226912024754    tcp:18899 tcp:18899    [Forward]\r\n", 18899) {
		t.Fatalf("expected ParseFportLS false for forward rule")
	}
}

func TestManagerTransitionsAndShutdown(t *testing.T) {
	phase := 0
	var fportActive bool
	runner := &mockRunner{}
	runner.handler = func(exe string, args []string) (string, error) {
		cmd := strings.Join(args, " ")
		switch {
		case cmd == "start":
			runner.mu.Lock()
			runner.running = true
			runner.mu.Unlock()
			return "", nil
		case cmd == "-v":
			return "Ver: 3.1.0e\r\n", nil
		case cmd == "list targets":
			switch phase {
			case 0:
				return "[Empty]\r\n", nil
			case 1:
				return "6YB0226912024754\tUnauthorized\r\n", nil
			default:
				return "6YB0226912024754\r\n", nil
			}
		case strings.Contains(cmd, "param get const.product.software.version"):
			return "MLN-AL00 7.0.0.130(SP6C00E130R3P4)\r\n", nil
		case strings.HasSuffix(cmd, "fport ls"):
			if fportActive {
				return "6YB0226912024754    tcp:18899 tcp:18899    [Reverse]\r\n", nil
			}
			return "[Empty]\r\n", nil
		case strings.Contains(cmd, "rport tcp:18899 tcp:18899"):
			fportActive = true
			return "Forwardport result:OK\r\n", nil
		case strings.Contains(cmd, "fport rm tcp:18899 tcp:18899"):
			fportActive = false
			return "Remove forward ruler success\r\n", nil
		case cmd == "kill":
			runner.mu.Lock()
			runner.running = false
			runner.mu.Unlock()
			return "", nil
		}
		return "", nil
	}

	mgr := NewManagerWithRunner(18899, `C:\fake\hdc.exe`, runner, nil)
	// Override FindHDC in test via existing file? No: poll calls FindHDC(override),
	// so test poll directly with an existing temp file as override.
	fakeHDC := t.TempDir() + `\hdc.exe`
	if err := os.WriteFile(fakeHDC, []byte("exe"), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr.SetHDCPath(fakeHDC)

	ctx := context.Background()
	mgr.poll(ctx)
	if st := mgr.Status(); st.State != StateDisconnected {
		t.Fatalf("phase 0 expected disconnected, got %+v", st)
	}

	phase = 1
	mgr.poll(ctx)
	if st := mgr.Status(); st.State != StateUnauthorized || st.DeviceID != "6YB0226912024754" {
		t.Fatalf("phase 1 expected unauthorized, got %+v", st)
	}

	phase = 2
	mgr.poll(ctx)
	st := mgr.Status()
	if st.State != StateConnected || !st.TunnelActive || st.OSVersion != "MLN-AL00 7.0.0.130(SP6C00E130R3P4)" {
		t.Fatalf("phase 2 expected connected with OSVersion, got %+v", st)
	}

	// Simulate dropped rport: next poll should re-create it automatically.
	fportActive = false
	mgr.poll(ctx)
	if !fportActive || mgr.Status().State != StateConnected {
		t.Fatalf("expected watchdog to re-establish rport")
	}

	// Shutdown should remove fport and kill the server we started.
	mgr.Shutdown(ctx)
	if fportActive {
		t.Fatalf("expected Shutdown to remove fport")
	}
	if runner.IsProcessRunning(ctx, "hdc.exe") {
		t.Fatalf("expected Shutdown to kill hdc server we started")
	}
}

func TestFindHDCFallbackOrder(t *testing.T) {
	got := findHDCWith(
		`C:\missing\hdc.exe`,
		`C:\app`,
		func(string) (string, error) { return "", context.DeadlineExceeded },
		[]string{`C:\hisuite\hdc.exe`},
		func(p string) bool { return p == `C:\hisuite\hdc.exe` },
	)
	if got != `C:\hisuite\hdc.exe` {
		t.Fatalf("expected HiSuite fallback, got %q", got)
	}
}

func TestParseADBDevicesAndReverseLS(t *testing.T) {
	raw := strings.Join([]string{
		"* daemon not running; starting now at tcp:5037",
		"* daemon started successfully",
		"List of devices attached",
		"GMG0221309002246       device product:ELS-AN10 model:ELS_AN10 device:HWELS transport_id:1",
		"ABC123456              unauthorized transport_id:2",
		"OFF999                 offline",
		"",
	}, "\r\n")

	devs := ParseADBDevices(raw)
	if len(devs) != 3 {
		t.Fatalf("expected 3 adb devices, got %+v", devs)
	}
	if devs[0].Serial != "GMG0221309002246" || devs[0].State != "connected" || devs[0].Model != "ELS AN10" {
		t.Fatalf("unexpected device 0: %+v", devs[0])
	}
	if devs[1].State != "unauthorized" || devs[2].State != "offline" {
		t.Fatalf("unexpected device states: %+v", devs)
	}

	if !ParseADBReverseLS("UsbFfs tcp:18899 tcp:18899\r\n", 18899) {
		t.Fatalf("expected UsbFfs reverse match")
	}
	if !ParseADBReverseLS("(reverse) tcp:18899 tcp:18899\n", 18899) {
		t.Fatalf("expected (reverse) match")
	}
	if ParseADBReverseLS("UsbFfs tcp:18899 tcp:18899\n", 18900) {
		t.Fatalf("expected false for mismatched port")
	}

	ver := ParseADBVersion("Android Debug Bridge version 1.0.41\r\nVersion 37.0.3-16887417\r\n")
	if ver != "37.0.3-16887417" {
		t.Fatalf("unexpected adb version: %q", ver)
	}

	found := findADBWith(
		`C:\missing\adb.exe`,
		`C:\app`,
		func(string) (string, error) { return "", context.DeadlineExceeded },
		[]string{`C:\Users\u\AppData\Roaming\Kuaichuan\tools\adb.exe`},
		func(p string) bool { return p == `C:\Users\u\AppData\Roaming\Kuaichuan\tools\adb.exe` },
	)
	if found != `C:\Users\u\AppData\Roaming\Kuaichuan\tools\adb.exe` {
		t.Fatalf("expected appdata adb fallback, got %q", found)
	}
}

func TestDualEngineSimultaneousHDCAndADB(t *testing.T) {
	hdcReverse := false
	adbReverse := false
	hdcRunning := false
	adbRunning := false

	runner := &mockRunner{}
	runner.handler = func(exe string, args []string) (string, error) {
		cmd := strings.Join(args, " ")
		if strings.HasSuffix(strings.ToLower(exe), "hdc.exe") {
			switch {
			case cmd == "start":
				hdcRunning = true
				return "", nil
			case cmd == "-v":
				return "Ver: 3.1.0e\r\n", nil
			case cmd == "list targets":
				return "6YB0226912024754\r\n", nil
			case strings.Contains(cmd, "param get const.product.software.version"):
				return "MLN-AL00 7.0.0.130\r\n", nil
			case strings.HasSuffix(cmd, "fport ls"):
				if hdcReverse {
					return "6YB0226912024754    tcp:18899 tcp:18899    [Reverse]\r\n", nil
				}
				return "[Empty]\r\n", nil
			case strings.Contains(cmd, "rport tcp:18899 tcp:18899"):
				hdcReverse = true
				return "Forwardport result:OK\r\n", nil
			case strings.Contains(cmd, "fport rm tcp:18899 tcp:18899"):
				hdcReverse = false
				return "Remove forward ruler success\r\n", nil
			case cmd == "kill":
				hdcRunning = false
				return "", nil
			}
		} else {
			switch {
			case cmd == "start-server":
				adbRunning = true
				return "", nil
			case cmd == "version":
				return "Android Debug Bridge version 1.0.41\r\nVersion 37.0.3-16887417\r\n", nil
			case cmd == "devices -l":
				return "List of devices attached\r\nGMG0221309002246       device model:ELS_AN10\r\n", nil
			case strings.Contains(cmd, "getprop ro.config.marketing_name"):
				return "HUAWEI P40 Pro+\r\n", nil
			case strings.Contains(cmd, "getprop ro.build.display.id"):
				return "ELS-AN10 4.2.0.120\r\n", nil
			case strings.HasSuffix(cmd, "reverse --list"):
				if adbReverse {
					return "UsbFfs tcp:18899 tcp:18899\r\n", nil
				}
				return "", nil
			case strings.HasSuffix(cmd, "reverse tcp:18899 tcp:18899"):
				adbReverse = true
				return "", nil
			case strings.Contains(cmd, "reverse --remove tcp:18899"):
				adbReverse = false
				return "", nil
			case cmd == "kill-server":
				adbRunning = false
				return "", nil
			}
		}
		return "", nil
	}

	tmp := t.TempDir()
	fakeHDC := tmp + `\hdc.exe`
	fakeADB := tmp + `\adb.exe`
	if err := os.WriteFile(fakeHDC, []byte("hdc"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeADB, []byte("adb"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := NewDualManagerWithRunner(18899, fakeHDC, fakeADB, runner, nil)
	ctx := context.Background()
	mgr.poll(ctx)

	st := mgr.Status()
	if st.State != StateConnected || st.Engine != "hdc+adb" || !st.TunnelActive || len(st.Devices) != 2 {
		t.Fatalf("expected dual connected status, got %+v", st)
	}
	if !hdcReverse || !adbReverse {
		t.Fatalf("expected both hdc and adb reverse tunnels active")
	}

	// Drop ADB reverse rule and verify next poll self-heals it.
	adbReverse = false
	mgr.poll(ctx)
	if !adbReverse {
		t.Fatalf("expected ADB reverse tunnel to self-heal")
	}

	// Clean shutdown should remove both reverse tunnels and stop both self-started servers.
	mgr.Shutdown(ctx)
	if hdcReverse || adbReverse {
		t.Fatalf("expected Shutdown to remove both tunnels (hdc=%v adb=%v)", hdcReverse, adbReverse)
	}
	if hdcRunning || adbRunning {
		t.Fatalf("expected Shutdown to stop self-started daemons (hdc=%v adb=%v)", hdcRunning, adbRunning)
	}
}
