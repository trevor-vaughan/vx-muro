package main

import (
	"encoding/json"
	"os"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The 5 ms target's measured text says when the host was noisy during the
// paced phase, and only then (a noisy populate does not touch a paced
// measurement).
var _ = ginkgo.Describe("paced target noise flag", func() {
	const name = "collection p99, 50-row result, writes running at the estate's rate (separate process)"

	ginkgo.DescribeTable("suffixes the measured text",
		func(contaminated, suffix string) {
			rep := &Report{Contaminated: contaminated}
			rep.Paced.ProbeSeparate = Summary{N: 100, P50: 1, P99: 3}
			rep.evaluate(options{})
			var got *Target
			for i, tg := range rep.Targets {
				if strings.HasPrefix(tg.Name, name) {
					got = &rep.Targets[i]
				}
			}
			Expect(got).NotTo(BeNil(), "%q: no separate-process target", contaminated)
			if suffix == "" {
				Expect(got.Measured).NotTo(ContainSubstring("[noisy"), "%q: Measured", contaminated)
			}
			Expect(got.Measured).To(HaveSuffix(suffix), "%q: Measured", contaminated)
		},
		ginkgo.Entry("paced noise", "paced (external 2.10 cores)", " [noisy: paced (external 2.10 cores)]"),
		ginkgo.Entry("populate and paced noise", "populate (external 2.10 cores); paced (external 3.00 cores)", " [noisy: populate (external 2.10 cores); paced (external 3.00 cores)]"),
		ginkgo.Entry("populate noise only", "populate (external 2.10 cores)", ""),
		ginkgo.Entry("no noise", "", ""),
	)
})

// llm mode prints errors only, but a contaminated measurement must not read
// as a clean pass.
var _ = ginkgo.Describe("Report.print in llm mode", func() {
	ginkgo.It("shows contamination", func() {
		const contaminated = "paced: 2.10 external cores (limit 1.00)"
		rep := &Report{Contaminated: contaminated}
		var b strings.Builder
		rep.print(&b, "llm")
		Expect(b.String()).To(ContainSubstring("noisy: "+contaminated), "output lacks the noisy line")
	})

	ginkgo.It("prints nothing for a quiet run", func() {
		rep := &Report{}
		var b strings.Builder
		rep.print(&b, "llm")
		Expect(b.String()).To(BeEmpty(), "quiet run printed output in llm mode")
	})
})

// A traced run's timings are perturbed by the trace, so it says so beside
// the verdict wherever the verdict is read.
var _ = ginkgo.Describe("traced run", func() {
	ginkgo.It("is marked in the report, the judged target and both print modes", func() {
		rep := &Report{Trace: true, BuildTag: traceBuildTag}
		rep.Paced.ProbeSeparate = Summary{N: 100, P50: 1, P99: 3}
		rep.evaluate(options{trace: true})
		Expect(rep.Targets[0].Measured).To(HaveSuffix(" [traced: not valid as gate evidence]"))
		for _, mode := range []string{"human", "llm"} {
			var b strings.Builder
			rep.print(&b, mode)
			Expect(b.String()).To(ContainSubstring("traced: "), "%s mode output", mode)
			Expect(b.String()).To(ContainSubstring("not valid as gate evidence"), "%s mode output", mode)
		}
		j, err := json.Marshal(rep)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(j)).To(ContainSubstring(`"trace":true,"build_tag":"loadtrace"`))
	})

	ginkgo.It("is recorded as false, and says nothing, when not traced", func() {
		rep := &Report{}
		rep.Paced.ProbeSeparate = Summary{N: 100, P50: 1, P99: 3}
		rep.evaluate(options{})
		Expect(rep.Targets[0].Measured).NotTo(ContainSubstring("traced"))
		var b strings.Builder
		rep.print(&b, "llm")
		Expect(b.String()).To(BeEmpty())
		j, err := json.Marshal(rep)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(j)).To(ContainSubstring(`"trace":false`))
		Expect(string(j)).NotTo(ContainSubstring("build_tag"))
	})
})

