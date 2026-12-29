// Package wailsui 是 copywhere 的 Wails v3 桌面前端（实验性）。
//
// 定位：copywhere 的唯一图形前端。核心服务（发现/传输/剪贴板/KVM）、
// 配置与事件总线全部复用；本包只提供：
//
//   - 一个 Wails v3 窗口（WebView2 承载全新前端，不经过浏览器/HTTP 窗口）；
//   - 绑定给前端的 Go 服务（传输时间线、设备坞、配对、KVM 布局、设置、日志）；
//   - 托盘菜单、关闭到托盘、文件拖放（拿真实路径直接投送）、窗口尺寸记忆。
//
// 与共享层 panel 的边界：
//   - 记录视图复用 panel.Bus / panel.FileView；
//   - 配置修改复用 panel.ApplyConfig（与窗口同一条校验与热更新链路）。
package wailsui

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	appcore "copywhere/internal/app"
	"copywhere/internal/clip"
	"copywhere/internal/config"
	"copywhere/internal/discovery"
	"copywhere/internal/panel"
	"copywhere/internal/store"
)

// maxImagePreview 是图片缩略图的上限：超过则回退成普通文件卡片，
// 避免把超大图片经 bindings（base64 后膨胀 4/3）塞进 WebView。
const maxImagePreview = 12 << 20

// State 是顶栏/设置页需要的运行状态快照。
type State struct {
	NodeName    string `json:"nodeName"`
	SelfIP      string `json:"selfIP"`
	Version     string `json:"version"`
	Paused      bool   `json:"paused"`
	ReceiveDir  string `json:"receiveDir"`
	ThresholdMB int64  `json:"thresholdMB"`
	AutoPaste   bool   `json:"autoPaste"`
	TextSync    bool   `json:"textSync"`
	PeerCount   int    `json:"peerCount"`
	PairedCount int    `json:"pairedCount"`
	KVMEnabled  bool   `json:"kvmEnabled"`
	KVMTouchpad bool   `json:"kvmTouchpad"`
	KVMLeft     string `json:"kvmLeft"`
	KVMRight    string `json:"kvmRight"`
	KVMEdgeDZ   int    `json:"kvmEdgeDZ"`
	ShellMenu   bool   `json:"shellMenu"`
	WatchMode   string `json:"watchMode"`
	ConfigPath  string `json:"configPath"`
	StartedAt   string `json:"startedAt"`

	// 设备发现窗口（蓝牙式）：可被发现 / 搜索节点 / 已配对保活。
	Discoverable    bool   `json:"discoverable"`
	DiscoverUntil   string `json:"discoverUntil"` // RFC3339，未开启时为空
	ScanActive      bool   `json:"scanActive"`
	ScanUntil       string `json:"scanUntil"`       // RFC3339，未搜索时为空
	ScanFound       int    `json:"scanFound"`       // 本次搜索发现的节点数
	DiscoveryWindow int    `json:"discoveryWindow"` // 窗口时长（秒），前端文案用
	PairedTargets   int    `json:"pairedTargets"`   // 参与单播保活的已配对节点数
}

// DiscoveryView 是「可被发现 / 搜索节点」窗口状态的前端视图。
// 时间用 RFC3339 时间戳而不是剩余秒数：前端按它本地每秒倒计时，
// 不必等 2 秒一次的节点表快照，窗口结束也能自己归零。
type DiscoveryView struct {
	Discoverable  bool   `json:"discoverable"`
	DiscoverUntil string `json:"discoverUntil"`
	Scanning      bool   `json:"scanning"`
	ScanUntil     string `json:"scanUntil"`
	Found         int    `json:"found"`
	Window        int    `json:"window"`
	PairedTargets int    `json:"pairedTargets"`
}

// Peer 是在线节点视图（附本机布局位置与配对状态）。
type Peer struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	IPs     []string `json:"ips"`
	TCPPort int      `json:"tcpPort"`
	Idle    string   `json:"idle"`
	Paired  bool     `json:"paired"`
	Blocked bool     `json:"blocked"`
	Side    string   `json:"side"` // "left" | "right" | ""
}

// PendingPair 是等待本机裁决的配对请求。
type PendingPair struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// PairedNode 是已配对设备（不含令牌）。
type PairedNode struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	PairedAt string `json:"pairedAt"`
}

