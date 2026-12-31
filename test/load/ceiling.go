package main

import (
	"bufio"
	"bytes"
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
	"sync/atomic"
	"syscall"
	"time"

	"github.com/voxpupuli/vx-muro/internal/config"
)

// `load ceiling` finds where a backend tops out on regular catalogs
// (profile c), in one of two modes (scripts/compare.sh runs it in place of
// `load compare` for the rate:HOSTS and size:HOSTS scenarios):
//
//	rate  a fixed estate, filled once; then compiles with changed catalogs
//	      offered open-loop at stepped rates (5, 10, 20, ... a second), each
//	      held for -step, the estate drained (every catalog sent queryable)
//	      between steps. A step tops out on a 503 or other error, on the
//	      generator being unable to offer the rate (too many compiles in
//	      flight: the backend is not answering fast enough), on the
//	      backend's memory passing the budget, on visibility lag still
//	      growing through the step's second half, or on the generator
//	      itself falling behind the rate (marked generator-bound). The
//	      highest step that did not top out is the ceiling; at a 30-minute
//	      run interval it supports rate x 1,800 hosts. A 503 or other error
//	      in the fill tops out before any step: the estate is incomplete.
//	size  an estate grown in steps (10,000, 20,000, 40,000 ... hosts): at
//	      each size the new hosts are filled, then the paced phase runs at
//	      the estate's own rate (hosts / run interval) with a facts prober.
//	      Hard gates end the stepping: a 503 or other error in the fill (the
//	      paced phase is then not run), ingest not keeping up (late compiles,
//	      or visibility lag growing, or unmeasured because polls failed),
//	      memory over the budget, a 503 or other error, or the next size's
//	      estimated disk need crossing the guard's limit. Facts p99 over
//	      -facts-target is recorded per size (the first size over it is
//	      named) but does not end the stepping.
//
// The report (ceiling.json) is rewritten after every step, so steps already
// measured survive the machine's guard stopping the unit.

// lagSample is the visibility lag (seconds since the oldest accepted
// catalog not yet queryable was sent; 0 when none is) at T seconds into a
// step.
type lagSample struct{ T, Lag float64 }

// lagGrowing reports whether the lag still grows through the second half
// of a step: a least-squares slope over it above 0.05 s/s while the last
// lag is above 10 s. A backlog that rose early and is being worked off, or
// stays bounded, is steady state. judged is false, and growing with it, when
// that half holds too few readings to give a slope.
func lagGrowing(s []lagSample) (growing, judged bool) {
	if len(s) < 2 {
		return false, false
	}
	half := s[len(s)-1].T / 2
	var n, sx, sy, sxx, sxy float64
	for _, p := range s {
		if p.T < half {
			continue
		}
		n++
		sx += p.T
		sy += p.Lag
		sxx += p.T * p.T
		sxy += p.T * p.Lag
	}
	if n < 2 || n*sxx-sx*sx == 0 {
		return false, false
	}
	slope := (n*sxy - sx*sy) / (n*sxx - sx*sx)
	return slope > 0.05 && s[len(s)-1].Lag > 10, true
}

// parseCPUList reads a Linux CPU list ("0-5,12-17").
func parseCPUList(s string) ([]int, error) {
	var out []int
	for _, part := range strings.Split(s, ",") {
		lo, hi, isRange := strings.Cut(part, "-")
		a, err := strconv.Atoi(lo)
		if err != nil || a < 0 {
			return nil, fmt.Errorf("CPU list %q: bad entry %q", s, part)
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(hi); err != nil || b < a {
				return nil, fmt.Errorf("CPU list %q: bad range %q", s, part)
			}
		}
		for c := a; c <= b; c++ {
			out = append(out, c)
		}
	}
	return out, nil
}

// cpuTicks sums the busy (user, nice, system, irq, softirq, steal) and all
// (busy plus idle and iowait) ticks of the given CPUs in a /proc/stat.
func cpuTicks(stat []byte, cpus []int) (busy, total float64, err error) {
	want := map[string]bool{}
	for _, c := range cpus {
		want["cpu"+strconv.Itoa(c)] = true
	}
	seen := 0
	sc := bufio.NewScanner(bytes.NewReader(stat))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 9 || !want[f[0]] {
			continue
		}
		seen++
		for i := 1; i <= 8; i++ {
			v, err := strconv.ParseFloat(f[i], 64)
			if err != nil {
				return 0, 0, fmt.Errorf("/proc/stat %s: %w", f[0], err)
			}
			total += v
			if i != 4 && i != 5 { // idle, iowait
				busy += v
			}
		}
	}
	if seen != len(want) {
		return 0, 0, fmt.Errorf("/proc/stat: %d of %d CPUs found", seen, len(want))
	}
	return busy, total, sc.Err()
}

// clientCPU reads the generator's CPUs' ticks; share between two readings
// is the busy fraction of them.
type clientCPU struct{ cpus []int }

func (c clientCPU) read() (busy, total float64, err error) {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0, err
	}
	return cpuTicks(b, c.cpus)
}

