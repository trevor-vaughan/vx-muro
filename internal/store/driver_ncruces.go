//go:build ncruces

package store

import (
	"errors"
	"fmt"
	"net/url"

	"github.com/ncruces/go-sqlite3"
	_ "github.com/ncruces/go-sqlite3/driver" // registers the "sqlite3" database/sql driver
)

// driverName, dsn and damaged for github.com/ncruces/go-sqlite3 (SQLite translated to
// Go through Wasm, no cgo), selected by the build tag ncruces. It takes the
// same _pragma and _txlock parameters as the default driver; see
// driver_modernc.go for what each connection sets.
const driverName = "sqlite3"

func dsn(path string, readOnly bool, cacheKiB int) string {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	// The VFS creates -wal with 0666 minus umask (SQLite deletes and recreates
	// it over a store's life); modeof makes it copy the 0600 database file.
	q.Set("modeof", path)
	if readOnly {
		q.Set("mode", "ro")
	} else {
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "synchronous(NORMAL)")
		q.Add("_pragma", "foreign_keys(1)")
		q.Add("_pragma", fmt.Sprintf("cache_size(-%d)", cacheKiB))
		q.Set("_txlock", "immediate")
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}
	return u.String()
}

// damaged reports whether err is SQLite saying a database file is corrupt
// or not a database.
func damaged(err error) bool {
	return errors.Is(err, sqlite3.CORRUPT) || errors.Is(err, sqlite3.NOTADB)
}
