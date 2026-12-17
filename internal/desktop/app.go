package desktop

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image/color"
	"io/fs"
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
	Uploads      []store.UploadProgress `json:"uploads"`
	Config       config.Config          `json:"config"`
	MiniMode     bool                   `json:"miniMode"`
	Integrations SystemIntegrations     `json:"integrations"`
	ServerError  string                 `json:"serverError,omitempty"`
}

// DesktopEvent is pushed to the Wails WebView via runtime.EventsEmit.
type DesktopEvent struct {
	Type     string                `json:"type"`
	USB      *hdc.Status           `json:"usb,omitempty"`
	Item     *store.Item           `json:"item,omitempty"`
	ItemID   string                `json:"itemId,omitempty"`
	Upload   *store.UploadProgress `json:"upload,omitempty"`
	MiniMode *bool                 `json:"miniMode,omitempty"`
}

// App binds backend capabilities into the Wails v2 desktop window.
type App struct {
	mu           sync.RWMutex
	ctx          context.Context
	cfg          config.Config
	cfgPath      string
	hdcMgr       *hdc.Manager
	storeMgr     *store.Store
	srv          *server.Server
	clipWatcher  *clipboard.Watcher
	tray         *Tray
	trayIconPNG  []byte
	fontsFS      fs.FS
	initialPaths []string
	miniMode     bool
	quitting     bool
	serverError  string
}

