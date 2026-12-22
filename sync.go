// sync.go —— 双向同步引擎
package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type Config struct {
	BaseURL       string   `json:"base_url"`
	Token         string   `json:"token"`
	Dir           string   `json:"dir"`
	RemotePath    string   `json:"remote_path"`    // 只同步云端的这个文件夹（空=个人文件根目录），如 "教学资料/七上"
	Interval      int      `json:"interval"`       // 轮询间隔（秒）
	Delete        bool     `json:"delete"`         // true=删除也同步（双向）；false=删除不同步，会被对方恢复
	Exclude       []string `json:"exclude,omitempty"`        // 额外排除规则（按文件名或相对路径做通配符匹配，如 "*.tmp"、"课件/草稿*"）
	SettleSeconds int      `json:"settle_seconds,omitempty"` // 文件最后修改后至少静置多少秒才上传（默认 2，防半成品）
	MinFreeMB     int      `json:"min_free_mb,omitempty"`    // 下载前要求本地磁盘至少剩余多少 MB（默认 200）
	Autostart     bool     `json:"autostart,omitempty"`      // 开机自启（写入 HKCU\...\Run）
}

type StateEntry struct {
	ID       int64  `json:"id"`
	Dir      bool   `json:"dir,omitempty"`
	Version  string `json:"ver,omitempty"`
	Size     int64  `json:"size,omitempty"`
	MTime    int64  `json:"mtime,omitempty"`    // 同步完成时本地文件的 mtime（unix 秒）
	Modified int64  `json:"modified,omitempty"` // 同步完成时云端 modified_at
}

type State struct {
	Entries map[string]*StateEntry `json:"entries"`
}

type localFile struct {
	Size  int64
	MTime int64
	IsDir bool
}

type Stats struct {
	Downloaded    int
	Uploaded      int
	Updated       int
	MkdirLocal    int
	MkdirRemote   int
	DeletedLocal  int
	DeletedRemote int
	Conflicts     int
	Errors        int
}

func (s Stats) Empty() bool {
	return s.Downloaded+s.Uploaded+s.Updated+s.MkdirLocal+s.MkdirRemote+s.DeletedLocal+s.DeletedRemote+s.Conflicts+s.Errors == 0
}

const stateFileName = ".ohedu-sync-state.json"

type Engine struct {
	api             *Client
	root            string
	rootID          int64 // 云端根（0=个人文件根，或 remote_path 指向的文件夹 id）
	statePath       string
	state           *State
	PropagateDelete bool
	DryRun          bool
	Log             func(format string, a ...any)

	// 可靠性相关（由调用方设置，零值有兜底）
	Exclude       []string // 额外排除通配符
	SettleSeconds int      // 文件静置秒数（0 表示默认 2）
	MinFreeMB     int      // 下载前最小剩余空间 MB（0 表示默认 200）
	loggedOnce    map[string]bool
	now           func() time.Time
}

// ResolveRemotePath 把 "a/b/c" 解析成云端文件夹 id；空字符串返回 0（个人文件根目录）。
func ResolveRemotePath(api *Client, remotePath string) (int64, error) {
	cur := int64(0)
	p := strings.Trim(strings.ReplaceAll(remotePath, "\\", "/"), "/")
	if p == "" {
		return 0, nil
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" {
			continue
		}
		folders, _, err := api.ListChildren(cur)
		if err != nil {
			return 0, err
		}
		found := false
		for _, f := range folders {
			if f.Name == seg {
				cur = f.ID
				found = true
				break
			}
		}
		if !found {
			return 0, fmt.Errorf("云端找不到文件夹 %q（在 %q 层级）", seg, remotePath)
		}
	}
	return cur, nil
}

func NewEngine(api *Client, root string, rootID int64, propagateDelete, dryRun bool, logf func(string, ...any)) *Engine {
	e := &Engine{
		api:             api,
		root:            root,
		rootID:          rootID,
		statePath:       filepath.Join(root, stateFileName),
		state:           &State{Entries: map[string]*StateEntry{}},
		PropagateDelete: propagateDelete,
		DryRun:          dryRun,
		Log:             logf,
		loggedOnce:      map[string]bool{},
		now:             time.Now,
	}
	if logf == nil {
		e.Log = func(string, ...any) {}
	}
	e.loadState()
	return e
}

