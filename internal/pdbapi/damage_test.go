package pdbapi

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/voxpupuli/vx-muro/internal/metrics"
	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/testenv"
)

// damageStore damages e's store, in use, until the end of the spec, and
// returns how often the store has reported it.
func damageStore(e *env) *atomic.Int64 {
	GinkgoHelper()
	var reports atomic.Int64
	e.st.OnDamage(func() { reports.Add(1) })
	DeferCleanup(testenv.DamageTable(GinkgoTB(), e.st.Files()[0], "facts"))
	return &reports
}

var _ = Describe("a damaged store", func() {
	DescribeTable("is told of each error answered 500",
		func(request func(e *env) int) {
			e := newEnv(GinkgoTB())
			e.mustSend("replace_facts", "5", "a", factsBody("a", 0, `{"kernel":"Linux"}`))
			reports := damageStore(e)
			Expect(request(e)).To(Equal(http.StatusInternalServerError))
			Expect(reports.Load()).To(BeEquivalentTo(1))
		},
		Entry("a command", func(e *env) int { return e.send("replace_facts", "5", "a", factsBody("a", 1, `{}`)).Code }),
		Entry("a facts query", func(e *env) int { return e.get("/pdb/query/v4/nodes/a/facts").Code }),
		Entry("a nodes query", func(e *env) int {
			return e.get(query("/pdb/query/v4/nodes", `["and",["=",["fact","kernel"],"Linux"]]`)).Code
		}),
	)

	// Answered 200, a deactivation is sent by nobody again: it must outlast
	// the damaged store.
	It("keeps queued commands in the spool", func() {
		var buf syncBuffer
		e := newQueuedEnv(1<<20, testenv.Patience, slog.New(slog.NewJSONHandler(&buf, nil)))
		reports := damageStore(e)
		e.mustSend("deactivate_node", "3", "a", deactivateBody("a", 0))
		eventually("the write retried", func() bool { return testutil.ToFloat64(e.m.QueuedCommandRetries) >= 2 })
		Expect(reports.Load()).To(BeEquivalentTo(1))
		Expect(testutil.ToFloat64(e.m.DatabaseDamaged.WithLabelValues("spool"))).To(BeZero())
		Expect(e.q.Close(time.Now())).To(Equal(1), "commands left in the spool")
		for _, reason := range []string{refusedInvalid, refusedTooLarge, refusedUnreadable, refusedInternal, refusedWriteTimeout} {
			Expect(testutil.ToFloat64(e.m.QueuedCommandsRejected.WithLabelValues(reason))).To(BeZero(), reason)
		}

		spool, err := store.OpenSpool(e.api.cfg.CommandSpoolPath, slog.New(slog.DiscardHandler))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(spool.Close()).To(Succeed()) })
		rows, err := spool.After(context.Background(), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Command).To(Equal("deactivate_node"))
		Expect(rows[0].Certname).To(Equal("a"))
	})
})

