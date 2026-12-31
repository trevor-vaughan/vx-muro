package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/voxpupuli/vx-muro/internal/collect"
	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/graphapi"
	vxmetrics "github.com/voxpupuli/vx-muro/internal/metrics"
	"github.com/voxpupuli/vx-muro/internal/pdbapi"
	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/testenv"
)

// smallResources is the smallest catalog the model builds, for specs of what
// the generator does rather than of its size.
const smallResources = ownResources + 2*classesPerHost

// The fake backends of the other specs accept any command body, so this one
// holds the generator to the wire format: it compiles against vx-muro's own
// /pdb handler, which refuses a version, document or certname it would refuse
// in production.
var _ = ginkgo.Describe("the generator against vx-muro's /pdb handler", func() {
	ginkgo.DescribeTable("has every command accepted",
		func(profile string) {
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			st, err := store.Open(ginkgo.GinkgoT().TempDir(), 4, log)
			Expect(err).NotTo(HaveOccurred())
			ginkgo.DeferCleanup(func() { Expect(st.Close()).To(Succeed()) })
			handler, _, err := pdbapi.New(st, collect.NewIndex(), collect.NewStaging(time.Hour, time.Now),
				config.Config{WriteTimeout: testenv.Patience, MaxRequestBytes: 32 << 20},
				vxmetrics.New(prometheus.NewRegistry()), log)
			Expect(err).NotTo(HaveOccurred())
			srv := httptest.NewServer(handler)
			ginkgo.DeferCleanup(srv.Close)
			m, err := newModel(20, smallResources, profile)
			Expect(err).NotTo(HaveOccurred())
			r := testRunner(srv, m, options{mode: "llm"})

			// The second compiles carry what the first ones exported; the
			// third submit small changes.
			var collected compileStats
			for round := range 3 {
				stats := &compileStats{}
				if round == 1 {
					stats = &collected
				}
				r.o.smallChange = round == 2
				for h := range m.hosts {
					r.compile(context.Background(), h, round > 0, stats)
				}
				Expect(r.sample).To(BeEmpty(), "round %d", round)
				Expect(stats.done.Load()).To(BeEquivalentTo(m.hosts), "catalogs accepted in round %d", round)
			}
			rows := collected.groupRows.Load() + collected.allRows.Load()
			if m.exports() {
				Expect(rows).To(BeNumerically(">", 0), "collected resources in catalogs")
			} else {
				Expect(rows).To(BeZero())
			}
		},
		ginkgo.Entry("profile a", profileAllCollect),
		ginkgo.Entry("profile b", profileTypical),
		ginkgo.Entry("profile c", profileRegular),
	)

	// The whole purge phase, with the store's own purge standing in for the
	// server's lifecycle sweep: a deactivation the handler refused fails it,
	// and one it accepted but could not apply leaves the host, and times out.
	ginkgo.It("has its deactivations accepted and applied", func() {
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		st, err := store.Open(ginkgo.GinkgoT().TempDir(), 4, log)
		Expect(err).NotTo(HaveOccurred())
		ginkgo.DeferCleanup(func() { Expect(st.Close()).To(Succeed()) })
		reg := prometheus.NewRegistry()
		handler, _, err := pdbapi.New(st, collect.NewIndex(), collect.NewStaging(time.Hour, time.Now),
			config.Config{WriteTimeout: testenv.Patience, MaxRequestBytes: 32 << 20},
			vxmetrics.New(reg), log)
		Expect(err).NotTo(HaveOccurred())
		srv := httptest.NewServer(handler)
		ginkgo.DeferCleanup(srv.Close)
		metrics := httptest.NewServer(promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
		ginkgo.DeferCleanup(metrics.Close)

		m, err := newModel(20, smallResources, profileRegular)
		Expect(err).NotTo(HaveOccurred())
		r := testRunner(srv, m, options{mode: "llm", metricsURL: metrics.URL, purgePct: 20, concurrency: 1})
		for h := range m.hosts {
			r.compile(context.Background(), h, false, &compileStats{})
		}
		Expect(r.sample).To(BeEmpty())

		ctx, cancel := context.WithTimeout(context.Background(), testenv.Patience)
		var sweep sync.WaitGroup
		sweep.Go(func() {
			defer ginkgo.GinkgoRecover()
			for ctx.Err() == nil {
				err := st.Purge(ctx, testenv.Patience, time.Now(), 0, nil)
				if ctx.Err() == nil {
					Expect(err).NotTo(HaveOccurred())
				}
				select {
				case <-ctx.Done():
				case <-time.After(20 * time.Millisecond):
				}
			}
		})
		// Before the store closes.
		defer sweep.Wait()
		defer cancel()

		rep, err := r.purge(ctx, testenv.Patience/2, 0, func() float64 { return 0 })
		Expect(err).NotTo(HaveOccurred())
		Expect(rep.Deactivated).To(Equal(4))
		Expect(r.sample).To(BeEmpty(), "keepalives")
	})
})

// The fake backends answer the server figures and /v1 as the generator
// expects; vx-muro's own metrics and /v1 handler hold it to theirs.
var _ = ginkgo.Describe("the generator against vx-muro's metrics and /v1", func() {
	var (
		r   *runner
		m   *model
		url string
	)

	ginkgo.BeforeEach(func() {
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		st, err := store.Open(ginkgo.GinkgoT().TempDir(), 4, log)
		Expect(err).NotTo(HaveOccurred())
		ginkgo.DeferCleanup(func() { Expect(st.Close()).To(Succeed()) })
		reg := prometheus.NewRegistry()
		idx := collect.NewIndex()
		cfg := config.Config{WriteTimeout: testenv.Patience, MaxRequestBytes: 32 << 20, MaxPageSize: 1000, MaxWalkDepth: 10}
		pdb, _, err := pdbapi.New(st, idx, collect.NewStaging(time.Hour, time.Now), cfg, vxmetrics.New(reg), log)
		Expect(err).NotTo(HaveOccurred())
		mux := http.NewServeMux()
		mux.Handle("/", pdb)
		mux.Handle("/v1/", graphapi.New(st, idx, cfg, log))
		mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
		srv := httptest.NewServer(mux)
		ginkgo.DeferCleanup(srv.Close)
		url = srv.URL
		m, err = newModel(20, smallResources, profileAllCollect)
		Expect(err).NotTo(HaveOccurred())
		r = testRunner(srv, m, options{mode: "llm", metricsURL: url + "/metrics"})
		r.c.reader = srv.Client()
	})

	// The third pass finds every catalog unchanged: the first lacked the
	// later hosts' Sshkeys.
	ginkgo.It("reads a phase's server figures", func() {
		var p PhaseReport
		for range 3 {
			var err error
			p, err = r.pass(context.Background(), 1, false, "fill")
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(r.sample).To(BeEmpty())
		Expect(p.MetricsMissing).To(BeFalse())
		Expect(p.Unchanged).To(HaveValue(BeEquivalentTo(m.hosts)))
		Expect(p.ServerCollectOver5ms).NotTo(BeNil())
	})

	ginkgo.It("has every kind of read answered", func() {
		for h := range m.hosts {
			r.compile(context.Background(), h, false, &compileStats{})
		}
		Expect(r.sample).To(BeEmpty())
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// End the reader at its 51st request: ten of each kind answered.
		var reads atomic.Int64
		counted := r.c.reader.Transport
		counting := roundTrip(func(req *http.Request) (*http.Response, error) {
			if reads.Add(1) > 50 {
				cancel()
			}
			return counted.RoundTrip(req)
		})
		r.c.reader = &http.Client{Transport: counting}
		r.c.compiler = &http.Client{Transport: counting}
		var rs [5]latencies
		r.read(ctx, 1, &rs)
		Expect(r.sample).To(BeEmpty())
		for i := range rs {
			Expect(rs[i].summary(time.Second).N).To(Equal(10), "read kind %d", i)
		}
	})
})

// roundTrip is a function as an http.RoundTripper.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
