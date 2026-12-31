package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

const gib = 1 << 30

var _ = ginkgo.Describe("guardLimits.violation", func() {
	l := guardLimits{minFree: 250 * gib, minAvailable: 12 * gib, maxSwapGrowth: 2 * gib}
	base := guardSample{free: 900 * gib, available: 40 * gib, swapUsed: 10 * gib, unitSwap: 1 * gib}

	// want is "" or a prefix of the reason.
	ginkgo.DescribeTable("names the limit a sample crosses",
		func(s guardSample, want string) {
			got := l.violation(s, base)
			if want == "" {
				Expect(got).To(BeEmpty())
			} else {
				Expect(got).To(HavePrefix(want))
			}
		},
		ginkgo.Entry("all fine", guardSample{free: 300 * gib, available: 20 * gib, swapUsed: 11 * gib, unitSwap: 2 * gib}, ""),
		ginkgo.Entry("disk", guardSample{free: 249 * gib, available: 20 * gib, swapUsed: 10 * gib, unitSwap: 1 * gib}, "disk:"),
		ginkgo.Entry("memory", guardSample{free: 300 * gib, available: 12*gib - 1, swapUsed: 10 * gib, unitSwap: 1 * gib}, "memory:"),
		ginkgo.Entry("unit swap", guardSample{free: 300 * gib, available: 20 * gib, swapUsed: 10 * gib, unitSwap: 3*gib + 1}, "swap:"),
		// The host's swap growing (processes outside the benchmark) is
		// recorded, not a stop.
		ginkgo.Entry("host swap only", guardSample{free: 300 * gib, available: 20 * gib, swapUsed: 20 * gib, unitSwap: 1 * gib}, ""),
		ginkgo.Entry("unit swap shrank", guardSample{free: 300 * gib, available: 20 * gib, swapUsed: 1 * gib, unitSwap: 0}, ""),
		ginkgo.Entry("at the limits", guardSample{free: 250 * gib, available: 12 * gib, swapUsed: 10 * gib, unitSwap: 3 * gib}, ""),
	)
})

// unitSwap sums VmSwap over the benchmark's processes: the given roots (the
// unit's shell, which runs the generator) and the unit's containers, found
// by their conmon (-n NAME), each with every descendant.
var _ = ginkgo.Describe("unitSwap", func() {
	ginkgo.It("sums VmSwap over the unit's processes only", func() {
		root := ginkgo.GinkgoT().TempDir()
		proc := func(pid, ppid int, comm, cmdline string, swapKB int) {
			dir := filepath.Join(root, itoa(pid))
			Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
			stat := itoa(pid) + " (" + comm + ") S " + itoa(ppid) + " 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 0\n"
			for name, body := range map[string]string{
				"stat":    stat,
				"comm":    comm + "\n",
				"cmdline": strings.ReplaceAll(cmdline, " ", "\x00") + "\x00",
				"status":  "Name:\t" + comm + "\nVmSwap:\t" + itoa(swapKB) + " kB\n",
			} {
				Expect(os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644)).To(Succeed())
			}
		}
		proc(100, 1, "bash", "bash scripts/compare.sh", 1) // the unit's shell
		proc(101, 100, "load", "load compare -dir x", 10)  // the generator
		proc(200, 1, "conmon", "/usr/bin/conmon --api-version 1 -c abc -n vxmc-postgres -u abc", 0)
		proc(201, 200, "postgres", "postgres", 1000)              // container init
		proc(202, 201, "postgres", "postgres: checkpointer", 100) // its child
		proc(300, 1, "conmon", "/usr/bin/conmon --api-version 1 -c def -n other-ctr -u def", 0)
		proc(301, 300, "java", "java", 5000) // another container: not ours
		proc(400, 1, "gopls", "gopls", 7000) // the host's
		got, err := unitSwap(root, []int{100}, []string{"vxmc-vx-muro", "vxmc-openvoxdb", "vxmc-postgres"})
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(uint64(1+10+1000+100) * 1024))
	})
})