// pendingVisibility counts the hosts whose last accepted catalog (applied,
// Unix ns, 0 for none) is not yet queryable in a nodes response, and when
// the oldest of them was sent.
func pendingVisibility(m *model, body []byte, applied []int64) (int, time.Time, error) {
	var rows []nodeRow
	if err := json.Unmarshal(body, &rows); err != nil {
		return 0, time.Time{}, fmt.Errorf("nodes query: %w", err)
	}
	seen := make([]int64, len(applied))
	for _, row := range rows {
		h, ok := m.hostIndex(row.Certname)
		if !ok || h >= len(applied) || row.CatalogTimestamp == nil {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, *row.CatalogTimestamp)
		if err != nil {
			return 0, time.Time{}, fmt.Errorf("nodes query, %s: %w", row.Certname, err)
		}
		seen[h] = t.UnixNano()
	}
	pending := 0
	var oldest int64
	for h, sent := range applied {
		if sent == 0 || seen[h] >= time.Unix(0, sent).Truncate(time.Millisecond).UnixNano() {
			continue
		}
		pending++
		if oldest == 0 || sent < oldest {
			oldest = sent
		}
	}
	if pending == 0 {
		return 0, time.Time{}, nil
	}
	return pending, time.Unix(0, oldest).UTC(), nil
}

// RateStep is one offered rate's measurements.
type RateStep struct {
	Rate    float64 `json:"rate_per_sec"`
	Seconds float64 `json:"seconds"`
	// Due is the compiles the rate asks for over the step (0 when a test
	// paces it), Offered those the generator got to and Sent those it had a
	// slot for.
	Due            int64 `json:"due"`
	Offered        int64 `json:"offered"`
	Sent           int64 `json:"sent"`
	Accepted       int64 `json:"accepted"`
	Unavailable503 int64 `json:"unavailable_503"`
	Errors         int   `json:"errors"`
	// PollErrors counts visibility polls that failed (skipped readings).
	PollErrors  int      `json:"visibility_poll_errors"`
	ErrorSample []string `json:"error_sample,omitempty"`
	Catalog     Summary  `json:"replace_catalog"`
	Facts       Summary  `json:"replace_facts"`
	// Lag is the visibility lag through the step; LagEnd and PendingEnd
	// its last reading; DrainSeconds how long after the step every catalog
	// sent took to become queryable.
	Lag          []lagSample `json:"lag"`
	LagEnd       float64     `json:"lag_end_seconds"`
	PendingEnd   int         `json:"pending_end"`
	DrainSeconds float64     `json:"drain_seconds"`
	PSSPeakBytes int64       `json:"backend_pss_peak_bytes"`
	BackendCPU   float64     `json:"backend_cpu_seconds"`
	// BackendWriteBytes is the backend's disk writes over the step, partial
	// as for IngestReport.BackendWriteBytes.
	BackendWriteBytes int64 `json:"backend_write_bytes"`
	WriteBytesPartial bool  `json:"write_bytes_partial,omitempty"`
	// ClientBusy is the busy share of the generator's CPUs; GeneratorBound
	// marks a step where it was 0.9 or more or the generator did not keep
	// the rate, so a top-out there may be the generator's, not the backend's.
	ClientBusy     float64      `json:"client_busy_share"`
	GeneratorBound bool         `json:"generator_bound"`
	Noise          NoiseSummary `json:"noise"`
	Verdict        string       `json:"top_out,omitempty"`
}

// unpaced reports whether the generator offered under 99% of the compiles due:
// the ticker drops ticks it is too late for. One tick may fall at the step's end.
func (s RateStep) unpaced() bool {
	return float64(s.Offered) < 0.99*float64(s.Due)-1
}

// verdict is why the step topped out, or "" when it was sustained.
func (s RateStep) verdict(budget int64) string {
	// Unjudged lag passes here. The drain after the step is no substitute:
	// it shows that the backlog cleared, not that the lag was not growing.
	growing, _ := lagGrowing(s.Lag)
	switch {
	case s.Unavailable503 > 0:
		return fmt.Sprintf("%d commands answered 503", s.Unavailable503)
	case s.Errors > 0:
		return fmt.Sprintf("%d request errors", s.Errors)
	case float64(s.Sent) < 0.99*float64(s.Offered):
		return fmt.Sprintf("%d of %d compiles could not be offered: too many in flight, the backend answers too slowly", s.Offered-s.Sent, s.Offered)
	case budget > 0 && s.PSSPeakBytes > budget:
		return fmt.Sprintf("memory: backend PSS peaked at %.1f GB, over the %.1f GB budget", float64(s.PSSPeakBytes)/1e9, float64(budget)/1e9)
	case growing:
		return fmt.Sprintf("visibility lag still growing at the step's end (%.0f s, %d catalogs pending)", s.LagEnd, s.PendingEnd)
	// Last, so what the backend did wrong is named first.
	case s.unpaced():
		return fmt.Sprintf("generator offered only %d of the %d compiles due: it could not keep the rate, so the backend was not tested at it", s.Offered, s.Due)
	}
	return ""
}

