package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/linz9178/kuaichuan/internal/config"
	"github.com/linz9178/kuaichuan/internal/hdc"
	"github.com/linz9178/kuaichuan/internal/store"
)

const (
	maxTextBodyBytes  = 1 * 1024 * 1024
	maxChunkBodyBytes = 16 * 1024 * 1024
)

// USBProvider supplies the latest USB status for API snapshots.
type USBProvider interface {
	Status() hdc.Status
}

// StateConfig describes non-sensitive runtime settings exposed to clients.
type StateConfig struct {
	ReceiveDir  string `json:"receiveDir"`
	Port        int    `json:"port"`
	ChunkSizeMB int    `json:"chunkSizeMB"`
}

// Server serves the Phone PWA and transfer API on 127.0.0.1 plus any active USB phone network adapter.
type Server struct {
	mu             sync.RWMutex
	preferredPort  int
	port           int
	autoAssigned   bool
	chunkMB        int
	store          *store.Store
	usb            USBProvider
	mobileFS       fs.FS
	fontsFS        fs.FS
	allowedHosts   map[string]bool
	extraListeners map[string]net.Listener

	httpSrv    *http.Server
	wsUpgrader websocket.Upgrader
	ln         net.Listener
	hub        *wsHub
}

// New creates a transfer server (preferredPort == 0 means auto-select starting from config.DefaultPort).
func New(preferredPort, chunkSizeMB int, st *store.Store, usb USBProvider, mobileFS fs.FS) *Server {
	if preferredPort != config.AutoPort && (preferredPort < 1024 || preferredPort > 65535) {
		preferredPort = config.AutoPort
	}
	initialPort := preferredPort
	if initialPort == config.AutoPort {
		initialPort = config.DefaultPort
	}
	if chunkSizeMB < 1 || chunkSizeMB > 16 {
		chunkSizeMB = config.DefaultChunkSizeMB
	}
	s := &Server{
		preferredPort:  preferredPort,
		port:           initialPort,
		chunkMB:        chunkSizeMB,
		store:          st,
		usb:            usb,
		mobileFS:       mobileFS,
		allowedHosts:   make(map[string]bool),
		extraListeners: make(map[string]net.Listener),
		hub:            newWSHub(),
	}
	s.wsUpgrader = websocket.Upgrader{
		ReadBufferSize:  1024,
		WriteBufferSize: 4096,
		CheckOrigin:     s.isAllowedRequestOrigin,
	}
	s.httpSrv = &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
	}
	return s
}

// SetFontsFS attaches embedded WOFF2 fonts to be served under /fonts/.
func (s *Server) SetFontsFS(fontsFS fs.FS) {
	s.mu.Lock()
	s.fontsFS = fontsFS
	s.mu.Unlock()
}

// Handler returns the configured HTTP handler (also usable directly with httptest).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	mux.HandleFunc("GET /api/v1/state", s.handleState)
	mux.HandleFunc("GET /api/v1/ws", s.handleWS)
	mux.HandleFunc("POST /api/v1/text", s.handlePostText)
	mux.HandleFunc("POST /api/v1/uploads/init", s.handleInitUpload)
	mux.HandleFunc("PUT /api/v1/uploads/{uploadId}/chunks/{index}", s.handleUploadChunk)
	mux.HandleFunc("POST /api/v1/uploads/{uploadId}/complete", s.handleCompleteUpload)
	mux.HandleFunc("DELETE /api/v1/uploads/{uploadId}", s.handleCancelUpload)
	mux.HandleFunc("GET /api/v1/items/batch-download", s.handleBatchDownload)
	mux.HandleFunc("GET /api/v1/items/{id}/download", s.handleDownloadItem)
	mux.HandleFunc("GET /api/v1/items/{id}/preview", s.handlePreviewItem)
	mux.HandleFunc("POST /api/v1/items/{id}/picked", s.handleMarkPicked)
	mux.HandleFunc("DELETE /api/v1/items/{id}", s.handleDeleteItem)

	mux.HandleFunc("GET /fonts/", func(w http.ResponseWriter, r *http.Request) {
		s.mu.RLock()
		ffs := s.fontsFS
		s.mu.RUnlock()
		if ffs == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=604800")
		http.StripPrefix("/fonts/", http.FileServer(http.FS(ffs))).ServeHTTP(w, r)
	})

	if s.mobileFS != nil {
		fileSrv := http.FileServer(http.FS(s.mobileFS))
		mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				http.NotFound(w, r)
				return
			}
			switch r.URL.Path {
			case "/", "/index.html", "/sw.js", "/app.js", "/style.css", "/manifest.json":
				w.Header().Set("Cache-Control", "no-store")
			}
			fileSrv.ServeHTTP(w, r)
		})
	}

	return s.corsMiddleware(mux)
}

