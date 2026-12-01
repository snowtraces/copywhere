// Package discovery 实现基于 UDP 的局域网节点发现，交互方式对齐蓝牙：
//
//   - 平时**不广播**：只有用户点了「可被发现」的节点才在窗口期（默认 30s）内
//     周期性广播公告，窗口结束立即安静下来；
//   - 主动方点「搜索节点」后向全网发出询问（probe），只有处于可被发现窗口的
//     节点才单播应答（reply）——没开窗口的节点一声不响，不会互相打扰；
//   - **已配对的节点不需要发现**：彼此记得对方的地址（peers.json），靠低频
//     单播保活（ping/reply）维持在线状态，等价于蓝牙的"已配对设备直接重连"。
//
// 节点身份用稳定指纹（Windows MachineGuid 派生，见 app.nodeFingerprint）标识：
// 同一台机器无论从几个网卡/几个网络广播、重启多少次，指纹都不变，
// 因此对端能把它的全部来源地址合并到同一个节点上。
//
// 地址策略：节点的所有已知 IP 全部保留并全部展示（不做提前去重），
// 仅做排序——与本机同网段的直连地址排前面；发送方依次尝试，任一可达即可，
// 避免优选路径失效时与节点失联。长期（staleIPAfter）无公告的地址才剔除。
package discovery

import (
	"crypto/rand"
	"encoding/hex"
	"log"
	"net"
	"sort"
	"strings"
	"sync"
	"time"
)

const announceMagic = "copywhere-a1"

// staleIPAfter 是节点地址自最近一次公告起的最长保留时间，
// 超过后从候选地址中剔除（防止一直往已经不通的地址上撞）。
const staleIPAfter = 5 * time.Minute

// maxPeers 是节点表上限。正常局域网远达不到；留这个上限是为了挡住
// "伪造大量假 ID 的发现报文"把表撑爆（每次快照都要全表排序）。
const maxPeers = 200

// Peer 是一个已发现节点的快照。
type Peer struct {
	ID       string    `json:"id"`   // 稳定节点指纹
	Name     string    `json:"name"` // 节点显示名
	IPs      []string  `json:"ips"`  // 全部已知地址，优选排序（同网段直连优先）
	TCPPort  int       `json:"tcp_port"`
	Caps     []string  `json:"caps,omitempty"` // 对端公告的能力（见 Cap* 常量）
	LastSeen time.Time `json:"-"`
}

// 节点能力标识：新版本在公告中携带，旧版本（无 caps 字段）解析后为空，
// 发送方据此自动降级——能力协商天然向后兼容，无需版本号比对。
const (
	CapRich = "rich" // 支持 type="rich" 富文本（HTML/RTF）同步
)

// Primary 返回优选地址（IPs[0]）。
func (p Peer) Primary() string {
	if len(p.IPs) > 0 {
		return p.IPs[0]
	}
	return ""
}

// Supports 返回节点是否公告了指定能力（旧版本节点恒为 false，
// 发送方据此降级到双方都能处理的内容类型）。
func (p Peer) Supports(capName string) bool {
	for _, c := range p.Caps {
		if c == capName {
			return true
		}
	}
	return false
}

// peerEntry 汇合同一节点的全部来源地址。
type peerEntry struct {
	name      string
	tcpPort   int
	ips       map[string]time.Time
	lastSeen  time.Time
	holdUntil time.Time // 主动发现（搜索/被搜索/应答）带来的额外保留期
	online    bool
	session   string   // 对端进程会话（每次启动随机），变化即对端重启
	caps      []string // 对端公告的能力；旧版本为空
}

// Store 是线程安全的节点表。
type Store struct {
	mu        sync.Mutex
	self      string
	peers     map[string]*peerEntry
	localNets []*net.IPNet
	restartCb func(id, name string) // 节点重启（会话变化）回调
	capLogAt  time.Time             // 节点表满提示的节流时刻
}

// NewStore 创建节点表；selfID（本机指纹）用于过滤自己的公告。
func NewStore(selfID string) *Store {
	return &Store{self: selfID, peers: make(map[string]*peerEntry)}
}

// SetLocalSubnets 设置本机网段，用于优选与本地直连同网段的节点地址。
func (s *Store) SetLocalSubnets(nets []*net.IPNet) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.localNets = nets
}

