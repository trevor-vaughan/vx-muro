package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

type runner struct {
	o   options
	m   *model
	c   *client
	smp *sampler
	// gens[h] is host h's catalog generation; one compile per host runs at a
	// time, but phases hand hosts between goroutines.
	gens []atomic.Int64
	// touches[h] is host h's small changes so far (model.catalog's touch).
	touches []atomic.Int64
	// applied[h] is when host h's last accepted catalog was sent (Unix
	// nanoseconds), for the visibility poller.
	applied []atomic.Int64
	// firstHost is where a pass starts: 0, or the first new host when the
	// size ceiling grows the estate.
	firstHost int
	// readersInFlight is the number of /v1 and facts reads under way.
	readersInFlight atomic.Int64
	// pacedTicks, when set (tests), replaces paced's ticker: each value
	// offers one compile and closing it ends the phase.
	pacedTicks <-chan time.Time
	// idleProbe is how long the separate prober runs with nothing writing.
	idleProbe time.Duration
	// signal sends a signal to vx-muro, for the execution trace (trace.go).
	signal func(syscall.Signal) error

	errMu  sync.Mutex
	errs   int
	sample []string
}

func newRunner(o options, m *model) (*runner, error) {
	c, err := newClient(o, o.concurrency+o.writers+32)
	if err != nil {
		return nil, err
	}
	r := &runner{o: o, m: m, c: c, gens: make([]atomic.Int64, m.hosts), touches: make([]atomic.Int64, m.hosts), applied: make([]atomic.Int64, m.hosts),
		idleProbe: 30 * time.Second}
	r.smp = newSampler(filepath.Join(o.dir, "data"), o.pid, o.serverLog, r.readersInFlight.Load)
	if o.trace {
		if o.pid <= 0 {
			return nil, errors.New("-trace needs -server-pid, the vx-muro to signal")
		}
		r.signal = processSignaller(o.pid)
	}
	return r, nil
}

// fail counts a request that failed other than with a 503, keeping the
// first few messages for the report. A request cut off because its phase
// ended (ctx done) is not a failure.
func (r *runner) fail(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return
	}
	r.errMu.Lock()
	defer r.errMu.Unlock()
	r.errs++
	if len(r.sample) < 10 {
		r.sample = append(r.sample, err.Error())
	}
}

// compileStats is what a set of compiles measured. group is the
// collections with a filter (a Nagios_host group, 50 rows), all those
// without (every Sshkey in profile a, every Nagios_host in profile b).
type compileStats struct {
	facts, catalog, group, all latencies
	unavailable, done, changed atomic.Int64
	groupRows, allRows         atomic.Int64
	allBytes                   atomic.Int64
}

// compile does what one agent run does to PuppetDB through the server:
// facts, then the compile's collections (the profile's), then the catalog
// with the collected resources in it. changed moves the host to a new
// generation (about a tenth of its resources), or with o.smallChange gives
// it a small change (three resources' parameters).
func (r *runner) compile(ctx context.Context, h int, changed bool, st *compileStats) {
	name := certname(h)
	gen, touch := r.gens[h].Load(), r.touches[h].Load()
	switch {
	case changed && r.o.smallChange:
		touch = r.touches[h].Add(1)
	case changed:
		gen = r.gens[h].Add(1)
	}
	now := time.Now()
	facts, err := factsJSON(r.m.facts(h, now))
	if err != nil {
		r.fail(ctx, err)
		return
	}
	if !r.send(ctx, "replace_facts", 5, name, now, facts, &st.facts, st) {
		return
	}

	var rows []map[string]any
	for _, q := range r.m.collections(h) {
		got, n, took, err := r.c.collect(ctx, q.typ, name, q.filter)
		if err != nil {
			r.fail(ctx, err)
			return
		}
		if q.filter != "" {
			st.group.add(took)
			st.groupRows.Add(int64(len(got)))
		} else {
			st.all.add(took)
			st.allRows.Add(int64(len(got)))
			st.allBytes.Add(int64(n))
		}
		rows = append(rows, got...)
	}
	collected, err := collectedFrom(rows)
	if err != nil {
		r.fail(ctx, err)
		return
	}

	now = time.Now()
	body, err := catalogJSON(r.m.catalog(h, int(gen), collected, now, int(touch)))
	if err != nil {
		r.fail(ctx, err)
		return
	}
	if r.send(ctx, "replace_catalog", 9, name, now, body, &st.catalog, st) {
		r.applied[h].Store(now.UnixNano())
		st.done.Add(1)
		if changed {
			st.changed.Add(1)
		}
	}
}

