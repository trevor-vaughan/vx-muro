package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

// The server figures of a phase are the difference of two metrics scrapes;
// with either scrape unusable they are left out of the report, not computed
// from a missing reading.
var _ = ginkgo.Describe("a phase's server figures", func() {
	exposition := func(unchanged int) string {
		return "vx_muro_catalogs_unchanged_total " + itoa(unchanged) + "\n" +
			"vx_muro_collection_duration_seconds_count " + itoa(10*unchanged) + "\n" +
			`vx_muro_collection_duration_seconds_bucket{le="0.005"} ` + itoa(5*unchanged) + "\n"
	}
	// pass runs one pass of a runner whose n-th metrics scrape (from 1)
	// metrics answers; with no metrics, -metrics-url is empty.
	pass := func(metrics func(w http.ResponseWriter, n int64)) map[string]any {
		var catalogs, scrapes atomic.Int64
		url := ""
		if metrics != nil {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				defer ginkgo.GinkgoRecover()
				metrics(w, scrapes.Add(1))
			}))
			ginkgo.DeferCleanup(srv.Close)
			url = srv.URL
		}
		r := testRunner(slowBackend(time.Millisecond, &catalogs), mustModel(20), options{metricsURL: url})
		p, err := r.pass(context.Background(), 4, false, "fill")
		Expect(err).NotTo(HaveOccurred())
		b, err := json.Marshal(p)
		Expect(err).NotTo(HaveOccurred())
		var out map[string]any
		Expect(json.Unmarshal(b, &out)).To(Succeed())
		return out
	}

	ginkgo.It("are the differences of the two scrapes", func() {
		p := pass(func(w http.ResponseWriter, n int64) { writeBody(w, exposition(int(100*n))) })
		Expect(p).To(HaveKeyWithValue("catalogs_unchanged", BeEquivalentTo(100)))
		Expect(p).To(HaveKeyWithValue("server_collect_over_5ms_share", BeEquivalentTo(0.5)))
		Expect(p).NotTo(HaveKey("metrics_missing"))
	})

	ginkgo.DescribeTable("are left out and flagged when a scrape is unusable",
		func(bad int64, answer func(w http.ResponseWriter)) {
			p := pass(func(w http.ResponseWriter, n int64) {
				if n == bad {
					answer(w)
					return
				}
				writeBody(w, exposition(int(100*n)))
			})
			Expect(p).To(HaveKeyWithValue("metrics_missing", true))
			Expect(p).NotTo(HaveKey("catalogs_unchanged"))
			Expect(p).NotTo(HaveKey("server_collect_over_5ms_share"))
		},
		ginkgo.Entry("the first fails", int64(1), func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) }),
		ginkgo.Entry("the second fails", int64(2), func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) }),
		ginkgo.Entry("the second lacks the series", int64(2), func(w http.ResponseWriter) { writeBody(w, "vx_muro_resources 5\n") }),
	)

	ginkgo.It("are left out, unflagged, without a metrics URL", func() {
		p := pass(nil)
		Expect(p).NotTo(HaveKey("metrics_missing"))
		Expect(p).NotTo(HaveKey("catalogs_unchanged"))
		Expect(p).NotTo(HaveKey("server_collect_over_5ms_share"))
	})
})

// The purge phase passes only on measured figures, so it does not start
// when the metrics cannot be read.
var _ = ginkgo.Describe("purge without metrics", func() {
	ginkgo.It("fails before deactivating any host", func() {
		var requests atomic.Int64
		api := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
		ginkgo.DeferCleanup(api.Close)
		metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
		ginkgo.DeferCleanup(metrics.Close)
		r := testRunner(api, mustModel(20), options{metricsURL: metrics.URL, purgePct: 20, concurrency: 2})
		ctx, cancel := context.WithTimeout(context.Background(), testenv.Patience)
		defer cancel()
		_, err := r.purge(ctx, time.Second, 0, func() float64 { return 0 })
		Expect(err).To(MatchError(ContainSubstring("500")))
		Expect(requests.Load()).To(BeZero(), "requests sent to the server")
	})
})
