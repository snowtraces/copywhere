package wailsui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"copywhere/internal/config"
	"copywhere/internal/panel"
	"copywhere/internal/record"
)

// newTestService 造一个绑定到临时目录的服务（消息库落在 tempdir 里）。
func newMessageTestService(t *testing.T) (*Service, *panel.Bus) {
	t.Helper()
	dir := t.TempDir()
	cfg, err := config.Default()
	if err != nil {
		t.Fatalf("config.Default: %v", err)
	}
	cfg.Path = filepath.Join(dir, "config.json")
	bus := panel.NewBus()
	svc := NewService(newFakeCore(), cfg, cfg.Path, bus)
	t.Cleanup(svc.Close)
	return svc, bus
}

func TestMessagesFilePath(t *testing.T) {
	custom := filepath.Join(t.TempDir(), "config.json")
	if got, want := messagesFilePath(custom), filepath.Join(filepath.Dir(custom), "messages.db"); got != want {
		t.Fatalf("messagesFilePath(%q) = %q, want %q", custom, got, want)
	}

	home, _ := os.UserHomeDir()
	if got, want := messagesFilePath(""), filepath.Join(home, ".copywhere", "messages.db"); got != want {
		t.Fatalf("messagesFilePath(\"\") = %q, want %q", got, want)
	}
	// 旧 JSON 文件路径只用于迁移，必须仍在同一目录
	if got, want := legacyFilePath(custom, legacyFeedName), filepath.Join(filepath.Dir(custom), "feed.json"); got != want {
		t.Fatalf("legacyFilePath = %q, want %q", got, want)
	}
}

func TestDeriveTS(t *testing.T) {
	got := deriveTS(panel.FileView{Date: "2026-11-13", Time: "10:00:00"})
	want := time.Date(2026, 11, 13, 10, 0, 0, 0, time.Local).UnixMilli()
	if got != want {
		t.Fatalf("deriveTS = %d, want %d", got, want)
	}
	// 只有日期
	if ts := deriveTS(panel.FileView{Date: "2026-11-13"}); ts != time.Date(2026, 11, 13, 0, 0, 0, 0, time.Local).UnixMilli() {
		t.Fatalf("只有日期时 deriveTS = %d", ts)
	}
	// 完全无法解析：0（排在最前，不影响新消息）
	if ts := deriveTS(panel.FileView{}); ts != 0 {
		t.Fatalf("空记录 deriveTS = %d, want 0", ts)
	}
	if ts := deriveTS(panel.FileView{Date: "不是日期"}); ts != 0 {
		t.Fatalf("非法日期 deriveTS = %d, want 0", ts)
	}
}

func TestViewStoreRoundTrip(t *testing.T) {
	r := panel.FileView{
		Date: "2026-11-30", Time: "09:30:15", In: true, Peer: "Alice",
		Name: "报告.docx", Size: 1024, Status: "成功", Detail: `D:\接收\报告.docx`,
		Path: `D:\接收\报告.docx`, Fav: true,
	}
	m := viewToStore(r)
	if m.TS == 0 {
		t.Fatal("viewToStore 应根据 date+time 补出 TS")
	}
	if m.ID == "" {
		t.Fatal("viewToStore 应派生 ID")
	}
	back := storeToView(m)
	if back.ID != m.ID || back.TS != m.TS || back.Name != r.Name || !back.In || !back.Fav || back.Text {
		t.Fatalf("转换后字段不一致: %+v", back)
	}
}

