package tlsauth

import (
	"bufio"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/fips140"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/metrics"
	"github.com/voxpupuli/vx-muro/internal/testenv"
	"github.com/voxpupuli/vx-muro/internal/testpki"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

const (
	compilerName = "compiler.example.com"
	readerName   = "reader.example.com"
)

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

// env is a running vx-muro-like mTLS server: root CA, server certificate,
// CRL file and an identity map with one compiler and one reader.
type env struct {
	ca       *testpki.CA
	dir      string
	crlPath  string
	crl      *CRLStore
	m        *metrics.Metrics
	reg      *prometheus.Registry
	tracker  *ConnTracker
	srvLog   *gbytes.Buffer
	srv      *httptest.Server
	compiler testpki.Leaf
	reader   testpki.Leaf
}

// newEnv starts the server with vx-muro's default TLS version and groups,
// changed by each of tune. crlPEM is written as the CRL file; nil means no
// CRL file exists, so no CRL ever loads.
func newEnv(ca *testpki.CA, bundle []byte, crlPEM []byte, tune ...func(*config.Config)) *env {
	return newEnvLeaves(ca, nil, bundle, crlPEM, tune...)
}

// newEnvLeaves is newEnv with the server, compiler and reader certificates
// built with leafOpts.
func newEnvLeaves(ca *testpki.CA, leafOpts []testpki.Option, bundle []byte, crlPEM []byte, tune ...func(*config.Config)) *env {
	t := GinkgoTB()
	e := &env{ca: ca, dir: t.TempDir(), reg: prometheus.NewRegistry()}
	e.m = metrics.New(e.reg)
	server := ca.Leaf(t, "vx-muro.example.com", leafOpts...)
	e.compiler = ca.Leaf(t, compilerName, leafOpts...)
	e.reader = ca.Leaf(t, readerName, leafOpts...)
	e.crlPath = e.dir + "/crl.pem"
	if crlPEM != nil {
		testpki.WriteFile(t, e.dir, "crl.pem", crlPEM)
	}
	cfg := config.Config{
		Cert:          testpki.WriteFile(t, e.dir, "cert.pem", server.CertPEM),
		Key:           testpki.WriteFile(t, e.dir, "key.pem", server.KeyPEM),
		TrustBundle:   testpki.WriteFile(t, e.dir, "ca.pem", bundle),
		CRLSource:     e.crlPath,
		TLSMinVersion: tls.VersionTLS13,
		TLSGroups:     config.DefaultTLSGroups(),
		IdentityMap:   map[string]config.Role{compilerName: config.RoleCompiler, readerName: config.RoleReader},
	}
	for _, f := range tune {
		f(&cfg)
	}
	trust, err := LoadTrustBundle(cfg.TrustBundle)
	Expect(err).NotTo(HaveOccurred())
	e.crl, err = NewCRLStore(cfg.CRLSource, time.Hour, "", trust, cfg.TLSGroups, cfg.TLSMinVersion, e.m, discard)
	Expect(err).NotTo(HaveOccurred())
	if crlPEM != nil {
		Expect(e.crl.Refresh(context.Background())).To(Succeed())
	}
	tc, err := ServerConfig(cfg, e.crl, e.m)
	Expect(err).NotTo(HaveOccurred())
	mux := http.NewServeMux()
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") })
	mux.Handle("/pdb/", RequireRole(config.RoleCompiler, cfg.IdentityMap, e.m, discard, ok))
	mux.Handle("/v1/", RequireRole(config.RoleReader, cfg.IdentityMap, e.m, discard, ok))
	e.tracker = NewConnTracker(discard)
	e.srv = httptest.NewUnstartedServer(mux)
	e.srv.TLS = tc
	e.srv.Config.ConnState = e.tracker.ConnState
	// The server logs why it refused a handshake; the client gets only an alert.
	e.srvLog = gbytes.NewBuffer()
	e.srv.Config.ErrorLog = log.New(e.srvLog, "", 0)
	e.srv.StartTLS()
	DeferCleanup(e.srv.Close)
	return e
}

// newTunedEnv is newRootEnv with a server configuration changed by tune.
func newTunedEnv(tune func(*config.Config)) *env {
	ca := testpki.NewCA(GinkgoTB(), "Puppet CA: test")
	now := time.Now()
	return newEnv(ca, ca.CertPEM(), ca.CRL(GinkgoTB(), now.Add(-time.Minute), now.Add(time.Hour)), tune)
}

func newRootEnv(revoked ...*x509.Certificate) *env {
	ca := testpki.NewCA(GinkgoTB(), "Puppet CA: test")
	now := time.Now()
	return newEnv(ca, ca.CertPEM(), ca.CRL(GinkgoTB(), now.Add(-time.Minute), now.Add(time.Hour), revoked...))
}

func (e *env) clientTLS(leaf testpki.Leaf) *tls.Config {
	pool := x509.NewCertPool()
	pool.AddCert(e.ca.Cert)
	return &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{leaf.TLS}}
}

// get sends one request on a fresh connection.
func (e *env) get(leaf testpki.Leaf, path string) (*http.Response, string, error) {
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: e.clientTLS(leaf), DisableKeepAlives: true}}
	resp, err := c.Get(e.srv.URL + path)
	if err != nil {
		return nil, "", err
	}
	defer func() {
		Expect(resp.Body.Close()).To(Succeed())
	}()
	b, err := io.ReadAll(resp.Body)
	return resp, string(b), err
}

