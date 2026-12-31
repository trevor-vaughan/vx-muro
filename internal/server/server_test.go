package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/fips140"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/voxpupuli/vx-muro/internal/collect"
	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/metrics"
	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/testenv"
	"github.com/voxpupuli/vx-muro/internal/testpki"
	"github.com/voxpupuli/vx-muro/internal/tlsauth"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

const (
	compilerName = "compiler.example.com"
	readerName   = "reader.example.com"
)

// syncBuffer collects log output written from several goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

// records returns every JSON log record with message msg.
func (b *syncBuffer) records(t testing.TB, msg string) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(b.buf.String()), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if rec["msg"] == msg {
			out = append(out, rec)
		}
	}
	return out
}

// pki is a Puppet-like CA with the service certificate, a compiler and a
// reader certificate, and a CRL, written under dir.
type pki struct {
	ca                *testpki.CA
	dir               string
	compiler, reader  testpki.Leaf
	cert, key, bundle string
	crl               string
}

func newPKI(t testing.TB) *pki {
	t.Helper()
	p := &pki{ca: testpki.NewCA(t, "Puppet CA: test"), dir: t.TempDir()}
	server := p.ca.Leaf(t, "vx-muro.example.com")
	p.compiler = p.ca.Leaf(t, compilerName)
	p.reader = p.ca.Leaf(t, readerName)
	p.cert = testpki.WriteFile(t, p.dir, "cert.pem", server.CertPEM)
	p.key = testpki.WriteFile(t, p.dir, "key.pem", server.KeyPEM)
	p.bundle = testpki.WriteFile(t, p.dir, "ca.pem", p.ca.CertPEM())
	now := time.Now()
	p.crl = testpki.WriteFile(t, p.dir, "crl.pem", p.ca.CRL(t, now.Add(-time.Minute), now.Add(time.Hour)))
	return p
}

// loadConfig resolves a config file naming p's files, random loopback
// ports and a fresh data_dir; each override "key: value" replaces that key.
// config refuses port 0, so the file names ports 1 and 2, and the loaded
// addresses are then switched to port 0 (an ephemeral port).
func (p *pki) loadConfig(t testing.TB, overrides ...string) (config.Config, []string) {
	t.Helper()
	keys := []string{"site", "data_dir", "listen", "metrics_listen", "cert", "key", "trust_bundle", "crl_source", "identity_map"}
	values := map[string]string{
		"site":           "test.example.com",
		"data_dir":       filepath.Join(t.TempDir(), "data"),
		"listen":         "127.0.0.1:1",
		"metrics_listen": "127.0.0.1:2",
		"cert":           p.cert,
		"key":            p.key,
		"trust_bundle":   p.bundle,
		"crl_source":     p.crl,
		"identity_map":   fmt.Sprintf("{%s: compiler, %s: reader}", compilerName, readerName),
	}
	for _, o := range overrides {
		k, v, _ := strings.Cut(o, ": ")
		if _, ok := values[k]; !ok {
			keys = append(keys, k)
		}
		values[k] = v
	}
	var body strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&body, "%s: %s\n", k, values[k])
	}
	path := testpki.WriteFile(t, t.TempDir(), "vx-muro.yaml", []byte(body.String()))
	cfg, warnings, err := config.Load(path, nil, config.PuppetDefaults{})
	if err != nil {
		t.Fatal(err)
	}
	for _, addr := range []*string{&cfg.Listen, &cfg.MetricsListen} {
		host, _, err := net.SplitHostPort(*addr)
		if err != nil {
			t.Fatal(err)
		}
		*addr = net.JoinHostPort(host, "0")
	}
	return cfg, warnings
}

// breakListener makes the listening socket bound to addr (IPv4) fail its next
// Accept: Linux wakes it with EINVAL after shutdown(2). The server must have no
// accepted connections, whose sockets share that local port.
func breakListener(addr string) {
	GinkgoHelper()
	want, err := net.ResolveTCPAddr("tcp4", addr)
	Expect(err).NotTo(HaveOccurred())
	for fd := 3; fd < 4096; fd++ {
		// Errors are descriptors that are closed or not sockets.
		sa, err := syscall.Getsockname(fd)
		if in4, ok := sa.(*syscall.SockaddrInet4); err == nil && ok && in4.Port == want.Port {
			Expect(syscall.Shutdown(fd, syscall.SHUT_RD)).To(Succeed())
			return
		}
	}
	Fail("no socket is bound to " + addr)
}

// running is a server started by start.
type running struct {
	p            *pki
	cfg          config.Config
	logs         *syncBuffer
	api, metrics string // base URLs
	cancel       context.CancelFunc
	done         chan error
}

func start(t testing.TB, p *pki, cfg config.Config, warnings []string) *running {
	t.Helper()
	r := &running{p: p, cfg: cfg, logs: &syncBuffer{}, done: make(chan error, 1)}
	log := slog.New(slog.NewJSONHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	ready := make(chan [2]net.Addr, 1)
	go func() {
		r.done <- run(ctx, cfg, warnings, log, testBuild, func(api, metrics net.Addr) { ready <- [2]net.Addr{api, metrics} })
	}()
	select {
	case a := <-ready:
		r.api, r.metrics = "https://"+a[0].String(), "http://"+a[1].String()
	case err := <-r.done:
		cancel()
		t.Fatalf("run returned before ready: %v", err)
	case <-time.After(testenv.Patience):
		cancel()
		t.Fatal("server not ready")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-r.done:
			// Tests that expect run to fail assert its error themselves.
			t.Logf("run returned: %v", err)
		case <-time.After(testenv.Patience):
			t.Error("run did not return after cancel")
		}
	})
	return r
}

// stop cancels the server and returns run's result.
func (r *running) stop(t testing.TB) error {
	t.Helper()
	r.cancel()
	select {
	case err := <-r.done:
		r.done <- err // let Cleanup see it too
		return err
	case <-time.After(testenv.Patience):
		t.Fatal("run did not return after cancel")
		return nil
	}
}

func (r *running) client(leaf testpki.Leaf) *http.Client {
	pool := x509.NewCertPool()
	pool.AddCert(r.p.ca.Cert)
	return &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{leaf.TLS}},
	}}
}

func readAll(t testing.TB, resp *http.Response, err error) (int, string) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Error(err)
		}
	}()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

func fetch(t testing.TB, c *http.Client, u string) (int, string) {
	t.Helper()
	resp, err := c.Get(u)
	return readAll(t, resp, err)
}

func ts(minutes int) string {
	return time.Date(2026, 12, 16, 10, minutes, 0, 0, time.UTC).Format("2006-01-02T15:04:05.000Z")
}

func sshkey(title string) string {
	return fmt.Sprintf(`{"type":"Sshkey","title":%q,"exported":true,"tags":["sshkey"],"file":null,"line":null,"parameters":{"key":"AAAA"}}`, title)
}

func catalogBody(certname string, minutes int, resources ...string) string {
	return fmt.Sprintf(`{"certname":%q,"version":"1","environment":"production","producer_timestamp":%q,"producer":"puppet",`+
		`"transaction_uuid":null,"catalog_uuid":null,"code_id":null,"job_id":null,"edges":[],"resources":[%s]}`,
		certname, ts(minutes), strings.Join(resources, ","))
}