func TestServiceStartsEmptyAndPersistsRecords(t *testing.T) {
	svc, _ := newMessageTestService(t)
	if got := len(svc.Records()); got != 0 {
		t.Fatalf("首次启动时间线应为空，实际 %d 条", got)
	}

	svc.appendFeedRecord(panel.FileView{TS: time.Now().UnixMilli(), Name: "a.txt", Size: 1})
	svc.appendFeedRecord(panel.FileView{TS: time.Now().UnixMilli() + 1, Name: "b.txt", Size: 2})
	recs := svc.Records()
	if len(recs) != 2 {
		t.Fatalf("Records() = %d 条，期望 2", len(recs))
	}
	if recs[0].ID == "" || recs[1].ID == "" {
		t.Fatal("Records() 里的记录必须有 ID")
	}

	// 重复写入同一条（同 ID）不应重复出现在时间线
	svc.appendFeedRecord(recs[0])
	if got := len(svc.Records()); got != 2 {
		t.Fatalf("重复记录应去重，实际 %d 条", got)
	}

	// 换一个服务实例（同一目录）验证已经落库
	cfgPath := svc.cfgPath
	cfg := svc.cfg
	bus := panel.NewBus()
	svc2 := NewService(newFakeCore(), cfg, cfgPath, bus)
	defer svc2.Close()
	if got := len(svc2.Records()); got != 2 {
		t.Fatalf("重开后 Records() = %d 条，期望 2（应来自 SQLite）", got)
	}
	// 消息库文件必须真实存在
	if _, err := os.Stat(messagesFilePath(cfgPath)); err != nil {
		t.Fatalf("messages.db 不存在: %v", err)
	}
}

func TestClearFeedOnlyMovesBaseline(t *testing.T) {
	svc, bus := newMessageTestService(t)
	now := time.Now().UnixMilli()
	svc.appendFeedRecord(panel.FileView{TS: now, Name: "旧消息.txt", Size: 1, Detail: "季度报告内容"})
	bus.AddFile(record.File{Time: time.Now(), Name: "总线.txt"})
	if got := len(svc.Records()); got != 1 {
		t.Fatalf("清屏前时间线 = %d 条，期望 1", got)
	}

	hidden, err := svc.ClearFeed()
	if err != nil {
		t.Fatalf("ClearFeed: %v", err)
	}
	if hidden != 1 {
		t.Fatalf("ClearFeed 隐藏条数 = %d，期望 1", hidden)
	}
	if got := len(svc.Records()); got != 0 {
		t.Fatalf("清屏后时间线应为空，实际 %d 条", got)
	}
	if got := len(bus.Files()); got != 0 {
		t.Fatalf("清屏后总线缓存应清空，实际 %d 条", got)
	}

	// 关键语义：消息没有被删除，搜索仍然找得到
	got, err := svc.SearchMessages("季度", 0)
	if err != nil {
		t.Fatalf("SearchMessages: %v", err)
	}
	if len(got) != 1 || got[0].Name != "旧消息.txt" {
		t.Fatalf("清屏后仍应能搜到历史消息: %+v", got)
	}
	if n, _ := svc.msgDB.Count(); n != 1 {
		t.Fatalf("清屏后库里应仍有 1 条消息，实际 %d", n)
	}

	// 清屏之后到达的新消息要重新出现在时间线上
	svc.appendFeedRecord(panel.FileView{TS: time.Now().Add(time.Second).UnixMilli(), Name: "新消息.txt"})
	if got := len(svc.Records()); got != 1 {
		t.Fatalf("清屏后新消息应出现在时间线，实际 %d 条", got)
	}
	if got := svc.Records()[0].Name; got != "新消息.txt" {
		t.Fatalf("时间线里的应是新消息，实际 %q", got)
	}
}

func TestBaselineSurvivesRestart(t *testing.T) {
	svc, _ := newMessageTestService(t)
	svc.appendFeedRecord(panel.FileView{TS: time.Now().UnixMilli(), Name: "a.txt"})
	if _, err := svc.ClearFeed(); err != nil {
		t.Fatalf("ClearFeed: %v", err)
	}
	cfgPath, cfg := svc.cfgPath, svc.cfg
	svc.Close()

	svc2 := NewService(newFakeCore(), cfg, cfgPath, panel.NewBus())
	defer svc2.Close()
	if got := len(svc2.Records()); got != 0 {
		t.Fatalf("重启后清屏基线应仍生效，实际时间线 %d 条", got)
	}
	if got, err := svc2.SearchMessages("a.txt", 0); err != nil || len(got) != 1 {
		t.Fatalf("重启后历史消息仍应可搜索: %+v (err=%v)", got, err)
	}
}

