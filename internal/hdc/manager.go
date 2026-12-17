package hdc

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	StateNoHDC        = "no_hdc"
	StateDisconnected = "disconnected"
	StateUnauthorized = "unauthorized"
	StateNeedsSetup   = "needs_setup"
	StateConnecting   = "connecting"
	StateConnected    = "connected"
	StateError        = "error"
)

// Runner abstracts external command execution so USB watchdog logic is testable without hardware.
type Runner interface {
	Run(ctx context.Context, exe string, args ...string) (string, error)
	IsProcessRunning(ctx context.Context, processName string) bool
}

// Target represents a single device entry from `hdc list targets`.
type Target struct {
	Serial string
	State  string // "connected", "unauthorized", "offline"
}

// PhoneEndpoint describes one live reachable URL for a connected phone (loopback USB tunnel or USB Ethernet IP).
type PhoneEndpoint struct {
	Label       string `json:"label"`
	Engine      string `json:"engine"` // "hdc", "adb", "ios_usb", "usb_net"
	URL         string `json:"url"`
	CanAutoOpen bool   `json:"canAutoOpen"`
}

// DeviceSummary describes one detected HarmonyOS (HDC), Android (ADB), iPhone/iPad (ios_usb), or USB-Net phone.
type DeviceSummary struct {
	Serial       string `json:"serial"`
	Engine       string `json:"engine"` // "hdc", "adb", "ios_usb", "usb_net"
	Model        string `json:"model,omitempty"`
	OSVersion    string `json:"osVersion,omitempty"`
	PhoneURL     string `json:"phoneUrl,omitempty"`
	CanAutoOpen  bool   `json:"canAutoOpen,omitempty"`
	State        string `json:"state"` // "connected", "unauthorized", "offline", "needs_setup", "error"
	TunnelActive bool   `json:"tunnelActive"`
}

// Status describes the live 3-engine (HDC + ADB + iOS/USB-Net) USB and auto-port state.
type Status struct {
	State            string          `json:"state"`
	Engine           string          `json:"engine,omitempty"` // "hdc", "adb", "ios_usb", "usb_net", "usb_setup", "hdc+adb", "multi"
	HDCPath          string          `json:"hdcPath"`
	HDCVersion       string          `json:"hdcVersion"`
	ADBPath          string          `json:"adbPath,omitempty"`
	ADBVersion       string          `json:"adbVersion,omitempty"`
	DeviceID         string          `json:"deviceId"`
	OSVersion        string          `json:"osVersion"`
	Port             int             `json:"port"`
	PhonePort        int             `json:"phonePort"`
	AutoPort         bool            `json:"autoPort"`
	TunnelActive     bool            `json:"tunnelActive"`
	PhoneURL         string          `json:"phoneUrl"`
	PhoneURLs        []PhoneEndpoint `json:"phoneUrls,omitempty"`
	CanAutoOpen      bool            `json:"canAutoOpen"`
	AppleUSBDetected bool            `json:"appleUsbDetected,omitempty"`
	PhoneUSBDetected bool            `json:"phoneUsbDetected,omitempty"`
	PhoneUSBName     string          `json:"phoneUsbName,omitempty"`
	USBNetIPs        []string        `json:"usbNetIps,omitempty"`
	Message          string          `json:"message"`
	Devices          []DeviceSummary `json:"devices,omitempty"`
	UpdatedAt        time.Time       `json:"updatedAt"`
}

type tunnelBinding struct {
	phonePort int
	pcPort    int
}

// Manager keeps HDC (HarmonyOS), ADB (Android/HarmonyOS), and USB-Net (iPhone/iPad/RNDIS/NCM) channels alive.
type Manager struct {
	mu                 sync.RWMutex
	port               int
	preferredPhonePort int
	autoPort           bool
	hdcOverride        string
	adbOverride        string
	runner             Runner
	onChange           func(Status)
	findHDCFn          func(string) string
	findADBFn          func(string) string
	detectUSBNetFn     func() USBProbeResult

	status             Status
	startedHDC         bool
	startedADB         bool
	loopStarted        bool
	hdcVersion         string
	adbVersion         string
	lastADBRefreshSig  string
	lastADBRefreshAt   time.Time
	adbRefreshAttempts int
	forceADBRefresh    bool
	hdcOSCache         map[string]string
	adbInfoCache       map[string]string
	activeHDCTunnels   map[string]tunnelBinding
	activeADBTunnels   map[string]tunnelBinding

	reconnectCh chan struct{}
	stopCh      chan struct{}
	stopOnce    sync.Once
	wg          sync.WaitGroup
}

// NewManager creates a new USB manager using the OS process runner.
func NewManager(port int, hdcOverride string, onChange func(Status)) *Manager {
	return NewDualManager(port, hdcOverride, "", onChange)
}

// NewDualManager creates a universal 3-engine (HDC + ADB + iOS/USB-Net) USB manager using OS probes.
func NewDualManager(port int, hdcOverride, adbOverride string, onChange func(Status)) *Manager {
	m := NewDualManagerWithRunner(port, hdcOverride, adbOverride, newOSRunner(), onChange)
	m.detectUSBNetFn = DetectUSBNetState
	return m
}

// NewManagerWithRunner creates a Manager with a custom Runner (primarily for tests).
func NewManagerWithRunner(port int, hdcOverride string, runner Runner, onChange func(Status)) *Manager {
	m := NewDualManagerWithRunner(port, hdcOverride, "", runner, onChange)
	// Legacy single-engine test constructor defaults ADB discovery off unless explicitly configured.
	m.findADBFn = func(override string) string {
		if strings.TrimSpace(override) != "" && isRegularFile(override) {
			return override
		}
		return ""
	}
	return m
}

