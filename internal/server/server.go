package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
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
	minHTTPChunkBytes = 64 * 1024
	sessionCookieName = "kc_session"
)

// USBProvider supplies the latest USB status for API snapshots.
type USBProvider interface {
	Status() hdc.Status
}

// StateConfig describes non-sensitive runtime settings exposed to mobile clients.
type StateConfig struct {
	Port        int `json:"port"`
	ChunkSizeMB int `json:"chunkSizeMB"`
}

// PublicUSBStatus strips desktop-only paths, device serials, and host adapter details before sending to mobile clients.
func PublicUSBStatus(st hdc.Status) map[string]any {
	return map[string]any{
		"state":        st.State,
		"engine":       st.Engine,
		"osVersion":    st.OSVersion,
		"port":         st.Port,
		"phonePort":    st.PhonePort,
		"tunnelActive": st.TunnelActive,
	}
}

type pairAttemptWindow struct {
	fails   int
	resetAt time.Time
}

type pairRateLimiter struct {
	mu      sync.Mutex
	entries map[string]pairAttemptWindow
}

func newPairRateLimiter() *pairRateLimiter {
	return &pairRateLimiter{entries: make(map[string]pairAttemptWindow)}
}

func (l *pairRateLimiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	ent, ok := l.entries[ip]
	if !ok {
		return true
	}
	if now.After(ent.resetAt) {
		delete(l.entries, ip)
		return true
	}
	return ent.fails < 5
}

func (l *pairRateLimiter) recordFail(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if len(l.entries) > 256 {
		for k, v := range l.entries {
			if now.After(v.resetAt) {
				delete(l.entries, k)
			}
		}
	}
	ent := l.entries[ip]
	if now.After(ent.resetAt) {
		ent = pairAttemptWindow{fails: 0, resetAt: now.Add(60 * time.Second)}
	}
	ent.fails++
	ent.resetAt = now.Add(60 * time.Second)
	l.entries[ip] = ent
}

func (l *pairRateLimiter) reset(ip string) {
	l.mu.Lock()
	delete(l.entries, ip)
	l.mu.Unlock()
}

// Server serves the Phone PWA and transfer API on 127.0.0.1 plus any active USB phone network adapter.
type Server struct {
	opMu           sync.Mutex
	mu             sync.RWMutex
	preferredPort  int
	port           int
	autoAssigned   bool
	chunkMB        int
	authSecret     string
	store          *store.Store
	usb            USBProvider
	mobileFS       fs.FS
	fontsFS        fs.FS
	allowedHosts   map[string]bool
	extraListeners map[string]net.Listener
	desiredUSBIPs  []string
	closed         bool

	pairLimiter *pairRateLimiter
	handler     http.Handler
	httpSrv     *http.Server
	wsUpgrader  websocket.Upgrader
	ln          net.Listener
	hub         *wsHub
}

// New creates a transfer server (preferredPort == 0 means auto-select starting from config.DefaultPort).
func New(preferredPort, chunkSizeMB int, st *store.Store, usb USBProvider, mobileFS fs.FS) *Server {
	if preferredPort != config.AutoPort && (preferredPort < 1024 || preferredPort > 65535 || config.IsReservedPort(preferredPort)) {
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
		authSecret:     config.GenerateAuthSecret(),
		store:          st,
		usb:            usb,
		mobileFS:       mobileFS,
		allowedHosts:   make(map[string]bool),
		extraListeners: make(map[string]net.Listener),
		pairLimiter:    newPairRateLimiter(),
		hub:            newWSHub(),
	}
	s.wsUpgrader = websocket.Upgrader{
		ReadBufferSize:  1024,
		WriteBufferSize: 4096,
		CheckOrigin:     s.isAllowedRequestOrigin,
	}
	s.handler = s.Handler()
	s.httpSrv = &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 15 * time.Second,
	}
	return s
}

