package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

// SpoolFormat is the spool file's PRAGMA user_version.
const SpoolFormat = 2

const spoolSchema = `
CREATE TABLE IF NOT EXISTS spool (
  seq         INTEGER PRIMARY KEY AUTOINCREMENT,
  received_at INTEGER NOT NULL, -- unix milliseconds
  command     TEXT NOT NULL,
  version     TEXT NOT NULL,
  certname    TEXT NOT NULL,
  encoding    TEXT NOT NULL,    -- Content-Encoding as received
  size        INTEGER NOT NULL, -- the document's size decompressed
  records     TEXT NOT NULL,    -- the staged collection records taken (JSON)
  body        BLOB NOT NULL,    -- as received
  sender      TEXT NOT NULL DEFAULT '' -- SpoolEntry.Sender
);`

// spoolAddSender makes a format-1 spool table this format's. Its commands were
// answered 200, so they are kept, their sender unknown.
const spoolAddSender = `ALTER TABLE spool ADD COLUMN sender TEXT NOT NULL DEFAULT '';`

// Spool is the command spool of command_ack: queued: commands answered
// 200 and not yet stored, in a SQLite file of their own, apart from the
// store so that adding to it never waits on the store's writer. It is in
// WAL mode with synchronous=NORMAL: a command it has added survives the
// process crashing, not necessarily the machine losing power.
type Spool struct {
	log    *slog.Logger
	db     *sql.DB
	path   string
	lock   *os.File     // holds <path>.lock until Close
	damage damageReport // see NoteError
}

// SpoolEntry is one spooled command.
type SpoolEntry struct {
	Seq                                  int64
	ReceivedAt                           time.Time
	Command, Version, Certname, Encoding string
	// Sender is the certname of the client certificate that sent the command;
	// Certname is the host it is for.
	Sender  string
	Size    int64 // the document's size decompressed
	Records []CollectionRecord
	// RecordsSize is the length of Records as spooled (set by After).
	RecordsSize int64
	Body        []byte
	// Err is set instead of the fields above when the row cannot be read
	// back (Spool.After); the row should be removed.
	Err error
}

// SpoolStats is what a spool holds. Bytes is what its rows take: each
// certname, sender, body as received and staged collection records as spooled
// (SpoolRow.Size).
type SpoolStats struct {
	Rows, Bytes int64
	Oldest      time.Time // zero when empty
}

// SpoolRow is a SpoolEntry encoded for the spool (NewSpoolRow).
type SpoolRow struct {
	e       SpoolEntry
	records string
}

// NewSpoolRow encodes e (its Seq, RecordsSize and Err ignored) for Add.
func NewSpoolRow(e SpoolEntry) (SpoolRow, error) {
	recs, err := encodeRecords(e.Records)
	if err != nil {
		return SpoolRow{}, fmt.Errorf("spool: %w", err)
	}
	e.Records = nil // not kept while the row waits for room
	return SpoolRow{e: e, records: recs}, nil
}

// SpoolRowSize bounds the memory that a command's staged records take until
// its row is spooled: the records, of the given size, a copy of their matched
// sets as lists, and their text (of encoded bytes) in the encoder's buffer,
// which grows by doubling, and in the two copies made from it.
func SpoolRowSize(records, encoded int64) int64 { return 2*records + 5*encoded }

// Size is the bytes r takes in the spool, as Stats and Delete count them:
// its certname, its sender, its body and its encoded records.
func (r SpoolRow) Size() int64 {
	return int64(len(r.e.Certname) + len(r.e.Sender) + len(r.e.Body) + len(r.records))
}

// OpenSpool opens or creates the spool at path (mode 0600, its directory
// created 0700 when missing). It refuses a path that is a symbolic link (as
// it does one at its -wal, -shm or .lock file), or that is one of storeFiles
// (Store.Files) under another name, before writing to it, and a spool written
// by another spool format, naming the file; format 1 is migrated. An error by
// which SQLite says the spool is damaged carries AdviseIfSpoolDamaged's advice.
// log gets what NoteError finds.
func OpenSpool(path string, log *slog.Logger, storeFiles ...string) (*Spool, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("spool: %w", err)
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("spool %s is a symbolic link; give the file's own path", path)
		}
		for _, f := range storeFiles {
			if sf, err := os.Stat(f); err == nil && os.SameFile(fi, sf) {
				return nil, fmt.Errorf("spool %s is the store's file %s; the spool needs a file of its own", path, f)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("spool: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("spool: %w", err)
	}
	// Locked before the spool file is created or changed, so a refused
	// second vx-muro touches nothing.
	lock, err := lockFile(path+".lock", "spool")
	if err != nil {
		return nil, err
	}
	// Created here, not by SQLite, which follows a symlink at its -wal (see
	// openLocked). The Lstat above names a link plainly; this also refuses
	// one put there since.
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		f, err := openPrivate(p)
		if err == nil {
			err = f.Close()
		}
		if err != nil {
			_ = lock.Close() // the error being returned is the one that matters
			return nil, fmt.Errorf("spool: %w", err)
		}
	}
	sp, err := openSpoolLocked(path, log, lock)
	if err != nil {
		_ = lock.Close() // the error being returned is the one that matters
		return nil, AdviseIfSpoolDamaged(err, path)
	}
	return sp, nil
}