// wantRefused requires the server to refuse leaf's connection and to log a
// reason matching the regexp reason.
func (e *env) wantRefused(leaf testpki.Leaf, reason string) {
	resp, _, err := e.get(leaf, "/pdb/cmd/v1")
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	Expect(err).To(HaveOccurred(), "%s: handshake succeeded with status %d", leaf.Cert.Subject.CommonName, status)
	Eventually(e.srvLog).Should(gbytes.Say(reason))
}

// revokedCert matches the server's reason for refusing a chain in which the
// certificate named cn is revoked.
func revokedCert(cn string) string {
	return `certificate "` + regexp.QuoteMeta(cn) + `" \(serial \d+\) is revoked`
}

func (e *env) wantOK(leaf testpki.Leaf, path string) {
	resp, body, err := e.get(leaf, path)
	Expect(err).NotTo(HaveOccurred(), "%s %s", leaf.Cert.Subject.CommonName, path)
	Expect(resp.StatusCode).To(Equal(200), "%s %s: body %q", leaf.Cert.Subject.CommonName, path, body)
	Expect(body).To(Equal("ok"), "%s %s", leaf.Cert.Subject.CommonName, path)
}

func check403(e *env, leaf testpki.Leaf, path, wantBody string) {
	resp, body, err := e.get(leaf, path)
	Expect(err).NotTo(HaveOccurred())
	Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
	Expect(resp.Header.Get("Content-Type")).To(Equal("application/json"))
	Expect(body).To(Equal(wantBody + "\n"))
}

// rawConn is a keep-alive HTTP/1.1 client connection the test controls.
type rawConn struct {
	c  *tls.Conn
	br *bufio.Reader
}

func (e *env) dial(leaf testpki.Leaf) *rawConn {
	c, err := tls.Dial("tcp", e.srv.Listener.Addr().String(), e.clientTLS(leaf))
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = c.Close() })
	return &rawConn{c: c, br: bufio.NewReader(c)}
}

func (rc *rawConn) get(path string) error {
	Expect(rc.c.SetDeadline(time.Now().Add(testenv.Patience))).To(Succeed())
	if _, err := io.WriteString(rc.c, "GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		return err
	}
	resp, err := http.ReadResponse(rc.br, nil)
	if err != nil {
		return err
	}
	defer func() {
		Expect(resp.Body.Close()).To(Succeed())
	}()
	_, err = io.Copy(io.Discard, resp.Body)
	if err == nil {
		Expect(resp.StatusCode).To(Equal(200))
	}
	return err
}

func (e *env) revokeAndRevalidate(revoked ...*x509.Certificate) {
	t := GinkgoTB()
	now := time.Now()
	testpki.WriteFile(t, e.dir, "crl.pem", e.ca.CRL(t, now, now.Add(time.Hour), revoked...))
	Expect(e.crl.Refresh(context.Background())).To(Succeed())
	e.tracker.Revalidate(e.crl)
}

// handshake completes a TLS handshake as the reader with the client
// configuration changed by tune, sends one request so a refusal of the
// client certificate surfaces under TLS 1.3, and returns the state.
func (e *env) handshake(tune func(*tls.Config)) (tls.ConnectionState, error) {
	cc := e.clientTLS(e.reader)
	tune(cc)
	c, err := tls.Dial("tcp", e.srv.Listener.Addr().String(), cc)
	if err != nil {
		return tls.ConnectionState{}, err
	}
	defer func() { _ = c.Close() }() // the handshake and request already passed or failed above
	rc := &rawConn{c: c, br: bufio.NewReader(c)}
	if err := rc.get("/v1/x"); err != nil {
		return tls.ConnectionState{}, err
	}
	return c.ConnectionState(), nil
}

func (e *env) wantNegotiated(tune func(*tls.Config), version uint16, group tls.CurveID) {
	cs, err := e.handshake(tune)
	Expect(err).NotTo(HaveOccurred(), "handshake")
	Expect(tls.VersionName(cs.Version)).To(Equal(tls.VersionName(version)), "negotiated version")
	Expect(config.TLSGroupName(cs.CurveID)).To(Equal(config.TLSGroupName(group)), "negotiated group")
}

func goDefaults(*tls.Config) {}

func clientGroups(groups ...tls.CurveID) func(*tls.Config) {
	return func(c *tls.Config) { c.CurvePreferences = groups }
}

// handshakes returns the count of vx_muro_tls_handshakes_total{version,group}.
func (e *env) handshakes(version, group string) float64 {
	return testutil.ToFloat64(e.m.TLSHandshakes.WithLabelValues(version, group))
}

// skipV1Module skips a spec that needs ML-DSA, which FIPS module v1.0.0 lacks.
func skipV1Module() {
	if fips140.Version() == "v1.0.0" {
		Skip("ML-DSA is not in FIPS module v1.0.0")
	}
}

// newMLDSAEnv starts a server whose CA is ML-DSA-65 and whose leaves are
// ML-DSA-65 when mldsaLeaves is set, ECDSA otherwise. With revoke non-nil the
// CA then signs a CRL revoking the certificates revoke picks from the env.
func newMLDSAEnv(mldsaLeaves bool, revoke func(*env) []*x509.Certificate) *env {
	t := GinkgoTB()
	skipV1Module()
	ca := testpki.NewCA(t, "Puppet CA: test", testpki.MLDSA65())
	var leafOpts []testpki.Option
	if mldsaLeaves {
		leafOpts = []testpki.Option{testpki.MLDSA65()}
	}
	now := time.Now()
	e := newEnvLeaves(ca, leafOpts, ca.CertPEM(), ca.CRL(t, now.Add(-time.Minute), now.Add(time.Hour)))
	if revoke != nil {
		testpki.WriteFile(t, e.dir, "crl.pem", ca.CRL(t, now, now.Add(time.Hour), revoke(e)...))
		Expect(e.crl.Refresh(context.Background())).To(Succeed())
	}
	return e
}

