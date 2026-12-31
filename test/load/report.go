package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// Report is written to report.json.
type Report struct {
	Config               map[string]any `json:"config"`
	Started              string         `json:"started"`
	Populate             PhaseReport    `json:"populate"`
	StoreMBAfterPopulate float64        `json:"store_mb_after_populate"`
	Settle               PhaseReport    `json:"settle"`
	// IdleProbe is the separate-process prober's collections between
	// settle and paced, with nothing writing.
	IdleProbe              Summary      `json:"probe_collect_50_rows_idle,omitzero"`
	Paced                  PhaseReport  `json:"paced"`
	Steady                 PhaseReport  `json:"steady"`
	FullChange             PhaseReport  `json:"full_change"`
	StoreMBAfterFullChange float64      `json:"store_mb_after_full_change"`
	Mixed                  []StepReport `json:"mixed"`
	StoreMBEnd             float64      `json:"store_mb_end"`
	Purge                  *PurgeReport `json:"purge,omitempty"`
	// Server holds vx-muro's own counters and gauges at the end.
	Server             map[string]float64 `json:"server_metrics"`
	RequestErrors      int                `json:"request_errors"`
	RequestErrorSample []string           `json:"request_error_sample,omitempty"`
	Targets            []Target           `json:"targets"`
	// Noise is the host's noise in each phase (noise.go), keyed populate,
	// settle, idle, paced, steady, full-change and mixed.
	Noise map[string]NoiseSummary `json:"noise"`
	// Contaminated names the phases over the quiet-host limits ("" when
	// all were quiet).
	Contaminated string `json:"contaminated,omitempty"`
	// Trace is whether vx-muro was execution-traced during the paced phase
	// (trace.go), which perturbs it: such a run is not gate evidence.
	// BuildTag is the build tag that made tracing possible.
	Trace    bool   `json:"trace"`
	BuildTag string `json:"build_tag,omitempty"`
}

// traceBuildTag is the build tag of the vx-muro that can be traced.
const traceBuildTag = "loadtrace"

// tracedNote ends the text of anything judged on a traced run, as the noisy
// note does for a noisy one.
const tracedNote = " [traced: not valid as gate evidence]"

// Target is one load-test target from docs/maintainer/performance.md,
// "Targets".
type Target struct {
	Name     string `json:"name"`
	Want     string `json:"want"`
	Measured string `json:"measured"`
	// Pass is nil for a figure that is reported, not judged.
	Pass *bool `json:"pass"`
}

// commonConfig is the settings report.json and compare.json both record.
func commonConfig(o options, m *model) map[string]any {
	return map[string]any{
		"driver": o.label, "profile": m.profile, "hosts": o.hosts, "resources_own": ownResources + classesPerHost*m.perClass,
		"change_pct": o.changePct, "run_interval_seconds": o.runInterval.Seconds(), "concurrency": o.concurrency,
		"classes": numClasses, "classes_per_host": classesPerHost,
		"nagios_per_host": nagiosPerHost, "nagios_group_size": groupSize,
	}
}

// reportConfig adds the settings of `load run`'s own phases.
func reportConfig(o options, m *model) map[string]any {
	c := commonConfig(o, m)
	c["steady_seconds"], c["step_seconds"] = o.duration.Seconds(), o.step.Seconds()
	c["mixed_writers"], c["mixed_readers"] = o.writers, o.readers
	c["purge_pct"], c["node_ttl_seconds"] = o.purgePct, o.nodeTTL.Seconds()
	return c
}

func judged(ok bool) *bool { return &ok }