// NewDualManagerWithRunner creates a Manager with a custom Runner for deterministic testing.
func NewDualManagerWithRunner(port int, hdcOverride, adbOverride string, runner Runner, onChange func(Status)) *Manager {
	if port < 1024 || port > 65535 {
		port = 18899
	}
	return &Manager{
		port:               port,
		preferredPhonePort: port,
		hdcOverride:        strings.TrimSpace(hdcOverride),
		adbOverride:        strings.TrimSpace(adbOverride),
		runner:             runner,
		onChange:           onChange,
		findHDCFn:          FindHDC,
		findADBFn:          FindADB,
		detectUSBNetFn:     func() USBProbeResult { return USBProbeResult{} },
		hdcOSCache:         make(map[string]string),
		adbInfoCache:       make(map[string]string),
		activeHDCTunnels:   make(map[string]tunnelBinding),
		activeADBTunnels:   make(map[string]tunnelBinding),
		status: Status{
			State:     StateDisconnected,
			Port:      port,
			PhonePort: port,
			PhoneURL:  fmt.Sprintf("http://127.0.0.1:%d", port),
			Message:   "正在检测 USB 手机连接（Android / HarmonyOS / iPhone）...",
			UpdatedAt: time.Now(),
		},
		reconnectCh: make(chan struct{}, 1),
		stopCh:      make(chan struct{}),
	}
}

// SetUSBNetDetector overrides the USB-Net / physical USB phone detector (used by tests).
func (m *Manager) SetUSBNetDetector(fn func() USBProbeResult) {
	m.mu.Lock()
	if fn == nil {
		m.detectUSBNetFn = func() USBProbeResult { return USBProbeResult{} }
	} else {
		m.detectUSBNetFn = fn
	}
	m.mu.Unlock()
}

// Status returns a snapshot of the current USB status.
func (m *Manager) Status() Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cp := m.status
	if len(m.status.Devices) > 0 {
		cp.Devices = append([]DeviceSummary(nil), m.status.Devices...)
	}
	if len(m.status.PhoneURLs) > 0 {
		cp.PhoneURLs = append([]PhoneEndpoint(nil), m.status.PhoneURLs...)
	}
	if len(m.status.USBNetIPs) > 0 {
		cp.USBNetIPs = append([]string(nil), m.status.USBNetIPs...)
	}
	return cp
}

// SetPort updates the active local PC server port (and preferred phone bookmark port) at runtime.
// Stale HDC/ADB reverse tunnels targeting the old PC port are cleaned automatically on the next poll.
func (m *Manager) SetPort(pcPort, preferredPhonePort int, autoPort bool) {
	if pcPort < 1024 || pcPort > 65535 {
		pcPort = 18899
	}
	if preferredPhonePort < 1024 || preferredPhonePort > 65535 {
		preferredPhonePort = pcPort
	}

	m.mu.Lock()
	prevPort := m.port
	hdcPath := m.status.HDCPath
	adbPath := m.status.ADBPath
	oldHDC := make(map[string]tunnelBinding, len(m.activeHDCTunnels))
	for s, b := range m.activeHDCTunnels {
		oldHDC[s] = b
	}
	oldADB := make(map[string]tunnelBinding, len(m.activeADBTunnels))
	for s, b := range m.activeADBTunnels {
		oldADB[s] = b
	}
	m.port = pcPort
	m.preferredPhonePort = preferredPhonePort
	m.autoPort = autoPort
	m.status.Port = pcPort
	m.status.PhonePort = preferredPhonePort
	m.status.AutoPort = autoPort
	if !m.status.TunnelActive {
		m.status.PhoneURL = fmt.Sprintf("http://127.0.0.1:%d", preferredPhonePort)
	}
	if prevPort != pcPort {
		m.activeHDCTunnels = make(map[string]tunnelBinding)
		m.activeADBTunnels = make(map[string]tunnelBinding)
	}
	m.mu.Unlock()

	if prevPort != pcPort {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if hdcPath != "" {
			for serial, b := range oldHDC {
				_, _ = m.runner.Run(cleanCtx, hdcPath, "-t", serial, "fport", "rm", fmt.Sprintf("tcp:%d", b.phonePort), fmt.Sprintf("tcp:%d", b.pcPort))
			}
		}
		if adbPath != "" {
			for serial, b := range oldADB {
				_, _ = m.runner.Run(cleanCtx, adbPath, "-s", serial, "reverse", "--remove", fmt.Sprintf("tcp:%d", b.phonePort))
			}
		}
	}
	m.wakeIfStarted()
}

// SetHDCPath updates the optional custom hdc.exe override and triggers a probe.
func (m *Manager) SetHDCPath(path string) {
	m.mu.Lock()
	m.hdcOverride = strings.TrimSpace(path)
	m.hdcVersion = ""
	m.mu.Unlock()
	m.wakeIfStarted()
}

// SetADBPath updates the optional custom adb.exe override and triggers a probe.
func (m *Manager) SetADBPath(path string) {
	m.mu.Lock()
	m.adbOverride = strings.TrimSpace(path)
	m.adbVersion = ""
	m.mu.Unlock()
	m.wakeIfStarted()
}

// SetToolPaths updates both optional custom hdc.exe and adb.exe overrides and triggers an immediate probe.
func (m *Manager) SetToolPaths(hdcPath, adbPath string) {
	m.mu.Lock()
	m.hdcOverride = strings.TrimSpace(hdcPath)
	m.adbOverride = strings.TrimSpace(adbPath)
	m.hdcVersion = ""
	m.adbVersion = ""
	m.mu.Unlock()
	m.wakeIfStarted()
}

// Configure updates port and custom tool paths atomically with a single poll wakeup.
func (m *Manager) Configure(pcPort, preferredPhonePort int, autoPort bool, hdcPath, adbPath string) {
	m.mu.Lock()
	m.hdcOverride = strings.TrimSpace(hdcPath)
	m.adbOverride = strings.TrimSpace(adbPath)
	m.hdcVersion = ""
	m.adbVersion = ""
	m.mu.Unlock()
	m.SetPort(pcPort, preferredPhonePort, autoPort)
}

func (m *Manager) wakeIfStarted() {
	m.mu.RLock()
	running := m.loopStarted
	m.mu.RUnlock()
	if !running {
		return
	}
	select {
	case m.reconnectCh <- struct{}{}:
	default:
	}
}