func readCert(path string) *x509.Certificate {
	data, err := os.ReadFile(path)
	Expect(err).NotTo(HaveOccurred())
	block, _ := pem.Decode(data)
	Expect(block).NotTo(BeNil(), "%s: no PEM block", path)
	c, err := x509.ParseCertificate(block.Bytes)
	Expect(err).NotTo(HaveOccurred())
	return c
}

// writeCert writes a CA certificate named cn for pub to dir/cn.pem and
// returns its path. ca signs it; nil means pub's own key, which must then be
// a crypto.Signer passed as pub.
func writeCert(dir, cn string, pub crypto.PublicKey, ca *testpki.CA) string {
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		DNSNames:              []string{"localhost"},
	}
	parent, signer := tmpl, crypto.Signer(nil)
	if ca != nil {
		parent, signer = ca.Cert, ca.Key
	} else {
		signer = pub.(crypto.Signer)
		pub = signer.Public()
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, signer)
	Expect(err).NotTo(HaveOccurred())
	return testpki.WriteFile(GinkgoTB(), dir, cn+".pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// writeKey writes key as PKCS#8 PEM to dir/name and returns its path.
func writeKey(dir, name string, key crypto.Signer) string {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	Expect(err).NotTo(HaveOccurred())
	return testpki.WriteFile(GinkgoTB(), dir, name, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// fakeRSA1024 returns an RSA public key with a random odd 1024-bit modulus.
// FIPS mode cannot generate an RSA-1024 key, but a certificate carrying this
// one, signed by an approved CA, is enough: ServerConfig and LoadTrustBundle
// refuse it before any private key is read.
func fakeRSA1024() *rsa.PublicKey {
	b := make([]byte, 128)
	_, err := rand.Read(b)
	Expect(err).NotTo(HaveOccurred())
	b[0] |= 0x80
	b[len(b)-1] |= 1
	return &rsa.PublicKey{N: new(big.Int).SetBytes(b), E: 65537}
}

// godebugChild marks the re-executed test binary of the
// godebugSpec spec.
const godebugChild = "VX_MURO_TEST_GODEBUG_CHILD"

// godebugSpec is the spec text the re-executed child focuses on.
const godebugSpec = "explicit groups ignore GODEBUG"

var _ = Describe("tlsauth handshake", func() {
	It("allowed certs accepted", func() {
		e := newRootEnv()
		e.wantOK(e.compiler, "/pdb/cmd/v1")
		e.wantOK(e.reader, "/v1/hosts")
	})

	It("unknown cert refused", func() {
		e := newRootEnv()
		e.wantRefused(e.ca.Leaf(GinkgoTB(), "stranger.example.com"), `certificate "stranger.example.com" is not in identity_map`)
	})

	// A Puppet agent's certificate is valid under the CA but not in the map.
	// Certname matching is exact, not by case or prefix.
	DescribeTable("agent cert refused",
		func(certname string) {
			e := newRootEnv()
			e.wantRefused(e.ca.Leaf(GinkgoTB(), certname), `certificate "`+regexp.QuoteMeta(certname)+`" is not in identity_map`)
		},
		Entry("unmapped agent", "agent01.example.com"),
		Entry("upper-case compiler name", strings.ToUpper(compilerName)),
		Entry("compiler name with a suffix", compilerName+".evil"),
	)

	It("other CA refused", func() {
		e := newRootEnv()
		other := testpki.NewCA(GinkgoTB(), "Puppet CA: test")
		e.wantRefused(other.Leaf(GinkgoTB(), compilerName), `certificate signed by unknown authority`)
	})

	// config refuses an empty identity_map name; the handshake refuses a
	// certificate without a CN even if a map holds one.
	It("cert without a CN refused", func() {
		e := newTunedEnv(func(c *config.Config) { c.IdentityMap[""] = config.RoleReader })
		e.wantOK(e.reader, "/v1/x")
		nameless := e.ca.Leaf(GinkgoTB(), "")
		Expect(nameless.Cert.Subject.CommonName).To(BeEmpty(), "control: the certificate has a CN")
		e.wantRefused(nameless, `client certificate has no CN`)
	})

	It("no client cert refused", func() {
		e := newRootEnv()
		c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: e.clientTLS(e.compiler).RootCAs}}}
		_, err := c.Get(e.srv.URL + "/pdb/cmd/v1")
		Expect(err).To(HaveOccurred(), "request without a client certificate succeeded")
		Eventually(e.srvLog).Should(gbytes.Say(`client didn't provide a certificate`))
	})

	It("revoked refused", func() {
		t := GinkgoTB()
		ca := testpki.NewCA(t, "Puppet CA: test")
		now := time.Now()
		e := newEnv(ca, ca.CertPEM(), ca.CRL(t, now.Add(-time.Minute), now.Add(time.Hour)))
		e.wantOK(e.compiler, "/pdb/cmd/v1")
		testpki.WriteFile(t, e.dir, "crl.pem", ca.CRL(t, now, now.Add(time.Hour), e.compiler.Cert))
		Expect(e.crl.Refresh(context.Background())).To(Succeed())
		e.wantRefused(e.compiler, revokedCert(compilerName))
		e.wantOK(e.reader, "/v1/hosts")
	})

	It("no CRL fails closed", func() {
		ca := testpki.NewCA(GinkgoTB(), "Puppet CA: test")
		e := newEnv(ca, ca.CertPEM(), nil)
		Expect(e.crl.Refresh(context.Background())).NotTo(Succeed(), "refresh of a missing CRL file succeeded")
		_, err := e.crl.Revoked(e.compiler.Cert, ca.Cert)
		Expect(err).To(HaveOccurred(), "Revoked answered with no CRL loaded")
		e.wantRefused(e.compiler, `no CRL has been loaded`)
		e.wantRefused(e.reader, `no CRL has been loaded`)
	})

	It("stale CRL still enforced", func() {
		t := GinkgoTB()
		ca := testpki.NewCA(t, "Puppet CA: test")
		now := time.Now()
		revoked := ca.Leaf(t, "revoked.example.com")
		e := newEnv(ca, ca.CertPEM(), ca.CRL(t, now.Add(-2*time.Hour), now.Add(-time.Hour), revoked.Cert))
		Expect(testutil.ToFloat64(e.m.CRLStale)).To(Equal(1.0), "crl stale gauge")
		Expect(testutil.ToFloat64(e.m.CRLAge)).To(BeNumerically("~", 7200, 100), "crl age gauge, about 7200")
		r, err := e.crl.Revoked(revoked.Cert, ca.Cert)
		Expect(err).NotTo(HaveOccurred(), "stale CRL not enforced")
		Expect(r).To(BeTrue(), "stale CRL not enforced")
		e.wantOK(e.compiler, "/pdb/cmd/v1")
	})

	It("fresh CRL not stale", func() {
		e := newRootEnv()
		Expect(testutil.ToFloat64(e.m.CRLStale)).To(Equal(0.0), "crl stale gauge")
	})

	It("reader on /pdb gets 403", func() {
		e := newRootEnv()
		check403(e, e.reader, "/pdb/query/v4", `{"error":"certificate reader.example.com is not allowed to use /pdb"}`)
	})

	It("compiler on /v1 gets 403", func() {
		e := newRootEnv()
		check403(e, e.compiler, "/v1/hosts", `{"error":"certificate compiler.example.com is not allowed to use /v1"}`)
	})

	It("RoleOf", func() {
		t := GinkgoTB()
		idmap := map[string]config.Role{compilerName: config.RoleCompiler}
		ca := testpki.NewCA(t, "ca")
		r := httptest.NewRequest("GET", "/pdb/x", nil)
		_, _, ok := RoleOf(r, idmap)
		Expect(ok).To(BeFalse(), "request without TLS has a role")
		r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{ca.Leaf(t, compilerName).Cert}}
		role, name, ok := RoleOf(r, idmap)
		Expect(ok).To(BeTrue())
		Expect(role).To(Equal(config.RoleCompiler))
		Expect(name).To(Equal(compilerName))
		r.TLS.PeerCertificates = []*x509.Certificate{ca.Leaf(t, "x").Cert}
		_, name, ok = RoleOf(r, idmap)
		Expect(ok).To(BeFalse(), "unmapped certname has a role")
		Expect(name).To(Equal("x"))
		rec := httptest.NewRecorder()
		m := metrics.New(prometheus.NewRegistry())
		RequireRole(config.RoleCompiler, idmap, m, discard, http.NotFoundHandler()).ServeHTTP(rec, httptest.NewRequest("GET", "/pdb/x", nil))
		Expect(rec.Code).To(Equal(http.StatusForbidden), "no certificate")
	})

	It("RequireRole clips the certname it logs and counts by role alone", func() {
		t := GinkgoTB()
		ca := testpki.NewCA(t, "ca")
		m := metrics.New(prometheus.NewRegistry())
		logs := gbytes.NewBuffer()
		served := 0
		h := RequireRole(config.RoleReader, map[string]config.Role{readerName: config.RoleReader}, m, slog.New(slog.NewTextHandler(logs, nil)),
			http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served++ }))
		long := strings.Repeat("n", 100_000)
		for _, name := range []string{"x", long, readerName} {
			r := httptest.NewRequest("GET", "/v1/hosts", nil)
			r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{ca.Leaf(t, name).Cert}}
			h.ServeHTTP(httptest.NewRecorder(), r)
		}
		Expect(served).To(Equal(1), "requests let through")
		Expect(strings.Count(string(logs.Contents()), "level=WARN")).To(Equal(2), "records: one for each refusal")
		Expect(string(logs.Contents())).To(ContainSubstring(wire.Clip(long)))
		Expect(string(logs.Contents())).NotTo(ContainSubstring(long))
		Expect(testutil.CollectAndCount(m.RoleRefusals)).To(Equal(2), "series: one for each role")
		Expect(testutil.ToFloat64(m.RoleRefusals.WithLabelValues("reader"))).To(Equal(2.0))
		Expect(testutil.ToFloat64(m.RoleRefusals.WithLabelValues("compiler"))).To(BeZero())
	})

	It("live connection of a revoked cert is closed", func() {
		e := newRootEnv()
		victim, bystander := e.dial(e.compiler), e.dial(e.reader)
		Expect(victim.get("/pdb/cmd/v1")).To(Succeed())
		Expect(bystander.get("/v1/hosts")).To(Succeed())
		e.revokeAndRevalidate(e.compiler.Cert)
		Expect(victim.get("/pdb/cmd/v1")).NotTo(Succeed(), "request on a revoked live connection succeeded")
		Expect(bystander.get("/v1/hosts")).To(Succeed(), "unrevoked live connection broken")
	})

	It("handshaken idle connection of a revoked cert is closed", func() {
		e := newRootEnv()
		// Handshake done, no request sent yet: the server has not seen the
		// connection go active.
		victim := e.dial(e.compiler)
		e.revokeAndRevalidate(e.compiler.Cert)
		Expect(victim.get("/pdb/cmd/v1")).NotTo(Succeed(), "request on a revoked connection succeeded")
	})

	It("resumed session of a since-revoked cert is refused", func() {
		e := newRootEnv()
		cache := tls.NewLRUClientSessionCache(4)
		withCache := func(c *tls.Config) { c.ClientSessionCache = cache }
		for i := range 2 {
			cs, err := e.handshake(withCache)
			Expect(err).NotTo(HaveOccurred())
			Expect(cs.DidResume).To(Equal(i == 1), "control: handshake %d: DidResume", i)
		}
		e.revokeAndRevalidate(e.reader.Cert)
		_, err := e.handshake(withCache)
		Expect(err).To(HaveOccurred(), "resumed session of a revoked certificate accepted")
		Eventually(e.srvLog).Should(gbytes.Say(`certificate "%s" \(serial %d\) is revoked`, readerName, e.reader.Cert.SerialNumber))
	})

	It("LoadTrustBundle", func() {
		t := GinkgoTB()
		dir := t.TempDir()
		_, err := LoadTrustBundle(dir + "/absent.pem")
		Expect(err).To(HaveOccurred(), "missing bundle loaded")
		_, err = LoadTrustBundle(testpki.WriteFile(t, dir, "empty.pem", []byte("junk")))
		Expect(err).To(HaveOccurred(), "bundle without certificates loaded")
		ca := testpki.NewCA(t, "ca")
		inter := ca.Intermediate(t, "inter")
		certs, err := LoadTrustBundle(testpki.WriteFile(t, dir, "ca.pem", append(ca.CertPEM(), inter.CertPEM()...)))
		Expect(err).NotTo(HaveOccurred())
		Expect(certs).To(HaveLen(2))
	})

	It("ServerConfig errors", func() {
		t := GinkgoTB()
		dir := t.TempDir()
		ca := testpki.NewCA(t, "ca")
		leaf := ca.Leaf(t, "server")
		good := config.Config{
			Cert: testpki.WriteFile(t, dir, "c.pem", leaf.CertPEM),
			Key:  testpki.WriteFile(t, dir, "k.pem", leaf.KeyPEM),
		}
		crl := newStore(dir+"/crl.pem", ca.Cert)
		m := metrics.New(prometheus.NewRegistry())
		tc, err := ServerConfig(good, crl, m)
		Expect(err).NotTo(HaveOccurred())
		want := x509.NewCertPool()
		want.AddCert(ca.Cert)
		Expect(tc.ClientCAs.Equal(want)).To(BeTrue(), "ClientCAs is not the CRL store's trust bundle")
		bad := good
		bad.Key = dir + "/absent.pem"
		_, err = ServerConfig(bad, crl, m)
		Expect(err).To(HaveOccurred(), "missing key accepted")
		tc, err = ServerConfig(good, nil, m)
		Expect(err).To(HaveOccurred(), "nil CRL store: want an error")
		Expect(tc).To(BeNil(), "nil CRL store: want no config")
	})

	// With two trusted same-subject CAs, a client is checked against the CRL
	// of the CA that verified its chain.
	It("same subject different key handshake", func() {
		t := GinkgoTB()
		ca1 := testpki.NewCA(t, "Puppet CA: test")
		ca2 := testpki.NewCA(t, "Puppet CA: test")
		compiler2 := ca2.Leaf(t, compilerName)
		reader2 := ca2.Leaf(t, readerName)
		now := time.Now()
		// ca2's CRL revokes reader2; ca1's lists compiler2's serial and has the
		// higher CRL number, so a store keyed by subject alone would keep it.
		crl2 := ca2.CRL(t, now, now.Add(time.Hour), reader2.Cert)
		crls := append(ca1.CRL(t, now, now.Add(time.Hour), &x509.Certificate{SerialNumber: compiler2.Cert.SerialNumber}), crl2...)
		e := newEnv(ca1, append(ca1.CertPEM(), ca2.CertPEM()...), crls)
		e.wantOK(compiler2, "/pdb/cmd/v1")
		e.wantOK(e.compiler, "/pdb/cmd/v1")
		e.wantRefused(reader2, revokedCert(readerName))
	})

	// With root and intermediate both in the trust bundle, Go ends the
	// verified chain at the intermediate, which is not self-signed. It is
	// still checked against the root's CRL, found in the trust bundle.
	It("intermediate CA handshake", func() {
		t := GinkgoTB()
		root := testpki.NewCA(t, "Puppet Root CA: test")
		inter := root.Intermediate(t, "Puppet CA: test")
		now := time.Now()
		interCRL := inter.CRL(t, now, now.Add(time.Hour))
		e := newEnv(inter, append(root.CertPEM(), inter.CertPEM()...), append(root.CRL(t, now, now.Add(time.Hour)), interCRL...))
		e.wantOK(e.compiler, "/pdb/cmd/v1")
		// The root revokes the intermediate: every leaf under it is refused.
		testpki.WriteFile(t, e.dir, "crl.pem", append(root.CRL(t, now, now.Add(time.Hour), inter.Cert), interCRL...))
		Expect(e.crl.Refresh(context.Background())).To(Succeed())
		e.wantRefused(e.compiler, revokedCert("Puppet CA: test"))
	})
})

