// Package store keeps the vx-muro graph in SQLite. All writes go through one
// writer goroutine (Submit); reads use a separate read-only connection pool.
package store

import (
	"cmp"
	"context"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

//go:embed schema.sql
var schemaSQL string

// Page caches of the two writing connections (SQLite's default is 2 MiB).
const (
	// storeCacheKiB lets a catalog write's B-tree descents into a
	// multi-gigabyte store mostly hit memory, and a group commit of many new
	// hosts' rows (their index pages scattered across the store) need not
	// spill dirty pages to the log before it commits: at 64 MiB a 1,000-host
	// fill read and spilled enough to take 13% longer.
	storeCacheKiB = 256 << 10
	// spoolCacheKiB is small: the spool appends, reads in sequence order and
	// deletes.
	spoolCacheKiB = 8 << 10
)

// readIdleTime is how long a read connection may sit unused before it is
// closed. The drivers built with SQLITE_ENABLE_MEMORY_MANAGEMENT (modernc's)
// give every connection of the process one page cache budget and one
// eviction list, so a large read takes pages from the writer's cache; kept
// by an idle connection, they leave the writer no room, and it reads every
// page from the file again. That made a full change of 10,000 hosts about
// 1.5 times slower (docs/maintainer/performance.md). database/sql checks at
// most once a second.
const readIdleTime = time.Second

// inListChunk is how many values one statement's IN list binds; a longer list
// is split. It is far under the 32,766 bound parameters a statement may have
// in each of the three drivers, leaving room for its other parameters.
const inListChunk = 500

// SchemaVersion is the schema_version a store directory must carry; the
// version output and vx_muro_build_info report it.
const SchemaVersion = "6"

// ErrWriteTimeout is returned by Submit when the job has not committed by its
// deadline. The job is abandoned and never commits.
var ErrWriteTimeout = errors.New("write not committed within write_timeout")

// ErrTimeoutAlone wraps ErrWriteTimeout for a job whose deadline passed
// while it ran in a transaction of its own: the time went on that job. Any
// other ErrWriteTimeout means the deadline passed before the job started
// running alone (it waited behind the writer: a stalled disk, a long
// checkpoint, other jobs, or a batch it shared), which says nothing about
// the job itself.
var ErrTimeoutAlone = fmt.Errorf("%w: the job ran alone past its deadline", ErrWriteTimeout)

// walTruncateBytes is the -wal size past which the writer truncates the log
// after a commit (see checkpointWAL). A variable so tests can lower it.
var walTruncateBytes int64 = 64 << 20

// walAutocheckpointPages is the writer's PRAGMA wal_autocheckpoint, in place
// of SQLite's 1,000: SQLite checkpoints after a commit that leaves that many
// pages in the log, and a group commit of new hosts writes several thousand,
// so at 1,000 that was after every commit, copying index pages that the next
// commits rewrite. At 8,192 pages (32 MiB, under walTruncateBytes) a
// 1,000-host fill was 1.2% faster (48.2-48.3 s against 48.7-49.1 s).
const walAutocheckpointPages = 8192

// ErrClosed is returned by Submit after Close.
var ErrClosed = errors.New("store closed")

// ErrInternal is returned by Submit when a job's fn or after panicked. The
// panic is logged at ERROR with its stack and the writer goes on serving.
var ErrInternal = errors.New("store: internal error in a write job")

// ErrJobPanicked and ErrAfterPanicked tell which part panicked; the error
// Submit returns wraps ErrInternal and one of them. A job whose fn panicked
// committed nothing; one whose after panicked has committed.
var (
	ErrJobPanicked   = errors.New("the job panicked")
	ErrAfterPanicked = errors.New("the job's after hook panicked, after its commit")
)

// Store is an open vx-muro database.
type Store struct {
	log       *slog.Logger
	write     *sql.DB // one connection, used only by the writer goroutine
	read      *sql.DB // mode=ro pool for queries
	createdAt time.Time
	// resources is count(*) of host_resources: read from meta at Open, then
	// moved by each committed write (after hooks run on the writer
	// goroutine), so neither Open nor the metrics scrape scans the table.
	resources atomic.Int64
	// walPath is the database's -wal file. readGate is held shared by every
	// read on the read pool, once it has its connection (readConn), and
	// exclusively by checkpointWAL, so the log can be emptied between
	// reads.
	walPath  string
	readGate sync.RWMutex
	// afterPanic is called on the writer goroutine when an after hook
	// panics (see OnAfterPanic).
	afterPanic atomic.Pointer[func()]
	damage     damageReport // see NoteError

	// lastCommit is how long the last group commit's COMMIT took, which a
	// batch allows for (runBatch); only the writer goroutine uses it.
	lastCommit time.Duration

	// abandons counts jobs whose callers gave up, so a batch notices one
	// without checking every job after every other.
	abandons atomic.Int64

	// known is what the writer knows is committed of the rows catalogs
	// share; only the writer goroutine uses it.
	known *knownRows

	// holders is the in-memory index of which hosts hold each body, equal to
	// host_resources and hosts after every commit (applyHolders). It is
	// unusable while it may not be: from a panic while applying a commit's
	// changes until a rebuild succeeds; its readers then refuse with
	// ErrHoldersUnavailable. holdersRebuilt is called after the rebuild a
	// panic caused (see OnHoldersRebuild).
	holders        *holders
	holdersRebuilt atomic.Pointer[func()]

	// rebuildFailures counts the consecutive failed rebuilds of holders and
	// rebuildRetryAt is the earliest time the next one may run (see
	// applyHolders); only the writer goroutine uses them. now is the clock
	// they read, replaced by tests.
	rebuildFailures int
	rebuildRetryAt  time.Time
	now             func() time.Time

	// digests is the catalog_digest last committed for each host, for
	// PrepareCatalog.
	digests catalogDigests

	// onCommit, if set (tests only, before the first write), is called
	// on the writer goroutine with the number of jobs each commit applied.
	onCommit func(jobs int)

	lock      *os.File // holds <dir>/vx-muro.lock until Close
	jobs      chan *job
	quit      chan struct{}
	stopped   chan struct{}
	closeOnce sync.Once
	closeErr  error
}

// Open locks <dir>/vx-muro.lock (a second vx-muro on dir is refused, not
// waited for), then opens or creates <dir>/vx-muro.db, applies the schema and starts the
// writer goroutine. dir is created (or tightened) to mode 0700 and the
// database file to 0600. readConns (max_read_connections, at least 1) caps
// the read pool's open connections; reads beyond it wait for one to free.
func Open(dir string, readConns int, log *slog.Logger) (*Store, error) {
	if readConns < 1 {
		return nil, fmt.Errorf("store: read connections %d, want at least 1", readConns)
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	lock, err := lockFile(filepath.Join(dir, "vx-muro.lock"), "store")
	if err != nil {
		return nil, err
	}
	s, err := openLocked(dir, readConns, log, lock)
	if err != nil {
		_ = lock.Close() // the error being returned is the one that matters
		return nil, AdviseIfDamaged(err, filepath.Join(dir, DBFile))
	}
	return s, nil
}

// AdviseIfDamaged returns err with what to delete added, on the same line,
// if it is SQLite finding the store's database file db damaged, and err
// unchanged otherwise. It is for errors that stop vx-muro at startup: Open's,
// and those of the reads made before serving (NoteError reports later ones).
func AdviseIfDamaged(err error, db string) error {
	// Only for damage: deleting the store loses data, and would cure nothing
	// else.
	if !damaged(err) {
		return err
	}
	return fmt.Errorf("%w; the store is damaged: delete %s, %s-wal and %s-shm (not the spool) to rebuild it (see docs/user/recovery.md)", err, db, db, db)
}

// AdviseIfSpoolDamaged returns err with the guide to follow added, on the same
// line, if it is SQLite finding the command spool at path damaged, and err
// unchanged otherwise. It does not say to delete the spool: that can hold
// deactivations, which nothing sends again, so they are to be listed first.
func AdviseIfSpoolDamaged(err error, path string) error {
	if !damaged(err) {
		return err
	}
	return fmt.Errorf("%w; the command spool %s is damaged: follow \"A damaged spool\" in docs/user/recovery.md; the deactivations accepted and still in it are not resent", err, path)
}

// storeDamaged and spoolDamaged are the messages of the records that NoteError
// logs, of a Store and of a Spool.
const (
	storeDamaged = "the store is damaged; stop vx-muro before deleting anything"
	spoolDamaged = "the command spool is damaged; stop vx-muro before deleting anything"
)

// damageReport is what NoteError and OnDamage keep, of a Store and of a Spool.
type damageReport struct {
	mu    sync.Mutex
	found bool
	hook  func()
}

// note calls log and then the hook, if there is one yet, the first time err
// says that a database file is damaged.
func (d *damageReport) note(err error, log func()) {
	if !damaged(err) {
		return
	}
	d.mu.Lock()
	first, hook := !d.found, d.hook
	d.found = true
	d.mu.Unlock()
	if !first {
		return
	}
	log()
	if hook != nil {
		hook()
	}
}

// onDamage sets the hook, and calls it if damage has been noted before.
func (d *damageReport) onDamage(f func()) {
	d.mu.Lock()
	d.hook = f
	found := d.found
	d.mu.Unlock()
	if found {
		f()
	}
}

// OnDamage sets f to be called once, when NoteError is first given an error
// that says the store's file is damaged, or now if it has been. f runs on the
// goroutine that met the damage, which can be the writer's: it must not block
// or call back into the Store.
func (s *Store) OnDamage(f func()) { s.damage.onDamage(f) }

// NoteError looks for damage in err, an error of this store. Whoever logs such
// an error passes it here too. The first that is SQLite finding the store's
// file damaged is logged at ERROR with AdviseIfDamaged's advice and reported to
// OnDamage's hook; the store goes on, and every other error, nil included, is
// ignored.
func (s *Store) NoteError(err error) {
	s.damage.note(err, func() { s.log.Error(storeDamaged, "error", AdviseIfDamaged(err, s.Files()[0])) })
}

// DBFile is the name of the database file Open uses in its directory.
const DBFile = "vx-muro.db"

// openLocked is Open after the lock on dir is held; on success the Store owns lock.
func openLocked(dir string, readConns int, log *slog.Logger, lock *os.File) (*Store, error) {
	path := filepath.Join(dir, DBFile)
	// Create the files ourselves so SQLite never creates them with a
	// umask-derived mode. The modernc and mattn builds give -wal and -shm
	// the database file's mode, but the ncruces VFS creates them 0666 minus
	// umask, so all three are created or tightened here. An empty -wal or
	// -shm is a valid starting state for SQLite.
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		f, err := openPrivate(p)
		if err != nil {
			return nil, fmt.Errorf("store: %w", err)
		}
		if err := f.Close(); err != nil {
			return nil, fmt.Errorf("store: %w", err)
		}
	}

	write, err := sql.Open(driverName, dsn(path, false, storeCacheKiB))
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	write.SetMaxOpenConns(1)
	write.SetMaxIdleConns(1)
	write.SetConnMaxLifetime(0)
	write.SetConnMaxIdleTime(0)
	createdAt, err := initSchema(write, path, time.Now())
	if err != nil {
		_ = write.Close() // the error being returned is the one that matters
		return nil, fmt.Errorf("store: %s: %w", path, err)
	}
	resources, err := resourceCount(write)
	if err != nil {
		_ = write.Close() // the error being returned is the one that matters
		return nil, fmt.Errorf("store: %s: counting resources: %w", path, err)
	}
	// Set here, not in dsn, because not every driver takes it there;
	// should database/sql reopen the writer's connection, SQLite's default
	// applies again, slower but correct.
	if _, err := write.Exec(fmt.Sprintf(`PRAGMA wal_autocheckpoint = %d`, walAutocheckpointPages)); err != nil {
		_ = write.Close() // the error being returned is the one that matters
		return nil, fmt.Errorf("store: %s: %w", path, err)
	}
	read, err := sql.Open(driverName, dsn(path, true, 0))
	if err != nil {
		_ = write.Close() // the error being returned is the one that matters
		return nil, fmt.Errorf("store: open %s read-only: %w", path, err)
	}
	read.SetMaxOpenConns(readConns)
	read.SetMaxIdleConns(readConns)
	read.SetConnMaxIdleTime(readIdleTime)
	if err := read.Ping(); err != nil {
		_ = write.Close() // the error being returned is the one that matters
		_ = read.Close()  // the error being returned is the one that matters
		return nil, fmt.Errorf("store: open %s read-only: %w", path, err)
	}

	s := &Store{
		log:       log,
		write:     write,
		read:      read,
		createdAt: createdAt,
		walPath:   path + "-wal",
		known:     newKnownRows(),
		holders:   newHolders(),
		now:       time.Now,
		lock:      lock,
		jobs:      make(chan *job, maxBatchJobs),
		quit:      make(chan struct{}),
		stopped:   make(chan struct{}),
	}
	s.resources.Store(resources)
	if err := s.rebuildHolders(); err != nil {
		_ = write.Close() // the error being returned is the one that matters
		_ = read.Close()  // the error being returned is the one that matters
		return nil, fmt.Errorf("store: %s: %w", path, err)
	}
	go s.writer()
	return s, nil
}

// loadHolders replaces h with the hosts and host_resources rows db holds,
// and returns how many rows it read. It scans host_resources once, with a
// worker per connection db may open (scanHolderRows).
func loadHolders(ctx context.Context, db *sql.DB, h *holders) (int64, error) {
	var n int64
	err := h.load(
		func(yield func(id int64, certname string, active bool) bool) error {
			return scanHolders(ctx, db, `SELECT id, certname, deactivated_at IS NULL AND expired_at IS NULL FROM hosts`,
				func(rows *sql.Rows) (bool, error) {
					var id int64
					var certname string
					var active bool
					if err := rows.Scan(&id, &certname, &active); err != nil {
						return false, err
					}
					return yield(id, certname, active), nil
				})
		},
		func(yield func(body, host int64) bool) error {
			return scanHolderRows(ctx, db, &n, yield)
		})
	return n, err
}

// holderRowsBatch is how many (body, host) pairs a scan worker hands over at
// a time, and maxHolderScanners the most workers: past a few, the consumer
// in load is the limit.
const (
	holderRowsBatch   = 8192
	maxHolderScanners = 8
)

// scanHolderRows reads host_resources and calls yield for every row, adding
// the count to *n, until yield returns false. A worker per read connection
// db may open (at most maxHolderScanners) scans a range of host ids, and
// the caller's goroutine, which alone calls yield, takes their batches in
// no particular order. A row's host id is the primary key's first column,
// so each range is one seek and an ordered scan.
func scanHolderRows(ctx context.Context, db *sql.DB, n *int64, yield func(body, host int64) bool) error {
	var lo, hi sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT min(host_id), max(host_id) FROM host_resources`).Scan(&lo, &hi); err != nil {
		return err
	}
	if !lo.Valid {
		return nil
	}
	workers := min(max(db.Stats().MaxOpenConnections, 1), maxHolderScanners)
	span := (hi.Int64-lo.Int64)/int64(workers) + 1

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	batches := make(chan [][2]int64, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for w := range workers {
		from := lo.Int64 + int64(w)*span
		wg.Add(1)
		go func() {
			defer wg.Done()
			var body, host int64 // outside the row func: Scan's pointers would otherwise be allocated per row
			batch := make([][2]int64, 0, holderRowsBatch)
			errs[w] = scanHolders(ctx, db, `SELECT body_id, host_id FROM host_resources WHERE host_id >= ? AND host_id < ?`,
				func(rows *sql.Rows) (bool, error) {
					if err := rows.Scan(&body, &host); err != nil {
						return false, err
					}
					batch = append(batch, [2]int64{body, host})
					if len(batch) < holderRowsBatch {
						return true, nil
					}
					select {
					case batches <- batch:
						batch = make([][2]int64, 0, holderRowsBatch)
						return true, nil
					case <-ctx.Done():
						return false, ctx.Err()
					}
				}, from, from+span)
			if errs[w] == nil && len(batch) > 0 {
				select {
				case batches <- batch:
				case <-ctx.Done():
					errs[w] = ctx.Err()
				}
			}
		}()
	}
	go func() { wg.Wait(); close(batches) }()

	stopped := false
	for batch := range batches {
		for _, r := range batch {
			if stopped {
				break
			}
			if !yield(r[0], r[1]) {
				stopped = true
				cancel()
			} else {
				*n++
			}
		}
	}
	if stopped {
		return nil // the workers' errors are the cancel's
	}
	// The first only: workers that meet the same damage would repeat it,
	// each on a line of its own.
	return cmp.Or(errs...)
}

// scanHolders runs query with args on db and calls row for each row until it
// returns false or an error.
func scanHolders(ctx context.Context, db *sql.DB, query string, row func(*sql.Rows) (bool, error), args ...any) error {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }() // rows.Err reports iteration failures
	for rows.Next() {
		more, err := row(rows)
		if err != nil {
			return err
		}
		if !more {
			return nil
		}
	}
	return rows.Err()
}

// rebuildHolders loads s.holders from the committed rows, through the read
// pool, and logs at INFO how long it took. It runs on the writer
// goroutine (or in Open, before that starts), so the rows cannot change
// under it. It does not take readGate: a read holds a read-pool connection
// before it takes the gate, so a rebuild that held the gate and then waited
// for pool connections could wait forever on reads queued behind it.
// None is needed: load builds the index apart and swaps it in under the
// index's own lock, and until then a rebuild after a panic leaves the index
// marked unusable, which reads see as ErrHoldersUnavailable. On an error
// the index is left as it was, usable or not.
func (s *Store) rebuildHolders() error {
	start := time.Now()
	rows, err := loadHolders(context.Background(), s.read, s.holders)
	if err != nil {
		return fmt.Errorf("building the holders index: %w", err)
	}
	s.log.Info("holders index built", "rows", rows, "seconds", time.Since(start).Seconds())
	return nil
}

// Bounds of the wait after a failed holders rebuild: it starts at the
// minimum and doubles per consecutive failure up to the maximum.
const (
	minRebuildBackoff = time.Second
	maxRebuildBackoff = time.Minute
)

// applyHolders applies to s.holders what the transaction that just
// committed staged. If that panics, the index may be half-applied: it is
// marked broken and rebuilt from the rows, which the commit has written,
// and OnHoldersRebuild's hook is called. If the rebuild fails the index
// stays marked broken and a later commit rebuilds it instead of applying
// its changes, until a rebuild succeeds. Each failure postpones the next
// attempt by 1 s, doubling per consecutive failure up to 1 min, so commits
// in between skip the scan of host_resources.
func (s *Store) applyHolders() {
	retry := s.holders.unusable()
	if retry && s.now().Before(s.rebuildRetryAt) {
		return
	}
	if !retry && !s.commitHolders() {
		return
	}
	if err := s.rebuildHolders(); err != nil {
		backoff := min(minRebuildBackoff<<min(s.rebuildFailures, 6), maxRebuildBackoff)
		s.rebuildFailures++
		s.rebuildRetryAt = s.now().Add(backoff)
		s.log.Error("store: holders index rebuild failed; it is rebuilt again after a later commit once the backoff has passed", "error", err, "retry_in", backoff.String())
		s.NoteError(err)
	} else {
		s.rebuildFailures = 0
	}
	if f := s.holdersRebuilt.Load(); !retry && f != nil {
		(*f)()
	}
}

// commitHolders applies what was staged to s.holders and reports whether
// that panicked, which it logs at ERROR; the panicking commit has marked the
// index unusable.
func (s *Store) commitHolders() (panicked bool) {
	defer func() {
		if v := recover(); v != nil {
			s.log.Error("holders index update panicked; rebuilding from host_resources", "panic", fmt.Sprint(v), "stack", string(debug.Stack()))
			panicked = true
		}
	}()
	s.holders.commit()
	return false
}

// OnHoldersRebuild sets f to be called, on the writer goroutine, after each
// rebuild of the holders index that a panic while updating it caused
// (whether or not the rebuild succeeded; a failed one is retried after a
// later commit, with backoff, without calling f again). f must not block or
// call back into the Store's write path.
func (s *Store) OnHoldersRebuild(f func()) {
	s.holdersRebuilt.Store(&f)
}

// initSchema refuses a store written by another schema version, naming the
// files of the database at path to delete; applies schema.sql, records
// schema_version and created_at on first use, and returns created_at.
func initSchema(db *sql.DB, path string, now time.Time) (time.Time, error) {
	tx, err := db.Begin()
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = tx.Rollback() }() // ErrTxDone after Commit; on an error path that error is returned

	var hasMeta int
	if err := tx.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'meta'`).Scan(&hasMeta); err != nil {
		return time.Time{}, err
	}
	if hasMeta == 1 {
		var v string
		err := tx.QueryRow(`SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&v)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, err
		}
		if err == nil && v != SchemaVersion {
			return time.Time{}, fmt.Errorf("schema_version is %q, this vx-muro uses %q; delete %s, %s-wal and %s-shm (not the spool) to rebuild the store (see docs/user/recovery.md)", v, SchemaVersion, path, path, path)
		}
	}
	if _, err := tx.Exec(schemaSQL); err != nil {
		return time.Time{}, fmt.Errorf("apply schema: %w", err)
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO meta(key, value) VALUES ('schema_version', ?), ('created_at', ?)`,
		SchemaVersion, strconv.FormatInt(now.UnixMilli(), 10)); err != nil {
		return time.Time{}, err
	}
	var created string
	if err := tx.QueryRow(`SELECT value FROM meta WHERE key = 'created_at'`).Scan(&created); err != nil {
		return time.Time{}, err
	}
	ms, err := strconv.ParseInt(created, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("meta created_at %q: %w", created, err)
	}
	if err := tx.Commit(); err != nil {
		return time.Time{}, err
	}
	return time.UnixMilli(ms).UTC(), nil
}

// resourceCount returns the host_resources row count kept in meta under
// resource_count, which every write that adds or removes resource rows moves
// in its own transaction. A store without it (one written before the count
// was kept) is counted once and the count recorded.
func resourceCount(db *sql.DB) (int64, error) {
	var v string
	err := db.QueryRow(`SELECT value FROM meta WHERE key = 'resource_count'`).Scan(&v)
	if err == nil {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("meta resource_count %q: %w", v, err)
		}
		return n, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	var n int64
	if err := db.QueryRow(`SELECT count(*) FROM host_resources`).Scan(&n); err != nil {
		return 0, err
	}
	if _, err := db.Exec(`INSERT INTO meta(key, value) VALUES ('resource_count', ?)`, strconv.FormatInt(n, 10)); err != nil {
		return 0, err
	}
	return n, nil
}

// Files are the store's database file and its -wal and -shm files.
func (s *Store) Files() []string {
	db := strings.TrimSuffix(s.walPath, "-wal")
	return []string{db, s.walPath, db + "-shm"}
}

// CreatedAt is when this store was first created; reopening does not change it.
func (s *Store) CreatedAt() time.Time { return s.createdAt }

// Close stops accepting jobs, waits for the job in progress to finish,
// empties the write-ahead log into the database file, and closes the
// database. Later calls return the first call's result.
//
// SQLite checkpoints on the last connection's close only if that connection
// can write; here the read pool, opened read-only, closes last, so without
// this checkpoint every write since the last one stays in the -wal file.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		close(s.quit)
		<-s.stopped
		s.readGate.Lock()
		var busy, logFrames, checkpointed int64
		ckErr := s.write.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed)
		s.readGate.Unlock()
		if ckErr != nil {
			ckErr = fmt.Errorf("store: checkpoint on close: %w", ckErr)
		} else if busy != 0 {
			s.log.Warn("store: write-ahead log checkpoint on close could not finish; another process held the log past busy_timeout",
				"log_frames", logFrames, "checkpointed_frames", checkpointed)
		}
		s.closeErr = errors.Join(ckErr, s.write.Close(), s.read.Close(), s.lock.Close())
		s.NoteError(s.closeErr)
	})
	return s.closeErr
}

