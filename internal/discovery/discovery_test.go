package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"
)

func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

// startAgent 启动一个发现服务，测试结束自动关闭。
func startAgent(t *testing.T, opts Options) *Agent {
	t.Helper()
	if opts.Name == nil {
		opts.Name = func() string { return "test" }
	}
	if opts.Interval <= 0 {
		opts.Interval = 100 * time.Millisecond
	}
	a, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		a.Close()
		<-done
	})
	return a
}

// rawSend 从一个独立端口发一个发现报文，返回该端口以便读取应答。
func rawSend(t *testing.T, port int, msg announceMsg) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	b, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.WriteToUDP(b, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}); err != nil {
		t.Fatal(err)
	}
	return conn
}

// listenRaw 在指定端口收发现包（只绑回环：agent 的"回环副本"会送到这里，
// 用它统计窗口期的真实发包行为）。
func listenRaw(t *testing.T, port int) *net.UDPConn {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// countPackets 在 within 内收包并计数（读超时即返回）。
func countPackets(t *testing.T, c *net.UDPConn, within time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(within)
	buf := make([]byte, 2048)
	n := 0
	for {
		c.SetReadDeadline(deadline)
		if _, _, err := c.ReadFromUDP(buf); err != nil {
			return n
		}
		n++
	}
}

// expectReply 等待一个来自 wantID 的 reply 应答帧。
func expectReply(t *testing.T, conn *net.UDPConn, within time.Duration, wantID string) bool {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(within))
	buf := make([]byte, 2048)
	n, _, err := conn.ReadFromUDP(buf)
	if err != nil {
		return false
	}
	var m announceMsg
	if json.Unmarshal(buf[:n], &m) != nil {
		t.Fatalf("应答报文无法解析: %s", buf[:n])
	}
	return m.Kind == KindReply && m.ID == wantID
}