var _ = Describe("tlsauth key exchange", func() {
	It("default is hybrid", func() {
		newRootEnv().wantNegotiated(goDefaults, tls.VersionTLS13, tls.X25519MLKEM768)
	})

	It("client-only SecP256 hybrid", func() {
		newRootEnv().wantNegotiated(clientGroups(tls.SecP256r1MLKEM768), tls.VersionTLS13, tls.SecP256r1MLKEM768)
	})

	It("classical client falls back", func() {
		e := newRootEnv()
		if fips140.Enabled() {
			// FIPS mode refuses X25519. In process this shows the client-side
			// filter; the server's own refusal is tested against OpenSSL in the
			// integration suite.
			_, err := e.handshake(clientGroups(tls.X25519))
			Expect(err).To(HaveOccurred(), "an X25519-only client completed a handshake in FIPS mode")
			return
		}
		e.wantNegotiated(clientGroups(tls.X25519), tls.VersionTLS13, tls.X25519)
	})

	It("TLS 1.2 client", func() {
		tls12 := func(c *tls.Config) { c.MaxVersion = tls.VersionTLS12 }
		_, err := newRootEnv().handshake(tls12)
		Expect(err).To(HaveOccurred(), "a TLS 1.2 client was accepted by the default configuration")
		e := newTunedEnv(func(c *config.Config) { c.TLSMinVersion = tls.VersionTLS12 })
		// Go 1.27.5 prefers P-384 over X25519 and P-256 for classical key exchange (GODEBUG tlsdemote256ecc).
		e.wantNegotiated(tls12, tls.VersionTLS12, tls.CurveP384)
	})

	It("server restricted", func() {
		e := newTunedEnv(func(c *config.Config) { c.TLSGroups = []tls.CurveID{tls.CurveP256} })
		e.wantNegotiated(goDefaults, tls.VersionTLS13, tls.CurveP256)
		_, err := e.handshake(clientGroups(tls.X25519MLKEM768))
		Expect(err).To(HaveOccurred(), "a client with no group in common was accepted")
	})

	// GODEBUG=tlsmlkem=0 removes the hybrids from Go's default groups only;
	// vx-muro's explicit list keeps them. GODEBUG is read at start, so the
	// check runs in a re-executed test binary focused on this spec.
	It(godebugSpec, func() {
		if os.Getenv(godebugChild) != "1" {
			cmd := exec.Command(os.Args[0], "-test.run=^TestTLSAuth$", "-ginkgo.focus="+regexp.QuoteMeta(godebugSpec), "-ginkgo.no-color")
			// Appended to the inherited GODEBUG, so the FIPS leg's fips140=only
			// stays in effect in the child.
			godebug := "tlsmlkem=0"
			if inherited := os.Getenv("GODEBUG"); inherited != "" {
				godebug = inherited + "," + godebug
			}
			cmd.Env = append(os.Environ(), godebugChild+"=1", "GODEBUG="+godebug)
			out, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), "child:\n%s", out)
			Expect(string(out)).To(ContainSubstring("Ran 1 of "), "child ran the focused spec:\n%s", out)
			Expect(string(out)).To(ContainSubstring("SUCCESS!"), "child:\n%s", out)
			return
		}
		offer := clientGroups(tls.X25519MLKEM768, tls.X25519, tls.CurveP256)
		// Control: with Go's default groups the server, under this GODEBUG,
		// does not pick the hybrid the client offers.
		ctl := newTunedEnv(func(c *config.Config) { c.TLSGroups = nil })
		cs, err := ctl.handshake(offer)
		Expect(err).NotTo(HaveOccurred(), "control: GODEBUG=tlsmlkem=0 not in effect")
		Expect(cs.CurveID).NotTo(Equal(tls.X25519MLKEM768), "control: GODEBUG=tlsmlkem=0 not in effect")
		newRootEnv().wantNegotiated(offer, tls.VersionTLS13, tls.X25519MLKEM768)
	})
})