// job states. A job commits only after moving pending -> committing; its caller
// gives up only after moving pending -> abandoned. Whichever happens first wins.
const (
	jobPending = iota
	jobCommitting
	jobAbandoned
)

// Group commit bounds: the writer applies up to maxBatchJobs queued command
// jobs in one transaction, and past the first job no more than
// maxBatchBytes of them (job.size). See runBatch. Each new host's catalog
// dirties thousands of index pages spread across the store, which one
// commit writes to the log once however many catalogs touched them: at a
// 1,000-host fill under command_ack queued, batches of up to 128 made the
// store queryable in 42 s against 53 s at 32. The byte bound keeps a batch
// of large catalogs to seconds, well within write_timeout.
const (
	maxBatchJobs        = 128
	maxBatchBytes int64 = 64 << 20
)

type job struct {
	ctx      context.Context
	deadline time.Time
	fn       func(ctx context.Context, tx *sql.Tx) (func(), error)
	done     chan error // buffered; the writer never blocks on it (answer)
	// batch marks a command job (submitCommand), which may share a
	// transaction with the command jobs queued next to it; size is roughly
	// the bytes it writes.
	batch bool
	size  int64

	mu    sync.Mutex
	state int
	// alone is set (under mu) once the job has started in a transaction of
	// its own (run), unless its batch failed first (oneByOne): a timeout
	// from then on is ErrTimeoutAlone.
	alone bool
}