func (e *Engine) loadState() {
	b, err := os.ReadFile(e.statePath)
	if err != nil {
		return
	}
	var s State
	if json.Unmarshal(b, &s) == nil && s.Entries != nil {
		e.state = &s
		return
	}
	// 状态文件损坏：备份一份再从零开始，避免每次启动都报错
	bad := e.statePath + ".corrupt"
	_ = os.WriteFile(bad, b, 0o644)
	e.Log("!! 状态文件损坏，已备份为 %s 并重新建立同步记录", filepath.Base(bad))
}

func (e *Engine) settleSeconds() int {
	if e.SettleSeconds <= 0 {
		return 2
	}
	return e.SettleSeconds
}

func (e *Engine) minFreeBytes() int64 {
	mb := e.MinFreeMB
	if mb <= 0 {
		mb = 200
	}
	return int64(mb) * 1024 * 1024
}

// CleanupTemp 清理上次异常退出残留的半成品临时文件（只在启动、首轮同步前调用）。
func (e *Engine) CleanupTemp() {
	n := 0
	_ = filepath.WalkDir(e.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasSuffix(name, ".ohedu-part") || strings.HasSuffix(name, ".ohedu-part.tmp") {
			if os.Remove(p) == nil {
				n++
			}
		}
		return nil
	})
	if n > 0 {
		e.Log("清理了 %d 个未下载完的临时文件", n)
	}
}

// isExcluded 判断相对路径是否命中排除规则（支持对相对路径或文件名做通配符匹配）。
func (e *Engine) isExcluded(rel string) bool {
	base := path.Base(rel)
	for _, pat := range e.Exclude {
		pat = strings.TrimSpace(strings.ReplaceAll(pat, "\\", "/"))
		pat = strings.Trim(pat, "/")
		if pat == "" {
			continue
		}
		if ok, _ := path.Match(pat, rel); ok {
			return true
		}
		if ok, _ := path.Match(pat, base); ok {
			return true
		}
		// 目录规则也作用于其子项：如 "课件/草稿*" 命中 "课件/草稿1/a.txt"
		if strings.HasPrefix(rel, pat+"/") {
			return true
		}
	}
	return false
}

// isWinNameOK 判断云端的名字在 Windows 上能否落地（非法字符 / 保留设备名 / 结尾点或空格）。
func isWinNameOK(name string) bool {
	if name == "" || strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return false
	}
	if strings.ContainsAny(name, `<>:"/\|?*`) {
		return false
	}
	for _, r := range name {
		if r < 32 {
			return false
		}
	}
	stem := name
	if i := strings.IndexByte(stem, '.'); i >= 0 {
		stem = stem[:i]
	}
	switch strings.ToUpper(strings.TrimRight(stem, " ")) {
	case "CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return false
	}
	return true
}

func (e *Engine) saveState() error {
	b, err := json.MarshalIndent(e.state, "", "  ")
	if err != nil {
		return err
	}
	tmp := e.statePath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, e.statePath)
}

func (e *Engine) localPath(rel string) string {
	return filepath.Join(e.root, filepath.FromSlash(rel))
}

// ---------------------------------------------------------------- 扫描

func (e *Engine) walkLocal() (map[string]localFile, error) {
	out := map[string]localFile{}
	err := filepath.WalkDir(e.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if p == e.root {
			return nil
		}
		rel, rerr := filepath.Rel(e.root, p)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		name := d.Name()
		if name == stateFileName || strings.HasSuffix(name, ".ohedu-part") || strings.HasSuffix(name, ".ohedu-part.tmp") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if e.isExcluded(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		out[rel] = localFile{Size: info.Size(), MTime: info.ModTime().Unix(), IsDir: d.IsDir()}
		return nil
	})
	return out, err
}

