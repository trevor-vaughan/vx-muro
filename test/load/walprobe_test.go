package main

import (
	"database/sql"
	"os"
	"path/filepath"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	_ "modernc.org/sqlite"
)

var _ = ginkgo.Describe("readWAL", func() {
	ginkgo.It("reads absent files as the zero state", func() {
		st, err := readWAL(filepath.Join(ginkgo.GinkgoT().TempDir(), "none.db"))
		Expect(err).NotTo(HaveOccurred())
		Expect(st).To(Equal(walState{}), "readWAL of absent files")
	})

	// The probe is checked against a real WAL: writes lengthen the log, a
	// checkpoint backfills it, and a restart after a TRUNCATE checkpoint moves
	// the checkpoint sequence.
	ginkgo.It("tracks the log and its restart", func() {
		path := filepath.Join(ginkgo.GinkgoT().TempDir(), "t.db")
		db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)")
		Expect(err).NotTo(HaveOccurred())
		ginkgo.DeferCleanup(func() {
			Expect(db.Close()).To(Succeed())
		})
		db.SetMaxOpenConns(1)
		for _, q := range []string{`CREATE TABLE t (v TEXT)`, `INSERT INTO t VALUES (randomblob(100000))`} {
			_, err := db.Exec(q)
			Expect(err).NotTo(HaveOccurred())
		}
		before, err := readWAL(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(before.MaxFrame).To(BeNumerically(">=", 20), "after writes: %+v, want a log of 20+ frames", before)
		Expect(before.Backfill).To(BeZero(), "after writes: %+v, want none backfilled", before)
		Expect(before.FileBytes).NotTo(BeZero(), "after writes: %+v", before)
		_, err = db.Exec(`PRAGMA wal_checkpoint(PASSIVE)`)
		Expect(err).NotTo(HaveOccurred())
		ck, err := readWAL(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(ck.Backfill).To(Equal(ck.MaxFrame), "after checkpoint: %+v, want every frame backfilled", ck)
		_, err = db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		Expect(err).NotTo(HaveOccurred())
		_, err = db.Exec(`INSERT INTO t VALUES ('x')`)
		Expect(err).NotTo(HaveOccurred())
		after, err := readWAL(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(after.CkptSeq).NotTo(Equal(before.CkptSeq), "after restart: %+v, before %+v; want a new checkpoint sequence", after, before)
		Expect(after.MaxFrame).To(BeNumerically("<", before.MaxFrame), "after restart: %+v, before %+v; want a short log", after, before)
	})
})

var _ = ginkgo.Describe("gcTrace", func() {
	var (
		log   string
		lines string
	)

	ginkgo.BeforeEach(func() {
		log = filepath.Join(ginkgo.GinkgoT().TempDir(), "v.log")
		lines = "skip me\n" +
			"gc 1 @0.012s 2%: 0.018+1.0+0.003 ms clock, 0.43+0.31/1.9/0+0.077 ms cpu, 4->5->1 MB, 4 MB goal, 0 MB stacks, 0 MB globals, 24 P\n" +
			`{"level":"ERROR"}` + "\n" +
			"gc 2 @0.020s 2%: 0.5+2.0+0.5 ms clock, 1+2.5/3/0+1 ms cpu, 7->9->3 MB, 8 MB goal, 0 MB stacks, 0 MB globals, 24 P\n"
		Expect(os.WriteFile(log, []byte(lines), 0o600)).To(Succeed())
	})

	ginkgo.It("summarises the gc lines of a trace", func() {
		var p ProcSummary
		Expect(gcTrace(log, 0, &p)).To(Succeed())
		Expect(p).To(Equal(ProcSummary{GCs: 2, GCAssistMs: 2.81, GCBgMs: 4.9, GCPauseMs: 1.021, MaxHeapMB: 9, GCTraceSeen: true}))
	})

	ginkgo.It("reads nothing past the end", func() {
		var tail ProcSummary
		Expect(gcTrace(log, int64(len(lines)), &tail)).To(Succeed())
		Expect(tail.GCs).To(BeZero(), "gcTrace past the end = %+v; want nothing", tail)
	})
})
