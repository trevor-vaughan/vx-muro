package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/voxpupuli/vx-muro/internal/config"
)

// `load compare` drives one backend (vx-muro or OpenVoxDB, through the same
// PuppetDB wire protocol) through the head-to-head phases and writes
// compare.json. scripts/compare.sh starts and stops the backends around it
// and measures what needs the backend stopped (storage, cold start,
// recovery).
//
// Phases, in order, on a fresh store:
//
//	fill         every host's first compile, 16 at a time; ingest is timed from
//	             the first command until every accepted catalog is queryable
//	settle       every host again (all-collect-all and monitor catalogs are
//	             only complete on the second pass), timed the same way
//	idle         back-to-back 50-row collections, then facts lookups, one at a
//	             time with nothing else running
//	paced        compiles at the estate's rate (hosts / run_interval,
//	             -change-pct of them changed) with probers at 20 a second
//	             each: facts and, in profiles a and b, two of 50-row
//	             collections, one here and one in a separate `load probe`
//	             process, which is the one scored
//	full-change  every host once with a changed catalog, 16 at a time, timed
//	             until every catalog is queryable
//
// Visibility: OpenVoxDB answers a command once it is queued, so an answer
// does not mean the data is there. A poller asks /pdb/query/v4/nodes (both
// backends answer it) every second and the phase ends when every host whose
// catalog was accepted in it shows facts and a catalog timestamped since the
// phase began.

// visibleQuery matches every host the generator makes (each has the kernel
// fact), in the fact-search form the terminus sends, which both backends accept.
const visibleQuery = `["and",["=",["fact","kernel"],"Linux"]]`

// IngestReport is one pass and how long its data took to become queryable.
type IngestReport struct {
	PhaseReport
	// Expected is the number of hosts whose catalog was accepted in the pass.
	Expected int `json:"expected_hosts"`
	// AcceptedSeconds is from the first command until the last answer;
	// VisibleSeconds until every expected host was queryable.
	AcceptedSeconds float64 `json:"accepted_seconds"`
	VisibleSeconds  float64 `json:"visible_seconds"`
	// Visible99Seconds is until 99% of them were: OpenVoxDB puts a command
	// that failed its quick retries back on the queue an hour later
	// (command-delay-ms), so a few stragglers can set VisibleSeconds alone.
	Visible99Seconds float64 `json:"visible_99pct_seconds"`
	// PollErrors is how many visibility polls failed and were retried.
	PollErrors int `json:"visibility_poll_errors"`
	// BackendCPUSeconds is the backend's CPU from the first command until
	// all visible; CPUPer1000 its CPU until 99% visible (so an hour's wait
	// for OpenVoxDB's delayed retries is not counted) per 1,000 compiles
	// (facts, collections and catalog each).
	BackendCPUSeconds float64 `json:"backend_cpu_seconds"`
	CPUPer1000        float64 `json:"backend_cpu_seconds_per_1000_compiles"`
	PSSPeakBytes      int64   `json:"backend_pss_peak_bytes"`
	// BackendWriteBytes is the backend's disk writes over the same span as
	// BackendCPUSeconds (TreeStat.WriteBytes); WriteBytesPartial is set when an io file
	// could not be read at either end, so that the figure is not the whole
	// (summarize leaves it out).
	BackendWriteBytes int64 `json:"backend_write_bytes"`
	WriteBytesPartial bool  `json:"write_bytes_partial,omitempty"`
}

// CompareReport is written to compare.json.
type CompareReport struct {
	Config      map[string]any `json:"config"`
	Backend     string         `json:"backend"`
	Profile     string         `json:"profile"`
	Started     string         `json:"started"`
	Fill        IngestReport   `json:"fill"`
	Settle      IngestReport   `json:"settle"`
	IdleCollect Summary        `json:"idle_collect_50_rows,omitzero"`
	IdleFacts   Summary        `json:"idle_facts"`
	Paced       PhaseReport    `json:"paced"`
	// PacedPSSMeanBytes is the backend's mean PSS over the paced phase (its
	// steady state); PacedBackendCPU its CPU over the phase.
	PacedPSSMeanBytes int64   `json:"paced_pss_mean_bytes"`
	PacedBackendCPU   float64 `json:"paced_backend_cpu_seconds"`
	// PacedBackendWriteBytes is the backend's disk writes over the phase,
	// partial as for IngestReport.BackendWriteBytes.
	PacedBackendWriteBytes int64        `json:"paced_backend_write_bytes"`
	PacedWritePartial      bool         `json:"paced_write_bytes_partial,omitempty"`
	FullChange             IngestReport `json:"full_change"`
	PSSPeakBytes           int64        `json:"pss_peak_bytes"`
	// Noise is the host's noise in each measured phase (noise.go);
	// Contaminated names the phases over the quiet-host limits ("" when
	// none was).
	Noise              map[string]NoiseSummary `json:"noise"`
	Contaminated       string                  `json:"contaminated,omitempty"`
	Footprint          TreeStat                `json:"footprint"`
	RequestErrors      int                     `json:"request_errors"`
	RequestErrorSample []string                `json:"request_error_sample,omitempty"`
}

