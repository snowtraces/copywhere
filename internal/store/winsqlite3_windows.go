//go:build windows && amd64

package store

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// sqliteDriverName 使用 Windows 自带的 winsqlite3.dll，而不是把 SQLite 引擎编进 exe。
const sqliteDriverName = "winsqlite3"

const (
	sqliteOK            = 0
	sqliteRow           = 100
	sqliteDone          = 101
	sqliteOpenRW        = 0x00000002
	sqliteOpenCreate    = 0x00000004
	sqliteOpenFullMutex = 0x00010000
	sqliteTransient     = ^uintptr(0)
)

type winsqliteAPI struct {
	openV2             *windows.LazyProc
	closeV2            *windows.LazyProc
	errmsg             *windows.LazyProc
	busyTimeout        *windows.LazyProc
	exec               *windows.LazyProc
	prepareV2          *windows.LazyProc
	step               *windows.LazyProc
	reset              *windows.LazyProc
	finalize           *windows.LazyProc
	clearBindings      *windows.LazyProc
	columnCount        *windows.LazyProc
	columnName         *windows.LazyProc
	columnType         *windows.LazyProc
	columnInt64        *windows.LazyProc
	columnText         *windows.LazyProc
	columnBlob         *windows.LazyProc
	columnBytes        *windows.LazyProc
	bindNull           *windows.LazyProc
	bindInt64          *windows.LazyProc
	bindText           *windows.LazyProc
	bindBlob           *windows.LazyProc
	bindParameterCount *windows.LazyProc
	changes            *windows.LazyProc
	lastInsertRowid    *windows.LazyProc
	libversionNumber   *windows.LazyProc
}

var (
	sqliteLoadOnce sync.Once
	sqliteLoaded   winsqliteAPI
	sqliteLoadErr  error
)

func loadWinsqlite() (*winsqliteAPI, error) {
	sqliteLoadOnce.Do(func() {
		dll := windows.NewLazySystemDLL("winsqlite3.dll")
		if err := dll.Load(); err != nil {
			sqliteLoadErr = fmt.Errorf("store: 无法加载 Windows 自带的 winsqlite3.dll: %w", err)
			return
		}
		sqliteLoaded = winsqliteAPI{
			openV2:             dll.NewProc("sqlite3_open_v2"),
			closeV2:            dll.NewProc("sqlite3_close_v2"),
			errmsg:             dll.NewProc("sqlite3_errmsg"),
			busyTimeout:        dll.NewProc("sqlite3_busy_timeout"),
			exec:               dll.NewProc("sqlite3_exec"),
			prepareV2:          dll.NewProc("sqlite3_prepare_v2"),
			step:               dll.NewProc("sqlite3_step"),
			reset:              dll.NewProc("sqlite3_reset"),
			finalize:           dll.NewProc("sqlite3_finalize"),
			clearBindings:      dll.NewProc("sqlite3_clear_bindings"),
			columnCount:        dll.NewProc("sqlite3_column_count"),
			columnName:         dll.NewProc("sqlite3_column_name"),
			columnType:         dll.NewProc("sqlite3_column_type"),
			columnInt64:        dll.NewProc("sqlite3_column_int64"),
			columnText:         dll.NewProc("sqlite3_column_text"),
			columnBlob:         dll.NewProc("sqlite3_column_blob"),
			columnBytes:        dll.NewProc("sqlite3_column_bytes"),
			bindNull:           dll.NewProc("sqlite3_bind_null"),
			bindInt64:          dll.NewProc("sqlite3_bind_int64"),
			bindText:           dll.NewProc("sqlite3_bind_text"),
			bindBlob:           dll.NewProc("sqlite3_bind_blob"),
			bindParameterCount: dll.NewProc("sqlite3_bind_parameter_count"),
			changes:            dll.NewProc("sqlite3_changes"),
			lastInsertRowid:    dll.NewProc("sqlite3_last_insert_rowid"),
			libversionNumber:   dll.NewProc("sqlite3_libversion_number"),
		}
		for _, p := range []*windows.LazyProc{
			sqliteLoaded.openV2, sqliteLoaded.closeV2, sqliteLoaded.errmsg, sqliteLoaded.busyTimeout,
			sqliteLoaded.exec, sqliteLoaded.prepareV2, sqliteLoaded.step, sqliteLoaded.reset,
			sqliteLoaded.finalize, sqliteLoaded.clearBindings, sqliteLoaded.columnCount,
			sqliteLoaded.columnName, sqliteLoaded.columnType, sqliteLoaded.columnInt64,
			sqliteLoaded.columnText, sqliteLoaded.columnBlob,
			sqliteLoaded.columnBytes, sqliteLoaded.bindNull, sqliteLoaded.bindInt64,
			sqliteLoaded.bindText, sqliteLoaded.bindBlob,
			sqliteLoaded.bindParameterCount, sqliteLoaded.changes, sqliteLoaded.lastInsertRowid,
			sqliteLoaded.libversionNumber,
		} {
			if err := p.Find(); err != nil {
				sqliteLoadErr = fmt.Errorf("store: winsqlite3.dll 缺少 %s: %w", p.Name, err)
				return
			}
		}
		if sqliteLoaded.libversionNumber != nil {
			if r1, _, _ := sqliteLoaded.libversionNumber.Call(); r1 < 3007000 {
				sqliteLoadErr = fmt.Errorf("store: winsqlite3.dll 版本过旧（SQLite %d），至少需要 3.7.0（WAL）", r1)
			}
		}
	})
	if sqliteLoadErr != nil {
		return nil, sqliteLoadErr
	}
	return &sqliteLoaded, nil
}

