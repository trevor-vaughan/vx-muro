// Package server runs vx-muro: it wires the store, export index, PuppetDB
// API and TLS authentication into the mTLS listener, serves Prometheus
// metrics on a separate plain-HTTP listener, and runs the lifecycle loop
// (node_ttl expiry, node_purge_ttl purge) and the staged collection sweep.
package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/voxpupuli/vx-muro/internal/collect"
	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/graphapi"
	"github.com/voxpupuli/vx-muro/internal/httperr"
	"github.com/voxpupuli/vx-muro/internal/metrics"
	"github.com/voxpupuli/vx-muro/internal/pdbapi"
	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/tlsauth"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

const (
	// readHeaderTimeout bounds a client that opens a connection and stalls.
	readHeaderTimeout = 10 * time.Second
	// readTimeout bounds reading one request, body included (max_request_bytes).
	readTimeout = time.Minute
	// writeSlack is added to write_timeout for the response deadline and the
	// shutdown drain, so a command that commits just in time is still answered.
	writeSlack  = 30 * time.Second
	idleTimeout = 2 * time.Minute
)

// traceHook is nil in every build but one made with -tags loadtrace
// (loadtrace.go), the load test's execution trace; there it wraps the API
// handler and returns a stop func that ends and closes an active trace and
// waits for that, which run calls last so a shutdown cannot truncate the
// trace. It is a variable, not a call, so a release build carries none of
// the tracing code.
var traceHook func(ctx context.Context, api http.Handler) (http.Handler, func())

// BuildInfo identifies the running build; Run logs it at start and exports it
// as vx_muro_build_info. FIPSModule is the FIPS 140-3 module the build uses
// (or "none") and FIPSMode its mode: off, on or only.
type BuildInfo struct{ Version, Commit, GoVersion, FIPSModule, FIPSMode string }

// Run serves until ctx ends or the process gets SIGINT or SIGTERM, then
// drains in-flight requests and closes the store. warnings are Load's
// security-relaxing settings. It returns an error if startup fails, including
// when the first CRL load fails: vx-muro never serves without a CRL.
func Run(ctx context.Context, cfg config.Config, warnings []string, log *slog.Logger, build BuildInfo) error {
	return run(ctx, cfg, warnings, log, build, nil)
}

