package hdc

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ADBTarget represents a single device entry parsed from `adb devices -l`.
type ADBTarget struct {
	Serial string
	State  string // "connected", "unauthorized", "offline"
	Model  string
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
			Serial: serial,
			State:  state,
			Model:  strings.TrimSpace(model),
		})
	}
	return targets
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