// openSpoolLocked is OpenSpool after path.lock is held; on success the Spool owns lock.
func openSpoolLocked(path string, log *slog.Logger, lock *os.File) (*Spool, error) {
	db, err := sql.Open(driverName, dsn(path, false, spoolCacheKiB))
	if err != nil {
		return nil, fmt.Errorf("spool: open %s: %w", path, err)
	}
	// One connection: SQLite writes one at a time anyway, and the feeder's
	// reads are short.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		_ = db.Close() // the error being returned is the one that matters
		return nil, fmt.Errorf("spool %s: %w", path, err)
	}
	if v != 0 && v != 1 && v != SpoolFormat {
		_ = db.Close() // the error being returned is the one that matters
		return nil, fmt.Errorf("spool %s: format %d, this vx-muro uses %d; stop vx-muro and delete the file (its commands are lost: the agents' next runs resend facts and catalogs, not deactivations; see \"A stuck spool\" in docs/user/recovery.md)", path, v, SpoolFormat)
	}
	if err := setSpoolSchema(db); err != nil {
		_ = db.Close() // the error being returned is the one that matters
		return nil, fmt.Errorf("spool %s: %w", path, err)
	}
	return &Spool{log: log, db: db, path: path, lock: lock}, nil
}

// setSpoolSchema creates or migrates the spool table and sets the spool's
// format, in one transaction. The table, not the format, says whether to
// migrate: format 1 made the table before it set the format, so a crash
// between the two left format 0.
func setSpoolSchema(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no effect once committed
	if _, err := tx.Exec(spoolSchema); err != nil {
		return err
	}
	var senders int
	if err := tx.QueryRow(`SELECT count(*) FROM pragma_table_info('spool') WHERE name = 'sender'`).Scan(&senders); err != nil {
		return err
	}
	if senders == 0 {
		if _, err := tx.Exec(spoolAddSender); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, SpoolFormat)); err != nil {
		return err
	}
	return tx.Commit()
}

// Path is the spool file's absolute path.
func (s *Spool) Path() string { return s.path }

// OnDamage is Store.OnDamage for the spool's file.
func (s *Spool) OnDamage(f func()) { s.damage.onDamage(f) }

// NoteError is Store.NoteError for an error of this spool, with
// AdviseIfSpoolDamaged's advice.
func (s *Spool) NoteError(err error) {
	s.damage.note(err, func() { s.log.Error(spoolDamaged, "error", AdviseIfSpoolDamaged(err, s.path)) })
}

// Close closes the spool. A spool closed empty gives back the disk space
// a burst made it take (VACUUM); one closed with commands in it keeps its
// size. Either way its write-ahead log is emptied into it.
func (s *Spool) Close() error {
	var rows int64
	err := s.db.QueryRow(`SELECT count(*) FROM spool`).Scan(&rows)
	if err == nil && rows == 0 {
		_, err = s.db.Exec(`VACUUM`)
	}
	_, ckErr := s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return errors.Join(err, ckErr, s.db.Close(), s.lock.Close())
}

