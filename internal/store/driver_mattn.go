//go:build mattn

package store

import (
	"errors"
	"net/url"
	"strconv"

	"github.com/mattn/go-sqlite3" // registers the "sqlite3" database/sql driver; needs cgo
)

// driverName, dsn and damaged for github.com/mattn/go-sqlite3 (the C SQLite through
// cgo), selected by the build tag mattn and CGO_ENABLED=1. It names each
// setting as its own parameter; see driver_modernc.go for what each
// connection sets.
const driverName = "sqlite3"

func dsn(path string, readOnly bool, cacheKiB int) string {
	q := url.Values{}
	q.Set("_busy_timeout", "5000")
	if readOnly {
		q.Set("mode", "ro")
	} else {
		q.Set("_journal_mode", "WAL")
		q.Set("_synchronous", "NORMAL")
		q.Set("_foreign_keys", "1")
		q.Set("_cache_size", strconv.Itoa(-cacheKiB))
		q.Set("_txlock", "immediate")
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}
	return u.String()
}

// damaged reports whether err is SQLite saying a database file is corrupt
// or not a database.
func damaged(err error) bool {
	var e sqlite3.Error
	return errors.As(err, &e) && (e.Code == sqlite3.ErrCorrupt || e.Code == sqlite3.ErrNotADB)
}
