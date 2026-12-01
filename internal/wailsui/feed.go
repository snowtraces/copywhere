package wailsui

// 消息持久化：SQLite（internal/store）。
//
// 早期版本把传输动态与收藏分别写成 feed.json / favorites.json 两份 JSON 文件，
// 每次变更都要重写整份文件，收藏还要另存一份记录副本靠 ID 关联。现在统一进
// ~/.copywhere/messages.db 的 messages 表（fav 列即收藏），本文件负责：
//
//   - 数据库文件位置的推导；
//   - panel.FileView ↔ store.Message 的字段转换；
//   - 旧 JSON 文件的一次性迁移（迁移成功后改名 .bak，不再重复导入）。

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"copywhere/internal/panel"
	"copywhere/internal/store"
)

const (
	// maxFeedRecords 是时间线窗口一次加载（并保留在内存）的最大条数。
	// 库里可以留更多历史（用于搜索），但时间线只渲染最近这么多条。
	maxFeedRecords = 400
	// maxFeedDetailLen 单条消息正文持久化上限，与 store 的裁剪口径一致。
	maxFeedDetailLen = store.MaxDetailRunes

	messagesFileName = "messages.db"
	legacyFeedName   = "feed.json"
	legacyFavName    = "favorites.json"
)

// dataDir 返回应用数据目录（与配置文件同目录，默认 ~/.copywhere）。
func dataDir(cfgPath string) string {
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, ".copywhere")
	}
	return filepath.Dir(cfgPath)
}

// messagesFilePath 返回消息数据库路径（默认 ~/.copywhere/messages.db）。
func messagesFilePath(cfgPath string) string {
	return filepath.Join(dataDir(cfgPath), messagesFileName)
}

// favoritesFilePath 返回旧版收藏记录文件路径。
// 收藏状态本身已进消息库；这里只用于推导收藏区目录（favorite-files）与旧数据迁移。
func favoritesFilePath(cfgPath string) string {
	return filepath.Join(dataDir(cfgPath), legacyFavName)
}

// legacyFilePath 返回旧版 JSON 文件路径（仅用于迁移）。
func legacyFilePath(cfgPath, name string) string {
	return filepath.Join(dataDir(cfgPath), name)
}

// viewToStore 把前端视图转换成数据库记录。
func viewToStore(r panel.FileView) store.Message {
	panel.EnsureRecordID(&r)
	if r.TS == 0 {
		r.TS = deriveTS(r)
	}
	return store.Message{
		ID:           r.ID,
		TS:           r.TS,
		Date:         r.Date,
		Time:         r.Time,
		In:           r.In,
		Peer:         r.Peer,
		Name:         r.Name,
		Size:         r.Size,
		Status:       r.Status,
		Detail:       truncateRunes(r.Detail, maxFeedDetailLen),
		Path:         r.Path,
		Text:         r.Text,
		Fav:          r.Fav,
		FavoritePath: r.FavoritePath,
	}
}

// storeToView 把数据库记录转换成前端视图。
func storeToView(m store.Message) panel.FileView {
	fv := panel.FileView{
		ID:           m.ID,
		TS:           m.TS,
		Time:         m.Time,
		Date:         m.Date,
		In:           m.In,
		Peer:         m.Peer,
		Name:         m.Name,
		Size:         m.Size,
		Status:       m.Status,
		Detail:       truncateRunes(m.Detail, maxFeedDetailLen),
		Path:         m.Path,
		Text:         m.Text,
		Fav:          m.Fav,
		FavoritePath: m.FavoritePath,
	}
	panel.EnsureRecordID(&fv)
	return fv
}

// deriveTS 从旧记录里的 date + time 字符串还原绝对时间（Unix 毫秒）。
// 旧 JSON / 旧 localStorage 都没有 ts 字段，只能靠这两个字符串反推；
// 解析不出来时返回 0（这类记录排在时间线最前面，不影响新消息）。
func deriveTS(r panel.FileView) int64 {
	date := strings.TrimSpace(r.Date)
	clock := strings.TrimSpace(r.Time)
	if date == "" && clock == "" {
		return 0
	}
	if date == "" {
		// 只有时间没有日期：按"今天"补全，至少保证排序稳定
		date = time.Now().Format("2006-01-02")
	}
	if clock == "" {
		if t, err := time.ParseInLocation("2006-01-02", date, time.Local); err == nil {
			return t.UnixMilli()
		}
		return 0
	}
	stamp := date + " " + clock
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, stamp, time.Local); err == nil {
			return t.UnixMilli()
		}
	}
	if t, err := time.ParseInLocation("2006-01-02", date, time.Local); err == nil {
		return t.UnixMilli()
	}
	return 0
}

