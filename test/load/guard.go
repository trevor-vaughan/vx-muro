package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The machine's guard (scripts/compare.sh starts `load guard` beside every
// unit): a unit is stopped, and recorded as stopped by the guard rather than
// as a failure of its backend, before it can fill the disk or push the
// machine into memory pressure. `load diskplan` estimates a unit's disk
// need beforehand so that a unit that would cross the disk limit is skipped.

// guardLimits are what the guard keeps: free space on the data
// filesystem, MemAvailable, and how much swap use may grow in a unit.
type guardLimits struct{ minFree, minAvailable, maxSwapGrowth uint64 }

// guardSample is one reading of the machine: free space on the data
// filesystem, MemAvailable, the host's swap in use (recorded only: host
// processes outside the benchmark grow it on their own, ~0.7 GB an hour
// here) and the swap the benchmark's own processes use (unitSwap).
type guardSample struct{ free, available, swapUsed, unitSwap uint64 }

func gbString(n uint64) string { return fmt.Sprintf("%.1f GB", float64(n)/1e9) }

// violation names the first limit s crosses, or "" for none; base is the
// reading at the unit's start (the benchmark's swap growth is measured from
// it).
func (l guardLimits) violation(s, base guardSample) string {
	switch {
	case s.free < l.minFree:
		return fmt.Sprintf("disk: %s free, below %s", gbString(s.free), gbString(l.minFree))
	case s.available < l.minAvailable:
		return fmt.Sprintf("memory: %s available, below %s", gbString(s.available), gbString(l.minAvailable))
	case s.unitSwap > base.unitSwap && s.unitSwap-base.unitSwap > l.maxSwapGrowth:
		return fmt.Sprintf("swap: the benchmark's processes' swap grew by %s, more than %s",
			gbString(s.unitSwap-base.unitSwap), gbString(l.maxSwapGrowth))
	}
	return ""
}

// readMeminfo returns MemAvailable and swap in use (SwapTotal - SwapFree)
// from a /proc/meminfo file, in bytes.
func readMeminfo(path string) (available, swapUsed uint64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = f.Close() }() // read-only: nothing to flush
	v := map[string]uint64{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		name, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		kb, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
		if err != nil {
			continue
		}
		v[name] = kb * 1024
	}
	if err := sc.Err(); err != nil {
		return 0, 0, err
	}
	for _, k := range []string{"MemAvailable", "SwapTotal", "SwapFree"} {
		if _, ok := v[k]; !ok {
			return 0, 0, fmt.Errorf("%s: no %s", path, k)
		}
	}
	return v["MemAvailable"], v["SwapTotal"] - v["SwapFree"], nil
}

// diskFree is the space an unprivileged user can still write on the
// filesystem holding path.
func diskFree(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", path, err)
	}
	return st.Bavail * uint64(st.Bsize), nil
}

func sampleMachine(path string, roots []int, containers []string) (guardSample, error) {
	free, err := diskFree(path)
	if err != nil {
		return guardSample{}, err
	}
	avail, swap, err := readMeminfo("/proc/meminfo")
	if err != nil {
		return guardSample{}, err
	}
	unit, err := unitSwap("/proc", roots, containers)
	if err != nil {
		return guardSample{}, err
	}
	return guardSample{free: free, available: avail, swapUsed: swap, unitSwap: unit}, nil
}

// unitSwap sums VmSwap over the benchmark's processes, read from procRoot:
// every process under roots (the unit's shell, which runs the generator)
// and under the conmon of each named container (benchTree). Processes that
// exit while being read are left out.
func unitSwap(procRoot string, roots []int, containers []string) (uint64, error) {
	tree, err := benchTree(procRoot, roots, containers, "")
	if err != nil {
		return 0, err
	}
	var total uint64
	for p := range tree {
		kb, err := vmSwapKB(filepath.Join(procRoot, strconv.Itoa(p), "status"))
		if vanished(err) {
			continue
		}
		if err != nil {
			return 0, err
		}
		total += kb * 1024
	}
	return total, nil
}

// vmSwapKB reads the VmSwap line of a /proc/<pid>/status (0 for a kernel
// thread, which has none).
func vmSwapKB(path string) (uint64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(line, "VmSwap:"); ok {
			return strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
		}
	}
	return 0, nil
}

