package main

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

// nodesBody is a nodes response with hosts 0..n-1 of m visible at ts.
func nodesBody(n int, ts time.Time) string {
	rows := make([]string, n)
	stamp := ts.UTC().Format("2006-01-02T15:04:05.000Z")
	for h := range n {
		rows[h] = `{"certname":"` + certname(h) + `","catalog_timestamp":"` + stamp + `","facts_timestamp":"` + stamp + `"}`
	}
	return "[" + strings.Join(rows, ",") + "]"
}

// writeBody writes s to w; the handler goroutine reports a failed write.
func writeBody(w http.ResponseWriter, s string) {
	_, err := io.WriteString(w, s)
	Expect(err).NotTo(HaveOccurred(), "write")
}

// slowBackend answers the generator's requests like a backend that takes
// delay over each catalog and facts lookup, counting the catalogs it
// finished answering.
func slowBackend(delay time.Duration, catalogs *atomic.Int64) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer ginkgo.GinkgoRecover()
		switch {
		case req.Method == http.MethodPost && req.URL.Query().Get("command") == "replace_catalog":
			time.Sleep(delay)
			writeBody(w, `{"uuid":"x"}`)
			catalogs.Add(1)
		case req.Method == http.MethodPost:
			writeBody(w, `{"uuid":"x"}`)
		case strings.HasSuffix(req.URL.Path, "/facts"):
			time.Sleep(delay)
			writeBody(w, `[{"certname":"x","name":"kernel","value":"Linux"}]`)
		default:
			writeBody(w, `[]`)
		}
	}))
	ginkgo.DeferCleanup(srv.Close)
	return srv
}

func testRunner(srv *httptest.Server, m *model, o options) *runner {
	r := &runner{o: o, m: m, c: &client{base: srv.URL, compiler: srv.Client()},
		gens: make([]atomic.Int64, m.hosts), touches: make([]atomic.Int64, m.hosts), applied: make([]atomic.Int64, m.hosts)}
	r.smp = newSampler(ginkgo.GinkgoT().TempDir(), 0, "", r.readersInFlight.Load)
	return r
}

// offerCompiles makes r's paced phase offer n compiles and then end,
// whatever duration it is given.
func offerCompiles(r *runner, n int) {
	ticks := make(chan time.Time)
	r.pacedTicks = ticks
	go func() {
		defer ginkgo.GinkgoRecover()
		for range n {
			ticks <- time.Now()
		}
		close(ticks)
	}()
}

// allHosts is the want mask with every host of m expected.
func allHosts(m *model) []bool {
	want := make([]bool, m.hosts)
	for h := range want {
		want[h] = true
	}
	return want
}

func mustModel(hosts int) *model {
	m, err := newModel(hosts, 1500, profileRegular)
	Expect(err).NotTo(HaveOccurred())
	return m
}