// migrateLegacyMessages 把旧版 feed.json / favorites.json 导入数据库。
//
// 只在数据库还是空的时候执行一次：导入成功后把两个文件改名成 *.json.bak，
// 既保留用户原始数据，也保证后续启动不会再重复导入。
func migrateLegacyMessages(st *store.Store, cfgPath string) {
	if st == nil {
		return
	}
	if n, err := st.Count(); err != nil || n > 0 {
		return // 库里已有数据：说明早就迁移过或已是新版
	}
	feedPath := legacyFilePath(cfgPath, legacyFeedName)
	favPath := legacyFilePath(cfgPath, legacyFavName)

	feed := readLegacyRecords(feedPath)
	favs := readLegacyRecords(favPath)
	if len(feed) == 0 && len(favs) == 0 {
		return
	}

	// 收藏文件里的记录先入库并打上 fav；feed 里的记录补齐时间线内容，
	// 收藏文件里独有的记录也一并入库（历史版本允许收藏在 feed 被清理后仍单独存在）。
	favIDs := make(map[string]struct{}, len(favs))
	merged := make([]store.Message, 0, len(feed)+len(favs))
	seen := make(map[string]struct{}, len(feed)+len(favs))
	for _, r := range favs {
		m := viewToStore(r)
		if _, ok := seen[m.ID]; ok {
			continue
		}
		seen[m.ID] = struct{}{}
		favIDs[m.ID] = struct{}{}
		m.Fav = true
		merged = append(merged, m)
	}
	for _, r := range feed {
		m := viewToStore(r)
		if _, ok := seen[m.ID]; ok {
			continue
		}
		seen[m.ID] = struct{}{}
		if _, ok := favIDs[m.ID]; ok {
			m.Fav = true
		}
		merged = append(merged, m)
	}

	n, err := st.UpsertMany(merged)
	if err != nil {
		log.Printf("迁移旧消息文件到数据库失败（保持原文件，下次启动重试）: %v", err)
		return
	}
	log.Printf("已把旧版 JSON 消息迁移进数据库：导入 %d 条（feed.json %d 条 / favorites.json %d 条）",
		n, len(feed), len(favs))
	for _, p := range []string{feedPath, favPath} {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		backup := p + ".bak"
		_ = os.Remove(backup) // Windows 上 rename 不覆盖已存在的目标
		if err := os.Rename(p, backup); err != nil {
			log.Printf("备份旧消息文件 %s 失败: %v", p, err)
			continue
		}
		log.Printf("旧消息文件已备份为 %s", backup)
	}
}

// readLegacyRecords 读取旧版 JSON 记录文件；不存在或损坏时返回 nil。
func readLegacyRecords(path string) []panel.FileView {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var list []panel.FileView
	if err := json.Unmarshal(data, &list); err != nil {
		log.Printf("读取旧消息文件 %s 失败（可能已损坏，已跳过迁移）: %v", path, err)
		return nil
	}
	for i := range list {
		panel.EnsureRecordID(&list[i])
		if list[i].TS == 0 {
			list[i].TS = deriveTS(list[i])
		}
	}
	return list
}

// truncateRunes 按字符裁剪正文（与 store 内部同一口径）。
func truncateRunes(s string, max int) string {
	runes := []rune(s)
	if max <= 0 || len(runes) <= max {
		return s
	}
	return string(runes[:max])
}

// feedRecordKey 返回消息的去重键（= 数据库主键 ID），供时间线窗口裁剪时清理索引。
func feedRecordKey(r panel.FileView) string {
	panel.EnsureRecordID(&r)
	return r.ID
}

// describeStorePath 生成"消息库在哪"的人类可读描述（日志/关于页用）。
func describeStorePath(cfgPath string) string {
	return fmt.Sprintf("%s（SQLite）", messagesFilePath(cfgPath))
}