// send posts a command and records its latency; it reports whether the
// command was applied.
func (r *runner) send(ctx context.Context, command string, version int, name string, ts time.Time, body []byte, l *latencies, st *compileStats) bool {
	t := time.Now()
	code, err := r.c.command(ctx, command, version, name, ts, body)
	switch {
	case err != nil:
		r.fail(ctx, err)
		return false
	case code == http.StatusServiceUnavailable:
		st.unavailable.Add(1)
		return false
	}
	l.add(time.Since(t))
	return true
}

// PhaseReport is one phase's measurements.
type PhaseReport struct {
	Seconds  float64 `json:"seconds"`
	Compiles int64   `json:"compiles"`
	// ChangedCatalogs counts the compiles whose catalog was submitted
	// changed and accepted (the rest were submitted unchanged).
	ChangedCatalogs int64   `json:"changed_catalogs"`
	CompilesPerSec  float64 `json:"compiles_per_sec"`
	Unavailable503  int64   `json:"unavailable_503"`
	Facts           Summary `json:"replace_facts"`
	Catalog         Summary `json:"replace_catalog"`
	Nagios          Summary `json:"collect_nagios_host"`
	NagiosRowsAvg   float64 `json:"collect_nagios_host_rows_avg"`
	Sshkey          Summary `json:"collect_sshkey"`
	SshkeyRowsAvg   float64 `json:"collect_sshkey_rows_avg"`
	SshkeyKBAvg     float64 `json:"collect_sshkey_kb_avg"`
	// Probe is the paced phase's 50-row collection prober in the
	// generator's process, ProbeSeparate the same from a process of its own
	// (`load probe`); Late counts compiles that had to wait for one of the
	// concurrency slots.
	Probe         Summary `json:"probe_collect_50_rows,omitzero"`
	ProbeSeparate Summary `json:"probe_collect_50_rows_separate_process,omitzero"`
	FactsProbe    Summary `json:"probe_facts,omitzero"`
	Late          int     `json:"late_compiles,omitempty"`
	// Unchanged is how many catalogs vx-muro found unchanged (its
	// vx_muro_catalogs_unchanged_total) during the phase.
	Unchanged *int64 `json:"catalogs_unchanged,omitempty"`
	// ServerCollectOver5ms is the share of collections vx-muro itself took
	// more than 5 ms to answer (its collection duration histogram).
	ServerCollectOver5ms *float64 `json:"server_collect_over_5ms_share,omitempty"`
	// MetricsMissing marks a phase whose metrics scrapes did not give the
	// two figures above, which are then left out; they are also left out,
	// unmarked, without a metrics URL (OpenVoxDB).
	MetricsMissing bool        `json:"metrics_missing,omitempty"`
	WAL            WALSummary  `json:"wal"`
	Process        ProcSummary `json:"process"`
}

// setServerFigures sets p's vx-muro figures from the scrapes before and
// after the phase. Both must hold every series they are taken from.
func (p *PhaseReport) setServerFigures(before, after map[string]float64) error {
	const count, fast = "vx_muro_collection_duration_seconds_count", `vx_muro_collection_duration_seconds_bucket{le="0.005"}`
	for _, name := range []string{unchangedMetric, count, fast} {
		_, okBefore := before[name]
		_, okAfter := after[name]
		if !okBefore || !okAfter {
			return fmt.Errorf("metrics: %s not scraped before and after the phase", name)
		}
	}
	unchanged := int64(after[unchangedMetric] - before[unchangedMetric])
	over := 0.0
	if n := after[count] - before[count]; n > 0 {
		over = round(1 - (after[fast]-before[fast])/n)
	}
	p.Unchanged, p.ServerCollectOver5ms = &unchanged, &over
	return nil
}

