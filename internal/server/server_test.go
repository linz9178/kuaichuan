package server

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gorilla/websocket"
	"github.com/linz9178/kuaichuan/internal/hdc"
	"github.com/linz9178/kuaichuan/internal/store"
)

type stubUSB struct{}

func (stubUSB) Status() hdc.Status {
	return hdc.Status{
		State:        hdc.StateConnected,
		DeviceID:     "TEST_USB_DEV_01",
		OSVersion:    "MobileOS 1.0",
		Port:         18899,
		TunnelActive: true,
		PhoneURL:     "http://127.0.0.1:18899",
	}
}

func TestServerFullFlow(t *testing.T) {
	recvDir := t.TempDir()
	var srv *Server
	st, err := store.NewStore(recvDir, func(evt store.Event) {
		if srv != nil {
			srv.BroadcastEvent(evt.Type, evt)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mockFS := fstest.MapFS{
		"index.html": {Data: []byte("<html>PWA</html>")},
	}
	srv = New(18899, 4, st, stubUSB{}, mockFS)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Connect WebSocket to verify real-time push.
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/ws"
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial failed: %v", err)
	}
	defer wsConn.Close()

	// 2. Post text from phone.
	resp, err := http.Post(ts.URL+"/api/v1/text", "application/json", strings.NewReader(`{"text":"来自手机的测试文本"}`))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/text failed: resp=%v err=%v", resp, err)
	}
	resp.Body.Close()

	_ = wsConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, rawWS, err := wsConn.ReadMessage()
	if err != nil || !strings.Contains(string(rawWS), "item_added") {
		t.Fatalf("expected item_added ws event, got %q err=%v", string(rawWS), err)
	}

	// 3. Chunked upload + Range download verification.
	payload := bytes.Repeat([]byte("USB20-TEST-CHUNK-"), 90000) // ~1.53 MB
	chunkSize := 512 * 1024
	initBody, _ := json.Marshal(store.InitUploadRequest{
		ClientID:  "pwa-1",
		Filename:  "测试视频.mp4",
		Size:      int64(len(payload)),
		ChunkSize: chunkSize,
	})
	initResp, err := http.Post(ts.URL+"/api/v1/uploads/init", "application/json", bytes.NewReader(initBody))
	if err != nil || initResp.StatusCode != http.StatusOK {
		t.Fatalf("init upload failed: %v", err)
	}
	var initData store.InitUploadResponse
	_ = json.NewDecoder(initResp.Body).Decode(&initData)
	initResp.Body.Close()

	client := &http.Client{}
	for idx := 0; idx < initData.TotalChunks; idx++ {
		start := idx * chunkSize
		end := min(start+chunkSize, len(payload))
		req, _ := http.NewRequest(http.MethodPut, fmt.Sprintf("%s/api/v1/uploads/%s/chunks/%d", ts.URL, initData.UploadID, idx), bytes.NewReader(payload[start:end]))
		putResp, err := client.Do(req)
		if err != nil || putResp.StatusCode != http.StatusOK {
			t.Fatalf("PUT chunk %d failed: %v", idx, err)
		}
		putResp.Body.Close()
	}

	compResp, err := http.Post(ts.URL+"/api/v1/uploads/"+initData.UploadID+"/complete", "application/json", nil)
	if err != nil || compResp.StatusCode != http.StatusCreated {
		t.Fatalf("complete upload failed: %v", err)
	}
	var uploadedItem store.Item
	_ = json.NewDecoder(compResp.Body).Decode(&uploadedItem)
	compResp.Body.Close()

	// Verify localPath is redacted in public API response.
	if uploadedItem.LocalPath != "" {
		t.Fatalf("expected LocalPath redacted in public API, got %q", uploadedItem.LocalPath)
	}

	// Verify Range download works.
	rangeReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/items/"+uploadedItem.ID+"/download", nil)
	rangeReq.Header.Set("Range", "bytes=0-99")
	dlResp, err := client.Do(rangeReq)
	if err != nil || dlResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("expected 206 Partial Content, got %v err=%v", dlResp, err)
	}
	partBytes, _ := io.ReadAll(dlResp.Body)
	dlResp.Body.Close()
	if !bytes.Equal(partBytes, payload[:100]) {
		t.Fatalf("Range download content mismatch")
	}

	// 4. Folder streaming ZIP download.
	srcFolder := filepath.Join(t.TempDir(), "素材包")
	if err := os.MkdirAll(srcFolder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcFolder, "notes.txt"), []byte("hello harmony"), 0o644); err != nil {
		t.Fatal(err)
	}
	folderItem, err := st.AddLocalPath(srcFolder, store.DirPCToPhone)
	if err != nil {
		t.Fatal(err)
	}

	zipResp, err := http.Get(ts.URL + "/api/v1/items/" + folderItem.ID + "/download")
	if err != nil || zipResp.StatusCode != http.StatusOK {
		t.Fatalf("folder zip download failed: %v", err)
	}
	zipBytes, _ := io.ReadAll(zipResp.Body)
	zipResp.Body.Close()
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil || len(zr.File) != 1 || zr.File[0].Name != "notes.txt" {
		t.Fatalf("invalid streamed zip: err=%v files=%v", err, zr)
	}

	// Folder download should have marked it picked.
	updatedFolder, ok := st.GetItem(folderItem.ID)
	if !ok || !updatedFolder.Picked {
		t.Fatalf("expected folder item marked picked after download")
	}

	// 5. Batch download pending PC->Phone items + picked endpoint.
	extraFile := filepath.Join(t.TempDir(), "清单.txt")
	if err := os.WriteFile(extraFile, []byte("batch-item"), 0o644); err != nil {
		t.Fatal(err)
	}
	extraItem, err := st.AddLocalPath(extraFile, store.DirPCToPhone)
	if err != nil {
		t.Fatal(err)
	}
	textPC, err := st.AddText("待取文本", store.DirPCToPhone)
	if err != nil {
		t.Fatal(err)
	}
	pickResp, err := http.Post(ts.URL+"/api/v1/items/"+textPC.ID+"/picked", "application/json", nil)
	if err != nil || pickResp.StatusCode != http.StatusOK {
		t.Fatalf("POST picked failed: %v", err)
	}
	pickResp.Body.Close()

	batchResp, err := http.Get(ts.URL + "/api/v1/items/batch-download")
	if err != nil || batchResp.StatusCode != http.StatusOK {
		t.Fatalf("batch-download failed: %v", err)
	}
	batchBytes, _ := io.ReadAll(batchResp.Body)
	batchResp.Body.Close()
	bzr, err := zip.NewReader(bytes.NewReader(batchBytes), int64(len(batchBytes)))
	if err != nil || len(bzr.File) != 1 || bzr.File[0].Name != "清单.txt" {
		t.Fatalf("unexpected batch zip contents: err=%v files=%v", err, bzr)
	}
	if afterExtra, _ := st.GetItem(extraItem.ID); !afterExtra.Picked {
		t.Fatalf("expected extraItem marked picked after batch-download")
	}
}