var _ = ginkgo.Describe("visibleHosts", func() {
	since := time.Date(2026, 12, 17, 1, 0, 0, 500_400_000, time.UTC)
	var (
		m    *model
		want []bool
	)

	ginkgo.BeforeEach(func() {
		m = mustModel(20)
		want = make([]bool, m.hosts)
		for _, h := range []int{0, 1, 2, 3, 4} {
			want[h] = true
		}
	})

	ginkgo.It("counts the expected hosts whose catalog and facts are both visible", func() {
		body := `[
	 {"certname":"host00000.load.example","catalog_timestamp":"2026-12-17T01:00:00.500Z","facts_timestamp":"2026-12-17T01:00:00.501Z"},
	 {"certname":"host00001.load.example","catalog_timestamp":"2026-12-17T01:00:00.499Z","facts_timestamp":"2026-12-17T01:00:01.000Z"},
	 {"certname":"host00002.load.example","catalog_timestamp":"2026-12-17T01:00:02.000Z","facts_timestamp":null},
	 {"certname":"host00003.load.example","catalog_timestamp":null,"facts_timestamp":"2026-12-17T01:00:02.000Z"},
	 {"certname":"host00004.load.example","catalog_timestamp":"2026-12-17T01:00:03.000Z","facts_timestamp":"2026-12-17T01:00:03.000Z","catalog_environment":"production"},
	 {"certname":"host00005.load.example","catalog_timestamp":"2026-12-17T01:00:03.000Z","facts_timestamp":"2026-12-17T01:00:03.000Z"},
	 {"certname":"other.example","catalog_timestamp":"2026-12-17T01:00:03.000Z","facts_timestamp":"2026-12-17T01:00:03.000Z"}
	]`
		// host 0: timestamps at since to the millisecond (the wire's precision)
		// count; host 1: catalog before since; 2, 3: one of the two missing;
		// 4: visible; 5: visible but not expected; other.example: not ours.
		got, err := visibleHosts(m, []byte(body), since, want)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(2), "visible hosts (want hosts 0 and 4)")
	})

	ginkgo.It("refuses a malformed timestamp", func() {
		_, err := visibleHosts(m, []byte(`[{"certname":"host00000.load.example","catalog_timestamp":"yesterday","facts_timestamp":"2026-12-17T01:00:03.000Z"}]`), since, want)
		Expect(err).To(HaveOccurred(), "a malformed timestamp gave no error")
	})

	ginkgo.It("refuses a non-array body", func() {
		_, err := visibleHosts(m, []byte(`{"error":"x"}`), since, want)
		Expect(err).To(HaveOccurred(), "a non-array body gave no error")
	})
})

var _ = ginkgo.Describe("awaitVisible", func() {
	ginkgo.It("retries failed polls", func() {
		m := mustModel(20)
		start := time.Now()
		var polls atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			defer ginkgo.GinkgoRecover()
			switch polls.Add(1) {
			case 1: // a busy backend
				http.Error(w, "busy", http.StatusServiceUnavailable)
			case 2: // a truncated answer
				writeBody(w, `[{"certname":`)
			case 3:
				writeBody(w, nodesBody(10, start.Add(time.Second)))
			default:
				writeBody(w, nodesBody(20, start.Add(time.Second)))
			}
		}))
		ginkgo.DeferCleanup(srv.Close)
		r := &runner{o: options{mode: "llm"}, m: m, c: &client{base: srv.URL, compiler: srv.Client()}}
		smp := &treeSampler{roots: []int{os.Getpid()}}
		v, err := r.awaitVisible(context.Background(), smp, "fill", start, allHosts(m), m.hosts, time.Minute, time.Millisecond)
		Expect(err).NotTo(HaveOccurred())
		Expect(v.pollErrors).To(Equal(2), "poll errors")
		Expect(v.at.IsZero()).To(BeFalse(), "visible at %v", v.at)
		Expect(v.at99.IsZero()).To(BeFalse(), "99%% at %v", v.at99)
		Expect(v.at99.After(v.at)).To(BeFalse(), "99%% at %v after 100%% at %v", v.at99, v.at)
		Expect(polls.Load()).To(BeEquivalentTo(4), "polls")
	})

	// A backend that never answers fails once the timeout passes, with the
	// last poll error in the message.
	ginkgo.It("fails a backend that never answers, naming the last poll error", func() {
		m := mustModel(20)
		down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			http.Error(w, "still busy", http.StatusServiceUnavailable)
		}))
		ginkgo.DeferCleanup(down.Close)
		r := &runner{o: options{mode: "llm"}, m: m, c: &client{base: down.URL, compiler: down.Client()}}
		smp := &treeSampler{roots: []int{os.Getpid()}}
		_, err := r.awaitVisible(context.Background(), smp, "fill", time.Now(), allHosts(m), m.hosts, 50*time.Millisecond, time.Millisecond)
		Expect(err).To(MatchError(ContainSubstring("still busy")), "want a timeout error naming the last poll error")
	})

	// 99% is reached before 100% when a few hosts lag (OpenVoxDB's delayed
	// retries), and the CPU figure is taken then.
	ginkgo.It("reaches 99% before all hosts when a few lag", func() {
		m := mustModel(200)
		start := time.Now()
		var polls atomic.Int64
		var third, fourth time.Time // when those polls came
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			defer ginkgo.GinkgoRecover()
			n := polls.Add(1)
			switch n {
			case 3:
				third = time.Now()
			case 4:
				fourth = time.Now()
			}
			switch n {
			case 1:
				writeBody(w, nodesBody(197, start.Add(time.Second)))
			case 2, 3:
				writeBody(w, nodesBody(198, start.Add(time.Second)))
			default:
				writeBody(w, nodesBody(200, start.Add(time.Second)))
			}
		}))
		ginkgo.DeferCleanup(srv.Close)
		r := &runner{o: options{mode: "llm"}, m: m, c: &client{base: srv.URL, compiler: srv.Client()}}
		v, err := r.awaitVisible(context.Background(), &treeSampler{roots: []int{os.Getpid()}}, "fill", start, allHosts(m), m.hosts, time.Minute, 20*time.Millisecond)
		Expect(err).NotTo(HaveOccurred())
		Expect(v.at99.Before(v.at)).To(BeTrue(), "99%% at %v, 100%% at %v", v.at99, v.at)
		Expect(v.at99).To(BeTemporally("<", third), "99%% not taken at the second poll")
		Expect(v.at).To(BeTemporally(">", fourth), "100%% not taken at the fourth poll")
		Expect(v.cpu99).To(BeNumerically(">", 0), "CPU at 99%%: want this process's CPU so far")
	})
})

