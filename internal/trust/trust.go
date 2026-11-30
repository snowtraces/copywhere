// Package trust 维护配对节点的独立令牌列表（peers.json），与 config.json 的
// 共享 token 完全分离：config token 不被配对读写，仅作为旧版兼容回退。
//
// 每个已配对节点两条令牌：
//   - PairToken：本节点为该对端签发的令牌，对端发来内容时应携带它；
//   - PeerToken：对端为本节点签发的令牌，本节点向对端发送时应携带它。
//
// 单独吊销（解除配对）即从列表删除，立即双向失效，无需改动 config token。
package trust

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Entry 是一个已配对节点的记录。
type Entry struct {
	Name      string    `json:"name"`       // 配对时的节点名（仅展示用）
	PairToken string    `json:"pair_token"` // 本节点签发给该对端的令牌
	PeerToken string    `json:"peer_token"` // 该对端签发给本节点的令牌
	PairedAt  time.Time `json:"paired_at"`

	// IPs / TCPPort 是最近一次见到的对端地址，用于**已配对节点的单播保活**：
	// 双方都不再广播后，只能靠记住的地址互相 ping（蓝牙式"已配对直接重连"）。
	// 旧版本配对记录没有这两个字段，首次启动时退回临时发现窗口补齐。
	IPs     []string `json:"ips,omitempty"`
	TCPPort int      `json:"tcp_port,omitempty"`
}

// Paired 是带节点指纹的列表视图。
type Paired struct {
	ID string `json:"id"`
	Entry
}

// Store 是线程安全的配对令牌列表，持久化为单个 JSON 文件。
type Store struct {
	mu      sync.Mutex
	path    string
	entries map[string]Entry
}

// New 返回一个空的信任库（不读盘），用于 Load 失败时的内存兜底。
func New(path string) *Store {
	return &Store{path: path, entries: map[string]Entry{}}
}

// Load 读取信任库；文件不存在时返回空库。
func Load(path string) (*Store, error) {
	s := &Store{path: path, entries: map[string]Entry{}}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &s.entries); err != nil {
		return nil, err
	}
	return s, nil
}

// Get 返回指定节点的配对记录。
func (s *Store) Get(id string) (Entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[id]
	return e, ok
}

// Has 判断节点是否已配对。
func (s *Store) Has(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.entries[id]
	return ok
}

// Add 新增/覆盖一条配对记录并立即落盘。
// 同一节点重新配对时保留上次记下的地址：那是已验证可达的路径，不必再等发现。
func (s *Store) Add(id, name, pairToken, peerToken string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.entries[id]
	s.entries[id] = Entry{
		Name: name, PairToken: pairToken, PeerToken: peerToken,
		PairedAt: time.Now(), IPs: old.IPs, TCPPort: old.TCPPort,
	}
	return s.save()
}

// UpdateEndpoint 记住对端最近一次可达的地址（发现层解析出来的全部 IP 与传输端口），
// 已配对节点之后靠它单播保活。地址没变化时不写盘——保活是周期性的，
// 不能每 5 秒重写一次 peers.json。changed 表示是否真的落盘。
func (s *Store) UpdateEndpoint(id string, ips []string, tcpPort int) (changed bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[id]
	if !ok {
		return false, nil
	}
	// 端口 0 表示来源不知道端口（旧版本配对请求不带 tcp_port）：
	// 保留已记住的端口，别把可用的连接信息抹掉。
	if tcpPort <= 0 {
		tcpPort = e.TCPPort
	}
	if e.TCPPort == tcpPort && sameStrings(e.IPs, ips) {
		return false, nil
	}
	e.IPs = append([]string(nil), ips...)
	e.TCPPort = tcpPort
	s.entries[id] = e
	return true, s.save()
}

// sameStrings 比较两个字符串切片是否等值（顺序敏感：地址本身已按优选排序）。
func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Remove 删除一条配对记录（吊销）并立即落盘。
func (s *Store) Remove(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.entries[id]; !ok {
		return nil
	}
	delete(s.entries, id)
	return s.save()
}

// List 返回全部配对记录（按 ID 排序）。
func (s *Store) List() []Paired {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Paired, 0, len(s.entries))
	for id, e := range s.entries {
		out = append(out, Paired{ID: id, Entry: e})
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].ID < out[j-1].ID; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// save 原子写盘（临时文件 + 改名），调用方须持有 s.mu。
func (s *Store) save() error {
	data, err := json.MarshalIndent(s.entries, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
