// controller.go —— 引擎的后台调度：配置、重试/退避、暂停、日志、状态快照
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

func exeDir() string {
	p, err := os.Executable()
	if err != nil {
		return "."
	}
	return filepath.Dir(p)
}

const appVersion = "1.2.1"

func defaultConfig() Config {
	return Config{BaseURL: defaultBase, Interval: 30, SettleSeconds: 2, MinFreeMB: 200}
}

// LoadConfig 读取配置文件；文件不存在时返回默认配置。
func LoadConfig(path string) (Config, error) {
	cfg := defaultConfig()
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &cfg); err != nil {
			return cfg, fmt.Errorf("配置文件 %s 解析失败：%v", path, err)
		}
	} else if !os.IsNotExist(err) {
		return cfg, err
	}
	return cfg, nil
}

// SaveConfig 原子写配置文件（先写临时文件再改名，防止写一半断电把配置弄坏）。
func SaveConfig(path string, cfg Config) error {
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

type Snap struct {
	Account    string
	LocalDir   string
	RemoteDesc string
	StatusKind string // init / syncing / idle / paused / offline / autherr / error
	StatusText string
	Current    string // 当前正在做的事（下载 xxx / 上传 xxx）
	Paused     bool
	LastSync   string
	RoundLine  string
	TotalLine  string
	LogSeq     int
	Version    string
	NextIn     int   // 距下次自动同步还有多少秒（0=正在同步/暂停/未知）
	Round      Stats // 本轮计数
	Total      Stats // 累计计数
}

type Controller struct {
	mu       sync.Mutex
	cfgPath  string
	logPath  string
	cfg      Config
	logs     []string
	logSeq   int
	logFile  *os.File
	account  string
	kind     string
	text     string
	current  string
	paused   bool
	lastSync time.Time
	lastDur  time.Duration
	round    Stats
	total    Stats
	nextRun  time.Time

	api        *Client
	eng        *Engine
	wake       chan struct{}
	restart    chan Config
	quit       chan struct{}
	quitOnce   sync.Once
	started    bool
	idleLogged bool
}

func NewController(cfgPath string) *Controller {
	c := &Controller{
		cfgPath: cfgPath,
		wake:    make(chan struct{}, 1),
		restart: make(chan Config, 1),
		quit:    make(chan struct{}),
		kind:    "init",
		text:    "启动中…",
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		c.addLog("!! " + err.Error())
	}
	c.cfg = cfg
	c.logPath = filepath.Join(filepath.Dir(cfgPath), "ohedu-sync.log")
	c.openLog()
	return c
}

func (c *Controller) openLog() {
	if st, err := os.Stat(c.logPath); err == nil && st.Size() > 2*1024*1024 {
		_ = os.Rename(c.logPath, c.logPath+".old")
	}
	if f, err := os.OpenFile(c.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		c.logFile = f
	}
}

// ---------- 日志 ----------

func (c *Controller) addLog(s string) {
	line := time.Now().Format("15:04:05") + " " + s
	c.mu.Lock()
	c.logs = append(c.logs, line)
	if len(c.logs) > 800 {
		c.logs = c.logs[len(c.logs)-800:]
	}
	c.logSeq++
	if c.logFile != nil {
		_, _ = c.logFile.WriteString(time.Now().Format("2006-01-02 ") + line + "\n")
	}
	c.mu.Unlock()
}

func (c *Controller) logf(format string, a ...any) { c.addLog(fmt.Sprintf(format, a...)) }

// LogsSince 返回 seq 之后的日志行，以及新的 seq。
func (c *Controller) LogsSince(seq int) ([]string, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if seq >= c.logSeq {
		return nil, c.logSeq
	}
	// 只保留最近 800 行，seq 与切片下标对应关系：最旧一行的 seq = logSeq - len(logs) + 1
	firstSeq := c.logSeq - len(c.logs) + 1
	if seq < firstSeq-1 {
		seq = firstSeq - 1
	}
	start := seq + 1 - firstSeq
	if start < 0 {
		start = 0
	}
	out := append([]string(nil), c.logs[start:]...)
	return out, c.logSeq
}

// ---------- 状态 ----------

func (c *Controller) setStatus(kind, text string) {
	c.mu.Lock()
	c.kind, c.text = kind, text
	c.mu.Unlock()
}

func (c *Controller) setCurrent(s string) {
	c.mu.Lock()
	c.current = s
	c.mu.Unlock()
}

func (c *Controller) setNextRun(t time.Time) {
	c.mu.Lock()
	c.nextRun = t
	c.mu.Unlock()
}

func (c *Controller) Snapshot() Snap {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := Snap{
		Account:    c.account,
		LocalDir:   c.cfg.Dir,
		RemoteDesc: c.remoteDescLocked(),
		StatusKind: c.kind,
		StatusText: c.text,
		Current:    c.current,
		Paused:     c.paused,
		LogSeq:     c.logSeq,
		Version:    appVersion,
	}
	if !c.lastSync.IsZero() {
		s.LastSync = fmt.Sprintf("上次同步 %s（%.1fs）", c.lastSync.Format("15:04:05"), c.lastDur.Seconds())
	} else {
		s.LastSync = "尚未同步"
	}
	s.Round = c.round
	s.Total = c.total
	if !c.nextRun.IsZero() {
		if d := int(time.Until(c.nextRun).Seconds()); d > 0 {
			s.NextIn = d
		}
	}
	s.RoundLine = fmt.Sprintf("本轮：↓ 下载 %d   ↑ 上传 %d   ↻ 更新 %d   ⚡ 冲突 %d   ! 错误 %d",
		c.round.Downloaded, c.round.Uploaded, c.round.Updated, c.round.Conflicts, c.round.Errors)
	s.TotalLine = fmt.Sprintf("累计：↓ %d   ↑ %d   ↻ %d   ⚡ %d", c.total.Downloaded, c.total.Uploaded, c.total.Updated, c.total.Conflicts)
	return s
}

func (c *Controller) remoteDescLocked() string {
	rp := strings.Trim(strings.ReplaceAll(c.cfg.RemotePath, "\\", "/"), "/")
	if rp == "" {
		return "个人文件（根目录）"
	}
	return "个人文件 / " + rp
}

func (c *Controller) Paused() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paused
}

