// copywhere · Wails v3 桌面窗口前端
//
// 通过 Wails 绑定直接调用进程内的 Go 服务（不经过 HTTP/SSE），
// 事件由 Go 端以 "cw:event"（与共享事件总线同构的 type/data）推送。
import * as wails from "/wails/runtime.js";

const SVC = "copywhere/internal/wailsui.Service";
const call = (method, ...args) => wails.Call.ByName(`${SVC}.${method}`, ...args);
const FEED_TEXT_MAX = 1 << 20;

const $ = (id) => document.getElementById(id);
const esc = (s) => String(s ?? "").replace(/[&<>"]/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" }[c]));
// 构建注入的版本号带前导 v（如 v0.7.0）；兼容不带 v 的旧值，但不能拼成 vv0.7.0。
function fmtVersion(version) {
  const text = String(version ?? "").trim();
  if (!text) return "—";
  if (text === "dev" || /^v/i.test(text)) return text;
  return "v" + text;
}
// hlHTML 把搜索命中的子串包成 <mark>：先按纯文本切分再逐段转义，
// 这样即使关键字里带 & < " 也不会切到 HTML 实体中间去。
// 匹配规则是大小写不敏感的字面子串，与 Go 端 SQLite 的 LIKE 口径一致。
function hlHTML(text, q) {
  const s = String(text ?? "");
  const needle = String(q || "");
  if (!needle) return esc(s);
  const hay = s.toLowerCase();
  const low = needle.toLowerCase();
  let out = "";
  let i = 0;
  for (;;) {
    const at = hay.indexOf(low, i);
    if (at < 0) {
      out += esc(s.slice(i));
      break;
    }
    out += esc(s.slice(i, at));
    out += `<mark class="hl">${esc(s.slice(at, at + needle.length))}</mark>`;
    i = at + needle.length;
  }
  return out;
}

// nameHTML 渲染文件名/文本：搜索态下高亮命中处，其余情况保持纯转义文本。
function nameHTML(text) {
  return app.search.q ? hlHTML(text, app.search.q) : esc(text);
}

const fmtBytes = (n) => {
  if (n == null || Number.isNaN(n)) return "—";
  if (n >= 1 << 30) return (n / (1 << 30)).toFixed(2) + " GB";
  if (n >= 1 << 20) return (n / (1 << 20)).toFixed(1) + " MB";
  if (n >= 1 << 10) return (n / (1 << 10)).toFixed(1) + " KB";
  return n + " B";
};
const errText = (e) => {
  const msg = e && e.message ? e.message : String(e ?? "未知错误");
  const m = /returned an error: (.+)$/i.exec(msg);
  return m ? m[1] : msg;
};
// Wails v3 把文件选择器的「用户取消」也当作错误返回
// （Invalid dialog call: Dialog.OpenFile failed: ... cancelled by user）。
// 取消属于正常操作：识别出来后静默返回，不弹错误提示。
// 只匹配取消文案本身，避免把「context canceled」一类的真实故障一起吞掉。
const isDialogCancelled = (e) => /cancel+ed by user/i.test(errText(e));

const WATCH_LABEL = { listener: "事件驱动", viewer: "轮询", none: "未启用" };
const IMG_EXT = /\.(png|jpe?g|gif|bmp|webp)$/i;
const FILE_EXT_RE = /\.[a-z][a-z0-9]{0,7}$/i;
const ABS_PATH_RE = /^(?:[a-z]:[\\/]|\\\\|\/)/i;
const THEMES = ["auto", "light", "dark"];

// 图片缩略图缓存：记录本身只带路径，简约面板重绘时不应反复走 binding
// 读盘 + base64。值为 data URL；失败缓存空串，避免同一张坏图反复重试。
const imgPreviewCache = new Map();
const pendingImagePreviews = new Map();

// storeGet / storeSet：localStorage 在 WebView 里可能直接抛异常（存储被禁用、
// 配额已满）。模块求值阶段抛出去会让整个 app.js 停在原地——boot() 都不会执行，
// 用户看到的是白窗口。主题与界面模式这两处求值期/启动期的读写必须走这里；
// 传输记录历史的读写另有自己的一层 try/catch。
function storeGet(key, fallback) {
  try {
    const v = localStorage.getItem(key);
    return v === null ? fallback : v;
  } catch (e) {
    return fallback;
  }
}

function storeSet(key, value) {
  try {
    localStorage.setItem(key, value);
    return true;
  } catch (e) {
    return false;
  }
}

// pairingPeers：正在等对端确认的节点 id。在线节点快照每 2 秒到达一次并重建
// 按钮，这个状态必须活在 DOM 之外，否则 disabled/"…" 会被下一次渲染抹掉，
// 用户在对端还没确认时能重复点，对端会收到重复的配对请求。
const pairingPeers = new Set();

function isTextRecord(r) {
  if (!r) return false;
  if (typeof r.text === "boolean") return r.text;
  // 旧版持久化记录没有 text 字段：接收文件的 detail 是落盘绝对路径，
  // 文件记录的 name 一定带扩展名；两者都不像才是文本。
  if (ABS_PATH_RE.test(String(r.detail || ""))) return false;
  if (FILE_EXT_RE.test(String(r.name || ""))) return false;
  return true;
}

// recordPath 返回记录对应的本机路径：接收记录落盘在接收目录，
// 发送记录指向用户原始文件（旧记录没有 path 字段时退回 detail）。
function recordPath(r) {
  if (!r) return "";
  if (r.fav && r.favoritePath) return r.favoritePath;
  if (r.path) return r.path;
  const detail = String(r.detail || "");
  if (!isTextRecord(r) && ABS_PATH_RE.test(detail)) return detail;
  return "";
}

// previewImage 读取图片缩略图：接收记录限定接收目录（ImagePreview），
// 发送记录读用户本机文件（LocalImagePreview），两边都可能出现在时间线里。
function previewImage(r, path) {
  if (!path) return Promise.reject(new Error("没有可预览的路径"));
  if (imgPreviewCache.has(path)) {
    const cached = imgPreviewCache.get(path);
    return cached ? Promise.resolve(cached) : Promise.reject(new Error("图片预览不可用"));
  }
  if (pendingImagePreviews.has(path)) return pendingImagePreviews.get(path);
  // 两个方法各写一条字面量调用：静态检查（frontend_wiring_test.go）只匹配
  // 直接写字面量方法名的调用，拼成变量后改名/误删就检查不出来了。
  function cachePreview(src) {
    if (imgPreviewCache.size > 80) imgPreviewCache.clear();
    imgPreviewCache.set(path, src || "");
    if (!src) throw new Error("图片预览不可用");
    return src;
  }

  function cacheFailed(e) {
    imgPreviewCache.set(path, "");
    throw e;
  }

  const request = r.in && path !== r.favoritePath
    ? call("ImagePreview", path)
    : call("LocalImagePreview", path);
  const preview = request.then(cachePreview, cacheFailed).finally(() => pendingImagePreviews.delete(path));
  pendingImagePreviews.set(path, preview);
  return preview;
}

function copyRecordText(r) {
  const text = (r && (r.detail || r.name)) || "";
  return call("CopyText", text)
    .then(() => toast("已复制到本机剪贴板"))
    .catch((e) => toast("复制失败: " + errText(e), true));
}

// 消息持久化由 Go 端写进 ~/.copywhere/messages.db（SQLite）。前端不再维护任何
// JSON / localStorage 副本——它只是这份数据的一个视图：
//   Records()        → 时间线窗口（清屏基线之后的最近记录）
//   Favorites()      → 收藏列表（全库，不受清屏影响）
//   SearchMessages() → 全库搜索（含已清屏隐藏的消息）
const SEARCH_MAX = 200; // 搜索一次最多取回多少条（与 Go 端默认值一致）
const SEARCH_DEBOUNCE = 220; // 搜索输入去抖（ms）

const app = {
  state: null,
  peers: [],
  feed: [],
  recordsSeen: new Set(),
  settings: null,
  paired: [],
  info: null,
  logs: [],
  logOpen: false,
  unread: 0,
  theme: storeGet("cw-theme", "dark"),
  pendingPair: null,
  confirmFn: null,
  receiveData: null,
  receiveDataBusy: false,
  receiveDataArea: "receive",
  receiveDataRequest: 0,
  dragName: "",
  feedFilter: "all", // "all" | "fav"
  search: { q: "", rows: [] }, // 搜索态：q 非空时时间线展示搜索结果
  searchTimer: 0,
  searchSeq: 0,
  // 消息库计数快照（History）：区分"从来没有消息"和"清屏了但历史还在"
  history: { total: 0, favorites: 0, baseline: 0 },
  miniFavOnly: false, // 简约时间线是否仅显示收藏
  // 界面模式由 Go 端窗口控制器持有（wails-window.json），前端只缓存快照。
  ui: { mode: "standard", collapsed: false, edge: "right", alwaysOnTop: false },
  miniUnread: 0,
  miniFeedSig: null,
  miniStick: true, // 简约时间线是否跟随到底部（用户向上翻看时置 false）
  dockDragged: false, // 本次按住吸边图标是否已拖动过（拖动松手后不应再展开面板）
  // 蓝牙式发现窗口：可被发现 / 搜索节点。时间用 Go 端给的时间戳本地倒计时。
  disc: { discoverable: false, discoverUntil: "", scanning: false, scanUntil: "", found: 0, window: 30, paired: 0 },
  miniDiscOpen: false, // 简约面板的发现入口是否展开
};

// ---------------------------------------------------------------- 启动

async function boot() {
  applyTheme(app.theme);
  bindStaticUI();
  bindWailsEvents();
  await Promise.allSettled([loadState(), loadPeers(), loadRecords(), loadLogs(), loadPendingPair(), loadUiState()]);
  try {
    await call("UiReady", `${navigator.userAgent} / ${window.innerWidth}x${window.innerHeight}`);
  } catch (e) {
    console.error("UiReady 调用失败", e);
  }
  autoSizeComposer();
  autoSizeMiniComposer();
}

// loadUiState 读取窗口界面模式（标准 / 简约）。窗口尺寸已由 Go 端按同一份状态
// 创建好，这里只需要把前端外壳切到对应布局。
async function loadUiState() {
  const ui = await call("UiState");
  applyUiState(ui);
}

async function loadPendingPair() {
  try {
    const p = await call("PendingPair");
    if (p && p.id) showPairRequest(p);
  } catch (e) {
    console.error("读取待裁决配对请求失败", e);
  }
}

function bindWailsEvents() {
  wails.Events.On("cw:event", (e) => {
    const ev = e && e.data ? e.data : e;
    if (!ev || !ev.type) return;
    handleEvent(ev.type, ev.data);
  });
  wails.Events.On("cw:toast", (e) => {
    const d = e && e.data ? e.data : e;
    if (d && d.message) toast(d.message, !!d.error);
  });
  wails.Events.On("cw:speech-progress", (e) => {
    const d = e && e.data ? e.data : e;
    if (!d) return;
    const percent = d.total > 0 ? `${Math.floor(d.current * 100 / d.total)}%` : `${Math.floor(d.current / (1024 * 1024))} MB`;
    const progress = $(d.kind === "dll" ? "speechDLLProgress" : "speechModelProgress");
    const status = $(d.kind === "dll" ? "speechDLLStatus" : "speechModelStatus");
    if (progress) {
      progress.hidden = false;
      if (d.total > 0) { progress.max = d.total; progress.value = d.current; }
      else progress.removeAttribute("value");
    }
    if (status) {
      status.className = "speech-asset-status";
      status.textContent = d.total > 0 ? `${d.label} · ${fmtBytes(d.current)} / ${fmtBytes(d.total)}` : `${d.label} · ${fmtBytes(d.current)}`;
    }
    if ($("settingsHint")) $("settingsHint").textContent = `正在下载语音${d.label}：${percent}`;
  });
  wails.Events.On("cw:speech-assets", (e) => {
    const p = e && e.data ? e.data : e;
    if (!p) return;
    const status = p.status || p;
    renderSpeechAssets(status);
    if (status.enabled && $("settingsHint")) {
      if (p.error) $("settingsHint").textContent = "语音资源准备失败，请检查网络后重试";
      else if (status.modelReady && status.dllReady) $("settingsHint").textContent = "语音资源已就绪";
      else $("settingsHint").textContent = "正在准备语音资源…";
    }
  });
  // 窗口模式/置顶/吸边收起由 Go 端改变（托盘、拖动吸边、右键菜单）时推送。
  wails.Events.On("cw:ui", (e) => {
    const ui = e && e.data ? e.data : e;
    applyUiState(ui);
  });
}

function handleEvent(type, data) {
  switch (type) {
    case "log":
      pushLog(data && data.line ? data.line : "");
      break;
    case "file":
      addRecord(data);
      break;
    case "progress":
      applyProgress(data);
      break;
    case "pair_request":
      showPairRequest(data);
      break;
    case "peers":
      app.peers = Array.isArray(data) ? data : [];
      renderPeers();
      break;
    case "state":
      applyState(data);
      break;
    default:
      break;
  }
}

// ---------------------------------------------------------------- 数据加载

async function loadState() {
  const st = await call("State");
  applyState(st);
}

async function loadPeers() {
  const peers = await call("Peers");
  app.peers = Array.isArray(peers) ? peers : [];
  renderPeers();
}

async function loadRecords() {
  const [records, favorites] = await Promise.all([
    call("Records"),
    call("Favorites").catch((e) => {
      toast("读取收藏失败: " + errText(e), true);
      return null;
    }),
  ]);
  const list = Array.isArray(records) ? records : [];
  const saved = new Map((favorites || []).map((r) => [r.id, r]));
  for (const r of list) {
    const favorite = saved.get(r.id);
    if (favorites) r.fav = !!favorite;
    if (favorite) {
      r.favoritePath = favorite.favoritePath;
      saved.delete(r.id);
    }
  }
  // 收藏里但不在当前窗口的（含被清屏隐藏的收藏）补进时间线：收藏永远可见
  list.push(...saved.values());
  list.sort((a, b) => (a.ts || 0) - (b.ts || 0));
  app.feed = [];
  app.recordsSeen.clear();
  for (const r of list) addRecord(r, true);
  await loadHistory();
  updateFavBadges();
  applyFeedFilter(true);
  syncMini();
  renderSub();
}

