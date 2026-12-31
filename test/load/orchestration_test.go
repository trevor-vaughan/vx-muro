package main

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

// estateBackend answers exactly the requests the run and compare phases send,
// every accepted catalog at once queryable and a deactivated node at once
// gone; anything else is a 404, recorded in unknown.
type estateBackend struct {
	*httptest.Server

	mu      sync.Mutex
	visible map[string]string // certname -> catalog timestamp
	gone    map[string]bool
	// counts are the requests answered, by kind.
	counts  map[string]int
	unknown []string
	// deactivateStatus, when not 0, refuses deactivate_node with it.
	deactivateStatus int
	// onFacts, when set, is called for each facts lookup of a host.
	onFacts func()
}

func newEstateBackend() *estateBackend {
	b := &estateBackend{visible: map[string]string{}, gone: map[string]bool{}, counts: map[string]int{}}
	mux := http.NewServeMux()
	// answer counts a request of kind and writes body.
	answer := func(w http.ResponseWriter, kind, body string) {
		b.counts[kind]++
		writeBody(w, body)
	}
	refuse := func(w http.ResponseWriter, req *http.Request) {
		b.unknown = append(b.unknown, req.Method+" "+req.URL.String())
		w.WriteHeader(http.StatusNotFound)
	}
	handle := func(pattern string, f http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, req *http.Request) {
			defer ginkgo.GinkgoRecover()
			b.mu.Lock()
			defer b.mu.Unlock()
			f(w, req)
		})
	}
	handle("/", refuse)
	handle("POST /pdb/cmd/v1", func(w http.ResponseWriter, req *http.Request) {
		command, name := req.URL.Query().Get("command"), req.URL.Query().Get("certname")
		switch command {
		case "replace_facts":
		case "replace_catalog":
			b.visible[name] = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
		case "deactivate_node":
			if b.deactivateStatus != 0 {
				w.WriteHeader(b.deactivateStatus)
				return
			}
			b.gone[name] = true
		default:
			refuse(w, req)
			return
		}
		answer(w, command, `{"uuid":"x"}`)
	})
	handle("GET /pdb/query/v4/nodes", func(w http.ResponseWriter, _ *http.Request) {
		rows := []string{}
		for name, ts := range b.visible {
			rows = append(rows, `{"certname":"`+name+`","catalog_timestamp":"`+ts+`","facts_timestamp":"`+ts+`"}`)
		}
		answer(w, "nodes", "["+strings.Join(rows, ",")+"]")
	})
	// Every collection gets as many rows as the separate prober's 50-row group.
	collected := make([]string, groupSize*nagiosPerHost)
	for i := range collected {
		collected[i] = `{"type":"Nagios_host","title":"` + itoa(i) + `","parameters":{},"tags":[]}`
	}
	handle("GET /pdb/query/v4/resources", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, "collection", "["+strings.Join(collected, ",")+"]")
	})
	handle("GET /pdb/query/v4/nodes/{name}/facts", func(w http.ResponseWriter, req *http.Request) {
		name := req.PathValue("name")
		if name == "ready.load.example" || b.gone[name] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if b.onFacts != nil {
			b.onFacts()
		}
		answer(w, "facts", `[{"certname":"x","name":"kernel","value":"Linux"}]`)
	})
	handle("GET /v1/hosts/{name}/resources", func(w http.ResponseWriter, _ *http.Request) { answer(w, "host_resources", `{}`) })
	handle("GET /v1/hosts/{name}/resources/{ref}", func(w http.ResponseWriter, _ *http.Request) { answer(w, "resource", `{}`) })
	handle("GET /v1/hosts/{name}/resources/{ref}/dependents", func(w http.ResponseWriter, _ *http.Request) { answer(w, "dependents", `{}`) })
	handle("GET /v1/resources", func(w http.ResponseWriter, _ *http.Request) { answer(w, "class_hosts", `{}`) })
	handle("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, "metrics", "vx_muro_resources 1\nvx_muro_write_timeouts_total 0\nvx_muro_purge_failures_total 0\n")
	})
	b.Server = httptest.NewServer(mux)
	ginkgo.DeferCleanup(b.Close)
	return b
}

// count is how many requests of kind were answered.
func (b *estateBackend) count(kind string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.counts[kind]
}

