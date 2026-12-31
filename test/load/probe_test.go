package main

import (
	"context"
	"crypto/tls"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

// The 5 ms collection target is judged on the prober in its own process
// (the generator's in-process prober carries the generator's own garbage
// collection); the in-process figure is still reported, as is
// the idle one.
var _ = ginkgo.Describe("collection target", func() {
	const (
		separateName = "collection p99, 50-row result, writes running at the estate's rate (separate process)"
		inProcName   = "collection p99, 50-row result, writes running at the estate's rate (generator's process)"
		idleName     = "collection p99, 50-row result, idle"
	)

	ginkgo.It("is judged on the separate prober, with the other figures reported", func() {
		rep := &Report{}
		rep.Paced.Probe = Summary{N: 100, P50: 7, P99: 30}
		rep.Paced.ProbeSeparate = Summary{N: 100, P50: 1, P99: 4}
		rep.IdleProbe = Summary{N: 50, P50: 0.9, P99: 1.1}
		rep.evaluate(options{})
		var judged, inProcess, idle *Target
		for i, tg := range rep.Targets {
			switch {
			case strings.HasPrefix(tg.Name, separateName):
				judged = &rep.Targets[i]
			case strings.HasPrefix(tg.Name, inProcName):
				inProcess = &rep.Targets[i]
			case strings.HasPrefix(tg.Name, idleName):
				idle = &rep.Targets[i]
			}
		}
		Expect(judged).NotTo(BeNil(), "separate-process target")
		Expect(judged.Pass).NotTo(BeNil(), "separate-process target judged")
		Expect(*judged.Pass).To(BeTrue(), "separate-process target = %+v", judged)
		Expect(judged.Measured).To(ContainSubstring("p99 4.00 ms"))
		Expect(inProcess).NotTo(BeNil(), "in-process target")
		Expect(inProcess.Pass).To(BeNil(), "in-process target = %+v, want reported, not judged", inProcess)
		Expect(inProcess.Measured).To(ContainSubstring("p99 30.00 ms"))
		Expect(idle).NotTo(BeNil(), "idle target")
		Expect(idle.Pass).To(BeNil(), "idle target = %+v, want reported", idle)
	})

	ginkgo.It("fails when the separate prober's p99 is over 5 ms", func() {
		rep := &Report{}
		rep.Paced.Probe = Summary{N: 100, P50: 7, P99: 30}
		rep.Paced.ProbeSeparate = Summary{N: 100, P50: 1, P99: 6}
		rep.evaluate(options{})
		Expect(rep.Targets[0].Name).To(ContainSubstring("separate process"))
		Expect(rep.Targets[0].Pass).NotTo(BeNil())
		Expect(*rep.Targets[0].Pass).To(BeFalse(), "p99 6 ms passed: %+v", rep.Targets[0])
	})

	// Without a separate prober (it failed to start), the in-process one is
	// judged, as before.
	ginkgo.It("judges the in-process prober when there is no separate one", func() {
		rep := &Report{}
		rep.Paced.Probe = Summary{N: 100, P99: 3}
		rep.evaluate(options{})
		Expect(rep.Targets).NotTo(BeEmpty(), "in-process only: targets")
		Expect(rep.Targets[0].Pass).NotTo(BeNil(), "in-process only: %+v", rep.Targets)
		Expect(*rep.Targets[0].Pass).To(BeTrue(), "in-process only: %+v", rep.Targets)
	})
})

var _ = ginkgo.Describe("parseProbeOutput", func() {
	ginkgo.It("parses the collection summary", func() {
		s, err := parseProbeOutput([]byte(`{"collect_50_rows":{"n":3,"per_sec":1,"p50_ms":1,"p99_ms":2,"max_ms":2},"errors":0}` + "\n"))
		Expect(err).NotTo(HaveOccurred())
		Expect(s.N).To(BeEquivalentTo(3))
		Expect(s.P99).To(BeEquivalentTo(2))
	})

	ginkgo.It("reports the prober's errors", func() {
		_, err := parseProbeOutput([]byte(`{"collect_50_rows":{"n":3},"errors":2,"error_sample":["boom"]}`))
		Expect(err).To(MatchError(ContainSubstring("boom")), "errors not reported")
	})

	ginkgo.It("refuses garbage", func() {
		_, err := parseProbeOutput([]byte("nope"))
		Expect(err).To(HaveOccurred(), "garbage accepted")
	})
})

// `load compare` pins one key exchange group for both backends, so the
// separate prober must offer it too, not vx-muro's defaults.
var _ = ginkgo.Describe("the separate prober's TLS groups", func() {
	parse := func(args ...string) ([]tls.CurveID, error) {
		var o options
		fs := flag.NewFlagSet("probe", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		o.tlsGroupsFlag(fs)
		err := fs.Parse(args)
		return o.curves, err
	}
	groupArgs := func(curves []tls.CurveID) []string {
		args := probeArgs(options{curves: curves}, "")
		i := slices.Index(args, "-tls-groups")
		if i < 0 {
			return nil
		}
		return args[i : i+2]
	}

	ginkgo.It("passes the compare harness's group to the prober", func() {
		Expect(groupArgs(compareCurves)).To(Equal([]string{"-tls-groups", "X25519"}))
	})

	ginkgo.It("passes no flag when the run keeps vx-muro's defaults", func() {
		Expect(probeArgs(options{}, "")).NotTo(ContainElement("-tls-groups"))
	})

	ginkgo.It("gets the same groups back from the flag", func() {
		want := []tls.CurveID{tls.CurveP256, tls.X25519MLKEM768}
		Expect(parse(groupArgs(want)...)).To(Equal(want))
	})

	ginkgo.It("keeps vx-muro's defaults for an empty list", func() {
		Expect(parse("-tls-groups", "")).To(BeEmpty())
	})

	ginkgo.It("refuses an unknown name, naming it", func() {
		_, err := parse("-tls-groups", "secp256r1,secp255r1")
		Expect(err).To(MatchError(ContainSubstring(`"secp255r1" is not a TLS group`)))
	})

	ginkgo.It("is a flag of `load probe`", func() {
		Expect(probeCmd([]string{"-tls-groups", "secp256r1"})).To(MatchError(ContainSubstring("-dir is required")))
	})
})

// separatePath is the base path that tells the separate prober's requests
// from those of the generator's own process.
const separatePath = "/separate"

// probed is a collection backend and the requests each prober made of it.
type probed struct{ inProcess, separate atomic.Int64 }

// probeBackend serves every collection with inProcessRows rows, or
// separateRows under separatePath, over TLS with a `load setup` PKI; the
// options it returns point the separate prober at it. Each answer takes
// longer than the slow-probe threshold.
func probeBackend(p *probed, inProcessRows, separateRows int) (options, *httptest.Server) {
	dir := ginkgo.GinkgoT().TempDir()
	Expect(writeSetup(dir, 0)).To(Succeed())
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "pki", "server.pem"), filepath.Join(dir, "pki", "server.key"))
	Expect(err).NotTo(HaveOccurred())
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer ginkgo.GinkgoRecover()
		rows, requests := inProcessRows, &p.inProcess
		if strings.HasPrefix(req.URL.Path, separatePath) {
			rows, requests = separateRows, &p.separate
		}
		requests.Add(1)
		time.Sleep(2 * slowProbeThreshold) // the latency measured, not a wait
		writeBody(w, "["+strings.TrimSuffix(strings.Repeat("{},", rows), ",")+"]")
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS13}
	srv.StartTLS()
	ginkgo.DeferCleanup(srv.Close)
	o := options{dir: dir, url: srv.URL + separatePath, hosts: 20, resources: smallResources,
		concurrency: 1, runInterval: time.Second, curves: []tls.CurveID{tls.CurveP256}} // in the FIPS set too
	o.tlsDefaults()
	return o, srv
}