func (j *job) transition(to int) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.state != jobPending {
		return j.state == to
	}
	j.state = to
	return true
}

// answer ends j with err, on the writer goroutine. It drops fn, and with it
// the command fn writes: j itself stays reachable while the batch it was
// taken with goes on.
func (j *job) answer(err error) {
	j.fn = nil
	j.done <- err
}

// timeoutErr is the error for j's deadline passing: ErrTimeoutAlone once
// j has started in a transaction of its own, else ErrWriteTimeout.
func (j *job) timeoutErr() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.alone {
		return ErrTimeoutAlone
	}
	return ErrWriteTimeout
}

// abandoned reports whether the job's caller has given up on it.
func (j *job) abandoned() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.state == jobAbandoned
}

// gone reports whether the job must not run: its caller gave up, its
// context ended or its deadline passed.
func (j *job) gone() bool {
	return j.abandoned() || j.ctx.Err() != nil || !time.Now().Before(j.deadline)
}

// Submit runs fn in a write transaction on the single writer goroutine. fn
// gets a context that ends at deadline (or when ctx ends) and must run every
// statement with it (ExecContext, QueryContext, ...): the driver then
// interrupts a statement still running at the deadline, so a slow job cannot
// hold the writer past write_timeout. If fn returns an error the transaction is rolled back and the error returned.
// Otherwise the transaction commits and then after (if non-nil) runs on the
// writer goroutine, so after hooks run in commit order, before Submit returns.
//
// If the job has not committed by deadline, Submit returns ErrWriteTimeout and
// the job is abandoned: it never starts, or its transaction is rolled back. If
// ctx ends first, Submit returns ctx.Err() with the same guarantee. The error
// is ErrTimeoutAlone (wrapping ErrWriteTimeout) when the job had started in a
// transaction of its own by then, so the time went on the job itself.
//
// A panic in fn or after is recovered on the writer goroutine, logged at
// ERROR with its stack, and returned as an error wrapping ErrInternal. A
// panic in fn rolls the transaction back. A panic in after happens after the
// commit, so the job's writes stay committed even though Submit returns an
// error; whatever after had left to do (such as updating the export index)
// is not done.
//
// fn and after run on the writer goroutine, which serves one job at a time:
// calling Submit (or any Store method that writes) from inside them
// deadlocks until the deadline.
//
// A Submit job always has its transaction to itself; commands use
// submitCommand, which may share one.
func (s *Store) Submit(ctx context.Context, deadline time.Time, fn func(ctx context.Context, tx *sql.Tx) (after func(), err error)) error {
	return s.submit(&job{ctx: ctx, deadline: deadline, fn: fn})
}