// SizeStep is one estate size's measurements.
type SizeStep struct {
	Hosts       int                     `json:"hosts"`
	Fill        IngestReport            `json:"fill"`
	Paced       PhaseReport             `json:"paced"`
	Lag         []lagSample             `json:"lag"`
	PacedErrors int                     `json:"paced_errors"`
	PollErrors  int                     `json:"visibility_poll_errors"`
	PSSPeak     int64                   `json:"backend_pss_peak_bytes"`
	PacedPSS    int64                   `json:"backend_paced_pss_mean_bytes"`
	DiskUsed    uint64                  `json:"disk_used_bytes,omitempty"`
	ClientBusy  float64                 `json:"client_busy_share"`
	Noise       map[string]NoiseSummary `json:"noise"`
	// Gate is why this size ended the stepping ("" if it passed);
	// FactsOverTarget marks facts p99 above the target here.
	Gate            string `json:"gate,omitempty"`
	FactsOverTarget bool   `json:"facts_over_target"`
}

// gate is why the size ends the stepping ("" if it passed); sample is the
// request errors to name.
func (s SizeStep) gate(budget int64, sample []string) string {
	growing, judged := lagGrowing(s.Lag)
	switch {
	case s.Paced.Unavailable503 > 0:
		return fmt.Sprintf("%d commands answered 503 at the estate's rate", s.Paced.Unavailable503)
	case s.PacedErrors > 0:
		return fmt.Sprintf("%d request errors at the estate's rate: %s", s.PacedErrors, strings.Join(sample, "; "))
	case float64(s.Paced.Late)/max(float64(s.Paced.Compiles), 1) > 0.01:
		return fmt.Sprintf("ingest: %d of %d compiles at the estate's rate waited for a slot", s.Paced.Late, s.Paced.Compiles)
	case growing:
		return fmt.Sprintf("ingest: visibility lag still growing at the estate's rate (%.0f s)", s.Lag[len(s.Lag)-1].Lag)
	case budget > 0 && s.PSSPeak > budget:
		return fmt.Sprintf("memory: backend PSS peaked at %.1f GB, over the %.1f GB budget", float64(s.PSSPeak)/1e9, float64(budget)/1e9)
	// Last, so a measured top-out is named first. A size has no drain to
	// catch a backlog its polls never saw. Readings that all fall in the
	// phase's first half say nothing about its second; judged false covers
	// an empty Lag, so the last reading exists where it is read.
	case (!judged || s.Lag[len(s.Lag)-1].T < s.Paced.Seconds/2) && s.PollErrors > 0:
		return fmt.Sprintf("visibility lag not measured: %d polls failed", s.PollErrors)
	}
	return ""
}

// diskSkip is why an estate of n hosts must not be built ("" if it may): its
// further disk need, estimated from the used bytes of the prev-host estate
// scaled by hosts plus 20%, would leave less than minFree of free.
func diskSkip(used, free, minFree uint64, prev, n int) string {
	need := uint64(float64(used)*float64(n)/float64(prev)*1.2) - used
	if free >= need && free-need >= minFree {
		return ""
	}
	return fmt.Sprintf("%d hosts: skipped by guard: estimated further disk need %s would leave %s free, below %s",
		n, gbString(need), gbString(max(free, need)-need), gbString(minFree))
}

// CeilingReport is written to ceiling.json.
type CeilingReport struct {
	Backend string         `json:"backend"`
	Mode    string         `json:"mode"`
	Started string         `json:"started"`
	Config  map[string]any `json:"config"`
	// Rate mode.
	Fill      *IngestReport `json:"fill,omitempty"`
	RateSteps []RateStep    `json:"rate_steps,omitempty"`
	// Sustained is the highest rate (compiles a second) that did not top
	// out; HostsAt30m the estate that rate serves at a 30-minute run
	// interval. GeneratorBound marks a top-out at a step where the
	// generator was saturated or did not keep the rate.
	Sustained      float64 `json:"sustained_rate_per_sec"`
	HostsAt30m     float64 `json:"hosts_at_30m_interval"`
	GeneratorBound bool    `json:"generator_bound"`
	// Size mode.
	SizeSteps      []SizeStep `json:"size_steps,omitempty"`
	LargestPassed  int        `json:"largest_passed_hosts"`
	FirstOverFacts int        `json:"first_hosts_over_facts_target,omitempty"`
	FactsTargetMs  float64    `json:"facts_target_ms,omitempty"`
	TopOut         string     `json:"top_out,omitempty"`
	// RequestErrors counts the requests that failed other than with a 503,
	// fills included, and RequestErrorSample holds the first few.
	RequestErrors      int      `json:"request_errors"`
	RequestErrorSample []string `json:"request_error_sample,omitempty"`
	// Contaminated names the steps whose host noise was over the quiet-host
	// limits ("" when none was).
	Contaminated string `json:"contaminated,omitempty"`
}

// ceilingRun is a ceiling's state beside the runner.
type ceilingRun struct {
	r   *runner
	smp *treeSampler
	// client reads the generator's CPUs' ticks (clientCPU.read).
	client   func() (busy, total float64, err error)
	budget   int64
	out      string
	rep      *CeilingReport
	dataRoot string
	minFree  uint64
	limits   noiseLimits
	bench    func() (float64, error)
	// diskFree reads dataRoot's free space.
	diskFree func(string) (uint64, error)
	// drainTimeout is the longest a rate step's catalogs may take to become
	// queryable after it.
	drainTimeout time.Duration
	// rateTicks, when set (tests), replaces a rate step's ticker: it is
	// called as each step starts, each value offers one compile, and closing
	// the channel ends the step. stopped is closed once the step offers no
	// more.
	rateTicks func(stopped <-chan struct{}) <-chan time.Time
}