func (e *Engine) walkRemote() (map[string]RemoteItem, error) {
	out := map[string]RemoteItem{}
	var walk func(parentID int64, prefix string) error
	walk = func(parentID int64, prefix string) error {
		folders, files, err := e.api.ListChildren(parentID)
		if err != nil {
			return err
		}
		for _, f := range folders {
			rel := joinRel(prefix, f.Name)
			if !e.remoteAllowed(rel, f.Name) {
				continue
			}
			out[rel] = f
			if err := walk(f.ID, rel); err != nil {
				return err
			}
		}
		for _, f := range files {
			rel := joinRel(prefix, f.Name)
			if !e.remoteAllowed(rel, f.Name) {
				continue
			}
			out[rel] = f
		}
		return nil
	}
	if err := walk(e.rootID, ""); err != nil {
		return nil, err
	}
	return out, nil
}

func joinRel(prefix, name string) string {
	if prefix == "" || prefix == "." {
		return name
	}
	return prefix + "/" + name
}

// validRel 过滤掉不能/不该同步的路径（状态文件、临时文件、Office 锁文件）。
func validRel(rel string) bool {
	base := path.Base(rel)
	if base == stateFileName || strings.HasSuffix(base, ".ohedu-part") {
		return false
	}
	if strings.HasPrefix(base, "~$") || base == "desktop.ini" || base == "Thumbs.db" {
		return false
	}
	return true
}

// remoteAllowed 决定云端条目是否参与同步：系统垃圾文件、排除规则、Windows 非法文件名都跳过。
func (e *Engine) remoteAllowed(rel, name string) bool {
	if !validRel(rel) {
		return false
	}
	if e.isExcluded(rel) {
		return false
	}
	if !isWinNameOK(name) {
		if !e.loggedOnce["badname:"+rel] {
			e.loggedOnce["badname:"+rel] = true
			e.Log("!! 跳过 %s：文件名在 Windows 上不合法，无法在本地创建", rel)
		}
		return false
	}
	return true
}

func depthOf(rel string) int { return strings.Count(rel, "/") }

// ---------------------------------------------------------------- 主流程