func (c *Controller) Config() Config {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cfg
}

// ---------- 外部操作 ----------

// Start 启动后台调度。
func (c *Controller) Start() {
	if c.started {
		return
	}
	c.started = true
	go c.run()
}

// SyncNow 立刻开始一轮同步（会打断等待）。
func (c *Controller) SyncNow() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// TogglePause 切换暂停/继续；返回切换后是否处于暂停状态。
func (c *Controller) TogglePause() bool {
	c.mu.Lock()
	c.paused = !c.paused
	p := c.paused
	if p {
		c.kind, c.text = "paused", "已暂停（点「继续」或托盘菜单恢复）"
	} else {
		c.kind, c.text = "idle", "正在恢复…"
	}
	c.mu.Unlock()
	if !p {
		c.SyncNow()
	}
	return p
}

// ApplyConfig 应用新配置（由工作协程重建连接与引擎）。
func (c *Controller) ApplyConfig(cfg Config) {
	select {
	case <-c.restart:
	default:
	}
	c.restart <- cfg
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *Controller) Stop() {
	c.quitOnce.Do(func() { close(c.quit) })
}

// ---------- 后台循环 ----------

func (c *Controller) run() {
	backoff := 0
	var pending *Config
	for {
		// 1) 有配置变更就先重建
		select {
		case nc := <-c.restart:
			pending = &nc
		default:
		}
		if pending != nil {
			cfg := *pending
			pending = nil
			c.mu.Lock()
			c.cfg = cfg
			c.mu.Unlock()
			if err := c.build(cfg); err != nil {
				c.setStatus("error", "配置有误："+err.Error())
				c.logf("!! 应用配置失败：%v", err)
				if !c.sleep(5 * time.Second) {
					return
				}
				continue
			}
			backoff = 0
		}

		if c.eng == nil {
			// 首次进入（或上次重建失败）：用当前配置尝试建立连接
			cfg := c.Config()
			if err := c.build(cfg); err != nil {
				kind := "error"
				if isAuthErr(err) {
					kind = "autherr"
				} else if isNetErr(err) {
					kind = "offline"
				}
				c.setStatus(kind, friendlyErr(err)+" —— 点「设置…」可重新配置")
				c.logf("!! 连接失败：%v", err)
				if !c.sleep(5 * time.Second) {
					return
				}
				continue
			}
			backoff = 0
		}

		if c.Paused() {
			c.setNextRun(time.Time{})
			if !c.waitWake(time.Second) {
				return
			}
			continue
		}

		// 2) 跑一轮
		c.mu.Lock()
		c.current = ""
		c.mu.Unlock()
		c.setStatus("syncing", "同步中…")
		start := time.Now()
		st, err := c.eng.SyncOnce()
		dur := time.Since(start)
		interval := c.interval()

		if err != nil {
			backoff++
			if backoff > 6 {
				backoff = 6
			}
			wait := time.Duration(backoff) * time.Duration(interval) * time.Second
			if wait < 5*time.Second {
				wait = 5 * time.Second
			}
			if wait > 5*time.Minute {
				wait = 5 * time.Minute
			}
			if isAuthErr(err) {
				c.setStatus("autherr", "Token 失效或未授权 —— 点「设置…」更新 Token")
				wait = 60 * time.Second
			} else if isNetErr(err) {
				c.setStatus("offline", fmt.Sprintf("网络不可用/云端连不上，%d 秒后重试", int(wait.Seconds())))
			} else {
				c.setStatus("error", fmt.Sprintf("同步出错：%v（%d 秒后重试）", err, int(wait.Seconds())))
			}
			c.mu.Lock()
			c.round = st
			c.round.Errors++
			c.mu.Unlock()
			c.setNextRun(time.Now().Add(wait))
			if !c.sleep(wait) {
				return
			}
			continue
		}

		// 3) 成功
		backoff = 0
		c.mu.Lock()
		c.lastSync = time.Now()
		c.lastDur = dur
		c.round = st
		c.total.Downloaded += st.Downloaded
		c.total.Uploaded += st.Uploaded
		c.total.Updated += st.Updated
		c.total.Conflicts += st.Conflicts
		c.mu.Unlock()
		if st.Conflicts > 0 {
			c.setStatus("idle", fmt.Sprintf("同步完成：%d 个文件两边都改过，已保留两份（见日志）", st.Conflicts))
		} else if st.Empty() {
			c.setStatus("idle", "已是最新")
		} else {
			c.setStatus("idle", fmt.Sprintf("同步完成：下载 %d，上传 %d，更新 %d", st.Downloaded, st.Uploaded, st.Updated))
		}
		if st.Empty() && !c.idleLogged {
			c.idleLogged = true
			c.logf("已是最新，没有需要同步的变化。")
		}
		wait := time.Duration(interval) * time.Second
		c.setNextRun(time.Now().Add(wait))
		if !c.sleep(wait) {
			return
		}
	}
}

