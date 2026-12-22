//go:build windows && !cli

// tray_windows.go —— 系统托盘（纯 Win32 syscall）：图标、菜单、气泡、提示
package main

import (
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

var (
	u32 = syscall.NewLazyDLL("user32.dll")
	s32 = syscall.NewLazyDLL("shell32.dll")

	pRegClassExW      = u32.NewProc("RegisterClassExW")
	pCreateWinExW     = u32.NewProc("CreateWindowExW")
	pDefWndProcW      = u32.NewProc("DefWindowProcW")
	pGetMessageW      = u32.NewProc("GetMessageW")
	pTranslateMsg     = u32.NewProc("TranslateMessage")
	pDispatchMsgW     = u32.NewProc("DispatchMessageW")
	pPostMsgW         = u32.NewProc("PostMessageW")
	pDestroyWin       = u32.NewProc("DestroyWindow")
	pLoadIconW        = u32.NewProc("LoadIconW")
	pCreatePopupMenu  = u32.NewProc("CreatePopupMenu")
	pAppendMenuW      = u32.NewProc("AppendMenuW")
	pDestroyMenu      = u32.NewProc("DestroyMenu")
	pTrackPopupMenu   = u32.NewProc("TrackPopupMenu")
	pGetCursorPos     = u32.NewProc("GetCursorPos")
	pSetForegroundWin = u32.NewProc("SetForegroundWindow")
	pRegisterWinMsgW  = u32.NewProc("RegisterWindowMessageW")
	pSetProcessDPIAware = u32.NewProc("SetProcessDPIAware")
	pMessageBoxW      = u32.NewProc("MessageBoxW")

	pShellNotifyIconW = s32.NewProc("Shell_NotifyIconW")
)

const (
	tWM_DESTROY    = 0x0002
	tWM_COMMAND    = 0x0111
	tWM_APP        = 0x8000
	tWM_TRAY       = tWM_APP + 1
	tWM_NULL       = 0x0000

	tNIM_ADD    = 0
	tNIM_MODIFY = 1
	tNIM_DELETE = 2

	tNIF_MESSAGE = 0x1
	tNIF_ICON    = 0x2
	tNIF_TIP     = 0x4
	tNIF_INFO    = 0x10
	tNIIF_INFO   = 0x1

	tWM_RBUTTONUP     = 0x0205
	tWM_LBUTTONDBLCLK = 0x0203
	tWM_CONTEXTMENU   = 0x007B

	tMF_STRING    = 0x0
	tMF_SEPARATOR = 0x800
	tTPM_RETURNCMD  = 0x0100
	tTPM_RIGHTBUTTON = 0x0002

	trayMenuShow     = 401
	trayMenuSync     = 402
	trayMenuPause    = 403
	trayMenuOpen     = 404
	trayMenuSettings = 405
	trayMenuExit     = 406
)

type tWndClassExW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type tPoint struct{ X, Y int32 }

type tMsg struct {
	HWnd     uintptr
	Message  uint32
	WParam   uintptr
	LParam   uintptr
	Time     uint32
	Pt       tPoint
	LPrivate uint32
}

type tNotifyIconDataW struct {
	CbSize           uint32
	HWnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UVers            uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         [16]byte
	HBalloonIcon     uintptr
}

type trayIcon struct {
	app     *App
	hwnd    uintptr
	hIcon   uintptr
	tip     string
	msgTaskbarCreated uint32

	mu    sync.Mutex
	added bool
}

var gTray *trayIcon
var gTrayClass tWndClassExW

func tU16(s string) *uint16 {
	p, _ := syscall.UTF16PtrFromString(s)
	return p
}

func winMsgBox(text string) {
	pMessageBoxW.Call(0, uintptr(unsafe.Pointer(tU16(text))), uintptr(unsafe.Pointer(tU16("瓯教云同步"))), 0x40)
}

func setDPIAware() {
	pSetProcessDPIAware.Call()
}

func trayWndProc(hwnd uintptr, msg uint32, wparam, lparam uintptr) uintptr {
	t := gTray
	if t == nil {
		r, _, _ := pDefWndProcW.Call(hwnd, uintptr(msg), wparam, lparam)
		return r
	}
	switch {
	case msg == tWM_TRAY:
		switch uint32(lparam) {
		case tWM_LBUTTONDBLCLK:
			t.app.showMain()
		case tWM_RBUTTONUP, tWM_CONTEXTMENU:
			t.showMenu()
		}
		return 0
	case t.msgTaskbarCreated != 0 && msg == t.msgTaskbarCreated:
		// 资源管理器重启后托盘图标会消失，重新加回去
		t.mu.Lock()
		t.added = false
		t.mu.Unlock()
		t.reAdd()
		return 0
	case msg == tWM_COMMAND:
		t.onCommand(int(uint32(wparam) & 0xFFFF))
		return 0
	}
	r, _, _ := pDefWndProcW.Call(hwnd, uintptr(msg), wparam, lparam)
	return r
}

func newTray(a *App) *trayIcon {
	t := &trayIcon{app: a, tip: "瓯教云同步"}
	gTray = t
	ready := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		hInst, _, _ := kernel32.NewProc("GetModuleHandleW").Call(0)
		icon, _, _ := pLoadIconW.Call(0, 32512)
		t.hIcon = icon
		name := tU16("OheduSyncTrayWnd")
		gTrayClass = tWndClassExW{
			CbSize:        uint32(unsafe.Sizeof(gTrayClass)),
			LpfnWndProc:   syscall.NewCallback(trayWndProc),
			HInstance:     hInst,
			LpszClassName: name,
		}
		pRegClassExW.Call(uintptr(unsafe.Pointer(&gTrayClass)))
		hwnd, _, _ := pCreateWinExW.Call(0, uintptr(unsafe.Pointer(name)), 0, 0, 0, 0, 0, 0, 0, 0, hInst, 0)
		t.hwnd = hwnd
		if r, _, _ := pRegisterWinMsgW.Call(uintptr(unsafe.Pointer(tU16("TaskbarCreated")))); r != 0 {
			t.msgTaskbarCreated = uint32(r)
		}
		t.add()
		close(ready)

		var m tMsg
		for {
			r, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
			if int32(r) <= 0 {
				return
			}
			pTranslateMsg.Call(uintptr(unsafe.Pointer(&m)))
			pDispatchMsgW.Call(uintptr(unsafe.Pointer(&m)))
		}
	}()
	<-ready
	return t
}

