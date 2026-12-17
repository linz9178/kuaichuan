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

	got := ParseTargets("SERIAL_HDC_001\tUnauthorized\r\n")
	if len(got) != 1 || got[0].Serial != "SERIAL_HDC_001" || got[0].State != "unauthorized" {
		t.Fatalf("unexpected unauthorized parse: %+v", got)
	}

	got = ParseTargets("SERIAL_HDC_001\r\n")
	if len(got) != 1 || got[0].Serial != "SERIAL_HDC_001" || got[0].State != "connected" {
		t.Fatalf("unexpected connected parse: %+v", got)
	}

	ls := "SERIAL_HDC_001    tcp:18899 tcp:18899    [Reverse]\r\n"
	if !ParseFportLS(ls, 18899) {
		t.Fatalf("expected ParseFportLS true for %q", ls)
	}
	if ParseFportLS(ls, 18900) {
		t.Fatalf("expected ParseFportLS false for wrong port")
	}
	if ParseFportLS("SERIAL_HDC_001    tcp:18899 tcp:18899    [Forward]\r\n", 18899) {
		t.Fatalf("expected ParseFportLS false for forward rule")
	}
	if !ParseFportLSPair("SERIAL_HDC_001    tcp:18899 tcp:18901    [Reverse]\r\n", 18899, 18901) {
		t.Fatalf("expected ParseFportLSPair true for cross-port reverse rule")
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
				return "SERIAL_HDC_001\tUnauthorized\r\n", nil
			default:
				return "SERIAL_HDC_001\r\n", nil
			}
		case strings.Contains(cmd, "param get const.product.software.version"):
			return "HarmonyOS 6.0.0.100\r\n", nil
		case strings.HasSuffix(cmd, "fport ls"):
			if fportActive {
				return "SERIAL_HDC_001    tcp:18899 tcp:18899    [Reverse]\r\n", nil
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
	if st := mgr.Status(); st.State != StateUnauthorized || st.DeviceID != "SERIAL_HDC_001" {
		t.Fatalf("phase 1 expected unauthorized, got %+v", st)
	}

	phase = 2
	mgr.poll(ctx)
	st := mgr.Status()
	if st.State != StateConnected || !st.TunnelActive || st.OSVersion != "HarmonyOS 6.0.0.100" || !st.CanAutoOpen {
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
		"SERIAL_ADB_001         device product:PhoneA model:Phone_A device:devA transport_id:1",
		"SERIAL_UNAUTH_02       unauthorized transport_id:2",
		"SERIAL_OFF_03          offline",
		"",
	}, "\r\n")

	devs := ParseADBDevices(raw)
	if len(devs) != 3 {
		t.Fatalf("expected 3 adb devices, got %+v", devs)
	}
	if devs[0].Serial != "SERIAL_ADB_001" || devs[0].State != "connected" || devs[0].Model != "Phone A" {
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
	if !ParseADBReverseLSPair("UsbFfs tcp:18899 tcp:18902\r\n", 18899, 18902) {
		t.Fatalf("expected cross-port ADB reverse pair match")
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

func TestClassifyUSBNetAdapterAndAppleUSB(t *testing.T) {
	cases := []struct {
		friendly string
		desc     string
		wantKind string
		wantOK   bool
	}{
		{"以太网 3", "Apple Mobile Device Ethernet", "ios_usb", true},
		{"iPhone USB", "AppleUSBEthernet", "ios_usb", true},
		{"以太网 4", "Remote NDIS based Internet Sharing Device", "usb_net", true},
		{"USB", "USB NCM Host Device", "usb_net", true},
		{"CatBox", "Meta Tunnel", "", false},
		{"本地连接", "Wintun Userspace Tunnel", "", false},
		{"Radmin VPN", "Famatech Radmin VPN Ethernet Adapter", "", false},
		{"以太网", "Realtek PCIe 2.5GbE Family Controller", "", false},
		{"vEthernet (WSL)", "Hyper-V Virtual Ethernet Adapter #2", "", false},
		{"WLAN", "Intel(R) Wi-Fi 6E AX211 160MHz", "", false},
	}
	for _, tc := range cases {
		kind, ok := ClassifyUSBNetAdapter(tc.friendly, tc.desc)
		if kind != tc.wantKind || ok != tc.wantOK {
			t.Fatalf("ClassifyUSBNetAdapter(%q, %q) = (%q, %v), want (%q, %v)", tc.friendly, tc.desc, kind, ok, tc.wantKind, tc.wantOK)
		}
	}

	if !IsValidUSBNetIPv4("172.20.10.2") || !IsValidUSBNetIPv4("192.168.42.10") {
		t.Fatalf("expected private USB-Net IPv4 addresses valid")
	}
	if IsValidUSBNetIPv4("169.254.12.3") || IsValidUSBNetIPv4("127.0.0.1") || IsValidUSBNetIPv4("8.8.8.8") {
		t.Fatalf("expected APIPA/loopback/public IPv4 rejected")
	}

	if !ParseAppleUSBDevicePresent([]string{`USB\VID_05AC&PID_12A8\0000813000123456`}) {
		t.Fatalf("expected iPhone VID_05AC&PID_12A8 detected")
	}
	if !ParseAppleUSBDevicePresent([]string{`USB\VID_05AC&PID_12AB\IPAD01`}) {
		t.Fatalf("expected iPad VID_05AC&PID_12AB detected")
	}
	if ParseAppleUSBDevicePresent([]string{`USB\VID_05AC&PID_0267\MAGIC_KEYBOARD`, `USB\VID_12D1&PID_1101\DEV1`}) {
		t.Fatalf("expected non-iOS devices ignored")
	}

	if isPhone, name, isHDB, isADB := ClassifyUSBPhoneNode(
		`USB\VID_339B&PID_107F&MI_00\9&1234`,
		"WPD",
		"DemoPhone X",
		"MTP USB Device",
		[]string{`USB\MS_COMP_MTP`},
	); !isPhone || name != "DemoPhone X" || isHDB || isADB {
		t.Fatalf("expected WPD MTP phone detected with real name, got (%v, %q, %v, %v)", isPhone, name, isHDB, isADB)
	}
	if isPhone, name, isHDB, isADB := ClassifyUSBPhoneNode(
		`USB\VID_339B&PID_107F&MI_02\9&1234`,
		"USBDevice",
		"ADB Interface",
		"WinUSB 设备",
		[]string{`USB\Class_ff&SubClass_42&Prot_01`},
	); !isPhone || name != "" || isHDB || !isADB {
		t.Fatalf("expected ADB WinUSB interface detected without generic name, got (%v, %q, %v, %v)", isPhone, name, isHDB, isADB)
	}
	if isPhone, _, isHDB, _ := ClassifyUSBPhoneNode(
		`USB\VID_339B&PID_107F&MI_03\9&1234`,
		"",
		"HDB Interface",
		"",
		[]string{`USB\Class_ff&SubClass_48&Prot_01`},
	); !isPhone || !isHDB {
		t.Fatalf("expected HDB Interface detected, got (%v, %v)", isPhone, isHDB)
	}
	if isPhone, _, _, _ := ClassifyUSBPhoneNode(
		`USB\VID_0B05&PID_1BED&MI_00\9&1234`,
		"USBDevice",
		"AURA LED Controller",
		"AURA LED Controller",
		[]string{`USB\Class_03&SubClass_00&Prot_00`},
	); isPhone {
		t.Fatalf("expected motherboard RGB controller rejected")
	}
}

func TestADBAutoRestartWhenWindowsSeesADBInterface(t *testing.T) {
	restarted := false
	adbReverse := false
	runner := &mockRunner{running: true}
	runner.handler = func(exe string, args []string) (string, error) {
		cmd := strings.Join(args, " ")
		switch {
		case cmd == "kill-server":
			restarted = true
			return "", nil
		case cmd == "start-server":
			return "daemon started", nil
		case cmd == "version":
			return "Version 37.0.3-16887417\r\n", nil
		case cmd == "devices -l":
			if !restarted {
				// Simulate Windows libusb same-VID/PID hotplug cache miss before restart.
				return "List of devices attached\r\n\r\n", nil
			}
			return "List of devices attached\r\nSERIAL_ADB_002 device model:Demo_Phone\r\n", nil
		case strings.Contains(cmd, "getprop ro.config.marketing_name"):
			return "DemoPhone\r\n", nil
		case strings.Contains(cmd, "getprop ro.build.display.id"):
			return "Android 14\r\n", nil
		case strings.HasSuffix(cmd, "reverse --list"):
			if adbReverse {
				return "UsbFfs tcp:18899 tcp:18899\r\n", nil
			}
			return "", nil
		case strings.HasSuffix(cmd, "reverse tcp:18899 tcp:18899"):
			adbReverse = true
			return "18899\r\n", nil
		}
		return "", nil
	}

	fakeADB := t.TempDir() + `\adb.exe`
	if err := os.WriteFile(fakeADB, []byte("adb"), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr := NewDualManagerWithRunner(18899, "", fakeADB, runner, nil)
	mgr.findHDCFn = func(string) string { return "" }
	mgr.SetUSBNetDetector(func() USBProbeResult {
		return USBProbeResult{
			PhoneUSB:        true,
			PhoneName:       "DemoPhone",
			HasADBInterface: true,
			ADBHardwareSig:  `USB\VID_339B&PID_107F&MI_02\9&1234`,
		}
	})

	mgr.poll(context.Background())
	st := mgr.Status()
	if !restarted || !adbReverse || st.State != StateConnected || st.Engine != "adb" {
		t.Fatalf("expected automatic ADB restart & connection on hotplug miss, got restarted=%v reverse=%v st=%+v", restarted, adbReverse, st)
	}
}

func TestPluggedAndroidPhoneWithoutUSBDebuggingShowsNeedsSetup(t *testing.T) {
	runner := &mockRunner{}
	mgr := NewDualManagerWithRunner(18899, "", "", runner, nil)
	mgr.findHDCFn = func(string) string { return "" }
	mgr.findADBFn = func(string) string { return "" }
	mgr.SetUSBNetDetector(func() USBProbeResult {
		return USBProbeResult{
			PhoneUSB:   true,
			PhoneName:  "DemoPhone X",
			HasHDBOnly: true,
		}
	})
	mgr.poll(context.Background())
	st := mgr.Status()
	if st.State != StateNeedsSetup || st.Engine != "usb_setup" || !st.PhoneUSBDetected || st.PhoneUSBName != "DemoPhone X" {
		t.Fatalf("expected usb_setup needs_setup for plugged phone without USB debugging, got %+v", st)
	}
	if !strings.Contains(st.Message, "USB 调试") || !strings.Contains(st.Message, "HDB") {
		t.Fatalf("expected actionable HDB/USB debug hint, got %q", st.Message)
	}
}

func TestIPhoneUSBSetupAndDirectConnectWithoutTools(t *testing.T) {
	runner := &mockRunner{}
	mgr := NewDualManagerWithRunner(18900, "", "", runner, nil)
	// Force no hdc/adb installed on the machine to verify iPhone / USB-Net works standalone.
	mgr.findHDCFn = func(string) string { return "" }
	mgr.findADBFn = func(string) string { return "" }

	// Phase 1: iPhone plugged in via USB, Personal Hotspot not enabled yet.
	mgr.SetUSBNetDetector(func() USBProbeResult {
		return USBProbeResult{AppleUSB: true}
	})
	mgr.poll(context.Background())
	st := mgr.Status()
	if st.State != StateNeedsSetup || st.Engine != "ios_usb" || !st.AppleUSBDetected {
		t.Fatalf("expected needs_setup for plugged iPhone without hotspot, got %+v", st)
	}

	// Phase 2: User toggles Personal Hotspot -> Apple Mobile Device Ethernet gets IPv4 172.20.10.2.
	mgr.SetUSBNetDetector(func() USBProbeResult {
		return USBProbeResult{
			AppleUSB: true,
			Adapters: []USBNetAdapter{{
				ID:          "usbnet-7-172.20.10.2",
				Name:        "以太网 3",
				Description: "Apple Mobile Device Ethernet",
				IPv4:        "172.20.10.2",
				Kind:        "ios_usb",
			}},
		}
	})
	mgr.poll(context.Background())
	st = mgr.Status()
	if st.State != StateConnected || st.Engine != "ios_usb" || st.PhoneURL != "http://172.20.10.2:18900" {
		t.Fatalf("expected connected ios_usb on 172.20.10.2:18900, got %+v", st)
	}
	if len(st.USBNetIPs) != 1 || st.USBNetIPs[0] != "172.20.10.2" {
		t.Fatalf("expected USBNetIPs populated, got %+v", st.USBNetIPs)
	}
}

func TestMultiEngineAutoPortCrossMappingAndOpenOnPhones(t *testing.T) {
	hdcReverse := false
	adbReverse := false
	hdcRunning := false
	adbRunning := false
	openedHDC := false
	openedADB := false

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
				return "SERIAL_HDC_001\r\n", nil
			case strings.Contains(cmd, "param get const.product.software.version"):
				return "HarmonyOS 6.0.0\r\n", nil
			case strings.HasSuffix(cmd, "fport ls"):
				if hdcReverse {
					return "SERIAL_HDC_001    tcp:18899 tcp:18905    [Reverse]\r\n", nil
				}
				return "[Empty]\r\n", nil
			case strings.Contains(cmd, "rport tcp:18899 tcp:18905"):
				hdcReverse = true
				return "Forwardport result:OK\r\n", nil
			case strings.Contains(cmd, "fport rm tcp:18899 tcp:18905"):
				hdcReverse = false
				return "Remove forward ruler success\r\n", nil
			case strings.Contains(cmd, "ohos.want.action.viewData"):
				openedHDC = true
				return "start ability successfully.\r\n", nil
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
				return "List of devices attached\r\nSERIAL_ADB_001       device model:Phone_A\r\n", nil
			case strings.Contains(cmd, "getprop ro.config.marketing_name"):
				return "AndroidPhone\r\n", nil
			case strings.Contains(cmd, "getprop ro.build.display.id"):
				return "Android 15\r\n", nil
			case strings.HasSuffix(cmd, "reverse --list"):
				if adbReverse {
					return "UsbFfs tcp:18899 tcp:18905\r\n", nil
				}
				return "", nil
			case strings.HasSuffix(cmd, "reverse tcp:18899 tcp:18905"):
				adbReverse = true
				return "", nil
			case strings.Contains(cmd, "reverse --remove tcp:18899"):
				adbReverse = false
				return "", nil
			case strings.Contains(cmd, "android.intent.action.VIEW"):
				openedADB = true
				return "Starting: Intent\r\n", nil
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
	// Simulate PC server auto-shifted to 18905 while preserving phone bookmark port 18899.
	mgr.SetPort(18905, 18899, true)
	// Also plug in an iPhone simultaneously!
	mgr.SetUSBNetDetector(func() USBProbeResult {
		return USBProbeResult{
			AppleUSB: true,
			Adapters: []USBNetAdapter{{
				ID:          "usbnet-9-172.20.10.2",
				Name:        "Apple Mobile Device Ethernet",
				Description: "Apple Mobile Device Ethernet",
				IPv4:        "172.20.10.2",
				Kind:        "ios_usb",
			}},
		}
	})

	ctx := context.Background()
	mgr.poll(ctx)

	st := mgr.Status()
	if st.State != StateConnected || st.Engine != "multi" || !st.TunnelActive || len(st.Devices) != 3 {
		t.Fatalf("expected 3-engine multi connected status, got %+v", st)
	}
	if len(st.PhoneURLs) != 2 {
		t.Fatalf("expected 2 distinct PhoneURLs (127.0.0.1:18899 + 172.20.10.2:18905), got %+v", st.PhoneURLs)
	}
	if !hdcReverse || !adbReverse {
		t.Fatalf("expected both cross-port hdc and adb reverse tunnels active")
	}

	// Test one-click OpenURLOnPhones launches browsers on ADB + HDC devices.
	launched, err := mgr.OpenURLOnPhones(ctx)
	if err != nil || launched != 2 || !openedHDC || !openedADB {
		t.Fatalf("expected OpenURLOnPhones to launch 2 devices, got launched=%d err=%v hdc=%v adb=%v", launched, err, openedHDC, openedADB)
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

func TestOpenURLDetectsExitZeroFailureAndStatusChangeOnURLDiff(t *testing.T) {
	runner := &mockRunner{running: true}
	runner.handler = func(exe string, args []string) (string, error) {
		cmd := strings.Join(args, " ")
		if strings.Contains(cmd, "android.intent.action.VIEW") {
			// Android `am start` prints "Error:" while still exiting with status 0.
			return "Starting: Intent { act=android.intent.action.VIEW }\r\nError: Activity not started, unable to resolve Intent\r\n", nil
		}
		return "", nil
	}

	changes := 0
	mgr := NewDualManagerWithRunner(18899, "", "", runner, func(Status) {
		changes++
	})
	mgr.setStatus(Status{
		State:        StateConnected,
		Engine:       "adb",
		ADBPath:      `C:\fake\adb.exe`,
		TunnelActive: true,
		PhoneURL:     "http://127.0.0.1:18899",
		PhoneURLs:    []PhoneEndpoint{{Label: "Android · ADB", Engine: "adb", URL: "http://127.0.0.1:18899", CanAutoOpen: true}},
		Devices: []DeviceSummary{{
			Serial:       "DEV1",
			Engine:       "adb",
			PhoneURL:     "http://127.0.0.1:18899",
			CanAutoOpen:  true,
			State:        "connected",
			TunnelActive: true,
		}},
	})
	if _, err := mgr.OpenURLOnPhones(context.Background()); err == nil {
		t.Fatalf("expected OpenURLOnPhones to fail when am start outputs Error: with exit 0")
	}

	before := changes
	// Same Device count (1) and same primary PhoneURL, but PhoneURLs second endpoint added -> must emit change.
	mgr.setStatus(Status{
		State:        StateConnected,
		Engine:       "adb",
		ADBPath:      `C:\fake\adb.exe`,
		TunnelActive: true,
		PhoneURL:     "http://127.0.0.1:18899",
		PhoneURLs: []PhoneEndpoint{
			{Label: "Android · ADB", Engine: "adb", URL: "http://127.0.0.1:18899", CanAutoOpen: true},
			{Label: "iPhone USB", Engine: "ios_usb", URL: "http://172.20.10.2:18899", CanAutoOpen: false},
		},
		Devices: []DeviceSummary{{
			Serial:       "DEV1",
			Engine:       "adb",
			PhoneURL:     "http://127.0.0.1:18899",
			CanAutoOpen:  true,
			State:        "connected",
			TunnelActive: true,
		}},
	})
	if changes != before+1 {
		t.Fatalf("expected setStatus to detect PhoneURLs change even when len(Devices) unchanged, changes=%d before=%d", changes, before)
	}
}
