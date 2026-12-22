//go:build windows && !cli

// app.go —— Wails v2 桌面应用：窗口、前后端绑定、托盘联动
package main

import (
	"context"
	"embed"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"sync/atomic"
	"time"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	wopt "github.com/wailsapp/wails/v2/pkg/options/windows"
	wrt "github.com/wailsapp/wails/v2/pkg/runtime"
)

//go:embed all:frontend/dist
var assets embed.FS

type App struct {
	ctrl     *Controller
	cfgPath  string
	ctx      context.Context
	tray     *trayIcon
	quitting atomic.Bool
	lastUI   atomic.Int64
}

type StatsDTO struct {
	Downloaded int `json:"downloaded"`
	Uploaded   int `json:"uploaded"`
	Updated    int `json:"updated"`
	Conflicts  int `json:"conflicts"`
	Errors     int `json:"errors"`
}

type StateDTO struct {
	Account    string   `json:"account"`
	LocalDir   string   `json:"localDir"`
	RemoteDesc string   `json:"remoteDesc"`
	StatusKind string   `json:"statusKind"`
	StatusText string   `json:"statusText"`
	Current    string   `json:"current"`
	Paused     bool     `json:"paused"`
	LastSync   string   `json:"lastSync"`
	NextIn     int      `json:"nextIn"`
	Round      StatsDTO `json:"round"`
	Total      StatsDTO `json:"total"`
	Seq        int      `json:"seq"`
	Logs       []string `json:"logs"`
	Version    string   `json:"version"`
}

// GetState 前端每 500ms 轮询一次：状态快照 + 增量日志。
func (a *App) GetState(sinceSeq int) StateDTO {
	a.lastUI.Store(time.Now().Unix())
	s := a.ctrl.Snapshot()
	logs, seq := a.ctrl.LogsSince(sinceSeq)
	if logs == nil {
		logs = []string{}
	}
	return StateDTO{
		Account: s.Account, LocalDir: s.LocalDir, RemoteDesc: s.RemoteDesc,
		StatusKind: s.StatusKind, StatusText: s.StatusText, Current: s.Current,
		Paused: s.Paused, LastSync: s.LastSync, NextIn: s.NextIn,
		Round: StatsDTO{Downloaded: s.Round.Downloaded, Uploaded: s.Round.Uploaded, Updated: s.Round.Updated, Conflicts: s.Round.Conflicts, Errors: s.Round.Errors},
		Total: StatsDTO{Downloaded: s.Total.Downloaded, Uploaded: s.Total.Uploaded, Updated: s.Total.Updated, Conflicts: s.Total.Conflicts},
		Seq:   seq, Logs: logs, Version: s.Version,
	}
}

func (a *App) SyncNow()          { a.ctrl.SyncNow() }
func (a *App) TogglePause() bool { return a.ctrl.TogglePause() }
func (a *App) Version() string   { return appVersion }

// OpenLocalDir 用资源管理器打开本地同步文件夹；返回空串表示成功，否则是错误信息。
func (a *App) OpenLocalDir() string {
	if err := openFolder(a.ctrl.Config().Dir); err != nil {
		a.ctrl.logf("!! 打开本地文件夹失败: %v", err)
		return "打开文件夹失败：" + err.Error()
	}
	return ""
}

// PickDir 弹出系统文件夹选择对话框。
func (a *App) PickDir() string {
	cfg := a.ctrl.Config()
	dir, err := wrt.OpenDirectoryDialog(a.ctx, wrt.OpenDialogOptions{
		Title:                "选择本地同步文件夹",
		DefaultDirectory:     cfg.Dir,
		CanCreateDirectories: true,
	})
	if err != nil {
		return ""
	}
	return dir
}

func (a *App) GetConfig() Config { return a.ctrl.Config() }

// SaveConfig 校验并保存配置，返回空字符串表示成功，否则是给用户看的错误信息。
func (a *App) SaveConfig(cfg Config) string {
	cfg.Token = strings.TrimSpace(cfg.Token)
	cfg.Dir = cleanWinPath(cfg.Dir)
	cfg.RemotePath = strings.Trim(strings.ReplaceAll(strings.TrimSpace(cfg.RemotePath), "\\", "/"), "/")
	if cfg.Token == "" {
		return "API Token 不能为空"
	}
	if cfg.Dir == "" {
		return "本地文件夹不能为空"
	}
	if cfg.Interval < 5 {
		return "同步间隔不能小于 5 秒"
	}
	if cfg.Interval > 3600 {
		cfg.Interval = 3600
	}
	if cfg.SettleSeconds < 0 {
		cfg.SettleSeconds = 0
	}
	if cfg.SettleSeconds == 0 {
		cfg.SettleSeconds = 2
	}
	if cfg.SettleSeconds > 600 {
		cfg.SettleSeconds = 600
	}
	if cfg.MinFreeMB <= 0 {
		cfg.MinFreeMB = 200
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBase
	}
	// 清理空白排除项
	var ex []string
	for _, p := range cfg.Exclude {
		p = strings.TrimSpace(p)
		if p != "" {
			ex = append(ex, p)
		}
	}
	cfg.Exclude = ex

	if err := SaveConfig(a.cfgPath, cfg); err != nil {
		return "保存配置失败：" + err.Error()
	}
	_ = setAutostart(cfg.Autostart)
	a.ctrl.ApplyConfig(cfg)
	return ""
}

