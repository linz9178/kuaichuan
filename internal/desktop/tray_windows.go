//go:build windows

package desktop

import (
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	wmDestroy       = 0x0002
	wmClose         = 0x0010
	wmCancelMode    = 0x001F
	wmNull          = 0x0000
	wmApp           = 0x8000
	wmTray          = wmApp + 1
	wmLButtonUp     = 0x0202
	wmLButtonDblClk = 0x0203
	wmRButtonUp     = 0x0205
	wmContextMenu   = 0x007B

	nimAdd        = 0x00000000
	nimModify     = 0x00000001
	nimDelete     = 0x00000002
	nimSetVersion = 0x00000004

	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004
	nifInfo    = 0x00000010

	niifInfo     = 0x00000001
	niifNoSound  = 0x00000010
	notifyIconV4 = 0 // Keep classic v3 lParam notification codes (WM_LBUTTONUP / WM_RBUTTONUP)

	mfString    = 0x00000000
	mfSeparator = 0x00000800
	tpmLeftAlign  = 0x0000
	tpmBottomAlign = 0x0020
	tpmReturnCmd  = 0x0100
	tpmRightButton = 0x0002

	idiApplication = 32512

	cmdShow      = 1001
	cmdToggleMini = 1002
	cmdOpenDir   = 1003
	cmdReconnect = 1004
	cmdQuit      = 1005
)

var (
	user32DLL   = syscall.NewLazyDLL("user32.dll")
	shell32DLL  = syscall.NewLazyDLL("shell32.dll")
	kernel32DLL = syscall.NewLazyDLL("kernel32.dll")

	procGetModuleHandleW       = kernel32DLL.NewProc("GetModuleHandleW")
	procRegisterClassExW       = user32DLL.NewProc("RegisterClassExW")
	procCreateWindowExW        = user32DLL.NewProc("CreateWindowExW")
	procDefWindowProcW         = user32DLL.NewProc("DefWindowProcW")
	procGetMessageW            = user32DLL.NewProc("GetMessageW")
	procTranslateMessage       = user32DLL.NewProc("TranslateMessage")
	procDispatchMessageW       = user32DLL.NewProc("DispatchMessageW")
	procPostQuitMessage        = user32DLL.NewProc("PostQuitMessage")
	procPostMessageW           = user32DLL.NewProc("PostMessageW")
	procDestroyWindow          = user32DLL.NewProc("DestroyWindow")
	procLoadIconW              = user32DLL.NewProc("LoadIconW")
	procCreateIconFromResEx    = user32DLL.NewProc("CreateIconFromResourceEx")
	procCreatePopupMenu        = user32DLL.NewProc("CreatePopupMenu")
	procAppendMenuW            = user32DLL.NewProc("AppendMenuW")
	procTrackPopupMenu         = user32DLL.NewProc("TrackPopupMenu")
	procDestroyMenu            = user32DLL.NewProc("DestroyMenu")
	procSetForegroundWindow    = user32DLL.NewProc("SetForegroundWindow")
	procGetCursorPos           = user32DLL.NewProc("GetCursorPos")
	procRegisterWindowMessageW = user32DLL.NewProc("RegisterWindowMessageW")
	procShellNotifyIconW       = shell32DLL.NewProc("Shell_NotifyIconW")
)

type wndClassExW struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type winPoint struct {
	X int32
	Y int32
}

type winMsg struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      winPoint
}

type notifyIconDataW struct {
	cbSize           uint32
	hWnd             uintptr
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	hIcon            uintptr
	szTip            [128]uint16
	dwState          uint32
	dwStateMask      uint32
	szInfo           [256]uint16
	uTimeout         uint32
	szInfoTitle      [64]uint16
	dwInfoFlags      uint32
	guidItem         [16]byte
	hBalloonIcon     uintptr
}

// TrayCallbacks defines handlers triggered from the Windows system tray icon.
type TrayCallbacks struct {
	OnShow       func()
	OnToggleMini func()
	OnOpenDir    func()
	OnReconnect  func()
	OnQuit       func()
}

// Tray manages a pure-Go Win32 system tray icon and context menu.
type Tray struct {
	mu               sync.Mutex
	hwnd             uintptr
	hIcon            uintptr
	tooltip          string
	taskbarCreatedId uint32
	cb               TrayCallbacks
	ready            chan struct{}
	done             chan struct{}
	active           bool
	closed           bool
}