// run is Run with a hook, called once both listeners are bound, that tells
// tests the addresses chosen for port 0.
func run(ctx context.Context, cfg config.Config, warnings []string, log *slog.Logger, build BuildInfo, ready func(api, metrics net.Addr)) (err error) {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Info("version", "version", build.Version, "commit", build.Commit, "goversion", build.GoVersion,
		"store_schema", store.SchemaVersion, "spool_format", store.SpoolFormat)
	for _, s := range config.Settings() {
		log.Info("setting", "key", s.Key, "value", s.Value(cfg))
	}
	for _, w := range warnings {
		log.Warn(w)
	}
	if cfg.MemoryLimit != config.MemoryLimitOff {
		debug.SetMemoryLimit(int64(cfg.MemoryLimit))
	}
	reg := prometheus.NewRegistry()
	m := metrics.New(reg)
	m.InsecureSettings.Set(float64(len(warnings)))
	m.BuildInfo.WithLabelValues(build.Version, build.Commit, build.GoVersion,
		store.SchemaVersion, strconv.Itoa(store.SpoolFormat), build.FIPSModule, build.FIPSMode).Set(1)

	// Deferred before the store's Close, so it runs after it: the last record
	// of a clean stop, telling it from one killed halfway. clean is needed as
	// well as err, which is still nil while a panic unwinds.
	clean := false
	defer func() {
		if clean && err == nil {
			log.Info("stopped")
		}
	}()
	st, err := store.Open(cfg.DataDir, cfg.MaxReadConnections, log)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, st.Close()) }()
	markIndexStale := newIndexStaleMarker(m, log)
	st.OnAfterPanic(markIndexStale)
	st.OnDamage(func() { m.DatabaseDamaged.WithLabelValues("store").Set(1) })
	st.OnHoldersRebuild(func() { m.HoldersIndexRebuilds.Inc() })
	// The index must hold every export before the first command can arrive,
	// or the command's delta would be applied to an index Load then replaces.
	idx := collect.NewIndex()
	exports, err := st.Exports(ctx)
	if err != nil {
		return store.AdviseIfDamaged(fmt.Errorf("load export index: %w", err), st.Files()[0])
	}
	idx.Load(exports)

	trust, err := tlsauth.LoadTrustBundle(cfg.TrustBundle)
	if err != nil {
		return err
	}
	crl, err := tlsauth.NewCRLStore(cfg.CRLSource, cfg.CRLRefreshInterval, filepath.Join(cfg.DataDir, tlsauth.MarksFile), trust, cfg.TLSGroups, cfg.TLSMinVersion, m, log)
	if err != nil {
		return err
	}
	if err := crl.Refresh(ctx); err != nil {
		return fmt.Errorf("first CRL load failed, refusing to serve: %w", err)
	}
	tlsCfg, err := tlsauth.ServerConfig(cfg, crl, m)
	if err != nil {
		return err
	}
	if mode, exposed := tlsauth.ExposedKey(cfg.Key); exposed {
		log.Warn("private key is accessible to other users; run chmod 0600 on it", "path", cfg.Key, "mode", fmt.Sprintf("%04o", mode))
	}
	groups := make([]string, len(cfg.TLSGroups))
	for i, id := range cfg.TLSGroups {
		groups[i] = config.TLSGroupName(id)
	}
	log.Info("tls", "min_version", tls.VersionName(cfg.TLSMinVersion), "groups", groups,
		"certificate_expires", tlsCfg.Certificates[0].Leaf.NotAfter.UTC().Format(time.RFC3339),
		"fips140_module", build.FIPSModule, "fips140_mode", build.FIPSMode)

	// Bind before pdbapi.New: under command_ack queued it starts the
	// queue, which replays the spool into the store, and nothing would
	// stop it if a listener then failed.
	apiLn, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	metricsLn, err := net.Listen("tcp", cfg.MetricsListen)
	if err != nil {
		_ = apiLn.Close() // the error being returned is the one that matters
		return fmt.Errorf("metrics_listen: %w", err)
	}

	staging := collect.NewStaging(cfg.CollectionStagingTimeout, time.Now)
	tracker := tlsauth.NewConnTracker(log)
	inflight := &inFlight{}
	pdb, queue, err := pdbapi.New(st, idx, staging, cfg, m, log)
	if err != nil {
		_ = apiLn.Close()     // the error being returned is the one that matters
		_ = metricsLn.Close() // the error being returned is the one that matters
		return err
	}
	apiHandler := newMux(pdb, graphapi.New(st, idx, cfg, log), cfg.IdentityMap, m, log)
	if traceHook != nil {
		var stopTrace func()
		apiHandler, stopTrace = traceHook(ctx, apiHandler)
		defer stopTrace() // after the drain and wg.Wait below: the trace covers the shutdown
	}
	api := &http.Server{
		Handler:           inflight.wrap(apiHandler),
		TLSConfig:         tlsCfg,
		ConnState:         tracker.ConnState,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      readTimeout + cfg.WriteTimeout + writeSlack,
		IdleTimeout:       idleTimeout,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelInfo),
	}
	metricsMux := http.NewServeMux()
	scrape := promhttp.HandlerFor(reg, promhttp.HandlerOpts{})
	var refresh refreshLimiter
	metricsMux.Handle("GET /metrics", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The store gauges are refreshed by scrapes (host counts by state
		// from the hosts table, the resource count from memory); the
		// lifecycle tick that also sets them can be an hour apart. At most
		// once per gaugeRefreshEvery: the listener is unauthenticated, and
		// each refresh reads the store and the spool.
		if refresh.due(time.Now()) {
			updateGauges(r.Context(), st, queue, idx, staging, m, log)
		}
		scrape.ServeHTTP(w, r)
	}))
	metricsSrv := &http.Server{
		Handler:           metricsMux,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      readTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelInfo),
	}

	updateGauges(ctx, st, queue, idx, staging, m, log)
	bg, stopBG := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { crl.Run(bg, func() { tracker.Revalidate(crl) }) })
	wg.Go(func() { lifecycle(bg, st, idx, staging, cfg, m, log) })
	wg.Go(func() { sweepStaging(bg, staging, cfg.CollectionStagingTimeout) })

	served := make(chan error, 2)
	go func() { served <- fmt.Errorf("listen: %w", api.ServeTLS(apiLn, "", "")) }()
	go func() { served <- fmt.Errorf("metrics_listen: %w", metricsSrv.Serve(metricsLn)) }()
	log.Info("serving", "listen", apiLn.Addr().String(), "metrics_listen", metricsLn.Addr().String())
	if ready != nil {
		ready(apiLn.Addr(), metricsLn.Addr())
	}

	var serveErr error
	select {
	case <-ctx.Done():
		// Restore default signal handling: a second SIGINT/SIGTERM kills.
		stop()
		log.Info("shutting down")
	case serveErr = <-served:
		// WARN with the cause now, since the drain below can take long; the
		// caller logs the ERROR for the returned serveErr.
		log.Warn("listener failed, shutting down", "error", serveErr)
	}
	// In-flight commands finish within write_timeout; give them that long,
	// and as long again for handlers still running once connections are
	// closed, before the store closes under them. Under command_ack queued
	// the queue then gets what is left of the first period to apply the
	// commands it answered.
	drainBy := time.Now().Add(cfg.WriteTimeout + writeSlack)
	shutdownServers([]*http.Server{api, metricsSrv}, inflight, cfg.WriteTimeout+writeSlack, cfg.WriteTimeout, log)
	if queue != nil {
		queue.Close(drainBy)
	}
	stopBG()
	wg.Wait()
	clean = true
	return serveErr
}

