package tlsauth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/metrics"
	"github.com/voxpupuli/vx-muro/internal/testpki"
)

func newStore(source string, trust ...*x509.Certificate) *CRLStore {
	s, err := NewCRLStore(source, time.Hour, "", trust, config.DefaultTLSGroups(), tls.VersionTLS13, metrics.New(prometheus.NewRegistry()), discard)
	Expect(err).NotTo(HaveOccurred())
	return s
}

// loadedStore returns a store at a file source that has loaded data.
func loadedStore(data []byte, trust ...*x509.Certificate) (*CRLStore, string) {
	path := testpki.WriteFile(GinkgoTB(), GinkgoTB().TempDir(), "crl.pem", data)
	s := newStore(path, trust...)
	Expect(s.Refresh(context.Background())).To(Succeed())
	return s, path
}

func wantStillRevoked(s *CRLStore, c, issuer *x509.Certificate) {
	r, err := s.Revoked(c, issuer)
	Expect(err).NotTo(HaveOccurred(), "last good set lost")
	Expect(r).To(BeTrue(), "last good set lost")
}

// crlWithoutAKI returns a PEM CRL signed by ca that carries no Authority
// Key Identifier, as older CAs issue. It has no CRL number either, so
// ThisUpdate orders it.
func crlWithoutAKI(ca *testpki.CA, thisUpdate time.Time, revoked ...*x509.Certificate) []byte {
	noSKI := *ca.Cert
	noSKI.SubjectKeyId = nil
	entries := make([]pkix.RevokedCertificate, len(revoked))
	for i, c := range revoked {
		entries[i] = pkix.RevokedCertificate{SerialNumber: c.SerialNumber, RevocationTime: thisUpdate}
	}
	der, err := noSKI.CreateCRL(rand.Reader, ca.Key, entries, thisUpdate, thisUpdate.Add(time.Hour))
	Expect(err).NotTo(HaveOccurred())
	crl, err := x509.ParseRevocationList(der)
	Expect(err).NotTo(HaveOccurred(), "CRL without AKI")
	Expect(crl.AuthorityKeyId).To(BeNil(), "CRL without AKI")
	return pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: der})
}

// crlWithExtensions returns a PEM CRL from ca issued at thisUpdate, with an
// AKI and a CRL number as every CA writes them, the extensions exts and the
// revoked entries.
func crlWithExtensions(ca *testpki.CA, thisUpdate time.Time, exts []pkix.Extension, revoked ...x509.RevocationListEntry) []byte {
	GinkgoHelper()
	der, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number: big.NewInt(thisUpdate.UnixNano()), ThisUpdate: thisUpdate, NextUpdate: thisUpdate.Add(time.Hour),
		RevokedCertificateEntries: revoked, ExtraExtensions: exts,
	}, ca.Cert, ca.Key)
	Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: der})
}

// selfSignedCA returns a self-signed CA named cn for key k with the given
// Subject Key Identifier.
func selfSignedCA(cn string, k *ecdsa.PrivateKey, ski []byte) *testpki.CA {
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		SubjectKeyId: ski}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, k.Public(), k)
	Expect(err).NotTo(HaveOccurred())
	c, err := x509.ParseCertificate(der)
	Expect(err).NotTo(HaveOccurred())
	return &testpki.CA{Cert: c, Key: k}
}

// startCRLServer starts a TLS server presenting a certificate from ca, for
// the lifetime of the spec.
func startCRLServer(ca *testpki.CA, h http.Handler, tune ...func(*tls.Config)) *httptest.Server {
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{ca.Leaf(GinkgoTB(), "puppet").TLS}}
	for _, f := range tune {
		f(srv.TLS)
	}
	srv.Config.ErrorLog = slog.NewLogLogger(discard.Handler(), slog.LevelError)
	srv.StartTLS()
	DeferCleanup(srv.Close)
	return srv
}

