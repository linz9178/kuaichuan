//go:build windows

package desktop

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unicode/utf16"

	toast "git.sr.ht/~jackmordaunt/go-toast/v2"
	"golang.org/x/sys/windows/registry"
)

const (
	runKeyPath    = `Software\Microsoft\Windows\CurrentVersion\Run`
	runValueName  = "Kuaichuan"
	toastAppID    = "USB 快传 · Kuaichuan"
	sendToLnkName = "USB 快传.lnk"
)

var toastInitOnce sync.Once

func sendToShortcutPath() (string, error) {
	appData, err := os.UserConfigDir()
	if err != nil || appData == "" {
		return "", fmt.Errorf("cannot locate APPDATA: %w", err)
	}
	return filepath.Join(appData, "Microsoft", "Windows", "SendTo", sendToLnkName), nil
}

// IsSendToInstalled checks whether the Windows Right-Click "发送到 -> USB 快传" shortcut exists.
func IsSendToInstalled() bool {
	p, err := sendToShortcutPath()
	if err != nil {
		return false
	}
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

// SetSendToEnabled installs or removes the Windows "发送到 -> USB 快传" shortcut without admin rights.
func SetSendToEnabled(enable bool) error {
	lnkPath, err := sendToShortcutPath()
	if err != nil {
		return err
	}
	if !enable {
		err := os.Remove(lnkPath)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	exePath, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(lnkPath), 0o755); err != nil {
		return err
	}

	esc := func(s string) string {
		return strings.ReplaceAll(s, "'", "''")
	}
	script := fmt.Sprintf(
		"$ws = New-Object -ComObject WScript.Shell; $s = $ws.CreateShortcut('%s'); $s.TargetPath = '%s'; $s.WorkingDirectory = '%s'; $s.Description = '通过 USB 快传发送给手机'; $s.Save()",
		esc(lnkPath), esc(exePath), esc(filepath.Dir(exePath)),
	)
	encoded := encodePowerShellUTF16LE(script)
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-EncodedCommand", encoded)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%s: %w", msg, err)
		}
		return err
	}
	return nil
}

func encodePowerShellUTF16LE(script string) string {
	u16 := utf16.Encode([]rune(script))
	raw := make([]byte, len(u16)*2)
	for i, v := range u16 {
		binary.LittleEndian.PutUint16(raw[i*2:i*2+2], v)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// IsAutoStartEnabled checks HKCU Run key for Kuaichuan autostart.
func IsAutoStartEnabled() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKeyPath, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	val, _, err := k.GetStringValue(runValueName)
	return err == nil && strings.TrimSpace(val) != ""
}

// SetAutoStartEnabled toggles HKCU Run autostart for Kuaichuan (starts minimized to tray).
func SetAutoStartEnabled(enable bool) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKeyPath, registry.SET_VALUE|registry.QUERY_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()

	if !enable {
		err := k.DeleteValue(runValueName)
		if err == registry.ErrNotExist {
			return nil
		}
		return err
	}
	exePath, err := os.Executable()
	if err != nil {
		return err
	}
	return k.SetStringValue(runValueName, fmt.Sprintf(`"%s" --tray`, exePath))
}

// SendToast fires a lightweight non-blocking Windows notification.
func SendToast(title, body string, onErrorFallback func()) {
	go func() {
		toastInitOnce.Do(func() {
			_ = toast.SetAppData(toast.AppData{
				AppID: toastAppID,
			})
		})
		n := toast.Notification{
			AppID:    toastAppID,
			Title:    title,
			Body:     body,
			Duration: toast.Short,
		}
		if err := n.Push(); err != nil && onErrorFallback != nil {
			onErrorFallback()
		}
	}()
}