// noisy records the contamination of every step so far.
func (c *ceilingRun) noisy() {
	phases := map[string]NoiseSummary{}
	for _, s := range c.rep.RateSteps {
		phases[fmt.Sprintf("rate %s/s", fmtNum(s.Rate))] = s.Noise
	}
	for _, s := range c.rep.SizeSteps {
		for p, n := range s.Noise {
			phases[fmt.Sprintf("%d hosts %s", s.Hosts, p)] = n
		}
	}
	c.rep.Contaminated = c.limits.verdict(phases)
}

func (c *ceilingRun) save() error {
	c.noisy()
	c.rep.RequestErrors, c.rep.RequestErrorSample = c.errCount()
	c.rep.Config["tls_negotiated"] = c.r.c.negotiatedGroups()
	b, err := json.MarshalIndent(c.rep, "", "  ")
	if err != nil {
		return err
	}
	// Replaced whole, and on disk before it is: a write cut short must not
	// lose the steps already measured.
	tmp := c.out + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(tmp, c.out)
}

// errCount is the runner's request errors so far and its sample.
func (c *ceilingRun) errCount() (int, []string) {
	c.r.errMu.Lock()
	defer c.r.errMu.Unlock()
	return c.r.errs, append([]string(nil), c.r.sample...)
}

// fillFailure is why a fill's failed requests end a ceiling ("" when none
// failed): its hosts are missing from the estate, which is then smaller than
// reported.
func fillFailure(unavailable int64, errs int, sample []string) string {
	switch {
	case unavailable > 0:
		return fmt.Sprintf("fill: %d commands answered 503", unavailable)
	case errs > 0:
		return fmt.Sprintf("fill: %d request errors: %s", errs, strings.Join(sample, "; "))
	}
	return ""
}

// pollEvery is the visibility poll interval for the estate: the nodes
// query returns every host, so it is polled less often as the estate
// grows (1 s up to 20,000 hosts, then 1 s per 20,000).
func pollEvery(hosts int) time.Duration {
	return max(time.Second, time.Duration(hosts/20000)*time.Second)
}

// watchLag polls visibility every interval until ctx ends, recording the
// lag from start; it returns the readings, the catalogs still pending at the
// last of them, and the failed polls. A failed poll is counted and skipped,
// not a request error: a backend slow to answer the whole-estate query under
// load must not end the step for it (the lag readings around it still tell;
// SizeStep.gate fails a size whose readings are too few or too early to tell).
func (c *ceilingRun) watchLag(ctx context.Context, start time.Time) (out []lagSample, pending, failed int, err error) {
	every := pollEvery(c.r.m.hosts)
	q := "/pdb/query/v4/nodes?query=" + url.QueryEscape(visibleQuery)
	for {
		select {
		case <-ctx.Done():
			return out, pending, failed, nil
		case <-time.After(every):
		}
		applied := make([]int64, c.r.m.hosts)
		for h := range applied {
			applied[h] = c.r.applied[h].Load()
		}
		body, err := c.r.c.get(context.WithoutCancel(ctx), c.r.c.compiler, q, http.StatusOK)
		if err != nil {
			failed++
			c.r.logf("visibility poll failed (skipped): %v", err)
			continue
		}
		n, oldest, err := pendingVisibility(c.r.m, body, applied)
		if err != nil {
			return out, pending, failed, err
		}
		pending = n
		now := time.Now()
		lag := 0.0
		if n > 0 {
			lag = now.Sub(oldest).Seconds()
		}
		out = append(out, lagSample{T: round(now.Sub(start).Seconds()), Lag: round(lag)})
	}
}

// drain waits until every catalog sent is queryable, up to timeout, and
// returns how long it took.
func (c *ceilingRun) drain(ctx context.Context, timeout time.Duration) (time.Duration, error) {
	start := time.Now()
	q := "/pdb/query/v4/nodes?query=" + url.QueryEscape(visibleQuery)
	for {
		applied := make([]int64, c.r.m.hosts)
		for h := range applied {
			applied[h] = c.r.applied[h].Load()
		}
		body, err := c.r.c.get(ctx, c.r.c.compiler, q, http.StatusOK)
		if err == nil {
			var n int
			if n, _, err = pendingVisibility(c.r.m, body, applied); err == nil && n == 0 {
				return time.Since(start), nil
			}
		}
		if time.Since(start) > timeout {
			return time.Since(start), fmt.Errorf("not drained within %s (last poll: %v)", timeout, err)
		}
		select {
		case <-ctx.Done():
			return time.Since(start), ctx.Err()
		case <-time.After(pollEvery(c.r.m.hosts)):
		}
	}
}

