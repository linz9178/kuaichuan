package desktop

import (
	"context"
	"encoding/base64"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/linz9178/kuaichuan/internal/config"
	"github.com/linz9178/kuaichuan/internal/hdc"
	"github.com/linz9178/kuaichuan/internal/server"
	"github.com/linz9178/kuaichuan/internal/store"
	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// StateSnapshot holds the full state loaded by the desktop WebView on startup.
type StateSnapshot struct {
	USB         hdc.Status             `json:"usb"`
	Items       []store.Item           `json:"items"`
	Uploads     []store.UploadProgress `json:"uploads"`
	Config      config.Config          `json:"config"`
	ServerError string                 `json:"serverError,omitempty"`
}

// DesktopEvent is pushed to the Wails WebView via runtime.EventsEmit.
type DesktopEvent struct {
	Type   string                `json:"type"`
	USB    *hdc.Status           `json:"usb,omitempty"`
	Item   *store.Item           `json:"item,omitempty"`
	ItemID string                `json:"itemId,omitempty"`
	Upload *store.UploadProgress `json:"upload,omitempty"`
}

// App binds backend capabilities into the Wails v2 desktop window.
type App struct {
	mu          sync.RWMutex
	ctx         context.Context
	cfg         config.Config
	cfgPath     string
	hdcMgr      *hdc.Manager
	storeMgr    *store.Store
	srv         *server.Server
	serverError string
}

// NewApp wires config, store, hdc watchdog, and the loopback transfer server.
func NewApp(cfg config.Config, cfgPath string, mobileFS fs.FS) (*App, error) {
	app := &App{
		cfg:     cfg.Normalize(),
		cfgPath: cfgPath,
	}

	st, err := store.NewStore(app.cfg.ReceiveDir, func(evt store.Event) {
		app.handleStoreEvent(evt)
	})
	if err != nil {
		return nil, err
	}
	app.storeMgr = st

	app.hdcMgr = hdc.NewManager(app.cfg.Port, app.cfg.HDCPath, func(st hdc.Status) {
		app.handleUSBChange(st)
	})
	app.srv = server.New(app.cfg.Port, app.cfg.ChunkSizeMB, app.storeMgr, app.hdcMgr, mobileFS)
	return app, nil
}

// Startup starts the loopback USB server, hdc watchdog, and native file-drop handler.
func (a *App) Startup(ctx context.Context) {
	a.mu.Lock()
	a.ctx = ctx
	a.mu.Unlock()

	if err := a.srv.Start(); err != nil {
		a.mu.Lock()
		a.serverError = err.Error()
		a.mu.Unlock()
	}

	a.hdcMgr.Start(ctx)

	runtime.OnFileDrop(ctx, func(x, y int, paths []string) {
		if len(paths) > 0 {
			_, _ = a.AddPaths(paths)
		}
	})
}

// Shutdown cleanly tears down the HTTP server, hdc rport tunnel, and store file handles.
func (a *App) Shutdown(ctx context.Context) {
	shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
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

// MediaHandler serves /media/<id> thumbnails directly inside Wails without any network request.
func (a *App) MediaHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	a.mu.RUnlock()
	return StateSnapshot{
		USB:         a.hdcMgr.Status(),
		Items:       a.storeMgr.Items(),
		Uploads:     a.storeMgr.Uploads(),
		Config:      cfg,
		ServerError: srvErr,
	}
}

// PickFiles opens a native multi-file chooser dialog and adds selected files to the relay.
func (a *App) PickFiles() ([]store.Item, error) {
	paths, err := runtime.OpenMultipleFilesDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "选择要传给手机的文件",
	})
	if err != nil || len(paths) == 0 {
		return nil, err
	}
	return a.AddPaths(paths)
}

// PickFolder opens a native folder chooser dialog and adds the folder as a streaming ZIP item.
func (a *App) PickFolder() (*store.Item, error) {
	dir, err := runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{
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

// CopyText copies text to the Windows clipboard.
func (a *App) CopyText(text string) error {
	return runtime.ClipboardSetText(a.ctx, text)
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

// ReconnectUSB triggers an immediate USB & rport health check.
func (a *App) ReconnectUSB() bool {
	a.hdcMgr.Reconnect()
	return true
}

// ChooseReceiveDir opens a directory picker to change where phone uploads are saved.
func (a *App) ChooseReceiveDir() (string, error) {
	a.mu.RLock()
	curr := a.cfg.ReceiveDir
	a.mu.RUnlock()

	dir, err := runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{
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
	cfgCopy := a.cfg
	cfgPath := a.cfgPath
	a.mu.Unlock()

	if cfgPath != "" {
		_ = config.Save(cfgPath, cfgCopy)
	}
	return dir, nil
}

// UpdateConfig persists port and custom hdc.exe path settings.
func (a *App) UpdateConfig(port int, hdcPath string) (config.Config, error) {
	a.mu.Lock()
	next := a.cfg
	next.Port = port
	next.HDCPath = hdcPath
	next = next.Normalize()
	a.cfg = next
	cfgPath := a.cfgPath
	a.mu.Unlock()

	if cfgPath != "" {
		if err := config.Save(cfgPath, next); err != nil {
			return next, err
		}
	}
	a.hdcMgr.SetHDCPath(next.HDCPath)
	return next, nil
}

func (a *App) handleUSBChange(st hdc.Status) {
	a.emitDesktop(DesktopEvent{Type: "usb_status", USB: &st})
	if a.srv != nil {
		a.srv.BroadcastEvent("usb_status", st)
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
}

func (a *App) emitDesktop(evt DesktopEvent) {
	a.mu.RLock()
	ctx := a.ctx
	a.mu.RUnlock()
	if ctx != nil {
		runtime.EventsEmit(ctx, "kuaichuan:event", evt)
	}
}
