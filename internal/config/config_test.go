package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadSaveAndEnsureReceiveDir(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "sub", "config.json")

	// Missing file returns v2 defaults without error.
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load missing file failed: %v", err)
	}
	if cfg.Port != AutoPort || cfg.ChunkSizeMB != DefaultChunkSizeMB || !cfg.MinimizeToTray || !cfg.AutoCopyFromPhone || !cfg.NotifyOnReceive {
		t.Fatalf("unexpected default config: %+v", cfg)
	}

	// Out-of-range values normalize cleanly, while explicit false booleans in v2 persist.
	recvDir := filepath.Join(tmp, "recv")
	custom := Config{
		Version:             CurrentVersion,
		Port:                80,
		ReceiveDir:          recvDir,
		HDCPath:             `C:\tools\hdc.exe`,
		ChunkSizeMB:         99,
		AutoCopyFromPhone:   false,
		AutoSyncPCClipboard: true,
		MinimizeToTray:      false,
		NotifyOnReceive:     false,
	}
	if err := Save(cfgPath, custom); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	loaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load saved config failed: %v", err)
	}
	if loaded.Port != AutoPort || loaded.ChunkSizeMB != DefaultChunkSizeMB {
		t.Fatalf("expected normalized auto port/chunk, got %+v", loaded)
	}

	// Explicit valid custom port persists intact.
	custom.Port = 19001
	if err := Save(cfgPath, custom); err != nil {
		t.Fatalf("Save custom port failed: %v", err)
	}
	loaded2, err := Load(cfgPath)
	if err != nil || loaded2.Port != 19001 {
		t.Fatalf("expected explicit port 19001 to persist, got %+v err=%v", loaded2, err)
	}
	if loaded.ReceiveDir != recvDir || loaded.HDCPath != `C:\tools\hdc.exe` ||
		loaded.AutoCopyFromPhone || !loaded.AutoSyncPCClipboard || loaded.MinimizeToTray || loaded.NotifyOnReceive {
		t.Fatalf("loaded mismatch: %+v", loaded)
	}

	if err := EnsureReceiveDir(recvDir); err != nil {
		t.Fatalf("EnsureReceiveDir failed: %v", err)
	}
	for _, sub := range []string{recvDir, filepath.Join(recvDir, "clips"), filepath.Join(recvDir, ".kuaichuan_tmp")} {
		st, err := os.Stat(sub)
		if err != nil || !st.IsDir() {
			t.Fatalf("expected dir %s to exist: %v", sub, err)
		}
	}
}

func TestUSB04AndUSB08AllowWirelessAndReservedPorts(t *testing.T) {
	def := Default()
	if def.AllowWirelessDebug {
		t.Fatalf("expected AllowWirelessDebug default false")
	}
	for _, reserved := range []int{5037, 8710} {
		if !IsReservedPort(reserved) {
			t.Fatalf("expected IsReservedPort(%d) true", reserved)
		}
		c := Default()
		c.Port = reserved
		if norm := c.Normalize(); norm.Port != AutoPort {
			t.Fatalf("expected reserved port %d normalized to AutoPort, got %d", reserved, norm.Port)
		}
	}

	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "cfg.json")
	custom := Default()
	custom.ReceiveDir = filepath.Join(tmp, "recv")
	custom.AllowWirelessDebug = true
	if err := Save(cfgPath, custom); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	loaded, err := Load(cfgPath)
	if err != nil || !loaded.AllowWirelessDebug {
		t.Fatalf("expected AllowWirelessDebug=true to persist, got %+v err=%v", loaded, err)
	}
}