// rateStep offers compiles with changed catalogs at rate a second for d,
// open-loop (at most maxInFlight under way), measuring as it goes.
func (c *ceilingRun) rateStep(ctx context.Context, rate float64, d time.Duration, maxInFlight int) (RateStep, error) {
	s := RateStep{Rate: rate}
	errs0, _ := c.errCount()
	tree0, err := c.smp.tree()
	if err != nil {
		return s, err
	}
	b0, t0, err := c.client()
	if err != nil {
		return s, err
	}
	st := &compileStats{}
	noise, err := startNoise(c.bench)
	if err != nil {
		return s, err
	}
	start := time.Now()
	ctx2, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	var lag []lagSample
	var lagErr error
	lagDone := make(chan struct{})
	go func() {
		defer close(lagDone)
		lag, s.PendingEnd, s.PollErrors, lagErr = c.watchLag(ctx2, start)
	}()
	slots := make(chan struct{}, maxInFlight)
	var wg sync.WaitGroup
	var next atomic.Int64
	var tick <-chan time.Time
	if c.rateTicks != nil {
		tick = c.rateTicks(ctx2.Done())
	} else {
		s.Due = int64(rate * d.Seconds())
		t := time.NewTicker(time.Duration(float64(time.Second) / rate))
		defer t.Stop()
		tick = t.C
	}
loop:
	for {
		ticked := false
		select {
		case <-ctx2.Done():
		case _, ticked = <-tick:
		}
		if !ticked {
			break loop
		}
		s.Offered++
		select {
		case slots <- struct{}{}:
		default:
			continue // the backend is behind: this compile is not offered
		}
		s.Sent++
		h := int((next.Add(1) - 1) % int64(c.r.m.hosts))
		wg.Go(func() {
			defer func() { <-slots }()
			c.r.compile(ctx, h, true, st)
		})
	}
	cancel() // a closed rateTicks ends the step before d: stop the lag watcher too
	wg.Wait()
	<-lagDone
	if err := ctx.Err(); err != nil {
		return s, err
	}
	if lagErr != nil {
		return s, lagErr
	}
	if s.Noise, err = noise.end(c.bench); err != nil {
		return s, err
	}
	s.Seconds = round(time.Since(start).Seconds())
	took := time.Since(start)
	s.Accepted = st.done.Load()
	s.Unavailable503 = st.unavailable.Load()
	s.Catalog, s.Facts = st.catalog.summary(took), st.facts.summary(took)
	s.Lag = lag
	if len(lag) > 0 {
		s.LagEnd = lag[len(lag)-1].Lag
	}
	if s.PSSPeakBytes, _ = c.smp.window(start, time.Now()); s.PSSPeakBytes == 0 {
		s.PSSPeakBytes, _ = c.smp.window(start.Add(-3*time.Second), time.Now())
	}
	tree1, err := c.smp.tree()
	if err != nil {
		return s, err
	}
	s.BackendCPU = round(tree1.CPUSeconds - tree0.CPUSeconds)
	s.BackendWriteBytes, s.WriteBytesPartial = writeDelta(tree0, tree1)
	b1, t1, err := c.client()
	if err != nil {
		return s, err
	}
	if t1 > t0 {
		s.ClientBusy = round((b1 - b0) / (t1 - t0))
	}
	s.GeneratorBound = s.ClientBusy >= 0.9 || s.unpaced()
	errs1, sample := c.errCount()
	s.Errors = errs1 - errs0
	if s.Errors > 0 {
		s.ErrorSample = sample
	}
	drained, err := c.drain(ctx, c.drainTimeout)
	s.DrainSeconds = round(drained.Seconds())
	if err != nil {
		if ctx.Err() != nil { // stopped from outside: no verdict on the backend
			return s, ctx.Err()
		}
		s.Verdict = "not drained after the step: " + err.Error()
		return s, nil
	}
	s.Verdict = s.verdict(c.budget)
	return s, nil
}

func (c *ceilingRun) rate(ctx context.Context, rates []float64, step time.Duration, maxInFlight int, visibleTimeout time.Duration) error {
	c.r.logf("%s rate ceiling: fill %d hosts", c.rep.Backend, c.r.m.hosts)
	errs0, _ := c.errCount()
	fill, err := c.r.ingest(ctx, c.smp, "fill", false, visibleTimeout)
	if err != nil {
		return err
	}
	c.rep.Fill = &fill
	errs1, sample := c.errCount()
	if why := fillFailure(fill.Unavailable503, errs1-errs0, sample); why != "" {
		c.rep.TopOut = why
		return c.save()
	}
	if err := c.save(); err != nil {
		return err
	}
	for _, rate := range rates {
		c.r.logf("%s rate ceiling: %s compiles/s for %s", c.rep.Backend, fmtNum(rate), step)
		s, err := c.rateStep(ctx, rate, step, maxInFlight)
		if err != nil {
			return err
		}
		c.rep.RateSteps = append(c.rep.RateSteps, s)
		c.r.logf("%s rate %s/s: sent %d of %d, accepted %d, catalog p99 %.0f ms, lag end %.0f s, client busy %.2f: %s",
			c.rep.Backend, fmtNum(rate), s.Sent, s.Offered, s.Accepted, s.Catalog.P99, s.LagEnd, s.ClientBusy, map[bool]string{true: "sustained", false: s.Verdict}[s.Verdict == ""])
		if s.Verdict != "" {
			c.rep.TopOut = fmt.Sprintf("%s/s: %s", fmtNum(rate), s.Verdict)
			c.rep.GeneratorBound = s.GeneratorBound
			return c.save()
		}
		c.rep.Sustained, c.rep.HostsAt30m = rate, rate*1800
		if err := c.save(); err != nil {
			return err
		}
	}
	c.rep.TopOut = "not reached: every step sustained"
	return c.save()
}