func (t *trayIcon) nid(flags uint32) *tNotifyIconDataW {
	n := &tNotifyIconDataW{}
	n.CbSize = uint32(unsafe.Sizeof(*n))
	n.HWnd = t.hwnd
	n.UID = 1
	n.UFlags = flags
	n.HIcon = t.hIcon
	copy(n.SzTip[:], syscall.StringToUTF16(t.tip))
	return n
}

func (t *trayIcon) add() {
	n := t.nid(tNIF_MESSAGE | tNIF_ICON | tNIF_TIP)
	n.UCallbackMessage = tWM_TRAY
	r, _, _ := pShellNotifyIconW.Call(tNIM_ADD, uintptr(unsafe.Pointer(n)))
	t.mu.Lock()
	t.added = r != 0
	t.mu.Unlock()
}

func (t *trayIcon) reAdd() { t.add() }

func (t *trayIcon) remove() {
	if t == nil || t.hwnd == 0 {
		return
	}
	n := t.nid(0)
	pShellNotifyIconW.Call(tNIM_DELETE, uintptr(unsafe.Pointer(n)))
}

func (t *trayIcon) setTip(tip string) {
	t.mu.Lock()
	t.tip = tip
	n := t.nid(tNIF_TIP)
	t.mu.Unlock()
	pShellNotifyIconW.Call(tNIM_MODIFY, uintptr(unsafe.Pointer(n)))
}

func (t *trayIcon) balloon(title, text string) {
	if t == nil || t.hwnd == 0 {
		return
	}
	t.mu.Lock()
	n := t.nid(tNIF_INFO)
	t.mu.Unlock()
	copy(n.SzInfoTitle[:len(n.SzInfoTitle)-1], syscall.StringToUTF16(title))
	copy(n.SzInfo[:len(n.SzInfo)-1], syscall.StringToUTF16(text))
	n.DwInfoFlags = tNIIF_INFO
	pShellNotifyIconW.Call(tNIM_MODIFY, uintptr(unsafe.Pointer(n)))
}

func (t *trayIcon) showMenu() {
	hm, _, _ := pCreatePopupMenu.Call()
	app := func(flags uint32, id uintptr, text string) {
		pAppendMenuW.Call(hm, uintptr(flags), id, uintptr(unsafe.Pointer(tU16(text))))
	}
	app(tMF_STRING, trayMenuShow, "显示主窗口")
	app(tMF_STRING, trayMenuSync, "立即同步")
	pauseText := "暂停同步"
	if t.app.ctrl.Paused() {
		pauseText = "继续同步"
	}
	app(tMF_STRING, trayMenuPause, pauseText)
	if t.app.ctrl.Config().Dir != "" {
		app(tMF_STRING, trayMenuOpen, "打开本地文件夹")
	}
	app(tMF_STRING, trayMenuSettings, "设置…")
	app(tMF_SEPARATOR, 0, "")
	app(tMF_STRING, trayMenuExit, "退出")

	var pt tPoint
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	pSetForegroundWin.Call(t.hwnd)
	cmd, _, _ := pTrackPopupMenu.Call(hm, tTPM_RETURNCMD|tTPM_RIGHTBUTTON, uintptr(pt.X), uintptr(pt.Y), 0, t.hwnd, 0)
	pDestroyMenu.Call(hm)
	pPostMsgW.Call(t.hwnd, tWM_NULL, 0, 0)
	if cmd != 0 {
		t.onCommand(int(cmd))
	}
}

func (t *trayIcon) onCommand(id int) {
	switch id {
	case trayMenuShow:
		t.app.showMain()
	case trayMenuSync:
		t.app.ctrl.SyncNow()
	case trayMenuPause:
		t.app.ctrl.TogglePause()
	case trayMenuOpen:
		t.app.OpenLocalDir()
	case trayMenuSettings:
		t.app.openSettingsFromTray()
	case trayMenuExit:
		t.app.quit()
	}
}

var _ = exec.Command