// Start binds 127.0.0.1 on the preferred port or automatically finds a free port if occupied.
func (s *Server) Start() error {
	s.mu.Lock()
	pref := s.preferredPort
	s.mu.Unlock()

	ln, actualPort, shifted, err := listenLoopbackAuto(pref)
	if err != nil {
		return err
	}

	s.mu.Lock()
	s.ln = ln
	s.port = actualPort
	s.autoAssigned = shifted
	s.mu.Unlock()

	go s.serveListener(ln)
	return nil
}

// Restart updates the preferred port and hot-rebinds loopback + any active USB-Net listeners without app restart.
func (s *Server) Restart(newPreferredPort int) (int, bool, error) {
	if newPreferredPort != config.AutoPort && (newPreferredPort < 1024 || newPreferredPort > 65535) {
		newPreferredPort = config.AutoPort
	}

	s.mu.Lock()
	currPort := s.port
	currLN := s.ln
	target := newPreferredPort
	if target == config.AutoPort {
		target = config.DefaultPort
	}
	if currLN != nil && currPort == target {
		s.preferredPort = newPreferredPort
		s.autoAssigned = false
		s.mu.Unlock()
		return currPort, false, nil
	}
	// If saving auto-port while already running on an auto-shifted port (e.g. 18900 because 18899 is busy),
	// try reclaiming DefaultPort first; if still busy, keep currPort instead of drifting 18900 -> 18901.
	if newPreferredPort == config.AutoPort && currLN != nil && currPort != config.DefaultPort {
		s.preferredPort = newPreferredPort
		s.mu.Unlock()
		if defaultLN, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", config.DefaultPort)); err == nil {
			s.mu.Lock()
			oldLN := s.ln
			prevUSBIPs := make([]string, 0, len(s.extraListeners))
			oldExtra := make([]net.Listener, 0, len(s.extraListeners))
			for ip, eln := range s.extraListeners {
				prevUSBIPs = append(prevUSBIPs, ip)
				oldExtra = append(oldExtra, eln)
			}
			s.ln = defaultLN
			s.port = config.DefaultPort
			s.autoAssigned = false
			s.extraListeners = make(map[string]net.Listener)
			s.allowedHosts = make(map[string]bool)
			s.mu.Unlock()
			if oldLN != nil {
				_ = oldLN.Close()
			}
			for _, eln := range oldExtra {
				_ = eln.Close()
			}
			go s.serveListener(defaultLN)
			if len(prevUSBIPs) > 0 {
				s.SyncUSBNetIPs(prevUSBIPs)
			}
			return config.DefaultPort, false, nil
		}
		return currPort, true, nil
	}

	// Capture currently bound USB-Net IPs so we rebind them on the new port seamlessly.
	prevUSBIPs := make([]string, 0, len(s.extraListeners))
	oldExtra := make([]net.Listener, 0, len(s.extraListeners))
	for ip, eln := range s.extraListeners {
		prevUSBIPs = append(prevUSBIPs, ip)
		oldExtra = append(oldExtra, eln)
	}
	s.preferredPort = newPreferredPort
	s.mu.Unlock()

	// Bind new loopback listener first so we never leave the app unserved if the system is out of sockets.
	// If switching to a different port, currLN can remain open until newLN is bound; close old listeners right after.
	newLN, actualPort, shifted, err := listenLoopbackAuto(newPreferredPort)
	if err != nil {
		return currPort, false, err
	}

	s.mu.Lock()
	s.ln = newLN
	s.port = actualPort
	s.autoAssigned = shifted
	s.extraListeners = make(map[string]net.Listener)
	s.allowedHosts = make(map[string]bool)
	s.mu.Unlock()

	if currLN != nil {
		_ = currLN.Close()
	}
	for _, eln := range oldExtra {
		_ = eln.Close()
	}

	go s.serveListener(newLN)
	if len(prevUSBIPs) > 0 {
		s.SyncUSBNetIPs(prevUSBIPs)
	}
	return actualPort, shifted, nil
}

