package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// fakeClock is Store.now for tests: it stands still until advance is called.
// Tests call advance only while no write is in flight, so the writer
// goroutine's reads of it are ordered by the Submit that follows.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// breakHolders is a rebuild failure: a host id the index cannot hold, committed
// by a job that also stages a removal that panics. It leaves the index
// unusable and its rebuild failing, until the host is deleted.
func breakHolders(s *Store) error {
	return s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO hosts (id, certname, last_seen) VALUES (1 << 33, 'huge.example', 0)`); err != nil {
			return nil, err
		}
		s.holders.remove(1<<20, 1)
		return nil, nil
	})
}

// holderLists is every body's holders in h, all and active only, for the
// body ids 1..n-1.
func holderLists(h *holders, n int) []string {
	out := make([]string, 0, n)
	for b := int64(1); b < int64(n); b++ {
		all, err := h.certnames(b)
		Expect(err).NotTo(HaveOccurred())
		out = append(out, fmt.Sprintf("body %d: all %v active %v", b, all, eachCertnames(h, b, "", true)))
	}
	return out
}

// holderBodies is one more than the largest body id h or the store's
// bodies table has.
func holderBodies(t testing.TB, s *Store, hs ...*holders) int {
	t.Helper()
	var maxID sql.NullInt64
	Expect(s.read.QueryRow(`SELECT max(id) FROM bodies`).Scan(&maxID)).To(Succeed())
	n := int(maxID.Int64) + 1
	for _, h := range hs {
		h.mu.RLock()
		for b := range h.lists {
			n = max(n, int(b)+1)
		}
		h.mu.RUnlock()
	}
	return n
}

// expectHoldersMatchRows loads a fresh index from the store's rows, as Open
// does, and expects s.holders to give the same holders for every body.
func expectHoldersMatchRows(s *Store) {
	t := GinkgoTB()
	t.Helper()
	fresh := newHolders()
	_, err := loadHolders(context.Background(), s.read, fresh)
	Expect(err).NotTo(HaveOccurred(), "loading holders from the rows: %v", err)
	n := holderBodies(t, s, fresh, s.holders)
	Expect(holderLists(s.holders, n)).To(Equal(holderLists(fresh, n)))
}

// sharedBody is the id of the body of File[/shared] that certname holds.
func sharedBody(t testing.TB, s *Store, certname string) int64 {
	t.Helper()
	var id int64
	Expect(s.read.QueryRow(`
		SELECT hr.body_id FROM hosts h JOIN host_resources hr ON hr.host_id = h.id JOIN refs r ON r.id = hr.ref_id
		WHERE h.certname = ? AND r.type = 'File' AND r.title = '/shared'`, certname).Scan(&id)).To(Succeed())
	return id
}

// holderCatalog stores a catalog for certname at ts: File[/shared] with
// version v (0 leaves it out) and a resource of the host's own.
func holderCatalog(t testing.TB, s *Store, certname string, ts time.Time, v int) {
	t.Helper()
	rs := []wire.Resource{res(t, "Notify", certname, false, `{"message":"hi"}`)}
	if v != 0 {
		rs = append(rs, res(t, "File", "/shared", false, fmt.Sprintf(`{"v":%d}`, v)))
	}
	replaceCat(t, s, catalog(certname, ts, rs, nil))
}

// holderBase stores c, a and b (ids out of certname order), each holding
// File[/shared] version 1.
func holderBase(t testing.TB, s *Store) {
	t.Helper()
	for _, h := range []string{"c.example", "a.example", "b.example"} {
		holderCatalog(t, s, h, t0, 1)
	}
}

// fiftyHosts is a.example, b.example, c.example and h00..h46, sorted.
var fiftyHosts = func() []string {
	out := []string{"a.example", "b.example", "c.example"}
	for i := range 47 {
		out = append(out, fmt.Sprintf("h%02d.example", i))
	}
	slices.Sort(out)
	return out
}()

var _ = Describe("holders index in the store", func() {
	DescribeTable("stays equal to the rows",
		func(change func(t testing.TB, s *Store), wantAll, wantActive []string) {
			t := GinkgoTB()
			s := openTest(t, t.TempDir())
			holderBase(t, s)
			change(t, s)
			body := sharedBody(t, s, "b.example")
			Expect(s.holders.certnames(body)).To(Equal(wantAll), "every holder of b's File[/shared]")
			Expect(eachCertnames(s.holders, body, "", true)).To(Equal(wantActive), "active holders of b's File[/shared]")
			expectHoldersMatchRows(s)
		},
		Entry("new host", func(t testing.TB, s *Store) {},
			[]string{"a.example", "b.example", "c.example"}, []string{"a.example", "b.example", "c.example"}),
		Entry("changed body", func(t testing.TB, s *Store) {
			holderCatalog(t, s, "a.example", t0.Add(time.Minute), 2)
			Expect(s.holders.certnames(sharedBody(t, s, "a.example"))).To(Equal([]string{"a.example"}))
		}, []string{"b.example", "c.example"}, []string{"b.example", "c.example"}),
		Entry("removed resource", func(t testing.TB, s *Store) {
			holderCatalog(t, s, "a.example", t0.Add(time.Minute), 0)
		}, []string{"b.example", "c.example"}, []string{"b.example", "c.example"}),
		Entry("deactivate", func(t testing.TB, s *Store) {
			deactivate(t, s, "a.example", t0.Add(time.Minute))
		}, []string{"a.example", "b.example", "c.example"}, []string{"b.example", "c.example"}),
		Entry("deactivate an unknown host", func(t testing.TB, s *Store) {
			deactivate(t, s, "d.example", t0.Add(time.Minute))
			holderCatalog(t, s, "d.example", t0, 1)
		}, []string{"a.example", "b.example", "c.example", "d.example"}, []string{"a.example", "b.example", "c.example"}),
		Entry("expire", func(t testing.TB, s *Store) {
			setLastSeen(t, s, "a.example", t0.Add(-30*24*time.Hour))
			Expect(s.Expire(context.Background(), soon(), t0.Add(time.Minute), 7*24*time.Hour, nil)).To(Succeed())
		}, []string{"a.example", "b.example", "c.example"}, []string{"b.example", "c.example"}),
		Entry("purge", func(t testing.TB, s *Store) {
			deactivate(t, s, "a.example", t0.Add(time.Minute))
			Expect(s.Purge(context.Background(), testenv.Patience, t0.Add(30*24*time.Hour), 14*24*time.Hour, nil)).To(Succeed())
		}, []string{"b.example", "c.example"}, []string{"b.example", "c.example"}),
		Entry("reactivate by catalog after deactivate", func(t testing.TB, s *Store) {
			deactivate(t, s, "a.example", t0.Add(time.Minute))
			holderCatalog(t, s, "a.example", t0.Add(2*time.Minute), 1)
		}, []string{"a.example", "b.example", "c.example"}, []string{"a.example", "b.example", "c.example"}),
		Entry("reactivate by facts after deactivate", func(t testing.TB, s *Store) {
			deactivate(t, s, "a.example", t0.Add(time.Minute))
			replace(t, s, facts(t, "a.example", t0.Add(2*time.Minute), `{"v":1}`))
		}, []string{"a.example", "b.example", "c.example"}, []string{"a.example", "b.example", "c.example"}),
		Entry("reactivate after expire", func(t testing.TB, s *Store) {
			setLastSeen(t, s, "a.example", t0.Add(-30*24*time.Hour))
			Expect(s.Expire(context.Background(), soon(), t0.Add(time.Minute), 7*24*time.Hour, nil)).To(Succeed())
			holderCatalog(t, s, "a.example", t0.Add(2*time.Minute), 1)
		}, []string{"a.example", "b.example", "c.example"}, []string{"a.example", "b.example", "c.example"}),
		Entry("a new catalog after purge", func(t testing.TB, s *Store) {
			deactivate(t, s, "a.example", t0.Add(time.Minute))
			Expect(s.Purge(context.Background(), testenv.Patience, t0.Add(30*24*time.Hour), 14*24*time.Hour, nil)).To(Succeed())
			holderCatalog(t, s, "a.example", t0.Add(2*time.Minute), 1)
		}, []string{"a.example", "b.example", "c.example"}, []string{"a.example", "b.example", "c.example"}),
		Entry("a body shared by 50 hosts, one of which changes it", func(t testing.TB, s *Store) {
			for i := range 47 {
				holderCatalog(t, s, fmt.Sprintf("h%02d.example", i), t0, 1)
			}
			holderCatalog(t, s, "h20.example", t0.Add(time.Minute), 2)
			Expect(s.holders.certnames(sharedBody(t, s, "h20.example"))).To(Equal([]string{"h20.example"}))
		}, slices.DeleteFunc(slices.Clone(fiftyHosts), func(h string) bool { return h == "h20.example" }),
			slices.DeleteFunc(slices.Clone(fiftyHosts), func(h string) bool { return h == "h20.example" })),
	)

	It("discards a rolled-back batch's changes", func() {
		t := GinkgoTB()
		s := openTest(t, t.TempDir())
		holderBase(t, s)
		body := sharedBody(t, s, "b.example")
		var bID int64
		Expect(s.read.QueryRow(`SELECT id FROM hosts WHERE certname = 'b.example'`).Scan(&bID)).To(Succeed())

		// Queued as one batch: d's catalog, a job that stages a change no row
		// backs and fails, then e's and f's catalogs. The batch rolls back;
		// d runs alone, the failing job alone (staging again, and failing),
		// then e and f together.
		commits := recordCommits(s)
		release := make(chan struct{})
		holding := make(chan struct{})
		gateDone := make(chan error, 1)
		go func() {
			gateDone <- s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
				close(holding)
				<-release
				return nil, nil
			})
		}()
		<-holding
		queueCatalog := func(certname string) chan error {
			done := make(chan error, 1)
			queued := len(s.jobs)
			go func() {
				_, err := s.ReplaceCatalog(context.Background(), soon(),
					catalog(certname, t0, []wire.Resource{res(t, "File", "/shared", false, `{"v":1}`)}, nil), nil, nil)
				done <- err
			}()
			waitFor(t, func() bool { return len(s.jobs) == queued+1 })
			return done
		}
		dDone := queueCatalog("d.example")
		boom := errors.New("boom")
		failDone := make(chan error, 1)
		go func() {
			failDone <- s.submitCommand(context.Background(), soon(), 1, func(ctx context.Context, tx *sql.Tx) (func(), error) {
				s.holders.remove(body, bID)
				return nil, boom
			})
		}()
		waitFor(t, func() bool { return len(s.jobs) == 2 })
		eDone, fDone := queueCatalog("e.example"), queueCatalog("f.example")
		close(release)
		Expect(<-gateDone).To(Succeed())
		Expect(<-dDone).To(Succeed())
		Expect(<-failDone).To(MatchError(boom))
		Expect(<-eDone).To(Succeed())
		Expect(<-fDone).To(Succeed())
		Expect(commits()).To(Equal([]int{1, 1, 2}), "the gate, d alone, then e and f together")

		Expect(s.holders.certnames(body)).To(Equal([]string{"a.example", "b.example", "c.example", "d.example", "e.example", "f.example"}))
		expectHoldersMatchRows(s)
	})

	DescribeTable("a rebuild finishes while reads queue for read connections",
		func(readConns int) {
			t := GinkgoTB()
			s, err := Open(t.TempDir(), readConns, testLogger())
			Expect(err).NotTo(HaveOccurred())
			holderBase(t, s)
			stop := make(chan struct{})
			var readers sync.WaitGroup
			hung := false
			DeferCleanup(func() {
				if hung {
					return // the store and its readers are stuck; leave them
				}
				close(stop)
				readers.Wait()
				Expect(s.Close()).To(Succeed())
			})
			for range readConns + 3 {
				readers.Add(1)
				go func() {
					defer readers.Done()
					defer GinkgoRecover()
					for {
						select {
						case <-stop:
							return
						default:
						}
						// A read takes a connection, then the gate; it either
						// answers or says the index is unavailable.
						_, err := s.Holders(context.Background(), "File", []string{"/shared"})
						if err != nil && !errors.Is(err, ErrHoldersUnavailable) {
							t.Errorf("Holders: %v", err)
							return
						}
					}
				}()
			}
			done := make(chan error, 1)
			go func() {
				for range 100 {
					if err := s.rebuildHolders(); err != nil {
						done <- err
						return
					}
				}
				done <- nil
			}()
			select {
			case err := <-done:
				Expect(err).NotTo(HaveOccurred())
			case <-time.After(testenv.Patience):
				// The rebuild and the readers hold each other up for good;
				// Close would hang too, so stop the test here.
				hung = true
				Fail("rebuildHolders did not finish while reads queued")
			}
		},
		Entry("one read connection", 1),
		Entry("four read connections", 4),
	)

	It("is rebuilt after an update panics", func() {
		t := GinkgoTB()
		var logs syncBuffer
		s, err := Open(t.TempDir(), 4, slog.New(slog.NewTextHandler(&logs, nil)))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(s.Close()).To(Succeed()) })
		var rebuilds atomic.Int64
		s.OnHoldersRebuild(func() { rebuilds.Add(1) })
		holderBase(t, s)
		body := sharedBody(t, s, "b.example")
		var cID int64
		Expect(s.read.QueryRow(`SELECT id FROM hosts WHERE certname = 'c.example'`).Scan(&cID)).To(Succeed())

		// The job commits a row the index does not stage, and stages a change
		// that applies (c leaves body) before one that panics (a row that is
		// not there): the index is left half-applied until it is rebuilt.
		err = s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			if _, err := tx.ExecContext(ctx, `INSERT INTO hosts (certname, last_seen) VALUES ('d.example', 0)`); err != nil {
				return nil, err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO host_resources (host_id, ref_id, body_id)
				SELECT h.id, b.ref_id, b.id FROM hosts h, bodies b WHERE h.certname = 'd.example' AND b.id = ?`, body); err != nil {
				return nil, err
			}
			s.holders.remove(body, cID)
			s.holders.remove(body+1000, cID)
			return nil, nil
		})
		Expect(err).NotTo(HaveOccurred(), "the job committed; the index's panic is not its failure")
		Expect(rebuilds.Load()).To(BeEquivalentTo(1))
		Expect(logs.String()).To(ContainSubstring("holders index update panicked; rebuilding from host_resources"))
		Expect(s.holders.certnames(body)).To(Equal([]string{"a.example", "b.example", "c.example", "d.example"}))
		Expect(s.holders.unusable()).To(BeFalse())
		expectHoldersMatchRows(s)
	})

	It("stays unusable while a rebuild fails, and rebuilds at the next commit after the backoff", func() {
		t := GinkgoTB()
		var logs syncBuffer
		s, err := Open(t.TempDir(), 4, slog.New(slog.NewTextHandler(&logs, nil)))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(s.Close()).To(Succeed()) })
		clock := &fakeClock{t: time.Now()}
		s.now = clock.now
		var rebuilds atomic.Int64
		s.OnHoldersRebuild(func() { rebuilds.Add(1) })
		holderBase(t, s)

		Expect(breakHolders(s)).To(Succeed())
		Expect(rebuilds.Load()).To(BeEquivalentTo(1))
		Expect(logs.String()).To(ContainSubstring("holders index rebuild failed"))
		Expect(s.holders.unusable()).To(BeTrue())

		err = s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			_, err := tx.ExecContext(ctx, `DELETE FROM hosts WHERE certname = 'huge.example'`)
			return nil, err
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(s.holders.unusable()).To(BeTrue(), "the backoff has not passed")

		clock.advance(time.Second)
		Expect(s.Submit(context.Background(), soon(), func(context.Context, *sql.Tx) (func(), error) { return nil, nil })).To(Succeed())
		Expect(s.holders.unusable()).To(BeFalse())
		Expect(rebuilds.Load()).To(BeEquivalentTo(1), "a retry is not another panic")
		expectHoldersMatchRows(s)
	})

	DescribeTable("retries a failing rebuild no sooner than the backoff after each failure",
		func(waits ...time.Duration) {
			t := GinkgoTB()
			var logs syncBuffer
			s, err := Open(t.TempDir(), 4, slog.New(slog.NewTextHandler(&logs, nil)))
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(s.Close()).To(Succeed()) })
			clock := &fakeClock{t: time.Now()}
			s.now = clock.now
			holderBase(t, s)
			commit := func() {
				Expect(s.Submit(context.Background(), soon(), func(context.Context, *sql.Tx) (func(), error) { return nil, nil })).To(Succeed())
			}
			attempts := func() int { return strings.Count(logs.String(), "holders index rebuild failed") }

			Expect(breakHolders(s)).To(Succeed())
			Expect(attempts()).To(Equal(1))
			for i, wait := range waits {
				clock.advance(wait - time.Millisecond)
				for range 5 {
					commit()
				}
				Expect(attempts()).To(Equal(i+1), "commits before the %v backoff ends rescanned", wait)
				Expect(s.holders.unusable()).To(BeTrue())

				clock.advance(time.Millisecond)
				commit()
				Expect(attempts()).To(Equal(i+2), "the commit after the %v backoff did not retry", wait)
			}
		},
		Entry("starts at 1 s and doubles", time.Second, 2*time.Second, 4*time.Second),
		Entry("is capped at 1 min", time.Second, 2*time.Second, 4*time.Second, 8*time.Second, 16*time.Second, 32*time.Second, time.Minute, time.Minute),
	)

	It("starts the backoff over after a rebuild succeeds", func() {
		t := GinkgoTB()
		var logs syncBuffer
		s, err := Open(t.TempDir(), 4, slog.New(slog.NewTextHandler(&logs, nil)))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(s.Close()).To(Succeed()) })
		clock := &fakeClock{t: time.Now()}
		s.now = clock.now
		holderBase(t, s)
		fix := func(job func(ctx context.Context, tx *sql.Tx) (func(), error)) {
			Expect(s.Submit(context.Background(), soon(), job)).To(Succeed())
		}

		Expect(breakHolders(s)).To(Succeed())
		clock.advance(time.Second)
		fix(func(ctx context.Context, tx *sql.Tx) (func(), error) { return nil, nil }) // second failure: backoff 2 s
		fix(func(ctx context.Context, tx *sql.Tx) (func(), error) {
			_, err := tx.ExecContext(ctx, `DELETE FROM hosts WHERE certname = 'huge.example'`)
			return nil, err
		})
		clock.advance(2 * time.Second)
		fix(func(ctx context.Context, tx *sql.Tx) (func(), error) { return nil, nil })
		Expect(s.holders.unusable()).To(BeFalse())

		Expect(breakHolders(s)).To(Succeed())
		Expect(strings.Count(logs.String(), "retry_in=1s")).To(Equal(2), "the first failure after a success waits 1 s again")
	})

	DescribeTable("is the same whatever the size of the read pool that loads it",
		func(readConns int) {
			t := GinkgoTB()
			dir := t.TempDir()
			s, err := Open(dir, 1, testLogger())
			Expect(err).NotTo(HaveOccurred())
			holderBase(t, s)
			for i := range 20 {
				holderCatalog(t, s, fmt.Sprintf("h%02d.example", i), t0, 1+i%3)
			}
			deactivate(t, s, "h07.example", t0.Add(time.Minute))
			Expect(s.Purge(context.Background(), testenv.Patience, t0.Add(30*24*time.Hour), 14*24*time.Hour, nil)).To(Succeed())
			n := holderBodies(t, s, s.holders)
			before := holderLists(s.holders, n)
			Expect(s.Close()).To(Succeed())

			s2, err := Open(dir, readConns, testLogger())
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(s2.Close()).To(Succeed()) })
			Expect(holderLists(s2.holders, n)).To(Equal(before))
		},
		Entry("one connection", 1),
		Entry("two connections", 2),
		Entry("four connections", 4),
		Entry("more connections than hosts", 64),
	)

	It("is the same after reopening", func() {
		t := GinkgoTB()
		dir := t.TempDir()
		var logs syncBuffer
		s, err := Open(dir, 4, testLogger())
		Expect(err).NotTo(HaveOccurred())
		holderBase(t, s)
		holderCatalog(t, s, "a.example", t0.Add(time.Minute), 2)
		deactivate(t, s, "c.example", t0.Add(time.Minute))
		holderCatalog(t, s, "d.example", t0, 1)
		n := holderBodies(t, s, s.holders)
		before := holderLists(s.holders, n)
		Expect(s.Close()).To(Succeed())

		s2, err := Open(dir, 4, slog.New(slog.NewTextHandler(&logs, nil)))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(s2.Close()).To(Succeed()) })
		Expect(holderLists(s2.holders, n)).To(Equal(before))
		Expect(logs.String()).To(MatchRegexp(`level=INFO msg="holders index built" rows=8 seconds=`))
		expectHoldersMatchRows(s2)
	})

	It("serves, sweeps and reopens a store whose body ids passed 32 bits", func() {
		t := GinkgoTB()
		dir := t.TempDir()
		s, err := Open(dir, 4, testLogger())
		Expect(err).NotTo(HaveOccurred())
		holderBase(t, s)
		Expect(s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			res, err := tx.Exec(`UPDATE sqlite_sequence SET seq = ? WHERE name = 'bodies'`, int64(math.MaxUint32)+10)
			if err != nil {
				return nil, err
			}
			n, err := res.RowsAffected()
			if err == nil && n != 1 {
				err = fmt.Errorf("sqlite_sequence has %d rows for bodies, want 1", n)
			}
			return nil, err
		})).To(Succeed())

		// a.example's File[/shared] gets a body id past 2^32; b and c keep the old one.
		holderCatalog(t, s, "a.example", t0.Add(time.Minute), 2)
		holderCatalog(t, s, "d.example", t0, 2)
		big := sharedBody(t, s, "a.example")
		Expect(big).To(BeNumerically(">", int64(math.MaxUint32)))
		Expect(s.holders.certnames(big)).To(Equal([]string{"a.example", "d.example"}))
		Expect(s.holders.unusable()).To(BeFalse())

		wantHolders := map[string][]string{"/shared": {"a.example", "b.example", "c.example", "d.example"}}
		got, err := s.Holders(context.Background(), "File", []string{"/shared"})
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(wantHolders))

		// A reopen rebuilds the index from the rows.
		Expect(s.Close()).To(Succeed())
		s, err = Open(dir, 4, testLogger())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(s.Close()).To(Succeed()) })
		Expect(s.holders.certnames(big)).To(Equal([]string{"a.example", "d.example"}))

		// Moving the last holders off the big body makes the sweep delete it.
		holderCatalog(t, s, "a.example", t0.Add(2*time.Minute), 3)
		holderCatalog(t, s, "d.example", t0.Add(time.Minute), 3)
		Expect(s.Purge(context.Background(), testenv.Patience, t0, 14*24*time.Hour, nil)).To(Succeed())
		var left int
		Expect(s.read.QueryRow(`SELECT count(*) FROM bodies WHERE id = ?`, big).Scan(&left)).To(Succeed())
		Expect(left).To(BeZero(), "the sweep should delete the body with an id past 2^32")
		Expect(s.holders.certnames(big)).To(BeEmpty())
		Expect(s.holders.unusable()).To(BeFalse())
		got, err = s.Holders(context.Background(), "File", []string{"/shared"})
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(wantHolders))
	})
})