// SetAuthSecret configures the persistent secret used for non-loopback USB-Net session cookies and pair codes.
func (s *Server) SetAuthSecret(secret string) {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		secret = config.GenerateAuthSecret()
	}
	s.mu.Lock()
	s.authSecret = secret
	s.mu.Unlock()
}

// RotateAuthSecret replaces the USB-Net auth secret and disconnects all existing non-loopback WebSocket clients.
func (s *Server) RotateAuthSecret(newSecret string) {
	s.SetAuthSecret(newSecret)
	s.hub.closeNonLoopback()
}

func (s *Server) getAuthSecret() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.authSecret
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
	mux.HandleFunc("POST /api/v1/auth/pair", s.handleAuthPair)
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
			// QR auto-pairing: exchange valid ?k=<token> for a persistent HttpOnly cookie and strip token from URL.
			if r.URL.Path == "/" {
				if k := strings.TrimSpace(r.URL.Query().Get("k")); k != "" {
					if s.isValidQRToken(k) {
						s.setSessionCookie(w)
					}
					w.Header().Set("Cache-Control", "no-store")
					http.Redirect(w, r, "/", http.StatusFound)
					return
				}
			}
			switch r.URL.Path {
			case "/", "/index.html", "/sw.js", "/app.js", "/style.css", "/manifest.json":
				w.Header().Set("Cache-Control", "no-store")
			}
			fileSrv.ServeHTTP(w, r)
		})
	}

	return s.securityMiddleware(mux)
}

// Start binds 127.0.0.1 on the preferred port or automatically finds a free port if occupied.
func (s *Server) Start() error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("server is closed")
	}
	if s.ln != nil {
		s.mu.Unlock()
		return nil
	}
	pref := s.preferredPort
	httpSrv := s.httpSrv
	s.mu.Unlock()

	ln, actualPort, shifted, err := listenLoopbackAuto(pref)
	if err != nil {
		return err
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		return errors.New("server is closed")
	}
	s.ln = ln
	s.port = actualPort
	s.autoAssigned = shifted
	desired := append([]string(nil), s.desiredUSBIPs...)
	s.mu.Unlock()

	go s.serveListener(httpSrv, ln)
	if len(desired) > 0 {
		s.syncUSBNetIPsLocked(desired)
	}
	return nil
}

// Restart updates the preferred port and hot-rebinds loopback + any active USB-Net listeners without app restart.
func (s *Server) Restart(newPreferredPort int) (int, bool, error) {
	if newPreferredPort != config.AutoPort && config.IsReservedPort(newPreferredPort) {
		s.mu.RLock()
		currPort := s.port
		s.mu.RUnlock()
		return currPort, false, fmt.Errorf("端口 %d 为 ADB / HDC 系统保留端口，请换用其他端口", newPreferredPort)
	}
	if newPreferredPort != config.AutoPort && (newPreferredPort < 1024 || newPreferredPort > 65535) {
		newPreferredPort = config.AutoPort
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	if s.closed {
		currPort := s.port
		s.mu.Unlock()
		return currPort, false, errors.New("server is closed")
	}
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
			s.swapListenerLocked(defaultLN, config.DefaultPort, false)
			return config.DefaultPort, false, nil
		}
		return currPort, true, nil
	}

	s.preferredPort = newPreferredPort
	s.mu.Unlock()

	// Bind new loopback listener first so we never leave the app unserved if the system is out of sockets.
	newLN, actualPort, shifted, err := listenLoopbackAuto(newPreferredPort)
	if err != nil {
		return currPort, false, err
	}
	s.swapListenerLocked(newLN, actualPort, shifted)
	return actualPort, shifted, nil
}