func init() {
	sql.Register(sqliteDriverName, &winsqliteDriver{})
}

type winsqliteDriver struct{}

func (*winsqliteDriver) Open(name string) (driver.Conn, error) {
	api, err := loadWinsqlite()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("store: SQLite 路径为空")
	}
	path := name
	cpath := append([]byte(path), 0)
	var db uintptr
	rc, _, _ := api.openV2.Call(
		uintptr(unsafe.Pointer(&cpath[0])),
		uintptr(unsafe.Pointer(&db)),
		sqliteOpenRW|sqliteOpenCreate|sqliteOpenFullMutex,
		0,
	)
	runtime.KeepAlive(cpath)
	if code := int32(rc); code != sqliteOK {
		msg := ""
		if db != 0 {
			msg = sqliteErrmsg(api, db)
			api.closeV2.Call(db)
		}
		if msg == "" {
			msg = fmt.Sprintf("SQLite 错误码 %d", code)
		}
		return nil, fmt.Errorf("store: 打开数据库失败: %s", msg)
	}
	c := &winSQLiteConn{api: api, db: db}
	if rc, _, _ := api.busyTimeout.Call(db, 5000); int32(rc) != sqliteOK {
		err := c.err("设置 busy_timeout", int32(rc))
		_ = c.Close()
		return nil, err
	}
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL;",
	} {
		if err := c.execDirect(pragma); err != nil {
			_ = c.Close()
			return nil, err
		}
	}
	return c, nil
}

func sqliteErrmsg(api *winsqliteAPI, db uintptr) string {
	if db == 0 {
		return ""
	}
	p, _, _ := api.errmsg.Call(db)
	if p == 0 {
		return ""
	}
	return windows.BytePtrToString((*byte)(unsafe.Pointer(p)))
}

type winSQLiteConn struct {
	api    *winsqliteAPI
	db     uintptr
	closed bool
}

func (c *winSQLiteConn) err(op string, rc int32) error {
	msg := sqliteErrmsg(c.api, c.db)
	if msg == "" {
		msg = fmt.Sprintf("SQLite 错误码 %d", rc)
	}
	return fmt.Errorf("store: %s失败: %s", op, msg)
}