// Settings 是设置页的完整可编辑视图。
type Settings struct {
	NodeName         string `json:"nodeName"`
	ReceiveDir       string `json:"receiveDir"`
	MaxAutoCopyMB    int64  `json:"maxAutoCopyMB"`
	AutoPaste        bool   `json:"autoPaste"`
	TextSync         bool   `json:"textSync"`
	SpeechInput      bool   `json:"speechInput"`
	SpeechHotkey     string `json:"speechHotkey"`
	SpeechPreprocess bool   `json:"speechPreprocess"`
	SpeechSpatial    bool   `json:"speechSpatial"`
	KVMEnabled       bool   `json:"kvmEnabled"`
	KVMTouchpad      bool   `json:"kvmTouchpad"`
	KVMTouchSpeed    int    `json:"kvmTouchSpeed"`
	KVMMoveMs        int    `json:"kvmMoveMs"`
	KVMReflowMs      int    `json:"kvmReflowMs"`
	KVMSpeedPct      int    `json:"kvmSpeedPct"`
	KVMLeft          string `json:"kvmLeft"`
	KVMRight         string `json:"kvmRight"`
	KVMEdgeDZ        int    `json:"kvmEdgeDZ"`
	ShellMenu        bool   `json:"shellMenu"`
	DiscoveryPort    int    `json:"discoveryPort"`
	TransferPort     int    `json:"transferPort"`
	KVMPort          int    `json:"kvmPort"`
	AnnounceSec      int    `json:"announceSec"`
	PeerTTLSec       int    `json:"peerTTLSec"`
	ConfigPath       string `json:"configPath"`
}

type SpeechAssetStatus struct {
	Enabled    bool  `json:"enabled"`
	ModelReady bool  `json:"modelReady"`
	ModelBytes int64 `json:"modelBytes"`
	DLLReady   bool  `json:"dllReady"`
	DLLFiles   int   `json:"dllFiles"`
	DLLBytes   int64 `json:"dllBytes"`
}

// Core 是桌面端需要的核心服务能力（生产环境由 *app.App 实现）。
// 抽成接口有两个目的：绑定服务可以单独测（见 service_test.go），
// 以及明确桌面端只依赖这些操作、不碰核心内部状态。
type Core interface {
	panel.Core
	// CopyText 写回本机剪贴板并标记为本机写入（避免二次广播）。
	CopyText(text string) error
	// 设备发现：蓝牙式的窗口期广播 / 搜索，以及已配对节点的单播保活状态。
	SetDiscoverable(on bool) (discovery.Status, error)
	ScanNow() (discovery.Status, error)
	DiscoveryStatus() discovery.Status
}

// uiControl 是桌面窗口的外观控制能力（生产环境由 windowController 实现）。
// 抽成接口后，界面模式的绑定方法可以脱离真实窗口单测。
type uiControl interface {
	State() UiState
	SetMode(mode string) error
	SetPinned(on bool) error
	SetCollapsed(collapsed bool) error
	BeginDrag() error
	Hide()
}

// Service 是绑定给 Wails 前端的服务实例。
// Wails 以 goroutine 并发调用这些方法，所有对 cfg 的读写都在 mu 下进行。
type Service struct {
	core    Core
	cfg     *config.Config
	cfgPath string
	bus     *panel.Bus
	started time.Time

	mu sync.Mutex

	// 低级全局键盘/鼠标钩子线程只读取这两个原子快照；不能在钩子里获取 mu。
	speechEnabled     atomic.Bool
	speechHotkeyState atomic.Uint32
	speechPreparing   atomic.Bool

	emitMu sync.RWMutex
	emit   func(name string, data any)

	hookMu       sync.RWMutex
	pauseChanged func(paused bool)

	uiMu sync.RWMutex
	ui   uiControl

	feedMu   sync.Mutex
	feed     []panel.FileView // 时间线窗口：ts 晚于清屏基线、最多 maxFeedRecords 条
	feedKeys map[string]struct{}
	baseline int64 // 清屏基线（Unix 毫秒）：早于等于它的消息不上时间线，但仍在库里

	// favMu 串行化收藏副本（收藏区文件）的复制/删除与收藏状态更新。
	favMu   sync.Mutex
	favPath string // 旧版 favorites.json 路径：只用于推导收藏区目录与旧数据迁移

	// msgDB 是消息与收藏的 SQLite 存储。打开失败时为 nil，此时退化成
	// 「只在内存里维护本次运行的消息」，不影响其它功能。
	msgDB *store.Store
}

// NewService 创建绑定服务。core/cfg/bus 必须非 nil。
func NewService(core Core, cfg *config.Config, cfgPath string, bus *panel.Bus) *Service {
	if cfgPath == "" && cfg != nil {
		cfgPath = cfg.Path
	}
	svc := &Service{
		core:     core,
		cfg:      cfg,
		cfgPath:  cfgPath,
		bus:      bus,
		started:  time.Now(),
		feedKeys: make(map[string]struct{}),
		favPath:  favoritesFilePath(cfgPath),
	}
	svc.syncSpeechRuntimeLocked()
	svc.openMessageStore()
	// 老收藏（favorites.json 迁进来的）补收藏区文件副本：复制失败只记日志，不影响启动。
	svc.favMu.Lock()
	svc.migrateFavoriteFilesLocked()
	svc.favMu.Unlock()

	// 补齐「服务创建前已经收到」的记录：先入库，再并入当前时间线窗口。
	if bus != nil {
		for _, r := range bus.Files() {
			panel.EnsureRecordID(&r)
			if r.TS == 0 {
				r.TS = deriveTS(r)
			}
			if svc.msgDB != nil {
				if _, err := svc.msgDB.Insert(viewToStore(r)); err != nil {
					log.Printf("启动时补写消息失败: %v", err)
				}
			}
			// 早于清屏基线的（例如清屏后重启前收到过系统时间的记录）只入库不上时间线，
			// 与 appendFeedRecord 的口径保持一致。
			if r.TS != 0 && r.TS <= svc.baseline {
				continue
			}
			svc.windowAppend(r)
		}
	}
	return svc
}

