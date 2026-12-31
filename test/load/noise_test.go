package main

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

// writeHost writes the host-wide counters a noise reading uses: /proc/stat's
// cpu line, /proc/vmstat's swap counters and /proc/diskstats.
func writeHost(root string, user, system, idle, pswpin, pswpout int, ioMs map[string]int) {
	Expect(os.MkdirAll(root, 0o755)).To(Succeed())
	stat := "cpu  " + itoa(user) + " 0 " + itoa(system) + " " + itoa(idle) + " 0 0 0 0 0 0\ncpu0 1 0 1 1 0 0 0 0 0 0\n"
	vm := "nr_free_pages 1\npswpin " + itoa(pswpin) + "\npswpout " + itoa(pswpout) + "\n"
	var ds strings.Builder
	for dev, ms := range ioMs {
		// major minor name reads ... ; field 13 (index 12) is ms doing I/O.
		ds.WriteString("   8       0 " + dev + " 1 0 0 0 1 0 0 0 0 " + itoa(ms) + " 0 0 0 0 0 0 0\n")
	}
	for name, body := range map[string]string{"stat": stat, "vmstat": vm, "diskstats": ds.String()} {
		Expect(os.WriteFile(filepath.Join(root, name), []byte(body), 0o644)).To(Succeed())
	}
}

var _ = ginkgo.Describe("noiseBetween", func() {
	var ra, rb hostCounters

	ginkgo.BeforeEach(func() {
		a, b := ginkgo.GinkgoT().TempDir(), ginkgo.GinkgoT().TempDir()
		// A partition (sda1) and a loop device (loop0) are busier than any
		// disk, and left out.
		writeHost(a, 1000, 500, 10000, 100, 200, map[string]int{"sda": 1000, "nvme0n1": 500, "sda1": 0, "loop0": 0})
		// The pages that make 1 MiB/s over 10 s, whatever the page size.
		pages := 10 * (1 << 20) / os.Getpagesize()
		// 10 s later: 30 s of user and 10 s of system CPU host-wide (4 cores
		// busy), 1 MiB/s swapped in and 2 out, sda busy 5 s of the 10
		// (0.5), nvme0n1 1 s.
		writeHost(b, 4000, 1500, 20000, 100+pages, 200+2*pages, map[string]int{"sda": 6000, "nvme0n1": 1500, "sda1": 9000, "loop0": 9000})
		var err error
		ra, err = readHostCounters(a)
		Expect(err).NotTo(HaveOccurred())
		rb, err = readHostCounters(b)
		Expect(err).NotTo(HaveOccurred())
	})

	ginkgo.It("separates the host's noise from the benchmark's own CPU", func() {
		// The benchmark itself used 25 CPU seconds: 1.5 cores were someone
		// else's.
		n := noiseBetween(ra, rb, 100, 125, 10)
		Expect(n.ExternalCores).To(Equal(1.5), "external cores")
		Expect(n.SwapInMBs).To(Equal(1.0), "swap in MB/s")
		Expect(n.SwapOutMBs).To(Equal(2.0), "swap out MB/s")
		Expect(n.DiskBusy).To(Equal(0.5), "disk busy")
	})

	// The benchmark's CPU counted with children reaped mid-window can
	// exceed the host's delta: never negative.
	ginkgo.It("never reports negative external CPU", func() {
		n := noiseBetween(ra, rb, 0, 100, 10)
		Expect(n.ExternalCores).To(BeZero(), "external cores when the benchmark accounts for more than the host")
	})
})

var _ = ginkgo.Describe("noiseLimits.verdict", func() {
	l := noiseLimits{maxCores: 1, maxSwapMBs: 1}
	var phases map[string]NoiseSummary

	ginkgo.BeforeEach(func() {
		phases = map[string]NoiseSummary{
			"fill":  {ExternalCores: 0.4, SwapInMBs: 0.1, SwapOutMBs: 0.2},
			"paced": {ExternalCores: 0.9, SwapInMBs: 0, SwapOutMBs: 0},
		}
	})

	ginkgo.It("is empty for quiet phases", func() {
		Expect(l.verdict(phases)).To(BeEmpty(), "quiet phases")
	})

	ginkgo.It("names a phase over the CPU limit", func() {
		phases["settle"] = NoiseSummary{ExternalCores: 1.6}
		got := l.verdict(phases)
		Expect(got).To(ContainSubstring("settle"))
		Expect(got).To(ContainSubstring("1.6"))
	})

	// Swap traffic is in and out together.
	ginkgo.It("names a phase over the swap limit, in and out together", func() {
		phases["idle"] = NoiseSummary{SwapInMBs: 0.6, SwapOutMBs: 0.6}
		got := l.verdict(phases)
		Expect(got).To(ContainSubstring("idle"))
		Expect(got).To(ContainSubstring("swap"))
	})
})

