package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

// notADatabase is a real error by which SQLite says a file is damaged, and
// wrapped the same one as a caller of the store or the spool gets it.
func notADatabase() (bare, wrapped error) {
	GinkgoHelper()
	path := filepath.Join(GinkgoT().TempDir(), "garbage.db")
	Expect(os.WriteFile(path, []byte(strings.Repeat("garbage\n", 1024)), 0o600)).To(Succeed())
	db, err := sql.Open(driverName, "file:"+path)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(db.Close)
	_, bare = db.Exec(`CREATE TABLE t (x)`)
	Expect(bare).To(HaveOccurred())
	_, wrapped = OpenSpool(path, testLogger())
	Expect(wrapped).To(HaveOccurred())
	return bare, wrapped
}

// damageRecords are the ERROR records in logs that name damage.
func damageRecords(logs *syncBuffer) []map[string]any {
	GinkgoHelper()
	var out []map[string]any
	for line := range strings.Lines(logs.String()) {
		var rec map[string]any
		Expect(json.Unmarshal([]byte(line), &rec)).To(Succeed(), line)
		if msg := rec["msg"]; msg == storeDamaged || msg == spoolDamaged {
			Expect(rec).To(HaveKeyWithValue("level", "ERROR"))
			out = append(out, rec)
		}
	}
	return out
}

// noter is what a Store and a Spool have in common here.
type noter interface {
	NoteError(error)
	OnDamage(func())
	Close() error
}