// parseBytes reads a byte count with an optional K, M or G suffix (powers
// of 1024).
func parseBytes(s string) (uint64, error) {
	digits, mult := s, uint64(1)
	if s != "" {
		switch s[len(s)-1] {
		case 'K', 'k':
			mult = 1 << 10
		case 'M', 'm':
			mult = 1 << 20
		case 'G', 'g':
			mult = 1 << 30
		}
		if mult > 1 {
			digits = s[:len(s)-1]
		}
	}
	n, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("byte count %q: want digits with an optional K, M or G", s)
	}
	if n > math.MaxUint64/mult {
		return 0, fmt.Errorf("byte count %q: too large", s)
	}
	return n * mult, nil
}

// guardReport is what a guard saw over a unit, written to its -report file.
type guardReport struct {
	// Stopped names the limit crossed ("" when none was).
	Stopped string `json:"stopped,omitempty"`
	// Error is why the guard could no longer sample ("" when it could): no
	// limit was crossed, and what the unit did unguarded is not known.
	Error string `json:"error,omitempty"`
	// PeakUsedBytes is the most disk the unit took: free space at its
	// start less the least free space seen (other writers on the
	// filesystem count too, so it is an upper bound).
	PeakUsedBytes     uint64 `json:"peak_used_bytes"`
	MinAvailableBytes uint64 `json:"min_available_bytes"`
	// MaxUnitSwapGrowthBytes is the benchmark's processes' swap growth
	// (the enforced limit); MaxHostSwapGrowthBytes the host's, reported
	// only.
	MaxUnitSwapGrowthBytes uint64 `json:"max_unit_swap_growth_bytes"`
	MaxHostSwapGrowthBytes uint64 `json:"max_host_swap_growth_bytes"`
	StartFreeBytes         uint64 `json:"start_free_bytes"`
	StartAvailableBytes    uint64 `json:"start_available_bytes"`
	StartSwapUsedBytes     uint64 `json:"start_swap_used_bytes"`
	Samples                int    `json:"samples"`
	SampleIntervalSecond   int    `json:"sample_interval_seconds"`
}

// watchMachine samples every interval until ctx ends, a limit is crossed or
// sampling fails, and reports what it saw since base.
func watchMachine(ctx context.Context, every time.Duration, l guardLimits, base guardSample, sample func() (guardSample, error)) guardReport {
	rep := guardReport{StartFreeBytes: base.free, StartAvailableBytes: base.available, StartSwapUsedBytes: base.swapUsed,
		MinAvailableBytes: base.available, SampleIntervalSecond: int(every.Seconds())}
	minFreeSeen := base.free
	t := time.NewTicker(every)
	defer t.Stop()
	for ctx.Err() == nil && rep.Stopped == "" {
		select {
		case <-ctx.Done():
		case <-t.C:
		}
		s, err := sample()
		if err != nil {
			// A guard that cannot sample guards nothing: end the watch.
			rep.Error = err.Error()
			break
		}
		rep.Samples++
		minFreeSeen = min(minFreeSeen, s.free)
		rep.MinAvailableBytes = min(rep.MinAvailableBytes, s.available)
		if s.unitSwap > base.unitSwap {
			rep.MaxUnitSwapGrowthBytes = max(rep.MaxUnitSwapGrowthBytes, s.unitSwap-base.unitSwap)
		}
		if s.swapUsed > base.swapUsed {
			rep.MaxHostSwapGrowthBytes = max(rep.MaxHostSwapGrowthBytes, s.swapUsed-base.swapUsed)
		}
		rep.Stopped = l.violation(s, base)
	}
	if base.free > minFreeSeen {
		rep.PeakUsedBytes = base.free - minFreeSeen
	}
	return rep
}