func (c *Controller) interval() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cfg.Interval <= 0 {
		return 30
	}
	return c.cfg.Interval
}

// build 根据配置建立 API 客户端与同步引擎（会做一次联网校验）。
func (c *Controller) build(cfg Config) error {
	if strings.TrimSpace(cfg.Token) == "" {
		return errors.New("没有填写 Token")
	}
	if strings.TrimSpace(cfg.Dir) == "" {
		return errors.New("没有设置本地文件夹")
	}
	if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
		return fmt.Errorf("无法创建本地文件夹 %s：%v", cfg.Dir, err)
	}
	api := NewClient(cfg.Token, cfg.BaseURL)
	name, ent, err := api.UserInfo()
	if err != nil {
		return fmt.Errorf("%s", friendlyErr(err))
	}
	rootID, err := ResolveRemotePath(api, cfg.RemotePath)
	if err != nil {
		return err
	}
	eng := NewEngine(api, cfg.Dir, rootID, cfg.Delete, false, c.logf)
	eng.Exclude = cfg.Exclude
	eng.SettleSeconds = cfg.SettleSeconds
	eng.MinFreeMB = cfg.MinFreeMB
	eng.CleanupTemp()

	c.mu.Lock()
	c.api = api
	c.eng = eng
	c.account = fmt.Sprintf("%s @ %s", name, ent)
	c.mu.Unlock()
	c.logf("已连接：%s @ %s；本地目录 %s；云端 %s", name, ent, cfg.Dir, func() string {
		rp := strings.Trim(strings.ReplaceAll(cfg.RemotePath, "\\", "/"), "/")
		if rp == "" {
			return "个人文件根目录"
		}
		return "个人文件/" + rp
	}())
	return nil
}

// sleep 等待 d；被 SyncNow 提前唤醒或 Stop 时返回（返回值：false 表示应退出）。
func (c *Controller) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-c.quit:
		return false
	case <-c.wake:
		return true
	case <-t.C:
		return true
	}
}

// waitWake 等 wake 或超时；quit 返回 false。
func (c *Controller) waitWake(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-c.quit:
		return false
	case <-c.wake:
		return true
	case <-t.C:
		return true
	}
}

func isAuthErr(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Status == 401 || ae.Status == 403 || ae.Code == "authentication_failed" || ae.Code == "unauthorized"
	}
	return false
}

func isNetErr(err error) bool {
	if err == nil {
		return false
	}
	var ae *APIError
	if errors.As(err, &ae) {
		if ae.Status == 0 || ae.Status >= 500 || ae.Status == 429 {
			return true
		}
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	return false
}

func friendlyErr(err error) string {
	if isAuthErr(err) {
		return "Token 无效或已过期，请在「设置…」里更新 Token"
	}
	if isNetErr(err) {
		return "连不上云端（网络不可用），稍后自动重试"
	}
	return err.Error()
}