func TestAutoPortFallbackAndHotRestart(t *testing.T) {
	// Occupy a random local port and ask Server to prefer that exact busy port.
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	busyPort := blocker.Addr().(*net.TCPAddr).Port

	st, err := store.NewStore(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv := New(busyPort, 4, st, stubUSB{}, nil)
	if err := srv.Start(); err != nil {
		t.Fatalf("expected auto-port Start to succeed when preferred port %d is busy, got: %v", busyPort, err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	if srv.Port() == busyPort || !srv.AutoAssigned() {
		t.Fatalf("expected server to shift off busyPort %d (got port=%d auto=%v)", busyPort, srv.Port(), srv.AutoAssigned())
	}

	// Verify health endpoint responds on the auto-selected port.
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/api/v1/health", srv.Port()))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("health check on auto port failed: resp=%v err=%v", resp, err)
	}
	resp.Body.Close()

	// Test hot Restart onto another port without full app restart.
	oldPort := srv.Port()
	newPort, _, err := srv.Restart(oldPort + 1)
	if err != nil {
		t.Fatalf("Restart failed: %v", err)
	}
	if newPort == oldPort {
		t.Fatalf("expected Restart to move to a different port, still %d", newPort)
	}
	resp2, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/api/v1/health", newPort))
	if err != nil || resp2.StatusCode != http.StatusOK {
		t.Fatalf("health check after Restart failed: resp=%v err=%v", resp2, err)
	}
	resp2.Body.Close()

	// Verify origin filtering rejects arbitrary LAN hosts unless dynamically allowed.
	if srv.isAllowedOrigin("http://192.168.99.5:18899") {
		t.Fatalf("unexpectedly allowed unregistered origin")
	}
	if !srv.isAllowedOrigin("http://127.0.0.1:18899") || !srv.isAllowedOrigin("wails://wails") {
		t.Fatalf("loopback and wails origins must always be allowed")
	}
}

func TestServerSecurityHeadersHEADAndMissingFiles(t *testing.T) {
	recvDir := t.TempDir()
	st, err := store.NewStore(recvDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mockFS := fstest.MapFS{
		"index.html": {Data: []byte("<html>PWA</html>")},
		"app.js":     {Data: []byte("console.log('ok');")},
		"style.css":  {Data: []byte("body{}")},
	}
	srv := New(18899, 4, st, stubUSB{}, mockFS)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Mobile JS/CSS must disable HTTP caching so version upgrades never serve stale scripts.
	for _, asset := range []string{"/app.js", "/style.css"} {
		resp, err := http.Get(ts.URL + asset)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Fatalf("expected Cache-Control=no-store for %s, got %q", asset, got)
		}
	}

	// 2. Preview endpoint must include sandbox CSP and nosniff (mitigates SVG/HTML XSS).
	svgPath := filepath.Join(t.TempDir(), "diagram.svg")
	if err := os.WriteFile(svgPath, []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`), 0o644); err != nil {
		t.Fatal(err)
	}
	svgItem, err := st.AddLocalPath(svgPath, store.DirPCToPhone)
	if err != nil {
		t.Fatal(err)
	}
	prevResp, err := http.Get(ts.URL + "/api/v1/items/" + svgItem.ID + "/preview")
	if err != nil {
		t.Fatal(err)
	}
	prevResp.Body.Close()
	if prevResp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("expected X-Content-Type-Options=nosniff, got %q", prevResp.Header.Get("X-Content-Type-Options"))
	}
	if !strings.Contains(prevResp.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("expected sandbox CSP on preview, got %q", prevResp.Header.Get("Content-Security-Policy"))
	}

	// 3. HEAD requests must NOT mark items picked and must NOT stream folder/batch ZIP bodies.
	folderDir := filepath.Join(t.TempDir(), "素材")
	if err := os.MkdirAll(folderDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folderDir, "a.txt"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	folderItem, err := st.AddLocalPath(folderDir, store.DirPCToPhone)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{
		ts.URL + "/api/v1/items/" + svgItem.ID + "/download",
		ts.URL + "/api/v1/items/" + folderItem.ID + "/download",
		ts.URL + "/api/v1/items/batch-download",
	} {
		headResp, err := http.Head(u)
		if err != nil || headResp.StatusCode != http.StatusOK {
			t.Fatalf("HEAD %s failed: resp=%v err=%v", u, headResp, err)
		}
		headBody, _ := io.ReadAll(headResp.Body)
		headResp.Body.Close()
		if len(headBody) != 0 {
			t.Fatalf("HEAD %s returned non-empty body (%d bytes)", u, len(headBody))
		}
	}
	if got, _ := st.GetItem(svgItem.ID); got.Picked {
		t.Fatalf("HEAD must not mark file item picked")
	}
	if got, _ := st.GetItem(folderItem.ID); got.Picked {
		t.Fatalf("HEAD must not mark folder item picked")
	}

	// 4. Vanished folder and vanished batch targets must return 404 (not empty 200 ZIP).
	_ = os.RemoveAll(folderDir)
	_ = os.Remove(svgPath)

	missingFolderResp, err := http.Get(ts.URL + "/api/v1/items/" + folderItem.ID + "/download")
	if err != nil {
		t.Fatal(err)
	}
	missingFolderResp.Body.Close()
	if missingFolderResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for deleted folder, got %d", missingFolderResp.StatusCode)
	}

	missingBatchResp, err := http.Get(ts.URL + "/api/v1/items/batch-download")
	if err != nil {
		t.Fatal(err)
	}
	missingBatchResp.Body.Close()
	if missingBatchResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for batch download when all targets vanished, got %d", missingBatchResp.StatusCode)
	}
	if got, _ := st.GetItem(folderItem.ID); got.Picked {
		t.Fatalf("vanished folder must not be marked picked")
	}
}