// outliers: a repeat flagged noisy whose key metric is more than 30% from
// its siblings' median is rerun once; a quiet one, or one within 30%, is not.
var _ = ginkgo.Describe("outliers", func() {
	ginkgo.DescribeTable("picks the repeats to rerun",
		func(units map[string]repeatMetric, want []string) {
			Expect(strings.Join(outliers(units), ",")).To(Equal(strings.Join(want, ",")))
		},
		ginkgo.Entry("noisy and far", map[string]repeatMetric{
			"r1": {value: 100}, "r2": {value: 104}, "r3": {value: 150, noisy: true},
		}, []string{"r3"}),
		ginkgo.Entry("noisy but close", map[string]repeatMetric{
			"r1": {value: 100}, "r2": {value: 104}, "r3": {value: 120, noisy: true},
		}, nil),
		ginkgo.Entry("far but quiet", map[string]repeatMetric{
			"r1": {value: 100}, "r2": {value: 104}, "r3": {value: 200},
		}, nil),
		ginkgo.Entry("low counts too", map[string]repeatMetric{
			"r1": {value: 100}, "r2": {value: 104}, "r3": {value: 50, noisy: true},
		}, []string{"r3"}),
		ginkgo.Entry("one repeat", map[string]repeatMetric{"r1": {value: 100, noisy: true}}, nil),
	)
})

var _ = ginkgo.Describe("repeatsToRerun", func() {
	var dir string

	ginkgo.BeforeEach(func() {
		dir = ginkgo.GinkgoT().TempDir()
		unit := func(name, compare string, markers ...string) {
			d := filepath.Join(dir, name)
			Expect(os.MkdirAll(d, 0o755)).To(Succeed())
			for f, body := range map[string]string{"compare.json": compare, "done": ""} {
				Expect(os.WriteFile(filepath.Join(d, f), []byte(body), 0o644)).To(Succeed())
			}
			for _, m := range markers {
				Expect(os.WriteFile(filepath.Join(d, m), nil, 0o644)).To(Succeed())
			}
		}
		// Profile c (no collection): facts p99 is the paced metric.
		unit("r1", `{"fill":{"visible_seconds":100},"paced":{"probe_facts":{"n":10,"p99_ms":1}}}`)
		unit("r2", `{"fill":{"visible_seconds":102},"paced":{"probe_facts":{"n":10,"p99_ms":1.1}}}`)
		unit("r3", `{"fill":{"visible_seconds":101},"paced":{"probe_facts":{"n":10,"p99_ms":3}},"contaminated":"paced: 1.6 external cores"}`)
	})

	ginkgo.It("reruns a noisy repeat whose paced p99 is far from its siblings'", func() {
		got, err := repeatsToRerun(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Join(got, ",")).To(Equal("r3"), "rerun (noisy, paced p99 far from its siblings')")
	})

	// Profiles that collect are judged on the separate prober, so a repeat
	// far out only in the generator's own prober is not run again.
	ginkgo.It("takes the paced p99 from the separate-process prober", func() {
		dir = ginkgo.GinkgoT().TempDir()
		for name, p99 := range map[string][2]string{"r1": {"1", "1"}, "r2": {"1", "1"}, "r3": {"9", "1"}, "r4": {"1", "9"}} {
			put(dir, name, "done", "")
			put(dir, name, "compare.json", `{"paced":{"probe_collect_50_rows":{"n":10,"p99_ms":`+p99[0]+`},
				"probe_collect_50_rows_separate_process":{"n":10,"p99_ms":`+p99[1]+`}},"contaminated":"paced: 1.6 external cores"}`)
		}
		got, err := repeatsToRerun(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal([]string{"r4"}))
	})

	// Already rerun once for this: not again.
	ginkgo.It("does not rerun a repeat again after an outlier rerun", func() {
		Expect(os.WriteFile(filepath.Join(dir, "r3", "outlier-rerun"), nil, 0o644)).To(Succeed())
		got, err := repeatsToRerun(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(BeEmpty(), "rerun after an outlier rerun")
	})
})

// The noise accounting finds the containers' conmon by the names
// scripts/compare.sh gives them.
var _ = ginkgo.Describe("compareContainers", func() {
	ginkgo.It("are scripts/compare.sh's container names", func() {
		script, err := os.ReadFile("../../scripts/compare.sh")
		Expect(err).NotTo(HaveOccurred())
		var names []string
		for _, m := range regexp.MustCompile(`\bctr_\w+=([\w.-]+)`).FindAllStringSubmatch(string(script), -1) {
			names = append(names, m[1])
		}
		Expect(names).To(ConsistOf(compareContainers))
	})
})

// benchmarkCPU sums, once each, every process of the benchmark: the given
// roots (the backends' init processes and the generator) with their
// descendants (the separate prober is the generator's child), the
// containers' conmon, and the guard; a process outside them (the host's) is
// not counted.
var _ = ginkgo.Describe("benchmarkCPU", func() {
	ginkgo.It("sums each benchmark process once and leaves out the host's", func() {
		root := ginkgo.GinkgoT().TempDir()
		proc := func(pid, ppid int, comm, cmdline string, ticks int) {
			dir := filepath.Join(root, itoa(pid))
			Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
			stat := itoa(pid) + " (" + comm + ") S " + itoa(ppid) + " 1 1 0 -1 0 0 0 0 0 " + itoa(ticks) + " 0 0 0 20 0 1 0 0\n"
			for name, body := range map[string]string{
				"stat":    stat,
				"comm":    comm + "\n",
				"cmdline": strings.ReplaceAll(cmdline, " ", "\x00") + "\x00",
			} {
				Expect(os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644)).To(Succeed())
			}
		}
		proc(10, 1, "load", "/run/bin/load compare -dir x", 100)                    // the generator
		proc(11, 10, "load", "/run/bin/load probe -dir x", 50)                      // its separate prober
		proc(20, 1, "conmon", "/usr/bin/conmon --api-version 1 -n vxmc-vx-muro", 7) // the container's conmon
		proc(21, 20, "vx-muro", "/usr/local/bin/vx-muro serve", 400)                // the backend (also a root)
		proc(30, 1, "load", "/run/bin/load guard -path /tmp", 3)                    // the guard
		proc(40, 1, "gopls", "gopls", 9999)                                         // the host's
		proc(41, 1, "conmon", "/usr/bin/conmon -n other", 5)                        // another container's
		proc(42, 1, "grep", "grep /run/bin/load guard notes.txt", 800)              // names the guard, is not it
		proc(43, 1, "load", "/opt/run/bin/load guard", 900)                         // another path's guard
		got, err := benchmarkCPU(root, []int{21, 10}, []string{"vxmc-vx-muro", "vxmc-postgres"}, "/run/bin/load")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(float64(100+50+7+400+3)/100), "benchmark CPU seconds (each process once)")
	})
})

