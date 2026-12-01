// Package app 组装配置、发现、传输与监控，并提供命令行入口使用的辅助函数。
package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows/registry"

	"copywhere/internal/bytesize"
	"copywhere/internal/clip"
	"copywhere/internal/config"
	"copywhere/internal/diag"
	"copywhere/internal/discovery"
	"copywhere/internal/input"
	"copywhere/internal/kvm"
	"copywhere/internal/monitor"
	"copywhere/internal/record"
	"copywhere/internal/transport"
	"copywhere/internal/trust"
)

const pendingTTL = 60 * time.Second

// Options 控制 Run 的运行形态。
type Options struct {
	// GUI 为 true 时服务在后台运行，由调用方（Wails 桌面窗口）提供窗口与托盘；
	// 此时日志与事件写入 Sink（并可按 LogFile 落盘），不占用标准输出。
	GUI bool
	// Sink 非 nil 时接收结构化事件（internal/panel.Bus 实现），供桌面窗口实时展示。
	Sink EventSink
	// LogFile 非 nil 时日志额外落盘（GUI 无控制台时的排障依据）。
	// 与事件流同时写入，二者互不影响。
	LogFile io.Writer
}

// Progress 描述一次文件传输的实时进度（发送或接收）。
type Progress struct {
	Peer  string `json:"peer"`
	Name  string `json:"name"`
	Sent  int64  `json:"sent"`
	Total int64  `json:"total"`
	In    bool   `json:"in"` // true=接收方向
}

// EventSink 接收运行事件（日志行、文件记录、发送进度、配对请求）。
// 纯日志模式下为 nil；桌面窗口下由 internal/panel.Bus 实现。
type EventSink interface {
	Log(line string)
	AddFile(r record.File)
	Progress(p Progress)
	PairRequest(id, name string)
}

// sinkWriter 把 log 包的整行输出转成 Log 事件。
type sinkWriter struct {
	sink EventSink
	buf  []byte
}

func (w *sinkWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimRight(string(w.buf[:i]), "\r")
		w.buf = w.buf[i+1:]
		if line != "" {
			w.sink.Log(line)
		}
	}
	return len(p), nil
}

type pendingEntry struct {
	kind  string // "files" | "text" | "rich"
	paths []string
	text  string
	rich  *clip.Rich // kind=="rich"
	// peers 是本轮投递失败的节点指纹：补发只针对它们，已成功的节点不再重复收一份。
	peers   []string
	expires time.Time
}

// SendResult 是一次对端发送的结果。
type SendResult struct {
	ID   string // 对端节点指纹
	Peer string
	Name string
	Size int64
	OK   bool
	Msg  string
}

// App 是运行中的 copywhere 实例。
type App struct {
	cfg      *config.Config
	store    *discovery.Store
	selfID   string
	sink     EventSink
	trust    *trust.Store
	ownSeq   atomic.Uint32
	lastRecv atomic.Int64
	paused   atomic.Bool // 自动同步暂停开关（手动 send 不受影响）

	opts   Options
	ctx    context.Context
	cancel context.CancelFunc
	kvmSvc *kvm.Service // 当前 KVM 服务（窗口可热启停，未启用时为 nil）

	discMu sync.Mutex       // 保护 disc
	disc   *discovery.Agent // 发现服务（可被发现窗口 / 搜索节点 / 已配对保活）

	kvmMu     sync.Mutex         // 保护 kvmSvc / kvmCancel 的热启停
	kvmCancel context.CancelFunc // KVM 服务子 context（停用时取消以关闭监听）
	kvmPushMu sync.Mutex
	kvmPushes map[string]chan struct{} // 每个对端按提交顺序收到布局修改

	pendingMu sync.Mutex
	pending   []pendingEntry

	shellBatcher *pathBatcher // 右键菜单发送的合并器（见 shellsend.go）

	rejectedMu sync.Mutex
	rejected   map[string]bool // 因 token 不一致被暂停发送的节点（按指纹）

	pairMu  sync.Mutex
	pairReq *pairRequest // 待本机用户裁决的配对请求
}

// pairRequest 是一次待裁决的配对请求。
type pairRequest struct {
	offer   transport.PairOffer
	reply   chan transport.PairDecision // 缓冲 1，RespondPair 投递裁决
	expires time.Time
}

func newApp(cfg *config.Config) (*App, error) {
	return newAppWithID(cfg, nodeID())
}

// newAppWithID 以指定节点指纹构造 App；生产路径恒用 newApp（指纹取 MachineGuid），
// 传入自定义指纹只为让同进程内的多节点测试能区分彼此。
func newAppWithID(cfg *config.Config, id string) (*App, error) {
	store := discovery.NewStore(id)
	store.SetLocalSubnets(localSubnets())
	a := &App{cfg: cfg, store: store, selfID: id, rejected: map[string]bool{}}
	a.shellBatcher = newPathBatcher(shellBatchWindow, shellBatchMaxWait, a.shellSendFiles)
	store.SetRestartCallback(a.onPeerRestart)
	// 信任库与配置同目录（peers.json）；读取失败不阻断启动，仅退化为空库
	cfgPath := cfg.Path
	if cfgPath == "" {
		cfgPath = config.DefaultPath()
	}
	trPath := filepath.Join(filepath.Dir(cfgPath), "peers.json")
	tr, err := trust.Load(trPath)
	if err != nil {
		log.Printf("读取配对信任库失败（按空库处理）: %v", err)
		tr = trust.New(trPath)
	}
	a.trust = tr
	return a, nil
}

// onPeerRestart 同一指纹的节点重启（可能已修正 token）时解除暂停发送。
func (a *App) onPeerRestart(id, name string) {
	a.rejectedMu.Lock()
	defer a.rejectedMu.Unlock()
	if a.rejected[id] {
		delete(a.rejected, id)
		log.Printf("节点 %q 已重启，恢复向其发送", name)
	}
}

// markRejected 因鉴权被拒暂停向该节点发送；只提示一次。
func (a *App) markRejected(p discovery.Peer) {
	a.rejectedMu.Lock()
	defer a.rejectedMu.Unlock()
	if a.rejected[p.ID] {
		return
	}
	a.rejected[p.ID] = true
	if a.trust.Has(p.ID) {
		log.Printf("节点 %q 拒绝传输（配对可能已被对端解除），已暂停向其发送；可在窗口重新配对", p.Name)
	} else {
		log.Printf("节点 %q 拒绝传输（未配对且 token 不一致），已暂停向其发送；可在窗口配对", p.Name)
	}
}

func (a *App) isRejected(id string) bool {
	a.rejectedMu.Lock()
	defer a.rejectedMu.Unlock()
	return a.rejected[id]
}

// sendablePeers 返回本轮参与投递的在线节点：已配对（本机持有对端签发的令牌）
// 且未因 token 不一致被暂停。
//
// 未配对节点不参与任何消息投递：它们必然失败，而失败又会被判为"可重试"，
// 于是整包内容被反复重发给已经成功的节点（现场表现：复制一次，对端收到十几份
// 同一文件/文本）。未配对节点照旧留在节点表与节点坞里，供用户完成配对。
func (a *App) sendablePeers() []discovery.Peer {
	var out []discovery.Peer
	for _, p := range a.store.Alive(a.ttl()) {
		if a.isRejected(p.ID) {
			continue
		}
		if e, ok := a.trust.Get(p.ID); !ok || e.PeerToken == "" {
			continue
		}
		out = append(out, p)
	}
	return out
}

// deliveryPeers 返回本轮实际参与投递的节点。
// only 为空 = 全部可投递节点（正常发送）；非空 = 仅其中仍可投递的这些指纹
// （补发时只发上一轮失败的节点，避免已经成功的节点重复收一份）。
func (a *App) deliveryPeers(only []string) []discovery.Peer {
	all := a.sendablePeers()
	if len(only) == 0 {
		return all
	}
	want := make(map[string]bool, len(only))
	for _, id := range only {
		want[id] = true
	}
	out := make([]discovery.Peer, 0, len(only))
	for _, p := range all {
		if want[p.ID] {
			out = append(out, p)
		}
	}
	return out
}

// logNoSendableTargets 记录"有在线节点但都不可投递"的原因（无在线节点时静默：
// 那是正常状态，不该刷日志）。只在正常发送（非补发）路径调用。
func (a *App) logNoSendableTargets(what string) {
	if n := len(a.store.Alive(a.ttl())); n > 0 {
		log.Printf("跳过发送 %s：%d 个在线节点均未配对或鉴权被拒（可在窗口中配对）", what, n)
	}
}

// nodeID 是本机的稳定节点指纹：同一台机器重启后不变，
// 对端据此把机器的全部来源地址合并到同一节点，而不会误判为新节点。
var nodeID = sync.OnceValue(func() string {
	if guid := machineGUID(); guid != "" {
		return shortHash("guid:" + guid)
	}
	// 退回方案：主机名 + 网卡 MAC
	host, _ := os.Hostname()
	macs := ""
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		macs += ifc.HardwareAddr.String() + ","
	}
	return shortHash(fmt.Sprintf("host:%s|%s", host, macs))
})