// openMessageStore 打开消息数据库并载入时间线窗口。
func (s *Service) openMessageStore() {
	dbPath := messagesFilePath(s.cfgPath)
	st, err := store.Open(dbPath)
	if err != nil {
		log.Printf("打开消息库 %s 失败（本次运行不持久化消息）: %v", dbPath, err)
		return
	}
	s.msgDB = st
	migrateLegacyMessages(st, s.cfgPath)

	base, err := st.Baseline()
	if err != nil {
		log.Printf("读取清屏基线失败（按未清屏处理）: %v", err)
	}
	s.baseline = base
	window, err := st.Recent(base, maxFeedRecords)
	if err != nil {
		log.Printf("载入消息时间线失败: %v", err)
		return
	}
	for _, m := range window {
		s.windowAppend(storeToView(m))
	}
}

// store 返回消息库（未打开时为 nil）。
func (s *Service) store() *store.Store {
	s.feedMu.Lock()
	defer s.feedMu.Unlock()
	return s.msgDB
}

// Close 释放消息库（退出时调用；写入是即时的，没有待落盘缓冲）。
func (s *Service) Close() {
	s.feedMu.Lock()
	db := s.msgDB
	s.msgDB = nil
	s.feedMu.Unlock()
	if db != nil {
		if err := db.Close(); err != nil {
			log.Printf("关闭消息库失败: %v", err)
		}
	}
}

// setEmitter 注入向 WebView 推送事件的方法（application.Event.Emit）。
func (s *Service) setEmitter(fn func(string, any)) {
	s.emitMu.Lock()
	s.emit = fn
	s.emitMu.Unlock()
}

// setPauseHook 注入"暂停状态被外部改变"的观察者（托盘复选框同步）。
func (s *Service) setPauseHook(fn func(bool)) {
	s.hookMu.Lock()
	s.pauseChanged = fn
	s.hookMu.Unlock()
}

// setUI 注入窗口外观控制器（窗口创建后调用；前端在此之前不会发起调用）。
func (s *Service) setUI(ui uiControl) {
	s.uiMu.Lock()
	s.ui = ui
	s.uiMu.Unlock()
}

func (s *Service) currentUI() uiControl {
	s.uiMu.RLock()
	defer s.uiMu.RUnlock()
	return s.ui
}

func (s *Service) firePauseHook(paused bool) {
	s.hookMu.RLock()
	fn := s.pauseChanged
	s.hookMu.RUnlock()
	if fn != nil {
		fn(paused)
	}
}

// emitEvent 推送一条与共享事件总线同构的事件（type/data）。
func (s *Service) emitEvent(ev panel.Event) {
	s.emitMu.RLock()
	fn := s.emit
	s.emitMu.RUnlock()
	if fn == nil {
		return
	}
	fn("cw:event", ev)
}

// EmitSnapshot 立即推送节点表与状态快照（前端加载完成/操作完成后调用）。
func (s *Service) EmitSnapshot() {
	s.emitEvent(panel.Event{Type: panel.EvPeers, Data: s.Peers()})
	s.emitEvent(panel.Event{Type: panel.EvState, Data: s.State()})
}

// toast 让前端弹一条轻提示（拖放投送、失败原因等）。
func (s *Service) toast(msg string, isErr bool) {
	s.emitMu.RLock()
	fn := s.emit
	s.emitMu.RUnlock()
	if fn == nil {
		return
	}
	fn("cw:toast", map[string]any{"message": msg, "error": isErr})
}

// StartBridge 把共享事件总线（日志/记录/进度/配对请求）转成 Wails 事件，
// 并每 2 秒推送一次节点表与状态快照（camelCase 视图）。
func (s *Service) StartBridge(ctx context.Context) {
	ch, cancel := s.bus.Subscribe()
	defer cancel()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if ev.Type == panel.EvFile {
				if fv, ok := ev.Data.(panel.FileView); ok {
					s.appendFeedRecord(fv)
				}
			}
			s.emitEvent(ev)
		case <-ticker.C:
			s.EmitSnapshot()
		}
	}
}

// ---------- 只读视图 ----------