// serverFigures scrapes vx-muro before a phase; the returned function
// scrapes again after it and sets the phase's server figures, or marks them
// missing. Without a metrics URL it scrapes nothing.
func (r *runner) serverFigures(ctx context.Context) (after func(*PhaseReport)) {
	if r.o.metricsURL == "" {
		return func(*PhaseReport) {}
	}
	before, beforeErr := scrape(ctx, r.o.metricsURL)
	return func(p *PhaseReport) {
		now, err := scrape(ctx, r.o.metricsURL)
		if err = errors.Join(beforeErr, err); err == nil {
			err = p.setServerFigures(before, now)
		}
		if err != nil {
			p.MetricsMissing = true
			fmt.Fprintln(os.Stderr, "load:", err)
		}
	}
}

func (r *runner) phaseReport(st *compileStats, took time.Duration) (PhaseReport, error) {
	wal, proc, err := r.smp.window()
	p := PhaseReport{
		Seconds: round(took.Seconds()), Compiles: st.done.Load(), ChangedCatalogs: st.changed.Load(), Unavailable503: st.unavailable.Load(),
		Facts: st.facts.summary(took), Catalog: st.catalog.summary(took),
		Nagios: st.group.summary(took), Sshkey: st.all.summary(took), WAL: wal, Process: proc,
	}
	p.CompilesPerSec = round(float64(p.Compiles) / took.Seconds())
	if p.Nagios.N > 0 {
		p.NagiosRowsAvg = round(float64(st.groupRows.Load()) / float64(p.Nagios.N))
	}
	if p.Sshkey.N > 0 {
		p.SshkeyRowsAvg = round(float64(st.allRows.Load()) / float64(p.Sshkey.N))
		p.SshkeyKBAvg = round(float64(st.allBytes.Load()) / 1024 / float64(p.Sshkey.N))
	}
	return p, err
}

// pass compiles every host from r.firstHost on once with workers goroutines.
func (r *runner) pass(ctx context.Context, workers int, changed bool, progress string) (PhaseReport, error) {
	r.smp.reset()
	server := r.serverFigures(ctx)
	st := &compileStats{}
	var next atomic.Int64
	next.Store(int64(r.firstHost))
	start := time.Now()
	stopProgress := r.progress(progress, func() int64 { return st.done.Load() })
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for ctx.Err() == nil {
				h := int(next.Add(1) - 1)
				if h >= r.m.hosts {
					return
				}
				r.compile(ctx, h, changed, st)
			}
		})
	}
	wg.Wait()
	stopProgress()
	if err := ctx.Err(); err != nil {
		return PhaseReport{}, err
	}
	p, err := r.phaseReport(st, time.Since(start))
	server(&p)
	return p, err
}

// steady compiles hosts round-robin for d with workers goroutines, each
// catalog changed with probability changePct/100: the estate at its normal
// churn, run as fast as vx-muro takes it.
func (r *runner) steady(ctx context.Context, workers int, d time.Duration) (PhaseReport, error) {
	r.smp.reset()
	server := r.serverFigures(ctx)
	st := &compileStats{}
	var next atomic.Int64
	ctx2, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	start := time.Now()
	stopProgress := r.progress("steady", func() int64 { return st.done.Load() })
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			rng := rand.New(rand.NewPCG(uint64(w), 1))
			for ctx2.Err() == nil {
				h := int((next.Add(1) - 1) % int64(r.m.hosts))
				r.compile(ctx2, h, rng.Float64()*100 < r.o.changePct, st)
			}
		})
	}
	wg.Wait()
	stopProgress()
	if err := ctx.Err(); err != nil {
		return PhaseReport{}, err
	}
	p, err := r.phaseReport(st, time.Since(start))
	server(&p)
	return p, err
}

// checkRunInterval refuses a run interval that leaves paced no time between
// one compile and the next in an estate of hosts.
func checkRunInterval(d time.Duration, hosts int) error {
	if d/time.Duration(hosts) <= 0 {
		return fmt.Errorf("-run-interval %s: must be at least 1ns for each of the %d hosts", d, hosts)
	}
	return nil
}