// SyncUSBNetIPs dynamically opens/closes per-interface HTTP listeners strictly for active USB phone network adapters
// (e.g. Apple Mobile Device Ethernet for iPhone or RNDIS/NCM USB tethering). Never listens on 0.0.0.0.
func (s *Server) SyncUSBNetIPs(ips []string) []string {
	wanted := make(map[string]bool, len(ips))
	ordered := make([]string, 0, len(ips))
	for _, raw := range ips {
		ip := net.ParseIP(strings.TrimSpace(raw))
		if ip == nil {
			continue
		}
		v4 := ip.To4()
		if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() || !v4.IsPrivate() {
			continue
		}
		norm := v4.String()
		if !wanted[norm] {
			wanted[norm] = true
			ordered = append(ordered, norm)
		}
	}

	s.mu.Lock()
	if s.ln == nil {
		s.mu.Unlock()
		return nil
	}
	port := s.port

	// Close listeners for unplugged USB phone adapters.
	var toClose []net.Listener
	for ip, ln := range s.extraListeners {
		if !wanted[ip] {
			toClose = append(toClose, ln)
			delete(s.extraListeners, ip)
			delete(s.allowedHosts, ip)
		}
	}

	// Open listeners for newly connected USB phone adapters.
	var toServe []net.Listener
	for _, ip := range ordered {
		if _, exists := s.extraListeners[ip]; exists {
			continue
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("%s:%d", ip, port))
		if err != nil {
			continue
		}
		s.extraListeners[ip] = ln
		s.allowedHosts[ip] = true
		toServe = append(toServe, ln)
	}

	active := make([]string, 0, len(s.extraListeners))
	for _, ip := range ordered {
		if _, ok := s.extraListeners[ip]; ok {
			active = append(active, ip)
		}
	}
	s.mu.Unlock()

	for _, ln := range toClose {
		_ = ln.Close()
	}
	for _, ln := range toServe {
		go s.serveListener(ln)
	}
	return active
}

func (s *Server) serveListener(ln net.Listener) {
	err := s.httpSrv.Serve(ln)
	if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
		_ = err
	}
}

func listenLoopbackAuto(preferred int) (net.Listener, int, bool, error) {
	target := preferred
	if target < 1024 || target > 65535 {
		target = config.DefaultPort
	}
	if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", target)); err == nil {
		return ln, target, false, nil
	}

	for p := config.DefaultPort; p < config.DefaultPort+50; p++ {
		if p == target {
			continue
		}
		if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p)); err == nil {
			return ln, p, true, nil
		}
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, 0, false, err
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return nil, 0, false, errors.New("无法解析自动分配端口")
	}
	return ln, tcpAddr.Port, true, nil
}

// Port returns the currently active local TCP listening port.
func (s *Server) Port() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.port
}

// AutoAssigned reports whether the server automatically shifted away from its preferred port due to a port conflict.
func (s *Server) AutoAssigned() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.autoAssigned
}

// Addr returns the bound loopback address once started.
func (s *Server) Addr() string {
	s.mu.RLock()
	ln := s.ln
	port := s.port
	s.mu.RUnlock()
	if ln != nil {
		return ln.Addr().String()
	}
	return fmt.Sprintf("127.0.0.1:%d", port)
}

// Shutdown gracefully closes all WebSocket clients and all HTTP listeners.
func (s *Server) Shutdown(ctx context.Context) error {
	s.hub.closeAll()
	s.mu.Lock()
	extras := make([]net.Listener, 0, len(s.extraListeners))
	for ip, ln := range s.extraListeners {
		extras = append(extras, ln)
		delete(s.extraListeners, ip)
		delete(s.allowedHosts, ip)
	}
	s.mu.Unlock()
	for _, ln := range extras {
		_ = ln.Close()
	}
	return s.httpSrv.Shutdown(ctx)
}

// BroadcastEvent pushes a real-time JSON event to all connected phone PWA WebSocket clients.
func (s *Server) BroadcastEvent(eventType string, payload any) {
	msg := map[string]any{
		"type":    eventType,
		"payload": payload,
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	s.hub.broadcast(data)
}

func (s *Server) currentUSB() hdc.Status {
	if s.usb != nil {
		return s.usb.Status()
	}
	p := s.Port()
	return hdc.Status{
		State:    hdc.StateDisconnected,
		Port:     p,
		PhoneURL: fmt.Sprintf("http://127.0.0.1:%d", p),
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"version": config.AppVersion,
		"usb":     s.currentUSB(),
	})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"usb":     s.currentUSB(),
		"items":   s.store.PublicItems(),
		"uploads": s.store.Uploads(),
		"config": StateConfig{
			ReceiveDir:  s.store.ReceiveDir(),
			Port:        s.Port(),
			ChunkSizeMB: s.chunkMB,
		},
	})
}

