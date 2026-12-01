package trust

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadMissingCreatesEmpty(t *testing.T) {
	s, err := Load(filepath.Join(t.TempDir(), "peers.json"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Has("x") {
		t.Fatal("空库不应包含任何记录")
	}
}

func TestAddGetListRemove(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peers.json")
	s, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Add("id-b", "节点B", "ptok-b", "rtok-b"); err != nil {
		t.Fatal(err)
	}
	if err := s.Add("id-a", "节点A", "ptok-a", "rtok-a"); err != nil {
		t.Fatal(err)
	}
	e, ok := s.Get("id-a")
	if !ok || e.Name != "节点A" || e.PairToken != "ptok-a" || e.PeerToken != "rtok-a" {
		t.Fatalf("Get 结果不符: %+v ok=%v", e, ok)
	}
	list := s.List()
	if len(list) != 2 || list[0].ID != "id-a" || list[1].ID != "id-b" {
		t.Fatalf("List 应按 ID 排序: %+v", list)
	}
	// 落盘验证：重新加载应读到相同内容
	s2, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	e2, ok := s2.Get("id-b")
	if !ok || e2.PeerToken != "rtok-b" {
		t.Fatalf("重新加载后记录丢失: %+v", e2)
	}
	if err := s2.Remove("id-b"); err != nil {
		t.Fatal(err)
	}
	if s2.Has("id-b") {
		t.Fatal("Remove 后记录应消失")
	}
	s3, _ := Load(path)
	if s3.Has("id-b") {
		t.Fatal("Remove 应已落盘")
	}
	// 未存在的 Remove 应为 no-op
	if err := s3.Remove("ghost"); err != nil {
		t.Fatalf("Remove 不存在的记录不应报错: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("信任库文件应存在: %v", err)
	}
}

func TestAddOverwrites(t *testing.T) {
	s, _ := Load(filepath.Join(t.TempDir(), "peers.json"))
	s.Add("id", "A", "p1", "r1")
	s.Add("id", "A", "p2", "r2")
	e, _ := s.Get("id")
	if e.PairToken != "p2" || e.PeerToken != "r2" {
		t.Fatalf("重复 Add 应覆盖: %+v", e)
	}
	if len(s.List()) != 1 {
		t.Fatalf("重复 Add 不应产生重复条目")
	}
}

// TestUpdateEndpointPersists 已配对节点记住的对端地址必须落盘：
// 双方都不再广播后，这是单播保活（蓝牙式直连）的唯一依据。
func TestUpdateEndpointPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peers.json")
	s, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Add("p1", "P", "pt", "pr"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Get("p1"); !ok {
		t.Fatal("Add 后应有记录")
	}

	changed, err := s.UpdateEndpoint("p1", []string{"192.168.0.5", "10.0.0.5"}, 47831)
	if err != nil || !changed {
		t.Fatalf("首次记录地址应落盘: changed=%v err=%v", changed, err)
	}
	// 地址没变化时不应反复重写 peers.json（保活是周期性的）
	changed, err = s.UpdateEndpoint("p1", []string{"192.168.0.5", "10.0.0.5"}, 47831)
	if err != nil || changed {
		t.Fatalf("地址未变化时不应重写: changed=%v err=%v", changed, err)
	}

	s2, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	e, ok := s2.Get("p1")
	if !ok || len(e.IPs) != 2 || e.IPs[0] != "192.168.0.5" || e.TCPPort != 47831 {
		t.Fatalf("重新加载后地址丢失: %+v ok=%v", e, ok)
	}

	// 重新配对（Add 覆盖）不应丢掉已验证的地址
	if err := s2.Add("p1", "P", "pt2", "pr2"); err != nil {
		t.Fatal(err)
	}
	e, _ = s2.Get("p1")
	if len(e.IPs) != 2 || e.TCPPort != 47831 {
		t.Fatalf("重新配对应保留地址: %+v", e)
	}

	// 不存在的节点：静默忽略
	if changed, err := s2.UpdateEndpoint("ghost", []string{"1.1.1.1"}, 1); changed || err != nil {
		t.Fatalf("未知节点应静默忽略: changed=%v err=%v", changed, err)
	}

	// 端口 0（旧版本配对请求不带 tcp_port）不得抹掉已记住的端口
	if changed, err := s2.UpdateEndpoint("p1", []string{"192.168.0.9"}, 0); err != nil || !changed {
		t.Fatalf("换 IP 应落盘: changed=%v err=%v", changed, err)
	}
	e, _ = s2.Get("p1")
	if e.TCPPort != 47831 || len(e.IPs) != 1 || e.IPs[0] != "192.168.0.9" {
		t.Fatalf("端口 0 不应覆盖已知端口: %+v", e)
	}
}