func (e *Engine) SyncOnce() (Stats, error) {
	var st Stats
	remote, err := e.walkRemote()
	if err != nil {
		e.Log("!! 拉取云端目录失败: %v", err)
		st.Errors++
		return st, err
	}
	local, err := e.walkLocal()
	if err != nil {
		e.Log("!! 扫描本地目录失败: %v", err)
		st.Errors++
		return st, nil
	}

	// 所有目录路径（两侧并集），按层级从浅到深
	dirSet := map[string]bool{}
	fileSet := map[string]bool{}
	for p, r := range remote {
		if r.IsDir {
			dirSet[p] = true
		} else {
			fileSet[p] = true
		}
	}
	for p, l := range local {
		if l.IsDir {
			dirSet[p] = true
		} else {
			fileSet[p] = true
		}
	}
	dirs := keysSorted(dirSet, true)
	files := keysSorted(fileSet, false)

	// 云端目录 rel -> id（根为 rootID）
	dirIDs := map[string]int64{"": e.rootID}
	for p, r := range remote {
		if r.IsDir {
			dirIDs[p] = r.ID
		}
	}

	// 1) 目录
	for _, p := range dirs {
		r, rOk := remote[p]
		_, lOk := local[p]
		stEntry := e.state.Entries[p]
		switch {
		case rOk && !lOk:
			if stEntry != nil && stEntry.Dir && e.PropagateDelete {
				// 本地删了目录：等文件处理完，再统一删云端空目录
				continue
			}
			if e.DryRun {
				e.Log("[dry] 建本地目录 %s", p)
				st.MkdirLocal++
				continue
			}
			if err := os.MkdirAll(e.localPath(p), 0o755); err != nil {
				e.Log("!! 建本地目录失败 %s: %v", p, err)
				st.Errors++
				continue
			}
			st.MkdirLocal++
			e.recordDir(p, r)
			e.Log("↓ 新建目录 %s", p)
		case !rOk && lOk:
			if stEntry != nil && e.PropagateDelete {
				// 云端删了目录：等文件处理完再清理本地空目录
				continue
			}
			parent := parentOf(p)
			pid, ok := dirIDs[parent]
			if !ok {
				e.Log("!! 跳过目录 %s：云端的上级目录 %s 不存在", p, parent)
				st.Errors++
				continue
			}
			if e.DryRun {
				e.Log("[dry] 建云端目录 %s", p)
				st.MkdirRemote++
				dirIDs[p] = -1
				continue
			}
			it, err := e.api.Mkdir(pid, path.Base(p))
			if err != nil {
				e.Log("!! 建云端目录失败 %s: %v", p, err)
				st.Errors++
				continue
			}
			remote[p] = it
			dirIDs[p] = it.ID
			e.state.Entries[p] = &StateEntry{ID: it.ID, Dir: true, Modified: it.Modified}
			st.MkdirRemote++
			e.Log("↑ 新建云端目录 %s", p)
		default: // 两侧都有
			if stEntry == nil && rOk {
				e.recordDir(p, r)
			}
		}
	}

	// 2) 文件
	for _, p := range files {
		r, rOk := remote[p]
		l, lOk := local[p]
		se := e.state.Entries[p]
		par := parentOf(p)
		parentID, parentOK := dirIDs[par]
		// 需要往云端写时才要求上级目录在线
		needParent := func() bool {
			if parentOK {
				return false
			}
			e.Log("!! 跳过文件 %s：云端的上级目录 %s 不可用", p, par)
			st.Errors++
			return true
		}
		_ = parentID

		switch {
		case rOk && !lOk:
			// 云端有、本地没有
			if se != nil && se.ID == r.ID {
				// 之前同步过 → 本地被删了（或云端的同名文件被替换）
				if e.PropagateDelete {
					if e.DryRun {
						e.Log("[dry] 删云端 %s", p)
						st.DeletedRemote++
						continue
					}
					if err := e.api.Delete(r.ID, false); err != nil {
						e.Log("!! 删除云端文件失败 %s: %v", p, err)
						st.Errors++
						continue
					}
					delete(e.state.Entries, p)
					st.DeletedRemote++
					e.Log("↑ 删除云端 %s", p)
					continue
				}
			}
			e.doDownload(p, r, &st)

		case !rOk && lOk:
			// 本地有、云端没有
			if se != nil {
				// 之前同步过 → 云端被删了
				if e.PropagateDelete {
					if e.DryRun {
						e.Log("[dry] 删本地 %s", p)
						st.DeletedLocal++
						continue
					}
					if err := os.Remove(e.localPath(p)); err != nil {
						e.Log("!! 删除本地文件失败 %s: %v", p, err)
						st.Errors++
						continue
					}
					delete(e.state.Entries, p)
					st.DeletedLocal++
					e.Log("↓ 删除本地 %s", p)
					continue
				}
			}
			if needParent() {
				continue
			}
			e.doUploadNew(p, parentID, &st)

		case rOk && lOk:
			if r.IsDir || l.IsDir {
				continue
			}
			if se == nil {
				// 首次见到的一对同名文件
				if l.Size == r.Size && abs64(l.MTime-r.Modified) <= 2 {
					e.recordFile(p, r, l)
					continue
				}
				// 同名但内容不同 → 冲突处理（留副本）
				if needParent() {
					continue
				}
				e.handleConflict(p, r, parentID, &st)
				continue
			}
			localChanged := l.Size != se.Size || l.MTime != se.MTime || se.ID == 0
			remoteChanged := r.ID != se.ID || r.Modified != se.Modified || r.Version != se.Version || r.Size != se.Size
			switch {
			case localChanged && remoteChanged:
				if needParent() {
					continue
				}
				e.handleConflict(p, r, parentID, &st)
			case localChanged:
				if needParent() {
					continue
				}
				e.doUploadVersion(p, r, &st)
			case remoteChanged:
				e.doDownload(p, r, &st)
			}
		}
	}

	// 3) 删除传播（仅 -delete 模式）：目录从深到浅，两侧都处理
	if e.PropagateDelete {
		for i := len(dirs) - 1; i >= 0; i-- {
			p := dirs[i]
			se := e.state.Entries[p]
			if se == nil || !se.Dir {
				continue
			}
			r, rOk := remote[p]
			l, lOk := local[p]
			switch {
			case rOk && !lOk: // 本地已删目录 → 删云端目录
				if e.DryRun {
					e.Log("[dry] 删云端目录 %s", p)
					st.DeletedRemote++
					continue
				}
				if err := e.api.Delete(r.ID, true); err != nil {
					e.Log("!! 删除云端目录失败 %s: %v", p, err)
					st.Errors++
					continue
				}
				delete(e.state.Entries, p)
				st.DeletedRemote++
				e.Log("↑ 删除云端目录 %s", p)
			case !rOk && lOk && l.IsDir: // 云端已删目录 → 删本地空目录
				if e.DryRun {
					e.Log("[dry] 删本地目录 %s", p)
					st.DeletedLocal++
					continue
				}
				if err := os.Remove(e.localPath(p)); err == nil {
					delete(e.state.Entries, p)
					st.DeletedLocal++
					e.Log("↓ 删除本地目录 %s", p)
				} else {
					e.Log("   本地目录 %s 里还有未同步的内容，保留", p)
				}
			}
		}
	}

	// 4) 清理两侧都不存在的状态记录
	for p := range e.state.Entries {
		_, rOk := remote[p]
		_, lOk := local[p]
		if !rOk && !lOk {
			delete(e.state.Entries, p)
		}
	}

	if !e.DryRun {
		if err := e.saveState(); err != nil {
			e.Log("!! 保存状态文件失败: %v", err)
			st.Errors++
		}
	}
	return st, nil
}

