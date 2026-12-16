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

// Status describes the live USB and reverse-tunnel state.
type Status struct {
	State        string    `json:"state"`
	HDCPath      string    `json:"hdcPath"`
	HDCVersion   string    `json:"hdcVersion"`
	DeviceID     string    `json:"deviceId"`
	OSVersion    string    `json:"osVersion"`
	Port         int       `json:"port"`
	TunnelActive bool      `json:"tunnelActive"`
	PhoneURL     string    `json:"phoneUrl"`
	Message      string    `json:"message"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

// Manager keeps the hdc daemon alive and ensures `hdc rport` stays bound to the target device.
type Manager struct {
	mu          sync.RWMutex
	port        int
	hdcOverride string
	runner      Runner
	onChange    func(Status)

	status        Status
	startedServer bool
	hdcVersion    string
	cachedDevice  string
	cachedOS      string

	reconnectCh chan struct{}
	stopCh      chan struct{}
	stopOnce    sync.Once
	wg          sync.WaitGroup
}

// NewManager creates a new USB HDC manager using the OS process runner.
func NewManager(port int, hdcOverride string, onChange func(Status)) *Manager {
	return NewManagerWithRunner(port, hdcOverride, newOSRunner(), onChange)
}

// NewManagerWithRunner creates a Manager with a custom Runner (primarily for tests).
func NewManagerWithRunner(port int, hdcOverride string, runner Runner, onChange func(Status)) *Manager {
	if port < 1024 || port > 65535 {
		port = 18899
	}
	return &Manager{
		port:        port,
		hdcOverride: strings.TrimSpace(hdcOverride),
		runner:      runner,
		onChange:    onChange,
		status: Status{
			State:     StateDisconnected,
			Port:      port,
			PhoneURL:  fmt.Sprintf("http://127.0.0.1:%d", port),
			Message:   "正在初始化 USB 检测...",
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
	return m.status
}

// SetHDCPath updates the optional custom hdc.exe override and triggers a probe.
func (m *Manager) SetHDCPath(path string) {
	m.mu.Lock()
	m.hdcOverride = strings.TrimSpace(path)
	m.hdcVersion = ""
	m.mu.Unlock()
	m.Reconnect()
}

// Reconnect wakes up the watchdog immediately to re-check USB targets and rport.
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

// Shutdown removes the reverse tunnel we created and kills the hdc server if we started it.
func (m *Manager) Shutdown(ctx context.Context) {
	m.stopOnce.Do(func() {
		close(m.stopCh)
	})
	m.wg.Wait()

	m.mu.RLock()
	hdcPath := m.status.HDCPath
	deviceID := m.status.DeviceID
	port := m.port
	started := m.startedServer
	m.mu.RUnlock()

	if hdcPath == "" {
		return
	}
	if deviceID != "" {
		rmCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		spec := fmt.Sprintf("tcp:%d", port)
		_, _ = m.runner.Run(rmCtx, hdcPath, "-t", deviceID, "fport", "rm", spec, spec)
		cancel()
	}
	if started {
		killCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, _ = m.runner.Run(killCtx, hdcPath, "kill")
		cancel()
	}
}

func (m *Manager) poll(ctx context.Context) {
	m.mu.RLock()
	override := m.hdcOverride
	port := m.port
	m.mu.RUnlock()

	hdcPath := FindHDC(override)
	if hdcPath == "" {
		m.setStatus(Status{
			State:        StateNoHDC,
			Port:         port,
			PhoneURL:     fmt.Sprintf("http://127.0.0.1:%d", port),
			TunnelActive: false,
			Message:      "未找到 hdc.exe，请在设置中指定路径（或安装华为手机助手 / DevEco Studio）",
		})
		return
	}

	m.ensureHDCServer(ctx, hdcPath)

	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	out, err := m.runner.Run(listCtx, hdcPath, "list", "targets")
	cancel()

	if err != nil && strings.TrimSpace(out) == "" {
		m.setStatus(Status{
			State:        StateError,
			HDCPath:      hdcPath,
			HDCVersion:   m.getHDCVersion(),
			Port:         port,
			PhoneURL:     fmt.Sprintf("http://127.0.0.1:%d", port),
			TunnelActive: false,
			Message:      fmt.Sprintf("执行 hdc list targets 失败: %v", err),
		})
		return
	}

	targets := ParseTargets(out)
	if len(targets) == 0 {
		m.clearDeviceCache()
		m.setStatus(Status{
			State:        StateDisconnected,
			HDCPath:      hdcPath,
			HDCVersion:   m.getHDCVersion(),
			Port:         port,
			PhoneURL:     fmt.Sprintf("http://127.0.0.1:%d", port),
			TunnelActive: false,
			Message:      "未检测到手机，请用数据线连接电脑并开启“USB 调试”",
		})
		return
	}

	var authTarget *Target
	var unauthTarget *Target
	for i := range targets {
		switch targets[i].State {
		case "connected":
			if authTarget == nil {
				authTarget = &targets[i]
			}
		case "unauthorized":
			if unauthTarget == nil {
				unauthTarget = &targets[i]
			}
		}
	}

	if authTarget == nil {
		if unauthTarget != nil {
			m.setStatus(Status{
				State:        StateUnauthorized,
				HDCPath:      hdcPath,
				HDCVersion:   m.getHDCVersion(),
				DeviceID:     unauthTarget.Serial,
				Port:         port,
				PhoneURL:     fmt.Sprintf("http://127.0.0.1:%d", port),
				TunnelActive: false,
				Message:      "请在手机屏幕上勾选“始终允许使用这台计算机”并点击“允许 USB 调试”",
			})
			return
		}
		m.setStatus(Status{
			State:        StateConnecting,
			HDCPath:      hdcPath,
			HDCVersion:   m.getHDCVersion(),
			DeviceID:     targets[0].Serial,
			Port:         port,
			PhoneURL:     fmt.Sprintf("http://127.0.0.1:%d", port),
			TunnelActive: false,
			Message:      "检测到手机但通道未就绪，请检查数据线或切换为“传输文件”模式",
		})
		return
	}

	serial := authTarget.Serial
	osVersion := m.fetchOSVersion(ctx, hdcPath, serial)

	// Check existing reverse port forward.
	lsCtx, lsCancel := context.WithTimeout(ctx, 4*time.Second)
	lsOut, _ := m.runner.Run(lsCtx, hdcPath, "-t", serial, "fport", "ls")
	lsCancel()

	if !ParseFportLS(lsOut, port) {
		spec := fmt.Sprintf("tcp:%d", port)
		rCtx, rCancel := context.WithTimeout(ctx, 5*time.Second)
		rOut, rErr := m.runner.Run(rCtx, hdcPath, "-t", serial, "rport", spec, spec)
		rCancel()

		lsCtx2, lsCancel2 := context.WithTimeout(ctx, 4*time.Second)
		lsOut2, _ := m.runner.Run(lsCtx2, hdcPath, "-t", serial, "fport", "ls")
		lsCancel2()

		if !strings.Contains(rOut, "OK") && !ParseFportLS(lsOut2, port) {
			msg := strings.TrimSpace(rOut)
			if msg == "" && rErr != nil {
				msg = rErr.Error()
			}
			m.setStatus(Status{
				State:        StateError,
				HDCPath:      hdcPath,
				HDCVersion:   m.getHDCVersion(),
				DeviceID:     serial,
				OSVersion:    osVersion,
				Port:         port,
				PhoneURL:     fmt.Sprintf("http://127.0.0.1:%d", port),
				TunnelActive: false,
				Message:      fmt.Sprintf("建立 USB 端口转发失败: %s", msg),
			})
			return
		}
	}

	m.setStatus(Status{
		State:        StateConnected,
		HDCPath:      hdcPath,
		HDCVersion:   m.getHDCVersion(),
		DeviceID:     serial,
		OSVersion:    osVersion,
		Port:         port,
		PhoneURL:     fmt.Sprintf("http://127.0.0.1:%d", port),
		TunnelActive: true,
		Message:      "USB 隧道已打通，手机浏览器可直连",
	})
}

func (m *Manager) ensureHDCServer(ctx context.Context, hdcPath string) {
	m.mu.Lock()
	alreadyStarted := m.startedServer
	haveVer := m.hdcVersion != ""
	m.mu.Unlock()

	if !alreadyStarted && !m.runner.IsProcessRunning(ctx, filepath.Base(hdcPath)) {
		sCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
		_, err := m.runner.Run(sCtx, hdcPath, "start")
		cancel()
		if err == nil {
			m.mu.Lock()
			m.startedServer = true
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

func (m *Manager) getHDCVersion() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.hdcVersion
}

func (m *Manager) clearDeviceCache() {
	m.mu.Lock()
	m.cachedDevice = ""
	m.cachedOS = ""
	m.mu.Unlock()
}

func (m *Manager) fetchOSVersion(ctx context.Context, hdcPath, serial string) string {
	m.mu.RLock()
	if m.cachedDevice == serial && m.cachedOS != "" {
		osVer := m.cachedOS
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
	m.cachedDevice = serial
	m.cachedOS = ver
	m.mu.Unlock()
	return ver
}

func (m *Manager) setStatus(next Status) {
	next.UpdatedAt = time.Now()
	m.mu.Lock()
	prev := m.status
	changed := prev.State != next.State ||
		prev.HDCPath != next.HDCPath ||
		prev.DeviceID != next.DeviceID ||
		prev.OSVersion != next.OSVersion ||
		prev.TunnelActive != next.TunnelActive ||
		prev.Message != next.Message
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
