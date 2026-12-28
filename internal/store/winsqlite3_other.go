//go:build !windows || !amd64

package store

import (
	"database/sql"
	"database/sql/driver"
	"errors"
)

// sqliteDriverName 与 Windows 驱动保持一致；非 Windows/amd64 平台注册一个
// 返回明确错误的占位驱动，让包可编译、调用方得到可理解的错误。
const sqliteDriverName = "winsqlite3"

type unavailableSQLiteDriver struct{}

func (unavailableSQLiteDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("store: 当前平台不支持 winsqlite3.dll（仅支持 Windows amd64）")
}

func init() {
	sql.Register(sqliteDriverName, unavailableSQLiteDriver{})
}