// submitCommand is Submit for a command (facts, catalog, deactivation),
// which the writer may apply in one transaction with the command jobs queued
// after it (group commit, see runBatch); size is roughly the bytes it
// writes, which bounds a batch. The guarantees of Submit hold for each job
// alone: it commits all of its writes or none, its after runs post-commit
// in queue order, and it is never held past its own deadline. fn may run
// more than once (it is re-run when its batch is rolled back for another
// job's sake), so it must not keep state across runs except what it
// resets at its start; the `Command Jobs Safe To Run Twice` spec holds every
// command to that.
func (s *Store) submitCommand(ctx context.Context, deadline time.Time, size int64, fn func(ctx context.Context, tx *sql.Tx) (after func(), err error)) error {
	return s.submit(&job{ctx: ctx, deadline: deadline, fn: fn, batch: true, size: size})
}

// queuedKey is the context key OnQueued sets.
type queuedKey struct{}

// OnQueued returns a copy of ctx that makes a write method (ReplaceFacts,
// ReplaceCatalog, Deactivate, Submit) called with it call f, once, as soon
// as its write is in the writer's queue, before it is applied. f is not
// called for a write refused before then (store closed, deadline or ctx
// ended first). The writer applies queued writes in queue order, so a
// caller that hands writes over one at a time, waiting for f before the
// next, keeps their order without waiting for each to commit. f runs on
// the caller's goroutine and must not block. A nil f undoes an OnQueued of
// ctx's.
func OnQueued(ctx context.Context, f func()) context.Context {
	return context.WithValue(ctx, queuedKey{}, f)
}