var _ = ginkgo.Describe("the paced phase's collection probers", func() {
	const fullRows = groupSize * nagiosPerHost

	// paced runs a profile a paced phase, without compiles, until each prober
	// has made a second request, so that its first is recorded.
	paced := func(inProcessRows, separateRows int) (*runner, PhaseReport) {
		p := &probed{}
		o, srv := probeBackend(p, inProcessRows, separateRows)
		m, err := newModel(o.hosts, o.resources, profileAllCollect)
		Expect(err).NotTo(HaveOccurred())
		r := testRunner(srv, m, o)
		ticks := make(chan time.Time)
		r.pacedTicks = ticks
		go func() {
			defer ginkgo.GinkgoRecover()
			defer close(ticks)
			Eventually(p.inProcess.Load).Should(BeNumerically(">=", 2))
			Eventually(p.separate.Load).Should(BeNumerically(">=", 2))
		}()
		rep, err := r.paced(context.Background(), testenv.Patience)
		Expect(err).NotTo(HaveOccurred())
		return r, rep
	}

	ginkgo.It("both measure full groups", func() {
		r, rep := paced(fullRows, fullRows)
		Expect(r.sample).To(BeEmpty())
		Expect(rep.Probe.N).To(BeNumerically(">", 0))
		Expect(rep.ProbeSeparate.N).To(BeNumerically(">", 0))
	})

	ginkgo.It("count a short group in the generator's process", func() {
		r, rep := paced(fullRows-1, fullRows)
		Expect(r.sample).To(HaveEach(ContainSubstring("49 rows, want 50")))
		Expect(r.sample).NotTo(BeEmpty())
		Expect(rep.Probe.N).To(BeZero())
		Expect(rep.ProbeSeparate.N).To(BeNumerically(">", 0))
	})

	ginkgo.It("count a short group in the separate process", func() {
		r, rep := paced(fullRows, fullRows-1)
		Expect(r.sample).To(HaveExactElements(And(HavePrefix("separate prober: "), ContainSubstring("49 rows, want 50"))))
		Expect(rep.Probe.N).To(BeNumerically(">", 0))
	})
})

var _ = ginkgo.Describe("load probe", func() {
	ginkgo.It("takes probeArgs and prints what parseProbeOutput reads", func() {
		bin := buildLoad()
		p := &probed{}
		o, _ := probeBackend(p, 0, groupSize*nagiosPerHost)
		slowFile := filepath.Join(o.dir, "slow.tsv")
		cmd := exec.Command(bin, probeArgs(o, slowFile)...)
		var stdout, stderr strings.Builder
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		Expect(cmd.Start()).To(Succeed())
		timer := time.AfterFunc(testenv.Patience, func() { _ = cmd.Process.Kill() })
		defer timer.Stop()
		Eventually(p.separate.Load).Should(BeNumerically(">=", 2))
		Expect(cmd.Process.Signal(syscall.SIGTERM)).To(Succeed())
		Expect(cmd.Wait()).To(Succeed(), "stderr %q", stderr.String())
		s, err := parseProbeOutput([]byte(stdout.String()))
		Expect(err).NotTo(HaveOccurred())
		Expect(s.N).To(BeNumerically(">", 0))
		slow, err := os.ReadFile(slowFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Count(string(slow), "\n")).To(BeNumerically(">", 1), "slow probes under the header: %q", slow)
	})
})
