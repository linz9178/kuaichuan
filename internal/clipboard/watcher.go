package clipboard

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
	"time"
)

const (
	KindText  = "text"
	KindImage = "image"
	KindFiles = "files"

	selfEchoTTL = 3 * time.Second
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

func sanitizeClipboardText(s string) string {
	return strings.ReplaceAll(s, "\x00", "")
}

// Watcher monitors OS clipboard changes without CGO.
type Watcher struct {
	mu              sync.Mutex
	clipMu          sync.Mutex
	enabled         bool
	lastSeq         uint32
	ignoreSeq       uint32
	retrySeq        uint32
	retryCount      int
	selfDigest      string
	selfDigestUntil time.Time
	onCapture       func(Payload)
	stopCh          chan struct{}
	stopOnce        sync.Once
	started         bool
	stopped         bool
	wg              sync.WaitGroup
}

// NewWatcher creates a clipboard watcher. Call Start() to begin monitoring.
func NewWatcher(enabled bool, onCapture func(Payload)) *Watcher {
	return &Watcher{
		enabled:   enabled,
		onCapture: onCapture,
		stopCh:    make(chan struct{}),
	}
}

// Enabled reports whether automatic PC clipboard capture is currently active.
func (w *Watcher) Enabled() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.enabled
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
	w.MarkSelfDigest(hashText(sanitizeClipboardText(text)))
}

// MarkSelfSeq records a clipboard sequence number produced by Kuaichuan itself so the watcher ignores it.
func (w *Watcher) MarkSelfSeq(seq uint32) {
	if seq == 0 {
		return
	}
	w.mu.Lock()
	w.ignoreSeq = seq
	w.lastSeq = seq
	w.retrySeq = 0
	w.retryCount = 0
	w.mu.Unlock()
}

// MarkSelfDigest records the digest of a payload written by Kuaichuan itself with a short TTL so even if
// Windows Clipboard History (Win+V) bumps the sequence number after CloseClipboard, it will not echo back,
// while still allowing the user to deliberately re-copy the same content later.
func (w *Watcher) MarkSelfDigest(digest string) {
	if digest == "" {
		return
	}
	w.mu.Lock()
	w.selfDigest = digest
	w.selfDigestUntil = time.Now().Add(selfEchoTTL)
	w.mu.Unlock()
}

func (w *Watcher) isSelfSuppressedLocked(now time.Time, digest string) bool {
	if w.selfDigest == "" {
		return false
	}
	if now.After(w.selfDigestUntil) {
		w.selfDigest = ""
		return false
	}
	return w.selfDigest == digest
}