// evaluate fills Targets.
func (rep *Report) evaluate(o options) {
	rep.Targets = nil
	ri := o.runInterval.Seconds()
	// The target is judged on the prober in its own process; the
	// generator's in-process prober, which carries the generator's own
	// garbage collection, is reported beside it (judged only when the
	// separate one did not run).
	probes := []struct {
		where string
		s     Summary
	}{{"separate process", rep.Paced.ProbeSeparate}, {"generator's process", rep.Paced.Probe}}
	judgedOne := false
	pacedNoise := ""
	for _, v := range strings.Split(rep.Contaminated, "; ") {
		if strings.HasPrefix(v, "paced") {
			pacedNoise = " [noisy: " + rep.Contaminated + "]"
		}
	}
	for _, p := range probes {
		if p.s.N == 0 {
			continue
		}
		t := Target{
			Name: "collection p99, 50-row result, writes running at the estate's rate (" + p.where + ")", Want: "< 5 ms",
			Measured: fmt.Sprintf("p99 %.2f ms, p50 %.2f ms, max %.2f ms, n=%d, during %.2f compiles/s",
				p.s.P99, p.s.P50, p.s.Max, p.s.N, rep.Paced.CompilesPerSec) + pacedNoise,
		}
		if o.trace {
			t.Measured += tracedNote
		}
		if !judgedOne {
			t.Pass, judgedOne = judged(p.s.P99 < 5), true
		} else {
			t.Want = "reported"
		}
		rep.Targets = append(rep.Targets, t)
	}
	if rep.IdleProbe.N > 0 {
		rep.Targets = append(rep.Targets, Target{
			Name: "collection p99, 50-row result, idle (separate process)", Want: "reported",
			Measured: fmt.Sprintf("p99 %.2f ms, p50 %.2f ms, max %.2f ms, n=%d",
				rep.IdleProbe.P99, rep.IdleProbe.P50, rep.IdleProbe.Max, rep.IdleProbe.N),
		})
	}
	if rep.Steady.Nagios.N > 0 {
		inside := "vx-muro's own collection times not scraped"
		if share := rep.Steady.ServerCollectOver5ms; share != nil {
			inside = fmt.Sprintf("%.1f%% of all collections (Sshkey included) over 5 ms inside vx-muro", 100**share)
		}
		rep.Targets = append(rep.Targets, Target{
			Name: "collection, 50-row result, writes flat out", Want: "reported",
			Measured: fmt.Sprintf("p99 %.2f ms, p50 %.2f ms, %.1f rows avg, n=%d, during %.1f compiles/s; %s",
				rep.Steady.Nagios.P99, rep.Steady.Nagios.P50, rep.Steady.NagiosRowsAvg, rep.Steady.Nagios.N, rep.Steady.CompilesPerSec, inside),
		})
	}
	// Judged whenever the phase ran: a command refused with a 503 ends its
	// compile before it collects.
	if rep.Steady.Seconds > 0 {
		need := float64(o.hosts) / ri
		rep.Targets = append(rep.Targets, Target{
			Name: fmt.Sprintf("sustained ingest, %.0f%% of catalogs changing per run interval", o.changePct),
			Want: fmt.Sprintf(">= %.2f compiles/s (hosts / run_interval), no 503", need),
			Measured: fmt.Sprintf("%.2f compiles/s (%.1fx), %d 503s, catalog p99 %.0f ms",
				rep.Steady.CompilesPerSec, rep.Steady.CompilesPerSec/need, rep.Steady.Unavailable503, rep.Steady.Catalog.P99),
			Pass: judged(rep.Steady.CompilesPerSec >= need && rep.Steady.Unavailable503 == 0),
		})
	}
	if rep.FullChange.Compiles > 0 || rep.FullChange.Unavailable503 > 0 {
		rep.Targets = append(rep.Targets, Target{
			Name: "full-estate change absorbed within one run interval", Want: fmt.Sprintf("<= %.0f s, no 503", ri),
			Measured: fmt.Sprintf("%.0f s for %d catalogs (%.1f/s), %d 503s, catalog p99 %.0f ms",
				rep.FullChange.Seconds, rep.FullChange.Compiles, rep.FullChange.CompilesPerSec, rep.FullChange.Unavailable503, rep.FullChange.Catalog.P99),
			Pass: judged(rep.FullChange.Seconds <= ri && rep.FullChange.Unavailable503 == 0 && rep.FullChange.Compiles == int64(o.hosts)),
		})
		rep.Targets = append(rep.Targets, Target{
			Name: "all collect all (Sshkey)", Want: "reported",
			Measured: fmt.Sprintf("p50 %.1f ms, p99 %.1f ms, %.0f rows, %.0f KB per query; store %.0f MB",
				rep.FullChange.Sshkey.P50, rep.FullChange.Sshkey.P99, rep.FullChange.SshkeyRowsAvg, rep.FullChange.SshkeyKBAvg, rep.StoreMBAfterFullChange),
		})
	}
	if p := rep.Purge; p != nil {
		rep.Targets = append(rep.Targets, Target{
			Name: "purge of deactivated hosts, commands running", Want: "every host purged, no 503, write timeout or purge error",
			Measured: fmt.Sprintf("%d hosts gone %.1f s after deactivation, first to last %.1f s; resources %.0f -> %.0f; store %.0f -> %.0f MB; facts commands during it p99 %.0f ms, max %.0f ms, %d 503s, %.0f write timeouts; %.0f purge errors",
				p.Deactivated, p.WaitSeconds+p.PurgeSeconds, p.PurgeSeconds, p.ResourcesBefore, p.ResourcesAfter, p.StoreMBBefore, p.StoreMBAfter,
				p.KeepAlive.P99, p.KeepAlive.Max, p.Unavailable503, p.WriteTimeouts, p.PurgeErrors),
			Pass: judged(p.Unavailable503 == 0 && p.WriteTimeouts == 0 && p.PurgeErrors == 0),
		})
	}
}

func (rep *Report) passed() bool {
	if rep.RequestErrors > 0 {
		return false
	}
	for _, t := range rep.Targets {
		if t.Pass != nil && !*t.Pass {
			return false
		}
	}
	return true
}

