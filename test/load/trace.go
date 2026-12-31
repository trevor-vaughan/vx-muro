package main

import (
	"context"
	"fmt"
	"io"
	"sync"
	"syscall"
	"time"
)

// Execution tracing of vx-muro (performance.md, "Tracing a run"). A
// vx-muro built with -tags loadtrace and started with VX_MURO_TRACE_FILE
// set starts runtime/trace on SIGUSR1 and stops it on SIGUSR2
// (internal/server/loadtrace.go). With -trace the generator sends them
// around the paced phase, the one the 5 ms collection target is judged on, so the trace
// holds the requests of that phase and nothing else.

// startTrace sends SIGUSR1 and returns the function that sends SIGUSR2:
// at once when called, or sooner, after -trace-for. It sends nothing
// when tracing is off, and never SIGUSR2 for a trace that did not start.
// Failures count as request errors: a run asked to trace and without a
// trace is not the run that was asked for.
func (r *runner) startTrace(ctx context.Context) (stop func()) {
	if !r.o.trace {
		return func() {}
	}
	if err := r.signal(syscall.SIGUSR1); err != nil {
		r.fail(ctx, fmt.Errorf("starting the execution trace: %w", err))
		return func() {}
	}
	var once sync.Once
	stopTrace := func() {
		once.Do(func() {
			if err := r.signal(syscall.SIGUSR2); err != nil {
				r.fail(ctx, fmt.Errorf("stopping the execution trace: %w", err))
			}
		})
	}
	if r.o.traceFor > 0 {
		timer := time.AfterFunc(r.o.traceFor, stopTrace)
		return func() { timer.Stop(); stopTrace() }
	}
	return stopTrace
}

// processSignaller returns a function that sends signals to process pid.
func processSignaller(pid int) func(syscall.Signal) error {
	return func(sig syscall.Signal) error { return syscall.Kill(pid, sig) }
}

// slowProbeThreshold is the 5 ms collection target.
const slowProbeThreshold = 5 * time.Millisecond

// slowProbes records the probes slower than slowProbeThreshold, one line
// each: the wall-clock time the probe started (UTC) and its latency in
// milliseconds, tab separated under a header. Find them in the execution
// trace by time: the trace's start is logged by vx-muro. Not safe for
// concurrent use; `load probe` runs one probe at a time.
type slowProbes struct {
	w io.Writer
	// err is the first failed write; recording goes on measuring.
	err error
}

func newSlowProbes(w io.Writer) (*slowProbes, error) {
	if _, err := io.WriteString(w, "start_utc\tlatency_ms\n"); err != nil {
		return nil, err
	}
	return &slowProbes{w: w}, nil
}

// wrap returns probe, recording it when it is slow. Its latency and error
// pass through unchanged, so the measurements are the ones without it.
func (s *slowProbes) wrap(probe func(context.Context, int) (time.Duration, error)) func(context.Context, int) (time.Duration, error) {
	return func(ctx context.Context, h int) (time.Duration, error) {
		start := time.Now()
		took, err := probe(ctx, h)
		if err == nil && took > slowProbeThreshold && s.err == nil {
			_, s.err = fmt.Fprintf(s.w, "%s\t%.3f\n", start.UTC().Format(time.RFC3339Nano), float64(took)/float64(time.Millisecond))
		}
		return took, err
	}
}