var _ = Describe("tlsauth handshake metric", func() {
	It("counts negotiated version and group", func() {
		tls12Group := "secp384r1" // Go 1.27.5 prefers P-384 for classical key exchange (GODEBUG tlsdemote256ecc)
		e := newTunedEnv(func(c *config.Config) { c.TLSMinVersion = tls.VersionTLS12 })
		_, err := e.handshake(goDefaults)
		Expect(err).NotTo(HaveOccurred())
		Expect(e.handshakes("1.3", "X25519MLKEM768")).To(Equal(1.0), "default client: 1.3/X25519MLKEM768")
		_, err = e.handshake(func(c *tls.Config) { c.MaxVersion = tls.VersionTLS12 })
		Expect(err).NotTo(HaveOccurred())
		Expect(e.handshakes("1.2", tls12Group)).To(Equal(1.0), "TLS 1.2 client: 1.2/%s", tls12Group)

		// A certificate the CA signed but the identity map lacks is refused,
		// and still counted: the metric is negotiation, not authorisation.
		stranger := e.ca.Leaf(GinkgoTB(), "stranger.example.com")
		e.wantRefused(stranger, `certificate "stranger.example.com" is not in identity_map`)
		Expect(e.handshakes("1.3", "X25519MLKEM768")).To(Equal(2.0), "after a refused stranger: 1.3/X25519MLKEM768")

		// A resumed TLS 1.3 session runs VerifyConnection again and counts again.
		cache := tls.NewLRUClientSessionCache(4)
		withCache := func(c *tls.Config) { c.ClientSessionCache = cache }
		for i := range 2 {
			cs, err := e.handshake(withCache)
			Expect(err).NotTo(HaveOccurred())
			Expect(cs.DidResume).To(Equal(i == 1), "handshake %d: DidResume", i)
		}
		Expect(e.handshakes("1.3", "X25519MLKEM768")).To(Equal(4.0), "full plus resumed handshake: 1.3/X25519MLKEM768")
	})

	// Whatever peers connect, the series use only tls_groups names, "none" or
	// "other" as group, and 1.0 to 1.3 as version. "none" (TLS 1.2 RSA key
	// exchange) and "other" cannot be produced here: the server offers only
	// ECDHE suites and the test certificates are ECDSA, so
	// the `TLSGroupName` table in internal/config covers both.
	It("labels stay bounded", func() {
		e := newTunedEnv(func(c *config.Config) { c.TLSMinVersion = tls.VersionTLS12 })
		clients := []func(*tls.Config){
			goDefaults,
			clientGroups(tls.SecP256r1MLKEM768),
			clientGroups(tls.CurveP384),
			func(c *tls.Config) { c.MaxVersion = tls.VersionTLS12 },
		}
		if !fips140.Enabled() { // FIPS mode refuses X25519
			clients = append(clients, clientGroups(tls.X25519))
		}
		for _, tune := range clients {
			_, err := e.handshake(tune)
			Expect(err).NotTo(HaveOccurred())
		}
		groups := []string{"X25519MLKEM768", "SecP256r1MLKEM768", "SecP384r1MLKEM1024", "MLKEM1024",
			"X25519", "secp256r1", "secp384r1", "secp521r1", "none", "other"}
		versions := []string{"1.0", "1.1", "1.2", "1.3"}
		families, err := e.reg.Gather()
		Expect(err).NotTo(HaveOccurred())
		seen := 0
		for _, f := range families {
			if f.GetName() != "vx_muro_tls_handshakes_total" {
				continue
			}
			for _, m := range f.GetMetric() {
				seen++
				for _, l := range m.GetLabel() {
					allowed := map[string][]string{"group": groups, "version": versions}[l.GetName()]
					Expect(slices.Contains(allowed, l.GetValue())).To(BeTrue(), "label %s=%q is outside the bounded set %v", l.GetName(), l.GetValue(), allowed)
				}
			}
		}
		Expect(seen).NotTo(BeZero(), "no vx_muro_tls_handshakes_total series after the matrix")
	})
})

