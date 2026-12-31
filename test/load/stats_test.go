package main

import (
	"database/sql"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/store"
)

var _ = ginkgo.Describe("latencies.summary", func() {
	// 1..100 ms, each once, out of order.
	var shuffled []int
	for i := range 100 {
		shuffled = append(shuffled, i*37%100+1)
	}

	ginkgo.DescribeTable("gives the distribution over the phase",
		func(ms []int, want Summary) {
			var l latencies
			for _, v := range ms {
				l.add(time.Duration(v) * time.Millisecond)
			}
			Expect(l.summary(10 * time.Second)).To(Equal(want))
		},
		ginkgo.Entry("no sample", nil, Summary{}),
		ginkgo.Entry("one sample", []int{7}, Summary{N: 1, PerSec: 0.1, P50: 7, P99: 7, Max: 7}),
		ginkgo.Entry("1 to 100 ms", shuffled, Summary{N: 100, PerSec: 10, P50: 50, P99: 99, Max: 100}),
	)
})

var _ = ginkgo.Describe("sampler", func() {
	// Without the server's own file name a sampler reads a missing log, which
	// looks like one that is always checkpointed.
	ginkgo.It("watches the database the store opens", func() {
		dir := ginkgo.GinkgoT().TempDir()
		s, err := store.Open(dir, 1, slog.New(slog.DiscardHandler))
		Expect(err).NotTo(HaveOccurred())
		ginkgo.DeferCleanup(func() { Expect(s.Close()).To(Succeed()) })
		Expect(newSampler(dir, 0, "", nil).db).To(BeARegularFile())
	})

	ginkgo.It("accumulates the log's state over a window", func() {
		dir := ginkgo.GinkgoT().TempDir()
		path := filepath.Join(dir, store.DBFile)
		db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)")
		Expect(err).NotTo(HaveOccurred())
		ginkgo.DeferCleanup(func() { Expect(db.Close()).To(Succeed()) })
		db.SetMaxOpenConns(1)
		exec := func(q string) {
			_, err := db.Exec(q)
			Expect(err).NotTo(HaveOccurred(), q)
		}
		var reads int64
		s := newSampler(dir, 0, "", func() int64 { return reads })

		exec(`CREATE TABLE t (v BLOB)`)
		exec(`INSERT INTO t VALUES (randomblob(2000000))`)
		written, err := readWAL(path)
		Expect(err).NotTo(HaveOccurred())
		reads = 1
		s.sample() // all of it backlog, a read in flight
		reads = 0
		exec(`PRAGMA wal_checkpoint(PASSIVE)`)
		s.sample() // the checkpoint advanced, no backlog
		exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		exec(`INSERT INTO t VALUES (x'00')`)
		restarted, err := readWAL(path)
		Expect(err).NotTo(HaveOccurred())
		s.sample() // a restarted, short log: backlog again

		w, _, err := s.window()
		Expect(err).NotTo(HaveOccurred())
		Expect(restarted.MaxFrame).To(BeNumerically("<", written.MaxFrame))
		Expect(w).To(Equal(WALSummary{
			Samples: 3, MaxFileMB: round(float64(written.FileBytes) / (1 << 20)), MaxFrames: written.MaxFrame,
			Restarts: 1, BackfillAdvances: 1, MaxBacklog: written.MaxFrame, BacklogShare: 0.667, NoReaderShare: 0.667,
		}))
		Expect(w.MaxFileMB).To(BeNumerically(">", 1))

		s.reset()
		w, _, err = s.window()
		Expect(err).NotTo(HaveOccurred())
		Expect(w).To(Equal(WALSummary{}), "the next window")
		s.sample()
		w, _, err = s.window()
		Expect(err).NotTo(HaveOccurred())
		Expect(w.Samples).To(Equal(1))
		Expect(w.Restarts).To(BeZero(), "a restart already counted")
		Expect(w.BackfillAdvances).To(BeZero())
	})

	// A missing reading is an error, never a zero: a difference from zero
	// is a negative or an inflated CPU figure in the report.
	ginkgo.Describe("process and host CPU", func() {
		var root string
		write := func(name, body string) {
			p := filepath.Join(root, name)
			Expect(os.MkdirAll(filepath.Dir(p), 0o755)).To(Succeed())
			Expect(os.WriteFile(p, []byte(body), 0o644)).To(Succeed())
		}
		// readings writes process 7's ticks and the host's user ticks.
		readings := func(process, host int) {
			write("7/stat", "7 (vx-muro) S 1 1 1 0 -1 0 0 0 0 0 "+strconv.Itoa(process)+" 0 0 0 20 0 1 0 0\n")
			write("stat", "cpu  "+strconv.Itoa(host)+" 0 0 0 0 0 0 0 0 0\n")
		}
		sampler7 := func() *sampler {
			s := newSampler(root, 7, "", nil)
			s.procRoot = root
			s.reset()
			return s
		}

		ginkgo.BeforeEach(func() {
			root = ginkgo.GinkgoT().TempDir()
			write("vmstat", "pswpin 0\npswpout 0\n")
			write("diskstats", "")
			readings(500, 1000)
		})

		ginkgo.It("is what was used since the window began", func() {
			s := sampler7()
			readings(750, 1400)
			_, p, err := s.window()
			Expect(err).NotTo(HaveOccurred())
			Expect(p.CPUSeconds).To(Equal(2.5))
			Expect(p.CPUCores).To(BeNumerically(">", 0))
			Expect(p.HostBusyCores).To(BeNumerically(">", 0))
			Expect(math.IsInf(p.HostBusyCores, 0)).To(BeFalse())
		})

		ginkgo.DescribeTable("fails the window on a reading it cannot take",
			func(gone string) {
				s := sampler7()
				Expect(os.Remove(filepath.Join(root, gone))).To(Succeed())
				_, p, err := s.window()
				Expect(err).To(MatchError(os.ErrNotExist))
				Expect(p.CPUSeconds).To(BeZero())
				Expect(p.HostBusyCores).To(BeZero())

				// And when it was missing as the window began.
				s.reset()
				readings(750, 1400)
				_, p, err = s.window()
				Expect(err).To(MatchError(os.ErrNotExist))
				Expect(p.CPUSeconds).To(BeZero())
				Expect(p.HostBusyCores).To(BeZero())
			},
			ginkgo.Entry("the server has exited", "7/stat"),
			ginkgo.Entry("the host's ticks are unreadable", "stat"),
		)
	})
})