func (c *winSQLiteConn) execDirect(query string) error {
	if c.closed || c.db == 0 {
		return errors.New("store: 数据库连接已关闭")
	}
	cquery := append([]byte(query), 0)
	rc, _, _ := c.api.exec.Call(c.db, uintptr(unsafe.Pointer(&cquery[0])), 0, 0, 0)
	runtime.KeepAlive(cquery)
	if code := int32(rc); code != sqliteOK {
		return c.err("执行 SQL", code)
	}
	return nil
}

func (c *winSQLiteConn) prepare(query string) (uintptr, int, error) {
	if c.closed || c.db == 0 {
		return 0, 0, errors.New("store: 数据库连接已关闭")
	}
	cquery := append([]byte(query), 0)
	var stmt uintptr
	rc, _, _ := c.api.prepareV2.Call(
		c.db,
		uintptr(unsafe.Pointer(&cquery[0])),
		uintptr(len(query)+1),
		uintptr(unsafe.Pointer(&stmt)),
		0,
	)
	runtime.KeepAlive(cquery)
	if code := int32(rc); code != sqliteOK {
		return 0, 0, c.err("准备 SQL", code)
	}
	if stmt == 0 {
		return 0, 0, errors.New("store: SQL 为空")
	}
	n, _, _ := c.api.bindParameterCount.Call(stmt)
	return stmt, int(int32(n)), nil
}

func (c *winSQLiteConn) finalize(stmt uintptr) error {
	if stmt == 0 {
		return nil
	}
	rc, _, _ := c.api.finalize.Call(stmt)
	if code := int32(rc); code != sqliteOK {
		return c.err("释放 SQL 语句", code)
	}
	return nil
}

func (c *winSQLiteConn) bind(stmt uintptr, args []driver.Value) error {
	for i, arg := range args {
		idx := uintptr(i + 1)
		var rc uintptr
		switch v := arg.(type) {
		case nil:
			rc, _, _ = c.api.bindNull.Call(stmt, idx)
		case int64:
			rc, _, _ = c.api.bindInt64.Call(stmt, idx, uintptr(v))
		case int:
			rc, _, _ = c.api.bindInt64.Call(stmt, idx, uintptr(int64(v)))
		case int32:
			rc, _, _ = c.api.bindInt64.Call(stmt, idx, uintptr(int64(v)))
		case bool:
			if v {
				rc, _, _ = c.api.bindInt64.Call(stmt, idx, 1)
			} else {
				rc, _, _ = c.api.bindInt64.Call(stmt, idx, 0)
			}
		case string:
			b := []byte(v)
			ptr := sqliteBytesPtr(b)
			rc, _, _ = c.api.bindText.Call(stmt, idx, ptr, uintptr(len(b)), sqliteTransient)
			runtime.KeepAlive(b)
		case []byte:
			ptr := sqliteBytesPtr(v)
			rc, _, _ = c.api.bindBlob.Call(stmt, idx, ptr, uintptr(len(v)), sqliteTransient)
			runtime.KeepAlive(v)
		case time.Time:
			b := []byte(v.UTC().Format(time.RFC3339Nano))
			ptr := sqliteBytesPtr(b)
			rc, _, _ = c.api.bindText.Call(stmt, idx, ptr, uintptr(len(b)), sqliteTransient)
			runtime.KeepAlive(b)
		default:
			return fmt.Errorf("store: 不支持的 SQL 参数类型 %T", arg)
		}
		if code := int32(rc); code != sqliteOK {
			return c.err("绑定 SQL 参数", code)
		}
		runtime.KeepAlive(arg)
	}
	return nil
}

var sqliteZeroByte = []byte{0}

func sqliteBytesPtr(b []byte) uintptr {
	if len(b) == 0 {
		return uintptr(unsafe.Pointer(&sqliteZeroByte[0]))
	}
	return uintptr(unsafe.Pointer(&b[0]))
}