var _ = Describe("tlsauth ML-DSA", func() {
	It("chain accepted", func() {
		e := newMLDSAEnv(true, nil)
		Expect(e.compiler.Cert.PublicKeyAlgorithm).To(Equal(x509.MLDSA), "leaf key algorithm")
		e.wantOK(e.compiler, "/pdb/cmd/v1")
		e.wantNegotiated(goDefaults, tls.VersionTLS13, tls.X25519MLKEM768)
	})

	It("CA over ECDSA leaves", func() {
		e := newMLDSAEnv(false, nil)
		Expect(e.compiler.Cert.SignatureAlgorithm).To(Equal(x509.MLDSA65), "leaf signature algorithm")
		e.wantOK(e.compiler, "/pdb/cmd/v1")
		e.wantNegotiated(goDefaults, tls.VersionTLS13, tls.X25519MLKEM768)
	})

	It("service cert needs TLS 1.3", func() {
		skipV1Module()
		t := GinkgoTB()
		dir := t.TempDir()
		ca := testpki.NewCA(t, "ca", testpki.MLDSA65())
		leaf := ca.Leaf(t, "server", testpki.MLDSA65())
		cfg := config.Config{
			Cert:          testpki.WriteFile(t, dir, "c.pem", leaf.CertPEM),
			Key:           testpki.WriteFile(t, dir, "k.pem", leaf.KeyPEM),
			TLSMinVersion: tls.VersionTLS12,
		}
		crl := newStore(dir+"/crl.pem", ca.Cert)
		m := metrics.New(prometheus.NewRegistry())
		want := "service certificate " + cfg.Cert + " is ML-DSA, which needs tls_min_version 1.3"
		tc, err := ServerConfig(cfg, crl, m)
		Expect(err).To(MatchError(ContainSubstring(want)), "TLS 1.2")
		Expect(tc).To(BeNil(), "TLS 1.2: config returned")
		cfg.TLSMinVersion = tls.VersionTLS13
		_, err = ServerConfig(cfg, crl, m)
		Expect(err).NotTo(HaveOccurred(), "TLS 1.3")
	})

	// FIPS module v1.0.0 cannot parse ML-DSA, so an ML-DSA certificate in the
	// trust bundle or as the service certificate is refused with the path and
	// module named instead of a bare parse error; every other build loads it.
	//
	// testdata/mldsa-ca.pem is a self-signed ML-DSA-65 CA certificate valid for
	// one day, made with the OpenSSL command below. Only parsing is tested, which
	// ignores validity, so it needs no renewal. To regenerate (OpenSSL >= 3.5):
	//
	//	openssl req -x509 -newkey mldsa65 -nodes -keyout /dev/null -days 1 \
	//	    -subj "/CN=Puppet CA: ML-DSA test" -out testdata/mldsa-ca.pem
	const mldsaCA = "testdata/mldsa-ca.pem"
	if fips140.Version() != "v1.0.0" {
		It("is loaded outside FIPS module v1.0.0", func() {
			certs, err := LoadTrustBundle(mldsaCA)
			Expect(err).NotTo(HaveOccurred(), "ML-DSA trust bundle")
			Expect(certs).To(HaveLen(1), "ML-DSA trust bundle")
			Expect(certs[0].PublicKeyAlgorithm).To(Equal(x509.MLDSA))
		})
	} else {
		DescribeTable("is refused on FIPS module v1.0.0",
			func(load func() error) {
				err := load()
				Expect(err).To(HaveOccurred(), "ML-DSA loaded on FIPS module v1.0.0")
				for _, want := range []string{mldsaCA, "FIPS 140-3 Go Cryptographic Module v1.0.0"} {
					Expect(err.Error()).To(ContainSubstring(want))
				}
			},
			Entry("trust bundle", func() error {
				_, err := LoadTrustBundle(mldsaCA)
				return err
			}),
			Entry("service certificate", func() error {
				t := GinkgoTB()
				dir := t.TempDir()
				ca := testpki.NewCA(t, "ca")
				leaf := ca.Leaf(t, "server")
				_, err := ServerConfig(config.Config{Cert: mldsaCA, Key: testpki.WriteFile(t, dir, "k.pem", leaf.KeyPEM), TLSMinVersion: tls.VersionTLS13},
					newStore(dir+"/crl.pem", ca.Cert), metrics.New(prometheus.NewRegistry()))
				return err
			}),
		)
	}

	// ML-DSA is recognised by its SPKI OID, which FIPS module v1.0.0 leaves
	// readable while it cannot parse the key itself.
	Describe("isMLDSAKey", func() {
		It("recognises testdata/mldsa-ca.pem", func() {
			Expect(isMLDSAKey(readCert("testdata/mldsa-ca.pem"))).To(BeTrue())
		})

		DescribeTable("rejects other keys",
			func(cert func() *x509.Certificate) {
				Expect(isMLDSAKey(cert())).To(BeFalse())
			},
			Entry("ECDSA P-256", func() *x509.Certificate {
				return testpki.NewCA(GinkgoTB(), "ca").Cert
			}),
			Entry("RSA-2048", func() *x509.Certificate {
				rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
				Expect(err).NotTo(HaveOccurred())
				ca := testpki.NewCA(GinkgoTB(), "ca")
				return readCert(writeCert(GinkgoTB().TempDir(), "rsa", &rsaKey.PublicKey, ca))
			}),
		)
	})
})

