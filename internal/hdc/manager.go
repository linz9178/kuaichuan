package hdc

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	StateNoHDC        = "no_hdc"
	StateDisconnected = "disconnected"
	StateUnauthorized = "unauthorized"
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

// DeviceSummary describes one detected HarmonyOS (HDC) or Android/HarmonyOS 4 (ADB) phone.
type DeviceSummary struct {
	Serial       string `json:"serial"`
	Engine       string `json:"engine"` // "hdc" or "adb"
	Model        string `json:"model,omitempty"`
	OSVersion    string `json:"osVersion,omitempty"`
	State        string `json:"state"` // "connected", "unauthorized", "offline", "error"
	TunnelActive bool   `json:"tunnelActive"`
}

// Status describes the live dual-engine (HDC + ADB) USB and reverse-tunnel state.
type Status struct {
	State        string          `json:"state"`
	Engine       string          `json:"engine,omitempty"` // "hdc", "adb", "hdc+adb"
	HDCPath      string          `json:"hdcPath"`
	HDCVersion   string          `json:"hdcVersion"`
	ADBPath      string          `json:"adbPath,omitempty"`
	ADBVersion   string          `json:"adbVersion,omitempty"`
	DeviceID     string          `json:"deviceId"`
	OSVersion    string          `json:"osVersion"`
	Port         int             `json:"port"`
	TunnelActive bool            `json:"tunnelActive"`
	PhoneURL     string          `json:"phoneUrl"`
	Message      string          `json:"message"`
	Devices      []DeviceSummary `json:"devices,omitempty"`
	UpdatedAt    time.Time       `json:"updatedAt"`
}

// Manager keeps hdc (HarmonyOS NEXT 5/6/7) and adb (HarmonyOS 2/3/4 & Android) reverse tunnels alive.
type Manager struct {
	mu          sync.RWMutex
	port        int
	hdcOverride string
	adbOverride string
	runner      Runner
	onChange    func(Status)
	findHDCFn   func(string) string
	findADBFn   func(string) string

	status           Status
	startedHDC       bool
	startedADB       bool
	hdcVersion       string
	adbVersion       string
	hdcOSCache       map[string]string
	adbInfoCache     map[string]string
	activeHDCTunnels map[string]bool
	activeADBTunnels map[string]bool

	reconnectCh chan struct{}
	stopCh      chan struct{}
	stopOnce    sync.Once
	wg          sync.WaitGroup
}

// NewManager creates a new USB dual-engine manager using the OS process runner.
func NewManager(port int, hdcOverride string, onChange func(Status)) *Manager {
	return NewDualManager(port, hdcOverride, "", onChange)
}

// NewDualManager creates a dual-engine (HDC + ADB) USB manager using the OS process runner.
func NewDualManager(port int, hdcOverride, adbOverride string, onChange func(Status)) *Manager {
	return NewDualManagerWithRunner(port, hdcOverride, adbOverride, newOSRunner(), onChange)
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

// NewDualManagerWithRunner creates a dual-engine Manager with a custom Runner for deterministic testing.
func NewDualManagerWithRunner(port int, hdcOverride, adbOverride string, runner Runner, onChange func(Status)) *Manager {
	if port < 1024 || port > 65535 {
		port = 18899
	}
	return &Manager{
		port:             port,
		hdcOverride:      strings.TrimSpace(hdcOverride),
		adbOverride:      strings.TrimSpace(adbOverride),
		runner:           runner,
		onChange:         onChange,
		findHDCFn:        FindHDC,
		findADBFn:        FindADB,
		hdcOSCache:       make(map[string]string),
		adbInfoCache:     make(map[string]string),
		activeHDCTunnels: make(map[string]bool),
		activeADBTunnels: make(map[string]bool),
		status: Status{
			State:     StateDisconnected,
			Port:      port,
			PhoneURL:  fmt.Sprintf("http://127.0.0.1:%d", port),
			Message:   "正在初始化 USB 双引擎检测...",
			UpdatedAt: time.Now(),
		},
		reconnectCh: make(chan struct{}, 1),
		stopCh:      make(chan struct{}),
	}
}

// Status returns a snapshot of the current USB status.
func (m *Manager) Status() Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cp := m.status
	if len(m.status.Devices) > 0 {
		cp.Devices = append([]DeviceSummary(nil), m.status.Devices...)
	}
	return cp
}

// SetHDCPath updates the optional custom hdc.exe override and triggers a probe.
func (m *Manager) SetHDCPath(path string) {
	m.mu.Lock()
	m.hdcOverride = strings.TrimSpace(path)
	m.hdcVersion = ""
	m.mu.Unlock()
	m.Reconnect()
}

// SetADBPath updates the optional custom adb.exe override and triggers a probe.
func (m *Manager) SetADBPath(path string) {
	m.mu.Lock()
	m.adbOverride = strings.TrimSpace(path)
	m.adbVersion = ""
	m.mu.Unlock()
	m.Reconnect()
}