// loadHistory 读取消息库计数（总条数 / 收藏条数 / 清屏基线）。
async function loadHistory() {
  try {
    const st = await call("History");
    if (st) {
      app.history = {
        total: st.total || 0,
        favorites: st.favorites || 0,
        baseline: st.baseline || 0,
      };
    }
  } catch (e) {
    // 消息库不可用：保持上一次的快照即可，不影响列表渲染
    console.warn("读取消息库计数失败", e);
  }
}

// ---------------------------------------------------------------- 消息搜索

// onSearchInput 去抖触发搜索：连续输入时只查最后一次。
function onSearchInput() {
  const q = $("feedSearch").value.trim();
  const clear = $("btnClearSearch");
  if (clear) clear.hidden = !q;
  if (app.searchTimer) clearTimeout(app.searchTimer);
  if (!q) {
    app.searchTimer = 0;
    exitSearch();
    return;
  }
  app.searchTimer = setTimeout(() => {
    app.searchTimer = 0;
    void runSearch(q);
  }, SEARCH_DEBOUNCE);
}

// runSearch 调 Go 端在 SQLite 里做全库搜索（含清屏隐藏的消息）。
async function runSearch(q) {
  const seq = ++app.searchSeq;
  let rows = [];
  try {
    const found = await call("SearchMessages", q, SEARCH_MAX);
    rows = (Array.isArray(found) ? found : []).map(normalizeRecord);
  } catch (e) {
    if (seq !== app.searchSeq) return;
    app.search = { q, rows: [] };
    applyFeedFilter(true);
    toast("搜索失败: " + errText(e), true);
    return;
  }
  // 请求期间用户又改了关键字：丢弃这次结果，避免结果与输入框不一致
  if (seq !== app.searchSeq) return;
  app.search = { q, rows };
  applyFeedFilter(true);
}

// exitSearch 退出搜索态，回到「全部 / 收藏」视图。
function exitSearch() {
  app.searchSeq++; // 让在途搜索结果失效
  const wasSearching = !!app.search.q;
  app.search = { q: "", rows: [] };
  if (wasSearching) applyFeedFilter(true);
}

// clearSearch 清空输入框并退出搜索。
function clearSearch() {
  const input = $("feedSearch");
  if (input) input.value = "";
  const clear = $("btnClearSearch");
  if (clear) clear.hidden = true;
  if (app.searchTimer) {
    clearTimeout(app.searchTimer);
    app.searchTimer = 0;
  }
  exitSearch();
}

// normalizeRecord 补齐渲染需要的派生字段（搜索结果也走同一套字段）。
function normalizeRecord(r) {
  if (!r) return null;
  const key = r.id || [r.date, r.time, r.in ? 1 : 0, r.peer, r.name, r.size, r.detail].join("|");
  return { ...r, key, text: isTextRecord(r), fav: !!r.fav };
}

async function loadLogs() {
  const lines = await call("Logs");
  app.logs = (Array.isArray(lines) ? lines : []).slice(-1000);
  if (app.logOpen) renderLogs();
  updateLogBadge();
}

// slimFav 生成传给 SetFavorite 的精简记录（去掉渲染用字段，正文截断）。
// id 是消息库主键：Go 端靠它定位要收藏的那条消息。
function slimFav(r) {
  return {
    id: r.id || "",
    date: r.date || "",
    time: r.time || "",
    in: !!r.in,
    peer: r.peer || "",
    name: r.name || "",
    size: r.size || 0,
    status: r.status || "",
    detail: String(r.detail || "").slice(0, FEED_TEXT_MAX),
    path: r.path || "",
    text: !!r.text,
    fav: true,
  };
}

// ---------------------------------------------------------------- 界面模式（标准 / 简约）

const MINI_FEED_MAX = 40;

// applyUiState 把 Go 端窗口状态同步到外壳：html[data-ui-mode] 决定标准/简约，
// data-mini-collapsed 决定显示面板还是屏幕边缘的小图标。
function applyUiState(ui) {
  if (!ui || (ui.mode !== "mini" && ui.mode !== "standard")) return;
  const prev = app.ui || {};
  app.ui = ui;
  const mini = ui.mode === "mini";
  document.documentElement.setAttribute("data-ui-mode", mini ? "mini" : "standard");
  document.documentElement.setAttribute("data-mini-collapsed", ui.collapsed ? "1" : "0");
  document.documentElement.setAttribute("data-mini-edge", ui.edge || "right");
  try {
    localStorage.setItem("cw-ui-mode", ui.mode);
    localStorage.setItem("cw-ui-collapsed", ui.collapsed ? "1" : "0");
  } catch (e) {
    /* 存储不可用：只影响下次启动的首帧，不影响功能 */
  }

  const pin = $("btnMiniPin");
  if (pin) {
    pin.classList.toggle("on", !!ui.alwaysOnTop);
    pin.setAttribute("aria-pressed", String(!!ui.alwaysOnTop));
    pin.title = ui.alwaysOnTop ? "取消置顶" : "固定在屏幕最上层";
  }

  if (!mini) return; // 标准界面的内容一直是活的，不需要重绘
  syncMini();
  if (ui.collapsed) {
    // 收起到 64x64 后弹层几乎无法操作：日志抽屉先关掉；配对确认会先展开面板。
    if (app.logOpen) closeLogs();
  } else {
    clearMiniBadge();
    if (prev.collapsed) {
      const input = $("miniInput");
      if (input) {
        autoSizeMiniComposer();
        input.focus();
      }
    }
  }
}

// syncMini 只在简约面板可见时重绘（收起时窗口只有 64x64，画了也看不见）。
function syncMini() {
  if (!app.ui || app.ui.mode !== "mini" || app.ui.collapsed) return;
  renderMini();
}

function renderMini() {
  const st = app.state || {};
  const name = st.nodeName || "—";
  $("miniAvatar").textContent = initialOf(name);
  $("miniName").textContent = name;
  $("miniName").title = name;
  $("miniSub").textContent = st.selfIP || "—";
  $("miniSub").title = st.selfIP || "";
  const paused = !!st.paused;
  $("miniDot").classList.toggle("on", !paused);
  $("miniSync").textContent = paused ? "已暂停" : "同步中";
  $("miniCount").textContent = `在线 ${app.peers.length}`;
  $("btnMiniPause").textContent = paused ? "恢复" : "暂停";
  $("btnMiniPause").title = paused ? "恢复自动同步" : "暂停自动同步";
  renderMiniPeers();
  renderMiniXfers();
  renderMiniFeed();
}

// renderMiniPeers 只列「未配对」节点：简约面板顶部不显示具体配对设备信息
// （在线数量由状态条给出），但保留配对入口，否则窄面板里无法完成首次配对。
function renderMiniPeers() {
  const box = $("miniPeers");
  if (!box) return;
  box.innerHTML = "";
  const pending = (app.peers || []).filter((p) => !p.paired);
  if (!pending.length) return; // 空节点由 CSS :empty 整条隐藏
  for (const p of pending) {
    const chip = document.createElement("span");
    chip.className = "mini-peer";
    const ip = ((p.ips || [])[0] || "—");
    chip.title = `${p.name || p.id} · ${ip} · 未配对`;

    const dot = document.createElement("span");
    dot.className = "mini-peer-dot" + (p.blocked ? " err" : "");
    const nm = document.createElement("span");
    nm.className = "mini-peer-nm";
    nm.textContent = p.name || p.id;
    chip.appendChild(dot);
    chip.appendChild(nm);

    const b = document.createElement("button");
    b.className = "mini-peer-btn";
    const busy = pairingPeers.has(p.id); // 重建后仍要显示"等待确认"
    b.disabled = busy;
    b.textContent = busy ? "…" : "配对";
    b.onclick = async (e) => {
      e.stopPropagation();
      if (pairingPeers.has(p.id)) return;
      pairingPeers.add(p.id);
      b.disabled = true;
      b.textContent = "…";
      try {
        await call("Pair", p.id);
        toast(`已与 ${p.name} 完成配对`);
        // 配对成功后立刻刷新节点表：否则这条"未配对"记录要等下一次 2s 快照
        // 才消失，期间按钮会恢复成可点的「配对」。
        await loadPeers().catch(() => { });
      } catch (err) {
        toast("配对失败: " + errText(err), true);
      } finally {
        // 先删在途标记再重建，否则重绘出来的按钮仍然是"…/disabled"。
        pairingPeers.delete(p.id);
        renderMiniPeers();
      }
    };
    chip.appendChild(b);
    box.appendChild(chip);
  }
}

// renderMiniXfers 把进行中的传输渲染成窄面板顶部的进度条：
// 标准工作台的 xferStrip 在简约模式下不可见，大文件传输没有百分比会像卡住。
function renderMiniXfers() {
  const box = $("miniXfer");
  if (!box) return;
  // 进度事件每 256KB 推一次（1GB ≈ 4000 次）。标准界面里 #miniXfer 是
  // display:none，收起到图标时也看不见——这两种情况直接清空返回，不做重绘。
  if (!app.ui || app.ui.mode !== "mini" || app.ui.collapsed) {
    if (!box.hidden || box.childElementCount) {
      box.hidden = true;
      box.innerHTML = "";
    }
    return;
  }
  const feed = $("miniFeed");
  const list = [...xfers.values()].filter((x) => x.total > 0);
  box.hidden = !list.length;
  box.innerHTML = "";
  for (const x of list) {
    const pct = Math.min(100, (x.sent / x.total) * 100);
    const row = document.createElement("div");
    row.className = "mini-xfer" + (x.in ? " in" : " out");
    row.title = `${x.name} · ${fmtBytes(x.sent)} / ${fmtBytes(x.total)}`;
    row.innerHTML = `
      <div class="mini-xfer-head">
        <span class="mini-xfer-dir">${x.in ? "←" : "→"}</span>
        <b class="mini-xfer-name">${esc(x.name)}</b>
        <span class="mini-xfer-pct">${pct.toFixed(0)}%</span>
      </div>
      <div class="mini-xfer-bar"><i style="width:${pct}%"></i></div>`;
    box.appendChild(row);
  }
  // 进度条出现/消失会改变时间线高度；原本停在底部时继续贴底，别把最新一条挤掉。
  if (feed && app.miniStick) requestAnimationFrame(() => (feed.scrollTop = feed.scrollHeight));
}

function miniNearBottom() {
  const box = $("miniFeed");
  return !box || box.scrollHeight - box.scrollTop - box.clientHeight < 40;
}

function miniFeedSignature() {
  const source = app.miniFavOnly ? app.feed.filter((r) => r.fav) : app.feed;
  const list = source.slice(-MINI_FEED_MAX);
  return (app.miniFavOnly ? "fav:" : "all:") + list.map((r) => (r.key || [r.date, r.time, r.in, r.name, r.detail].join("|")) + (r.fav ? ":1" : ":0")).join("~");
}

function renderMiniFeed() {
  const box = $("miniFeed");
  if (!box) return;
  const source = app.miniFavOnly ? app.feed.filter((r) => r.fav) : app.feed;
  const list = source.slice(-MINI_FEED_MAX);
  // 状态快照每 2 秒到达一次：内容没变就不重建 DOM，避免图片反复走 binding 读盘。
  const sig = miniFeedSignature();
  if (sig === app.miniFeedSig && box.childElementCount) return;
  app.miniFeedSig = sig;

  const near = miniNearBottom();
  app.miniStick = near;
  // 用户向上翻看历史时（near=false），重建 DOM 会把 scrollTop 归零，
  // 看起来像"来一条新消息就跳到最顶上"。这里先把滚动位置存下来再还原。
  const keepTop = near ? 0 : box.scrollTop;
  box.innerHTML = "";
  if (!list.length) {
    const d = document.createElement("div");
    d.className = "mini-empty-feed";
    d.innerHTML = app.miniFavOnly
      ? "暂无收藏消息<br>在消息上点击星标即可收藏"
      : "还没有传输记录<br>复制文本 / 文件即自动同步到在线节点";
    box.appendChild(d);
    return;
  }
  for (const r of list) box.appendChild(miniRow(r));
  box.scrollTop = near ? box.scrollHeight : keepTop;
}

// miniRow 是简约面板的 IM 式消息行：接收靠左、发送靠右，
// 上方是名字 + 时间 + 收藏星标，下方是文本 / 图片 / 文件气泡。
function miniRow(r) {
  const text = !!r.text;
  const failed = String(r.status || "").includes("失败");
  const path = recordPath(r);
  const isImage = !text && !!path && IMG_EXT.test(r.name || "");
  const row = document.createElement("div");
  row.className = `mini-row ${r.in ? "in" : "out"}${failed ? " fail" : ""}${r.fav ? " is-fav" : ""}`;
  if (r.key) row.dataset.key = r.key;
  const who = r.in ? r.peer || "未知节点" : (app.state && app.state.nodeName) || "本机";

  const msg = document.createElement("div");
  msg.className = "mini-msg";

  const head = document.createElement("div");
  head.className = "mini-who";
  const nm = document.createElement("span");
  nm.className = "mini-who-name";
  nm.textContent = r.in ? who : "我";
  nm.title = who;
  const tm = document.createElement("span");
  tm.className = "mini-who-time";
  tm.textContent = r.time || "";

  const favBtn = document.createElement("button");
  favBtn.className = `mini-fav-btn${r.fav ? " fav-active" : ""}`;
  favBtn.title = r.fav ? "取消收藏" : "收藏";
  favBtn.setAttribute("aria-label", favBtn.title);
  favBtn.innerHTML = `<svg class="ic" viewBox="0 0 24 24" style="width:10px;height:10px" aria-hidden="true">${starSvg(r.fav)}</svg>`;
  favBtn.onclick = (e) => {
    e.stopPropagation();
    toggleRecordFav(r, favBtn);
  };

  if (r.in) head.append(nm, tm, favBtn);
  else head.append(favBtn, tm, nm);
  msg.appendChild(head);

  if (text) msg.appendChild(miniTextBubble(r));
  else if (isImage) msg.appendChild(miniImageBubble(r, path));
  else msg.appendChild(miniFileBubble(r, path));

  if (failed) {
    const f = document.createElement("span");
    f.className = "mini-fail";
    f.textContent = r.status || "失败";
    msg.appendChild(f);
  }

  if (text) {
    msg.title = "双击复制文本";
    msg.addEventListener("dblclick", (e) => {
      e.preventDefault();
      void copyRecordText(r);
    });
  } else if (path && !isImage) {
    msg.title = "双击打开文件位置";
    msg.addEventListener("dblclick", (e) => {
      e.preventDefault();
      openPath(path, true);
    });
  }
  row.appendChild(msg);
  return row;
}