var _ = ginkgo.Describe("probeLoop", func() {
	// A probe under way when its phase ends finishes and is counted: cutting it
	// off made OpenVoxDB terminate the query's PostgreSQL connection and fail an
	// unrelated later query.
	ginkgo.It("finishes the probe under way", func() {
		m := mustModel(20)
		var n atomic.Int64
		r := testRunner(slowBackend(200*time.Millisecond, &n), m, options{mode: "llm"})
		until, cancel := context.WithCancel(context.Background())
		defer cancel()
		var l latencies
		r.probeLoop(context.Background(), until, 0, 1, func(ctx context.Context, h int) (time.Duration, error) {
			cancel() // the phase ends with this probe under way
			return r.probeFacts(ctx, h)
		}, &l)
		got := l.summary(time.Second)
		Expect(got.N).To(BeEquivalentTo(1), "probes %+v, want the one under way as the phase ended", got)
		Expect(got.Max).To(BeNumerically(">=", 200), "probes %+v, want one taking >= 200 ms", got)
		Expect(r.errs).To(BeZero(), "request errors: %v", r.sample)
	})
})

var _ = ginkgo.Describe("paced", func() {
	// The paced phase's end stops new compiles but lets those under way finish:
	// every catalog the backend finished answering is counted, none is cut off.
	ginkgo.It("finishes the compiles under way", func() {
		m := mustModel(20)
		var catalogs atomic.Int64
		o := options{mode: "llm", concurrency: 16, runInterval: 200 * time.Millisecond}
		r := testRunner(slowBackend(300*time.Millisecond, &catalogs), m, o)
		offerCompiles(r, 10)
		p, err := r.paced(context.Background(), testenv.Patience)
		Expect(err).NotTo(HaveOccurred())
		Expect(p.Compiles).To(BeNumerically(">", 0), "compiles counted")
		Expect(p.Compiles).To(BeEquivalentTo(catalogs.Load()), "compiles counted vs catalogs answered by the backend")
		Expect(r.errs).To(BeZero(), "request errors: %v", r.sample)
	})

	// The paced phase with small changes: every changed compile moves the
	// host's touch, not its generation, and the accepted changed catalogs are
	// counted.
	ginkgo.It("counts small changes as touches, not generations", func() {
		m := mustModel(20)
		var catalogs atomic.Int64
		o := options{mode: "llm", concurrency: 16, runInterval: 200 * time.Millisecond, changePct: 100, smallChange: true}
		r := testRunner(slowBackend(0, &catalogs), m, o)
		offerCompiles(r, 15)
		p, err := r.paced(context.Background(), testenv.Patience)
		Expect(err).NotTo(HaveOccurred())
		Expect(p.Compiles).To(BeNumerically(">", 0), "compiles")
		Expect(p.ChangedCatalogs).To(Equal(p.Compiles), "changed catalogs; want all changed")
		var touched int64
		for h := range m.hosts {
			Expect(r.gens[h].Load()).To(BeZero(), "host %d generation; a small change keeps the generation", h)
			touched += r.touches[h].Load()
		}
		Expect(touched).To(Equal(p.Compiles), "touches")
	})

	// The paced phase's changed compiles are chosen by their place in the
	// order compiles are offered, so the share is the one asked for and the
	// same for every backend and repeat.
	ginkgo.DescribeTable("inShare picks exactly the percentage asked for",
		func(pct float64, of, want int) {
			picked := 0
			for i := range of {
				if inShare(i, pct) {
					picked++
				}
			}
			Expect(picked).To(Equal(want))
		},
		ginkgo.Entry("0%", 0.0, 100, 0),
		ginkgo.Entry("1%", 1.0, 1000, 10),
		ginkgo.Entry("10%", 10.0, 100, 10),
		ginkgo.Entry("25%", 25.0, 100, 25),
		ginkgo.Entry("40%", 40.0, 100, 40),
		ginkgo.Entry("70%", 70.0, 100, 70),
		ginkgo.Entry("100%", 100.0, 100, 100),
		ginkgo.Entry("a percentage too small for any compile", math.SmallestNonzeroFloat64, 1000, 0),
	)

	ginkgo.It("picks every 10th compile at 10%", func() {
		var picked []int
		for i := range 40 {
			if inShare(i, 10) {
				picked = append(picked, i+1)
			}
		}
		Expect(picked).To(Equal([]int{10, 20, 30, 40}))
	})

	ginkgo.It("changes the share asked for of the compiles it offers", func() {
		var catalogs atomic.Int64
		o := options{mode: "llm", concurrency: 16, runInterval: time.Second, changePct: 70, smallChange: true}
		r := testRunner(slowBackend(0, &catalogs), mustModel(40), o)
		offerCompiles(r, 20)
		p, err := r.paced(context.Background(), testenv.Patience)
		Expect(err).NotTo(HaveOccurred())
		Expect(p.ChangedCatalogs).To(BeEquivalentTo(14))
	})

	ginkgo.It("changes exactly one compile in every nth", func() {
		m := mustModel(40)
		var catalogs atomic.Int64
		o := options{mode: "llm", concurrency: 16, runInterval: 480 * time.Millisecond, changePct: 10, smallChange: true}
		r := testRunner(slowBackend(0, &catalogs), m, o)
		// The test drives the pacer: 37 ticks, fewer than the 40 hosts so no host
		// compiles twice, then the phase ends.
		const offered = 37
		offerCompiles(r, offered)
		p, err := r.paced(context.Background(), testenv.Patience)
		Expect(err).NotTo(HaveOccurred())
		Expect(p.Compiles).To(BeEquivalentTo(offered), "compiles")
		Expect(p.ChangedCatalogs).To(BeEquivalentTo(offered/10), "changed catalogs; want every 10th")
		// The 10th, 20th, ... compiles are hosts 9, 19, ...: their touches moved.
		for h := range m.hosts {
			want := int64(0)
			if h%10 == 9 && int64(h) < p.Compiles {
				want = 1
			}
			Expect(r.touches[h].Load()).To(Equal(want), "host %d small changes", h)
		}
	})
})