// paced compiles at the estate's own rate for d: one compile every
// run_interval/hosts, so each host once per run interval; changePct percent
// of the compiles, chosen by the order they are offered (inShare), submit a
// changed catalog, the same ones for every backend and repeat (a random draw
// left some windows with none). When the profile exports, a prober meanwhile
// collects a 50-row Nagios_host group 20 times a second, so collection
// latency has enough samples at any estate size; with o.factsProbe another
// looks up one host's facts 20 times a second.
func (r *runner) paced(ctx context.Context, d time.Duration) (PhaseReport, error) {
	r.smp.reset()
	server := r.serverFigures(ctx)
	st := &compileStats{}
	var probe, factsProbe latencies
	ctx2, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	start := time.Now()
	slots := make(chan struct{}, r.o.concurrency)
	var wg sync.WaitGroup
	var stopSeparate func() (Summary, error)
	// Started before the probes, stopped after the last of them, so the
	// trace holds every request the phase measures.
	stopTrace := r.startTrace(ctx)
	defer stopTrace()
	if r.m.exports() {
		wg.Go(func() { r.probeLoop(ctx, ctx2, 50*time.Millisecond, 3, r.probeCollect, &probe) })
		var err error
		if stopSeparate, err = r.separateProbe(r.slowProbesPath()); err != nil {
			r.fail(ctx, err)
		}
	}
	if r.o.factsProbe {
		wg.Go(func() { r.probeLoop(ctx, ctx2, 50*time.Millisecond, 4, r.probeFacts, &factsProbe) })
	}
	offered := 0
	tick := r.pacedTicks
	if tick == nil {
		t := time.NewTicker(r.o.runInterval / time.Duration(r.m.hosts))
		defer t.Stop()
		tick = t.C
	}
	late := 0
	for h := 0; ; h = (h + 1) % r.m.hosts {
		ticked := false
		select {
		case <-ctx2.Done():
		case _, ticked = <-tick:
		}
		if ctx2.Err() != nil || !ticked {
			break
		}
		changed := inShare(offered, r.o.changePct)
		offered++
		select {
		case slots <- struct{}{}:
		default:
			late++
			slots <- struct{}{}
		}
		// The phase's end stops new compiles; one under way finishes (ctx,
		// not ctx2): a request cut off mid-flight is not what an agent
		// does, and OpenVoxDB answers the disconnect by terminating the
		// query's PostgreSQL connection, failing an unrelated later query.
		wg.Go(func() {
			defer func() { <-slots }()
			r.compile(ctx, h, changed, st)
		})
	}
	cancel() // a closed pacedTicks ends the phase before d: stop the probes too
	wg.Wait()
	var separate Summary
	if stopSeparate != nil {
		var err error
		if separate, err = stopSeparate(); err != nil {
			r.fail(ctx, err)
		}
	}
	stopTrace()
	if err := ctx.Err(); err != nil {
		return PhaseReport{}, err
	}
	p, err := r.phaseReport(st, time.Since(start))
	server(&p)
	p.Probe = probe.summary(time.Since(start))
	p.ProbeSeparate = separate
	p.FactsProbe = factsProbe.summary(time.Since(start))
	p.Late = late
	return p, err
}

// probeLoop runs probe every interval (back to back when 0) until until
// ends, recording each latency in l; requests run under ctx, so the last
// one finishes rather than being cut off. seed picks the hosts probed.
func (r *runner) probeLoop(ctx, until context.Context, every time.Duration, seed uint64, probe func(context.Context, int) (time.Duration, error), l *latencies) {
	rng := rand.New(rand.NewPCG(7, seed))
	var tick <-chan time.Time
	if every > 0 {
		t := time.NewTicker(every)
		defer t.Stop()
		tick = t.C
	}
	for {
		if tick != nil {
			select {
			case <-until.Done():
			case <-tick:
			}
		}
		if until.Err() != nil {
			return
		}
		took, err := probe(ctx, rng.IntN(r.m.hosts))
		if err != nil {
			r.fail(ctx, err)
			continue
		}
		l.add(took)
	}
}

