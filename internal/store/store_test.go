package store

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

func TestST01ResumeTruncatedPartRejectsOutOfBoundsAndNoZeroFill(t *testing.T) {
	recvDir := t.TempDir()
	var (
		evtMu  sync.Mutex
		events []Event
	)
	st, err := NewStore(recvDir, func(evt Event) {
		evtMu.Lock()
		events = append(events, evt)
		evtMu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}

	chunkSize := 1024
	payload := bytes.Repeat([]byte("ABCD"), 512) // 2048 bytes = 2 chunks
	req := InitUploadRequest{
		ClientID:  "phone-st01",
		Filename:  "integrity.bin",
		Size:      int64(len(payload)),
		ChunkSize: chunkSize,
	}
	init1, err := st.InitUpload(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteChunk(init1.UploadID, 0, payload[:chunkSize]); err != nil {
		t.Fatal(err)
	}
	st.Close()

	// Truncate .part to half of chunk 0 while .json still records chunk 0 done.
	partPath := filepath.Join(recvDir, ".kuaichuan_tmp", init1.UploadID+".part")
	if err := os.Truncate(partPath, 512); err != nil {
		t.Fatal(err)
	}

	st2, err := NewStore(recvDir, func(evt Event) {
		evtMu.Lock()
		events = append(events, evt)
		evtMu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	init2, err := st2.InitUpload(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(init2.UploadedChunks) != 0 {
		t.Fatalf("expected truncated chunk 0 to be rejected on resume, got %v", init2.UploadedChunks)
	}

	// Write both chunks properly, then externally truncate .part before CompleteUpload.
	if _, err := st2.WriteChunk(init2.UploadID, 0, payload[:chunkSize]); err != nil {
		t.Fatal(err)
	}
	if _, err := st2.WriteChunk(init2.UploadID, 1, payload[chunkSize:]); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(partPath, 1500); err != nil {
		t.Fatal(err)
	}
	if _, err := st2.CompleteUpload(init2.UploadID); err == nil {
		t.Fatalf("expected CompleteUpload to fail instead of zero-filling short .part file")
	}

	// Verify ST-07: failure emitted upload_progress with status=error so desktop clears the card.
	evtMu.Lock()
	sawError := false
	for _, ev := range events {
		if ev.Type == "upload_progress" && ev.Upload != nil && ev.Upload.UploadID == init2.UploadID && ev.Upload.Status == UploadStatusError {
			sawError = true
			break
		}
	}
	evtMu.Unlock()
	if !sawError {
		t.Fatalf("expected upload_progress error event on CompleteUpload failure")
	}
}

func TestST03AndST04ConcurrentInitWriteCancelComplete(t *testing.T) {
	recvDir := t.TempDir()
	st, err := NewStore(recvDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	payload := bytes.Repeat([]byte("CONC"), 512) // 2048 bytes
	req := InitUploadRequest{
		ClientID:  "phone-conc",
		Filename:  "race.bin",
		Size:      int64(len(payload)),
		ChunkSize: 1024,
	}

	// 12 concurrent InitUpload calls for the same file must serialize cleanly without temp-file races.
	const n = 12
	var wg sync.WaitGroup
	ids := make([]string, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			resp, err := st.InitUpload(req)
			ids[idx] = resp.UploadID
			errs[idx] = err
		}(i)
	}
	wg.Wait()
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent InitUpload[%d] failed: %v", i, errs[i])
		}
		if ids[i] == "" || ids[i] != ids[0] {
			t.Fatalf("mismatched uploadID[%d]: %q vs %q", i, ids[i], ids[0])
		}
	}

	// Write both chunks and race CompleteUpload against CancelUpload.
	if _, err := st.WriteChunk(ids[0], 0, payload[:1024]); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteChunk(ids[0], 1, payload[1024:]); err != nil {
		t.Fatal(err)
	}

	var compItem Item
	var compErr, cancelErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		compItem, compErr = st.CompleteUpload(ids[0])
	}()
	go func() {
		defer wg.Done()
		cancelErr = st.CancelUpload(ids[0])
	}()
	wg.Wait()

	// Exactly one outcome must win cleanly: if complete succeeded, output file must exist intact.
	if compErr == nil {
		got, err := os.ReadFile(compItem.LocalPath)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("completed upload file missing or corrupted after concurrent cancel: err=%v", err)
		}
		if !compItem.ManagedFile {
			t.Fatalf("expected completed upload item to be marked ManagedFile=true")
		}
	} else if cancelErr != nil {
		t.Fatalf("both CompleteUpload (%v) and CancelUpload (%v) failed unexpectedly", compErr, cancelErr)
	}
}

func TestST10DeleteItemProtectsUnmanagedFilesInsideReceiveDir(t *testing.T) {
	recvDir := t.TempDir()
	st, err := NewStore(recvDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Unmanaged PC source file placed directly inside receiveDir must NEVER be deleted by DeleteItem(_, true).
	pcOriginal := filepath.Join(recvDir, "user_source.txt")
	if err := os.WriteFile(pcOriginal, []byte("precious original"), 0o644); err != nil {
		t.Fatal(err)
	}
	unmanagedItem, err := st.AddLocalPath(pcOriginal, DirPCToPhone)
	if err != nil {
		t.Fatal(err)
	}
	if unmanagedItem.ManagedFile {
		t.Fatalf("AddLocalPath must not mark source file as ManagedFile")
	}
	if !st.DeleteItem(unmanagedItem.ID, true) {
		t.Fatalf("DeleteItem should remove history entry")
	}
	if _, err := os.Stat(pcOriginal); err != nil {
		t.Fatalf("PC original inside receiveDir must NEVER be deleted: %v", err)
	}

	// Managed file created by Kuaichuan itself CAN be deleted when deleteFromDisk=true.
	imgItem, err := st.AddImageBytes("shot.png", "image/png", []byte{0x89, 0x50, 0x4E, 0x47}, DirPCToPhone)
	if err != nil {
		t.Fatal(err)
	}
	if !imgItem.ManagedFile {
		t.Fatalf("AddImageBytes should mark ManagedFile=true")
	}
	if !st.DeleteItem(imgItem.ID, true) {
		t.Fatalf("DeleteItem should remove managed image entry")
	}
	if _, err := os.Stat(imgItem.LocalPath); !os.IsNotExist(err) {
		t.Fatalf("expected managed image file removed from disk, err=%v", err)
	}
}

func TestNET01ZipStreamAbortsWithoutCentralDirectoryOnError(t *testing.T) {
	dir := t.TempDir()
	okFile := filepath.Join(dir, "good.txt")
	missingFile := filepath.Join(dir, "missing.txt")
	if err := os.WriteFile(okFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	err := StreamBatchZip(&buf, []Item{
		{ID: "1", Kind: KindFile, Name: "good.txt", LocalPath: okFile},
		{ID: "2", Kind: KindFile, Name: "missing.txt", LocalPath: missingFile},
	})
	if err == nil {
		t.Fatalf("expected StreamBatchZip to return error when an item is missing")
	}
	// Crucial NET-01 guarantee: partial output must NOT contain a valid central directory.
	if _, zErr := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len())); zErr == nil {
		t.Fatalf("broken StreamBatchZip output must NOT parse as a valid ZIP archive")
	}
}

func TestNET02RootDirectorySymlinkOrJunctionPackagesRealFiles(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real_folder")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "inside.txt"), []byte("linked-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(base, "linked_folder")
	if err := os.Symlink(realDir, linkDir); err != nil {
		if runtime.GOOS == "windows" {
			// Directory junction works without elevated symlink privilege on Windows.
			if out, jErr := exec.Command("cmd", "/c", "mklink", "/J", linkDir, realDir).CombinedOutput(); jErr != nil {
				t.Skipf("unable to create symlink or junction: %v (%s)", jErr, string(out))
			}
		} else {
			t.Skipf("unable to create symlink: %v", err)
		}
	}

	st, err := NewStore(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	it, err := st.AddLocalPath(linkDir, DirPCToPhone)
	if err != nil {
		t.Fatal(err)
	}
	if it.Kind != KindFolder || it.FileCount != 1 || it.Size != int64(len("linked-data")) {
		t.Fatalf("expected root symlink/junction folder measured with 1 file, got %+v", it)
	}

	var buf bytes.Buffer
	if err := StreamFolderZip(&buf, it.LocalPath); err != nil {
		t.Fatalf("StreamFolderZip on root symlink/junction failed: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil || len(zr.File) != 1 || zr.File[0].Name != "inside.txt" {
		t.Fatalf("expected inside.txt inside zipped symlink/junction folder, err=%v files=%+v", err, zr)
	}
}

func TestST02ST05ST06AndST12StorageReliability(t *testing.T) {
	// ST-12: Windows reserved filenames with compound extensions, trailing space before dot, superscripts, and CONIN$.
	reservedCases := map[string]string{
		"NUL.tar.gz": "_NUL.tar.gz",
		"CON .txt":   "_CON .txt",
		"COM¹.txt":   "_COM¹.txt",
		"CONIN$":     "_CONIN$",
	}
	for in, want := range reservedCases {
		if got := SanitizeFilename(in); got != want {
			t.Fatalf("SanitizeFilename(%q) = %q, want %q", in, got, want)
		}
	}

	recvDir := t.TempDir()
	st, err := NewStore(recvDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// ST-05: overflow-safe chunk count rejection (MaxInt64 / 1KB exceeds maxTotalChunks without int64 overflow panic).
	if _, err := st.InitUpload(InitUploadRequest{
		ClientID:  "c1",
		Filename:  "huge.bin",
		Size:      math.MaxInt64,
		ChunkSize: 1024,
	}); err == nil {
		t.Fatalf("expected oversized chunk count rejected cleanly")
	}

	// ST-02: distinct fingerprint creates distinct uploadID even with same metadata; already-done WriteChunk is idempotent.
	p1 := bytes.Repeat([]byte("A"), 2048)
	p2 := bytes.Repeat([]byte("B"), 2048)
	u1, err := st.InitUpload(InitUploadRequest{ClientID: "c1", AttemptID: "att-1", Fingerprint: "fp-a", Filename: "dup.bin", Size: 2048, ChunkSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	u2, err := st.InitUpload(InitUploadRequest{ClientID: "c1", AttemptID: "att-2", Fingerprint: "fp-b", Filename: "dup.bin", Size: 2048, ChunkSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if u1.UploadID == u2.UploadID {
		t.Fatalf("different fingerprints must yield distinct uploadIDs")
	}

	if _, err := st.WriteChunk(u1.UploadID, 0, p1[:1024]); err != nil {
		t.Fatal(err)
	}
	// Conflicting replay of already-acked chunk 0 must NOT overwrite bytes on disk.
	if _, err := st.WriteChunk(u1.UploadID, 0, bytes.Repeat([]byte("Z"), 1024)); err != nil {
		t.Fatalf("idempotent replay of completed chunk should succeed without error: %v", err)
	}
	if _, err := st.WriteChunk(u1.UploadID, 1, p1[1024:]); err != nil {
		t.Fatal(err)
	}
	it1, err := st.CompleteUpload(u1.UploadID)
	if err != nil {
		t.Fatal(err)
	}
	got1, _ := os.ReadFile(it1.LocalPath)
	if !bytes.Equal(got1, p1) {
		t.Fatalf("completed chunk 0 must preserve original bytes on duplicate WriteChunk")
	}

	// ST-06: retrying InitUpload with the same AttemptID after CompleteUpload returns existing receipt instead of duplicating.
	reinit, err := st.InitUpload(InitUploadRequest{ClientID: "c1", AttemptID: "att-1", Fingerprint: "fp-a", Filename: "dup.bin", Size: 2048, ChunkSize: 1024})
	if err != nil || reinit.CompletedItem == nil || reinit.CompletedItem.ID != it1.ID {
		t.Fatalf("expected CompletedItem receipt on same AttemptID retry, got %+v err=%v", reinit, err)
	}
	// Second u2 upload still completes normally as "(1)" without clobbering it1 (ST-11).
	if _, err := st.WriteChunk(u2.UploadID, 0, p2[:1024]); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteChunk(u2.UploadID, 1, p2[1024:]); err != nil {
		t.Fatal(err)
	}
	it2, err := st.CompleteUpload(u2.UploadID)
	if err != nil || it2.LocalPath == it1.LocalPath {
		t.Fatalf("expected second distinct file saved safely alongside first, got it2=%+v err=%v", it2, err)
	}
}

func TestST07IdleReaperST09MigrationAndWEB03Eviction(t *testing.T) {
	base := t.TempDir()
	recvA := filepath.Join(base, "recvA")
	recvB := filepath.Join(base, "recvB")
	indexPath := filepath.Join(base, "appdata", "items.json")

	// Seed legacy index in recvA with a text item before Store boot to test ST-09 one-time migration.
	stLegacy, err := NewStore(recvA, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stLegacy.AddText("legacy note", DirPCToPhone); err != nil {
		t.Fatal(err)
	}
	stLegacy.Close()

	var (
		evtMu  sync.Mutex
		events []Event
	)
	st, err := NewStoreWithIndex(recvA, indexPath, func(evt Event) {
		evtMu.Lock()
		events = append(events, evt)
		evtMu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if items := st.Items(); len(items) != 1 || items[0].Text != "legacy note" {
		t.Fatalf("expected migrated legacy item in indexPath store, got %+v", items)
	}
	if _, err := os.Stat(indexPath); err != nil {
		t.Fatalf("expected index.json created at %s: %v", indexPath, err)
	}

	// Switching receive dir must preserve items cleanly in appdata index without polluting recvB.
	if err := st.SetReceiveDir(recvB); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(recvB, ".kuaichuan_items.json")); !os.IsNotExist(err) {
		t.Fatalf("expected no .kuaichuan_items.json written inside recvB when dedicated indexPath is used")
	}

	// ST-07 idle reaper: idle session closes .part handle, clears active map, emits paused event, and stays resumable.
	st.mu.Lock()
	st.idleTTL = 10 * time.Millisecond
	st.mu.Unlock()
	req := InitUploadRequest{ClientID: "idle-c", Filename: "idle.bin", Size: 2048, ChunkSize: 1024}
	initIdle, err := st.InitUpload(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteChunk(initIdle.UploadID, 0, bytes.Repeat([]byte("I"), 1024)); err != nil {
		t.Fatal(err)
	}
	st.reapIdleUploads(time.Now().Add(time.Second))
	if ups := st.Uploads(); len(ups) != 0 {
		t.Fatalf("expected reaped idle upload removed from active uploads, got %+v", ups)
	}
	resumed, err := st.InitUpload(req)
	if err != nil || len(resumed.UploadedChunks) != 1 || resumed.UploadedChunks[0] != 0 {
		t.Fatalf("expected reaped session still resumable from disk, got %+v err=%v", resumed, err)
	}

	// WEB-02 & WEB-03: adding past maxItemsKept emits item_deleted for evicted entries and bumps monotonic version.
	_, v0 := st.ItemsWithVersion()
	for i := 0; i < maxItemsKept+2; i++ {
		if _, err := st.AddText(fmt.Sprintf("msg-%d", i), DirPCToPhone); err != nil {
			t.Fatal(err)
		}
	}
	_, v1 := st.ItemsWithVersion()
	if v1 <= v0 {
		t.Fatalf("expected itemsVersion monotonic increase (%d -> %d)", v0, v1)
	}
	evtMu.Lock()
	deletedCount := 0
	for _, ev := range events {
		if ev.Type == "item_deleted" && ev.Version > 0 {
			deletedCount++
		}
	}
	evtMu.Unlock()
	if deletedCount < 3 {
		t.Fatalf("expected >=3 eviction item_deleted events, got %d", deletedCount)
	}
}
