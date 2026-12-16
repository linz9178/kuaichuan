//go:build !windows

package clipboard

import "errors"

func getClipboardSeq() uint32 {
	return 0
}

// Start is a no-op on non-Windows platforms.
func (w *Watcher) Start() {}

// Stop is a no-op on non-Windows platforms.
func (w *Watcher) Stop() {}

// ReadCurrent is unsupported on non-Windows stubs.
func (w *Watcher) ReadCurrent() (Payload, error) {
	return Payload{}, errors.New("clipboard watcher unsupported on this OS")
}