// probeCollect collects the 50-row Nagios_host group host h collects and
// checks the row count.
func (r *runner) probeCollect(ctx context.Context, h int) (time.Duration, error) {
	rows, _, took, err := r.c.collect(ctx, "Nagios_host", certname(h), fmt.Sprintf(`["=","tag",%q]`, groupTag(r.m.collectGroup(h))))
	if err != nil {
		return 0, err
	}
	if len(rows) != groupSize*nagiosPerHost {
		return 0, fmt.Errorf("probe from %s: %d rows, want %d", certname(h), len(rows), groupSize*nagiosPerHost)
	}
	return took, nil
}

// probeFacts looks up host h's facts as the terminus's facts indirector
// does and checks that some came back.
func (r *runner) probeFacts(ctx context.Context, h int) (time.Duration, error) {
	start := time.Now()
	body, err := r.c.get(ctx, r.c.compiler, "/pdb/query/v4/nodes/"+url.PathEscape(certname(h))+"/facts", http.StatusOK)
	took := time.Since(start)
	if err != nil {
		return 0, err
	}
	if len(bytes.TrimSpace(body)) <= 2 {
		return 0, fmt.Errorf("facts of %s: %q", certname(h), body)
	}
	return took, nil
}

// ReadStats are the reads a mixed step made, by kind. Each read is one
// request and at most a few SQLite read transactions, so its latency bounds
// how long those transactions stayed open.
type ReadStats struct {
	Facts        Summary `json:"facts_lookup"`
	HostResource Summary `json:"v1_host_resources"`
	Resource     Summary `json:"v1_resource"`
	Dependents   Summary `json:"v1_dependents"`
	ClassHosts   Summary `json:"v1_hosts_with_class"`
}

// StepReport is one mixed-phase step: writers plus Readers readers.
type StepReport struct {
	Readers        int         `json:"readers"`
	Seconds        float64     `json:"seconds"`
	Compiles       int64       `json:"compiles"`
	Unavailable503 int64       `json:"unavailable_503"`
	Catalog        Summary     `json:"replace_catalog"`
	Facts          Summary     `json:"replace_facts"`
	Reads          ReadStats   `json:"reads"`
	WAL            WALSummary  `json:"wal"`
	Process        ProcSummary `json:"process"`
}

// mixed runs writers compiling changed catalogs flat out while stepping the
// number of readers through o.readers. The readers use what reads SQLite:
// facts lookups and the /v1 API (collection is answered from memory).
func (r *runner) mixed(ctx context.Context) ([]StepReport, error) {
	var steps []StepReport
	for _, n := range r.o.readers {
		r.smp.reset()
		st := &compileStats{}
		var rs [5]latencies
		ctx2, cancel := context.WithTimeout(ctx, r.o.step)
		start := time.Now()
		var wg sync.WaitGroup
		var next atomic.Int64
		for range r.o.writers {
			wg.Go(func() {
				for ctx2.Err() == nil {
					r.compile(ctx2, int((next.Add(1)-1)%int64(r.m.hosts)), true, st)
				}
			})
		}
		for i := range n {
			wg.Go(func() { r.read(ctx2, uint64(i), &rs) })
		}
		wg.Wait()
		cancel()
		if err := ctx.Err(); err != nil {
			return steps, err
		}
		took := time.Since(start)
		wal, proc, err := r.smp.window()
		if err != nil {
			return steps, err
		}
		s := StepReport{
			Readers: n, Seconds: round(took.Seconds()), Compiles: st.done.Load(), Unavailable503: st.unavailable.Load(),
			Catalog: st.catalog.summary(took), Facts: st.facts.summary(took), WAL: wal, Process: proc,
			Reads: ReadStats{rs[0].summary(took), rs[1].summary(took), rs[2].summary(took), rs[3].summary(took), rs[4].summary(took)},
		}
		r.logf("mixed readers=%d: catalogs %.1f/s p50 %.0fms p99 %.0fms; wal max %d frames, %d restarts",
			n, s.Catalog.PerSec, s.Catalog.P50, s.Catalog.P99, wal.MaxFrames, wal.Restarts)
		steps = append(steps, s)
	}
	return steps, nil
}