// SetRestartCallback 注册节点重启回调：同一指纹的节点以新会话出现（即对端
// 进程重启）时触发一次。发送方借此解除对该节点的暂停发送等状态。
func (s *Store) SetRestartCallback(fn func(id, name string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.restartCb = fn
}

// Upsert 记录/刷新一个节点的某个来源地址；session 为对端进程会话标识。
func (s *Store) Upsert(id, name, ip string, port int, session string) {
	s.UpsertCaps(id, name, ip, port, session, nil)
}

// UpsertCaps 与 Upsert 相同，额外记录对端公告的能力列表（caps）。
// caps 为 nil 表示来源不认识该字段（旧版本公告），保留已有记录不清空。
func (s *Store) UpsertCaps(id, name, ip string, port int, session string, caps []string) {
	s.upsert(id, name, ip, port, session, caps, 0)
}

// UpsertFound 记录一次**主动发现**得到的节点（搜索应答、询问、窗口期公告）：
// 与 UpsertCaps 的区别是额外延长 hold 的保留期——对方窗口一关就不再发包，
// 但用户还需要时间在设备坞里点「配对」，不能 12 秒后就从列表里消失。
func (s *Store) UpsertFound(id, name, ip string, port int, session string, caps []string, hold time.Duration) {
	s.upsert(id, name, ip, port, session, caps, hold)
}

func (s *Store) upsert(id, name, ip string, port int, session string, caps []string, hold time.Duration) {
	if id == "" || id == s.self {
		return
	}
	now := time.Now()
	s.mu.Lock()
	e := s.peers[id]
	if e == nil {
		// 上限用来挡住伪造 ID 的报文把节点表撑爆（见 maxPeers）。
		if len(s.peers) >= maxPeers {
			s.mu.Unlock()
			s.logTooMany()
			return
		}
		e = &peerEntry{ips: make(map[string]time.Time), online: true}
		s.peers[id] = e
		log.Printf("发现新节点 %q（%s:%d，指纹 %s…）", name, ip, port, shortID(id))
	} else if ip != "" {
		if _, seen := e.ips[ip]; !seen {
			log.Printf("节点 %q 新增地址 %s（现共 %d 个地址）", e.name, ip, len(e.ips)+1)
		}
	}
	if name != "" && e.name != name {
		if e.name != "" {
			log.Printf("节点 %s 更名: %q → %q", shortID(id), e.name, name)
		}
		e.name = name
	}
	// 会话变化 = 同一指纹的节点进程重启
	if session != "" && e.session != "" && e.session != session {
		log.Printf("节点 %q 已重启（会话变化）", e.name)
		e.caps = nil // 旧记录的能力作废：重启后可能是旧版本
		if s.restartCb != nil {
			cb := s.restartCb
			name := e.name // 锁内取值：解锁后 e.name 可能被并发 Upsert 改写
			s.mu.Unlock()  // 回调在锁外执行，避免死锁
			cb(id, name)
			s.mu.Lock()
		}
	}
	if session != "" {
		e.session = session
	}
	if caps != nil {
		e.caps = caps
	}
	// 端口 0 表示来源不知道（例如配对请求只带 IP）：不要覆盖已知端口。
	if port > 0 {
		e.tcpPort = port
	}
	e.lastSeen = now
	if hold > 0 {
		if until := now.Add(hold); until.After(e.holdUntil) {
			e.holdUntil = until
		}
	}
	if ip != "" {
		e.ips[ip] = now
	}
	s.mu.Unlock()
}

// ClearHold 取消"主动发现"带来的额外保留期。节点刚转为已配对时调用：
// 之后严格按 TTL 判定在线/离线，掉线要能被及时判出来，不能因为一次搜索
// 就把它当成 2 分钟"还在线"的投递目标。
func (s *Store) ClearHold(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.peers[id]; e != nil {
		e.holdUntil = time.Time{}
	}
}

// logTooMany 在节点表达到上限时节流提示：伪造报文刷表时日志也不能跟着爆。
func (s *Store) logTooMany() {
	s.mu.Lock()
	if time.Since(s.capLogAt) < 30*time.Second {
		s.mu.Unlock()
		return
	}
	s.capLogAt = time.Now()
	s.mu.Unlock()
	log.Printf("节点表已达上限 %d，忽略新的发现来源（若同网段有异常设备在刷包，可忽略本条）", maxPeers)
}

// isPreferredLAN 是否为真实局域网网段（192.168.*），恒优先于虚拟/中继网段（如 ZeroTier 的 10.*）。
func isPreferredLAN(ip string) bool {
	return strings.HasPrefix(ip, "192.168.")
}

// Alive 返回 TTL 内仍然在线的节点，按名称排序。
// 每个节点的全部地址都保留：同网段直连地址按最近活跃排前，其余地址随后；
// 超过 staleIPAfter 无公告的地址会被剔除并记录日志。
//
// 主动发现（UpsertFound）过的节点在 holdUntil 之前也视为在线——对端窗口关闭后
// 不再发包，但用户还要有时间在设备坞里点「配对」。
func (s *Store) Alive(ttl time.Duration) []Peer {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var out []Peer
	for id, e := range s.peers {
		fresh := now.Sub(e.lastSeen) <= ttl || now.Before(e.holdUntil)
		if e.online && !fresh {
			log.Printf("节点 %q 已离线（超过 %s 未收到公告/保活消息）", e.name, ttl.Round(time.Second))
		}
		if fresh && !e.online {
			log.Printf("节点 %q 重新上线（%s:%d）", e.name, e.Primary(), e.tcpPort)
		}
		e.online = fresh

		// 剔除长期无公告的地址
		for ip, t := range e.ips {
			if now.Sub(t) > staleIPAfter {
				delete(e.ips, ip)
				log.Printf("节点 %q 移除失效地址 %s（超过 %s 无公告）", e.name, ip, staleIPAfter)
			}
		}

		if !fresh || len(e.ips) == 0 {
			continue
		}

		// 排序：按优先级评分降序，同分按最近活跃倒序。
		// 评分：192.168.* = 3（真实局域网，恒优先于虚拟网段），
		//       与本机同网段 = 2，其余 = 0。
		type scoredIP struct {
			ip    string
			t     time.Time
			score int
		}
		var list []scoredIP
		for ip, t := range e.ips {
			score := 0
			if s.inLocalSubnet(ip) {
				score = 2
			}
			if isPreferredLAN(ip) {
				score = 3
			}
			list = append(list, scoredIP{ip, t, score})
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].score != list[j].score {
				return list[i].score > list[j].score
			}
			return list[i].t.After(list[j].t)
		})
		ips := make([]string, 0, len(list))
		for _, x := range list {
			ips = append(ips, x.ip)
		}

		out = append(out, Peer{
			ID:       id,
			Name:     e.name,
			IPs:      ips,
			TCPPort:  e.tcpPort,
			Caps:     append([]string(nil), e.caps...),
			LastSeen: e.lastSeen,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (s *Store) inLocalSubnet(ipStr string) bool {
	ip := net.ParseIP(ipStr).To4()
	if ip == nil {
		return false
	}
	for _, n := range s.localNets {
		if n == nil || len(n.Mask) != 4 {
			continue
		}
		if ip.Mask(n.Mask).Equal(n.IP.To4()) {
			return true
		}
	}
	return false
}

// shortID 返回指纹的前 8 位，用于日志展示。
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// Primary 返回节点最近一次使用的地址（旧字段兼容辅助）。
func (e *peerEntry) Primary() string {
	best, bestT := "", time.Time{}
	for ip, t := range e.ips {
		if t.After(bestT) {
			best, bestT = ip, t
		}
	}
	return best
}

// 报文类型。旧版本（v0.6.x 及更早）的公告没有 kind 字段，解析后为空串，
// 按"公告"处理即可——它们仍在无差别广播，本机照样能看见（只收不发）。
const (
	KindAnnounce = "announce" // 可被发现窗口内的广播公告
	KindProbe    = "probe"    // 搜索方发出的询问（广播）
	KindReply    = "reply"    // 可被发现方对询问/保活的单播应答
	KindPing     = "ping"     // 已配对节点之间的单播保活
)

type announceMsg struct {
	Magic   string   `json:"magic"`
	Kind    string   `json:"kind,omitempty"` // 空 = 旧版本公告（等价于 announce）
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	TCPPort int      `json:"tcp_port"`
	Session string   `json:"session"`        // 进程会话，重启即变化
	Caps    []string `json:"caps,omitempty"` // 本机能力，旧版本忽略该字段
}

// randSession 生成随机会话标识。
func randSession() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// broadcastAddrs 计算本机各 IPv4 网段的定向广播地址。
func broadcastAddrs(port int) []*net.UDPAddr {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []*net.UDPAddr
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
			if ip4 == nil || len(ipn.Mask) != 4 {
				continue
			}
			b := make(net.IP, 4)
			for i := 0; i < 4; i++ {
				b[i] = ip4[i] | ^ipn.Mask[i]
			}
			key := b.String()
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, &net.UDPAddr{IP: b, Port: port})
		}
	}
	return out
}