func (s *Server) handlePostText(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxTextBodyBytes)
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "无效的 JSON 请求")
		return
	}
	it, err := s.store.AddText(body.Text, store.DirPhoneToPC)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, it.PublicCopy())
}

func (s *Server) handleInitUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	var req store.InitUploadRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "无效的上传初始化请求")
		return
	}
	if req.ChunkSize <= 0 {
		req.ChunkSize = s.chunkMB * 1024 * 1024
	}
	resp, err := s.store.InitUpload(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleUploadChunk(w http.ResponseWriter, r *http.Request) {
	uploadID := r.PathValue("uploadId")
	idxStr := r.PathValue("index")
	idx, err := strconv.Atoi(idxStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, "分片序号无效")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxChunkBodyBytes+1)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "分片读取失败或超出大小限制")
		return
	}
	if len(data) > maxChunkBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "分片超出最大限制")
		return
	}

	prog, err := s.store.WriteChunk(uploadID, idx, data)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, prog)
}

func (s *Server) handleCompleteUpload(w http.ResponseWriter, r *http.Request) {
	uploadID := r.PathValue("uploadId")
	it, err := s.store.CompleteUpload(uploadID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, it.PublicCopy())
}

func (s *Server) handleCancelUpload(w http.ResponseWriter, r *http.Request) {
	uploadID := r.PathValue("uploadId")
	if err := s.store.CancelUpload(uploadID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleMarkPicked(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	it, ok := s.store.MarkPicked(id)
	if !ok {
		writeError(w, http.StatusNotFound, "记录不存在")
		return
	}
	writeJSON(w, http.StatusOK, it.PublicCopy())
}

func (s *Server) handleBatchDownload(w http.ResponseWriter, r *http.Request) {
	var targets []store.Item
	if rawIDs := strings.TrimSpace(r.URL.Query().Get("ids")); rawIDs != "" {
		for _, id := range strings.Split(rawIDs, ",") {
			if it, ok := s.store.GetItem(strings.TrimSpace(id)); ok && it.LocalPath != "" {
				targets = append(targets, it)
			}
		}
	} else {
		targets = s.store.PendingPCToPhoneFiles()
	}
	if len(targets) == 0 {
		writeError(w, http.StatusNotFound, "暂无待取文件")
		return
	}

	// Keep only targets that still exist on disk so we never hand out an empty ZIP or falsely mark vanished files picked.
	var existing []store.Item
	for _, it := range targets {
		if it.LocalPath == "" {
			continue
		}
		fi, err := os.Stat(it.LocalPath)
		if err != nil {
			continue
		}
		if it.Kind == store.KindFolder && !fi.IsDir() {
			continue
		}
		if (it.Kind == store.KindFile || it.Kind == store.KindImage) && fi.IsDir() {
			continue
		}
		existing = append(existing, it)
	}
	if len(existing) == 0 {
		writeError(w, http.StatusNotFound, "暂无可下载的待取文件（可能已被移动或删除）")
		return
	}

	zipName := fmt.Sprintf("Kuaichuan_批量打包_%s.zip", time.Now().Format("20060102_150405"))
	setContentDisposition(w, "attachment", zipName)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	if err := store.StreamBatchZip(w, existing); err != nil {
		return
	}

	ids := make([]string, 0, len(existing))
	for _, it := range existing {
		if it.Direction == store.DirPCToPhone {
			ids = append(ids, it.ID)
		}
	}
	s.store.MarkMultiplePicked(ids)
}

func (s *Server) handleDownloadItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	it, ok := s.store.GetItem(id)
	if !ok {
		writeError(w, http.StatusNotFound, "文件不存在")
		return
	}

	if it.Kind == store.KindText {
		setContentDisposition(w, "attachment", "clip.txt")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Length", strconv.Itoa(len(it.Text)))
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = io.WriteString(w, it.Text)
		if it.Direction == store.DirPCToPhone {
			s.store.MarkPicked(id)
		}
		return
	}

	if it.Kind == store.KindFolder {
		fi, err := os.Stat(it.LocalPath)
		if err != nil || !fi.IsDir() {
			writeError(w, http.StatusNotFound, "本地文件夹已不存在")
			return
		}
		setContentDisposition(w, "attachment", it.Name+".zip")
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		if err := store.StreamFolderZip(w, it.LocalPath); err == nil && it.Direction == store.DirPCToPhone {
			s.store.MarkPicked(id)
		}
		return
	}

	f, err := os.Open(it.LocalPath)
	if err != nil {
		writeError(w, http.StatusNotFound, "本地文件已不存在")
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	setContentDisposition(w, "attachment", it.Name)
	if it.MimeType != "" {
		w.Header().Set("Content-Type", it.MimeType)
	}
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, it.Name, fi.ModTime(), f)

	rangeHdr := r.Header.Get("Range")
	if r.Method != http.MethodHead && it.Direction == store.DirPCToPhone && (rangeHdr == "" || strings.HasPrefix(rangeHdr, "bytes=0-")) {
		s.store.MarkPicked(id)
	}
}

func (s *Server) handlePreviewItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	it, ok := s.store.GetItem(id)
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
	setContentDisposition(w, "inline", it.Name)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self' data:; media-src 'self'; style-src 'unsafe-inline'; sandbox")
	if it.MimeType != "" {
		w.Header().Set("Content-Type", it.MimeType)
	}
	http.ServeContent(w, r, it.Name, fi.ModTime(), f)
}

