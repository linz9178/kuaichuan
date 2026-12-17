//go:build windows

package clipboard

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

const (
	cfUnicodeText  = 13
	cfDIB          = 8
	cfHDrop        = 15
	gmemMoveable   = 0x0002
	gmemZeroInit   = 0x0040
	dropEffectCopy = 1
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")

	procGetClipboardSequenceNumber = user32.NewProc("GetClipboardSequenceNumber")
	procOpenClipboard              = user32.NewProc("OpenClipboard")
	procCloseClipboard             = user32.NewProc("CloseClipboard")
	procEmptyClipboard             = user32.NewProc("EmptyClipboard")
	procGetClipboardData           = user32.NewProc("GetClipboardData")
	procSetClipboardData           = user32.NewProc("SetClipboardData")
	procIsClipboardFormatAvailable = user32.NewProc("IsClipboardFormatAvailable")
	procRegisterClipboardFormatW   = user32.NewProc("RegisterClipboardFormatW")
	procCreateWindowExW            = user32.NewProc("CreateWindowExW")
	procDestroyWindow              = user32.NewProc("DestroyWindow")

	procGlobalAlloc   = kernel32.NewProc("GlobalAlloc")
	procGlobalFree    = kernel32.NewProc("GlobalFree")
	procGlobalLock    = kernel32.NewProc("GlobalLock")
	procGlobalUnlock  = kernel32.NewProc("GlobalUnlock")
	procGlobalSize    = kernel32.NewProc("GlobalSize")
	procRtlMoveMemory = kernel32.NewProc("RtlMoveMemory")

	procDragQueryFileW = shell32.NewProc("DragQueryFileW")

	errClipboardBusy  = errors.New("无法访问系统剪贴板")
	errClipboardEmpty = errors.New("剪贴板中没有可发送的文本、图片或文件")
)

const hwndMessage = ^uintptr(2) // (HWND)-3

func getClipboardSeq() uint32 {
	ret, _, _ := procGetClipboardSequenceNumber.Call()
	return uint32(ret)
}

// Start begins polling Windows clipboard sequence changes every 350ms.
func (w *Watcher) Start() {
	w.mu.Lock()
	if w.stopped || w.started {
		w.mu.Unlock()
		return
	}
	w.started = true
	w.lastSeq = getClipboardSeq()
	w.wg.Add(1)
	w.mu.Unlock()

	go func() {
		defer w.wg.Done()
		ticker := time.NewTicker(350 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-w.stopCh:
				return
			case <-ticker.C:
				w.checkOnce()
			}
		}
	}()
}

