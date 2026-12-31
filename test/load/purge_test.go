package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

var _ = ginkgo.Describe("purgeSet", func() {
	ginkgo.DescribeTable("picks the hosts to purge",
		func(hosts int, pct float64, want []int) {
			Expect(purgeSet(hosts, pct)).To(Equal(want), "purgeSet(%d, %v)", hosts, pct)
		},
		ginkgo.Entry("10 hosts, 20%", 10, 20.0, []int{4, 9}),
		ginkgo.Entry("10 hosts, 50%", 10, 50.0, []int{1, 3, 5, 7, 9}),
		ginkgo.Entry("3 hosts, 10%", 3, 10.0, []int(nil)),
		ginkgo.Entry("0 hosts, 20%", 0, 20.0, []int(nil)),
	)

	ginkgo.It("spreads 20% of 200 hosts to the end of the range", func() {
		got := purgeSet(200, 20)
		Expect(got).To(HaveLen(40), "purgeSet(200, 20) = %v", got)
		Expect(got[0]).To(Equal(4))
		Expect(got[39]).To(Equal(199))
	})
})

var _ = ginkgo.Describe("gatedRise", func() {
	scraped := func(v float64) map[string]float64 { return map[string]float64{purgeFailuresMetric: v} }

	ginkgo.DescribeTable("is the rise between two scrapes",
		func(before, after map[string]float64, want float64) {
			n, err := gatedRise(before, after, purgeFailuresMetric)
			Expect(err).NotTo(HaveOccurred())
			Expect(n).To(BeEquivalentTo(want))
		},
		ginkgo.Entry("1 to 3", scraped(1), scraped(3), 2.0),
		ginkgo.Entry("0 to 0", scraped(0), scraped(0), 0.0),
	)

	ginkgo.DescribeTable("refuses an unusable scrape",
		func(before, after map[string]float64) {
			n, err := gatedRise(before, after, purgeFailuresMetric)
			Expect(err).To(HaveOccurred(), "gatedRise = %v, want an error", n)
		},
		ginkgo.Entry("before failed", map[string]float64(nil), scraped(0)),
		ginkgo.Entry("after failed", scraped(0), map[string]float64(nil)),
		ginkgo.Entry("series absent", scraped(0), map[string]float64{"vx_muro_resources": 5}),
	)
})

