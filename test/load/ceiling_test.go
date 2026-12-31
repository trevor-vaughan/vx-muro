package main

import (
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = ginkgo.Describe("parseCPUList", func() {
	ginkgo.It("expands ranges and single CPUs", func() {
		got, err := parseCPUList("0-2,12,14-15")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal([]int{0, 1, 2, 12, 14, 15}))
	})

	ginkgo.DescribeTable("rejects a malformed list",
		func(bad string) {
			_, err := parseCPUList(bad)
			Expect(err).To(HaveOccurred(), "parseCPUList(%q): no error", bad)
		},
		ginkgo.Entry(`""`, ""),
		ginkgo.Entry(`"a"`, "a"),
		ginkgo.Entry(`"3-1"`, "3-1"),
		ginkgo.Entry(`"1,,2"`, "1,,2"),
		ginkgo.Entry(`"-1"`, "-1"),
	)
})

var _ = ginkgo.Describe("cpuTicks", func() {
	stat := "cpu  100 0 100 800 0 0 0 0 0 0\n" +
		"cpu0 10 0 10 80 0 0 0 0 0 0\n" +
		"cpu1 20 1 9 70 5 3 2 1 0 0\n" +
		"cpu2 99 0 1 0 0 0 0 0 0 0\n" +
		"intr 1 2 3\n"

	ginkgo.It("sums busy and total ticks over the given CPUs", func() {
		busy, total, err := cpuTicks([]byte(stat), []int{0, 1})
		Expect(err).NotTo(HaveOccurred())
		// busy: user nice system irq softirq steal; total adds idle and iowait.
		Expect(busy).To(BeEquivalentTo(20+(20+1+9+3+2+1)), "busy")
		Expect(total).To(BeEquivalentTo(100+(20+1+9+70+5+3+2+1)), "total")
	})

	ginkgo.It("refuses a CPU missing from /proc/stat", func() {
		_, _, err := cpuTicks([]byte(stat), []int{7})
		Expect(err).To(HaveOccurred())
	})
})

var _ = ginkgo.Describe("pendingVisibility", func() {
	var (
		m       *model
		applied []int64
		t0      = time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)
	)

	ginkgo.BeforeEach(func() {
		var err error
		m, err = newModel(20, 1500, profileRegular)
		Expect(err).NotTo(HaveOccurred())
		applied = make([]int64, m.hosts)
		applied[0] = t0.UnixNano()                             // visible (catalog at t0 + 1s)
		applied[1] = t0.Add(500 * time.Microsecond).UnixNano() // visible: the wire's milliseconds
		applied[2] = t0.Add(5 * time.Second).UnixNano()        // pending: catalog older
		applied[3] = t0.Add(9 * time.Second).UnixNano()        // pending: no row
		// hosts 4..19: nothing sent, never pending
	})

	ginkgo.It("counts the hosts whose applied command is not yet visible, and the oldest", func() {
		body := `[{"certname":"host00000.load.example","catalog_timestamp":"2026-12-18T01:00:01.000Z","facts_timestamp":null},
	 {"certname":"host00001.load.example","catalog_timestamp":"2026-12-18T01:00:00.000Z","facts_timestamp":null},
	 {"certname":"host00002.load.example","catalog_timestamp":"2026-12-18T01:00:02.000Z","facts_timestamp":null}]`
		pending, oldest, err := pendingVisibility(m, []byte(body), applied)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(Equal(2), "pending")
		Expect(oldest.Equal(t0.Add(5*time.Second))).To(BeTrue(), "oldest %v; want %v", oldest, t0.Add(5*time.Second))
	})

	ginkgo.It("refuses a malformed timestamp", func() {
		_, _, err := pendingVisibility(m, []byte(`[{"certname":"host00000.load.example","catalog_timestamp":"soon"}]`), applied)
		Expect(err).To(HaveOccurred())
	})
})

var _ = ginkgo.Describe("lagGrowing", func() {
	flat := []lagSample{{0, 2}, {30, 3}, {60, 2}, {90, 3}, {120, 2}, {150, 3}, {180, 2}}
	rising := []lagSample{{0, 1}, {30, 5}, {60, 15}, {90, 30}, {120, 45}, {150, 60}, {180, 75}}
	// Rising early but caught up in the second half: steady state reached.
	caughtUp := []lagSample{{0, 1}, {30, 20}, {60, 40}, {90, 20}, {120, 5}, {150, 3}, {180, 2}}
	// A tiny rise below the floor is not growth.
	small := []lagSample{{0, 0.5}, {90, 1}, {120, 1.5}, {150, 2}, {180, 2.5}}

	ginkgo.DescribeTable("judges the lag series",
		func(s []lagSample, want, wantJudged bool) {
			growing, judged := lagGrowing(s)
			Expect(growing).To(Equal(want), "growing")
			Expect(judged).To(Equal(wantJudged), "judged")
		},
		ginkgo.Entry("flat", flat, false, true),
		ginkgo.Entry("rising", rising, true, true),
		ginkgo.Entry("caught up", caughtUp, false, true),
		ginkgo.Entry("small", small, false, true),
		ginkgo.Entry("none", nil, false, false),
		ginkgo.Entry("one reading in the second half", []lagSample{{10, 1}, {200, 90}}, false, false),
		ginkgo.Entry("readings at one instant", []lagSample{{1, 1}, {1, 20}}, false, false),
	)
})

