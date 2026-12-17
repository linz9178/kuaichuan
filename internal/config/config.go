package config

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var saveMu sync.Mutex

const (
	// AutoPort tells Kuaichuan to prefer DefaultPort and automatically pick a free port when busy.
	AutoPort           = 0
	DefaultPort        = 18899
	DefaultChunkSizeMB = 4
	CurrentVersion     = 2
)

// IsReservedPort reports whether port is reserved by system USB daemons (ADB 5037 / HDC 8710).
func IsReservedPort(port int) bool {
	return port == 5037 || port == 8710
}

// Config holds persisted desktop daemon and transfer settings.
type Config struct {
	Version             int    `json:"version"`
	Port                int    `json:"port"`
	ReceiveDir          string `json:"receiveDir"`
	HDCPath             string `json:"hdcPath"`
	ADBPath             string `json:"adbPath"`
	ChunkSizeMB         int    `json:"chunkSizeMB"`
	AutoCopyFromPhone   bool   `json:"autoCopyFromPhone"`
	AutoSyncPCClipboard bool   `json:"autoSyncPCClipboard"`
	MinimizeToTray      bool   `json:"minimizeToTray"`
	NotifyOnReceive     bool   `json:"notifyOnReceive"`
	AllowWirelessDebug  bool   `json:"allowWirelessDebug"`
	AuthSecret          string `json:"authSecret,omitempty"`
}

// GenerateAuthSecret creates a cryptographically random 256-bit hex secret for USB-Net session auth.
func GenerateAuthSecret() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Fallback should never happen on supported OSes, keep non-empty deterministic-free value.
		sum := sha256.Sum256([]byte("kuaichuan-fallback-secret"))
		return hex.EncodeToString(sum[:])
	}
	return hex.EncodeToString(b[:])
}

// DerivePairCode computes a stable 6-digit numeric pairing code from secret.
func DerivePairCode(secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("kuaichuan-pair-code-v1"))
	sum := mac.Sum(nil)
	n := binary.BigEndian.Uint32(sum[:4]) % 1_000_000
	return fmt.Sprintf("%06d", n)
}

// DeriveQRToken computes a 128-bit URL-safe hex token embedded in non-loopback QR URLs.
func DeriveQRToken(secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("kuaichuan-qr-token-v1"))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

// DeriveSessionCookie computes the signed HttpOnly cookie value for authorized USB-Net browsers.
func DeriveSessionCookie(secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("kuaichuan-session-v1"))
	return hex.EncodeToString(mac.Sum(nil))
}

// Default returns a Config populated with safe zero-config defaults.
func Default() Config {
	return Config{
		Version:             CurrentVersion,
		Port:                AutoPort,
		ReceiveDir:          defaultReceiveDir(),
		ChunkSizeMB:         DefaultChunkSizeMB,
		AutoCopyFromPhone:   true,
		AutoSyncPCClipboard: false,
		MinimizeToTray:      true,
		NotifyOnReceive:     true,
		AuthSecret:          GenerateAuthSecret(),
	}
}

func defaultReceiveDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(".", "data", "Kuaichuan")
	}
	return filepath.Join(home, "Downloads", "Kuaichuan")
}

// DefaultConfigPath returns %APPDATA%\Kuaichuan\config.json on Windows.
func DefaultConfigPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "Kuaichuan", "config.json"), nil
}

// Normalize fills missing or out-of-range fields with safe defaults.
// Port == 0 is preserved to indicate automatic port selection.
func (c Config) Normalize() Config {
	if c.Version < CurrentVersion {
		c.Version = CurrentVersion
	}
	if c.Port != AutoPort && (c.Port < 1024 || c.Port > 65535 || IsReservedPort(c.Port)) {
		c.Port = AutoPort
	}
	c.ReceiveDir = strings.TrimSpace(c.ReceiveDir)
	if c.ReceiveDir == "" {
		c.ReceiveDir = defaultReceiveDir()
	}
	c.HDCPath = strings.TrimSpace(c.HDCPath)
	c.ADBPath = strings.TrimSpace(c.ADBPath)
	if c.ChunkSizeMB < 1 || c.ChunkSizeMB > 16 {
		c.ChunkSizeMB = DefaultChunkSizeMB
	}
	c.AuthSecret = strings.TrimSpace(c.AuthSecret)
	if c.AuthSecret == "" {
		c.AuthSecret = GenerateAuthSecret()
	}
	return c
}

// Load reads configuration from path, returning defaults when the file does not exist.
func Load(path string) (Config, error) {
	cfg := Default()
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return cfg, err
	}
	var raw Config
	if err := json.Unmarshal(data, &raw); err != nil {
		return Default(), err
	}
	if raw.Version < CurrentVersion {
		// Upgrade v1 config cleanly while enabling frictionless v2 defaults.
		raw.Version = CurrentVersion
		raw.AutoCopyFromPhone = true
		raw.MinimizeToTray = true
		raw.NotifyOnReceive = true
	}
	return raw.Normalize(), nil
}

// Save writes configuration atomically to path.
func Save(path string, cfg Config) error {
	saveMu.Lock()
	defer saveMu.Unlock()

	cfg = cfg.Normalize()
	cfg.Version = CurrentVersion
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := tmpFile.Write(append(data, '\n')); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	backoffs := []time.Duration{0, 15 * time.Millisecond, 30 * time.Millisecond, 60 * time.Millisecond}
	var renameErr error
	for _, wait := range backoffs {
		if wait > 0 {
			time.Sleep(wait)
		}
		renameErr = os.Rename(tmp, path)
		if renameErr == nil {
			cleanup = false
			return nil
		}
	}
	return renameErr
}

// EnsureReceiveDir ensures ReceiveDir and its internal subdirectories exist.
func EnsureReceiveDir(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return errors.New("receive directory cannot be empty")
	}
	for _, sub := range []string{dir, filepath.Join(dir, "clips"), filepath.Join(dir, ".kuaichuan_tmp")} {
		if err := os.MkdirAll(sub, 0o755); err != nil {
			return err
		}
	}
	return nil
}
