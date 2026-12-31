package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

// ceilingBackend answers as a backend where every accepted catalog is at
// once queryable; fail, when not 0, is the status it gives the first
// catalog of host 3.
func ceilingBackend(fail int) *httptest.Server {
	var mu sync.Mutex
	visible := map[string]string{}
	failed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer ginkgo.GinkgoRecover()
		mu.Lock()
		defer mu.Unlock()
		q := req.URL.Query()
		switch {
		case req.Method == http.MethodPost && q.Get("command") == "replace_catalog":
			name := q.Get("certname")
			if fail != 0 && !failed && name == certname(3) {
				failed = true
				w.WriteHeader(fail)
				return
			}
			visible[name] = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
			writeBody(w, `{"uuid":"x"}`)
		case req.Method == http.MethodPost:
			writeBody(w, `{"uuid":"x"}`)
		case req.URL.Path == "/pdb/query/v4/nodes":
			rows := []string{}
			for name, ts := range visible {
				rows = append(rows, `{"certname":"`+name+`","catalog_timestamp":"`+ts+`","facts_timestamp":"`+ts+`"}`)
			}
			writeBody(w, "["+strings.Join(rows, ",")+"]")
		case strings.HasSuffix(req.URL.Path, "/facts"):
			writeBody(w, `[{"certname":"x","name":"kernel","value":"Linux"}]`)
		default:
			writeBody(w, `[]`)
		}
	}))
	ginkgo.DeferCleanup(srv.Close)
	return srv
}

// testCeiling is a ceiling run of a 20-host estate against srv, with this
// process standing in for the backend's. A paced phase under a second offers
// fewer compiles than the concurrency, so none waits for a slot.
func testCeiling(srv *httptest.Server) *ceilingRun {
	r := testRunner(srv, mustModel(20), options{resources: 1500, concurrency: 16, runInterval: 2 * time.Second, factsProbe: true})
	return &ceilingRun{r: r, smp: &treeSampler{roots: []int{os.Getpid()}}, client: clientCPU{[]int{0}}.read,
		out: filepath.Join(ginkgo.GinkgoT().TempDir(), "ceiling.json"), dataRoot: ginkgo.GinkgoT().TempDir(),
		limits: noiseLimits{maxCores: 1e9, maxSwapMBs: 1e9}, bench: func() (float64, error) { return 0, nil },
		diskFree: diskFree, drainTimeout: testenv.Patience,
		rep: &CeilingReport{Backend: "vx-muro", Config: map[string]any{}}}
}

// humanLog makes c log as for a person, and returns the file that takes
// standard output until the spec ends.
func humanLog(c *ceilingRun) string {
	ginkgo.GinkgoHelper()
	c.r.o.mode = "human"
	logged, err := os.Create(filepath.Join(ginkgo.GinkgoT().TempDir(), "stdout"))
	Expect(err).NotTo(HaveOccurred())
	stdout := os.Stdout
	ginkgo.DeferCleanup(func() {
		os.Stdout = stdout
		Expect(logged.Close()).To(Succeed())
	})
	os.Stdout = logged
	return logged.Name()
}

