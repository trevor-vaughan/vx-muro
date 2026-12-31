package main

import (
	_ "embed"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var t0 = time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)

// unit writes a fixture unit: versions.json at its start, the marker at its
// end, and compare.json's phase times.
func unit(run, rel string, start time.Time, seconds float64, marker, compare string) {
	dir := filepath.Join(run, rel)
	Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
	write := func(name, body string, at time.Time) {
		p := filepath.Join(dir, name)
		Expect(os.WriteFile(p, []byte(body), 0o644)).To(Succeed())
		Expect(os.Chtimes(p, at, at)).To(Succeed())
	}
	write("versions.json", "{}", start)
	if compare != "" {
		write("compare.json", compare, start)
	}
	if marker != "" {
		write(marker, "", start.Add(time.Duration(seconds*float64(time.Second))))
	}
}

// vx-muro at 1,000 hosts: fill 87 s, settle 35, full change 23, paced 300,
// idle 2 x 30: ingest 145 s, the rest of a 700 s unit 555 s.
const vxmC1k = `{"fill":{"visible_seconds":87,"visible_99pct_seconds":87},"settle":{"visible_seconds":35},
	"full_change":{"visible_seconds":23}}`

// OpenVoxDB at 1,000 hosts: the fill waits an hour for its retry; 99%
// queryable after 50 s. test/load holds the file to the report it writes.
//
//go:embed testdata/compare.json
var pdbC1k string

