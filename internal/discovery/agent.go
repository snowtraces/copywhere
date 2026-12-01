package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"time"

	"copywhere/internal/diag"
)

// FoundHold 是主动发现到的节点在节点表里的额外保留期：对方的发现窗口关闭后
// 就不再发包，但用户还需要时间在设备坞里点「配对」，不能 12 秒后就从列表消失。
const FoundHold = 2 * time.Minute

// probeBurst 是同一来源被要求应答的最小间隔：搜索方每 Interval 发一次询问，
// 这里只防御异常/重复的询问包把应答放大成风暴。
const probeBurst = 200 * time.Millisecond

// Target 是一个需要单播保活的已配对节点（只要地址：保活是 UDP，
// 不涉及传输端口）。地址来自 peers.json 的持久化记录：已配对的两台机器
// 不需要再"被搜索到"，直接按记住的地址互相保活（蓝牙式直连）。
type Target struct {
	IPs     []string
	UDPPort int // 对端的发现端口；0 表示与本机相同（默认部署就是这样）
}

// Status 是发现/搜索窗口的当前状态（供窗口与命令行展示）。
type Status struct {
	Discoverable  bool          // 本机是否处于「可被发现」窗口
	DiscoverUntil time.Time     // 窗口结束时刻（零值 = 未开启）
	Scanning      bool          // 是否正在「搜索节点」
	ScanUntil     time.Time     // 搜索窗口结束时刻
	Found         int           // 本次搜索已发现的对端数量
	Window        time.Duration // 窗口时长（配置值，UI 文案用）
	PairedTargets int           // 参与单播保活的已配对节点数
}

// Options 是 Agent 的构造参数。
type Options struct {
	UDPPort   int           // 本机监听的发现端口
	TCPPort   int           // 本机传输端口，随公告告知对端
	SelfID    string        // 本机节点指纹（过滤自己的包）
	Interval  time.Duration // 可被发现窗口内的广播/询问间隔
	Keepalive time.Duration // 已配对节点的单播保活间隔
	Window    time.Duration // 「可被发现 / 搜索节点」窗口时长（默认 30s）
	Name      func() string // 每次发包时取当前节点名（改名即时生效）
	Store     *Store        // 节点表
	Caps      []string      // 本机能力（见 Cap* 常量）
	// BroadcastPort 是公告/询问广播的目标端口；0 表示与 UDPPort 相同
	// （同机多实例联调或单测里各节点端口不同的场景才需要显式指定）。
	BroadcastPort int
	// Paired 返回需要单播保活的已配对节点（每次保活时调用，可为 nil）。
	Paired func() []Target
	// IsPaired 判断指纹是否已配对：只有已配对节点的 ping 才应答，
	// 未配对的陌生节点问不出任何响应（与蓝牙只回应已存链接密钥的设备一致）。
	IsPaired func(id string) bool
}

// Agent 是一个节点的发现服务：常驻监听、按需开窗广播、按需搜索、低频保活。
type Agent struct {
	opts    Options
	conn    *net.UDPConn
	session string

	mu                sync.Mutex
	discoverableUntil time.Time
	scanUntil         time.Time
	found             map[string]time.Time // 本次搜索发现的对端
	replyAt           map[string]time.Time // 应答限速（按来源 IP）
	logAt             map[string]time.Time // 日志节流（避免询问/应答刷屏）
	dests             []*net.UDPAddr       // 广播地址缓存
	destsAt           time.Time
	advertEnded       bool // 窗口结束日志只打一次
	scanEnded         bool
}

// New 创建发现服务并绑定发现端口。绑定在构造时完成，
// 这样窗口一创建（Run 尚未开始）就能立即广播/搜索，端口冲突也能尽早报错。
func New(opts Options) (*Agent, error) {
	if opts.UDPPort <= 0 || opts.UDPPort > 65535 {
		return nil, fmt.Errorf("发现端口 %d 非法", opts.UDPPort)
	}
	if opts.Interval <= 0 {
		opts.Interval = 2 * time.Second
	}
	if opts.Keepalive <= 0 {
		opts.Keepalive = 5 * time.Second
	}
	if opts.Window <= 0 {
		opts.Window = 30 * time.Second
	}
	if opts.BroadcastPort <= 0 {
		opts.BroadcastPort = opts.UDPPort
	}
	if opts.Store == nil {
		opts.Store = NewStore(opts.SelfID)
	}
	if opts.Name == nil {
		opts.Name = func() string { return "" }
	}
	session, err := randSession()
	if err != nil {
		return nil, fmt.Errorf("生成会话标识失败: %w", err)
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: opts.UDPPort})
	if err != nil {
		return nil, fmt.Errorf("监听发现端口 %d/udp 失败: %w", opts.UDPPort, err)
	}
	return &Agent{
		opts:    opts,
		conn:    conn,
		session: session,
		found:   map[string]time.Time{},
		replyAt: map[string]time.Time{},
		logAt:   map[string]time.Time{},
	}, nil
}