// QuitApp 彻底退出（前端「退出」按钮 / 托盘「退出」）。
func (a *App) QuitApp() { a.quit() }

func (a *App) quit() {
	if a.quitting.Swap(true) {
		return
	}
	if a.ctx != nil {
		wrt.Quit(a.ctx)
	} else {
		os.Exit(0)
	}
}

// showMain 从托盘把窗口叫出来。
func (a *App) showMain() {
	if a.ctx == nil {
		return
	}
	wrt.WindowUnminimise(a.ctx)
	wrt.WindowShow(a.ctx)
	wrt.EventsEmit(a.ctx, "shown")
}

func (a *App) openSettingsFromTray() {
	a.showMain()
	if a.ctx != nil {
		wrt.EventsEmit(a.ctx, "open-settings")
	}
}

// onBeforeClose：点窗口 X 时不退出，而是隐藏到托盘；只有真正「退出」才放行。
func (a *App) onBeforeClose(ctx context.Context) bool {
	if a.quitting.Load() {
		return false
	}
	wrt.WindowHide(ctx)
	if a.tray != nil {
		a.tray.balloon("瓯教云同步仍在后台运行", "窗口已隐藏到托盘，双击托盘图标可重新打开；要退出请右键托盘图标 → 退出。")
	}
	return true
}

func (a *App) onStartup(ctx context.Context) {
	a.ctx = ctx
	a.lastUI.Store(time.Now().Unix())
	a.tray = newTray(a)
	a.ctrl.Start()
	go a.watchUI()
	go a.trayStateLoop()
}

// watchUI：前端轮询断流超过 6 秒说明 Go 侧卡住，把堆栈写进 stack.log 方便排查。
func (a *App) watchUI() {
	for {
		time.Sleep(3 * time.Second)
		if a.quitting.Load() {
			return
		}
		if time.Now().Unix()-a.lastUI.Load() > 8 {
			_ = os.WriteFile(filepath.Join(exeDir(), "stack.log"), debug.Stack(), 0o644)
		}
	}
}

// trayStateLoop：刷新托盘悬停提示；Token 失效/掉线时弹气泡。
func (a *App) trayStateLoop() {
	lastKind := ""
	lastTip := ""
	for {
		time.Sleep(700 * time.Millisecond)
		if a.quitting.Load() {
			return
		}
		s := a.ctrl.Snapshot()
		label := map[string]string{
			"init": "启动中", "syncing": "同步中", "idle": "空闲", "paused": "已暂停",
			"offline": "离线", "autherr": "Token 失效", "error": "出错",
		}[s.StatusKind]
		if label == "" {
			label = s.StatusKind
		}
		tip := "瓯教云同步 · " + label
		if tip != lastTip && a.tray != nil {
			lastTip = tip
			a.tray.setTip(tip)
		}
		if s.StatusKind != lastKind {
			if s.StatusKind == "autherr" && lastKind != "" {
				if a.tray != nil {
					a.tray.balloon("瓯教云同步：Token 失效", "请在「设置…」里更新 API Token。")
				}
			}
			lastKind = s.StatusKind
		}
	}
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
	exe := filepath.Join(exeDir(), "ohedu-sync.exe")
	var cmd *exec.Cmd
	if enable {
		cmd = exec.Command("reg", "add", key, "/v", "OheduSync", "/t", "REG_SZ", "/d", `"`+exe+`"`, "/f")
	} else {
		cmd = exec.Command("reg", "delete", key, "/v", "OheduSync", "/f")
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Run()
}

func main() {
	// 高分屏清晰渲染
	setDPIAware()

	cfgPath := filepath.Join(exeDir(), "ohedu-sync.json")
	if len(os.Args) >= 3 && os.Args[1] == "--config" {
		cfgPath = os.Args[2]
	}
	a := &App{ctrl: NewController(cfgPath), cfgPath: cfgPath}

	webAssets, subErr := fs.Sub(assets, "frontend/dist")
	if subErr != nil {
		winMsgBox("界面资源加载失败：" + subErr.Error())
		return
	}

	err := wails.Run(&options.App{
		Title:            "瓯教云同步",
		Width:            1000,
		Height:           760,
		MinWidth:         900,
		MinHeight:        660,
		AssetServer:      &assetserver.Options{Assets: webAssets},
		BackgroundColour: &options.RGBA{R: 243, G: 249, B: 247, A: 255},
		OnStartup:        a.onStartup,
		OnBeforeClose:    a.onBeforeClose,
		Bind:             []interface{}{a},
		SingleInstanceLock: &options.SingleInstanceLock{
			UniqueId: "ohedu-sync-desktop-9b2f",
			OnSecondInstanceLaunch: func(_ options.SecondInstanceData) {
				go a.showMain()
			},
		},
		Windows: &wopt.Options{
			Theme: wopt.Light,
		},
	})
	if err != nil {
		winMsgBox("瓯教云同步启动失败：\n" + err.Error() + "\n\n请确认系统已安装 Microsoft Edge WebView2 运行时（Win10/11 一般自带）。")
	}
	a.ctrl.Stop()
	if a.tray != nil {
		a.tray.remove()
	}
}