// SetToolPaths updates both optional custom hdc.exe and adb.exe overrides and triggers an immediate probe.
func (m *Manager) SetToolPaths(hdcPath, adbPath string) {
	m.mu.Lock()
	m.hdcOverride = strings.TrimSpace(hdcPath)
	m.adbOverride = strings.TrimSpace(adbPath)
	m.hdcVersion = ""
	m.adbVersion = ""
	m.mu.Unlock()
	m.Reconnect()
}

// Reconnect wakes up the watchdog immediately to re-check USB targets and tunnels.
func (m *Manager) Reconnect() {
	select {
	case m.reconnectCh <- struct{}{}:
	default:
	}
}

// Start launches the watchdog loop and keeps it running until ctx is cancelled or Shutdown is called.
func (m *Manager) Start(ctx context.Context) {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.poll(ctx)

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

// Shutdown removes all reverse tunnels we created and kills only the hdc/adb daemons we started.
func (m *Manager) Shutdown(ctx context.Context) {
	m.stopOnce.Do(func() {
		close(m.stopCh)
	})
	m.wg.Wait()

	m.mu.RLock()
	hdcPath := m.status.HDCPath
	adbPath := m.status.ADBPath
	port := m.port
	startedHDC := m.startedHDC
	startedADB := m.startedADB
	hdcSerials := make([]string, 0, len(m.activeHDCTunnels))
	for s := range m.activeHDCTunnels {
		hdcSerials = append(hdcSerials, s)
	}
	adbSerials := make([]string, 0, len(m.activeADBTunnels))
	for s := range m.activeADBTunnels {
		adbSerials = append(adbSerials, s)
	}
	m.mu.RUnlock()

	spec := fmt.Sprintf("tcp:%d", port)
	if hdcPath != "" {
		for _, serial := range hdcSerials {
			rmCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, _ = m.runner.Run(rmCtx, hdcPath, "-t", serial, "fport", "rm", spec, spec)
			cancel()
		}
		if startedHDC {
			killCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, _ = m.runner.Run(killCtx, hdcPath, "kill")
			cancel()
		}
	}
	if adbPath != "" {
		for _, serial := range adbSerials {
			rmCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, _ = m.runner.Run(rmCtx, adbPath, "-s", serial, "reverse", "--remove", spec)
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
	port := m.port
	findHDC := m.findHDCFn
	findADB := m.findADBFn
	m.mu.RUnlock()

	phoneURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	hdcPath := findHDC(hdcOverride)
	adbPath := findADB(adbOverride)

	if hdcPath == "" && adbPath == "" {
		m.setStatus(Status{
			State:        StateNoHDC,
			Port:         port,
			PhoneURL:     phoneURL,
			TunnelActive: false,
			Message:      "未找到 hdc.exe 或 adb.exe，请在设置中指定路径（纯血鸿蒙需 hdc，鸿蒙 4 / 安卓需 adb）",
		})
		return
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
			hdcDevs, hdcErrMsg = m.pollHDC(ctx, hdcPath, port)
		}()
	}
	if adbPath != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			adbDevs, adbErrMsg = m.pollADB(ctx, adbPath, port)
		}()
	}
	wg.Wait()

	devices := make([]DeviceSummary, 0, len(hdcDevs)+len(adbDevs))
	devices = append(devices, hdcDevs...)
	devices = append(devices, adbDevs...)
	lastErrMsg := hdcErrMsg
	if lastErrMsg == "" {
		lastErrMsg = adbErrMsg
	}

	m.setStatus(m.buildAggregateStatus(hdcPath, adbPath, port, phoneURL, devices, lastErrMsg))
}