var _ = Describe("a damaged spool", func() {
	It("is reported while serving, and not as the store's damage", func() {
		var buf syncBuffer
		e := newQueuedEnv(1<<20, testenv.Patience, slog.New(slog.NewJSONHandler(&buf, nil)))
		var store atomic.Int64
		e.st.OnDamage(func() { store.Add(1) })
		gauge := func() float64 { return testutil.ToFloat64(e.m.DatabaseDamaged.WithLabelValues("spool")) }
		Expect(gauge()).To(BeZero())
		DeferCleanup(testenv.DamageTable(GinkgoTB(), e.api.cfg.CommandSpoolPath, "spool"))
		eventually("damage reported", func() bool { return gauge() == 1 })
		wantError(e.send("replace_facts", "5", "a", factsBody("a", 0, `{}`)), http.StatusInternalServerError, "internal error")
		Expect(strings.Count(buf.String(), "the command spool is damaged;")).To(Equal(1), "%s", buf.String())
		Expect(store.Load()).To(BeZero())
	})

	// OpenSpool reads only the schema, so damage in the rows is met by the
	// queue's first read.
	It("stops the start with the guide to follow when its rows are damaged", func() {
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		spoolAt(path, spooled("deactivate_node", "3", "a", []byte("x")))
		db, err := sql.Open(sql.Drivers()[0], "file:"+path)
		Expect(err).NotTo(HaveOccurred())
		var pageSize, root int64
		Expect(db.QueryRow(`PRAGMA page_size`).Scan(&pageSize)).To(Succeed())
		Expect(db.QueryRow(`SELECT rootpage FROM sqlite_master WHERE name = 'spool'`).Scan(&root)).To(Succeed())
		Expect(db.Close()).To(Succeed())
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		Expect(err).NotTo(HaveOccurred())
		_, err = f.WriteAt([]byte(strings.Repeat("\xa5", int(pageSize))), (root-1)*pageSize)
		Expect(err).NotTo(HaveOccurred())
		Expect(f.Close()).To(Succeed())

		spool, err := store.OpenSpool(path, slog.New(slog.DiscardHandler))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = spool.Close() }) // damaged
		_, err = newQueue(spool, 1<<20, testenv.Patience, nil, nil, nil, metrics.New(prometheus.NewRegistry()), slog.New(slog.DiscardHandler))
		Expect(err).To(MatchError(And(
			ContainSubstring("malformed"),
			ContainSubstring("the command spool "+path+` is damaged: follow "A damaged spool" in docs/user/recovery.md`))))
	})

	// Each alone, on a queue that is not running: else its reads of the spool
	// would meet the damage first.
	Describe("is told of each error that is logged", func() {
		var (
			q       *Queue
			reports atomic.Int64
			damage  error // SQLite's, for the specs that need no damaged spool
		)
		BeforeEach(func() {
			reports.Store(0)
			dir := GinkgoT().TempDir()
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			garbage := filepath.Join(dir, "garbage.db")
			Expect(os.WriteFile(garbage, []byte(strings.Repeat("garbage\n", 1024)), 0o600)).To(Succeed())
			_, damage = store.OpenSpool(garbage, log)
			Expect(damage).To(HaveOccurred())

			spool, err := store.OpenSpool(filepath.Join(dir, "spool.db"), log)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = spool.Close() }) // fails in the spec that closes the queue, and the spool with it
			spool.OnDamage(func() { reports.Add(1) })
			q = &Queue{spool: spool, limit: 1 << 20, m: metrics.New(prometheus.NewRegistry()), log: log,
				stopped: make(chan struct{}), room: make(chan struct{}), more: make(chan struct{}, 1)}
			q.ctx, q.cancel = context.WithCancel(context.Background())
			close(q.stopped)
		})
		damageSpool := func() {
			GinkgoHelper()
			DeferCleanup(testenv.DamageTable(GinkgoTB(), q.spool.Path(), "spool"))
		}

		DescribeTable("", func(meet func()) {
			meet()
			Expect(reports.Load()).To(BeEquivalentTo(1))
		},
			Entry("adding a command", func() {
				damageSpool()
				e := newEnv(GinkgoTB())
				e.api.q = q
				wantError(e.send("replace_facts", "5", "a", factsBody("a", 0, `{}`)), http.StatusInternalServerError, "internal error")
			}),
			Entry("reading it", func() { q.readFailed(damage) }),
			Entry("reading it again, not logged again yet", func() {
				q.readFailing, q.readLogged = true, time.Now()
				q.readFailed(damage)
			}),
			Entry("a row unreadable for the damage", func() { q.unreadable(store.SpoolEntry{Seq: 1, Err: damage}) }),
			Entry("removing an unreadable row", func() {
				damageSpool()
				q.unreadable(store.SpoolEntry{Seq: 1, Err: io.ErrUnexpectedEOF})
			}),
			Entry("removing a stored command", func() {
				damageSpool()
				q.track = []*queuedCommand{{seq: 1, outcome: outcomeStored}}
				q.advance()
			}),
			Entry("reading its gauges", func() {
				damageSpool()
				_, _, _, err := q.Stats(context.Background())
				Expect(err).To(HaveOccurred())
			}),
			Entry("shutting down", func() {
				damageSpool()
				q.Close(time.Now())
			}),
		)

		It("leaves a row unreadable for its own sake at that", func() {
			q.unreadable(store.SpoolEntry{Seq: 1, Err: io.ErrUnexpectedEOF})
			Expect(reports.Load()).To(BeZero())
		})
	})
})