// shutdownServers shuts each server down gracefully within drainTimeout,
// closing its connections if that runs out. Closing does not stop handlers,
// so it then waits up to inFlightWait for inflight's handlers to return,
// and logs at WARN how many it abandons; the caller closes the store next.
func shutdownServers(servers []*http.Server, inflight *inFlight, drainTimeout, inFlightWait time.Duration, log *slog.Logger) {
	drain, cancelDrain := context.WithTimeout(context.Background(), drainTimeout)
	defer cancelDrain()
	for _, srv := range servers {
		if err := srv.Shutdown(drain); err != nil {
			log.Warn("drain incomplete, closing connections", "error", err)
			if err := srv.Close(); err != nil {
				log.Warn("closing connections failed", "error", err)
			}
		}
	}
	if n := inflight.wait(inFlightWait); n > 0 {
		log.Warn("shutdown: abandoning in-flight requests", "abandoned", n, "waited_seconds", inFlightWait.Seconds())
	}
}

// inFlight counts the handlers running under wrap, so shutdown can wait for
// them. Unlike a sync.WaitGroup, a handler may start while wait runs (a
// request read just before its connection closed).
type inFlight struct {
	mu sync.Mutex
	n  int
	// idle is closed while n is 0, and replaced when n leaves 0.
	idle chan struct{}
}

func (f *inFlight) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		if f.n == 0 {
			f.idle = make(chan struct{})
		}
		f.n++
		f.mu.Unlock()
		// Deferred, so a panic that reaches net/http (http.ErrAbortHandler)
		// still ends the count.
		defer func() {
			f.mu.Lock()
			f.n--
			if f.n == 0 {
				close(f.idle)
			}
			f.mu.Unlock()
		}()
		next.ServeHTTP(w, r)
	})
}