// send posts a gzipped command as the terminus does.
func (r *running) send(t testing.TB, c *http.Client, command, version, certname, body string) (int, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := io.WriteString(zw, body); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	q := url.Values{"command": {command}, "version": {version}, "certname": {certname}, "producer-timestamp": {ts(0)}}
	req, err := http.NewRequest(http.MethodPost, r.api+"/pdb/cmd/v1?"+q.Encode(), &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	return readAll(t, resp, err)
}

func (r *running) mustSend(t testing.TB, c *http.Client, command, version, certname, body string) {
	t.Helper()
	if code, b := r.send(t, c, command, version, certname, body); code != http.StatusOK {
		t.Fatalf("%s %s: %d %s", command, certname, code, b)
	}
}

// metricValue scrapes /metrics and returns the sample line value for name
// (an exact series such as `vx_muro_hosts{state="active"}`), or "" if absent.
func (r *running) metricValue(t testing.TB, name string) string {
	t.Helper()
	code, body := fetch(t, http.DefaultClient, r.metrics+"/metrics")
	if code != http.StatusOK {
		t.Fatalf("/metrics: %d", code)
	}
	for _, line := range strings.Split(body, "\n") {
		if v, ok := strings.CutPrefix(line, name+" "); ok {
			return v
		}
	}
	return ""
}

var testBuild = BuildInfo{Version: "1.2.3", Commit: "abc1234", GoVersion: "go1.27.4", FIPSModule: "v1.26.0", FIPSMode: "on"}

func groupNames(ids []tls.CurveID) []string {
	names := make([]string, len(ids))
	for i, id := range ids {
		names[i] = config.TLSGroupName(id)
	}
	return names
}

// openStore opens a store under a fresh directory and closes it after the spec.
func openStore(dir string) *store.Store {
	st, err := store.Open(dir, 4, slog.New(slog.DiscardHandler))
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { Expect(st.Close()).To(Succeed()) })
	return st
}