func (b *estateBackend) unknownRequests() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.unknown)
}

// runner is a runner of a 20-host regular estate against b.
func (b *estateBackend) runner(o options) *runner {
	o.mode = "llm"
	m, err := newModel(20, smallResources, profileRegular)
	Expect(err).NotTo(HaveOccurred())
	r := testRunner(b.Server, m, o)
	r.c.reader = b.Client()
	return r
}

var _ = ginkgo.Describe("compare", func() {
	var (
		b       *estateBackend
		r       *runner
		quiet   = noiseLimits{maxCores: 1e9, maxSwapMBs: 1e9}
		compare = func(ctx context.Context, limits noiseLimits) (*CompareReport, error) {
			offerCompiles(r, 10)
			return r.compare(ctx, "vx-muro", []int{os.Getpid()}, 500*time.Millisecond, testenv.Patience, limits)
		}
	)
	ginkgo.BeforeEach(func() {
		b = newEstateBackend()
		r = b.runner(options{concurrency: 4, runInterval: time.Second, changePct: 100, duration: testenv.Patience, factsProbe: true})
	})

	ginkgo.It("runs every phase, the paced one with small changes", func() {
		rep, err := compare(context.Background(), quiet)
		Expect(err).NotTo(HaveOccurred())
		for name, p := range map[string]IngestReport{"fill": rep.Fill, "settle": rep.Settle, "full change": rep.FullChange} {
			Expect(p.Compiles).To(BeEquivalentTo(20), name)
			Expect(p.Expected).To(Equal(20), name)
		}
		Expect(rep.Fill.ChangedCatalogs).To(BeZero())
		Expect(rep.Settle.ChangedCatalogs).To(BeZero())
		Expect(rep.FullChange.ChangedCatalogs).To(BeEquivalentTo(20))
		Expect(rep.IdleFacts.N).To(BeNumerically(">", 0))
		Expect(rep.Paced.Compiles).To(BeEquivalentTo(10))
		Expect(rep.Paced.ChangedCatalogs).To(BeEquivalentTo(10))
		Expect(rep.PacedBackendCPU).To(BeNumerically(">", 0), "this process's CPU over the paced phase")
		Expect(rep.Footprint.PSSBytes).To(BeNumerically(">", 0))
		var touches, gens int64
		for h := range r.m.hosts {
			touches += r.touches[h].Load()
			gens += r.gens[h].Load()
		}
		Expect(touches).To(Equal(int64(10)), "small changes: the paced phase's alone")
		Expect(gens).To(Equal(int64(20)), "new generations: the full change's alone")
		Expect(rep.Noise).To(HaveLen(5))
		for _, phase := range []string{"fill", "settle", "idle", "paced", "full_change"} {
			Expect(rep.Noise).To(HaveKey(phase))
		}
		Expect(rep.Contaminated).To(BeEmpty())
		Expect(rep.Config).To(HaveKeyWithValue("paced_seconds", testenv.Patience.Seconds()))
		Expect(rep.Config).To(HaveKeyWithValue("hosts", r.o.hosts))
		// load run's phases, which compare does not have.
		for _, key := range []string{"steady_seconds", "step_seconds", "mixed_writers", "mixed_readers", "purge_pct", "node_ttl_seconds"} {
			Expect(rep.Config).NotTo(HaveKey(key))
		}
		Expect(rep.RequestErrors).To(BeZero(), "%v", rep.RequestErrorSample)
		Expect(b.unknownRequests()).To(BeEmpty())
	})

	ginkgo.It("marks the phases over the noise limits", func() {
		rep, err := compare(context.Background(), noiseLimits{maxCores: -1, maxSwapMBs: 1e9})
		Expect(err).NotTo(HaveOccurred())
		for _, phase := range []string{"fill", "settle", "idle", "paced", "full_change"} {
			Expect(rep.Contaminated).To(ContainSubstring(phase + ": "))
		}
	})

	ginkgo.It("returns what was measured when a phase fails", func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		b.onFacts = cancel // the idle phase's first lookup
		rep, err := compare(ctx, quiet)
		Expect(err).To(MatchError(context.Canceled))
		Expect(rep.Fill.Compiles).To(BeEquivalentTo(20))
		Expect(rep.Settle.Compiles).To(BeEquivalentTo(20))
		Expect(rep.Paced.Compiles).To(BeZero())
		Expect(rep.FullChange.Compiles).To(BeZero())
	})
})