// grow makes the runner's estate hosts large, keeping the hosts it has.
func (c *ceilingRun) grow(hosts int) error {
	m, err := newModel(hosts, c.r.o.resources, profileRegular)
	if err != nil {
		return err
	}
	gens := make([]atomic.Int64, hosts)
	touches := make([]atomic.Int64, hosts)
	applied := make([]atomic.Int64, hosts)
	for h := range c.r.m.hosts {
		gens[h].Store(c.r.gens[h].Load())
		touches[h].Store(c.r.touches[h].Load())
		applied[h].Store(c.r.applied[h].Load())
	}
	c.r.m, c.r.gens, c.r.touches, c.r.applied = m, gens, touches, applied
	return nil
}

func (c *ceilingRun) size(ctx context.Context, sizes []int, paced time.Duration, factsTarget float64, visibleTimeout time.Duration) error {
	c.rep.FactsTargetMs = factsTarget
	free0, err := c.diskFree(c.dataRoot)
	if err != nil {
		return err
	}
	prev := 0
	for _, n := range sizes {
		free, err := c.diskFree(c.dataRoot)
		if err != nil {
			return err
		}
		if prev > 0 && free0 > free {
			if why := diskSkip(free0-free, free, c.minFree, prev, n); why != "" {
				c.rep.TopOut = why
				return c.save()
			}
		}
		step := SizeStep{Hosts: n}
		c.r.logf("%s size ceiling: grow to %d hosts", c.rep.Backend, n)
		if err := c.grow(n); err != nil {
			return err
		}
		c.r.firstHost = prev
		start := time.Now()
		b0, t0, err := c.client()
		if err != nil {
			return err
		}
		step.Noise = map[string]NoiseSummary{}
		noise, err := startNoise(c.bench)
		if err != nil {
			return err
		}
		errs0, _ := c.errCount()
		if step.Fill, err = c.r.ingest(ctx, c.smp, "grow", false, visibleTimeout); err != nil {
			return err
		}
		if step.Noise["fill"], err = noise.end(c.bench); err != nil {
			return err
		}
		c.r.firstHost = 0
		errs1, sample := c.errCount()
		if step.Gate = fillFailure(step.Fill.Unavailable503, errs1-errs0, sample); step.Gate != "" {
			step.PSSPeak = step.Fill.PSSPeakBytes
			c.rep.SizeSteps = append(c.rep.SizeSteps, step)
			c.rep.TopOut = fmt.Sprintf("%d hosts: %s", n, step.Gate)
			return c.save()
		}
		errs0 = errs1
		if noise, err = startNoise(c.bench); err != nil {
			return err
		}
		pacedStart := time.Now()
		ctx2, cancel := context.WithTimeout(ctx, paced)
		var lag []lagSample
		var lagErr error
		lagDone := make(chan struct{})
		go func() {
			defer close(lagDone)
			lag, _, step.PollErrors, lagErr = c.watchLag(ctx2, pacedStart)
		}()
		c.r.o.smallChange = true
		step.Paced, err = c.r.paced(ctx, paced)
		c.r.o.smallChange = false
		cancel()
		<-lagDone
		if err != nil {
			return err
		}
		if lagErr != nil {
			return lagErr
		}
		step.Lag = lag
		if step.Noise["paced"], err = noise.end(c.bench); err != nil {
			return err
		}
		errs1, sample = c.errCount()
		step.PacedErrors = errs1 - errs0
		step.PSSPeak, _ = c.smp.window(start, time.Now())
		_, step.PacedPSS = c.smp.window(pacedStart, time.Now())
		// A failed reading is returned once the step is saved without it.
		f, diskErr := c.diskFree(c.dataRoot)
		if diskErr == nil && free0 > f {
			step.DiskUsed = free0 - f
		}
		b1, t1, err := c.client()
		if err != nil {
			return err
		}
		if t1 > t0 {
			step.ClientBusy = round((b1 - b0) / (t1 - t0))
		}
		step.FactsOverTarget = step.Paced.FactsProbe.N > 0 && step.Paced.FactsProbe.P99 > factsTarget
		if step.FactsOverTarget && c.rep.FirstOverFacts == 0 {
			c.rep.FirstOverFacts = n
		}
		step.Gate = step.gate(c.budget, sample)
		c.rep.SizeSteps = append(c.rep.SizeSteps, step)
		facts := "–" // no sample, so no latency
		if step.Paced.FactsProbe.N > 0 {
			facts = fmt.Sprintf("%.2f ms", step.Paced.FactsProbe.P99)
		}
		disk := "–"
		if step.DiskUsed > 0 { // 0: not measured
			disk = fmt.Sprintf("%.1f GB", float64(step.DiskUsed)/1e9)
		}
		c.r.logf("%s size %d: fill queryable after %.0f s, paced %.2f compiles/s (%d late), facts p99 %s, PSS peak %.1f GB, disk %s: %s",
			c.rep.Backend, n, step.Fill.VisibleSeconds, step.Paced.CompilesPerSec, step.Paced.Late, facts,
			float64(step.PSSPeak)/1e9, disk, map[bool]string{true: "passed", false: step.Gate}[step.Gate == ""])
		if step.Gate != "" {
			c.rep.TopOut = fmt.Sprintf("%d hosts: %s", n, step.Gate)
			return errors.Join(c.save(), diskErr)
		}
		c.rep.LargestPassed = n
		if err := errors.Join(c.save(), diskErr); err != nil {
			return err
		}
		prev = n
	}
	c.rep.TopOut = "not reached: every size passed"
	return c.save()
}