var _ = Describe("serve", func() {
	It("serves end to end", func() {
		t := GinkgoTB()
		p := newPKI(t)
		cfg, warnings := p.loadConfig(t)
		r := start(t, p, cfg, warnings)
		compiler := r.client(p.compiler)

		r.mustSend(t, compiler, "replace_facts", "5", "a.example.com",
			fmt.Sprintf(`{"certname":"a.example.com","environment":"production","producer_timestamp":%q,"producer":"puppet","values":{"kernel":"Linux"}}`, ts(0)))
		r.mustSend(t, compiler, "replace_catalog", "9", "a.example.com", catalogBody("a.example.com", 0, sshkey("a.example.com")))
		Expect(r.metricValue(t, "vx_muro_catalogs_unchanged_total")).To(Equal("0"), "catalogs unchanged before repeat")
		r.mustSend(t, compiler, "replace_catalog", "9", "a.example.com", catalogBody("a.example.com", 1, sshkey("a.example.com")))
		Expect(r.metricValue(t, "vx_muro_catalogs_unchanged_total")).To(Equal("1"), "catalogs unchanged after repeat")

		q := `["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","b.example.com"]]]`
		code, body := fetch(t, compiler, r.api+"/pdb/query/v4/resources?query="+url.QueryEscape(q))
		var rows []map[string]any
		Expect(code).To(Equal(http.StatusOK), body)
		Expect(json.Unmarshal([]byte(body), &rows)).To(Succeed())
		Expect(rows).To(HaveLen(1))
		Expect(rows[0]).To(HaveKeyWithValue("certname", "a.example.com"))
		Expect(rows[0]).To(HaveKeyWithValue("title", "a.example.com"))
		// The store was created just now, well within run_interval.
		Expect(r.logs.records(t, "store is younger than run_interval; collection may be incomplete")).To(HaveLen(1), "cold-store warnings")

		// Unknown paths are refused with a JSON 400.
		for _, path := range []string{"/", "/nope", "/v1/", "/v1x"} {
			code, body := fetch(t, r.client(p.reader), r.api+path)
			Expect(code).To(Equal(http.StatusBadRequest), "GET %s: %s", path, body)
			Expect(body).To(HavePrefix(`{"error":`))
			Expect(body).To(ContainSubstring(path))
		}
		// /v1 is for readers only.
		code, body = fetch(t, r.client(p.reader), r.api+"/v1/hosts/a.example.com")
		Expect(code).To(Equal(http.StatusOK), body)
		Expect(body).To(ContainSubstring(`"name":"test.example.com/a.example.com"`))
		code, body = fetch(t, compiler, r.api+"/v1/hosts")
		Expect(code).To(Equal(http.StatusForbidden), "compiler on /v1: %s", body)
		code, body = fetch(t, r.client(p.reader), r.api+"/v1")
		Expect(code).To(Equal(http.StatusOK), body)
		Expect(body).To(ContainSubstring(`"self":{"href":"/v1"}`))
		code, body = fetch(t, compiler, r.api+"/v1")
		Expect(code).To(Equal(http.StatusForbidden), "compiler on the /v1 root: %s", body)
		// A reader may not use /pdb.
		code, body = fetch(t, r.client(p.reader), r.api+"/pdb/query/v4/nodes")
		Expect(code).To(Equal(http.StatusForbidden), "reader on /pdb: %s", body)
		code, body = r.send(t, r.client(p.reader), "deactivate_node", "3", "a.example.com", `{}`)
		Expect(code).To(Equal(http.StatusForbidden), "reader sending a command: %s", body)
		// Each refusal leaves a WARN naming the client, and a count by role.
		var refused [][2]any
		for _, rec := range r.logs.records(t, "request refused: the certificate's role may not use this path") {
			Expect(rec).To(HaveKeyWithValue("level", "WARN"))
			Expect(rec).To(HaveKeyWithValue("remote", HavePrefix("127.0.0.1:")))
			refused = append(refused, [2]any{rec["certname"], rec["required_role"]})
		}
		Expect(refused).To(Equal([][2]any{{compilerName, "reader"}, {compilerName, "reader"}, {readerName, "compiler"}, {readerName, "compiler"}}))
		Expect(r.metricValue(t, `vx_muro_role_refusals_total{required_role="reader"}`)).To(Equal("2"))
		Expect(r.metricValue(t, `vx_muro_role_refusals_total{required_role="compiler"}`)).To(Equal("2"))

		// Gauges read from the store are current at every scrape, not only
		// after the next lifecycle tick (up to an hour away).
		for name, want := range map[string]string{
			"vx_muro_insecure_settings":                  "0",
			"vx_muro_crl_stale":                          "0",
			`vx_muro_hosts{state="active"}`:              "1",
			`vx_muro_hosts{state="expired"}`:             "0",
			"vx_muro_resources":                          "1",
			"vx_muro_index_stale":                        "0",
			`vx_muro_database_damaged{database="store"}`: "0",
			`vx_muro_database_damaged{database="spool"}`: "0",
			"vx_muro_holders_index_rebuilds_total":       "0",
			"vx_muro_purge_failures_total":               "0",
		} {
			Expect(r.metricValue(t, name)).To(Equal(want), name)
		}
		age := r.metricValue(t, "vx_muro_store_age_seconds")
		Expect(age).NotTo(BeEmpty())
		Expect(age).NotTo(HavePrefix("-"))
		code, _ = fetch(t, http.DefaultClient, r.metrics+"/pdb/query/v4/nodes")
		Expect(code).To(Equal(http.StatusNotFound), "metrics listener served a non-metrics path")

		settings := r.logs.records(t, "setting")
		Expect(settings).To(HaveLen(len(config.Settings())))
		for _, s := range settings {
			Expect(s).To(HaveKeyWithValue("level", "INFO"))
			Expect(s["key"]).NotTo(BeNil())
			Expect(s["value"]).NotTo(BeNil())
		}

		Expect(r.stop(t)).To(Succeed())
	})

	// run stops on SIGTERM. Ginkgo's interrupt handler also catches SIGTERM
	// and would abort the suite, so the signal goes to a child process
	// running TestSIGTERMShutdownChild, a plain Go test outside Ginkgo.
	It("shuts down cleanly on SIGTERM", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*testenv.Patience)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSIGTERMShutdownChild$", "-test.v")
		cmd.Env = append(os.Environ(), sigtermChildEnv+"=1")
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
		Expect(string(out)).To(ContainSubstring("--- PASS: TestSIGTERMShutdownChild"))
	})

	DescribeTable("logs why a listener failed before draining, and returns it",
		func(key string, addr func(*running) string) {
			p := newPKI(GinkgoTB())
			cfg, warnings := p.loadConfig(GinkgoTB())
			r := start(GinkgoTB(), p, cfg, warnings)
			breakListener(addr(r))
			var err error
			Eventually(r.done).WithTimeout(testenv.Patience).Should(Receive(&err))
			r.done <- err // let Cleanup see it too
			Expect(err).To(MatchError(HavePrefix(key + ": ")))

			logs := r.logs.String()
			Expect(logs).NotTo(ContainSubstring(`"level":"ERROR"`), "the caller logs the ERROR")
			var cause string
			for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
				var rec struct{ Level, Msg, Error string }
				Expect(json.Unmarshal([]byte(line), &rec)).To(Succeed(), line)
				if rec.Msg == "listener failed, shutting down" {
					Expect(rec.Level).To(Equal("WARN"))
					cause = rec.Error
				}
			}
			Expect(cause).To(Equal(err.Error()), logs)
			Expect(r.logs.records(GinkgoTB(), "stopped")).To(BeEmpty())
		},
		Entry("the API's", "listen", func(r *running) string { return strings.TrimPrefix(r.api, "https://") }),
		Entry("the metrics one", "metrics_listen", func(r *running) string { return strings.TrimPrefix(r.metrics, "http://") }),
	)

	It("logs stopped last on a clean stop, with the store closed", func() {
		t := GinkgoTB()
		p := newPKI(t)
		cfg, warnings := p.loadConfig(t)
		ctx, cancel := context.WithCancel(context.Background())
		DeferCleanup(cancel)
		var last string
		var reopened error
		log := slog.New(slog.NewJSONHandler(writerFunc(func(b []byte) (int, error) {
			last = string(b)
			if strings.Contains(last, `"msg":"stopped"`) {
				// Open refuses a data dir whose store is still open.
				st, err := store.Open(cfg.DataDir, cfg.MaxReadConnections, slog.New(slog.DiscardHandler))
				if reopened = err; err == nil {
					reopened = st.Close()
				}
			}
			return len(b), nil
		}), nil))
		Expect(run(ctx, cfg, warnings, log, testBuild, func(net.Addr, net.Addr) { cancel() })).To(Succeed())
		Expect(last).To(And(ContainSubstring(`"level":"INFO"`), ContainSubstring(`"msg":"stopped"}`)))
		Expect(reopened).NotTo(HaveOccurred())
	})

	It("does not log stopped when a panic unwinds through run", func() {
		t := GinkgoTB()
		p := newPKI(t)
		cfg, warnings := p.loadConfig(t)
		ctx, cancel := context.WithCancel(context.Background())
		DeferCleanup(cancel)
		logs := &syncBuffer{}
		log := slog.New(slog.NewJSONHandler(logs, nil))
		Expect(func() {
			_ = run(ctx, cfg, warnings, log, testBuild, func(net.Addr, net.Addr) { panic("boom") })
		}).To(PanicWith("boom"))
		Expect(logs.records(t, "serving")).To(HaveLen(1))
		Expect(logs.records(t, "stopped")).To(BeEmpty())
	})

	It("fails closed at startup without a CRL", func() {
		t := GinkgoTB()
		p := newPKI(t)
		cfg, warnings := p.loadConfig(t, "crl_source: "+filepath.Join(p.dir, "missing.pem"))
		err := run(context.Background(), cfg, warnings, slog.New(slog.DiscardHandler), testBuild, func(net.Addr, net.Addr) {
			Fail("server became ready without a CRL")
		})
		Expect(err).To(MatchError(ContainSubstring("CRL")))
	})

	It("refuses an older CRL after a restart, until the marks file is deleted", func() {
		t := GinkgoTB()
		p := newPKI(t)
		now := time.Now()
		older, err := os.ReadFile(p.crl)
		Expect(err).NotTo(HaveOccurred())
		testpki.WriteFile(t, p.dir, "crl.pem", p.ca.CRL(t, now, now.Add(time.Hour), p.reader.Cert))
		cfg, warnings := p.loadConfig(t)
		Expect(start(t, p, cfg, warnings).stop(t)).To(Succeed())

		testpki.WriteFile(t, p.dir, "crl.pem", older)
		ctx, cancel := context.WithCancel(context.Background())
		DeferCleanup(cancel)
		err = run(ctx, cfg, warnings, slog.New(slog.DiscardHandler), testBuild, func(net.Addr, net.Addr) { cancel() })
		marks := filepath.Join(cfg.DataDir, tlsauth.MarksFile)
		Expect(err).To(MatchError(And(HavePrefix("first CRL load failed, refusing to serve"), ContainSubstring(marks))))

		Expect(os.Remove(marks)).To(Succeed())
		Expect(start(t, p, cfg, warnings).stop(t)).To(Succeed())
	})

	It("logs the version", func() {
		t := GinkgoTB()
		p := newPKI(t)
		cfg, warnings := p.loadConfig(t)
		r := start(t, p, cfg, warnings)
		recs := r.logs.records(t, "version")
		Expect(recs).To(HaveLen(1))
		want := map[string]any{"version": "1.2.3", "commit": "abc1234", "goversion": "go1.27.4", "store_schema": store.SchemaVersion, "spool_format": float64(store.SpoolFormat)}
		for k, v := range want {
			Expect(recs[0]).To(HaveKeyWithValue(k, v), "version record %s", k)
		}
		series := fmt.Sprintf(`vx_muro_build_info{commit="abc1234",fips140_mode="on",fips140_module="v1.26.0",goversion="go1.27.4",spool_format="%d",store_schema="%s",version="1.2.3"}`,
			store.SpoolFormat, store.SchemaVersion)
		Expect(r.metricValue(t, series)).To(Equal("1"), "vx_muro_build_info")
	})

	DescribeTable("logs the TLS configuration",
		func(overrides []string, minVersion, groups string) {
			t := GinkgoTB()
			p := newPKI(t)
			cfg, warnings := p.loadConfig(t, overrides...)
			r := start(t, p, cfg, warnings)
			recs := r.logs.records(t, "tls")
			Expect(recs).To(HaveLen(1))
			Expect(recs[0]).To(HaveKeyWithValue("min_version", minVersion))
			Expect(fmt.Sprint(recs[0]["groups"])).To(Equal(groups))
			Expect(recs[0]).To(HaveKeyWithValue("fips140_module", testBuild.FIPSModule))
			Expect(recs[0]).To(HaveKeyWithValue("fips140_mode", testBuild.FIPSMode))
			Expect(r.stop(t)).To(Succeed())
		},
		Entry("defaults", nil,
			"TLS 1.3", fmt.Sprint(groupNames(config.DefaultTLSGroups()))),
		Entry("TLS 1.2 with P-384 groups",
			[]string{`tls_min_version: "1.2"`, "tls_groups: [secp384r1, SecP384r1MLKEM1024]"},
			"TLS 1.2", "[secp384r1 SecP384r1MLKEM1024]"),
	)

	// Group bits are how systemd credentials and Kubernetes fsGroup give the
	// service its key, so only access by other users is logged.
	DescribeTable("warns about a private key that other users can access, and serves",
		func(perm os.FileMode, mode string) {
			t := GinkgoTB()
			p := newPKI(t)
			Expect(os.Chmod(p.key, perm)).To(Succeed())
			cfg, warnings := p.loadConfig(t)
			r := start(t, p, cfg, warnings)
			recs := r.logs.records(t, "private key is accessible to other users; run chmod 0600 on it")
			if mode == "" {
				Expect(recs).To(BeEmpty())
			} else {
				Expect(recs).To(ConsistOf(And(HaveKeyWithValue("level", "WARN"),
					HaveKeyWithValue("path", p.key), HaveKeyWithValue("mode", mode))))
			}
			// It is about a file, not a setting.
			Expect(r.metricValue(t, "vx_muro_insecure_settings")).To(Equal("0"))
			Expect(r.stop(t)).To(Succeed())
		},
		Entry("world-readable", os.FileMode(0o644), "0644"),
		Entry("group-readable", os.FileMode(0o640), ""),
		Entry("owner only", os.FileMode(0o600), ""),
	)

	It("logs and counts insecure settings", func() {
		t := GinkgoTB()
		p := newPKI(t)
		relax := `tls_min_version: "1.1"`
		if fips140.Enabled() { // FIPS mode refuses TLS below 1.2
			relax = "tls_groups: [secp256r1]"
		}
		cfg, warnings := p.loadConfig(t, "metrics_listen: 0.0.0.0:2", relax)
		Expect(warnings).To(HaveLen(2))
		r := start(t, p, cfg, warnings)
		_, port, err := net.SplitHostPort(strings.TrimPrefix(r.metrics, "http://"))
		Expect(err).NotTo(HaveOccurred())
		r.metrics = "http://127.0.0.1:" + port
		Expect(r.metricValue(t, "vx_muro_insecure_settings")).To(Equal("2"))
		for _, w := range warnings {
			recs := r.logs.records(t, w)
			Expect(recs).To(HaveLen(1), "warning %q", w)
			Expect(recs[0]).To(HaveKeyWithValue("level", "WARN"))
		}
	})
})

