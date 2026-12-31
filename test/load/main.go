// Command load drives a running `vx-muro serve` the way one OpenVox server's
// openvoxdb-termini would, at a chosen estate size, and reports collection
// latency, ingest capacity, store size and SQLite write-ahead-log behaviour
// against the targets in docs/maintainer/performance.md.
//
//	load setup -dir DIR [-node-ttl D]  mint a test PKI and write DIR/vx-muro.yaml
//	load run -dir DIR [flags]          run the phases against the configured server
//	load probe -dir DIR [flags]        the collection prober run and compare start as its own process (probe.go)
//	load compare -dir DIR [flags]      the head-to-head phases against vx-muro or OpenVoxDB (compare.go)
//	load summarize -dir RUN            medians of a compare run's units into summary.json and summary.md
//	load stale -run RUN -current FILE  a run's finished units whose provenance key no longer matches (provenance.go)
//	load guard -path P -report F       stop a unit before it eats the disk or memory (guard.go)
//	load diskplan -run RUN ...         a unit's estimated disk need from the run's earlier units
//	load ceiling -mode rate|size ...   where a backend tops out on regular catalogs (ceiling.go)
//	load quiet [-window D]             wait until the host has been quiet that long (noise.go)
//	load outliers -dir D               a scenario's noisy repeats far from their siblings, to run again
//
// With -purge PCT, run runs populate, settle and a purge phase instead of
// the other phases; setup and run must then get the same short -node-ttl.
//
// `task load` runs both around a vx-muro it builds and starts.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	listenAddr  = "127.0.0.1:18081"
	metricsAddr = "127.0.0.1:19150"
)

// commands are the subcommands by name.
var commands = map[string]func(args []string) error{
	"setup": setupCmd, "run": runCmd, "probe": probeCmd, "compare": compareCmd, "summarize": summarizeCmd,
	"stale": staleCmd, "guard": guardCmd, "diskplan": diskPlanCmd, "ceiling": ceilingCmd, "quiet": quietCmd,
	"outliers": outliersCmd,
}

func main() {
	names := strings.Join(slices.Sorted(maps.Keys(commands)), "|")
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, "usage: load %s [flags]\n", names)
		os.Exit(2)
	}
	cmd, ok := commands[os.Args[1]]
	if !ok {
		fmt.Fprintf(os.Stderr, "load: unknown subcommand %q (want %s)\n", os.Args[1], names)
		os.Exit(1)
	}
	if err := cmd(os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "load:", err)
		os.Exit(1)
	}
}

func setupCmd(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	dir := fs.String("dir", "", "output directory (PKI, config and store go under it)")
	nodeTTL := fs.Duration("node-ttl", 0, "node_ttl and node_purge_ttl to configure, for the purge phase (default: vx-muro's)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir == "" {
		return fmt.Errorf("setup: -dir is required")
	}
	abs, err := filepath.Abs(*dir)
	if err != nil {
		return err
	}
	if *nodeTTL < 0 {
		return fmt.Errorf("setup: -node-ttl must not be negative")
	}
	return writeSetup(abs, *nodeTTL)
}

// checkRange refuses a float flag's value outside lo..hi. NaN is outside
// every range and +Inf above math.MaxFloat64, the hi of a flag with no other
// limit: either would reach a report that JSON cannot hold.
func checkRange(flagName string, v, lo, hi float64) error {
	if v >= lo && v <= hi {
		return nil
	}
	if hi == math.MaxFloat64 {
		return fmt.Errorf("%s %v: must be a finite number of at least %v", flagName, v, lo)
	}
	return fmt.Errorf("%s %v: must be within %v..%v", flagName, v, lo, hi)
}

// options are the run flags.
type options struct {
	dir, url, metricsURL, serverLog, label, mode, out string
	profile                                           string
	// ca, cert and key are the client's TLS files: the CA the server's
	// certificate must chain to and the compiler's certificate and key.
	ca, cert, key string
	// curves are the TLS key exchange groups the client offers; empty is
	// vx-muro's defaults (`load compare` pins X25519, which OpenVoxDB's JDK
	// also does, so that both backends use the same key exchange).
	curves                                      []tls.CurveID
	hosts, resources, concurrency, writers, pid int
	changePct, purgePct                         float64
	duration, step, runInterval, nodeTTL        time.Duration
	readers                                     []int
	// factsProbe adds a facts lookup prober to the paced phase.
	factsProbe bool
	// limits are the quiet-host limits the report's noise is judged by.
	limits noiseLimits
	// trace has the paced phase signal vx-muro to trace it (trace.go);
	// traceFor, if above 0, ends the trace that long after it starts.
	trace    bool
	traceFor time.Duration
	// smallChange makes a changed catalog a small change (runner.compile).
	smallChange bool
}

// tlsFlags registers -ca, -cert and -key on fs.
func (o *options) tlsFlags(fs *flag.FlagSet) {
	fs.StringVar(&o.ca, "ca", "", "CA certificate the server's must chain to (default DIR/pki/ca.pem)")
	fs.StringVar(&o.cert, "cert", "", "client (compiler) certificate (default DIR/pki/compiler.pem)")
	fs.StringVar(&o.key, "key", "", "client (compiler) private key (default DIR/pki/compiler.key)")
}