var activeTrayMu sync.Mutex
var activeTray *Tray

// NewTray starts the Windows system tray message loop on a dedicated OS thread.
func NewTray(iconPNG []byte, tooltip string, cb TrayCallbacks) *Tray {
	t := &Tray{
		tooltip: tooltip,
		cb:      cb,
		ready:   make(chan struct{}),
		done:    make(chan struct{}),
	}
	activeTrayMu.Lock()
	activeTray = t
	activeTrayMu.Unlock()

	go t.run(iconPNG, tooltip)
	<-t.ready
	return t
}

func (t *Tray) run(iconPNG []byte, tooltip string) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(t.done)

	hInst, _, _ := procGetModuleHandleW.Call(0)
	className, _ := syscall.UTF16PtrFromString("KuaichuanTrayWindowClass")
	winName, _ := syscall.UTF16PtrFromString("KuaichuanTray")
	tbMsg, _ := syscall.UTF16PtrFromString("TaskbarCreated")
	tbID, _, _ := procRegisterWindowMessageW.Call(uintptr(unsafe.Pointer(tbMsg)))
	t.taskbarCreatedId = uint32(tbID)

	wc := wndClassExW{
		cbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		lpfnWndProc:   syscall.NewCallback(trayWndProc),
		hInstance:     hInst,
		lpszClassName: className,
	}
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	hwnd, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(winName)),
		0, 0, 0, 0, 0,
		0, 0, hInst, 0,
	)

	hIcon := loadTrayIcon(iconPNG)
	t.mu.Lock()
	t.hwnd = hwnd
	t.hIcon = hIcon
	t.mu.Unlock()

	added := false
	if hwnd != 0 {
		for i := 0; i < 3; i++ {
			if t.addIcon(tooltip) {
				added = true
				break
			}
			time.Sleep(150 * time.Millisecond)
		}
	}
	t.mu.Lock()
	t.active = added
	t.mu.Unlock()
	close(t.ready)

	if hwnd == 0 {
		return
	}

	var m winMsg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func loadTrayIcon(iconPNG []byte) uintptr {
	if len(iconPNG) > 0 {
		h, _, _ := procCreateIconFromResEx.Call(
			uintptr(unsafe.Pointer(&iconPNG[0])),
			uintptr(len(iconPNG)),
			1,          // TRUE -> icon
			0x00030000, // Windows icon format version
			32,
			32,
			0,
		)
		if h != 0 {
			return h
		}
	}
	h, _, _ := procLoadIconW.Call(0, uintptr(idiApplication))
	return h
}

func (t *Tray) addIcon(tooltip string) bool {
	var nid notifyIconDataW
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = t.hwnd
	nid.uID = 1
	nid.uFlags = nifMessage | nifIcon | nifTip
	nid.uCallbackMessage = wmTray
	nid.hIcon = t.hIcon
	copyUTF16(nid.szTip[:], tooltip)
	ret, _, _ := procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	return ret != 0
}

// Active reports whether the system tray icon is registered and available to restore the window.
func (t *Tray) Active() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.hwnd != 0 && t.active && !t.closed
}

// ShowBalloon displays a fallback tray balloon notification if needed.
func (t *Tray) ShowBalloon(title, message string) {
	t.mu.Lock()
	hwnd := t.hwnd
	closed := t.closed
	t.mu.Unlock()
	if hwnd == 0 || closed {
		return
	}
	var nid notifyIconDataW
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = hwnd
	nid.uID = 1
	nid.uFlags = nifInfo
	nid.dwInfoFlags = niifInfo | niifNoSound
	copyUTF16(nid.szInfoTitle[:], title)
	copyUTF16(nid.szInfo[:], message)
	procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
}

// SetTooltip updates the Windows system tray hover tooltip text dynamically.
func (t *Tray) SetTooltip(tooltip string) {
	t.mu.Lock()
	t.tooltip = tooltip
	hwnd := t.hwnd
	closed := t.closed
	t.mu.Unlock()
	if hwnd == 0 || closed {
		return
	}
	var nid notifyIconDataW
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = hwnd
	nid.uID = 1
	nid.uFlags = nifTip
	copyUTF16(nid.szTip[:], tooltip)
	procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
}