function miniTextBubble(r) {
  const b = document.createElement("div");
  b.className = "mini-bubble text";
  b.textContent = r.detail || r.name || "（空文本）";
  b.title = "点击展开 / 收起；双击复制";
  b.addEventListener("click", (e) => {
    if (e.detail > 1) return; // 双击只负责复制，不来回折叠
    b.classList.toggle("open");
  });
  return b;
}

function miniFileBubble(r, path) {
  const { cls, label } = fileBadge(r.name);
  const b = document.createElement("div");
  b.className = "mini-bubble file" + (path ? " clickable" : "");
  b.innerHTML = `
    <span class="mini-fico ${cls}">${esc(label)}</span>
    <span class="mini-finfo">
      <b class="mini-fname" title="${esc(r.name)}">${esc(r.name || "（无名称）")}</b>
      <small class="mini-fmeta">${esc(fmtBytes(r.size))}${r.status ? " · " + esc(r.status) : ""}</small>
    </span>`;
  return b;
}

function miniImageBubble(r, path) {
  const wrap = document.createElement("div");
  wrap.className = "mini-bubble img";
  const img = document.createElement("img");
  img.className = "mini-img";
  img.alt = r.name || "图片";
  img.title = "点击放大；双击打开文件位置";
  const feedBox = $("miniFeed");
  let zoomTimer = 0;
  img.addEventListener("click", (e) => {
    e.stopPropagation();
    if (e.detail > 1) return;
    zoomTimer = setTimeout(() => showLightbox(img.src, r.name, path), 180);
  });
  img.addEventListener("dblclick", (e) => {
    e.preventDefault();
    e.stopPropagation();
    clearTimeout(zoomTimer);
    openPath(path, true);
  });
  img.addEventListener("load", () => {
    if (app.miniStick) feedBox.scrollTop = feedBox.scrollHeight;
  });
  const fail = () => {
    if (img.parentNode !== wrap) return;
    wrap.replaceWith(miniFileBubble(r, path));
  };
  img.onerror = fail;
  previewImage(r, path)
    .then((src) => {
      img.src = src;
    })
    .catch(fail);
  wrap.appendChild(img);
  return wrap;
}

function bumpMiniBadge(isErr) {
  app.miniUnread = Math.min(99, app.miniUnread + 1);
  const b = $("miniDockBadge");
  if (!b) return;
  b.hidden = false;
  // 错误标记只加不清：后面来的普通记录不应该把"有错误未查看"的标记抹掉，
  // 只有展开面板（clearMiniBadge）才算看过。
  if (isErr) b.classList.add("err");
  b.textContent = app.miniUnread > 9 ? "9+" : String(app.miniUnread);
}

function clearMiniBadge() {
  app.miniUnread = 0;
  const b = $("miniDockBadge");
  if (!b) return;
  b.hidden = true;
  b.classList.remove("err");
}

async function setUiMode(mode) {
  try {
    const ui = await call("SetUiMode", mode);
    applyUiState(ui);
  } catch (e) {
    toast("切换界面失败: " + errText(e), true);
  }
}

function toggleUiMode() {
  return setUiMode(app.ui && app.ui.mode === "mini" ? "standard" : "mini");
}

async function toggleMiniPin() {
  const on = !(app.ui && app.ui.alwaysOnTop);
  try {
    applyUiState(await call("SetAlwaysOnTop", on));
  } catch (e) {
    toast("切换置顶失败: " + errText(e), true);
  }
}

async function collapseMini() {
  try {
    applyUiState(await call("SetCollapsed", true));
  } catch (e) {
    toast("收起失败: " + errText(e), true);
  }
}

async function expandMini() {
  try {
    applyUiState(await call("SetCollapsed", false));
  } catch (e) {
    toast("展开失败: " + errText(e), true);
  }
}

// expandFromDock 是吸边图标的点击行为：刚拖动过的那次手势不当作点击，
// 否则"拖完图标"会顺手把面板展开。
function expandFromDock() {
  if (app.dockDragged) {
    app.dockDragged = false;
    return;
  }
  expandMini();
}

// bindMiniDockDrag 让吸边图标可拖动：按住移动超过阈值后交给 Go 端进入系统
// 原生拖动循环（窗口跟手、不会一卡一顿），松手后的位置由窗口事件吸到最近一侧
// 并写入 wails-window.json。点击（没有移动）仍然走 click 展开面板。
// 不用 CSS 的 --wails-draggable: drag 是因为 Wails 在指针一移动时就进入拖动并
// 吞掉 click，点击与拖动会互相干扰。
function bindMiniDockDrag(dock) {
  const THRESHOLD = 4; // CSS 像素：小于它算点击，大于它算拖动
  let startX = 0;
  let startY = 0;
  let armed = false;
  let dragStarted = false;

  dock.addEventListener("pointerdown", (e) => {
    if (e.button !== 0) return;
    app.dockDragged = false;
    startX = e.clientX;
    startY = e.clientY;
    armed = true;
    dragStarted = false;
    try {
      dock.setPointerCapture(e.pointerId);
    } catch (err) {
      /* 指针捕获失败也不影响后面的阈值判断 */
    }
  });

  window.addEventListener("pointermove", (e) => {
    if (!armed || dragStarted) return;
    if (Math.abs(e.clientX - startX) < THRESHOLD && Math.abs(e.clientY - startY) < THRESHOLD) return;
    dragStarted = true;
    app.dockDragged = true;
    call("BeginWindowDrag").catch((err) => {
      // 原生拖动不可用（非 Windows 等）：退回普通点击语义，别把图标"按死"。
      app.dockDragged = false;
      dragStarted = false;
      console.warn("吸边图标拖动不可用", err);
    });
  });

  const endGesture = () => {
    armed = false;
  };
  window.addEventListener("pointerup", endGesture);
  window.addEventListener("pointercancel", endGesture);
}

// ensureMiniExpanded 在需要用户操作的场景（如配对确认）先把面板从图标展开，
// 否则 64x64 的窗口里弹窗根本点不到。
async function ensureMiniExpanded() {
  if (!app.ui || app.ui.mode !== "mini" || !app.ui.collapsed) return;
  try {
    applyUiState(await call("SetCollapsed", false));
  } catch (e) {
    console.warn("展开简约面板失败", e);
  }
}

async function sendMiniText() {
  const input = $("miniInput");
  const text = input.value;
  if (!text.trim()) return;
  const btn = $("btnMiniSend");
  btn.disabled = true;
  try {
    await call("SendText", text);
    input.value = "";
    autoSizeMiniComposer();
  } catch (e) {
    toast("发送失败: " + errText(e), true);
  } finally {
    btn.disabled = false;
  }
}

function autoSizeMiniComposer() {
  const input = $("miniInput");
  if (!input) return;
  input.style.height = "auto";
  const max = 88;
  // textarea 是 border-box：scrollHeight 含 padding 不含 border，补 2px 才不会
  // 因为内容区比内容矮 1px 而默认出现竖向滚动条。
  const h = Math.min(max, input.scrollHeight + 2);
  input.style.height = h + "px";
  input.classList.toggle("scroll", input.scrollHeight + 2 > max);
}

async function hideWindow() {
  try {
    await call("HideWindow");
  } catch (e) {
    toast("收进托盘失败: " + errText(e), true);
  }
}

// ---------------------------------------------------------------- 状态

function applyState(st) {
  if (!st) return;
  app.state = st;
  $("verLabel").textContent = fmtVersion(st.version);
  $("dockSelfName").textContent = st.nodeName || "—";
  $("dockSelfName").title = st.nodeName || "";
  $("dockSelfIP").textContent = st.selfIP || "—";
  $("dockSelfIP").title = st.selfIP || "";
  $("selfAvatar").textContent = initialOf(st.nodeName);
  $("layoutSelfInitial").textContent = initialOf(st.nodeName);
  $("layoutSelfName").textContent = st.nodeName || "—";
  $("layoutSelfIP").textContent = st.selfIP || "—";
  $("dockSelfMeta").innerHTML = [
    ["阈值", `${st.thresholdMB} MB`],
    ["已配对", String(st.pairedCount ?? 0)],
    ["监听", WATCH_LABEL[st.watchMode] || st.watchMode || "—"],
  ].map(([label, value]) => `<div class="kv"><dt>${esc(label)}</dt><dd title="${esc(value)}">${esc(value)}</dd></div>`).join("");

  const paused = !!st.paused;
  $("syncDot").classList.toggle("on", !paused);
  $("syncText").textContent = paused ? "已暂停" : "同步中";
  $("syncChip").title = paused ? "自动同步已暂停（手动发送不受影响）" : "自动同步运行中";
  $("btnPause").classList.toggle("active", paused);
  $("btnPause").title = paused ? "恢复自动同步" : "暂停自动同步";
  $("btnPause").setAttribute("aria-label", paused ? "恢复自动同步" : "暂停自动同步");
  $("statusLeft").textContent = `Wails v3 · WebView2 · ${paused ? "已暂停" : "同步中"}`;
  $("statusRight").textContent = st.configPath ? `配置 ${st.configPath}` : "";
  $("statusRight").title = st.configPath || "";
  $("kvmToggle").checked = !!st.kvmEnabled;

  app.disc = readDisc(st);
  renderSub();
  renderLayout();
  syncMini();
  renderDiscovery();
}

function renderSub() {
  const st = app.state || {};
  const today = localDateStr(new Date());
  const todayCount = app.feed.filter((r) => r.date === today).length;
  const favCount = app.history.favorites || app.feed.filter((r) => r.fav).length;
  const head = `在线 ${app.peers.length} · 已配对 ${st.pairedCount || 0}`;
  if (app.search.q) {
    $("stageSub").textContent = `${head} · 搜索「${app.search.q}」命中 ${app.search.rows.length} 条`;
  } else if (app.feedFilter === "fav") {
    $("stageSub").textContent = `${head} · 收藏 ${favCount} 条`;
  } else {
    $("stageSub").textContent = `${head} · 今日 ${todayCount} 条` + (favCount > 0 ? ` · 收藏 ${favCount}` : "");
  }
  const hint = $("composerHint");
  if (hint) {
    hint.textContent = app.peers.length
      ? `在线 ${app.peers.length} 个节点将接收`
      : "等待节点上线";
  }
}

function initialOf(name) {
  const s = String(name || "?").trim();
  return s ? s[0].toUpperCase() : "?";
}

// ---------------------------------------------------------------- 设备坞

function renderPeers() {
  const box = $("peerList");
  const empty = $("peerEmpty");
  box.innerHTML = "";
  empty.hidden = app.peers.length > 0;

  for (const p of app.peers) {
    box.appendChild(peerCard(p));
  }
  renderSub();
  renderLayout();
  syncMini();
}

function peerCard(p) {
  const card = document.createElement("div");
  card.className = "dev-card";
  const tags = [];
  if (p.paired) tags.push('<span class="tag ok">已配对</span>');
  else tags.push('<span class="tag mute">未配对</span>');
  if (p.blocked) tags.push('<span class="tag warn">鉴权被拒</span>');

  const ips = p.ips || [];
  const ip = ips[0] || "";
  const endpoint = ip.includes(":") && p.tcpPort ? `[${ip}]` : ip;
  const address = endpoint
    ? (p.tcpPort ? `${endpoint}:${p.tcpPort}` : endpoint)
    : (p.tcpPort ? `端口 ${p.tcpPort}` : "—");

  card.innerHTML = `
    <div class="head">
      <div class="avatar" aria-hidden="true">${esc(initialOf(p.name))}</div>
      <div class="who">
        <div class="nm"><span class="nm-txt" title="${esc(p.name)}">${esc(p.name)}</span></div>
        <div class="sub" title="${esc([address, ...ips.slice(1)].join(" · "))}">${esc(address)}</div>
      </div>
      <span class="peer-dot${p.blocked ? " err" : " on"}" title="${p.blocked ? "鉴权被拒" : "在线"}"></span>
    </div>
    <div class="meta">
      <div class="tags">${tags.join("")}</div>
      <div class="peer-detail">
        <span>活跃 ${esc(p.idle || "—")}</span>
        <span class="sep" aria-hidden="true"></span>
        <span>${ips.length} 个地址</span>
      </div>
    </div>
    <div class="acts">
      <div class="neighbor-actions" role="group" aria-label="配置屏幕邻居"></div>
    </div>`;

  const acts = card.querySelector(".acts");
  if (!p.paired) {
    const b = document.createElement("button");
    b.className = "chipbtn accent";
    b.textContent = "配对";
    b.onclick = async () => {
      b.disabled = true;
      b.textContent = "等待对端确认…";
      try {
        await call("Pair", p.id);
        toast(`已与 ${p.name} 完成配对`);
      } catch (e) {
        toast("配对失败: " + errText(e), true);
      } finally {
        b.disabled = false;
        b.textContent = "配对";
      }
    };
    acts.prepend(b);
  } else {
    const un = document.createElement("button");
    un.className = "chipbtn";
    un.textContent = "解除";
    un.onclick = () =>
      confirmAction("解除配对", `确定解除与「${p.name}」的配对吗？解除后双方将无法再互相传输。`, "解除", async () => {
        try {
          await call("Unpair", p.id);
          toast(`已解除与 ${p.name} 的配对`);
        } catch (e) {
          toast("解除失败: " + errText(e), true);
        }
      });
    acts.prepend(un);
  }

  const neighbors = card.querySelector(".neighbor-actions");
  for (const [side, label, direction] of [["left", "← 左邻", "左"], ["right", "右邻 →", "右"]]) {
    const button = document.createElement("button");
    button.className = "chipbtn";
    button.textContent = label;
    const selected = p.side === side;
    button.title = selected ? `取消${direction}邻` : `设为${direction}邻`;
    button.setAttribute("aria-pressed", String(selected));
    button.onclick = () => setNeighbor(side, selected ? "" : p.name);
    neighbors.appendChild(button);
  }

  return card;
}