// State 返回运行状态快照。
func (s *Service) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.LayoutMu.Lock()
	defer s.cfg.LayoutMu.Unlock()
	peers := s.core.Peers()
	disc := s.core.DiscoveryStatus()
	return State{
		NodeName:    s.cfg.NodeName,
		SelfIP:      s.core.SelfIP(),
		Version:     appcore.Version,
		Paused:      s.core.IsPaused(),
		ReceiveDir:  s.cfg.ReceiveDir,
		ThresholdMB: s.cfg.MaxAutoCopyMB,
		AutoPaste:   s.cfg.AutoPaste,
		TextSync:    s.cfg.TextSync,
		PeerCount:   len(peers),
		PairedCount: len(s.core.PairedList()),
		KVMEnabled:  s.cfg.KVMOn(),
		KVMTouchpad: s.cfg.KVMTouchpadOn(),
		KVMLeft:     s.cfg.KVMLeft,
		KVMRight:    s.cfg.KVMRight,
		KVMEdgeDZ:   s.cfg.KVMEdgeDeadZone(),
		ShellMenu:   s.cfg.ShellMenuOn(),
		WatchMode:   s.core.WatchMode(),
		ConfigPath:  s.cfgPath,
		StartedAt:   s.started.Format(time.RFC3339),

		Discoverable:    disc.Discoverable,
		DiscoverUntil:   formatUntil(disc.DiscoverUntil),
		ScanActive:      disc.Scanning,
		ScanUntil:       formatUntil(disc.ScanUntil),
		ScanFound:       disc.Found,
		DiscoveryWindow: int(disc.Window / time.Second),
		PairedTargets:   disc.PairedTargets,
	}
}

// Peers 返回在线节点视图（布局邻居带上 side）。
func (s *Service) Peers() []Peer {
	s.cfg.LayoutMu.Lock()
	left, right := s.cfg.KVMLeft, s.cfg.KVMRight
	s.cfg.LayoutMu.Unlock()

	peers := s.core.Peers()
	out := make([]Peer, 0, len(peers))
	for _, p := range peers {
		side := ""
		switch p.Name {
		case left:
			side = "left"
		case right:
			side = "right"
		}
		out = append(out, Peer{
			ID: p.ID, Name: p.Name, IPs: p.IPs, TCPPort: p.TCPPort,
			Idle:    time.Since(p.LastSeen).Round(time.Second).String(),
			Paired:  s.core.PairedWith(p.ID),
			Blocked: s.core.RejectedWith(p.ID),
			Side:    side,
		})
	}
	return out
}

// Records 返回当前时间线窗口（旧 → 新）：晚于清屏基线、最多 maxFeedRecords 条。
// 「清屏」只是推进基线，更早的消息仍在消息库里，可通过 SearchMessages 检索。
func (s *Service) Records() []panel.FileView {
	s.feedMu.Lock()
	defer s.feedMu.Unlock()
	out := make([]panel.FileView, len(s.feed))
	copy(out, s.feed)
	return out
}

// windowAppend 把一条记录并入内存窗口（已存在则忽略，超出上限丢最旧的）。
// 内部自己加锁，调用方不要持有 feedMu。
func (s *Service) windowAppend(fv panel.FileView) {
	panel.EnsureRecordID(&fv)
	s.feedMu.Lock()
	defer s.feedMu.Unlock()
	if _, ok := s.feedKeys[fv.ID]; ok {
		return
	}
	s.feedKeys[fv.ID] = struct{}{}
	s.feed = append(s.feed, fv)
	if len(s.feed) > maxFeedRecords {
		drop := s.feed[:len(s.feed)-maxFeedRecords]
		s.feed = s.feed[len(s.feed)-maxFeedRecords:]
		for _, d := range drop {
			delete(s.feedKeys, feedRecordKey(d))
		}
	}
}

// appendFeedRecord 把一条新消息写入消息库，并在符合基线时并入时间线窗口。
func (s *Service) appendFeedRecord(fv panel.FileView) {
	panel.EnsureRecordID(&fv)
	if fv.TS == 0 {
		fv.TS = deriveTS(fv)
	}
	s.feedMu.Lock()
	db := s.msgDB
	baseline := s.baseline
	s.feedMu.Unlock()

	if db != nil {
		if _, err := db.Insert(viewToStore(fv)); err != nil {
			log.Printf("消息写入数据库失败: %v", err)
		}
	}
	// 早于清屏基线的消息只入库、不上时间线（清屏后才到达的记录一定晚于基线）。
	if fv.TS != 0 && fv.TS <= baseline {
		return
	}
	s.windowAppend(fv)
}

// SearchMessages 在全部历史消息里搜索关键字（名称/正文/节点/路径/状态/日期）。
//
// 搜索是「全库」语义：已清屏藏起来的消息依然能搜到——这正是清屏不删消息的意义。
// limit <= 0 时使用默认条数；结果按时间升序返回，与时间线渲染顺序一致。
func (s *Service) SearchMessages(query string, limit int) ([]panel.FileView, error) {
	s.feedMu.Lock()
	db := s.msgDB
	s.feedMu.Unlock()
	if db == nil {
		return nil, errors.New("消息库不可用，无法搜索历史消息")
	}
	list, err := db.Search(query, limit)
	if err != nil {
		return nil, err
	}
	out := make([]panel.FileView, len(list))
	for i, m := range list {
		out[i] = storeToView(m)
	}
	return out, nil
}