// abandonedKey is the context key OnAbandoned sets.
type abandonedKey struct{}

// OnAbandoned returns a copy of ctx that makes a write method called with it
// call f, before it returns, when it gives up on a write the writer still
// holds: its deadline passed, ctx ended or the store closed. The writer drops
// such a write only when it gets to it, so until then the write and all it
// refers to stay in memory; released returns once they do not. f runs on the
// caller's goroutine and must not block.
func OnAbandoned(ctx context.Context, f func(released func())) context.Context {
	return context.WithValue(ctx, abandonedKey{}, f)
}

// abandon gives up on j for its caller; false if the writer has claimed the
// commit first.
func (s *Store) abandon(j *job) bool {
	if !j.transition(jobAbandoned) {
		return false
	}
	s.abandons.Add(1)
	if f, ok := j.ctx.Value(abandonedKey{}).(func(released func())); ok {
		f(func() {
			select {
			case err := <-j.done:
				_ = err // the caller has had its answer
			case <-s.stopped:
			}
		})
	}
	return true
}

func (s *Store) submit(j *job) error {
	select {
	case <-s.quit:
		return ErrClosed
	default:
	}
	j.done = make(chan error, 1)
	timer := time.NewTimer(time.Until(j.deadline))
	defer timer.Stop()

	select {
	case s.jobs <- j:
		if f, ok := j.ctx.Value(queuedKey{}).(func()); ok && f != nil {
			f()
		}
	case <-timer.C:
		return ErrWriteTimeout
	case <-j.ctx.Done():
		return j.ctx.Err()
	case <-s.quit:
		return ErrClosed
	}

	select {
	case err := <-j.done:
		return err
	case <-timer.C:
		if s.abandon(j) {
			return j.timeoutErr()
		}
	case <-j.ctx.Done():
		if s.abandon(j) {
			return j.ctx.Err()
		}
	case <-s.stopped:
		// Queued as the writer stopped: it will never run.
		if s.abandon(j) {
			return ErrClosed
		}
	}
	// The writer claimed the commit first; report what actually happened.
	return <-j.done
}