var _ = Describe("CRLStore", func() {
	DescribeTable("source schemes refused",
		func(src string) {
			ca := testpki.NewCA(GinkgoTB(), "ca")
			_, err := NewCRLStore(src, time.Hour, "", []*x509.Certificate{ca.Cert}, nil, tls.VersionTLS13, metrics.New(prometheus.NewRegistry()), discard)
			Expect(err).To(HaveOccurred(), "source %q accepted", src)
		},
		Entry("http", "http://ca.example.com/crl"),
		Entry("file", "file:///etc/crl.pem"),
		Entry("ftp", "ftp://x/crl"),
		Entry("empty", ""),
	)

	Describe("a CRL that is not the CA's", Ordered, func() {
		var (
			ca, forger *testpki.CA
			victim     testpki.Leaf
			dir        string
			s          *CRLStore
			bad        map[string][]byte
		)

		BeforeAll(func() {
			t := GinkgoTB()
			ca = testpki.NewCA(t, "Puppet CA: test")
			forger = testpki.NewCA(t, "Puppet CA: test") // same name, different key
			victim = ca.Leaf(t, "victim")
			now := time.Now()
			dir = t.TempDir()
			path := testpki.WriteFile(t, dir, "crl.pem", ca.CRL(t, now, now.Add(time.Hour), victim.Cert))
			s = newStore(path, ca.Cert)
			Expect(s.Refresh(context.Background())).To(Succeed())
			bad = map[string][]byte{
				"forged":    forger.CRL(t, now, now.Add(time.Hour)),
				"garbage":   []byte("-----BEGIN X509 CRL-----\nAAAA\n-----END X509 CRL-----\n"),
				"empty":     nil,
				"not a crl": ca.CertPEM(),
				"mixed":     append(ca.CRL(t, now, now.Add(time.Hour)), forger.CRL(t, now, now.Add(time.Hour))...),
			}
		})

		DescribeTable("is rejected and the last good set kept",
			func(name string) {
				testpki.WriteFile(GinkgoTB(), dir, "crl.pem", bad[name])
				Expect(s.Refresh(context.Background())).NotTo(Succeed(), "%s CRL accepted", name)
				wantStillRevoked(s, victim.Cert, ca.Cert)
			},
			EntryDescription("%s"),
			Entry(nil, "forged"),
			Entry(nil, "garbage"),
			Entry(nil, "empty"),
			Entry(nil, "not a crl"),
			Entry(nil, "mixed"),
		)
	})

	It("chain", func() {
		t := GinkgoTB()
		root := testpki.NewCA(t, "root")
		inter := root.Intermediate(t, "inter")
		leaf := inter.Leaf(t, "leaf")
		revokedLeaf := inter.Leaf(t, "gone")
		now := time.Now()
		dir := t.TempDir()
		rootCRL := root.CRL(t, now, now.Add(time.Hour))
		interCRL := inter.CRL(t, now, now.Add(time.Hour), revokedLeaf.Cert)

		path := testpki.WriteFile(t, dir, "crl.pem", append(append([]byte{}, interCRL...), rootCRL...))
		s := newStore(path, root.Cert, inter.Cert)
		Expect(s.Refresh(context.Background())).To(Succeed())
		chain := [][]*x509.Certificate{{leaf.Cert, inter.Cert, root.Cert}}
		Expect(checkChains(s, chain)).To(Succeed(), "good chain refused")
		Expect(checkChains(s, [][]*x509.Certificate{{revokedLeaf.Cert, inter.Cert, root.Cert}})).NotTo(Succeed(), "revoked leaf accepted")

		// Intermediate revoked by the root: every leaf under it is refused.
		testpki.WriteFile(t, dir, "crl.pem", append(root.CRL(t, now, now.Add(time.Hour), inter.Cert), interCRL...))
		Expect(s.Refresh(context.Background())).To(Succeed())
		Expect(checkChains(s, chain)).NotTo(Succeed(), "leaf under revoked intermediate accepted")

		// Only the root's CRL loaded: no CRL for the leaf's issuer fails closed.
		s = newStore(testpki.WriteFile(t, dir, "root-only.pem", rootCRL), root.Cert, inter.Cert)
		Expect(s.Refresh(context.Background())).To(Succeed())
		_, err := s.Revoked(leaf.Cert, inter.Cert)
		Expect(err).To(HaveOccurred(), "leaf with no CRL for its issuer was answered")
		Expect(checkChains(s, chain)).NotTo(Succeed(), "chain with no CRL for the leaf's issuer accepted")
	})

	It("fetches over HTTPS", func() {
		t := GinkgoTB()
		ca := testpki.NewCA(t, "ca")
		victim := ca.Leaf(t, "victim")
		now := time.Now()
		crlPEM := ca.CRL(t, now, now.Add(time.Hour), victim.Cert)
		var status atomic.Int32
		status.Store(http.StatusOK)
		srv := startCRLServer(ca, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(int(status.Load()))
			_, _ = w.Write(crlPEM)
		}))

		s := newStore(srv.URL+"/puppet-ca/v1/certificate_revocation_list/ca", ca.Cert)
		Expect(s.Refresh(context.Background())).To(Succeed())
		r, err := s.Revoked(victim.Cert, ca.Cert)
		Expect(err).NotTo(HaveOccurred())
		Expect(r).To(BeTrue())
		status.Store(http.StatusNotFound)
		Expect(s.Refresh(context.Background())).To(MatchError(ContainSubstring("404")), "404 response")

		// A server whose certificate the trust bundle does not cover is refused.
		other := testpki.NewCA(t, "other")
		s2 := newStore(srv.URL+"/crl", other.Cert)
		status.Store(http.StatusOK)
		Expect(s2.Refresh(context.Background())).NotTo(Succeed(), "CRL fetched from an untrusted server")
	})

	// The HTTPS CRL client offers the configured groups and refuses a server
	// below the configured minimum version.
	Describe("fetch negotiation", Ordered, func() {
		var (
			ca  *testpki.CA
			srv *httptest.Server
			got atomic.Value
		)

		BeforeAll(func() {
			t := GinkgoTB()
			ca = testpki.NewCA(t, "ca")
			now := time.Now()
			crlPEM := ca.CRL(t, now, now.Add(time.Hour))
			srv = startCRLServer(ca, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write(crlPEM)
			}), func(c *tls.Config) {
				c.VerifyConnection = func(cs tls.ConnectionState) error {
					got.Store(cs.CurveID)
					return nil
				}
			})
		})

		DescribeTable("negotiates the configured group",
			func(groups []tls.CurveID, want tls.CurveID) {
				s, err := NewCRLStore(srv.URL+"/crl", time.Hour, "", []*x509.Certificate{ca.Cert}, groups, tls.VersionTLS13, metrics.New(prometheus.NewRegistry()), discard)
				Expect(err).NotTo(HaveOccurred())
				got.Store(tls.CurveID(0))
				Expect(s.Refresh(context.Background())).To(Succeed())
				g := got.Load().(tls.CurveID)
				Expect(config.TLSGroupName(g)).To(Equal(config.TLSGroupName(want)), "groups %v: negotiated group", groups)
			},
			Entry("default groups", config.DefaultTLSGroups(), tls.X25519MLKEM768),
			Entry("SecP256r1MLKEM768 only", []tls.CurveID{tls.SecP256r1MLKEM768}, tls.SecP256r1MLKEM768),
		)

		It("refuses TLS 1.2 with minimum version 1.3", func() {
			old := startCRLServer(ca, srv.Config.Handler, func(c *tls.Config) { c.MaxVersion = tls.VersionTLS12 })
			s := newStore(old.URL+"/crl", ca.Cert)
			Expect(s.Refresh(context.Background())).NotTo(Succeed(), "CRL fetched over TLS 1.2 with minimum version 1.3")
		})

		// A tls_min_version below 1.2 is for legacy listener clients; the CRL
		// client never goes below 1.2.
		It("never goes below TLS 1.2", func() {
			legacy := startCRLServer(ca, srv.Config.Handler, func(c *tls.Config) {
				c.MinVersion = tls.VersionTLS10
				c.MaxVersion = tls.VersionTLS11
			})
			s, err := NewCRLStore(legacy.URL+"/crl", time.Hour, "", []*x509.Certificate{ca.Cert}, nil, tls.VersionTLS10, metrics.New(prometheus.NewRegistry()), discard)
			Expect(err).NotTo(HaveOccurred())
			Expect(s.Refresh(context.Background())).To(MatchError(ContainSubstring("protocol version")), "CRL over TLS 1.1 with tls_min_version 1.0")
		})
	})

	// With tls_min_version 1.2 the CRL client still fetches from a server that
	// speaks only TLS 1.2 (R1: outbound clients use max(tls_min_version, 1.2)),
	// over P-384, the classical group Go 1.27.5 prefers; with 1.3 it refuses
	// that server.
	It("fetches from a TLS 1.2 server", func() {
		ca := testpki.NewCA(GinkgoTB(), "ca")
		now := time.Now()
		crlPEM := ca.CRL(GinkgoTB(), now, now.Add(time.Hour))
		var version, group atomic.Value
		srv := startCRLServer(ca, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(crlPEM)
		}), func(c *tls.Config) {
			c.MaxVersion = tls.VersionTLS12
			c.VerifyConnection = func(cs tls.ConnectionState) error {
				version.Store(cs.Version)
				group.Store(cs.CurveID)
				return nil
			}
		})

		// Go 1.27.5 prefers P-384 over X25519 and P-256 for classical key exchange (GODEBUG tlsdemote256ecc).
		wantGroup := tls.CurveP384
		s, err := NewCRLStore(srv.URL+"/crl", time.Hour, "", []*x509.Certificate{ca.Cert}, config.DefaultTLSGroups(), tls.VersionTLS12, metrics.New(prometheus.NewRegistry()), discard)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Refresh(context.Background())).To(Succeed(), "tls_min_version 1.2 against a TLS 1.2 server")
		Expect(version.Load()).To(Equal(uint16(tls.VersionTLS12)), "negotiated version")
		Expect(group.Load()).To(Equal(wantGroup), "negotiated group, want %s", config.TLSGroupName(wantGroup))

		s, err = NewCRLStore(srv.URL+"/crl", time.Hour, "", []*x509.Certificate{ca.Cert}, config.DefaultTLSGroups(), tls.VersionTLS13, metrics.New(prometheus.NewRegistry()), discard)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Refresh(context.Background())).To(MatchError(ContainSubstring("protocol version")), "tls_min_version 1.3 against a TLS 1.2 server")
	})

	It("Run refreshes and notifies", func() {
		t := GinkgoTB()
		ca := testpki.NewCA(t, "ca")
		victim := ca.Leaf(t, "victim")
		now := time.Now()
		dir := t.TempDir()
		path := testpki.WriteFile(t, dir, "crl.pem", ca.CRL(t, now, now.Add(time.Hour)))
		s, err := NewCRLStore(path, 10*time.Millisecond, "", []*x509.Certificate{ca.Cert}, nil, tls.VersionTLS13, metrics.New(prometheus.NewRegistry()), discard)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Refresh(context.Background())).To(Succeed())
		testpki.WriteFile(t, dir, "crl.pem", ca.CRL(t, now, now.Add(time.Hour), victim.Cert))
		notified := make(chan struct{}, 1)
		ctx, cancel := context.WithCancel(context.Background())
		DeferCleanup(cancel)
		done := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			s.Run(ctx, func() {
				select {
				case notified <- struct{}{}:
				default:
				}
			})
			close(done)
		}()
		Eventually(notified).Should(Receive(), "Run never refreshed")
		cancel()
		Eventually(done).Should(BeClosed())
		r, err := s.Revoked(victim.Cert, ca.Cert)
		Expect(err).NotTo(HaveOccurred(), "Run did not load the new CRL")
		Expect(r).To(BeTrue(), "Run did not load the new CRL")
	})

	It("Run keeps the last good set through failures and recovers", func() {
		t := GinkgoTB()
		ca := testpki.NewCA(t, "ca")
		first, second := ca.Leaf(t, "first"), ca.Leaf(t, "second")
		now := time.Now()
		dir := t.TempDir()
		path := testpki.WriteFile(t, dir, "crl.pem", ca.CRL(t, now, now.Add(time.Hour), first.Cert))
		m := metrics.New(prometheus.NewRegistry())
		s, err := NewCRLStore(path, 10*time.Millisecond, "", []*x509.Certificate{ca.Cert}, nil, tls.VersionTLS13, m, discard)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Refresh(context.Background())).To(Succeed())
		testpki.WriteFile(t, dir, "crl.pem", []byte("not a CRL"))
		var refreshed atomic.Int32
		ctx, cancel := context.WithCancel(context.Background())
		DeferCleanup(cancel)
		done := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(done)
			s.Run(ctx, func() { refreshed.Add(1) })
		}()

		// Three failures: the loop has gone round at least twice since the first.
		Eventually(func() float64 { return testutil.ToFloat64(m.CRLRefreshFailures) }).Should(BeNumerically(">=", 3))
		Expect(refreshed.Load()).To(BeZero(), "onRefresh called after a failed refresh")
		Expect(s.Revoked(first.Cert, ca.Cert)).To(BeTrue(), "the last good CRL was dropped")
		Expect(s.Revoked(second.Cert, ca.Cert)).To(BeFalse())

		testpki.WriteFile(t, dir, "crl.pem", ca.CRL(t, now, now.Add(time.Hour), first.Cert, second.Cert))
		Eventually(refreshed.Load).Should(BeNumerically(">", 0), "Run never recovered")
		Expect(s.Revoked(second.Cert, ca.Cert)).To(BeTrue(), "Run did not load the new CRL")
		cancel()
		Eventually(done).Should(BeClosed())
	})

	It("truncated CRL rejected", func() {
		t := GinkgoTB()
		root := testpki.NewCA(t, "root")
		inter := root.Intermediate(t, "inter")
		victim := inter.Leaf(t, "victim")
		now := time.Now()
		rootCRL := root.CRL(t, now, now.Add(time.Hour))
		interCRL := inter.CRL(t, now, now.Add(time.Hour), victim.Cert)
		s, path := loadedStore(append(append([]byte{}, rootCRL...), interCRL...), root.Cert, inter.Cert)
		// A file read mid-rewrite: the second block is cut short.
		partial := append(append([]byte{}, rootCRL...), interCRL[:len(interCRL)/2]...)
		testpki.WriteFile(t, filepath.Dir(path), "crl.pem", partial)
		Expect(s.Refresh(context.Background())).NotTo(Succeed(), "truncated CRL file accepted")
		wantStillRevoked(s, victim.Cert, inter.Cert)
		// Refused on a first load too, where no earlier set masks it.
		Expect(newStore(path, root.Cert, inter.Cert).Refresh(context.Background())).To(MatchError(ContainSubstring("bytes after")), "truncated CRL file on first load")
		// Trailing whitespace after the last block is fine.
		testpki.WriteFile(t, filepath.Dir(path), "crl.pem", append(append(append([]byte{}, rootCRL...), interCRL...), "\n\n"...))
		Expect(s.Refresh(context.Background())).To(Succeed(), "trailing whitespace refused")
	})

	// pem.Decode passes over a block it cannot read and returns the next one,
	// so a damaged block ahead of a good one would vanish unnoticed.
	Describe("a damaged block", Ordered, func() {
		const begin, end = "-----BEGIN X509 CRL-----", "-----END X509 CRL-----"
		var (
			root, inter       *testpki.CA
			victim            testpki.Leaf
			rootCRL, interCRL []byte
		)

		BeforeAll(func() {
			t := GinkgoTB()
			root = testpki.NewCA(t, "root")
			inter = root.Intermediate(t, "inter")
			victim = inter.Leaf(t, "victim")
			now := time.Now()
			rootCRL = root.CRL(t, now, now.Add(time.Hour))
			interCRL = inter.CRL(t, now, now.Add(time.Hour), victim.Cert)
		})

		edit := func(crl []byte, old, new string) []byte {
			GinkgoHelper()
			out := bytes.Replace(crl, []byte(old), []byte(new), 1)
			Expect(out).NotTo(Equal(crl))
			return out
		}

		DescribeTable("refuses the file, keeping the last good set",
			func(damage func([]byte) []byte, at int) {
				blocks := [][]byte{rootCRL, interCRL, rootCRL}
				s, path := loadedStore(bytes.Join(blocks, nil), root.Cert, inter.Cert)
				blocks[at] = damage(blocks[at])
				testpki.WriteFile(GinkgoTB(), filepath.Dir(path), "crl.pem", bytes.Join(blocks, nil))
				Expect(s.Refresh(context.Background())).NotTo(Succeed(), "damaged CRL file accepted")
				wantStillRevoked(s, victim.Cert, inter.Cert)
				Expect(newStore(path, root.Cert, inter.Cert).Refresh(context.Background())).NotTo(Succeed(), "damaged CRL file accepted on first load")
			},
			Entry("bad base64, first", func(b []byte) []byte { return edit(b, begin+"\n", begin+"\n!") }, 0),
			Entry("bad base64, middle", func(b []byte) []byte { return edit(b, begin+"\n", begin+"\n!") }, 1),
			Entry("bad base64, last", func(b []byte) []byte { return edit(b, begin+"\n", begin+"\n!") }, 2),
			Entry("mismatched END line", func(b []byte) []byte { return edit(b, end, "-----END X509 CR-----") }, 1),
			Entry("no END line", func(b []byte) []byte { return edit(b, end+"\n", "") }, 1),
			Entry("damaged BEGIN line", func(b []byte) []byte { return edit(b, begin, begin[1:]) }, 1),
			Entry("indented BEGIN line", func(b []byte) []byte { return edit(b, begin, "  "+begin) }, 1),
			Entry("byte order mark before the first BEGIN line", func(b []byte) []byte { return edit(b, begin, "\ufeff"+begin) }, 0),
		)

		DescribeTable("leaves other files accepted",
			func(file func() []byte) {
				s, _ := loadedStore(file(), root.Cert, inter.Cert)
				wantStillRevoked(s, victim.Cert, inter.Cert)
			},
			Entry("text around the blocks", func() []byte {
				return bytes.Join([][]byte{[]byte("root CA\n"), rootCRL, []byte("-- intermediate --\n\n"), interCRL}, nil)
			}),
			Entry("CRLF line ends", func() []byte {
				return bytes.ReplaceAll(append(bytes.Clone(rootCRL), interCRL...), []byte("\n"), []byte("\r\n"))
			}),
			Entry("trailing spaces on the BEGIN and END lines", func() []byte {
				return edit(edit(append(bytes.Clone(interCRL), rootCRL...), begin, begin+" \t"), end, end+" ")
			}),
		)
	})

	// RFC 5280, 5.2 and 5.3: a CRL with a critical extension its reader does
	// not process must not be used to tell which certificates are revoked. A
	// delta or partitioned CRL taken for a full one would lift every
	// revocation it leaves out.
	Describe("extensions", func() {
		ext := func(critical bool, id ...int) []pkix.Extension {
			return []pkix.Extension{{Id: id, Critical: critical, Value: []byte{0x05, 0x00}}}
		}

		DescribeTable("a critical one it does not process refuses the CRL",
			func(oid string, crlExts, entryExts []pkix.Extension) {
				t := GinkgoTB()
				ca := testpki.NewCA(t, "ca")
				victim, other := ca.Leaf(t, "victim"), ca.Leaf(t, "other")
				now := time.Now()
				// Newer than the loaded CRL, and without its revocation.
				bad := crlWithExtensions(ca, now, crlExts,
					x509.RevocationListEntry{SerialNumber: other.Cert.SerialNumber, RevocationTime: now},
					x509.RevocationListEntry{SerialNumber: big.NewInt(1 << 40), RevocationTime: now, ExtraExtensions: entryExts})
				s, path := loadedStore(ca.CRL(t, now.Add(-time.Minute), now.Add(time.Hour), victim.Cert), ca.Cert)
				testpki.WriteFile(t, filepath.Dir(path), "crl.pem", bad)
				Expect(s.Refresh(context.Background())).To(MatchError(MatchRegexp(`critical .*\b`+regexp.QuoteMeta(oid)+`\b`)), "refresh")
				Expect(testutil.ToFloat64(s.m.CRLRefreshFailures)).To(Equal(1.0))
				wantStillRevoked(s, victim.Cert, ca.Cert)
				Expect(s.Revoked(other.Cert, ca.Cert)).To(BeFalse(), "the refused CRL is in use")

				first := newStore(path, ca.Cert)
				Expect(first.Refresh(context.Background())).To(MatchError(ContainSubstring(oid)), "first load")
				_, err := first.Revoked(victim.Cert, ca.Cert)
				Expect(err).To(HaveOccurred(), "answered from a refused CRL")
			},
			Entry("Delta CRL Indicator", "2.5.29.27", ext(true, 2, 5, 29, 27), nil),
			Entry("Issuing Distribution Point", "2.5.29.28", ext(true, 2, 5, 29, 28), nil),
			Entry("unknown", "1.2.3.4", ext(true, 1, 2, 3, 4), nil),
			Entry("after a non-critical one", "2.5.29.27", append(ext(false, 1, 2, 3, 4), ext(true, 2, 5, 29, 27)...), nil),
			Entry("Certificate Issuer of the last entry", "2.5.29.29", nil, ext(true, 2, 5, 29, 29)),
		)

		It("a delta CRL after a good one refuses the whole file", func() {
			t := GinkgoTB()
			root := testpki.NewCA(t, "root")
			inter := root.Intermediate(t, "inter")
			victim, other := inter.Leaf(t, "victim"), root.Leaf(t, "other")
			now := time.Now()
			s, path := loadedStore(append(root.CRL(t, now.Add(-time.Minute), now.Add(time.Hour)),
				inter.CRL(t, now.Add(-time.Minute), now.Add(time.Hour), victim.Cert)...), root.Cert, inter.Cert)
			// The root's newer CRL is good and revokes other.
			testpki.WriteFile(t, filepath.Dir(path), "crl.pem", append(root.CRL(t, now, now.Add(time.Hour), other.Cert),
				crlWithExtensions(inter, now, ext(true, 2, 5, 29, 27))...))
			Expect(s.Refresh(context.Background())).To(MatchError(ContainSubstring("2.5.29.27")), "refresh")
			wantStillRevoked(s, victim.Cert, inter.Cert)
			Expect(s.Revoked(other.Cert, root.Cert)).To(BeFalse(), "the good CRL of the refused file is in use")

			first := newStore(path, root.Cert, inter.Cert)
			Expect(first.Refresh(context.Background())).To(MatchError(ContainSubstring("2.5.29.27")), "first load")
			_, err := first.Revoked(other.Cert, root.Cert)
			Expect(err).To(HaveOccurred(), "answered from the good CRL of a refused file")
		})

		// Puppet's CAs write an AKI, a CRL number and, for each entry, a
		// reason, none of them critical.
		It("those of a Puppet CA, and unknown ones that are not critical, are accepted", func() {
			ca := testpki.NewCA(GinkgoTB(), "ca")
			victim := ca.Leaf(GinkgoTB(), "victim")
			now := time.Now()
			data := crlWithExtensions(ca, now, ext(false, 1, 2, 3, 4), x509.RevocationListEntry{SerialNumber: victim.Cert.SerialNumber,
				RevocationTime: now, ReasonCode: 1, ExtraExtensions: ext(false, 1, 2, 3, 5)})
			s, _ := loadedStore(data, ca.Cert)
			wantStillRevoked(s, victim.Cert, ca.Cert)
		})

		// load processes these, so they do no harm if a CA marks them critical.
		DescribeTable("a critical one it processes is accepted",
			func(id ...int) {
				Expect(unprocessedCritical(&x509.RevocationList{Extensions: ext(true, id...)})).To(Succeed())
			},
			Entry("Authority Key Identifier", 2, 5, 29, 35),
			Entry("CRL number", 2, 5, 29, 20),
		)
	})

	It("dropped issuer rejected", func() {
		t := GinkgoTB()
		root := testpki.NewCA(t, "root")
		inter := root.Intermediate(t, "inter")
		victim := inter.Leaf(t, "victim")
		now := time.Now()
		s, path := loadedStore(append(root.CRL(t, now, now.Add(time.Hour)), inter.CRL(t, now, now.Add(time.Hour), victim.Cert)...), root.Cert, inter.Cert)
		testpki.WriteFile(t, filepath.Dir(path), "crl.pem", root.CRL(t, now, now.Add(time.Hour)))
		Expect(s.Refresh(context.Background())).To(MatchError(ContainSubstring("inter")), "set without the intermediate's CRL")
		wantStillRevoked(s, victim.Cert, inter.Cert)
	})

	It("CRL rollback rejected", func() {
		t := GinkgoTB()
		ca := testpki.NewCA(t, "ca")
		victim := ca.Leaf(t, "victim")
		now := time.Now()
		older := ca.CRL(t, now.Add(-time.Hour), now.Add(time.Hour)) // lower CRL number
		newer := ca.CRL(t, now, now.Add(time.Hour), victim.Cert)
		s, path := loadedStore(newer, ca.Cert)
		testpki.WriteFile(t, filepath.Dir(path), "crl.pem", older)
		Expect(s.Refresh(context.Background())).To(MatchError(ContainSubstring("older")), "older CRL")
		wantStillRevoked(s, victim.Cert, ca.Cert)
		// The same CRL again (equal number) is accepted.
		testpki.WriteFile(t, filepath.Dir(path), "crl.pem", newer)
		Expect(s.Refresh(context.Background())).To(Succeed(), "same CRL refused")
		// Within one file the newer CRL of an issuer wins.
		testpki.WriteFile(t, filepath.Dir(path), "crl.pem", append(append([]byte{}, newer...), older...))
		Expect(s.Refresh(context.Background())).To(Succeed(), "file with both CRLs refused")
		wantStillRevoked(s, victim.Cert, ca.Cert)
	})

	Describe("olderThan", func() {
		now := time.Now()
		n := func(i int64) *big.Int { return big.NewInt(i) }
		DescribeTable("orders CRLs",
			func(a, b issuerCRL, want bool) {
				Expect(a.olderThan(b)).To(Equal(want))
			},
			Entry("lower number", issuerCRL{number: n(1), thisUpdate: now}, issuerCRL{number: n(2), thisUpdate: now.Add(-time.Hour)}, true),
			Entry("equal number", issuerCRL{number: n(2), thisUpdate: now}, issuerCRL{number: n(2), thisUpdate: now}, false),
			Entry("higher number", issuerCRL{number: n(3)}, issuerCRL{number: n(2)}, false),
			Entry("no number, earlier", issuerCRL{thisUpdate: now.Add(-time.Second)}, issuerCRL{number: n(2), thisUpdate: now}, true),
			Entry("no number, same time", issuerCRL{number: n(1), thisUpdate: now}, issuerCRL{thisUpdate: now}, false),
		)
	})

	It("redirect to HTTP refused", func() {
		ca := testpki.NewCA(GinkgoTB(), "ca")
		srv := startCRLServer(ca, http.RedirectHandler("http://127.0.0.1:1/crl", http.StatusFound))
		s := newStore(srv.URL+"/crl", ca.Cert)
		Expect(s.Refresh(context.Background())).To(MatchError(ContainSubstring("not https")), "redirect to http")
	})

	// Follows a relative redirect from a source with userinfo, then a redirect
	// to plain http whose target carries its own userinfo, path and query. The
	// refusal names only the target's scheme and host.
	It("redirect error shows scheme and host only", func() {
		ca := testpki.NewCA(GinkgoTB(), "ca")
		mux := http.NewServeMux()
		mux.Handle("/crl", http.RedirectHandler("hop?token=t0ken", http.StatusFound))
		mux.Handle("/hop", http.RedirectHandler("http://bob:pw0rd@127.0.0.1:1/s3cretpath?key=k3y#frag", http.StatusFound))
		srv := startCRLServer(ca, mux)
		s := newStore("https://alice:s3cret@"+strings.TrimPrefix(srv.URL, "https://")+"/crl", ca.Cert)
		err := s.Refresh(context.Background())
		Expect(err).To(MatchError(ContainSubstring("refusing CRL redirect to http://127.0.0.1:1: not https")), "redirect to http")
		for _, secret := range []string{"alice", "s3cret", "t0ken", "bob", "pw0rd", "s3cretpath", "k3y", "frag"} {
			Expect(err.Error()).NotTo(ContainSubstring(secret), "redirect error leaks %q", secret)
		}
	})

	It("redirect loop stopped", func() {
		ca := testpki.NewCA(GinkgoTB(), "ca")
		var hops atomic.Int32
		srv := startCRLServer(ca, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hops.Add(1)
			http.Redirect(w, r, "/crl", http.StatusFound)
		}))
		s := newStore(srv.URL+"/crl", ca.Cert)
		Expect(s.Refresh(context.Background())).To(MatchError(ContainSubstring("stopped after 10 CRL redirects")))
		Expect(hops.Load()).To(BeEquivalentTo(10), "requests made")
	})

	It("oversized CRL rejected and the last good set kept", func() {
		t := GinkgoTB()
		ca := testpki.NewCA(t, "ca")
		victim := ca.Leaf(t, "victim")
		now := time.Now()
		crl := ca.CRL(t, now, now.Add(time.Hour), victim.Cert)
		s, path := loadedStore(crl, ca.Cert)
		// Valid PEM then blank lines, so only the size can refuse it.
		padded := func(size int) []byte {
			return append(append([]byte{}, crl...), bytes.Repeat([]byte("\n"), size-len(crl))...)
		}
		testpki.WriteFile(t, filepath.Dir(path), "crl.pem", padded(maxCRLBytes))
		Expect(s.Refresh(context.Background())).To(Succeed(), "CRL at the cap")
		testpki.WriteFile(t, filepath.Dir(path), "crl.pem", padded(maxCRLBytes+1))
		Expect(s.Refresh(context.Background())).To(MatchError(ContainSubstring("larger than")), "CRL over the cap")
		wantStillRevoked(s, victim.Cert, ca.Cert)
	})

	// url.Parse reads part of the intended userinfo as the host here, so the
	// dial or certificate error would name it.
	DescribeTable("keeps a misread userinfo out of the fetch error",
		func(source string) {
			ca := testpki.NewCA(GinkgoTB(), "ca")
			err := newStore(source, ca.Cert).Refresh(context.Background())
			Expect(err).To(MatchError(ContainSubstring("<unparseable URL>")))
			for _, secret := range []string{"tok3n", "s3cret"} {
				Expect(err.Error()).NotTo(ContainSubstring(secret))
			}
		},
		Entry("a hash in a token", "https://tok3n.invalid#x@h/crl"),
		Entry("a question mark in the password", "https://tok3n.invalid:12?s3cret@h/crl"),
		Entry("an at sign and a question mark in the password", "https://user:p@tok3n.invalid?s3cret@h/crl"),
	)

	It("fetches from a URL with @ in its path and query", func() {
		ca := testpki.NewCA(GinkgoTB(), "ca")
		now := time.Now()
		crl := ca.CRL(GinkgoTB(), now, now.Add(time.Hour))
		var asked atomic.Value
		srv := startCRLServer(ca, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked.Store(r.URL.RequestURI())
			_, _ = w.Write(crl)
		}))
		Expect(newStore(srv.URL+"/p@th?as=a@b", ca.Cert).Refresh(context.Background())).To(Succeed())
		Expect(asked.Load()).To(Equal("/p@th?as=a@b"))
	})

	Describe("crl_source secrets in errors", Ordered, func() {
		var (
			ca  *testpki.CA
			srv *httptest.Server
		)
		secret := func(host string) string { return "https://alice:s3cret@" + host + "/crl?token=t0ken" }

		BeforeAll(func() {
			ca = testpki.NewCA(GinkgoTB(), "ca")
			srv = startCRLServer(ca, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusForbidden)
			}))
		})

		DescribeTable("are not leaked",
			func(failure func() error) {
				err := failure()
				Expect(err).To(HaveOccurred(), "expected an error")
				for _, leak := range []string{"alice", "s3cret", "t0ken"} {
					Expect(err.Error()).NotTo(ContainSubstring(leak), "error leaks crl_source secrets")
				}
			},
			Entry("reachable server answering 403", func() error {
				return newStore(secret(strings.TrimPrefix(srv.URL, "https://")), ca.Cert).Refresh(context.Background())
			}),
			Entry("unreachable server (dial error)", func() error {
				return newStore(secret("127.0.0.1:1"), ca.Cert).Refresh(context.Background())
			}),
			Entry("malformed URL", func() error {
				_, err := NewCRLStore("https://alice:s3cret@ca/%zz?token=t0ken", time.Hour, "", []*x509.Certificate{ca.Cert}, nil, tls.VersionTLS13, metrics.New(prometheus.NewRegistry()), discard)
				return err
			}),
			Entry("plain http scheme", func() error {
				_, err := NewCRLStore("http://alice:s3cret@ca/crl?token=t0ken", time.Hour, "", []*x509.Certificate{ca.Cert}, nil, tls.VersionTLS13, metrics.New(prometheus.NewRegistry()), discard)
				return err
			}),
		)
	})

	It("refresh metrics", func() {
		t := GinkgoTB()
		ca := testpki.NewCA(t, "ca")
		now := time.Now()
		dir := t.TempDir()
		path := testpki.WriteFile(t, dir, "crl.pem", ca.CRL(t, now, now.Add(time.Hour)))
		m := metrics.New(prometheus.NewRegistry())
		s, err := NewCRLStore(path, time.Hour, "", []*x509.Certificate{ca.Cert}, nil, tls.VersionTLS13, m, discard)
		Expect(err).NotTo(HaveOccurred())
		before := float64(time.Now().UnixNano()) / 1e9
		Expect(s.Refresh(context.Background())).To(Succeed())
		success := testutil.ToFloat64(m.CRLLastRefreshSuccess)
		Expect(success).To(BeNumerically(">=", before), "last refresh success is a unix time at or after the refresh began")
		Expect(success).To(BeNumerically("<=", float64(time.Now().UnixNano())/1e9), "last refresh success is a unix time not after now")
		Expect(testutil.ToFloat64(m.CRLRefreshFailures)).To(Equal(0.0), "failures after a good refresh")

		testpki.WriteFile(t, dir, "crl.pem", []byte("garbage"))
		for range 2 {
			Expect(s.Refresh(context.Background())).NotTo(Succeed(), "garbage CRL accepted")
		}
		Expect(testutil.ToFloat64(m.CRLRefreshFailures)).To(Equal(2.0), "failures")
		Expect(testutil.ToFloat64(m.CRLLastRefreshSuccess)).To(Equal(success), "last refresh success moved on failure")
	})

	// An unreachable source is when the loaded CRL goes stale, so the age and
	// stale gauges must move on a refresh that fails.
	It("turns stale and ages while refreshes fail", func() {
		t := GinkgoTB()
		ca := testpki.NewCA(t, "ca")
		now := time.Now()
		dir := t.TempDir()
		// X.509 times are whole seconds: two ahead is at least one.
		path := testpki.WriteFile(t, dir, "crl.pem", ca.CRL(t, now, now.Add(2*time.Second)))
		m := metrics.New(prometheus.NewRegistry())
		s, err := NewCRLStore(path, time.Hour, "", []*x509.Certificate{ca.Cert}, nil, tls.VersionTLS13, m, discard)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Refresh(context.Background())).To(Succeed())
		Expect(testutil.ToFloat64(m.CRLStale)).To(Equal(0.0), "stale before its next update")
		age := testutil.ToFloat64(m.CRLAge)
		Expect(os.Remove(path)).To(Succeed())

		Eventually(func(g Gomega) {
			g.Expect(s.Refresh(context.Background())).To(MatchError(os.ErrNotExist))
			g.Expect(testutil.ToFloat64(m.CRLStale)).To(Equal(1.0), "crl stale gauge")
		}).Should(Succeed())
		Expect(testutil.ToFloat64(m.CRLAge)).To(BeNumerically(">", age), "crl age gauge")
	})

	// Two trusted CAs share a subject but not a key (a re-keyed CA kept beside
	// its predecessor). Each keeps its own CRL, and a certificate is checked
	// against the CRL of the CA that issued it, so revoking a serial under one
	// does not touch the other's certificate with that serial.
	Describe("same subject, different key", Ordered, func() {
		var (
			ca1, ca2         *testpki.CA
			ok1, gone1       testpki.Leaf
			ok2, gone2       testpki.Leaf
			now              time.Time
			older2           []byte
			crl1, crl2       []byte
			sameSerialAs     func(*x509.Certificate) *x509.Certificate
			checkRevocations func(s *CRLStore)
		)

		BeforeAll(func() {
			t := GinkgoTB()
			ca1 = testpki.NewCA(t, "Puppet CA: test")
			ca2 = testpki.NewCA(t, "Puppet CA: test")
			ok1, gone1 = ca1.Leaf(t, "ok1"), ca1.Leaf(t, "gone1")
			ok2, gone2 = ca2.Leaf(t, "ok2"), ca2.Leaf(t, "gone2")
			// Each CA's CRL also lists the serial of the other CA's good leaf.
			sameSerialAs = func(c *x509.Certificate) *x509.Certificate { return &x509.Certificate{SerialNumber: c.SerialNumber} }
			now = time.Now()
			older2 = ca2.CRL(t, now.Add(-time.Hour), now.Add(time.Hour)) // lower CRL number than crl2
			crl1 = ca1.CRL(t, now, now.Add(time.Hour), gone1.Cert, sameSerialAs(ok2.Cert))
			crl2 = ca2.CRL(t, now, now.Add(time.Hour), gone2.Cert, sameSerialAs(ok1.Cert))
			checkRevocations = func(s *CRLStore) {
				for _, tt := range []struct {
					leaf    testpki.Leaf
					ca      *testpki.CA
					revoked bool
				}{{ok1, ca1, false}, {gone1, ca1, true}, {ok2, ca2, false}, {gone2, ca2, true}} {
					name := tt.leaf.Cert.Subject.CommonName
					r, err := s.Revoked(tt.leaf.Cert, tt.ca.Cert)
					Expect(err).NotTo(HaveOccurred(), name)
					Expect(r).To(Equal(tt.revoked), "%s: revoked", name)
					err = checkChains(s, [][]*x509.Certificate{{tt.leaf.Cert, tt.ca.Cert}})
					Expect(err != nil).To(Equal(tt.revoked), "%s: checkChains = %v, want refused=%v", name, err, tt.revoked)
				}
			}
		})

		DescribeTable("both with AKI",
			func(first, second *[]byte) {
				s, _ := loadedStore(append(append([]byte{}, *first...), *second...), ca1.Cert, ca2.Cert)
				checkRevocations(s)
			},
			Entry("ca1 first", &crl1, &crl2),
			Entry("ca2 first", &crl2, &crl1),
		)

		It("CRL without AKI maps by signature", func() {
			noAKI2 := crlWithoutAKI(ca2, now, gone2.Cert, sameSerialAs(ok1.Cert))
			s, _ := loadedStore(append(append([]byte{}, noAKI2...), crl1...), ca1.Cert, ca2.Cert)
			checkRevocations(s)
		})

		It("successor checks are per issuer", func() {
			t := GinkgoTB()
			s, path := loadedStore(append(append([]byte{}, crl1...), crl2...), ca1.Cert, ca2.Cert)
			// A set holding only ca1's CRL drops ca2, though the subject is the same.
			testpki.WriteFile(t, filepath.Dir(path), "crl.pem", ca1.CRL(t, now, now.Add(time.Hour), gone1.Cert))
			Expect(s.Refresh(context.Background())).To(MatchError(ContainSubstring("has no CRL for issuer")), "set without ca2's CRL")
			// A newer CRL for ca1 does not cover an older one for ca2.
			newer1 := ca1.CRL(t, now, now.Add(time.Hour), gone1.Cert)
			testpki.WriteFile(t, filepath.Dir(path), "crl.pem", append(append([]byte{}, newer1...), older2...))
			Expect(s.Refresh(context.Background())).To(MatchError(ContainSubstring("older")), "rolled-back ca2 CRL")
			checkRevocations(s)
		})

		It("a chain is checked against its actual issuer", func() {
			s, _ := loadedStore(crl1, ca1.Cert, ca2.Cert)
			// ca2 has no CRL: its leaves fail closed though ca1, same subject, has one.
			_, err := s.Revoked(ok2.Cert, ca2.Cert)
			Expect(err).To(HaveOccurred(), "ca2 leaf answered from ca1's CRL")
			Expect(checkChains(s, [][]*x509.Certificate{{ok2.Cert, ca2.Cert}})).NotTo(Succeed(), "ca2 chain accepted with only ca1's CRL")
			// A chain ending at a certificate that is not self-signed is
			// checked against the CRL of its issuer in the trust bundle, found
			// by key: ok1 (and only it) is under ca1.
			Expect(checkChains(s, [][]*x509.Certificate{{ok1.Cert}})).To(Succeed(), "ok1 alone, issuer from the trust bundle")
			Expect(checkChains(s, [][]*x509.Certificate{{gone1.Cert}})).NotTo(Succeed(), "gone1 alone accepted")
			Expect(checkChains(s, [][]*x509.Certificate{{ok2.Cert}})).NotTo(Succeed(), "ok2 alone answered from ca1's CRL")
			// No trusted issuer at all fails closed.
			stranger := testpki.NewCA(GinkgoTB(), "Puppet CA: test").Leaf(GinkgoTB(), "stranger")
			Expect(checkChains(s, [][]*x509.Certificate{{stranger.Cert}})).To(MatchError(ContainSubstring("no issuer")), "chain with no trusted issuer")
		})
	})

	// Two trusted certificates with the same subject and key identifier but
	// different keys (possible only when neither carries a Subject Key
	// Identifier) cannot keep separate CRLs, so the store refuses them rather
	// than merge their revocations.
	It("ambiguous trust bundle issuer refused", func() {
		noSKICA := func() *x509.Certificate {
			k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			Expect(err).NotTo(HaveOccurred())
			tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Old CA"},
				NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
			der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, k.Public(), k)
			Expect(err).NotTo(HaveOccurred())
			c, err := x509.ParseCertificate(der)
			Expect(err).NotTo(HaveOccurred(), "CA without SKI")
			Expect(c.SubjectKeyId).To(BeNil(), "CA without SKI")
			return c
		}
		a, b := noSKICA(), noSKICA()
		_, err := NewCRLStore("/crl.pem", time.Hour, "", []*x509.Certificate{a, b}, nil, tls.VersionTLS13, metrics.New(prometheus.NewRegistry()), discard)
		Expect(err).To(MatchError(ContainSubstring("Old CA")), "ambiguous trust bundle")
		// The same certificate twice is one issuer, not ambiguous.
		_, err = NewCRLStore("/crl.pem", time.Hour, "", []*x509.Certificate{a, a}, nil, tls.VersionTLS13, metrics.New(prometheus.NewRegistry()), discard)
		Expect(err).NotTo(HaveOccurred(), "duplicate certificate refused")
	})

	// Two trusted certificates with one subject and one key but different
	// Subject Key Identifiers are two identities. A CRL without an AKI
	// verifies against both, so which CA's certificates it covers is
	// ambiguous and the load is refused.
	It("CRL verifying against two identities refused", func() {
		t := GinkgoTB()
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		a := selfSignedCA("Puppet CA: test", k, []byte{1})
		b := selfSignedCA("Puppet CA: test", k, []byte{2})
		victim := &x509.Certificate{SerialNumber: big.NewInt(4242)}
		now := time.Now()
		// With AKI, each CRL maps to one identity.
		s, path := loadedStore(append(a.CRL(t, now, now.Add(time.Hour), victim), b.CRL(t, now, now.Add(time.Hour), victim)...), a.Cert, b.Cert)
		testpki.WriteFile(t, filepath.Dir(path), "crl.pem", crlWithoutAKI(a, now.Add(time.Minute)))
		Expect(s.Refresh(context.Background())).To(MatchError(ContainSubstring("more than one CA")), "CRL without AKI under two identities")
		wantStillRevoked(s, victim, a.Cert)
		wantStillRevoked(s, victim, b.Cert)
	})

	// A link certificate (subject and issuer both X, the new key signed by X's
	// old key) at the end of a chain is not self-signed, so it is checked
	// against the old CA's CRL rather than skipped as a trust anchor.
	It("link cert checked against the signer's CRL", func() {
		t := GinkgoTB()
		old := testpki.NewCA(t, "Puppet CA: test")
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(77),
			Subject: pkix.Name{CommonName: "Puppet CA: test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
			IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign},
			old.Cert, k.Public(), old.Key)
		Expect(err).NotTo(HaveOccurred())
		linkCert, err := x509.ParseCertificate(der)
		Expect(err).NotTo(HaveOccurred())
		Expect(bytes.Equal(linkCert.RawIssuer, linkCert.RawSubject)).To(BeTrue(), "link certificate is a same-name certificate")
		Expect(linkCert.CheckSignatureFrom(linkCert)).NotTo(Succeed(), "link certificate is not self-signed")
		link := &testpki.CA{Cert: linkCert, Key: k}
		leaf := link.Leaf(t, "leaf")
		chain := [][]*x509.Certificate{{leaf.Cert, linkCert}}
		now := time.Now()
		linkCRL := link.CRL(t, now, now.Add(time.Hour))

		s, path := loadedStore(append(old.CRL(t, now, now.Add(time.Hour)), linkCRL...), old.Cert, linkCert)
		Expect(checkChains(s, chain)).To(Succeed(), "good chain ending at the link certificate refused")
		testpki.WriteFile(t, filepath.Dir(path), "crl.pem", append(old.CRL(t, now, now.Add(time.Hour), linkCert), linkCRL...))
		Expect(s.Refresh(context.Background())).To(Succeed())
		Expect(checkChains(s, chain)).To(MatchError(ContainSubstring("revoked")), "chain ending at a revoked link certificate")
	})
})