var _ = ginkgo.Describe("RateStep.verdict", func() {
	ok := RateStep{Offered: 1000, Sent: 1000, Accepted: 1000, Lag: []lagSample{{0, 1}, {180, 1}}}

	// want is "" or a substring of the reason.
	ginkgo.DescribeTable("names why a step did not sustain its rate",
		func(s RateStep, want string) {
			got := s.verdict(24 << 30)
			if want == "" {
				Expect(got).To(BeEmpty())
			} else {
				Expect(got).To(ContainSubstring(want))
			}
		},
		ginkgo.Entry("sustained", ok, ""),
		ginkgo.Entry("503", func() RateStep { s := ok; s.Unavailable503 = 1; return s }(), "503"),
		ginkgo.Entry("errors", func() RateStep { s := ok; s.Errors = 2; return s }(), "error"),
		ginkgo.Entry("cannot offer", func() RateStep { s := ok; s.Sent = 980; return s }(), "could not be offered"),
		ginkgo.Entry("lag", func() RateStep {
			s := ok
			s.Lag = []lagSample{{0, 1}, {60, 20}, {90, 40}, {120, 60}, {150, 80}, {180, 100}}
			return s
		}(), "lag"),
		ginkgo.Entry("memory", func() RateStep { s := ok; s.PSSPeakBytes = 30 << 30; return s }(), "memory"),
		ginkgo.Entry("paced within 1% and a tick", func() RateStep { s := ok; s.Due = 1011; return s }(), ""),
		ginkgo.Entry("one compile short of that", func() RateStep { s := ok; s.Due = 1012; return s }(), "generator offered only 1000 of the 1012 compiles due"),
		ginkgo.Entry("a short step's last tick", func() RateStep { return RateStep{Due: 3, Offered: 2, Sent: 2, Accepted: 2} }(), ""),
		ginkgo.Entry("not paced", func() RateStep { s := ok; s.Due = 1100; return s }(), "generator offered only 1000 of the 1100 compiles due"),
		ginkgo.Entry("503 while not paced", func() RateStep { s := ok; s.Due, s.Unavailable503 = 1100, 1; return s }(), "503"),
	)
})

var _ = ginkgo.Describe("SizeStep.gate", func() {
	ok := SizeStep{Paced: PhaseReport{Compiles: 1000, Late: 10}, PSSPeak: 24 << 30, Lag: []lagSample{{0, 1}, {180, 1}}}

	// want is "" or a substring of the reason.
	ginkgo.DescribeTable("names why a size ends the stepping",
		func(change func(*SizeStep), want string) {
			s := ok
			change(&s)
			got := s.gate(24<<30, []string{"boom"})
			if want == "" {
				Expect(got).To(BeEmpty())
			} else {
				Expect(got).To(ContainSubstring(want))
			}
		},
		ginkgo.Entry("passed, at the late and memory limits", func(*SizeStep) {}, ""),
		ginkgo.Entry("503", func(s *SizeStep) { s.Paced.Unavailable503 = 1 }, "503"),
		ginkgo.Entry("errors", func(s *SizeStep) { s.PacedErrors = 2 }, "2 request errors at the estate's rate: boom"),
		ginkgo.Entry("late", func(s *SizeStep) { s.Paced.Late = 11 }, "11 of 1000 compiles"),
		ginkgo.Entry("lag", func(s *SizeStep) {
			s.Lag = []lagSample{{0, 1}, {60, 20}, {90, 40}, {120, 60}, {150, 80}, {180, 100}}
		}, "lag still growing"),
		ginkgo.Entry("memory", func(s *SizeStep) { s.PSSPeak++ }, "memory"),
		ginkgo.Entry("every poll failed", func(s *SizeStep) { s.Lag, s.PollErrors = nil, 7 }, "visibility lag not measured: 7 polls failed"),
		ginkgo.Entry("one reading, the rest failed", func(s *SizeStep) { s.Lag, s.PollErrors = []lagSample{{1, 30}}, 6 }, "visibility lag not measured: 6 polls failed"),
		ginkgo.Entry("one reading in the second half, the rest failed", func(s *SizeStep) {
			s.Lag, s.PollErrors = []lagSample{{10, 1}, {200, 90}}, 4
		}, "visibility lag not measured: 4 polls failed"),
		ginkgo.Entry("most polls succeeded", func(s *SizeStep) {
			s.Lag, s.PollErrors = []lagSample{{1, 1}, {90, 2}, {120, 1}, {180, 1}}, 3
		}, ""),
		ginkgo.Entry("readings only early in the phase, the rest failed", func(s *SizeStep) {
			s.Paced.Seconds, s.Lag, s.PollErrors = 300, []lagSample{{1, 1}, {10, 2}, {15, 1}, {20, 1}}, 200
		}, "visibility lag not measured: 200 polls failed"),
		ginkgo.Entry("readings only early in the phase, no poll failed", func(s *SizeStep) {
			s.Paced.Seconds, s.Lag = 300, []lagSample{{1, 1}, {10, 2}, {15, 1}, {20, 1}}
		}, ""),
		ginkgo.Entry("readings through the phase, a few polls failed", func(s *SizeStep) {
			s.Paced.Seconds, s.Lag, s.PollErrors = 300, []lagSample{{1, 1}, {100, 2}, {200, 1}, {299, 1}}, 3
		}, ""),
		ginkgo.Entry("too short a phase to judge, no poll failed", func(s *SizeStep) { s.Lag = nil }, ""),
	)

	ginkgo.It("has no memory gate without a budget", func() {
		s := ok
		Expect(s.gate(0, nil)).To(BeEmpty())
	})
})

