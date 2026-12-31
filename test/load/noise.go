package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Host noise: what else the machine did while a phase was measured. The
// container shares the host with processes outside it, so every phase
// records, as means over the phase:
//
//	external_cores  host busy CPU (/proc/stat) less the benchmark's own
//	                (the backends' process trees and the generator), in cores
//	swap_in/out     host swap traffic (/proc/vmstat pswpin, pswpout), MiB/s
//	disk_busy       the busiest whole disk's share of time doing I/O
//	                (/proc/diskstats), reported only
//
// A unit whose phase means exceed the limits is contaminated; the script
// waits for a quiet host and runs it again (scripts/compare.sh).

// NoiseSummary is a phase's host noise.
type NoiseSummary struct {
	Seconds       float64 `json:"seconds"`
	ExternalCores float64 `json:"external_cores"`
	SwapInMBs     float64 `json:"swap_in_mib_per_sec"`
	SwapOutMBs    float64 `json:"swap_out_mib_per_sec"`
	DiskBusy      float64 `json:"disk_busy_max"`
}

// hostCounters are the host-wide counters at one moment.
type hostCounters struct {
	busySeconds     float64 // user nice system irq softirq steal, all CPUs
	pswpin, pswpout float64 // pages
	ioMs            map[string]float64
}

// wholeDisk matches the block devices that are disks, not partitions or
// loop, RAM and device-mapper devices (whose I/O lands on a disk too).
var wholeDisk = regexp.MustCompile(`^(nvme[0-9]+n[0-9]+|mmcblk[0-9]+|(sd|vd|xvd|hd)[a-z]+)$`)

// readHostCounters reads procRoot/stat, vmstat and diskstats.
func readHostCounters(procRoot string) (hostCounters, error) {
	var c hostCounters
	stat, err := os.ReadFile(filepath.Join(procRoot, "stat"))
	if err != nil {
		return c, err
	}
	line, _, _ := strings.Cut(string(stat), "\n")
	f := strings.Fields(line)
	if len(f) < 9 || f[0] != "cpu" {
		return c, fmt.Errorf("%s/stat: no cpu line", procRoot)
	}
	for _, i := range []int{1, 2, 3, 6, 7, 8} {
		v, err := strconv.ParseFloat(f[i], 64)
		if err != nil {
			return c, fmt.Errorf("%s/stat: %w", procRoot, err)
		}
		c.busySeconds += v / 100 // USER_HZ
	}
	vm, err := os.ReadFile(filepath.Join(procRoot, "vmstat"))
	if err != nil {
		return c, err
	}
	found := 0
	for _, l := range strings.Split(string(vm), "\n") {
		name, val, ok := strings.Cut(l, " ")
		if !ok || (name != "pswpin" && name != "pswpout") {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
		if err != nil {
			return c, fmt.Errorf("%s/vmstat %s: %w", procRoot, name, err)
		}
		if name == "pswpin" {
			c.pswpin = v
		} else {
			c.pswpout = v
		}
		found++
	}
	if found != 2 {
		return c, fmt.Errorf("%s/vmstat: no pswpin and pswpout", procRoot)
	}
	ds, err := os.Open(filepath.Join(procRoot, "diskstats"))
	if err != nil {
		return c, err
	}
	defer func() { _ = ds.Close() }() // read-only
	c.ioMs = map[string]float64{}
	sc := bufio.NewScanner(ds)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 13 || !wholeDisk.MatchString(f[2]) {
			continue
		}
		v, err := strconv.ParseFloat(f[12], 64)
		if err != nil {
			return c, fmt.Errorf("%s/diskstats %s: %w", procRoot, f[2], err)
		}
		c.ioMs[f[2]] = v
	}
	return c, sc.Err()
}

// pageMiB is one page, the unit of pswpin and pswpout, in MiB.
var pageMiB = float64(os.Getpagesize()) / (1 << 20)

// noiseBetween is the noise from a to b over seconds, the benchmark having
// used benchB - benchA CPU seconds meanwhile.
func noiseBetween(a, b hostCounters, benchA, benchB, seconds float64) NoiseSummary {
	if seconds <= 0 {
		return NoiseSummary{}
	}
	n := NoiseSummary{
		Seconds:       round(seconds),
		ExternalCores: round(math.Max(0, (b.busySeconds-a.busySeconds)-(benchB-benchA)) / seconds),
		SwapInMBs:     round((b.pswpin - a.pswpin) * pageMiB / seconds),
		SwapOutMBs:    round((b.pswpout - a.pswpout) * pageMiB / seconds),
	}
	for dev, ms := range b.ioMs {
		if prev, ok := a.ioMs[dev]; ok {
			n.DiskBusy = math.Max(n.DiskBusy, round((ms-prev)/1000/seconds))
		}
	}
	return n
}