func parseList[T any](s string, parse func(string) (T, error)) ([]T, error) {
	var out []T
	for _, f := range strings.Split(s, ",") {
		v, err := parse(strings.TrimSpace(f))
		if err != nil {
			return nil, fmt.Errorf("list %q: %w", s, err)
		}
		out = append(out, v)
	}
	return out, nil
}

// maxRate is the highest offered rate whose interval between compiles is at
// least 1 ns.
const maxRate = float64(time.Second)

// parseRates reads -rates: each must give time.NewTicker a positive
// interval, so above 0, at most maxRate and not so small that the interval
// overflows a Duration.
func parseRates(s string) ([]float64, error) {
	rates, err := parseList(s, func(f string) (float64, error) { return strconv.ParseFloat(f, 64) })
	if err != nil {
		return nil, fmt.Errorf("ceiling: -rates: %w", err)
	}
	for _, r := range rates {
		// Written so that NaN fails too.
		if !(r > 0 && r <= maxRate && float64(time.Second)/r < math.MaxInt64) {
			return nil, fmt.Errorf("ceiling: -rates %q: each rate must be above 0 and at most %.0f a second", s, maxRate)
		}
	}
	return rates, nil
}

// parseSizes reads -sizes: the estate sizes, growing from hosts.
func parseSizes(s string, hosts int) ([]int, error) {
	sizes, err := parseList(s, strconv.Atoi)
	if err != nil {
		return nil, fmt.Errorf("ceiling: -sizes: %w", err)
	}
	if sizes[0] != hosts {
		return nil, fmt.Errorf("ceiling: -sizes must start at -hosts (%d)", hosts)
	}
	for i := 1; i < len(sizes); i++ {
		if sizes[i] <= sizes[i-1] {
			return nil, fmt.Errorf("ceiling: -sizes must grow (%d after %d)", sizes[i], sizes[i-1])
		}
	}
	return sizes, nil
}

// checkCeilingFlags refuses a numeric flag that would fail, or measure
// nothing, only after the estate is filled.
func checkCeilingFlags(o options, step, paced, visibleTimeout time.Duration, maxInFlight int, budgetMB int64, factsTarget float64, limits noiseLimits) error {
	switch {
	case o.concurrency < 1:
		return errors.New("ceiling: -concurrency must be at least 1")
	case maxInFlight < 1:
		return errors.New("ceiling: -max-in-flight must be at least 1")
	case step <= 0:
		return errors.New("ceiling: -step must be above 0")
	case paced <= 0:
		return errors.New("ceiling: -duration must be above 0")
	case visibleTimeout <= 0:
		return errors.New("ceiling: -visible-timeout must be above 0")
	case budgetMB < 0 || budgetMB > math.MaxInt64>>20:
		return fmt.Errorf("ceiling: -memory-budget-mb must be within 0..%d", int64(math.MaxInt64>>20))
	}
	if err := errors.Join(
		checkRange("-change-pct", o.changePct, 0, 100),
		// Above 0: the smallest float is the least value allowed.
		checkRange("-facts-target", factsTarget, math.SmallestNonzeroFloat64, math.MaxFloat64),
		limits.check(),
	); err != nil {
		return fmt.Errorf("ceiling: %w", err)
	}
	return nil
}

// ceilingConfig is the settings ceiling.json records for a mode, beside the
// mode's own steps; compare.json's key names, where it has them.
func ceilingConfig(mode string, o options, m *model, limits noiseLimits) map[string]any {
	c := map[string]any{"hosts": o.hosts, "resources_own": ownResources + classesPerHost*m.perClass, "profile": profileRegular,
		"concurrency": o.concurrency, "tls_offered": []string{config.TLSGroupName(compareCurves[0])},
		"noise_max_cores": limits.maxCores, "noise_max_swap_mib_per_sec": limits.maxSwapMBs}
	if mode == "size" { // the paced phase's load
		c["change_pct"], c["run_interval_seconds"] = o.changePct, o.runInterval.Seconds()
	}
	return c
}