// The wait succeeds only after a whole window of quiet readings in a row.
var _ = ginkgo.Describe("waitQuiet", func() {
	limits := noiseLimits{maxCores: 1, maxSwapMBs: 1}
	// samples gives the readings of pattern, q(uiet) or n(oisy), in turn,
	// counting those taken; past the pattern it fails.
	samples := func(pattern string, taken *int) func() (NoiseSummary, error) {
		return func() (NoiseSummary, error) {
			if *taken == len(pattern) {
				return NoiseSummary{}, errors.New("no more readings")
			}
			*taken++
			if pattern[*taken-1] == 'n' {
				return NoiseSummary{ExternalCores: 2}, nil
			}
			return NoiseSummary{}, nil
		}
	}

	ginkgo.DescribeTable("counts quiet time from the last noisy reading",
		func(pattern string, needed int) {
			taken := 0
			Expect(waitQuiet(samples(pattern, &taken), time.Minute, 3*time.Minute, testenv.Patience, limits)).To(Succeed())
			Expect(taken).To(Equal(needed))
		},
		ginkgo.Entry("quiet throughout", "qqqq", 3),
		ginkgo.Entry("quiet, noisy, quiet", "qqnqqqq", 6),
		ginkgo.Entry("noisy first", "nnqqq", 5),
	)

	ginkgo.It("fails when a reading does", func() {
		taken := 0
		Expect(waitQuiet(samples("qq", &taken), time.Minute, 3*time.Minute, testenv.Patience, limits)).To(MatchError("no more readings"))
	})

	ginkgo.It("gives up after the longest wait", func() {
		taken := 0
		Expect(waitQuiet(samples("qqq", &taken), time.Minute, 3*time.Minute, -time.Second, limits)).To(MatchError(ContainSubstring("was not quiet")))
		Expect(taken).To(BeZero())
	})
})