// Reconnect wakes up the watchdog immediately to re-check USB targets and tunnels (with forced ADB refresh if needed).
func (m *Manager) Reconnect() {
	m.mu.Lock()
	m.forceADBRefresh = true
	m.adbRefreshAttempts = 0
	m.mu.Unlock()
	select {
	case m.reconnectCh <- struct{}{}:
	default:
	}
}

// Start launches the watchdog loop and keeps it running until ctx is cancelled or Shutdown is called.
func (m *Manager) Start(ctx context.Context) {
	m.mu.Lock()
	m.loopStarted = true
	m.mu.Unlock()

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.quickUSBNetPass()
		m.poll(ctx)

		// Drain any pre-start wakeup token so we don't immediately execute a duplicate poll on launch.
		select {
		case <-m.reconnectCh:
		default:
		}

		ticker := time.NewTicker(2500 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-m.stopCh:
				return
			case <-m.reconnectCh:
				m.poll(ctx)
			case <-ticker.C:
				m.poll(ctx)
			}
		}
	}()
}

// quickUSBNetPass surfaces already-connected iOS/USB-Net phones immediately (<5ms) while adb/hdc warm up.
func (m *Manager) quickUSBNetPass() {
	m.mu.RLock()
	detect := m.detectUSBNetFn
	pcPort := m.port
	prefPhonePort := m.preferredPhonePort
	autoPort := m.autoPort
	m.mu.RUnlock()
	if detect == nil {
		return
	}
	probe := detect()
	if len(probe.Adapters) == 0 {
		return
	}
	usbNetDevs, usbNetIPs := buildUSBNetDevices(probe.Adapters, pcPort)
	m.setStatus(m.buildAggregateStatus("", "", pcPort, prefPhonePort, autoPort, probe, usbNetIPs, usbNetDevs, ""))
}

// OpenURLOnPhones opens the live Kuaichuan web URL directly in the browser on all connected ADB / HDC phones.
func (m *Manager) OpenURLOnPhones(ctx context.Context) (int, error) {
	m.mu.RLock()
	st := m.status
	m.mu.RUnlock()

	launched := 0
	var lastErr error
	for _, dev := range st.Devices {
		if !dev.TunnelActive || !dev.CanAutoOpen || dev.PhoneURL == "" {
			continue
		}
		runCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		var out string
		var err error
		switch dev.Engine {
		case "adb":
			if st.ADBPath != "" {
				out, err = m.runner.Run(runCtx, st.ADBPath, "-s", dev.Serial, "shell", "am", "start", "-a", "android.intent.action.VIEW", "-d", dev.PhoneURL)
			}
		case "hdc":
			if st.HDCPath != "" {
				shellCmd := fmt.Sprintf("aa start -A ohos.want.action.viewData -U '%s'", dev.PhoneURL)
				out, err = m.runner.Run(runCtx, st.HDCPath, "-t", dev.Serial, "shell", shellCmd)
			}
		}
		cancel()
		lowerOut := strings.ToLower(out)
		if err != nil || strings.Contains(lowerOut, "error:") || strings.Contains(lowerOut, "failed to start") || strings.Contains(lowerOut, "[fail]") {
			msg := strings.TrimSpace(out)
			if msg == "" && err != nil {
				msg = err.Error()
			}
			lastErr = fmt.Errorf("%s", msg)
			continue
		}
		launched++
	}
	if launched == 0 {
		if lastErr != nil {
			return 0, lastErr
		}
		return 0, fmt.Errorf("当前没有支持一键唤醒浏览器的 USB 调试手机（iPhone / USB 网卡请直接扫码打开）")
	}
	return launched, nil
}

// Shutdown removes all reverse tunnels we created and kills only the hdc/adb daemons we started.
func (m *Manager) Shutdown(ctx context.Context) {
	m.stopOnce.Do(func() {
		close(m.stopCh)
	})
	m.wg.Wait()

	m.mu.RLock()
	hdcPath := m.status.HDCPath
	adbPath := m.status.ADBPath
	startedHDC := m.startedHDC
	startedADB := m.startedADB
	hdcTunnels := make(map[string]tunnelBinding, len(m.activeHDCTunnels))
	for s, b := range m.activeHDCTunnels {
		hdcTunnels[s] = b
	}
	adbTunnels := make(map[string]tunnelBinding, len(m.activeADBTunnels))
	for s, b := range m.activeADBTunnels {
		adbTunnels[s] = b
	}
	m.mu.RUnlock()

	if hdcPath != "" {
		for serial, b := range hdcTunnels {
			rmCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, _ = m.runner.Run(rmCtx, hdcPath, "-t", serial, "fport", "rm", fmt.Sprintf("tcp:%d", b.phonePort), fmt.Sprintf("tcp:%d", b.pcPort))
			cancel()
		}
		if startedHDC {
			killCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, _ = m.runner.Run(killCtx, hdcPath, "kill")
			cancel()
		}
	}
	if adbPath != "" {
		for serial, b := range adbTunnels {
			rmCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, _ = m.runner.Run(rmCtx, adbPath, "-s", serial, "reverse", "--remove", fmt.Sprintf("tcp:%d", b.phonePort))
			cancel()
		}
		if startedADB {
			killCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, _ = m.runner.Run(killCtx, adbPath, "kill-server")
			cancel()
		}
	}
}