// Run 开始收发，直到 ctx 结束。
func (a *Agent) Run(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() { a.conn.Close() })
	defer stop()

	sendCtx, cancelSend := context.WithCancel(ctx)
	defer cancelSend() // Run 退出时发包循环一起停，不留"还在发、没人收"的半死状态
	a.sendKeepalive()  // 启动即保活一次：已配对节点无需等待一个周期
	go a.sendLoop(sendCtx)

	buf := make([]byte, 4096)
	fails := 0
	for {
		n, remote, err := a.conn.ReadFromUDP(buf)
		if err != nil {
			// 主动 Close() 是干净退出（测试与热停用路径），不当成异常。
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			// 瞬态读错误（WSAENOBUFS 等）不能直接判死：退避重试，
			// 否则发现服务会静默失效（界面照旧"成功"，却再也收不到任何包）。
			fails++
			if fails > 20 {
				return err
			}
			a.logEvery("read-error", 10*time.Second, "读取发现端口失败（第 %d 次，将重试）: %v", fails, err)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(time.Duration(fails) * 50 * time.Millisecond):
			}
			continue
		}
		fails = 0
		a.handle(buf[:n], remote)
	}
}

// Close 释放端口（配合 Run 的 ctx 取消使用；重复调用安全）。
func (a *Agent) Close() { a.conn.Close() }

// SetDiscoverable 打开/关闭「可被发现」窗口：窗口内周期性广播公告，并应答搜索方的询问。
// on=true 时用默认/指定窗口时长开窗，on=false 立即关闭（不再广播/应答）。
func (a *Agent) SetDiscoverable(on bool, d time.Duration) Status {
	if d <= 0 {
		d = a.opts.Window
	}
	a.mu.Lock()
	was := !a.discoverableUntil.IsZero()
	if on {
		a.discoverableUntil = time.Now().Add(d)
		a.advertEnded = false
	} else {
		a.discoverableUntil = time.Time{}
	}
	a.mu.Unlock()

	if on {
		log.Printf("已开启「可被发现」：%s 内本机会广播自身并应答搜索，请对方点击「搜索节点」",
			d.Round(time.Second))
		a.sendAnnounce()
		diag.Incr("discovery.windows")
	} else if was {
		log.Printf("已关闭「可被发现」")
	}
	return a.Status()
}

// Scan 打开「搜索节点」窗口：窗口内周期性向全网发出询问，只有处于可被发现
// 窗口的节点会应答。返回时窗口开始（结果通过 Status.Found 与节点表体现）。
func (a *Agent) Scan(d time.Duration) Status {
	if d <= 0 {
		d = a.opts.Window
	}
	a.mu.Lock()
	a.scanUntil = time.Now().Add(d)
	a.found = map[string]time.Time{}
	a.scanEnded = false
	a.mu.Unlock()

	log.Printf("开始搜索节点：%s 内只有点击过「可被发现」的设备会应答", d.Round(time.Second))
	a.sendProbe()
	diag.Incr("discovery.scans")
	return a.Status()
}

// Status 返回当前窗口状态。
func (a *Agent) Status() Status {
	now := time.Now()
	a.mu.Lock()
	st := Status{
		Window:        a.opts.Window,
		Discoverable:  now.Before(a.discoverableUntil),
		DiscoverUntil: a.discoverableUntil,
		Scanning:      now.Before(a.scanUntil),
		ScanUntil:     a.scanUntil,
		Found:         len(a.found),
	}
	a.mu.Unlock()
	if !st.Discoverable {
		st.DiscoverUntil = time.Time{}
	}
	if !st.Scanning {
		st.ScanUntil = time.Time{}
	}
	// 取配对目标会读 peers.json 的信任库：放到锁外，避免与信任库的写盘互相等待。
	if a.opts.Paired != nil {
		st.PairedTargets = len(a.opts.Paired())
	}
	return st
}

