package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "sub", "messages.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func msg(id string, ts int64, name, detail string) Message {
	return Message{
		ID: id, TS: ts, Date: "2026-11-30", Time: "10:00:00",
		Name: name, Detail: detail, Status: "成功",
	}
}

func TestInsertAndRecentOrder(t *testing.T) {
	st := newStore(t)

	// 乱序写入，读出来必须按时间升序
	for _, m := range []Message{
		msg("b", 20, "b.txt", "second"),
		msg("a", 10, "a.txt", "first"),
		msg("c", 30, "c.txt", "third"),
	} {
		ok, err := st.Insert(m)
		if err != nil {
			t.Fatalf("Insert(%s): %v", m.ID, err)
		}
		if !ok {
			t.Fatalf("Insert(%s) 首次写入应返回 true", m.ID)
		}
	}

	list, err := st.Recent(0, 10)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("Recent 条数 = %d，期望 3", len(list))
	}
	if list[0].ID != "a" || list[1].ID != "b" || list[2].ID != "c" {
		t.Fatalf("Recent 顺序错误: %v", []string{list[0].ID, list[1].ID, list[2].ID})
	}

	// 同 ID 重复写入被忽略
	ok, err := st.Insert(msg("a", 10, "a.txt", "first"))
	if err != nil {
		t.Fatalf("重复 Insert: %v", err)
	}
	if ok {
		t.Fatal("重复 ID 的 Insert 应返回 false")
	}
	if n, _ := st.Count(); n != 3 {
		t.Fatalf("重复写入后条数 = %d，期望 3", n)
	}
}

func TestRecentLimitKeepsNewest(t *testing.T) {
	st := newStore(t)
	for i := int64(1); i <= 10; i++ {
		if _, err := st.Insert(msg(string(rune('a'+i)), i, "f.txt", "")); err != nil {
			t.Fatalf("Insert: %v", err)
		}
	}
	list, err := st.Recent(0, 3)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("Recent(limit=3) 条数 = %d", len(list))
	}
	// 升序返回，且是最新的三条
	if list[0].TS != 8 || list[2].TS != 10 {
		t.Fatalf("Recent 窗口错误: %d..%d", list[0].TS, list[2].TS)
	}
}

func TestBaselineHidesButKeeps(t *testing.T) {
	st := newStore(t)
	if _, err := st.Insert(msg("old", 100, "old.txt", "旧消息")); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if _, err := st.Insert(msg("new", 300, "new.txt", "新消息")); err != nil {
		t.Fatalf("Insert: %v", err)
	}

	if err := st.SetBaseline(200); err != nil {
		t.Fatalf("SetBaseline: %v", err)
	}
	base, err := st.Baseline()
	if err != nil {
		t.Fatalf("Baseline: %v", err)
	}
	if base != 200 {
		t.Fatalf("Baseline = %d，期望 200", base)
	}

	visible, err := st.Recent(base, 100)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(visible) != 1 || visible[0].ID != "new" {
		t.Fatalf("基线之后应只剩 new，实际 %+v", visible)
	}

	// 关键语义：清屏不删消息，全库仍有两条
	if n, _ := st.Count(); n != 2 {
		t.Fatalf("SetBaseline 后条数 = %d，期望 2（清屏不删除消息）", n)
	}
	all, err := st.All(10)
	if err != nil {
		t.Fatalf("All: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("All 条数 = %d，期望 2", len(all))
	}
}

func TestBaselinePersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "messages.db")

	st, err := Open(p)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := st.SetBaseline(12345); err != nil {
		t.Fatalf("SetBaseline: %v", err)
	}
	_ = st.Close()

	st2, err := Open(p)
	if err != nil {
		t.Fatalf("重新 Open: %v", err)
	}
	defer func() { _ = st2.Close() }()
	base, err := st2.Baseline()
	if err != nil {
		t.Fatalf("Baseline: %v", err)
	}
	if base != 12345 {
		t.Fatalf("重开后 Baseline = %d，期望 12345", base)
	}
}

func TestSearchCoversAllMessages(t *testing.T) {
	st := newStore(t)
	rows := []Message{
		{ID: "1", TS: 1, Date: "2026-11-30", Name: "季度报告.docx", Detail: `D:\接收\季度报告.docx`, Peer: "Alice"},
		{ID: "2", TS: 2, Date: "2026-11-30", Name: "截图.png", Detail: `C:\照片\截图.png`, Peer: "Bob"},
		{ID: "3", TS: 3, Date: "2026-11-29", Name: "note", Detail: "会议纪要：季度复盘", Text: true, Peer: "Carol"},
	}
	for _, m := range rows {
		if _, err := st.Insert(m); err != nil {
			t.Fatalf("Insert: %v", err)
		}
	}
	// 清屏后搜索仍然要能找到基线之前的内容
	if err := st.SetBaseline(2); err != nil {
		t.Fatalf("SetBaseline: %v", err)
	}

	got, err := st.Search("季度", 0)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("搜索「季度」条数 = %d，期望 2（含清屏前消息）", len(got))
	}
	if got[0].TS != 1 || got[1].TS != 3 {
		t.Fatalf("搜索结果应按时间升序: %v", []int64{got[0].TS, got[1].TS})
	}

	// 大小写不敏感（ASCII）
	if got, _ := st.Search("NOTE", 0); len(got) != 1 || got[0].ID != "3" {
		t.Fatalf("大小写不敏感搜索失败: %+v", got)
	}

	// 按节点搜索
	if got, _ := st.Search("bob", 0); len(got) != 1 || got[0].ID != "2" {
		t.Fatalf("按节点搜索失败: %+v", got)
	}

	// 按日期搜索
	if got, _ := st.Search("2026-11-29", 0); len(got) != 1 || got[0].ID != "3" {
		t.Fatalf("按日期搜索失败: %+v", got)
	}

	// 无匹配为空
	if got, _ := st.Search("不存在的内容", 0); len(got) != 0 {
		t.Fatalf("无匹配应返回空，实际 %+v", got)
	}

	// 空查询返回 nil（前端不该把空关键字当搜索）
	if got, _ := st.Search("   ", 0); got != nil {
		t.Fatalf("空查询应返回 nil，实际 %+v", got)
	}
}