func (m *Manager) poll(ctx context.Context) {
	m.mu.RLock()
	hdcOverride := m.hdcOverride
	adbOverride := m.adbOverride
	pcPort := m.port
	prefPhonePort := m.preferredPhonePort
	autoPort := m.autoPort
	findHDC := m.findHDCFn
	findADB := m.findADBFn
	detectUSBNet := m.detectUSBNetFn
	m.mu.RUnlock()

	if prefPhonePort < 1024 || prefPhonePort > 65535 {
		prefPhonePort = pcPort
	}

	hdcPath := findHDC(hdcOverride)
	adbPath := findADB(adbOverride)

	// Run read-only USB-Net & PnP phone probe first (<1ms) so pollADB immediately knows
	// whether Windows sees a present ADB Interface (fixing Windows libusb same-VID/PID hotplug bug).
	var (
		probe      USBProbeResult
		usbNetDevs []DeviceSummary
		usbNetIPs  []string
	)
	if detectUSBNet != nil {
		probe = detectUSBNet()
		usbNetDevs, usbNetIPs = buildUSBNetDevices(probe.Adapters, pcPort)
	}

	var (
		wg        sync.WaitGroup
		hdcDevs   []DeviceSummary
		adbDevs   []DeviceSummary
		hdcErrMsg string
		adbErrMsg string
	)

	if hdcPath != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hdcDevs, hdcErrMsg = m.pollHDC(ctx, hdcPath, pcPort, prefPhonePort)
		}()
	}
	if adbPath != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			adbDevs, adbErrMsg = m.pollADB(ctx, adbPath, pcPort, prefPhonePort, probe)
		}()
	}
	wg.Wait()

	devices := make([]DeviceSummary, 0, len(hdcDevs)+len(adbDevs)+len(usbNetDevs))
	devices = append(devices, hdcDevs...)
	devices = append(devices, adbDevs...)
	devices = append(devices, usbNetDevs...)
	lastErrMsg := hdcErrMsg
	if lastErrMsg == "" {
		lastErrMsg = adbErrMsg
	}

	m.setStatus(m.buildAggregateStatus(hdcPath, adbPath, pcPort, prefPhonePort, autoPort, probe, usbNetIPs, devices, lastErrMsg))
}

func buildUSBNetDevices(adapters []USBNetAdapter, pcPort int) ([]DeviceSummary, []string) {
	var devs []DeviceSummary
	var ips []string
	for _, ad := range adapters {
		ips = append(ips, ad.IPv4)
		label := ad.Description
		if ad.Kind == "ios_usb" {
			label = fmt.Sprintf("iPhone / iPad USB (%s)", ad.IPv4)
		} else if label != "" {
			label = fmt.Sprintf("%s (%s)", label, ad.IPv4)
		} else {
			label = fmt.Sprintf("USB 网卡直连 (%s)", ad.IPv4)
		}
		devs = append(devs, DeviceSummary{
			Serial:       ad.ID,
			Engine:       ad.Kind,
			Model:        ad.Name,
			OSVersion:    label,
			PhoneURL:     fmt.Sprintf("http://%s:%d", ad.IPv4, pcPort),
			CanAutoOpen:  false,
			State:        "connected",
			TunnelActive: true,
		})
	}
	return devs, ips
}

func (m *Manager) pollHDC(ctx context.Context, hdcPath string, pcPort, prefPhonePort int) ([]DeviceSummary, string) {
	m.ensureHDCServer(ctx, hdcPath, false)

	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	out, err := m.runner.Run(listCtx, hdcPath, "list", "targets")
	cancel()
	if err != nil && strings.TrimSpace(out) == "" {
		// Auto-recover once if a previously running hdc server died unexpectedly.
		m.ensureHDCServer(ctx, hdcPath, true)
		retryCtx, retryCancel := context.WithTimeout(ctx, 5*time.Second)
		out, err = m.runner.Run(retryCtx, hdcPath, "list", "targets")
		retryCancel()
	}
	if err != nil && strings.TrimSpace(out) == "" {
		return nil, fmt.Sprintf("执行 hdc list targets 失败: %v", err)
	}

	targets := ParseTargets(out)
	seen := make(map[string]bool, len(targets))
	var result []DeviceSummary
	var lastErr string

	for _, tg := range targets {
		seen[tg.Serial] = true
		if tg.State != "connected" {
			result = append(result, DeviceSummary{
				Serial: tg.Serial,
				Engine: "hdc",
				State:  tg.State,
			})
			continue
		}

		osVer := m.fetchHDCOSVersion(ctx, hdcPath, tg.Serial)

		lsCtx, lsCancel := context.WithTimeout(ctx, 4*time.Second)
		lsOut, _ := m.runner.Run(lsCtx, hdcPath, "-t", tg.Serial, "fport", "ls")
		lsCancel()

		phonePort := prefPhonePort
		tunnelOK := ParseFportLSPair(lsOut, prefPhonePort, pcPort)
		if !tunnelOK && prefPhonePort != pcPort && ParseFportLSPair(lsOut, pcPort, pcPort) {
			phonePort = pcPort
			tunnelOK = true
		}

		if !tunnelOK {
			tryPorts := []int{prefPhonePort}
			if prefPhonePort != pcPort {
				tryPorts = append(tryPorts, pcPort)
			}
			for _, candidateRemote := range tryPorts {
				rSpec := fmt.Sprintf("tcp:%d", candidateRemote)
				lSpec := fmt.Sprintf("tcp:%d", pcPort)
				rCtx, rCancel := context.WithTimeout(ctx, 5*time.Second)
				rOut, rErr := m.runner.Run(rCtx, hdcPath, "-t", tg.Serial, "rport", rSpec, lSpec)
				rCancel()

				lsCtx2, lsCancel2 := context.WithTimeout(ctx, 4*time.Second)
				lsOut2, _ := m.runner.Run(lsCtx2, hdcPath, "-t", tg.Serial, "fport", "ls")
				lsCancel2()

				if strings.Contains(rOut, "OK") || ParseFportLSPair(lsOut2, candidateRemote, pcPort) {
					phonePort = candidateRemote
					tunnelOK = true
					break
				}
				msg := strings.TrimSpace(rOut)
				if msg == "" && rErr != nil {
					msg = rErr.Error()
				}
				lastErr = fmt.Sprintf("建立 HDC 端口转发失败: %s", msg)
			}
		}

		devState := "connected"
		if !tunnelOK {
			devState = "error"
		} else {
			m.mu.Lock()
			m.activeHDCTunnels[tg.Serial] = tunnelBinding{phonePort: phonePort, pcPort: pcPort}
			m.mu.Unlock()
		}
		result = append(result, DeviceSummary{
			Serial:       tg.Serial,
			Engine:       "hdc",
			OSVersion:    osVer,
			PhoneURL:     fmt.Sprintf("http://127.0.0.1:%d", phonePort),
			CanAutoOpen:  tunnelOK,
			State:        devState,
			TunnelActive: tunnelOK,
		})
	}

	// Prune cache/active entries for unplugged HDC devices.
	m.mu.Lock()
	for s := range m.hdcOSCache {
		if !seen[s] {
			delete(m.hdcOSCache, s)
		}
	}
	for s := range m.activeHDCTunnels {
		if !seen[s] {
			delete(m.activeHDCTunnels, s)
		}
	}
	m.mu.Unlock()

	return result, lastErr
}