// tlsDefaults fills the TLS files not given from DIR/pki, as `load setup`
// writes them.
func (o *options) tlsDefaults() {
	pki := filepath.Join(o.dir, "pki")
	for _, f := range []struct {
		v    *string
		name string
	}{{&o.ca, "ca.pem"}, {&o.cert, "compiler.pem"}, {&o.key, "compiler.key"}} {
		if *f.v == "" {
			*f.v = filepath.Join(pki, f.name)
		}
	}
}

func runCmd(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	var o options
	var readers string
	limits := noiseFlags(fs)
	fs.StringVar(&o.dir, "dir", "", "directory written by `load setup`")
	fs.StringVar(&o.url, "url", "https://"+listenAddr, "vx-muro API base URL")
	o.tlsFlags(fs)
	fs.StringVar(&o.metricsURL, "metrics-url", "http://"+metricsAddr+"/metrics", "vx-muro metrics URL")
	fs.StringVar(&o.serverLog, "server-log", "", "vx-muro stderr log, run with GODEBUG=gctrace=1 (optional)")
	fs.IntVar(&o.pid, "server-pid", 0, "vx-muro process id, for CPU time (optional)")
	fs.StringVar(&o.label, "label", "modernc", "driver label recorded in the report")
	fs.StringVar(&o.mode, "mode", "human", "human, or llm (print only failures)")
	fs.StringVar(&o.out, "out", "", "report path (default DIR/report.json)")
	fs.IntVar(&o.hosts, "hosts", 10000, "number of hosts")
	fs.IntVar(&o.resources, "resources", 1500, "resources in each host's own catalog")
	fs.Float64Var(&o.changePct, "change-pct", 1, "percent of catalogs that change per run interval, in the paced and steady phases")
	fs.DurationVar(&o.duration, "duration", 2*time.Minute, "length of the steady phase")
	fs.DurationVar(&o.step, "step", 30*time.Second, "length of each reader step in the mixed phase")
	fs.DurationVar(&o.runInterval, "run-interval", 30*time.Minute, "Puppet run interval the targets are measured against")
	fs.IntVar(&o.concurrency, "concurrency", 16, "concurrent compiles (the Puppet server's JRuby instances)")
	fs.IntVar(&o.writers, "writers", 4, "concurrent compiles writing changed catalogs in the mixed phase")
	fs.StringVar(&readers, "readers", "0,1,2,4,8", "reader counts stepped through in the mixed phase")
	fs.BoolVar(&o.trace, "trace", false, "signal vx-muro (a -tags loadtrace build, -server-pid) to execution-trace the paced phase; not valid as gate evidence")
	fs.DurationVar(&o.traceFor, "trace-for", 0, "with -trace, stop the trace after this long (0: at the end of the paced phase)")
	fs.Float64Var(&o.purgePct, "purge", 0, "percent of hosts to deactivate and have purged; replaces the phases after settle with the purge phase (0: off)")
	fs.DurationVar(&o.nodeTTL, "node-ttl", 0, "the node_ttl (and node_purge_ttl) `load setup -node-ttl` configured; required with -purge")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if o.dir == "" {
		return fmt.Errorf("run: -dir is required")
	}
	o.limits = *limits
	o.tlsDefaults()
	if o.out == "" {
		o.out = filepath.Join(o.dir, "report.json")
	}
	if o.mode != "human" && o.mode != "llm" {
		return fmt.Errorf("run: -mode must be human or llm")
	}
	if o.traceFor < 0 || (o.traceFor > 0 && !o.trace) {
		return fmt.Errorf("run: -trace-for must be positive and needs -trace")
	}
	if o.concurrency < 1 || o.writers < 1 {
		return fmt.Errorf("run: -concurrency and -writers must be positive")
	}
	if err := errors.Join(checkRange("-change-pct", o.changePct, 0, 100), limits.check()); err != nil {
		return fmt.Errorf("run: %w", err)
	}
	if o.duration <= 0 || o.step <= 0 {
		return fmt.Errorf("run: -duration and -step must be above 0")
	}
	// Written so that NaN fails too.
	if !(o.purgePct >= 0 && o.purgePct < 100) {
		return fmt.Errorf("run: -purge must be within 0..100 (exclusive of 100)")
	}
	if o.purgePct > 0 && o.nodeTTL <= 0 {
		return fmt.Errorf("run: -purge needs -node-ttl, the node_ttl given to `load setup`")
	}
	for _, f := range strings.Split(readers, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil || n < 0 {
			return fmt.Errorf("run: -readers %q: want comma-separated counts", readers)
		}
		o.readers = append(o.readers, n)
	}
	o.profile = profileAllCollect
	m, err := newModel(o.hosts, o.resources, o.profile)
	if err != nil {
		return err
	}
	if err := checkRunInterval(o.runInterval, m.hosts); err != nil {
		return fmt.Errorf("run: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	r, err := newRunner(o, m)
	if err != nil {
		return err
	}
	rep, err := r.run(ctx)
	if rep != nil {
		b, merr := json.MarshalIndent(rep, "", "  ")
		if merr != nil {
			return merr
		}
		if werr := os.WriteFile(o.out, append(b, '\n'), 0o644); werr != nil {
			return werr
		}
		rep.print(os.Stdout, o.mode)
	}
	if err != nil {
		return err
	}
	if !rep.passed() {
		return fmt.Errorf("targets missed or requests failed; see %s", o.out)
	}
	return nil
}