var _ = ginkgo.Describe("purge phase", func() {
	// 20% of 20 hosts.
	deactivated := []string{certname(4), certname(9), certname(14), certname(19)}

	// purgeAPI answers a purge phase: a deactivated host's facts lookup is
	// 404, except never's; the first keepalive is refused with a 503;
	// deactivateStatus answers the deactivations. With unhurried, a host is
	// gone only after three keepalive commands arrived, and not on its first
	// lookup, so the phase has keepalives and both waits to measure. A spec
	// with a short timeout must not set it: it would race the timeout.
	type api struct {
		srv        *httptest.Server
		keepalives int
		keptAlive  map[string]bool
		gone       []string
		lookedUp   map[string]bool
	}
	purgeAPI := func(never string, deactivateStatus int, unhurried bool) *api {
		a := &api{keptAlive: map[string]bool{}, lookedUp: map[string]bool{}}
		var mu sync.Mutex
		a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			defer ginkgo.GinkgoRecover()
			mu.Lock()
			defer mu.Unlock()
			q := req.URL.Query()
			switch {
			case q.Get("command") == "deactivate_node":
				a.gone = append(a.gone, q.Get("certname"))
				w.WriteHeader(deactivateStatus)
			case q.Get("command") == "replace_facts":
				a.keepalives++
				a.keptAlive[q.Get("certname")] = true
				if a.keepalives == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				writeBody(w, `{"uuid":"x"}`)
			default:
				name := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/pdb/query/v4/nodes/"), "/facts")
				first := !a.lookedUp[name]
				a.lookedUp[name] = true
				if slices.Contains(a.gone, name) && name != never && (!unhurried || !first && a.keepalives >= 3) {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeBody(w, `[]`)
			}
		}))
		ginkgo.DeferCleanup(a.srv.Close)
		return a
	}

	// run is r.purge against a, with metrics that rise between its two
	// scrapes; the series named omit is in neither.
	run := func(a *api, timeout time.Duration, omit string) (*PurgeReport, error) {
		var scrapes atomic.Int64
		metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			defer ginkgo.GinkgoRecover()
			resources, timeouts, failures := 1000, 2, 1
			if scrapes.Add(1) > 1 {
				resources, timeouts, failures = 600, 5, 8
			}
			for name, v := range map[string]int{"vx_muro_resources": resources,
				"vx_muro_write_timeouts_total": timeouts, purgeFailuresMetric: failures} {
				if name != omit {
					writeBody(w, name+" "+itoa(v)+"\n")
				}
			}
		}))
		ginkgo.DeferCleanup(metrics.Close)
		// One keepalive at a time: the third arrives only after the first two
		// were answered and counted.
		r := testRunner(a.srv, mustModel(20), options{metricsURL: metrics.URL, purgePct: 20, concurrency: 1})
		ctx, cancel := context.WithTimeout(context.Background(), testenv.Patience)
		defer cancel()
		storeMB := 50.0
		return r.purge(ctx, timeout, 0, func() float64 {
			storeMB -= 10
			return storeMB
		})
	}

	ginkgo.It("reports what the purge removed and what it cost", func() {
		a := purgeAPI("", http.StatusOK, true)
		rep, err := run(a, testenv.Patience, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(a.gone).To(Equal(deactivated))
		for _, name := range deactivated {
			Expect(a.keptAlive).NotTo(HaveKey(name), "a deactivated host kept alive")
		}
		Expect(rep.Deactivated).To(Equal(4))
		Expect(rep.Unavailable503).To(Equal(int64(1)))
		Expect(rep.KeepAlive.N).To(BeNumerically(">=", 1))
		// At least one 50 ms poll each.
		Expect(rep.WaitSeconds).To(BeNumerically(">=", 0.05))
		Expect(rep.PurgeSeconds).To(BeNumerically(">=", 0.05))
		Expect(rep.WriteTimeouts).To(Equal(3.0))
		Expect(rep.PurgeErrors).To(Equal(7.0))
		Expect([]float64{rep.ResourcesBefore, rep.ResourcesAfter}).To(Equal([]float64{1000, 600}))
		Expect([]float64{rep.StoreMBBefore, rep.StoreMBAfter}).To(Equal([]float64{40, 30}))
	})

	// The first and the last in certname order are waited for. A purged host
	// is seen as gone however late it is asked about, so only never's can
	// run out of time.
	ginkgo.DescribeTable("fails naming a host that is not purged in time",
		func(never string) {
			_, err := run(purgeAPI(never, http.StatusOK, false), time.Millisecond, "")
			Expect(err).To(MatchError(ContainSubstring(never + " not purged within 1ms")))
		},
		ginkgo.Entry("the first waited for", certname(4)),
		ginkgo.Entry("the last", certname(19)),
	)

	// What the last lookup got tells a host still there from a server that
	// is failing; a long body is clipped.
	ginkgo.DescribeTable("says what the last lookup got when it times out",
		func(status int, body, want string) {
			a := purgeAPI("", http.StatusOK, false)
			lookups := a.srv.Config.Handler
			a.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				defer ginkgo.GinkgoRecover()
				if req.Method == http.MethodGet {
					w.WriteHeader(status)
					writeBody(w, body)
					return
				}
				lookups.ServeHTTP(w, req)
			})
			_, err := run(a, time.Millisecond, "")
			Expect(err).To(MatchError(And(ContainSubstring("not purged within 1ms"), ContainSubstring(want))))
			Expect(len(err.Error())).To(BeNumerically("<", 500))
		},
		ginkgo.Entry("the host still there", http.StatusOK, "["+strings.Repeat(`{"name":"kernel"},`, 100)+"{}]", `200 [{"name":"kernel"}`),
		ginkgo.Entry("a failing server", http.StatusInternalServerError, "database is gone", "500 database is gone"),
	)

	ginkgo.It("fails on a refused deactivation", func() {
		a := purgeAPI("", http.StatusInternalServerError, false)
		_, err := run(a, testenv.Patience, "")
		Expect(err).To(MatchError(ContainSubstring("purge: deactivate " + certname(4) + ": status 500")))
		Expect(a.gone).To(HaveLen(1), "deactivations after the refused one")
	})

	// A missing series would read as a rise of zero and pass the gate.
	ginkgo.DescribeTable("fails when a gated series is not scraped",
		func(omit string) {
			_, err := run(purgeAPI("", http.StatusOK, false), testenv.Patience, omit)
			Expect(err).To(MatchError(ContainSubstring(omit + " not scraped before and after the phase")))
		},
		ginkgo.Entry("write timeouts", "vx_muro_write_timeouts_total"),
		ginkgo.Entry("purge failures", purgeFailuresMetric),
	)
})
