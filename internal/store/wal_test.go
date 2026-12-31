package store

import (
	"context"
	"fmt"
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

var _ = Describe("wal", func() {
	// Writes while readers overlap without a gap, the pattern of a busy /v1 API.
	// SQLite's automatic checkpoint can then never rewind the log (some reader
	// always holds a snapshot in it), so without the store's own truncating
	// checkpoint the -wal file grows by every write.
	It("WALBounded Under Readers", func() {
		t := GinkgoTB()
		old := walTruncateBytes
		walTruncateBytes = 256 << 10
		t.Cleanup(func() { walTruncateBytes = old })

		dir := t.TempDir()
		s := openTest(t, dir)
		// Each write replaces about 200 leaves of ~200 bytes: ~10 pages of log.
		values := func(gen int) string {
			var b strings.Builder
			b.WriteString("{")
			for i := range 200 {
				if i > 0 {
					b.WriteString(",")
				}
				fmt.Fprintf(&b, `"f%03d":"%d-%s"`, i, gen, strings.Repeat("x", 180))
			}
			b.WriteString("}")
			return b.String()
		}
		replace(t, s, facts(t, "h", t0, values(0)))

		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		// Also when a write below fails the spec: before the store closes, or
		// the readers go on into the next spec and fail that.
		stopReaders := func() { cancel(); wg.Wait() }
		t.Cleanup(stopReaders)
		for range 4 {
			wg.Go(func() {
				defer GinkgoRecover()
				for ctx.Err() == nil {
					_, _, _, err := s.Facts(ctx, "h")
					if ctx.Err() != nil {
						return
					}
					Expect(err).NotTo(HaveOccurred(), "Facts: %v", err)
				}
			})
		}
		wal := filepath.Join(dir, "vx-muro.db-wal")
		var peak int64
		for gen := 1; gen <= 400; gen++ {
			replace(t, s, facts(t, "h", t0.Add(time.Duration(gen)*time.Second), values(gen)))
			fi, err := os.Stat(wal)
			Expect(err).NotTo(HaveOccurred())
			peak = max(peak, fi.Size())
		}
		stopReaders()
		// checkpointWAL empties the log after any write that leaves it past
		// walTruncateBytes, so it holds at most that and one more write, for
		// which 1 MiB is ample. The limit is under the autocheckpoint window,
		// so SQLite's own checkpoint is not what keeps the log within it.
		limit := walTruncateBytes + 1<<20
		Expect(limit).To(BeNumerically("<", walAutocheckpointPages*4096))
		Expect(peak).To(BeNumerically("<=", limit), "-wal peaked at %d bytes under readers, want <= %d", peak, limit)
	})

	// Close leaves every committed write in the database file, not in the -wal.
	// The writer closes before the read pool, and a read-only connection cannot
	// checkpoint, so SQLite's own checkpoint-on-last-close never runs; Close must
	// checkpoint itself.
	It("Close Checkpoints WAL", func() {
		t := GinkgoTB()
		dir := t.TempDir()
		s, err := Open(dir, 4, testLogger())
		Expect(err).NotTo(HaveOccurred())
		replace(t, s, facts(t, "h", t0, `{"v":1}`))
		_, _, _, err2 := s.Facts(context.Background(), "h")
		Expect(err2).NotTo(HaveOccurred())
		Expect(s.Close()).To(Succeed(), "Close")
		fi, err := os.Stat(filepath.Join(dir, "vx-muro.db-wal"))
		if err == nil {
			Expect(fi.Size()).To(BeZero(), "-wal is %d bytes after Close, want empty or absent", fi.Size())
		} else {
			Expect(os.IsNotExist(err)).To(BeTrue(), "stat -wal: %v", err)
		}
	})

	// Reads waiting for a read-pool connection must not hold readGate, or
	// checkpointWAL (which closes it on the writer goroutine) waits for every
	// queued read to get a connection and run, and the writer with it. With one
	// connection busy and five reads queued for it, the gate closes as soon as
	// the running read ends, before any queued read runs.
	It("Reads Queued For AConnection Do Not Hold The Gate", func() {
		t := GinkgoTB()
		s, err := Open(t.TempDir(), 1, testLogger())
		Expect(err).NotTo(HaveOccurred())
		t.Cleanup(func() {
			Expect(s.Close()).To(Succeed())
		})
		ctx := context.Background()
		// The running read: the pool's one connection, and the gate shared.
		running, err := s.read.Conn(ctx)
		Expect(err).NotTo(HaveOccurred())
		s.readGate.RLock()

		const queued = 5
		var finished atomic.Int64
		var wg sync.WaitGroup
		for i := range queued {
			wg.Go(func() {
				defer GinkgoRecover()
				_, _, err2 := s.Host(ctx, fmt.Sprint("h", i))
				Expect(err2).NotTo(HaveOccurred(), "Host: %v", err2)
				finished.Add(1)
			})
		}
		waitFor(t, func() bool { return s.read.Stats().WaitCount == queued })

		// What checkpointWAL does: close the gate.
		closedAfter := make(chan int64)
		go func() {
			s.readGate.Lock()
			closedAfter <- finished.Load()
			s.readGate.Unlock()
		}()
		// The gate is closing once a new reader cannot take it.
		waitFor(t, func() bool {
			if s.readGate.TryRLock() {
				s.readGate.RUnlock()
				return false
			}
			return true
		})
		s.readGate.RUnlock()
		Expect(running.Close()).To(Succeed())
		select {
		case n := <-closedAfter:
			Expect(n).To(BeEquivalentTo(0), "the gate closed after %d queued reads had run, want 0: they held it while waiting for a connection", n)
		case <-time.After(testenv.Patience):
			Fail("the gate did not close")
		}
		wg.Wait()
	})
})