// Stop halts clipboard polling with a bounded wait so shutdown cannot hang on external callbacks.
func (w *Watcher) Stop() {
	w.mu.Lock()
	w.stopped = true
	w.mu.Unlock()

	w.stopOnce.Do(func() {
		close(w.stopCh)
	})
	done := make(chan struct{})
	go func() {
		w.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}

type rawClipboardSnapshot struct {
	kind  string
	paths []string
	dib   []byte
	text  string
}

func (w *Watcher) checkOnce() {
	seq := getClipboardSeq()
	w.mu.Lock()
	enabled := w.enabled
	prevSeq := w.lastSeq
	if seq == 0 || seq == prevSeq {
		w.mu.Unlock()
		return
	}
	if w.ignoreSeq != 0 && seq == w.ignoreSeq {
		w.ignoreSeq = 0
		w.lastSeq = seq
		w.retrySeq = 0
		w.retryCount = 0
		w.mu.Unlock()
		return
	}
	w.mu.Unlock()

	if !enabled {
		w.mu.Lock()
		w.lastSeq = seq
		w.retrySeq = 0
		w.retryCount = 0
		w.mu.Unlock()
		return
	}

	raw, err := w.readRawSnapshot()
	if errors.Is(err, errClipboardBusy) {
		w.mu.Lock()
		if w.retrySeq != seq {
			w.retrySeq = seq
			w.retryCount = 1
		} else {
			w.retryCount++
			if w.retryCount >= 3 {
				w.lastSeq = seq
				w.retrySeq = 0
				w.retryCount = 0
			}
		}
		w.mu.Unlock()
		return
	}

	w.mu.Lock()
	w.lastSeq = seq
	w.retrySeq = 0
	w.retryCount = 0
	w.mu.Unlock()

	if err != nil {
		return
	}

	// Decode heavy CF_DIB -> PNG and compute digest completely outside clipMu and OS clipboard lock.
	payload, err := decodeRawSnapshot(raw)
	if err != nil {
		return
	}
	digest := payloadDigest(payload)
	if digest == "" {
		return
	}

	w.mu.Lock()
	if w.isSelfSuppressedLocked(time.Now(), digest) {
		w.mu.Unlock()
		return
	}
	cb := w.onCapture
	w.mu.Unlock()

	if cb != nil {
		cb(payload)
	}
}

// ReadCurrent reads the current Windows clipboard content (files, screenshot image, or text).
func (w *Watcher) ReadCurrent() (Payload, error) {
	raw, err := w.readRawSnapshot()
	if err != nil {
		return Payload{}, err
	}
	return decodeRawSnapshot(raw)
}

// ReadFilesOnly reads CF_HDROP file/folder paths if currently present on the Windows clipboard.
func (w *Watcher) ReadFilesOnly() ([]string, error) {
	w.clipMu.Lock()
	defer w.clipMu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if !openClipboardWithRetry(0) {
		return nil, errClipboardBusy
	}
	defer procCloseClipboard.Call()

	if hasFormat(cfHDrop) {
		return readHDropLocked(), nil
	}
	return nil, nil
}

func (w *Watcher) readRawSnapshot() (rawClipboardSnapshot, error) {
	w.clipMu.Lock()
	defer w.clipMu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if !openClipboardWithRetry(0) {
		return rawClipboardSnapshot{}, errClipboardBusy
	}
	defer procCloseClipboard.Call()

	if hasFormat(cfHDrop) {
		if paths := readHDropLocked(); len(paths) > 0 {
			return rawClipboardSnapshot{kind: KindFiles, paths: paths}, nil
		}
	}

	if hasFormat(cfDIB) {
		if dib := readGlobalBytesLocked(cfDIB); len(dib) > 0 {
			return rawClipboardSnapshot{kind: KindImage, dib: dib}, nil
		}
	}

	if hasFormat(cfUnicodeText) {
		if raw := readGlobalBytesLocked(cfUnicodeText); len(raw) >= 2 {
			text := decodeUTF16Z(raw)
			if strings.TrimSpace(text) != "" {
				return rawClipboardSnapshot{kind: KindText, text: text}, nil
			}
		}
	}

	return rawClipboardSnapshot{}, errClipboardEmpty
}

func decodeRawSnapshot(raw rawClipboardSnapshot) (Payload, error) {
	switch raw.kind {
	case KindFiles:
		return Payload{Kind: KindFiles, Paths: raw.paths}, nil
	case KindImage:
		pngBytes, err := DecodeDIBToPNG(raw.dib)
		if err != nil {
			return Payload{}, err
		}
		return Payload{Kind: KindImage, PNG: pngBytes}, nil
	case KindText:
		return Payload{Kind: KindText, Text: raw.text}, nil
	default:
		return Payload{}, errClipboardEmpty
	}
}

func createClipboardOwnerWindow() uintptr {
	className, err1 := syscall.UTF16PtrFromString("STATIC")
	winName, err2 := syscall.UTF16PtrFromString("")
	if err1 != nil || err2 != nil {
		return 0
	}
	hwnd, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(winName)),
		0, 0, 0, 0, 0,
		hwndMessage, 0, 0, 0,
	)
	return hwnd
}