// A fill that lost requests left a smaller estate than the report claims,
// so nothing measured on it may count as passed.
var _ = ginkgo.Describe("ceiling fill failures", func() {
	ginkgo.DescribeTable("top out the rate ceiling before any step",
		func(status int, want string, errors int) {
			c := testCeiling(ceilingBackend(status))
			Expect(c.rate(context.Background(), []float64{20}, 200*time.Millisecond, 4, time.Minute)).To(Succeed())
			Expect(c.rep.TopOut).To(And(HavePrefix("fill: "), ContainSubstring(want)))
			Expect(c.rep.RateSteps).To(BeEmpty())
			Expect(c.rep.Sustained).To(BeZero())
			Expect(c.rep.RequestErrors).To(Equal(errors))
			Expect(c.rep.RequestErrorSample).To(HaveLen(errors))
		},
		ginkgo.Entry("a failed request", http.StatusInternalServerError, "1 request errors", 1),
		ginkgo.Entry("a 503", http.StatusServiceUnavailable, "1 commands answered 503", 0),
	)

	ginkgo.DescribeTable("gate the size ceiling at that size",
		func(status int, want string) {
			c := testCeiling(ceilingBackend(status))
			Expect(c.size(context.Background(), []int{20, 40}, 200*time.Millisecond, 1000, time.Minute)).To(Succeed())
			Expect(c.rep.SizeSteps).To(HaveLen(1))
			Expect(c.rep.SizeSteps[0].Gate).To(And(HavePrefix("fill: "), ContainSubstring(want)))
			Expect(c.rep.SizeSteps[0].Paced.Compiles).To(BeZero(), "paced phase run on a partial estate")
			Expect(c.rep.TopOut).To(HavePrefix("20 hosts: fill: "))
			Expect(c.rep.LargestPassed).To(BeZero())
		},
		ginkgo.Entry("a failed request", http.StatusInternalServerError, "1 request errors"),
		ginkgo.Entry("a 503", http.StatusServiceUnavailable, "1 commands answered 503"),
	)

	ginkgo.It("stop the size ceiling on a gate of the paced phase", func() {
		c := testCeiling(ceilingBackend(0))
		c.budget = 1
		stop := make(chan struct{})
		ginkgo.DeferCleanup(func() { close(stop) })
		go c.smp.run(stop, 10*time.Millisecond)
		Expect(c.size(context.Background(), []int{20, 40}, 500*time.Millisecond, 1000, time.Minute)).To(Succeed())
		Expect(c.rep.SizeSteps).To(HaveLen(1))
		Expect(c.rep.SizeSteps[0].Paced.Compiles).To(BeNumerically(">", 0))
		Expect(c.rep.TopOut).To(HavePrefix("20 hosts: memory: "))
		Expect(c.rep.LargestPassed).To(BeZero())
	})

	// The first size leaves 90 GB free of 100, so the second is estimated to
	// need 14 GB more.
	ginkgo.It("skip a size the disk cannot hold, before building it", func() {
		c := testCeiling(ceilingBackend(0))
		c.minFree = 80e9
		reads := 0
		c.diskFree = func(string) (uint64, error) {
			reads++
			if reads == 1 {
				return 100e9, nil
			}
			return 90e9, nil
		}
		logged := humanLog(c)
		Expect(c.size(context.Background(), []int{20, 40}, 500*time.Millisecond, 1000, time.Minute)).To(Succeed())
		Expect(c.rep.SizeSteps).To(HaveLen(1))
		Expect(c.rep.SizeSteps[0].DiskUsed).To(Equal(uint64(10e9)))
		Expect(os.ReadFile(logged)).To(ContainSubstring(", disk 10.0 GB: "))
		Expect(c.rep.LargestPassed).To(Equal(20))
		Expect(c.rep.TopOut).To(HavePrefix("40 hosts: skipped by guard: "))
		Expect(c.r.m.hosts).To(Equal(20), "estate grown past the disk")
	})

	ginkgo.It("log no facts p99 for a size without facts samples", func() {
		c := testCeiling(ceilingBackend(0))
		c.r.o.factsProbe = false
		logged := humanLog(c)
		Expect(c.size(context.Background(), []int{20}, 200*time.Millisecond, 1000, time.Minute)).To(Succeed())
		Expect(os.ReadFile(logged)).To(ContainSubstring("facts p99 –, "))
	})

	ginkgo.It("leave a clean size ceiling to pass every size", func() {
		c := testCeiling(ceilingBackend(0))
		Expect(c.size(context.Background(), []int{20, 40}, 500*time.Millisecond, 1000, time.Minute)).To(Succeed())
		Expect(c.rep.TopOut).To(Equal("not reached: every size passed"))
		Expect(c.rep.LargestPassed).To(Equal(40))
		Expect(c.rep.RequestErrors).To(BeZero())
		// Each size fills its new hosts only.
		Expect(c.rep.SizeSteps[0].Fill.Compiles).To(BeEquivalentTo(20))
		Expect(c.rep.SizeSteps[1].Fill.Compiles).To(BeEquivalentTo(20))
		Expect(c.rep.SizeSteps[0].FactsOverTarget).To(BeFalse(), "under the target")
		Expect(c.rep.FirstOverFacts).To(BeZero())
	})

	ginkgo.It("name the first size over the facts target and go on", func() {
		c := testCeiling(ceilingBackend(0))
		Expect(c.size(context.Background(), []int{20, 40}, 500*time.Millisecond, 1e-9, time.Minute)).To(Succeed())
		Expect(c.rep.SizeSteps).To(HaveLen(2))
		for _, s := range c.rep.SizeSteps {
			Expect(s.FactsOverTarget).To(BeTrue(), "%d hosts", s.Hosts)
		}
		Expect(c.rep.FirstOverFacts).To(Equal(20))
		Expect(c.rep.TopOut).To(Equal("not reached: every size passed"))
	})
})