func (s *Store) writer() {
	defer close(s.stopped)
	var next *job // taken from the queue but not fitting the last batch
	for {
		j := next
		next = nil
		select {
		case <-s.quit:
			if j != nil {
				j.answer(ErrClosed)
			}
			for {
				select {
				case j := <-s.jobs:
					j.answer(ErrClosed)
				default:
					return
				}
			}
		default:
		}
		if j == nil {
			select {
			case <-s.quit:
				continue
			case j = <-s.jobs:
			}
		}
		batch := []*job{j}
		if j.batch {
			batch, next = s.gather(batch)
		}
		s.runBatch(batch)
		s.checkpointWAL()
	}
}

// gather adds to batch, which holds one command job, the command jobs
// queued behind it, within maxBatchJobs and maxBatchBytes. A job taken
// from the queue that does not fit is returned as next, to run after.
func (s *Store) gather(batch []*job) (_ []*job, next *job) {
	size := batch[0].size
	for len(batch) < maxBatchJobs {
		select {
		case j := <-s.jobs:
			if !j.batch || size+j.size > maxBatchBytes {
				return batch, j
			}
			size += j.size
			batch = append(batch, j)
		default:
			return batch, nil
		}
	}
	return batch, nil
}

// runBatch applies jobs, in queue order, in one transaction (group commit:
// one commit, so one write of each page they share, for many commands)
// and answers each.
//
// No job is held past its own deadline, and none fails because of the
// others:
//   - The transaction is cancelled at the earliest deadline among the jobs
//     applied so far. A job is started only while the batch's mean time per
//     job (for it) plus the last commit's duration (for the commit) still
//     fits before that deadline and its own; otherwise the batch commits
//     without it and the jobs left form the next batch.
//   - If the deadline passes anyway, the batch is rolled back, the jobs
//     past their deadline are answered so, and the rest are applied one
//     per transaction, each bounded by its own deadline only (re-forming a
//     batch there could fail one job per attempt, all the way down).
//   - When a job's fn fails or panics the batch is rolled back and applied
//     again in three parts: the jobs before it, then it alone (its fn runs
//     twice, and a panic is logged twice), then the jobs after it.
//     (Savepoints per job would avoid the second run but journal every
//     page each job touches, which cost more than the batch saved.)
//   - When a caller gives up on a job already applied, the batch stops
//     there, is rolled back and runs again without it; a job given up on
//     before it starts is skipped. A failed commit is retried one job per
//     transaction.
func (s *Store) runBatch(jobs []*job) {
	live := make([]*job, 0, len(jobs))
	for _, j := range jobs {
		if j.gone() {
			j.answer(jobCtxErr(j))
			continue
		}
		live = append(live, j)
	}
	switch len(live) {
	case 0:
		return
	case 1:
		live[0].answer(s.run(live[0], true))
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	limit := live[0].deadline
	timer := time.AfterFunc(time.Until(limit), cancel)
	defer timer.Stop()
	abandons := s.abandons.Load()
	s.known.begin()
	s.holders.begin()
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		s.oneByOne(live, err)
		return
	}
	start := time.Now()
	ok := make([]*job, 0, len(live))
	afters := make([]func(), 0, len(live))
	var rest []*job
	for i, j := range live {
		if i > 0 {
			if j.gone() {
				j.answer(jobCtxErr(j))
				continue
			}
			mean := time.Since(start) / time.Duration(len(ok))
			fits := limit
			if j.deadline.Before(fits) {
				fits = j.deadline
			}
			if time.Now().Add(mean + s.lastCommit).After(fits) {
				rest = live[i:]
				break
			}
			if j.deadline.Before(limit) {
				limit = j.deadline
				timer.Reset(time.Until(limit))
			}
		}
		var after func()
		var ferr error
		if perr := s.recoverJob("fn", func() { after, ferr = j.fn(ctx, tx) }); perr != nil {
			ferr = perr
		}
		if ferr != nil {
			s.rollback(tx)
			if ctx.Err() != nil {
				s.oneByOne(append(append(ok, j), live[i+1:]...), ferr)
				return
			}
			// j failed. Apply the jobs before it, then j alone, so that
			// its outcome is the one it has alone in its place in the
			// queue, then the jobs after it.
			s.runBatch(ok)
			j.answer(s.run(j, true))
			s.runBatch(live[i+1:])
			return
		}
		ok = append(ok, j)
		afters = append(afters, after)
		if n := s.abandons.Load(); n != abandons {
			abandons = n
			if slices.ContainsFunc(ok, (*job).abandoned) {
				s.rollback(tx)
				s.runBatch(append(ok, live[i+1:]...))
				return
			}
		}
	}
	if !claim(ok) {
		s.rollback(tx)
		s.runBatch(append(ok, rest...))
		return
	}
	committing := time.Now()
	if err := tx.Commit(); err != nil {
		s.oneByOne(ok, err)
		s.runBatch(rest)
		return
	}
	s.lastCommit = time.Since(committing)
	s.known.commit()
	s.applyHolders()
	s.committed(len(ok))
	for i, j := range ok {
		if afters[i] == nil {
			j.answer(nil)
			continue
		}
		err := s.recoverJob("after", afters[i])
		if f := s.afterPanic.Load(); err != nil && f != nil {
			(*f)()
		}
		j.answer(err)
	}
	s.runBatch(rest)
}