// ClearFeed 清屏：只把「加载基线」推进到当前时刻，不删除任何消息。
//
// 返回值是被本次清屏从时间线上隐藏的条数（用于前端提示），库内消息、收藏
// 与历史搜索能力都不受影响。
func (s *Service) ClearFeed() (int, error) {
	s.feedMu.Lock()
	hidden := len(s.feed)
	now := time.Now().UnixMilli()
	// 基线至少要比当前窗口里最新一条更晚，避免同一毫秒内的记录清不掉。
	for _, r := range s.feed {
		if r.TS >= now {
			now = r.TS + 1
		}
	}
	s.baseline = now
	s.feed = nil
	s.feedKeys = make(map[string]struct{})
	db := s.msgDB
	s.feedMu.Unlock()

	if s.bus != nil {
		s.bus.ClearFiles()
	}
	if db != nil {
		if err := db.SetBaseline(now); err != nil {
			return hidden, err
		}
	}
	return hidden, nil
}

// Favorites 返回全部收藏消息（按时间升序）。收藏不受清屏基线影响。
// 顺手给老收藏补收藏区文件副本（失败只记日志，不影响读取）。
func (s *Service) Favorites() ([]panel.FileView, error) {
	db := s.store()
	if db == nil {
		return nil, errors.New("消息库不可用，无法读取收藏")
	}
	s.favMu.Lock()
	s.migrateFavoriteFilesLocked()
	s.favMu.Unlock()
	list, err := db.Favorites()
	if err != nil {
		return nil, err
	}
	out := make([]panel.FileView, len(list))
	for i, m := range list {
		out[i] = storeToView(m)
	}
	return out, nil
}

// HistoryStats 是消息库的计数快照。
// 前端用它区分"从来没有消息"和"清屏了但历史还在"这两种空时间线，
// 以及判断哪些收藏早于清屏基线（不在时间线窗口里）。
type HistoryStats struct {
	Total     int   `json:"total"`     // 库里保留的消息总数（含已清屏隐藏的）
	Favorites int   `json:"favorites"` // 收藏条数
	Baseline  int64 `json:"baseline"`  // 清屏基线（Unix 毫秒），0=从未清屏
}

// History 返回消息库计数快照。
func (s *Service) History() HistoryStats {
	s.feedMu.Lock()
	db := s.msgDB
	baseline := s.baseline
	s.feedMu.Unlock()
	st := HistoryStats{Baseline: baseline}
	if db == nil {
		return st
	}
	if n, err := db.Count(); err == nil {
		st.Total = n
	}
	if favs, err := db.Favorites(); err == nil {
		st.Favorites = len(favs)
	}
	return st
}

// Logs 返回缓存的运行日志。
func (s *Service) Logs() []string { return s.bus.Logs() }

// Paired 返回已配对设备列表。
func (s *Service) Paired() []PairedNode {
	list := s.core.PairedList()
	out := make([]PairedNode, len(list))
	for i, e := range list {
		out[i] = PairedNode{ID: e.ID, Name: e.Name, PairedAt: e.PairedAt.Format("2006-01-02 15:04")}
	}
	return out
}

// Settings 返回设置页视图。
func (s *Service) Settings() Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.LayoutMu.Lock()
	defer s.cfg.LayoutMu.Unlock()
	return Settings{
		NodeName:         s.cfg.NodeName,
		ReceiveDir:       s.cfg.ReceiveDir,
		MaxAutoCopyMB:    s.cfg.MaxAutoCopyMB,
		AutoPaste:        s.cfg.AutoPaste,
		TextSync:         s.cfg.TextSync,
		SpeechInput:      s.cfg.SpeechInput,
		SpeechHotkey:     speechHotkeyValue(s.cfg.SpeechHotkey),
		SpeechPreprocess: s.cfg.SpeechPreprocessOn(),
		SpeechSpatial:    s.cfg.SpeechSpatialOn(),
		KVMEnabled:       s.cfg.KVMOn(),
		KVMTouchpad:      s.cfg.KVMTouchpadOn(),
		KVMTouchSpeed:    s.cfg.KVMTouchpadSpeedPct(),
		KVMMoveMs:        s.cfg.KVMMoveMs,
		KVMReflowMs:      s.cfg.KVMReflowMs,
		KVMSpeedPct:      s.cfg.KVMSpeedPct,
		KVMLeft:          s.cfg.KVMLeft,
		KVMRight:         s.cfg.KVMRight,
		KVMEdgeDZ:        s.cfg.KVMEdgeDeadZone(),
		ShellMenu:        s.cfg.ShellMenuOn(),
		DiscoveryPort:    s.cfg.DiscoveryPort,
		TransferPort:     s.cfg.TransferPort,
		KVMPort:          s.cfg.KVMPort,
		AnnounceSec:      s.cfg.AnnounceSec,
		PeerTTLSec:       s.cfg.PeerTTLSec,
		ConfigPath:       s.cfgPath,
	}
}

// Info 是「关于」区块需要的静态信息。
type Info struct {
	Version      string `json:"version"`
	ConfigPath   string `json:"configPath"`
	ReceiveDir   string `json:"receiveDir"`
	ExePath      string `json:"exePath"`
	PanelMode    string `json:"panelMode"`
	MessagesPath string `json:"messagesPath"`
}