var _ = ginkgo.Describe("readMeminfo", func() {
	var p string

	ginkgo.BeforeEach(func() {
		p = filepath.Join(ginkgo.GinkgoT().TempDir(), "meminfo")
	})

	ginkgo.It("reads MemAvailable and the swap in use", func() {
		body := "MemTotal:       65000000 kB\nMemFree:         7000000 kB\nMemAvailable:   39000000 kB\nSwapTotal:      32000000 kB\nSwapFree:       21000000 kB\n"
		Expect(os.WriteFile(p, []byte(body), 0o644)).To(Succeed())
		avail, swapUsed, err := readMeminfo(p)
		Expect(err).NotTo(HaveOccurred())
		Expect(avail).To(BeEquivalentTo(39000000*1024), "available")
		Expect(swapUsed).To(BeEquivalentTo(11000000*1024), "swap used")
	})

	ginkgo.It("refuses meminfo without MemAvailable", func() {
		Expect(os.WriteFile(p, []byte("MemTotal: 1 kB\n"), 0o644)).To(Succeed())
		_, _, err := readMeminfo(p)
		Expect(err).To(HaveOccurred())
	})
})

var _ = ginkgo.Describe("parseBytes", func() {
	ginkgo.DescribeTable("parses a size",
		func(in string, want uint64) {
			got, err := parseBytes(in)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(want))
		},
		ginkgo.Entry(`"250G"`, "250G", uint64(250*gib)),
		ginkgo.Entry(`"12g"`, "12g", uint64(12*gib)),
		ginkgo.Entry(`"2048M"`, "2048M", uint64(2*gib)),
		ginkgo.Entry(`"1024K"`, "1024K", uint64(1<<20)),
		ginkgo.Entry(`"7"`, "7", uint64(7)),
		ginkgo.Entry("the largest G count", "17179869183G", uint64(17179869183)<<30),
	)

	ginkgo.DescribeTable("refuses a malformed size",
		func(in string) {
			_, err := parseBytes(in)
			Expect(err).To(HaveOccurred(), "parseBytes(%q): no error", in)
		},
		ginkgo.Entry(`""`, ""),
		ginkgo.Entry(`"G"`, "G"),
		ginkgo.Entry(`"-1G"`, "-1G"),
		ginkgo.Entry(`"1T"`, "1T"),
		ginkgo.Entry(`"1.5G"`, "1.5G"),
		ginkgo.Entry("one G over the largest", "17179869184G"),
		ginkgo.Entry("a K count that overflows", "18446744073709551615K"),
		ginkgo.Entry("an M count that overflows", "18446744073709551615M"),
	)
})

// diskPlan estimates a unit's peak disk use from the run's finished units of
// the same backend and profile, scaled by hosts (by hosts² for profile a,
// whose catalogs each hold every host's Sshkey).
var _ = ginkgo.Describe("diskPlan", ginkgo.Ordered, func() {
	var run string

	ginkgo.BeforeAll(func() {
		run = ginkgo.GinkgoT().TempDir()
		peak := func(rel string, bytes uint64) {
			dir := filepath.Join(run, rel)
			Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
			b, err := json.Marshal(guardReport{PeakUsedBytes: bytes})
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(dir, "guard.json"), b, 0o644)).To(Succeed())
		}
		peak("c-h1000/openvoxdb/r1", 2*gib)
		peak("c-h1000/openvoxdb/r2", 3*gib) // the largest repeat counts
		peak("c-h10000/vx-muro/r1", 5*gib)
		peak("a-h1000/openvoxdb/r1", 4*gib)
	})

	ginkgo.DescribeTable("estimates the unit's peak disk use",
		func(backend, profile string, hosts int, want uint64) {
			got, err := diskPlan(run, backend, profile, hosts)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(want), "%s %s %d: bytes", backend, profile, hosts)
		},
		ginkgo.Entry("openvoxdb c 10000", "openvoxdb", "c", 10000, uint64(30*gib*12/10)),  // 3 GiB x 10, with 20% margin
		ginkgo.Entry("vx-muro c 20000", "vx-muro", "c", 20000, uint64(10*gib*12/10)),      // from the 10,000-host unit
		ginkgo.Entry("openvoxdb a 10000", "openvoxdb", "a", 10000, uint64(400*gib*12/10)), // hosts squared
		ginkgo.Entry("vx-muro-queued c 10000", "vx-muro-queued", "c", 10000, uint64(0)),   // no basis: unknown
		ginkgo.Entry("openvoxdb b 1000", "openvoxdb", "b", 1000, uint64(0)),
	)
})

