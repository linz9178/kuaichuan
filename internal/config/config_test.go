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
	if cfg.Port != DefaultPort || cfg.ChunkSizeMB != DefaultChunkSizeMB || !cfg.MinimizeToTray || !cfg.AutoCopyFromPhone || !cfg.NotifyOnReceive {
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
	if loaded.Port != DefaultPort || loaded.ChunkSizeMB != DefaultChunkSizeMB {
		t.Fatalf("expected normalized port/chunk, got %+v", loaded)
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
