package desktop

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image/color"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/linz9178/kuaichuan/internal/clipboard"
	"github.com/linz9178/kuaichuan/internal/config"
	"github.com/linz9178/kuaichuan/internal/hdc"
	"github.com/linz9178/kuaichuan/internal/server"
	"github.com/linz9178/kuaichuan/internal/store"
	qrcode "github.com/skip2/go-qrcode"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// SystemIntegrations describes optional OS integration switches.
type SystemIntegrations struct {
	SendTo    bool `json:"sendTo"`
	AutoStart bool `json:"autoStart"`
}

// StateSnapshot holds the full state loaded by the desktop WebView on startup.
type StateSnapshot struct {
	Version      string                 `json:"version"`
	USB          hdc.Status             `json:"usb"`
	Items        []store.Item           `json:"items"`
	ItemsVersion uint64                 `json:"itemsVersion"`
	Uploads      []store.UploadProgress `json:"uploads"`
	Config       config.Config          `json:"config"`
	PairCode     string                 `json:"pairCode,omitempty"`
	MiniMode     bool                   `json:"miniMode"`
	Integrations SystemIntegrations     `json:"integrations"`
	ServerError  string                 `json:"serverError,omitempty"`
}

// DesktopEvent is pushed to the Wails WebView via runtime.EventsEmit.
type DesktopEvent struct {
	Type     string                `json:"type"`
	Version  uint64                `json:"version,omitempty"`
	USB      *hdc.Status           `json:"usb,omitempty"`
	Item     *store.Item           `json:"item,omitempty"`
	ItemID   string                `json:"itemId,omitempty"`
	Upload   *store.UploadProgress `json:"upload,omitempty"`
	MiniMode *bool                 `json:"miniMode,omitempty"`
}

// App binds backend capabilities into the Wails v2 desktop window.
type App struct {
	mu            sync.RWMutex
	cfgSaveMu     sync.Mutex
	winMu         sync.Mutex
	ctx           context.Context
	cfg           config.Config
	cfgPath       string
	hdcMgr        *hdc.Manager
	storeMgr      *store.Store
	srv           *server.Server
	clipWatcher   *clipboard.Watcher
	tray          *Tray
	trayIconPNG   []byte
	fontsFS       fs.FS
	initialPaths  []string
	miniMode      bool
	quitting      bool
	shuttingDown  bool
	startupCancel context.CancelFunc
	startupDone   chan struct{}
	serverError   string

	secondInstMu     sync.Mutex
	secondInstCond   *sync.Cond
	secondInstQueue  []options.SecondInstanceData
	secondInstClosed bool
	secondInstWG     sync.WaitGroup
}

// NewApp wires config, store, hdc watchdog, clipboard watcher, and the loopback transfer server.
func NewApp(cfg config.Config, cfgPath string, mobileFS fs.FS, fontsFS fs.FS, trayIconPNG []byte, initialPaths []string) (*App, error) {
	needPersistSecret := strings.TrimSpace(cfg.AuthSecret) == ""
	normCfg := cfg.Normalize()
	if needPersistSecret && cfgPath != "" {
		_ = config.Save(cfgPath, normCfg)
	}
	app := &App{
		cfg:          normCfg,
		cfgPath:      cfgPath,
		trayIconPNG:  trayIconPNG,
		fontsFS:      fontsFS,
		initialPaths: initialPaths,
	}
	app.secondInstCond = sync.NewCond(&app.secondInstMu)
	app.secondInstWG.Add(1)
	go app.runSecondInstanceWorker()

	indexPath := ""
	if strings.TrimSpace(cfgPath) != "" {
		indexPath = filepath.Join(filepath.Dir(cfgPath), "items.json")
	}

	st, err := store.NewStoreWithIndex(app.cfg.ReceiveDir, indexPath, func(evt store.Event) {
		app.handleStoreEvent(evt)
	})
	if err != nil {
		// Never silently crash if a custom drive (e.g. unplugged removable drive) is temporarily missing;
		// fall back cleanly to the default C-drive Downloads\Kuaichuan folder and inform the user.
		fallbackDir := config.Default().ReceiveDir
		if fallbackDir != app.cfg.ReceiveDir {
			if stFallback, err2 := store.NewStoreWithIndex(fallbackDir, indexPath, func(evt store.Event) {
				app.handleStoreEvent(evt)
			}); err2 == nil {
				app.serverError = fmt.Sprintf("原接收目录 %s 暂不可访问，已临时回退至默认目录 %s（可在偏好设置中重新指定）", app.cfg.ReceiveDir, fallbackDir)
				app.cfg.ReceiveDir = fallbackDir
				st = stFallback
				err = nil
			}
		}
		if err != nil {
			return nil, err
		}
	}
	app.storeMgr = st

	initialPort := app.cfg.Port
	if initialPort == config.AutoPort {
		initialPort = config.DefaultPort
	}
	app.hdcMgr = hdc.NewDualManager(initialPort, app.cfg.HDCPath, app.cfg.ADBPath, func(st hdc.Status) {
		app.handleUSBChange(st)
	})
	app.hdcMgr.SetAllowWirelessDebug(app.cfg.AllowWirelessDebug)
	app.srv = server.New(app.cfg.Port, app.cfg.ChunkSizeMB, app.storeMgr, app.hdcMgr, mobileFS)
	app.srv.SetAuthSecret(app.cfg.AuthSecret)
	if fontsFS != nil {
		app.srv.SetFontsFS(fontsFS)
	}
	app.hdcMgr.SetUSBNetBinder(app.srv.SyncUSBNetIPs)
	app.clipWatcher = clipboard.NewWatcher(app.cfg.AutoSyncPCClipboard, func(p clipboard.Payload) {
		app.handleClipboardPayload(p)
	})
	return app, nil
}

