package clipboard

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
)

const (
	KindText  = "text"
	KindImage = "image"
	KindFiles = "files"
)

// Payload represents a snapshot captured from the OS clipboard.
type Payload struct {
	Kind  string
	Text  string
	PNG   []byte
	Paths []string
}

func hashText(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Watcher monitors OS clipboard changes without CGO.
type Watcher struct {
	mu         sync.Mutex
	clipMu     sync.Mutex
	enabled    bool
	lastSeq    uint32
	ignoreSeq  uint32
	ignoreText string
	lastDigest string
	onCapture  func(Payload)
	stopCh     chan struct{}
	stopOnce   sync.Once
	wg         sync.WaitGroup
}

// NewWatcher creates a clipboard watcher. Call Start() to begin monitoring.
func NewWatcher(enabled bool, onCapture func(Payload)) *Watcher {
	return &Watcher{
		enabled:   enabled,
		onCapture: onCapture,
		stopCh:    make(chan struct{}),
	}
}

// SetEnabled enables or disables automatic clipboard capture cleanly without re-sending old items.
func (w *Watcher) SetEnabled(enabled bool) {
	w.mu.Lock()
	w.enabled = enabled
	if enabled {
		w.lastSeq = getClipboardSeq()
	}
	w.mu.Unlock()
}

// MarkSelfText suppresses echo loops right before writing text received from the phone into the PC clipboard.
func (w *Watcher) MarkSelfText(text string) {
	w.mu.Lock()
	w.ignoreText = hashText(text)
	w.mu.Unlock()
}

// MarkSelfSeq records a clipboard sequence number produced by Kuaichuan itself so the watcher ignores it.
func (w *Watcher) MarkSelfSeq(seq uint32) {
	if seq == 0 {
		return
	}
	w.mu.Lock()
	w.ignoreSeq = seq
	w.lastSeq = seq
	w.mu.Unlock()
}

// MarkSelfDigest records the digest of a payload written by Kuaichuan itself so even if Windows
// Clipboard History (Win+V) bumps the sequence number after CloseClipboard, it will never echo back.
func (w *Watcher) MarkSelfDigest(digest string) {
	if digest == "" {
		return
	}
	w.mu.Lock()
	w.lastDigest = digest
	w.mu.Unlock()
}