// claim moves every job from pending to committing, or none of them if a
// caller has already given up on one. Jobs claimed by an earlier attempt
// stay claimed.
func claim(jobs []*job) bool {
	for _, j := range jobs {
		j.mu.Lock()
	}
	defer func() {
		for _, j := range jobs {
			j.mu.Unlock()
		}
	}()
	for _, j := range jobs {
		if j.state == jobAbandoned {
			return false
		}
	}
	for _, j := range jobs {
		j.state = jobCommitting
	}
	return true
}

// oneByOne answers jobs whose batch did not commit for reason err: those
// gone (past their deadline, context ended, caller gave up) are answered
// so, and the rest are applied one per transaction. Part of their time
// went on the batch, so none counts as run alone: a timeout is
// ErrWriteTimeout, not ErrTimeoutAlone.
func (s *Store) oneByOne(jobs []*job, err error) {
	s.log.Warn("store: group commit did not commit; applying its jobs one at a time", "jobs", len(jobs), "error", err)
	s.NoteError(err)
	for _, j := range jobs {
		if j.gone() {
			j.answer(jobCtxErr(j))
			continue
		}
		j.answer(s.run(j, false))
	}
}

// committed reports a commit of n jobs to the onCommit test hook.
func (s *Store) committed(n int) {
	if s.onCommit != nil {
		s.onCommit(n)
	}
}