func TestSetFavoriteSyncsTimelineAndStore(t *testing.T) {
	svc, _ := newMessageTestService(t)
	svc.appendFeedRecord(panel.FileView{TS: time.Now().UnixMilli(), Name: "a", Text: true, Detail: "a"})
	svc.appendFeedRecord(panel.FileView{TS: time.Now().UnixMilli() + 1, Name: "b", Text: true, Detail: "b"})
	rec := svc.Records()[0]
	id := rec.ID

	saved, err := svc.SetFavorite(rec, true)
	if err != nil {
		t.Fatalf("SetFavorite: %v", err)
	}
	if !saved.Fav {
		t.Fatal("SetFavorite 应返回 fav=true 的记录")
	}
	// 文本/无本地文件的记录没有副本：这里 a.txt 不存在，必然没有 favoritePath
	if saved.FavoritePath != "" && !strings.HasPrefix(saved.FavoritePath, svc.favoriteDir()) {
		t.Fatalf("收藏副本路径不在收藏区: %q", saved.FavoritePath)
	}
	// 时间线窗口里的记录也要带上收藏标记
	if !svc.Records()[0].Fav {
		t.Fatal("时间线窗口里的记录应同步 fav=true")
	}
	favs, err := svc.Favorites()
	if err != nil {
		t.Fatalf("Favorites: %v", err)
	}
	if len(favs) != 1 || favs[0].ID != id {
		t.Fatalf("Favorites() 内容不符: %+v", favs)
	}

	// 重复收藏：幂等，不会多一条
	if _, err := svc.SetFavorite(rec, true); err != nil {
		t.Fatalf("重复 SetFavorite: %v", err)
	}
	if favs, _ := svc.Favorites(); len(favs) != 1 {
		t.Fatalf("重复收藏后应仍为 1 条，实际 %d", len(favs))
	}

	// 清屏后收藏仍然在（不受基线影响）
	if _, err := svc.ClearFeed(); err != nil {
		t.Fatalf("ClearFeed: %v", err)
	}
	if favs, _ := svc.Favorites(); len(favs) != 1 {
		t.Fatalf("清屏后收藏应保留，实际 %d 条", len(favs))
	}

	// 取消收藏
	cancelled, err := svc.SetFavorite(rec, false)
	if err != nil {
		t.Fatalf("SetFavorite(false): %v", err)
	}
	if cancelled.Fav || cancelled.FavoritePath != "" {
		t.Fatalf("取消收藏应清空 fav/favoritePath: %+v", cancelled)
	}
	if favs, _ := svc.Favorites(); len(favs) != 0 {
		t.Fatalf("取消收藏后应为空，实际 %d 条", len(favs))
	}
}

func TestSetFavoriteCopiesFile(t *testing.T) {
	svc, _, cfg := newTestService(t)
	source := filepath.Join(t.TempDir(), "报告.txt")
	if err := os.WriteFile(source, []byte("hello"), 0o600); err != nil {
		t.Fatalf("写源文件: %v", err)
	}
	rec := panel.FileView{
		TS: time.Now().UnixMilli(), Date: "2026-12-01", Time: "10:00:00",
		In: true, Peer: "Alice", Name: "报告.txt", Size: 5, Path: source,
	}
	svc.appendFeedRecord(rec)
	saved, err := svc.SetFavorite(svc.Records()[0], true)
	if err != nil {
		t.Fatalf("SetFavorite: %v", err)
	}
	if saved.FavoritePath == "" {
		t.Fatal("文件消息收藏后应生成收藏副本")
	}
	if !strings.HasPrefix(saved.FavoritePath, svc.favoriteDir()) {
		t.Fatalf("收藏副本应在收藏区目录内: %q", saved.FavoritePath)
	}
	data, err := os.ReadFile(saved.FavoritePath)
	if err != nil || string(data) != "hello" {
		t.Fatalf("收藏副本内容不符: %q, %v", data, err)
	}
	// 原文件删掉后副本仍在（收藏区的作用）
	if err := os.Remove(source); err != nil {
		t.Fatalf("删除源文件: %v", err)
	}
	if _, err := os.Stat(saved.FavoritePath); err != nil {
		t.Fatalf("原文件删除后收藏副本应保留: %v", err)
	}

	// 取消收藏删掉副本
	if _, err := svc.SetFavorite(saved, false); err != nil {
		t.Fatalf("SetFavorite(false): %v", err)
	}
	if _, err := os.Stat(saved.FavoritePath); !os.IsNotExist(err) {
		t.Fatalf("取消收藏应删除副本: %v", err)
	}
	_ = cfg
}

