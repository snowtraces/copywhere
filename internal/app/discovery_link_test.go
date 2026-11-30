package app

import (
	"context"
	"net"
	"testing"
	"time"
)

// freeUDPPort 取一个空闲 UDP 端口：发现端口按 UDP 判空闲，
// 不能借 TCP 的空闲端口（两者互不占用，容易撞上别的测试）。
func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

// TestLegacyPairRecordOpensWindow 旧版本 peers.json 里没有对端地址：
// 双方都不再广播后无从重连，所以启动时**自动**开一次发现窗口补齐；
// 一旦从发现层学到地址，就转为单播保活目标。
func TestLegacyPairRecordOpensWindow(t *testing.T) {
	a := newTestApp(t, "node-legacy", freeUDPPort(t), freePort(t))
	if err := a.trust.Add("peer-old", "OLD", "pair-token", "peer-token"); err != nil {
		t.Fatal(err)
	}
	if n := a.missingEndpoints(); n != 1 {
		t.Fatalf("旧记录应计为缺少地址, got %d", n)
	}
	if got := a.pairedTargets(); len(got) != 0 {
		t.Fatalf("没有地址时不应产生保活目标, got %+v", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.startDiscovery(ctx); err != nil {
		t.Fatalf("启动发现服务: %v", err)
	}
	defer func() {
		if ag := a.agent(); ag != nil {
			ag.Close()
		}
	}()

	// 启动即自动开窗：否则两边都不发包，缺的地址永远补不齐
	if st := a.DiscoveryStatus(); !st.Discoverable {
		t.Fatalf("旧配对记录应自动开启发现窗口: %+v", st)
	}

	// 发现层学到地址后由 endpointLoop 写回 peers.json
	a.store.UpsertCaps("peer-old", "OLD", "127.0.0.1", 47831, "s1", nil)
	a.syncPeerEndpoints()

	e, ok := a.trust.Get("peer-old")
	if !ok || len(e.IPs) != 1 || e.IPs[0] != "127.0.0.1" || e.TCPPort != 47831 {
		t.Fatalf("未记住对端地址: %+v", e)
	}
	if n := a.missingEndpoints(); n != 0 {
		t.Fatalf("补齐地址后不应再缺, got %d", n)
	}
	got := a.pairedTargets()
	if len(got) != 1 || len(got[0].IPs) != 1 || got[0].IPs[0] != "127.0.0.1" {
		t.Fatalf("应产生单播保活目标, got %+v", got)
	}
}

// TestSetDiscoverableWithoutAgent 发现服务没起来时（端口被占用等）
// 要给可读错误，而不是静默成功；状态里仍要能看出有多少已配对设备在等保活。
func TestSetDiscoverableWithoutAgent(t *testing.T) {
	a := newTestApp(t, "node-noagent", freeUDPPort(t), freePort(t))
	if err := a.trust.Add("p1", "P", "pt", "pr"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.trust.UpdateEndpoint("p1", []string{"10.0.0.9"}, 47831); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetDiscoverable(true); err == nil {
		t.Fatal("发现服务未启动时应报错")
	}
	if _, err := a.ScanNow(); err == nil {
		t.Fatal("发现服务未启动时应报错")
	}
	if st := a.DiscoveryStatus(); st.Window <= 0 || st.PairedTargets != 1 {
		t.Fatalf("兜底状态应带窗口时长与已配对保活数, got %+v", st)
	}
}

// TestDiscoveryWindows 真起一个发现服务，验证「可被发现 / 搜索节点」窗口状态。
func TestDiscoveryWindows(t *testing.T) {
	a := newTestApp(t, "node-disc", freeUDPPort(t), freePort(t))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.startDiscovery(ctx); err != nil {
		t.Fatalf("启动发现服务: %v", err)
	}
	defer func() {
		if ag := a.agent(); ag != nil {
			ag.Close()
		}
	}()

	st, err := a.SetDiscoverable(true)
	if err != nil {
		t.Fatalf("SetDiscoverable: %v", err)
	}
	if !st.Discoverable || st.DiscoverUntil.IsZero() {
		t.Fatalf("开窗后状态不符: %+v", st)
	}
	if left := time.Until(st.DiscoverUntil); left <= 0 || left > a.cfg.DiscoverWindow() {
		t.Fatalf("窗口剩余时长不符: %s", left)
	}

	st, err = a.ScanNow()
	if err != nil {
		t.Fatalf("ScanNow: %v", err)
	}
	if !st.Scanning || st.ScanUntil.IsZero() {
		t.Fatalf("搜索窗口状态不符: %+v", st)
	}

	if cur := a.DiscoveryStatus(); !cur.Discoverable || !cur.Scanning {
		t.Fatalf("状态查询应同时反映两个窗口: %+v", cur)
	}

	if _, err := a.SetDiscoverable(false); err != nil {
		t.Fatalf("关闭可被发现: %v", err)
	}
	if cur := a.DiscoveryStatus(); cur.Discoverable {
		t.Fatalf("关闭后不应再可被发现: %+v", cur)
	}
}

// TestScanPeersRunsInquiry 命令行搜索走的是询问模式：本进程自己绑定发现端口，
// 结果只来自"可被发现"的节点与 peers.json 里记住的已配对节点。
// （有实例在跑时命令行走 IPC 查节点表，见 cmd/copywhere。）
func TestScanPeersRunsInquiry(t *testing.T) {
	a := newTestApp(t, "node-cli", freeUDPPort(t), freePort(t))

	scanCtx, scanCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer scanCancel()
	start := time.Now()
	// 绑不上端口时 ScanPeers 必须返回 error（不能静默给出空列表）
	peers, err := ScanPeers(scanCtx, a.cfg)
	if err != nil {
		t.Fatalf("ScanPeers: %v", err)
	}
	if time.Since(start) < 300*time.Millisecond {
		t.Fatal("ScanPeers 应等搜索窗口走完再返回")
	}
	if len(peers) != 0 {
		t.Fatalf("无人开窗时不应发现节点, got %+v", peers)
	}
}