var _ = Describe("damage met while serving", func() {
	openStore := func(log *slog.Logger) (noter, string) {
		GinkgoHelper()
		s, err := Open(GinkgoT().TempDir(), 4, log)
		Expect(err).NotTo(HaveOccurred())
		return s, s.Files()[0]
	}
	openSpool := func(log *slog.Logger) (noter, string) {
		GinkgoHelper()
		s, err := OpenSpool(filepath.Join(GinkgoT().TempDir(), "spool.db"), log)
		Expect(err).NotTo(HaveOccurred())
		return s, s.Path()
	}

	for name, open := range map[string]func(*slog.Logger) (noter, string){"store": openStore, "spool": openSpool} {
		Describe("in the "+name, func() {
			var (
				n     noter
				path  string
				logs  *syncBuffer
				calls atomic.Int64
			)
			BeforeEach(func() {
				logs = &syncBuffer{}
				calls.Store(0)
				n, path = open(slog.New(slog.NewJSONHandler(logs, nil)))
				DeferCleanup(func() { Expect(n.Close()).To(Succeed()) })
			})

			It("is reported once, however often it is noted", func() {
				bare, wrapped := notADatabase()
				n.OnDamage(func() { calls.Add(1) })
				var wg sync.WaitGroup
				for i := range 100 {
					wg.Go(func() { n.NoteError([]error{bare, wrapped}[i%2]) })
				}
				wg.Wait()
				Expect(calls.Load()).To(BeEquivalentTo(1), "hook calls")
				Expect(damageRecords(logs)).To(ConsistOf(HaveKeyWithValue("error", ContainSubstring(path))))
			})

			It("is reported to a hook set after it was noted", func() {
				_, wrapped := notADatabase()
				n.NoteError(wrapped)
				n.OnDamage(func() { calls.Add(1) })
				n.NoteError(wrapped)
				Expect(calls.Load()).To(BeEquivalentTo(1), "hook calls")
				Expect(damageRecords(logs)).To(HaveLen(1))
			})

			It("is not what other errors say", func() {
				n.OnDamage(func() { calls.Add(1) })
				ctx := context.Background()
				path := filepath.Join(GinkgoT().TempDir(), "other.db")
				db, err := sql.Open(driverName, "file:"+path)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(db.Close)
				db.SetMaxOpenConns(1)
				_, err = db.Exec(`CREATE TABLE t (x)`)
				Expect(err).NotTo(HaveOccurred())

				n.NoteError(nil)

				_, err = db.Exec(`PRAGMA max_page_count = 10`)
				Expect(err).NotTo(HaveOccurred())
				_, full := db.Exec(`INSERT INTO t VALUES (zeroblob(1000000))`)
				Expect(full).To(MatchError(ContainSubstring("full")))
				n.NoteError(full)

				other, err := sql.Open(driverName, "file:"+path)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(other.Close)
				other.SetMaxOpenConns(1)
				_, err = other.Exec(`PRAGMA busy_timeout = 0`)
				Expect(err).NotTo(HaveOccurred())
				_, err = db.Exec(`BEGIN EXCLUSIVE`)
				Expect(err).NotTo(HaveOccurred())
				_, busy := other.Exec(`INSERT INTO t VALUES (1)`)
				Expect(busy).To(MatchError(ContainSubstring("locked")))
				n.NoteError(busy)
				_, err = db.Exec(`ROLLBACK`)
				Expect(err).NotTo(HaveOccurred())

				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				_, err = db.ExecContext(cancelled, `INSERT INTO t VALUES (1)`)
				Expect(err).To(MatchError(context.Canceled))
				n.NoteError(err)

				short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
				defer cancel()
				var rows int64
				interrupted := db.QueryRowContext(short, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n) SELECT count(*) FROM n`).Scan(&rows)
				Expect(interrupted).To(HaveOccurred())
				n.NoteError(interrupted)

				Expect(calls.Load()).To(BeZero(), "hook calls")
				Expect(damageRecords(logs)).To(BeEmpty())
			})
		})
	}

	It("gives the advice of a damaged store that does not open", func() {
		var logs syncBuffer
		s, db := openStore(slog.New(slog.NewJSONHandler(&logs, nil)))
		DeferCleanup(func() { Expect(s.Close()).To(Succeed()) })
		_, damage := notADatabase()
		s.NoteError(damage)
		Expect(damageRecords(&logs)).To(ConsistOf(HaveKeyWithValue("error", AdviseIfDamaged(damage, db).Error())))
	})

	// The spool can hold deactivations that nothing sends again, and the store
	// is not at fault.
	It("says where to read about a damaged spool, not to delete the store", func() {
		var logs syncBuffer
		s, _ := openSpool(slog.New(slog.NewJSONHandler(&logs, nil)))
		DeferCleanup(func() { Expect(s.Close()).To(Succeed()) })
		_, damage := notADatabase()
		s.NoteError(damage)
		Expect(damageRecords(&logs)).To(ConsistOf(HaveKeyWithValue("error", And(
			ContainSubstring(damage.Error()),
			ContainSubstring(`"A damaged spool" in docs/user/recovery.md`),
			MatchRegexp(`deactivations .* not resent`),
			Not(ContainSubstring("delete")),
			Not(ContainSubstring(DBFile))))))
	})
})

// The store's own records of an error: nobody else sees it.
var _ = Describe("damage the store logs itself", func() {
	var (
		s    *Store
		logs *syncBuffer
	)
	BeforeEach(func() {
		old := walTruncateBytes
		walTruncateBytes = 5 << 20
		DeferCleanup(func() { walTruncateBytes = old })
		logs = &syncBuffer{}
		var err error
		s, err = Open(GinkgoT().TempDir(), 4, slog.New(slog.NewJSONHandler(logs, nil)))
		Expect(err).NotTo(HaveOccurred())
	})
	write := func(stmt string, args ...any) {
		GinkgoHelper()
		Expect(s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			_, err := tx.ExecContext(ctx, stmt, args...)
			return nil, err
		})).To(Succeed())
	}
	const fill = `INSERT OR REPLACE INTO meta(key, value) VALUES (?, hex(zeroblob(?)))`
	// cut leaves the database file one page long, 20 MB shorter than the log
	// says it is: a checkpoint reports that as damage. The writer goes on, on
	// the pages it holds in memory.
	cut := func() {
		GinkgoHelper()
		write(fill, "filler", 10<<20) // past walTruncateBytes: moved from the log to the file
		write(fill, "in the log", 10)
		db := s.Files()[0]
		fi, err := os.Stat(db)
		Expect(err).NotTo(HaveOccurred())
		Expect(fi.Size()).To(BeNumerically(">", 20<<20), "the log was not emptied into the file")
		Expect(os.Truncate(db, 4096)).To(Succeed())
	}

	It("is reported when Close cannot empty the log", func() {
		cut()
		Expect(s.Close()).To(MatchError(ContainSubstring("checkpoint on close")))
		Expect(damageRecords(logs)).To(HaveLen(1))
	})

	It("is reported when the log cannot be emptied after a commit", func() {
		cut()
		write(fill, "more", 3<<20) // past walTruncateBytes again
		Eventually(logs.String).Should(ContainSubstring("write-ahead log checkpoint failed"))
		Eventually(func() int { return len(damageRecords(logs)) }).Should(Equal(1))
		Expect(s.Close()).NotTo(Succeed())
		Expect(damageRecords(logs)).To(HaveLen(1))
	})

	It("is reported when a group commit fails", func() {
		DeferCleanup(func() { Expect(s.Close()).To(Succeed()) })
		_, damage := notADatabase()
		s.oneByOne(nil, damage)
		Expect(damageRecords(logs)).To(HaveLen(1))
	})

	It("is reported when the holders index cannot be rebuilt", func() {
		repair := testenv.DamageTable(GinkgoTB(), s.Files()[0], "host_resources")
		DeferCleanup(func() {
			repair()
			Expect(s.Close()).To(Succeed())
		})
		s.holders.mu.Lock()
		s.holders.broken = true
		s.holders.mu.Unlock()
		Expect(s.Submit(context.Background(), soon(), func(context.Context, *sql.Tx) (func(), error) { return nil, nil })).To(Succeed())
		Expect(logs.String()).To(ContainSubstring("holders index rebuild failed"))
		Expect(damageRecords(logs)).To(HaveLen(1))
	})
})
