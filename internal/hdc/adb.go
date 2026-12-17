package hdc

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ADBTarget represents a single device entry parsed from `adb devices -l`.
type ADBTarget struct {
	Serial    string
	State     string // "connected", "unauthorized", "offline"
	Model     string
	Transport string // "usb", "tcp", "emulator"
}

// ClassifyADBSerial classifies an ADB target serial as "usb", "tcp", or "emulator".
// Native Windows WinUSB drivers frequently omit the `usb:` token in `adb devices -l`,
// so physical USB is the default unless the serial matches an emulator, loopback host:port, or network target.
func ClassifyADBSerial(serial string) string {
	trimmed := strings.TrimSpace(serial)
	lower := strings.ToLower(trimmed)
	if lower == "" {
		return "usb"
	}
	if strings.HasPrefix(lower, "emulator-") {
		return "emulator"
	}
	if host, portStr, err := net.SplitHostPort(trimmed); err == nil && portStr != "" {
		if port, pErr := strconv.Atoi(portStr); pErr == nil && port > 0 && port <= 65535 {
			h := strings.ToLower(strings.Trim(host, "[]"))
			if h == "127.0.0.1" || h == "localhost" || h == "::1" {
				return "emulator"
			}
			return "tcp"
		}
	}
	if strings.Contains(lower, "._adb-tls-connect._tcp") || strings.Contains(lower, "._adb._tcp") ||
		(strings.HasPrefix(lower, "adb-") && strings.Contains(lower, "._tcp")) {
		return "tcp"
	}
	return "usb"
}

// ParseADBDevices parses stdout of `adb devices -l` (or `adb devices`).
func ParseADBDevices(out string) []ADBTarget {
	var targets []ADBTarget
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "list of devices") ||
			strings.HasPrefix(line, "*") ||
			strings.HasPrefix(lower, "[test]") ||
			strings.HasPrefix(lower, "readfiles") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		serial := fields[0]
		rawState := strings.ToLower(fields[1])
		var state string
		switch rawState {
		case "device":
			state = "connected"
		case "unauthorized", "authorizing":
			state = "unauthorized"
		case "offline":
			state = "offline"
		default:
			continue
		}

		model := ""
		for _, tok := range fields[2:] {
			if strings.HasPrefix(tok, "model:") {
				model = strings.ReplaceAll(strings.TrimPrefix(tok, "model:"), "_", " ")
				break
			}
		}
		targets = append(targets, ADBTarget{
			Serial:    serial,
			State:     state,
			Model:     strings.TrimSpace(model),
			Transport: ClassifyADBSerial(serial),
		})
	}
	return targets
}

// probeADBServerProtocol verifies that the listener on addr speaks the ADB smart-socket protocol
// (returning "OKAY" to host:version) instead of mistaking Kuaichuan's own HTTP server for ADB.
func probeADBServerProtocol(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 150*time.Millisecond)
	if err != nil {
		return false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(250 * time.Millisecond))
	if _, err := conn.Write([]byte("000Chost:version")); err != nil {
		return false
	}
	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return false
	}
	return string(hdr[:]) == "OKAY"
}

// ParseADBReverseRemoteTarget inspects `adb reverse --list` and returns the local target mapped to remotePort, if any.
func ParseADBReverseRemoteTarget(out string, remotePort int) (string, bool) {
	remoteSpec := fmt.Sprintf("tcp:%d", remotePort)
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] == remoteSpec {
				return fields[i+1], true
			}
		}
	}
	return "", false
}

// ParseADBReverseLS checks whether `adb -s <serial> reverse --list` contains an active rule for port -> port.
func ParseADBReverseLS(out string, port int) bool {
	return ParseADBReverseLSPair(out, port, port)
}

// ParseADBReverseLSPair checks whether `adb reverse --list` contains an active rule mapping remotePort -> localPort.
func ParseADBReverseLSPair(out string, remotePort, localPort int) bool {
	remoteSpec := fmt.Sprintf("tcp:%d", remotePort)
	localSpec := fmt.Sprintf("tcp:%d", localPort)
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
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

// ParseADBVersion extracts a concise version string from `adb version`.
func ParseADBVersion(out string) string {
	var fallback string
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "Version ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "Version "))
		}
		if strings.Contains(line, "Android Debug Bridge version ") {
			fallback = strings.TrimSpace(strings.TrimPrefix(line, "Android Debug Bridge version "))
		}
	}
	return fallback
}

// FindADB locates standard adb.exe via override, sibling dir, %APPDATA%\Kuaichuan\tools, PATH, or Android SDK defaults.
func FindADB(override string) string {
	exeDir := ""
	if exePath, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exePath)
	}
	return findADBWith(override, exeDir, exec.LookPath, defaultADBCandidates(), isRegularFile)
}

func defaultADBCandidates() []string {
	var candidates []string
	if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
		candidates = append(candidates, filepath.Join(cfgDir, "Kuaichuan", "tools", "adb.exe"))
	}
	if localAppData, err := os.UserCacheDir(); err == nil && localAppData != "" {
		candidates = append(candidates,
			filepath.Join(localAppData, "Android", "Sdk", "platform-tools", "adb.exe"),
			filepath.Join(localAppData, "Huawei", "Sdk", "platform-tools", "adb.exe"),
		)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates,
			filepath.Join(home, "scoop", "shims", "adb.exe"),
			filepath.Join(home, "platform-tools", "adb.exe"),
		)
	}
	candidates = append(candidates,
		`C:\platform-tools\adb.exe`,
		`C:\adb\adb.exe`,
		`D:\platform-tools\adb.exe`,
		`C:\Program Files\Android\Android Studio\platform-tools\adb.exe`,
	)
	return candidates
}

func findADBWith(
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
			filepath.Join(exeDir, "adb.exe"),
			filepath.Join(exeDir, "tools", "adb.exe"),
			filepath.Join(exeDir, "platform-tools", "adb.exe"),
		} {
			if exists(local) {
				return local
			}
		}
	}
	for _, bin := range []string{"adb.exe", "adb"} {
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
