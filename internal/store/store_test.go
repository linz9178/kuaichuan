package store

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestSanitizeFilename(t *testing.T) {
	cases := map[string]string{
		`../../evil.txt`:       "evil.txt",
		`C:\fakepath\测试:1?.mp4`: "测试_1_.mp4",
		`...`:                  "unnamed_file",
		`CON.txt`:              "_CON.txt",
	}
	for in, want := range cases {
		if got := SanitizeFilename(in); got != want {
			t.Fatalf("SanitizeFilename(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestChunkedResumableConcurrentUpload(t *testing.T) {
	recvDir := t.TempDir()
	st, err := NewStore(recvDir, nil)
	if err != nil {
		t.Fatal(err)
	}

	payload := bytes.Repeat([]byte("HarmonyOS7-USB-Fast-Relay-"), 150000) // ~3.9MB
	chunkSize := 1024 * 1024                                             // 1MB
	req := InitUploadRequest{
		ClientID:     "phone-1",
		Filename:     `..\测试视频.mp4`,
		Size:         int64(len(payload)),
		LastModified: 1700000000,
		ChunkSize:    chunkSize,
		MimeType:     "video/mp4",
	}

	init1, err := st.InitUpload(req)
	if err != nil {
		t.Fatal(err)
	}
	if init1.Filename != "测试视频.mp4" || init1.TotalChunks != 4 {
		t.Fatalf("unexpected init1: %+v", init1)
	}

	// Upload chunks 2 and 0 out-of-order first.
	for _, idx := range []int{2, 0} {
		start := idx * chunkSize
		end := min(start+chunkSize, len(payload))
		if _, err := st.WriteChunk(init1.UploadID, idx, payload[start:end]); err != nil {
			t.Fatalf("WriteChunk(%d) failed: %v", idx, err)
		}
	}

	// Simulate app restart / resume with a brand-new Store pointing at recvDir.
	st.Close()
	st2, err := NewStore(recvDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	init2, err := st2.InitUpload(req)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(init2.UploadedChunks, 0) || !slices.Contains(init2.UploadedChunks, 2) || len(init2.UploadedChunks) != 2 {
		t.Fatalf("expected resumed chunks [0, 2], got %v", init2.UploadedChunks)
	}

	// Upload remaining chunks 1 and 3 concurrently.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, idx := range []int{1, 3} {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			start := i * chunkSize
			end := min(start+chunkSize, len(payload))
			_, err := st2.WriteChunk(init2.UploadID, i, payload[start:end])
			errs <- err
		}(idx)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent WriteChunk error: %v", err)
		}
	}

	it, err := st2.CompleteUpload(init2.UploadID)
	if err != nil {
		t.Fatalf("CompleteUpload failed: %v", err)
	}
	wantHash := sha256.Sum256(payload)
	if it.SHA256 != hex.EncodeToString(wantHash[:]) {
		t.Fatalf("SHA256 mismatch: got %s", it.SHA256)
	}

	gotBytes, err := os.ReadFile(it.LocalPath)
	if err != nil || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("final file content mismatch, err=%v", err)
	}
}

