/* 瓯教云同步 · 前端逻辑 */
(function () {
  "use strict";

  const $ = function (id) { return document.getElementById(id); };
  const api = function () {
    return (window.go && window.go.main && window.go.main.App) ? window.go.main.App : null;
  };

  const KIND_LABEL = { init: "启动中", syncing: "同步中", idle: "运行中", paused: "已暂停", offline: "离线", autherr: "Token 失效", error: "出错" };
  const KIND_SUB = {
    idle: "云端与本地已对齐，有新改动会自动同步过来",
    syncing: "正在扫描云端与本地…",
    paused: "自动同步已暂停，点「继续同步」恢复",
    offline: "网络或云端暂时不可用，程序会自动重试",
    autherr: "请打开「设置」更新 API Token",
  };

  let seq = 0;
  let baseUrl = "https://open.fangcloud.com";
  let polling = false;
  let logCount = 0;
  let lastPaused = null;

  function esc(s) {
    return String(s == null ? "" : s).replace(/[&<>"']/g, function (m) {
      return ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[m];
    });
  }
  function setText(id, v) { const el = $(id); if (el && el.textContent !== String(v)) el.textContent = String(v); }
  function pick(obj, a, b) { if (!obj) return undefined; return obj[a] !== undefined ? obj[a] : obj[b]; }

  function toast(msg, isErr) {
    const box = $("toasts");
    const el = document.createElement("div");
    el.className = "toast" + (isErr ? " err" : "");
    el.textContent = msg;
    box.appendChild(el);
    setTimeout(function () { el.style.opacity = "0"; el.style.transition = "opacity .3s"; }, 2200);
    setTimeout(function () { el.remove(); }, 2600);
  }

  /* ---------------- 日志 ---------------- */
  function classify(text) {
    if (text.indexOf("↓") === 0) return "down";
    if (text.indexOf("↑") === 0) return "up";
    if (text.indexOf("⚡") === 0) return "conf";
    if (text.indexOf("!!") === 0) return "err";
    if (text.indexOf("   ") === 0) return "dim";
    return "";
  }
  function appendLogs(lines) {
    const list = $("logList");
    if (!lines || !lines.length) return;
    if (list.querySelector(".log-empty")) list.querySelector(".log-empty").remove();
    const nearBottom = list.scrollHeight - list.scrollTop - list.clientHeight < 40;
    const frag = document.createDocumentFragment();
    for (const raw of lines) {
      let ts = "", body = raw;
      const m = /^(\d{2}:\d{2}:\d{2})\s?(.*)$/.exec(raw);
      if (m) { ts = m[1]; body = m[2]; }
      const div = document.createElement("div");
      div.className = "log-line " + classify(body);
      div.innerHTML = '<span class="ts">' + esc(ts) + '</span><span class="tx">' + esc(body) + "</span>";
      frag.appendChild(div);
      logCount++;
    }
    list.appendChild(frag);
    while (logCount > 800 && list.firstElementChild && list.firstElementChild.className.indexOf("log-empty") < 0) {
      list.removeChild(list.firstElementChild);
      logCount--;
    }
    if (nearBottom) list.scrollTop = list.scrollHeight;
  }
  function clearLogView() {
    const list = $("logList");
    list.innerHTML = '<div class="log-empty">（显示已清空，新日志会继续出现）</div>';
    logCount = 0;
  }

  /* ---------------- 渲染状态 ---------------- */
  function render(s) {
    const kind = s.statusKind || "init";
    const pill = $("pill");
    pill.className = "pill kind-" + kind;
    setText("pillText", KIND_LABEL[kind] || kind);
    setText("ver", "v" + (s.version || ""));

    // hero
    let title = s.statusText || KIND_LABEL[kind];
    if (kind === "syncing") title = "正在同步…";
    else if (kind === "paused") title = "已暂停";
    else if (kind === "offline") title = "暂时离线";
    else if (kind === "autherr") title = "Token 失效";
    else if (kind === "error") title = "同步出错";
    else if (kind === "init") title = "启动中…";
    setText("heroTitle", title);
    let sub = KIND_SUB[kind] || "";
    if (kind === "syncing") sub = s.current ? ("正在处理：" + s.current) : KIND_SUB.syncing;
    else if (kind === "idle") sub = (s.statusText && s.statusText !== "已是最新") ? s.statusText : KIND_SUB.idle;
    else if (kind === "error") sub = s.statusText || "";
    setText("heroSub", sub);
    setText("metaLast", s.lastSync || "尚未同步");
    if (s.paused) setText("metaNext", "已暂停");
    else if (kind === "syncing") setText("metaNext", "正在同步");
    else if (kind === "offline" || kind === "autherr") setText("metaNext", "等待恢复");
    else if (s.nextIn > 0) setText("metaNext", s.nextIn + " 秒后自动检查");
    else setText("metaNext", "—");

    // 暂停按钮
    if (lastPaused !== s.paused) {
      lastPaused = s.paused;
      setText("pauseLabel", s.paused ? "继续同步" : "暂停同步");
      $("pauseIco").innerHTML = s.paused
        ? '<path d="M7 5l12 7-12 7z"/>'
        : '<path d="M9 5v14M15 5v14"/>';
    }

    // 统计
    const r = s.round || {}, t = s.total || {};
    setText("numDown", r.downloaded || 0); setText("totDown", t.downloaded || 0);
    setText("numUp", r.uploaded || 0); setText("totUp", t.uploaded || 0);
    setText("numUpd", r.updated || 0); setText("totUpd", t.updated || 0);
    setText("numConf", r.conflicts || 0); setText("totConf", t.conflicts || 0);
    const errEl = $("numErr");
    if (r.errors > 0) { errEl.hidden = false; errEl.textContent = "错误 " + r.errors; }
    else errEl.hidden = true;

    // 路径
    setText("pAccount", s.account || "未连接");
    setText("pRemote", s.remoteDesc || "—");
    setText("pLocal", s.localDir || "—");
    $("pLocal").title = s.localDir || "";

    // 日志
    appendLogs(s.logs);
  }

  async function poll() {
    if (polling) return;
    const A = api();
    if (!A) return;
    polling = true;
    try {
      const s = await A.GetState(seq);
      if (s) {
        if (typeof s.seq === "number") seq = s.seq;
        render(s);
      }
    } catch (e) {
      /* 后端尚未就绪，下个周期再试 */
    } finally {
      polling = false;
    }
  }

  /* ---------------- 设置抽屉 ---------------- */
  function setErr(msg) { $("sErr").textContent = msg || ""; }

  async function openSettings() {
    const A = api(); if (!A) return;
    let cfg;
    try { cfg = await A.GetConfig(); } catch (e) { return; }
    baseUrl = cfg.base_url || baseUrl;
    $("sToken").value = pick(cfg, "token", "Token") || "";
    $("sDir").value = pick(cfg, "dir", "Dir") || "";
    $("sRemote").value = pick(cfg, "remote_path", "RemotePath") || "";
    $("sInterval").value = pick(cfg, "interval", "Interval") || 30;
    $("sSettle").value = pick(cfg, "settle_seconds", "SettleSeconds") || 2;
    $("sMinFree").value = pick(cfg, "min_free_mb", "MinFreeMB") || 200;
    const ex = pick(cfg, "exclude", "Exclude") || [];
    $("sExclude").value = ex.join(", ");
    $("sDelete").checked = !!pick(cfg, "delete", "Delete");
    $("sAutostart").checked = !!pick(cfg, "autostart", "Autostart");
    $("sToken").type = "password";
    $("btnEye").textContent = "显示";
    setErr("");
    $("drawer").classList.add("open");
    $("drawer").setAttribute("aria-hidden", "false");
    $("backdrop").classList.add("show");
  }
  function closeSettings() {
    $("drawer").classList.remove("open");
    $("drawer").setAttribute("aria-hidden", "true");
    $("backdrop").classList.remove("show");
  }
  function intVal(id, def) {
    const n = parseInt($(id).value, 10);
    return isNaN(n) ? def : n;
  }
  async function saveSettings() {
    const A = api(); if (!A) return;
    const cfg = {
      base_url: baseUrl,
      token: $("sToken").value.trim(),
      dir: $("sDir").value.trim(),
      remote_path: $("sRemote").value.trim(),
      interval: intVal("sInterval", 30),
      settle_seconds: intVal("sSettle", 2),
      min_free_mb: intVal("sMinFree", 200),
      exclude: $("sExclude").value.split(/[,，\n]/).map(function (x) { return x.trim(); }).filter(Boolean),
      delete: $("sDelete").checked,
      autostart: $("sAutostart").checked,
    };
    $("btnSave").disabled = true;
    try {
      const err = await A.SaveConfig(cfg);
      if (err) { setErr(err); return; }
      toast("已保存并应用");
      closeSettings();
    } catch (e) {
      setErr("保存失败：" + e);
    } finally {
      $("btnSave").disabled = false;
    }
  }

  /* ---------------- 事件绑定 ---------------- */
  function bind() {
    $("btnSync").addEventListener("click", async function () { const A = api(); if (A) { await A.SyncNow(); toast("已触发同步"); } });
    $("btnPause").addEventListener("click", async function () { const A = api(); if (A) { const p = await A.TogglePause(); toast(p ? "已暂停自动同步" : "已继续自动同步"); lastPaused = null; poll(); } });
    $("btnOpenDir").addEventListener("click", async function () {
      const A = api(); if (!A) return;
      try {
        const err = await A.OpenLocalDir();
        if (err) toast(err, true);
      } catch (e) {
        toast("打开文件夹失败：" + e, true);
      }
    });
    $("btnSettings").addEventListener("click", openSettings);
    $("btnQuit").addEventListener("click", async function () { const A = api(); if (A) await A.QuitApp(); });
    $("btnClearLog").addEventListener("click", clearLogView);

    $("btnCloseSettings").addEventListener("click", closeSettings);
    $("btnCancel").addEventListener("click", closeSettings);
    $("backdrop").addEventListener("click", closeSettings);
    $("btnSave").addEventListener("click", saveSettings);
    $("btnEye").addEventListener("click", function () {
      const t = $("sToken");
      t.type = (t.type === "password") ? "text" : "password";
      $("btnEye").textContent = (t.type === "password") ? "显示" : "隐藏";
    });
    $("btnBrowse").addEventListener("click", async function () {
      const A = api(); if (!A) return;
      try { const p = await A.PickDir(); if (p) $("sDir").value = p; } catch (e) { /* 取消 */ }
    });
    document.addEventListener("keydown", function (e) { if (e.key === "Escape") closeSettings(); });
  }

  async function boot() {
    bind();
    clearLogView();
    if (window.runtime && window.runtime.EventsOn) {
      window.runtime.EventsOn("open-settings", function () { openSettings(); });
    }
    poll();
    setInterval(poll, 500);
    // 首次使用没有 token：自动打开设置
    try {
      const A = api();
      if (A) {
        const cfg = await A.GetConfig();
        if (!pick(cfg, "token", "Token")) openSettings();
      }
    } catch (e) { /* ignore */ }
  }

  window.addEventListener("DOMContentLoaded", boot);
})();