func (m *Manager) pollADB(ctx context.Context, adbPath string, pcPort, prefPhonePort int, probe USBProbeResult) ([]DeviceSummary, string) {
	m.ensureADBServer(ctx, adbPath)

	listCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	out, err := m.runner.Run(listCtx, adbPath, "devices", "-l")
	cancel()

	// If the ADB daemon died/reset mid-call, cleanly restart it once and retry.
	if err != nil && isADBDaemonFault(out, err) {
		m.restartADBServer(ctx, adbPath)
		retryCtx, retryCancel := context.WithTimeout(ctx, 6*time.Second)
		out, err = m.runner.Run(retryCtx, adbPath, "devices", "-l")
		retryCancel()
	}

	if err != nil && strings.TrimSpace(out) == "" {
		return nil, fmt.Sprintf("执行 adb devices 失败: %v", err)
	}

	targets := ParseADBDevices(out)

	// Auto-recover from the Windows adb libusb hotplug bug:
	// Many phones (e.g. Honor/Huawei) keep the exact same USB VID/PID when toggling USB Debugging ON,
	// so adb v37's in-house libusb scanner skips re-probing interfaces until the adb daemon restarts.
	m.mu.Lock()
	forceRefresh := m.forceADBRefresh
	m.forceADBRefresh = false
	lastSig := m.lastADBRefreshSig
	lastAt := m.lastADBRefreshAt
	attempts := m.adbRefreshAttempts
	m.mu.Unlock()

	if !probe.HasADBInterface {
		if lastSig != "" || attempts > 0 {
			m.mu.Lock()
			m.lastADBRefreshSig = ""
			m.adbRefreshAttempts = 0
			m.mu.Unlock()
		}
	} else if len(targets) == 0 {
		sig := probe.ADBHardwareSig
		if sig == "" {
			sig = "present"
		}
		if sig != lastSig {
			attempts = 0
		}
		shouldRetry := forceRefresh || sig != lastSig || (attempts < 2 && time.Since(lastAt) > 12*time.Second)
		if shouldRetry {
			m.mu.Lock()
			m.lastADBRefreshSig = sig
			m.lastADBRefreshAt = time.Now()
			m.adbRefreshAttempts = attempts + 1
			m.mu.Unlock()

			m.restartADBServer(ctx, adbPath)
			reCtx, reCancel := context.WithTimeout(ctx, 6*time.Second)
			reOut, reErr := m.runner.Run(reCtx, adbPath, "devices", "-l")
			reCancel()
			if reErr == nil || strings.TrimSpace(reOut) != "" {
				targets = ParseADBDevices(reOut)
			}
		}
	} else if attempts > 0 {
		m.mu.Lock()
		m.adbRefreshAttempts = 0
		m.mu.Unlock()
	}
	seen := make(map[string]bool, len(targets))
	var result []DeviceSummary
	var lastErr string

	for _, tg := range targets {
		seen[tg.Serial] = true
		if tg.State != "connected" {
			result = append(result, DeviceSummary{
				Serial: tg.Serial,
				Engine: "adb",
				Model:  tg.Model,
				State:  tg.State,
			})
			continue
		}

		info := m.fetchADBDeviceInfo(ctx, adbPath, tg.Serial, tg.Model)

		lsCtx, lsCancel := context.WithTimeout(ctx, 4*time.Second)
		lsOut, _ := m.runner.Run(lsCtx, adbPath, "-s", tg.Serial, "reverse", "--list")
		lsCancel()

		phonePort := prefPhonePort
		tunnelOK := ParseADBReverseLSPair(lsOut, prefPhonePort, pcPort)
		if !tunnelOK && prefPhonePort != pcPort && ParseADBReverseLSPair(lsOut, pcPort, pcPort) {
			phonePort = pcPort
			tunnelOK = true
		}

		if !tunnelOK {
			tryPorts := []int{prefPhonePort}
			if prefPhonePort != pcPort {
				tryPorts = append(tryPorts, pcPort)
			}
			for _, candidateRemote := range tryPorts {
				rSpec := fmt.Sprintf("tcp:%d", candidateRemote)
				lSpec := fmt.Sprintf("tcp:%d", pcPort)
				rCtx, rCancel := context.WithTimeout(ctx, 5*time.Second)
				rOut, rErr := m.runner.Run(rCtx, adbPath, "-s", tg.Serial, "reverse", rSpec, lSpec)
				rCancel()

				lsCtx2, lsCancel2 := context.WithTimeout(ctx, 4*time.Second)
				lsOut2, _ := m.runner.Run(lsCtx2, adbPath, "-s", tg.Serial, "reverse", "--list")
				lsCancel2()

				if ParseADBReverseLSPair(lsOut2, candidateRemote, pcPort) || (rErr == nil && !strings.Contains(strings.ToLower(rOut), "error")) {
					phonePort = candidateRemote
					tunnelOK = true
					break
				}
				msg := strings.TrimSpace(rOut)
				if msg == "" && rErr != nil {
					msg = rErr.Error()
				}
				lastErr = fmt.Sprintf("建立 ADB 端口转发失败: %s", msg)
			}
		}

		devState := "connected"
		if !tunnelOK {
			devState = "error"
		} else {
			m.mu.Lock()
			m.activeADBTunnels[tg.Serial] = tunnelBinding{phonePort: phonePort, pcPort: pcPort}
			m.mu.Unlock()
		}
		result = append(result, DeviceSummary{
			Serial:       tg.Serial,
			Engine:       "adb",
			Model:        tg.Model,
			OSVersion:    info,
			PhoneURL:     fmt.Sprintf("http://127.0.0.1:%d", phonePort),
			CanAutoOpen:  tunnelOK,
			State:        devState,
			TunnelActive: tunnelOK,
		})
	}

	// Prune cache/active entries for unplugged ADB devices.
	m.mu.Lock()
	for s := range m.adbInfoCache {
		if !seen[s] {
			delete(m.adbInfoCache, s)
		}
	}
	for s := range m.activeADBTunnels {
		if !seen[s] {
			delete(m.activeADBTunnels, s)
		}
	}
	m.mu.Unlock()

	return result, lastErr
}