func (c *winSQLiteConn) Prepare(query string) (driver.Stmt, error) {
	stmt, n, err := c.prepare(query)
	if err != nil {
		return nil, err
	}
	return &winSQLiteStmt{c: c, stmt: stmt, params: n, query: query}, nil
}

func (c *winSQLiteConn) Close() error {
	if c.closed {
		return nil
	}
	c.closed = true
	if c.db == 0 {
		return nil
	}
	rc, _, _ := c.api.closeV2.Call(c.db)
	c.db = 0
	if code := int32(rc); code != sqliteOK {
		return fmt.Errorf("store: 关闭数据库失败（SQLite %d）", code)
	}
	return nil
}

func (c *winSQLiteConn) Begin() (driver.Tx, error) {
	if err := c.execDirect("BEGIN"); err != nil {
		return nil, err
	}
	return &winSQLiteTx{c: c}, nil
}

func (c *winSQLiteConn) Exec(query string, args []driver.Value) (driver.Result, error) {
	if len(args) == 0 {
		if err := c.execDirect(query); err != nil {
			return nil, err
		}
		last, _, _ := c.api.lastInsertRowid.Call(c.db)
		changes, _, _ := c.api.changes.Call(c.db)
		return sqliteResult{lastInsertID: int64(last), rowsAffected: int64(int32(changes))}, nil
	}
	stmt, _, err := c.prepare(query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.finalize(stmt) }()
	if err := c.bind(stmt, args); err != nil {
		return nil, err
	}
	for {
		rc, _, _ := c.api.step.Call(stmt)
		code := int32(rc)
		switch code {
		case sqliteRow:
			continue
		case sqliteDone:
			last, _, _ := c.api.lastInsertRowid.Call(c.db)
			changes, _, _ := c.api.changes.Call(c.db)
			return sqliteResult{lastInsertID: int64(last), rowsAffected: int64(int32(changes))}, nil
		default:
			return nil, c.err("执行 SQL", code)
		}
	}
}

type winSQLiteStmt struct {
	c      *winSQLiteConn
	mu     sync.Mutex
	stmt   uintptr
	params int
	query  string
	closed bool
}

func (s *winSQLiteStmt) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.c.finalize(s.stmt)
}

func (s *winSQLiteStmt) NumInput() int { return s.params }

func (s *winSQLiteStmt) Exec(args []driver.Value) (driver.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.stmt == 0 {
		return nil, errors.New("store: SQL 语句已关闭")
	}
	s.c.api.reset.Call(s.stmt)
	s.c.api.clearBindings.Call(s.stmt)
	if err := s.c.bind(s.stmt, args); err != nil {
		s.c.api.reset.Call(s.stmt)
		return nil, err
	}
	for {
		rc, _, _ := s.c.api.step.Call(s.stmt)
		code := int32(rc)
		switch code {
		case sqliteRow:
			continue
		case sqliteDone:
			last, _, _ := s.c.api.lastInsertRowid.Call(s.c.db)
			changes, _, _ := s.c.api.changes.Call(s.c.db)
			s.c.api.reset.Call(s.stmt)
			return sqliteResult{lastInsertID: int64(last), rowsAffected: int64(int32(changes))}, nil
		default:
			err := s.c.err("执行 SQL", code)
			s.c.api.reset.Call(s.stmt)
			return nil, err
		}
	}
}

func (s *winSQLiteStmt) Query(args []driver.Value) (driver.Rows, error) {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return nil, errors.New("store: SQL 语句已关闭")
	}
	// 查询总是使用独立的原生 statement，避免与可复用的 Exec statement 互相影响。
	return s.c.Query(s.query, args)
}