// sendLoop 是唯一的发包循环：三种节拍（窗口公告 / 搜索询问 / 已配对保活）。
// 心跳标记打在循环上：无论当前有没有窗口，循环本身必须活着。
func (a *Agent) sendLoop(ctx context.Context) {
	advert := time.NewTicker(a.opts.Interval)
	defer advert.Stop()
	probe := time.NewTicker(a.opts.Interval)
	defer probe.Stop()
	ping := time.NewTicker(a.opts.Keepalive)
	defer ping.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-advert.C:
			diag.Mark("discovery")
			a.tickAdvert()
		case <-probe.C:
			diag.Mark("discovery")
			a.tickScan()
		case <-ping.C:
			diag.Mark("discovery")
			a.sendKeepalive()
		}
	}
}

func (a *Agent) tickAdvert() {
	a.mu.Lock()
	active := time.Now().Before(a.discoverableUntil)
	ended := !active && !a.advertEnded && !a.discoverableUntil.IsZero()
	if ended {
		a.advertEnded = true
		a.discoverableUntil = time.Time{}
	}
	a.mu.Unlock()
	if active {
		a.sendAnnounce()
		diag.Incr("discovery.announces")
		return
	}
	if ended {
		log.Printf("「可被发现」窗口已结束，本机停止广播（已配对设备仍靠单播保活连接）")
	}
}

func (a *Agent) tickScan() {
	a.mu.Lock()
	active := time.Now().Before(a.scanUntil)
	ended := !active && !a.scanEnded && !a.scanUntil.IsZero()
	found := len(a.found)
	if ended {
		a.scanEnded = true
		a.scanUntil = time.Time{}
	}
	a.mu.Unlock()
	if active {
		a.sendProbe()
		diag.Incr("discovery.probes_out")
		return
	}
	if ended {
		log.Printf("搜索结束：本次共发现 %d 个可被发现的节点（没找到就请对方先点「可被发现」）", found)
	}
}

// ---------- 发包 ----------

func (a *Agent) marshal(kind string) []byte {
	msg, _ := json.Marshal(announceMsg{
		Magic: announceMagic, Kind: kind, ID: a.opts.SelfID, Name: a.opts.Name(),
		TCPPort: a.opts.TCPPort, Session: a.session, Caps: a.opts.Caps,
	})
	return msg
}

// sendAnnounce 在「可被发现」窗口内向本机各网段广播自身公告。
func (a *Agent) sendAnnounce() {
	a.broadcast(a.marshal(KindAnnounce))
}

// sendProbe 向全网发出搜索询问。
func (a *Agent) sendProbe() {
	a.broadcast(a.marshal(KindProbe))
}

// sendKeepalive 向每个已配对节点单播 ping：对方（同样已配对）会单播应答，
// 双方节点表由此保持新鲜——已配对设备不需要再进发现窗口。
func (a *Agent) sendKeepalive() {
	if a.opts.Paired == nil {
		return
	}
	targets := a.opts.Paired()
	if len(targets) == 0 {
		return
	}
	msg := a.marshal(KindPing)
	for _, t := range targets {
		port := t.UDPPort
		if port <= 0 {
			port = a.opts.UDPPort
		}
		for i, ip := range t.IPs {
			if i >= 3 { // 只打前几个优选地址：保活是背景心跳，不该对每个网卡都发
				break
			}
			a.sendTo(&net.UDPAddr{IP: net.ParseIP(ip), Port: port}, msg)
		}
	}
	diag.Incr("discovery.keepalives")
}

// reply 向询问方/保活方单播应答（同一个发现端口）。
// 限速按 IP:port：同一主机上的搜索方与已配对保活是两条独立会话，
// 不能因为 200ms 内先应答了 probe 就把随后的 ping 应答丢掉。
func (a *Agent) reply(remote *net.UDPAddr) {
	key := remote.String()
	now := time.Now()
	a.mu.Lock()
	if last, ok := a.replyAt[key]; ok && now.Sub(last) < probeBurst {
		a.mu.Unlock()
		return
	}
	a.replyAt[key] = now
	a.mu.Unlock()
	a.sendTo(remote, a.marshal(KindReply))
	diag.Incr("discovery.replies_out")
}

func (a *Agent) sendTo(dst *net.UDPAddr, msg []byte) {
	if dst == nil || dst.IP == nil || len(msg) == 0 {
		return
	}
	a.conn.SetWriteDeadline(time.Now().Add(time.Second))
	if _, err := a.conn.WriteToUDP(msg, dst); err != nil {
		a.logEvery("send:"+dst.String(), 30*time.Second, "发送发现包到 %s 失败: %v", dst, err)
	}
}

func (a *Agent) broadcast(msg []byte) {
	for _, d := range a.broadcastDest() {
		a.sendTo(d, msg)
	}
	// 回环只在"目标端口与本机监听端口不同"时有意义：单测/联调里两个 agent
	// 各用不同端口（同机多实例在生产环境行不通——指纹相同且端口互斥）。
	if a.opts.BroadcastPort != a.opts.UDPPort {
		a.sendTo(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: a.opts.BroadcastPort}, msg)
	}
}

