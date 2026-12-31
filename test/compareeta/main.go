// Command compareeta estimates when a compare run (scripts/compare.sh) will
// finish, from its finished units' wall times; `task compare:status` prints
// it (scripts/compare-ctl.sh). It is not part of the harness: nothing the
// generator or vx-muro builds from imports it, so it is outside the units'
// provenance key.
//
//	compareeta -run DIR -scenarios "a:1000:3 ..." -backends "vx-muro ..." -paced 5m -rates 5,10 -step 3m
//		[-sizes N,N] [-prior DIR] [-paused] [-active] [-gated]
//
// A unit's wall time runs from its versions.json (written as it starts) to
// its done marker, plus every attempt of it set aside under noisy/. A
// remaining unit is estimated from its finished siblings (same scenario and
// backend: their range and median); one of a size not yet run, from the
// largest smaller size of the same profile and backend: the ingest phases
// (fill to 99% queryable, settle, full change) scale with hosts (hosts² for
// profile a, whose catalogs hold every host's Sshkey), the rest (OpenVoxDB's
// hour of delayed retry, the paced and idle phases, start-up, storage) stays
// fixed at best and scales too at worst. The ceilings are rougher: the
// 10,000-host fill plus per-step guesses.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// record is a finished unit.
type record struct {
	profile, backend string
	hosts            int
	seconds          float64 // its wall time, noisy attempts included
	// ingest is the part that grows with hosts (fill to 99%, settle, full
	// change); rest the remainder of seconds.
	ingest, rest float64
	// fillHost is the fill's ingest time per host; retry the fill's wait
	// past 99% queryable (OpenVoxDB's delayed retry).
	fillHost, retry float64
}

// plan is what the run will do.
type plan struct {
	scenarios, backends []string
	paced               float64 // seconds
	rates               int     // rate-ceiling steps
	step                float64 // seconds per rate step
	sizes               []int   // size-ceiling estates
	// prior are another run's finished units, for units this run has no
	// basis for yet (a fresh run); priorName names that run.
	prior     []record
	priorName string
}

// unitDir matches a compare unit's directory relative to the run, whatever its
// backend: scripts/compare.sh defines those, and -backends names the run's.
var unitDir = regexp.MustCompile(`^([abc])-h([0-9]+)/([^/]+)/r[0-9]+$`)

func mtime(p string) (time.Time, error) {
	st, err := os.Stat(p)
	if err != nil {
		return time.Time{}, err
	}
	return st.ModTime(), nil
}