async function setNeighbor(side, name) {
  if (app.neighborBusy) return;
  app.neighborBusy = true;
  try {
    await call("SetKVMNeighbor", side, name);
    const label = side === "left" ? "左邻" : "右邻";
    toast(name ? `${name} 已设为${label}` : `已清除${label}`);
  } catch (e) {
    toast("更新布局失败: " + errText(e), true);
  } finally {
    app.neighborBusy = false;
  }
}

// ---------------------------------------------------------------- 设备发现（蓝牙式）
//
// 交互对齐蓝牙：平时谁都不广播；被连接方点「可被发现」开一个 30 秒窗口，
// 主动方点「搜索节点」在窗口期内发出询问并收集应答，之后点「配对」完成配对。
// 配对成功后双方记住彼此地址，改为低频单播保活——不再需要发现窗口。
// 倒计时全部由 Go 端给的时间戳在本地按帧计算，窗口结束会自己归零。

const DISC_TICK_MS = 500;
// 动作响应（SetDiscoverable/StartScan）与 2 秒一次的状态快照在管道上可能乱序：
// 动作后一小段时间内以动作返回的视图为准，避免快照把刚打开的窗口"改回去"
// （会造成按钮闪烁，甚至误报一次「搜索结束」）。
const DISC_ACTION_GUARD_MS = 2500;
let discTimer = 0;
let discActionAt = 0;
let wasScanning = false; // 用于在搜索结束时提示一次结果

function readDisc(v) {
  return {
    discoverable: !!v.discoverable,
    discoverUntil: v.discoverUntil || "",
    scanning: !!(v.scanning ?? v.scanActive),
    scanUntil: v.scanUntil || "",
    found: Number(v.found ?? v.scanFound ?? 0),
    window: Number(v.window ?? v.discoveryWindow ?? 30),
    paired: Number(v.pairedTargets ?? 0),
  };
}

function remainingSec(until) {
  if (!until) return 0;
  const t = Date.parse(until);
  if (Number.isNaN(t)) return 0;
  return Math.max(0, Math.ceil((t - Date.now()) / 1000));
}

// applyDisc 应用动作返回的权威视图（会压制紧随其后的旧快照）。
function applyDisc(v) {
  discActionAt = Date.now();
  app.disc = readDisc(v || {});
  renderDiscovery();
}

// applyDiscFromState 在快照送达时同步发现状态；动作刚返回时不覆盖。
function applyDiscFromState(st) {
  if (Date.now() - discActionAt < DISC_ACTION_GUARD_MS) return;
  app.disc = readDisc(st || {});
}

async function toggleDiscoverable() {
  const on = !(app.disc.discoverable && remainingSec(app.disc.discoverUntil) > 0);
  try {
    const st = await call("SetDiscoverable", on);
    applyDisc(st);
    if (on) {
      toast(`已开启可被发现（${app.disc.window} 秒）：请让对方点「搜索节点」`);
    }
  } catch (e) {
    toast("切换「可被发现」失败: " + errText(e), true);
  }
}

async function startScan() {
  if (app.disc.scanning && remainingSec(app.disc.scanUntil) > 0) return;
  try {
    const st = await call("StartScan");
    applyDisc(st);
    toast(`开始搜索（${app.disc.window} 秒）：请让对方点「可被发现」`);
  } catch (e) {
    toast("搜索节点失败: " + errText(e), true);
  }
}

// renderDiscovery 同时刷新标准界面设备坞与简约面板的发现入口。
function renderDiscovery() {
  const d = app.disc || {};
  const dvSec = remainingSec(d.discoverUntil);
  const scSec = remainingSec(d.scanUntil);
  const discoverable = d.discoverable && dvSec > 0;
  const scanning = d.scanning && scSec > 0;

  const bd = $("btnDiscoverable");
  if (bd) {
    bd.classList.toggle("on", discoverable);
    bd.textContent = discoverable ? `可被发现 ${dvSec}s` : "可被发现";
    bd.setAttribute("aria-pressed", discoverable ? "true" : "false");
    bd.title = discoverable
      ? "正在广播：请让对方点「搜索节点」（再点一次即关闭）"
      : `让附近的 copywhere 在 ${d.window || 30} 秒内搜索到本机`;
  }

  const bs = $("btnScan");
  if (bs) {
    bs.classList.toggle("on", scanning);
    bs.disabled = scanning;
    bs.textContent = scanning ? `搜索中 ${scSec}s` : "搜索节点";
    bs.title = scanning
      ? "正在询问附近的设备：只有开启「可被发现」的节点会应答"
      : `搜索 ${d.window || 30} 秒内点过「可被发现」的设备`;
  }

  // 提示条：只给当前最有用的一条信息，避免窄面板里堆字
  const hint = $("discHint");
  if (hint) {
    const unpaired = (app.peers || []).filter((p) => !p.paired).length;
    let html = "";
    if (discoverable && scanning) {
      html = `可被发现 · 搜索中：已发现 <b>${d.found}</b> 个设备`;
    } else if (discoverable) {
      html = `可被发现中（剩 <b>${dvSec}s</b>）：请让对方点「搜索节点」`;
    } else if (scanning) {
      html = `搜索中（剩 <b>${scSec}s</b>）：请让对方点「可被发现」，已发现 <b>${d.found}</b> 个`;
    } else if (unpaired > 0) {
      // 用"当前在线的未配对节点"而不是上次搜索的历史数量：配对完成/对方离线后
      // 这条提示会自动消失，不会长期挂着"可点配对"。
      html = `有 <b>${unpaired}</b> 个未配对节点，点卡片上的「配对」完成配对`;
    } else if (d.paired > 0) {
      html = `<b>${d.paired}</b> 台已配对设备自动保持连接（无需广播）`;
    }
    hint.hidden = !html;
    hint.innerHTML = html;
    hint.classList.toggle("scan", scanning);
  }

  // 简约面板
  const discBtn = $("btnMiniDiscover");
  if (discBtn) discBtn.classList.toggle("on", app.miniDiscOpen || discoverable || scanning);
  const miniRow = $("miniDisc");
  if (miniRow) {
    miniRow.hidden = !(app.miniDiscOpen || discoverable || scanning);
    const md = $("btnMiniDiscoverable");
    if (md) {
      md.classList.toggle("on", discoverable);
      md.textContent = discoverable ? `可被发现 ${dvSec}s` : "可被发现";
    }
    const ms = $("btnMiniScan");
    if (ms) {
      ms.classList.toggle("accent", !scanning);
      ms.disabled = scanning;
      ms.textContent = scanning ? `搜索中 ${scSec}s` : "搜索节点";
    }
    const mt = $("miniDiscTxt");
    if (mt) {
      mt.textContent = scanning
        ? `已发现 ${d.found} 个`
        : discoverable
          ? `剩 ${dvSec}s，让对方搜索`
          : d.found > 0
            ? `上次 ${d.found} 个`
            : "";
    }
  }

  // 搜索结束提示一次（扫描中→停止的跃迁）
  if (wasScanning && !scanning) {
    if (d.found > 0) toast(`搜索结束：发现 ${d.found} 个节点`);
    else toast("搜索结束：没有发现设备，请让对方先点「可被发现」", true);
  }
  wasScanning = scanning;

  syncDiscTicker(discoverable || scanning);
}

// syncDiscTicker 只在窗口期跑 500ms 定时器：倒计时不需要等 2 秒一次的节点表快照。
function syncDiscTicker(active) {
  if (active && !discTimer) {
    discTimer = setInterval(() => {
      const d = app.disc || {};
      if (remainingSec(d.discoverUntil) <= 0 && remainingSec(d.scanUntil) <= 0) {
        // 两个窗口都归零：先渲染一次（会停掉定时器），再拉一次权威快照
        renderDiscovery();
        call("State")
          .then((st) => st && applyState(st))
          .catch(() => { });
        return;
      }
      renderDiscovery();
    }, DISC_TICK_MS);
  } else if (!active && discTimer) {
    clearInterval(discTimer);
    discTimer = 0;
  }
}

// ---------------------------------------------------------------- 时间线

function addRecord(r, silent) {
  if (!r) return;
  // rec 同时是 app.feed 里的元素和传给 recordRow 的对象，共享同一引用，
  // 确保 toggleRecordFav(r) 修改 r.fav 后 app.feed.filter(r=>r.fav) 能感知到。
  const rec = normalizeRecord(r);
  if (app.recordsSeen.has(rec.key)) return;
  app.recordsSeen.add(rec.key);
  app.feed.push(rec);

  if (silent) return;
  applyFeedFilter(nearBottom());
  updateFavBadges();
  if (app.ui.mode === "standard" && app.view !== "layout") {
    $("feedAnnouncement").textContent = `${rec.in ? "收到" : "已发送"}消息 ${rec.time || ""}`;
  }
  // 简约面板可见时增量重绘；收起成图标时只把新记录记到角标上。
  if (app.ui && app.ui.mode === "mini" && app.ui.collapsed) bumpMiniBadge();
  else syncMini();
}

function dateSeparator(date) {
  const d = document.createElement("div");
  d.className = "fdate";
  d.innerHTML = `<span>${esc(dateLabel(date))}</span>`;
  return d;
}

function dateLabel(dateStr) {
  const today = localDateStr(new Date());
  const y = new Date();
  y.setDate(y.getDate() - 1);
  if (dateStr === today) return "今天";
  if (dateStr === localDateStr(y)) return "昨天";
  return dateStr || "";
}