func (a *App) getTray() *Tray {
	a.mu.RLock()
	tr := a.tray
	a.mu.RUnlock()
	return tr
}

// Startup starts the loopback USB server, hdc watchdog, clipboard watcher, tray icon, and file-drop handler.
func (a *App) Startup(ctx context.Context) {
	a.mu.Lock()
	if a.shuttingDown {
		a.mu.Unlock()
		return
	}
	startCtx, startCancel := context.WithCancel(ctx)
	done := make(chan struct{})
	a.ctx = ctx
	a.startupCancel = startCancel
	a.startupDone = done
	initialPaths := append([]string(nil), a.initialPaths...)
	a.mu.Unlock()

	defer func() {
		startCancel()
		close(done)
	}()

	tray := NewTray(a.trayIconPNG, "USB 快传 · Kuaichuan", TrayCallbacks{
		OnShow: a.ShowWindow,
		OnToggleMini: func() {
			a.ShowWindow()
			a.ToggleMiniModeFlip()
		},
		OnOpenDir:   func() { _ = a.OpenReceiveDir() },
		OnReconnect: func() { a.ReconnectUSB() },
		OnQuit:      a.QuitApp,
	})

	a.mu.Lock()
	shutting := a.shuttingDown
	if !shutting {
		a.tray = tray
	}
	a.mu.Unlock()
	if shutting {
		tray.Close()
		return
	}

	if err := a.srv.Start(); err != nil {
		a.mu.Lock()
		a.serverError = fmt.Sprintf("本地传输服务启动失败：%v（可在偏好设置中更换端口）", err)
		a.mu.Unlock()
	} else {
		a.mu.RLock()
		prefPhonePort := a.cfg.Port
		a.mu.RUnlock()
		if prefPhonePort == config.AutoPort {
			prefPhonePort = config.DefaultPort
		}
		a.hdcMgr.SetPort(a.srv.Port(), prefPhonePort, a.srv.AutoAssigned())
	}

	a.mu.RLock()
	if a.shuttingDown {
		a.mu.RUnlock()
		return
	}
	a.hdcMgr.Start(startCtx)
	a.clipWatcher.Start()
	a.mu.RUnlock()

	runtime.OnFileDrop(ctx, func(x, y int, paths []string) {
		if len(paths) > 0 {
			_, _ = a.AddPaths(paths)
		}
	})

	if len(initialPaths) > 0 {
		go func(paths []string) {
			if startCtx.Err() != nil {
				return
			}
			added, _ := a.AddPaths(paths)
			if len(added) > 0 && startCtx.Err() == nil {
				a.notify("已加入 USB 快传", fmt.Sprintf("已添加 %d 项，手机端可立即取用", len(added)))
			}
		}(initialPaths)
	}
}

// OnSecondInstance handles launching a second exe (e.g. via Windows Right-Click SendTo or double-click).
// It copies the arguments and enqueues immediately so Wails's capacity-1 single-instance channel and
// Win32 WM_COPYDATA UI message loop can never block or AB-BA deadlock on slow folder scans or ShowWindow.
func (a *App) OnSecondInstance(data options.SecondInstanceData) {
	cp := options.SecondInstanceData{
		Args:             append([]string(nil), data.Args...),
		WorkingDirectory: data.WorkingDirectory,
	}
	a.secondInstMu.Lock()
	if !a.secondInstClosed {
		a.secondInstQueue = append(a.secondInstQueue, cp)
		a.secondInstCond.Signal()
	}
	a.secondInstMu.Unlock()
}

func (a *App) runSecondInstanceWorker() {
	defer a.secondInstWG.Done()
	for {
		a.secondInstMu.Lock()
		for len(a.secondInstQueue) == 0 && !a.secondInstClosed {
			a.secondInstCond.Wait()
		}
		if len(a.secondInstQueue) == 0 && a.secondInstClosed {
			a.secondInstMu.Unlock()
			return
		}
		item := a.secondInstQueue[0]
		a.secondInstQueue[0] = options.SecondInstanceData{}
		a.secondInstQueue = a.secondInstQueue[1:]
		a.secondInstMu.Unlock()

		a.processSecondInstance(item)
	}
}

func (a *App) processSecondInstance(data options.SecondInstanceData) {
	var paths []string
	for _, arg := range data.Args {
		p := strings.TrimSpace(arg)
		if p == "" || strings.HasPrefix(p, "-") {
			continue
		}
		if !filepath.IsAbs(p) && strings.TrimSpace(data.WorkingDirectory) != "" {
			p = filepath.Join(data.WorkingDirectory, p)
		}
		if _, err := os.Stat(p); err == nil {
			paths = append(paths, p)
		}
	}
	if len(paths) > 0 {
		added, _ := a.AddPaths(paths)
		if len(added) > 0 {
			a.notify("已加入 USB 快传", fmt.Sprintf("已添加 %d 项，手机端可立即取用", len(added)))
		}
		return
	}
	a.ShowWindow()
}