// read loops over the read mix until ctx ends.
func (r *runner) read(ctx context.Context, seed uint64, rs *[5]latencies) {
	rng := rand.New(rand.NewPCG(seed, 2))
	for i := 0; ctx.Err() == nil; i++ {
		h := rng.IntN(r.m.hosts)
		name := url.PathEscape(certname(h))
		k := r.m.classes[h][rng.IntN(classesPerHost)]
		var hc *http.Client
		var path string
		switch i % 5 {
		case 0:
			hc, path = r.c.compiler, "/pdb/query/v4/nodes/"+name+"/facts"
		case 1:
			hc, path = r.c.reader, "/v1/hosts/"+name+"/resources?type=File"
		case 2:
			hc, path = r.c.reader, "/v1/hosts/"+name+"/resources/"+url.PathEscape(wire.Ref{Type: "Class", Title: className(k)}.String())
		case 3:
			hc, path = r.c.reader, "/v1/hosts/"+name+"/resources/"+url.PathEscape(member(k, 1, 0, 0).Ref().String())+"/dependents"
		default:
			hc, path = r.c.reader, "/v1/resources?type=Class&title="+url.QueryEscape(className(k))
		}
		r.readersInFlight.Add(1)
		t := time.Now()
		_, err := r.c.get(ctx, hc, path, http.StatusOK)
		d := time.Since(t)
		r.readersInFlight.Add(-1)
		if err != nil {
			r.fail(ctx, err)
			continue
		}
		rs[i%5].add(d)
	}
}

// progress logs done every 15s until the returned stop is called.
func (r *runner) progress(phase string, done func() int64) func() {
	stop := make(chan struct{})
	var wg sync.WaitGroup
	start := time.Now()
	wg.Go(func() {
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				n := done()
				r.logf("%s: %d compiles in %s (%.1f/s)", phase, n, time.Since(start).Round(time.Second), float64(n)/time.Since(start).Seconds())
			}
		}
	})
	return func() { close(stop); wg.Wait() }
}

func (r *runner) logf(format string, args ...any) {
	if r.o.mode == "human" {
		fmt.Printf("%s "+format+"\n", append([]any{time.Now().Format("15:04:05")}, args...)...)
	}
}