func (m *Manager) buildAggregateStatus(
	hdcPath, adbPath string,
	pcPort, prefPhonePort int,
	autoPort bool,
	probe USBProbeResult,
	usbNetIPs []string,
	devices []DeviceSummary,
	lastErr string,
) Status {
	defaultPhoneURL := fmt.Sprintf("http://127.0.0.1:%d", prefPhonePort)
	base := Status{
		HDCPath:          hdcPath,
		HDCVersion:       m.getHDCVersion(),
		ADBPath:          adbPath,
		ADBVersion:       m.getADBVersion(),
		Port:             pcPort,
		PhonePort:        prefPhonePort,
		AutoPort:         autoPort,
		PhoneURL:         defaultPhoneURL,
		AppleUSBDetected: probe.AppleUSB,
		PhoneUSBDetected: probe.PhoneUSB,
		PhoneUSBName:     probe.PhoneName,
		USBNetIPs:        usbNetIPs,
		Devices:          devices,
	}

	var active []DeviceSummary
	var unauth *DeviceSummary
	var offline *DeviceSummary
	var errored *DeviceSummary
	engineSet := make(map[string]bool)

	for i := range devices {
		d := devices[i]
		if d.TunnelActive {
			active = append(active, d)
			engineSet[d.Engine] = true
		} else if d.State == "unauthorized" && unauth == nil {
			unauth = &devices[i]
		} else if d.State == "error" && errored == nil {
			errored = &devices[i]
		} else if offline == nil {
			offline = &devices[i]
		}
	}

	if len(active) > 0 {
		base.State = StateConnected
		base.TunnelActive = true
		base.DeviceID = active[0].Serial

		// Collect deduplicated reachable phone endpoints across all connected phones.
		seenURL := make(map[string]bool)
		for _, d := range active {
			if d.CanAutoOpen {
				base.CanAutoOpen = true
			}
			u := d.PhoneURL
			if u == "" {
				u = defaultPhoneURL
			}
			if !seenURL[u] {
				seenURL[u] = true
				base.PhoneURLs = append(base.PhoneURLs, PhoneEndpoint{
					Label:       endpointLabel(d.Engine),
					Engine:      d.Engine,
					URL:         u,
					CanAutoOpen: d.CanAutoOpen,
				})
			}
		}
		if len(base.PhoneURLs) > 0 {
			base.PhoneURL = base.PhoneURLs[0].URL
		}

		// Compute aggregate engine label cleanly.
		switch {
		case len(engineSet) == 1:
			for eng := range engineSet {
				base.Engine = eng
			}
		case len(engineSet) == 2 && engineSet["hdc"] && engineSet["adb"]:
			base.Engine = "hdc+adb"
		default:
			base.Engine = "multi"
		}

		if len(active) == 1 {
			label := active[0].OSVersion
			if label == "" {
				label = active[0].Model
			}
			if label == "" {
				label = active[0].Serial
			}
			base.OSVersion = label
			if active[0].Engine == "ios_usb" {
				base.Message = "已通过 iPhone / iPad USB 网卡直连，用 Safari 扫码即可打开"
			} else if active[0].Engine == "usb_net" {
				base.Message = "已通过 USB 共享网卡直连，手机浏览器扫码即可打开"
			} else {
				base.Message = fmt.Sprintf("USB 隧道已打通（%s），手机浏览器可直接访问", strings.ToUpper(active[0].Engine))
			}
		} else {
			names := make([]string, 0, len(active))
			for _, d := range active {
				n := d.Model
				if n == "" {
					n = d.OSVersion
				}
				if n == "" {
					n = d.Serial
				}
				names = append(names, n)
			}
			base.OSVersion = fmt.Sprintf("已直连 %d 台手机 · %s", len(active), strings.Join(names, " / "))
			base.Message = fmt.Sprintf("已同时为 %d 台手机打通 USB 通道", len(active))
		}
		return base
	}

	if unauth != nil {
		base.State = StateUnauthorized
		base.Engine = unauth.Engine
		base.DeviceID = unauth.Serial
		base.OSVersion = unauth.Model
		base.Message = "请在手机屏幕上勾选「始终允许使用这台计算机」并点击「允许 USB 调试」"
		return base
	}

	if errored != nil {
		base.State = StateError
		base.Engine = errored.Engine
		base.DeviceID = errored.Serial
		base.OSVersion = errored.OSVersion
		if lastErr != "" {
			base.Message = lastErr
		} else {
			base.Message = "建立 USB 端口转发失败，请重新插拔数据线"
		}
		return base
	}

	if offline != nil {
		base.State = StateConnecting
		base.Engine = offline.Engine
		base.DeviceID = offline.Serial
		base.OSVersion = offline.Model
		base.Message = "检测到手机但通道未就绪，请检查数据线或切换为「传输文件」模式"
		return base
	}

	if probe.AppleUSB {
		base.State = StateNeedsSetup
		base.Engine = "ios_usb"
		base.OSVersion = "检测到 iPhone / iPad"
		base.Message = "请在 iPhone 打开「设置 → 个人热点 → 允许其他人加入」（电脑需已安装 Apple 设备 / iTunes 驱动），开启后自动免配直连"
		return base
	}

	if probe.PhoneUSB {
		base.State = StateNeedsSetup
		base.Engine = "usb_setup"
		if probe.PhoneName != "" {
			base.OSVersion = fmt.Sprintf("已插线：%s · 待开调试", probe.PhoneName)
		} else {
			base.OSVersion = "已插线 · 待开启 USB 调试"
		}
		if probe.HasADBInterface {
			base.Message = "已检测到手机 USB 调试接口，正在自动重置 ADB 通道，请稍候 2 秒或点右上角刷新"
		} else if probe.HasHDBOnly {
			base.Message = "手机已插线，但当前仅开启了 HDB / 传输文件，未开启「USB 调试」（建议同时打开「仅充电模式下允许 ADB 调试」）；或在手机开启「USB 网络共享」免调试直连"
		} else {
			base.Message = "手机已插线，但尚未开启「USB 调试」（或需同时开启「仅充电模式下允许 ADB 调试」）；也可在手机打开「USB 网络共享」免调试直连"
		}
		return base
	}

	if lastErr != "" {
		base.State = StateError
		base.Message = lastErr
		return base
	}

	if hdcPath == "" && adbPath == "" {
		base.State = StateNoHDC
		base.Message = "未找到 adb.exe / hdc.exe（iPhone 或 USB 网络共享仍可插线直连；Android / 鸿蒙 USB 调试请使用完整整合包）"
		return base
	}

	base.State = StateDisconnected
	base.Message = "等待手机插线连接（支持 Android / HarmonyOS / iPhone，免装手机端 App）"
	return base
}