// BeforeClose hides the window to the Windows system tray when MinimizeToTray is enabled and tray is active.
func (a *App) BeforeClose(ctx context.Context) bool {
	a.mu.RLock()
	minimize := a.cfg.MinimizeToTray
	quitting := a.quitting
	tray := a.tray
	a.mu.RUnlock()

	if minimize && !quitting && tray != nil && tray.Active() {
		runtime.WindowHide(ctx)
		return true
	}
	return false
}

// Shutdown cleanly tears down clipboard watcher, tray, HTTP server, hdc rport tunnel, and store file handles.
func (a *App) Shutdown(ctx context.Context) {
	shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	a.mu.Lock()
	a.shuttingDown = true
	startCancel := a.startupCancel
	startDone := a.startupDone
	tray := a.tray
	a.tray = nil
	a.mu.Unlock()

	if startCancel != nil {
		startCancel()
	}

	a.secondInstMu.Lock()
	a.secondInstClosed = true
	a.secondInstQueue = nil
	if a.secondInstCond != nil {
		a.secondInstCond.Broadcast()
	}
	a.secondInstMu.Unlock()

	if startDone != nil {
		select {
		case <-startDone:
		case <-time.After(1500 * time.Millisecond):
		}
		a.mu.Lock()
		if tray == nil && a.tray != nil {
			tray = a.tray
			a.tray = nil
		}
		a.mu.Unlock()
	}

	if a.clipWatcher != nil {
		a.clipWatcher.Stop()
	}
	if tray != nil {
		tray.Close()
	}
	if a.srv != nil {
		_ = a.srv.Shutdown(shutCtx)
	}
	if a.hdcMgr != nil {
		a.hdcMgr.Shutdown(shutCtx)
	}
	if a.storeMgr != nil {
		a.storeMgr.Close()
	}

	workerDone := make(chan struct{})
	go func() {
		a.secondInstWG.Wait()
		close(workerDone)
	}()
	select {
	case <-workerDone:
	case <-shutCtx.Done():
	}
}

// ShowWindow restores and brings the desktop window to the foreground.
func (a *App) ShowWindow() {
	a.mu.RLock()
	ctx := a.ctx
	a.mu.RUnlock()
	if ctx == nil {
		return
	}
	runtime.WindowUnminimise(ctx)
	runtime.WindowShow(ctx)
}

// QuitApp exits the entire background daemon and removes the tray icon cleanly.
func (a *App) QuitApp() {
	a.mu.Lock()
	a.quitting = true
	ctx := a.ctx
	a.mu.Unlock()
	if ctx != nil {
		runtime.Quit(ctx)
	}
}

// ToggleMiniModeFlip atomically flips mini mode state under winMu (used by system tray shortcut).
func (a *App) ToggleMiniModeFlip() bool {
	a.winMu.Lock()
	defer a.winMu.Unlock()

	a.mu.RLock()
	next := !a.miniMode
	a.mu.RUnlock()
	return a.toggleMiniModeLocked(next)
}

// ToggleMiniMode switches between the full editorial window and the right-edge docked mini shelf.
func (a *App) ToggleMiniMode(mini bool) bool {
	a.winMu.Lock()
	defer a.winMu.Unlock()
	return a.toggleMiniModeLocked(mini)
}

func (a *App) toggleMiniModeLocked(mini bool) bool {
	a.mu.Lock()
	a.miniMode = mini
	ctx := a.ctx
	a.mu.Unlock()

	if ctx != nil {
		if mini {
			runtime.WindowSetMinSize(ctx, 320, 440)
			runtime.WindowSetSize(ctx, 352, 600)
			runtime.WindowSetAlwaysOnTop(ctx, true)
			if x, y, ok := getMiniModeTargetOffset("USB 快传 · Kuaichuan"); ok {
				runtime.WindowSetPosition(ctx, x, y)
			} else if screens, err := runtime.ScreenGetAll(ctx); err == nil && len(screens) > 0 {
				target := screens[0]
				for _, sc := range screens {
					if sc.IsCurrent {
						target = sc
						break
					}
				}
				physW := target.PhysicalSize.Width
				physH := target.PhysicalSize.Height
				logW := target.Size.Width
				if physW <= 0 {
					physW = target.Width
				}
				if physH <= 0 {
					physH = target.Height
				}
				if logW <= 0 {
					logW = physW
				}
				dpi := 96
				if logW > 0 && physW > logW {
					dpi = int(math.Round(float64(physW) / float64(logW) * 96.0))
				}
				winW := int(math.Round(352 * float64(dpi) / 96.0))
				winH := int(math.Round(600 * float64(dpi) / 96.0))
				if physW > winW && physH > winH {
					x, y := computeMiniWindowOffset(physW, physH, winW, winH, dpi)
					runtime.WindowSetPosition(ctx, x, y)
				}
			}
		} else {
			runtime.WindowSetAlwaysOnTop(ctx, false)
			runtime.WindowSetMinSize(ctx, 840, 580)
			runtime.WindowSetSize(ctx, 1080, 740)
			runtime.WindowCenter(ctx)
		}
		a.emitDesktop(DesktopEvent{Type: "mini_mode", MiniMode: &mini})
	}
	return mini
}

