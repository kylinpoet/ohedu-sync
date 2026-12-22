// 窗口控制小工具（测试用）：go build -o _winctl.exe ./tools/winctl
package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

var (
	user32           = syscall.NewLazyDLL("user32.dll")
	pEnumWindows     = user32.NewProc("EnumWindows")
	pFindWindowW     = user32.NewProc("FindWindowW")
	pGetWindowTextW  = user32.NewProc("GetWindowTextW")
	pGetClassNameW   = user32.NewProc("GetClassNameW")
	pPostMessageW    = user32.NewProc("PostMessageW")
	pIsWindowVisible = user32.NewProc("IsWindowVisible")
	pShowWindow      = user32.NewProc("ShowWindow")
	pIsWindowEnabled = user32.NewProc("IsWindowEnabled")
	pSetWindowPos    = user32.NewProc("SetWindowPos")
	pGetWindowRect   = user32.NewProc("GetWindowRect")
	pBringWindowToTop = user32.NewProc("BringWindowToTop")
	pSetForegroundWindow = user32.NewProc("SetForegroundWindow")
	pKeybdEvent      = user32.NewProc("keybd_event")
)

func u16(s string) *uint16 { p, _ := syscall.UTF16PtrFromString(s); return p }

func titleOf(h uintptr) string {
	t := make([]uint16, 256)
	pGetWindowTextW.Call(h, uintptr(unsafe.Pointer(&t[0])), 256)
	return syscall.UTF16ToString(t)
}

func find() uintptr {
	h, _, _ := pFindWindowW.Call(uintptr(unsafe.Pointer(u16("OheduSyncWnd"))), 0)
	return h
}

func findTitle(sub string) uintptr {
	var found uintptr
	cb := syscall.NewCallback(func(hwnd uintptr, lparam uintptr) uintptr {
		cls := make([]uint16, 128)
		pGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&cls[0])), 128)
		if syscall.UTF16ToString(cls) != "OheduSyncWnd" {
			return 1
		}
		if strings.Contains(titleOf(hwnd), sub) {
			if found == 0 {
				found = hwnd
			}
		}
		return 1
	})
	pEnumWindows.Call(cb, 0)
	return found
}

func main() {
	cmd := os.Args[1]
	if cmd == "list" {
		cb := syscall.NewCallback(func(hwnd uintptr, lparam uintptr) uintptr {
			cls := make([]uint16, 128)
			pGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&cls[0])), 128)
			if syscall.UTF16ToString(cls) != "OheduSyncWnd" {
				return 1
			}
			vis, _, _ := pIsWindowVisible.Call(hwnd)
			en, _, _ := pIsWindowEnabled.Call(hwnd)
			var rc [4]int32
			pGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&rc[0])))
			fmt.Printf("hwnd=%d visible=%d enabled=%d rect=(%d,%d)-(%d,%d) title=%q\n", hwnd, vis, en, rc[0], rc[1], rc[2], rc[3], titleOf(hwnd))
			return 1
		})
		pEnumWindows.Call(cb, 0)
		return
	}
	h := find()
	if cmd == "front" {
		h := findTitle(os.Args[2])
		if h == 0 {
			fmt.Println("window not found by title")
			os.Exit(2)
		}
		// 模拟按一下 Alt，解除 Windows 前台锁定，再置前
		pKeybdEvent.Call(0x12, 0, 0, 0)
		pKeybdEvent.Call(0x12, 0, 2, 0)
		pShowWindow.Call(h, 5)
		pBringWindowToTop.Call(h)
		pSetForegroundWindow.Call(h)
		r, _, _ := pSetWindowPos.Call(h, ^uintptr(0), 0, 0, 0, 0, 0x43)
		fmt.Println("front done, SetWindowPos result:", r)
		return
	}
	if cmd == "top" || cmd == "untop" {
		h = findTitle(os.Args[2])
		if h == 0 {
			fmt.Println("window not found by title")
			os.Exit(2)
		}
		after := ^uintptr(0) // HWND_TOPMOST
		if cmd == "untop" {
			after = ^uintptr(1) // HWND_NOTOPMOST
		}
		pSetWindowPos.Call(h, after, 0, 0, 0, 0, 0x43) // SWP_NOMOVE|SWP_NOSIZE|SWP_SHOWWINDOW
		fmt.Println("topmost toggled:", cmd)
		return
	}
	if h == 0 {
		fmt.Println("window not found")
		os.Exit(2)
	}
	switch cmd {
	case "cmd": // WM_COMMAND id
		id, _ := strconv.Atoi(os.Args[2])
		if len(os.Args) > 3 {
			if hh := findTitle(os.Args[3]); hh != 0 {
				h = hh
			}
		}
		pPostMessageW.Call(h, 0x0111, uintptr(id), 0)
		fmt.Println("posted WM_COMMAND", id)
	case "min":
		pPostMessageW.Call(h, 0x0112, 0xF020, 0)
		fmt.Println("posted minimize")
	case "tray-restore":
		pPostMessageW.Call(h, 0x8001, 0, 0x0203)
		fmt.Println("posted tray double-click")
	case "show":
		pShowWindow.Call(h, 5)
		fmt.Println("shown")
	case "state":
		v, _, _ := pIsWindowVisible.Call(h)
		fmt.Println("visible=", v)
	}
}