// Info 返回关于信息。
func (s *Service) Info() Info {
	exe, _ := os.Executable()
	s.mu.Lock()
	dir := s.cfg.ReceiveDir
	s.mu.Unlock()
	return Info{
		Version:      appcore.Version,
		ConfigPath:   s.cfgPath,
		ReceiveDir:   dir,
		ExePath:      exe,
		PanelMode:    "Wails v3（WebView2 独立窗口）",
		MessagesPath: describeStorePath(s.cfgPath),
	}
}

// ---------- 界面模式（标准 / 简约） ----------

// UiState 返回界面模式快照。前端启动时读一次，之后靠 "cw:ui" 事件同步。
func (s *Service) UiState() UiState {
	ui := s.currentUI()
	if ui == nil {
		return UiState{Mode: UIModeStandard}
	}
	return ui.State()
}

// SetUiMode 切换标准界面（宽窗口）与简约界面（竖向窄面板）。
func (s *Service) SetUiMode(mode string) (UiState, error) {
	ui := s.currentUI()
	if ui == nil {
		return UiState{Mode: UIModeStandard}, errors.New("窗口尚未就绪")
	}
	if err := ui.SetMode(mode); err != nil {
		return ui.State(), err
	}
	return ui.State(), nil
}

// SetAlwaysOnTop 切换简约界面的「固定在屏幕最上层」。
func (s *Service) SetAlwaysOnTop(on bool) (UiState, error) {
	ui := s.currentUI()
	if ui == nil {
		return UiState{Mode: UIModeStandard}, errors.New("窗口尚未就绪")
	}
	if err := ui.SetPinned(on); err != nil {
		return ui.State(), err
	}
	return ui.State(), nil
}

// SetCollapsed 把简约界面收起到屏幕左右边缘（只剩一个图标），或从图标展开。
func (s *Service) SetCollapsed(collapsed bool) (UiState, error) {
	ui := s.currentUI()
	if ui == nil {
		return UiState{Mode: UIModeStandard}, errors.New("窗口尚未就绪")
	}
	if err := ui.SetCollapsed(collapsed); err != nil {
		return ui.State(), err
	}
	return ui.State(), nil
}

// BeginWindowDrag 让吸边图标进入系统拖动循环（前端判定按住移动超过阈值后调用）。
// 用原生拖动保证窗口跟手；松手后的位置由窗口事件吸附到最近的左/右边缘并记住。
func (s *Service) BeginWindowDrag() error {
	ui := s.currentUI()
	if ui == nil {
		return errors.New("窗口尚未就绪")
	}
	return ui.BeginDrag()
}

// HideWindow 把窗口收进托盘（进程、同步与剪贴板监听继续）。
func (s *Service) HideWindow() error {
	ui := s.currentUI()
	if ui == nil {
		return errors.New("窗口尚未就绪")
	}
	ui.Hide()
	return nil
}

// ---------- 操作 ----------

// SetPaused 切换自动同步（手动发送不受影响）。
func (s *Service) SetPaused(paused bool) error {
	s.core.SetPaused(paused)
	s.firePauseHook(paused)
	s.EmitSnapshot()
	return nil
}

// SendText 手动发送文本到所有在线节点（不受阈值限制）。
func (s *Service) SendText(text string) error {
	if strings.TrimSpace(text) == "" {
		return errors.New("文本不能为空")
	}
	if len(s.core.Peers()) == 0 {
		return errors.New("未发现在线节点：请确认对端已运行 copywhere，且在同一网段")
	}
	go s.core.SendText(text)
	return nil
}

// SendFiles 把本机路径直接投送到所有在线节点（拖放/选择文件/输入框粘贴都走这里，
// 拿到的就是真实路径，无需先上传到临时目录）。
func (s *Service) SendFiles(paths []string) error {
	clean := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); err != nil {
			log.Printf("忽略不可访问的拖入路径 %q: %v", p, err)
			continue
		}
		clean = append(clean, p)
	}
	if len(clean) == 0 {
		return errors.New("没有可发送的文件（路径不存在或为空）")
	}
	if n, reason := s.sendablePeers(); n == 0 {
		return errors.New(reason)
	}
	go s.core.SendFiles(clean, 0)
	return nil
}

// readClipboardFiles 读取系统剪贴板里的文件列表（CF_HDROP）。
// 抽成变量便于测试替换：真实实现要占用 Windows 剪贴板，单测里不该依赖桌面状态。
var readClipboardFiles = clip.ReadFiles