var _ = Describe("lifecycle", func() {
	It("sweeps fresh, expired and purged hosts", func() {
		t := GinkgoTB()
		st := openStore(t.TempDir())
		idx := collect.NewIndex()
		c, err := wire.DecodeCatalog(strings.NewReader(catalogBody("a.example.com", 0, sshkey("a.example.com"))))
		Expect(err).NotTo(HaveOccurred())
		ctx := context.Background()
		_, err = st.ReplaceCatalog(ctx, time.Now().Add(time.Minute), c, nil,
			func(r store.CatalogResult) { idx.Apply(r.Exports) })
		Expect(err).NotTo(HaveOccurred())
		m := metrics.New(prometheus.NewRegistry())
		cfg := config.Config{NodeTTL: 7 * 24 * time.Hour, NodePurgeTTL: 14 * 24 * time.Hour, WriteTimeout: time.Minute}
		staging := collect.NewStaging(time.Minute, time.Now)
		log := slog.New(slog.DiscardHandler)
		collected := func() int {
			rows, _, err := idx.View("Sshkey").Collect(context.Background(), collect.Query{Type: "Sshkey"})
			Expect(err).NotTo(HaveOccurred())
			return len(rows)
		}
		gauge := func(state string) float64 { return testutil.ToFloat64(m.Hosts.WithLabelValues(state)) }
		staging.Record(collect.Query{Type: "Sshkey", ExcludeHost: "b.example.com"}, "d", idx.View("Sshkey"), nil)
		// Two, so that no other state has this count.
		for _, name := range []string{"c.example.com", "d.example.com"} {
			_, err := st.Deactivate(ctx, time.Now().Add(time.Minute), wire.Deactivate{Certname: name, ProducerTimestamp: time.Now()}, nil)
			Expect(err).NotTo(HaveOccurred())
		}

		sweep(ctx, time.Now(), st, idx, staging, cfg, m, log)
		Expect(collected()).To(Equal(1), "fresh host collected")
		Expect(gauge("active")).To(Equal(1.0), "fresh host active")
		Expect(gauge("deactivated")).To(Equal(2.0), "deactivated")
		Expect(gauge("expired")).To(Equal(0.0), "expired beside deactivated")
		Expect(testutil.ToFloat64(m.Resources)).To(Equal(1.0), "fresh host resources")
		Expect(testutil.ToFloat64(m.CollectionsStaged)).To(Equal(1.0), "collections staged")
		encoded := testutil.ToFloat64(m.ExportIndexEncodedBytes)
		Expect(encoded).NotTo(BeZero())
		Expect(encoded).To(Equal(float64(idx.EncodedBytes())))

		sweep(ctx, time.Now().Add(8*24*time.Hour), st, idx, staging, cfg, m, log)
		Expect(collected()).To(Equal(0), "after node_ttl collected")
		Expect(gauge("active")).To(Equal(0.0), "after node_ttl active")
		Expect(gauge("expired")).To(Equal(1.0), "after node_ttl expired")
		Expect(testutil.ToFloat64(m.ExportIndexEncodedBytes)).To(Equal(0.0), "after node_ttl export index encoded bytes")

		sweep(ctx, time.Now().Add(30*24*time.Hour), st, idx, staging, cfg, m, log)
		Expect(gauge("expired")).To(Equal(0.0), "after node_purge_ttl expired")
		Expect(testutil.ToFloat64(m.Resources)).To(Equal(0.0), "after node_purge_ttl resources")
		_, found, _ := st.Host(ctx, "a.example.com")
		Expect(found).To(BeFalse(), "host purged")
	})

	// With the default node_ttl the lifecycle sweep is an hour away.
	It("drops expired staged collections soon after collection_staging_timeout", func() {
		t := GinkgoTB()
		p := newPKI(t)
		cfg, warnings := p.loadConfig(t, "collection_staging_timeout: 1ms")
		Expect(lifecycleInterval(cfg.NodeTTL)).To(Equal(time.Hour))
		r := start(t, p, cfg, warnings)
		q := `["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","b.example.com"]]]`
		code, body := fetch(t, r.client(p.compiler), r.api+"/pdb/query/v4/resources?query="+url.QueryEscape(q))
		Expect(code).To(Equal(http.StatusOK), body)
		Eventually(func() string { return r.metricValue(t, "vx_muro_collections_staged") }).Should(Equal("0"))
		Expect(r.stop(t)).To(Succeed())
	})

	It("expires a silent host on the running server", func() {
		t := GinkgoTB()
		p := newPKI(t)
		cfg, warnings := p.loadConfig(t, "node_ttl: 1s")
		r := start(t, p, cfg, warnings)
		c := r.client(p.compiler)
		r.mustSend(t, c, "replace_catalog", "9", "a.example.com", catalogBody("a.example.com", 0, sshkey("a.example.com")))
		Eventually(func() string { return r.metricValue(t, `vx_muro_hosts{state="expired"}`) }).Should(Equal("1"))
		q := `["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","b.example.com"]]]`
		// The export index is updated after the commit, which the gauge may show first.
		Eventually(func(g Gomega) {
			code, body := fetch(t, c, r.api+"/pdb/query/v4/resources?query="+url.QueryEscape(q))
			g.Expect(code).To(Equal(http.StatusOK), body)
			g.Expect(body).To(MatchJSON(`[]`), "exports of the expired host")
		}).Should(Succeed())
		Expect(r.stop(t)).To(Succeed())
	})

	It("stops sweeping staged collections at shutdown", func() {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			sweepStaging(ctx, collect.NewStaging(time.Hour, time.Now), time.Hour)
		}()
		Consistently(done).WithTimeout(100 * time.Millisecond).ShouldNot(BeClosed())
		cancel()
		Eventually(done).Should(BeClosed())
	})

	// A store can hold certnames longer than commands now accept.
	It("logs very long certnames clipped", func() {
		st := openStore(GinkgoTB().TempDir())
		long := strings.Repeat("h", 100_000)
		f, err := wire.DecodeFacts(strings.NewReader(fmt.Sprintf(
			`{"certname":%q,"environment":"e","producer_timestamp":"2026-12-16T10:00:00Z","producer":"p","values":{}}`, long)))
		Expect(err).NotTo(HaveOccurred())
		ctx := context.Background()
		_, err = st.ReplaceFacts(ctx, time.Now().Add(time.Minute), f, nil)
		Expect(err).NotTo(HaveOccurred())
		m := metrics.New(prometheus.NewRegistry())
		cfg := config.Config{NodeTTL: 7 * 24 * time.Hour, NodePurgeTTL: 14 * 24 * time.Hour, WriteTimeout: time.Minute}
		staging := collect.NewStaging(time.Minute, time.Now)
		var logs syncBuffer
		log := slog.New(slog.NewJSONHandler(&logs, nil))
		sweep(ctx, time.Now().Add(8*24*time.Hour), st, collect.NewIndex(), staging, cfg, m, log)
		sweep(ctx, time.Now().Add(30*24*time.Hour), st, collect.NewIndex(), staging, cfg, m, log)
		for _, msg := range []string{"lifecycle: hosts expired", "lifecycle: hosts purged"} {
			recs := logs.records(GinkgoTB(), msg)
			Expect(recs).To(HaveLen(1), msg)
			Expect(recs[0]["certnames"]).To(Equal([]any{wire.Clip(long)}), msg)
		}
	})

	DescribeTable("lifecycleInterval",
		func(ttl, want time.Duration) {
			Expect(lifecycleInterval(ttl)).To(Equal(want))
		},
		Entry("7 days", 7*24*time.Hour, time.Hour),
		Entry("5 hours", 5*time.Hour, 30*time.Minute),
		Entry("10 hours", 10*time.Hour, time.Hour),
		Entry("1 nanosecond", time.Nanosecond, time.Second),
	)

	// A lifecycle sweep whose expiry or purge fails counts each failure in
	// vx_muro_purge_failures_total; a healthy sweep counts none.
	It("counts sweep failures", func() {
		t := GinkgoTB()
		st, err := store.Open(t.TempDir(), 4, slog.New(slog.DiscardHandler))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(st.Close()).To(Succeed()) })
		m := metrics.New(prometheus.NewRegistry())
		cfg := config.Config{NodeTTL: 7 * 24 * time.Hour, NodePurgeTTL: 14 * 24 * time.Hour, WriteTimeout: time.Minute}
		staging := collect.NewStaging(time.Minute, time.Now)
		var logs syncBuffer
		log := slog.New(slog.NewJSONHandler(&logs, nil))
		ctx := context.Background()

		sweep(ctx, time.Now(), st, collect.NewIndex(), staging, cfg, m, log)
		Expect(testutil.ToFloat64(m.PurgeFailures)).To(Equal(0.0), "healthy sweep: purge failures")
		Expect(st.Close()).To(Succeed())
		sweep(ctx, time.Now(), st, collect.NewIndex(), staging, cfg, m, log)
		Expect(testutil.ToFloat64(m.PurgeFailures)).To(Equal(2.0), "sweep on a closed store: purge failures (expiry and purge)")
		Expect(logs.records(t, "lifecycle: purge incomplete, continuing next tick")).To(HaveLen(1))
		Expect(logs.records(t, "lifecycle: expiry failed")).To(HaveLen(1))
	})

	// Each step alone reports the damage: before the next one's record, which
	// would report it too.
	DescribeTable("tells a damaged store of each error of the sweep and the gauges",
		func(damaged string, update func(sweep, gauges func()), want ...string) {
			dir := GinkgoT().TempDir()
			if damaged != "hosts" {
				damageRoot(dir, damaged)
			}
			var logs syncBuffer
			log := slog.New(slog.NewJSONHandler(&logs, nil))
			st, err := store.Open(dir, 4, log)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(st.Close()).To(Succeed()) })
			if damaged == "hosts" { // Open reads it
				DeferCleanup(testenv.DamageTable(GinkgoTB(), st.Files()[0], damaged))
			}
			var reports atomic.Int64
			st.OnDamage(func() { reports.Add(1) })
			m, idx, staging := metrics.New(prometheus.NewRegistry()), collect.NewIndex(), collect.NewStaging(time.Minute, time.Now)
			cfg := config.Config{NodeTTL: time.Hour, NodePurgeTTL: time.Hour, WriteTimeout: testenv.Patience}
			ctx := context.Background()
			update(func() { sweep(ctx, time.Now(), st, idx, staging, cfg, m, log) },
				func() { updateGauges(ctx, st, nil, idx, staging, m, log) })
			Expect(reports.Load()).To(BeEquivalentTo(1))
			var got []string
			for line := range strings.Lines(logs.String()) {
				var rec struct{ Level, Msg string }
				Expect(json.Unmarshal([]byte(line), &rec)).To(Succeed())
				if rec.Level == "ERROR" {
					got = append(got, rec.Msg)
				}
			}
			Expect(got).To(Equal(want))
		},
		Entry("expiry", "hosts", func(sweep, _ func()) { sweep() },
			"lifecycle: expiry failed", storeDamaged, "lifecycle: purge incomplete, continuing next tick", "counting hosts and resources failed"),
		Entry("purge", "sqlite_autoindex_bodies_1", func(sweep, _ func()) { sweep() },
			"lifecycle: purge incomplete, continuing next tick", storeDamaged),
		Entry("gauges", "hosts", func(_, gauges func()) { gauges() },
			"counting hosts and resources failed", storeDamaged),
	)

	// Marking the export index stale sets vx_muro_index_stale to 1 and logs
	// the restart advice at ERROR once, however many times it is marked.
	It("marks the index stale once", func() {
		m := metrics.New(prometheus.NewRegistry())
		var logs syncBuffer
		markStale := newIndexStaleMarker(m, slog.New(slog.NewJSONHandler(&logs, nil)))
		Expect(testutil.ToFloat64(m.IndexStale)).To(Equal(0.0), "vx_muro_index_stale before marking")
		markStale()
		markStale()
		Expect(testutil.ToFloat64(m.IndexStale)).To(Equal(1.0))
		recs := logs.records(GinkgoTB(), indexStaleMessage)
		Expect(recs).To(HaveLen(1))
		Expect(recs[0]).To(HaveKeyWithValue("level", "ERROR"))
	})
})