// A guard that can no longer sample ends, with the error in its report. It
// crossed no limit, so the report names none.
var _ = ginkgo.Describe("guard sampling error", func() {
	ginkgo.It("stops the watch with the error", func() {
		calls := 0
		ctx, cancel := context.WithTimeout(context.Background(), testenv.Patience)
		defer cancel()
		rep := watchMachine(ctx, time.Millisecond, guardLimits{}, guardSample{free: 2}, func() (guardSample, error) {
			calls++
			if calls > 1 {
				return guardSample{}, errors.New("statfs: gone")
			}
			return guardSample{free: 1}, nil
		})
		Expect(rep.Error).To(Equal("statfs: gone"))
		Expect(rep.Stopped).To(BeEmpty(), "the limit crossed")
		Expect(rep.Samples).To(Equal(1), "samples taken")
		Expect(rep.PeakUsedBytes).To(Equal(uint64(1)), "peak of the samples before the error")
	})
})

// buildLoad builds this command and returns its path.
func buildLoad() string {
	bin := filepath.Join(ginkgo.GinkgoT().TempDir(), "load")
	out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "build: %s", out)
	return bin
}

// awaitSampling waits until the guard pid is past its first reading of the
// machine. The guard says nothing until it ends, but each reading reads two
// files of every process, in a few read calls each. Twenty calls a process are
// therefore more than the first reading, which it takes before it samples.
func awaitSampling(pid int) {
	procs, err := filepath.Glob("/proc/[0-9]*")
	Expect(err).NotTo(HaveOccurred())
	Eventually(func() int { return readCalls(pid) }).WithTimeout(testenv.Patience).
		WithPolling(10*time.Millisecond).Should(BeNumerically(">", 20*len(procs)), "the guard never sampled")
}

// A guard stop exits 3, which makes scripts/compare.sh stop the unit, rather
// than ending 1 and leaving the unit running unguarded.
var _ = ginkgo.Describe("guard stop", func() {
	ginkgo.It("exits 3 with the reason in the report", func() {
		dir := ginkgo.GinkgoT().TempDir()
		bin := buildLoad()
		report := filepath.Join(dir, "guard.json")
		// A floor no disk meets: the first sample crosses it.
		cmd := exec.Command(bin, "guard", "-path", dir, "-report", report, "-every", "10ms",
			"-min-free", "1000000000G", "-min-available", "0")
		var stderr strings.Builder
		cmd.Stderr = &stderr
		Expect(cmd.Start()).To(Succeed())
		timer := time.AfterFunc(testenv.Patience, func() { _ = cmd.Process.Kill() })
		defer timer.Stop()
		err := cmd.Wait()
		var ee *exec.ExitError
		Expect(errors.As(err, &ee)).To(BeTrue(), "guard ended %v, want exit status 3; stderr %q", err, stderr.String())
		Expect(ee.ExitCode()).To(Equal(3), "guard ended %v; stderr %q", err, stderr.String())
		b, err := os.ReadFile(report)
		Expect(err).NotTo(HaveOccurred())
		var rep guardReport
		Expect(json.Unmarshal(b, &rep)).To(Succeed())
		Expect(rep.Stopped).To(HavePrefix("disk:"), "report's stopped reason")
		Expect(stderr.String()).To(ContainSubstring("disk:"), "stderr")
	})
})