var _ = Describe("compareeta", func() {
	It("estimates siblings and extrapolation", func() {
		run := GinkgoT().TempDir()
		unit(run, "c-h1000/vx-muro/r1", t0, 700, "done", vxmC1k)
		unit(run, "c-h1000/vx-muro/r2", t0.Add(time.Hour), 900, "done", vxmC1k)
		unit(run, "c-h1000/openvoxdb/r1", t0.Add(2*time.Hour), 4400, "done", pdbC1k)
		// A noisy attempt set aside costs time too: r1's 300 s more.
		unit(run, "noisy/c-h1000/vx-muro/r1/20261218T000000", t0.Add(-time.Hour), 300, "done", vxmC1k)

		recs, err := loadUnits(run)
		Expect(err).NotTo(HaveOccurred())
		Expect(recs).To(HaveLen(3), "finished units")

		// The same scenario: the siblings' range and median (r1 1,000 s with its
		// noisy attempt, r2 900 s).
		e := estimateUnit(recs, "c", 1000, "vx-muro")
		Expect(e.lo).To(Equal(float64(900)), "c-h1000 vx-muro: %+v, want 900-1000, median 950, from siblings", e)
		Expect(e.hi).To(Equal(float64(1000)))
		Expect(e.mid).To(Equal(float64(950)))
		Expect(e.extrapolated).To(BeFalse())
		// 10,000 hosts from 1,000: ingest (fill to 99%, settle, full change)
		// scales with hosts; optimistic keeps the rest fixed, pessimistic
		// scales it too. From r2 (900 s; ingest 145, rest 755): optimistic
		// 900 + 9 x 145 = 2,205 s, pessimistic 900 + 9 x (145 + 755) = 9,000 s
		// (r1 gives less: 1,000 + 9 x (145 + 555) = 7,300 s).
		e = estimateUnit(recs, "c", 10000, "vx-muro")
		Expect(e.extrapolated).To(BeTrue(), "c-h10000 vx-muro: %+v", e)
		Expect(e.lo).To(Equal(float64(2205)))
		Expect(e.hi).To(Equal(float64(9000)))
		// OpenVoxDB's hour of retry stays fixed: ingest 50 + 40 + 45 = 135 s.
		e = estimateUnit(recs, "c", 10000, "openvoxdb")
		Expect(e.extrapolated).To(BeTrue(), "c-h10000 openvoxdb: %+v", e)
		Expect(e.lo).To(Equal(float64(4400 + 9*135)))
		// Profile a grows with hosts squared (every catalog holds every host's
		// Sshkey); with no a units at all there is no basis.
		e = estimateUnit(recs, "a", 10000, "vx-muro")
		Expect(e.known).To(BeFalse(), "a-h10000 vx-muro with no a units: %+v", e)
		unit(run, "a-h1000/vx-muro/r1", t0, 700, "done", vxmC1k)
		recs, _ = loadUnits(run)
		e = estimateUnit(recs, "a", 10000, "vx-muro")
		Expect(e.lo).To(Equal(float64(700+99*145)), "a-h10000 vx-muro optimistic (hosts squared)")
	})

	It("reports progress, pause and idle", func() {
		run := GinkgoT().TempDir()
		unit(run, "c-h1000/vx-muro/r1", t0, 600, "done", vxmC1k)
		unit(run, "c-h1000/vx-muro/r2", t0.Add(time.Hour), 800, "done", vxmC1k)
		// The unit under way: started 300 s before now, no marker.
		now := t0.Add(5 * time.Hour)
		unit(run, "c-h1000/vx-muro/r3", now.Add(-300*time.Second), 0, "", "")
		p := plan{scenarios: []string{"c:1000:3", "c:10000:1"}, backends: []string{"vx-muro"}, paced: 300}
		out, err := report(run, p, now, false, true, false)
		Expect(err).NotTo(HaveOccurred())
		for _, want := range []string{
			"2 of 4 units done, 2 to go",
			"current: c-h1000/vx-muro/r3, 5m elapsed of ~11m40s expected",
			// r3 600-800 s less its 300 s; 10,000 hosts 1,905-8,000 s.
			"ETA: 36m45s – 2h21m (finish 2026-12-18 05:36 – 2026-12-18 07:21 UTC)",
			"based on 2 finished units; 10k extrapolated from 1k (c: hosts)",
		} {
			Expect(out).To(ContainSubstring(want))
		}
		// Under way longer than any sibling took: nothing more expected of it,
		// and it takes nothing off the other unit's time.
		out, err = report(run, p, now.Add(600*time.Second), false, true, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("ETA: 31m45s – 2h13m (finish 2026-12-18 05:41 – 2026-12-18 07:23 UTC)"))
		// Paused: the unit under way was stopped and runs again in full; the
		// ETA counts from the resume.
		out, err = report(run, p, now, true, false, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("paused"))
		Expect(out).NotTo(ContainSubstring("elapsed"))
		// Not paused but nothing running (waiting at a gate): a unit directory
		// left by a stop is not a unit under way.
		out, err = report(run, p, now, false, false, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("current:"))
		Expect(out).To(ContainSubstring("2 to go"))
	})

	It("estimates ceilings", func() {
		run := GinkgoT().TempDir()
		unit(run, "c-h10000/vx-muro/r1", t0, 3000, "done",
			`{"fill":{"visible_seconds":1000,"visible_99pct_seconds":1000},"settle":{"visible_seconds":300},"full_change":{"visible_seconds":200}}`)
		recs, err := loadUnits(run)
		Expect(err).NotTo(HaveOccurred())
		p := plan{backends: []string{"vx-muro"}, rates: 6, step: 180, sizes: []int{10000, 20000, 40000}, paced: 300}
		// Rate: the 10,000-host fill, then 2 rates at best, every rate with a
		// typical 300 s drain at the high end.
		r := estimateCeiling(p, recs, "rate", 10000, "vx-muro")
		Expect(r.known).To(BeTrue(), "rate: %+v", r)
		Expect(r.lo).To(Equal(float64(1000 + 2*180)))
		Expect(r.hi).To(Equal(float64(1000 + 6*(180+300))))
		// Size: at best the first two sizes, at worst all of them; each size
		// fills its new hosts at the 10,000-host fill's rate (0.1 s a host) and
		// runs the paced phase.
		s := estimateCeiling(p, recs, "size", 10000, "vx-muro")
		Expect(s.known).To(BeTrue(), "size: %+v", s)
		Expect(s.lo).To(Equal(float64(1000 + 300 + 1000 + 300)))
		Expect(s.hi).To(Equal(float64(1000 + 300 + 1000 + 300 + 2000 + 300)))
	})

	// A gated run (waiting for task compare:10k) gives the remaining part's
	// duration only, no finish times, and a basis line that names only the
	// remaining scenarios' extrapolations.
	It("reports a gated run", func() {
		run := GinkgoT().TempDir()
		unit(run, "b-h1000/vx-muro/r1", t0, 600, "done", vxmC1k)
		unit(run, "c-h1000/vx-muro/r1", t0, 600, "done", vxmC1k)
		// The finished a:1000 unit leaves profile a out of the remaining list.
		unit(run, "a-h1000/vx-muro/r1", t0, 600, "done", vxmC1k)
		p := plan{scenarios: []string{"a:1000:1", "b:10000:1", "rate:10000"}, backends: []string{"vx-muro"},
			rates: 6, step: 180, paced: 300}
		out, err := report(run, p, t0, false, false, true)
		Expect(err).NotTo(HaveOccurred())
		for _, want := range []string{
			"idle: 1 of 3 units done, 2 to go",
			"10k part takes ~",
			" once started",
			"remaining: b at 10k hosts, rate ceiling at 10k hosts",
			"10k extrapolated from 1k (b: hosts)",
			"ceilings: per-step guesses",
		} {
			Expect(out).To(ContainSubstring(want))
		}
		for _, bad := range []string{"(finish", "UTC", "hosts²", "a:", "b and c"} {
			Expect(out).NotTo(ContainSubstring(bad))
		}
	})

	// With only a profile a unit remaining, the basis says hosts²; with no
	// ceiling remaining, it does not mention ceilings.
	It("makes the report basis follow what remains", func() {
		run := GinkgoT().TempDir()
		unit(run, "a-h1000/vx-muro/r1", t0, 600, "done", vxmC1k)
		p := plan{scenarios: []string{"a:10000:1"}, backends: []string{"vx-muro"}, paced: 300}
		out, err := report(run, p, t0, false, true, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("(a: hosts²)"))
		Expect(out).NotTo(ContainSubstring("ceilings"))
		Expect(out).To(ContainSubstring("(finish"))
	})

	// A fresh run: with no prior it says when the first estimate comes instead
	// of a 0m ETA; with a prior run's units it estimates from them, labelled.
	It("reports a fresh run", func() {
		run := GinkgoT().TempDir()
		p := plan{scenarios: []string{"c:1000:2"}, backends: []string{"vx-muro"}, paced: 300}
		out, err := report(run, p, t0, false, false, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("ETA: 0"))
		Expect(out).To(ContainSubstring("no finished units yet; first estimate after the first unit"))
		prior := GinkgoT().TempDir()
		unit(prior, "c-h1000/vx-muro/r1", t0, 600, "done", vxmC1k)
		p.prior, err = loadUnits(prior)
		Expect(err).NotTo(HaveOccurred())
		p.priorName = "final"
		out, err = report(run, p, t0, false, false, false)
		Expect(err).NotTo(HaveOccurred())
		for _, want := range []string{"ETA: 20m – 20m", "2 units estimated from run final's durations (prior)"} {
			Expect(out).To(ContainSubstring(want))
		}
	})

	// The backends are compare.sh's to define: -backends names the run's.
	It("estimates a backend by the name it is given", func() {
		run := GinkgoT().TempDir()
		unit(run, "c-h1000/some-backend/r1", t0, 600, "done", vxmC1k)
		p := plan{scenarios: []string{"c:1000:2"}, backends: []string{"some-backend"}, paced: 300}
		out, err := report(run, p, t0, false, false, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("1 of 2 units done, 1 to go"))
		Expect(out).To(ContainSubstring("ETA: 10m – 10m"))
		Expect(out).NotTo(ContainSubstring("no basis"))
	})

	// Units set aside as superseded ran with another provenance: their times
	// must not enter the estimate.
	It("ignores superseded units", func() {
		run := GinkgoT().TempDir()
		unit(run, "c-h1000/vx-muro/r1", t0, 700, "done", vxmC1k)
		unit(run, "superseded/20261218T000000/c-h1000/vx-muro/r2", t0, 90000, "done", vxmC1k)
		unit(run, "superseded/c-h1000/vx-muro/r3", t0, 90000, "done", vxmC1k)
		recs, err := loadUnits(run)
		Expect(err).NotTo(HaveOccurred())
		Expect(recs).To(HaveLen(1))
		Expect(recs[0].seconds).To(Equal(float64(700)))
	})

	// Every end marker of scripts/compare.sh finishes a unit; only done gives
	// it a duration to estimate from.
	DescribeTable("counts a unit finished by its marker",
		func(marker string, timed int) {
			run := GinkgoT().TempDir()
			unit(run, "c-h1000/vx-muro/r1", t0, 600, marker, vxmC1k)
			p := plan{scenarios: []string{"c:1000:2"}, backends: []string{"vx-muro"}, paced: 300}
			out, err := report(run, p, t0, false, false, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring("1 of 2 units done, 1 to go"))
			Expect(out).To(ContainSubstring("based on %d finished units", timed))
		},
		Entry("done", "done", 1),
		Entry("failed", "failed", 0),
		Entry("guarded", "guarded", 0),
		Entry("skipped", "skipped", 0),
	)

	DescribeTable("refuses a malformed scenario",
		func(sc, want string) {
			p := plan{scenarios: []string{sc}, backends: []string{"vx-muro"}}
			_, err := report(GinkgoT().TempDir(), p, t0, false, false, false)
			Expect(err).To(MatchError(ContainSubstring(want)))
		},
		Entry("too few fields", "c:1000", `scenario "c:1000": want PROFILE:HOSTS:REPEATS`),
		Entry("repeats not a number", "c:1000:x", `scenario "c:1000:x": strconv.Atoi`),
		Entry("hosts not a number", "c:x:1", `scenario "c:x:1": strconv.Atoi`),
		Entry("ceiling hosts not a number", "rate:x", `scenario "rate:x": strconv.Atoi`),
	)

	// compare.sh moves a unit directory aside while status walks the run. The
	// FIFO holds the walk in the first unit until the second, already listed,
	// is gone.
	It("skips a unit moved during the walk", func() {
		run := GinkgoT().TempDir()
		unit(run, "a-h1000/vx-muro/r1", t0, 600, "done", "")
		unit(run, "c-h1000/vx-muro/r1", t0, 600, "done", vxmC1k)
		fifo := filepath.Join(run, "a-h1000/vx-muro/r1/compare.json")
		Expect(syscall.Mkfifo(fifo, 0o644)).To(Succeed())
		moved := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(moved)
			w, err := os.OpenFile(fifo, os.O_WRONLY, 0) // waits for the walk
			Expect(err).NotTo(HaveOccurred())
			Expect(os.Rename(filepath.Join(run, "c-h1000"), filepath.Join(GinkgoT().TempDir(), "gone"))).To(Succeed())
			_, err = w.WriteString(vxmC1k)
			Expect(err).NotTo(HaveOccurred())
			Expect(w.Close()).To(Succeed())
		}()
		recs, err := loadUnits(run)
		Eventually(moved).Should(BeClosed())
		Expect(err).NotTo(HaveOccurred())
		Expect(recs).To(HaveLen(1))
		Expect(recs[0].profile).To(Equal("a"))
	})

	// An attempt whose time is not known must not pass for one that took none.
	DescribeTable("fails on an attempt under noisy/ it cannot read",
		func(damage func(attempt string)) {
			run := GinkgoT().TempDir()
			unit(run, "c-h1000/vx-muro/r1", t0, 700, "done", vxmC1k)
			unit(run, "noisy/c-h1000/vx-muro/r1/20261218T000000", t0, 300, "done", vxmC1k)
			attempt := filepath.Join(run, "noisy/c-h1000/vx-muro/r1/20261218T000000")
			damage(attempt)
			_, err := loadUnits(run)
			Expect(err).To(MatchError(ContainSubstring(attempt)))
		},
		// Links to themselves, which root cannot read either.
		Entry("its start", func(attempt string) {
			Expect(os.Remove(filepath.Join(attempt, "versions.json"))).To(Succeed())
			Expect(os.Symlink("versions.json", filepath.Join(attempt, "versions.json"))).To(Succeed())
		}),
		Entry("its end", func(attempt string) {
			Expect(os.Remove(filepath.Join(attempt, "done"))).To(Succeed())
			Expect(os.Symlink("done", filepath.Join(attempt, "done"))).To(Succeed())
		}),
	)

	// A unit whose phase times are not known must not be extrapolated from as
	// if its phases took none.
	It("fails on a compare.json it cannot read", func() {
		run := GinkgoT().TempDir()
		unit(run, "c-h1000/vx-muro/r1", t0, 700, "done", "")
		// A link to itself, which root cannot read either.
		Expect(os.Symlink("compare.json", filepath.Join(run, "c-h1000/vx-muro/r1/compare.json"))).To(Succeed())
		_, err := loadUnits(run)
		Expect(err).To(MatchError(And(ContainSubstring("c-h1000/vx-muro/r1:"), ContainSubstring("compare.json"))))
	})

	It("does not estimate from a unit with no compare.json", func() {
		run := GinkgoT().TempDir()
		unit(run, "c-h1000/vx-muro/r1", t0, 700, "done", "")
		recs, err := loadUnits(run)
		Expect(err).NotTo(HaveOccurred())
		Expect(recs).To(BeEmpty())
	})

	// Reading a directory fails for want of permission, which root never lacks.
	It("fails on a noisy/ directory it cannot list", func() {
		if os.Getuid() == 0 {
			Skip("root can list every directory")
		}
		run := GinkgoT().TempDir()
		unit(run, "c-h1000/vx-muro/r1", t0, 700, "done", vxmC1k)
		noisy := filepath.Join(run, "noisy")
		Expect(os.Mkdir(noisy, 0o300)).To(Succeed())
		_, err := loadUnits(run)
		Expect(err).To(MatchError(fs.ErrPermission))
	})

	It("fails on a run directory that is not there", func() {
		_, err := loadUnits(filepath.Join(GinkgoT().TempDir(), "none"))
		Expect(err).To(MatchError(fs.ErrNotExist))
	})

	// The sizes are compare.sh's to define: status passes them.
	It("refuses a size ceiling without sizes", func() {
		p := plan{scenarios: []string{"size:10000"}, backends: []string{"vx-muro"}}
		_, err := report(GinkgoT().TempDir(), p, t0, false, false, false)
		Expect(err).To(MatchError(ContainSubstring(`scenario "size:10000": no -sizes`)))
	})

	It("names the unit whose compare.json is corrupt", func() {
		run := GinkgoT().TempDir()
		unit(run, "c-h1000/vx-muro/r1", t0, 600, "done", `{"fill":{"visible_seconds":`)
		_, err := loadUnits(run)
		Expect(err).To(MatchError(ContainSubstring("c-h1000/vx-muro/r1: unexpected end of JSON input")))
		_, err = report(run, plan{}, t0, false, false, false)
		Expect(err).To(MatchError(ContainSubstring("c-h1000/vx-muro/r1:")))
	})
})

