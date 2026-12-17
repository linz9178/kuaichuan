//go:build !windows

package desktop

// TrayCallbacks defines handlers triggered from the system tray icon.
type TrayCallbacks struct {
	OnShow       func()
	OnToggleMini func()
	OnOpenDir    func()
	OnReconnect  func()
	OnQuit       func()
}

// Tray is a no-op stub on non-Windows platforms.
type Tray struct{}

func NewTray(_ []byte, _ string, _ TrayCallbacks) *Tray { return &Tray{} }
func (t *Tray) Active() bool                            { return false }
func (t *Tray) ShowBalloon(_, _ string)                 {}
func (t *Tray) SetTooltip(_ string)                     {}
func (t *Tray) Close()                                  {}
