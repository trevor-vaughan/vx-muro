//go:build loadtrace

package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/trace"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Execution tracing for the load test (docs/maintainer/performance.md,
// "Tracing a run"). Compiled only with -tags loadtrace, which no release
// build uses; the one thing the rest of the package knows of it is
// traceHook (server.go).
//
// With VX_MURO_TRACE_FILE set, SIGUSR1 starts runtime/trace writing to
// that file and SIGUSR2 stops it. Without it the signals are still caught,
// logged and ignored: their default action would kill the server. Every request runs in a trace task named
// by endpoint kind, so `go tool trace` shows a latency distribution per
// kind and, for a slow request, what its goroutine waited for: GC, locks,
// scheduling.

const traceFileEnv = "VX_MURO_TRACE_FILE"

func init() { traceHook = traceAPI }

// traceAPI is the traceHook: it listens for SIGUSR1 and SIGUSR2 until ctx
// ends or the returned stop func is called, and wraps api in trace tasks, or
// returns api as it is when traceFileEnv is unset. stop ends and closes an
// active trace and returns once that is done. The load test runs vx-muro at
// log_level error, which would hide the trace's start time (the key to
// matching slow-probes.tsv against it), so the tracer logs to stderr on its
// own.
func traceAPI(ctx context.Context, api http.Handler) (http.Handler, func()) {
	path := os.Getenv(traceFileEnv)
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	t := &tracer{path: path, log: log}
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGUSR1, syscall.SIGUSR2)
	stop := t.serve(ctx, sigs, func() { signal.Stop(sigs) })
	if path == "" {
		return api, stop
	}
	log.Warn("execution tracing enabled by a loadtrace build: SIGUSR1 starts it, SIGUSR2 stops it", "file", path)
	return t.wrap(api), stop
}

// serve runs watch in a goroutine and returns the func that ends it: stop
// cancels watch, so an active trace is stopped and closed, and returns once
// that is done and release has run.
func (t *tracer) serve(ctx context.Context, sigs <-chan os.Signal, release func()) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer release()
		t.watch(ctx, sigs)
	}()
	return func() { cancel(); <-done }
}

// tracer owns the trace file. Safe for concurrent use.
type tracer struct {
	path string
	log  *slog.Logger

	mu sync.Mutex
	f  *os.File // non-nil while tracing
}

// watch starts the trace on SIGUSR1 and stops it on SIGUSR2 until ctx ends,
// which also stops it. With no trace file configured it only logs the signals.
func (t *tracer) watch(ctx context.Context, sigs <-chan os.Signal) {
	defer func() {
		t.mu.Lock()
		running := t.f != nil
		t.mu.Unlock()
		if running {
			t.stop()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case s := <-sigs:
			if t.path == "" {
				t.log.Warn("execution tracing is not configured, ignoring the signal", "signal", s.String(), "env", traceFileEnv)
			} else if s == syscall.SIGUSR1 {
				t.start()
			} else {
				t.stop()
			}
		}
	}
}

// start creates the trace file (0600; an existing file is never
// overwritten) and starts tracing into it. Failures are logged: a trace
// that cannot start must not take the server down.
func (t *tracer) start() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.f != nil {
		t.log.Warn("execution trace already running, ignoring the start request", "file", t.path)
		return
	}
	f, err := os.OpenFile(t.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.log.Error("execution trace not started", "file", t.path, "error", err)
		return
	}
	if err := trace.Start(f); err != nil {
		err = errors.Join(err, f.Close(), os.Remove(t.path))
		t.log.Error("execution trace not started", "file", t.path, "error", err)
		return
	}
	t.f = f
	// The wall-clock start lets slow-probes.tsv's times be placed in the trace.
	t.log.Info("execution trace started", "file", t.path, "started_utc", time.Now().UTC().Format(time.RFC3339Nano))
}

// stop ends the trace and closes the file.
func (t *tracer) stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.f == nil {
		t.log.Warn("execution trace not running, ignoring the stop request", "file", t.path)
		return
	}
	trace.Stop()
	err := t.f.Close()
	t.f = nil
	if err != nil {
		t.log.Error("execution trace file not closed cleanly", "file", t.path, "error", err)
		return
	}
	t.log.Info("execution trace stopped", "file", t.path, "stopped_utc", time.Now().UTC().Format(time.RFC3339Nano))
}

// wrap runs each request in a trace task, and a region of it, named by
// traceTaskName.
func (t *tracer) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := traceTaskName(r)
		ctx, task := trace.NewTask(r.Context(), name)
		defer task.End()
		// The region ties the handler's goroutine time to the task, which
		// is what the task view's scheduler, sync and GC columns add up.
		defer trace.StartRegion(ctx, name).End()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// traceTaskName is the request's endpoint kind, from the paths of
// pdbapi.ServeHTTP and the /v1 routes of newMux; a fixed, small set, so
// the task view stays readable (never the URL: certnames and queries are
// unbounded).
func traceTaskName(r *http.Request) string {
	p := r.URL.Path
	switch {
	case p == "/pdb/cmd/v1":
		switch c := r.URL.Query().Get("command"); c {
		case "replace_catalog", "replace_facts":
			return c
		}
		return "command_other"
	case p == "/pdb/query/v4/resources":
		return "collect"
	case p == "/pdb/query/v4/nodes":
		return "nodes"
	case strings.HasPrefix(p, "/pdb/query/v4/nodes/") && strings.HasSuffix(p, "/facts"):
		return "facts"
	case p == "/v1" || strings.HasPrefix(p, "/v1/"):
		return "graph"
	}
	return "other"
}
