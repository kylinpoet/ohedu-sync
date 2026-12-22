//go:build cli

// main.go —— 瓯教云同步客户端（命令行版，构建：go build -tags cli -o ohedu-cli.exe .）
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

type logger struct {
	mu   sync.Mutex
	w    io.Writer
	file *os.File
}

func newLogger(logPath string) *logger {
	l := &logger{w: os.Stdout}
	if logPath != "" {
		if st, err := os.Stat(logPath); err == nil && st.Size() > 2*1024*1024 {
			_ = os.Rename(logPath, logPath+".old")
		}
		if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			l.file = f
			l.w = io.MultiWriter(os.Stdout, f)
		}
	}
	return l
}

func (l *logger) Close() {
	if l.file != nil {
		_ = l.file.Close()
	}
}

func (l *logger) printf(format string, a ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(l.w, "%s %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, a...))
}

func main() {
	cfgPath := flag.String("config", filepath.Join(exeDir(), "ohedu-sync.json"), "配置文件路径")
	flagDir := flag.String("dir", "", "本地同步目录（覆盖配置）")
	flagToken := flag.String("token", "", "API Token（覆盖配置）")
	flagBase := flag.String("base", "", "开放平台地址（覆盖配置）")
	flagRemote := flag.String("remote", "", "只同步云端某个文件夹（如 教学资料/七上），空=个人文件根目录")
	flagInterval := flag.Int("interval", 0, "轮询间隔秒数（覆盖配置）")
	flagDelete := flag.Bool("delete", false, "开启后：任意一侧删除文件，另一侧也删除（默认关闭，删了会被恢复）")
	flagOnce := flag.Bool("once", false, "只同步一轮就退出")
	flagDry := flag.Bool("dry-run", false, "只演练不实际改动，打印将要做的事")
	flagVersion := flag.Bool("version", false, "显示版本")
	flag.Parse()

	if *flagVersion {
		fmt.Println("ohedu-sync", appVersion)
		return
	}

	cfg := defaultConfig()
	if b, err := os.ReadFile(*cfgPath); err == nil {
		if err := json.Unmarshal(b, &cfg); err != nil {
			fmt.Fprintf(os.Stderr, "配置文件 %s 解析失败：%v\n", *cfgPath, err)
			os.Exit(2)
		}
	}
	if *flagDir != "" {
		cfg.Dir = *flagDir
	}
	if *flagToken != "" {
		cfg.Token = *flagToken
	}
	if *flagBase != "" {
		cfg.BaseURL = *flagBase
	}
	if *flagRemote != "" {
		cfg.RemotePath = *flagRemote
	}
	if *flagInterval > 0 {
		cfg.Interval = *flagInterval
	}
	if *flagDelete {
		cfg.Delete = true
	}
	if strings.TrimSpace(cfg.Token) == "" {
		fmt.Println("!! 没有配置 token。")
		fmt.Printf("   请把 token 填到 %s 的 token 字段（亿方云网页端 → 头像 → 设置 → 账号设置 → API Token）\n", *cfgPath)
		os.Exit(2)
	}
	if cfg.Dir == "" {
		home, _ := os.UserHomeDir()
		cfg.Dir = filepath.Join(home, "瓯教云同步")
	}
	cfg.Dir = filepath.Clean(cfg.Dir)
	if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "!! 无法创建本地目录 %s：%v\n", cfg.Dir, err)
		os.Exit(2)
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 30
	}

	lg := newLogger(filepath.Join(exeDir(), "ohedu-sync.log"))
	defer lg.Close()

	api := NewClient(cfg.Token, cfg.BaseURL)
	name, ent, err := api.UserInfo()
	if err != nil {
		lg.printf("!! 连接失败（token 可能失效）：%v", err)
		os.Exit(1)
	}

	rootID, err := ResolveRemotePath(api, cfg.RemotePath)
	if err != nil {
		lg.printf("!! %v", err)
		os.Exit(1)
	}

	eng := NewEngine(api, cfg.Dir, rootID, cfg.Delete, *flagDry, lg.printf)
	eng.Exclude = cfg.Exclude
	eng.SettleSeconds = cfg.SettleSeconds
	eng.MinFreeMB = cfg.MinFreeMB
	eng.CleanupTemp()

	lg.printf("============================================================")
	lg.printf(" 瓯教云同步客户端 v%s", appVersion)
	lg.printf(" 账号：%s @ %s", name, ent)
	remoteDesc := "个人文件根目录"
	if strings.TrimSpace(cfg.RemotePath) != "" {
		remoteDesc = "个人文件 / " + strings.Trim(strings.ReplaceAll(cfg.RemotePath, "\\", "/"), "/")
	}
	lg.printf(" 云端：%s（%s）", cfg.BaseURL, remoteDesc)
	lg.printf(" 本地：%s", cfg.Dir)
	mode := "关闭（删除会被对方恢复）"
	if cfg.Delete {
		mode = "开启（双向删除）"
	}
	lg.printf(" 删除同步：%s | 间隔：%d 秒", mode, cfg.Interval)
	if *flagDry {
		lg.printf(" 当前是 --dry-run 演练模式，不会真的改动文件")
	}
	lg.printf(" 按 Ctrl+C 退出")
	lg.printf("============================================================")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	round := 0
	for {
		round++
		start := time.Now()
		st, _ := eng.SyncOnce()
		if st.Empty() {
			if round == 1 || *flagOnce {
				lg.printf("已是最新，没有变化。")
			}
		} else {
			lg.printf("本轮完成：下载 %d，上传 %d，更新 %d，新建目录 本地%d/云端%d，删除 本地%d/云端%d，冲突 %d，错误 %d（%.1fs）",
				st.Downloaded, st.Uploaded, st.Updated, st.MkdirLocal, st.MkdirRemote,
				st.DeletedLocal, st.DeletedRemote, st.Conflicts, st.Errors, time.Since(start).Seconds())
		}
		if *flagOnce {
			if st.Errors > 0 {
				os.Exit(1)
			}
			return
		}
		select {
		case <-ctx.Done():
			lg.printf("已退出。")
			return
		case <-time.After(time.Duration(cfg.Interval) * time.Second):
		}
	}
}