// storeDamaged is the store's record of damage met while serving.
const storeDamaged = "the store is damaged; stop vx-muro before deleting anything"

// damageRoot creates a store in dir, overwrites the root page of its table or
// index name, and returns the database file.
func damageRoot(dir, name string) (db string) {
	GinkgoHelper()
	st, err := store.Open(dir, 1, slog.New(slog.DiscardHandler))
	Expect(err).NotTo(HaveOccurred())
	var pageSize, root int64
	Expect(st.Submit(context.Background(), time.Now().Add(testenv.Patience), func(_ context.Context, tx *sql.Tx) (func(), error) {
		if err := tx.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
			return nil, err
		}
		return nil, tx.QueryRow(`SELECT rootpage FROM sqlite_master WHERE name = ?`, name).Scan(&root)
	})).To(Succeed())
	Expect(st.Close()).To(Succeed()) // all of it is now in the database file
	db = filepath.Join(dir, store.DBFile)
	f, err := os.OpenFile(db, os.O_WRONLY, 0)
	Expect(err).NotTo(HaveOccurred())
	_, err = f.WriteAt(bytes.Repeat([]byte{0xa5}, int(pageSize)), (root-1)*pageSize)
	Expect(err).NotTo(HaveOccurred())
	Expect(f.Close()).To(Succeed())
	return db
}

// damageFacts overwrites the leaf pages of the facts table in the database
// file db that hold facts of the host damaged and none of the host intact. All
// of the table must be in the file, not in its log. In a page, byte 0 is the
// type (10: a leaf of a table keyed as facts is) and the names are plain text.
func damageFacts(db, damaged, intact string) {
	GinkgoHelper()
	f, err := os.OpenFile(db, os.O_RDWR, 0)
	Expect(err).NotTo(HaveOccurred())
	defer func() { Expect(f.Close()).To(Succeed()) }()
	b, err := io.ReadAll(f)
	Expect(err).NotTo(HaveOccurred())
	pageSize := int(binary.BigEndian.Uint16(b[16:]))
	n := 0
	for off := pageSize; off < len(b); off += pageSize {
		page := b[off : off+pageSize]
		if page[0] == 10 && bytes.Contains(page, []byte(damaged+"[")) && !bytes.Contains(page, []byte(intact)) {
			_, err := f.WriteAt(bytes.Repeat([]byte{0xa5}, pageSize), int64(off))
			Expect(err).NotTo(HaveOccurred())
			n++
		}
	}
	Expect(n).To(BeNumerically(">", 1), "pages damaged")
}