var _ = ginkgo.Describe("ceiling.json", func() {
	// An in-place write truncates first, so one cut short loses every step
	// measured; a second name for the old file shows which kind this is.
	ginkgo.It("is replaced whole, never rewritten in place", func() {
		c := testCeiling(ceilingBackend(0))
		c.rep.TopOut = "first"
		Expect(c.save()).To(Succeed())
		old := c.out + ".old"
		Expect(os.Link(c.out, old)).To(Succeed())
		c.rep.TopOut = "second"
		Expect(c.save()).To(Succeed())
		Expect(os.ReadFile(c.out)).To(ContainSubstring(`"top_out": "second"`))
		Expect(os.ReadFile(old)).To(ContainSubstring(`"top_out": "first"`))
	})

	ginkgo.DescribeTable("keeps the size whose disk use could not be read, and fails",
		func(budget int64, passed int, topOut types.GomegaMatcher) {
			c := testCeiling(ceilingBackend(0))
			c.budget = budget
			stop := make(chan struct{})
			ginkgo.DeferCleanup(func() { close(stop) })
			go c.smp.run(stop, 10*time.Millisecond)
			reads := 0
			c.diskFree = func(string) (uint64, error) {
				reads++
				if reads == 3 { // after the first size's paced phase
					return 0, errors.New("statfs refused")
				}
				return 100e9, nil
			}
			logged := humanLog(c)
			Expect(c.size(context.Background(), []int{20, 40}, 500*time.Millisecond, 1000, time.Minute)).To(MatchError("statfs refused"))
			b, err := os.ReadFile(c.out)
			Expect(err).NotTo(HaveOccurred())
			var rep CeilingReport
			Expect(json.Unmarshal(b, &rep)).To(Succeed())
			Expect(rep.SizeSteps).To(HaveLen(1))
			Expect(rep.LargestPassed).To(Equal(passed))
			Expect(rep.TopOut).To(topOut)
			Expect(string(b)).NotTo(ContainSubstring("disk_used_bytes"), "an unread figure is left out, not 0")
			Expect(os.ReadFile(logged)).To(ContainSubstring(", disk –: "))
		},
		ginkgo.Entry("of a size that passed", int64(0), 20, BeEmpty()),
		ginkgo.Entry("of a size that was gated", int64(1), 0, HavePrefix("20 hosts: memory: ")),
	)
})

// pollCounter is ceilingBackend behind a count of the nodes queries, the
// visibility polls, so a test can end a phase once the lag was read.
func pollCounter(polls *atomic.Int64) *httptest.Server {
	backend := ceilingBackend(0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/pdb/query/v4/nodes" {
			polls.Add(1)
		}
		backend.Config.Handler.ServeHTTP(w, req)
	}))
	ginkgo.DeferCleanup(srv.Close)
	return srv
}

// offerUntilPolled offers n compiles on the returned channel and closes it,
// ending the phase, once a visibility poll has begun since the first of them.
// A poll under way when the phase ends is still recorded.
func offerUntilPolled(n int, polls *atomic.Int64) <-chan time.Time {
	ticks := make(chan time.Time)
	go func() {
		defer ginkgo.GinkgoRecover()
		defer close(ticks)
		ticks <- time.Now()
		before := polls.Load()
		for range n - 1 {
			ticks <- time.Now()
		}
		Eventually(polls.Load).Should(BeNumerically(">", before))
	}()
	return ticks
}