// noiseLimits are the quiet-host rule: a phase's mean external CPU at most
// maxCores and swap traffic (in + out) at most maxSwapMBs.
type noiseLimits struct{ maxCores, maxSwapMBs float64 }

// verdict names the phases over the limits ("" when all are quiet).
func (l noiseLimits) verdict(phases map[string]NoiseSummary) string {
	names := make([]string, 0, len(phases))
	for p := range phases {
		names = append(names, p)
	}
	slices.Sort(names)
	var over []string
	for _, p := range names {
		n := phases[p]
		if n.ExternalCores > l.maxCores {
			over = append(over, fmt.Sprintf("%s: %.2f external cores (limit %.2f)", p, n.ExternalCores, l.maxCores))
		}
		if swap := n.SwapInMBs + n.SwapOutMBs; swap > l.maxSwapMBs {
			over = append(over, fmt.Sprintf("%s: %.2f MiB/s swap traffic (limit %.2f)", p, swap, l.maxSwapMBs))
		}
	}
	return strings.Join(over, "; ")
}

// benchmarkCPU is the CPU seconds (user+system, reaped children included)
// of every process of the benchmark (benchTree): the backends' init
// processes and the generator are the roots (the generator's separate prober
// is among their descendants). Kernel work on their behalf (writeback,
// softirq) is not attributable and stays external.
func benchmarkCPU(procRoot string, roots []int, containers []string, guardExe string) (float64, error) {
	tree, err := benchTree(procRoot, roots, containers, guardExe)
	if err != nil {
		return 0, err
	}
	var ticks float64
	for _, e := range tree {
		ticks += e.ticks
	}
	return round(ticks / 100), nil
}

// benchCPUFunc is benchmarkCPU for this generator: the backends' roots and
// this process, the compare containers and this binary's guard.
func benchCPUFunc(roots []int) (func() (float64, error), error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("finding this binary, to count its guard: %w", err)
	}
	all := append(append([]int(nil), roots...), os.Getpid())
	return func() (float64, error) {
		return benchmarkCPU("/proc", all, compareContainers, self)
	}, nil
}

// compareContainers are scripts/compare.sh's container names.
var compareContainers = []string{"vxmc-vx-muro", "vxmc-openvoxdb", "vxmc-postgres"}

// noiseWindow is the start of a measured phase.
type noiseWindow struct {
	host  hostCounters
	bench float64
	at    time.Time
}

// startNoise begins a phase; benchCPU is the benchmark's CPU so far
// (benchCPUFunc).
func startNoise(benchCPU func() (float64, error)) (noiseWindow, error) {
	h, err := readHostCounters("/proc")
	if err != nil {
		return noiseWindow{}, err
	}
	b, err := benchCPU()
	if err != nil {
		return noiseWindow{}, err
	}
	return noiseWindow{host: h, bench: b, at: time.Now()}, nil
}

// end is the phase's noise.
func (w noiseWindow) end(benchCPU func() (float64, error)) (NoiseSummary, error) {
	h, err := readHostCounters("/proc")
	if err != nil {
		return NoiseSummary{}, err
	}
	b, err := benchCPU()
	if err != nil {
		return NoiseSummary{}, err
	}
	return noiseBetween(w.host, h, w.bench, b, time.Since(w.at).Seconds()), nil
}

// noiseFlags registers the quiet-host limits on fs.
func noiseFlags(fs *flag.FlagSet) *noiseLimits {
	l := &noiseLimits{}
	fs.Float64Var(&l.maxCores, "noise-max-cores", 1, "quiet host: most external CPU, in cores, a phase may see on average")
	fs.Float64Var(&l.maxSwapMBs, "noise-max-swap", 1, "quiet host: most host swap traffic (in + out, MiB/s) a phase may see on average")
	return l
}

// check refuses limits no phase can be judged by.
func (l noiseLimits) check() error {
	return errors.Join(
		checkRange("-noise-max-cores", l.maxCores, 0, math.MaxFloat64),
		checkRange("-noise-max-swap", l.maxSwapMBs, 0, math.MaxFloat64),
	)
}

// quietCmd waits until the host has been quiet (nothing of the benchmark
// running, so all busy CPU is external) for -window: consecutive -sample
// readings each under the limits. It prints every reading; it fails after
// -max-wait.
func quietCmd(args []string) error {
	fs := flag.NewFlagSet("quiet", flag.ExitOnError)
	sample := fs.Duration("sample", time.Minute, "length of each reading")
	window := fs.Duration("window", 15*time.Minute, "how long the host must stay quiet")
	maxWait := fs.Duration("max-wait", 12*time.Hour, "give up after this long")
	l := noiseFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *sample <= 0 || *window < *sample {
		return errors.New("quiet: -sample must be positive and -window at least -sample")
	}
	if err := l.check(); err != nil {
		return fmt.Errorf("quiet: %w", err)
	}
	return waitQuiet(func() (NoiseSummary, error) {
		w, err := startNoise(func() (float64, error) { return 0, nil })
		if err != nil {
			return NoiseSummary{}, err
		}
		time.Sleep(*sample)
		return w.end(func() (float64, error) { return 0, nil })
	}, *sample, *window, *maxWait, *l)
}

