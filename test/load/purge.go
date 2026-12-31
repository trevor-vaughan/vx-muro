package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

// purgeFailuresMetric counts vx-muro's failed lifecycle expiries and
// incomplete purges.
const purgeFailuresMetric = "vx_muro_purge_failures_total"

// gatedRise is the rise in metric between two scrapes. A scrape that failed
// or lacks the series is an error, not a rise of zero: the purge phase passes
// only on a measured zero.
func gatedRise(before, after map[string]float64, metric string) (float64, error) {
	b, okB := before[metric]
	a, okA := after[metric]
	if !okB || !okA {
		return 0, fmt.Errorf("purge: %s not scraped before and after the phase", metric)
	}
	return a - b, nil
}

// PurgeReport is the purge phase's measurements.
type PurgeReport struct {
	Deactivated int `json:"deactivated_hosts"`
	// WaitSeconds runs from the deactivations to the first deactivated host
	// (in certname order) being gone: node_purge_ttl plus up to one
	// lifecycle tick (node_ttl / 10).
	WaitSeconds float64 `json:"wait_seconds"`
	// PurgeSeconds runs from the first to the last deactivated host (in
	// certname order) being gone, polled every 50 ms: the host batches after
	// the first one.
	PurgeSeconds float64 `json:"purge_seconds"`
	// KeepAlive is replace_facts for every active host, round robin, for the
	// whole phase: it keeps them from expiring, and its latency is what the
	// purge's hold on the single writer costs commands.
	KeepAlive      Summary `json:"keepalive_replace_facts"`
	Unavailable503 int64   `json:"unavailable_503"`
	WriteTimeouts  float64 `json:"write_timeouts"`
	// PurgeErrors is the rise in vx_muro_purge_failures_total over the
	// phase: lifecycle expiries that failed and purges left incomplete.
	PurgeErrors float64 `json:"purge_errors"`
	// Resource rows (vx_muro_resources, refreshed after each sweep) and store
	// size before and after.
	ResourcesBefore float64 `json:"resources_before"`
	ResourcesAfter  float64 `json:"resources_after"`
	StoreMBBefore   float64 `json:"store_mb_before"`
	StoreMBAfter    float64 `json:"store_mb_after"`
}

// inShare reports whether item i (from 0) is one of the pct percent chosen
// from a sequence: of the first n items floor(n*pct/100) are, spread evenly.
func inShare(i int, pct float64) bool {
	return int(float64(i+1)*pct/100) > int(float64(i)*pct/100)
}

// purgeSet returns the hosts the purge phase deactivates: pct percent of
// hosts, spread evenly over the host numbers.
func purgeSet(hosts int, pct float64) []int {
	var out []int
	for h := range hosts {
		if inShare(h, pct) {
			out = append(out, h)
		}
	}
	return out
}

// purge deactivates o.purgePct percent of the hosts and waits for vx-muro's
// lifecycle sweep to purge them (node_purge_ttl must be short in the server's
// config, and o.nodeTTL its node_ttl), while every active host sends facts
// round robin. It returns when the last deactivated host is gone plus tail,
// or fails if that takes longer than timeout. tail is at least the server's
// write_timeout, so the body garbage collection after the host batches, and
// a failing batch's count in vx_muro_purge_failures_total, fall inside the
// phase.
func (r *runner) purge(ctx context.Context, timeout, tail time.Duration, storeMB func() float64) (*PurgeReport, error) {
	gone := purgeSet(r.m.hosts, r.o.purgePct)
	if len(gone) == 0 {
		return nil, fmt.Errorf("purge: %.2f%% of %d hosts is no host", r.o.purgePct, r.m.hosts)
	}
	isGone := make([]bool, r.m.hosts)
	names := make([]string, len(gone))
	for i, h := range gone {
		isGone[h] = true
		names[i] = certname(h)
	}
	slices.Sort(names)
	var active []int
	for h := range r.m.hosts {
		if !isGone[h] {
			active = append(active, h)
		}
	}

	r.smp.reset()
	before, err := scrape(ctx, r.o.metricsURL)
	if err != nil {
		return nil, fmt.Errorf("purge: %w", err)
	}
	rep := &PurgeReport{Deactivated: len(gone), ResourcesBefore: before["vx_muro_resources"], StoreMBBefore: storeMB()}
	st := &compileStats{}
	ctx2, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var next atomic.Int64
	for range r.o.concurrency {
		wg.Go(func() {
			for ctx2.Err() == nil {
				h := active[int((next.Add(1)-1)%int64(len(active)))]
				now := time.Now()
				facts, err := factsJSON(r.m.facts(h, now))
				if err != nil {
					r.fail(ctx2, err)
					return
				}
				r.send(ctx2, "replace_facts", 5, certname(h), now, facts, &st.facts, st)
			}
		})
	}

	start := time.Now()
	for _, name := range names {
		body, err := wire.Canonical(map[string]any{"certname": name, "producer_timestamp": wireTime(time.Now())})
		if err != nil {
			cancel()
			wg.Wait()
			return nil, err
		}
		if code, err := r.c.command(ctx, "deactivate_node", 3, name, time.Now(), body); err != nil || code != http.StatusOK {
			cancel()
			wg.Wait()
			return nil, fmt.Errorf("purge: deactivate %s: status %d: %v", name, code, err)
		}
	}
	r.logf("purge: deactivated %d hosts; waiting for node_purge_ttl and the lifecycle sweep", len(gone))

	deadline := time.Now().Add(timeout)
	// lookup is nil once name is gone; else it says what answered.
	lookup := func(name string) error {
		_, err := r.c.get(ctx, r.c.compiler, "/pdb/query/v4/nodes/"+url.PathEscape(name)+"/facts", http.StatusNotFound)
		return err
	}
	var firstGone time.Time
	for _, name := range []string{names[0], names[len(names)-1]} {
		for err := lookup(name); err != nil; err = lookup(name) {
			if time.Now().After(deadline) {
				cancel()
				wg.Wait()
				// Clipped: a host still there answers with all its facts.
				return nil, fmt.Errorf("purge: %s not purged within %s; last lookup: %.300s", name, timeout, err)
			}
			select {
			case <-ctx.Done():
				cancel()
				wg.Wait()
				return nil, ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
		if firstGone.IsZero() {
			firstGone = time.Now()
		}
	}
	lastGone := time.Now()
	r.logf("purge: %d hosts purged %.1fs after deactivation, first to last %.1fs", len(gone),
		lastGone.Sub(start).Seconds(), lastGone.Sub(firstGone).Seconds())
	select {
	case <-ctx.Done():
	case <-time.After(tail):
	}
	cancel()
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	took := time.Since(start)
	after, err := scrape(ctx, r.o.metricsURL)
	if err != nil {
		return nil, fmt.Errorf("purge: %w", err)
	}
	rep.WaitSeconds = round(firstGone.Sub(start).Seconds())
	rep.PurgeSeconds = round(lastGone.Sub(firstGone).Seconds())
	rep.KeepAlive = st.facts.summary(took)
	rep.Unavailable503 = st.unavailable.Load()
	rep.ResourcesAfter = after["vx_muro_resources"]
	rep.StoreMBAfter = storeMB()
	if rep.WriteTimeouts, err = gatedRise(before, after, "vx_muro_write_timeouts_total"); err != nil {
		return nil, err
	}
	if rep.PurgeErrors, err = gatedRise(before, after, purgeFailuresMetric); err != nil {
		return nil, err
	}
	return rep, nil
}
