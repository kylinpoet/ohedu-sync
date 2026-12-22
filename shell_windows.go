//go:build windows && !cli

// shell_windows.go —— 用 ShellExecuteW 打开本地文件夹（不依赖 PATH）
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

var (
	sh32           = syscall.NewLazyDLL("shell32.dll")
	pShellExecuteW = sh32.NewProc("ShellExecuteW")
)

// openFolder 在资源管理器里打开 dir。返回 nil 表示成功，否则返回可展示给用户的错误。
// 说明：不能用 exec.Command("explorer", dir) —— 它依赖 PATH/PATHEXT 能解析出 explorer.exe，
// 在精简 PATH 环境里会报「executable file not found in %PATH%」而静默失败。
// ShellExecuteW("open", 文件夹) 就是资源管理器里双击文件夹的标准行为。
func openFolder(dir string) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return errors.New("本地文件夹未设置")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建文件夹失败：%v", err)
	}
	verb := tU16("open")
	target := tU16(dir)
	r, _, _ := pShellExecuteW.Call(0,
		uintptr(unsafe.Pointer(verb)),
		uintptr(unsafe.Pointer(target)),
		0, 0, 5 /* SW_SHOWNORMAL */)
	if r > 32 { // ShellExecute 成功返回值 > 32
		return nil
	}
	// 兜底：用 %SystemRoot%\explorer.exe 的绝对路径再试一次
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	if err := exec.Command(filepath.Join(root, "explorer.exe"), dir).Start(); err != nil {
		return fmt.Errorf("ShellExecuteW 返回 %d，explorer.exe 也打不开：%v", r, err)
	}
	return nil
}