func TestSetFavoriteUnknownIDInsertsRecord(t *testing.T) {
	// 收藏一条库里还没有的记录（旧数据/旧 localStorage）：先入库再收藏，不应报错。
	svc, _ := newMessageTestService(t)
	rec := panel.FileView{
		TS: time.Now().UnixMilli(), Date: "2026-12-01", Time: "11:00:00",
		In: false, Peer: "Bob", Name: "旧记录", Text: true, Detail: "旧记录",
	}
	saved, err := svc.SetFavorite(rec, true)
	if err != nil {
		t.Fatalf("SetFavorite: %v", err)
	}
	if !saved.Fav {
		t.Fatal("应返回 fav=true")
	}
	if favs, _ := svc.Favorites(); len(favs) != 1 {
		t.Fatalf("收藏应写入库，实际 %d 条", len(favs))
	}
}

func TestSearchMessagesFields(t *testing.T) {
	svc, _ := newMessageTestService(t)
	now := time.Now().UnixMilli()
	svc.appendFeedRecord(panel.FileView{
		TS: now, Date: "2026-11-30", Time: "10:00:00", In: true, Peer: "Alice",
		Name: "季度报告.docx", Detail: `D:\接收\季度报告.docx`, Status: "成功",
	})
	svc.appendFeedRecord(panel.FileView{
		TS: now + 1, Date: "2026-11-30", Time: "10:00:01", Peer: "Bob",
		Name: "截图.png", Detail: `C:\照片\截图.png`, Text: false,
	})

	cases := []struct {
		q    string
		want int
	}{
		{"季度", 1},
		{"alice", 1},      // 节点名大小写不敏感
		{"截图", 1},         // 文件名
		{"2026-11-30", 2}, // 日期
		{"没有的东西", 0},
	}
	for _, c := range cases {
		got, err := svc.SearchMessages(c.q, 0)
		if err != nil {
			t.Fatalf("SearchMessages(%q): %v", c.q, err)
		}
		if len(got) != c.want {
			t.Errorf("搜索 %q 得到 %d 条，期望 %d", c.q, len(got), c.want)
		}
	}

	// 空关键字不当作搜索
	if got, err := svc.SearchMessages("   ", 0); err != nil || len(got) != 0 {
		t.Fatalf("空关键字应返回空结果: %+v (err=%v)", got, err)
	}
}

func TestWindowCapsRecords(t *testing.T) {
	svc, _ := newMessageTestService(t)
	// 直接走 windowAppend，避免往库里写 400 条拖慢测试
	for i := 0; i < maxFeedRecords+20; i++ {
		svc.windowAppend(panel.FileView{
			TS:   time.Now().UnixMilli() + int64(i),
			Name: "f" + string(rune('a'+i%26)) + ".txt",
			Size: int64(i),
		})
	}
	if got := len(svc.Records()); got != maxFeedRecords {
		t.Fatalf("时间线窗口 = %d 条，期望 %d", got, maxFeedRecords)
	}
	// 保留的必须是最新的那批
	if last := svc.Records()[maxFeedRecords-1]; last.Size != int64(maxFeedRecords+19) {
		t.Fatalf("窗口尾部记录 Size = %d，期望 %d", last.Size, maxFeedRecords+19)
	}
}

