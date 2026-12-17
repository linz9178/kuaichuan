package desktop

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/linz9178/kuaichuan/internal/config"
	"github.com/wailsapp/wails/v2/pkg/options"
)

func TestWIN01UpdatePreferencesSaveFailureDoesNotEnableWatcher(t *testing.T) {
	tmp := t.TempDir()
	recvDir := filepath.Join(tmp, "recv")
	// Make parent of cfgPath a regular file so config.Save reliably fails without touching OS ACLs.
	blockingFile := filepath.Join(tmp, "not_a_dir")
	if err := os.WriteFile(blockingFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	badCfgPath := filepath.Join(blockingFile, "config.json")

	cfg := config.Default()
	cfg.ReceiveDir = recvDir
	cfg.AutoSyncPCClipboard = false

	app, err := NewApp(cfg, badCfgPath, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Shutdown(context.Background())

	gotCfg, err := app.UpdatePreferences(true, true, true, true, false)
	if err == nil {
		t.Fatalf("expected UpdatePreferences to fail when config path is unwritable")
	}
	if gotCfg.AutoSyncPCClipboard {
		t.Fatalf("returned config must reflect unchanged false state on save failure")
	}
	if app.GetState().Config.AutoSyncPCClipboard {
		t.Fatalf("app.cfg must not be mutated when config.Save fails")
	}
	if app.clipWatcher.Enabled() {
		t.Fatalf("clipWatcher must NOT be silently enabled when config.Save fails")
	}
}

func TestWIN11OnSecondInstanceNonBlockingAsyncQueue(t *testing.T) {
	tmp := t.TempDir()
	recvDir := filepath.Join(tmp, "recv")
	cfgPath := filepath.Join(tmp, "config.json")
	cfg := config.Default()
	cfg.ReceiveDir = recvDir

	app, err := NewApp(cfg, cfgPath, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Shutdown(context.Background())

	// Create 10 real files and push 10 rapid OnSecondInstance launches.
	const count = 10
	files := make([]string, count)
	for i := 0; i < count; i++ {
		p := filepath.Join(tmp, fmt.Sprintf("f_%d.txt", i))
		if err := os.WriteFile(p, []byte("payload"), 0o644); err != nil {
			t.Fatal(err)
		}
		files[i] = p
	}

	start := time.Now()
	for _, f := range files {
		app.OnSecondInstance(options.SecondInstanceData{
			Args:             []string{f},
			WorkingDirectory: tmp,
		})
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("OnSecondInstance blocked caller for %v; must enqueue non-blockingly", elapsed)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(app.storeMgr.Items()) == count {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected %d files processed asynchronously, got %d", count, len(app.storeMgr.Items()))
}

func TestNET04ResetAuthSecretPersistsAndRotatesPairCode(t *testing.T) {
	tmp := t.TempDir()
	recvDir := filepath.Join(tmp, "recv")
	cfgPath := filepath.Join(tmp, "config.json")
	cfg := config.Default()
	cfg.ReceiveDir = recvDir

	app, err := NewApp(cfg, cfgPath, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Shutdown(context.Background())

	code1 := app.GetPairCode()
	if len(code1) != 6 || app.GetState().PairCode != code1 {
		t.Fatalf("unexpected initial 6-digit pair code: %q vs %q", code1, app.GetState().PairCode)
	}

	code2, err := app.ResetAuthSecret()
	if err != nil {
		t.Fatalf("ResetAuthSecret failed: %v", err)
	}
	if len(code2) != 6 || app.GetPairCode() != code2 {
		t.Fatalf("unexpected rotated pair code: %q", code2)
	}
	loaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if config.DerivePairCode(loaded.AuthSecret) != code2 {
		t.Fatalf("expected persisted config authSecret to match rotated pair code")
	}
}

func TestWIN09WIN10MiniOffsetAndUSB08ReservedPortAndST09History(t *testing.T) {
	// WIN-10: verify DPI-aware mini-window offset computation keeps right edge inside work area.
	x100, y100 := computeMiniWindowOffset(1920, 1040, 352, 600, 96)
	if x100 != 1920-352-16 || y100 != (1040-600)/2 {
		t.Fatalf("100%% DPI offset mismatch: (%d, %d)", x100, y100)
	}
	// At 150% DPI on 2880x1720 physical work area, physical width is ~528 and scaled margin is 24.
	x150, _ := computeMiniWindowOffset(2880, 1720, 528, 900, 144)
	if x150 != 2880-528-24 {
		t.Fatalf("150%% DPI offset mismatch: got x=%d want=%d", x150, 2880-528-24)
	}

	tmp := t.TempDir()
	recvA := filepath.Join(tmp, "recvA")
	cfgPath := filepath.Join(tmp, "appdata", "config.json")
	cfg := config.Default()
	cfg.ReceiveDir = recvA

	app, err := NewApp(cfg, cfgPath, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Shutdown(context.Background())

	// USB-08: UpdateConfig must reject reserved ADB/HDC ports 5037 and 8710.
	if _, err := app.UpdateConfig(5037, "", ""); err == nil {
		t.Fatalf("expected port 5037 rejected")
	}
	if _, err := app.UpdateConfig(8710, "", ""); err == nil {
		t.Fatalf("expected port 8710 rejected")
	}

	// ST-09: text history persists in %APPDATA%\Kuaichuan\items.json across SetReceiveDir.
	if _, err := app.SendText("persistent note"); err != nil {
		t.Fatal(err)
	}
	recvB := filepath.Join(tmp, "recvB")
	if err := config.EnsureReceiveDir(recvB); err != nil {
		t.Fatal(err)
	}
	if err := app.storeMgr.SetReceiveDir(recvB); err != nil {
		t.Fatal(err)
	}
	itemsFile := filepath.Join(filepath.Dir(cfgPath), "items.json")
	if _, err := os.Stat(itemsFile); err != nil {
		t.Fatalf("expected items.json in app config dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(recvB, ".kuaichuan_items.json")); !os.IsNotExist(err) {
		t.Fatalf("expected no .kuaichuan_items.json inside recvB")
	}
}
