//go:build cgo

package ducklake

import (
	"database/sql"
	"net/url"

	_ "github.com/mattn/go-sqlite3"
)

func init() {
	sqliteOpen = func(path string) (*sql.DB, error) {
		return sql.Open("sqlite3", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=ro")
	}
}