func TestStreamFolderZipAndPersistence(t *testing.T) {
	recvDir := t.TempDir()
	srcDir := filepath.Join(t.TempDir(), "旅行照片")
	subDir := filepath.Join(srcDir, "高清原图")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "说明.txt"), []byte("USB有线快传测试"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "sample.bin"), []byte{1, 2, 3, 4, 5}, 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := NewStore(recvDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	folderItem, err := st.AddLocalPath(srcDir, DirPCToPhone)
	if err != nil {
		t.Fatal(err)
	}
	if folderItem.Kind != KindFolder || folderItem.FileCount != 2 {
		t.Fatalf("unexpected folder item: %+v", folderItem)
	}

	var buf bytes.Buffer
	if err := StreamFolderZip(&buf, folderItem.LocalPath); err != nil {
		t.Fatalf("StreamFolderZip failed: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatalf("zip.NewReader failed: %v", err)
	}

	files := make(map[string]string)
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		files[f.Name] = string(b)
	}
	if files["说明.txt"] != "USB有线快传测试" {
		t.Fatalf("missing or corrupted 说明.txt: %+v", files)
	}
	if files["高清原图/sample.bin"] != string([]byte{1, 2, 3, 4, 5}) {
		t.Fatalf("missing or corrupted nested file: %+v", files)
	}

	// Verify persistence across Store reload + DeleteItem safety on PC source folder.
	stReload, err := NewStore(recvDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(stReload.Items()) != 1 {
		t.Fatalf("expected 1 persisted item, got %d", len(stReload.Items()))
	}
	stReload.DeleteItem(folderItem.ID, true)
	if _, err := os.Stat(srcDir); err != nil {
		t.Fatalf("source folder outside receiveDir must NEVER be deleted: %v", err)
	}
}

func TestMarkPickedAndStreamBatchZip(t *testing.T) {
	recvDir := t.TempDir()
	st, err := NewStore(recvDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	workDir := t.TempDir()
	f1 := filepath.Join(workDir, "报告.txt")
	if err := os.WriteFile(f1, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(workDir, "图集")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "a.bin"), []byte{9, 8, 7}, 0o644); err != nil {
		t.Fatal(err)
	}

	it1, err := st.AddLocalPath(f1, DirPCToPhone)
	if err != nil {
		t.Fatal(err)
	}
	it2, err := st.AddLocalPath(sub, DirPCToPhone)
	if err != nil {
		t.Fatal(err)
	}
	itText, err := st.AddText("纯文本", DirPCToPhone)
	if err != nil {
		t.Fatal(err)
	}

	pending := st.PendingPCToPhoneFiles()
	if len(pending) != 2 {
		t.Fatalf("expected 2 pending file/folder items, got %d", len(pending))
	}

	var buf bytes.Buffer
	if err := StreamBatchZip(&buf, pending); err != nil {
		t.Fatalf("StreamBatchZip failed: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatalf("zip.NewReader failed: %v", err)
	}
	got := map[string]bool{}
	for _, f := range zr.File {
		got[f.Name] = true
	}
	if !got["报告.txt"] || !got["图集/a.bin"] {
		t.Fatalf("unexpected batch zip entries: %+v", got)
	}

	st.MarkMultiplePicked([]string{it1.ID, it2.ID})
	if len(st.PendingPCToPhoneFiles()) != 0 {
		t.Fatalf("expected 0 pending files after MarkMultiplePicked")
	}

	updatedText, ok := st.MarkPicked(itText.ID)
	if !ok || !updatedText.Picked || updatedText.PickedAt == nil {
		t.Fatalf("expected text item marked picked, got %+v ok=%v", updatedText, ok)
	}
}

func TestDeduplicateLocalPathAndCleanStaleTemp(t *testing.T) {
	recvDir := t.TempDir()
	tmpDir := filepath.Join(recvDir, ".kuaichuan_tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	staleFile := filepath.Join(tmpDir, "old.part")
	freshFile := filepath.Join(tmpDir, "fresh.part")
	if err := os.WriteFile(staleFile, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(freshFile, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-10 * 24 * time.Hour)
	if err := os.Chtimes(staleFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	st, err := NewStore(recvDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
		t.Fatalf("expected stale partial file to be cleaned on startup, err=%v", err)
	}
	if _, err := os.Stat(freshFile); err != nil {
		t.Fatalf("expected fresh partial file to remain for resume, err=%v", err)
	}

	doc := filepath.Join(t.TempDir(), "姓名-学号.docx")
	if err := os.WriteFile(doc, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	it1, err := st.AddLocalPath(doc, DirPCToPhone)
	if err != nil {
		t.Fatal(err)
	}
	st.MarkPicked(it1.ID)

	// Re-dropping the same file after editing should replace the old card, reset Picked, and refresh Size.
	if err := os.WriteFile(doc, []byte("v2-updated-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	it2, err := st.AddLocalPath(doc, DirPCToPhone)
	if err != nil {
		t.Fatal(err)
	}
	items := st.Items()
	if len(items) != 1 {
		t.Fatalf("expected deduplicated 1 item, got %d", len(items))
	}
	if items[0].ID != it2.ID || items[0].Picked || items[0].Size != int64(len("v2-updated-content")) {
		t.Fatalf("unexpected refreshed item: %+v", items[0])
	}
}

func TestUploadEdgeCasesImageExtAndSubPathSafety(t *testing.T) {
	recvDir := t.TempDir()
	st, err := NewStore(recvDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 1. 0-byte upload succeeds and double CompleteUpload is safely rejected.
	initEmpty, err := st.InitUpload(InitUploadRequest{
		ClientID:  "phone-empty",
		Filename:  "empty.txt",
		Size:      0,
		ChunkSize: 1024,
	})
	if err != nil || initEmpty.TotalChunks != 0 {
		t.Fatalf("expected 0-chunk init for empty file, got %+v err=%v", initEmpty, err)
	}
	if _, err := st.CompleteUpload(initEmpty.UploadID); err != nil {
		t.Fatalf("empty file CompleteUpload failed: %v", err)
	}
	if _, err := st.CompleteUpload(initEmpty.UploadID); err == nil {
		t.Fatalf("expected second CompleteUpload to fail cleanly")
	}

	// 2. Cancelled upload rejects subsequent WriteChunk and leaves no .json/.part artifacts.
	initCancel, err := st.InitUpload(InitUploadRequest{
		ClientID:  "phone-cancel",
		Filename:  "cancel.bin",
		Size:      2048,
		ChunkSize: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CancelUpload(initCancel.UploadID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteChunk(initCancel.UploadID, 0, make([]byte, 1024)); err == nil {
		t.Fatalf("expected WriteChunk after CancelUpload to fail")
	}
	if _, err := os.Stat(filepath.Join(recvDir, ".kuaichuan_tmp", initCancel.UploadID+".json")); !os.IsNotExist(err) {
		t.Fatalf("cancelled upload metadata should not exist")
	}

	// 3. JPEG clipboard/image bytes always get .jpg extension (never Windows .jfif).
	imgItem, err := st.AddImageBytes("photo", "image/jpeg", []byte{0xFF, 0xD8, 0xFF, 0xD9}, DirPCToPhone)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Ext(imgItem.Name) != ".jpg" {
		t.Fatalf("expected .jpg extension for image/jpeg, got %q", imgItem.Name)
	}

	// 4. isSubPath must reject base == target so receiveDir itself can never be deleted.
	if isSubPath(recvDir, recvDir) {
		t.Fatalf("isSubPath(base, base) must be false")
	}
	if !isSubPath(recvDir, filepath.Join(recvDir, "clips", "a.png")) {
		t.Fatalf("expected nested clip file to be a sub-path")
	}
}