// NewApp wires config, store, hdc watchdog, clipboard watcher, and the loopback transfer server.
func NewApp(cfg config.Config, cfgPath string, mobileFS fs.FS, fontsFS fs.FS, trayIconPNG []byte, initialPaths []string) (*App, error) {
	app := &App{
		cfg:          cfg.Normalize(),
		cfgPath:      cfgPath,
		trayIconPNG:  trayIconPNG,
		fontsFS:      fontsFS,
		initialPaths: initialPaths,
	}

	st, err := store.NewStore(app.cfg.ReceiveDir, func(evt store.Event) {
		app.handleStoreEvent(evt)
	})
	if err != nil {
		// Never silently crash if a custom drive (e.g. unplugged removable drive) is temporarily missing;
		// fall back cleanly to the default C-drive Downloads\Kuaichuan folder and inform the user.
		fallbackDir := config.Default().ReceiveDir
		if fallbackDir != app.cfg.ReceiveDir {
			if stFallback, err2 := store.NewStore(fallbackDir, func(evt store.Event) {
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
	app.srv = server.New(app.cfg.Port, app.cfg.ChunkSizeMB, app.storeMgr, app.hdcMgr, mobileFS)
	if fontsFS != nil {
		app.srv.SetFontsFS(fontsFS)
	}
	app.clipWatcher = clipboard.NewWatcher(app.cfg.AutoSyncPCClipboard, func(p clipboard.Payload) {
		app.handleClipboardPayload(p)
	})
	return app, nil
}

// Startup starts the loopback USB server, hdc watchdog, clipboard watcher, tray icon, and file-drop handler.
func (a *App) Startup(ctx context.Context) {
	a.mu.Lock()
	a.ctx = ctx
	a.mu.Unlock()

	a.tray = NewTray(a.trayIconPNG, "USB 快传 · Kuaichuan", TrayCallbacks{
		OnShow: a.ShowWindow,
		OnToggleMini: func() {
			a.ShowWindow()
			a.mu.RLock()
			next := !a.miniMode
			a.mu.RUnlock()
			a.ToggleMiniMode(next)
		},
		OnOpenDir:   func() { _ = a.OpenReceiveDir() },
		OnReconnect: func() { a.ReconnectUSB() },
		OnQuit:      a.QuitApp,
	})

	if err := a.srv.Start(); err != nil {
		a.mu.Lock()
		a.serverError = fmt.Sprintf("本地传输服务启动失败：%v（可在偏好设置中更换端口）", err)
		a.mu.Unlock()
	} else {
		prefPhonePort := a.cfg.Port
		if prefPhonePort == config.AutoPort {
			prefPhonePort = config.DefaultPort
		}
		a.hdcMgr.SetPort(a.srv.Port(), prefPhonePort, a.srv.AutoAssigned())
	}

	a.hdcMgr.Start(ctx)
	a.clipWatcher.Start()

	runtime.OnFileDrop(ctx, func(x, y int, paths []string) {
		if len(paths) > 0 {
			_, _ = a.AddPaths(paths)
		}
	})

	if len(a.initialPaths) > 0 {
		added, _ := a.AddPaths(a.initialPaths)
		if len(added) > 0 {
			a.notify("已加入 USB 快传", fmt.Sprintf("已添加 %d 项，手机端可立即取用", len(added)))
		}
	}
}

// OnSecondInstance handles launching a second exe (e.g. via Windows Right-Click SendTo or double-click).
func (a *App) OnSecondInstance(data options.SecondInstanceData) {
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

// BeforeClose hides the window to the Windows system tray when MinimizeToTray is enabled.
func (a *App) BeforeClose(ctx context.Context) bool {
	a.mu.RLock()
	minimize := a.cfg.MinimizeToTray
	quitting := a.quitting
	a.mu.RUnlock()

	if minimize && !quitting {
		runtime.WindowHide(ctx)
		return true
	}
	return false
}

// Shutdown cleanly tears down clipboard watcher, tray, HTTP server, hdc rport tunnel, and store file handles.
func (a *App) Shutdown(ctx context.Context) {
	shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if a.clipWatcher != nil {
		a.clipWatcher.Stop()
	}
	if a.tray != nil {
		a.tray.Close()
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

// ToggleMiniMode switches between the full editorial window and the right-edge docked mini shelf.
func (a *App) ToggleMiniMode(mini bool) bool {
	a.mu.Lock()
	a.miniMode = mini
	ctx := a.ctx
	a.mu.Unlock()

	if ctx != nil {
		if mini {
			runtime.WindowSetMinSize(ctx, 320, 440)
			runtime.WindowSetSize(ctx, 352, 600)
			runtime.WindowSetAlwaysOnTop(ctx, true)
			if screens, err := runtime.ScreenGetAll(ctx); err == nil && len(screens) > 0 {
				target := screens[0]
				for _, sc := range screens {
					if sc.IsCurrent {
						target = sc
						break
					}
				}
				w := target.Size.Width
				h := target.Size.Height
				if w <= 0 {
					w = target.Width
				}
				if h <= 0 {
					h = target.Height
				}
				if w > 400 && h > 500 {
					x := w - 352 - 16
					y := (h - 600) / 2
					if y < 24 {
						y = 24
					}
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
			qr, err := qrcode.New(phoneURL, qrcode.Medium)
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
	return StateSnapshot{
		Version:  config.AppVersion,
		USB:      a.hdcMgr.Status(),
		Items:    a.storeMgr.Items(),
		Uploads:  a.storeMgr.Uploads(),
		Config:   cfg,
		MiniMode: mini,
		Integrations: SystemIntegrations{
			SendTo:    IsSendToInstalled(),
			AutoStart: IsAutoStartEnabled(),
		},
		ServerError: srvErr,
	}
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

// CopyText copies text to the Windows clipboard without triggering a clipboard echo back to the phone.
func (a *App) CopyText(text string) error {
	if a.clipWatcher != nil {
		if err := a.clipWatcher.WriteText(text); err == nil {
			return nil
		}
		a.clipWatcher.MarkSelfText(text)
	}
	a.mu.RLock()
	ctx := a.ctx
	a.mu.RUnlock()
	if ctx == nil {
		return errors.New("剪贴板暂不可用")
	}
	return runtime.ClipboardSetText(ctx, text)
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
	if err := a.storeMgr.SetReceiveDir(dir); err != nil {
		return "", err
	}

	a.mu.Lock()
	a.cfg.ReceiveDir = dir
	if strings.HasPrefix(a.serverError, "原接收目录") {
		a.serverError = ""
	}
	cfgCopy := a.cfg
	cfgPath := a.cfgPath
	a.mu.Unlock()

	if cfgPath != "" {
		_ = config.Save(cfgPath, cfgCopy)
	}
	return dir, nil
}

// ResetReceiveDir restores the default receive folder (C:\Users\<user>\Downloads\Kuaichuan).
func (a *App) ResetReceiveDir() (string, error) {
	dir := config.Default().ReceiveDir
	if err := a.storeMgr.SetReceiveDir(dir); err != nil {
		return "", err
	}
	a.mu.Lock()
	a.cfg.ReceiveDir = dir
	if strings.HasPrefix(a.serverError, "原接收目录") {
		a.serverError = ""
	}
	cfgCopy := a.cfg
	cfgPath := a.cfgPath
	a.mu.Unlock()

	if cfgPath != "" {
		_ = config.Save(cfgPath, cfgCopy)
	}
	return dir, nil
}

// ResetAllSettings restores all preferences, port (auto), receive directory (default C-drive Downloads),
// and custom tool paths back to clean factory defaults and applies them immediately without restart.
func (a *App) ResetAllSettings() (config.Config, error) {
	def := config.Default().Normalize()
	if err := a.storeMgr.SetReceiveDir(def.ReceiveDir); err != nil {
		return def, err
	}

	a.mu.Lock()
	a.cfg = def
	cfgPath := a.cfgPath
	a.mu.Unlock()

	if cfgPath != "" {
		if err := config.Save(cfgPath, def); err != nil {
			return def, err
		}
	}
	if a.clipWatcher != nil {
		a.clipWatcher.SetEnabled(def.AutoSyncPCClipboard)
	}
	if a.srv != nil {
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
	a.mu.Lock()
	next := a.cfg
	next.Port = port
	next.HDCPath = hdcPath
	next.ADBPath = adbPath
	next = next.Normalize()
	a.cfg = next
	cfgPath := a.cfgPath
	a.mu.Unlock()

	if cfgPath != "" {
		if err := config.Save(cfgPath, next); err != nil {
			return next, err
		}
	}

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

// UpdatePreferences persists frictionless automation preferences and updates the live clipboard watcher.
func (a *App) UpdatePreferences(autoCopyFromPhone, autoSyncPCClipboard, minimizeToTray, notifyOnReceive bool) (config.Config, error) {
	a.mu.Lock()
	next := a.cfg
	next.AutoCopyFromPhone = autoCopyFromPhone
	next.AutoSyncPCClipboard = autoSyncPCClipboard
	next.MinimizeToTray = minimizeToTray
	next.NotifyOnReceive = notifyOnReceive
	next = next.Normalize()
	a.cfg = next
	cfgPath := a.cfgPath
	a.mu.Unlock()

	if a.clipWatcher != nil {
		a.clipWatcher.SetEnabled(next.AutoSyncPCClipboard)
	}
	if cfgPath != "" {
		if err := config.Save(cfgPath, next); err != nil {
			return next, err
		}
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
	if a.srv != nil {
		a.srv.SyncUSBNetIPs(st.USBNetIPs)
	}
	if a.tray != nil {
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
		a.tray.SetTooltip(tip)
	}
	a.emitDesktop(DesktopEvent{Type: "usb_status", USB: &st})
	if a.srv != nil {
		a.srv.BroadcastEvent("usb_status", st)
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
		Type:   evt.Type,
		Item:   evt.Item,
		ItemID: evt.ItemID,
		Upload: evt.Upload,
	})
	if a.srv != nil {
		switch evt.Type {
		case "item_added":
			if evt.Item != nil {
				pub := evt.Item.PublicCopy()
				a.srv.BroadcastEvent("item_added", pub)
			}
		case "item_updated":
			if evt.Item != nil {
				pub := evt.Item.PublicCopy()
				a.srv.BroadcastEvent("item_updated", pub)
			}
		case "item_deleted":
			a.srv.BroadcastEvent("item_deleted", map[string]string{"itemId": evt.ItemID})
		case "items_cleared":
			a.srv.BroadcastEvent("items_cleared", map[string]bool{"ok": true})
		case "upload_progress":
			if evt.Upload != nil {
				a.srv.BroadcastEvent("upload_progress", evt.Upload)
			}
		}
	}

	if evt.Type == "item_added" && evt.Item != nil && evt.Item.Direction == store.DirPhoneToPC {
		a.mu.RLock()
		cfg := a.cfg
		ctx := a.ctx
		a.mu.RUnlock()

		if evt.Item.Kind == store.KindText && cfg.AutoCopyFromPhone {
			if a.clipWatcher != nil {
				if err := a.clipWatcher.WriteText(evt.Item.Text); err != nil && ctx != nil {
					a.clipWatcher.MarkSelfText(evt.Item.Text)
					_ = runtime.ClipboardSetText(ctx, evt.Item.Text)
				}
			} else if ctx != nil {
				_ = runtime.ClipboardSetText(ctx, evt.Item.Text)
			}
			if cfg.NotifyOnReceive {
				a.notify("收到手机文字（已写入剪贴板）", evt.Item.Name)
			}
		} else if cfg.NotifyOnReceive {
			a.notify("收到来自手机的文件", evt.Item.Name)
		}
	}
}

func (a *App) notify(title, body string) {
	SendToast(title, body, func() {
		if a.tray != nil {
			a.tray.ShowBalloon(title, body)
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