// swapListenerLocked replaces the active HTTP server and listeners atomically while holding opMu.
func (s *Server) swapListenerLocked(newLN net.Listener, newPort int, shifted bool) {
	s.BroadcastEvent("server_restarted", map[string]any{"port": newPort})
	s.hub.closeAllGraceful(300 * time.Millisecond)

	newHTTPSrv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 15 * time.Second,
	}

	s.mu.Lock()
	oldSrv := s.httpSrv
	oldLN := s.ln
	oldExtra := make([]net.Listener, 0, len(s.extraListeners))
	for _, eln := range s.extraListeners {
		oldExtra = append(oldExtra, eln)
	}
	desired := append([]string(nil), s.desiredUSBIPs...)
	s.httpSrv = newHTTPSrv
	s.ln = newLN
	s.port = newPort
	s.autoAssigned = shifted
	s.extraListeners = make(map[string]net.Listener)
	s.allowedHosts = make(map[string]bool)
	s.mu.Unlock()

	if oldLN != nil {
		_ = oldLN.Close()
	}
	for _, eln := range oldExtra {
		_ = eln.Close()
	}
	if oldSrv != nil {
		oldSrv.SetKeepAlivesEnabled(false)
		go func(srv *http.Server) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = srv.Shutdown(ctx)
		}(oldSrv)
	}

	go s.serveListener(newHTTPSrv, newLN)
	if len(desired) > 0 {
		s.syncUSBNetIPsLocked(desired)
	}
}

// SyncUSBNetIPs dynamically opens/closes per-interface HTTP listeners strictly for active USB phone network adapters
// (e.g. Apple Mobile Device Ethernet for iPhone or RNDIS/NCM USB tethering). Never listens on 0.0.0.0.
func (s *Server) SyncUSBNetIPs(ips []string) []string {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.syncUSBNetIPsLocked(ips)
}

func (s *Server) syncUSBNetIPsLocked(ips []string) []string {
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
	s.desiredUSBIPs = append([]string(nil), ordered...)
	if s.closed || s.ln == nil || s.httpSrv == nil {
		s.mu.Unlock()
		return nil
	}
	port := s.port
	httpSrv := s.httpSrv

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
		go s.serveListener(httpSrv, ln)
	}
	return active
}

func (s *Server) serveListener(httpSrv *http.Server, ln net.Listener) {
	if httpSrv == nil || ln == nil {
		return
	}
	err := httpSrv.Serve(ln)
	if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
		_ = err
	}
}