// How a guard ends beside a unit that no limit stops: scripts/compare.sh sends
// it SIGTERM, takes status 0 for a unit that ran guarded throughout, and
// diskPlan reads the peak from the report.
var _ = ginkgo.Describe("guard of a unit that ends", func() {
	ginkgo.It("exits 0 on SIGTERM with a report that names no limit", func() {
		dir := ginkgo.GinkgoT().TempDir()
		bin := buildLoad()
		report := filepath.Join(dir, "guard.json")
		// Limits no machine crosses.
		cmd := exec.Command(bin, "guard", "-path", dir, "-report", report, "-every", "10ms",
			"-min-free", "0", "-min-available", "0", "-max-swap-growth", "17179869183G")
		var stderr strings.Builder
		cmd.Stderr = &stderr
		Expect(cmd.Start()).To(Succeed())
		timer := time.AfterFunc(testenv.Patience, func() { _ = cmd.Process.Kill() })
		defer timer.Stop()
		awaitSampling(cmd.Process.Pid)
		Expect(cmd.Process.Signal(syscall.SIGTERM)).To(Succeed())
		Expect(cmd.Wait()).To(Succeed(), "stderr %q", stderr.String())
		b, err := os.ReadFile(report)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(b)).NotTo(ContainSubstring(`"stopped"`))
		var rep guardReport
		Expect(json.Unmarshal(b, &rep)).To(Succeed())
		Expect(rep.Stopped).To(BeEmpty())
		Expect(rep.Samples).To(BeNumerically(">", 0), "samples taken")
		Expect(rep.StartFreeBytes).To(BeNumerically(">", 0), "free space at the start")
	})
})

// scripts/compare.sh takes status 3 with a limit in the report for a unit that
// is finished, and any other failure for one to run again.
var _ = ginkgo.Describe("guard that can no longer sample", func() {
	ginkgo.It("exits 1 with the error, and no limit, in the report", func() {
		dir := ginkgo.GinkgoT().TempDir()
		bin := buildLoad()
		report := filepath.Join(dir, "guard.json")
		data := filepath.Join(dir, "data")
		Expect(os.Mkdir(data, 0o700)).To(Succeed())
		cmd := exec.Command(bin, "guard", "-path", data, "-report", report, "-every", "10ms",
			"-min-free", "0", "-min-available", "0", "-max-swap-growth", "17179869183G")
		var stderr strings.Builder
		cmd.Stderr = &stderr
		Expect(cmd.Start()).To(Succeed())
		timer := time.AfterFunc(testenv.Patience, func() { _ = cmd.Process.Kill() })
		defer timer.Stop()
		awaitSampling(cmd.Process.Pid)
		Expect(os.Remove(data)).To(Succeed())
		err := cmd.Wait()
		var ee *exec.ExitError
		Expect(errors.As(err, &ee)).To(BeTrue(), "guard ended %v; stderr %q", err, stderr.String())
		Expect(ee.ExitCode()).To(Equal(1), "stderr %q", stderr.String())
		Expect(stderr.String()).To(ContainSubstring("statfs " + data))
		b, err := os.ReadFile(report)
		Expect(err).NotTo(HaveOccurred())
		var rep guardReport
		Expect(json.Unmarshal(b, &rep)).To(Succeed())
		Expect(rep.Error).To(ContainSubstring("statfs " + data))
		Expect(rep.Stopped).To(BeEmpty())
		Expect(rep.Samples).To(BeNumerically(">", 0), "samples taken")
	})
})

// readCalls is how many read calls the process pid has made.
func readCalls(pid int) int {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "io"))
	Expect(err).NotTo(HaveOccurred())
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "syscr: "); ok {
			n, err := strconv.Atoi(v)
			Expect(err).NotTo(HaveOccurred())
			return n
		}
	}
	ginkgo.Fail("no syscr in " + string(b))
	return 0
}

// scripts/compare.sh checks the limits it was given before its first unit.
var _ = ginkgo.Describe("guard -check", func() {
	ginkgo.It("accepts the limits a guard would start with", func() {
		Expect(guardCmd([]string{"-min-free", "8G", "-min-available", "12g", "-max-swap-growth", "0", "-check"})).To(Succeed())
	})

	ginkgo.DescribeTable("names the limit it cannot read",
		func(limit, value string) {
			err := guardCmd([]string{limit, value, "-check"})
			Expect(err).To(MatchError(And(ContainSubstring(limit), ContainSubstring(strconv.Quote(value)))))
		},
		ginkgo.Entry("free space", "-min-free", "12GB"),
		ginkgo.Entry("available memory", "-min-available", "1.5G"),
		ginkgo.Entry("swap growth", "-max-swap-growth", ""),
	)

	ginkgo.It("is needed to leave out the path and the report", func() {
		Expect(guardCmd([]string{"-min-free", "8G"})).To(MatchError(ContainSubstring("-path and -report are required")))
	})
})
