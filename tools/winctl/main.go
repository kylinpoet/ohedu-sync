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
	user32               = syscall.NewLazyDLL("user32.dll")
	pEnumWindows         = user32.NewProc("EnumWindows")
	pGetWindowTextW      = user32.NewProc("GetWindowTextW")
	pGetClassNameW       = user32.NewProc("GetClassNameW")
	pPostMessageW        = user32.NewProc("PostMessageW")
	pIsWindowVisible     = user32.NewProc("IsWindowVisible")
	pShowWindow          = user32.NewProc("ShowWindow")
	pIsWindowEnabled     = user32.NewProc("IsWindowEnabled")
	pSetWindowPos        = user32.NewProc("SetWindowPos")
	pGetWindowRect       = user32.NewProc("GetWindowRect")
	pBringWindowToTop    = user32.NewProc("BringWindowToTop")
	pSetForegroundWindow = user32.NewProc("SetForegroundWindow")
	pKeybdEvent          = user32.NewProc("keybd_event")
	pGetWindowThreadProcessId = user32.NewProc("GetWindowThreadProcessId")
	pEnumChildWindows         = user32.NewProc("EnumChildWindows")
)

func dumpChildren(hwnd uintptr) {
	cb := syscall.NewCallback(func(child uintptr, lparam uintptr) uintptr {
		fmt.Printf("  child class=%q text=%q\n", classOf(child), titleOf(child))
		return 1
	})
	pEnumChildWindows.Call(hwnd, cb, 0)
}

func titleOf(h uintptr) string {
	t := make([]uint16, 256)
	pGetWindowTextW.Call(h, uintptr(unsafe.Pointer(&t[0])), 256)
	return syscall.UTF16ToString(t)
}

func classOf(h uintptr) string {
	c := make([]uint16, 128)
	pGetClassNameW.Call(h, uintptr(unsafe.Pointer(&c[0])), 128)
	return syscall.UTF16ToString(c)
}

const marker = "瓯教云同步"

func findTitle(sub string) uintptr {
	var found uintptr
	cb := syscall.NewCallback(func(hwnd uintptr, lparam uintptr) uintptr {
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
	if cmd == "children" {
		v, _ := strconv.ParseUint(os.Args[2], 10, 64)
		dumpChildren(uintptr(v))
		return
	}
	if cmd == "pid" {
		want, _ := strconv.Atoi(os.Args[2])
		cb := syscall.NewCallback(func(hwnd uintptr, lparam uintptr) uintptr {
			var pid uint32
			pGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
			if int(pid) != want {
				return 1
			}
			vis, _, _ := pIsWindowVisible.Call(hwnd)
			var rc [4]int32
			pGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&rc[0])))
			fmt.Printf("hwnd=%d class=%q visible=%d rect=(%d,%d)-(%d,%d) title=%q\n", hwnd, classOf(hwnd), vis, rc[0], rc[1], rc[2], rc[3], titleOf(hwnd))
			return 1
		})
		pEnumWindows.Call(cb, 0)
		return
	}
	if cmd == "list" {
		filter := marker
		if len(os.Args) > 2 {
			filter = os.Args[2]
		}
		cb := syscall.NewCallback(func(hwnd uintptr, lparam uintptr) uintptr {
			t := titleOf(hwnd)
			if !strings.Contains(t, filter) {
				return 1
			}
			vis, _, _ := pIsWindowVisible.Call(hwnd)
			en, _, _ := pIsWindowEnabled.Call(hwnd)
			var rc [4]int32
			pGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&rc[0])))
			fmt.Printf("hwnd=%d class=%q visible=%d enabled=%d rect=(%d,%d)-(%d,%d) title=%q\n", hwnd, classOf(hwnd), vis, en, rc[0], rc[1], rc[2], rc[3], t)
			return 1
		})
		pEnumWindows.Call(cb, 0)
		return
	}
	sub := marker
	switch cmd {
	case "cmd", "close", "min":
		sub = "瓯教云同步"
	default:
		if len(os.Args) > 2 {
			sub = os.Args[2]
		}
	}
	h := findTitle(sub)
	if h == 0 {
		fmt.Println("window not found")
		os.Exit(2)
	}
	switch cmd {
	case "cmd":
		id, _ := strconv.Atoi(os.Args[2])
		pPostMessageW.Call(h, 0x0111, uintptr(id), 0)
		fmt.Println("posted WM_COMMAND", id)
	case "min":
		pPostMessageW.Call(h, 0x0112, 0xF020, 0)
		fmt.Println("posted minimize")
	case "close":
		pPostMessageW.Call(h, 0x0010, 0, 0)
		fmt.Println("posted WM_CLOSE")
	case "show":
		pShowWindow.Call(h, 5)
		fmt.Println("shown")
	case "front":
		pKeybdEvent.Call(0x12, 0, 0, 0)
		pKeybdEvent.Call(0x12, 0, 2, 0)
		pShowWindow.Call(h, 5)
		pBringWindowToTop.Call(h)
		pSetForegroundWindow.Call(h)
		r, _, _ := pSetWindowPos.Call(h, ^uintptr(0), 0, 0, 0, 0, 0x43)
		fmt.Println("front done, SetWindowPos result:", r)
	case "top", "untop":
		after := ^uintptr(0)
		if cmd == "untop" {
			after = ^uintptr(1)
		}
		pSetWindowPos.Call(h, after, 0, 0, 0, 0, 0x43)
		fmt.Println("topmost toggled:", cmd)
	}
}