// The store file goes bad under a running vx-muro. It cannot repair that, and
// stopping would only have systemd start it again on the same file: it says
// so, once, and serves what it can.
var _ = Describe("a store damaged while serving", func() {
	It("is reported once, and what is not damaged is served", func() {
		t := GinkgoTB()
		p := newPKI(t)
		cfg, warnings := p.loadConfig(t)
		const intact, damaged = "intact.example.com", "damaged.example.com"
		st, err := store.Open(cfg.DataDir, cfg.MaxReadConnections, slog.New(slog.DiscardHandler))
		Expect(err).NotTo(HaveOccurred())
		for certname, facts := range map[string]int{intact: 1, damaged: 1000} {
			values := make([]string, facts)
			for i := range values {
				values[i] = fmt.Sprintf(`"fact%d":"value"`, i)
			}
			f, err := wire.DecodeFacts(strings.NewReader(fmt.Sprintf(
				`{"certname":%q,"environment":"production","producer_timestamp":%q,"producer":"puppet","values":{%s}}`,
				certname, ts(0), strings.Join(values, ","))))
			Expect(err).NotTo(HaveOccurred())
			_, err = st.ReplaceFacts(context.Background(), time.Now().Add(testenv.Patience), f, nil)
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(st.Close()).To(Succeed()) // all of it is now in the database file

		r := start(t, p, cfg, warnings)
		const storeGauge, spoolGauge = `vx_muro_database_damaged{database="store"}`, `vx_muro_database_damaged{database="spool"}`
		Expect(r.metricValue(t, storeGauge)).To(Equal("0"))
		db := filepath.Join(cfg.DataDir, store.DBFile)
		damageFacts(db, damaged, intact)

		c := r.client(p.reader)
		var wg sync.WaitGroup
		for range 10 {
			wg.Go(func() {
				defer GinkgoRecover()
				resp, err := c.Get(r.api + "/v1/hosts/" + damaged + "/facts")
				Expect(err).NotTo(HaveOccurred())
				Expect(resp.Body.Close()).To(Succeed())
				Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
			})
		}
		wg.Wait()
		Expect(r.metricValue(t, storeGauge)).To(Equal("1"))
		Expect(r.metricValue(t, spoolGauge)).To(Equal("0"))
		Expect(r.logs.records(t, "graph read failed")).To(HaveLen(10))
		Expect(r.logs.records(t, storeDamaged)).To(ConsistOf(And(
			HaveKeyWithValue("level", "ERROR"),
			HaveKeyWithValue("error", ContainSubstring("delete "+db+", "+db+"-wal and "+db+"-shm (not the spool)")))))

		code, body := fetch(t, c, r.api+"/v1/hosts/"+intact+"/facts")
		Expect(code).To(Equal(http.StatusOK), body)
		Expect(body).To(ContainSubstring("fact0"))
		Expect(db).To(BeARegularFile())
	})
})

var _ = Describe("recoverPanics", func() {
	It("answers a panicking handler with a JSON 500", func() {
		t := GinkgoTB()
		var logs syncBuffer
		log := slog.New(slog.NewJSONHandler(&logs, nil))
		// Wired through newMux, as a compiler's request reaches it.
		h := newMux(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			// Headers the handler set for the response it never wrote must not
			// describe the JSON 500.
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", "12345")
			w.Header().Set("X-Partial", "yes")
			panic("invariant broken")
		}), http.NotFoundHandler(), map[string]config.Role{compilerName: config.RoleCompiler}, metrics.New(prometheus.NewRegistry()), log)
		req := httptest.NewRequest(http.MethodGet, "/pdb/x", nil)
		req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{newPKI(t).compiler.Cert}}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		Expect(w.Code).To(Equal(http.StatusInternalServerError))
		Expect(strings.TrimSpace(w.Body.String())).To(Equal(`{"error":"internal error serving /pdb/x"}`))
		Expect(w.Header().Get("Content-Type")).To(Equal("application/json"))
		for _, k := range []string{"Content-Encoding", "Content-Length", "X-Partial"} {
			Expect(w.Header().Get(k)).To(BeEmpty(), "500 carries handler header %s", k)
		}
		recs := logs.records(t, "handler panicked")
		Expect(recs).To(HaveLen(1))
		Expect(recs[0]).To(HaveKeyWithValue("level", "ERROR"))
		Expect(recs[0]).To(HaveKeyWithValue("panic", "invariant broken"))
		Expect(recs[0]).To(HaveKeyWithValue("path", "/pdb/x"))
		// The stack leads to the line that panicked, and stays out of the reply
		// (checked whole above).
		Expect(recs[0]).To(HaveKeyWithValue("stack", ContainSubstring("server_test.go")))
	})

	// Once the response has started there is no clean way to report the
	// error, so the connection is aborted rather than left looking complete.
	DescribeTable("aborts the connection",
		func(inner http.HandlerFunc) {
			log := slog.New(slog.DiscardHandler)
			Expect(func() {
				recoverPanics(inner, log).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/pdb/x", nil))
			}).To(PanicWith(http.ErrAbortHandler))
		},
		Entry("after write", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "[")
			panic("half way")
		}),
		Entry("deliberate abort", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }),
	)
})

