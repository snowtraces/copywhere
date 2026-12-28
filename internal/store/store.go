// Package store 用 SQLite 持久化工作台消息与收藏。
//
// 定位：替换早期用 feed.json / favorites.json 两份 JSON 文件维护消息与收藏的做法。
// JSON 方案有两个绕不开的问题：
//
//   - 每次落盘都要重写整份文件，消息越攒越多时写放大明显；
//   - 「收藏」是另存一份记录副本，两份文件靠 ID 关联，任何一侧清理都容易漂移。
//
// SQLite 版本把消息与收藏放进同一张表（fav 列），并额外记一条「清屏基线」：
// 清屏只推进基线时间，不删除任何消息，历史消息随时可以再被搜索到。
// 表里也不设条数上限——有了数据库就不需要靠裁剪来控制体积，消息与收藏只增不删。
//
// 驱动复用 Windows 自带的 winsqlite3.dll（见 winsqlite3_windows.go），
// 不再把 SQLite 引擎编进 exe；仍然不需要 cgo，也不额外分发 DLL。
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// MaxDetailRunes 是单条消息正文保留的最大字符数（与旧 feed.json 的裁剪口径一致）。
	MaxDetailRunes = 2000
	// schemaVersion 记录表结构版本，供后续升级迁移使用。
	schemaVersion = 2
	// DefaultSearchLimit 是搜索默认返回条数。
	DefaultSearchLimit = 200
	// maxSearchLimit 是搜索返回条数硬上限。
	maxSearchLimit = 500
)

// Message 是一条工作台消息（文件传输或文本同步）。
//
// TS 是消息的绝对时间（Unix 毫秒）：排序、清屏基线与窗口查询都按它，
// Date/Time 只是给前端直接展示用的本地格式化字符串。
type Message struct {
	ID     string `json:"id"`
	TS     int64  `json:"ts"`
	Date   string `json:"date"`
	Time   string `json:"time"`
	In     bool   `json:"in"`
	Peer   string `json:"peer"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	Status string `json:"status"`
	Detail string `json:"detail"`
	Path   string `json:"path"`
	Text   bool   `json:"text"`
	Fav    bool   `json:"fav"`
	// FavoritePath 是收藏副本（收藏区文件）的绝对路径；文本记录或未收藏时为空。
	FavoritePath string `json:"favoritePath,omitempty"`
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS messages (
    id       TEXT PRIMARY KEY,
    ts       INTEGER NOT NULL,
    date     TEXT    NOT NULL DEFAULT '',
    time     TEXT    NOT NULL DEFAULT '',
    inbound  INTEGER NOT NULL DEFAULT 0,
    peer     TEXT    NOT NULL DEFAULT '',
    name     TEXT    NOT NULL DEFAULT '',
    size     INTEGER NOT NULL DEFAULT 0,
    status   TEXT    NOT NULL DEFAULT '',
    detail   TEXT    NOT NULL DEFAULT '',
    path     TEXT    NOT NULL DEFAULT '',
    text     INTEGER NOT NULL DEFAULT 0,
    fav      INTEGER NOT NULL DEFAULT 0,
    fav_at   INTEGER NOT NULL DEFAULT 0,
    favorite_path TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_messages_ts  ON messages(ts);
CREATE INDEX IF NOT EXISTS idx_messages_fav ON messages(fav, ts);
CREATE TABLE IF NOT EXISTS meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
`

// metaBaselineKey 是「清屏基线」在 meta 表里的键。取值是 Unix 毫秒字符串：
// ts <= 基线 的消息不进时间线，但仍留在库里（收藏与搜索都能找到）。
const metaBaselineKey = "baseline_ts"

// Store 是消息库。所有导出的方法都可以被并发调用。
//
// 表里不设条数上限：消息只增不删（除用户主动清屏这类"只推进基线"的操作外），
// 库的体积由实际使用量决定，不在这里做任何自动裁剪。
type Store struct {
	db   *sql.DB
	path string     // 数据库文件绝对路径（回收空间时按文件统计体积）
	mu   sync.Mutex // 串行化写入
}

// Open 打开（必要时创建）指定路径的数据库文件。
func Open(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("store: 数据库路径为空")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("store: 创建目录 %s 失败: %w", dir, err)
	}
	db, err := sql.Open(sqliteDriverName, dsn(path))
	if err != nil {
		return nil, fmt.Errorf("store: 打开数据库失败: %w", err)
	}
	// 单连接就够（写入是串行的，读也是短查询），换来的是完全不用处理
	// SQLITE_BUSY / 多连接写锁竞争。
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: 初始化表结构失败: %w", err)
	}
	// 老库升级：v1 没有 favorite_path 列（收藏副本路径），补上。
	if err := ensureColumn(db, "messages", "favorite_path", `TEXT NOT NULL DEFAULT ''`); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec(`INSERT OR REPLACE INTO meta(key, value) VALUES(?, ?)`,
		"schema_version", fmt.Sprint(schemaVersion)); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: 写入表结构版本失败: %w", err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	return &Store{db: db, path: abs}, nil
}

