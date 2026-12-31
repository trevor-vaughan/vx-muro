package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/voxpupuli/vx-muro/internal/config"
)

// The separate-process prober. The generator's own prober shares its
// process with the generator, which builds ~11,500-resource catalogs and
// decodes multi-megabyte collections, so its latencies include the
// generator's garbage collection and scheduling (performance.md, "What the
// generator sends"). `load probe` collects the same 50-row Nagios_host groups from a
// process of its own until it is told to stop, then prints what it saw.

// probeOutput is what `load probe` prints on stdout when stopped.
type probeOutput struct {
	Collect     Summary  `json:"collect_50_rows"`
	Errors      int      `json:"errors"`
	ErrorSample []string `json:"error_sample,omitempty"`
}

// parseProbeOutput reads `load probe`'s output; a probe that saw request
// errors is an error, naming the first few.
func parseProbeOutput(b []byte) (Summary, error) {
	var out probeOutput
	if err := json.Unmarshal(bytes.TrimSpace(b), &out); err != nil {
		return Summary{}, fmt.Errorf("separate prober output %q: %w", b, err)
	}
	if out.Errors > 0 {
		return out.Collect, fmt.Errorf("separate prober: %d request errors: %s", out.Errors, strings.Join(out.ErrorSample, "; "))
	}
	return out.Collect, nil
}

// probeCmd is `load probe`: collect a 50-row group every -every until
// SIGTERM or SIGINT, then print a probeOutput.
func probeCmd(args []string) error {
	fs := flag.NewFlagSet("probe", flag.ExitOnError)
	var o options
	var every time.Duration
	var slowFile string
	fs.StringVar(&o.dir, "dir", "", "directory written by `load setup`")
	fs.StringVar(&o.url, "url", "https://"+listenAddr, "vx-muro API base URL")
	o.tlsFlags(fs)
	o.tlsGroupsFlag(fs)
	fs.IntVar(&o.hosts, "hosts", 10000, "number of hosts")
	fs.IntVar(&o.resources, "resources", 1500, "resources in each host's own catalog")
	fs.DurationVar(&every, "every", 50*time.Millisecond, "interval between collections")
	fs.StringVar(&slowFile, "slow-file", "", "record each probe over 5 ms (start time, latency) in this new file (default: none)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if o.dir == "" || every <= 0 {
		return errors.New("probe: -dir is required and -every must be positive")
	}
	o.tlsDefaults()
	m, err := newModel(o.hosts, o.resources, profileAllCollect)
	if err != nil {
		return err
	}
	c, err := newClient(o, 4)
	if err != nil {
		return err
	}
	r := &runner{o: o, m: m, c: c}
	probe := r.probeCollect
	var slow *slowProbes
	var slowOut *os.File
	if slowFile != "" {
		f, err := os.OpenFile(slowFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		slowOut = f
		if slow, err = newSlowProbes(f); err != nil {
			return errors.Join(fmt.Errorf("probe: %s: %w", slowFile, err), f.Close())
		}
		probe = slow.wrap(probe)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var l latencies
	start := time.Now()
	r.probeLoop(context.Background(), ctx, every, 5, probe, &l)
	out := probeOutput{Collect: l.summary(time.Since(start)), Errors: r.errs, ErrorSample: r.sample}
	if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
		return err
	}
	if slow == nil {
		return nil
	}
	if err := errors.Join(slow.err, slowOut.Close()); err != nil {
		return fmt.Errorf("probe: recording slow probes in %s: %w", slowFile, err)
	}
	return nil
}

// slowProbesPath is where the paced phase's separate prober records its
// slow probes: DIR/slow-probes.tsv when tracing, else "" (none).
func (r *runner) slowProbesPath() string {
	if !r.o.trace {
		return ""
	}
	return filepath.Join(r.o.dir, "slow-probes.tsv")
}

// tlsGroupsFlag registers -tls-groups on fs, which sets o.curves; empty
// leaves them unset (vx-muro's defaults).
func (o *options) tlsGroupsFlag(fs *flag.FlagSet) {
	fs.Func("tls-groups", "comma-separated TLS key exchange groups to offer, named as in the tls_groups setting (default: vx-muro's)", func(s string) (err error) {
		o.curves = nil
		if s != "" {
			o.curves, err = config.ParseTLSGroups(s)
		}
		return err
	})
}

// probeArgs are the `load probe` arguments for a run with options o.
func probeArgs(o options, slowFile string) []string {
	args := []string{"probe", "-dir", o.dir, "-url", o.url, "-ca", o.ca, "-cert", o.cert, "-key", o.key,
		"-hosts", strconv.Itoa(o.hosts), "-resources", strconv.Itoa(o.resources)}
	if len(o.curves) > 0 {
		names := make([]string, len(o.curves))
		for i, id := range o.curves {
			names[i] = config.TLSGroupName(id)
		}
		args = append(args, "-tls-groups", strings.Join(names, ","))
	}
	if slowFile != "" {
		args = append(args, "-slow-file", slowFile)
	}
	return args
}

// separateProbe runs `load probe` (this binary) against the same server
// until the returned stop is called, which returns its summary. A
// slowFile other than "" is where the prober records its slow probes.
func (r *runner) separateProbe(slowFile string) (stop func() (Summary, error), err error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(self, probeArgs(r.o, slowFile)...)
	var stdout bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("separate prober: %w", err)
	}
	return func() (Summary, error) {
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			return Summary{}, fmt.Errorf("separate prober: %w", err)
		}
		if err := cmd.Wait(); err != nil {
			return Summary{}, fmt.Errorf("separate prober: %w", err)
		}
		return parseProbeOutput(stdout.Bytes())
	}, nil
}