// run runs the phases in order and returns the report. A report is returned
// with whatever was measured even when a phase fails.
func (r *runner) run(ctx context.Context) (*Report, error) {
	if err := r.c.waitReady(ctx, time.Minute); err != nil {
		return nil, err
	}
	stop := make(chan struct{})
	defer close(stop)
	go r.smp.run(stop, 250*time.Millisecond)

	rep := &Report{Config: reportConfig(r.o, r.m), Started: time.Now().UTC().Format(time.RFC3339), Noise: map[string]NoiseSummary{}}
	rep.Config["noise_max_cores"], rep.Config["noise_max_swap_mib_per_sec"] = r.o.limits.maxCores, r.o.limits.maxSwapMBs
	if r.o.trace {
		rep.Trace, rep.BuildTag = true, traceBuildTag
	}
	finish := func(err error) (*Report, error) {
		rep.Contaminated = r.o.limits.verdict(rep.Noise)
		r.errMu.Lock()
		rep.RequestErrors, rep.RequestErrorSample = r.errs, r.sample
		r.errMu.Unlock()
		if r.o.metricsURL != "" {
			server, serr := scrape(ctx, r.o.metricsURL)
			if serr != nil {
				fmt.Fprintln(os.Stderr, "load:", serr)
			}
			rep.Server = server
		}
		rep.evaluate(r.o)
		return rep, err
	}
	dataDir := filepath.Join(r.o.dir, "data")
	storeMB := func() float64 {
		n, err := dirBytes(dataDir)
		if err != nil {
			r.fail(ctx, err)
		}
		return round(float64(n) / (1 << 20))
	}

	var err error
	r.logf("populate: %d hosts, %d concurrent compiles", r.m.hosts, r.o.concurrency)
	if err = r.measure(rep, "populate", func() (err error) {
		rep.Populate, err = r.pass(ctx, r.o.concurrency, false, "populate")
		return err
	}); err != nil {
		return finish(err)
	}
	rep.StoreMBAfterPopulate = storeMB()
	// A host's first catalog holds only the Sshkeys of hosts populated before
	// it, so every host's second catalog differs. Settle recompiles every
	// host once so the phases after it start from complete catalogs and the
	// steady phase's unchanged catalogs really are unchanged.
	r.logf("settle: every host again, catalogs now with every other host's Sshkey")
	if err = r.measure(rep, "settle", func() (err error) {
		rep.Settle, err = r.pass(ctx, r.o.concurrency, false, "settle")
		return err
	}); err != nil {
		return finish(err)
	}
	if r.o.purgePct > 0 {
		// A sweep runs every node_ttl/10 (at least 1 s, at most 1 h); allow
		// two, and 30 minutes for the purge itself.
		tick := max(min(r.o.nodeTTL/10, time.Hour), time.Second)
		cfg, _, err := config.Load(filepath.Join(r.o.dir, "vx-muro.yaml"), nil, config.PuppetDefaults{})
		if err != nil {
			return finish(fmt.Errorf("purge: reading the server's config: %w", err))
		}
		r.logf("purge: %.1f%% of hosts, node_ttl = node_purge_ttl = %s, tail = write_timeout = %s", r.o.purgePct, r.o.nodeTTL, cfg.WriteTimeout)
		if rep.Purge, err = r.purge(ctx, r.o.nodeTTL+2*tick+30*time.Minute, cfg.WriteTimeout, storeMB); err != nil {
			return finish(err)
		}
		rep.StoreMBEnd = storeMB()
		return finish(nil)
	}
	if r.m.exports() {
		r.logf("idle: the separate prober alone for %s, nothing writing", r.idleProbe)
		if err = r.measure(rep, "idle", func() (err error) {
			rep.IdleProbe, err = r.idle(ctx, r.idleProbe)
			return err
		}); err != nil {
			return finish(err)
		}
	}
	r.logf("paced: %s at the estate's rate (%.2f compiles/s), %.1f%% changed", r.o.duration,
		float64(r.m.hosts)/r.o.runInterval.Seconds(), r.o.changePct)
	if err = r.measure(rep, "paced", func() (err error) {
		rep.Paced, err = r.paced(ctx, r.o.duration)
		return err
	}); err != nil {
		return finish(err)
	}
	r.logf("steady: %s flat out at %.1f%% changed", r.o.duration, r.o.changePct)
	if err = r.measure(rep, "steady", func() (err error) {
		rep.Steady, err = r.steady(ctx, r.o.concurrency, r.o.duration)
		return err
	}); err != nil {
		return finish(err)
	}
	r.logf("full-estate change: every catalog different")
	if err = r.measure(rep, "full-change", func() (err error) {
		rep.FullChange, err = r.pass(ctx, r.o.concurrency, true, "full-change")
		return err
	}); err != nil {
		return finish(err)
	}
	rep.StoreMBAfterFullChange = storeMB()
	r.logf("mixed: %d writers, readers %v, %s each", r.o.writers, r.o.readers, r.o.step)
	if err = r.measure(rep, "mixed", func() (err error) {
		rep.Mixed, err = r.mixed(ctx)
		return err
	}); err != nil {
		return finish(err)
	}
	rep.StoreMBEnd = storeMB()
	return finish(nil)
}

// measure runs a phase and records the host's noise over it in rep.Noise.
// A failed phase records none. The roots are the server's process tree, when
// -server-pid gave it; the generator itself is always counted.
func (r *runner) measure(rep *Report, phase string, f func() error) error {
	var roots []int
	if r.o.pid > 0 {
		roots = []int{r.o.pid}
	}
	bench, err := benchCPUFunc(roots)
	if err != nil {
		return err
	}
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

// idle runs the separate prober for d while nothing else touches vx-muro:
// collection latency with no writes, from a process of its own.
func (r *runner) idle(ctx context.Context, d time.Duration) (Summary, error) {
	stop, err := r.separateProbe("")
	if err != nil {
		return Summary{}, err
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
	s, err := stop()
	if cerr := ctx.Err(); cerr != nil {
		return Summary{}, cerr
	}
	return s, err
}
