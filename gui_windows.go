//go:build windows && !cli

// gui_windows.go —— Windows 桌面版：主窗口 + 系统托盘（最小化到托盘）+ 设置对话框
// 纯 syscall 调用 Win32 API，不依赖任何第三方库。
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// ---------------------------------------------------------------- Win32 基础

var (
	user32  = syscall.NewLazyDLL("user32.dll")
	shell32 = syscall.NewLazyDLL("shell32.dll")
	gdi32   = syscall.NewLazyDLL("gdi32.dll")
	ole32   = syscall.NewLazyDLL("ole32.dll")

	pRegisterClassExW     = user32.NewProc("RegisterClassExW")
	pCreateWindowExW      = user32.NewProc("CreateWindowExW")
	pDefWindowProcW       = user32.NewProc("DefWindowProcW")
	pShowWindow           = user32.NewProc("ShowWindow")
	pUpdateWindow         = user32.NewProc("UpdateWindow")
	pGetMessageW          = user32.NewProc("GetMessageW")
	pTranslateMessage     = user32.NewProc("TranslateMessage")
	pDispatchMessageW     = user32.NewProc("DispatchMessageW")
	pPostQuitMessage      = user32.NewProc("PostQuitMessage")
	pDestroyWindow        = user32.NewProc("DestroyWindow")
	pSendMessageW         = user32.NewProc("SendMessageW")
	pPostMessageW         = user32.NewProc("PostMessageW")
	pSetWindowTextW       = user32.NewProc("SetWindowTextW")
	pGetWindowTextW       = user32.NewProc("GetWindowTextW")
	pGetWindowTextLengthW = user32.NewProc("GetWindowTextLengthW")
	pEnableWindow         = user32.NewProc("EnableWindow")
	pSetTimer             = user32.NewProc("SetTimer")
	pKillTimer            = user32.NewProc("KillTimer")
	pLoadIconW            = user32.NewProc("LoadIconW")
	pLoadCursorW          = user32.NewProc("LoadCursorW")
	pCreateFontW          = gdi32.NewProc("CreateFontW")
	pDeleteObject         = gdi32.NewProc("DeleteObject")
	pMessageBoxW          = user32.NewProc("MessageBoxW")
	pCreatePopupMenu      = user32.NewProc("CreatePopupMenu")
	pAppendMenuW          = user32.NewProc("AppendMenuW")
	pDestroyMenu          = user32.NewProc("DestroyMenu")
	pTrackPopupMenu       = user32.NewProc("TrackPopupMenu")
	pGetCursorPos         = user32.NewProc("GetCursorPos")
	pSetForegroundWindow  = user32.NewProc("SetForegroundWindow")
	pGetSysColorBrush     = user32.NewProc("GetSysColorBrush")
	pGetWindowRect        = user32.NewProc("GetWindowRect")
	pSetWindowPos         = user32.NewProc("SetWindowPos")

	pShellNotifyIconW     = shell32.NewProc("Shell_NotifyIconW")
	pSHBrowseForFolderW   = shell32.NewProc("SHBrowseForFolderW")
	pSHGetPathFromIDListW = shell32.NewProc("SHGetPathFromIDListW")
	pCoTaskMemFree        = ole32.NewProc("CoTaskMemFree")

	pGetModuleHandleW = kernel32.NewProc("GetModuleHandleW")
	pCreateMutexW     = kernel32.NewProc("CreateMutexW")
)