// useColor reports whether w is a terminal, taken to be any character device,
// and NO_COLOR is unset.
func useColor(w io.Writer) bool {
	if _, set := os.LookupEnv("NO_COLOR"); set {
		return false
	}
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// print writes the console summary; a failed console write is ignored, the
// report itself being written to report.json by the caller.
func (rep *Report) print(w io.Writer, mode string) {
	if rep.Trace {
		_, _ = fmt.Fprintf(w, "traced: paced phase run under an execution trace (%s build)%s\n", rep.BuildTag, tracedNote)
	}
	if mode == "llm" {
		if rep.Contaminated != "" {
			_, _ = fmt.Fprintf(w, "noisy: %s\n", rep.Contaminated)
		}
		for _, t := range rep.Targets {
			if t.Pass != nil && !*t.Pass {
				_, _ = fmt.Fprintf(w, "MISS %s: want %s; %s\n", t.Name, t.Want, t.Measured)
			}
		}
		if rep.RequestErrors > 0 {
			_, _ = fmt.Fprintf(w, "%d request errors: %s\n", rep.RequestErrors, strings.Join(rep.RequestErrorSample, "; "))
		}
		return
	}
	color := useColor(w)
	paint := func(code, s string) string {
		if !color {
			return s
		}
		return "\033[" + code + "m" + s + "\033[0m"
	}
	_, _ = fmt.Fprintf(w, "\n== host noise per phase (limits: %.2f cores, %.2f MiB/s swap) ==\n", rep.Config["noise_max_cores"], rep.Config["noise_max_swap_mib_per_sec"])
	for _, p := range []string{"populate", "settle", "idle", "paced", "steady", "full-change", "mixed"} {
		if n, ok := rep.Noise[p]; ok {
			_, _ = fmt.Fprintf(w, "%-12s %6.0f s  external %.2f cores  swap in %.2f out %.2f MiB/s  disk busy %.2f\n", p, n.Seconds, n.ExternalCores, n.SwapInMBs, n.SwapOutMBs, n.DiskBusy)
		}
	}
	if rep.Contaminated != "" {
		_, _ = fmt.Fprintf(w, "%s\n", paint("33", "noisy: "+rep.Contaminated))
	}
	_, _ = fmt.Fprintf(w, "\n== targets (%s, %d hosts) ==\n", rep.Config["driver"], rep.Config["hosts"])
	for _, t := range rep.Targets {
		verdict := "info"
		if t.Pass != nil {
			if *t.Pass {
				verdict = paint("32", "PASS")
			} else {
				verdict = paint("31", "MISS")
			}
		}
		_, _ = fmt.Fprintf(w, "%-5s %s (want %s): %s\n", verdict, t.Name, t.Want, t.Measured)
	}
	if len(rep.Mixed) > 0 {
		_, _ = fmt.Fprintf(w, "\n== mixed: writers vs readers ==\n%-8s %-10s %-10s %-10s %-10s %-10s %-9s %-9s %-8s %-8s\n",
			"readers", "cat/s", "cat p50", "cat p99", "reads/s", "read p99", "walMaxFr", "restarts", "gc assist", "cpu")
		for _, s := range rep.Mixed {
			reads := s.Reads.Facts.PerSec + s.Reads.HostResource.PerSec + s.Reads.Resource.PerSec + s.Reads.Dependents.PerSec + s.Reads.ClassHosts.PerSec
			readP99 := max(s.Reads.Facts.P99, s.Reads.HostResource.P99, s.Reads.Resource.P99, s.Reads.Dependents.P99, s.Reads.ClassHosts.P99)
			_, _ = fmt.Fprintf(w, "%-8d %-10.1f %-10.0f %-10.0f %-10.0f %-10.1f %-9d %-9d %-8.0f %-8.1f\n",
				s.Readers, s.Catalog.PerSec, s.Catalog.P50, s.Catalog.P99, reads, readP99, s.WAL.MaxFrames, s.WAL.Restarts, s.Process.GCAssistMs, s.Process.CPUCores)
		}
	}
	if rep.RequestErrors > 0 {
		_, _ = fmt.Fprintf(w, "\n%s: %s\n", paint("31", fmt.Sprintf("%d request errors", rep.RequestErrors)), strings.Join(rep.RequestErrorSample, "; "))
	}
}

const unchangedMetric = "vx_muro_catalogs_unchanged_total"

// scrapedMetrics are the vx-muro series copied into the report. The two
// collection histogram series give the server-side share of collections
// slower than 5 ms, apart from the client's own time.
var scrapedMetrics = map[string]bool{
	"vx_muro_resources": true, "vx_muro_write_timeouts_total": true, unchangedMetric: true, purgeFailuresMetric: true,
	"vx_muro_collection_errors_total": true, "vx_muro_collection_duration_seconds_count": true,
	`vx_muro_collection_duration_seconds_bucket{le="0.005"}`: true,
}

// scrape reads the named unlabelled series from vx-muro's metrics endpoint.
func scrape(ctx context.Context, u string) (map[string]float64, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("metrics: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("metrics: %w", err)
	}
	defer func() { _ = resp.Body.Close() }() // read-only: nothing to flush
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("metrics: %s: %s", u, resp.Status)
	}
	out := map[string]float64{}
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		name, val, ok := strings.Cut(sc.Text(), " ")
		if !ok || !scrapedMetrics[name] {
			continue
		}
		if f, err := strconv.ParseFloat(val, 64); err == nil {
			out[name] = f
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("metrics: %s: %w", u, err)
	}
	return out, nil
}