var _ = ginkgo.Describe("rate ceiling steps", func() {
	ginkgo.It("records each sustained rate and the estate it serves", func() {
		var polls atomic.Int64
		c := testCeiling(pollCounter(&polls))
		c.rateTicks = func(<-chan struct{}) <-chan time.Time { return offerUntilPolled(12, &polls) }
		Expect(c.rate(context.Background(), []float64{5, 10}, testenv.Patience, 64, testenv.Patience)).To(Succeed())
		Expect(c.rep.RateSteps).To(HaveLen(2))
		for i, s := range c.rep.RateSteps {
			Expect(s.Rate).To(Equal([]float64{5, 10}[i]))
			Expect([]int64{s.Offered, s.Sent, s.Accepted}).To(Equal([]int64{12, 12, 12}), "offered, sent, accepted")
			Expect(s.Catalog.N).To(Equal(12))
			Expect(s.Lag).NotTo(BeEmpty())
			Expect(s.Verdict).To(BeEmpty())
		}
		Expect(c.rep.Sustained).To(Equal(10.0))
		Expect(c.rep.HostsAt30m).To(Equal(18000.0))
		Expect(c.rep.TopOut).To(Equal("not reached: every step sustained"))
		Expect(os.ReadFile(c.out)).To(ContainSubstring(`"sustained_rate_per_sec": 10`))
	})

	// -rates takes fractions, and the top-out is printed beside the steps
	// table's exact rate.
	ginkgo.DescribeTable("names a fractional rate exactly in the top-out",
		func(rate float64, want string) {
			var refusing atomic.Bool
			backend := ceilingBackend(0)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if refusing.Load() && req.URL.Query().Get("command") == "replace_catalog" {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				backend.Config.Handler.ServeHTTP(w, req)
			}))
			ginkgo.DeferCleanup(srv.Close)
			c := testCeiling(srv)
			c.rateTicks = func(<-chan struct{}) <-chan time.Time {
				refusing.Store(true) // the fill is done
				ticks := make(chan time.Time, 1)
				ticks <- time.Now()
				close(ticks)
				return ticks
			}
			Expect(c.rate(context.Background(), []float64{rate}, testenv.Patience, 4, testenv.Patience)).To(Succeed())
			Expect(c.rep.TopOut).To(Equal(want))
		},
		ginkgo.Entry("2.5 a second", 2.5, "2.5/s: 1 commands answered 503"),
		ginkgo.Entry("0.5 a second", 0.5, "0.5/s: 1 commands answered 503"),
	)

	ginkgo.It("tops out when the backend answers too slowly to be offered the rate", func() {
		var held atomic.Bool
		release := make(chan struct{})
		backend := ceilingBackend(0)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if held.Load() && req.URL.Query().Get("command") == "replace_catalog" {
				<-release
			}
			backend.Config.Handler.ServeHTTP(w, req)
		}))
		ginkgo.DeferCleanup(srv.Close)
		c := testCeiling(srv)
		steps := 0
		c.rateTicks = func(stopped <-chan struct{}) <-chan time.Time {
			steps++
			// The first step offers one compile; the second ten, with the
			// backend holding the only one there is room for.
			n := 1
			if steps == 2 {
				n = 10
				held.Store(true)
			}
			ticks := make(chan time.Time)
			go func() {
				defer ginkgo.GinkgoRecover()
				for range n {
					ticks <- time.Now()
				}
				close(ticks)
				if n > 1 {
					// Not before: the last tick may still be looking for a slot.
					<-stopped
					close(release)
				}
			}()
			return ticks
		}
		Expect(c.rate(context.Background(), []float64{5, 10, 20}, testenv.Patience, 1, testenv.Patience)).To(Succeed())
		Expect(c.rep.RateSteps).To(HaveLen(2), "no step after the top-out")
		top := c.rep.RateSteps[1]
		Expect([]int64{top.Offered, top.Sent, top.Accepted}).To(Equal([]int64{10, 1, 1}), "offered, sent, accepted")
		Expect(c.rep.TopOut).To(Equal("10/s: 9 of 10 compiles could not be offered: too many in flight, the backend answers too slowly"))
		Expect(c.rep.Sustained).To(Equal(5.0))
		Expect(c.rep.HostsAt30m).To(Equal(9000.0))
	})

	// The real pacer: a step ends by itself. A loaded machine can hold the
	// pacer back for the whole of a step, so a step that offered nothing is
	// run again.
	ginkgo.It("offers compiles at the rate for the step's length", func() {
		c := testCeiling(ceilingBackend(0))
		var s RateStep
		Eventually(func(g Gomega) {
			var err error
			s, err = c.rateStep(context.Background(), 100, time.Second, 512)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(s.Offered).To(BeNumerically(">", 0))
		}).Should(Succeed())
		Expect(s.Seconds).To(BeNumerically(">=", 1))
		// 100 ticks fit in the second, and one may be waiting as it ends.
		Expect(s.Offered).To(BeNumerically("<=", 101), "no faster than the rate")
		Expect(s.Accepted).To(Equal(s.Sent))
		Expect(s.Due).To(Equal(int64(100)))
	})

	// No generator offers a thousand million a second: the ticker drops what
	// it is too late for. With no CPUs to read, the busy share stays 0 and
	// cannot be what marks the step.
	ginkgo.It("marks a step it could not pace as generator-bound", func() {
		c := testCeiling(ceilingBackend(0))
		c.client = clientCPU{}.read
		s, err := c.rateStep(context.Background(), 1e9, 10*time.Millisecond, 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Due).To(Equal(int64(1e7)))
		Expect(s.Offered).To(BeNumerically("<", s.Due/2))
		Expect(s.ClientBusy).To(BeZero())
		Expect(s.GeneratorBound).To(BeTrue())
	})

	// Three catalogs stay unqueryable while the step runs, so its lag grows
	// until it tops out, and the report says how many were still pending.
	ginkgo.It("counts the catalogs pending as a step ends", func() {
		var polls, pollsAfter atomic.Int64
		var stopped <-chan struct{}
		var mu sync.Mutex // guards stopped
		backend := ceilingBackend(0)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			defer ginkgo.GinkgoRecover()
			if req.URL.Path != "/pdb/query/v4/nodes" {
				backend.Config.Handler.ServeHTTP(w, req)
				return
			}
			polls.Add(1)
			mu.Lock()
			done := stopped
			mu.Unlock()
			// At most one of the lag watcher's polls arrives after the step
			// stopped offering; the next is the drain's, which sees all.
			select {
			case <-done:
				if pollsAfter.Add(1) > 1 {
					backend.Config.Handler.ServeHTTP(w, req)
					return
				}
			default:
			}
			all := httptest.NewRecorder()
			backend.Config.Handler.ServeHTTP(all, req)
			var rows []nodeRow
			Expect(json.Unmarshal(all.Body.Bytes(), &rows)).To(Succeed())
			rows = slices.DeleteFunc(rows, func(r nodeRow) bool {
				return slices.Contains([]string{certname(0), certname(1), certname(2)}, r.Certname)
			})
			b, err := json.Marshal(rows)
			Expect(err).NotTo(HaveOccurred())
			writeBody(w, string(b))
		}))
		ginkgo.DeferCleanup(srv.Close)
		c := testCeiling(srv)
		c.rateTicks = func(done <-chan struct{}) <-chan time.Time {
			mu.Lock()
			stopped = done
			mu.Unlock()
			ticks := make(chan time.Time)
			go func() {
				defer ginkgo.GinkgoRecover()
				defer close(ticks)
				for range 12 {
					ticks <- time.Now()
				}
				for h := range 12 {
					Eventually(c.r.applied[h].Load).ShouldNot(BeZero())
				}
				// Polls are a second or more apart: the lag passes the 10 s
				// below which growth is ignored.
				seen := polls.Load()
				Eventually(polls.Load).Should(BeNumerically(">=", seen+13))
			}()
			return ticks
		}
		s, err := c.rateStep(context.Background(), 10, testenv.Patience, 64)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.PendingEnd).To(Equal(3))
		Expect(s.Verdict).To(HavePrefix("visibility lag still growing"))
		Expect(s.Verdict).To(HaveSuffix("3 catalogs pending)"))
	})

	// A catalog that never becomes queryable was not sustained.
	ginkgo.It("tops out at a rate whose catalogs never become queryable", func() {
		var hidden atomic.Bool
		backend := ceilingBackend(0)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			defer ginkgo.GinkgoRecover()
			if hidden.Load() && req.URL.Path == "/pdb/query/v4/nodes" {
				writeBody(w, `[]`)
				return
			}
			backend.Config.Handler.ServeHTTP(w, req)
		}))
		ginkgo.DeferCleanup(srv.Close)
		c := testCeiling(srv)
		c.drainTimeout = 0 // the first poll after the step decides
		steps := 0
		c.rateTicks = func(<-chan struct{}) <-chan time.Time {
			steps++
			hidden.Store(steps == 2)
			ticks := make(chan time.Time, 1)
			ticks <- time.Now()
			close(ticks)
			return ticks
		}
		Expect(c.rate(context.Background(), []float64{5, 10, 20}, testenv.Patience, 4, testenv.Patience)).To(Succeed())
		Expect(c.rep.RateSteps).To(HaveLen(2), "no step after the top-out")
		Expect(c.rep.TopOut).To(HavePrefix("10/s: not drained after the step: "))
		Expect(c.rep.Sustained).To(Equal(5.0))
	})

	// The generator's CPUs are read as a step starts and as it ends.
	ginkgo.DescribeTable("marks a top-out as generator-bound from the CPUs' busy share",
		func(busy float64, bound bool) {
			var refusing atomic.Bool
			backend := ceilingBackend(0)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if refusing.Load() && req.URL.Query().Get("command") == "replace_catalog" {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				backend.Config.Handler.ServeHTTP(w, req)
			}))
			ginkgo.DeferCleanup(srv.Close)
			c := testCeiling(srv)
			reads := 0.0
			c.client = func() (float64, float64, error) {
				reads++
				return (reads - 1) * busy * 100, (reads - 1) * 100, nil
			}
			c.rateTicks = func(<-chan struct{}) <-chan time.Time {
				refusing.Store(true) // the fill is done
				ticks := make(chan time.Time, 1)
				ticks <- time.Now()
				close(ticks)
				return ticks
			}
			Expect(c.rate(context.Background(), []float64{5}, testenv.Patience, 4, testenv.Patience)).To(Succeed())
			Expect(c.rep.RateSteps).To(HaveLen(1))
			Expect(c.rep.RateSteps[0].ClientBusy).To(Equal(busy))
			Expect(c.rep.RateSteps[0].GeneratorBound).To(Equal(bound), "step")
			Expect(c.rep.GeneratorBound).To(Equal(bound), "report")
		},
		ginkgo.Entry("at 0.9", 0.9, true),
		ginkgo.Entry("below 0.9", 0.89, false),
	)

	ginkgo.It("gives up draining catalogs that never become queryable", func() {
		c := testCeiling(ceilingBackend(0))
		c.r.applied[0].Store(time.Now().UnixNano())
		_, err := c.drain(context.Background(), 0)
		Expect(err).To(MatchError(ContainSubstring("not drained within")))
	})
})