// WriteText writes Unicode text to the Windows clipboard and suppresses watcher echo.
func (w *Watcher) WriteText(text string) error {
	cleanText := sanitizeClipboardText(text)
	data := EncodeUTF16Z(cleanText)
	digest := hashText(cleanText)

	w.clipMu.Lock()
	defer w.clipMu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	owner := createClipboardOwnerWindow()
	if owner != 0 {
		defer procDestroyWindow.Call(owner)
	}
	if !openClipboardWithRetry(owner) {
		return errors.New("无法打开系统剪贴板，请重试")
	}
	ret, _, _ := procEmptyClipboard.Call()
	if ret == 0 {
		procCloseClipboard.Call()
		return errors.New("清空系统剪贴板失败")
	}
	err := setGlobalClipboardDataLocked(cfUnicodeText, data)
	var seq uint32
	if err == nil {
		seq = getClipboardSeq()
		w.MarkSelfDigest(digest)
		w.MarkSelfSeq(seq)
	}
	procCloseClipboard.Call()
	return err
}

// WriteFiles writes one or more local file/folder paths as CF_HDROP (plus DROPEFFECT_COPY) to the Windows clipboard.
func (w *Watcher) WriteFiles(paths []string) error {
	var valid []string
	for _, p := range paths {
		clean := filepath.Clean(strings.TrimSpace(p))
		if clean == "" || clean == "." {
			continue
		}
		if _, err := os.Stat(clean); err != nil {
			return errors.New("本地文件不存在，可能已被移动或删除")
		}
		valid = append(valid, clean)
	}
	dropData, err := BuildDropFilesPayload(valid)
	if err != nil {
		return err
	}
	digest := hashText(strings.Join(valid, "\n"))

	w.clipMu.Lock()
	defer w.clipMu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	owner := createClipboardOwnerWindow()
	if owner != 0 {
		defer procDestroyWindow.Call(owner)
	}
	if !openClipboardWithRetry(owner) {
		return errors.New("无法打开系统剪贴板，请重试")
	}
	ret, _, _ := procEmptyClipboard.Call()
	if ret == 0 {
		procCloseClipboard.Call()
		return errors.New("清空系统剪贴板失败")
	}
	err = setGlobalClipboardDataLocked(cfHDrop, dropData)
	if err == nil {
		setPreferredDropEffectLocked(dropEffectCopy)
		seq := getClipboardSeq()
		w.MarkSelfDigest(digest)
		w.MarkSelfSeq(seq)
	}
	procCloseClipboard.Call()
	return err
}

// WriteImageFile writes an image file as BOTH CF_HDROP and CF_DIB in one clipboard transaction so users can
// Ctrl+V directly into Explorer, WeChat, QQ, Word, Paint, Figma, or browsers.
func (w *Watcher) WriteImageFile(path string) error {
	clean := filepath.Clean(strings.TrimSpace(path))
	if _, err := os.Stat(clean); err != nil {
		return errors.New("本地图片不存在，可能已被移动或删除")
	}
	dropData, err := BuildDropFilesPayload([]string{clean})
	if err != nil {
		return err
	}
	// Best-effort CF_DIB encoding: if format is unsupported (e.g. HEIC/WebP/SVG), CF_HDROP still succeeds.
	dibData, _ := EncodeFileToDIB(clean)
	digest := hashText(clean)

	w.clipMu.Lock()
	defer w.clipMu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	owner := createClipboardOwnerWindow()
	if owner != 0 {
		defer procDestroyWindow.Call(owner)
	}
	if !openClipboardWithRetry(owner) {
		return errors.New("无法打开系统剪贴板，请重试")
	}
	ret, _, _ := procEmptyClipboard.Call()
	if ret == 0 {
		procCloseClipboard.Call()
		return errors.New("清空系统剪贴板失败")
	}
	err = setGlobalClipboardDataLocked(cfHDrop, dropData)
	if err == nil {
		setPreferredDropEffectLocked(dropEffectCopy)
		if len(dibData) > 0 {
			_ = setGlobalClipboardDataLocked(cfDIB, dibData)
		}
		seq := getClipboardSeq()
		w.MarkSelfDigest(digest)
		w.MarkSelfSeq(seq)
	}
	procCloseClipboard.Call()
	return err
}