// waitQuiet takes readings, each of length every, until those under the
// limits since the last one over them add up to window; it prints every
// reading and fails after maxWait.
func waitQuiet(reading func() (NoiseSummary, error), every, window, maxWait time.Duration, l noiseLimits) error {
	deadline := time.Now().Add(maxWait)
	var quietFor time.Duration
	var sum NoiseSummary
	n := 0
	for quietFor < window {
		if time.Now().After(deadline) {
			return fmt.Errorf("quiet: the host was not quiet for %s within %s", window, maxWait)
		}
		s, err := reading()
		if err != nil {
			return err
		}
		verdict := l.verdict(map[string]NoiseSummary{"sample": s})
		state := "quiet"
		if verdict != "" {
			quietFor, sum, n, state = 0, NoiseSummary{}, 0, "noisy: "+verdict
		} else {
			quietFor += every
			sum.ExternalCores += s.ExternalCores
			sum.SwapInMBs += s.SwapInMBs
			sum.SwapOutMBs += s.SwapOutMBs
			sum.DiskBusy = math.Max(sum.DiskBusy, s.DiskBusy)
			n++
		}
		fmt.Printf("%s external %.2f cores, swap in %.2f out %.2f MiB/s, disk busy %.2f: %s (quiet for %s)\n",
			time.Now().Format("15:04:05"), s.ExternalCores, s.SwapInMBs, s.SwapOutMBs, s.DiskBusy, state, quietFor)
	}
	fmt.Printf("quiet window %s: mean external %.2f cores, swap in %.2f out %.2f MiB/s, disk busy max %.2f\n",
		window, sum.ExternalCores/float64(n), sum.SwapInMBs/float64(n), sum.SwapOutMBs/float64(n), sum.DiskBusy)
	return nil
}

// repeatMetric is one repeat's key metric and whether it was flagged noisy.
type repeatMetric struct {
	value float64
	noisy bool
}

// outliers are the repeats flagged noisy whose value is more than 30% from
// the median of the other repeats', sorted.
func outliers(units map[string]repeatMetric) []string {
	var out []string
	for name, u := range units {
		if !u.noisy {
			continue
		}
		var others []float64
		for o, v := range units {
			if o != name {
				others = append(others, v.value)
			}
		}
		if len(others) == 0 {
			continue
		}
		med := stat(others).Median
		if med > 0 && math.Abs(u.value-med)/med > 0.3 {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// outliersCmd prints the repeats of one scenario's backend to run once more:
// flagged noisy and more than 30% from their siblings' median in fill time
// or in paced p99 (the separate prober's 50-row collection when the profile
// collects, facts lookup otherwise). A repeat already rerun for this (an outlier-rerun
// marker) is not listed again.
func outliersCmd(args []string) error {
	fs := flag.NewFlagSet("outliers", flag.ExitOnError)
	dir := fs.String("dir", "", "the scenario's backend directory (<run>/<scenario>/<backend>)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir == "" {
		return errors.New("outliers: -dir is required")
	}
	names, err := repeatsToRerun(*dir)
	if err != nil {
		return err
	}
	for _, n := range names {
		fmt.Println(n)
	}
	return nil
}

// repeatsToRerun is outliersCmd's list for dir, sorted.
func repeatsToRerun(dir string) ([]string, error) {
	reps, err := filepath.Glob(filepath.Join(dir, "r*"))
	if err != nil {
		return nil, err
	}
	fill, p99 := map[string]repeatMetric{}, map[string]repeatMetric{}
	again := map[string]bool{}
	for _, rep := range reps {
		if !exists(filepath.Join(rep, "done")) {
			continue
		}
		c, err := readJSON(filepath.Join(rep, "compare.json"))
		if err != nil {
			return nil, err
		}
		name := filepath.Base(rep)
		again[name] = exists(filepath.Join(rep, "outlier-rerun"))
		noisy := false
		if v, ok := c["contaminated"].(string); ok && v != "" {
			noisy = true
		}
		if v, ok := field(c, "fill.visible_seconds"); ok {
			fill[name] = repeatMetric{v, noisy}
		}
		// The in-process prober's count says whether the profile collects;
		// the separate prober's p99 is the one compared.
		path := "paced.probe_collect_50_rows_separate_process.p99_ms"
		if n, ok := field(c, "paced.probe_collect_50_rows.n"); !ok || n == 0 {
			path = "paced.probe_facts.p99_ms"
		}
		if v, ok := field(c, path); ok {
			p99[name] = repeatMetric{v, noisy}
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, name := range append(outliers(fill), outliers(p99)...) {
		if !seen[name] && !again[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out, nil
}