// wall is a finished unit directory's wall time, or false when it is not
// finished with done.
func wall(dir string) (float64, bool, error) {
	start, err := mtime(filepath.Join(dir, "versions.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	end, err := mtime(filepath.Join(dir, "done"))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return end.Sub(start).Seconds(), true, nil
}

func num(m map[string]any, path string) float64 {
	var v any = m
	for _, k := range strings.Split(path, ".") {
		o, ok := v.(map[string]any)
		if !ok {
			return 0
		}
		v = o[k]
	}
	f, _ := v.(float64)
	return f
}

// loadUnits reads the run's finished compare units.
func loadUnits(run string) ([]record, error) {
	noisy := map[string]float64{}
	err := filepath.WalkDir(filepath.Join(run, "noisy"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// A run without a noisy attempt has no noisy/.
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.IsDir() {
			return nil
		}
		s, ok, err := wall(path)
		if err != nil || !ok {
			return err
		}
		rel, err := filepath.Rel(filepath.Join(run, "noisy"), filepath.Dir(path))
		if err != nil {
			return err
		}
		noisy[filepath.ToSlash(rel)] += s
		return fs.SkipDir
	})
	if err != nil {
		return nil, err
	}
	var out []record
	err = filepath.WalkDir(run, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// compare.sh moves unit directories aside while this walks.
			if errors.Is(err, fs.ErrNotExist) && path != run {
				return nil
			}
			return err
		}
		rel, err := filepath.Rel(run, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "noisy" || rel == "superseded" {
			return fs.SkipDir
		}
		m := unitDir.FindStringSubmatch(rel)
		if !d.IsDir() || m == nil {
			return nil
		}
		s, ok, err := wall(path)
		if err != nil || !ok {
			return err
		}
		hosts, _ := strconv.Atoi(m[2])
		r := record{profile: m[1], hosts: hosts, backend: m[3], seconds: s + noisy[rel]}
		b, err := os.ReadFile(filepath.Join(path, "compare.json"))
		if errors.Is(err, fs.ErrNotExist) {
			// Moved aside since its done marker was read, or without its phase
			// times: no basis for an estimate.
			return fs.SkipDir
		}
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		var c map[string]any
		if err := json.Unmarshal(b, &c); err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		fill, fill99 := num(c, "fill.visible_seconds"), num(c, "fill.visible_99pct_seconds")
		if fill99 == 0 {
			fill99 = fill
		}
		r.ingest = fill99 + num(c, "settle.visible_seconds") + num(c, "full_change.visible_seconds")
		r.rest = math.Max(0, s-r.ingest)
		r.retry = math.Max(0, fill-fill99)
		r.fillHost = fill99 / float64(hosts)
		out = append(out, r)
		return fs.SkipDir
	})
	return out, err
}

// estimate is a unit's expected wall time: lo-hi, mid; extrapolated when
// from another size; known when there is any basis.
type estimate struct {
	lo, mid, hi  float64
	extrapolated bool
	known        bool
	basisHosts   int // the size extrapolated from, when extrapolated
}

func median(v []float64) float64 {
	s := slices.Clone(v)
	slices.Sort(s)
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

// estimateUnit estimates one compare unit.
func estimateUnit(recs []record, profile string, hosts int, backend string) estimate {
	var same []float64
	basisHosts := 0
	for _, r := range recs {
		if r.profile != profile || r.backend != backend {
			continue
		}
		if r.hosts == hosts {
			same = append(same, r.seconds)
		} else if r.hosts < hosts {
			basisHosts = max(basisHosts, r.hosts)
		}
	}
	if len(same) > 0 {
		return estimate{lo: slices.Min(same), mid: median(same), hi: slices.Max(same), known: true}
	}
	if basisHosts == 0 {
		return estimate{}
	}
	// Every unit at the largest smaller size: the least optimistic and the
	// most pessimistic of their extrapolations.
	k := float64(hosts) / float64(basisHosts)
	if profile == "a" {
		k *= k
	}
	e := estimate{lo: math.Inf(1), extrapolated: true, known: true, basisHosts: basisHosts}
	var mids []float64
	for _, r := range recs {
		if r.profile != profile || r.backend != backend || r.hosts != basisHosts {
			continue
		}
		lo := r.seconds + (k-1)*r.ingest
		hi := r.seconds + (k-1)*(r.ingest+r.rest-r.retry)
		e.lo, e.hi = math.Min(e.lo, lo), math.Max(e.hi, hi)
		mids = append(mids, (lo+hi)/2)
	}
	e.mid = median(mids)
	return e
}

// fillAt is the profile c fill of hosts for backend, from the largest
// profile c unit at or below that size: its fixed wait (OpenVoxDB's retry)
// plus its per-host ingest time for every host; and that per-host time.
func fillAt(recs []record, backend string, hosts int) (fill, perHost float64, ok bool) {
	var basis *record
	for i, r := range recs {
		if r.profile == "c" && r.backend == backend && r.hosts <= hosts && (basis == nil || r.hosts > basis.hosts) {
			basis = &recs[i]
		}
	}
	if basis == nil {
		return 0, 0, false
	}
	return basis.retry + basis.fillHost*float64(hosts), basis.fillHost, true
}

// estimateCeiling estimates a ceiling unit (the roughest part): rate is
// the fill plus 2 steps at best, every step with a typical 300 s drain at the
// high end (the generator allows a drain 30 minutes, so a unit can run past
// that);
// size is the first two sizes at best, all of them at worst, each filling
// its new hosts at the fill's per-host rate and running the paced phase.
func estimateCeiling(p plan, recs []record, kind string, hosts int, backend string) estimate {
	fill, perHost, ok := fillAt(recs, backend, hosts)
	if !ok {
		return estimate{}
	}
	var e estimate
	switch kind {
	case "rate":
		e = estimate{lo: fill + 2*p.step, hi: fill + float64(p.rates)*(p.step+300)}
	default:
		prev, total := 0, 0.0
		for i, n := range p.sizes {
			add := p.paced
			if i == 0 {
				add += fill
			} else {
				add += perHost * float64(n-prev)
			}
			total += add
			prev = n
			if i == min(1, len(p.sizes)-1) {
				e.lo = total
			}
		}
		e.hi = total
	}
	e.mid, e.known, e.extrapolated = (e.lo+e.hi)/2, true, true
	return e
}

func dur(s float64) string {
	d := time.Duration(s) * time.Second
	switch {
	case d >= 24*time.Hour:
		return fmt.Sprintf("%dd%02dh", int(d.Hours())/24, int(d.Hours())%24)
	case d >= time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d >= time.Minute:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%ds", int(d.Seconds()))
}

// sizeName is hosts as the docs write it: 1000 as 1k.
func sizeName(hosts int) string {
	if hosts%1000 == 0 {
		return fmt.Sprintf("%dk", hosts/1000)
	}
	return strconv.Itoa(hosts)
}

// report is the status lines. active says a unit is running (a
// scripts/compare.sh of the run is): only then is an unfinished unit's
// directory the unit under way. gated says the run waits at the 10,000-host
// gate: the estimate is then that part's duration, not yet a finish time.
func report(run string, p plan, now time.Time, paused, active, gated bool) (string, error) {
	recs, err := loadUnits(run)
	if err != nil {
		return "", err
	}
	var total, done, unknown, fromPrior int
	var lo, hi float64
	ceilings := false
	// remaining lists the unfinished scenarios; extrapolations the
	// extrapolated compare units' profiles by "to from" sizes, in order.
	var remaining, pairs []string
	extrapolations := map[string][]string{}
	var current string
	var curElapsed, curExpected float64
	for _, sc := range p.scenarios {
		f := strings.Split(sc, ":")
		kind, profile, hostsStr, repeats := "compare", f[0], "", 1
		if f[0] == "rate" || f[0] == "size" {
			kind, profile, hostsStr = f[0], "c", f[1]
		} else if len(f) == 3 {
			hostsStr = f[1]
			if repeats, err = strconv.Atoi(f[2]); err != nil {
				return "", fmt.Errorf("scenario %q: %w", sc, err)
			}
		} else {
			return "", fmt.Errorf("scenario %q: want PROFILE:HOSTS:REPEATS, rate:HOSTS or size:HOSTS", sc)
		}
		hosts, err := strconv.Atoi(hostsStr)
		if err != nil {
			return "", fmt.Errorf("scenario %q: %w", sc, err)
		}
		if kind == "size" && len(p.sizes) == 0 {
			return "", fmt.Errorf("scenario %q: no -sizes", sc)
		}
		prefix := ""
		if kind != "compare" {
			prefix = kind + "-"
		}
		for k := 1; k <= repeats; k++ {
			for _, b := range p.backends {
				total++
				rel := fmt.Sprintf("%s%s-h%d/%s/r%d", prefix, profile, hosts, b, k)
				dir := filepath.Join(run, rel)
				finished := false
				for _, m := range []string{"done", "failed", "guarded", "skipped"} {
					if _, err := os.Stat(filepath.Join(dir, m)); err == nil {
						finished = true
					}
				}
				if finished {
					done++
					continue
				}
				var e estimate
				for i, basis := range [][]record{recs, p.prior} {
					if kind == "compare" {
						e = estimateUnit(basis, profile, hosts, b)
					} else {
						e = estimateCeiling(p, basis, kind, hosts, b)
					}
					if e.known {
						if i == 1 {
							fromPrior++
						}
						break
					}
				}
				label := fmt.Sprintf("%s at %s hosts", profile, sizeName(hosts))
				if kind != "compare" {
					label = fmt.Sprintf("%s ceiling at %s hosts", kind, sizeName(hosts))
				}
				if !slices.Contains(remaining, label) {
					remaining = append(remaining, label)
				}
				if !e.known {
					unknown++
					continue
				}
				if kind != "compare" {
					ceilings = true
				} else if e.extrapolated {
					pair := fmt.Sprintf("%s extrapolated from %s", sizeName(hosts), sizeName(e.basisHosts))
					if !slices.Contains(pairs, pair) {
						pairs = append(pairs, pair)
					}
					if !slices.Contains(extrapolations[pair], profile) {
						extrapolations[pair] = append(extrapolations[pair], profile)
					}
				}
				start, err := mtime(filepath.Join(dir, "versions.json"))
				if active && !paused && err == nil && current == "" {
					current, curElapsed, curExpected = rel, now.Sub(start).Seconds(), e.mid
					lo += math.Max(0, e.lo-curElapsed)
					hi += math.Max(0, e.hi-curElapsed)
					continue
				}
				lo += e.lo
				hi += e.hi
			}
		}
	}
	var b strings.Builder
	state := "running"
	if !active {
		state = "idle"
	}
	if paused {
		state = "paused (the unit under way was stopped and runs again; the ETA counts from the resume)"
	}
	fmt.Fprintf(&b, "%s: %d of %d units done, %d to go\n", state, done, total, total-done)
	if current != "" {
		fmt.Fprintf(&b, "current: %s, %s elapsed of ~%s expected\n", current, dur(curElapsed), dur(curExpected))
	}
	switch {
	case len(recs) == 0 && fromPrior == 0:
		b.WriteString("no finished units yet; first estimate after the first unit")
	case gated:
		fmt.Fprintf(&b, "10k part takes ~%s – %s once started", dur(lo), dur(hi))
	default:
		finish := func(s float64) string {
			return now.Add(time.Duration(s) * time.Second).UTC().Format("2006-01-02 15:04")
		}
		fmt.Fprintf(&b, "ETA: %s – %s (finish %s – %s UTC)", dur(lo), dur(hi), finish(lo), finish(hi))
	}
	if unknown > 0 {
		fmt.Fprintf(&b, ", plus %d units with no basis yet", unknown)
	}
	if len(remaining) > 0 {
		fmt.Fprintf(&b, "\nremaining: %s", strings.Join(remaining, ", "))
	}
	fmt.Fprintf(&b, "\nbased on %d finished units", len(recs))
	if fromPrior > 0 {
		fmt.Fprintf(&b, "; %d units estimated from run %s's durations (prior)", fromPrior, p.priorName)
	}
	for _, pair := range pairs {
		// "b and c: hosts"; profile a grows with hosts squared, the others
		// with hosts.
		var linear, quadratic []string
		for _, profile := range slices.Sorted(slices.Values(extrapolations[pair])) {
			if profile == "a" {
				quadratic = append(quadratic, profile)
			} else {
				linear = append(linear, profile)
			}
		}
		var parts []string
		if len(quadratic) > 0 {
			parts = append(parts, "a: hosts²")
		}
		if len(linear) > 0 {
			parts = append(parts, strings.Join(linear, " and ")+": hosts")
		}
		fmt.Fprintf(&b, "; %s (%s)", pair, strings.Join(parts, ", "))
	}
	if ceilings {
		b.WriteString("; ceilings: per-step guesses, the roughest part")
	}
	b.WriteString("\n")
	return b.String(), nil
}

func main() {
	run := flag.String("run", "", "compare run directory")
	scenarios := flag.String("scenarios", "", "the run's scenarios, space-separated, in order (the matrix's then the ceilings')")
	backends := flag.String("backends", "", "the run's backends, space-separated")
	paced := flag.Duration("paced", 0, "paced phase length")
	rates := flag.String("rates", "", "rate ceiling rates")
	step := flag.Duration("step", 0, "rate ceiling step")
	sizes := flag.String("sizes", "", "size ceiling estates (required with a size scenario)")
	paused := flag.Bool("paused", false, "the run is paused")
	active := flag.Bool("active", false, "a scripts/compare.sh of the run is running")
	gated := flag.Bool("gated", false, "the run waits at the 10,000-host gate (the ETA is that part's duration)")
	prior := flag.String("prior", "", "another run's directory whose units' durations estimate those this run has no basis for yet")
	flag.Parse()
	if *run == "" || *scenarios == "" || *backends == "" || *paced <= 0 || *rates == "" || *step <= 0 {
		fmt.Fprintln(os.Stderr, "compareeta: -run, -scenarios, -backends, -paced, -rates and -step are required")
		os.Exit(2)
	}
	p := plan{scenarios: strings.Fields(*scenarios), backends: strings.Fields(*backends), paced: paced.Seconds(),
		rates: len(strings.Split(*rates, ",")), step: step.Seconds()}
	if *sizes != "" { // empty: no size ceiling in the run
		for _, s := range strings.Split(*sizes, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(s))
			if err != nil {
				fmt.Fprintf(os.Stderr, "compareeta: -sizes %q: %q is not a number of hosts\n", *sizes, s)
				os.Exit(2)
			}
			p.sizes = append(p.sizes, n)
		}
	}
	if *prior != "" {
		var err error
		if p.prior, err = loadUnits(*prior); err != nil {
			fmt.Fprintln(os.Stderr, "compareeta:", err)
			os.Exit(1)
		}
		p.priorName = filepath.Base(*prior)
	}
	out, err := report(*run, p, time.Now(), *paused, *active, *gated)
	if err != nil {
		fmt.Fprintln(os.Stderr, "compareeta:", err)
		os.Exit(1)
	}
	fmt.Print(out)
}