// A stop (the machine's guard, Ctrl-C) while a step drains is not the
// backend's doing: the report must not say it topped out.
var _ = ginkgo.Describe("rate ceiling stopped during a drain", func() {
	ginkgo.It("records no top-out", func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var mu sync.Mutex // guards stopped and pollsAfter
		var stopped <-chan struct{}
		pollsAfter := 0
		backend := ceilingBackend(0)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			mu.Lock()
			after := false
			if req.URL.Path == "/pdb/query/v4/nodes" {
				select {
				case <-stopped: // nil, so never, before the step
					after = true
					pollsAfter++
				default:
				}
			}
			// At most one of the lag watcher's polls arrives after the
			// step stopped offering, so the second is the drain's.
			if pollsAfter == 2 {
				cancel()
			}
			mu.Unlock()
			if after { // nothing becomes queryable: the drain goes on
				writeBody(w, `[]`)
				return
			}
			backend.Config.Handler.ServeHTTP(w, req)
		}))
		ginkgo.DeferCleanup(srv.Close)
		c := testCeiling(srv)
		c.rateTicks = func(done <-chan struct{}) <-chan time.Time {
			mu.Lock()
			stopped = done
			mu.Unlock()
			ticks := make(chan time.Time)
			go func() {
				defer ginkgo.GinkgoRecover()
				defer close(ticks)
				ticks <- time.Now()
				Eventually(c.r.applied[0].Load).ShouldNot(BeZero())
			}()
			return ticks
		}
		Expect(c.rate(ctx, []float64{5, 10}, testenv.Patience, 4, testenv.Patience)).To(MatchError(context.Canceled))
		Expect(c.rep.TopOut).To(BeEmpty())
		Expect(c.rep.RateSteps).To(BeEmpty())
		b, err := os.ReadFile(c.out)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(b)).NotTo(ContainSubstring("top_out"))
	})
})

var _ = ginkgo.Describe("size ceiling lag", func() {
	ginkgo.It("records the visibility lag of the paced phase", func() {
		var polls atomic.Int64
		c := testCeiling(pollCounter(&polls))
		c.r.pacedTicks = offerUntilPolled(10, &polls)
		Expect(c.size(context.Background(), []int{20}, testenv.Patience, 1000, testenv.Patience)).To(Succeed())
		Expect(c.rep.SizeSteps).To(HaveLen(1))
		Expect(c.rep.SizeSteps[0].Lag).NotTo(BeEmpty())
		Expect(c.rep.SizeSteps[0].Gate).To(BeEmpty())
	})
})
