//go:build windows && amd64

package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func TestWinsqliteDriverUsesWALAndTimeouts(t *testing.T) {
	st := newStore(t)

	var version string
	if err := st.db.QueryRow(`SELECT sqlite_version()`).Scan(&version); err != nil {
		t.Fatalf("读取 SQLite 版本失败: %v", err)
	}
	if !strings.HasPrefix(version, "3.") {
		t.Fatalf("sqlite_version() = %q，期望 SQLite 3.x", version)
	}

	var mode string
	if err := st.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatalf("读取 journal_mode 失败: %v", err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Fatalf("journal_mode = %q，期望 wal", mode)
	}

	var timeout int
	if err := st.db.QueryRow(`PRAGMA busy_timeout`).Scan(&timeout); err != nil {
		t.Fatalf("读取 busy_timeout 失败: %v", err)
	}
	if timeout != 5000 {
		t.Fatalf("busy_timeout = %d，期望 5000", timeout)
	}

	var sync int
	if err := st.db.QueryRow(`PRAGMA synchronous`).Scan(&sync); err != nil {
		t.Fatalf("读取 synchronous 失败: %v", err)
	}
	if sync != 1 {
		t.Fatalf("synchronous = %d，期望 1 (NORMAL)", sync)
	}
}

func TestWinsqliteFailedQueryDoesNotBreakConnection(t *testing.T) {
	st := newStore(t)
	if _, err := st.db.Exec(`SELECT * FROM table_that_does_not_exist`); err == nil {
		t.Fatal("查询不存在的表应返回错误")
	}
	if _, err := st.Insert(msg("after-error", 1, "ok.txt", "后一条正常写入")); err != nil {
		t.Fatalf("错误查询后连接应仍可用: %v", err)
	}
	if n, err := st.Count(); err != nil || n != 1 {
		t.Fatalf("错误查询后 Count = %d, err = %v，期望 1, nil", n, err)
	}
}

func TestWinsqliteMigratesLegacySchemaWithoutFavoritePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	legacy, err := sql.Open(sqliteDriverName, path)
	if err != nil {
		t.Fatalf("打开旧库失败: %v", err)
	}
	if _, err := legacy.Exec(`
CREATE TABLE messages (
    id TEXT PRIMARY KEY, ts INTEGER NOT NULL,
    date TEXT NOT NULL DEFAULT '', time TEXT NOT NULL DEFAULT '',
    inbound INTEGER NOT NULL DEFAULT 0, peer TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL DEFAULT '', size INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT '', detail TEXT NOT NULL DEFAULT '',
    path TEXT NOT NULL DEFAULT '', text INTEGER NOT NULL DEFAULT 0,
    fav INTEGER NOT NULL DEFAULT 0, fav_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
INSERT INTO messages(id, ts, name, detail) VALUES('legacy', 42, 'old.txt', '旧记录');
`); err != nil {
		t.Fatalf("准备旧版库失败: %v", err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatalf("关闭旧库失败: %v", err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("打开并升级旧库失败: %v", err)
	}
	defer func() { _ = st.Close() }()

	all, err := st.All(10)
	if err != nil {
		t.Fatalf("读取升级后的旧记录失败: %v", err)
	}
	if len(all) != 1 || all[0].ID != "legacy" || all[0].Detail != "旧记录" {
		t.Fatalf("旧记录迁移结果异常: %+v", all)
	}
	if err := st.SetFavorite("legacy", ""); err != nil {
		t.Fatalf("升级后的 favorite_path 列应可写: %v", err)
	}
}