// machineGUID 读取 Windows 安装时生成的 MachineGuid（重装系统才会变化）。
func machineGUID() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Cryptography`, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	v, _, err := k.GetStringValue("MachineGuid")
	if err != nil {
		return ""
	}
	return v
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:16]
}

// precheckPorts 在启动服务前预检端口占用，尽早失败并给出明确原因，
// 避免“传输/发现静默失效、只剩剪贴板监控”的半残状态。
func precheckPorts(cfg *config.Config) error {
	if ln, err := net.Listen("tcp4", fmt.Sprintf("0.0.0.0:%d", cfg.TransferPort)); err != nil {
		return portListenError("传输", "tcp", cfg.TransferPort, err)
	} else {
		ln.Close()
	}
	if c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: cfg.DiscoveryPort}); err != nil {
		return portListenError("发现", "udp", cfg.DiscoveryPort, err)
	} else {
		c.Close()
	}
	return nil
}

// portListenError 把监听失败翻译成用户能照着排查的报错。
//
// 只有"地址已被占用"才归因到"已有实例在运行"（并点名占用者）；其余原因原样
// 带出系统错误——把它们都说成"另一个 copywhere 在跑"会让用户白找一圈实例。
func portListenError(role, network string, port int, err error) error {
	if !isAddrInUse(err) {
		return fmt.Errorf("%s端口 %d/%s 监听失败: %w", role, port, network, err)
	}
	return &PortInUseError{
		Role:    role,
		Network: network,
		Port:    port,
		Owner:   portOwner(port, network == "udp"),
		Err:     err,
	}
}

// Run 启动完整服务：发现 + 传输 + 剪贴板监控，阻塞直到退出。
func Run(ctx context.Context, cfg *config.Config, opts Options) error {
	a, err := Start(ctx, cfg, opts)
	if err != nil {
		return err
	}
	return a.Wait()
}

// Start 启动完整服务并立即返回运行中的 App；调用方随后用 Wait 阻塞等待退出，
// 或直接通过返回的 App 操作（桌面窗口下由 wailsui 调用其导出方法）。
func Start(ctx context.Context, cfg *config.Config, opts Options) (*App, error) {
	if err := precheckPorts(cfg); err != nil {
		return nil, err
	}
	a, err := newApp(cfg)
	if err != nil {
		return nil, err
	}
	a.opts = opts
	// 注意：cancel 不能 defer 在 Start 里——Start 会立即返回，
	// 提前取消会让传输/发现全部秒退（表现为无法握手）。
	// 生命周期移交给 App，由 Wait 结束时释放。
	runCtx, cancel := context.WithCancel(ctx)
	a.cancel = cancel
	a.ctx = runCtx

	if opts.Sink != nil {
		a.sink = opts.Sink
		var w io.Writer = &sinkWriter{sink: a.sink}
		if opts.LogFile != nil {
			// 事件流在前（不会失败），文件在后：日志同时进窗口与磁盘。
			w = io.MultiWriter(w, opts.LogFile)
		}
		log.SetOutput(w) // 日志进入桌面窗口事件流（并落盘）
	} else {
		log.SetOutput(os.Stdout) // 纯日志模式
	}
	// 旧版本可能把同一节点同时保存在两侧。保留左邻，发现对端后补发旧右邻的撤销。
	if cfg.KVMLeft != "" && cfg.KVMLeft == cfg.KVMRight {
		duplicate := cfg.KVMRight
		cfg.KVMRight = ""
		if err := cfg.Save(a.cfgPath()); err != nil {
			log.Printf("保存修正后的跨屏布局失败: %v", err)
		}
		go a.syncLegacyKVMLayout(runCtx, duplicate)
	}

	go func() {
		if err := transport.Server(runCtx, cfg, transport.Handlers{
			OnFile: a.onFileReceived,
			OnText: a.onTextReceived,
			OnRich: a.onRichReceived,
			// 接收方向进度推给窗口（发送方向的进度由 progressWriter 上报）
			OnProgress: func(sender, name string, sent, total int64) {
				if a.sink != nil {
					a.sink.Progress(Progress{Peer: sender, Name: name, Sent: sent, Total: total, In: true})
				}
			},
			Authorize: a.authorize,
			OnPair:    a.onPairRequest,
			OnKVM:     a.onKVMSync,
		}); err != nil {
			log.Printf("传输服务异常退出: %v", err)
		}
	}()
	// 发现服务：平时不广播，只在窗口期（可被发现 / 搜索节点）发包；
	// 已配对节点靠 peers.json 里记住的地址单播保活，等价于蓝牙"已配对直接重连"。
	// 同步构造（绑定端口）后再起收发循环：窗口一打开点按钮就能发包/应答。
	if err := a.startDiscovery(runCtx); err != nil {
		log.Printf("节点发现启动失败: %v（已配对设备将无法保持在线，请检查端口占用）", err)
	}
	go a.endpointLoop(runCtx)
	go a.flushLoop(runCtx)
	// 运行时看门狗（借鉴 MWB 的诊断思路）：关键循环周期性心跳，
	// 超期未更新即转储全部 goroutine 堆栈到诊断环，窗口可通过 diag.Snap 读取。
	// 预算给得宽：monitor/flush 触发的是多节点同步 IO，正常也可能耗时数分钟。
	diag.StartWatchdog(runCtx, 10*time.Second, func(name string) time.Duration {
		switch name {
		case "discovery":
			// 发现循环的节拍 = max(窗口内广播间隔, 已配对保活间隔)：预算按最慢的节拍算，
			// 防止用户把间隔调大后每轮都误判卡死。
			beat := time.Duration(cfg.AnnounceSec) * time.Second
			if k := cfg.KeepaliveInterval(); k > beat {
				beat = k
			}
			if b := 3 * beat; b > 20*time.Second {
				return b
			}
			return 20 * time.Second
		case "monitor":
			return 5 * time.Minute
		case "flush":
			// 重试队列可能在同步大文件（4GB 按 256KB/s 预算即数小时），
			// 进度写会持续续心跳；预算只是不信任"写循环本身卡死"的兜底。
			return 30 * time.Minute
		default:
			return time.Minute
		}
	})

	printBanner(cfg)
	// 输入钩子进程级安装一次（代价极小）；回调经门禁转发给当前 KVM 服务，
	// 未启用（或热停用）时为空操作——这是跨屏开关即时生效的基础。
	if err := input.Start(input.Callbacks{
		OnMouseMove: func(dx, dy int) {
			if s := a.currentKVM(); s != nil {
				s.OnMouseMove(dx, dy)
			}
		},
		OnMouseButton: func(down bool, button int, x, y int) {
			if s := a.currentKVM(); s != nil {
				s.OnMouseButton(down, button, x, y)
			}
		},
		OnWheel: func(delta int32, horizontal bool) {
			if s := a.currentKVM(); s != nil {
				s.OnWheel(delta, horizontal)
			}
		},
		OnKey: func(vk, scan uint32, down, ext bool) {
			if s := a.currentKVM(); s != nil {
				s.OnKey(vk, scan, down, ext)
			}
		},
		OnLocalActivity: func() {
			if s := a.currentKVM(); s != nil {
				s.OnLocalActivity()
			}
		},
	}); err != nil {
		log.Printf("输入钩子启动失败: %v", err)
	}
	input.SetTouchpadGestures(cfg.KVMTouchpadOn())
	input.SetTouchpadSpeed(cfg.KVMTouchpadSpeedPct())
	if cfg.KVMOn() {
		a.startKVM()
	}
	if opts.GUI {
		go monitor.Run(runCtx, monitor.Guard{OwnSeq: &a.ownSeq, LastReceivedAt: &a.lastRecv, Paused: &a.paused},
			func() int64 { return cfg.Threshold() }, func() bool { return cfg.TextSync }, a)
	}
	return a, nil
}

// Wait 阻塞直到服务退出（ctx 结束 / 桌面窗口关闭到托盘后的退出）。
// 无论从哪条路径返回，都会释放 Start 建立的子 context。
func (a *App) Wait() error {
	defer a.cancel()
	if a.opts.GUI {
		// 桌面窗口模式：监控已在后台运行，等待 ctx（托盘退出 / Ctrl+C）
		<-a.ctx.Done()
		return nil
	}
	monitor.Run(a.ctx, monitor.Guard{OwnSeq: &a.ownSeq, LastReceivedAt: &a.lastRecv, Paused: &a.paused},
		func() int64 { return a.cfg.Threshold() }, func() bool { return a.cfg.TextSync }, a)
	return nil
}

// ---------- GUI 窗口接口 ----------

// Peers 返回当前在线节点快照。
func (a *App) Peers() []discovery.Peer { return a.store.Alive(a.ttl()) }

// ---------- 设备发现（蓝牙式：窗口期广播 + 搜索 + 已配对保活） ----------

// startDiscovery 构造并启动发现服务；ctx 结束时收发一并停止。
//
// 与旧版"永久 2 秒广播"的区别：平时完全安静，只有窗口期（可被发现 / 搜索节点）
// 才发包，已配对节点改为按 peers.json 里记住的地址单播保活。这样同网段的其他
// copywhere（以及旁路抓包的工具）不会被持续的广播打扰，也不会互相"打架"。
func (a *App) startDiscovery(ctx context.Context) error {
	agent, err := discovery.New(discovery.Options{
		UDPPort:   a.cfg.DiscoveryPort,
		TCPPort:   a.cfg.TransferPort,
		SelfID:    a.selfID,
		Interval:  time.Duration(a.cfg.AnnounceSec) * time.Second,
		Keepalive: a.cfg.KeepaliveInterval(),
		Window:    a.cfg.DiscoverWindow(),
		// 节点名每次发包时取当前值：窗口改名后下一个包（公告/保活）即生效
		Name:  func() string { return a.cfg.NodeName },
		Store: a.store,
		// caps 公告本机能力：对端据此决定是否发送 rich 富文本
		Caps:     []string{discovery.CapRich},
		Paired:   a.pairedTargets,
		IsPaired: func(id string) bool { return a.trust.Has(id) },
	})
	if err != nil {
		return err
	}
	a.discMu.Lock()
	a.disc = agent
	a.discMu.Unlock()

	go func() {
		if err := agent.Run(ctx); err != nil {
			// Run 只在重试仍失败时返回错误：此时必须让上层知道发现服务已不可用，
			// 否则界面会一直"操作成功"却收不到任何包。
			log.Printf("节点发现异常退出: %v（请重启 copywhere 或检查防火墙/端口）", err)
			a.discMu.Lock()
			if a.disc == agent {
				a.disc = nil
			}
			a.discMu.Unlock()
		}
	}()

	// 旧版本（≤v0.6.x）的配对记录里没有对端地址：双方都不再广播后无从重连，
	// 这时代替用户自动开一次发现窗口（双方都会这么做，最迟一个窗口后即补齐地址）。
	if n := a.missingEndpoints(); n > 0 {
		w := a.cfg.DiscoverWindow()
		log.Printf("有 %d 个已配对设备缺少连接地址（旧版本配对记录），临时开启 %s 发现窗口用于恢复连接；"+
			"若窗口结束仍未补齐，请双方各点一次「可被发现 / 搜索节点」", n, w)
		agent.SetDiscoverable(true, w)
	}
	return nil
}

// agent 返回运行中的发现服务（未启动时 nil）。
func (a *App) agent() *discovery.Agent {
	a.discMu.Lock()
	defer a.discMu.Unlock()
	return a.disc
}

// SetDiscoverable 打开/关闭「可被发现」窗口：窗口内本机才广播自身、才应答搜索。
// 这就是"被连接方点击可被发现"的入口（默认 30s，见 discovery_window_sec）。
func (a *App) SetDiscoverable(on bool) (discovery.Status, error) {
	ag := a.agent()
	if ag == nil {
		return discovery.Status{}, errors.New("发现服务不可用（发现端口被占用或服务已退出）")
	}
	return ag.SetDiscoverable(on, a.cfg.DiscoverWindow()), nil
}

// ScanNow 发起一次「搜索节点」：窗口内周期性发出询问，只有点击过「可被发现」
// 的节点会应答；发现结果进入节点表（含 2 分钟保留期），可直接点「配对」。
func (a *App) ScanNow() (discovery.Status, error) {
	ag := a.agent()
	if ag == nil {
		return discovery.Status{}, errors.New("发现服务不可用（发现端口被占用或服务已退出）")
	}
	return ag.Scan(a.cfg.DiscoverWindow()), nil
}

// DiscoveryStatus 返回发现窗口状态（窗口剩余、本次搜索发现数）。
func (a *App) DiscoveryStatus() discovery.Status {
	if ag := a.agent(); ag != nil {
		return ag.Status()
	}
	// 服务未起时也要给出"有多少已配对设备在等保活"，否则界面会误显示 0 台。
	return discovery.Status{
		Window:        a.cfg.DiscoverWindow(),
		PairedTargets: len(targetsFromTrust(a.trust)),
	}
}

// pairedTargets 返回已配对节点记住的地址（单播保活目标）。
func (a *App) pairedTargets() []discovery.Target {
	return targetsFromTrust(a.trust)
}

// targetsFromTrust 把配对记录转成发现层的保活目标；没有地址的记录跳过
// （旧版本配对记录，等发现窗口补齐）。
func targetsFromTrust(tr *trust.Store) []discovery.Target {
	list := tr.List()
	out := make([]discovery.Target, 0, len(list))
	for _, e := range list {
		if len(e.IPs) == 0 {
			continue
		}
		out = append(out, discovery.Target{IPs: e.IPs})
	}
	return out
}

// missingEndpoints 返回缺少连接地址的已配对节点数（旧版本配对记录）。
func (a *App) missingEndpoints() int {
	n := 0
	for _, e := range a.trust.List() {
		if len(e.IPs) == 0 {
			n++
		}
	}
	return n
}

// endpointLoop 周期性把节点表里学到的最新地址写回 peers.json：
// 对端换了 IP（DHCP / 换网）后，下次启动仍能直接单播保活，不必重新发现。
func (a *App) endpointLoop(ctx context.Context) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.syncPeerEndpoints()
		}
	}
}

// syncPeerEndpoints 同步全部已配对节点的连接地址（无变化时不写盘）。
func (a *App) syncPeerEndpoints() {
	for _, p := range a.store.Alive(a.ttl()) {
		if !a.trust.Has(p.ID) || len(p.IPs) == 0 {
			continue
		}
		changed, err := a.trust.UpdateEndpoint(p.ID, p.IPs, p.TCPPort)
		if err != nil {
			log.Printf("记录节点 %q 的连接地址失败: %v", p.Name, err)
			continue
		}
		if changed {
			log.Printf("已记住节点 %q 的连接地址 %s:%d（已配对设备之后无需再进发现窗口）",
				p.Name, p.Primary(), p.TCPPort)
		}
	}
}

// persistEndpoint 立刻把某个已配对节点的当前地址写入 peers.json（配对成功时调用）。
func (a *App) persistEndpoint(id string) {
	for _, p := range a.store.Alive(a.ttl()) {
		if p.ID != id || len(p.IPs) == 0 {
			continue
		}
		changed, err := a.trust.UpdateEndpoint(p.ID, p.IPs, p.TCPPort)
		if err != nil {
			log.Printf("记录节点 %q 的连接地址失败: %v", p.Name, err)
			return
		}
		if changed {
			log.Printf("已记住节点 %q 的连接地址 %s:%d（之后无需再进发现窗口）",
				p.Name, p.Primary(), p.TCPPort)
		}
		return
	}
}

// SelfName 返回本机节点显示名。
func (a *App) SelfName() string { return a.cfg.NodeName }

// WatchMode 返回剪贴板监听方式（"listener"/"viewer"/"none"），供窗口诊断展示。
func (a *App) WatchMode() string { return clip.WatchMode() }

// SelfIP 返回本机展示用的首选地址。
func (a *App) SelfIP() string { return selfIP() }

// SetPaused 暂停/恢复自动同步；手动发送不受影响。
func (a *App) SetPaused(p bool) {
	if a.paused.Swap(p) == p {
		return
	}
	if p {
		log.Printf("自动同步已暂停（手动发送不受影响）")
	} else {
		log.Printf("自动同步已恢复")
	}
}

// IsPaused 返回自动同步是否处于暂停状态。
func (a *App) IsPaused() bool { return a.paused.Load() }

// ---------- KVM 热启停（跨屏开关即时生效，无需重启） ----------

// currentKVM 返回当前 KVM 服务（未启用时为 nil）；输入钩子线程经此门禁转发。
func (a *App) currentKVM() *kvm.Service {
	a.kvmMu.Lock()
	defer a.kvmMu.Unlock()
	return a.kvmSvc
}

// parentOrBackground 返回 KVM 子 context 的父 context；App 未经过 Start
// 构造（如单测）时 ctx 为 nil，退化为 Background。
func (a *App) parentOrBackground() context.Context {
	if a.ctx == nil {
		return context.Background()
	}
	return a.ctx
}

// SetKVMEnabled 热启用/停用跨屏：监听与活动会话即时启停，无需重启。
// 配置落盘由 panel.ApplyConfig 负责，这里只管运行态。
func (a *App) SetKVMEnabled(on bool) {
	if on {
		a.startKVM()
	} else {
		a.stopKVM()
	}
}

// SetTouchpadSpeed 热更新触控板滚动输出倍率（实验性，即时生效）。
func (a *App) SetTouchpadSpeed(pct int) {
	input.SetTouchpadSpeed(pct)
	log.Printf("触控板滚动速度已设为 %d%%（100=基准）", pct)
}

// SetTouchpadGestures 热启用/停用触控板手势识别（实验性）。
// 见 docs/touchpad-gesture-rawinput-plan.md：影子监听方案，仅 KVM 主控
// 接管期间把识别出的双指滚动转发给副机，本机窗口仍会滚动。
func (a *App) SetTouchpadGestures(on bool) {
	input.SetTouchpadGestures(on)
	if on {
		log.Printf("触控板手势识别已启用（实验性）：接管期间双指滚动将转发给副机，本机窗口仍会滚动")
	} else {
		log.Printf("触控板手势识别已停用")
	}
}

// startKVM 创建并启动 KVM 服务（幂等：已在运行时不重复启动）。
func (a *App) startKVM() {
	a.kvmMu.Lock()
	defer a.kvmMu.Unlock()
	if a.kvmSvc != nil {
		return
	}
	cfg := a.cfg
	svc := kvm.NewService(
		kvm.Config{
			Port:         cfg.KVMPort,
			Left:         cfg.KVMLeft,
			Right:        cfg.KVMRight,
			EntryMonitor: cfg.KVMEntryMonitorIdx(),
			SelfID:       a.selfID,
			MoveInterval: cfg.KVMMoveInterval(),
			ReflowStep:   cfg.KVMReflowStep(),
			SpeedPercent: cfg.KVMSpeedFactor(),
			EdgeDeadZone: cfg.KVMEdgeDeadZone(),
			TokenForPeer: func(id string) (string, bool) {
				e, ok := a.trust.Get(id)
				return e.PeerToken, ok && e.PeerToken != ""
			},
			PairTokenFor: func(id string) (string, bool) {
				e, ok := a.trust.Get(id)
				return e.PairToken, ok && e.PairToken != ""
			},
		},
		cfg.NodeName, a.store, a.ttl(), input.DefaultInjector{})
	ctx, cancel := context.WithCancel(a.parentOrBackground())
	if err := svc.Start(ctx); err != nil {
		cancel()
		// 端口被占是"鼠标移不进来"最常见的原因，顺手把占用者写进日志。
		if owner := portOwner(cfg.KVMPort, false); owner != "" {
			log.Printf("KVM 服务启动失败: %v（端口 %d 被 %s 占用，别的机器鼠标将无法移入）", err, cfg.KVMPort, owner)
		} else {
			log.Printf("KVM 服务启动失败: %v（别的机器鼠标将无法移入）", err)
		}
		return
	}
	a.kvmSvc = svc
	a.kvmCancel = cancel
	log.Printf("KVM 跨屏已启用：左邻 %q，右邻 %q，端口 %d/tcp（Ctrl+Alt+Shift+X 紧急退出）",
		cfg.KVMLeft, cfg.KVMRight, cfg.KVMPort)
}

// stopKVM 停用 KVM：关闭被控端监听并结束活动会话（幂等）。
func (a *App) stopKVM() {
	a.kvmMu.Lock()
	if a.kvmSvc == nil {
		a.kvmMu.Unlock()
		return
	}
	svc, cancel := a.kvmSvc, a.kvmCancel
	a.kvmSvc, a.kvmCancel = nil, nil
	a.kvmMu.Unlock()
	cancel()   // 关闭被控端监听等
	svc.Stop() // 结束活动会话（内部自行取服务锁，须在 a.kvmMu 外调用）
	// 兜底复位输入抑制：Svc.Stop 已对快照到的主控会话复位，但若停用
	// 瞬间恰有在途切换（拨号/握手窗口），suppress 可能在 Stop 快照之后
	// 才被僵尸会话置位——这里无条件复位，确保本机输入绝不被吞。
	input.SetSuppress(false)
	log.Printf("KVM 跨屏已停用")
}

// RejectedWith 返回节点是否因鉴权被拒处于暂停发送状态。
func (a *App) RejectedWith(id string) bool {
	a.rejectedMu.Lock()
	defer a.rejectedMu.Unlock()
	return a.rejected[id]
}

// ---------- 配对 ----------

const pairPendingTTL = 150 * time.Second

// PairedWith 返回节点是否已与本机配对。
func (a *App) PairedWith(id string) bool { return a.trust.Has(id) }

// PairedList 返回全部配对记录。
func (a *App) PairedList() []trust.Paired { return a.trust.List() }

// Unpair 解除与指定节点的配对：删除独立令牌，双方此后均无法再以原令牌传输。
func (a *App) Unpair(id string) error {
	e, ok := a.trust.Get(id)
	if !ok {
		return fmt.Errorf("该节点未配对")
	}
	if err := a.trust.Remove(id); err != nil {
		return err
	}
	a.rejectedMu.Lock()
	delete(a.rejected, id)
	a.rejectedMu.Unlock()
	log.Printf("已解除与节点 %q 的配对", e.Name)
	return nil
}

// PairWith 主动向指定节点发起配对：发送本机身份与为本机新签发的配对令牌，
// 对端接受后沿同一连接返回对端签发的令牌，双方各存一条记录。
func (a *App) PairWith(id string) error {
	var peer discovery.Peer
	found := false
	for _, p := range a.store.Alive(a.ttl()) {
		if p.ID == id {
			peer, found = p, true
			break
		}
	}
	if !found {
		return fmt.Errorf("节点不在线或未发现（配对前需双方运行 copywhere）")
	}
	if id == a.selfID {
		return fmt.Errorf("不能与本机配对")
	}
	// 为对端新签发一枚配对令牌（不复用、不改动 config token）
	issueToken, err := config.RandomHex(16)
	if err != nil {
		return fmt.Errorf("生成配对令牌失败: %w", err)
	}
	offer, _ := json.Marshal(transport.PairOffer{
		ID: a.selfID, Name: a.cfg.NodeName, Token: issueToken, TCPPort: a.cfg.TransferPort,
	})
	data := offer
	var lastErr error
	payload := func(w io.Writer) error { _, err := w.Write(data); return err }
	for _, ip := range peer.IPs {
		hdr := transport.Header{
			V: 1, Type: "pair", Name: a.cfg.NodeName, Sender: a.cfg.NodeName,
			SenderID: a.selfID, Size: int64(len(data)),
		}
		log.Printf("向节点 %q @ %s 发起配对请求", peer.Name, ip)
		resp, err := transport.Send(ip, peer.TCPPort, hdr, payload, 3*time.Minute+15*time.Second)
		if err == nil && resp.OK {
			if err := a.trust.Add(id, resp.PeerName, issueToken, resp.Token); err != nil {
				return fmt.Errorf("保存配对记录失败: %w", err)
			}
			// 已配对：撤掉"主动发现"的保留期，之后严格按 TTL 判在线/离线
			a.store.ClearHold(id)
			// 记住对端地址：之后双方靠单播保活维持在线，不必再进发现窗口
			if _, err := a.trust.UpdateEndpoint(id, peer.IPs, peer.TCPPort); err != nil {
				log.Printf("记录节点 %q 的连接地址失败: %v", peer.Name, err)
			}
			a.rejectedMu.Lock()
			delete(a.rejected, id)
			a.rejectedMu.Unlock()
			log.Printf("与节点 %q 配对成功（指纹 %s…）", resp.PeerName, shortHash(id))
			return nil
		}
		if err == nil && !resp.OK {
			lastErr = fmt.Errorf("对方拒绝了配对")
			break
		}
		if strings.Contains(err.Error(), "pair rejected") {
			lastErr = fmt.Errorf("对方拒绝了配对")
			break
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("节点没有可用地址")
	}
	return fmt.Errorf("与节点 %q 配对失败: %w", peer.Name, lastErr)
}

// onPairRequest 是传输层的配对回调：登记待裁决请求并通知窗口，
// 然后阻塞等待本机用户在窗口中接受/拒绝（或超时自动拒绝）。
// remoteIP 是发起方来源地址：记进节点表，配对成功后才能单播保活直连。
func (a *App) onPairRequest(offer transport.PairOffer, remoteIP string) transport.PairDecision {
	if offer.ID == "" || offer.ID == a.selfID || offer.Token == "" {
		return transport.PairDecision{Accepted: false}
	}
	if remoteIP != "" {
		// 记进节点表：本机用户能看到"谁在请求配对"，接受后还能直接单播保活。
		// 已配对的老朋友不加保留期（严格按 TTL 判在线）。
		hold := discovery.FoundHold
		if a.trust.Has(offer.ID) {
			hold = 0
		}
		a.store.UpsertFound(offer.ID, offer.Name, remoteIP, offer.TCPPort, "", nil, hold)
	}
	ch := make(chan transport.PairDecision, 1)
	req := &pairRequest{offer: offer, reply: ch, expires: time.Now().Add(pairPendingTTL)}

	a.pairMu.Lock()
	if a.pairReq != nil { // 已有待裁决请求：让旧的立即失效，只保留最新
		a.pairReq.reply <- transport.PairDecision{Accepted: false}
	}
	a.pairReq = req
	a.pairMu.Unlock()

	log.Printf("节点 %q（指纹 %s…）请求配对，等待本机确认（%s 内有效）",
		offer.Name, shortHash(offer.ID), pairPendingTTL)
	if a.sink != nil {
		a.sink.PairRequest(offer.ID, offer.Name)
	}

	select {
	case d := <-ch:
		return d
	case <-time.After(pairPendingTTL + 5*time.Second):
		a.pairMu.Lock()
		if a.pairReq == req {
			a.pairReq = nil
		}
		a.pairMu.Unlock()
		return transport.PairDecision{Accepted: false}
	}
}

// RespondPair 裁决当前待处理的配对请求。
// 接受时为本机新签发一枚配对令牌，连同发起方出示的令牌一起入库。
func (a *App) RespondPair(accept bool) error {
	a.pairMu.Lock()
	req := a.pairReq
	a.pairReq = nil
	a.pairMu.Unlock()
	if req == nil || time.Now().After(req.expires) {
		return fmt.Errorf("没有待处理的配对请求")
	}
	if !accept {
		req.reply <- transport.PairDecision{Accepted: false}
		return nil
	}
	issueToken, err := config.RandomHex(16)
	if err != nil {
		req.reply <- transport.PairDecision{Accepted: false}
		return fmt.Errorf("生成配对令牌失败: %w", err)
	}
	// 入库：PairToken = 本机新签发给发起方的令牌（其后续发送须携带）；
	// PeerToken = 发起方出示的令牌（本机后续向其发送时携带）
	if err := a.trust.Add(req.offer.ID, req.offer.Name, issueToken, req.offer.Token); err != nil {
		req.reply <- transport.PairDecision{Accepted: false}
		return fmt.Errorf("保存配对记录失败: %w", err)
	}
	req.reply <- transport.PairDecision{
		Accepted: true, Token: issueToken, ID: a.selfID, Name: a.cfg.NodeName,
	}
	// 已配对：撤掉"主动发现"的保留期，并记住发起方地址
	// （本机作为被连接方，之后靠单播保活与对端保持在线）
	a.store.ClearHold(req.offer.ID)
	a.persistEndpoint(req.offer.ID)
	return nil
}

// PendingPair 返回当前待裁决的配对请求（窗口刷新/重开时恢复弹窗用）。
func (a *App) PendingPair() (id, name string, ok bool) {
	a.pairMu.Lock()
	defer a.pairMu.Unlock()
	if a.pairReq == nil || time.Now().After(a.pairReq.expires) {
		return "", "", false
	}
	return a.pairReq.offer.ID, a.pairReq.offer.Name, true
}

// ---------- KVM 布局同步 ----------

// SyncKVM 把当前布局落地并推送：本机 KVM 服务热更新邻居；
// 同时告知每个在线且已配对的邻居"把我放到你的另一侧"，实现多机自动同步。
// （A 是 B 的左邻 ⟺ B 是 A 的右邻，两端只需在一端配置。）
// 无旧布局可对照（仅推送当前设置）；窗口保存布局请用 SyncKVMFrom，
// 以便邻居被取消或换人时同步通知旧邻居解除。
func (a *App) SyncKVM() {
	a.cfg.LayoutMu.Lock()
	defer a.cfg.LayoutMu.Unlock()
	a.SyncKVMFrom(a.cfg.KVMLeft, a.cfg.KVMRight)
}

// SyncKVMFrom 与 SyncKVM 类似，但携带改动前的左右邻居：
// 某侧被取消（清空）或换成其他节点时，向旧邻居推送"把我从你那边移除"，
// 保证取消/换人的信息与设置一样能同步到对端，避免对端残留过期邻居。
func (a *App) SyncKVMFrom(oldLeft, oldRight string) {
	if svc := a.currentKVM(); svc != nil {
		svc.UpdateNeighbors(a.cfg.KVMLeft, a.cfg.KVMRight)
		svc.UpdateTunables(a.cfg.KVMMoveInterval(), a.cfg.KVMReflowStep(), a.cfg.KVMSpeedFactor())
		svc.SetEdgeDeadZone(a.cfg.KVMEdgeDeadZone())
	}
	// 旧左邻不再是我的左邻 → 我不再是它的右邻；右邻同理
	if oldLeft != "" && oldLeft != a.cfg.KVMLeft {
		a.pushKVM(oldLeft, "right", true)
	}
	if oldRight != "" && oldRight != a.cfg.KVMRight {
		a.pushKVM(oldRight, "left", true)
	}
	a.pushKVM(a.cfg.KVMLeft, "right", false)
	a.pushKVM(a.cfg.KVMRight, "left", false)
}

func (a *App) syncLegacyKVMLayout(ctx context.Context, neighbor string) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.cfg.LayoutMu.Lock()
			done := a.cfg.KVMLeft != neighbor || a.cfg.KVMRight == neighbor
			if !done {
				for _, p := range a.store.Alive(a.ttl()) {
					if p.Name == neighbor && a.trust.Has(p.ID) {
						a.pushKVM(neighbor, "left", true)
						a.pushKVM(neighbor, "right", false)
						done = true
						break
					}
				}
			}
			a.cfg.LayoutMu.Unlock()
			if done {
				return
			}
		}
	}
}

// pushKVM 把布局信息推送给名为 neighbor 的节点（在线且已配对时）：
// clear=false 告知"把我放到你的 remoteSide 侧"，
// clear=true 告知"把我从你的 remoteSide 侧移除"（取消配置的同步）。
func (a *App) pushKVM(neighbor, remoteSide string, clear bool) {
	if neighbor == "" {
		return
	}
	for _, p := range a.store.Alive(a.ttl()) {
		if p.Name != neighbor {
			continue
		}
		if !a.trust.Has(p.ID) {
			log.Printf("KVM 布局同步跳过 %q：尚未配对（同步依赖配对通道）", p.Name)
			return
		}
		payload, err := json.Marshal(transport.KVMSync{
			PeerID: a.selfID, PeerName: a.cfg.NodeName, Side: remoteSide, Clear: clear,
		})
		if err != nil {
			return
		}
		hdr := transport.Header{
			V: 1, Type: "kvm", Name: "kvm-sync", Sender: a.cfg.NodeName,
			Size: int64(len(payload)),
		}
		a.kvmPushMu.Lock()
		if a.kvmPushes == nil {
			a.kvmPushes = make(map[string]chan struct{})
		}
		previous := a.kvmPushes[p.ID]
		done := make(chan struct{})
		a.kvmPushes[p.ID] = done
		a.kvmPushMu.Unlock()
		go func() {
			defer func() {
				a.kvmPushMu.Lock()
				if a.kvmPushes[p.ID] == done {
					delete(a.kvmPushes, p.ID)
				}
				close(done)
				a.kvmPushMu.Unlock()
			}()
			if previous != nil {
				<-previous
			}
			makePayload := func() (func(io.Writer) error, error) {
				return func(w io.Writer) error { _, err := w.Write(payload); return err }, nil
			}
			if _, err := a.sendToPeer(p, hdr, makePayload, 15*time.Second); err != nil {
				log.Printf("KVM 布局同步到 %q 失败: %v", p.Name, err)
			} else if clear {
				log.Printf("KVM 布局已同步到 %q（已通知其移除本机%s邻）", p.Name,
					map[string]string{"left": "左", "right": "右"}[remoteSide])
			} else {
				log.Printf("KVM 布局已同步到 %q（本机为其%s邻）", p.Name,
					map[string]string{"left": "右", "right": "左"}[remoteSide])
			}
		}()
		return
	}
	log.Printf("KVM 布局同步跳过 %q：当前不在线（对端上线后在窗口重新保存布局即可同步）", neighbor)
}

// onKVMSync 处理邻居推来的布局同步：把对方登记为指定侧邻居（或按 Clear
// 标记把对方从该侧移除），落盘并热更新本机 KVM 服务（无需重启）。
func (a *App) onKVMSync(kv transport.KVMSync) error {
	if kv.Side != "left" && kv.Side != "right" {
		return fmt.Errorf("无效的侧别 %q", kv.Side)
	}
	if kv.PeerID == a.selfID {
		return fmt.Errorf("不能与本机配对布局")
	}
	if kv.PeerName == "" {
		return fmt.Errorf("布局同步缺少节点名")
	}
	a.cfg.LayoutMu.Lock()
	defer a.cfg.LayoutMu.Unlock()
	oldLeft, oldRight := a.cfg.KVMLeft, a.cfg.KVMRight
	dst, other, sideName := &a.cfg.KVMLeft, &a.cfg.KVMRight, "左"
	if kv.Side == "right" {
		dst, other, sideName = &a.cfg.KVMRight, &a.cfg.KVMLeft, "右"
	}
	if kv.Clear {
		// 对端取消配置：仅当该侧当前确实是对端时才清除，
		// 迟到的取消消息不会覆盖本机较新的布局。
		// 注意守卫按节点名比对（邻居配置即以名存储）：节点名可改、
		// 理论上可重名，身份严格性受此既有设计限制。
		if *dst != kv.PeerName {
			log.Printf("布局同步：忽略 %q 的取消请求（本机%s邻已不是该节点）", kv.PeerName, sideName)
			return nil
		}
		*dst = ""
		if err := a.cfg.Save(a.cfgPath()); err != nil {
			*dst = kv.PeerName
			return fmt.Errorf("保存配置失败: %w", err)
		}
		if svc := a.currentKVM(); svc != nil {
			svc.UpdateNeighbors(a.cfg.KVMLeft, a.cfg.KVMRight)
		}
		log.Printf("布局同步：已移除本机%s邻 %q 并即时生效", sideName, kv.PeerName)
		return nil
	}
	*dst = kv.PeerName
	if *other == kv.PeerName {
		*other = ""
	}
	if err := a.cfg.Save(a.cfgPath()); err != nil {
		a.cfg.KVMLeft, a.cfg.KVMRight = oldLeft, oldRight
		return fmt.Errorf("保存配置失败: %w", err)
	}
	if svc := a.currentKVM(); svc != nil {
		svc.UpdateNeighbors(a.cfg.KVMLeft, a.cfg.KVMRight)
	}
	if kv.Side == "left" && oldLeft != kv.PeerName {
		a.pushKVM(oldLeft, "right", true)
	}
	if kv.Side == "right" && oldRight != kv.PeerName {
		a.pushKVM(oldRight, "left", true)
	}
	log.Printf("布局同步：已将节点 %q 设为本机%s邻并即时生效", kv.PeerName, sideName)
	return nil
}

// cfgPath 返回配置文件路径（cfg.Path 由 Load 填充，测试或手工构造时兜底默认路径）。
func (a *App) cfgPath() string {
	if a.cfg.Path != "" {
		return a.cfg.Path
	}
	return config.DefaultPath()
}

// addFile 把文件记录投递到桌面窗口事件流。
func (a *App) addFile(r record.File) {
	if a.sink != nil {
		a.sink.AddFile(r)
	}
}

// ---------- 接收回调 ----------

func (a *App) onFileReceived(sender, path string, dup bool, bundle bool) {
	a.lastRecv.Store(time.Now().UnixNano())

	// 发送端因多文件/目录自动打包的合成 zip：解包到本次接收子目录，
	// 剪贴板回贴解包后的内容（单个目录或多个文件）。用户亲手发送的 zip
	//（bundle=false）原样保留，不误解包。
	targets := []string{path} // 写回剪贴板的路径列表（默认为文件本身）
	unpacked := false
	if bundle && strings.EqualFold(filepath.Ext(path), ".zip") {
		tops, err := unpackZip(path)
		if err != nil {
			log.Printf("自动解包失败（保留原 zip）: %v", err)
		} else {
			targets = tops
			unpacked = true
			log.Printf("已自动解包为 %d 项内容", len(tops))
			// 后续日志/统计/记录全部指向解出的内容而非已删除的 zip：
			// 单个顶层目标（文件夹包）用目标本身，多目标指向接收子目录
			path = bundleRecordPath(tops)
		}
	}

	if a.cfg.AutoPaste {
		if err := clip.SetFiles(targets); err != nil {
			log.Printf("写入剪贴板失败: %v", err)
		} else {
			a.ownSeq.Store(clip.Seq())
		}
	}
	note := ""
	if unpacked {
		note = "（已自动解包）"
	} else if dup {
		note = "（已存在相同内容）"
	}
	log.Printf("已接收文件 %s（来自 %s）%s，可直接 Ctrl+V", path, sender, note)
	if a.sink != nil {
		size := int64(0)
		if fi, err := os.Stat(path); err == nil {
			size = fi.Size()
		}
		status := "已接收"
		if unpacked {
			status = "已接收（已解包）"
		} else if dup {
			status = "重复内容"
		}
		recordName := filepath.Base(path)
		if unpacked && len(targets) > 1 {
			recordName += fmt.Sprintf("（%d 项）", len(targets))
		}
		a.addFile(record.File{
			Time: time.Now(), In: true, Peer: sender,
			Name: recordName, Size: size, Status: status, Detail: path, Path: path,
		})
	}
}

// bundleRecordPath 返回解包后记录应指向的路径：
// 单个顶层目标（文件夹包）即目标本身；多个目标则指向本次接收的子目录，
// 便于一键定位全部内容。
func bundleRecordPath(targets []string) string {
	if len(targets) == 1 {
		return targets[0]
	}
	if len(targets) == 0 {
		return ""
	}
	return filepath.Dir(targets[0])
}

func (a *App) onTextReceived(sender, text string) {
	a.applyReceivedText(sender, text, clip.Rich{Text: text})
}

// onRichReceived 收到带格式文本：把 HTML/RTF 与纯文本一并写回本机剪贴板，
// 目标应用（Word/浏览器等）粘贴时自行挑选最丰富的格式（借鉴 MWB 的富文本同步）。
func (a *App) onRichReceived(sender string, p transport.RichPayload) {
	a.applyReceivedText(sender, p.Text, clip.Rich{Text: p.Text, HTML: p.HTML, RTF: p.RTF})
}

// applyReceivedText 是 text/rich 两条接收路径的共同落地：写回剪贴板 + 记录。
func (a *App) applyReceivedText(sender, text string, rich clip.Rich) {
	a.lastRecv.Store(time.Now().UnixNano())
	if a.cfg.TextSync {
		var err error
		if rich.HasFormats() {
			err = clip.SetRich(rich)
		} else {
			err = clip.SetText(text)
		}
		if err != nil {
			log.Printf("写入剪贴板失败: %v", err)
		} else {
			a.ownSeq.Store(clip.Seq())
		}
	}
	preview := textPreview(text)
	if rich.HasFormats() {
		log.Printf("已接收富文本（来自 %s）：%q，可直接 Ctrl+V 保留格式", sender, preview)
	} else {
		log.Printf("已接收文本（来自 %s）：%q，可直接 Ctrl+V", sender, preview)
	}
	if a.sink != nil {
		// 文本同步也计入传输动态，与文件记录同栏展示；
		// Detail 携带限长的完整内容供窗口做消息预览/一键复制。
		// Size 用剪贴板内容字节数（rich.Size 纯文本时即 len(text)，
		// 富文本时含 HTML/RTF），与发送端记录口径一致。
		a.addFile(record.File{
			Time: time.Now(), In: true, Peer: sender,
			Name: preview, Size: rich.Size(), Status: "已接收",
			Detail: textDetail(text), Text: true,
		})
	}
}

// textPreview 生成文本记录的展示名：取首行前 40 个字符，超长截断加省略号。
func textPreview(text string) string {
	s := strings.TrimSpace(text)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	r := []rune(s)
	if len(r) > 40 {
		r = append(r[:40], '…')
	}
	return string(r)
}

// textDetail 限制文本消息预览体的长度（按字符截断），避免超大文本
// 撑爆窗口记录与内存；窗口展示与一键复制均够用。
func textDetail(text string) string {
	r := []rune(text)
	if len(r) > 4096 {
		r = r[:4096]
	}
	return string(r)
}

// ---------- 发送 ----------

// SendFiles 同步一批剪贴板文件（多文件/目录自动打包 zip）；对端不可达时进入重试队列。
func (a *App) SendFiles(paths []string, total int64) {
	a.SendFilesWithResult(paths)
}

// SendFilesWithResult 与 SendFiles 相同，但把每个对端的投递结果交回调用方
// （供 GUI 承接的命令行委派等待并汇总）。结果表示"本轮尝试结果"，
// 不可达节点仍会进入重试队列（每个载荷最多补发一次），因此不代表最终送达。
func (a *App) SendFilesWithResult(paths []string) []SendResult {
	res := a.sendFilePayload(paths)
	a.enqueueRetry(res, pendingEntry{kind: "files", paths: paths})
	return res
}

// SendText 同步剪贴板文本；对端不可达时进入重试队列。
func (a *App) SendText(text string) {
	a.SendTextWithResult(text)
}

// SendTextWithResult 与 SendText 相同，但返回每个对端的投递结果。
func (a *App) SendTextWithResult(text string) []SendResult {
	res := a.sendTextPayload(text)
	a.enqueueRetry(res, pendingEntry{kind: "text", text: text})
	return res
}

// CopyText 把文本写回本机剪贴板，并标记为本机写入，避免被剪贴板监控再次
// 广播给所有节点。供桌面端「复制内容」按钮使用。
func (a *App) CopyText(text string) error {
	if err := clip.SetText(text); err != nil {
		return err
	}
	a.ownSeq.Store(clip.Seq())
	return nil
}

// SendRich 同步带格式文本：对公告 CapRich 的节点走 rich 通道（HTML/RTF 一并
// 搬运），对旧版本自动降级为纯文本通道——两者都是同一批对端各自选择，
// 一次复制即可覆盖混合版本环境。富文本不可达时同样进入重试队列。
func (a *App) SendRich(r clip.Rich) {
	res := a.sendRichPayload(r)
	rr := r
	a.enqueueRetry(res, pendingEntry{kind: "rich", rich: &rr})
}

// SendImage 同步剪贴板截图：先落盘到接收目录的「截图」子目录
// （本机留存一份，也便于失败重试），再按普通文件通道发送。
func (a *App) SendImage(png []byte) {
	dir := filepath.Join(a.cfg.ReceiveDir, "截图")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("创建截图目录失败: %v", err)
		return
	}
	path := filepath.Join(dir, fmt.Sprintf("截图_%s.png", time.Now().Format("20060102_150405")))
	if err := os.WriteFile(path, png, 0o644); err != nil {
		log.Printf("保存截图失败: %v", err)
		return
	}
	log.Printf("剪贴板截图已保存：%s，开始同步", path)
	res := a.sendFilePayload([]string{path})
	a.enqueueRetry(res, pendingEntry{kind: "files", paths: []string{path}})
}

func (a *App) sendFilePayload(paths []string) []SendResult {
	return a.sendFilePayloadTo(paths, nil)
}

// sendFilePayloadTo 是 sendFilePayload 的实现：only 非空时只投递给这些节点
// （失败补发路径），避免已经成功的节点重复收一份。
func (a *App) sendFilePayloadTo(paths []string, only []string) []SendResult {
	var payloadPath, sendName string
	var cleanup func()
	// 记录里保留源路径：发送端双击记录可在资源管理器中定位原始文件/目录
	// （打包后的 zip 是临时文件，发送结束即删除，不能作为定位目标）。
	sourcePath := ""
	if len(paths) > 0 {
		sourcePath = paths[0]
	}
	isBundle := false // true = 合成 zip（多文件/目录打包），对端将自动解包
	if len(paths) == 1 {
		fi, err := os.Stat(paths[0])
		if err != nil {
			log.Printf("无法访问 %s: %v", paths[0], err)
			return nil
		}
		if fi.IsDir() {
			log.Printf("检测到目录，正在打包 %s", paths[0])
			payloadPath, sendName, cleanup, err = bundleZip(paths)
			if err != nil {
				log.Printf("打包目录失败: %v", err)
				return nil
			}
			isBundle = true
		} else {
			payloadPath = paths[0]
			sendName = filepath.Base(payloadPath)
		}
	} else {
		log.Printf("检测到 %d 个对象，正在打包为一个 zip", len(paths))
		var err error
		payloadPath, sendName, cleanup, err = bundleZip(paths)
		if err != nil {
			log.Printf("打包失败: %v", err)
			return nil
		}
		isBundle = true
	}
	if cleanup != nil {
		defer cleanup()
	}

	sha, size, err := hashFile(payloadPath)
	if err != nil {
		log.Printf("计算文件摘要失败: %v", err)
		return nil
	}
	peers := a.deliveryPeers(only)
	log.Printf("准备发送 %s（%s，sha256 %s…）到 %d 个在线节点",
		sendName, bytesize.Human(size), sha[:8], len(peers))
	if len(peers) == 0 {
		if only == nil {
			a.logNoSendableTargets(sendName)
		}
		return nil
	}

	f, err := os.Open(payloadPath)
	if err != nil {
		log.Printf("打开文件失败: %v", err)
		return nil
	}
	defer f.Close()

	var res []SendResult
	for _, p := range peers {
		hdr := transport.Header{
			V: 1, Type: "file",
			Name: sendName, Size: size, SHA256: sha, Sender: a.cfg.NodeName,
			Bundle: isBundle,
		}
		timeout := transport.TimeoutFor(size) + 30*time.Second
		// 严格按头部声明的 size 发送：文件若中途变化，宁可报错也不多发一个字节，
		// 否则接收端会带着未读数据关闭连接（RST），应答丢失表现为莫名的 EOF。
		makePayload := func() (func(io.Writer) error, error) {
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return nil, fmt.Errorf("seek 失败: %w", err)
			}
			return func(w io.Writer) error {
				if a.sink == nil {
					_, err := io.CopyN(w, f, size)
					if errors.Is(err, io.EOF) {
						return errors.New("文件在发送途中变小，与声明的大小不一致")
					}
					return err
				}
				pw := &progressWriter{w: w, total: size, peer: p.Name, name: sendName, sink: a.sink}
				_, err := io.CopyN(pw, f, size)
				if errors.Is(err, io.EOF) {
					return errors.New("文件在发送途中变小，与声明的大小不一致")
				}
				return err
			}, nil
		}
		started := time.Now()
		resp, err := a.sendToPeer(p, hdr, makePayload, timeout)
		elapsed := time.Since(started)
		r := resultOf(p, sendName, size, resp, err)
		if r.OK && elapsed > time.Millisecond {
			log.Printf("文件 %s 已发送到 %s，耗时 %s（平均 %.1f MB/s）",
				sendName, r.Peer, elapsed.Round(time.Millisecond),
				float64(size)/elapsed.Seconds()/1e6)
		}
		res = append(res, r)
		if a.sink != nil {
			// 发送结束：无论成败都发一次终态进度（失败时窗口据此收起进度条）
			done := size
			if !r.OK {
				done = -1
			}
			a.sink.Progress(Progress{Peer: p.Name, Name: sendName, Sent: done, Total: size})
		}
		a.addFile(record.File{
			Time: time.Now(), In: false, Peer: r.Peer,
			Name: sendName, Size: size,
			Status: map[bool]string{true: "已发送", false: "失败"}[r.OK],
			Detail: r.Msg, Path: sourcePath,
		})
	}
	return res
}

// progressWriter 在转发写入的同时统计字节数，按 256KB 间隔上报发送进度。
type progressWriter struct {
	w     io.Writer
	total int64
	sent  int64
	next  int64 // 下次上报的字节阈值
	peer  string
	name  string
	sink  EventSink
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	if n > 0 {
		p.sent += int64(n)
		if p.sent >= p.next {
			p.sink.Progress(Progress{Peer: p.peer, Name: p.name, Sent: p.sent, Total: p.total})
			p.next = p.sent + 256*1024
			// 上传持续推进 = 发送它的循环还活着：同步发送的大文件（可达
			// 数分钟以上）期间为 monitor / flush 续心跳，防看门狗误判卡死。
			diag.Mark("monitor")
			diag.Mark("flush")
		}
	}
	return n, err
}

func (a *App) sendTextPayload(text string) []SendResult {
	return a.sendTextPayloadTo(text, nil)
}

// sendTextPayloadTo 是 sendTextPayload 的实现：only 非空时只投递给这些节点。
func (a *App) sendTextPayloadTo(text string, only []string) []SendResult {
	data := []byte(text)
	sum := sha256.Sum256(data)
	preview := textPreview(text)
	peers := a.deliveryPeers(only)
	if len(peers) == 0 {
		if only == nil {
			a.logNoSendableTargets(preview)
		}
		return nil
	}
	var res []SendResult
	for _, p := range peers {
		hdr := transport.Header{
			V: 1, Type: "text",
			Name: "text", Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), Sender: a.cfg.NodeName,
		}
		makePayload := func() (func(io.Writer) error, error) {
			return func(w io.Writer) error {
				_, err := w.Write(data)
				return err
			}, nil
		}
		resp, err := a.sendToPeer(p, hdr, makePayload, transport.TimeoutFor(int64(len(data)))+15*time.Second)
		r := resultOf(p, preview, int64(len(data)), resp, err)
		if r.OK {
			log.Printf("文本（%d 字符）已发送到 %s", len(text), r.Peer)
		}
		// 文本同步也计入传输动态，与文件记录同栏展示；Detail 供窗口预览
		a.addFile(record.File{
			Time: time.Now(), In: false, Peer: r.Peer,
			Name: preview, Size: int64(len(data)),
			Status: map[bool]string{true: "已发送", false: "失败"}[r.OK],
			Detail: textDetail(text), Text: true,
		})
		res = append(res, r)
	}
	return res
}

// sendRichPayload 发送带格式文本。逐对端决定类型：公告了 CapRich 且本机
// 确实带富格式时走 rich 通道，否则（旧版本对端 / 本来就只有纯文本）走
// 既有 text 通道——对端看到的永远是自己能处理的内容。
func (a *App) sendRichPayload(r clip.Rich) []SendResult {
	return a.sendRichPayloadTo(r, nil)
}

// sendRichPayloadTo 是 sendRichPayload 的实现：only 非空时只投递给这些节点。
func (a *App) sendRichPayloadTo(r clip.Rich, only []string) []SendResult {
	preview := textPreview(r.Text)
	detail := textDetail(r.Text)
	peers := a.deliveryPeers(only)
	if len(peers) == 0 {
		if only == nil {
			a.logNoSendableTargets(preview)
		}
		return nil
	}
	var res []SendResult
	for _, p := range peers {
		useRich := r.HasFormats() && p.Supports(discovery.CapRich)
		var data []byte
		typ := "text" // Type/Name 同源，避免成对散落两处失同步
		if useRich {
			b, err := json.Marshal(transport.RichPayload{Text: r.Text, HTML: r.HTML, RTF: r.RTF})
			switch {
			case err != nil:
				log.Printf("序列化富文本失败（按纯文本发送）: %v", err)
				useRich = false
			case int64(len(b)) > transport.MaxRichBytes:
				// 超限的富负载会被对端拒收：本机先降级为纯文本，保证内容可达
				log.Printf("富文本负载 %s 超过上限，降级为纯文本发送", bytesize.Human(int64(len(b))))
				useRich = false
			default:
				data = b
				typ = "rich"
			}
		}
		if !useRich {
			data = []byte(r.Text)
		}
		sum := sha256.Sum256(data)
		hdr := transport.Header{
			V: 1, Type: typ, Name: typ, Size: int64(len(data)),
			SHA256: hex.EncodeToString(sum[:]), Sender: a.cfg.NodeName,
		}
		makePayload := func() (func(io.Writer) error, error) {
			return func(w io.Writer) error {
				_, err := w.Write(data)
				return err
			}, nil
		}
		resp, err := a.sendToPeer(p, hdr, makePayload, transport.TimeoutFor(int64(len(data)))+15*time.Second)
		sr := resultOf(p, preview, r.Size(), resp, err)
		if sr.OK {
			if useRich {
				log.Printf("富文本（%d 字符 + 富格式）已发送到 %s", len(r.Text), sr.Peer)
			} else {
				log.Printf("文本（%d 字符）已发送到 %s", len(r.Text), sr.Peer)
			}
		}
		// 文本同步也计入传输动态，与文件记录同栏展示；Detail 供窗口预览。
		// Size 用剪贴板内容字节数（与接收端记录口径一致），而非 JSON 上线量。
		a.addFile(record.File{
			Time: time.Now(), In: false, Peer: sr.Peer,
			Name: preview, Size: r.Size(),
			Status: map[bool]string{true: "已发送", false: "失败"}[sr.OK],
			Detail: detail, Text: true,
		})
		res = append(res, sr)
	}
	return res
}

// authorize 是传输服务的鉴权回调：只认配对令牌——
// 发送方指纹须在信任库中，且携带的令牌等于本机签发给它的那枚。
// （共享 token 已废弃，config.json 中的旧字段不再参与鉴权。）
func (a *App) authorize(hdr transport.Header) bool {
	if hdr.SenderID == "" {
		return false
	}
	e, ok := a.trust.Get(hdr.SenderID)
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(hdr.Token), []byte(e.PairToken)) == 1
}

// sendToPeer 依次尝试节点的每个已知地址，任一成功即成功——
// 优选地址失效（如 VPN 掉线、AP 隔离）时自动换下一个，避免与节点失联。
// 只允许向已配对节点发送；被对端拒绝（配对解除）时暂停向其发送。
func (a *App) sendToPeer(p discovery.Peer, hdr transport.Header,
	makePayload func() (func(io.Writer) error, error), timeout time.Duration) (transport.Response, error) {

	var resp transport.Response
	if a.isRejected(p.ID) {
		return resp, fmt.Errorf("节点 %s 因鉴权被拒已暂停发送", p.Name)
	}
	e, ok := a.trust.Get(p.ID)
	if !ok || e.PeerToken == "" {
		return resp, fmt.Errorf("与节点 %s 未配对，请先在窗口中配对", p.Name)
	}
	hdr.Token = e.PeerToken
	hdr.SenderID = a.selfID
	var lastErr error
	for _, ip := range p.IPs {
		addr := fmt.Sprintf("%s:%d", ip, p.TCPPort)
		payload, err := makePayload()
		if err != nil {
			return resp, err
		}
		log.Printf("发送 %s（%s）→ %s @ %s", hdr.Name, bytesize.Human(hdr.Size), p.Name, addr)
		resp, lastErr = transport.Send(ip, p.TCPPort, hdr, payload, timeout)
		if lastErr == nil {
			return resp, nil
		}
		if errors.Is(lastErr, transport.ErrUnauthorized) {
			a.markRejected(p)
			return resp, lastErr
		}
		log.Printf("发送到 %s @ %s 失败: %v", p.Name, addr, lastErr)
	}
	if len(p.IPs) == 0 {
		lastErr = fmt.Errorf("节点 %s 没有可用地址", p.Name)
	}
	return resp, lastErr
}

func resultOf(p discovery.Peer, name string, size int64, resp transport.Response, err error) SendResult {
	peer := p.Name + " (" + p.Primary() + ")"
	if err != nil {
		return SendResult{ID: p.ID, Peer: peer, Name: name, Size: size, OK: false, Msg: err.Error()}
	}
	msg := "ok"
	if resp.Duplicate {
		msg = "对端已存在相同内容"
	}
	return SendResult{ID: p.ID, Peer: peer, Name: name, Size: size, OK: true, Msg: msg}
}

func (a *App) ttl() time.Duration {
	ttl := time.Duration(a.cfg.PeerTTLSec) * time.Second
	// 兜底：TTL 至少要容得下两轮保活，否则用户把 peer_ttl_sec 调得比保活间隔还小
	// 时，已配对设备会在列表里反复上下线。
	if k := a.cfg.KeepaliveInterval(); ttl < 2*k {
		ttl = 2 * k
	}
	return ttl
}

// retryableIDs 返回本轮需要补发的节点指纹：投递失败、且未因 token 不一致被暂停。
// 未配对节点不会出现在投递结果里（sendablePeers 已把它们排除），因此不会触发补发。
func (a *App) retryableIDs(res []SendResult) []string {
	var ids []string
	for _, r := range res {
		if !r.OK && !a.isRejected(r.ID) {
			ids = append(ids, r.ID)
		}
	}
	return ids
}

// ---------- 重试队列 ----------

func (a *App) pushPending(e pendingEntry) {
	a.pendingMu.Lock()
	a.pending = append(a.pending, e)
	a.pendingMu.Unlock()
}

// enqueueRetry 把本轮失败且值得补发的节点记入重试队列：只补发这些节点，
// 且每个载荷最多补发一次（见 flushLoop）。
func (a *App) enqueueRetry(res []SendResult, e pendingEntry) {
	ids := a.retryableIDs(res)
	if len(ids) == 0 {
		return
	}
	e.peers = ids
	e.expires = time.Now().Add(pendingTTL)
	a.pushPending(e)
	log.Printf("%d 个节点投递失败，%s 内各补发一次（只重发失败节点）", len(ids), pendingTTL)
}

// flushLoop 是唯一的补发通道：每 3s 检查一次待补发内容，对失败节点最多补发一次。
//
// 语义要点：
//   - 补发只针对 pendingEntry.peers（上一轮失败的节点），已成功的节点不会重复收；
//   - 每次真正发出即视为用掉唯一一次补发：成功则完成，失败则放弃并记日志；
//   - 失败节点暂时离线（当前没有可投递目标）不消耗补发次数，等它回来再试一次，
//     但最多等 pendingTTL。
func (a *App) flushLoop(ctx context.Context) {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		diag.Mark("flush")
		if len(a.store.Alive(a.ttl())) == 0 {
			continue
		}
		a.pendingMu.Lock()
		entries := a.pending
		a.pending = nil
		a.pendingMu.Unlock()
		if len(entries) == 0 {
			continue
		}

		now := time.Now()
		var back []pendingEntry
		for _, e := range entries {
			if now.After(e.expires) {
				log.Printf("补发窗口（%s）已过，放弃对 %d 个节点的补发", pendingTTL, len(e.peers))
				continue
			}
			var res []SendResult
			switch e.kind {
			case "files":
				res = a.sendFilePayloadTo(e.paths, e.peers)
			case "rich":
				if e.rich == nil { // 理论不可达：入队方恒置非 nil，防御未来构造点
					continue
				}
				res = a.sendRichPayloadTo(*e.rich, e.peers)
			default:
				res = a.sendTextPayloadTo(e.text, e.peers)
			}
			if res == nil {
				// 没有可投递的目标（失败节点离线了）或载荷已不可读：
				// 不消耗补发次数，下一轮再看，最多等到 expires。
				back = append(back, e)
				continue
			}
			if left := a.retryableIDs(res); len(left) > 0 {
				log.Printf("补发仍失败（%d 个节点），每个载荷只补发一次，放弃", len(left))
			} else {
				log.Printf("补发成功，失败节点已送达")
			}
		}
		a.pendingMu.Lock()
		a.pending = append(a.pending, back...)
		a.pendingMu.Unlock()
	}
}

// ---------- 命令行辅助 ----------

// ScanPeers 在 ctx 时限内搜索节点：向全网发出询问（只有「可被发现」的节点应答），
// 同时用 peers.json 里记住的地址给已配对节点发保活 ping（它们不需要进发现窗口）。
//
// 发现端口被占用（最常见：桌面窗口/run 实例正在运行）时会返回 error 而不是
// 空列表——早期版本把绑定失败静默吞掉，命令行只能打印"未发现在线节点"，
// 让用户以为命令失效。
func ScanPeers(ctx context.Context, cfg *config.Config) ([]discovery.Peer, error) {
	id := nodeID()
	store := discovery.NewStore(id)
	store.SetLocalSubnets(localSubnets())
	// 已配对节点直接按 peers.json 里的地址保活；地址缺失的（旧版配对记录）
	// 只能等对方也开启「可被发现」，属于升级期的过渡状态。
	trPath := filepath.Join(filepath.Dir(cfgPathOr(cfg)), "peers.json")
	tr, err := trust.Load(trPath)
	if err != nil {
		tr = trust.New(trPath)
	}
	agent, err := discovery.New(discovery.Options{
		UDPPort:   cfg.DiscoveryPort,
		TCPPort:   cfg.TransferPort,
		SelfID:    id,
		Interval:  time.Duration(cfg.AnnounceSec) * time.Second,
		Keepalive: cfg.KeepaliveInterval(),
		Window:    cfg.DiscoverWindow(),
		Name:      func() string { return cfg.NodeName },
		Store:     store,
		Caps:      []string{discovery.CapRich},
		Paired:    func() []discovery.Target { return targetsFromTrust(tr) },
		IsPaired:  tr.Has,
	})
	if err != nil {
		return nil, err
	}
	defer agent.Close()
	go func() { _ = agent.Run(ctx) }()
	agent.Scan(0) // 询问 + 启动即保活（Run 里发过一次 ping）
	<-ctx.Done()  // 等搜索窗口/命令行预算走完，期间陆续有应答进入节点表
	return store.Alive(time.Duration(cfg.PeerTTLSec) * time.Second), nil
}

// cfgPathOr 返回配置文件的真实路径（cfg.Path 为空时退回默认路径）。
func cfgPathOr(cfg *config.Config) string {
	if cfg != nil && cfg.Path != "" {
		return cfg.Path
	}
	return config.DefaultPath()
}

// SendToPeers 一次性把文件或文本发送到给定节点（不受自动同步阈值限制，不重试）。
func SendToPeers(cfg *config.Config, peers []discovery.Peer, paths []string, text string) error {
	a, err := newApp(cfg)
	if err != nil {
		return err
	}
	for _, p := range peers {
		for _, ip := range p.IPs {
			a.store.Upsert(p.ID, p.Name, ip, p.TCPPort, "")
		}
	}
	if text != "" {
		a.sendTextPayload(text)
		return nil
	}
	a.sendFilePayload(paths)
	return nil
}

// ---------- 杂项 ----------

// selfIP 返回本机展示用的首选地址（第一个非环回 IPv4）。
func selfIP() string {
	ips, _ := localAddrs()
	return ips[0]
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func printBanner(cfg *config.Config) {
	threshold := "不限制"
	if t := cfg.Threshold(); t > 0 {
		threshold = fmt.Sprintf("%d MB", cfg.MaxAutoCopyMB)
	}
	log.Printf("copywhere %s 节点 %q 已启动", Version, cfg.NodeName)
	log.Printf("发现端口 %d/udp，传输端口 %d/tcp，自动同步阈值 %s", cfg.DiscoveryPort, cfg.TransferPort, threshold)
	log.Printf("接收目录: %s", cfg.ReceiveDir)
	log.Printf("自动回贴剪贴板: %v，文本同步: %v", cfg.AutoPaste, cfg.TextSync)
	log.Printf("本机地址: %s", strings.Join(localIPs(), ", "))
	log.Printf("发现方式（蓝牙式）：已配对设备按记住的地址自动保持连接；新设备需一方点「可被发现」、另一方点「搜索节点」")
	log.Printf("复制小于阈值的文件/文本即自动同步到所有已配对在线节点；按 Ctrl+C 退出")
}

// localAddrs 返回本机所有非环回 IPv4 地址及其网段，已按地址去重。
func localAddrs() ([]string, []*net.IPNet) {
	seen := map[string]bool{}
	var ips []string
	var nets []*net.IPNet
	ifaces, err := net.Interfaces()
	if err != nil {
		return []string{"?"}, nil
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipn.IP.To4()
			if ip4 == nil {
				continue
			}
			s := ip4.String()
			if !seen[s] {
				seen[s] = true
				ips = append(ips, s)
				if len(ipn.Mask) == 4 {
					nets = append(nets, &net.IPNet{IP: ip4, Mask: ipn.Mask})
				}
			}
		}
	}
	if len(ips) == 0 {
		ips = []string{"127.0.0.1"}
	}
	return ips, nets
}

func localIPs() []string {
	ips, _ := localAddrs()
	return ips
}

func localSubnets() []*net.IPNet {
	_, nets := localAddrs()
	return nets
}
