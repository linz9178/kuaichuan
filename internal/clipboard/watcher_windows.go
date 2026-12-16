//go:build windows

package clipboard

import (
	"errors"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

const (
	cfUnicodeText = 13
	cfDIB         = 8
	cfHDrop       = 15
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")

	procGetClipboardSequenceNumber = user32.NewProc("GetClipboardSequenceNumber")
	procOpenClipboard              = user32.NewProc("OpenClipboard")
	procCloseClipboard             = user32.NewProc("CloseClipboard")
	procGetClipboardData           = user32.NewProc("GetClipboardData")
	procIsClipboardFormatAvailable = user32.NewProc("IsClipboardFormatAvailable")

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
	seq := getClipboardSeq()
	w.mu.Lock()
	enabled := w.enabled
	prevSeq := w.lastSeq
	if seq == 0 || seq == prevSeq {
		w.mu.Unlock()
		return
	}
	w.lastSeq = seq
	w.mu.Unlock()

	if !enabled {
		return
	}

	payload, err := w.ReadCurrent()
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

func openClipboardWithRetry() bool {
	for i := 0; i < 3; i++ {
		ret, _, _ := procOpenClipboard.Call(0)
		if ret != 0 {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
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
