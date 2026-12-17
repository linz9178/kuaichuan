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

// ReadFilesOnly is unsupported on non-Windows stubs.
func (w *Watcher) ReadFilesOnly() ([]string, error) {
	return nil, errors.New("clipboard watcher unsupported on this OS")
}

// WriteText is unsupported on non-Windows stubs.
func (w *Watcher) WriteText(text string) error {
	return errors.New("clipboard write unsupported on this OS")
}

// WriteFiles is unsupported on non-Windows stubs.
func (w *Watcher) WriteFiles(paths []string) error {
	return errors.New("clipboard write unsupported on this OS")
}

// WriteImageFile is unsupported on non-Windows stubs.
func (w *Watcher) WriteImageFile(path string) error {
	return errors.New("clipboard write unsupported on this OS")
}