func (m *Manager) pollHDC(ctx context.Context, hdcPath string, port int) ([]DeviceSummary, string) {
	m.ensureHDCServer(ctx, hdcPath)

	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	out, err := m.runner.Run(listCtx, hdcPath, "list", "targets")
	cancel()
	if err != nil && strings.TrimSpace(out) == "" {
		return nil, fmt.Sprintf("执行 hdc list targets 失败: %v", err)
	}

	targets := ParseTargets(out)
	seen := make(map[string]bool, len(targets))
	spec := fmt.Sprintf("tcp:%d", port)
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

		tunnelOK := ParseFportLS(lsOut, port)
		if !tunnelOK {
			rCtx, rCancel := context.WithTimeout(ctx, 5*time.Second)
			rOut, rErr := m.runner.Run(rCtx, hdcPath, "-t", tg.Serial, "rport", spec, spec)
			rCancel()

			lsCtx2, lsCancel2 := context.WithTimeout(ctx, 4*time.Second)
			lsOut2, _ := m.runner.Run(lsCtx2, hdcPath, "-t", tg.Serial, "fport", "ls")
			lsCancel2()

			tunnelOK = strings.Contains(rOut, "OK") || ParseFportLS(lsOut2, port)
			if !tunnelOK {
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
			m.activeHDCTunnels[tg.Serial] = true
			m.mu.Unlock()
		}
		result = append(result, DeviceSummary{
			Serial:       tg.Serial,
			Engine:       "hdc",
			OSVersion:    osVer,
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

func (m *Manager) pollADB(ctx context.Context, adbPath string, port int) ([]DeviceSummary, string) {
	m.ensureADBServer(ctx, adbPath)

	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	out, err := m.runner.Run(listCtx, adbPath, "devices", "-l")
	cancel()
	if err != nil && strings.TrimSpace(out) == "" {
		return nil, fmt.Sprintf("执行 adb devices 失败: %v", err)
	}

	targets := ParseADBDevices(out)
	seen := make(map[string]bool, len(targets))
	spec := fmt.Sprintf("tcp:%d", port)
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

		tunnelOK := ParseADBReverseLS(lsOut, port)
		if !tunnelOK {
			rCtx, rCancel := context.WithTimeout(ctx, 5*time.Second)
			rOut, rErr := m.runner.Run(rCtx, adbPath, "-s", tg.Serial, "reverse", spec, spec)
			rCancel()

			lsCtx2, lsCancel2 := context.WithTimeout(ctx, 4*time.Second)
			lsOut2, _ := m.runner.Run(lsCtx2, adbPath, "-s", tg.Serial, "reverse", "--list")
			lsCancel2()

			tunnelOK = ParseADBReverseLS(lsOut2, port) || (rErr == nil && !strings.Contains(strings.ToLower(rOut), "error"))
			if !tunnelOK {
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
			m.activeADBTunnels[tg.Serial] = true
			m.mu.Unlock()
		}
		result = append(result, DeviceSummary{
			Serial:       tg.Serial,
			Engine:       "adb",
			Model:        tg.Model,
			OSVersion:    info,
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

func (m *Manager) buildAggregateStatus(hdcPath, adbPath string, port int, phoneURL string, devices []DeviceSummary, lastErr string) Status {
	base := Status{
		HDCPath:    hdcPath,
		HDCVersion: m.getHDCVersion(),
		ADBPath:    adbPath,
		ADBVersion: m.getADBVersion(),
		Port:       port,
		PhoneURL:   phoneURL,
		Devices:    devices,
	}

	var active []DeviceSummary
	var unauth *DeviceSummary
	var offline *DeviceSummary
	var errored *DeviceSummary
	hasHDC := false
	hasADB := false

	for i := range devices {
		d := devices[i]
		if d.TunnelActive {
			active = append(active, d)
			if d.Engine == "hdc" {
				hasHDC = true
			} else if d.Engine == "adb" {
				hasADB = true
			}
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
		switch {
		case hasHDC && hasADB:
			base.Engine = "hdc+adb"
		case hasHDC:
			base.Engine = "hdc"
		case hasADB:
			base.Engine = "adb"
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
			base.Message = fmt.Sprintf("USB 隧道已打通（%s），手机浏览器可直连", strings.ToUpper(active[0].Engine))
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
			base.Message = fmt.Sprintf("已同时为 %d 台手机打通 USB 隧道", len(active))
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

	if lastErr != "" {
		base.State = StateError
		base.Message = lastErr
		return base
	}

	base.State = StateDisconnected
	base.Message = "未检测到手机，请连接数据线并开启「USB 调试」（支持纯血鸿蒙 / 鸿蒙 4 / 安卓）"
	return base
}

func (m *Manager) ensureHDCServer(ctx context.Context, hdcPath string) {
	m.mu.Lock()
	alreadyStarted := m.startedHDC
	haveVer := m.hdcVersion != ""
	m.mu.Unlock()

	if !alreadyStarted && !m.runner.IsProcessRunning(ctx, filepath.Base(hdcPath)) {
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
	alreadyStarted := m.startedADB
	haveVer := m.adbVersion != ""
	m.mu.Unlock()

	if !alreadyStarted && !m.runner.IsProcessRunning(ctx, filepath.Base(adbPath)) {
		sCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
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
		prev.TunnelActive != next.TunnelActive ||
		prev.Message != next.Message ||
		len(prev.Devices) != len(next.Devices)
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

// ParseFportLS checks whether `hdc fport ls` output contains an active reverse tunnel on port.
func ParseFportLS(out string, port int) bool {
	spec := fmt.Sprintf("tcp:%d", port)
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.EqualFold(line, "[Empty]") {
			continue
		}
		if strings.Count(line, spec) >= 2 && strings.Contains(strings.ToLower(line), "reverse") {
			return true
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
	candidates := []string{
		`C:\Program Files (x86)\HiSuite\hwtools\hdc.exe`,
		`C:\Program Files\HiSuite\hwtools\hdc.exe`,
		`C:\Program Files\Huawei\DevEco Studio\sdk\default\openharmony\toolchains\hdc.exe`,
		`D:\Program Files\Huawei\DevEco Studio\sdk\default\openharmony\toolchains\hdc.exe`,
	}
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
		local := filepath.Join(exeDir, "hdc.exe")
		if exists(local) {
			return local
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
