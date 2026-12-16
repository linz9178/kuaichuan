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

// Server serves the Phone PWA and loopback transfer API on 127.0.0.1.
type Server struct {
	mu       sync.RWMutex
	port     int
	chunkMB  int
	store    *store.Store
	usb      USBProvider
	mobileFS fs.FS
	fontsFS  fs.FS

	httpSrv *http.Server
	ln      net.Listener
	hub     *wsHub
}

// New creates a loopback-only transfer server.
func New(port, chunkSizeMB int, st *store.Store, usb USBProvider, mobileFS fs.FS) *Server {
	if port < 1024 || port > 65535 {
		port = 18899
	}
	if chunkSizeMB < 1 || chunkSizeMB > 16 {
		chunkSizeMB = 4
	}
	s := &Server{
		port:     port,
		chunkMB:  chunkSizeMB,
		store:    st,
		usb:      usb,
		mobileFS: mobileFS,
		hub:      newWSHub(),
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
			if r.URL.Path == "/" || r.URL.Path == "/index.html" || r.URL.Path == "/sw.js" {
				w.Header().Set("Cache-Control", "no-store")
			}
			fileSrv.ServeHTTP(w, r)
		})
	}

	return s.corsMiddleware(mux)
}

// Start binds strictly to 127.0.0.1:<port> and begins serving requests.
func (s *Server) Start() error {
	addr := fmt.Sprintf("127.0.0.1:%d", s.port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.ln = ln
	s.mu.Unlock()

	go func() {
		err := s.httpSrv.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			// Logged silently; desktop status surfaces bind failures via Start().
			_ = err
		}
	}()
	return nil
}

// Addr returns the bound loopback address once started.
func (s *Server) Addr() string {
	s.mu.RLock()
	ln := s.ln
	s.mu.RUnlock()
	if ln != nil {
		return ln.Addr().String()
	}
	return fmt.Sprintf("127.0.0.1:%d", s.port)
}

// Shutdown gracefully closes all WebSocket clients and the HTTP listener.
func (s *Server) Shutdown(ctx context.Context) error {
	s.hub.closeAll()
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
	return hdc.Status{
		State:    hdc.StateDisconnected,
		Port:     s.port,
		PhoneURL: fmt.Sprintf("http://127.0.0.1:%d", s.port),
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
			Port:        s.port,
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

	zipName := fmt.Sprintf("Kuaichuan_批量打包_%s.zip", time.Now().Format("20060102_150405"))
	setContentDisposition(w, "attachment", zipName)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Cache-Control", "no-store")
	if err := store.StreamBatchZip(w, targets); err != nil {
		return
	}

	ids := make([]string, 0, len(targets))
	for _, it := range targets {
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
		_, _ = io.WriteString(w, it.Text)
		if it.Direction == store.DirPCToPhone {
			s.store.MarkPicked(id)
		}
		return
	}

	if it.Kind == store.KindFolder {
		setContentDisposition(w, "attachment", it.Name+".zip")
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Cache-Control", "no-store")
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
	if it.Direction == store.DirPCToPhone && (rangeHdr == "" || strings.HasPrefix(rangeHdr, "bytes=0-")) {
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

var wsUpgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 4096,
	CheckOrigin:     isAllowedRequestOrigin,
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := wsUpgrader.Upgrade(w, r, nil)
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
		if origin != "" && isAllowedOrigin(origin) {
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

func isAllowedRequestOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	return isAllowedOrigin(origin)
}

func isAllowedOrigin(origin string) bool {
	if strings.HasPrefix(origin, "wails://") {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "127.0.0.1" || host == "localhost" || host == "wails.localhost"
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