var _ = ginkgo.Describe("load run phases", func() {
	ginkgo.DescribeTable("steady compiles at the change rate",
		func(changePct float64) {
			b := newEstateBackend()
			r := b.runner(options{changePct: changePct})
			Eventually(func(g Gomega) {
				before := b.count("replace_catalog")
				p, err := r.steady(context.Background(), 2, 200*time.Millisecond)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(p.Compiles).To(BeNumerically(">", 0))
				// A compile the phase's end cut off may have reached the
				// backend: at most one a worker.
				g.Expect(int64(b.count("replace_catalog") - before)).To(And(
					BeNumerically(">=", p.Compiles), BeNumerically("<=", p.Compiles+2)))
				g.Expect(p.ChangedCatalogs).To(Equal(int64(float64(p.Compiles) * changePct / 100)))
			}).Should(Succeed())
			Expect(r.errs).To(BeZero(), "%v", r.sample)
			Expect(b.unknownRequests()).To(BeEmpty())
		},
		ginkgo.Entry("every catalog", 100.0),
		ginkgo.Entry("none", 0.0),
	)

	ginkgo.It("mixed steps through the reader counts, reading each kind", func() {
		b := newEstateBackend()
		r := b.runner(options{writers: 2, readers: []int{0, 1}, step: 500 * time.Millisecond})
		kinds := []string{"facts", "host_resources", "resource", "dependents", "class_hosts"}
		Eventually(func(g Gomega) {
			before := map[string]int{}
			for _, k := range kinds {
				before[k] = b.count(k)
			}
			steps, err := r.mixed(context.Background())
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(steps).To(HaveLen(2))
			for i, s := range steps {
				g.Expect(s.Readers).To(Equal(i))
				g.Expect(s.Compiles).To(BeNumerically(">", 0))
			}
			none, one := steps[0].Reads, steps[1].Reads
			for i, got := range []Summary{one.Facts, one.HostResource, one.Resource, one.Dependents, one.ClassHosts} {
				g.Expect(got.N).To(BeNumerically(">", 0), kinds[i])
				// The one reader's last read may have been cut off.
				answered := b.count(kinds[i]) - before[kinds[i]]
				g.Expect(answered).To(And(BeNumerically(">=", got.N), BeNumerically("<=", got.N+1)), kinds[i])
			}
			g.Expect([]int{none.Facts.N, none.HostResource.N, none.Resource.N, none.Dependents.N, none.ClassHosts.N}).To(HaveEach(0))
		}).Should(Succeed())
		Expect(r.errs).To(BeZero(), "%v", r.sample)
		Expect(b.unknownRequests()).To(BeEmpty())
	})

	ginkgo.It("records the settings of its own phases", func() {
		o := options{duration: time.Minute, step: 500 * time.Millisecond, writers: 3, readers: []int{1, 8}, purgePct: 10, nodeTTL: time.Hour}
		got := reportConfig(o, mustModel(20))
		for key, want := range map[string]any{"steady_seconds": 60.0, "step_seconds": 0.5, "mixed_writers": 3,
			"mixed_readers": []int{1, 8}, "purge_pct": 10.0, "node_ttl_seconds": 3600.0} {
			Expect(got).To(HaveKeyWithValue(key, want))
		}
	})

	ginkgo.It("run without -purge runs every phase and judges it", func() {
		b := newEstateBackend()
		// The separate prober is a process of its own: it needs TLS files to
		// load, though this backend speaks plain HTTP.
		dir := ginkgo.GinkgoT().TempDir()
		Expect(writeSetup(dir, 0)).To(Succeed())
		Expect(os.Mkdir(filepath.Join(dir, "data"), 0o700)).To(Succeed())
		o := options{dir: dir, url: b.URL, mode: "llm", metricsURL: b.URL + "/metrics", hosts: 20, resources: smallResources,
			concurrency: 2, writers: 1, readers: []int{1}, changePct: 100, runInterval: 2 * time.Second,
			duration: time.Second, step: 500 * time.Millisecond}
		o.tlsDefaults()
		m, err := newModel(o.hosts, o.resources, profileAllCollect)
		Expect(err).NotTo(HaveOccurred())
		r := testRunner(b.Server, m, o)
		r.c.reader = b.Client()
		r.idleProbe = time.Second

		rep, err := r.run(context.Background())
		Expect(err).NotTo(HaveOccurred())
		for name, p := range map[string]PhaseReport{"populate": rep.Populate, "settle": rep.Settle, "paced": rep.Paced,
			"steady": rep.Steady, "full change": rep.FullChange} {
			Expect(p.Compiles).To(BeNumerically(">", 0), name)
		}
		Expect(rep.FullChange.ChangedCatalogs).To(BeEquivalentTo(20))
		Expect(rep.IdleProbe.N).To(BeNumerically(">", 0))
		Expect(rep.Mixed).To(HaveLen(1))
		Expect(rep.Purge).To(BeNil())
		Expect(rep.Config).To(HaveKeyWithValue("steady_seconds", 1.0))
		Expect(slices.Collect(maps.Keys(rep.Noise))).To(ConsistOf("populate", "settle", "idle", "paced", "steady", "full-change", "mixed"))
		var judged []string
		for _, t := range rep.Targets {
			if t.Pass != nil {
				judged = append(judged, t.Name)
			}
		}
		Expect(judged).To(ConsistOf(
			"collection p99, 50-row result, writes running at the estate's rate (separate process)",
			"sustained ingest, 100% of catalogs changing per run interval",
			"full-estate change absorbed within one run interval"))
		Expect(r.errs).To(BeZero(), "%v", r.sample)
		Expect(b.unknownRequests()).To(BeEmpty())
	})

	// run with -purge: populate, settle, then the purge phase and no other.
	purgeRun := func(b *estateBackend, setUp bool) (*runner, *Report, error) {
		dir := ginkgo.GinkgoT().TempDir()
		Expect(os.Mkdir(filepath.Join(dir, "data"), 0o700)).To(Succeed())
		if setUp {
			Expect(writeSetup(dir, time.Second)).To(Succeed())
			// The phase waits write_timeout after the last host is gone.
			f, err := os.OpenFile(filepath.Join(dir, "vx-muro.yaml"), os.O_APPEND|os.O_WRONLY, 0)
			Expect(err).NotTo(HaveOccurred())
			_, err = f.WriteString("write_timeout: 10ms\n")
			Expect(err).NotTo(HaveOccurred())
			Expect(f.Close()).To(Succeed())
		}
		r := b.runner(options{dir: dir, concurrency: 2, purgePct: 10, nodeTTL: time.Second, metricsURL: b.URL + "/metrics"})
		rep, err := r.run(context.Background())
		return r, rep, err
	}

	ginkgo.It("run -purge measures the purge after populate and settle", func() {
		b := newEstateBackend()
		r, rep, err := purgeRun(b, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(rep.Populate.Compiles).To(BeEquivalentTo(20))
		Expect(rep.Settle.Compiles).To(BeEquivalentTo(20))
		Expect(rep.Purge).NotTo(BeNil())
		Expect(rep.Purge.Deactivated).To(Equal(2))
		Expect(rep.Purge.KeepAlive.N).To(BeNumerically(">", 0))
		Expect(rep.Paced.Compiles + rep.Steady.Compiles + rep.FullChange.Compiles).To(BeZero())
		Expect(rep.Mixed).To(BeEmpty())
		Expect(r.errs).To(BeZero(), "%v", r.sample)
		Expect(b.unknownRequests()).To(BeEmpty())
	})

	ginkgo.DescribeTable("run -purge keeps what was measured when the purge cannot run",
		func(setUp bool, deactivateStatus int, says string) {
			b := newEstateBackend()
			b.deactivateStatus = deactivateStatus
			_, rep, err := purgeRun(b, setUp)
			Expect(err).To(MatchError(ContainSubstring(says)))
			Expect(rep).NotTo(BeNil())
			Expect(rep.Populate.Compiles).To(BeEquivalentTo(20))
			Expect(rep.Settle.Compiles).To(BeEquivalentTo(20))
			Expect(rep.Purge).To(BeNil())
		},
		ginkgo.Entry("no server config", false, 0, "purge: reading the server's config"),
		ginkgo.Entry("a refused deactivation", true, http.StatusInternalServerError, "purge: deactivate"),
	)
})