var _ = Describe("compareeta's ETA with units it cannot estimate", func() {
	It("counts them apart and leaves them out of the ETA", func() {
		run := GinkgoT().TempDir()
		unit(run, "c-h1000/vx-muro/r1", t0, 600, "done", vxmC1k)
		p := plan{scenarios: []string{"c:1000:2", "a:1000:1"}, backends: []string{"vx-muro"}, paced: 300}
		out, err := report(run, p, t0.Add(time.Hour), false, false, false)
		Expect(err).NotTo(HaveOccurred())
		// c's second repeat alone, as long as its first.
		Expect(out).To(ContainSubstring("ETA: 10m – 10m (finish 2026-12-18 01:10 – 2026-12-18 01:10 UTC), plus 1 units with no basis yet\n"))
	})
})

// The flags are the plan the run executes: the tool has no default of its
// own for any of them.
var _ = Describe("the compareeta command", Ordered, func() {
	var bin, run string

	BeforeAll(func() {
		bin = filepath.Join(GinkgoT().TempDir(), "compareeta")
		out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "build: %s", out)
		run = GinkgoT().TempDir()
		unit(run, "c-h1000/vx-muro/r1", t0, 600, "done", vxmC1k)
	})

	// eta runs the tool with a whole plan, but each flag of change given its
	// value there, or left out when that is empty.
	eta := func(change map[string]string) (int, string) {
		flags := map[string]string{"-run": run, "-scenarios": "size:1000", "-backends": "vx-muro", "-paced": "5m",
			"-rates": "5,10", "-step": "3m", "-sizes": "1000,2000"}
		maps.Copy(flags, change)
		var args []string
		for name, value := range flags {
			if value != "" {
				args = append(args, name, value)
			}
		}
		out, err := exec.Command(bin, args...).CombinedOutput()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode(), string(out)
		}
		Expect(err).NotTo(HaveOccurred())
		return 0, string(out)
	}

	DescribeTable("requires the plan",
		func(flag string) {
			code, out := eta(map[string]string{flag: ""})
			Expect(code).To(Equal(2), "%s", out)
			Expect(out).To(ContainSubstring("are required"))
			Expect(out).To(ContainSubstring(flag))
		},
		Entry("the run", "-run"),
		Entry("the scenarios", "-scenarios"),
		Entry("the backends", "-backends"),
		Entry("the paced phase's length", "-paced"),
		Entry("the rates", "-rates"),
		Entry("the step", "-step"),
	)

	// The size ceiling's last estate is in the worst case only.
	It("reads sizes with spaces around them as the generator does", func() {
		code, spaced := eta(map[string]string{"-sizes": " 1000, 80000 "})
		Expect(code).To(BeZero(), "%s", spaced)
		code, plain := eta(map[string]string{"-sizes": "1000,80000"})
		Expect(code).To(BeZero(), "%s", plain)
		code, short := eta(map[string]string{"-sizes": "1000"})
		Expect(code).To(BeZero(), "%s", short)
		etaOf := func(s string) string {
			_, rest, ok := strings.Cut(s, "ETA: ")
			Expect(ok).To(BeTrue(), s)
			span, _, _ := strings.Cut(rest, " (")
			return span
		}
		Expect(etaOf(spaced)).To(Equal(etaOf(plain)))
		Expect(etaOf(spaced)).NotTo(Equal(etaOf(short)))
	})

	DescribeTable("refuses a size that does not parse, naming it",
		func(sizes, bad string) {
			code, out := eta(map[string]string{"-sizes": sizes})
			Expect(code).To(Equal(2), "%s", out)
			Expect(out).To(ContainSubstring(bad))
		},
		Entry("one among good ones", "40,80k", `"80k"`),
		Entry("the only one", "lots", `"lots"`),
		Entry("an empty one", "40,,80", `""`),
	)

	It("estimates a fresh run from the prior it is given", func() {
		code, out := eta(map[string]string{"-run": GinkgoT().TempDir(), "-scenarios": "c:1000:2", "-prior": run})
		Expect(code).To(BeZero(), "%s", out)
		Expect(out).To(ContainSubstring("ETA: 20m – 20m"))
		Expect(out).To(ContainSubstring("2 units estimated from run " + filepath.Base(run) + "'s durations (prior)"))
	})

	It("fails on a prior that is not there", func() {
		none := filepath.Join(GinkgoT().TempDir(), "none")
		code, out := eta(map[string]string{"-prior": none})
		Expect(code).To(Equal(1), "%s", out)
		Expect(out).To(ContainSubstring(none))
		Expect(out).NotTo(ContainSubstring("ETA"))
	})

	It("takes no sizes for a run without a size ceiling", func() {
		code, out := eta(map[string]string{"-scenarios": "c:1000:1", "-sizes": ""})
		Expect(code).To(BeZero(), "%s", out)
	})
})