// The judged targets decide whether `load run` ends non-zero: a report that
// only just meets them passes, and each way of missing one fails it.
var _ = ginkgo.Describe("the load test's pass/fail gate", func() {
	// 1,800 hosts in a 30-minute interval need 1 compile a second.
	o := options{hosts: 1800, runInterval: 30 * time.Minute}
	passing := func() *Report {
		rep := &Report{Purge: &PurgeReport{}}
		rep.Paced.ProbeSeparate = Summary{N: 100, P99: 4.99}
		rep.Paced.Probe = Summary{N: 100, P99: 50} // reported, not judged
		rep.Steady.Seconds = 300
		rep.Steady.Nagios = Summary{N: 100}
		rep.Steady.CompilesPerSec = 1
		rep.FullChange = PhaseReport{Seconds: 1800, Compiles: 1800}
		return rep
	}

	ginkgo.It("passes a report that only just meets every target", func() {
		rep := passing()
		rep.evaluate(o)
		judgedTargets := 0
		for _, t := range rep.Targets {
			if t.Pass != nil {
				judgedTargets++
				Expect(*t.Pass).To(BeTrue(), t.Name)
			}
		}
		Expect(judgedTargets).To(Equal(4), "judged: collection p99, sustained ingest, full change, purge")
		Expect(rep.passed()).To(BeTrue())
	})

	ginkgo.DescribeTable("fails on one miss",
		func(miss func(*Report), target string) {
			rep := passing()
			miss(rep)
			rep.evaluate(o)
			var missed []string
			for _, t := range rep.Targets {
				if t.Pass != nil && !*t.Pass {
					missed = append(missed, t.Name)
				}
			}
			if target == "" {
				Expect(missed).To(BeEmpty())
			} else {
				Expect(missed).To(ConsistOf(HavePrefix(target)))
			}
			Expect(rep.passed()).To(BeFalse())
		},
		ginkgo.Entry("collection p99 at 5 ms", func(r *Report) { r.Paced.ProbeSeparate.P99 = 5 }, "collection p99"),
		ginkgo.Entry("ingest too slow", func(r *Report) { r.Steady.CompilesPerSec = 0.99 }, "sustained ingest"),
		ginkgo.Entry("503 while steady", func(r *Report) { r.Steady.Unavailable503 = 1 }, "sustained ingest"),
		// Refused facts end a compile before it collects, so there is no
		// collection sample to go by.
		ginkgo.Entry("every steady command refused", func(r *Report) {
			r.Steady = PhaseReport{Seconds: 300, Unavailable503: 7}
		}, "sustained ingest"),
		ginkgo.Entry("slow full change", func(r *Report) { r.FullChange.Seconds = 1800.1 }, "full-estate change"),
		ginkgo.Entry("503 in the full change", func(r *Report) { r.FullChange.Unavailable503 = 1 }, "full-estate change"),
		ginkgo.Entry("short compile count", func(r *Report) { r.FullChange.Compiles = 1799 }, "full-estate change"),
		ginkgo.Entry("503 during the purge", func(r *Report) { r.Purge.Unavailable503 = 1 }, "purge"),
		ginkgo.Entry("write timeout during the purge", func(r *Report) { r.Purge.WriteTimeouts = 1 }, "purge"),
		ginkgo.Entry("purge error", func(r *Report) { r.Purge.PurgeErrors = 1 }, "purge"),
		ginkgo.Entry("a request error, every target met", func(r *Report) { r.RequestErrors = 1 }, ""),
	)
})

// A report read from a file or a pipe must not hold escape codes.
var _ = ginkgo.Describe("Report.print colour", func() {
	rep := &Report{
		Config:        map[string]any{"driver": "modernc", "hosts": 20},
		Contaminated:  "paced: 2.10 external cores (limit 1.00)",
		Targets:       []Target{{Name: "a", Pass: judged(true)}, {Name: "b", Pass: judged(false)}},
		RequestErrors: 1,
	}

	ginkgo.BeforeEach(func() {
		ginkgo.GinkgoT().Setenv("NO_COLOR", "") // restores the caller's value afterwards
		Expect(os.Unsetenv("NO_COLOR")).To(Succeed())
	})

	ginkgo.It("writes none to a buffer", func() {
		var b strings.Builder
		rep.print(&b, "human")
		Expect(b.String()).To(ContainSubstring("PASS"))
		Expect(b.String()).NotTo(ContainSubstring("\x1b"))
	})

	ginkgo.It("writes none to a regular file", func() {
		f, err := os.CreateTemp(ginkgo.GinkgoT().TempDir(), "report")
		Expect(err).NotTo(HaveOccurred())
		defer func() { Expect(f.Close()).To(Succeed()) }()
		rep.print(f, "human")
		b, err := os.ReadFile(f.Name())
		Expect(err).NotTo(HaveOccurred())
		Expect(string(b)).To(ContainSubstring("MISS"))
		Expect(string(b)).NotTo(ContainSubstring("\x1b"))
	})

	// /dev/null is a character device, as a terminal is: the one such file
	// every test run has.
	ginkgo.It("uses colour on a character device unless NO_COLOR is set", func() {
		f, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
		Expect(err).NotTo(HaveOccurred())
		defer func() { Expect(f.Close()).To(Succeed()) }()
		Expect(useColor(f)).To(BeTrue())
		ginkgo.GinkgoT().Setenv("NO_COLOR", "")
		Expect(useColor(f)).To(BeFalse(), "NO_COLOR set, though empty")
	})
})