func listenLoopbackAuto(preferred int) (net.Listener, int, bool, error) {
	target := preferred
	if target < 1024 || target > 65535 || config.IsReservedPort(target) {
		target = config.DefaultPort
	}
	if !config.IsReservedPort(target) {
		if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", target)); err == nil {
			return ln, target, false, nil
		}
	}

	for p := config.DefaultPort; p < config.DefaultPort+50; p++ {
		if p == target || config.IsReservedPort(p) {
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
	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.hub.closeAll()
	s.mu.Lock()
	s.closed = true
	oldSrv := s.httpSrv
	oldLN := s.ln
	s.ln = nil
	s.desiredUSBIPs = nil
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
	if oldLN != nil {
		_ = oldLN.Close()
	}
	if oldSrv != nil {
		oldSrv.SetKeepAlivesEnabled(false)
		return oldSrv.Shutdown(ctx)
	}
	return nil
}

// BroadcastEvent pushes a real-time JSON event to all connected phone PWA WebSocket clients.
func (s *Server) BroadcastEvent(eventType string, payload any) {
	s.BroadcastVersionedEvent(eventType, payload, 0)
}

// BroadcastVersionedEvent pushes a real-time JSON event with an optional monotonic itemsVersion.
func (s *Server) BroadcastVersionedEvent(eventType string, payload any, version uint64) {
	msg := map[string]any{
		"type":    eventType,
		"payload": payload,
	}
	if version > 0 {
		msg["version"] = version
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
	loopback := isLoopbackRequest(r)
	authorized := loopback || s.isRequestAuthorized(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"version":      config.AppVersion,
		"authRequired": !loopback,
		"authorized":   authorized,
	})
}

func (s *Server) handleAuthPair(w http.ResponseWriter, r *http.Request) {
	remoteIP := extractRemoteIP(r.RemoteAddr)
	if !s.pairLimiter.allow(remoteIP) {
		writeError(w, http.StatusTooManyRequests, "尝试次数过多，请 1 分钟后再试")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "无效的配对请求")
		return
	}
	want := config.DerivePairCode(s.getAuthSecret())
	got := strings.TrimSpace(body.Code)
	if len(got) != len(want) || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		s.pairLimiter.recordFail(remoteIP)
		writeError(w, http.StatusUnauthorized, "配对码错误，请核对电脑端显示的 6 位配对码")
		return
	}
	s.pairLimiter.reset(remoteIP)
	s.setSessionCookie(w)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	items, itemsVer := s.store.PublicItemsWithVersion()
	writeJSON(w, http.StatusOK, map[string]any{
		"usb":          PublicUSBStatus(s.currentUSB()),
		"items":        items,
		"itemsVersion": itemsVer,
		"uploads":      s.store.Uploads(),
		"config": StateConfig{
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
	if req.ChunkSize == 0 {
		req.ChunkSize = s.chunkMB * 1024 * 1024
	} else if req.ChunkSize < minHTTPChunkBytes || req.ChunkSize > maxChunkBodyBytes {
		writeError(w, http.StatusBadRequest, "分片大小必须在 64KB 到 16MB 之间")
		return
	}
	resp, err := s.store.InitUpload(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if resp.CompletedItem != nil {
		pub := resp.CompletedItem.PublicCopy()
		resp.CompletedItem = &pub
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
		// Headers were already sent; abort HTTP stream so clients never treat a truncated ZIP as complete.
		panic(http.ErrAbortHandler)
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
		n, err := io.WriteString(w, it.Text)
		if err == nil && n == len(it.Text) && it.Direction == store.DirPCToPhone {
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
		if err := store.StreamFolderZip(w, it.LocalPath); err != nil {
			panic(http.ErrAbortHandler)
		}
		if it.Direction == store.DirPCToPhone {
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
	obs := &downloadObserver{ResponseWriter: w}
	http.ServeContent(obs, r, it.Name, fi.ModTime(), f)

	if it.Direction == store.DirPCToPhone &&
		shouldMarkDownloadPicked(r.Method, obs.status, obs.bytes, obs.writeErr, fi.Size(), obs.Header().Get("Content-Range")) {
		s.store.MarkPicked(id)
	}
}

type downloadObserver struct {
	http.ResponseWriter
	status   int
	bytes    int64
	writeErr error
}

func (o *downloadObserver) Unwrap() http.ResponseWriter {
	return o.ResponseWriter
}

func (o *downloadObserver) WriteHeader(code int) {
	if o.status == 0 {
		o.status = code
	}
	o.ResponseWriter.WriteHeader(code)
}

func (o *downloadObserver) Write(p []byte) (int, error) {
	if o.status == 0 {
		o.status = http.StatusOK
	}
	n, err := o.ResponseWriter.Write(p)
	o.bytes += int64(n)
	if err != nil && o.writeErr == nil {
		o.writeErr = err
	}
	return n, err
}

func shouldMarkDownloadPicked(method string, status int, written int64, writeErr error, totalSize int64, contentRange string) bool {
	if method == http.MethodHead || writeErr != nil {
		return false
	}
	if status == http.StatusOK || (status == 0 && totalSize == 0) {
		return written == totalSize
	}
	if status == http.StatusPartialContent {
		start, end, total, ok := parseContentRange(contentRange)
		if !ok || total != totalSize || end != totalSize-1 {
			return false
		}
		return written == end-start+1
	}
	return false
}

func parseContentRange(hdr string) (start, end, total int64, ok bool) {
	hdr = strings.TrimSpace(hdr)
	if !strings.HasPrefix(hdr, "bytes ") {
		return 0, 0, 0, false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(hdr, "bytes "))
	rangePart, totalPart, hasSlash := strings.Cut(rest, "/")
	if !hasSlash || rangePart == "*" || totalPart == "*" {
		return 0, 0, 0, false
	}
	startStr, endStr, hasDash := strings.Cut(rangePart, "-")
	if !hasDash {
		return 0, 0, 0, false
	}
	sVal, err1 := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	eVal, err2 := strconv.ParseInt(strings.TrimSpace(endStr), 10, 64)
	tVal, err3 := strconv.ParseInt(strings.TrimSpace(totalPart), 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || sVal < 0 || eVal < sVal || tVal <= eVal {
		return 0, 0, 0, false
	}
	return sVal, eVal, tVal, true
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
	// Mobile HTTP clients only remove cards from the relay list and never delete files from PC disk.
	if !s.store.DeleteItem(id, false) {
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
		conn:       conn,
		send:       make(chan []byte, 64),
		isLoopback: isLoopbackRequest(r),
	}
	s.hub.add(c)
	go c.writePump()
	c.readPump(s.hub)
}

func (s *Server) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.isAllowedHost(r.Host) {
			writeError(w, http.StatusForbidden, "不允许的访问主机")
			return
		}

		isAPI := strings.HasPrefix(r.URL.Path, "/api/")
		isMutating := r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions

		if strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") && (isAPI || isMutating) {
			writeError(w, http.StatusForbidden, "拒绝跨站请求")
			return
		}

		origin := r.Header.Get("Origin")
		if origin != "" {
			if s.isAllowedOrigin(origin) {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Vary", "Origin")
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Kuaichuan-Token")
				w.Header().Set("Access-Control-Allow-Credentials", "true")
			} else if r.Method == http.MethodOptions || isAPI || isMutating {
				writeError(w, http.StatusForbidden, "不允许的来源")
				return
			}
		}

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		// Block CORS Simple Request CSRF (text/plain, form-urlencoded, multipart) against all JSON POST APIs.
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/") {
			if !isJSONContentType(r.Header.Get("Content-Type")) {
				writeError(w, http.StatusUnsupportedMediaType, "需要 application/json 请求类型")
				return
			}
		}

		// Non-loopback USB-Net interfaces require paired session cookie or token for all business APIs & WS.
		if strings.HasPrefix(r.URL.Path, "/api/v1/") &&
			r.URL.Path != "/api/v1/health" &&
			r.URL.Path != "/api/v1/auth/pair" {
			if !isLoopbackRequest(r) && !s.isRequestAuthorized(r) {
				writeJSON(w, http.StatusUnauthorized, map[string]any{
					"ok":           false,
					"error":        "请先扫码或输入电脑端显示的 6 位配对码",
					"authRequired": true,
				})
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

func (s *Server) setSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    config.DeriveSessionCookie(s.getAuthSecret()),
		Path:     "/",
		MaxAge:   365 * 24 * 3600,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) isValidQRToken(token string) bool {
	want := config.DeriveQRToken(s.getAuthSecret())
	return len(token) == len(want) && subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1
}

func (s *Server) isRequestAuthorized(r *http.Request) bool {
	secret := s.getAuthSecret()
	if c, err := r.Cookie(sessionCookieName); err == nil {
		wantCookie := config.DeriveSessionCookie(secret)
		if len(c.Value) == len(wantCookie) && subtle.ConstantTimeCompare([]byte(c.Value), []byte(wantCookie)) == 1 {
			return true
		}
	}
	if tok := strings.TrimSpace(r.Header.Get("X-Kuaichuan-Token")); tok != "" {
		if s.isValidQRToken(tok) {
			return true
		}
	}
	if tok := strings.TrimSpace(r.URL.Query().Get("k")); tok != "" {
		if s.isValidQRToken(tok) {
			return true
		}
	}
	return false
}

func isLoopbackRequest(r *http.Request) bool {
	if localAddr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok && localAddr != nil {
		if tcpAddr, ok := localAddr.(*net.TCPAddr); ok && tcpAddr.IP != nil {
			return tcpAddr.IP.IsLoopback()
		}
		if host, _, err := net.SplitHostPort(localAddr.String()); err == nil {
			if ip := net.ParseIP(host); ip != nil {
				return ip.IsLoopback()
			}
		}
	}
	host, _ := splitHostPortLower(r.Host)
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func extractRemoteIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(remoteAddr))
	if err != nil {
		return strings.TrimSpace(remoteAddr)
	}
	return host
}

func isJSONContentType(ct string) bool {
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	return strings.EqualFold(mediaType, "application/json")
}

func splitHostPortLower(raw string) (string, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	if strings.HasPrefix(raw, "[") {
		if h, p, err := net.SplitHostPort(raw); err == nil {
			return strings.ToLower(h), p
		}
		return strings.ToLower(strings.Trim(raw, "[]")), ""
	}
	if strings.Count(raw, ":") == 1 {
		if h, p, err := net.SplitHostPort(raw); err == nil {
			return strings.ToLower(h), p
		}
	}
	return strings.ToLower(raw), ""
}

func (s *Server) isAllowedLoopbackPort(portStr string) bool {
	s.mu.RLock()
	hasListener := s.ln != nil
	activePort := s.port
	prefPort := s.preferredPort
	s.mu.RUnlock()

	if !hasListener {
		// Standalone Handler() used under httptest.NewServer binds an ephemeral port.
		return true
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p <= 0 || p > 65535 {
		return false
	}
	if p == activePort || (prefPort > 0 && p == prefPort) {
		return true
	}
	usb := s.currentUSB()
	if p == usb.Port || p == usb.PhonePort {
		return true
	}
	if usb.PhoneURL != "" {
		if u, err := url.Parse(usb.PhoneURL); err == nil && u.Port() == portStr {
			return true
		}
	}
	return false
}

func (s *Server) isAllowedHost(rawHost string) bool {
	host, portStr := splitHostPortLower(rawHost)
	if host == "" {
		return false
	}
	if host == "127.0.0.1" || host == "localhost" || host == "::1" {
		if portStr == "" {
			portStr = "80"
		}
		return s.isAllowedLoopbackPort(portStr)
	}
	s.mu.RLock()
	allowed := s.allowedHosts[host]
	hasListener := s.ln != nil
	activePort := s.port
	s.mu.RUnlock()
	if !allowed {
		return false
	}
	if !hasListener {
		return true
	}
	return portStr == strconv.Itoa(activePort)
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
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "wails.localhost" {
		return true
	}
	portStr := u.Port()
	if portStr == "" {
		if u.Scheme == "https" {
			portStr = "443"
		} else {
			portStr = "80"
		}
	}
	if host == "127.0.0.1" || host == "localhost" || host == "::1" {
		return s.isAllowedLoopbackPort(portStr)
	}
	s.mu.RLock()
	ok := s.allowedHosts[host]
	hasListener := s.ln != nil
	activePort := s.port
	s.mu.RUnlock()
	if !ok {
		return false
	}
	if !hasListener {
		return true
	}
	return portStr == strconv.Itoa(activePort)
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
	conn       *websocket.Conn
	send       chan []byte
	isLoopback bool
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

func (h *wsHub) closeAllGraceful(forceAfter time.Duration) {
	var conns []*websocket.Conn
	h.mu.Lock()
	for c := range h.clients {
		delete(h.clients, c)
		close(c.send)
		conns = append(conns, c.conn)
	}
	h.mu.Unlock()
	if len(conns) > 0 && forceAfter > 0 {
		time.AfterFunc(forceAfter, func() {
			for _, conn := range conns {
				_ = conn.Close()
			}
		})
	}
}

func (h *wsHub) closeNonLoopback() {
	h.mu.Lock()
	for c := range h.clients {
		if !c.isLoopback {
			delete(h.clients, c)
			close(c.send)
			_ = c.conn.Close()
		}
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