// wait returns once no handler is running, or after d with the number still
// running.
func (f *inFlight) wait(d time.Duration) int {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		f.mu.Lock()
		n, idle := f.n, f.idle
		f.mu.Unlock()
		if n == 0 {
			return 0
		}
		select {
		case <-idle:
		case <-timer.C:
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.n
		}
	}
}

// indexStaleMessage is logged once when the export index first goes stale.
const indexStaleMessage = "export index is stale: restart vx-muro to rebuild the export index from the store"

// newIndexStaleMarker returns the function called whenever the export index
// may have missed a committed write: a store after hook (which updates the
// index) panicked. Only a restart reloads the index from the store, so it
// sets vx_muro_index_stale to 1 for good and logs the advice at ERROR once;
// each panic is already logged where it happens.
func newIndexStaleMarker(m *metrics.Metrics, log *slog.Logger) func() {
	var once sync.Once
	return func() {
		m.IndexStale.Set(1)
		once.Do(func() { log.Error(indexStaleMessage) })
	}
}

// newMux routes /pdb/ to compilers, and /v1 and /v1/ to readers. Paths it
// does not route are refused with a JSON 400.
// recoverPanics wraps the whole router, so every route mounted here is
// covered.
func newMux(pdb, graph http.Handler, idmap map[string]config.Role, m *metrics.Metrics, log *slog.Logger) http.Handler {
	pdb = tlsauth.RequireRole(config.RoleCompiler, idmap, m, log, pdb)
	graph = tlsauth.RequireRole(config.RoleReader, idmap, m, log, graph)
	return recoverPanics(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Prefix routing, not http.ServeMux: ServeMux answers unclean paths
		// with a redirect, and resource titles may contain "//".
		if strings.HasPrefix(r.URL.Path, "/pdb/") {
			pdb.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/v1" || strings.HasPrefix(r.URL.Path, "/v1/") {
			graph.ServeHTTP(w, r)
			return
		}
		httperr.Write(w, http.StatusBadRequest, fmt.Sprintf("path %s is not served by vx-muro", wire.Clip(r.URL.Path)))
	}), log)
}

// startedWriter records whether the response has begun.
type startedWriter struct {
	http.ResponseWriter
	started bool
}

func (w *startedWriter) WriteHeader(code int) {
	w.started = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *startedWriter) Write(b []byte) (int, error) {
	w.started = true
	return w.ResponseWriter.Write(b)
}

func (w *startedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// recoverPanics turns a handler panic into an ERROR log and a JSON 500, so
// a broken invariant fails one request instead of the process. If the
// response has already begun, the connection is aborted instead, so the
// client cannot mistake a truncated body for a complete one.
func recoverPanics(next http.Handler, log *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &startedWriter{ResponseWriter: w}
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if v == http.ErrAbortHandler {
				panic(v)
			}
			log.Error("handler panicked", "path", wire.Clip(r.URL.Path), "panic", fmt.Sprint(v), "stack", string(debug.Stack()))
			if sw.started {
				panic(http.ErrAbortHandler)
			}
			// Headers set for the response the handler never sent (such as
			// Content-Encoding or Content-Length) would misdescribe this one.
			clear(w.Header())
			httperr.Write(w, http.StatusInternalServerError, "internal error serving "+wire.Clip(r.URL.Path))
		}()
		next.ServeHTTP(sw, r)
	})
}

// lifecycleInterval is how often what expires after ttl is swept (node_ttl:
// the lifecycle sweep; collection_staging_timeout: sweepStaging): a tenth of
// ttl, so expiry lags by at most 10%, and at least hourly. A ttl under 10s
// (valid, if odd) still gets a one-second tick, not a busy loop.
func lifecycleInterval(ttl time.Duration) time.Duration {
	return max(min(ttl/10, time.Hour), time.Second)
}

// sweepStaging drops expired staged collections until ctx ends. It has a
// ticker of its own because node_ttl is days and timeout minutes.
func sweepStaging(ctx context.Context, staging *collect.Staging, timeout time.Duration) {
	t := time.NewTicker(lifecycleInterval(timeout))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			staging.Sweep()
		}
	}
}