func computeMiniWindowOffset(workW, workH, winW, winH, dpi int) (int, int) {
	if dpi <= 0 {
		dpi = 96
	}
	scale := float64(dpi) / 96.0
	if winW <= 0 {
		winW = int(math.Round(352 * scale))
	}
	if winH <= 0 {
		winH = int(math.Round(600 * scale))
	}
	margin := int(math.Round(16 * scale))
	minY := int(math.Round(24 * scale))

	x := workW - winW - margin
	if x < 0 {
		x = 0
	}
	y := (workH - winH) / 2
	if y < minY {
		y = minY
	}
	if workH > winH && y+winH > workH {
		y = workH - winH
	}
	return x, y
}

// MediaHandler serves /media/<id>, /fonts/*, and /app-icon.png directly inside Wails without any network request.
func (a *App) MediaHandler() http.Handler {
	var fontSrv http.Handler
	if a.fontsFS != nil {
		fontSrv = http.StripPrefix("/fonts/", http.FileServer(http.FS(a.fontsFS)))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/app-icon.png" && len(a.trayIconPNG) > 0 {
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Cache-Control", "public, max-age=604800")
			_, _ = w.Write(a.trayIconPNG)
			return
		}
		if r.URL.Path == "/qr.png" {
			st := a.hdcMgr.Status()
			phoneURL := st.PhoneURL
			if phoneURL == "" {
				phoneURL = fmt.Sprintf("http://127.0.0.1:%d", a.srv.Port())
			}
			if requested := strings.TrimSpace(r.URL.Query().Get("url")); requested != "" {
				for _, ep := range st.PhoneURLs {
					if ep.URL == requested {
						phoneURL = requested
						break
					}
				}
			}
			qrPayload := phoneURL
			if !isLoopbackURL(phoneURL) {
				a.mu.RLock()
				secret := a.cfg.AuthSecret
				a.mu.RUnlock()
				if u, err := url.Parse(phoneURL); err == nil {
					q := u.Query()
					q.Set("k", config.DeriveQRToken(secret))
					u.RawQuery = q.Encode()
					qrPayload = u.String()
				}
			}
			qr, err := qrcode.New(qrPayload, qrcode.Medium)
			if err != nil {
				http.Error(w, "qr error", http.StatusInternalServerError)
				return
			}
			qr.BackgroundColor = color.RGBA{R: 250, G: 249, B: 245, A: 255}
			qr.ForegroundColor = color.RGBA{R: 31, G: 30, B: 29, A: 255}
			pngBytes, err := qr.PNG(240)
			if err != nil {
				http.Error(w, "qr encode error", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write(pngBytes)
			return
		}
		if fontSrv != nil && strings.HasPrefix(r.URL.Path, "/fonts/") {
			w.Header().Set("Cache-Control", "public, max-age=604800")
			fontSrv.ServeHTTP(w, r)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/media/") {
			http.NotFound(w, r)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/media/")
		it, ok := a.storeMgr.GetItem(id)
		if !ok || it.LocalPath == "" || it.Kind == store.KindFolder {
			http.NotFound(w, r)
			return
		}
		f, err := os.Open(it.LocalPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self' data:; media-src 'self'; sandbox")
		if it.MimeType != "" {
			w.Header().Set("Content-Type", it.MimeType)
		}
		http.ServeContent(w, r, it.Name, fi.ModTime(), f)
	})
}

// GetState returns the current snapshot for the desktop UI.
func (a *App) GetState() StateSnapshot {
	a.mu.RLock()
	cfg := a.cfg
	srvErr := a.serverError
	mini := a.miniMode
	a.mu.RUnlock()
	items, itemsVer := a.storeMgr.ItemsWithVersion()
	return StateSnapshot{
		Version:      config.AppVersion,
		USB:          a.hdcMgr.Status(),
		Items:        items,
		ItemsVersion: itemsVer,
		Uploads:      a.storeMgr.Uploads(),
		Config:       cfg,
		PairCode:     config.DerivePairCode(cfg.AuthSecret),
		MiniMode:     mini,
		Integrations: SystemIntegrations{
			SendTo:    IsSendToInstalled(),
			AutoStart: IsAutoStartEnabled(),
		},
		ServerError: srvErr,
	}
}

// GetPairCode returns the current 6-digit pairing code for manual USB-Net access.
func (a *App) GetPairCode() string {
	a.mu.RLock()
	secret := a.cfg.AuthSecret
	a.mu.RUnlock()
	return config.DerivePairCode(secret)
}

// ResetAuthSecret rotates the USB-Net access key, persists it, disconnects paired USB-Net sessions, and returns the new 6-digit code.
func (a *App) ResetAuthSecret() (string, error) {
	a.cfgSaveMu.Lock()
	defer a.cfgSaveMu.Unlock()

	a.mu.RLock()
	next := a.cfg
	cfgPath := a.cfgPath
	a.mu.RUnlock()

	next.AuthSecret = config.GenerateAuthSecret()
	next = next.Normalize()
	if cfgPath != "" {
		if err := config.Save(cfgPath, next); err != nil {
			return "", err
		}
	}

	a.mu.Lock()
	a.cfg = next
	a.mu.Unlock()

	if a.srv != nil {
		a.srv.RotateAuthSecret(next.AuthSecret)
	}
	return config.DerivePairCode(next.AuthSecret), nil
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// PickFiles opens a native multi-file chooser dialog and adds selected files to the relay.
func (a *App) PickFiles() ([]store.Item, error) {
	a.mu.RLock()
	ctx := a.ctx
	a.mu.RUnlock()
	paths, err := runtime.OpenMultipleFilesDialog(ctx, runtime.OpenDialogOptions{
		Title: "选择要传给手机的文件",
	})
	if err != nil || len(paths) == 0 {
		return nil, err
	}
	return a.AddPaths(paths)
}

// PickFolder opens a native folder chooser dialog and adds the folder as a streaming ZIP item.
func (a *App) PickFolder() (*store.Item, error) {
	a.mu.RLock()
	ctx := a.ctx
	a.mu.RUnlock()
	dir, err := runtime.OpenDirectoryDialog(ctx, runtime.OpenDialogOptions{
		Title: "选择要传给手机的文件夹",
	})
	if err != nil || dir == "" {
		return nil, err
	}
	it, err := a.storeMgr.AddLocalPath(dir, store.DirPCToPhone)
	if err != nil {
		return nil, err
	}
	return &it, nil
}

// AddPaths registers dropped or selected PC file/folder paths for phone download.
func (a *App) AddPaths(paths []string) ([]store.Item, error) {
	var added []store.Item
	for _, p := range paths {
		it, err := a.storeMgr.AddLocalPath(p, store.DirPCToPhone)
		if err == nil {
			added = append(added, it)
		}
	}
	return added, nil
}

// SendText adds a text snippet from PC to phone.
func (a *App) SendText(text string) (*store.Item, error) {
	it, err := a.storeMgr.AddText(text, store.DirPCToPhone)
	if err != nil {
		return nil, err
	}
	return &it, nil
}

// SendClipboardImage decodes a pasted image (data URL or raw base64) and stores it for phone download.
func (a *App) SendClipboardImage(filename, mimeType, base64Data string) (*store.Item, error) {
	if idx := strings.Index(base64Data, ","); idx >= 0 {
		base64Data = base64Data[idx+1:]
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(base64Data))
	if err != nil {
		return nil, err
	}
	it, err := a.storeMgr.AddImageBytes(filename, mimeType, data, store.DirPCToPhone)
	if err != nil {
		return nil, err
	}
	return &it, nil
}

// PasteClipboardNow reads the current Windows clipboard (files, screenshot image, or text) and relays it immediately.
func (a *App) PasteClipboardNow() (string, error) {
	payload, err := a.clipWatcher.ReadCurrent()
	if err != nil {
		return "", err
	}
	return a.applyClipboardPayload(payload)
}

// PasteClipboardFilesIfAny relays CF_HDROP files copied in Explorer if any are present, returning "" when clipboard holds no files.
func (a *App) PasteClipboardFilesIfAny() (string, error) {
	if a.clipWatcher == nil {
		return "", nil
	}
	paths, err := a.clipWatcher.ReadFilesOnly()
	if err != nil {
		return "", err
	}
	if len(paths) == 0 {
		return "", nil
	}
	added, addErr := a.AddPaths(paths)
	if addErr != nil || len(added) == 0 {
		return "", errors.New("添加剪贴板文件失败")
	}
	return fmt.Sprintf("已从剪贴板添加 %d 个文件", len(added)), nil
}

// CopyText copies text to the Windows clipboard via the native watcher without falling back to Wails' buggy UTF-16 call.
func (a *App) CopyText(text string) error {
	if a.clipWatcher == nil {
		return errors.New("剪贴板暂不可用")
	}
	return a.clipWatcher.WriteText(text)
}

// CopyItem copies any relay item (text, image, file, or folder) directly onto the Windows clipboard so
// the user can Ctrl+V straight into Explorer, WeChat, QQ, Word, WPS, or browsers.
func (a *App) CopyItem(id string) (string, error) {
	it, ok := a.storeMgr.GetItem(id)
	if !ok {
		return "", errors.New("记录不存在")
	}
	switch it.Kind {
	case store.KindText:
		if err := a.CopyText(it.Text); err != nil {
			return "", err
		}
		return "已复制文字，可直接 Ctrl+V 粘贴", nil
	case store.KindImage:
		if it.LocalPath == "" {
			return "", errors.New("未找到本地图片路径")
		}
		if err := a.clipWatcher.WriteImageFile(it.LocalPath); err != nil {
			return "", err
		}
		return "已复制图片，可直接 Ctrl+V 粘贴到微信、文档或文件夹", nil
	default:
		if it.LocalPath == "" {
			return "", errors.New("未找到本地文件路径")
		}
		if err := a.clipWatcher.WriteFiles([]string{it.LocalPath}); err != nil {
			return "", err
		}
		if it.Kind == store.KindFolder {
			return "已复制文件夹，可直接 Ctrl+V 粘贴", nil
		}
		return "已复制文件，可直接 Ctrl+V 粘贴到微信或文件夹", nil
	}
}

// MarkItemPicked marks an item as picked up.
func (a *App) MarkItemPicked(id string) bool {
	_, ok := a.storeMgr.MarkPicked(id)
	return ok
}

// DeleteItem removes an item from the relay list (never deleting external PC source files).
func (a *App) DeleteItem(id string, deleteReceived bool) bool {
	return a.storeMgr.DeleteItem(id, deleteReceived)
}

// ClearHistory clears all items in the relay list without deleting files on disk.
func (a *App) ClearHistory() bool {
	a.storeMgr.ClearItems()
	return true
}

// OpenReceiveDir opens the current PC receive folder in Windows Explorer.
func (a *App) OpenReceiveDir() error {
	return openFolderInExplorer(a.storeMgr.ReceiveDir())
}

// RevealItem opens Windows Explorer with the item's local file or folder highlighted.
func (a *App) RevealItem(id string) error {
	it, ok := a.storeMgr.GetItem(id)
	if !ok || it.LocalPath == "" {
		return errors.New("未找到本地文件路径")
	}
	return revealFileInExplorer(it.LocalPath)
}

// OpenItem opens a file or folder directly using its default Windows application.
func (a *App) OpenItem(id string) error {
	it, ok := a.storeMgr.GetItem(id)
	if !ok || it.LocalPath == "" {
		return errors.New("未找到本地文件路径")
	}
	return openFileWithDefaultApp(it.LocalPath)
}

// OpenURL opens a validated http/https URL in the user's default browser.
func (a *App) OpenURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("仅支持打开 http 或 https 链接")
	}
	return openExternalURL(u.String())
}

// ReconnectUSB triggers an immediate USB & channel health check.
func (a *App) ReconnectUSB() bool {
	a.hdcMgr.Reconnect()
	return true
}

// OpenOnPhone launches the live Kuaichuan web URL directly in the browser on connected ADB / HDC phones.
func (a *App) OpenOnPhone() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	n, err := a.hdcMgr.OpenURLOnPhones(ctx)
	if err != nil {
		return "", err
	}
	if n == 1 {
		return "已在手机端自动打开快传网页", nil
	}
	return fmt.Sprintf("已在 %d 台手机上自动打开快传网页", n), nil
}

