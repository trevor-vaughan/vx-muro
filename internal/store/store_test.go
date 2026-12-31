package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func openTest(t testing.TB, dir string) *Store {
	t.Helper()
	s, err := Open(dir, 4, testLogger())
	Expect(err).NotTo(HaveOccurred(), "Open: %v", err)
	t.Cleanup(func() {
		err2 := s.Close()
		Expect(err2).NotTo(HaveOccurred())
	})
	return s
}

// soon is the deadline of a write whose speed is not the spec's subject.
func soon() time.Time { return time.Now().Add(testenv.Patience) }

// syncBuffer is an io.Writer safe for the writer goroutine and the test.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (w *syncBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *syncBuffer) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

var _ = Describe("store", func() {
	It("Files Private", func() {
		t := GinkgoTB()
		dir := filepath.Join(t.TempDir(), "data")
		s := openTest(t, dir)
		replace(t, s, facts(t, "h", t0, `{"v":1}`))
		for path, want := range map[string]os.FileMode{
			dir:                                  0o700,
			filepath.Join(dir, "vx-muro.db"):     0o600,
			filepath.Join(dir, "vx-muro.db-wal"): 0o600,
			filepath.Join(dir, "vx-muro.db-shm"): 0o600,
		} {
			fi, err := os.Stat(path)
			Expect(err).NotTo(HaveOccurred())
			got := fi.Mode().Perm()
			Expect(got).To(BeEquivalentTo(want), "%s mode = %o, want %o", path, got, want)
		}
	})

	DescribeTable("Open tightens a leftover world-readable file",
		func(suffix string) {
			t := GinkgoTB()
			dir := t.TempDir()
			leftover := filepath.Join(dir, "vx-muro.db"+suffix)
			Expect(os.WriteFile(leftover, nil, 0o644)).To(Succeed())
			Expect(os.Chmod(leftover, 0o644)).To(Succeed())
			s := openTest(t, dir)
			replace(t, s, facts(t, "h", t0, `{"v":1}`))
			fi, err := os.Stat(leftover)
			Expect(err).NotTo(HaveOccurred())
			Expect(fi.Mode().Perm()).To(BeEquivalentTo(0o600), "%s mode = %o, want 600", leftover, fi.Mode().Perm())
		},
		Entry("database", ""),
		Entry("write-ahead log", "-wal"),
		Entry("shared memory", "-shm"),
	)

	DescribeTable("Open refuses a symlink planted at a store file and leaves its target alone",
		func(name string) {
			t := GinkgoTB()
			dir := t.TempDir()
			target := filepath.Join(t.TempDir(), "target")
			Expect(os.WriteFile(target, nil, 0o644)).To(Succeed())
			Expect(os.Chmod(target, 0o644)).To(Succeed())
			Expect(os.Symlink(target, filepath.Join(dir, name))).To(Succeed())
			s, err := Open(dir, 4, testLogger())
			if err == nil {
				Expect(s.Close()).To(Succeed())
			}
			Expect(err).To(HaveOccurred(), "Open followed a symlink at %s", name)
			Expect(err.Error()).To(ContainSubstring(filepath.Join(dir, name)), "the refusal does not name the symlink")
			fi, err := os.Stat(target)
			Expect(err).NotTo(HaveOccurred())
			Expect(fi.Mode().Perm()).To(BeEquivalentTo(0o644), "symlink target mode = %o, want unchanged 644", fi.Mode().Perm())
		},
		Entry("database", "vx-muro.db"),
		Entry("write-ahead log", "vx-muro.db-wal"),
		Entry("shared memory", "vx-muro.db-shm"),
		Entry("lock file", "vx-muro.lock"),
	)

	It("Open keeps a non-empty -wal and recovers its rows", func() {
		t := GinkgoTB()
		src := t.TempDir()
		s, err := Open(src, 4, testLogger())
		Expect(err).NotTo(HaveOccurred())
		replace(t, s, facts(t, "h", t0, `{"v":1}`))
		// Copy the files of the live store: the rows exist only in the -wal.
		dst := t.TempDir()
		for _, name := range []string{"vx-muro.db", "vx-muro.db-wal"} {
			b, err := os.ReadFile(filepath.Join(src, name))
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(dst, name), b, 0o644)).To(Succeed())
		}
		want, err := os.ReadFile(filepath.Join(dst, "vx-muro.db-wal"))
		Expect(err).NotTo(HaveOccurred())
		Expect(want).NotTo(BeEmpty(), "source -wal is empty; the spec would prove nothing")
		Expect(s.Close()).To(Succeed())

		s2 := openTest(t, dst)
		got, err := os.ReadFile(filepath.Join(dst, "vx-muro.db-wal"))
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(HavePrefix(string(want)), "Open rewrote the existing -wal")
		_, found, err := s2.Host(context.Background(), "h")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue(), "host h from the -wal is missing after Open")
	})

	It("Store Created At Survives Reopen", func() {
		t := GinkgoTB()
		dir := t.TempDir()
		s, err := Open(dir, 4, testLogger())
		Expect(err).NotTo(HaveOccurred())
		first := s.CreatedAt()
		Expect(first.IsZero()).To(BeFalse(), "CreatedAt = %v, want about now", first)
		Expect(time.Since(first)).To(BeNumerically("<=", time.Minute), "CreatedAt = %v, want about now", first)
		Expect(s.Close()).To(Succeed())
		time.Sleep(5 * time.Millisecond)
		s2 := openTest(t, dir)
		got := s2.CreatedAt()
		Expect(got.Equal(first)).To(BeTrue(), "CreatedAt after reopen = %v, want %v", got, first)
	})

	It("Open Refuses Other Schema Version", func() {
		t := GinkgoTB()
		dir := t.TempDir()
		s := openTest(t, dir)
		err := s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			_, err := tx.Exec(`UPDATE meta SET value = '999' WHERE key = 'schema_version'`)
			return nil, err
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Close()).To(Succeed())
		s2, err := Open(dir, 4, testLogger())
		if err == nil {
			Expect(s2.Close()).To(Succeed())
		}
		Expect(err).To(HaveOccurred(), "Open accepted a store with schema_version 999")
		Expect(err.Error()).To(ContainSubstring(fmt.Sprintf(`schema_version is "999", this vx-muro uses %q`, SchemaVersion)))
		db := filepath.Join(dir, "vx-muro.db")
		// The spool shares the directory by default, so the refusal names the
		// store's own files, never the directory.
		Expect(err.Error()).To(ContainSubstring("delete "+db+", "+db+"-wal and "+db+"-shm (not the spool) to rebuild the store"), "refusal %q does not say how to rebuild", err)
		Expect(err.Error()).To(ContainSubstring("see docs/user/recovery.md"))
	})

	It("Writer Pragmas", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		var mode, sync, fk, cache string
		var autockpt int
		err := s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			if err := tx.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
				return nil, err
			}
			if err := tx.QueryRow(`PRAGMA cache_size`).Scan(&cache); err != nil {
				return nil, err
			}
			if err := tx.QueryRow(`PRAGMA synchronous`).Scan(&sync); err != nil {
				return nil, err
			}
			if err := tx.QueryRow(`PRAGMA wal_autocheckpoint`).Scan(&autockpt); err != nil {
				return nil, err
			}
			return nil, tx.QueryRow(`PRAGMA foreign_keys`).Scan(&fk)
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(mode).To(BeEquivalentTo("wal"), "journal_mode=%s synchronous=%s foreign_keys=%s, want wal 1 1", mode, sync, fk)
		Expect(sync).To(BeEquivalentTo("1"), "journal_mode=%s synchronous=%s foreign_keys=%s, want wal 1 1", mode, sync, fk)
		Expect(fk).To(BeEquivalentTo("1"), "journal_mode=%s synchronous=%s foreign_keys=%s, want wal 1 1", mode, sync, fk)
		Expect(cache).To(BeEquivalentTo("-262144"), "cache_size=%s, want -262144 (256 MiB)", cache)
		Expect(autockpt).To(Equal(walAutocheckpointPages), "wal_autocheckpoint=%d, want %d pages", autockpt, walAutocheckpointPages)
	})

	It("Read Pool Is Read Only", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		_, err2 := s.read.Exec(`INSERT INTO meta(key, value) VALUES ('x', 'y')`)
		Expect(err2).To(HaveOccurred(), "write through the read pool succeeded")
	})

	It("Submit Commits Then Runs After In Order", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		var order []string
		for _, k := range []string{"a", "b", "c"} {
			err := s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
				if _, err := tx.Exec(`INSERT INTO meta(key, value) VALUES (?, 'v')`, "k"+k); err != nil {
					return nil, err
				}
				return func() { order = append(order, k) }, nil
			})
			Expect(err).NotTo(HaveOccurred())
		}
		got := len(order)
		Expect(got).To(BeEquivalentTo(3), "after order = %v", order)
		Expect(order[0]).To(BeEquivalentTo("a"), "after order = %v", order)
		Expect(order[2]).To(BeEquivalentTo("c"), "after order = %v", order)
		var n int
		Expect(s.read.QueryRow(`SELECT count(*) FROM meta WHERE key IN ('ka','kb','kc')`).Scan(&n)).To(Succeed())
		Expect(n).To(BeEquivalentTo(3), "committed rows visible to readers = %d, want 3", n)
	})

	It("Submit Error Rolls Back", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		boom := errors.New("boom")
		afterRan := false
		err := s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			if _, err := tx.Exec(`INSERT INTO meta(key, value) VALUES ('rolled', 'back')`); err != nil {
				return nil, err
			}
			return func() { afterRan = true }, boom
		})
		Expect(err).To(MatchError(boom), "Submit err = %v, want boom", err)
		Expect(afterRan).To(BeFalse(), "after ran for a failed job")
		var n int
		Expect(s.read.QueryRow(`SELECT count(*) FROM meta WHERE key = 'rolled'`).Scan(&n)).To(Succeed())
		Expect(n).To(BeEquivalentTo(0), "failed job's write was committed")
	})

	It("Write Timeout", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		release := make(chan struct{})
		holding := make(chan struct{})
		blockerDone := make(chan error, 1)
		go func() {
			blockerDone <- s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
				close(holding)
				<-release
				return nil, nil
			})
		}()
		<-holding

		var ran atomic.Bool
		start := time.Now()
		err := s.Submit(context.Background(), time.Now().Add(50*time.Millisecond), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			ran.Store(true)
			_, err := tx.Exec(`INSERT INTO meta(key, value) VALUES ('late', 'job')`)
			return nil, err
		})
		Expect(err).To(MatchError(ErrWriteTimeout), "Submit err = %v, want ErrWriteTimeout", err)
		Expect(errors.Is(err, ErrTimeoutAlone)).To(BeFalse(), "Submit err = %v for a job that never started, want it not ErrTimeoutAlone (the wait was the writer's)", err)
		el := time.Since(start)
		Expect(el).To(BeNumerically("<=", time.Second), "timeout took %v", el)

		close(release)
		Expect(<-blockerDone).To(Succeed())
		// A later job proves the writer has moved past the abandoned one.
		Expect(s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) { return nil, nil })).To(Succeed())
		Expect(ran.Load()).To(BeFalse(), "abandoned job's fn ran")
		var n int
		Expect(s.read.QueryRow(`SELECT count(*) FROM meta WHERE key = 'late'`).Scan(&n)).To(Succeed())
		Expect(n).To(BeEquivalentTo(0), "abandoned job committed")
	})

	It("Write Timeout During Fn Rolls Back", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		var afterRan atomic.Bool
		err := s.Submit(context.Background(), time.Now().Add(50*time.Millisecond), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			if _, err := tx.Exec(`INSERT INTO meta(key, value) VALUES ('slow', 'job')`); err != nil {
				return nil, err
			}
			time.Sleep(150 * time.Millisecond)
			return func() { afterRan.Store(true) }, nil
		})
		Expect(err).To(MatchError(ErrWriteTimeout), "Submit err = %v, want ErrTimeoutAlone wrapping ErrWriteTimeout (the job ran alone past its deadline)", err)
		Expect(err).To(MatchError(ErrTimeoutAlone), "Submit err = %v, want ErrTimeoutAlone wrapping ErrWriteTimeout (the job ran alone past its deadline)", err)
		Expect(s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) { return nil, nil })).To(Succeed())
		Expect(afterRan.Load()).To(BeFalse(), "after ran for an abandoned job")
		var n int
		Expect(s.read.QueryRow(`SELECT count(*) FROM meta WHERE key = 'slow'`).Scan(&n)).To(Succeed())
		Expect(n).To(BeEquivalentTo(0), "job past its deadline committed")
	})

	It("Submit After Close", func() {
		t := GinkgoTB()
		s, err := Open(t.TempDir(), 4, testLogger())
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Close()).To(Succeed())
		err = s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) { return nil, nil })
		Expect(err).To(MatchError(ErrClosed), "Submit after Close = %v, want ErrClosed", err)
		err2 := s.Close()
		Expect(err2).NotTo(HaveOccurred(), "second Close = %v", err2)
	})

	// Checks that a statement still running at the deadline is interrupted, not
	// waited for: the job reports ErrWriteTimeout promptly, its earlier writes
	// roll back, and the writer is free for the next job.
	It("Write Timeout Interrupts Statement", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		start := time.Now()
		err := s.Submit(context.Background(), time.Now().Add(100*time.Millisecond), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES ('interrupted', 'job')`); err != nil {
				return nil, err
			}
			// Far more work for SQLite than the next job waits for, unless
			// interrupted.
			var n int64
			err := tx.QueryRowContext(ctx, `
			WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < 1000000000)
			SELECT count(*) FROM c`).Scan(&n)
			return nil, err
		})
		Expect(err).To(MatchError(ErrWriteTimeout), "Submit err = %v, want ErrTimeoutAlone wrapping ErrWriteTimeout (the job ran alone past its deadline)", err)
		Expect(err).To(MatchError(ErrTimeoutAlone), "Submit err = %v, want ErrTimeoutAlone wrapping ErrWriteTimeout (the job ran alone past its deadline)", err)
		el := time.Since(start)
		Expect(el).To(BeNumerically("<=", 2*time.Second), "interrupted job took %v", el)
		Expect(s.Submit(context.Background(), time.Now().Add(20*time.Second), func(ctx context.Context, tx *sql.Tx) (func(), error) { return nil, nil })).To(Succeed())
		var n int
		Expect(s.read.QueryRow(`SELECT count(*) FROM meta WHERE key = 'interrupted'`).Scan(&n)).To(Succeed())
		Expect(n).To(BeEquivalentTo(0), "interrupted job's write was committed")
	})

	// Checks that a panic in a job's fn rolls the transaction back and one in
	// after leaves the commit in place; both are logged at ERROR with a stack,
	// returned from Submit as ErrInternal, and the writer goes on serving jobs.
	It("Writer Survives Panic", func() {
		t := GinkgoTB()
		var logBuf syncBuffer
		s, err := Open(t.TempDir(), 4, slog.New(slog.NewTextHandler(&logBuf, nil)))
		Expect(err).NotTo(HaveOccurred())
		t.Cleanup(func() {
			Expect(s.Close()).To(Succeed())
		})
		count := func(key string) int {
			t.Helper()
			var n int
			Expect(s.read.QueryRow(`SELECT count(*) FROM meta WHERE key = ?`, key).Scan(&n)).To(Succeed())
			return n
		}
		insert := func(key string) func(ctx context.Context, tx *sql.Tx) error {
			return func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES (?, 'v')`, key)
				return err
			}
		}

		err = s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			if err := insert("in-fn")(ctx, tx); err != nil {
				return nil, err
			}
			panic("fn exploded")
		})
		Expect(err).To(MatchError(ErrInternal), "Submit after a panic in fn = %v, want ErrInternal and ErrJobPanicked", err)
		Expect(err).To(MatchError(ErrJobPanicked), "Submit after a panic in fn = %v, want ErrInternal and ErrJobPanicked", err)
		Expect(errors.Is(err, ErrAfterPanicked)).To(BeFalse(), "Submit after a panic in fn = %v, want ErrInternal and ErrJobPanicked", err)
		Expect(count("in-fn")).To(BeEquivalentTo(0), "a job whose fn panicked was committed")

		err = s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			return func() { panic("after exploded") }, insert("in-after")(ctx, tx)
		})
		Expect(err).To(MatchError(ErrInternal), "Submit after a panic in after = %v, want ErrInternal and ErrAfterPanicked", err)
		Expect(err).To(MatchError(ErrAfterPanicked), "Submit after a panic in after = %v, want ErrInternal and ErrAfterPanicked", err)
		Expect(errors.Is(err, ErrJobPanicked)).To(BeFalse(), "Submit after a panic in after = %v, want ErrInternal and ErrAfterPanicked", err)
		Expect(count("in-after")).To(BeEquivalentTo(1), "a panic in after undid the commit before it")

		err = s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			return nil, insert("later")(ctx, tx)
		})
		Expect(err).NotTo(HaveOccurred(), "job after the panics: err %v, committed %d", err, count("later"))
		Expect(count("later")).To(BeEquivalentTo(1), "job after the panics: err %v, committed %d", err, count("later"))
		logs := logBuf.String()
		for _, want := range []string{"level=ERROR", "fn exploded", "after exploded", "goroutine "} {
			Expect(logs).To(ContainSubstring(want), "log lacks %q:\n%s", want, logs)
		}
	})

	// Checks that the OnAfterPanic hook runs for each panic in an after hook,
	// which happens after the commit, and not for a panic in fn, which rolls
	// back.
	It("After Panic Hook", func() {
		t := GinkgoTB()
		s, err := Open(t.TempDir(), 4, testLogger())
		Expect(err).NotTo(HaveOccurred())
		t.Cleanup(func() {
			Expect(s.Close()).To(Succeed())
		})
		var calls atomic.Int64
		s.OnAfterPanic(func() { calls.Add(1) })

		err = s.Submit(context.Background(), soon(), func(context.Context, *sql.Tx) (func(), error) {
			panic("fn exploded")
		})
		Expect(err).To(MatchError(ErrInternal), "panic in fn: err %v, hook calls %d; want ErrInternal and 0", err, calls.Load())
		Expect(calls.Load()).To(BeEquivalentTo(0), "panic in fn: err %v, hook calls %d; want ErrInternal and 0", err, calls.Load())
		err = s.Submit(context.Background(), soon(), func(context.Context, *sql.Tx) (func(), error) {
			return func() {}, nil
		})
		Expect(err).NotTo(HaveOccurred(), "clean after: err %v, hook calls %d; want nil and 0", err, calls.Load())
		Expect(calls.Load()).To(BeEquivalentTo(0), "clean after: err %v, hook calls %d; want nil and 0", err, calls.Load())
		for range 2 {
			err = s.Submit(context.Background(), soon(), func(context.Context, *sql.Tx) (func(), error) {
				return func() { panic("after exploded") }, nil
			})
			Expect(err).To(MatchError(ErrInternal), "panic in after: err %v, want ErrInternal", err)
		}
		Expect(calls.Load()).To(BeEquivalentTo(2), "hook calls after two panics in after = %d, want 2", calls.Load())
	})

	It("Read Pool Capped", func() {
		t := GinkgoTB()
		s, err := Open(t.TempDir(), 2, testLogger())
		Expect(err).NotTo(HaveOccurred())
		t.Cleanup(func() {
			Expect(s.Close()).To(Succeed())
		})
		got := s.read.Stats().MaxOpenConnections
		Expect(got).To(BeEquivalentTo(2), "read pool MaxOpenConnections = %d, want 2", got)
		zero, zeroErr := Open(t.TempDir(), 0, testLogger())
		if zeroErr == nil {
			Expect(zero.Close()).To(Succeed())
		}
		Expect(zeroErr).To(HaveOccurred(), "Open accepted 0 read connections")
	})

	// Checks that the read pool keeps every connection it may open when they free
	// up, rather than database/sql's default two, so a burst of reads does not
	// close and reopen connections.
	It("Read Pool Keeps Connections Idle", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		var txs []*sql.Tx
		for range 4 {
			tx, err := s.read.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
			Expect(err).NotTo(HaveOccurred())
			txs = append(txs, tx)
		}
		for _, tx := range txs {
			Expect(tx.Rollback()).To(Succeed())
		}
		st := s.read.Stats()
		Expect(st.Idle).To(BeEquivalentTo(4), "read pool idle %d (closed for idle limit %d), want all 4 kept", st.Idle, st.MaxIdleClosed)
		Expect(st.MaxIdleClosed).To(BeEquivalentTo(0), "read pool idle %d (closed for idle limit %d), want all 4 kept", st.Idle, st.MaxIdleClosed)
	})
})