var _ = Describe("CRLStore with ML-DSA", func() {
	// A CRL signed with ML-DSA-65 by an ML-DSA-65 CA revokes the compiler and
	// leaves the reader alone.
	It("CRL revokes", func() {
		e := newMLDSAEnv(true, func(e *env) []*x509.Certificate { return []*x509.Certificate{e.compiler.Cert} })
		e.wantRefused(e.compiler, revokedCert(compilerName))
		e.wantOK(e.reader, "/v1/hosts")
	})

	// An ML-DSA-65 CRL whose signature does not verify, tampered or from a
	// same-named CA with another key, is refused and the last good set stays.
	Describe("CRL with a bad signature", Ordered, func() {
		var (
			ca     *testpki.CA
			victim testpki.Leaf
			s      *CRLStore
			path   string
			bad    map[string][]byte
		)

		BeforeAll(func() {
			skipV1Module()
			t := GinkgoTB()
			ca = testpki.NewCA(t, "Puppet CA: test", testpki.MLDSA65())
			forger := testpki.NewCA(t, "Puppet CA: test", testpki.MLDSA65())
			victim = ca.Leaf(t, "victim")
			now := time.Now()
			s, path = loadedStore(ca.CRL(t, now, now.Add(time.Hour), victim.Cert), ca.Cert)
			block, _ := pem.Decode(ca.CRL(t, now.Add(time.Minute), now.Add(time.Hour)))
			der := bytes.Clone(block.Bytes)
			der[len(der)-1] ^= 0xff // the signature is the last field
			_, err := x509.ParseRevocationList(der)
			Expect(err).NotTo(HaveOccurred(), "tampered CRL no longer parses, so the signature check is not reached")
			bad = map[string][]byte{
				"tampered": pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: der}),
				"forged":   forger.CRL(t, now.Add(time.Minute), now.Add(time.Hour)),
			}
		})

		DescribeTable("is rejected",
			func(name string) {
				testpki.WriteFile(GinkgoTB(), filepath.Dir(path), "crl.pem", bad[name])
				Expect(s.Refresh(context.Background())).To(MatchError(ContainSubstring("not signed by a CA in the trust bundle")), "%s ML-DSA CRL", name)
				wantStillRevoked(s, victim.Cert, ca.Cert)
			},
			EntryDescription("%s"),
			Entry(nil, "tampered"),
			Entry(nil, "forged"),
		)
	})
})