// PasteFiles 处理「复制文件后在输入框直接 Ctrl+V」这一交互。
//
// 网页侧拿不到剪贴板文件的真实路径（安全限制），因此粘贴事件只作为触发器，
// 真正的路径由本方法在 Go 端读系统剪贴板取得——与拖放走同一条发送链路，
// 不需要先上传临时文件。发送语义与「选择文件」一致：忽略自动同步阈值与暂停状态
// （因此这批文件若刚被自动同步发过，对端会再收到一份，属于显式补发）。
//
// 返回值：投送的条目数。返回 0 表示剪贴板里没有可发送的文件
// （前端已接管本次粘贴且剪贴板无文本可插入，静默即可）；有文件但发送失败才返回
// error，由前端提示具体原因。
func (s *Service) PasteFiles() (int, error) {
	paths, err := readClipboardFiles()
	if err != nil {
		if errors.Is(err, clip.ErrNoFiles) {
			return 0, nil // 剪贴板里是文本/图片：不是粘贴投送的目标，静默交回前端
		}
		return 0, fmt.Errorf("读取剪贴板文件失败: %w", err)
	}
	if len(paths) == 0 {
		return 0, nil
	}
	// SendFiles 会跳过不存在/空的路径：按实际可发送的条目数回报，
	// 避免剪贴板里混有已删除文件时 toast 的条数与实际投送数不一致。
	sendable := 0
	for _, p := range paths {
		if _, err := os.Stat(strings.TrimSpace(p)); err == nil {
			sendable++
		}
	}
	if err := s.SendFiles(paths); err != nil {
		return 0, err
	}
	log.Printf("输入框粘贴投送 %d 项内容", sendable)
	return sendable, nil
}

// sendablePeers 统计可直接投递的在线节点（已配对且未被鉴权拒绝）。
func (s *Service) sendablePeers() (int, string) {
	peers := s.core.Peers()
	if len(peers) == 0 {
		return 0, "未发现在线节点：请确认对端已运行 copywhere，且两台机器在同一网段"
	}
	n := 0
	for _, p := range peers {
		if s.core.PairedWith(p.ID) && !s.core.RejectedWith(p.ID) {
			n++
		}
	}
	if n == 0 {
		return 0, "在线节点均未配对（或鉴权被拒）：请先在设备坞完成配对"
	}
	return n, ""
}

// SaveSettings 应用设置页提交的字段（与网页窗口 /api/config 同一实现）。
// in 使用窗口的字段名（node_name、kvm_left 等），只提交改动过的字段即可。
func (s *Service) SaveSettings(in map[string]any) error {
	if len(in) == 0 {
		return errors.New("没有需要保存的修改")
	}
	s.mu.Lock()
	err := panel.ApplyConfig(s.core, s.cfg, s.cfgPath, in)
	s.syncSpeechRuntimeLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.EmitSnapshot()
	// 配置已落盘，保存 RPC 立即返回。资源下载/校验放到后台（首次开启、失败后
	// 重试或改其他设置再保存都能触发），失败时单独提示，不再误报“保存失败”。
	if s.SpeechInputEnabled() {
		s.scheduleSpeechAssetsPreparation()
	}
	return nil
}

// TypeSpeechText writes recognized text into whichever application owns focus.
func (s *Service) TypeSpeechText(text string) error {
	if !s.SpeechInputEnabled() {
		return errors.New("语音输入未启用")
	}
	if text = prepareSpeechText(text); text != "" {
		injectSpeechText(text)
	}
	return nil
}

func (s *Service) HideSpeechHint() {
	if hwnd := speechToolbarHWND.Load(); hwnd != 0 {
		hideSpeechToolbar(unsafe.Pointer(hwnd))
	}
}

func (s *Service) SpeechAssetsStatus() SpeechAssetStatus {
	status := speechAssetsStatus()
	status.Enabled = s.SpeechInputEnabled()
	return status
}

// SetPausedFromTray 供托盘菜单调用：切换后同步托盘复选框与窗口 UI。
func (s *Service) SetPausedFromTray(paused bool) {
	s.core.SetPaused(paused)
	s.firePauseHook(paused)
	s.EmitSnapshot()
}

// SetKVMNeighbor 配置某一侧的邻居节点：side 为 "left"/"right"，name 为空表示清除。
func (s *Service) SetKVMNeighbor(side, name string) error {
	key := ""
	switch side {
	case "left":
		key = "kvm_left"
	case "right":
		key = "kvm_right"
	default:
		return fmt.Errorf("未知的布局位置: %q", side)
	}
	return s.SaveSettings(map[string]any{key: strings.TrimSpace(name)})
}

// SetDiscoverable 打开/关闭「可被发现」窗口（默认 30s）。
// 窗口内本机才广播自身并应答搜索——这是"被连接方"的操作。
func (s *Service) SetDiscoverable(on bool) (DiscoveryView, error) {
	st, err := s.core.SetDiscoverable(on)
	if err != nil {
		return discoveryView(st), err
	}
	s.EmitSnapshot()
	return discoveryView(st), nil
}

// StartScan 发起「搜索节点」（默认 30s 窗口）：只有开启过「可被发现」的节点会应答，
// 发现的节点进入设备坞，点「配对」即可完成后续配对。
func (s *Service) StartScan() (DiscoveryView, error) {
	st, err := s.core.ScanNow()
	if err != nil {
		return discoveryView(st), err
	}
	s.EmitSnapshot()
	return discoveryView(st), nil
}

// discoveryView 把发现层状态转成前端视图（时间戳供本地倒计时）。
func discoveryView(st discovery.Status) DiscoveryView {
	return DiscoveryView{
		Discoverable:  st.Discoverable,
		DiscoverUntil: formatUntil(st.DiscoverUntil),
		Scanning:      st.Scanning,
		ScanUntil:     formatUntil(st.ScanUntil),
		Found:         st.Found,
		Window:        int(st.Window / time.Second),
		PairedTargets: st.PairedTargets,
	}
}