// ChooseReceiveDir opens a directory picker to change where phone uploads are saved.
func (a *App) ChooseReceiveDir() (string, error) {
	a.mu.RLock()
	curr := a.cfg.ReceiveDir
	ctx := a.ctx
	a.mu.RUnlock()

	dir, err := runtime.OpenDirectoryDialog(ctx, runtime.OpenDialogOptions{
		Title:            "选择接收手机文件的默认文件夹",
		DefaultDirectory: curr,
	})
	if err != nil || dir == "" {
		return "", err
	}

	a.cfgSaveMu.Lock()
	defer a.cfgSaveMu.Unlock()

	if err := config.EnsureReceiveDir(dir); err != nil {
		return "", err
	}
	a.mu.RLock()
	next := a.cfg
	cfgPath := a.cfgPath
	a.mu.RUnlock()
	next.ReceiveDir = dir
	next = next.Normalize()

	if cfgPath != "" {
		if err := config.Save(cfgPath, next); err != nil {
			return "", err
		}
	}
	if err := a.storeMgr.SetReceiveDir(dir); err != nil {
		return "", err
	}

	a.mu.Lock()
	a.cfg = next
	if strings.HasPrefix(a.serverError, "原接收目录") {
		a.serverError = ""
	}
	a.mu.Unlock()
	return dir, nil
}