function localDateStr(d) {
  const p = (n) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}`;
}

function nearBottom() {
  const t = $("timeline");
  return t.scrollHeight - t.scrollTop - t.clientHeight < 80;
}

function scrollToBottom() {
  const t = $("timeline");
  t.scrollTop = t.scrollHeight;
}

const feedViewport = {
  entries: [],
  offsets: [0],
  sizes: new Map(),
  mounted: new Map(),
  frame: 0,
  width: 0,
  pendingBottom: false,
  anchor: null,
};

function entryAt(offset, offsets) {
  let start = 0, end = offsets.length - 1;
  while (start < end) {
    const mid = Math.floor((start + end) / 2);
    if (offsets[mid + 1] <= offset) start = mid + 1;
    else end = mid;
  }
  return start;
}

function scheduleTimeline() {
  if (feedViewport.frame) return;
  feedViewport.frame = requestAnimationFrame(() => {
    feedViewport.frame = 0;
    renderTimeline();
  });
}

const timelineResize = new ResizeObserver(scheduleTimeline);

function removeTimelineEntry(key, el) {
  timelineResize.unobserve(el);
  el.remove();
  feedViewport.mounted.delete(key);
}

function renderTimeline(bottom = false) {
  const timeline = $("timeline");
  const { entries, mounted, sizes, offsets: oldOffsets } = feedViewport;
  if (!timeline.clientHeight) {
    feedViewport.pendingBottom ||= bottom;
    return;
  }
  const previousTop = timeline.scrollTop;
  const requestedBottom = bottom || feedViewport.pendingBottom;
  feedViewport.pendingBottom = false;
  const anchor = entryAt(Math.max(0, previousTop - 16), oldOffsets);
  const retainedAnchor = feedViewport.anchor;
  feedViewport.anchor = null;

  if (feedViewport.width !== timeline.clientWidth) {
    feedViewport.width = timeline.clientWidth;
    sizes.clear();
  }
  for (const [key, el] of mounted) sizes.set(key, el.offsetHeight);

  const offsets = [0];
  for (const entry of entries) {
    offsets.push(offsets.at(-1) + (sizes.get(entry.key) || (entry.record ? 100 : 32)));
  }
  feedViewport.offsets = offsets;
  const height = offsets.at(-1);
  const resized = height !== oldOffsets.at(-1);
  const wasAtBottom = previousTop >= oldOffsets.at(-1) + 30 - timeline.clientHeight;
  const stick = requestedBottom || (resized && wasAtBottom);
  const delta = retainedAnchor
    ? offsets[retainedAnchor.index] - retainedAnchor.offset
    : (offsets[anchor] || 0) - (oldOffsets[anchor] || 0);
  const top = stick ? Math.max(0, height + 32 - timeline.clientHeight) : Math.max(0, previousTop + delta);
  const overscan = Math.max(360, timeline.clientHeight / 2);
  const first = entryAt(Math.max(0, top - 16 - overscan), offsets);
  const last = Math.min(entries.length, entryAt(top + timeline.clientHeight + overscan, offsets) + 1);
  const visible = entries.slice(first, last);
  const visibleKeys = new Set(visible.map((entry) => entry.key));
  for (const [key, el] of mounted) {
    if (!visibleKeys.has(key)) removeTimelineEntry(key, el);
  }
  $("feedBefore").style.height = `${offsets[first]}px`;
  const after = $("feedAfter");
  after.style.height = `${height - offsets[last]}px`;
  let cursor = $("feedBefore").nextElementSibling;
  for (const entry of visible) {
    let el = mounted.get(entry.key);
    if (!el) {
      el = document.createElement("div");
      el.className = "feed-entry";
      el.append(entry.record ? recordRow(entry.record) : dateSeparator(entry.date));
      mounted.set(entry.key, el);
      timelineResize.observe(el);
    }
    if (el !== cursor) after.parentNode.insertBefore(el, cursor);
    cursor = el.nextElementSibling;
  }
  if (stick) scrollToBottom();
  else if (delta) timeline.scrollTop = top;
  updateTimelineDateWatermark();
}

let timelineWatermarkDate = "";

// formatWatermarkParts 把 2026-12-01 拆成台历单页需要的四块内容。
function formatWatermarkParts(date) {
  const match = /^(\d{4})-(\d{1,2})-(\d{1,2})$/.exec(date || "");
  if (!match) return null;
  const year = Number(match[1]);
  const month = Number(match[2]);
  const day = Number(match[3]);
  const week = ["周日", "周一", "周二", "周三", "周四", "周五", "周六"][new Date(year, month - 1, day).getDay()] || "";
  return {
    year: String(year),
    month: String(month).padStart(2, "0"),
    day: String(day).padStart(2, "0"),
    week,
  };
}

function updateTimelineDateWatermark() {
  const watermark = $("timelineDateWatermark");
  const page = watermark?.querySelector(".cal-page");
  const { entries, offsets } = feedViewport;
  if (!watermark || !page || !entries.length) {
    if (watermark) watermark.hidden = true;
    timelineWatermarkDate = "";
    return;
  }

  const timeline = $("timeline");
  // offsets are measured from the feed window's start, below the timeline's top padding.
  const bottom = Math.max(0, timeline.scrollTop + timeline.clientHeight - 32);
  let index = Math.min(entries.length - 1, entryAt(bottom, offsets));
  while (index >= 0 && !entries[index]?.record) index--;
  const date = index >= 0 ? entries[index].record.date : "";
  const parts = formatWatermarkParts(date);
  if (!parts) {
    watermark.hidden = true;
    timelineWatermarkDate = "";
    return;
  }

  watermark.hidden = false;
  if (date === timelineWatermarkDate) return;
  const previousDate = timelineWatermarkDate;
  timelineWatermarkDate = date;
  page.querySelector(".cal-year").textContent = parts.year;
  page.querySelector(".cal-month").textContent = parts.month;
  page.querySelector(".cal-day").textContent = parts.day;
  page.querySelector(".cal-week").textContent = parts.week;
  page.classList.remove("flip-up", "flip-down");
  if (previousDate) {
    const direction = date.localeCompare(previousDate) >= 0 ? "flip-up" : "flip-down";
    void page.offsetWidth;
    page.classList.add(direction);
  }
}

function recordRow(r) {
  const failed = String(r.status || "").includes("失败");
  const row = document.createElement("div");
  row.className = `chat-row ${r.in ? "in" : "out"}${failed ? " fail" : ""}${r.fav ? " is-fav" : ""}`;
  if (r.key) row.dataset.key = r.key;
  const who = r.in ? r.peer || "未知节点" : (app.state && app.state.nodeName) || "本机";

  row.innerHTML = `
    <div class="ava" title="${esc(who)}">${esc(initialOf(who))}</div>
    <div class="msg-col">
      <div class="m-head">
        <span class="m-name" title="${esc(who)}">${esc(who)}</span>
        <span class="m-time">${esc(r.time || "")}</span>
        ${r.in ? "" : `<span class="m-dir" title="发送到 ${esc(r.peer || "")}">→ ${esc(r.peer || "")}</span>`}
      </div>
      <div class="bubble"></div>
    </div>`;

  const bubble = row.querySelector(".bubble");
  const body = renderRecordBody(r);
  bubble.appendChild(body.el);

  const meta = document.createElement("div");
  meta.className = "b-meta";
  const parts = [];
  // 文件卡片本身已显示大小/状态，元信息行不再重复；文本记录显示字节数。
  if (r.text) parts.push(`<span>${fmtBytes(r.size)}</span>`, '<span class="sep"></span><span>文本</span>');
  if (failed && r.text && r.status) parts.push(`<span class="pill fail">${esc(r.status)}</span>`);
  meta.innerHTML = parts.join("");

  if (r.text) {
    const copy = iconButton("复制内容", '<path d="M9 9h11v11H9zM4 15V4h11"/>', () => {
      void copyRecordText(r);
    });
    meta.appendChild(copy);
    // 文本：双击复制（单击仍是展开/收起）。
    row.title = "双击复制文本";
    row.addEventListener("dblclick", (e) => {
      if (e.target.closest("button")) return; // 图标按钮自己的双击不重复触发
      void copyRecordText(r);
    });
  } else if (recordPath(r)) {
    const path = recordPath(r);
    const open = iconButton("打开文件", '<path d="M14 4h6v6M20 4l-9 9M18 13v7H4V6h6"/>', () =>
      openPath(path, false)
    );
    const reveal = iconButton("打开所在位置", '<path d="M3 6h6l2 2h10v11H3z"/>', () =>
      openPath(path, true)
    );
    meta.appendChild(open);
    meta.appendChild(reveal);
    row.classList.add("act");
    row.title = "双击打开文件位置";
    row.addEventListener("dblclick", (e) => {
      if (e.target.closest("button")) return;
      openPath(path, true);
    });
  }

  // 收藏按钮
  const favBtn = iconButton(r.fav ? "取消收藏" : "收藏", starSvg(r.fav), () => {
    toggleRecordFav(r, favBtn);
  });
  favBtn.classList.add("fav-btn");
  if (r.fav) favBtn.classList.add("fav-active");
  meta.appendChild(favBtn);

  bubble.appendChild(meta);
  return row;
}

function starSvg(filled) {
  if (filled) {
    return '<path d="M12 2l3.09 6.26L22 9.27l-5 4.87 1.18 6.88L12 17.77l-6.18 3.25L7 14.14 2 9.27l6.91-1.01L12 2z" fill="currentColor"/>';
  }
  return '<path d="M12 2l3.09 6.26L22 9.27l-5 4.87 1.18 6.88L12 17.77l-6.18 3.25L7 14.14 2 9.27l6.91-1.01L12 2z"/>';
}

function updateFavoriteView(r, favorite) {
  if (r.favoritePath && r.favoritePath !== favorite?.favoritePath) imgPreviewCache.delete(r.favoritePath);
  r.fav = !!favorite;
  r.favoritePath = favorite?.favoritePath || "";
  const holder = feedViewport.mounted.get("record:" + r.key);
  if (!holder) return;
  const restoreFocus = document.activeElement === holder.querySelector(".fav-btn");
  holder.replaceChildren(recordRow(r));
  if (restoreFocus) holder.querySelector(".fav-btn")?.focus({ preventScroll: true });
}

async function toggleRecordFav(r, button) {
  if (!r || r.favBusy) return;
  r.favBusy = true;
  button?.setAttribute("aria-busy", "true");
  const selected = !r.fav;
  try {
    const favorite = await call("SetFavorite", slimFav(r), selected);
    r.id = favorite.id || r.id;
    r.favBusy = false;
    updateFavoriteView(r, selected ? favorite : null);
    updateFavBadges();
    applyFeedFilter();
    app.miniFeedSig = null;
    syncMini();
    void loadHistory().then(updateFavBadges);
  } catch (e) {
    toast((selected ? "收藏失败: " : "取消收藏失败: ") + errText(e), true);
  } finally {
    r.favBusy = false;
    button?.removeAttribute("aria-busy");
  }
}

// feedEmptyCopy 缓存默认空态文案：切成「已清屏」说明后还能切回来。
let feedEmptyCopy = null;

function rememberFeedEmptyCopy() {
  const box = $("feedEmpty");
  if (!box || feedEmptyCopy) return;
  const t = box.querySelector(".fe-title");
  const h = box.querySelector(".fe-hint");
  feedEmptyCopy = { title: t ? t.textContent : "", hint: h ? h.textContent : "" };
}

function applyFeedFilter(bottom = false) {
  const searching = !!app.search.q;
  const isFavView = !searching && app.feedFilter === "fav";
  const source = searching ? app.search.rows : app.feed;
  // 键里带上搜索关键字：虚拟时间线按 key 复用已挂载的行，不加标记的话
  // 搜索结果会复用"没有高亮"的旧行（mark 永远出不来）。
  const tag = searching ? "@q:" + app.search.q : "";
  const entries = [];
  let lastDate;
  for (const r of source) {
    if (isFavView && !r.fav) continue;
    if (r.date !== lastDate) {
      lastDate = r.date;
      entries.push({ key: "date:" + r.key + tag, date: r.date });
    }
    entries.push({ key: "record:" + r.key + tag, record: r });
  }
  const previousEntries = feedViewport.entries;
  if (!bottom && previousEntries.length) {
    const current = entryAt(Math.max(0, $("timeline").scrollTop - 16), feedViewport.offsets);
    const entry = previousEntries[current];
    if (entry && entry.key !== entries[current]?.key) {
      const index = entries.findIndex((item) => item.key === entry.key);
      if (index >= 0) feedViewport.anchor = { index, offset: feedViewport.offsets[current] };
    }
  }
  feedViewport.entries = entries;
  $("feedWindow").hidden = entries.length === 0;
  $("searchEmpty").hidden = !searching || entries.length > 0;
  $("feedEmpty").hidden = searching || isFavView || entries.length > 0;
  $("favEmpty").hidden = searching || !isFavView || entries.length > 0;
  // 时间线空了但消息库里还有历史 = 上次清屏留下的，别让用户以为消息丢了。
  const clearedOnly = !searching && !isFavView && entries.length === 0 && (app.history.total || 0) > 0;
  const title = $("feedEmpty").querySelector(".fe-title");
  const hint = $("feedEmpty").querySelector(".fe-hint");
  if (title && hint && feedEmptyCopy) {
    if (clearedOnly) {
      title.textContent = "已清屏";
      hint.textContent =
        `清屏只隐藏了时间线，消息没有删除：本地消息库仍有 ${app.history.total} 条历史` +
        (app.history.favorites > 0 ? `（含 ${app.history.favorites} 条收藏）` : "") +
        `。用上方搜索（Ctrl+F）可以找回更早的记录。`;
    } else {
      title.textContent = feedEmptyCopy.title;
      hint.textContent = feedEmptyCopy.hint;
    }
  }
  renderTimeline(bottom);
  renderSub();
}

function setFeedFilter(filter) {
  app.feedFilter = filter;
  const filterAll = $("filterAll");
  const filterFav = $("filterFav");
  if (filterAll) {
    filterAll.classList.toggle("active", filter === "all");
    filterAll.setAttribute("aria-selected", filter === "all" ? "true" : "false");
  }
  if (filterFav) {
    filterFav.classList.toggle("active", filter === "fav");
    filterFav.setAttribute("aria-selected", filter === "fav" ? "true" : "false");
  }
  // 切换视图即退出搜索：否则会看到"点了收藏却还是搜索结果"的困惑
  if (app.search.q) clearSearch();
  else applyFeedFilter(true);
}

function updateFavBadges() {
  // 以消息库计数为准：清屏后时间线可能空了，但收藏还在
  const count = app.history.favorites || app.feed.filter((r) => r.fav).length;
  const badge = $("favBadge");
  if (badge) {
    badge.textContent = String(count);
    badge.hidden = count === 0;
  }
  updateMiniFavBtn();
}

function updateMiniFavBtn() {
  const btn = $("btnMiniFavFilter");
  if (!btn) return;
  const count = app.history.favorites || app.feed.filter((r) => r.fav).length;
  btn.textContent = count > 0 ? `收藏 (${count})` : "收藏";
  btn.classList.toggle("active", app.miniFavOnly);
  btn.title = app.miniFavOnly ? "切换回全部消息" : "仅查看已收藏消息";
}

function toggleMiniFavFilter() {
  app.miniFavOnly = !app.miniFavOnly;
  updateMiniFavBtn();
  app.miniFeedSig = null;
  renderMiniFeed();
}

function renderRecordBody(r) {
  if (r.text) {
    const d = document.createElement("div");
    d.className = r.expanded ? "b-text open" : "b-text";
    const bodyText = r.detail && r.detail.trim() ? r.detail : r.name;
    // 搜索态才走 innerHTML（为了高亮），平时仍用 textContent，避免任何注入面。
    if (app.search.q) d.innerHTML = hlHTML(bodyText, app.search.q);
    else d.textContent = bodyText;
    d.title = "点击展开 / 收起；双击复制";
    d.onclick = (e) => {
      if (e.detail > 1) return; // 双击只负责复制
      r.expanded = d.classList.toggle("open");
    };
    return { el: d };
  }
  const path = recordPath(r);
  if (path && IMG_EXT.test(r.name || "")) {
    const wrap = document.createElement("div");
    const img = document.createElement("img");
    img.className = "b-img";
    img.alt = r.name || "图片";
    img.title = "点击放大；双击打开文件位置";
    const fallback = fileCard(r);
    const fail = () => {
      if (img.parentNode === wrap) {
        img.remove();
        wrap.appendChild(fallback);
      }
    };
    img.onerror = fail;
    img.onclick = () => showLightbox(img.src, r.name, path);
    img.ondblclick = (e) => {
      e.preventDefault();
      e.stopPropagation();
      openPath(path, true);
    };
    wrap.appendChild(img);
    previewImage(r, path)
      .then((src) => {
        img.src = src;
      })
      .catch(fail);
    return { el: wrap };
  }
  return { el: fileCard(r) };
}

function fileCard(r) {
  const { cls, label } = fileBadge(r.name);
  const failed = String(r.status || "").includes("失败");
  const card = document.createElement("div");
  card.className = "fcard";
  card.innerHTML = `
    <div class="fico ${cls}">${esc(label)}</div>
    <div class="finfo">
      <div class="fcard-name" title="${esc(r.name)}">${nameHTML(r.name || "（无名称）")}</div>
      <div class="fcard-line">
        <span>${fmtBytes(r.size)}</span>
        ${failed && r.status ? `<span class="fcard-status">${esc(r.status)}</span>` : ""}
      </div>
    </div>`;
  return card;
}

function fileBadge(name) {
  const m = String(name || "").toLowerCase().match(/\.([a-z0-9]+)$/);
  const ext = m ? m[1] : "";
  const kinds = {
    doc: "doc", docx: "doc", rtf: "doc", wps: "doc",
    xls: "xls", xlsx: "xls", csv: "xls",
    ppt: "ppt", pptx: "ppt",
    pdf: "pdf",
    zip: "zip", rar: "zip", "7z": "zip", tar: "zip", gz: "zip",
    png: "img", jpg: "img", jpeg: "img", gif: "img", bmp: "img", webp: "img", svg: "img",
    mp3: "aud", wav: "aud", flac: "aud", ogg: "aud", m4a: "aud",
    mp4: "vid", mkv: "vid", avi: "vid", mov: "vid", wmv: "vid",
    exe: "exe", msi: "exe", bat: "exe", cmd: "exe",
    txt: "txt", md: "txt", log: "txt",
    js: "cod", ts: "cod", go: "cod", py: "cod", java: "cod", c: "cod", cpp: "cod",
    cs: "cod", rs: "cod", html: "cod", htm: "cod", css: "cod", json: "cod", xml: "cod",
    yml: "cod", yaml: "cod", sql: "cod", sh: "cod", ps1: "cod",
  };
  return { cls: "fico-" + (kinds[ext] || "def"), label: (ext || "file").slice(0, 4).toUpperCase() };
}

function iconButton(title, svgPath, fn) {
  const b = document.createElement("button");
  b.className = "iact";
  b.title = title;
  b.setAttribute("aria-label", title);
  b.innerHTML = `<svg class="ic" viewBox="0 0 24 24" style="width:13px;height:13px" aria-hidden="true">${svgPath}</svg>`;
  b.onclick = (e) => {
    e.stopPropagation();
    fn();
  };
  return b;
}

async function openPath(path, select) {
  try {
    await call("OpenPath", path, !!select);
  } catch (e) {
    toast("打开失败: " + errText(e), true);
  }
}

// ---------------------------------------------------------------- 进度

const xfers = new Map();

function applyProgress(p) {
  if (!p) return;
  const key = (p.in ? "R|" : "S|") + p.peer + "|" + p.name;
  const arrow = p.in ? "←" : "→";
  let x = xfers.get(key);
  // 同一个 key（对端 + 文件名）会被重试/重发复用。上一轮结束时的移除定时器
  // 必须在这里清掉，否则它在 2.5s 后把重启的条目删掉：进度条中途消失、
  // 下一个事件又把它按 0% 建回来。
  if (x && x.timer) {
    clearTimeout(x.timer);
    x.timer = null;
  }

  if (p.sent < 0) {
    if (x) {
      x.el.remove();
      xfers.delete(key);
      renderMiniXfers();
    }
    toast(p.in ? `${p.peer} 发来的 ${p.name} 接收失败` : `${p.name} → ${p.peer} 发送失败`, true);
    return;
  }

  if (!x) {
    const box = document.createElement("div");
    box.className = "xfer";
    box.innerHTML = `
      <div class="cap"><b title="${esc(p.name)}">${esc(p.name)}</b>
        <span>${arrow} ${esc(p.peer)} · <span class="pct"></span> · <span class="amt"></span></span></div>
      <div class="bar"><i></i></div>`;
    const stick = nearBottom();
    $("xferStrip").appendChild(box);
    if (stick) requestAnimationFrame(scrollToBottom);
    x = {
      el: box, bar: box.querySelector("i"), pct: box.querySelector(".pct"), amt: box.querySelector(".amt"),
      timer: null, name: p.name, in: !!p.in, peer: p.peer, sent: 0, total: 0,
    };
    xfers.set(key, x);
  }
  const pct = p.total > 0 ? Math.min(100, (p.sent / p.total) * 100) : 100;
  x.sent = Math.max(0, p.sent);
  x.total = Math.max(0, p.total);
  x.bar.style.width = pct + "%";
  x.pct.textContent = pct.toFixed(0) + "%";
  x.amt.textContent = `${fmtBytes(p.sent)} / ${fmtBytes(p.total)}`;
  renderMiniXfers();
  if (p.total <= 0 || p.sent >= p.total) {
    clearTimeout(x.timer);
    x.timer = setTimeout(() => {
      const cur = xfers.get(key);
      if (cur === x) {
        x.el.remove();
        xfers.delete(key);
        renderMiniXfers();
      }
    }, 2500);
  }
}

// ---------------------------------------------------------------- 屏幕布局

function renderLayout() {
  if (!app.state) return;
  renderSlot("left", app.state.kvmLeft);
  renderSlot("right", app.state.kvmRight);
  $("kvmToggle").checked = !!app.state.kvmEnabled;
  renderLayoutPeers();
}

function renderSlot(side, name) {
  const el = $(side === "left" ? "slotLeft" : "slotRight");
  const target = (app.peers || []).find((p) => p.name === name);
  const offline = !!name && !target;
  el.classList.toggle("empty", !name);
  el.classList.toggle("offline", offline);
  const label = side === "left" ? "左邻 · 推向左边缘控制" : "右邻 · 推向右边缘控制";

  let inner = `<span class="side-label">${label}</span>`;
  if (!name) {
    inner += `<div class="bezel">
        <svg class="ic" viewBox="0 0 24 24"><path d="M12 5v14M5 12h14"/></svg>
        <span class="scr-sub">拖动节点到${side === "left" ? "左" : "右"}侧</span>
      </div><div class="stand"></div><div class="base"></div>`;
  } else {
    inner += `<div class="bezel">
        <button class="scr-x" data-clear="${side}" title="清除该侧邻居" aria-label="清除该侧邻居">
          <svg class="ic" viewBox="0 0 24 24" aria-hidden="true"><path d="M18 6L6 18M6 6l12 12"/></svg>
        </button>
        <span class="initial">${esc(initialOf(name))}</span>
        <span class="scr-name" title="${esc(name)}">${esc(name)}</span>
        <span class="scr-sub">${offline ? "离线 / 未发现" : esc(((target && target.ips) || [])[0] || "")}</span>
      </div><div class="stand"></div><div class="base"></div>`;
  }
  el.innerHTML = inner;
  const clear = el.querySelector("[data-clear]");
  if (clear) clear.onclick = () => setNeighbor(side, "");
}

function renderLayoutPeers() {
  const box = $("layoutPeers");
  box.innerHTML = "";
  if (!app.peers.length) {
    const s = document.createElement("span");
    s.className = "hint";
    s.textContent = "暂无在线节点：一方点「可被发现」、另一方点「搜索节点」，配对后即可在此选择。";
    box.appendChild(s);
    return;
  }
  for (const p of app.peers) {
    const chip = document.createElement("div");
    chip.className = "dev-chip";
    chip.draggable = true;
    chip.dataset.name = p.name;
    chip.innerHTML = `<span class="nm" title="${esc(p.name)}">${esc(p.name)}</span>
      <button class="mini" data-side="left">左</button>
      <button class="mini" data-side="right">右</button>`;
    chip.addEventListener("dragstart", (e) => {
      app.dragName = p.name;
      chip.classList.add("dragging");
      e.dataTransfer.effectAllowed = "move";
      e.dataTransfer.setData("text/plain", p.name);
    });
    chip.addEventListener("dragend", () => {
      chip.classList.remove("dragging");
      app.dragName = "";
    });
    chip.querySelectorAll(".mini").forEach((b) => {
      const side = b.dataset.side;
      const selected = p.side === side;
      const label = side === "left" ? "左邻" : "右邻";
      b.title = selected ? `取消${label}` : `设为${label}`;
      b.setAttribute("aria-label", label);
      b.setAttribute("aria-pressed", String(selected));
      b.onclick = () => setNeighbor(side, selected ? "" : p.name);
    });
    box.appendChild(chip);
  }
}

function bindLayoutDrop() {
  for (const [side, id] of [["left", "slotLeft"], ["right", "slotRight"]]) {
    const el = $(id);
    el.addEventListener("dragover", (e) => {
      e.preventDefault();
      e.dataTransfer.dropEffect = "move";
      el.classList.add("drop-active");
    });
    el.addEventListener("dragleave", () => el.classList.remove("drop-active"));
    el.addEventListener("drop", (e) => {
      e.preventDefault();
      el.classList.remove("drop-active");
      const name = e.dataTransfer.getData("text/plain") || app.dragName;
      if (name) setNeighbor(side, name);
    });
  }
}

// ---------------------------------------------------------------- 输入与投送

function autoSizeComposer() {
  const input = $("composerInput");
  input.style.height = "auto";
  input.style.height = Math.min(140, input.scrollHeight) + "px";
}

async function sendText() {
  const input = $("composerInput");
  const text = input.value;
  if (!text.trim()) return;
  const btn = $("btnSend");
  btn.disabled = true;
  try {
    await call("SendText", text);
    input.value = "";
    autoSizeComposer();
  } catch (e) {
    toast("发送失败: " + errText(e), true);
  } finally {
    btn.disabled = false;
  }
}

async function pickFiles() {
  let picked;
  try {
    picked = await wails.Dialogs.OpenFile({
      Title: "选择要发送的文件或文件夹",
      CanChooseFiles: true,
      CanChooseDirectories: true,
      AllowsMultipleSelection: true,
    });
  } catch (e) {
    if (isDialogCancelled(e)) return; // 正常取消：静默处理
    toast("打开文件选择器失败: " + errText(e), true);
    return;
  }
  const paths = Array.isArray(picked) ? picked : picked ? [picked] : [];
  if (!paths.length) return;
  try {
    await call("SendFiles", paths);
    toast(`已开始投送 ${paths.length} 项内容`);
  } catch (e) {
    toast("投送失败: " + errText(e), true);
  }
}

// pasteFilesFromClipboard 读取剪贴板里的文件并立即投送（输入框 focus 时 Ctrl+V）。
// 网页拿不到文件的真实路径，路径由 Go 端读 CF_HDROP 取得，与拖放同一条链路。
// in-flight 保护：连按 Ctrl+V 只投送一次，避免同一批文件被重复传输。
let pasteInFlight = false;
async function pasteFilesFromClipboard() {
  if (pasteInFlight) return;
  pasteInFlight = true;
  try {
    const n = await call("PasteFiles");
    if (n > 0) toast(`已开始投送 ${n} 项内容`);
  } catch (e) {
    toast("粘贴投送失败: " + errText(e), true);
  } finally {
    pasteInFlight = false;
  }
}

// handleComposerPaste 是两个输入框（标准 / 简约）共用的粘贴处理：
// 剪贴板里带文本就交给浏览器默认粘贴（保留光标与撤销栈），只有"文件"
// 才被接管成一次投送，真实路径由 Go 端读 CF_HDROP 取得。
function handleComposerPaste(e) {
  const dt = e.clipboardData;
  if (!dt) return;
  const types = Array.from(dt.types || []);
  const hasText = types.includes("text/plain") || types.includes("text/html") || !!dt.getData("text/plain");
  if (hasText) return;
  const hasFiles = types.includes("Files") || (dt.files && dt.files.length > 0);
  if (!hasFiles && types.length > 0) return;
  e.preventDefault();
  void pasteFilesFromClipboard();
}

async function togglePause() {
  const next = !(app.state && app.state.paused);
  try {
    await call("SetPaused", next);
  } catch (e) {
    toast("切换失败: " + errText(e), true);
  }
}

// ---------------------------------------------------------------- 配对

async function showPairRequest(p) {
  if (!p || !p.id) return;
  // 配对确认必须点得到：简约界面若已收起到边缘，先把面板展开。
  await ensureMiniExpanded();
  app.pendingPair = p;
  $("pairText").textContent = `「${p.name || p.id}」请求与本机配对。接受后双方即可互相收发内容。`;
  $("pairBackdrop").hidden = false;
  $("btnPairAccept").focus();
}

async function respondPair(accept) {
  const p = app.pendingPair;
  if (!p) {
    $("pairBackdrop").hidden = true;
    return;
  }
  $("btnPairAccept").disabled = true;
  $("btnPairDecline").disabled = true;
  try {
    await call("RespondPair", accept);
    toast(accept ? `已接受 ${p.name} 的配对` : `已拒绝 ${p.name} 的配对`);
  } catch (e) {
    toast("处理配对请求失败: " + errText(e), true);
  } finally {
    $("btnPairAccept").disabled = false;
    $("btnPairDecline").disabled = false;
    $("pairBackdrop").hidden = true;
    app.pendingPair = null;
  }
}

// ---------------------------------------------------------------- 设置

async function openSettings() {
  try {
    const [s, paired, info, speech] = await Promise.all([call("Settings"), call("Paired"), call("Info"), call("SpeechAssetsStatus")]);
    app.settings = s;
    app.paired = Array.isArray(paired) ? paired : [];
    app.info = info;
    fillSettings(s);
    renderSpeechAssets(speech);
    renderPaired();
    fillAbout();
    $("settingsBackdrop").hidden = false;
    $("btnCloseSettings").focus();
  } catch (e) {
    toast("打开设置失败: " + errText(e), true);
  }
}

function renderSpeechAssets(status) {
  if (!status) return;
  const model = $("speechModelStatus"), dll = $("speechDLLStatus");
  const modelProgress = $("speechModelProgress"), dllProgress = $("speechDLLProgress");
  modelProgress.hidden = true; dllProgress.hidden = true;
  model.className = "speech-asset-status " + (status.modelReady ? "ready" : "missing");
  model.textContent = status.modelReady ? `已就绪 · ${fmtBytes(status.modelBytes)}` : "未下载或不完整";
  dll.className = "speech-asset-status " + (status.dllReady ? "ready" : "missing");
  dll.textContent = status.dllReady ? `已就绪 · ${status.dllFiles} 个 · ${fmtBytes(status.dllBytes)}` : `未就绪 · ${status.dllFiles}/3 个`;
}

function fillSettings(s) {
  if (!s) return;
  $("cfgNodeName").value = s.nodeName || "";
  $("cfgReceiveDir").value = s.receiveDir || "";
  $("cfgThreshold").value = s.maxAutoCopyMB ?? 0;
  $("cfgAutoPaste").checked = !!s.autoPaste;
  $("cfgTextSync").checked = !!s.textSync;
  $("cfgSpeechInput").checked = !!s.speechInput;
  $("cfgSpeechHotkey").value = s.speechHotkey || "ctrl";
  $("cfgSpeechPreprocess").checked = s.speechPreprocess !== false;
  $("cfgSpeechSpatial").checked = !!s.speechSpatial;
  $("cfgShellMenu").checked = !!s.shellMenu;
  $("cfgKvmEnabled").checked = !!s.kvmEnabled;
  $("cfgKvmTouchpad").checked = !!s.kvmTouchpad;
  $("cfgTouchSpeed").value = s.kvmTouchSpeed ?? 100;
  $("cfgSpeedPct").value = s.kvmSpeedPct ?? 100;
  $("cfgMoveMs").value = s.kvmMoveMs ?? 0;
  $("cfgReflowMs").value = s.kvmReflowMs ?? 0;
  $("cfgEdgeDZ").value = (s.kvmEdgeDZ ?? -1) < 0 ? 48 : s.kvmEdgeDZ;
  $("settingsHint").textContent = "修改后立即保存并生效，无需重启";
}

function fillAbout() {
  const st = app.state || {};
  const info = app.info || {};
  $("aboutVersion").textContent = fmtVersion(info.version || st.version);
  $("aboutConfig").textContent = info.configPath || st.configPath || "—";
  $("aboutMessages").textContent = info.messagesPath || "—";
  $("aboutReceiveDir").textContent = info.receiveDir || st.receiveDir || "—";
  $("aboutPorts").textContent = app.settings
    ? `发现 ${app.settings.discoveryPort}/udp · 传输 ${app.settings.transferPort}/tcp · KVM ${app.settings.kvmPort}/tcp`
    : "—";
  $("aboutWatch").textContent = WATCH_LABEL[st.watchMode] || st.watchMode || "—";
  $("aboutMode").textContent = info.panelMode || "Wails v3";
}

function renderPaired() {
  const box = $("pairedList");
  box.innerHTML = "";
  if (!app.paired.length) {
    box.innerHTML = '<div class="paired-empty">还没有已配对的设备。在左侧设备坞点击「配对」，对端确认后即完成。</div>';
    return;
  }
  for (const d of app.paired) {
    const row = document.createElement("div");
    row.className = "paired-row";
    row.innerHTML = `<span class="nm">${esc(d.name || d.id)}</span>
      <span class="sub">配对于 ${esc(d.pairedAt || "")}</span>
      <span class="grow"></span>`;
    const un = document.createElement("button");
    un.className = "chipbtn";
    un.textContent = "解除";
    un.onclick = () =>
      confirmAction("解除配对", `确定解除与「${d.name || d.id}」的配对吗？`, "解除", async () => {
        try {
          await call("Unpair", d.id);
          toast(`已解除与 ${d.name || d.id} 的配对`);
          app.paired = (await call("Paired")) || [];
          renderPaired();
        } catch (e) {
          toast("解除失败: " + errText(e), true);
        }
      });
    row.appendChild(un);
    box.appendChild(row);
  }
}

async function saveSettings() {
  const s = app.settings || {};
  const payload = {};
  const num = (id) => Number($(id).value);
  const setIf = (key, val, old) => {
    if (val !== old) payload[key] = val;
  };
  const nodeName = $("cfgNodeName").value.trim();
  const receiveDir = $("cfgReceiveDir").value.trim();
  if (!nodeName) {
    toast("节点名不能为空", true);
    return;
  }
  if (!receiveDir) {
    toast("接收目录不能为空", true);
    return;
  }
  setIf("node_name", nodeName, s.nodeName);
  setIf("receive_dir", receiveDir, s.receiveDir);
  setIf("max_auto_copy_mb", num("cfgThreshold"), s.maxAutoCopyMB);
  setIf("auto_paste", $("cfgAutoPaste").checked, !!s.autoPaste);
  setIf("text_sync", $("cfgTextSync").checked, !!s.textSync);
  setIf("speech_input", $("cfgSpeechInput").checked, !!s.speechInput);
  setIf("speech_hotkey", $("cfgSpeechHotkey").value, s.speechHotkey || "ctrl");
  setIf("speech_preprocess", $("cfgSpeechPreprocess").checked, s.speechPreprocess !== false);
  setIf("speech_spatial", $("cfgSpeechSpatial").checked, !!s.speechSpatial);
  setIf("shell_menu", $("cfgShellMenu").checked, !!s.shellMenu);
  setIf("kvm_enabled", $("cfgKvmEnabled").checked, !!s.kvmEnabled);
  setIf("kvm_touchpad_gestures", $("cfgKvmTouchpad").checked, !!s.kvmTouchpad);
  setIf("kvm_touchpad_speed", num("cfgTouchSpeed"), s.kvmTouchSpeed);
  setIf("kvm_speed_percent", num("cfgSpeedPct"), s.kvmSpeedPct);
  setIf("kvm_move_interval_ms", num("cfgMoveMs"), s.kvmMoveMs);
  setIf("kvm_reflow_step_ms", num("cfgReflowMs"), s.kvmReflowMs);
  setIf("kvm_edge_dead_zone", num("cfgEdgeDZ"), (s.kvmEdgeDZ ?? -1) < 0 ? 48 : s.kvmEdgeDZ);

  if (!Object.keys(payload).length) {
    toast("没有需要保存的修改");
    return;
  }
  const btn = $("btnSaveSettings");
  btn.disabled = true;
  try {
    await call("SaveSettings", payload);
    toast("设置已保存并即时生效");
    const [st, sett, speech] = await Promise.all([call("State"), call("Settings"), call("SpeechAssetsStatus")]);
    app.settings = sett;
    applyState(st);
    fillSettings(sett);
    renderSpeechAssets(speech);
    fillAbout();
  } catch (e) {
    try { renderSpeechAssets(await call("SpeechAssetsStatus")); } catch {}
    toast("保存失败: " + errText(e), true);
  } finally {
    btn.disabled = false;
  }
}

// ---------------------------------------------------------------- 日志

function pushLog(line) {
  if (line == null || line === "") return;
  app.logs.push(line);
  if (app.logs.length > 1000) app.logs.splice(0, app.logs.length - 1000);
  if (app.logOpen) {
    const box = $("logBox");
    const near = box.scrollHeight - box.scrollTop - box.clientHeight < 60;
    appendLogLine(line);
    if (near) box.scrollTop = box.scrollHeight;
  } else {
    app.unread++;
    updateLogBadge();
  }
  updateLogCount();
}

function appendLogLine(line) {
  const box = $("logBox");
  const span = document.createElement("span");
  span.className = "log-line" + (/失败|错误|error/i.test(line) ? " log-err" : "");
  span.textContent = line;
  box.appendChild(span);
}

function renderLogs() {
  const box = $("logBox");
  box.innerHTML = "";
  for (const line of app.logs) appendLogLine(line);
  box.scrollTop = box.scrollHeight;
  updateLogCount();
}

function updateLogCount() {
  $("logCount").textContent = `${app.logs.length} 行`;
}

function updateLogBadge() {
  const b = $("logBadge");
  if (app.unread > 0) {
    b.hidden = false;
    b.textContent = app.unread > 99 ? "99+" : String(app.unread);
  } else {
    b.hidden = true;
  }
}

function openLogs() {
  app.logOpen = true;
  app.unread = 0;
  updateLogBadge();
  $("logDrawer").classList.add("open");
  $("logDrawer").setAttribute("aria-hidden", "false");
  renderLogs();
}

function closeLogs() {
  app.logOpen = false;
  $("logDrawer").classList.remove("open");
  $("logDrawer").setAttribute("aria-hidden", "true");
}

// ---------------------------------------------------------------- 主题

function applyTheme(t) {
  app.theme = THEMES.includes(t) ? t : "dark";
  storeSet("cw-theme", app.theme);
  if (app.theme === "auto") document.documentElement.removeAttribute("data-theme");
  else document.documentElement.setAttribute("data-theme", app.theme);
  document.querySelectorAll("#themeSeg button").forEach((b) => {
    b.setAttribute("aria-checked", String(b.dataset.themeValue === app.theme));
  });
}

function cycleTheme() {
  const i = THEMES.indexOf(app.theme);
  applyTheme(THEMES[(i + 1) % THEMES.length]);
}

// ---------------------------------------------------------------- Toast / 确认 / 灯箱

function toast(message, isErr) {
  if (!message) return;
  // 收起到 64x64 的图标状态时没有地方显示气泡：错误另写一行运行日志
  // （回标准界面后 Ctrl+L 能看到原文，不再只剩一个没有上下文的数字），
  // 图标角标同时打上错误标记。
  if (app.ui && app.ui.mode === "mini" && app.ui.collapsed) {
    if (isErr) pushLog(message);
    bumpMiniBadge(isErr);
    return;
  }
  const box = document.createElement("div");
  box.className = "toast" + (isErr ? " err" : "");
  box.textContent = message;
  $("toastWrap").appendChild(box);
  // 长文案（配对步骤说明等）多留一点阅读时间
  const ms = isErr ? 6000 : message.length > 60 ? 6000 : 3500;
  setTimeout(() => box.remove(), ms);
}

function updateFeedDataSelection() {
  const checkboxes = $("feedDataRows").querySelectorAll('input[type="checkbox"]');
  const selected = $("feedDataRows").querySelectorAll("input:checked").length;
  $("feedDataSelectAll").disabled = app.receiveDataBusy || checkboxes.length === 0;
  $("feedDataSelectAll").checked = selected > 0 && selected === checkboxes.length;
  $("feedDataSelectAll").indeterminate = selected > 0 && selected < checkboxes.length;
  $("btnCleanFeedData").disabled = app.receiveDataBusy || selected === 0;
  $("btnCleanFeedData").textContent = selected ? `删除选中文件 (${selected})` : "删除选中文件";
}

function renderFeedData(message) {
  const data = app.receiveData;
  const favoriteArea = app.receiveDataArea === "favorite";
  const files = data?.files || [];
  const minSize = Number($("feedDataMinSize").value) * 1024 ** 2;
  const matches = Array.from(files.entries()).filter(([, file]) => file.size >= minSize);
  const matchedBytes = matches.reduce((total, [, file]) => total + file.size, 0);
  $("feedDataDir").textContent = data?.directory || "";
  $("feedSummary").innerHTML = data ? `
    <div><dt>文件总数</dt><dd>${files.length}</dd></div>
    <div><dt>文件总大小</dt><dd>${esc(fmtBytes(data.totalBytes))}</dd></div>` : "";
  $("feedDataMatches").textContent = data ? `显示 ${matches.length} 个文件 · ${fmtBytes(matchedBytes)}` : "";
  $("feedDataStatus").textContent = message || (data && !matches.length
    ? files.length ? "没有符合当前大小条件的文件。" : (favoriteArea ? "收藏区暂无文件。" : "接收目录中暂无文件。")
    : "");
  $("feedDataTable").hidden = matches.length === 0;
  const dateFormat = new Intl.DateTimeFormat(undefined, { dateStyle: "short", timeStyle: "short" });
  $("feedDataRows").innerHTML = matches.map(([index, file]) => {
    const label = favoriteArea ? file.path.split("/").at(-1) : file.path;
    return `<tr><td><input type="checkbox" value="${index}" aria-label="选择 ${esc(label)}"></td>
      <td title="${esc(file.path)}">${esc(label)}</td><td class="mono">${esc(fmtBytes(file.size))}</td>
      <td class="mono">${esc(dateFormat.format(new Date(file.modifiedAt)))}</td></tr>`;
  }).join("");
  $("btnRefreshFeedData").disabled = app.receiveDataBusy;
  $("feedDataMinSize").disabled = !data;
  updateFeedDataSelection();
}

async function refreshFeedData(cleanup) {
  if (app.receiveDataCleaning) return;
  const area = app.receiveDataArea;
  const favoriteArea = area === "favorite";
  const request = ++app.receiveDataRequest;
  app.receiveDataBusy = true;
  app.receiveDataCleaning = !!cleanup;
  const areaButtons = $("feedDataBackdrop").querySelectorAll("[data-data-area]");
  for (const button of areaButtons) {
    button.disabled = !!cleanup;
    button.setAttribute("aria-pressed", String(button.dataset.dataArea === area));
  }
  app.receiveData = null;
  const areaLabel = favoriteArea ? "收藏区" : "接收目录";
  renderFeedData(cleanup ? "正在清理选中文件…" : `正在读取${areaLabel}…`);
  let message = "";
  try {
    if (cleanup) {
      try {
        const removed = favoriteArea
          ? await call("CleanFavoriteData", cleanup.directory, cleanup.files)
          : await call("CleanReceiveData", cleanup.directory, cleanup.files);
        toast(`已删除 ${removed} 个本地文件`);
      } catch (e) {
        toast("部分或全部文件未能删除: " + errText(e), true);
      }
      if (favoriteArea) await refreshFavoriteFlags();
    }
    const data = favoriteArea ? await call("FavoriteData") : await call("ReceiveData");
    if (request === app.receiveDataRequest) app.receiveData = data;
  } catch (e) {
    message = `读取${areaLabel}失败: ` + errText(e);
  } finally {
    if (request === app.receiveDataRequest) {
      app.receiveDataBusy = false;
      app.receiveDataCleaning = false;
      for (const button of areaButtons) button.disabled = false;
      renderFeedData(message);
    }
  }
}

async function refreshFavoriteFlags() {
  const favorites = await call("Favorites");
  const byID = new Map(favorites.map((r) => [r.id, r]));
  for (const r of app.feed) {
    if (r.fav) updateFavoriteView(r, byID.get(r.id));
  }
  updateFavBadges();
  applyFeedFilter();
  app.miniFeedSig = null;
  syncMini();
}

function openFeedData() {
  $("feedDataBackdrop").hidden = false;
  refreshFeedData();
  $("btnCloseFeedData").focus();
}

function closeFeedData() {
  $("feedDataBackdrop").hidden = true;
  $("btnFeedData").focus();
}

function confirmAction(title, text, okLabel, fn) {
  $("confirmTitle").textContent = title;
  $("confirmText").textContent = text;
  $("btnConfirmOk").textContent = okLabel || "确定";
  app.confirmFn = fn;
  $("confirmBackdrop").hidden = false;
  $("btnConfirmOk").focus();
}

async function runConfirm() {
  const fn = app.confirmFn;
  closeConfirm();
  if (fn) await fn();
}

function closeConfirm() {
  app.confirmFn = null;
  $("confirmBackdrop").hidden = true;
  if (!$("feedDataBackdrop").hidden) $("btnCloseFeedData").focus();
}

function showLightbox(src, name, path) {
  if (!src) return;
  $("lightboxImg").src = src;
  $("lightboxName").textContent = name || "";
  $("btnLightboxOpen").onclick = () => openPath(path, false);
  $("lightbox").hidden = false;
  $("btnLightboxClose").focus();
}

function closeLightbox() {
  $("lightbox").hidden = true;
  $("lightboxImg").removeAttribute("src");
}

// ---------------------------------------------------------------- 视图切换

function switchView(name) {
  app.view = name === "layout" ? "layout" : "workspace";
  document.querySelectorAll(".tabs button").forEach((b) => {
    const active = b.dataset.view === app.view;
    b.classList.toggle("active", active);
    b.setAttribute("aria-selected", String(active));
  });
  $("view-workspace").classList.toggle("active", app.view === "workspace");
  $("view-layout").classList.toggle("active", app.view === "layout");
  if (app.view === "layout") renderLayout();
  else scheduleTimeline();
}

// ---------------------------------------------------------------- 静态 UI 绑定

function bindStaticUI() {
  rememberFeedEmptyCopy();
  $("timeline").addEventListener("scroll", scheduleTimeline, { passive: true });
  timelineResize.observe($("timeline"));
  document.querySelectorAll(".tabs button").forEach((b) => {
    b.addEventListener("click", () => switchView(b.dataset.view));
  });

  $("filterAll").onclick = () => setFeedFilter("all");
  $("filterFav").onclick = () => setFeedFilter("fav");

  // ---------- 消息搜索（Ctrl+F） ----------
  const searchInput = $("feedSearch");
  searchInput.addEventListener("input", onSearchInput);
  searchInput.addEventListener("keydown", (e) => {
    if (e.key === "Escape") {
      e.preventDefault();
      e.stopPropagation();
      clearSearch();
    } else if (e.key === "Enter") {
      e.preventDefault();
      if (app.searchTimer) {
        clearTimeout(app.searchTimer);
        app.searchTimer = 0;
      }
      const q = searchInput.value.trim();
      if (q) void runSearch(q);
    }
  });
  $("btnClearSearch").onclick = () => {
    clearSearch();
    searchInput.focus();
  };

  $("btnPause").onclick = togglePause;
  $("btnTheme").onclick = cycleTheme;
  $("btnSettings").onclick = openSettings;
  $("btnMiniMode").onclick = toggleUiMode;
  $("btnCloseSettings").onclick = () => ($("settingsBackdrop").hidden = true);
  $("btnReloadSettings").onclick = openSettings;
  $("btnSaveSettings").onclick = saveSettings;
  $("btnBrowseReceiveDir").onclick = () => {
    const dir = $("cfgReceiveDir").value.trim();
    if (dir) openPath(dir, false).catch(() => { });
  };

  $("btnLogs").onclick = () => (app.logOpen ? closeLogs() : openLogs());
  $("btnCloseLogs").onclick = closeLogs;
  $("btnClearLogs").onclick = () => {
    app.logs = [];
    renderLogs();
    toast("本窗口日志已清空（不影响日志文件）");
  };
  $("btnCopyLogs").onclick = async () => {
    try {
      await call("CopyText", app.logs.join("\n"));
      toast("日志已复制到剪贴板");
    } catch (e) {
      toast("复制失败: " + errText(e), true);
    }
  };

  $("btnSend").onclick = sendText;
  $("btnAttach").onclick = pickFiles;
  const input = $("composerInput");
  input.addEventListener("input", autoSizeComposer);
  input.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && !e.shiftKey) {
      e.preventDefault();
      sendText();
    }
  });
  // 复制文件后在输入框直接 Ctrl+V 即投送：粘贴事件只当触发器，真实路径由 Go 端
  // 读剪贴板取得。只要剪贴板里带文本（含 Excel/Word 复制时附带的位图预览组合），
  // 就一律放行给浏览器默认粘贴，绝不因为看到 Files 就吞掉文本。
  input.addEventListener("paste", handleComposerPaste);

  // ---------- 简约界面 ----------
  $("btnMiniPin").onclick = toggleMiniPin;
  $("btnMiniCollapse").onclick = collapseMini;
  $("btnMiniStandard").onclick = () => setUiMode("standard");
  $("btnMiniHide").onclick = hideWindow;
  $("miniDock").onclick = expandFromDock;
  bindMiniDockDrag($("miniDock"));
  $("btnMiniFavFilter").onclick = toggleMiniFavFilter;
  $("btnMiniPause").onclick = togglePause;
  $("btnMiniAttach").onclick = pickFiles;
  $("btnMiniSend").onclick = sendMiniText;
  const miniInput = $("miniInput");
  miniInput.addEventListener("input", autoSizeMiniComposer);
  $("miniFeed").addEventListener("scroll", () => {
    app.miniStick = miniNearBottom();
  });
  miniInput.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && !e.shiftKey) {
      e.preventDefault();
      sendMiniText();
    }
  });
  miniInput.addEventListener("paste", handleComposerPaste);

  // ---------- 设备发现（蓝牙式：可被发现 / 搜索节点） ----------
  $("btnDiscoverable").onclick = toggleDiscoverable;
  $("btnScan").onclick = startScan;
  $("btnMiniDiscover").onclick = () => {
    app.miniDiscOpen = !app.miniDiscOpen;
    renderDiscovery();
  };
  $("btnMiniDiscoverable").onclick = toggleDiscoverable;
  $("btnMiniScan").onclick = startScan;

  $("btnOpenDir").onclick = async () => {
    try {
      await call("OpenReceiveDir");
    } catch (e) {
      toast("打开接收目录失败: " + errText(e), true);
    }
  };

  // 清屏：只把消息库的显示基线推进到此刻，一条消息都不删（历史仍可被搜索找回）。
  $("btnClearFeed").onclick = () => {
    const visible = app.feed.length;
    const favCount = app.history.favorites || app.feed.filter((r) => r.fav).length;
    const msg = `清屏只把时间线清到此刻：消息不会删除，之后仍可用搜索找回。\n` +
      `当前显示 ${visible} 条` + (favCount > 0 ? `，收藏 ${favCount} 条不受影响` : "") + "。";
    confirmAction("清屏", msg, "清屏", async () => {
      try {
        const hidden = await call("ClearFeed");
        if (app.search.q) clearSearch();
        app.feed = [];
        app.recordsSeen.clear();
        await loadHistory();
        updateFavBadges();
        applyFeedFilter(true);
        syncMini();
        const n = typeof hidden === "number" ? hidden : visible;
        toast(`已清屏：隐藏 ${n} 条消息，历史仍保存在本地消息库`);
      } catch (e) {
        toast("清屏失败: " + errText(e), true);
      }
    });
  };
  $("btnFeedData").onclick = openFeedData;
  $("btnCloseFeedData").onclick = closeFeedData;
  $("btnRefreshFeedData").onclick = () => refreshFeedData();
  $("feedDataBackdrop").querySelectorAll("[data-data-area]").forEach((b) => {
    b.onclick = () => {
      if (app.receiveDataArea === b.dataset.dataArea) return;
      app.receiveDataArea = b.dataset.dataArea;
      $("feedDataMinSize").value = "0";
      refreshFeedData();
    };
  });
  $("feedDataMinSize").onchange = () => renderFeedData();
  $("feedDataRows").onchange = updateFeedDataSelection;
  $("feedDataSelectAll").onchange = (e) => {
    for (const checkbox of $("feedDataRows").querySelectorAll('input[type="checkbox"]')) {
      checkbox.checked = e.target.checked;
    }
    updateFeedDataSelection();
  };
  $("btnCleanFeedData").onclick = () => {
    const data = app.receiveData;
    if (!data || app.receiveDataBusy) return;
    const checked = $("feedDataRows").querySelectorAll("input:checked");
    const files = Array.from(checked, (checkbox) => data.files[Number(checkbox.value)]);
    if (!files.length) return;
    const favoriteArea = app.receiveDataArea === "favorite";
    const description = favoriteArea
      ? `将永久删除 ${files.length} 个收藏副本，并取消对应消息的收藏。原文件和对端数据不受影响。`
      : `将永久删除选中的 ${files.length} 个接收文件。收藏副本、时间线记录和对端数据不受影响。`;
    confirmAction(favoriteArea ? "删除收藏文件" : "删除接收文件", description,
      "永久删除", () => refreshFeedData({ directory: data.directory, files }));
    $("btnConfirmCancel").focus();
  };

  $("btnCopyPairHint").onclick = () =>
    toast("配对是蓝牙式的：1) 让对方点「可被发现」（30 秒）；2) 你在设备坞点「搜索节点」；3) 找到后点「配对」，对方窗口确认即可。配对完成后双方自动保持连接，不必再开窗口。");

  $("btnPairAccept").onclick = () => respondPair(true);
  $("btnPairDecline").onclick = () => respondPair(false);

  $("btnConfirmOk").onclick = runConfirm;
  $("btnConfirmCancel").onclick = closeConfirm;

  $("btnLightboxClose").onclick = closeLightbox;
  $("lightbox").onclick = (e) => {
    if (e.target === $("lightbox")) closeLightbox();
  };

  $("kvmToggle").onchange = async (e) => {
    const on = e.target.checked;
    try {
      await call("SaveSettings", { kvm_enabled: on });
      toast(on ? "已启用跨屏" : "已停用跨屏");
    } catch (err) {
      e.target.checked = !on;
      toast("切换跨屏失败: " + errText(err), true);
    }
  };

  document.querySelectorAll("#themeSeg button").forEach((b) => {
    b.onclick = () => applyTheme(b.dataset.themeValue);
  });

  bindLayoutDrop();

  // 任意弹层：点背景关闭（配对弹窗除外——必须明确裁决）
  for (const [id, close] of [
    ["settingsBackdrop", () => ($("settingsBackdrop").hidden = true)],
    ["feedDataBackdrop", closeFeedData],
    ["confirmBackdrop", closeConfirm],
  ]) {
    $(id).addEventListener("mousedown", (e) => {
      if (e.target === $(id)) close();
    });
  }

  // 拖拽视觉反馈（真实路径由 Go 端窗口事件处理，这里只做提示）
  let dragDepth = 0;
  window.addEventListener("dragenter", () => {
    dragDepth++;
    document.body.classList.add("dragging-file");
  });
  window.addEventListener("dragleave", () => {
    dragDepth = Math.max(0, dragDepth - 1);
    if (!dragDepth) document.body.classList.remove("dragging-file");
  });
  window.addEventListener("drop", () => {
    dragDepth = 0;
    document.body.classList.remove("dragging-file");
  });
  window.addEventListener("dragover", (e) => e.preventDefault());

  // 键盘快捷键
  document.addEventListener("keydown", (e) => {
    const mod = e.ctrlKey || e.metaKey;
    if (!$("feedDataBackdrop").hidden && $("lightbox").hidden && $("pairBackdrop").hidden) {
      const confirming = !$("confirmBackdrop").hidden;
      if (e.key === "Escape") {
        e.preventDefault();
        if (confirming) closeConfirm();
        else closeFeedData();
      } else if (e.key === "Tab") {
        const modal = confirming ? $("confirmBackdrop") : $("feedDataBackdrop");
        const controls = Array.from(modal.querySelectorAll("button:not(:disabled), input:not(:disabled), select:not(:disabled), [tabindex='0']"))
          .filter((control) => control.getClientRects().length);
        const first = controls[0];
        const last = controls.at(-1);
        if (!controls.includes(document.activeElement) || document.activeElement === (e.shiftKey ? first : last)) {
          e.preventDefault();
          (e.shiftKey ? last : first)?.focus();
        }
      }
      return;
    }
    if (mod && e.key.toLowerCase() === "k") {
      e.preventDefault();
      switchView("workspace");
      if (app.ui && app.ui.mode === "mini") $("miniInput").focus();
      else $("composerInput").focus();
    } else if (mod && e.key.toLowerCase() === "f") {
      // Ctrl+F：聚焦消息搜索（查本地消息库，不受当前视图限制）
      e.preventDefault();
      switchView("workspace");
      $("feedSearch").focus();
      $("feedSearch").select();
    } else if (mod && e.key === ",") {
      e.preventDefault();
      openSettings();
    } else if (mod && e.key.toLowerCase() === "l") {
      e.preventDefault();
      app.logOpen ? closeLogs() : openLogs();
    } else if (mod && e.key.toLowerCase() === "m") {
      e.preventDefault();
      // 简约界面收起到边缘时，Ctrl+M 先展开面板（与点图标一致）。
      if (app.ui && app.ui.mode === "mini" && app.ui.collapsed) expandMini();
      else toggleUiMode();
    } else if (e.key === "Escape") {
      if (!$("lightbox").hidden) closeLightbox();
      else if (!$("confirmBackdrop").hidden) closeConfirm();
      else if (!$("settingsBackdrop").hidden) $("settingsBackdrop").hidden = true;
      else if (app.logOpen) closeLogs();
    }
  });
}

boot().catch((e) => {
  console.error("前端启动失败", e);
  toast("前端启动失败: " + errText(e), true);
});