func TestLegacyJSONMigration(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Default()
	if err != nil {
		t.Fatalf("config.Default: %v", err)
	}
	cfg.Path = filepath.Join(dir, "config.json")

	// 预置旧版 JSON 文件：feed 两条，收藏一条（且收藏记录只在 favorites.json 里带 fav 字段）
	feed := []panel.FileView{
		{ID: "msg_a", Date: "2026-11-13", Time: "09:00:00", Name: "a.txt", Size: 1},
		{ID: "msg_b", Date: "2026-11-13", Time: "09:01:00", Name: "b.txt", Size: 2},
	}
	favs := []panel.FileView{
		{ID: "msg_a", Date: "2026-11-13", Time: "09:00:00", Name: "a.txt", Size: 1, Fav: true},
		{ID: "msg_c", Date: "2026-11-13", Time: "09:02:00", Name: "c.txt", Size: 3, Fav: true},
	}
	writeJSON(t, legacyFilePath(cfg.Path, legacyFeedName), feed)
	writeJSON(t, legacyFilePath(cfg.Path, legacyFavName), favs)

	bus := panel.NewBus()
	svc := NewService(newFakeCore(), cfg, cfg.Path, bus)
	defer svc.Close()

	// feed.json 的 2 条 + 仅存在于 favorites.json 的 1 条，全部入库
	if n, _ := svc.msgDB.Count(); n != 3 {
		t.Fatalf("迁移后消息条数 = %d，期望 3", n)
	}
	// 被收藏的两条带 fav 标记
	favList, err := svc.Favorites()
	if err != nil {
		t.Fatalf("Favorites: %v", err)
	}
	if len(favList) != 2 {
		t.Fatalf("迁移后收藏 = %d 条，期望 2", len(favList))
	}
	// 时间线上 feed.json 的两条都在；msg_c 也来自收藏文件，一并可见
	if got := len(svc.Records()); got != 3 {
		t.Fatalf("迁移后时间线 = %d 条，期望 3", got)
	}

	// 迁移成功后旧文件被清理（不留 .bak），运行期不再依赖它们
	for _, p := range []string{
		legacyFilePath(cfg.Path, legacyFeedName),
		legacyFilePath(cfg.Path, legacyFavName),
	} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("旧文件 %s 应在迁移后被清理", filepath.Base(p))
		}
		if _, err := os.Stat(p + ".bak"); !os.IsNotExist(err) {
			t.Errorf("迁移不应再留下备份 %s.bak", filepath.Base(p))
		}
	}

	// 再次启动：旧文件已没了，库里条数不变（不会重复导入）
	cfgPath := svc.cfgPath
	svc.Close()
	svc2 := NewService(newFakeCore(), cfg, cfgPath, panel.NewBus())
	defer svc2.Close()
	if n, _ := svc2.msgDB.Count(); n != 3 {
		t.Fatalf("二次启动后条数 = %d，期望 3", n)
	}
}

func TestLegacyBakFilesAreMigratedThenRemoved(t *testing.T) {
	// 早期版本迁移时把旧文件改名成 *.json.bak：同样要检测、导入并清理掉。
	dir := t.TempDir()
	cfg, err := config.Default()
	if err != nil {
		t.Fatalf("config.Default: %v", err)
	}
	cfg.Path = filepath.Join(dir, "config.json")
	bak := legacyFilePath(cfg.Path, legacyFeedName) + ".bak"
	writeJSON(t, bak, []panel.FileView{
		{ID: "msg_old", Date: "2026-11-20", Time: "08:00:00", Name: "old.txt", Size: 7},
	})

	svc := NewService(newFakeCore(), cfg, cfg.Path, panel.NewBus())
	defer svc.Close()

	if n, _ := svc.msgDB.Count(); n != 1 {
		t.Fatalf("从 .bak 迁移后条数 = %d，期望 1", n)
	}
	if _, err := os.Stat(bak); !os.IsNotExist(err) {
		t.Fatalf("迁移后 .bak 应被清理: %v", err)
	}
}

func TestLegacyRecordsMergeIntoExistingDatabase(t *testing.T) {
	// 库里已有数据时也要扫旧文件：老版本后来又写过 feed.json 的情况能补齐，
	// 已存在的记录按主键去重（幂等）。
	dir := t.TempDir()
	cfg, err := config.Default()
	if err != nil {
		t.Fatalf("config.Default: %v", err)
	}
	cfg.Path = filepath.Join(dir, "config.json")

	// 第一次启动：库里写入一条
	svc := NewService(newFakeCore(), cfg, cfg.Path, panel.NewBus())
	svc.appendFeedRecord(panel.FileView{TS: time.Now().UnixMilli(), Name: "内存里的一条", Text: true, Detail: "x"})
	cfgPath := svc.cfgPath
	svc.Close()

	// 之后旧文件才出现（模拟老版本又写了一笔）
	writeJSON(t, legacyFilePath(cfgPath, legacyFeedName), []panel.FileView{
		{ID: "msg_a", Date: "2026-11-13", Time: "09:00:00", Name: "a.txt", Size: 1},
	})

	svc2 := NewService(newFakeCore(), cfg, cfgPath, panel.NewBus())
	defer svc2.Close()
	if n, _ := svc2.msgDB.Count(); n != 2 {
		t.Fatalf("合并旧文件后条数 = %d，期望 2", n)
	}
	if _, err := os.Stat(legacyFilePath(cfgPath, legacyFeedName)); !os.IsNotExist(err) {
		t.Fatal("迁移后旧文件应被清理")
	}
}