// Close removes the tray icon and exits the hidden message loop cleanly.
func (t *Tray) Close() {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.closed = true
	t.active = false
	hwnd := t.hwnd
	t.mu.Unlock()

	if hwnd != 0 {
		var nid notifyIconDataW
		nid.cbSize = uint32(unsafe.Sizeof(nid))
		nid.hWnd = hwnd
		nid.uID = 1
		procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
		_, _, _ = procPostMessageW.Call(hwnd, wmCancelMode, 0, 0)
		ret, _, _ := procPostMessageW.Call(hwnd, wmClose, 0, 0)
		if ret == 0 {
			return
		}
	}
	select {
	case <-t.done:
	case <-time.After(2 * time.Second):
	}
}

func trayWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	activeTrayMu.Lock()
	t := activeTray
	activeTrayMu.Unlock()

	if t != nil && t.taskbarCreatedId != 0 && msg == t.taskbarCreatedId {
		t.mu.Lock()
		closed := t.closed
		tip := t.tooltip
		t.mu.Unlock()
		if closed {
			return 0
		}
		if tip == "" {
			tip = "USB 快传 · Kuaichuan"
		}
		added := t.addIcon(tip)
		t.mu.Lock()
		if !t.closed {
			t.active = added
		}
		t.mu.Unlock()
		return 0
	}

	switch msg {
	case wmTray:
		event := uint32(lParam & 0xFFFF)
		switch event {
		case wmLButtonUp, wmLButtonDblClk:
			if t != nil && t.cb.OnShow != nil {
				go t.cb.OnShow()
			}
		case wmRButtonUp, wmContextMenu:
			if t != nil {
				t.showMenu(hwnd)
			}
		}
		return 0
	case wmClose:
		procDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return ret
}

func (t *Tray) showMenu(hwnd uintptr) {
	hMenu, _, _ := procCreatePopupMenu.Call()
	if hMenu == 0 {
		return
	}
	defer procDestroyMenu.Call(hMenu)

	appendMenuText(hMenu, cmdShow, "显示主窗口")
	appendMenuText(hMenu, cmdToggleMini, "切换迷你悬浮槽")
	appendMenuText(hMenu, cmdOpenDir, "打开接收目录")
	appendMenuText(hMenu, cmdReconnect, "重连 USB 隧道")
	procAppendMenuW.Call(hMenu, mfSeparator, 0, 0)
	appendMenuText(hMenu, cmdQuit, "完全退出")

	var pt winPoint
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	procSetForegroundWindow.Call(hwnd)

	cmdID, _, _ := procTrackPopupMenu.Call(
		hMenu,
		tpmLeftAlign|tpmBottomAlign|tpmReturnCmd|tpmRightButton,
		uintptr(pt.X),
		uintptr(pt.Y),
		0,
		hwnd,
		0,
	)
	procPostMessageW.Call(hwnd, wmNull, 0, 0)

	switch uint32(cmdID) {
	case cmdShow:
		if t.cb.OnShow != nil {
			go t.cb.OnShow()
		}
	case cmdToggleMini:
		if t.cb.OnToggleMini != nil {
			go t.cb.OnToggleMini()
		}
	case cmdOpenDir:
		if t.cb.OnOpenDir != nil {
			go t.cb.OnOpenDir()
		}
	case cmdReconnect:
		if t.cb.OnReconnect != nil {
			go t.cb.OnReconnect()
		}
	case cmdQuit:
		if t.cb.OnQuit != nil {
			go t.cb.OnQuit()
		}
	}
}

func appendMenuText(hMenu uintptr, id uintptr, label string) {
	p, _ := syscall.UTF16PtrFromString(label)
	procAppendMenuW.Call(hMenu, mfString, id, uintptr(unsafe.Pointer(p)))
}

func copyUTF16(dst []uint16, s string) {
	u16, _ := syscall.UTF16FromString(s)
	n := len(u16)
	if n > len(dst) {
		n = len(dst)
	}
	copy(dst[:n], u16[:n])
	if len(dst) > 0 {
		dst[len(dst)-1] = 0
	}
}