func openClipboardWithRetry(owner uintptr) bool {
	for i := 0; i < 15; i++ {
		ret, _, _ := procOpenClipboard.Call(owner)
		if ret != 0 {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}

func setGlobalClipboardDataLocked(format uint32, data []byte) error {
	if len(data) == 0 {
		return errors.New("empty clipboard payload")
	}
	hMem, _, _ := procGlobalAlloc.Call(gmemMoveable|gmemZeroInit, uintptr(len(data)))
	if hMem == 0 {
		return errors.New("GlobalAlloc failed")
	}
	ptr, _, _ := procGlobalLock.Call(hMem)
	if ptr == 0 {
		procGlobalFree.Call(hMem)
		return errors.New("GlobalLock failed")
	}
	procRtlMoveMemory.Call(ptr, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)))
	procGlobalUnlock.Call(hMem)

	ret, _, _ := procSetClipboardData.Call(uintptr(format), hMem)
	if ret == 0 {
		procGlobalFree.Call(hMem)
		return errors.New("SetClipboardData failed")
	}
	return nil
}

func setPreferredDropEffectLocked(effect uint32) {
	namePtr, err := syscall.UTF16PtrFromString("Preferred DropEffect")
	if err != nil {
		return
	}
	fmtID, _, _ := procRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(namePtr)))
	if fmtID == 0 {
		return
	}
	buf := make([]byte, 4)
	binary.LittleEndian.PutUint32(buf, effect)
	_ = setGlobalClipboardDataLocked(uint32(fmtID), buf)
}

func hasFormat(format uint32) bool {
	ret, _, _ := procIsClipboardFormatAvailable.Call(uintptr(format))
	return ret != 0
}

func readGlobalBytesLocked(format uint32) []byte {
	hMem, _, _ := procGetClipboardData.Call(uintptr(format))
	if hMem == 0 {
		return nil
	}
	size, _, _ := procGlobalSize.Call(hMem)
	if size == 0 || size > 64*1024*1024 {
		return nil
	}
	ptr, _, _ := procGlobalLock.Call(hMem)
	if ptr == 0 {
		return nil
	}
	defer procGlobalUnlock.Call(hMem)

	out := make([]byte, int(size))
	procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&out[0])), ptr, size)
	return out
}

func readHDropLocked() []string {
	hDrop, _, _ := procGetClipboardData.Call(uintptr(cfHDrop))
	if hDrop == 0 {
		return nil
	}
	countRet, _, _ := procDragQueryFileW.Call(hDrop, 0xFFFFFFFF, 0, 0)
	count := int(uint32(countRet))
	if count <= 0 {
		return nil
	}
	if count > 200 {
		count = 200
	}

	var paths []string
	for i := 0; i < count; i++ {
		nRet, _, _ := procDragQueryFileW.Call(hDrop, uintptr(i), 0, 0)
		charLen := int(uint32(nRet))
		if charLen <= 0 || charLen > 32768 {
			continue
		}
		buf := make([]uint16, charLen+1)
		procDragQueryFileW.Call(hDrop, uintptr(i), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		p := syscall.UTF16ToString(buf)
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}

func decodeUTF16Z(raw []byte) string {
	n := len(raw) / 2
	u16 := make([]uint16, 0, n)
	for i := 0; i+1 < len(raw); i += 2 {
		v := uint16(raw[i]) | uint16(raw[i+1])<<8
		if v == 0 {
			break
		}
		u16 = append(u16, v)
	}
	return string(utf16.Decode(u16))
}

func payloadDigest(p Payload) string {
	switch p.Kind {
	case KindText:
		return hashText(p.Text)
	case KindImage:
		return hashBytes(p.PNG)
	case KindFiles:
		return hashText(strings.Join(p.Paths, "\n"))
	default:
		return ""
	}
}