var _ = Describe("shutdownServers", func() {
	// A handler that finishes within the drain answers its client with JSON;
	// one that finishes after the connections are closed, but within the
	// in-flight wait, is waited for; a stuck handler is abandoned at the
	// wait's bound, counted in a WARN, without holding shutdown past it.
	It("bounds the drain", func() {
		t := GinkgoTB()
		const (
			drainTimeout = 300 * time.Millisecond
			inFlightWait = 500 * time.Millisecond
		)
		var logs syncBuffer
		log := slog.New(slog.NewJSONHandler(&logs, nil))
		release := make(chan struct{})
		defer close(release)
		var lateDone atomic.Bool
		started := make(chan string, 3)
		draining := make(chan struct{})
		mux := http.NewServeMux()
		mux.HandleFunc("/pdb/finish", func(w http.ResponseWriter, r *http.Request) {
			started <- "finish"
			<-draining
			w.Header().Set("Content-Type", "application/json")
			_, err := io.WriteString(w, `{"uuid":"done"}`)
			Expect(err).NotTo(HaveOccurred())
		})
		mux.HandleFunc("/pdb/late", func(w http.ResponseWriter, r *http.Request) {
			started <- "late"
			<-r.Context().Done() // its connection is closed
			time.Sleep(100 * time.Millisecond)
			lateDone.Store(true)
		})
		mux.HandleFunc("/v1/stuck", func(w http.ResponseWriter, r *http.Request) {
			started <- "stuck"
			<-release
		})
		inflight := &inFlight{}
		srv := &http.Server{Handler: inflight.wrap(mux)}
		srv.RegisterOnShutdown(func() { close(draining) })
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		go func() { _ = srv.Serve(ln) }() // returns http.ErrServerClosed on Close
		base := "http://" + ln.Addr().String()

		type result struct {
			code int
			body string
			err  error
		}
		finished := make(chan result, 1)
		go func() {
			defer GinkgoRecover()
			resp, err := http.Get(base + "/pdb/finish")
			if err != nil {
				finished <- result{err: err}
				return
			}
			defer func() { Expect(resp.Body.Close()).To(Succeed()) }()
			b, err := io.ReadAll(resp.Body)
			finished <- result{resp.StatusCode, string(b), err}
		}()
		for _, path := range []string{"/pdb/late", "/v1/stuck"} {
			go func() {
				defer GinkgoRecover()
				if resp, err := http.Get(base + path); err == nil {
					Expect(resp.Body.Close()).To(Succeed())
				}
			}()
		}
		for range 3 {
			select {
			case <-started:
			case <-time.After(testenv.Patience):
				Fail("handlers did not start")
			}
		}

		begin := time.Now()
		shutdownServers([]*http.Server{srv}, inflight, drainTimeout, inFlightWait, log)
		took := time.Since(begin)
		Expect(took).To(BeNumerically("<=", drainTimeout+inFlightWait+time.Second), "shutdown too slow")
		Expect(took).To(BeNumerically(">=", drainTimeout+inFlightWait), "returned before the stuck handler's bound")
		Expect(lateDone.Load()).To(BeTrue(), "shutdown returned before the late handler finished")
		select {
		case r := <-finished:
			Expect(r.err).NotTo(HaveOccurred())
			Expect(r.code).To(Equal(http.StatusOK))
			Expect(r.body).To(Equal(`{"uuid":"done"}`))
		case <-time.After(testenv.Patience):
			Fail("finishing handler's client got no answer")
		}
		recs := logs.records(t, "shutdown: abandoning in-flight requests")
		Expect(recs).To(HaveLen(1))
		Expect(recs[0]).To(HaveKeyWithValue("level", "WARN"))
		Expect(recs[0]).To(HaveKeyWithValue("abandoned", float64(1)))
		Expect(recs[0]).To(HaveKeyWithValue("waited_seconds", BeNumerically(">", 0)))
	})

	// With no request in flight shutdown neither waits nor warns.
	It("neither waits nor warns with nothing in flight", func() {
		var logs syncBuffer
		inflight := &inFlight{}
		srv := &http.Server{Handler: inflight.wrap(http.NotFoundHandler())}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		go func() { _ = srv.Serve(ln) }() // returns http.ErrServerClosed on Close
		resp, err := http.Get("http://" + ln.Addr().String() + "/pdb/x")
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Body.Close()).To(Succeed())
		begin := time.Now()
		shutdownServers([]*http.Server{srv}, inflight, time.Minute, time.Minute, slog.New(slog.NewJSONHandler(&logs, nil)))
		Expect(time.Since(begin)).To(BeNumerically("<=", 5*time.Second))
		Expect(logs.String()).To(BeEmpty())
	})
})

var _ = Describe("run", func() {
	// command_ack: queued end to end: commands are answered 200 while the
	// store cannot be written, the queue gauges show them, and a shutdown
	// applies every one of them, once it can, before the store closes.
	It("serves in queued mode", func() {
		t := GinkgoTB()
		p := newPKI(t)
		cfg, warnings := p.loadConfig(t, "command_ack: queued", "command_queue_size: 1048576")
		r := start(t, p, cfg, warnings)
		c := r.client(p.compiler)
		db, err := sql.Open(sql.Drivers()[0], filepath.Join(cfg.DataDir, store.DBFile))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(db.Close()).To(Succeed()) })
		writeLock, err := db.Conn(context.Background())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(writeLock.Close()).To(Succeed()) }) // frees the lock if the spec fails holding it
		_, err = writeLock.ExecContext(context.Background(), `PRAGMA busy_timeout = 5000; BEGIN IMMEDIATE`)
		Expect(err).NotTo(HaveOccurred())
		hosts := []string{"a.example.com", "b.example.com", "c.example.com"}
		for _, h := range hosts {
			r.mustSend(t, c, "replace_catalog", "9", h, catalogBody(h, 0, sshkey(h)))
		}
		// A scrape refreshes the gauges at most once per gaugeRefreshEvery.
		Eventually(func() string { return r.metricValue(t, "vx_muro_command_queue_depth") }).Should(Equal("3"))
		for _, name := range []string{"vx_muro_command_queue_bytes", "vx_muro_command_queue_oldest_seconds"} {
			Expect(strconv.ParseFloat(r.metricValue(t, name), 64)).To(BeNumerically(">", 0), name)
		}
		r.cancel()
		Eventually(func() int { return len(r.logs.records(t, "shutting down")) }).Should(Equal(1))
		_, err = writeLock.ExecContext(context.Background(), `ROLLBACK`)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.stop(t)).To(Succeed())
		st, err := store.Open(cfg.DataDir, cfg.MaxReadConnections, slog.New(slog.DiscardHandler))
		Expect(err).NotTo(HaveOccurred())
		defer func() { Expect(st.Close()).To(Succeed()) }()
		for _, h := range hosts {
			_, found, err := st.Host(context.Background(), h)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue(), "%s after shutdown", h)
		}
	})

	// The handshake refuses a revoked client, but one already connected is
	// only cut off by the check that follows each CRL refresh.
	It("closes the open connection of a client revoked while it runs", func() {
		t := GinkgoTB()
		p := newPKI(t)
		cfg, warnings := p.loadConfig(t, "crl_refresh_interval: 100ms")
		r := start(t, p, cfg, warnings)
		// keepAlive returns a client and the number of connections it has made.
		keepAlive := func(leaf testpki.Leaf) (*http.Client, *atomic.Int32) {
			c, dials := r.client(leaf), &atomic.Int32{}
			c.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				dials.Add(1)
				return (&net.Dialer{}).DialContext(ctx, network, addr)
			}
			return c, dials
		}
		victim, victimDials := keepAlive(p.compiler)
		bystander, bystanderDials := keepAlive(p.reader)
		for range 2 {
			code, body := fetch(t, victim, r.api+"/pdb/query/v4/nodes/a.example.com/facts")
			Expect(code).To(Equal(http.StatusNotFound), body)
			code, body = fetch(t, bystander, r.api+"/v1/hosts")
			Expect(code).To(Equal(http.StatusOK), body)
		}
		Expect(victimDials.Load()).To(BeEquivalentTo(1), "connections before the revocation")

		now := time.Now()
		testpki.WriteFile(t, p.dir, "crl.pem", p.ca.CRL(t, now, now.Add(time.Hour), p.compiler.Cert))
		// Requests keep both connections from idling out, so only the
		// revocation can end the victim's; its next one is refused a handshake.
		Eventually(func() error {
			code, body := fetch(t, bystander, r.api+"/v1/hosts")
			Expect(code).To(Equal(http.StatusOK), body)
			resp, err := victim.Get(r.api + "/pdb/query/v4/nodes/a.example.com/facts")
			if err != nil {
				return err
			}
			_, err = io.Copy(io.Discard, resp.Body)
			return errors.Join(err, resp.Body.Close())
		}).WithPolling(50*time.Millisecond).Should(HaveOccurred(), "revoked client still served on its open connection")
		closed := r.logs.records(t, "closing live connection after CRL refresh")
		Expect(closed).To(HaveLen(1))
		Expect(closed[0]).To(HaveKeyWithValue("certname", compilerName))
		Expect(bystanderDials.Load()).To(BeEquivalentTo(1), "the unrevoked client's connection was closed")
		Expect(r.stop(t)).To(Succeed())
	})

	It("reports when the certificate it serves expires", func() {
		t := GinkgoTB()
		p := newPKI(t)
		cfg, warnings := p.loadConfig(t)
		r := start(t, p, cfg, warnings)
		conn, err := tls.Dial("tcp", strings.TrimPrefix(r.api, "https://"), r.client(p.compiler).Transport.(*http.Transport).TLSClientConfig)
		Expect(err).NotTo(HaveOccurred())
		served := conn.ConnectionState().PeerCertificates[0].NotAfter
		Expect(conn.Close()).To(Succeed())

		Expect(strconv.ParseFloat(r.metricValue(t, "vx_muro_server_certificate_expiry_timestamp_seconds"), 64)).To(BeEquivalentTo(served.Unix()))
		recs := r.logs.records(t, "tls")
		Expect(recs).To(HaveLen(1))
		Expect(recs[0]).To(HaveKeyWithValue("certificate_expires", served.UTC().Format(time.RFC3339)))
	})

	It("applies memory_limit at start", func() {
		t := GinkgoTB()
		before := debug.SetMemoryLimit(-1)
		DeferCleanup(func() { debug.SetMemoryLimit(before) })
		p := newPKI(t)
		cfg, warnings := p.loadConfig(t, "memory_limit: 3221225472")
		start(t, p, cfg, warnings)
		Expect(debug.SetMemoryLimit(-1)).To(Equal(int64(3 << 30)))
	})

	// command_ack committed never creates the command spool; queued creates
	// it where command_spool_path says.
	It("creates the command spool only under queued", func() {
		t := GinkgoTB()
		p := newPKI(t)
		cfg, warnings := p.loadConfig(t)
		r := start(t, p, cfg, warnings)
		r.mustSend(t, r.client(p.compiler), "replace_catalog", "9", "a.example.com", catalogBody("a.example.com", 0, sshkey("a.example.com")))
		Expect(r.stop(t)).To(Succeed())
		_, err := os.Stat(cfg.CommandSpoolPath)
		Expect(os.IsNotExist(err)).To(BeTrue(), "spool %s under committed: %v, want it absent", cfg.CommandSpoolPath, err)
		spool := filepath.Join(t.TempDir(), "elsewhere", "q.spool")
		cfg, warnings = p.loadConfig(t, "command_ack: queued", "command_spool_path: "+spool)
		r = start(t, p, cfg, warnings)
		Expect(r.stop(t)).To(Succeed())
		_, err = os.Stat(spool)
		Expect(err).NotTo(HaveOccurred(), "spool under queued")
	})

	// A second server on a data directory a running one holds fails at
	// startup, naming the lock, and the first keeps serving.
	It("refuses a second server on the same data dir", func() {
		t := GinkgoTB()
		p := newPKI(t)
		cfg, warnings := p.loadConfig(t)
		r := start(t, p, cfg, warnings)

		err := run(context.Background(), cfg, warnings, slog.New(slog.DiscardHandler), testBuild, nil)
		Expect(err).To(HaveOccurred(), "second run on the same data dir")
		Expect(err.Error()).To(ContainSubstring(filepath.Join(cfg.DataDir, "vx-muro.lock")))
		Expect(err.Error()).To(ContainSubstring("another vx-muro process"))
		r.mustSend(t, r.client(p.compiler), "replace_catalog", "9", "a.example.com", catalogBody("a.example.com", 0, sshkey("a.example.com")))
	})

	// Under command_ack queued a listener that cannot bind stops the start
	// before the queue replays the spool against a store about to close: the
	// spool is free for the next start.
	It("leaves no queue running after a listen failure", func() {
		t := GinkgoTB()
		busy, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(busy.Close()).To(Succeed()) })
		p := newPKI(t)
		cfg, warnings := p.loadConfig(t, "command_ack: queued")
		cfg.MetricsListen = busy.Addr().String()
		err = run(context.Background(), cfg, warnings, slog.New(slog.DiscardHandler), testBuild, nil)
		Expect(err).To(MatchError(ContainSubstring("metrics_listen")))
		spool, err := store.OpenSpool(cfg.CommandSpoolPath, slog.New(slog.DiscardHandler))
		Expect(err).NotTo(HaveOccurred(), "spool after the failed start, want it free")
		Expect(spool.Close()).To(Succeed())
	})
})

