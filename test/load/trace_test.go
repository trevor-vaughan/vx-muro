package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

// fakeSignaller records the signals the generator would send vx-muro.
type fakeSignaller struct {
	mu   sync.Mutex
	sent []syscall.Signal
	err  error
}

func (f *fakeSignaller) send(sig syscall.Signal) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sig)
	return f.err
}

func (f *fakeSignaller) signals() []syscall.Signal {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]syscall.Signal(nil), f.sent...)
}

// pacedWith runs a paced phase of 37 offered compiles that ends when the
// ticks do. between, if set, runs once the phase is under way and before
// the ticks end it.
func pacedWith(o options, sig *fakeSignaller, between func()) error {
	m := mustModel(40)
	var catalogs atomic.Int64
	o.mode, o.concurrency, o.runInterval, o.changePct = "llm", 16, 480*time.Millisecond, 10
	r := testRunner(slowBackend(0, &catalogs), m, o)
	r.signal = sig.send
	ticks := make(chan time.Time)
	r.pacedTicks = ticks
	go func() {
		defer ginkgo.GinkgoRecover()
		defer close(ticks)
		for range 37 {
			ticks <- time.Now()
		}
		if between != nil {
			between()
		}
	}()
	_, err := r.paced(context.Background(), 2*testenv.Patience)
	return err
}

var _ = ginkgo.Describe("execution trace signalling", func() {
	ginkgo.It("starts the trace when the paced phase starts and stops it when the phase ends", func() {
		sig := &fakeSignaller{}
		Expect(pacedWith(options{trace: true}, sig, nil)).To(Succeed())
		Expect(sig.signals()).To(Equal([]syscall.Signal{syscall.SIGUSR1, syscall.SIGUSR2}))
	})

	ginkgo.It("stops the trace after -trace-for, once, while the phase goes on", func() {
		sig := &fakeSignaller{}
		err := pacedWith(options{trace: true, traceFor: 50 * time.Millisecond}, sig, func() {
			// The phase is still running here: its ticks have not ended.
			Eventually(sig.signals).Should(HaveLen(2), "SIGUSR2 not sent while the phase was still running")
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(sig.signals()).To(Equal([]syscall.Signal{syscall.SIGUSR1, syscall.SIGUSR2}), "the phase's end must not stop it again")
	})

	ginkgo.It("sends no signal when tracing is off", func() {
		sig := &fakeSignaller{}
		Expect(pacedWith(options{}, sig, nil)).To(Succeed())
		Expect(sig.signals()).To(BeEmpty())
	})

	ginkgo.It("counts a failed start as a request error and does not stop a trace that never began", func() {
		sig := &fakeSignaller{err: errors.New("no such process")}
		m := mustModel(40)
		var catalogs atomic.Int64
		r := testRunner(slowBackend(0, &catalogs), m, options{trace: true})
		r.signal = sig.send
		stop := r.startTrace(context.Background())
		stop()
		Expect(sig.signals()).To(Equal([]syscall.Signal{syscall.SIGUSR1}))
		Expect(r.errs).To(Equal(1))
		Expect(r.sample[0]).To(ContainSubstring("no such process"))
	})
})

var _ = ginkgo.Describe("slow-probe recording", func() {
	probeOf := func(d time.Duration, err error) func(context.Context, int) (time.Duration, error) {
		return func(context.Context, int) (time.Duration, error) { return d, err }
	}

	ginkgo.It("writes a header, then one line per probe over 5 ms with its wall-clock start and latency", func() {
		var buf bytes.Buffer
		s, err := newSlowProbes(&buf)
		Expect(err).NotTo(HaveOccurred())
		before := time.Now()
		for _, d := range []time.Duration{4900 * time.Microsecond, 5 * time.Millisecond, 5001 * time.Microsecond, 12345 * time.Microsecond} {
			_, err := s.wrap(probeOf(d, nil))(context.Background(), 0)
			Expect(err).NotTo(HaveOccurred())
		}
		after := time.Now()
		lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
		Expect(lines).To(HaveLen(3), "header and the two probes over 5 ms: %q", buf.String())
		Expect(lines[0]).To(Equal("start_utc\tlatency_ms"))
		for i, want := range []string{"5.001", "12.345"} {
			start, ms, ok := strings.Cut(lines[i+1], "\t")
			Expect(ok).To(BeTrue(), "line %q", lines[i+1])
			Expect(ms).To(Equal(want))
			t, err := time.Parse(time.RFC3339Nano, start)
			Expect(err).NotTo(HaveOccurred())
			Expect(t.Location()).To(Equal(time.UTC))
			Expect(t).To(BeTemporally(">=", before.Truncate(0).Add(-time.Nanosecond)))
			Expect(t).To(BeTemporally("<=", after))
		}
		Expect(s.err).NotTo(HaveOccurred())
	})

	ginkgo.It("passes the probe's latency and error through unchanged and records no failed probe", func() {
		var buf bytes.Buffer
		s, err := newSlowProbes(&buf)
		Expect(err).NotTo(HaveOccurred())
		took, err := s.wrap(probeOf(9*time.Millisecond, nil))(context.Background(), 3)
		Expect(err).NotTo(HaveOccurred())
		Expect(took).To(Equal(9 * time.Millisecond))
		boom := errors.New("boom")
		_, err = s.wrap(probeOf(50*time.Millisecond, boom))(context.Background(), 3)
		Expect(err).To(MatchError(boom))
		Expect(strings.Count(buf.String(), "\n")).To(Equal(2), "header and one probe: %q", buf.String())
	})

	ginkgo.It("keeps the first write error for the prober to report", func() {
		s, err := newSlowProbes(&bytes.Buffer{})
		Expect(err).NotTo(HaveOccurred())
		s.w = failingWriter{}
		_, err = s.wrap(probeOf(9*time.Millisecond, nil))(context.Background(), 0)
		Expect(err).NotTo(HaveOccurred(), "a failed log write must not change the measurement")
		Expect(s.err).To(MatchError(ContainSubstring("disk full")))
	})
})

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }
