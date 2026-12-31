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
	"slices"
	"strconv"
	"strings"
)

// `load summarize -dir RUN` reads every finished unit of a compare run
// (scripts/compare.sh: RUN/<profile>-h<hosts>/<backend>/r<k>/ with
// compare.json, ops.json and done or failed) and writes RUN/summary.json and
// RUN/summary.md: per scenario and metric, each backend's median, range and
// repeat count, and each vx-muro mode judged against OpenVoxDB (lower median
// wins).

// backends are the compared backends, in column order: vx-muro-queued is
// vx-muro with command_ack: queued.
var backends = []string{"vx-muro", "vx-muro-queued", "openvoxdb"}

var backendTitle = map[string]string{"vx-muro": "vx-muro", "vx-muro-queued": "vx-muro (queued)", "openvoxdb": "OpenVoxDB"}

// Verdict is one vx-muro mode against OpenVoxDB on a metric: Winner is the
// backend with the lower median (unrounded), "tie" when equal; Overlap says
// the two backends' repeat ranges overlap.
type Verdict struct {
	Winner  string `json:"winner"`
	Overlap bool   `json:"ranges_overlap,omitempty"`
}

// Stat is one metric over a backend's repeats.
type Stat struct {
	N      int     `json:"n"`
	Median float64 `json:"median"`
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
	// Noisy counts the values from units the host's noise contaminated.
	Noisy int `json:"noisy,omitempty"`
	// raw is the unrounded median, what verdicts compare.
	raw float64
}

// MetricRow is one metric for the scenario's backends.
type MetricRow struct {
	Name   string          `json:"name"`
	Values map[string]Stat `json:"values"`
	// Verdicts judges each vx-muro mode present against OpenVoxDB, keyed by
	// the mode; empty for figures reported but not scored, and when OpenVoxDB
	// or every vx-muro mode has no value.
	Verdicts map[string]Verdict `json:"verdicts,omitempty"`
}

// ScenarioSummary is one profile at one estate size.
type ScenarioSummary struct {
	Profile  string      `json:"profile"`
	Hosts    int         `json:"hosts"`
	Backends []string    `json:"backends"` // those with finished units, in column order
	Rows     []MetricRow `json:"rows"`
	Failures []string    `json:"failures,omitempty"`
	// GuardStops are the units the machine's guard stopped or skipped
	// (guarded, skipped): neither backend's failure.
	GuardStops []string `json:"guard_stops,omitempty"`
}

// CompareSummary is written to summary.json.
type CompareSummary struct {
	// Versions are the run-level versions.json: the latest invocation's.
	Versions map[string]any `json:"versions,omitempty"`
	// UnitCommits are the distinct commits the units ran at (info.commit of
	// each unit's own versions.json), sorted; more than one means the run
	// spans commits, which Versions' single commit hides.
	UnitCommits []string `json:"unit_commits,omitempty"`
	// Commands are the commands that made the run, as scripts/compare.sh
	// recorded them (commands.txt), in order.
	Commands  []string          `json:"commands,omitempty"`
	Scenarios []ScenarioSummary `json:"scenarios"`
	Ceilings  []CeilingUnit     `json:"ceilings,omitempty"`
}

// unitData is one finished unit's two reports, decoded loosely, and its
// scenario's profile.
type unitData struct {
	profile      string
	compare, ops map[string]any
}

// at is the value at a dotted path in m.
func at(m map[string]any, path string) (any, bool) {
	var v any = m
	for _, k := range strings.Split(path, ".") {
		obj, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		if v, ok = obj[k]; !ok {
			return nil, false
		}
	}
	return v, true
}

// field is the number at a dotted path in m.
func field(m map[string]any, path string) (float64, bool) {
	v, _ := at(m, path)
	f, ok := v.(float64)
	return f, ok
}

// count is the length of the list at a dotted path in m.
func count(m map[string]any, path string) (float64, bool) {
	v, _ := at(m, path)
	l, ok := v.([]any)
	return float64(len(l)), ok
}

type metric struct {
	name   string
	scored bool
	get    func(u unitData) (float64, bool)
}

func fromCompare(path string, scale float64) func(unitData) (float64, bool) {
	return func(u unitData) (float64, bool) {
		v, ok := field(u.compare, path)
		return v * scale, ok
	}
}

// writes is a figure of disk writes in compare.json, unless its partial flag
// says that some process's could not be read.
func writes(path, partial string, scale float64) func(unitData) (float64, bool) {
	return func(u unitData) (float64, bool) {
		if p, _ := at(u.compare, partial); p == true {
			return 0, false
		}
		v, ok := field(u.compare, path)
		return v * scale, ok
	}
}

func fromOps(path string, scale float64) func(unitData) (float64, bool) {
	return func(u unitData) (float64, bool) {
		v, ok := field(u.ops, path)
		return v * scale, ok
	}
}

// latency reads a figure of a latency Summary in compare.json; a Summary
// with no samples (a probe the profile does not run) has none.
func latency(path string) func(unitData) (float64, bool) {
	n := path[:strings.LastIndexByte(path, '.')] + ".n"
	return func(u unitData) (float64, bool) {
		if samples, ok := field(u.compare, n); ok && samples == 0 {
			return 0, false
		}
		return field(u.compare, path)
	}
}

const gb = 1e-9

var metrics = []metric{
	// The database alone is scored: PostgreSQL's retained WAL follows
	// min_wal_size, a setting, and vx-muro's WAL is gone after a clean stop.
	{"Storage: database (GB)", true, fromOps("storage.database_bytes", gb)},
	{"Storage: total on disk, WAL and queue included (GB)", false, fromOps("storage.total_bytes", gb)},
	{"Ingest, fill: first command to all queryable (s)", true, fromCompare("fill.visible_seconds", 1)},
	{"Ingest, fill: first command to 99% queryable (s)", true, fromCompare("fill.visible_99pct_seconds", 1)},
	{"Ingest, fill: replace_catalog accept p50 (ms)", true, latency("fill.replace_catalog.p50_ms")},
	{"Ingest, fill: replace_catalog accept p99 (ms)", true, latency("fill.replace_catalog.p99_ms")},
	{"Ingest, fill: commands answered 503", true, fromCompare("fill.unavailable_503", 1)},
	{"Ingest: visibility polls that failed (retried)", false, func(u unitData) (float64, bool) {
		var n float64
		var seen bool
		for _, p := range []string{"fill", "settle", "full_change"} {
			if v, ok := field(u.compare, p+".visibility_poll_errors"); ok {
				n += v
				seen = true
			}
		}
		return n, seen
	}},
	{"Ingest, settle (second pass): to all queryable (s)", true, fromCompare("settle.visible_seconds", 1)},
	{"Ingest, full change: to all queryable (s)", true, fromCompare("full_change.visible_seconds", 1)},
	{"Ingest, full change: to 99% queryable (s)", true, fromCompare("full_change.visible_99pct_seconds", 1)},
	{"Ingest, full change: replace_catalog accept p99 (ms)", true, latency("full_change.replace_catalog.p99_ms")},
	{"Collection, 50 rows, idle: p50 (ms)", true, latency("idle_collect_50_rows.p50_ms")},
	{"Collection, 50 rows, idle: p99 (ms)", true, latency("idle_collect_50_rows.p99_ms")},
	{"Collection, 50 rows, idle: max (ms)", true, latency("idle_collect_50_rows.max_ms")},
	// Scored on the prober in its own process (probe.go); the generator's
	// own prober, which carries its garbage collection, is reported.
	{"Collection, 50 rows, estate-rate writes: p50 (ms)", true, latency("paced.probe_collect_50_rows_separate_process.p50_ms")},
	{"Collection, 50 rows, estate-rate writes: p99 (ms)", true, latency("paced.probe_collect_50_rows_separate_process.p99_ms")},
	{"Collection, 50 rows, estate-rate writes: max (ms)", true, latency("paced.probe_collect_50_rows_separate_process.max_ms")},
	{"Collection, 50 rows, estate-rate writes, generator's process: p50 (ms)", false, latency("paced.probe_collect_50_rows.p50_ms")},
	{"Collection, 50 rows, estate-rate writes, generator's process: p99 (ms)", false, latency("paced.probe_collect_50_rows.p99_ms")},
	{"Collection, 50 rows, estate-rate writes, generator's process: max (ms)", false, latency("paced.probe_collect_50_rows.max_ms")},
	{"Facts lookup, idle: p50 (ms)", true, latency("idle_facts.p50_ms")},
	{"Facts lookup, idle: p99 (ms)", true, latency("idle_facts.p99_ms")},
	{"Facts lookup, estate-rate writes: p50 (ms)", true, latency("paced.probe_facts.p50_ms")},
	{"Facts lookup, estate-rate writes: p99 (ms)", true, latency("paced.probe_facts.p99_ms")},
	{"Memory, steady state (paced mean PSS, GB)", true, fromCompare("paced_pss_mean_bytes", gb)},
	{"Memory, peak PSS over the run (GB)", true, fromCompare("pss_peak_bytes", gb)},
	{"CPU per 1,000 compiles, fill (s)", true, fromCompare("fill.backend_cpu_seconds_per_1000_compiles", 1)},
	{"CPU per 1,000 compiles, full change (s)", true, fromCompare("full_change.backend_cpu_seconds_per_1000_compiles", 1)},
	{"Disk writes, fill (GB)", true, writes("fill.backend_write_bytes", "fill.write_bytes_partial", gb)},
	{"Disk writes, full change (GB)", true, writes("full_change.backend_write_bytes", "full_change.write_bytes_partial", gb)},
	{"Disk writes, estate-rate writes: per compile (kB)", true, func(u unitData) (float64, bool) {
		w, ok := writes("paced_backend_write_bytes", "paced_write_bytes_partial", 1e-3)(u)
		n, _ := field(u.compare, "paced.compiles")
		return w / n, ok && n > 0
	}},
	{"Requests failed (not 503-on-command)", true, fromCompare("request_errors", 1)},
	{"Cold start, populated store, to first facts answer (s)", true, fromOps("cold_start_seconds", 1)},
	// Not like for like (docs/maintainer/performance.md): vx-muro's is
	// derived from the unit's own passes, empty start + fill (+ settle where
	// catalogs are complete only on the second pass: not profile c);
	// OpenVoxDB's is a measured restore of a backup. Reported, not scored.
	{"Recovery, store lost to complete data (s; vx-muro derived, see docs)", false, func(u unitData) (float64, bool) {
		if empty, ok := field(u.ops, "recovery.empty_start_seconds"); ok {
			fill, ok := field(u.compare, "fill.visible_seconds")
			if !ok {
				return 0, false
			}
			if u.profile == profileRegular {
				return empty + fill, true
			}
			settle, ok := field(u.compare, "settle.visible_seconds")
			return empty + fill + settle, ok
		}
		restore, ok1 := field(u.ops, "recovery.restore_seconds")
		start, ok2 := field(u.ops, "recovery.start_seconds")
		return restore + start, ok1 && ok2
	}},
	{"Recovery: backup taken beforehand (s)", false, fromOps("recovery.backup_seconds", 1)},
	{"OpenVoxDB commands retried (its log)", false, fromOps("openvoxdb_retries", 1)},
	{"Paced: compiles", false, fromCompare("paced.compiles", 1)},
	{"Paced: changed catalogs accepted", false, fromCompare("paced.changed_catalogs", 1)},
	{"Paced: catalogs the backend counted unchanged (vx-muro's metric)", false, func(u unitData) (float64, bool) {
		if b, _ := u.compare["backend"].(string); b == "openvoxdb" {
			return 0, false
		}
		return field(u.compare, "paced.catalogs_unchanged")
	}},
	{"Host noise: external CPU, worst phase mean (cores)", false, worstNoise(false)},
	{"Host noise: swap traffic, worst phase mean (MiB/s)", false, worstNoise(true)},
	{"Processes", false, fromCompare("footprint.processes", 1)},
	{"Threads", false, fromCompare("footprint.threads", 1)},
	{"Listening ports", false, func(u unitData) (float64, bool) { return count(u.ops, "footprint.listen_ports") }},
	{"Config files", false, func(u unitData) (float64, bool) { return count(u.ops, "footprint.config_files") }},
}

func stat(vs []float64) Stat {
	slices.Sort(vs)
	n := len(vs)
	med := vs[n/2]
	if n%2 == 0 {
		med = (vs[n/2-1] + vs[n/2]) / 2
	}
	return Stat{N: n, Median: round(med), Min: round(vs[0]), Max: round(vs[n-1]), raw: med}
}

func readJSON(path string) (map[string]any, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return m, nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// summarize reads the run directory.
func summarize(run string) (*CompareSummary, error) {
	s := &CompareSummary{}
	if v, err := readJSON(filepath.Join(run, "versions.json")); err == nil {
		s.Versions = v
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if b, err := os.ReadFile(filepath.Join(run, "commands.txt")); err == nil {
		s.Commands = strings.Split(strings.TrimSpace(string(b)), "\n")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	vfiles, err := filepath.Glob(filepath.Join(run, "*-h*", "*", "r*", "versions.json"))
	if err != nil {
		return nil, err
	}
	for _, f := range vfiles {
		v, err := readJSON(f)
		if err != nil {
			return nil, err
		}
		info, _ := v["info"].(map[string]any)
		if c, _ := info["commit"].(string); c != "" && !slices.Contains(s.UnitCommits, c) {
			s.UnitCommits = append(s.UnitCommits, c)
		}
	}
	slices.Sort(s.UnitCommits)
	entries, err := os.ReadDir(run)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		profile, hostsStr, ok := strings.Cut(e.Name(), "-h")
		hosts, err := strconv.Atoi(hostsStr)
		if !e.IsDir() || !ok || err != nil {
			continue
		}
		if kind, _, isCeiling := strings.Cut(profile, "-"); isCeiling {
			cs, err := ceilingUnits(filepath.Join(run, e.Name()), kind, hosts)
			if err != nil {
				return nil, err
			}
			s.Ceilings = append(s.Ceilings, cs...)
			continue
		}
		sc := ScenarioSummary{Profile: profile, Hosts: hosts}
		units := map[string][]unitData{}
		for _, b := range backends {
			reps, err := filepath.Glob(filepath.Join(run, e.Name(), b, "r*"))
			if err != nil {
				return nil, err
			}
			slices.Sort(reps)
			for _, rep := range reps {
				name := b + "/" + filepath.Base(rep)
				if stop, err := guardStop(rep); err != nil {
					return nil, err
				} else if stop != "" {
					sc.GuardStops = append(sc.GuardStops, name+": "+stop)
					continue
				}
				if exists(filepath.Join(rep, "failed")) {
					msg, err := os.ReadFile(filepath.Join(rep, "failed"))
					if err != nil {
						return nil, err
					}
					sc.Failures = append(sc.Failures, name+": "+strings.Join(strings.Fields(string(msg)), " "))
					continue
				}
				if !exists(filepath.Join(rep, "done")) {
					continue
				}
				u := unitData{profile: profile}
				if u.compare, err = readJSON(filepath.Join(rep, "compare.json")); err != nil {
					return nil, err
				}
				if u.ops, err = readJSON(filepath.Join(rep, "ops.json")); err != nil {
					return nil, err
				}
				units[b] = append(units[b], u)
			}
			if len(units[b]) > 0 {
				sc.Backends = append(sc.Backends, b)
			}
		}
		for _, m := range metrics {
			row := MetricRow{Name: m.name, Values: map[string]Stat{}}
			for _, b := range backends {
				var vs []float64
				noisy := 0
				for _, u := range units[b] {
					if v, ok := m.get(u); ok && !math.IsNaN(v) {
						vs = append(vs, v)
						if c, _ := u.compare["contaminated"].(string); c != "" {
							noisy++
						}
					}
				}
				if len(vs) > 0 {
					row.Values[b] = stat(vs)
					st := row.Values[b]
					st.Noisy = noisy
					row.Values[b] = st
				}
			}
			if len(row.Values) == 0 {
				continue
			}
			if m.scored {
				row.Verdicts = verdicts(row.Values)
			}
			sc.Rows = append(sc.Rows, row)
		}
		if len(sc.Rows) > 0 || len(sc.Failures) > 0 || len(sc.GuardStops) > 0 {
			s.Scenarios = append(s.Scenarios, sc)
		}
	}
	if len(s.Scenarios) == 0 && len(s.Ceilings) == 0 {
		return nil, fmt.Errorf("summarize: no finished or failed units under %s", run)
	}
	return s, nil
}

// verdicts judges each vx-muro mode with a value against OpenVoxDB's
// value; nil when OpenVoxDB has none.
func verdicts(values map[string]Stat) map[string]Verdict {
	o, ok := values["openvoxdb"]
	if !ok {
		return nil
	}
	out := map[string]Verdict{}
	for _, mode := range backends {
		if mode == "openvoxdb" {
			continue
		}
		v, ok := values[mode]
		if !ok {
			continue
		}
		w := Verdict{Winner: "tie"}
		switch {
		case v.raw < o.raw:
			w.Winner = mode
		case o.raw < v.raw:
			w.Winner = "openvoxdb"
		}
		w.Overlap = w.Winner != "tie" && v.Min <= o.Max && o.Min <= v.Max
		out[mode] = w
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// CeilingUnit is one backend's ceiling scenario (rate-c-h<N>, size-c-h<N>).
// Stopped is the guard's reason when it stopped or skipped the unit, Failed
// the failure that ended it; either way its steps until then stand.
type CeilingUnit struct {
	Kind    string        `json:"kind"`
	Hosts   int           `json:"hosts"`
	Backend string        `json:"backend"`
	Report  CeilingReport `json:"report"`
	Stopped string        `json:"stopped,omitempty"`
	Failed  string        `json:"failed,omitempty"`
}

// ceilingUnits reads a ceiling scenario's units: each backend's only repeat,
// r1, when it finished, was stopped or skipped by the guard, or failed.
func ceilingUnits(dir, kind string, hosts int) ([]CeilingUnit, error) {
	var out []CeilingUnit
	for _, b := range backends {
		unit := filepath.Join(dir, b, "r1")
		stop, err := guardStop(unit)
		if err != nil {
			return nil, err
		}
		failed := ""
		if stop == "" && exists(filepath.Join(unit, "failed")) {
			msg, err := os.ReadFile(filepath.Join(unit, "failed"))
			if err != nil {
				return nil, err
			}
			failed = "failed: " + strings.Join(strings.Fields(string(msg)), " ")
		}
		if stop == "" && failed == "" && !exists(filepath.Join(unit, "done")) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(unit, "ceiling.json"))
		if errors.Is(err, fs.ErrNotExist) {
			out = append(out, CeilingUnit{Kind: kind, Hosts: hosts, Backend: b, Stopped: stop, Failed: failed})
			continue
		}
		if err != nil {
			return nil, err
		}
		u := CeilingUnit{Kind: kind, Hosts: hosts, Backend: b, Stopped: stop, Failed: failed}
		if err := json.Unmarshal(raw, &u.Report); err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Join(unit, "ceiling.json"), err)
		}
		out = append(out, u)
	}
	return out, nil
}

// ceilingMarkdown renders the ceiling scenarios: a verdict table per
// scenario, then each backend's steps.
func (s *CompareSummary) ceilingMarkdown(b *strings.Builder) {
	for i, u := range s.Ceilings {
		if i == 0 || s.Ceilings[i-1].Kind != u.Kind || s.Ceilings[i-1].Hosts != u.Hosts {
			if u.Kind == "rate" {
				fmt.Fprintf(b, "\n## Rate ceiling, profile c, %d hosts\n\n| Backend | Sustained (compiles/s) | Hosts at a 30-minute interval | Top-out |\n|---|---|---|---|\n", u.Hosts)
			} else {
				fmt.Fprintf(b, "\n## Size ceiling, profile c, from %d hosts\n\n| Backend | Largest passed (hosts) | First over the facts target | Top-out |\n|---|---|---|---|\n", u.Hosts)
			}
		}
		top := u.Report.TopOut
		if u.Report.GeneratorBound {
			top += " (generator-bound)"
		}
		if early := u.Stopped + u.Failed; early != "" {
			top = strings.TrimPrefix(top+"; "+early, "; ")
		}
		if u.Report.Contaminated != "" {
			top = strings.TrimPrefix(top+"; noisy host: "+u.Report.Contaminated, "; ")
		}
		if u.Kind == "rate" {
			fmt.Fprintf(b, "| %s | %s | %s | %s |\n", backendTitle[u.Backend], fmtNum(u.Report.Sustained), fmtNum(u.Report.HostsAt30m), top)
			continue
		}
		over := "–"
		if u.Report.FirstOverFacts > 0 {
			over = strconv.Itoa(u.Report.FirstOverFacts)
		}
		fmt.Fprintf(b, "| %s | %d | %s | %s |\n", backendTitle[u.Backend], u.Report.LargestPassed, over, top)
	}
	for _, u := range s.Ceilings {
		if u.Report.RequestErrors > 0 {
			fmt.Fprintf(b, "\n%s: %d request errors: %s\n", backendTitle[u.Backend], u.Report.RequestErrors, strings.Join(u.Report.RequestErrorSample, "; "))
		}
		if len(u.Report.RateSteps) > 0 {
			fmt.Fprintf(b, "\n%s, rate steps:\n\n| Rate /s | Sent / offered | Accepted | catalog accept p99 ms | Lag at end s | Drain s | Generator CPUs busy | Top-out |\n|---|---|---|---|---|---|---|---|\n", backendTitle[u.Backend])
			for _, st := range u.Report.RateSteps {
				fmt.Fprintf(b, "| %s | %d / %d | %d | %s | %s | %s | %s | %s |\n", fmtNum(st.Rate), st.Sent, st.Offered, st.Accepted,
					fmtNum(st.Catalog.P99), fmtNum(st.LagEnd), fmtNum(st.DrainSeconds), fmtNum(st.ClientBusy), st.Verdict)
			}
		}
		if len(u.Report.SizeSteps) > 0 {
			fmt.Fprintf(b, "\n%s, size steps:\n\n| Hosts | Fill to queryable s | Paced compiles/s | Late | Facts p99 ms | PSS peak GB | Disk GB | Failed polls | Gate |\n|---|---|---|---|---|---|---|---|---|\n", backendTitle[u.Backend])
			for _, st := range u.Report.SizeSteps {
				// A size whose fill failed ran no paced phase, polled no
				// visibility and read no disk use.
				rate, late, facts, disk, polls := "–", "–", "–", "–", "–"
				if st.Paced.Seconds > 0 {
					rate, late = fmtNum(st.Paced.CompilesPerSec), strconv.Itoa(st.Paced.Late)
					polls = strconv.Itoa(st.PollErrors)
				}
				if st.DiskUsed > 0 { // 0: not measured
					disk = fmt.Sprintf("%.1f", float64(st.DiskUsed)/1e9)
				}
				if st.Paced.FactsProbe.N > 0 {
					facts = fmtNum(st.Paced.FactsProbe.P99)
				}
				fmt.Fprintf(b, "| %d | %s | %s | %s | %s | %.2f | %s | %s | %s |\n", st.Hosts, fmtNum(st.Fill.VisibleSeconds),
					rate, late, facts, float64(st.PSSPeak)/1e9, disk, polls, st.Gate)
			}
		}
	}
}

// guardStop is the reason in a unit's guarded or skipped marker, "" when it
// has neither.
func guardStop(unit string) (string, error) {
	for _, m := range []string{"guarded", "skipped"} {
		b, err := os.ReadFile(filepath.Join(unit, m))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		return strings.Join(strings.Fields(string(b)), " "), nil
	}
	return "", nil
}

func fmtNum(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

func (st Stat) String() string {
	if st.N == 0 {
		return "–"
	}
	noisy := ""
	if st.Noisy > 0 {
		noisy = fmt.Sprintf("; %d noisy", st.Noisy)
	}
	if st.N == 1 || fmtNum(st.Min) == fmtNum(st.Max) {
		return fmt.Sprintf("%s (n=%d%s)", fmtNum(st.Median), st.N, noisy)
	}
	return fmt.Sprintf("%s (%s–%s, n=%d%s)", fmtNum(st.Median), fmtNum(st.Min), fmtNum(st.Max), st.N, noisy)
}

// worstNoise is the largest phase mean of a unit's host noise: external
// cores, or swap traffic in and out.
func worstNoise(swap bool) func(u unitData) (float64, bool) {
	return func(u unitData) (float64, bool) {
		phases, ok := u.compare["noise"].(map[string]any)
		if !ok || len(phases) == 0 {
			return 0, false
		}
		worst := 0.0
		for _, p := range phases {
			n, ok := p.(map[string]any)
			if !ok {
				continue
			}
			var v float64
			if swap {
				in, _ := n["swap_in_mib_per_sec"].(float64)
				out, _ := n["swap_out_mib_per_sec"].(float64)
				v = in + out
			} else {
				v, _ = n["external_cores"].(float64)
			}
			worst = math.Max(worst, v)
		}
		return worst, true
	}
}

// recorded are the parts of versions.json that the report shows, as
// scripts/compare.sh names them.
var recorded = []struct{ name, path string }{
	{"OpenVoxDB", "openvoxdb.openvoxdb"},
	{"Java", "openvoxdb.java"},
	{"PostgreSQL", "openvoxdb.postgres"},
	{"vx-muro's settings", "vx-muro.settings"},
	{"vx-muro's settings, queued", "vx-muro-queued.settings"},
	{"Stores' directory", "info.data_dir"},
	{"Stores' filesystem", "info.data_fs"},
	{"CPU", "common.cpu"},
	{"Memory", "common.memory"},
	{"Kernel", "common.kernel"},
	{"Podman", "common.podman"},
	{"Go", "common.go"},
	{"Backend's CPUs", "common.backend_cpus"},
	{"Generator's CPUs", "common.client_cpus"},
	{"Memory budget per backend (MB)", "common.memory_budget_mb"},
	{"Paced phase", "common.paced"},
	{"Each idle probe", "common.idle"},
	{"Rate ceiling: rates (compiles/s)", "common.ceiling_rates"},
	{"Rate ceiling: each step", "common.ceiling_step"},
}

// howMarkdown renders what it takes to repeat the run: its commands and
// what versions.json recorded; nothing for a run with neither.
func (s *CompareSummary) howMarkdown(b *strings.Builder) {
	if len(s.Commands) == 0 && s.Versions == nil {
		return
	}
	b.WriteString("\n## How this was run\n")
	if len(s.Commands) > 0 {
		b.WriteString("\nThe commands, with every setting they ran with. Each unit's `containers.txt` has its backend's `podman run` commands and `config/` its configuration.\n\n```sh\n" + strings.Join(s.Commands, "\n") + "\n```\n")
	}
	if s.Versions == nil {
		return
	}
	b.WriteString("\n| | |\n|---|---|\n")
	if len(s.UnitCommits) > 0 {
		fmt.Fprintf(b, "| Commit | %s |\n", strings.Join(s.UnitCommits, ", "))
	}
	for _, r := range recorded {
		if v, ok := at(s.Versions, r.path); ok && v != "" {
			fmt.Fprintf(b, "| %s | %v |\n", r.name, v)
		}
	}
}

// markdown renders how the run was made, then one table per scenario:
// median (range, repeats).
func (s *CompareSummary) markdown() string {
	var b strings.Builder
	b.WriteString("# vx-muro versus OpenVoxDB\n\nEach cell: median (min–max, repeats); the median of an even count is the mean of the two middle repeats. Each vx-muro mode is judged against OpenVoxDB on its own: the one with the lower median (unrounded) wins, \"ranges overlap\" when the two backends' repeat ranges do. Rows without a verdict are reported, not scored; – is not measured.\n")
	s.howMarkdown(&b)
	for _, sc := range s.Scenarios {
		fmt.Fprintf(&b, "\n## Profile %s, %d hosts\n\n| Metric |", sc.Profile, sc.Hosts)
		var judged []string
		for _, be := range sc.Backends {
			fmt.Fprintf(&b, " %s |", backendTitle[be])
			if be != "openvoxdb" && slices.Contains(sc.Backends, "openvoxdb") {
				judged = append(judged, be)
			}
		}
		for _, be := range judged {
			fmt.Fprintf(&b, " %s vs OpenVoxDB |", backendTitle[be])
		}
		b.WriteString("\n|---|" + strings.Repeat("---|", len(sc.Backends)+len(judged)) + "\n")
		for _, r := range sc.Rows {
			fmt.Fprintf(&b, "| %s |", r.Name)
			for _, be := range sc.Backends {
				fmt.Fprintf(&b, " %s |", r.Values[be])
			}
			for _, be := range judged {
				v, ok := r.Verdicts[be]
				cell := ""
				if ok {
					cell = backendTitle[v.Winner]
					if v.Winner == "tie" {
						cell = "tie"
					}
					if v.Overlap {
						cell += " (ranges overlap)"
					}
				}
				fmt.Fprintf(&b, " %s |", cell)
			}
			b.WriteString("\n")
		}
		if len(sc.Failures) > 0 {
			b.WriteString("\nFailed units:\n\n")
			for _, f := range sc.Failures {
				fmt.Fprintf(&b, "- %s\n", f)
			}
		}
		if len(sc.GuardStops) > 0 {
			b.WriteString("\nStopped by the machine's guard (not a failure of either backend):\n\n")
			for _, f := range sc.GuardStops {
				fmt.Fprintf(&b, "- %s\n", f)
			}
		}
	}
	s.ceilingMarkdown(&b)
	return b.String()
}

func summarizeCmd(args []string) error {
	fs := flag.NewFlagSet("summarize", flag.ExitOnError)
	dir := fs.String("dir", "", "compare run directory")
	mode := fs.String("mode", "human", "human, or llm (the tables and failures only)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir == "" {
		return errors.New("summarize: -dir is required")
	}
	s, err := summarize(*dir)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(*dir, "summary.json"), append(b, '\n'), 0o644); err != nil {
		return err
	}
	md := s.markdown()
	if err := os.WriteFile(filepath.Join(*dir, "summary.md"), []byte(md), 0o644); err != nil {
		return err
	}
	if *mode != "llm" {
		fmt.Printf("\nwrote %s and summary.json\n", filepath.Join(*dir, "summary.md"))
	}
	fmt.Print(md)
	for _, sc := range s.Scenarios {
		if len(sc.Failures) > 0 {
			return fmt.Errorf("%d failed units in profile %s at %d hosts", len(sc.Failures), sc.Profile, sc.Hosts)
		}
	}
	failed := 0
	for _, u := range s.Ceilings {
		if u.Failed != "" {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d failed ceiling units", failed)
	}
	return nil
}