const (
	WM_NULL       = 0x0000
	WM_DESTROY    = 0x0002
	WM_CLOSE      = 0x0010
	WM_COMMAND    = 0x0111
	WM_SYSCOMMAND = 0x0112
	WM_TIMER      = 0x0113
	WM_APP        = 0x8000
	WM_TRAY       = WM_APP + 1

	SW_HIDE    = 0
	SW_SHOW    = 5
	SW_RESTORE = 9

	SC_MINIMIZE = 0xF020

	WS_CHILD      = 0x40000000
	WS_VISIBLE    = 0x10000000
	WS_BORDER     = 0x00800000
	WS_VSCROLL    = 0x00200000
	WS_TABSTOP    = 0x00010000
	WS_CAPTION    = 0x00C00000
	WS_SYSMENU    = 0x00080000
	WS_MINIMIZEBOX = 0x00020000
	WS_OVERLAPPED = 0x00000000

	BS_AUTOCHECKBOX = 0x0003
	ES_AUTOHSCROLL  = 0x0080
	LBS_NOINTEGRALHEIGHT = 0x0100

	LB_ADDSTRING  = 0x0180
	LB_RESETCONTENT = 0x0184
	LB_SETTOPINDEX = 0x0197
	LB_GETCOUNT   = 0x018B
	BM_SETCHECK   = 0x00F1
	BM_GETCHECK   = 0x00F0

	WM_SETFONT = 0x0030

	MB_OK              = 0x0
	MB_ICONERROR       = 0x10
	MB_ICONINFORMATION = 0x40
	MB_ICONWARNING     = 0x30

	NIM_ADD    = 0
	NIM_MODIFY = 1
	NIM_DELETE = 2

	NIF_MESSAGE = 0x1
	NIF_ICON    = 0x2
	NIF_TIP     = 0x4
	NIF_INFO    = 0x10

	NIIF_INFO = 0x1

	WM_RBUTTONUP      = 0x0205
	WM_LBUTTONDBLCLK  = 0x0203
	WM_CONTEXTMENU    = 0x007B

	MF_STRING    = 0x0
	MF_SEPARATOR = 0x800
	TPM_RETURNCMD  = 0x0100
	TPM_RIGHTBUTTON = 0x0002

	BIF_RETURNONLYFSDIRS = 0x1
	BIF_NEWDIALOGSTYLE   = 0x40

	COLOR_BTNFACE = 15

	// 控件 ID（主窗口）
	idSyncNow  = 101
	idPause    = 102
	idOpenDir  = 103
	idSettings = 104
	idExit     = 105
	// 控件 ID（设置窗口）
	idToken     = 201
	idDir       = 202
	idBrowse    = 203
	idRemote    = 204
	idInterval  = 205
	idDelete    = 206
	idAutostart = 207
	idOK        = 1
	idCancel    = 2
	// 托盘菜单 ID
	menuShow     = 301
	menuSync     = 302
	menuPause    = 303
	menuOpen     = 304
	menuSettings = 305
	menuExit     = 306
)

type WNDCLASSEXW struct {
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

type POINT struct{ X, Y int32 }

type RECT struct{ Left, Top, Right, Bottom int32 }

type MSG struct {
	HWnd     uintptr
	Message  uint32
	WParam   uintptr
	LParam   uintptr
	Time     uint32
	Pt       POINT
	LPrivate uint32
}

type NOTIFYICONDATAW struct {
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

type BROWSEINFOW struct {
	HwndOwner      uintptr
	PidlRoot       uintptr
	PszDisplayName *uint16
	LpszTitle      *uint16
	UlFlags        uint32
	Lpfn           uintptr
	LParam         uintptr
	IImage         int32
}

var (
	gApp *app
	gWC  WNDCLASSEXW
)

type app struct {
	ctrl    *Controller
	cfgPath string

	hwnd         uintptr
	hwndSettings uintptr
	settingsOpen bool
	quitting     bool

	hAccount uintptr
	hStatus  uintptr
	hSummary uintptr
	hTotal   uintptr
	hLog     uintptr
	hPause   uintptr

	hFont     uintptr
	hFontBold uintptr
	hIcon     uintptr

	// 设置窗口控件
	hToken, hDir, hBrowse, hRemote, hInterval, hDelete, hAutostart uintptr

	trayAdded   bool
	lastLogSeq  int
	lastTip     string
	lastKind    string
}

// ---------------------------------------------------------------- 小工具

func u16(s string) *uint16 {
	p, _ := syscall.UTF16PtrFromString(s)
	return p
}

func sendMsg(h uintptr, msg uint32, wp, lp uintptr) uintptr {
	r, _, _ := pSendMessageW.Call(h, uintptr(msg), wp, lp)
	return r
}

func setText(h uintptr, s string) {
	pSetWindowTextW.Call(h, uintptr(unsafe.Pointer(u16(s))))
}

func getText(h uintptr) string {
	n, _, _ := pGetWindowTextLengthW.Call(h)
	buf := make([]uint16, n+2)
	pGetWindowTextW.Call(h, uintptr(unsafe.Pointer(&buf[0])), n+1)
	return syscall.UTF16ToString(buf)
}

func winMsgBox(parent uintptr, text, title string, flags uint32) {
	pMessageBoxW.Call(parent, uintptr(unsafe.Pointer(u16(text))), uintptr(unsafe.Pointer(u16(title))), uintptr(flags))
}

func createCtrl(class, text string, style uint32, x, y, w, h int32, parent, id uintptr) uintptr {
	hInst, _, _ := pGetModuleHandleW.Call(0)
	r, _, _ := pCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(u16(class))),
		uintptr(unsafe.Pointer(u16(text))),
		uintptr(style|WS_CHILD|WS_VISIBLE),
		uintptr(x), uintptr(y), uintptr(w), uintptr(h),
		parent, id, hInst, 0,
	)
	return r
}

// ---------------------------------------------------------------- 调试追踪（设环境变量 OHEDU_TRACE=1 时写 trace.log）