// ResetReceiveDir restores the default receive folder (C:\Users\<user>\Downloads\Kuaichuan).
func (a *App) ResetReceiveDir() (string, error) {
	a.cfgSaveMu.Lock()
	defer a.cfgSaveMu.Unlock()

	dir := config.Default().ReceiveDir
	if err := config.EnsureReceiveDir(dir); err != nil {
		return "", err
	}

	a.mu.RLock()
	next := a.cfg
	cfgPath := a.cfgPath
	a.mu.RUnlock()
	next.ReceiveDir = dir
	next = next.Normalize()

	if cfgPath != "" {
		if err := config.Save(cfgPath, next); err != nil {
			return "", err
		}
	}
	if err := a.storeMgr.SetReceiveDir(dir); err != nil {
		return "", err
	}

	a.mu.Lock()
	a.cfg = next
	if strings.HasPrefix(a.serverError, "原接收目录") {
		a.serverError = ""
	}
	a.mu.Unlock()
	return dir, nil
}

// ResetAllSettings restores all preferences, port (auto), receive directory (default C-drive Downloads),
// and custom tool paths back to clean factory defaults and applies them immediately without restart.
func (a *App) ResetAllSettings() (config.Config, error) {
	a.cfgSaveMu.Lock()
	defer a.cfgSaveMu.Unlock()

	a.mu.RLock()
	prev := a.cfg
	cfgPath := a.cfgPath
	a.mu.RUnlock()

	def := config.Default().Normalize()
	if err := config.EnsureReceiveDir(def.ReceiveDir); err != nil {
		return prev, err
	}
	if cfgPath != "" {
		if err := config.Save(cfgPath, def); err != nil {
			return prev, err
		}
	}
	if err := a.storeMgr.SetReceiveDir(def.ReceiveDir); err != nil {
		return prev, err
	}

	a.mu.Lock()
	a.cfg = def
	a.mu.Unlock()

	if a.clipWatcher != nil {
		a.clipWatcher.SetEnabled(def.AutoSyncPCClipboard)
	}
	a.hdcMgr.SetAllowWirelessDebug(def.AllowWirelessDebug)
	if a.srv != nil {
		a.srv.RotateAuthSecret(def.AuthSecret)
		actualPort, shifted, err := a.srv.Restart(def.Port)
		if err != nil {
			a.mu.Lock()
			a.serverError = fmt.Sprintf("本地传输服务启动失败：%v（可在偏好设置中更换端口）", err)
			a.mu.Unlock()
			return def, err
		}
		a.mu.Lock()
		a.serverError = ""
		a.mu.Unlock()
		a.hdcMgr.Configure(actualPort, config.DefaultPort, shifted, def.HDCPath, def.ADBPath)
	} else {
		a.hdcMgr.SetToolPaths(def.HDCPath, def.ADBPath)
	}
	return def, nil
}