// formatUntil 把窗口结束时刻格式化为 RFC3339（零值 → 空串，前端据此隐藏倒计时）。
func formatUntil(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}

// Pair 主动向指定节点发起配对（同步等待对端裁决）。
func (s *Service) Pair(id string) error {
	if strings.TrimSpace(id) == "" {
		return errors.New("缺少节点 id")
	}
	if err := s.core.PairWith(id); err != nil {
		return fmt.Errorf("配对失败: %w", err)
	}
	s.EmitSnapshot()
	return nil
}

// Unpair 解除与指定节点的配对。
func (s *Service) Unpair(id string) error {
	if strings.TrimSpace(id) == "" {
		return errors.New("缺少节点 id")
	}
	if err := s.core.Unpair(id); err != nil {
		return fmt.Errorf("解除配对失败: %w", err)
	}
	s.EmitSnapshot()
	return nil
}

// PendingPair 返回待裁决的配对请求；没有时返回 nil。
func (s *Service) PendingPair() *PendingPair {
	id, name, ok := s.core.PendingPair()
	if !ok {
		return nil
	}
	return &PendingPair{ID: id, Name: name}
}

// RespondPair 对配对请求做出裁决。
func (s *Service) RespondPair(accept bool) error {
	if err := s.core.RespondPair(accept); err != nil {
		return fmt.Errorf("处理配对请求失败: %w", err)
	}
	s.EmitSnapshot()
	return nil
}

// OpenPath 用资源管理器打开路径；selectInFolder 为 true 时高选中该文件。
func (s *Service) OpenPath(path string, selectInFolder bool) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return errors.New("路径为空")
	}
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("路径不存在: %s", path)
	}
	if err := panel.RevealInExplorer(path, selectInFolder); err != nil {
		return fmt.Errorf("打开失败: %w", err)
	}
	return nil
}

// OpenReceiveDir 在资源管理器中打开接收目录。
func (s *Service) OpenReceiveDir() error {
	s.mu.Lock()
	dir := s.cfg.ReceiveDir
	s.mu.Unlock()
	if dir == "" {
		return errors.New("接收目录未配置")
	}
	if _, err := os.Stat(dir); err != nil {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("创建接收目录失败: %w", err)
		}
	}
	if err := panel.RevealInExplorer(dir, false); err != nil {
		return fmt.Errorf("打开接收目录失败: %w", err)
	}
	return nil
}

// CopyText 把文本写回本机剪贴板（不触发二次广播）。
func (s *Service) CopyText(text string) error {
	if strings.TrimSpace(text) == "" {
		return errors.New("内容为空")
	}
	if err := s.core.CopyText(text); err != nil {
		return fmt.Errorf("写入剪贴板失败: %w", err)
	}
	return nil
}

// ImagePreview 返回接收目录内图片的 data URL（缩略图/灯箱用）。
// 安全边界与窗口 /api/file 一致：只允许接收目录内的常见图片扩展名。
func (s *Service) ImagePreview(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("路径为空")
	}
	ct, ok := imageContentType(path)
	if !ok {
		return "", errors.New("仅支持图片预览")
	}
	s.mu.Lock()
	root := s.cfg.ReceiveDir
	s.mu.Unlock()
	absRoot, err := filepath.Abs(root)
	if err != nil || absRoot == "" {
		return "", errors.New("接收目录不可用")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", errors.New("路径非法")
	}
	rel, err := filepath.Rel(absRoot, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("仅允许预览接收目录内的文件")
	}
	return readImagePreview(abs, ct)
}

// LocalImagePreview 返回本机任意图片路径的 data URL（发送端记录的缩略图/灯箱）。
// 与 ImagePreview 的差别是不限制在接收目录内：发送端记录指向用户自己的文件。
// 仍然只接受常见图片扩展名并限制大小，避免超大数据塞进 WebView。
func (s *Service) LocalImagePreview(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("路径为空")
	}
	ct, ok := imageContentType(path)
	if !ok {
		return "", errors.New("仅支持图片预览")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", errors.New("路径非法")
	}
	return readImagePreview(abs, ct)
}

// readImagePreview 读取图片并编码为 data URL（调用方已完成扩展名与目录校验）。
func readImagePreview(abs, ct string) (string, error) {
	fi, err := os.Stat(abs)
	if err != nil {
		return "", errors.New("文件不存在")
	}
	if fi.Size() > maxImagePreview {
		return "", fmt.Errorf("图片超过 %d MB，已跳过预览", maxImagePreview>>20)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return "", fmt.Errorf("读取图片失败: %w", err)
	}
	return "data:" + ct + ";base64," + base64Encode(data), nil
}

// UiReady 是前端加载完成后的回执：只写日志，用于确认 WebView/运行时就绪
// （双击启动没有控制台，这一行是排障时"前端到底加载了没有"的第一手证据）。
func (s *Service) UiReady(detail string) string {
	log.Printf("Wails 前端已加载：%s", detail)
	return appcore.Version
}
