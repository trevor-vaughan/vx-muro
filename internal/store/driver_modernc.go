//go:build !ncruces && !mattn

package store

import (
	"errors"
	"fmt"
	"net/url"

	"modernc.org/sqlite" // registers the "sqlite" database/sql driver
	sqlite3 "modernc.org/sqlite/lib"
)

// driverName, dsn and damaged are the only driver-specific code in the store. This
// file is the default driver, modernc.org/sqlite (pure Go); the build tags
// ncruces and mattn select driver_ncruces.go or driver_mattn.go instead
// (docs/maintainer/performance.md compares them).
const driverName = "sqlite"

// dsn returns a file: URI for the database at the absolute path. The read-only
// pool opens with SQLite's mode=ro and ignores cacheKiB; a writing connection
// turns on WAL and foreign keys, takes the write lock at BEGIN so a
// transaction never fails to upgrade, and keeps a page cache of cacheKiB
// (storeCacheKiB or spoolCacheKiB).
func dsn(path string, readOnly bool, cacheKiB int) string {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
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
	var e *sqlite.Error
	if !errors.As(err, &e) {
		return false
	}
	code := e.Code() & 0xff // Code may be an extended result code
	return code == sqlite3.SQLITE_CORRUPT || code == sqlite3.SQLITE_NOTADB
}