func (c *winSQLiteConn) Query(query string, args []driver.Value) (driver.Rows, error) {
	stmt, _, err := c.prepare(query)
	if err != nil {
		return nil, err
	}
	if err := c.bind(stmt, args); err != nil {
		_ = c.finalize(stmt)
		return nil, err
	}
	count, _, _ := c.api.columnCount.Call(stmt)
	n := int(int32(count))
	cols := make([]string, n)
	for i := 0; i < n; i++ {
		p, _, _ := c.api.columnName.Call(stmt, uintptr(i))
		if p != 0 {
			cols[i] = windows.BytePtrToString((*byte)(unsafe.Pointer(p)))
		}
	}
	return &winSQLiteRows{c: c, stmt: stmt, cols: cols}, nil
}

type winSQLiteRows struct {
	c      *winSQLiteConn
	stmt   uintptr
	cols   []string
	done   bool
	closed bool
}

func (r *winSQLiteRows) Columns() []string { return r.cols }
func (r *winSQLiteRows) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	if r.stmt != 0 {
		return r.c.finalize(r.stmt)
	}
	return nil
}

func (r *winSQLiteRows) Next(dest []driver.Value) error {
	if r.closed || r.done {
		return io.EOF
	}
	rc, _, _ := r.c.api.step.Call(r.stmt)
	code := int32(rc)
	switch code {
	case sqliteRow:
		for i := range dest {
			val, err := r.c.column(r.stmt, i)
			if err != nil {
				return err
			}
			dest[i] = val
		}
		return nil
	case sqliteDone:
		r.done = true
		return io.EOF
	default:
		return r.c.err("读取查询结果", code)
	}
}

func (c *winSQLiteConn) column(stmt uintptr, i int) (driver.Value, error) {
	typ, _, _ := c.api.columnType.Call(stmt, uintptr(i))
	switch int32(typ) {
	case 1: // SQLITE_INTEGER
		v, _, _ := c.api.columnInt64.Call(stmt, uintptr(i))
		return int64(v), nil
	case 2: // SQLITE_FLOAT
		return nil, errors.New("store: 当前驱动不读取浮点列")
	case 3: // SQLITE_TEXT
		p, _, _ := c.api.columnText.Call(stmt, uintptr(i))
		n, _, _ := c.api.columnBytes.Call(stmt, uintptr(i))
		if p == 0 || int32(n) <= 0 {
			return "", nil
		}
		return string(unsafe.Slice((*byte)(unsafe.Pointer(p)), int(int32(n)))), nil
	case 4: // SQLITE_BLOB
		p, _, _ := c.api.columnBlob.Call(stmt, uintptr(i))
		n, _, _ := c.api.columnBytes.Call(stmt, uintptr(i))
		if p == 0 || int32(n) <= 0 {
			return []byte{}, nil
		}
		return append([]byte(nil), unsafe.Slice((*byte)(unsafe.Pointer(p)), int(int32(n)))...), nil
	default: // SQLITE_NULL
		return nil, nil
	}
}

type winSQLiteTx struct {
	c *winSQLiteConn
}

func (t *winSQLiteTx) Commit() error   { return t.c.execDirect("COMMIT") }
func (t *winSQLiteTx) Rollback() error { return t.c.execDirect("ROLLBACK") }

type sqliteResult struct {
	lastInsertID int64
	rowsAffected int64
}

func (r sqliteResult) LastInsertId() (int64, error) { return r.lastInsertID, nil }
func (r sqliteResult) RowsAffected() (int64, error) { return r.rowsAffected, nil }

var (
	_ driver.Driver  = (*winsqliteDriver)(nil)
	_ driver.Conn    = (*winSQLiteConn)(nil)
	_ driver.Execer  = (*winSQLiteConn)(nil)
	_ driver.Queryer = (*winSQLiteConn)(nil)
	_ driver.Stmt    = (*winSQLiteStmt)(nil)
	_ driver.Rows    = (*winSQLiteRows)(nil)
	_ driver.Tx      = (*winSQLiteTx)(nil)
)