// Add spools r and returns its sequence number, which orders it after
// every command added before.
func (s *Spool) Add(ctx context.Context, r SpoolRow) (int64, error) {
	e := r.e
	var seq int64
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO spool (received_at, command, version, certname, encoding, size, records, body, sender)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING seq`,
		e.ReceivedAt.UnixMilli(), e.Command, e.Version, e.Certname, e.Encoding, e.Size, r.records, e.Body, e.Sender).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("spool: %w", err)
	}
	return seq, nil
}

// After returns up to limit entries with sequence numbers above seq, in
// order. A row that cannot be read back is returned with only Seq and Err.
func (s *Spool) After(ctx context.Context, seq int64, limit int) ([]SpoolEntry, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT seq, received_at, command, version, certname, encoding, size, records, body, sender
		FROM spool WHERE seq > ? ORDER BY seq LIMIT ?`, seq, limit)
	if err != nil {
		return nil, fmt.Errorf("spool: %w", err)
	}
	defer func() { _ = rows.Close() }() // rows.Err reports iteration failures
	var out []SpoolEntry
	for rows.Next() {
		var e SpoolEntry
		var at sql.NullInt64
		var cmd, ver, cert, enc, recs, sender sql.NullString
		var size sql.NullInt64
		var body []byte
		if err := rows.Scan(&e.Seq, &at, &cmd, &ver, &cert, &enc, &size, &recs, &body, &sender); err != nil {
			// A row of the wrong shape: unreadable, not fatal.
			out = append(out, SpoolEntry{Seq: e.Seq, Err: err})
			continue
		}
		e.ReceivedAt = time.UnixMilli(at.Int64)
		e.Command, e.Version, e.Certname, e.Encoding = cmd.String, ver.String, cert.String, enc.String
		e.Sender = sender.String
		e.Size, e.Body, e.RecordsSize = size.Int64, body, int64(len(recs.String))
		if e.Records, err = decodeRecords(recs.String); err != nil {
			out = append(out, SpoolEntry{Seq: e.Seq, Err: fmt.Errorf("staged collection records: %w", err)})
			continue
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("spool: %w", err)
	}
	return out, nil
}

// Delete removes the entry with sequence number seq and returns the bytes
// it took, as Stats counts them (0 when there was no such entry).
func (s *Spool) Delete(ctx context.Context, seq int64) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `DELETE FROM spool WHERE seq = ? RETURNING `+rowBytes, seq).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("spool: %w", err)
	}
	return n, nil
}

// rowBytes is the bytes a spool row takes (SpoolRow.Size). certname, sender
// and records are TEXT, whose length() counts characters; the casts count
// bytes.
const rowBytes = `length(CAST(certname AS BLOB)) + length(CAST(sender AS BLOB)) + length(body) + length(CAST(records AS BLOB))`

// Stats reads what the spool holds.
func (s *Spool) Stats(ctx context.Context) (SpoolStats, error) {
	var st SpoolStats
	var oldest sql.NullInt64
	err := s.db.QueryRowContext(ctx, `
		SELECT count(*), coalesce(sum(`+rowBytes+`), 0), (SELECT received_at FROM spool ORDER BY seq LIMIT 1)
		FROM spool`).Scan(&st.Rows, &st.Bytes, &oldest)
	if err != nil {
		return st, fmt.Errorf("spool: %w", err)
	}
	if oldest.Valid {
		st.Oldest = time.UnixMilli(oldest.Int64)
	}
	return st, nil
}

// spooledRecord is a staged CollectionRecord as spooled: the fields a
// staged record has (Matched as a list of [type, title, digest] triples).
type spooledRecord struct {
	Certname, Type, Filter, Digest string
	At                             int64
	Matched                        [][3]string `json:",omitempty"` // type, title, digest
}

func encodeRecords(recs []CollectionRecord) (string, error) {
	out := make([]spooledRecord, 0, len(recs))
	for _, r := range recs {
		sr := spooledRecord{Certname: r.Certname, Type: r.Type, Filter: r.Filter, Digest: r.Digest, At: r.At.UnixNano()}
		if len(r.Matched) > 0 {
			sr.Matched = make([][3]string, 0, len(r.Matched))
		}
		for ref, d := range r.Matched {
			sr.Matched = append(sr.Matched, [3]string{ref.Type, ref.Title, d})
		}
		out = append(out, sr)
	}
	b, err := json.Marshal(out)
	return string(b), err
}

func decodeRecords(s string) ([]CollectionRecord, error) {
	var in []spooledRecord
	if err := json.Unmarshal([]byte(s), &in); err != nil {
		return nil, err
	}
	out := make([]CollectionRecord, 0, len(in))
	for _, sr := range in {
		r := CollectionRecord{Certname: sr.Certname, Type: sr.Type, Filter: sr.Filter, Digest: sr.Digest, At: time.Unix(0, sr.At)}
		if sr.Matched != nil {
			r.Matched = make(map[wire.Ref]string, len(sr.Matched))
			for _, m := range sr.Matched {
				r.Matched[wire.Ref{Type: m[0], Title: m[1]}] = m[2]
			}
		}
		out = append(out, r)
	}
	return out, nil
}