func (s *Server) handleDeleteItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	deleteFile := r.URL.Query().Get("deleteFile") == "true"
	if !s.store.DeleteItem(id, deleteFile) {
		writeError(w, http.StatusNotFound, "记录不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := s.wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c := &wsClient{
		conn: conn,
		send: make(chan []byte, 64),
	}
	s.hub.add(c)
	go c.writePump()
	c.readPump(s.hub)
}

func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && s.isAllowedOrigin(origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) isAllowedRequestOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	return s.isAllowedOrigin(origin)
}

func (s *Server) isAllowedOrigin(origin string) bool {
	if strings.HasPrefix(origin, "wails://") {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "127.0.0.1" || host == "localhost" || host == "wails.localhost" {
		return true
	}
	s.mu.RLock()
	ok := s.allowedHosts[host]
	s.mu.RUnlock()
	return ok
}

func setContentDisposition(w http.ResponseWriter, dispType, filename string) {
	safeASCII := strings.Map(func(r rune) rune {
		if r >= 32 && r < 127 && r != '"' && r != '\\' {
			return r
		}
		return '_'
	}, filename)
	if safeASCII == "" {
		safeASCII = "download"
	}
	encoded := url.PathEscape(filename)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`%s; filename="%s"; filename*=UTF-8''%s`, dispType, safeASCII, encoded))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{
		"ok":    false,
		"error": msg,
	})
}

type wsClient struct {
	conn *websocket.Conn
	send chan []byte
}

type wsHub struct {
	mu      sync.Mutex
	clients map[*wsClient]struct{}
}

func newWSHub() *wsHub {
	return &wsHub{clients: make(map[*wsClient]struct{})}
}

func (h *wsHub) add(c *wsClient) {
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
}

func (h *wsHub) remove(c *wsClient) {
	h.mu.Lock()
	if _, ok := h.clients[c]; ok {
		delete(h.clients, c)
		close(c.send)
	}
	h.mu.Unlock()
}

func (h *wsHub) broadcast(data []byte) {
	h.mu.Lock()
	for c := range h.clients {
		select {
		case c.send <- data:
		default:
			// Drop slow client cleanly to avoid stalling transfers.
			delete(h.clients, c)
			close(c.send)
		}
	}
	h.mu.Unlock()
}

func (h *wsHub) closeAll() {
	h.mu.Lock()
	for c := range h.clients {
		delete(h.clients, c)
		close(c.send)
		_ = c.conn.Close()
	}
	h.mu.Unlock()
}

func (c *wsClient) writePump() {
	ticker := time.NewTicker(25 * time.Second)
	defer func() {
		ticker.Stop()
		_ = c.conn.Close()
	}()
	for {
		select {
		case msg, ok := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if !ok {
				_ = c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func (c *wsClient) readPump(hub *wsHub) {
	defer func() {
		hub.remove(c)
		_ = c.conn.Close()
	}()
	c.conn.SetReadLimit(64 * 1024)
	_ = c.conn.SetReadDeadline(time.Now().Add(65 * time.Second))
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(65 * time.Second))
	})
	for {
		if _, _, err := c.conn.ReadMessage(); err != nil {
			return
		}
	}
}