func TestSearchEscapesWildcards(t *testing.T) {
	st := newStore(t)
	if _, err := st.Insert(msg("1", 1, "100%完成.txt", "")); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if _, err := st.Insert(msg("2", 2, "100完成.txt", "")); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	got, err := st.Search("100%", 0)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got) != 1 || got[0].ID != "1" {
		t.Fatalf("LIKE 通配符未转义，匹配到 %d 条", len(got))
	}
}

func TestFavoritesSurviveBaseline(t *testing.T) {
	st := newStore(t)
	if _, err := st.Insert(msg("a", 10, "a.txt", "")); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if _, err := st.Insert(msg("b", 20, "b.txt", "")); err != nil {
		t.Fatalf("Insert: %v", err)
	}

	if err := st.SetFavorite("a", ""); err != nil {
		t.Fatalf("SetFavorite: %v", err)
	}
	// 清屏：时间线里都不显示了，但收藏必须留着
	if err := st.SetBaseline(99); err != nil {
		t.Fatalf("SetBaseline: %v", err)
	}
	favs, err := st.Favorites()
	if err != nil {
		t.Fatalf("Favorites: %v", err)
	}
	if len(favs) != 1 || favs[0].ID != "a" || !favs[0].Fav {
		t.Fatalf("收藏在清屏后应保留: %+v", favs)
	}

	// 取消收藏
	if err := st.ClearFavorite("a"); err != nil {
		t.Fatalf("ClearFavorite: %v", err)
	}
	if favs, _ := st.Favorites(); len(favs) != 0 {
		t.Fatalf("取消收藏后应为空: %+v", favs)
	}

	// 对不存在的消息操作应报错
	if err := st.SetFavorite("nope", ""); err == nil {
		t.Fatal("对不存在的消息 SetFavorite 应报错")
	}
}

func TestNoCapacityLimit(t *testing.T) {
	// 库不设条数上限：写进去多少就该留多少（含收藏），不做任何自动裁剪。
	st := newStore(t)
	const total = 5000
	list := make([]Message, 0, total)
	for i := 0; i < total; i++ {
		list = append(list, Message{
			ID: fmt.Sprintf("m%05d", i), TS: int64(i + 1),
			Date: "2026-11-30", Name: "f.txt",
		})
	}
	n, err := st.UpsertMany(list)
	if err != nil {
		t.Fatalf("UpsertMany: %v", err)
	}
	if n != total {
		t.Fatalf("写入 %d 条，期望 %d", n, total)
	}
	if got, _ := st.Count(); got != total {
		t.Fatalf("Count = %d，期望 %d（不设上限）", got, total)
	}
	// limit<=0 = 不限条数
	all, err := st.Recent(0, 0)
	if err != nil {
		t.Fatalf("Recent(不限): %v", err)
	}
	if len(all) != total {
		t.Fatalf("Recent(0,0) 返回 %d 条，期望 %d", len(all), total)
	}
	// 收藏也不设上限
	for _, i := range []int{0, 100, total - 1} {
		if err := st.SetFavorite(list[i].ID, ""); err != nil {
			t.Fatalf("SetFavorite: %v", err)
		}
	}
	if favs, _ := st.Favorites(); len(favs) != 3 {
		t.Fatalf("Favorites 条数 = %d，期望 3", len(favs))
	}
}

func TestUpsertManySkipsDuplicates(t *testing.T) {
	st := newStore(t)
	list := []Message{
		{ID: "x", TS: 1, Name: "x.txt"},
		{ID: "y", TS: 2, Name: "y.txt"},
		{ID: "", TS: 3, Name: "无 id 应跳过"},
	}
	n, err := st.UpsertMany(list)
	if err != nil {
		t.Fatalf("UpsertMany: %v", err)
	}
	if n != 2 {
		t.Fatalf("迁移写入 %d 条，期望 2", n)
	}
	// 再来一次：全部命中去重
	n, err = st.UpsertMany(list)
	if err != nil {
		t.Fatalf("重复 UpsertMany: %v", err)
	}
	if n != 0 {
		t.Fatalf("重复迁移应写入 0 条，实际 %d", n)
	}
}

func TestInsertTruncatesLongDetail(t *testing.T) {
	st := newStore(t)
	long := strings.Repeat("字", MaxDetailRunes+50)
	if _, err := st.Insert(msg("1", 1, "long.txt", long)); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	all, _ := st.All(1)
	if n := len([]rune(all[0].Detail)); n != MaxDetailRunes {
		t.Fatalf("正文裁剪后字符数 = %d，期望 %d", n, MaxDetailRunes)
	}
}

func TestOpenRejectsEmptyPath(t *testing.T) {
	if _, err := Open("  "); err == nil {
		t.Fatal("空路径应报错")
	}
}