// UpdateConfig persists port (0 = auto) and custom hdc.exe / adb.exe paths, applying changes immediately.
func (a *App) UpdateConfig(port int, hdcPath, adbPath string) (config.Config, error) {
	a.cfgSaveMu.Lock()
	defer a.cfgSaveMu.Unlock()

	a.mu.RLock()
	prev := a.cfg
	cfgPath := a.cfgPath
	a.mu.RUnlock()

	if port != config.AutoPort && config.IsReservedPort(port) {
		return prev, fmt.Errorf("端口 %d 为 ADB / HDC 系统保留端口，请换用其他端口", port)
	}

	next := prev
	next.Port = port
	next.HDCPath = hdcPath
	next.ADBPath = adbPath
	next = next.Normalize()

	if cfgPath != "" {
		if err := config.Save(cfgPath, next); err != nil {
			return prev, err
		}
	}

	a.mu.Lock()
	a.cfg = next
	a.mu.Unlock()

	if a.srv != nil {
		actualPort, shifted, err := a.srv.Restart(next.Port)
		if err != nil {
			a.mu.Lock()
			a.serverError = fmt.Sprintf("本地传输服务启动失败：%v（可在偏好设置中更换端口）", err)
			a.mu.Unlock()
			return next, err
		}
		a.mu.Lock()
		a.serverError = ""
		a.mu.Unlock()
		prefPhonePort := next.Port
		if prefPhonePort == config.AutoPort {
			prefPhonePort = config.DefaultPort
		}
		a.hdcMgr.Configure(actualPort, prefPhonePort, shifted, next.HDCPath, next.ADBPath)
	} else {
		a.hdcMgr.SetToolPaths(next.HDCPath, next.ADBPath)
	}
	return next, nil
}

// UpdatePreferences persists frictionless automation preferences before mutating the live clipboard watcher.
func (a *App) UpdatePreferences(autoCopyFromPhone, autoSyncPCClipboard, minimizeToTray, notifyOnReceive, allowWirelessDebug bool) (config.Config, error) {
	a.cfgSaveMu.Lock()
	defer a.cfgSaveMu.Unlock()

	a.mu.RLock()
	prev := a.cfg
	cfgPath := a.cfgPath
	a.mu.RUnlock()

	next := prev
	next.AutoCopyFromPhone = autoCopyFromPhone
	next.AutoSyncPCClipboard = autoSyncPCClipboard
	next.MinimizeToTray = minimizeToTray
	next.NotifyOnReceive = notifyOnReceive
	next.AllowWirelessDebug = allowWirelessDebug
	next = next.Normalize()

	// Persist first so a failed disk save can never leave the clipboard watcher silently enabled while the UI reverts to OFF.
	if cfgPath != "" {
		if err := config.Save(cfgPath, next); err != nil {
			return prev, err
		}
	}

	a.mu.Lock()
	a.cfg = next
	a.mu.Unlock()

	if a.clipWatcher != nil {
		a.clipWatcher.SetEnabled(next.AutoSyncPCClipboard)
	}
	if a.hdcMgr != nil {
		a.hdcMgr.SetAllowWirelessDebug(next.AllowWirelessDebug)
	}
	return next, nil
}

// GetSystemIntegrations queries current SendTo and AutoStart registration status.
func (a *App) GetSystemIntegrations() SystemIntegrations {
	return SystemIntegrations{
		SendTo:    IsSendToInstalled(),
		AutoStart: IsAutoStartEnabled(),
	}
}

// ToggleSendToIntegration installs or removes the Windows "发送到 -> USB 快传" shortcut.
func (a *App) ToggleSendToIntegration(enable bool) (SystemIntegrations, error) {
	err := SetSendToEnabled(enable)
	return a.GetSystemIntegrations(), err
}

// ToggleAutoStartIntegration enables or disables HKCU autostart in tray mode.
func (a *App) ToggleAutoStartIntegration(enable bool) (SystemIntegrations, error) {
	err := SetAutoStartEnabled(enable)
	return a.GetSystemIntegrations(), err
}

