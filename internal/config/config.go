package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const (
	DefaultPort        = 18899
	DefaultChunkSizeMB = 4
)

// Config holds persisted desktop daemon and transfer settings.
type Config struct {
	Port         int    `json:"port"`
	ReceiveDir   string `json:"receiveDir"`
	HDCPath      string `json:"hdcPath"`
	ChunkSizeMB  int    `json:"chunkSizeMB"`
	AutoCopyText bool   `json:"autoCopyText"`
}

// Default returns a Config populated with safe defaults.
func Default() Config {
	return Config{
		Port:        DefaultPort,
		ReceiveDir:  defaultReceiveDir(),
		ChunkSizeMB: DefaultChunkSizeMB,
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
func (c Config) Normalize() Config {
	if c.Port < 1024 || c.Port > 65535 {
		c.Port = DefaultPort
	}
	c.ReceiveDir = strings.TrimSpace(c.ReceiveDir)
	if c.ReceiveDir == "" {
		c.ReceiveDir = defaultReceiveDir()
	}
	c.HDCPath = strings.TrimSpace(c.HDCPath)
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
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Default(), err
	}
	return cfg.Normalize(), nil
}

// Save writes configuration atomically to path.
func Save(path string, cfg Config) error {
	cfg = cfg.Normalize()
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