// guardCmd samples the machine every interval until SIGTERM (the unit
// ended), until a limit is crossed or until sampling fails; it then writes
// -report. A crossed limit exits with status 3, a sampling failure with an
// error (status 1): the script stops the unit on either, but only the first
// finishes it. With -check it only reads the limits: scripts/compare.sh
// does so before its first unit.
func guardCmd(args []string) error {
	fs := flag.NewFlagSet("guard", flag.ExitOnError)
	path := fs.String("path", "", "a path on the filesystem the unit writes its data to")
	report := fs.String("report", "", "where to write the guard's report (JSON)")
	minFree := fs.String("min-free", "8G", "least free space to leave on that filesystem")
	minAvail := fs.String("min-available", "12G", "least MemAvailable to leave")
	maxSwap := fs.String("max-swap-growth", "2G", "most the benchmark's processes' swap may grow during the unit")
	pids := fs.String("pids", "", "comma-separated root processes of the benchmark (the unit's shell)")
	containers := fs.String("containers", "", "comma-separated names of the unit's containers")
	every := fs.Duration("every", 3*time.Second, "sampling interval")
	check := fs.Bool("check", false, "only check that the limits can be read, and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*check && (*path == "" || *report == "" || *every <= 0) {
		return errors.New("guard: -path and -report are required and -every must be positive")
	}
	var l guardLimits
	var err error
	if l.minFree, err = parseBytes(*minFree); err != nil {
		return fmt.Errorf("guard: -min-free: %w", err)
	}
	if l.minAvailable, err = parseBytes(*minAvail); err != nil {
		return fmt.Errorf("guard: -min-available: %w", err)
	}
	if l.maxSwapGrowth, err = parseBytes(*maxSwap); err != nil {
		return fmt.Errorf("guard: -max-swap-growth: %w", err)
	}
	if *check {
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	var roots []int
	if *pids != "" {
		if roots, err = parseList(*pids, strconv.Atoi); err != nil {
			return err
		}
	}
	var ctrs []string
	if *containers != "" {
		ctrs = strings.Split(*containers, ",")
	}
	base, err := sampleMachine(*path, roots, ctrs)
	if err != nil {
		return err
	}
	rep := watchMachine(ctx, *every, l, base, func() (guardSample, error) { return sampleMachine(*path, roots, ctrs) })
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(*report, append(b, '\n'), 0o644); err != nil {
		return err
	}
	if rep.Error != "" {
		return fmt.Errorf("guard: cannot sample the machine: %s", rep.Error)
	}
	if rep.Stopped != "" {
		fmt.Fprintln(os.Stderr, "guard:", rep.Stopped)
		os.Exit(3)
	}
	return nil
}

// diskPlan estimates the peak disk use of a unit of backend, profile and
// hosts from the run's units of the same backend and profile that have a
// guard report: the one with the most hosts (the largest repeat of them),
// scaled by hosts (by hosts² for profile a, whose catalogs each hold every
// host's Sshkey), plus 20%. 0 means no basis.
func diskPlan(run, backend, profile string, hosts int) (uint64, error) {
	dirs, err := filepath.Glob(filepath.Join(run, profile+"-h*", backend, "r*", "guard.json"))
	if err != nil {
		return 0, err
	}
	var basisHosts int
	var basisPeak uint64
	for _, p := range dirs {
		h, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(p)))), profile+"-h"))
		if err != nil {
			continue
		}
		b, err := os.ReadFile(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		var r guardReport
		if err := json.Unmarshal(b, &r); err != nil {
			return 0, fmt.Errorf("%s: %w", p, err)
		}
		if h > basisHosts || (h == basisHosts && r.PeakUsedBytes > basisPeak) {
			basisHosts, basisPeak = h, r.PeakUsedBytes
		}
	}
	if basisHosts == 0 || basisPeak == 0 {
		return 0, nil
	}
	scale := float64(hosts) / float64(basisHosts)
	if profile == profileAllCollect {
		scale *= scale
	}
	return uint64(float64(basisPeak) * scale * 1.2), nil
}

// diskPlanCmd prints diskPlan's estimate in bytes (0: no basis).
func diskPlanCmd(args []string) error {
	fs := flag.NewFlagSet("diskplan", flag.ExitOnError)
	run := fs.String("run", "", "compare run directory")
	backend := fs.String("backend", "", "backend")
	profile := fs.String("profile", "", "profile")
	hosts := fs.Int("hosts", 0, "hosts")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *run == "" || *backend == "" || *profile == "" || *hosts <= 0 {
		return errors.New("diskplan: -run, -backend, -profile and -hosts are required")
	}
	n, err := diskPlan(*run, *backend, *profile, *hosts)
	if err != nil {
		return err
	}
	fmt.Println(n)
	return nil
}