// ---------------------------------------------------------------- 动作

func (e *Engine) recordDir(p string, r RemoteItem) {
	e.state.Entries[p] = &StateEntry{ID: r.ID, Dir: true, Modified: r.Modified}
}

func (e *Engine) recordFile(p string, r RemoteItem, l localFile) {
	e.state.Entries[p] = &StateEntry{ID: r.ID, Version: r.Version, Size: l.Size, MTime: l.MTime, Modified: r.Modified}
}

func (e *Engine) setMTime(p string, modified int64) int64 {
	if modified <= 0 {
		return time.Now().Unix()
	}
	t := time.Unix(modified, 0)
	_ = os.Chtimes(e.localPath(p), t, t)
	return modified
}

func (e *Engine) doDownload(p string, r RemoteItem, st *Stats) {
	if e.DryRun {
		e.Log("[dry] 下载 %s (%d 字节)", p, r.Size)
		st.Downloaded++
		return
	}
	// 磁盘空间检查：剩余空间不够就跳过，不把磁盘写爆
	if free, ok := diskFreeBytes(e.root); ok && free < r.Size+e.minFreeBytes() {
		e.Log("!! 磁盘空间不足，跳过下载 %s（需要 %s，剩余 %s）", p, humanSize(r.Size), humanSize(free))
		st.Errors++
		return
	}
	n, err := e.api.Download(r.ID, e.localPath(p))
	if err != nil {
		e.Log("!! 下载失败 %s: %v", p, err)
		st.Errors++
		return
	}
	// 校验落盘大小，防止半截文件被当成已完成
	if r.Size > 0 && n != r.Size {
		_ = os.Remove(e.localPath(p))
		e.Log("!! 下载不完整 %s（%d/%d 字节），下轮重试", p, n, r.Size)
		st.Errors++
		return
	}
	mtime := e.setMTime(p, r.Modified)
	e.state.Entries[p] = &StateEntry{ID: r.ID, Version: r.Version, Size: r.Size, MTime: mtime, Modified: r.Modified}
	st.Downloaded++
	e.Log("↓ 下载 %s (%s)", p, humanSize(r.Size))
}

func (e *Engine) doUploadNew(p string, parentID int64, st *Stats) {
	lp := e.localPath(p)
	if e.DryRun {
		e.Log("[dry] 上传新文件 %s", p)
		st.Uploaded++
		return
	}
	if !e.uploadReady(p, st) {
		return
	}
	it, err := e.api.UploadNew(parentID, path.Base(p), lp)
	if err != nil {
		e.Log("!! 上传失败 %s: %v", p, err)
		st.Errors++
		return
	}
	mtime := e.setMTime(p, it.Modified)
	e.state.Entries[p] = &StateEntry{ID: it.ID, Version: it.Version, Size: it.Size, MTime: mtime, Modified: it.Modified}
	st.Uploaded++
	e.Log("↑ 上传 %s (%s)", p, humanSize(it.Size))
}