func compareCmd(args []string) error {
	fs := flag.NewFlagSet("compare", flag.ExitOnError)
	var o options
	var backend, pids string
	var idle, visibleTimeout time.Duration
	limits := noiseFlags(fs)
	fs.StringVar(&o.dir, "dir", "", "directory written by `load setup` (its pki is the default client TLS)")
	fs.StringVar(&o.url, "url", "https://"+listenAddr, "backend API base URL")
	o.tlsFlags(fs)
	fs.StringVar(&o.metricsURL, "metrics-url", "", "vx-muro metrics URL (optional; empty for OpenVoxDB)")
	fs.StringVar(&backend, "backend", "", "backend label recorded in the report (vx-muro, vx-muro-queued or openvoxdb)")
	fs.StringVar(&o.profile, "profile", profileAllCollect, "estate profile: a (all collect all), b (typical), c (regular catalogs)")
	fs.StringVar(&pids, "backend-pids", "", "comma-separated root process ids of the backend (its containers' init processes)")
	fs.StringVar(&o.mode, "mode", "human", "human, or llm (print only failures)")
	fs.StringVar(&o.out, "out", "", "report path (default DIR/compare.json)")
	fs.IntVar(&o.hosts, "hosts", 1000, "number of hosts")
	fs.IntVar(&o.resources, "resources", 1500, "resources in each host's own catalog")
	fs.Float64Var(&o.changePct, "change-pct", 10, "percent of the paced phase's compiles that submit a small change (three resources' parameters); the rest submit their catalog unchanged")
	fs.DurationVar(&o.duration, "duration", 5*time.Minute, "length of the paced phase")
	fs.DurationVar(&idle, "idle", 30*time.Second, "length of each idle probe (collection, then facts)")
	fs.DurationVar(&o.runInterval, "run-interval", 30*time.Minute, "Puppet run interval that sets the paced phase's rate")
	fs.IntVar(&o.concurrency, "concurrency", 16, "concurrent compiles in the fill, settle and full-change passes")
	fs.DurationVar(&visibleTimeout, "visible-timeout", 12*time.Hour, "longest a pass's data may take to become queryable")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if o.dir == "" || backend == "" || pids == "" {
		return fmt.Errorf("compare: -dir, -backend and -backend-pids are required")
	}
	if o.mode != "human" && o.mode != "llm" {
		return fmt.Errorf("compare: -mode must be human or llm")
	}
	if o.concurrency < 1 || idle <= 0 || o.duration <= 0 {
		return fmt.Errorf("compare: -concurrency, -idle and -duration must be positive")
	}
	if err := errors.Join(checkRange("-change-pct", o.changePct, 0, 100), limits.check()); err != nil {
		return fmt.Errorf("compare: %w", err)
	}
	if visibleTimeout <= 0 {
		return fmt.Errorf("compare: -visible-timeout must be above 0")
	}
	var roots []int
	for _, f := range strings.Split(pids, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil || n <= 0 {
			return fmt.Errorf("compare: -backend-pids %q: want comma-separated process ids", pids)
		}
		roots = append(roots, n)
	}
	o.tlsDefaults()
	o.curves = compareCurves
	if o.out == "" {
		o.out = filepath.Join(o.dir, "compare.json")
	}
	// options' writers and readers are the load test's mixed phase; compare
	// has none, but the client sizes its pool with writers.
	o.writers, o.factsProbe = 1, true
	o.label = backend
	m, err := newModel(o.hosts, o.resources, o.profile)
	if err != nil {
		return err
	}
	if err := checkRunInterval(o.runInterval, m.hosts); err != nil {
		return fmt.Errorf("compare: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	r, err := newRunner(o, m)
	if err != nil {
		return err
	}
	rep, err := r.compare(ctx, backend, roots, idle, visibleTimeout, *limits)
	if rep != nil {
		rep.Config["tls_offered"] = []string{config.TLSGroupName(compareCurves[0])}
		rep.Config["tls_negotiated"] = r.c.negotiatedGroups()
		b, merr := json.MarshalIndent(rep, "", "  ")
		if merr != nil {
			return merr
		}
		if werr := os.WriteFile(o.out, append(b, '\n'), 0o644); werr != nil {
			return werr
		}
		if rep.RequestErrors > 0 {
			fmt.Printf("%d request errors: %s\n", rep.RequestErrors, strings.Join(rep.RequestErrorSample, "; "))
		}
	}
	// A failed request (a query or command answered other than as the
	// terminus expects) is a result, reported in compare.json and the
	// summary; only a phase that cannot go on fails the unit.
	return err
}

// memSample is one reading of the backend's processes.
type memSample struct {
	at  time.Time
	pss int64
}

// treeSampler reads the backend's process tree every interval and keeps
// every PSS reading, so a phase's peak and mean can be taken afterwards.
type treeSampler struct {
	roots []int
	mu    sync.Mutex
	pss   []memSample
	err   error
}

func (s *treeSampler) run(stop <-chan struct{}, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		st, err := treeStat("/proc", s.roots, nil)
		s.mu.Lock()
		if err != nil {
			if s.err == nil {
				s.err = err
			}
		} else {
			s.pss = append(s.pss, memSample{time.Now(), st.PSSBytes})
		}
		s.mu.Unlock()
	}
}

// window is the peak and mean PSS read between from and to.
func (s *treeSampler) window(from, to time.Time) (peak, mean int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var sum, n int64
	for _, m := range s.pss {
		if m.at.Before(from) || m.at.After(to) {
			continue
		}
		peak = max(peak, m.pss)
		sum += m.pss
		n++
	}
	if n > 0 {
		mean = sum / n
	}
	return peak, mean
}

func (s *treeSampler) failed() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// cpu is the backend's CPU seconds so far.
func (s *treeSampler) cpu() (float64, error) {
	st, err := treeStat("/proc", s.roots, nil)
	return st.CPUSeconds, err
}

// tree is a reading of the backend's processes now; two of them give a
// phase's disk writes through writeDelta.
func (s *treeSampler) tree() (TreeStat, error) {
	return treeStat("/proc", s.roots, readInUserns)
}

// nodeRow is the part of a /pdb/query/v4/nodes row the poller reads.
type nodeRow struct {
	Certname         string  `json:"certname"`
	CatalogTimestamp *string `json:"catalog_timestamp"`
	FactsTimestamp   *string `json:"facts_timestamp"`
}

// visibleHosts counts the hosts with want[h] set whose facts and catalog in
// the nodes response body are both timestamped at or after since. The wire
// has millisecond precision, so since is truncated to the millisecond.
func visibleHosts(m *model, body []byte, since time.Time, want []bool) (int, error) {
	var rows []nodeRow
	if err := json.Unmarshal(body, &rows); err != nil {
		return 0, fmt.Errorf("nodes query: %w", err)
	}
	since = since.Truncate(time.Millisecond)
	n := 0
	for _, row := range rows {
		h, ok := m.hostIndex(row.Certname)
		if !ok || !want[h] || row.CatalogTimestamp == nil || row.FactsTimestamp == nil {
			continue
		}
		seen := true
		for _, ts := range []string{*row.CatalogTimestamp, *row.FactsTimestamp} {
			t, err := time.Parse(time.RFC3339Nano, ts)
			if err != nil {
				return 0, fmt.Errorf("nodes query, %s: %w", row.Certname, err)
			}
			if t.Before(since) {
				seen = false
			}
		}
		if seen {
			n++
		}
	}
	return n, nil
}

// visibility is what awaitVisible saw: when every expected host was
// queryable, when 99% were and the backend's CPU then, and how many polls
// failed and were retried.
type visibility struct {
	at, at99   time.Time
	cpu99      float64
	pollErrors int
}

// awaitVisible polls the nodes query every interval until every host with
// want[h] (expected of them) shows facts and a catalog since start. A failed
// poll (an error status, a dropped connection, a body that does not parse)
// is counted and retried: a backend slow to answer under ingest must not
// lose the unit for it. Past timeout it fails, naming the last poll error.
func (r *runner) awaitVisible(ctx context.Context, smp *treeSampler, phase string, start time.Time, want []bool, expected int, timeout, every time.Duration) (visibility, error) {
	q := "/pdb/query/v4/nodes?query=" + url.QueryEscape(visibleQuery)
	deadline := start.Add(timeout)
	need99 := int(math.Ceil(0.99 * float64(expected)))
	var v visibility
	var lastLog time.Time
	var lastErr error
	lastN := -1
	for {
		n := -1
		body, err := r.c.get(ctx, r.c.compiler, q, http.StatusOK)
		if err == nil {
			n, err = visibleHosts(r.m, body, start, want)
		}
		if ctx.Err() != nil {
			return v, ctx.Err()
		}
		if err != nil {
			v.pollErrors++
			lastErr = err
			r.logf("%s: visibility poll failed (retrying): %v", phase, err)
		}
		if n >= need99 && v.at99.IsZero() {
			v.at99 = time.Now()
			if v.cpu99, err = smp.cpu(); err != nil {
				return v, err
			}
		}
		if n == expected {
			v.at = time.Now()
			return v, nil
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return v, fmt.Errorf("%s: %d of %d hosts queryable after %s; last poll error: %w", phase, max(n, 0), expected, timeout, lastErr)
			}
			return v, fmt.Errorf("%s: %d of %d hosts queryable after %s", phase, n, expected, timeout)
		}
		if n >= 0 && (n != lastN || time.Since(lastLog) >= time.Minute) {
			r.logf("%s: %d of %d hosts queryable", phase, n, expected)
			lastN, lastLog = n, time.Now()
		}
		select {
		case <-ctx.Done():
			return v, ctx.Err()
		case <-time.After(every):
		}
	}
}