// waitPeer 轮询节点表，直到出现期望的节点或用尽超时。
func waitPeer(t *testing.T, store *Store, id string, within time.Duration) (Peer, bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		for _, p := range store.Alive(time.Minute) {
			if p.ID == id {
				return p, true
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	return Peer{}, false
}

func TestDiscoveryReceivesAnnounce(t *testing.T) {
	port := freeUDPPort(t)
	store := NewStore("self-id")
	startAgent(t, Options{UDPPort: port, TCPPort: 12345, SelfID: "self-id", Store: store,
		Name: func() string { return "self" }})

	// 模拟另一个节点的公告（旧版本：无 kind 字段）
	rawSend(t, port, announceMsg{Magic: announceMagic, ID: "peer-1", Name: "PEER-PC", TCPPort: 47831})

	p, ok := waitPeer(t, store, "peer-1", 3*time.Second)
	if !ok {
		t.Fatal("3 秒内未发现模拟节点")
	}
	if p.Name != "PEER-PC" || p.Primary() != "127.0.0.1" {
		t.Fatalf("节点字段不符: %+v", p)
	}
}

func TestSelfAnnounceIgnored(t *testing.T) {
	port := freeUDPPort(t)
	store := NewStore("self-id")
	startAgent(t, Options{UDPPort: port, TCPPort: 12345, SelfID: "self-id", Store: store})

	rawSend(t, port, announceMsg{Magic: announceMagic, ID: "self-id", Name: "SELF", TCPPort: 1})
	time.Sleep(300 * time.Millisecond)

	if peers := store.Alive(5 * time.Second); len(peers) != 0 {
		t.Fatalf("自己的公告应被过滤, got %v", peers)
	}
}

// TestAnnounceCarriesCaps 公告带 caps 字段（新→新）；
// 旧版本公告缺字段解析后为空，不得 panic 也不得误判有能力。
func TestAnnounceCarriesCaps(t *testing.T) {
	b, err := json.Marshal(announceMsg{Magic: announceMagic, ID: "x", Name: "X", TCPPort: 1, Caps: []string{CapRich}})
	if err != nil {
		t.Fatal(err)
	}
	var back announceMsg
	if err := json.Unmarshal(b, &back); err != nil || !(Peer{Caps: back.Caps}).Supports(CapRich) {
		t.Fatalf("caps 序列化往返失败: %s", b)
	}
	// 模拟旧版本：JSON 里没有 caps 键。注意用全新变量——生产路径每个
	// 数据报都反序列化到新 announceMsg，不会残留上一包的字段。
	var legacy announceMsg
	if err := json.Unmarshal([]byte(`{"magic":"m","id":"x","name":"X","tcp_port":1}`), &legacy); err != nil {
		t.Fatalf("旧版本公告应可解析: %v", err)
	}
	if len(legacy.Caps) != 0 {
		t.Fatal("旧版本公告 caps 应为空")
	}
	if legacy.Kind != "" {
		t.Fatalf("旧版本公告没有 kind 字段，解析后应为空, got %q", legacy.Kind)
	}
}

// TestCapsUpsertLifecycle 能力记录的生命周期：带 caps 的公告写入，
// 旧版本公告不清空已有记录，会话变化（重启）后作废。
func TestCapsUpsertLifecycle(t *testing.T) {
	store := NewStore("self")
	store.UpsertCaps("p1", "P", "10.0.0.1", 47831, "s1", []string{CapRich})
	if !store.Alive(time.Minute)[0].Supports(CapRich) {
		t.Fatal("公告后应记录能力")
	}
	// 旧版本路径（Upsert，caps=nil）：保留已有能力记录不清空
	store.Upsert("p1", "P", "10.0.0.2", 47831, "s1")
	if !store.Alive(time.Minute)[0].Supports(CapRich) {
		t.Fatal("nil caps 不应清空已有记录")
	}
	// 会话变化 = 进程重启（可能换了版本）：能力作废，等新公告再记
	store.Upsert("p1", "P", "10.0.0.1", 47831, "s2")
	if store.Alive(time.Minute)[0].Supports(CapRich) {
		t.Fatal("重启后旧能力应作废")
	}
}

func TestMultiIPDedupAndPreference(t *testing.T) {
	store := NewStore("self")
	_, lanNet, _ := net.ParseCIDR("192.168.0.0/24")
	store.SetLocalSubnets([]*net.IPNet{lanNet})

	// 同一节点从 ZeroTier 和局域网两个来源广播，应合并为一个节点，
	// 全部地址保留且同网段地址排最前
	store.Upsert("peer-1", "PC", "10.147.17.171", 47831, "s1")
	store.Upsert("peer-1", "PC", "192.168.0.55", 47831, "s1")
	store.Upsert("peer-1", "PC", "10.147.17.171", 47831, "s1") // 重复地址再刷新

	peers := store.Alive(time.Minute)
	if len(peers) != 1 {
		t.Fatalf("多来源应合并为一个节点, got %d", len(peers))
	}
	p := peers[0]
	if len(p.IPs) != 2 {
		t.Fatalf("应保留全部 2 个地址, got %v", p.IPs)
	}
	if p.Primary() != "192.168.0.55" {
		t.Fatalf("优选地址应为同网段的 192.168.0.55, got %v", p.IPs)
	}
	if p.IPs[1] != "10.147.17.171" {
		t.Fatalf("备选地址应为 10.147.17.171, got %v", p.IPs)
	}
}

// 同一指纹的节点会话变化（重启）时应触发回调。
// 双网段场景：本机同时在 ZeroTier 和局域网，对端两个地址都"同网段"，
// 但 192.168（真实局域网）必须恒优先于 10.*（虚拟网段）。
func TestPreferredLANOverVirtualSubnet(t *testing.T) {
	store := NewStore("self")
	_, ztNet, _ := net.ParseCIDR("10.147.17.0/24")
	store.SetLocalSubnets([]*net.IPNet{ztNet})

	store.Upsert("peer-1", "PC", "10.147.17.171", 47831, "s1")
	store.Upsert("peer-1", "PC", "192.168.0.93", 47831, "s1")
	// 让 ZeroTier 地址"更新"，验证 192.168 仍然优先
	store.Upsert("peer-1", "PC", "10.147.17.171", 47831, "s1")

	peers := store.Alive(time.Minute)
	if len(peers) != 1 {
		t.Fatalf("应合并为一个节点, got %d", len(peers))
	}
	if peers[0].Primary() != "192.168.0.93" {
		t.Fatalf("应恒优先 192.168 网段, got %v", peers[0].IPs)
	}
	if peers[0].IPs[1] != "10.147.17.171" {
		t.Fatalf("备选应为 ZeroTier 地址, got %v", peers[0].IPs)
	}
}

func TestRestartCallbackFires(t *testing.T) {
	store := NewStore("self")
	fired := make(chan string, 1)
	store.SetRestartCallback(func(id, name string) { fired <- id })

	store.Upsert("peer-1", "PC", "10.0.0.1", 47831, "s1")
	store.Upsert("peer-1", "PC", "10.0.0.1", 47831, "s1") // 同会话，不触发
	select {
	case id := <-fired:
		t.Fatalf("同会话不应触发重启回调, got %s", id)
	default:
	}
	store.Upsert("peer-1", "PC", "10.0.0.1", 47831, "s2") // 会话变化 → 触发
	select {
	case id := <-fired:
		if id != "peer-1" {
			t.Fatalf("回调 ID 不符: %s", id)
		}
	case <-time.After(time.Second):
		t.Fatal("会话变化未触发重启回调")
	}
}

func TestNoLocalSubnetFallsBackToRecent(t *testing.T) {
	store := NewStore("self") // 未设置本机网段
	store.Upsert("peer-1", "PC", "10.0.0.1", 47831, "s1")
	time.Sleep(5 * time.Millisecond)
	store.Upsert("peer-1", "PC", "10.0.0.2", 47831, "s1")

	peers := store.Alive(time.Minute)
	if len(peers) != 1 || len(peers[0].IPs) != 2 || peers[0].Primary() != "10.0.0.2" {
		t.Fatalf("无同网段候选时首选应为最近活跃地址且保留全部, got %+v", peers)
	}
}

func TestBadMagicIgnored(t *testing.T) {
	port := freeUDPPort(t)
	store := NewStore("self-id")
	startAgent(t, Options{UDPPort: port, TCPPort: 12345, SelfID: "self-id", Store: store})

	rawSend(t, port, announceMsg{Magic: "evil", ID: "peer-x", Name: "X", TCPPort: 1})
	time.Sleep(300 * time.Millisecond)

	if peers := store.Alive(5 * time.Second); len(peers) != 0 {
		t.Fatalf("非法 magic 应被忽略, got %v", peers)
	}
}

// TestProbeOnlyAnsweredWhileDiscoverable 是蓝牙式交互的核心：
// 没点「可被发现」的节点对搜索请求一声不响；开窗后才有单播应答。
func TestProbeOnlyAnsweredWhileDiscoverable(t *testing.T) {
	passivePort := freeUDPPort(t)
	passiveStore := NewStore("passive")
	passive := startAgent(t, Options{
		UDPPort: passivePort, TCPPort: 1111, SelfID: "passive", Store: passiveStore,
		Interval: 100 * time.Millisecond, Name: func() string { return "PASSIVE" },
	})

	seekerStore := NewStore("seeker")
	seeker := startAgent(t, Options{
		UDPPort: freeUDPPort(t), BroadcastPort: passivePort, TCPPort: 2222,
		SelfID: "seeker", Store: seekerStore, Interval: 100 * time.Millisecond,
		Name: func() string { return "SEEKER" },
	})

	seeker.Scan(3 * time.Second)
	time.Sleep(300 * time.Millisecond)
	if peers := seekerStore.Alive(time.Second); len(peers) != 0 {
		t.Fatalf("未开启可被发现的节点不应应答搜索, got %v", peers)
	}
	if got := seeker.Status().Found; got != 0 {
		t.Fatalf("未开窗时发现数应为 0, got %d", got)
	}

	// 被连接方点击「可被发现」→ 搜索方立即能拿到应答
	passive.SetDiscoverable(true, 3*time.Second)
	p, ok := waitPeer(t, seekerStore, "passive", 3*time.Second)
	if !ok {
		t.Fatal("开窗后搜索方仍未发现节点")
	}
	if p.Name != "PASSIVE" || p.TCPPort != 1111 {
		t.Fatalf("应答内容不符: %+v", p)
	}
	if got := seeker.Status().Found; got != 1 {
		t.Fatalf("本次搜索应发现 1 个节点, got %d", got)
	}

	// 被搜索方也应看见"有人在搜我"（可反向配对）
	if _, ok := waitPeer(t, passiveStore, "seeker", 2*time.Second); !ok {
		t.Fatal("被搜索方应记录搜索方，便于反向配对")
	}
}

// TestPingReplyOnlyForPaired 已配对节点的保活才会被应答：
// 陌生指纹 ping 不出任何响应（等价于蓝牙只回应已存链接密钥的设备）。
func TestPingReplyOnlyForPaired(t *testing.T) {
	port := freeUDPPort(t)
	startAgent(t, Options{
		UDPPort: port, TCPPort: 1111, SelfID: "passive", Store: NewStore("passive"),
		IsPaired: func(id string) bool { return id == "friend" },
	})

	readReply := func(conn *net.UDPConn, within time.Duration) bool {
		return expectReply(t, conn, within, "passive")
	}

	stranger := rawSend(t, port, announceMsg{Magic: announceMagic, Kind: KindPing, ID: "stranger", Name: "S", TCPPort: 9})
	if readReply(stranger, 400*time.Millisecond) {
		t.Fatal("未配对节点的 ping 不应被应答")
	}

	friend := rawSend(t, port, announceMsg{Magic: announceMagic, Kind: KindPing, ID: "friend", Name: "F", TCPPort: 9})
	if !readReply(friend, 2*time.Second) {
		t.Fatal("已配对节点的 ping 应被单播应答")
	}
}

// TestKeepaliveKeepsPairedPeersAlive 双方都安静（不广播）时，
// 仅靠单播保活即可维持对方的在线状态——已配对设备不需要再进发现窗口。
func TestKeepaliveKeepsPairedPeersAlive(t *testing.T) {
	portA, portB := freeUDPPort(t), freeUDPPort(t)
	storeA, storeB := NewStore("A"), NewStore("B")

	a := startAgent(t, Options{
		UDPPort: portA, TCPPort: 1111, SelfID: "A", Store: storeA,
		Paired: func() []Target {
			return []Target{{IPs: []string{"127.0.0.1"}, UDPPort: portB}}
		},
		IsPaired: func(id string) bool { return id == "B" },
	})
	startAgent(t, Options{
		UDPPort: portB, TCPPort: 2222, SelfID: "B", Store: storeB,
		IsPaired: func(id string) bool { return id == "A" },
	})

	a.sendKeepalive()
	if _, ok := waitPeer(t, storeB, "A", 2*time.Second); !ok {
		t.Fatal("接收方未从保活 ping 中记住对端")
	}
	if _, ok := waitPeer(t, storeA, "B", 2*time.Second); !ok {
		t.Fatal("发起方未收到保活应答，节点表无法维持")
	}
}

// TestFoundHoldKeepsPeerVisible 主动发现的节点保留 hold 时长：
// 对方窗口一关就不再发包，但用户还要有时间点「配对」。
func TestFoundHoldKeepsPeerVisible(t *testing.T) {
	store := NewStore("self")
	store.UpsertFound("p1", "P", "10.0.0.1", 47831, "s1", nil, 400*time.Millisecond)
	if peers := store.Alive(10 * time.Millisecond); len(peers) != 1 {
		t.Fatal("保留期内的节点应仍然可见")
	}
	time.Sleep(500 * time.Millisecond)
	if peers := store.Alive(10 * time.Millisecond); len(peers) != 0 {
		t.Fatalf("保留期过后应离线, got %v", peers)
	}
}

// TestDiscoverableWindowExpires 窗口到期后状态归零。
func TestDiscoverableWindowExpires(t *testing.T) {
	port := freeUDPPort(t)
	a := startAgent(t, Options{
		UDPPort: port, TCPPort: 1, SelfID: "self", Store: NewStore("self"),
		Interval: 50 * time.Millisecond,
	})
	st := a.SetDiscoverable(true, 120*time.Millisecond)
	if !st.Discoverable || st.DiscoverUntil.IsZero() {
		t.Fatalf("开窗后状态不符: %+v", st)
	}
	time.Sleep(300 * time.Millisecond)
	st = a.Status()
	if st.Discoverable || !st.DiscoverUntil.IsZero() {
		t.Fatalf("窗口到期后应归零: %+v", st)
	}
}

// 下面两个用例才真正验证"窗口到期后不再发包/不再应答"——
// Status() 是现算的，改坏了发送判断它也照样通过。

// TestWindowStopsBroadcasting 窗口期内周期性广播，窗口过期后彻底安静。
func TestWindowStopsBroadcasting(t *testing.T) {
	listenPort := freeUDPPort(t)
	ln := listenRaw(t, listenPort)
	a := startAgent(t, Options{
		UDPPort: freeUDPPort(t), BroadcastPort: listenPort, TCPPort: 1,
		SelfID: "self", Store: NewStore("self"), Interval: 60 * time.Millisecond,
	})

	if n := countPackets(t, ln, 300*time.Millisecond); n != 0 {
		t.Fatalf("没开窗时不应广播, got %d 包", n)
	}
	a.SetDiscoverable(true, 300*time.Millisecond) // 开窗立即发一次
	if n := countPackets(t, ln, 200*time.Millisecond); n == 0 {
		t.Fatal("窗口期内应周期性广播")
	}
	time.Sleep(400 * time.Millisecond)        // 等窗口过期
	countPackets(t, ln, 100*time.Millisecond) // 丢掉过期瞬间可能在途的包
	if n := countPackets(t, ln, 400*time.Millisecond); n != 0 {
		t.Fatalf("窗口过期后不应继续广播, got %d 包", n)
	}
}

// TestProbeIgnoredAfterWindow 窗口过期后不再应答搜索询问。
func TestProbeIgnoredAfterWindow(t *testing.T) {
	port := freeUDPPort(t)
	a := startAgent(t, Options{
		UDPPort: port, TCPPort: 1, SelfID: "passive", Store: NewStore("passive"),
		Interval: 50 * time.Millisecond,
	})
	a.SetDiscoverable(true, 100*time.Millisecond)

	inside := rawSend(t, port, announceMsg{Magic: announceMagic, Kind: KindProbe, ID: "seeker", Name: "S", TCPPort: 9})
	if !expectReply(t, inside, 2*time.Second, "passive") {
		t.Fatal("窗口内应答应搜索")
	}
	time.Sleep(250 * time.Millisecond) // 窗口过期

	outside := rawSend(t, port, announceMsg{Magic: announceMagic, Kind: KindProbe, ID: "seeker", Name: "S", TCPPort: 9})
	if expectReply(t, outside, 400*time.Millisecond, "passive") {
		t.Fatal("窗口过期后不应再应答搜索")
	}
}

// TestHoldOnlyForUnpaired 核心不变量：主动发现的保留期只给未配对节点；
// 已配对节点严格按 TTL 判在线/离线（否则掉线后还会被当成投递目标）。
func TestHoldOnlyForUnpaired(t *testing.T) {
	port := freeUDPPort(t)
	store := NewStore("self")
	startAgent(t, Options{
		UDPPort: port, TCPPort: 1, SelfID: "self", Store: store,
		IsPaired: func(id string) bool { return id == "friend" },
	})

	rawSend(t, port, announceMsg{Magic: announceMagic, Kind: KindReply, ID: "friend", Name: "F", TCPPort: 9})
	if _, ok := waitPeer(t, store, "friend", 2*time.Second); !ok {
		t.Fatal("未记录已配对节点")
	}
	time.Sleep(150 * time.Millisecond) // 超过下面的极小 TTL

	rawSend(t, port, announceMsg{Magic: announceMagic, Kind: KindReply, ID: "stranger", Name: "S", TCPPort: 9})
	if _, ok := waitPeer(t, store, "stranger", 2*time.Second); !ok {
		t.Fatal("未记录新发现的未配对节点")
	}

	alive := store.Alive(50 * time.Millisecond)
	var ids []string
	for _, p := range alive {
		ids = append(ids, p.ID)
	}
	if len(alive) != 1 || alive[0].ID != "stranger" {
		t.Fatalf("已配对节点不应享受保留期（应只剩未配对的 stranger）, got %v", ids)
	}
}

// TestStoreCapDropsNewPeers 节点表有上限：伪造 ID 的报文不能无限撑大节点表。
func TestStoreCapDropsNewPeers(t *testing.T) {
	store := NewStore("self")
	for i := 0; i < maxPeers+20; i++ {
		store.UpsertFound(fmt.Sprintf("p%03d", i), "P", "10.0.0.1", 47831, "s1", nil, time.Minute)
	}
	if got := len(store.Alive(time.Minute)); got != maxPeers {
		t.Fatalf("节点表应封顶 %d, got %d", maxPeers, got)
	}
}

// TestClearHoldAfterPairing 配对成功后要撤掉发现保留期（否则掉线仍显示在线）。
func TestClearHoldAfterPairing(t *testing.T) {
	store := NewStore("self")
	store.UpsertFound("p1", "P", "10.0.0.1", 47831, "s1", nil, time.Minute)
	if peers := store.Alive(time.Nanosecond); len(peers) != 1 {
		t.Fatalf("保留期内应可见, got %v", peers)
	}
	store.ClearHold("p1")
	time.Sleep(20 * time.Millisecond) // 让 lastSeen 超过下面的 TTL
	if peers := store.Alive(10 * time.Millisecond); len(peers) != 0 {
		t.Fatalf("撤掉保留期后应按 TTL 判离线, got %v", peers)
	}
}

// TestBroadcastPortDefault 广播目标端口默认跟随监听端口（生产部署端口一致）。
func TestBroadcastPortDefault(t *testing.T) {
	port := freeUDPPort(t)
	a, err := New(Options{UDPPort: port, TCPPort: 1, SelfID: "self", Store: NewStore("self")})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if a.opts.BroadcastPort != port {
		t.Fatalf("广播端口应默认等于监听端口, got %d", a.opts.BroadcastPort)
	}
}
