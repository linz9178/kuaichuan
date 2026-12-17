package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

var saveMu sync.Mutex

const (
	// AutoPort tells Kuaichuan to prefer DefaultPort and automatically pick a free port when busy.
	AutoPort           = 0
	DefaultPort        = 18899
	DefaultChunkSizeMB = 4
	CurrentVersion     = 2
)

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
	if c.Port != AutoPort && (c.Port < 1024 || c.Port > 65535) {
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
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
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