func TestCorruptLegacyJSONIsIgnored(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Default()
	if err != nil {
		t.Fatalf("config.Default: %v", err)
	}
	cfg.Path = filepath.Join(dir, "config.json")
	path := legacyFilePath(cfg.Path, legacyFeedName)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, []byte("invalid json{{{"), 0o600); err != nil {
		t.Fatalf("写入损坏文件: %v", err)
	}

	svc := NewService(newFakeCore(), cfg, cfg.Path, panel.NewBus())
	defer svc.Close()
	if got := len(svc.Records()); got != 0 {
		t.Fatalf("损坏的旧文件应被跳过，时间线 %d 条", got)
	}
	// 迁移失败时不改名，留给下次启动重试
	if _, err := os.Stat(path); err != nil {
		t.Errorf("迁移失败时旧文件应保持原样: %v", err)
	}
}

func TestHistoryStats(t *testing.T) {
	svc, _ := newMessageTestService(t)
	if st := svc.History(); st.Total != 0 || st.Favorites != 0 {
		t.Fatalf("空库的 History 应为全 0: %+v", st)
	}

	svc.appendFeedRecord(panel.FileView{TS: time.Now().UnixMilli(), Name: "a", Text: true, Detail: "a"})
	svc.appendFeedRecord(panel.FileView{TS: time.Now().UnixMilli() + 1, Name: "b", Text: true, Detail: "b"})
	if _, err := svc.SetFavorite(svc.Records()[0], true); err != nil {
		t.Fatalf("SetFavorite: %v", err)
	}
	hidden, err := svc.ClearFeed()
	if err != nil || hidden != 2 {
		t.Fatalf("ClearFeed = %d, %v", hidden, err)
	}

	st := svc.History()
	// 关键语义：清屏只隐藏、不删消息，所以 Total 不变；收藏仍计入
	if st.Total != 2 {
		t.Fatalf("清屏后 Total 应仍为 2（不删消息），实际 %d", st.Total)
	}
	if st.Favorites != 1 {
		t.Fatalf("清屏后 Favorites 应为 1，实际 %d", st.Favorites)
	}
}

func TestBusRecordsAreImportedIntoStore(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Default()
	if err != nil {
		t.Fatalf("config.Default: %v", err)
	}
	cfg.Path = filepath.Join(dir, "config.json")

	bus := panel.NewBus()
	ts := time.Date(2026, 11, 30, 10, 0, 0, 0, time.Local)
	bus.AddFile(record.File{Time: ts, Name: "live.txt", Size: 20, In: true})

	svc := NewService(newFakeCore(), cfg, cfg.Path, bus)
	defer svc.Close()

	recs := svc.Records()
	if len(recs) != 1 || recs[0].Name != "live.txt" {
		t.Fatalf("启动前收到的总线记录应进时间线: %+v", recs)
	}
	if recs[0].TS != ts.UnixMilli() {
		t.Fatalf("总线记录 TS = %d，期望 %d", recs[0].TS, ts.UnixMilli())
	}
	if n, _ := svc.msgDB.Count(); n != 1 {
		t.Fatalf("总线记录应已入库，实际 %d 条", n)
	}
}

func TestStoreUnavailableDegradesToMemory(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Default()
	if err != nil {
		t.Fatalf("config.Default: %v", err)
	}
	cfg.Path = filepath.Join(dir, "config.json")
	svc := NewService(newFakeCore(), cfg, cfg.Path, panel.NewBus())
	defer svc.Close()

	// 模拟消息库不可用：进程内仍要能收发与展示
	_ = svc.msgDB.Close()
	svc.msgDB = nil

	svc.appendFeedRecord(panel.FileView{TS: time.Now().UnixMilli(), Name: "mem.txt"})
	if got := len(svc.Records()); got != 1 {
		t.Fatalf("库不可用时仍应维护内存时间线，实际 %d 条", got)
	}
	if _, err := svc.SearchMessages("mem", 0); err == nil {
		t.Fatal("库不可用时应返回明确错误（前端据此提示）")
	}
	if _, err := svc.Favorites(); err == nil {
		t.Fatal("库不可用时 Favorites 应返回错误")
	}
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}