func endpointLabel(engine string) string {
	switch engine {
	case "ios_usb":
		return "iPhone USB"
	case "usb_net":
		return "USB 网卡"
	case "hdc":
		return "HarmonyOS · HDC"
	case "adb":
		return "Android · ADB"
	default:
		return "USB"
	}
}

func (m *Manager) ensureHDCServer(ctx context.Context, hdcPath string, forceCheck bool) {
	m.mu.Lock()
	alreadyStarted := m.startedHDC
	haveVer := m.hdcVersion != ""
	m.mu.Unlock()

	if (forceCheck || !alreadyStarted) && !m.runner.IsProcessRunning(ctx, filepath.Base(hdcPath)) {
		sCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
		_, err := m.runner.Run(sCtx, hdcPath, "start")
		cancel()
		if err == nil {
			m.mu.Lock()
			m.startedHDC = true
			m.mu.Unlock()
		}
	}

	if !haveVer {
		vCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		vOut, err := m.runner.Run(vCtx, hdcPath, "-v")
		cancel()
		if err == nil {
			ver := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(vOut), "Ver:"))
			m.mu.Lock()
			m.hdcVersion = strings.TrimSpace(ver)
			m.mu.Unlock()
		}
	}
}

func (m *Manager) ensureADBServer(ctx context.Context, adbPath string) {
	m.mu.Lock()
	haveVer := m.adbVersion != ""
	m.mu.Unlock()

	if !m.runner.IsProcessRunning(ctx, filepath.Base(adbPath)) {
		sCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err := m.runner.Run(sCtx, adbPath, "start-server")
		cancel()
		if err == nil {
			m.mu.Lock()
			m.startedADB = true
			m.mu.Unlock()
		}
	}

	if !haveVer {
		vCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		vOut, err := m.runner.Run(vCtx, adbPath, "version")
		cancel()
		if err == nil {
			if ver := ParseADBVersion(vOut); ver != "" {
				m.mu.Lock()
				m.adbVersion = ver
				m.mu.Unlock()
			}
		}
	}
}

func (m *Manager) restartADBServer(ctx context.Context, adbPath string) {
	kCtx, kCancel := context.WithTimeout(ctx, 4*time.Second)
	_, _ = m.runner.Run(kCtx, adbPath, "kill-server")
	kCancel()

	sCtx, sCancel := context.WithTimeout(ctx, 10*time.Second)
	_, err := m.runner.Run(sCtx, adbPath, "start-server")
	sCancel()
	if err == nil {
		m.mu.Lock()
		m.startedADB = true
		m.mu.Unlock()
	}
}

func isADBDaemonFault(out string, err error) bool {
	combined := strings.ToLower(out)
	if err != nil {
		combined += " " + strings.ToLower(err.Error())
	}
	return strings.Contains(combined, "protocol fault") ||
		strings.Contains(combined, "connection reset") ||
		strings.Contains(combined, "cannot connect to daemon") ||
		strings.Contains(combined, "daemon not running")
}

func (m *Manager) getHDCVersion() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.hdcVersion
}

func (m *Manager) getADBVersion() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.adbVersion
}

func (m *Manager) fetchHDCOSVersion(ctx context.Context, hdcPath, serial string) string {
	m.mu.RLock()
	if osVer, ok := m.hdcOSCache[serial]; ok && osVer != "" {
		m.mu.RUnlock()
		return osVer
	}
	m.mu.RUnlock()

	pCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	out, err := m.runner.Run(pCtx, hdcPath, "-t", serial, "shell", "param", "get", "const.product.software.version")
	cancel()
	if err != nil {
		return ""
	}
	ver := strings.TrimSpace(out)
	if ver == "" || strings.Contains(strings.ToLower(ver), "fail") {
		return ""
	}
	m.mu.Lock()
	m.hdcOSCache[serial] = ver
	m.mu.Unlock()
	return ver
}