func ceilingCmd(args []string) error {
	fs := flag.NewFlagSet("ceiling", flag.ExitOnError)
	var o options
	var backend, mode, pids, rates, sizes, clientCPUs, dataRoot, minFree string
	var step, paced, visibleTimeout time.Duration
	var budgetMB int64
	var factsTarget float64
	var maxInFlight int
	limits := noiseFlags(fs)
	fs.StringVar(&o.dir, "dir", "", "directory written by `load setup`")
	fs.StringVar(&o.url, "url", "https://"+listenAddr, "backend API base URL")
	o.tlsFlags(fs)
	fs.StringVar(&o.metricsURL, "metrics-url", "", "vx-muro metrics URL (optional)")
	fs.StringVar(&backend, "backend", "", "backend label recorded in the report")
	fs.StringVar(&mode, "mode", "", "rate or size")
	fs.StringVar(&pids, "backend-pids", "", "comma-separated root process ids of the backend")
	fs.StringVar(&o.out, "out", "", "report path (default DIR/ceiling.json)")
	fs.IntVar(&o.hosts, "hosts", 10000, "rate: the estate; size: its first size")
	fs.IntVar(&o.resources, "resources", 1500, "resources in each host's own catalog")
	fs.StringVar(&rates, "rates", "5,10,20,40,80,160", "rate: offered compiles a second, in order")
	fs.DurationVar(&step, "step", 3*time.Minute, "rate: how long each rate is held")
	fs.IntVar(&maxInFlight, "max-in-flight", 512, "rate: most compiles under way at once")
	fs.StringVar(&sizes, "sizes", "10000,20000,40000,80000,160000,320000,640000", "size: estate sizes, in order")
	fs.DurationVar(&paced, "duration", 5*time.Minute, "size: paced phase per size")
	fs.Float64Var(&factsTarget, "facts-target", 5, "size: facts p99 target in ms (recorded, not a hard gate)")
	fs.DurationVar(&o.runInterval, "run-interval", 30*time.Minute, "Puppet run interval")
	fs.Float64Var(&o.changePct, "change-pct", 10, "size: percent of the paced phase's compiles that submit a small change (as `load compare`)")
	fs.IntVar(&o.concurrency, "concurrency", 16, "concurrent compiles in fill passes and the paced phase")
	fs.Int64Var(&budgetMB, "memory-budget-mb", 0, "the backend's memory budget (0: none)")
	fs.StringVar(&clientCPUs, "client-cpus", "", "the generator's CPU list, for its saturation")
	fs.StringVar(&dataRoot, "data-root", "", "size: the filesystem the stores are on, for the disk estimate")
	fs.StringVar(&minFree, "min-free", "8G", "size: free space the next size must leave there")
	fs.DurationVar(&visibleTimeout, "visible-timeout", 12*time.Hour, "longest a fill may take to become queryable")
	fs.StringVar(&o.mode, "log", "human", "human, or llm (quiet)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if o.dir == "" || backend == "" || pids == "" || clientCPUs == "" {
		return errors.New("ceiling: -dir, -backend, -backend-pids and -client-cpus are required")
	}
	if mode != "rate" && mode != "size" {
		return errors.New("ceiling: -mode must be rate or size")
	}
	if mode == "size" && dataRoot == "" {
		return errors.New("ceiling: -mode size needs -data-root")
	}
	if err := checkCeilingFlags(o, step, paced, visibleTimeout, maxInFlight, budgetMB, factsTarget, *limits); err != nil {
		return err
	}
	var rs []float64
	var ss []int
	var err error
	if mode == "rate" {
		rs, err = parseRates(rates)
	} else {
		ss, err = parseSizes(sizes, o.hosts)
	}
	if err != nil {
		return err
	}
	roots, err := parseList(pids, strconv.Atoi)
	if err != nil {
		return err
	}
	cpus, err := parseCPUList(clientCPUs)
	if err != nil {
		return err
	}
	free, err := parseBytes(minFree)
	if err != nil {
		return err
	}
	o.tlsDefaults()
	o.curves = compareCurves
	if o.out == "" {
		o.out = filepath.Join(o.dir, "ceiling.json")
	}
	o.writers, o.factsProbe, o.profile, o.label = 1, true, profileRegular, backend
	m, err := newModel(o.hosts, o.resources, profileRegular)
	if err != nil {
		return err
	}
	// The largest estate has the shortest interval between compiles.
	largest := o.hosts
	if mode == "size" {
		largest = ss[len(ss)-1]
	}
	if err := checkRunInterval(o.runInterval, largest); err != nil {
		return fmt.Errorf("ceiling: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	r, err := newRunner(o, m)
	if err != nil {
		return err
	}
	if err := r.c.waitReady(ctx, 10*time.Minute); err != nil {
		return err
	}
	smp := &treeSampler{roots: roots}
	if _, err := smp.cpu(); err != nil {
		return err
	}
	bench, err := benchCPUFunc(roots)
	if err != nil {
		return err
	}
	done := make(chan struct{})
	defer close(done)
	go smp.run(done, 2*time.Second)
	c := &ceilingRun{r: r, smp: smp, client: clientCPU{cpus}.read, drainTimeout: 30 * time.Minute, budget: budgetMB << 20, out: o.out, dataRoot: dataRoot, minFree: free, limits: *limits, bench: bench, diskFree: diskFree,
		rep: &CeilingReport{Backend: backend, Mode: mode, Started: time.Now().UTC().Format(time.RFC3339),
			Config: ceilingConfig(mode, o, m, *limits)}}
	c.rep.Config["memory_budget_mb"], c.rep.Config["client_cpus"] = budgetMB, clientCPUs
	switch mode {
	case "rate":
		c.rep.Config["rates"], c.rep.Config["step_seconds"], c.rep.Config["max_in_flight"] = rs, step.Seconds(), maxInFlight
		err = c.rate(ctx, rs, step, maxInFlight, visibleTimeout)
		if err == nil {
			err = smp.failed()
		}
		return err
	default:
		c.rep.Config["sizes"], c.rep.Config["paced_seconds"], c.rep.Config["facts_target_ms"] = ss, paced.Seconds(), factsTarget
		err = c.size(ctx, ss, paced, factsTarget, visibleTimeout)
		if err == nil {
			err = smp.failed()
		}
		return err
	}
}