// run applies j in a transaction of its own. alone marks j as run alone
// (job.alone), so that a timeout is ErrTimeoutAlone; oneByOne passes false.
func (s *Store) run(j *job, alone bool) error {
	ctx, cancel := context.WithDeadline(j.ctx, j.deadline)
	defer cancel()
	if j.gone() {
		return jobCtxErr(j)
	}
	if alone {
		j.mu.Lock()
		j.alone = true
		j.mu.Unlock()
	}
	// The transaction is bound to ctx: when the deadline passes, database/sql
	// rolls it back and every later statement and the commit fail. fn runs
	// its statements with ctx too, so one still running is interrupted.
	s.known.begin()
	s.holders.begin()
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		if ctx.Err() != nil {
			return jobCtxErr(j)
		}
		return err
	}
	var after func()
	if perr := s.recoverJob("fn", func() { after, err = j.fn(ctx, tx) }); perr != nil {
		s.rollback(tx)
		return perr
	}
	if err != nil {
		s.rollback(tx)
		if ctx.Err() != nil {
			return jobCtxErr(j)
		}
		return err
	}
	if !j.transition(jobCommitting) {
		s.rollback(tx)
		return jobCtxErr(j)
	}
	if err := tx.Commit(); err != nil {
		if ctx.Err() != nil {
			return jobCtxErr(j)
		}
		return err
	}
	s.known.commit()
	s.applyHolders()
	s.committed(1)
	if after != nil {
		// The transaction has committed; a panic here cannot undo it.
		err := s.recoverJob("after", after)
		if f := s.afterPanic.Load(); err != nil && f != nil {
			(*f)()
		}
		return err
	}
	return nil
}

// OnAfterPanic sets f to be called, on the writer goroutine, each time a
// job's after hook panics. The job's writes are committed by then, so
// whatever after had left undone (such as an export-index update) stays
// undone; f lets the owner of that state record it. f must not block or call
// back into the Store's write path.
func (s *Store) OnAfterPanic(f func()) {
	s.afterPanic.Store(&f)
}

// recoverJob runs f, part of a write job, and turns a panic in it into an
// ERROR log with the stack and an error wrapping ErrInternal, so one broken
// job fails its own Submit instead of killing the writer and the process.
func (s *Store) recoverJob(part string, f func()) (err error) {
	defer func() {
		if v := recover(); v != nil {
			s.log.Error("store: write job panicked", "part", part, "panic", fmt.Sprint(v), "stack", string(debug.Stack()))
			which := ErrJobPanicked
			if part == "after" {
				which = ErrAfterPanicked
			}
			err = fmt.Errorf("%w: %w: %v", ErrInternal, which, v)
		}
	}()
	f()
	return nil
}

// checkpointWAL empties the write-ahead log once it has grown past
// walTruncateBytes. SQLite's automatic checkpoint rewinds the log only at a
// moment when no reader holds a snapshot in it; under steady /v1 and facts
// reads that moment never comes and the log grows by every write, hundreds
// of megabytes a minute under load (docs/maintainer/performance.md). A
// TRUNCATE checkpoint
// alone does not help: it waits for such a moment too, and new readers keep
// pinning the log until busy_timeout. So the writer closes readGate, which
// waits for the reads in flight (milliseconds) and holds new ones back,
// checkpoints with no reader in the log, and reopens it. It runs on the
// writer goroutine between jobs, after the finished job has been answered.
func (s *Store) checkpointWAL() {
	fi, err := os.Stat(s.walPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			s.log.Error("store: checking the write-ahead log", "error", err)
		}
		return
	}
	if fi.Size() <= walTruncateBytes {
		return
	}
	s.readGate.Lock()
	defer s.readGate.Unlock()
	var busy, logFrames, checkpointed int64
	if err := s.write.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed); err != nil {
		s.log.Error("store: write-ahead log checkpoint failed", "error", err, "wal_bytes", fi.Size())
		s.NoteError(err)
		return
	}
	if busy != 0 {
		s.log.Warn("store: write-ahead log checkpoint could not finish; another process held the log past busy_timeout",
			"wal_bytes", fi.Size(), "log_frames", logFrames, "checkpointed_frames", checkpointed)
	}
}

func (s *Store) rollback(tx *sql.Tx) {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		s.log.Error("store: rollback failed", "error", err)
		s.NoteError(err)
	}
}

// jobCtxErr is what Submit reports for a job stopped by its context: the
// caller's own ctx error if that ended, otherwise its timeoutErr.
func jobCtxErr(j *job) error {
	if err := j.ctx.Err(); err != nil {
		return err
	}
	return j.timeoutErr()
}

// digestBytes is the 32 bytes the store keeps for a hex sha256 digest (as
// Catalog.ContentDigest returns): digests are hex everywhere outside the
// store and BLOBs inside it.
func digestBytes(hexDigest string) ([]byte, error) {
	b, err := hex.DecodeString(hexDigest)
	if err != nil || len(b) != 32 {
		return nil, fmt.Errorf("digest %q is not a hex sha256 digest", wire.Clip(hexDigest))
	}
	return b, nil
}
