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

	procGlobalAlloc   = kernel32.NewProc("GlobalAlloc")
	procGlobalFree    = kernel32.NewProc("GlobalFree")
	procGlobalLock    = kernel32.NewProc("GlobalLock")
	procGlobalUnlock  = kernel32.NewProc("GlobalUnlock")
	procGlobalSize    = kernel32.NewProc("GlobalSize")
	procRtlMoveMemory = kernel32.NewProc("RtlMoveMemory")

	procDragQueryFileW = shell32.NewProc("DragQueryFileW")
)

func getClipboardSeq() uint32 {
	ret, _, _ := procGetClipboardSequenceNumber.Call()
	return uint32(ret)
}

// Start begins polling Windows clipboard sequence changes every 350ms.
func (w *Watcher) Start() {
	w.mu.Lock()
	w.lastSeq = getClipboardSeq()
	w.mu.Unlock()

	w.wg.Add(1)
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

// Stop halts clipboard polling.
func (w *Watcher) Stop() {
	w.stopOnce.Do(func() {
		close(w.stopCh)
	})
	w.wg.Wait()
}

func (w *Watcher) checkOnce() {
	w.clipMu.Lock()
	defer w.clipMu.Unlock()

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
		w.mu.Unlock()
		return
	}
	w.lastSeq = seq
	w.mu.Unlock()

	if !enabled {
		return
	}

	payload, err := w.readCurrentLocked()
	if err != nil {
		return
	}

	digest := payloadDigest(payload)
	if digest == "" {
		return
	}

	w.mu.Lock()
	if payload.Kind == KindText && w.ignoreText == digest {
		w.ignoreText = ""
		w.lastDigest = digest
		w.mu.Unlock()
		return
	}
	if w.lastDigest == digest {
		w.mu.Unlock()
		return
	}
	w.lastDigest = digest
	cb := w.onCapture
	w.mu.Unlock()

	if cb != nil {
		cb(payload)
	}
}

// ReadCurrent reads the current Windows clipboard content (files, screenshot image, or text).
func (w *Watcher) ReadCurrent() (Payload, error) {
	w.clipMu.Lock()
	defer w.clipMu.Unlock()
	return w.readCurrentLocked()
}

func (w *Watcher) readCurrentLocked() (Payload, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if !openClipboardWithRetry() {
		return Payload{}, errors.New("无法访问系统剪贴板")
	}
	defer procCloseClipboard.Call()

	if hasFormat(cfHDrop) {
		if paths := readHDropLocked(); len(paths) > 0 {
			return Payload{Kind: KindFiles, Paths: paths}, nil
		}
	}

	if hasFormat(cfDIB) {
		if dib := readGlobalBytesLocked(cfDIB); len(dib) > 0 {
			if pngBytes, err := DecodeDIBToPNG(dib); err == nil {
				return Payload{Kind: KindImage, PNG: pngBytes}, nil
			}
		}
	}

	if hasFormat(cfUnicodeText) {
		if raw := readGlobalBytesLocked(cfUnicodeText); len(raw) >= 2 {
			text := decodeUTF16Z(raw)
			if strings.TrimSpace(text) != "" {
				return Payload{Kind: KindText, Text: text}, nil
			}
		}
	}

	return Payload{}, errors.New("剪贴板中没有可发送的文本、图片或文件")
}

// WriteText writes Unicode text to the Windows clipboard and suppresses watcher echo.
func (w *Watcher) WriteText(text string) error {
	data := EncodeUTF16Z(text)
	w.clipMu.Lock()
	defer w.clipMu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if !openClipboardWithRetry() {
		return errors.New("无法打开系统剪贴板，请重试")
	}
	procEmptyClipboard.Call()
	err := setGlobalClipboardDataLocked(cfUnicodeText, data)
	procCloseClipboard.Call()
	if err != nil {
		return err
	}
	w.MarkSelfText(text)
	w.MarkSelfDigest(hashText(text))
	w.MarkSelfSeq(getClipboardSeq())
	return nil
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

	w.clipMu.Lock()
	defer w.clipMu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if !openClipboardWithRetry() {
		return errors.New("无法打开系统剪贴板，请重试")
	}
	procEmptyClipboard.Call()
	err = setGlobalClipboardDataLocked(cfHDrop, dropData)
	if err == nil {
		setPreferredDropEffectLocked(dropEffectCopy)
	}
	procCloseClipboard.Call()
	if err != nil {
		return err
	}
	w.MarkSelfDigest(hashText(strings.Join(valid, "\n")))
	w.MarkSelfSeq(getClipboardSeq())
	return nil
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

	w.clipMu.Lock()
	defer w.clipMu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if !openClipboardWithRetry() {
		return errors.New("无法打开系统剪贴板，请重试")
	}
	procEmptyClipboard.Call()
	err = setGlobalClipboardDataLocked(cfHDrop, dropData)
	if err == nil {
		setPreferredDropEffectLocked(dropEffectCopy)
		if len(dibData) > 0 {
			_ = setGlobalClipboardDataLocked(cfDIB, dibData)
		}
	}
	procCloseClipboard.Call()
	if err != nil {
		return err
	}
	w.MarkSelfDigest(hashText(clean))
	w.MarkSelfSeq(getClipboardSeq())
	return nil
}

func openClipboardWithRetry() bool {
	for i := 0; i < 6; i++ {
		ret, _, _ := procOpenClipboard.Call(0)
		if ret != 0 {
			return true
		}
		time.Sleep(20 * time.Millisecond)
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