// ingest runs a pass and waits until its accepted catalogs are queryable.
func (r *runner) ingest(ctx context.Context, smp *treeSampler, phase string, changed bool, timeout time.Duration) (IngestReport, error) {
	start := time.Now()
	tree0, err := smp.tree()
	if err != nil {
		return IngestReport{}, err
	}
	p, err := r.pass(ctx, r.o.concurrency, changed, phase)
	if err != nil {
		return IngestReport{}, err
	}
	accepted := time.Since(start)
	want := make([]bool, r.m.hosts)
	expected := 0
	for h := range want {
		if r.applied[h].Load() >= start.UnixNano() {
			want[h] = true
			expected++
		}
	}
	v, err := r.awaitVisible(ctx, smp, phase, start, want, expected, timeout, pollEvery(r.m.hosts))
	if err != nil {
		return IngestReport{}, err
	}
	tree1, err := smp.tree()
	if err != nil {
		return IngestReport{}, err
	}
	writes, partial := writeDelta(tree0, tree1)
	rep := IngestReport{
		PhaseReport: p, Expected: expected,
		AcceptedSeconds: round(accepted.Seconds()), VisibleSeconds: round(v.at.Sub(start).Seconds()),
		Visible99Seconds:  round(v.at99.Sub(start).Seconds()),
		BackendCPUSeconds: round(tree1.CPUSeconds - tree0.CPUSeconds), PollErrors: v.pollErrors,
		BackendWriteBytes: writes, WriteBytesPartial: partial,
	}
	if p.Compiles > 0 {
		rep.CPUPer1000 = round((v.cpu99 - tree0.CPUSeconds) / float64(p.Compiles) * 1000)
	}
	rep.PSSPeakBytes, _ = smp.window(start, v.at)
	r.logf("%s: %d hosts accepted in %.0f s, queryable after %.0f s; backend CPU %.0f s", phase, expected, rep.AcceptedSeconds, rep.VisibleSeconds, rep.BackendCPUSeconds)
	return rep, nil
}