var traceOn = os.Getenv("OHEDU_TRACE") == "1" // 排查问题时设环境变量 OHEDU_TRACE=1

func trace(format string, a ...any) {
	if !traceOn {
		return
	}
	f, err := os.OpenFile(joinPath(exeDir(), "trace.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	fmt.Fprintf(f, "%s %s\n", time.Now().Format("15:04:05.000"), fmt.Sprintf(format, a...))
	f.Close()
}

// ---------------------------------------------------------------- 程序入口

func main() {
	// 关键：Win32 窗口、消息队列、定时器都是「属于某个线程」的，
	// Go 运行时默认会在不同 OS 线程间调度 goroutine，必须把主 goroutine 钉死在当前线程上，
	// 否则消息循环会收不到发给窗口的消息（表现为间歇性卡死/点按钮没反应）。
	runtime.LockOSThread()

	// 单实例：已有实例在运行时提示并退出
	mname := u16(`Local\OheduSyncTrayApp`)
	if _, _, err := pCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(mname))); err != nil {
		if errors.Is(err, syscall.ERROR_ALREADY_EXISTS) {
			winMsgBox(0, "瓯教云同步已经在运行了。\n请看屏幕右下角托盘里的图标。", "瓯教云同步", MB_OK|MB_ICONINFORMATION)
			return
		}
	}

	cfgPath := joinPath(exeDir(), "ohedu-sync.json")
	if len(os.Args) >= 3 && os.Args[1] == "--config" {
		cfgPath = os.Args[2]
	}
	gApp = &app{ctrl: NewController(cfgPath), cfgPath: cfgPath}
	startWatchdog()
	trace("main: controller created, cfg=%s", cfgPath)

	gApp.hFont = createFont(-15, 400, "Microsoft YaHei UI")
	gApp.hFontBold = createFont(-17, 700, "Microsoft YaHei UI")
	gApp.hIcon, _, _ = pLoadIconW.Call(0, 32512) // IDI_APPLICATION
	trace("main: fonts+icon ready")

	gWC = WNDCLASSEXW{
		CbSize:        uint32(unsafe.Sizeof(gWC)),
		Style:         0x3,
		LpfnWndProc:   syscall.NewCallback(wndProc),
		HInstance:     mustHInstance(),
		HIcon:         gApp.hIcon,
		HCursor:       mustCursor(),
		HbrBackground: mustBrush(COLOR_BTNFACE),
		LpszClassName: u16("OheduSyncWnd"),
	}
	if r, _, _ := pRegisterClassExW.Call(uintptr(unsafe.Pointer(&gWC))); r == 0 {
		winMsgBox(0, "窗口类注册失败，程序无法启动。", "瓯教云同步", MB_OK|MB_ICONERROR)
		return
	}

	title := "瓯教云同步 v" + appVersion
	gApp.hwnd = createWindow(title, 780, 600, 0, 0)
	trace("main: window created hwnd=%d", gApp.hwnd)

	// ---- 主窗口子控件
	gApp.hAccount = createCtrl("STATIC", "账号：未连接", WS_CHILD, 20, 18, 730, 22, gApp.hwnd, 0)
	gApp.hStatus = createCtrl("STATIC", "● 启动中…", WS_CHILD, 20, 46, 730, 26, gApp.hwnd, 0)
	gApp.hSummary = createCtrl("STATIC", "尚未同步", WS_CHILD, 20, 78, 730, 22, gApp.hwnd, 0)
	gApp.hTotal = createCtrl("STATIC", "累计：↓ 0  ↑ 0  ↻ 0  ⚡ 0", WS_CHILD, 20, 104, 730, 22, gApp.hwnd, 0)

	btn := uint32(WS_TABSTOP | 0x00000000) // BS_PUSHBUTTON
	createCtrl("BUTTON", "立即同步", btn, 20, 136, 100, 32, gApp.hwnd, idSyncNow)
	gApp.hPause = createCtrl("BUTTON", "暂停同步", btn, 130, 136, 100, 32, gApp.hwnd, idPause)
	createCtrl("BUTTON", "打开本地文件夹", btn, 240, 136, 130, 32, gApp.hwnd, idOpenDir)
	createCtrl("BUTTON", "设置…", btn, 380, 136, 90, 32, gApp.hwnd, idSettings)
	createCtrl("BUTTON", "退出", btn, 480, 136, 80, 32, gApp.hwnd, idExit)

	gApp.hLog = createCtrl("LISTBOX", "", WS_VSCROLL|WS_BORDER|WS_TABSTOP|LBS_NOINTEGRALHEIGHT|0x0040, // LBS_HASSTRINGS
		20, 184, 730, 360, gApp.hwnd, 0)

	// 字体
	trace("main: children created")
	for _, h := range []uintptr{gApp.hAccount, gApp.hSummary, gApp.hTotal, gApp.hLog} {
		sendMsg(h, WM_SETFONT, gApp.hFont, 1)
	}
	sendMsg(gApp.hStatus, WM_SETFONT, gApp.hFontBold, 1)
	trace("main: static fonts set")
	// 按钮字体：遍历子窗口
	enableChildFonts(gApp.hwnd, gApp.hFont)
	trace("main: button fonts set")

	trace("main: ShowWindow begin")
	pShowWindow.Call(gApp.hwnd, SW_SHOW)
	trace("main: UpdateWindow begin")
	pUpdateWindow.Call(gApp.hwnd)
	trace("main: SetForegroundWindow begin")
	pSetForegroundWindow.Call(gApp.hwnd)
	trace("main: shown")

	trace("main: addTray begin")
	addTray()
	trace("main: addTray done")
	pSetTimer.Call(gApp.hwnd, 1, 500, 0)
	gApp.ctrl.Start()
	trace("main: entering message loop")

	// ---- 消息循环
	var msg MSG
	for {
		r, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		pDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
	gApp.ctrl.Stop()
}

func joinPath(a, b string) string {
	if strings.HasSuffix(a, `\`) || strings.HasSuffix(a, "/") {
		return a + b
	}
	return a + `\` + b
}

func mustHInstance() uintptr {
	h, _, _ := pGetModuleHandleW.Call(0)
	return h
}

func mustCursor() uintptr {
	h, _, _ := pLoadCursorW.Call(0, 32512) // IDC_ARROW
	return h
}

func mustBrush(color int) uintptr {
	h, _, _ := pGetSysColorBrush.Call(uintptr(color))
	return h
}

func createFont(height int32, weight int32, face string) uintptr {
	// 通用水准：ClearType 质量(5)，DEFAULT_CHARSET(1)
	h, _, _ := pCreateFontW.Call(
		uintptr(height), 0, 0, 0,
		uintptr(weight), 0, 0, 0,
		1, 0, 0, 5, 0,
		uintptr(unsafe.Pointer(u16(face))),
	)
	return h
}

// enableChildFonts 用 FindWindowExW 枚举所有 BUTTON 类子控件并统一设字体。
func enableChildFonts(parent, font uintptr) {
	var child uintptr
	pFindWindowExW := user32.NewProc("FindWindowExW")
	cls := u16("BUTTON")
	for {
		child, _, _ = pFindWindowExW.Call(parent, child, uintptr(unsafe.Pointer(cls)), 0)
		if child == 0 {
			break
		}
		sendMsg(child, WM_SETFONT, font, 1)
	}
}

func createWindow(title string, w, h int32, x, y int32) uintptr {
	style := uint32(WS_OVERLAPPED | WS_CAPTION | WS_SYSMENU | WS_MINIMIZEBOX | WS_VISIBLE)
	hwnd, _, _ := pCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(gWC.LpszClassName)),
		uintptr(unsafe.Pointer(u16(title))),
		uintptr(style),
		uintptr(x), uintptr(y), uintptr(w), uintptr(h),
		0, 0, gWC.HInstance, 0,
	)
	return hwnd
}

// ---------------------------------------------------------------- 窗口过程

func wndProc(hwnd uintptr, msg uint32, wparam, lparam uintptr) uintptr {
	switch msg {
	case WM_COMMAND, WM_TRAY, WM_SYSCOMMAND, WM_CLOSE, WM_DESTROY:
		trace("wndProc msg=0x%X wp=0x%X lp=0x%X", msg, wparam, lparam)
	}
	switch msg {
	case WM_COMMAND:
		id := int(uint32(wparam) & 0xFFFF)
		gApp.onCommand(id)
		return 0
	case WM_TIMER:
		gApp.onTimer()
		return 0
	case WM_CLOSE:
		if hwnd == gApp.hwnd {
			if gApp.quitting {
				r, _, _ := pDefWindowProcW.Call(hwnd, uintptr(msg), wparam, lparam)
				return r
			}
			// 关闭按钮 = 最小化到托盘，不退出
			pShowWindow.Call(gApp.hwnd, SW_HIDE)
			if gApp.lastTip != "hint-close" {
				gApp.lastTip = "hint-close"
				balloon("瓯教云同步仍在后台运行", "程序已最小化到托盘，双击托盘图标可以打开；要彻底退出请右键托盘图标 → 退出。")
			}
			return 0
		}
		if hwnd == gApp.hwndSettings {
			gApp.closeSettings()
		}
		return 0
	case WM_SYSCOMMAND:
		cmd := uintptr(wparam) & 0xFFF0
		if hwnd == gApp.hwnd && cmd == SC_MINIMIZE && !gApp.quitting {
			pShowWindow.Call(gApp.hwnd, SW_HIDE)
			return 0
		}
	case WM_TRAY:
		gApp.onTray(uint32(lparam))
		return 0
	case WM_DESTROY:
		if hwnd == gApp.hwnd {
			removeTray()
			pPostQuitMessage.Call(0)
		}
		if hwnd == gApp.hwndSettings {
			gApp.hwndSettings = 0
			gApp.settingsOpen = false
			pEnableWindow.Call(gApp.hwnd, 1)
		}
		return 0
	}
	r, _, _ := pDefWindowProcW.Call(hwnd, uintptr(msg), wparam, lparam)
	return r
}

// ---------------------------------------------------------------- 命令分发

func (a *app) onCommand(id int) {
	switch id {
	case idSyncNow, menuSync:
		a.ctrl.SyncNow()
		a.ctrl.setStatus("syncing", "同步中…")
	case idPause, menuPause:
		a.togglePause()
	case idOpenDir, menuOpen:
		openFolder(a.ctrl.Config().Dir)
	case idSettings, menuSettings:
		a.openSettings()
	case idExit, menuExit:
		a.quit()
	case idBrowse:
		if d := browseFolder(a.hwndSettings, "选择本地同步文件夹"); d != "" {
			setText(a.hDir, d)
		}
	case idOK:
		a.saveSettings()
	case idCancel:
		a.closeSettings()
	}
}

func (a *app) togglePause() {
	a.ctrl.TogglePause()
	a.refreshUI()
}

func (a *app) quit() {
	trace("quit: start")
	a.quitting = true
	a.ctrl.Stop()
	trace("quit: ctrl stopped")
	if a.hwndSettings != 0 {
		pEnableWindow.Call(a.hwnd, 1)
		pDestroyWindow.Call(a.hwndSettings)
		a.hwndSettings = 0
	}
	trace("quit: before removeTray")
	removeTray()
	trace("quit: after removeTray, destroying main")
	pDestroyWindow.Call(a.hwnd)
	trace("quit: DestroyWindow called")
}

func openFolder(dir string) {
	if dir == "" {
		return
	}
	_ = exec.Command("explorer", dir).Start()
}

// ---------------------------------------------------------------- 托盘

func (a *app) nid(flags uint32) *NOTIFYICONDATAW {
	n := &NOTIFYICONDATAW{}
	n.CbSize = uint32(unsafe.Sizeof(*n))
	n.HWnd = a.hwnd
	n.UID = 1
	n.UFlags = flags
	n.HIcon = a.hIcon
	n.UVers = 0
	copy(n.SzTip[:], syscall.StringToUTF16("瓯教云同步"))
	return n
}

func addTray() {
	n := gApp.nid(NIF_MESSAGE | NIF_ICON | NIF_TIP)
	n.UCallbackMessage = WM_TRAY
	r, _, _ := pShellNotifyIconW.Call(NIM_ADD, uintptr(unsafe.Pointer(n)))
	gApp.trayAdded = r != 0
	if r == 0 {
		gApp.ctrl.logf("!! 托盘图标添加失败（Shell_NotifyIcon 返回 FALSE）")
	} else {
		gApp.ctrl.logf("已驻留系统托盘（右下角通知区域，若没看到请点 ^ 展开）")
	}
}

func modifyTrayTip(tip string) {
	n := gApp.nid(NIF_TIP)
	copy(n.SzTip[:], syscall.StringToUTF16(tip))
	if len(n.SzTip) > 0 {
		n.SzTip[len(n.SzTip)-1] = 0
	}
	pShellNotifyIconW.Call(NIM_MODIFY, uintptr(unsafe.Pointer(n)))
}

func balloon(title, text string) {
	n := gApp.nid(NIF_INFO)
	n.SzInfoTitle[0] = 0
	n.SzInfo[0] = 0
	copy(n.SzInfoTitle[:len(n.SzInfoTitle)-1], syscall.StringToUTF16(title))
	copy(n.SzInfo[:len(n.SzInfo)-1], syscall.StringToUTF16(text))
	n.DwInfoFlags = NIIF_INFO
	pShellNotifyIconW.Call(NIM_MODIFY, uintptr(unsafe.Pointer(n)))
}

func removeTray() {
	if gApp == nil || !gApp.trayAdded {
		return
	}
	n := gApp.nid(0)
	pShellNotifyIconW.Call(NIM_DELETE, uintptr(unsafe.Pointer(n)))
	gApp.trayAdded = false
}

func (a *app) onTray(ev uint32) {
	switch ev {
	case WM_RBUTTONUP, WM_CONTEXTMENU:
		a.showTrayMenu()
	case WM_LBUTTONDBLCLK:
		a.showMain()
	}
}

func (a *app) showMain() {
	trace("showMain: start")
	pShowWindow.Call(a.hwnd, SW_SHOW)
	trace("showMain: after SW_SHOW")
	pSetForegroundWindow.Call(a.hwnd)
	trace("showMain: after foreground")
	a.refreshUI()
	trace("showMain: end")
}

func (a *app) showTrayMenu() {
	hMenu, _, _ := pCreatePopupMenu.Call()
	appendMenu := func(flags uint32, id uintptr, text string) {
		pAppendMenuW.Call(hMenu, uintptr(flags), id, uintptr(unsafe.Pointer(u16(text))))
	}
	appendMenu(MF_STRING, menuShow, "显示主窗口")
	appendMenu(MF_STRING, menuSync, "立即同步")
	pauseText := "暂停同步"
	if a.ctrl.Paused() {
		pauseText = "继续同步"
	}
	appendMenu(MF_STRING, menuPause, pauseText)
	appendMenu(MF_SEPARATOR, 0, "")
	appendMenu(MF_STRING, menuOpen, "打开本地文件夹")
	appendMenu(MF_STRING, menuSettings, "设置…")
	appendMenu(MF_SEPARATOR, 0, "")
	appendMenu(MF_STRING, menuExit, "退出")

	var pt POINT
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	pSetForegroundWindow.Call(a.hwnd)
	cmd, _, _ := pTrackPopupMenu.Call(hMenu, TPM_RETURNCMD|TPM_RIGHTBUTTON, uintptr(pt.X), uintptr(pt.Y), 0, a.hwnd, 0)
	pDestroyMenu.Call(hMenu)
	pPostMessageW.Call(a.hwnd, WM_NULL, 0, 0)
	if cmd != 0 {
		a.onCommand(int(cmd))
	}
}

// ---------------------------------------------------------------- 定时刷新 UI

var lastUITick atomic.Int64

// startWatchdog：UI 线程超过 4 秒没跑定时器，就把所有 goroutine 堆栈写到 stack.log，便于排查卡死。
func startWatchdog() {
	start := time.Now()
	go func() {
		for {
			time.Sleep(2 * time.Second)
			l := lastUITick.Load()
			stale := (l > 0 && time.Now().Unix()-l > 4) || (l == 0 && time.Since(start) > 12*time.Second)
			if stale {
				buf := make([]byte, 1<<20)
				n := runtime.Stack(buf, true)
				_ = os.WriteFile(joinPath(exeDir(), "stack.log"), buf[:n], 0o644)
			}
		}
	}()
}

func (a *app) onTimer() {
	lastUITick.Store(time.Now().Unix())
	a.refreshUI()
}

func (a *app) refreshUI() {
	if a.hwnd == 0 {
		return
	}
	s := a.ctrl.Snapshot()

	acct := "账号：" + s.Account + "    |    云端：" + s.RemoteDesc
	setText(a.hAccount, acct)

	status := "● " + s.StatusText
	if s.StatusKind == "syncing" && s.Current != "" {
		status = "● 同步中：" + s.Current
	}
	setText(a.hStatus, status)
	setText(a.hSummary, s.LastSync+"    "+s.RoundLine)
	setText(a.hTotal, s.TotalLine+"    |    本地："+s.LocalDir)

	if s.Paused {
		setText(a.hPause, "继续同步")
	} else {
		setText(a.hPause, "暂停同步")
	}

	// 日志增量
	lines, seq := a.ctrl.LogsSince(a.lastLogSeq)
	if len(lines) > 0 {
		cnt := int(sendMsg(a.hLog, LB_GETCOUNT, 0, 0))
		if cnt+len(lines) > 1000 {
			sendMsg(a.hLog, LB_RESETCONTENT, 0, 0)
			a.lastLogSeq = 0
			lines, seq = a.ctrl.LogsSince(0)
		}
		for _, ln := range lines {
			p := syscall.StringToUTF16(ln)
			sendMsg(a.hLog, LB_ADDSTRING, 0, uintptr(unsafe.Pointer(&p[0])))
		}
		a.lastLogSeq = seq
		total := int(sendMsg(a.hLog, LB_GETCOUNT, 0, 0))
		if total > 0 {
			sendMsg(a.hLog, LB_SETTOPINDEX, uintptr(total-1), 0)
		}
	}

	// 托盘提示
	tipKind := map[string]string{
		"init": "启动中", "syncing": "同步中", "idle": "空闲", "paused": "已暂停",
		"offline": "离线", "autherr": "Token 失效", "error": "出错",
	}[s.StatusKind]
	if tipKind == "" {
		tipKind = s.StatusKind
	}
	tip := "瓯教云同步 - " + tipKind
	if tip != a.lastTip {
		a.lastTip = tip
		modifyTrayTip(tip)
	}
	// 状态突变提醒
	if s.StatusKind != a.lastKind {
		if s.StatusKind == "autherr" {
			balloon("瓯教云同步：Token 失效", "请在「设置…」里更新 API Token。")
		}
		a.lastKind = s.StatusKind
	}
}

// ---------------------------------------------------------------- 设置窗口

func (a *app) openSettings() {
	if a.hwndSettings != 0 {
		pShowWindow.Call(a.hwndSettings, SW_SHOW)
		pSetForegroundWindow.Call(a.hwndSettings)
		return
	}
	a.showMain()
	var wr RECT
	pGetWindowRect.Call(a.hwnd, uintptr(unsafe.Pointer(&wr)))

	sw, sh := int32(640), int32(470)
	hwnd := createWindow("设置 - 瓯教云同步", sw, sh, wr.Left+70, wr.Top+60)
	if hwnd == 0 {
		winMsgBox(a.hwnd, "设置窗口创建失败", "瓯教云同步", MB_OK|MB_ICONERROR)
		return
	}
	a.hwndSettings = hwnd
	a.settingsOpen = true
	pEnableWindow.Call(a.hwnd, 0)
	pShowWindow.Call(hwnd, SW_SHOW)
	// 置顶一瞬再取消置顶：绕过 Windows 前台锁定，保证设置框一定盖在主窗口上面
	pSetWindowPos.Call(hwnd, ^uintptr(0), 0, 0, 0, 0, 0x43)
	pSetWindowPos.Call(hwnd, ^uintptr(1), 0, 0, 0, 0, 0x43)
	pSetForegroundWindow.Call(hwnd)

	mkLabel := func(text string, x, y, w, h int32) uintptr {
		hnd := createCtrl("STATIC", text, WS_CHILD, x, y, w, h, hwnd, 0)
		sendMsg(hnd, WM_SETFONT, a.hFont, 1)
		return hnd
	}
	mkEdit := func(text string, x, y, w, h int32, id uintptr) uintptr {
		hnd := createCtrl("EDIT", text, WS_CHILD|WS_BORDER|WS_TABSTOP|ES_AUTOHSCROLL, x, y, w, h, hwnd, id)
		sendMsg(hnd, WM_SETFONT, a.hFont, 1)
		return hnd
	}

	cfg := a.ctrl.Config()

	mkLabel("API Token", 20, 22, 96, 22)
	a.hToken = mkEdit(cfg.Token, 120, 18, 490, 26, idToken)

	mkLabel("本地文件夹", 20, 64, 96, 22)
	a.hDir = mkEdit(cfg.Dir, 120, 60, 380, 26, idDir)
	a.hBrowse = createCtrl("BUTTON", "浏览…", WS_TABSTOP, 510, 60, 100, 27, hwnd, idBrowse)
	sendMsg(a.hBrowse, WM_SETFONT, a.hFont, 1)

	mkLabel("云端文件夹", 20, 106, 96, 22)
	a.hRemote = mkEdit(cfg.RemotePath, 120, 102, 490, 26, idRemote)
	hint1 := mkLabel("留空 = 个人文件根目录；只同步某个文件夹就填名称，如  教学资料/七上", 120, 132, 490, 20)
	sendMsg(hint1, WM_SETFONT, a.hFont, 1)

	mkLabel("同步间隔", 20, 170, 96, 22)
	a.hInterval = mkEdit(strconv.Itoa(cfg.Interval), 120, 166, 70, 26, idInterval)
	mkLabel("秒（最小 5，越大越省流量）", 200, 170, 260, 22)

	a.hDelete = createCtrl("BUTTON", "删除也同步（不勾选时，删掉的文件会被对方恢复）", WS_TABSTOP|BS_AUTOCHECKBOX, 120, 210, 500, 24, hwnd, idDelete)
	sendMsg(a.hDelete, WM_SETFONT, a.hFont, 1)
	if cfg.Delete {
		sendMsg(a.hDelete, BM_SETCHECK, 1, 0)
	}

	a.hAutostart = createCtrl("BUTTON", "开机自启动（登录 Windows 后自动在托盘里运行）", WS_TABSTOP|BS_AUTOCHECKBOX, 120, 242, 500, 24, hwnd, idAutostart)
	sendMsg(a.hAutostart, WM_SETFONT, a.hFont, 1)
	if cfg.Autostart {
		sendMsg(a.hAutostart, BM_SETCHECK, 1, 0)
	}

	note := mkLabel("说明：Token 等同账号权限，请勿把本程序的文件夹发给别人。\r\n高级选项（exclude 排除通配符、settle_seconds、min_free_mb）直接在 ohedu-sync.json 里改。", 20, 290, 590, 56)
	sendMsg(note, WM_SETFONT, a.hFont, 1)

	ok := createCtrl("BUTTON", "保存并应用", WS_TABSTOP, 390, 400, 120, 34, hwnd, idOK)
	cancel := createCtrl("BUTTON", "取消", WS_TABSTOP, 520, 400, 90, 34, hwnd, idCancel)
	sendMsg(ok, WM_SETFONT, a.hFont, 1)
	sendMsg(cancel, WM_SETFONT, a.hFont, 1)
}

func (a *app) closeSettings() {
	if a.hwndSettings != 0 {
		pEnableWindow.Call(a.hwnd, 1)
		pDestroyWindow.Call(a.hwndSettings)
		a.hwndSettings = 0
		a.settingsOpen = false
	}
}

func (a *app) saveSettings() {
	cfg := a.ctrl.Config()
	token := strings.TrimSpace(getText(a.hToken))
	dir := strings.TrimSpace(getText(a.hDir))
	if dir == "" {
		winMsgBox(a.hwndSettings, "本地文件夹不能为空。", "设置", MB_OK|MB_ICONWARNING)
		return
	}
	dir = cleanWinPath(dir)
	if token == "" {
		winMsgBox(a.hwndSettings, "API Token 不能为空。", "设置", MB_OK|MB_ICONWARNING)
		return
	}
	interval, err := strconv.Atoi(strings.TrimSpace(getText(a.hInterval)))
	if err != nil || interval < 5 {
		winMsgBox(a.hwndSettings, "同步间隔请填不小于 5 的整数（秒）。", "设置", MB_OK|MB_ICONWARNING)
		return
	}
	if interval > 3600 {
		interval = 3600
	}
	remote := strings.TrimSpace(getText(a.hRemote))
	remote = strings.Trim(strings.ReplaceAll(remote, "\\", "/"), "/")

	cfg.Token = token
	cfg.Dir = dir
	cfg.RemotePath = remote
	cfg.Interval = interval
	cfg.Delete = sendMsg(a.hDelete, BM_GETCHECK, 0, 0) == 1
	autostart := sendMsg(a.hAutostart, BM_GETCHECK, 0, 0) == 1
	cfg.Autostart = autostart
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBase
	}
	if cfg.SettleSeconds == 0 {
		cfg.SettleSeconds = 2
	}
	if cfg.MinFreeMB == 0 {
		cfg.MinFreeMB = 200
	}

	if err := SaveConfig(a.cfgPath, cfg); err != nil {
		winMsgBox(a.hwndSettings, "保存配置失败："+err.Error(), "设置", MB_OK|MB_ICONERROR)
		return
	}
	_ = setAutostart(autostart)
	a.ctrl.ApplyConfig(cfg)
	a.closeSettings()
	a.refreshUI()
}

func cleanWinPath(p string) string {
	p = strings.Trim(p, `"`)
	p = strings.TrimSpace(p)
	p = strings.ReplaceAll(p, "/", `\`)
	if len(p) > 3 {
		p = strings.TrimRight(p, `\`)
	}
	return p
}

// setAutostart 通过 reg.exe 写/删 HKCU Run 项（隐藏窗口执行，不闪黑框）。
func setAutostart(enable bool) error {
	const key = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`
	exe := joinPath(exeDir(), "ohedu-sync.exe")
	var cmd *exec.Cmd
	if enable {
		cmd = exec.Command("reg", "add", key, "/v", "OheduSync", "/t", "REG_SZ", "/d", `"`+exe+`"`, "/f")
	} else {
		cmd = exec.Command("reg", "delete", key, "/v", "OheduSync", "/f")
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Run()
}

// ---------------------------------------------------------------- 文件夹选择对话框

func browseFolder(owner uintptr, title string) string {
	buf := make([]uint16, 260)
	bi := BROWSEINFOW{
		HwndOwner:      owner,
		PszDisplayName: &buf[0],
		LpszTitle:      u16(title),
		UlFlags:        BIF_RETURNONLYFSDIRS | BIF_NEWDIALOGSTYLE,
	}
	pidl, _, _ := pSHBrowseForFolderW.Call(uintptr(unsafe.Pointer(&bi)))
	if pidl == 0 {
		return ""
	}
	defer pCoTaskMemFree.Call(pidl)
	out := make([]uint16, 260)
	r, _, _ := pSHGetPathFromIDListW.Call(pidl, uintptr(unsafe.Pointer(&out[0])))
	if r == 0 {
		return ""
	}
	return syscall.UTF16ToString(out)
}