// broadcastDest 返回各网段的定向广播地址（缓存 10s，避免每次发包都枚举网卡）。
func (a *Agent) broadcastDest() []*net.UDPAddr {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dests != nil && time.Since(a.destsAt) < 10*time.Second {
		return a.dests
	}
	a.dests = broadcastAddrs(a.opts.BroadcastPort)
	a.destsAt = time.Now()
	return a.dests
}

// ---------- 收包 ----------

func (a *Agent) handle(b []byte, remote *net.UDPAddr) {
	var m announceMsg
	if json.Unmarshal(b, &m) != nil || m.Magic != announceMagic {
		log.Printf("忽略来自 %s 的非法公告包", remote)
		return
	}
	if m.ID == "" || m.ID == a.opts.SelfID {
		return
	}
	diag.Incr("discovery.packets_in")
	ip := remote.IP.String()

	switch m.Kind {
	case KindProbe:
		// 搜索方："谁在可被发现？" —— 窗口内的节点才应答。
		a.logEvery("probe:"+m.ID, 20*time.Second, "节点 %q 正在搜索附近设备", m.Name)
		if a.discoverable() {
			a.reply(remote)
			a.logEvery("probed:"+m.ID, 20*time.Second, "已应答节点 %q 的搜索请求", m.Name)
		} else {
			a.logEvery("probe-ignored:"+m.ID, 30*time.Second,
				"忽略节点 %q 的搜索请求：本机未开启「可被发现」", m.Name)
		}
		// 让本机用户看见"有人在搜我"（可反向配对）。只按 TTL 保留：
		// 搜索方在窗口内会持续发询问，不需要额外保留期。
		a.learn(m, ip, false)
	case KindPing:
		// 只有已配对节点的保活才应答。
		if a.opts.IsPaired == nil || a.opts.IsPaired(m.ID) {
			a.reply(remote)
		}
		a.learn(m, ip, false)
	case KindReply:
		a.learn(m, ip, true)
		a.markFound(m.ID, m.Name)
	case "", KindAnnounce:
		// 窗口期公告；空 kind 是旧版本（仍在无差别广播）的公告。
		a.learn(m, ip, true)
		a.markFound(m.ID, m.Name)
	default:
		a.logEvery("kind:"+m.Kind, time.Minute, "忽略来自 %s 的未知发现报文类型 %q", remote, m.Kind)
	}
}

// learn 把一次发现交互写进节点表。found=true 表示这是"主动发现"事件：
// 未配对的节点获得额外保留期（用户要时间点「配对」）；已配对节点不加保留期，
// 严格按 TTL 判定在线/离线，避免掉线后仍被当成可投递目标。
func (a *Agent) learn(m announceMsg, ip string, found bool) {
	if found && a.opts.IsPaired != nil && a.opts.IsPaired(m.ID) {
		found = false
	}
	if found {
		a.opts.Store.UpsertFound(m.ID, m.Name, ip, m.TCPPort, m.Session, m.Caps, FoundHold)
		return
	}
	a.opts.Store.UpsertCaps(m.ID, m.Name, ip, m.TCPPort, m.Session, m.Caps)
}

// markFound 在搜索窗口内把对端计入本次搜索结果（窗口外到达的公告不计）。
func (a *Agent) markFound(id, name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !time.Now().Before(a.scanUntil) {
		return
	}
	if _, ok := a.found[id]; ok {
		return
	}
	a.found[id] = time.Now()
	log.Printf("发现节点 %q（可被发现窗口中），可在设备坞点「配对」", name)
}

func (a *Agent) discoverable() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return time.Now().Before(a.discoverableUntil)
}

// logEvery 做日志节流：同一 key 在 gap 内只打印一次。
// 搜索/应答是周期性重复事件，逐包打日志会把运行日志刷满。
func (a *Agent) logEvery(key string, gap time.Duration, format string, args ...any) {
	now := time.Now()
	a.mu.Lock()
	if len(a.logAt) > 512 { // 防御：陌生节点很多时不无限增长
		for k, t := range a.logAt {
			if now.Sub(t) > gap {
				delete(a.logAt, k)
			}
		}
	}
	if last, ok := a.logAt[key]; ok && now.Sub(last) < gap {
		a.mu.Unlock()
		return
	}
	a.logAt[key] = now
	a.mu.Unlock()
	log.Printf(format, args...)
}