func (m *Manager) fetchADBDeviceInfo(ctx context.Context, adbPath, serial, fallbackModel string) string {
	m.mu.RLock()
	if cached, ok := m.adbInfoCache[serial]; ok && cached != "" {
		m.mu.RUnlock()
		return cached
	}
	m.mu.RUnlock()

	getProp := func(prop string) string {
		pCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		out, err := m.runner.Run(pCtx, adbPath, "-s", serial, "shell", "getprop", prop)
		cancel()
		if err != nil {
			return ""
		}
		val := strings.TrimSpace(out)
		if strings.Contains(strings.ToLower(val), "error:") {
			return ""
		}
		return val
	}

	name := getProp("ro.config.marketing_name")
	if name == "" {
		name = getProp("ro.product.marketname")
	}
	if name == "" {
		name = fallbackModel
	}
	if name == "" {
		name = getProp("ro.product.model")
	}
	displayID := getProp("ro.build.display.id")

	var info string
	switch {
	case name != "" && displayID != "" && !strings.Contains(displayID, name):
		info = fmt.Sprintf("%s · %s", name, displayID)
	case displayID != "":
		info = displayID
	default:
		info = name
	}

	if info != "" {
		m.mu.Lock()
		m.adbInfoCache[serial] = info
		m.mu.Unlock()
	}
	return info
}

func (m *Manager) setStatus(next Status) {
	next.UpdatedAt = time.Now()
	m.mu.Lock()
	prev := m.status
	changed := prev.State != next.State ||
		prev.Engine != next.Engine ||
		prev.HDCPath != next.HDCPath ||
		prev.ADBPath != next.ADBPath ||
		prev.DeviceID != next.DeviceID ||
		prev.OSVersion != next.OSVersion ||
		prev.Port != next.Port ||
		prev.PhonePort != next.PhonePort ||
		prev.AutoPort != next.AutoPort ||
		prev.PhoneURL != next.PhoneURL ||
		prev.CanAutoOpen != next.CanAutoOpen ||
		prev.AppleUSBDetected != next.AppleUSBDetected ||
		prev.PhoneUSBDetected != next.PhoneUSBDetected ||
		prev.PhoneUSBName != next.PhoneUSBName ||
		prev.TunnelActive != next.TunnelActive ||
		prev.Message != next.Message ||
		!slices.Equal(prev.Devices, next.Devices) ||
		!slices.Equal(prev.PhoneURLs, next.PhoneURLs) ||
		!slices.Equal(prev.USBNetIPs, next.USBNetIPs)
	m.status = next
	cb := m.onChange
	m.mu.Unlock()

	if changed && cb != nil {
		cb(next)
	}
}

// ParseTargets parses the stdout of `hdc list targets`.
func ParseTargets(out string) []Target {
	var targets []Target
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.EqualFold(line, "[Empty]") {
			continue
		}
		if strings.HasPrefix(line, "[Fail]") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		serial := fields[0]
		state := "connected"
		if len(fields) > 1 {
			statusRaw := strings.ToLower(fields[1])
			switch {
			case strings.Contains(statusRaw, "unauth"):
				state = "unauthorized"
			case strings.Contains(statusRaw, "offline"):
				state = "offline"
			case strings.Contains(statusRaw, "connected"):
				state = "connected"
			default:
				state = statusRaw
			}
		}
		targets = append(targets, Target{Serial: serial, State: state})
	}
	return targets
}

// ParseFportLS checks whether `hdc fport ls` output contains an active reverse tunnel on port -> port.
func ParseFportLS(out string, port int) bool {
	return ParseFportLSPair(out, port, port)
}

// ParseFportLSPair checks whether `hdc fport ls` output contains an active reverse tunnel mapping remotePort -> localPort.
func ParseFportLSPair(out string, remotePort, localPort int) bool {
	remoteSpec := fmt.Sprintf("tcp:%d", remotePort)
	localSpec := fmt.Sprintf("tcp:%d", localPort)
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.EqualFold(line, "[Empty]") {
			continue
		}
		if !strings.Contains(strings.ToLower(line), "reverse") {
			continue
		}
		fields := strings.Fields(line)
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] == remoteSpec && fields[i+1] == localSpec {
				return true
			}
		}
	}
	return false
}

// FindHDC locates hdc.exe via override, sibling dir, PATH, HiSuite, or DevEco Studio defaults.
func FindHDC(override string) string {
	exeDir := ""
	if exePath, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exePath)
	}
	return findHDCWith(override, exeDir, exec.LookPath, defaultHDCCandidates(), isRegularFile)
}

func defaultHDCCandidates() []string {
	var candidates []string
	if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
		candidates = append(candidates, filepath.Join(cfgDir, "Kuaichuan", "tools", "hdc.exe"))
	}
	candidates = append(candidates,
		`C:\Program Files (x86)\HiSuite\hwtools\hdc.exe`,
		`C:\Program Files\HiSuite\hwtools\hdc.exe`,
		`C:\Program Files\Huawei\DevEco Studio\sdk\default\openharmony\toolchains\hdc.exe`,
		`D:\Program Files\Huawei\DevEco Studio\sdk\default\openharmony\toolchains\hdc.exe`,
	)
	if localAppData, err := os.UserCacheDir(); err == nil && localAppData != "" {
		candidates = append(candidates,
			filepath.Join(localAppData, "Huawei", "Sdk", "openharmony", "toolchains", "hdc.exe"),
			filepath.Join(localAppData, "OpenHarmony", "Sdk", "toolchains", "hdc.exe"),
		)
	}
	return candidates
}

func findHDCWith(
	override string,
	exeDir string,
	lookPath func(string) (string, error),
	candidates []string,
	exists func(string) bool,
) string {
	if override = strings.TrimSpace(override); override != "" && exists(override) {
		return override
	}
	if exeDir != "" {
		for _, local := range []string{
			filepath.Join(exeDir, "hdc.exe"),
			filepath.Join(exeDir, "tools", "hdc.exe"),
		} {
			if exists(local) {
				return local
			}
		}
	}
	for _, bin := range []string{"hdc.exe", "hdc"} {
		if p, err := lookPath(bin); err == nil && exists(p) {
			return p
		}
	}
	for _, c := range candidates {
		if exists(c) {
			return c
		}
	}
	return ""
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