func (a *App) handleClipboardPayload(p clipboard.Payload) {
	_, _ = a.applyClipboardPayload(p)
}

func (a *App) applyClipboardPayload(p clipboard.Payload) (string, error) {
	switch p.Kind {
	case clipboard.KindFiles:
		added, err := a.AddPaths(p.Paths)
		if err != nil || len(added) == 0 {
			return "", errors.New("添加剪贴板文件失败")
		}
		return fmt.Sprintf("已从剪贴板添加 %d 个文件", len(added)), nil
	case clipboard.KindImage:
		if _, err := a.storeMgr.AddImageBytes("clipboard.png", "image/png", p.PNG, store.DirPCToPhone); err != nil {
			return "", err
		}
		return "已从剪贴板添加截图", nil
	case clipboard.KindText:
		if _, err := a.storeMgr.AddText(p.Text, store.DirPCToPhone); err != nil {
			return "", err
		}
		return "已从剪贴板发送文字", nil
	default:
		return "", errors.New("剪贴板内容为空")
	}
}

func (a *App) handleUSBChange(st hdc.Status) {
	if tray := a.getTray(); tray != nil {
		tip := "USB 快传 · 等待手机 USB 连接"
		switch st.State {
		case hdc.StateConnected:
			eng := engineDisplayLabel(st.Engine)
			if st.OSVersion != "" {
				tip = fmt.Sprintf("USB 快传 · 已连接 [%s] %s", eng, st.OSVersion)
			} else {
				tip = fmt.Sprintf("USB 快传 · %s 已连接", eng)
			}
		case hdc.StateUnauthorized:
			tip = "USB 快传 · 请在手机上允许 USB 调试"
		case hdc.StateNeedsSetup:
			if st.Engine == "ios_usb" {
				tip = "USB 快传 · 检测到 iPhone，请开启个人热点"
			} else if st.PhoneUSBName != "" {
				tip = fmt.Sprintf("USB 快传 · %s 已插线，待开启 USB 调试", st.PhoneUSBName)
			} else {
				tip = "USB 快传 · 手机已插线，待开启 USB 调试"
			}
		case hdc.StateConnecting:
			tip = "USB 快传 · 正在建立 USB 通道"
		}
		tray.SetTooltip(tip)
	}
	a.emitDesktop(DesktopEvent{Type: "usb_status", USB: &st})
	if a.srv != nil {
		a.srv.BroadcastEvent("usb_status", server.PublicUSBStatus(st))
	}
}

func engineDisplayLabel(engine string) string {
	switch engine {
	case "ios_usb":
		return "iPhone USB"
	case "usb_net":
		return "USB 网卡"
	case "hdc":
		return "HDC"
	case "adb":
		return "ADB"
	case "hdc+adb":
		return "HDC+ADB"
	case "multi":
		return "多设备"
	default:
		return "USB"
	}
}

func (a *App) handleStoreEvent(evt store.Event) {
	a.emitDesktop(DesktopEvent{
		Type:    evt.Type,
		Version: evt.Version,
		Item:    evt.Item,
		ItemID:  evt.ItemID,
		Upload:  evt.Upload,
	})
	if a.srv != nil {
		switch evt.Type {
		case "item_added":
			if evt.Item != nil {
				pub := evt.Item.PublicCopy()
				a.srv.BroadcastVersionedEvent("item_added", pub, evt.Version)
			}
		case "item_updated":
			if evt.Item != nil {
				pub := evt.Item.PublicCopy()
				a.srv.BroadcastVersionedEvent("item_updated", pub, evt.Version)
			}
		case "item_deleted":
			a.srv.BroadcastVersionedEvent("item_deleted", map[string]string{"itemId": evt.ItemID}, evt.Version)
		case "items_cleared":
			a.srv.BroadcastVersionedEvent("items_cleared", map[string]bool{"ok": true}, evt.Version)
		case "upload_progress":
			if evt.Upload != nil {
				a.srv.BroadcastEvent("upload_progress", evt.Upload)
			}
		}
	}

	if evt.Type == "item_added" && evt.Item != nil && evt.Item.Direction == store.DirPhoneToPC {
		a.mu.RLock()
		cfg := a.cfg
		a.mu.RUnlock()

		if evt.Item.Kind == store.KindText && cfg.AutoCopyFromPhone {
			copyErr := a.CopyText(evt.Item.Text)
			if cfg.NotifyOnReceive {
				if copyErr == nil {
					a.notify("收到手机文字（已写入剪贴板）", evt.Item.Name)
				} else {
					a.notify("收到手机文字（请在窗口内点复制）", evt.Item.Name)
				}
			}
		} else if cfg.NotifyOnReceive {
			a.notify("收到来自手机的文件", evt.Item.Name)
		}
	}
}

func (a *App) notify(title, body string) {
	SendToast(title, body, func() {
		if tray := a.getTray(); tray != nil {
			tray.ShowBalloon(title, body)
		}
	})
}

func (a *App) emitDesktop(evt DesktopEvent) {
	a.mu.RLock()
	ctx := a.ctx
	a.mu.RUnlock()
	if ctx != nil {
		runtime.EventsEmit(ctx, "kuaichuan:event", evt)
	}
}