// compare runs the phases and returns the report, with whatever was
// measured even when a phase fails.
func (r *runner) compare(ctx context.Context, backend string, roots []int, idle, visibleTimeout time.Duration, limits noiseLimits) (*CompareReport, error) {
	if err := r.c.waitReady(ctx, 10*time.Minute); err != nil {
		return nil, err
	}
	smp := &treeSampler{roots: roots}
	if _, err := smp.cpu(); err != nil {
		return nil, err
	}
	stop := make(chan struct{})
	defer close(stop)
	go smp.run(stop, 2*time.Second)
	runStart := time.Now()

	rep := &CompareReport{
		Config: commonConfig(r.o, r.m), Backend: backend, Profile: r.m.profile,
		Started: runStart.UTC().Format(time.RFC3339), Noise: map[string]NoiseSummary{},
	}
	rep.Config["idle_seconds"], rep.Config["paced_seconds"] = idle.Seconds(), r.o.duration.Seconds()
	rep.Config["paced_change"] = "small: three of a host's own resources get new parameters"
	rep.Config["noise_max_cores"], rep.Config["noise_max_swap_mib_per_sec"] = limits.maxCores, limits.maxSwapMBs
	// measure runs a phase and records the host's noise over it.
	bench, err := benchCPUFunc(roots)
	if err != nil {
		return nil, err
	}
	measure := func(phase string, f func() error) error {
		w, err := startNoise(bench)
		if err != nil {
			return err
		}
		if err := f(); err != nil {
			return err
		}
		n, err := w.end(bench)
		rep.Noise[phase] = n
		return err
	}
	finish := func(err error) (*CompareReport, error) {
		rep.Contaminated = limits.verdict(rep.Noise)
		r.errMu.Lock()
		rep.RequestErrors, rep.RequestErrorSample = r.errs, r.sample
		r.errMu.Unlock()
		rep.PSSPeakBytes, _ = smp.window(runStart, time.Now())
		if err == nil {
			err = smp.failed()
		}
		return rep, err
	}

	r.logf("%s fill: %d hosts, profile %s, %d concurrent compiles", backend, r.m.hosts, r.m.profile, r.o.concurrency)
	if err = measure("fill", func() (err error) {
		rep.Fill, err = r.ingest(ctx, smp, "fill", false, visibleTimeout)
		return err
	}); err != nil {
		return finish(err)
	}
	r.logf("%s settle: every host again", backend)
	if err = measure("settle", func() (err error) {
		rep.Settle, err = r.ingest(ctx, smp, "settle", false, visibleTimeout)
		return err
	}); err != nil {
		return finish(err)
	}

	r.logf("%s idle: %s of back-to-back collections, then of facts lookups", backend, idle)
	if err = measure("idle", func() error {
		var collect, facts latencies
		if r.m.exports() {
			ctx2, cancel := context.WithTimeout(ctx, idle)
			r.probeLoop(ctx, ctx2, 0, 5, r.probeCollect, &collect)
			cancel()
			rep.IdleCollect = collect.summary(idle)
		}
		ctx2, cancel := context.WithTimeout(ctx, idle)
		r.probeLoop(ctx, ctx2, 0, 6, r.probeFacts, &facts)
		cancel()
		rep.IdleFacts = facts.summary(idle)
		return ctx.Err()
	}); err != nil {
		return finish(err)
	}

	r.logf("%s paced: %s at the estate's rate (%.2f compiles/s), %.1f%% changed", backend, r.o.duration,
		float64(r.m.hosts)/r.o.runInterval.Seconds(), r.o.changePct)
	pacedStart := time.Now()
	tree0, err := smp.tree()
	if err != nil {
		return finish(err)
	}
	if err = measure("paced", func() (err error) {
		r.o.smallChange = true
		defer func() { r.o.smallChange = false }()
		rep.Paced, err = r.paced(ctx, r.o.duration)
		return err
	}); err != nil {
		return finish(err)
	}
	tree1, err := smp.tree()
	if err != nil {
		return finish(err)
	}
	rep.PacedBackendCPU = round(tree1.CPUSeconds - tree0.CPUSeconds)
	rep.PacedBackendWriteBytes, rep.PacedWritePartial = writeDelta(tree0, tree1)
	_, rep.PacedPSSMeanBytes = smp.window(pacedStart, time.Now())
	if rep.Footprint, err = smp.tree(); err != nil {
		return finish(err)
	}

	r.logf("%s full change: every catalog different", backend)
	if err = measure("full_change", func() (err error) {
		rep.FullChange, err = r.ingest(ctx, smp, "full-change", true, visibleTimeout)
		return err
	}); err != nil {
		return finish(err)
	}
	return finish(nil)
}