// Open does not read the export index's pages, so damage there is met by the
// load that follows it, which must give the same advice.
var _ = Describe("a startup that fails loading the export index", func() {
	// startupError is what run returns on cfg; a startup that succeeds is
	// cancelled at once.
	startupError := func(ctx context.Context, cfg config.Config, warnings []string) string {
		GinkgoHelper()
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		err := run(ctx, cfg, warnings, slog.New(slog.DiscardHandler), testBuild, func(_, _ net.Addr) { cancel() })
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(HavePrefix("load export index: "))
		return err.Error()
	}

	It("says what to delete when SQLite finds the file damaged", func() {
		t := GinkgoTB()
		cfg, warnings := newPKI(t).loadConfig(t)
		db := damageRoot(cfg.DataDir, "bodies_exported")

		msg := startupError(context.Background(), cfg, warnings)
		Expect(msg).To(ContainSubstring("malformed"), "the SQLite cause is lost")
		Expect(msg).To(ContainSubstring("delete " + db + ", " + db + "-wal and " + db + "-shm (not the spool)"))
		Expect(msg).NotTo(ContainSubstring("\n"))
	})

	It("does not advise deleting a store after any other error", func() {
		t := GinkgoTB()
		cfg, warnings := newPKI(t).loadConfig(t)
		// Open takes no context, so the load is the first to see it ended.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		msg := startupError(ctx, cfg, warnings)
		Expect(msg).To(ContainSubstring(context.Canceled.Error()))
		Expect(msg).NotTo(ContainSubstring("delete"))
	})
})

// Scrapes refresh the store gauges (SQLite reads on an unauthenticated
// listener) at most once per gaugeRefreshEvery, however often they come.
// The rows share one limiter and depend on their order.
var _ = Describe("refreshLimiter", Ordered, func() {
	var r *refreshLimiter
	t0 := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	BeforeAll(func() { r = &refreshLimiter{} })

	DescribeTable("due",
		func(at time.Duration, want bool) {
			Expect(r.due(t0.Add(at))).To(Equal(want))
		},
		Entry("first scrape", time.Duration(0), true),
		Entry("1ms later", time.Millisecond, false),
		Entry("just inside the interval", gaugeRefreshEvery-time.Millisecond, false),
		Entry("at the interval", gaugeRefreshEvery, true),
		Entry("1ms after a refresh", gaugeRefreshEvery+time.Millisecond, false),
		Entry("long after", 10*gaugeRefreshEvery, true),
	)
})

const sigtermChildEnv = "VX_MURO_SIGTERM_CHILD"

// TestSIGTERMShutdownChild is the child half of the "shuts down cleanly on
// SIGTERM" spec; it does nothing unless the spec started it.
func TestSIGTERMShutdownChild(t *testing.T) {
	if os.Getenv(sigtermChildEnv) == "" {
		t.Skip("runs only as a child of the SIGTERM spec")
	}
	g := NewWithT(t)
	p := newPKI(t)
	cfg, warnings := p.loadConfig(t)
	r := start(t, p, cfg, warnings)
	r.mustSend(t, r.client(p.compiler), "replace_catalog", "9", "a.example.com", catalogBody("a.example.com", 0, sshkey("a.example.com")))

	g.Expect(syscall.Kill(os.Getpid(), syscall.SIGTERM)).To(Succeed())
	select {
	case err := <-r.done:
		r.done <- err
		g.Expect(err).NotTo(HaveOccurred(), "run after SIGTERM")
	case <-time.After(testenv.Patience):
		t.Fatal("run did not return after SIGTERM")
	}
	for _, addr := range []string{strings.TrimPrefix(r.api, "https://"), strings.TrimPrefix(r.metrics, "http://")} {
		if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
			g.Expect(c.Close()).To(Succeed())
			t.Errorf("%s still accepts connections", addr)
		}
	}
	// The store was closed with the catalog committed.
	st, err := store.Open(cfg.DataDir, cfg.MaxReadConnections, slog.New(slog.DiscardHandler))
	g.Expect(err).NotTo(HaveOccurred())
	defer func() { g.Expect(st.Close()).To(Succeed()) }()
	_, found, err := st.Host(context.Background(), "a.example.com")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(found).To(BeTrue(), "host after restart")
}