func lifecycle(ctx context.Context, st *store.Store, idx *collect.Index, staging *collect.Staging, cfg config.Config, m *metrics.Metrics, log *slog.Logger) {
	t := time.NewTicker(lifecycleInterval(cfg.NodeTTL))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			sweep(ctx, time.Now(), st, idx, staging, cfg, m, log)
		}
	}
}

// sweep expires hosts silent for node_ttl, purges hosts inactive for
// node_purge_ttl, keeps the index in step, and refreshes the gauges.
func sweep(ctx context.Context, now time.Time, st *store.Store, idx *collect.Index, staging *collect.Staging, cfg config.Config, m *metrics.Metrics, log *slog.Logger) {
	// Each transaction shares the single writer with commands, so each gets
	// write_timeout. Expiry commits on its own so a purge that falls behind
	// never keeps expired hosts' exports collectable; Purge commits in
	// batches, so it makes progress every tick.
	removed := func(what string) func([]string) {
		return func(certnames []string) {
			quoted := make([]string, len(certnames))
			for i, c := range certnames {
				idx.RemoveHost(c)
				quoted[i] = wire.Clip(c)
			}
			if len(certnames) > 0 {
				log.Info("lifecycle: hosts "+what, "certnames", quoted)
			}
		}
	}
	if err := st.Expire(ctx, time.Now().Add(cfg.WriteTimeout), now, cfg.NodeTTL, removed("expired")); err != nil {
		m.PurgeFailures.Inc()
		log.Error("lifecycle: expiry failed", "error", err)
		st.NoteError(err)
	}
	if err := st.Purge(ctx, cfg.WriteTimeout, now, cfg.NodePurgeTTL, removed("purged")); err != nil {
		m.PurgeFailures.Inc()
		log.Error("lifecycle: purge incomplete, continuing next tick", "error", err)
		st.NoteError(err)
	}
	updateGauges(ctx, st, nil, idx, staging, m, log)
}

// gaugeRefreshEvery is the shortest interval between two scrapes'
// refreshes of the store gauges.
const gaugeRefreshEvery = time.Second

// refreshLimiter lets one caller per gaugeRefreshEvery through. Safe for
// concurrent use.
type refreshLimiter struct {
	mu   sync.Mutex
	last time.Time
}

// due reports whether a refresh at now is due, and if so counts it as done.
func (l *refreshLimiter) due(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.last.IsZero() && now.Sub(l.last) < gaugeRefreshEvery {
		return false
	}
	l.last = now
	return true
}

// updateGauges sets the store gauges, the staged collections gauge, the
// export index's encoded bytes, and the command queue's when queue is not
// nil (command_ack queued, at a scrape).
func updateGauges(ctx context.Context, st *store.Store, queue *pdbapi.Queue, idx *collect.Index, staging *collect.Staging, m *metrics.Metrics, log *slog.Logger) {
	m.CollectionsStaged.Set(float64(staging.Len()))
	m.ExportIndexEncodedBytes.Set(float64(idx.EncodedBytes()))
	if queue != nil {
		depth, bytes, oldest, err := queue.Stats(ctx)
		if err != nil {
			log.Error("reading the command spool failed", "error", err)
		} else {
			m.CommandQueueDepth.Set(float64(depth))
			m.CommandQueueBytes.Set(float64(bytes))
			m.CommandQueueOldest.Set(oldest.Seconds())
		}
	}
	c, err := st.Counts(ctx)
	if err != nil {
		log.Error("counting hosts and resources failed", "error", err)
		st.NoteError(err)
		return
	}
	m.Hosts.WithLabelValues("active").Set(float64(c.Active))
	m.Hosts.WithLabelValues("deactivated").Set(float64(c.Deactivated))
	m.Hosts.WithLabelValues("expired").Set(float64(c.Expired))
	m.Resources.Set(float64(c.Resources))
	m.StoreAge.Set(time.Since(st.CreatedAt()).Seconds())
}