func (e *Engine) doUploadVersion(p string, r RemoteItem, st *Stats) {
	if e.DryRun {
		e.Log("[dry] 上传新版本 %s", p)
		st.Updated++
		return
	}
	if !e.uploadReady(p, st) {
		return
	}
	it, err := e.api.UploadVersion(r.ID, r.Name, e.localPath(p))
	if err != nil {
		e.Log("!! 上传新版本失败 %s: %v", p, err)
		st.Errors++
		return
	}
	mtime := e.setMTime(p, it.Modified)
	e.state.Entries[p] = &StateEntry{ID: it.ID, Version: it.Version, Size: it.Size, MTime: mtime, Modified: it.Modified}
	st.Updated++
	e.Log("↑ 更新 %s (%s)", p, humanSize(it.Size))
}

// uploadReady 上传前的两道保险：
//  1. 文件刚被改过（还在写入中）→ 本轮先不动，等静置够了下一轮再传，避免把半成品传上去；
//  2. 文件被别的程序独占打开（读不了）→ 本轮跳过，下轮重试。
func (e *Engine) uploadReady(p string, st *Stats) bool {
	lp := e.localPath(p)
	info, err := os.Stat(lp)
	if err != nil {
		return false // 文件刚被删/改名，下轮再说
	}
	age := e.now().Unix() - info.ModTime().Unix()
	if age >= 0 && age < int64(e.settleSeconds()) {
		return false
	}
	f, err := os.Open(lp)
	if err != nil {
		if !e.loggedOnce["locked:"+p] {
			e.loggedOnce["locked:"+p] = true
			e.Log("   文件正被其他程序占用，稍后重试：%s", p)
		}
		return false
	}
	f.Close()
	delete(e.loggedOnce, "locked:"+p)
	return true
}

// handleConflict：云端版本覆盖本地原名，本地版本另存为「冲突副本」并上传，两份都不丢。
func (e *Engine) handleConflict(p string, r RemoteItem, parentID int64, st *Stats) {
	st.Conflicts++
	stamp := time.Now().Format("20060102-150405")
	dir := path.Dir(p)
	base := path.Base(p)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if ext == "" {
		ext = ""
	}
	var conflictRel string
	for i := 0; ; i++ {
		suffix := ""
		if i > 0 {
			suffix = fmt.Sprintf("-%d", i)
		}
		conflictRel = joinRel(dir, fmt.Sprintf("%s (冲突副本 %s%s)%s", stem, stamp, suffix, ext))
		if _, err := os.Stat(e.localPath(conflictRel)); os.IsNotExist(err) {
			break
		}
	}
	if e.DryRun {
		e.Log("[dry] 冲突 %s → 本地副本 %s，云端版本覆盖原名", p, conflictRel)
		return
	}
	if err := os.Rename(e.localPath(p), e.localPath(conflictRel)); err != nil {
		e.Log("!! 冲突处理失败（重命名）%s: %v", p, err)
		st.Errors++
		return
	}
	e.Log("⚡ 冲突：%s 两边都改过 → 云端版本放回原名，本地版本另存为 %s", p, path.Base(conflictRel))
	// 云端版本覆盖原名
	e.doDownload(p, r, st)
	// 本地版本作为新文件上传
	e.doUploadNew(conflictRel, parentID, st)
}

// ---------------------------------------------------------------- 小工具

func keysSorted(m map[string]bool, dirs bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		di, dj := depthOf(keys[i]), depthOf(keys[j])
		if dirs && di != dj {
			return di < dj
		}
		if !dirs && di != dj {
			return di < dj
		}
		return keys[i] < keys[j]
	})
	return keys
}

func parentOf(rel string) string {
	i := strings.LastIndex(rel, "/")
	if i < 0 {
		return ""
	}
	return rel[:i]
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func humanSize(n int64) string {
	f := float64(n)
	units := []string{"B", "KB", "MB", "GB", "TB"}
	for i, u := range units {
		if f < 1024 || i == len(units)-1 {
			if u == "B" {
				return fmt.Sprintf("%.0f %s", f, u)
			}
			return fmt.Sprintf("%.1f %s", f, u)
		}
		f /= 1024
	}
	return fmt.Sprintf("%d B", n)
}