// The next size's disk need is the use so far scaled by hosts, plus 20%,
// less what is already used.
var _ = ginkgo.Describe("diskSkip", func() {
	const g = uint64(1e9)

	// From 10 GB used at 10,000 hosts, 20,000 hosts need 14 GB more.
	ginkgo.DescribeTable("skips a size that would cross the free space floor",
		func(free, minFree uint64, want string) {
			got := diskSkip(10*g, free, minFree, 10000, 20000)
			if want == "" {
				Expect(got).To(BeEmpty())
			} else {
				Expect(got).To(ContainSubstring(want))
			}
		},
		ginkgo.Entry("leaves the floor", 22*g, 8*g, ""),
		ginkgo.Entry("would leave less", 22*g-1, 8*g, "estimated further disk need 14.0 GB would leave 8.0 GB free, below 8.0 GB"),
		ginkgo.Entry("needs more than there is", 13*g, uint64(0), "would leave 0.0 GB free"),
	)
})

var _ = ginkgo.Describe("ceilingRun.grow", func() {
	ginkgo.It("keeps the hosts it has in the larger estate", func() {
		r := testRunner(ceilingBackend(0), mustModel(20), options{resources: 1500})
		r.gens[19].Store(3)
		r.touches[19].Store(2)
		r.applied[19].Store(7)
		c := &ceilingRun{r: r}
		Expect(c.grow(40)).To(Succeed())
		Expect(r.m.hosts).To(Equal(40))
		Expect([]int{len(r.gens), len(r.touches), len(r.applied)}).To(Equal([]int{40, 40, 40}))
		Expect([]int64{r.gens[19].Load(), r.touches[19].Load(), r.applied[19].Load()}).To(Equal([]int64{3, 2, 7}))
		Expect([]int64{r.gens[20].Load(), r.touches[20].Load(), r.applied[20].Load()}).To(Equal([]int64{0, 0, 0}))
	})

	ginkgo.It("refuses an estate the model cannot make", func() {
		r := testRunner(ceilingBackend(0), mustModel(20), options{resources: 1})
		Expect((&ceilingRun{r: r}).grow(40)).To(MatchError(ContainSubstring("--resources")))
	})
})

// ceiling.json says at which rate and against which quiet-host limits it was
// measured, under compare.json's names.
var _ = ginkgo.Describe("ceilingConfig", func() {
	o := options{hosts: 20, concurrency: 3, changePct: 25, runInterval: 10 * time.Minute}
	limits := noiseLimits{maxCores: 2, maxSwapMBs: 3}

	ginkgo.DescribeTable("records the settings that shape the measurement",
		func(mode string, paced bool) {
			m := mustModel(20)
			got := ceilingConfig(mode, o, m, limits)
			Expect(got).To(HaveKeyWithValue("noise_max_cores", limits.maxCores))
			Expect(got).To(HaveKeyWithValue("noise_max_swap_mib_per_sec", limits.maxSwapMBs))
			compare := commonConfig(o, m)
			for _, k := range []string{"hosts", "resources_own", "profile", "concurrency"} {
				Expect(got).To(HaveKeyWithValue(k, compare[k]), k)
			}
			for _, k := range []string{"change_pct", "run_interval_seconds"} {
				if paced {
					Expect(got).To(HaveKeyWithValue(k, compare[k]), k)
				} else {
					Expect(got).NotTo(HaveKey(k), "the rate mode sets its own load")
				}
			}
		},
		ginkgo.Entry("rate", "rate", false),
		ginkgo.Entry("size", "size", true),
	)
})
