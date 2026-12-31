package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

// checks is n collected resources whose bodies depend on rev.
func checks(t testing.TB, n, rev int) []wire.Resource {
	t.Helper()
	rs := make([]wire.Resource, n)
	for i := range rs {
		rs[i] = res(t, "Nagios_host", fmt.Sprintf("check%03d", i), false, fmt.Sprintf(`{"rev":%d,"i":%d}`, rev, i))
	}
	return rs
}

func bodyCount(t testing.TB, s *Store) int {
	t.Helper()
	var n int
	Expect(s.read.QueryRow(`SELECT count(*) FROM bodies`).Scan(&n)).To(Succeed())
	return n
}

var _ = Describe("a catalog with many new bodies", func() {
	var (
		s *Store
		// atCommit, if set, runs on the writer goroutine after each commit,
		// with how many there have been.
		atCommit func(n int)
		commits  atomic.Int64
	)
	BeforeEach(func() {
		old := earlyBodiesBatch
		earlyBodiesBatch = 10
		DeferCleanup(func() { earlyBodiesBatch = old })
		s = openTest(GinkgoTB(), GinkgoTB().TempDir())
		atCommit = nil
		commits.Store(0)
		s.onCommit = func(int) {
			defer GinkgoRecover() // it runs on the writer goroutine
			n := commits.Add(1)
			if atCommit != nil {
				atCommit(int(n))
			}
		}
	})

	// enqueue puts a write in the writer's queue from the writer goroutine
	// (atCommit), so that it is next.
	enqueue := func(fn func(ctx context.Context, tx *sql.Tx) (func(), error)) {
		queued := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			ctx := OnQueued(context.Background(), func() { close(queued) })
			Expect(s.Submit(ctx, soon(), fn)).To(Succeed())
		}()
		<-queued
	}

	It("lets another write in before the catalog is stored", func() {
		var order []string // appended on the writer goroutine only
		atCommit = func(n int) {
			if n == 1 {
				enqueue(insertMeta("other", func() { order = append(order, "other") }))
			}
		}
		c := catalog("mon", t0, checks(GinkgoTB(), 35, 0), nil)
		_, err := s.ReplaceCatalog(context.Background(), soon(), c, nil, func(CatalogResult) { order = append(order, "catalog") })
		Expect(err).NotTo(HaveOccurred())
		Expect(order).To(Equal([]string{"other", "catalog"}))
		assertStored(GinkgoTB(), s, c)
	})

	It("stores the bodies in batches and shows nothing of the host until all are stored", func() {
		var bodies, hosts []int
		atCommit = func(int) {
			var b, h int
			Expect(s.write.QueryRow(`SELECT (SELECT count(*) FROM bodies), (SELECT count(*) FROM hosts)`).Scan(&b, &h)).To(Succeed())
			bodies, hosts = append(bodies, b), append(hosts, h)
		}
		replaceCat(GinkgoTB(), s, catalog("mon", t0, checks(GinkgoTB(), 35, 0), nil))
		Expect(bodies).To(Equal([]int{10, 20, 30, 35, 35}))
		Expect(hosts).To(Equal([]int{0, 0, 0, 0, 1}))
	})

	It("keeps the stored catalog readable until the new one replaces it", func() {
		before := catalog("mon", t0, checks(GinkgoTB(), 35, 0), nil)
		replaceCat(GinkgoTB(), s, before)
		first := int(commits.Load()) + 1
		atCommit = func(n int) {
			if n == first {
				assertStored(GinkgoTB(), s, before)
			}
		}
		after := catalog("mon", t0.Add(time.Minute), checks(GinkgoTB(), 35, 1), nil)
		Expect(replaceCat(GinkgoTB(), s, after).Changed).To(HaveLen(35))
		Expect(int(commits.Load())).To(BeNumerically(">", first))
		assertStored(GinkgoTB(), s, after)
	})

	It("stores the catalog whole when the body sweep removes the early bodies first", func() {
		atCommit = func(n int) {
			if n == 4 { // all 35 are stored, and no host holds them
				enqueue(func(ctx context.Context, tx *sql.Tx) (func(), error) {
					_, examined, err := gcBodiesBatch(ctx, tx, s.known, s.holders, []byte{}, 1000)
					Expect(examined).To(Equal(35))
					return nil, err
				})
			}
			if n == 5 {
				var b int
				Expect(s.write.QueryRow(`SELECT count(*) FROM bodies`).Scan(&b)).To(Succeed())
				Expect(b).To(BeZero(), "the sweep left bodies")
			}
		}
		c := catalog("mon", t0, checks(GinkgoTB(), 35, 0), nil)
		replaceCat(GinkgoTB(), s, c)
		Expect(commits.Load()).To(BeEquivalentTo(6))
		assertStored(GinkgoTB(), s, c)
	})

	It("counts as queued once, when the catalog itself is", func() {
		var calls, at []int64
		ctx := OnQueued(context.Background(), func() {
			calls = append(calls, 1)
			at = append(at, commits.Load())
		})
		_, err := s.ReplaceCatalog(ctx, soon(), catalog("mon", t0, checks(GinkgoTB(), 35, 0), nil), nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(HaveLen(1))
		Expect(at[0]).To(BeNumerically(">=", 4), "queued before its bodies were stored")
	})

	It("keeps the batches stored when the caller gives up, so that a retry has less to write", func() {
		ctx, cancel := context.WithCancel(context.Background())
		atCommit = func(n int) {
			if n == 2 {
				cancel()
			}
		}
		c := catalog("mon", t0, checks(GinkgoTB(), 35, 0), nil)
		_, err := s.ReplaceCatalog(ctx, soon(), c, nil, nil)
		Expect(err).To(MatchError(context.Canceled))
		Expect(bodyCount(GinkgoTB(), s)).To(Equal(20))
		_, _, known, err := s.Facts(context.Background(), "mon")
		Expect(err).NotTo(HaveOccurred())
		Expect(known).To(BeFalse(), "the host is stored without its catalog")

		atCommit = nil
		commits.Store(0)
		replaceCat(GinkgoTB(), s, c)
		Expect(commits.Load()).To(BeEquivalentTo(3), "15 bodies left: two batches, then the catalog")
		assertStored(GinkgoTB(), s, c)
	})

	It("is refused with ErrClosed by a closed store", func() {
		Expect(s.Close()).To(Succeed())
		_, err := s.ReplaceCatalog(context.Background(), soon(), catalog("mon", t0, checks(GinkgoTB(), 35, 0), nil), nil, nil)
		Expect(err).To(MatchError(ErrClosed))
	})

	It("times out as a write does while no read connection is free", func() {
		for range s.read.Stats().MaxOpenConnections {
			conn, err := s.read.Conn(context.Background())
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(conn.Close)
		}
		c := catalog("mon", t0, checks(GinkgoTB(), 35, 0), nil)
		_, err := s.ReplaceCatalog(context.Background(), time.Now().Add(50*time.Millisecond), c, nil, nil)
		Expect(err).To(MatchError(ErrWriteTimeout))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = s.ReplaceCatalog(ctx, soon(), c, nil, nil)
		Expect(err).To(MatchError(context.Canceled))
	})

	It("stores a batch again when its transaction is rolled back for another command", func() {
		c := catalog("mon", t0, checks(GinkgoTB(), 35, 0), nil)
		release, holding := make(chan struct{}), make(chan struct{})
		gate := make(chan error, 1)
		go func() {
			gate <- s.Submit(context.Background(), soon(), func(context.Context, *sql.Tx) (func(), error) {
				close(holding)
				<-release
				return nil, nil
			})
		}()
		<-holding
		stored := make(chan error, 1)
		go func() {
			_, err := s.ReplaceCatalog(context.Background(), soon(), c, nil, nil)
			stored <- err
		}()
		waitFor(GinkgoTB(), func() bool { return len(s.jobs) == 1 })
		boom := errors.New("boom")
		saw := 0
		failed := make(chan error, 1)
		go func() {
			failed <- s.submitCommand(context.Background(), soon(), 1, func(ctx context.Context, tx *sql.Tx) (func(), error) {
				var n int
				if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM bodies`).Scan(&n); err != nil {
					return nil, err
				}
				saw = max(saw, n)
				return nil, boom
			})
		}()
		waitFor(GinkgoTB(), func() bool { return len(s.jobs) == 2 })
		close(release)
		Expect(<-gate).To(Succeed())
		Expect(<-failed).To(MatchError(boom))
		Expect(saw).To(Equal(10), "the first batch did not share the failing command's transaction")
		Expect(<-stored).To(Succeed())
		assertStored(GinkgoTB(), s, c)
	})

	// A reader takes a resource's bodies from its snapshot, then asks the
	// holders index for each one's hosts. The host's switch to a body stored
	// early can fall between two of those, so that both name the host.
	It("lists a host once to a reader that meets its switch to a new body", func() {
		c := catalog("mon", t0, checks(GinkgoTB(), 1, 0), nil)
		replaceCat(GinkgoTB(), s, c)
		var host, ref, old int64
		Expect(s.read.QueryRow(`SELECT host_id, ref_id, body_id FROM host_resources`).Scan(&host, &ref, &old)).To(Succeed())
		r := checks(GinkgoTB(), 1, 1)[0]
		var early int64
		Expect(s.Submit(context.Background(), soon(), func(ctx context.Context, tx *sql.Tx) (func(), error) {
			ins, err := tx.ExecContext(ctx, `INSERT INTO bodies (digest, ref_id, exported, body) VALUES (randomblob(32), ?, 0, '{}')`, ref)
			if err != nil {
				return nil, err
			}
			early, err = ins.LastInsertId()
			s.holders.add(early, host) // what the reader sees: both bodies name the host
			return nil, err
		})).To(Succeed())
		Expect(early).NotTo(Equal(old))

		holders, err := s.Holders(context.Background(), r.Type, []string{r.Title})
		Expect(err).NotTo(HaveOccurred())
		Expect(holders).To(Equal(map[string][]string{r.Title: {"mon"}}))
		keys, err := s.Resources(context.Background(), ResourceFilter{Type: r.Type}, nil, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(keys).To(HaveLen(1))
	})

	DescribeTable("is stored in one transaction when few of its bodies are new",
		func(stored, resources int) {
			if stored > 0 {
				replaceCat(GinkgoTB(), s, catalog("other", t0, checks(GinkgoTB(), stored, 0), nil))
			}
			commits.Store(0)
			c := catalog("mon", t0, checks(GinkgoTB(), resources, 0), nil)
			replaceCat(GinkgoTB(), s, c)
			Expect(commits.Load()).To(BeEquivalentTo(1))
			assertStored(GinkgoTB(), s, c)
		},
		Entry("a small catalog", 0, 10),
		Entry("a large one another host's bodies cover", 35, 35),
		Entry("a large one with a batch's worth of new bodies", 25, 35),
	)
})