// ensureColumn 给已存在的表补列（老库升级用）；列已存在时什么都不做。
func ensureColumn(db *sql.DB, table, column, decl string) error {
	rows, err := db.Query(`PRAGMA table_info(` + quoteSQLiteIdentifier(table) + `)`)
	if err != nil {
		return fmt.Errorf("store: 读取表结构失败: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid, notNull, pk int
			name, declType   string
			defaultValue     sql.NullString
		)
		if err := rows.Scan(&cid, &name, &declType, &notNull, &defaultValue, &pk); err != nil {
			return fmt.Errorf("store: 读取表结构失败: %w", err)
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: 读取表结构失败: %w", err)
	}
	if _, err := db.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, column, decl)); err != nil {
		return fmt.Errorf("store: 升级表结构失败: %w", err)
	}
	return nil
}

// dsn 返回数据库文件的绝对路径；WAL、busy_timeout 与 synchronous 在驱动
// 建立连接时统一设置（见 winsqlite3_windows.go）。
func dsn(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	return abs
}

// Close 关闭数据库。
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Insert 写入一条消息；同 ID 的消息已存在时忽略（返回 false）。
//
// 不做任何容量裁剪：库随使用量增长，历史消息与收藏都一直保留。
func (s *Store) Insert(m Message) (bool, error) {
	if s == nil {
		return false, errors.New("store: 未初始化")
	}
	if strings.TrimSpace(m.ID) == "" {
		return false, errors.New("store: 消息缺少 id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.insertLocked(m)
}

func (s *Store) insertLocked(m Message) (bool, error) {
	res, err := s.db.Exec(`INSERT OR IGNORE INTO messages
        (id, ts, date, time, inbound, peer, name, size, status, detail, path, text, fav, fav_at, favorite_path)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.TS, m.Date, m.Time, boolInt(m.In), m.Peer, m.Name, m.Size, m.Status,
		truncateRunes(m.Detail, MaxDetailRunes), m.Path, boolInt(m.Text), boolInt(m.Fav),
		favAt(m.Fav), m.FavoritePath)
	if err != nil {
		return false, fmt.Errorf("store: 写入消息失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: 写入消息失败: %w", err)
	}
	return n > 0, nil
}

// UpsertMany 批量写入（旧 JSON 迁移用）。已存在的 ID 直接跳过。
func (s *Store) UpsertMany(list []Message) (int, error) {
	if len(list) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("store: 开启事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR IGNORE INTO messages
        (id, ts, date, time, inbound, peer, name, size, status, detail, path, text, fav, fav_at, favorite_path)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, fmt.Errorf("store: 准备写入语句失败: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	inserted := 0
	for _, m := range list {
		if strings.TrimSpace(m.ID) == "" {
			continue
		}
		res, err := stmt.Exec(m.ID, m.TS, m.Date, m.Time, boolInt(m.In), m.Peer, m.Name,
			m.Size, m.Status, truncateRunes(m.Detail, MaxDetailRunes), m.Path,
			boolInt(m.Text), boolInt(m.Fav), favAt(m.Fav), m.FavoritePath)
		if err != nil {
			return inserted, fmt.Errorf("store: 迁移写入消息失败: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil && n > 0 {
			inserted++
		}
	}
	if err := tx.Commit(); err != nil {
		return inserted, fmt.Errorf("store: 提交迁移事务失败: %w", err)
	}
	return inserted, nil
}

// messageColumns 是所有读取语句共用的列顺序，必须与 scanMessages 对齐。
const messageColumns = `id, ts, date, time, inbound, peer, name, size, status, detail, path, text, fav, favorite_path`

// Recent 返回 ts > sinceTS 的消息（按时间升序）。
// limit <= 0 表示不限条数——库里不设容量上限，调用方要多少给多少。
func (s *Store) Recent(sinceTS int64, limit int) ([]Message, error) {
	if limit <= 0 {
		return s.query(`SELECT `+messageColumns+` FROM messages
            WHERE ts > ? ORDER BY ts ASC`, []any{sinceTS}, false)
	}
	// 取最近 limit 条再翻成升序：走 ts 索引尾部，不用扫全表。
	return s.query(`SELECT `+messageColumns+` FROM messages
        WHERE ts > ? ORDER BY ts DESC LIMIT ?`, []any{sinceTS, limit}, true)
}

// All 返回库中最近 limit 条消息（升序），不受清屏基线影响。
// limit <= 0 表示全部。
func (s *Store) All(limit int) ([]Message, error) {
	return s.Recent(0, limit)
}

// Search 在全部消息里做子串匹配（名称/正文/节点/路径/状态/日期）。
//
// 搜索是「全库」语义：清屏只是把早于基线的消息从时间线上藏起来，并不删除，
// 所以用户依然能搜到它们——这正是清屏不再实际删除消息的意义所在。
func (s *Store) Search(query string, limit int) ([]Message, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}
	pat := "%" + escapeLike(q) + "%"
	args := []any{pat, pat, pat, pat, pat, pat, limit}
	rows, err := s.db.Query(`SELECT `+messageColumns+` FROM messages
        WHERE lower(name)   LIKE ? ESCAPE '\'
           OR lower(detail) LIKE ? ESCAPE '\'
           OR lower(peer)   LIKE ? ESCAPE '\'
           OR lower(path)   LIKE ? ESCAPE '\'
           OR lower(status) LIKE ? ESCAPE '\'
           OR date          LIKE ? ESCAPE '\'
        ORDER BY ts DESC LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: 搜索消息失败: %w", err)
	}
	defer rows.Close()
	list, err := scanMessages(rows)
	if err != nil {
		return nil, err
	}
	reverse(list)
	return list, nil
}

// Favorites 返回全部收藏消息（按时间升序）。收藏不受清屏基线影响，也不设条数上限。
func (s *Store) Favorites() ([]Message, error) {
	return s.query(`SELECT `+messageColumns+` FROM messages
        WHERE fav = 1 ORDER BY ts ASC`, nil, false)
}

// SetFavorite 标记收藏并记录收藏副本（收藏区文件）的路径。
// favoritePath 为空表示文本记录或还没复制出副本（后续由 migrate 补齐）。
func (s *Store) SetFavorite(id, favoritePath string) error {
	if strings.TrimSpace(id) == "" {
		return errors.New("store: 消息 id 为空")
	}
	if s == nil || s.db == nil {
		return errors.New("store: 未初始化")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE messages SET fav = 1, fav_at = ?, favorite_path = ? WHERE id = ?`,
		favAt(true), favoritePath, id)
	if err != nil {
		return fmt.Errorf("store: 更新收藏状态失败: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("store: 消息不存在: %s", id)
	}
	return nil
}

// ClearFavorite 取消收藏并清掉收藏副本路径（副本文件由调用方删除）。
func (s *Store) ClearFavorite(id string) error {
	if strings.TrimSpace(id) == "" {
		return errors.New("store: 消息 id 为空")
	}
	if s == nil || s.db == nil {
		return errors.New("store: 未初始化")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`UPDATE messages SET fav = 0, fav_at = 0, favorite_path = '' WHERE id = ?`, id); err != nil {
		return fmt.Errorf("store: 取消收藏失败: %w", err)
	}
	return nil
}

// UpdateFavoritePath 只更新收藏副本路径（给历史收藏补副本时用）。
func (s *Store) UpdateFavoritePath(id, favoritePath string) error {
	if strings.TrimSpace(id) == "" {
		return errors.New("store: 消息 id 为空")
	}
	if s == nil || s.db == nil {
		return errors.New("store: 未初始化")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`UPDATE messages SET favorite_path = ? WHERE id = ?`, favoritePath, id); err != nil {
		return fmt.Errorf("store: 更新收藏副本路径失败: %w", err)
	}
	return nil
}

// Baseline 返回清屏基线（Unix 毫秒）。0 表示从未清屏。
func (s *Store) Baseline() (int64, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	var raw string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key = ?`, metaBaselineKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("store: 读取清屏基线失败: %w", err)
	}
	var ts int64
	if _, err := fmt.Sscanf(strings.TrimSpace(raw), "%d", &ts); err != nil {
		return 0, nil // 值损坏当成从未清屏，不影响可用性
	}
	return ts, nil
}

// SetBaseline 写入清屏基线（Unix 毫秒）。只影响时间线可见性，不删除任何消息。
func (s *Store) SetBaseline(ts int64) error {
	if s == nil || s.db == nil {
		return errors.New("store: 未初始化")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO meta(key, value) VALUES(?, ?)`,
		metaBaselineKey, fmt.Sprint(ts)); err != nil {
		return fmt.Errorf("store: 写入清屏基线失败: %w", err)
	}
	return nil
}

// Count 返回库中消息总数。
func (s *Store) Count() (int, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: 统计消息条数失败: %w", err)
	}
	return n, nil
}

// query 执行一条读取语句并扫描结果；reverseResult 为 true 时把倒序结果翻成升序。
func (s *Store) query(sqlText string, args []any, reverseResult bool) ([]Message, error) {
	if s == nil {
		return nil, errors.New("store: 未初始化")
	}
	rows, err := s.db.Query(sqlText, args...)
	if err != nil {
		return nil, fmt.Errorf("store: 查询消息失败: %w", err)
	}
	defer rows.Close()
	list, err := scanMessages(rows)
	if err != nil {
		return nil, err
	}
	if reverseResult {
		reverse(list)
	}
	return list, nil
}

func scanMessages(rows *sql.Rows) ([]Message, error) {
	var out []Message
	for rows.Next() {
		var (
			m       Message
			inbound int
			text    int
			fav     int
		)
		if err := rows.Scan(&m.ID, &m.TS, &m.Date, &m.Time, &inbound, &m.Peer, &m.Name,
			&m.Size, &m.Status, &m.Detail, &m.Path, &text, &fav, &m.FavoritePath); err != nil {
			return nil, fmt.Errorf("store: 解析消息失败: %w", err)
		}
		m.In = inbound != 0
		m.Text = text != 0
		m.Fav = fav != 0
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: 读取消息失败: %w", err)
	}
	return out, nil
}

func reverse(list []Message) {
	for i, j := 0, len(list)-1; i < j; i, j = i+1, j-1 {
		list[i], list[j] = list[j], list[i]
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func quoteSQLiteIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// favAt 返回收藏时间戳：取消收藏写 0，收藏写当前时间。
func favAt(fav bool) int64 {
	if !fav {
		return 0
	}
	return time.Now().UnixMilli()
}

// escapeLike 转义 LIKE 的通配符，让用户输入的 % _ \ 按字面匹配。
func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// truncateRunes 按字符（而不是字节）裁剪字符串，避免把中文/emoji 截断成乱码。
func truncateRunes(s string, max int) string {
	if max <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}