// In FIPS 140-3 mode a service key or trust-bundle certificate key
// crypto/tls would not use is refused at start, naming the file (and, in the
// bundle, the certificate); approved keys load. Outside FIPS mode every key
// loads. All material is made here, in a temporary directory.
var _ = Describe("tlsauth FIPS key checks", Ordered, func() {
	type material struct{ cert, key string }
	var (
		dir  string
		ca   *testpki.CA
		crl  *CRLStore
		m    *metrics.Metrics
		mats map[string]material
	)

	BeforeAll(func() {
		dir = GinkgoT().TempDir()
		ca = testpki.NewCA(GinkgoTB(), "ca")
		selfSigned := func(cn string, key crypto.Signer) material {
			return material{writeCert(dir, cn, key, nil), writeKey(dir, cn+".key", key)}
		}
		var rsa1024 material
		if fips140.Enabled() {
			// The key path is never read: the refusal comes first.
			rsa1024 = material{writeCert(dir, "rsa1024", fakeRSA1024(), ca), writeKey(dir, "ca.key", ca.Key)}
		} else {
			k, err := rsa.GenerateKey(rand.Reader, 1024)
			Expect(err).NotTo(HaveOccurred())
			rsa1024 = selfSigned("rsa1024", k)
		}
		p224, err := ecdsa.GenerateKey(elliptic.P224(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		rsa2048, err := rsa.GenerateKey(rand.Reader, 2048)
		Expect(err).NotTo(HaveOccurred())
		p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		mats = map[string]material{
			"RSA-1024":    rsa1024,
			"ECDSA P-224": selfSigned("p224", p224),
			"RSA-2048":    selfSigned("rsa2048", rsa2048),
			"ECDSA P-384": selfSigned("p384", p384),
		}
		crl = newStore(dir+"/crl.pem", ca.Cert)
		m = metrics.New(prometheus.NewRegistry())
	})

	DescribeTable("key",
		func(name string, approved bool) {
			mat := mats[name]
			_, svcErr := ServerConfig(config.Config{Cert: mat.cert, Key: mat.key, TLSMinVersion: tls.VersionTLS13}, crl, m)
			certPEM, err := os.ReadFile(mat.cert)
			Expect(err).NotTo(HaveOccurred())
			bundle := testpki.WriteFile(GinkgoTB(), dir, "bundle.pem", append(ca.CertPEM(), certPEM...))
			_, bundleErr := LoadTrustBundle(bundle)
			if approved || !fips140.Enabled() {
				Expect(svcErr).NotTo(HaveOccurred(), "%s (FIPS mode %t): service certificate", name, fips140.Enabled())
				Expect(bundleErr).NotTo(HaveOccurred(), "%s (FIPS mode %t): trust bundle", name, fips140.Enabled())
				return
			}
			cn := readCert(mat.cert).Subject.CommonName
			for what, c := range map[string]struct {
				err  error
				want []string
			}{
				"service certificate": {svcErr, []string{mat.cert, name, "FIPS"}},
				"trust bundle":        {bundleErr, []string{bundle, `"` + cn + `"`, name, "FIPS"}},
			} {
				Expect(c.err).To(HaveOccurred(), "%s %s: accepted in FIPS mode", name, what)
				for _, w := range c.want {
					Expect(c.err.Error()).To(ContainSubstring(w), "%s %s", name, what)
				}
			}
		},
		EntryDescription("%s"),
		Entry(nil, "RSA-1024", false),
		Entry(nil, "ECDSA P-224", false),
		Entry(nil, "RSA-2048", true),
		Entry(nil, "ECDSA P-384", true),
	)
})
