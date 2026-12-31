package setup

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"

	"github.com/voxpupuli/vx-muro/internal/testenv"
)

// The real refusal text from openvox-server's ensure-subject-alt-names-allowed!.
const sanRefusal = "CSR 'vx-muro.example' contains extra subject alternative names (DNS:localhost), which are disallowed. " +
	"To allow subject alternative names, set allow-subject-alt-names to true in your ca.conf file. " +
	"Then restart the puppetserver and try signing this certificate again."

// fakeCA mimics the puppet-ca endpoints setup uses.
type fakeCA struct {
	mu        sync.Mutex
	putStatus int // non-zero: every CSR is refused with it and putBody, and not kept
	putBody   string
	csr       *x509.CertificateRequest // the request the CA holds, signed or not
	signAfter int                      // GETs answered 404 before the certificate is returned; <0 never signs
	getStatus int                      // non-zero: every certificate GET is answered with it
	reqStatus int                      // non-zero: every certificate_request GET is answered with it
	gets      int
	certBody  string // non-empty: every certificate GET is answered 200 with it
	wrongKey  bool
	noSAN     bool   // sign without the localhost SAN
	cn        string // override the signed subject CN
	caKey     *ecdsa.PrivateKey
	caCert    *x509.Certificate
	ctype     string
}

func (f *fakeCA) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/puppet-ca/v1/certificate_request/"):
		f.ctype = r.Header.Get("Content-Type")
		b, _ := io.ReadAll(r.Body)
		if f.putStatus != 0 {
			w.WriteHeader(f.putStatus)
			_, _ = io.WriteString(w, f.putBody) // a failed write shows up as a wrong response in the client under test
			return
		}
		block, _ := pem.Decode(b)
		f.csr, _ = x509.ParseCertificateRequest(block.Bytes)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/puppet-ca/v1/certificate_request/"):
		if f.reqStatus != 0 {
			http.Error(w, "CA says no", f.reqStatus)
			return
		}
		if f.csr == nil {
			http.Error(w, "Could not find certificate_request", http.StatusNotFound)
			return
		}
		_ = pem.Encode(w, &pem.Block{Type: "CERTIFICATE REQUEST", Bytes: f.csr.Raw}) // a failed write shows up as a wrong response in the client under test
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/puppet-ca/v1/certificate/"):
		f.gets++
		if f.getStatus != 0 {
			http.Error(w, "CA says no", f.getStatus)
			return
		}
		if f.certBody != "" {
			_, _ = io.WriteString(w, f.certBody) // a failed write shows up as a wrong response in the client under test
			return
		}
		if f.csr == nil || f.signAfter < 0 || f.gets <= f.signAfter {
			http.Error(w, "Could not find certificate", http.StatusNotFound)
			return
		}
		pub := f.csr.PublicKey
		if f.wrongKey {
			k, _ := ecdsa.GenerateKey(f.csr.PublicKey.(*ecdsa.PublicKey).Curve, rand.Reader)
			pub = k.Public()
		}
		f.initCA()
		cn, sans := f.csr.Subject.CommonName, f.csr.DNSNames
		if f.cn != "" {
			cn = f.cn
		}
		if f.noSAN {
			sans = []string{cn}
		}
		tpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: cn},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: sans}
		der, _ := x509.CreateCertificate(rand.Reader, tpl, f.caCert, pub, f.caKey)
		_ = pem.Encode(w, &pem.Block{Type: "CERTIFICATE", Bytes: der}) // a failed write shows up as a wrong response in the client under test
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeCA) initCA() {
	if f.caKey != nil {
		return
	}
	f.caKey, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, _ := x509.CreateCertificate(rand.Reader, tpl, tpl, f.caKey.Public(), f.caKey)
	f.caCert, _ = x509.ParseCertificate(der)
}

func (f *fakeCA) caPEM() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.initCA()
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.caCert.Raw})
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// opts returns Options for srv with the fake CA's bundle written as the trust bundle.
func opts(srv *httptest.Server, ca *fakeCA) Options {
	dir := filepath.Join(GinkgoT().TempDir(), "vx-muro")
	caFile := filepath.Join(GinkgoT().TempDir(), "ca.pem")
	Expect(os.WriteFile(caFile, ca.caPEM(), 0o644)).To(Succeed())
	return Options{CAURL: srv.URL, CACert: caFile, Certname: "vx-muro.example",
		CertPath: filepath.Join(dir, "vx-muro.pem"), KeyPath: filepath.Join(dir, "vx-muro.key"),
		PuppetDBConf: filepath.Join(GinkgoT().TempDir(), "puppetdb.conf"), ListenPort: "8081",
		Wait: testenv.Patience, PollInterval: 5 * time.Millisecond, HTTPTransport: srv.Client().Transport}
}

func run(o Options) (code int, out, errOut string) {
	var so, se bytes.Buffer
	code = Run(context.Background(), o, &so, &se)
	return code, so.String(), se.String()
}

func mode(p string) os.FileMode {
	st, err := os.Stat(p)
	Expect(err).NotTo(HaveOccurred())
	return st.Mode().Perm()
}

// serve starts srv's handler and stops it when the spec ends.
func serve(h http.Handler) *httptest.Server {
	srv := httptest.NewTLSServer(h)
	DeferCleanup(srv.Close)
	return srv
}

// writeKey puts a private key at o.KeyPath and returns the bytes written.
func writeKey(o Options, blockType string, der []byte) []byte {
	data := pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der})
	Expect(os.MkdirAll(filepath.Dir(o.KeyPath), 0o700)).To(Succeed())
	Expect(os.WriteFile(o.KeyPath, data, 0o600)).To(Succeed())
	return data
}

func newRSAKey() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	Expect(err).NotTo(HaveOccurred())
	return k
}

// writeCert puts a self-signed certificate for k at o.CertPath.
func writeCert(o Options, k *rsa.PrivateKey) {
	tpl := &x509.Certificate{SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: o.Certname}, NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, k.Public(), k)
	Expect(err).NotTo(HaveOccurred())
	Expect(os.MkdirAll(filepath.Dir(o.CertPath), 0o700)).To(Succeed())
	Expect(os.WriteFile(o.CertPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)).To(Succeed())
}

// leafTemplate is a certificate vx-muro can use, for a spec to break.
func leafTemplate(certname string) *x509.Certificate {
	return &x509.Certificate{SerialNumber: big.NewInt(4), Subject: pkix.Name{CommonName: certname},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{"localhost", certname}}
}

// writeIssuedCert puts a certificate for pub, signed by ca, at o.CertPath.
func writeIssuedCert(o Options, ca *fakeCA, tpl *x509.Certificate, pub crypto.PublicKey) {
	ca.caPEM() // makes the CA if nothing has yet
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca.caCert, pub, ca.caKey)
	Expect(err).NotTo(HaveOccurred())
	Expect(os.MkdirAll(filepath.Dir(o.CertPath), 0o700)).To(Succeed())
	Expect(os.WriteFile(o.CertPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)).To(Succeed())
}

// snapshot maps each entry of dir to its content, or its target for a symlink.
func snapshot(dir string) map[string]string {
	entries, err := os.ReadDir(dir)
	Expect(err).NotTo(HaveOccurred())
	files := map[string]string{}
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if e.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(p)
			Expect(err).NotTo(HaveOccurred())
			files[e.Name()] = "-> " + target
			continue
		}
		data, err := os.ReadFile(p)
		Expect(err).NotTo(HaveOccurred())
		files[e.Name()] = string(data)
	}
	return files
}

// validYAML is a config the loader accepts without Puppet.
const validYAML = "# Written by vx-muro setup\nsite: s\ncert: /c.pem\nkey: /c.key\ntrust_bundle: /ca.pem\ncrl_source: /crl.pem\nidentity_map:\n  a: compiler\n"

var _ = Describe("Run", func() {
	It("completes the happy path", func() {
		ca := &fakeCA{signAfter: 2}
		o := opts(serve(ca), ca)
		code, out, errOut := run(o)
		Expect(code).To(Equal(0), errOut)
		Expect(mode(o.KeyPath)).To(Equal(os.FileMode(0o600)))
		Expect(mode(o.CertPath)).To(Equal(os.FileMode(0o644)))
		Expect(mode(filepath.Dir(o.KeyPath))).To(Equal(os.FileMode(0o700)))
		// The temporary names the key and certificate were linked from are gone.
		Expect(snapshot(filepath.Dir(o.KeyPath))).To(And(HaveLen(2),
			HaveKey(filepath.Base(o.KeyPath)), HaveKey(filepath.Base(o.CertPath))))
		Expect(ca.ctype).To(Equal("text/plain"))
		Expect(ca.csr.Subject.CommonName).To(Equal(o.Certname))
		Expect(strings.Join(ca.csr.DNSNames, ",")).To(Equal("localhost," + o.Certname))
		for _, want := range []string{
			"[main]\nserver_urls = https://localhost:8081\n",
			"---\nserver:\n  facts:\n    terminus: puppetdb\n    cache: yaml\n",
			"storeconfigs = true\n", "storeconfigs_backend = puppetdb\n", "remove `puppetdb` from the `reports`",
		} {
			Expect(out).To(ContainSubstring(want))
		}
	})

	// A directory made for the key is an entry in its parent, which must be
	// synced too before the CSR leaves. A parent that can be written but not
	// read cannot be opened to sync it, which makes that sync observable.
	It("does not send the CSR while the key's new directory is not durable", func() {
		if os.Geteuid() == 0 {
			Skip("root opens a directory whatever its mode")
		}
		ca := &fakeCA{}
		o := opts(serve(ca), ca)
		parent := filepath.Join(GinkgoT().TempDir(), "parent")
		Expect(os.Mkdir(parent, 0o300)).To(Succeed())
		DeferCleanup(func() { Expect(os.Chmod(parent, 0o700)).To(Succeed()) })
		o.KeyPath = filepath.Join(parent, "a", "b", "key.pem")

		code, _, errOut := run(o)

		Expect(code).To(Equal(ExitError), errOut)
		Expect(errOut).To(ContainSubstring("open " + parent + ": permission denied"))
		Expect(ca.csr).To(BeNil(), "CSR sent")
		Expect(o.KeyPath).NotTo(BeAnExistingFile(), "key in place")

		// Nor on a retry: the first run must not leave a directory that
		// looks like one that was always there.
		code, _, errOut = run(o)
		Expect(code).To(Equal(ExitError), errOut)
		Expect(errOut).To(ContainSubstring("open " + parent + ": permission denied"))
		Expect(ca.csr).To(BeNil(), "CSR sent on a retry")
	})

	// Setup writes no key into a directory it cannot open, so there is no
	// entry of its own to make durable: a key an administrator put in a
	// directory that can only be traversed is used as it is.
	It("sends the CSR for an existing key whose directory it cannot open", func() {
		if os.Geteuid() == 0 {
			Skip("root opens a directory whatever its mode")
		}
		ca := &fakeCA{}
		o := opts(serve(ca), ca)
		o.CertPath = filepath.Join(GinkgoT().TempDir(), "cert.pem")
		writeKey(o, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(newRSAKey()))
		dir := filepath.Dir(o.KeyPath)
		Expect(os.Chmod(dir, 0o100)).To(Succeed())
		DeferCleanup(func() { Expect(os.Chmod(dir, 0o700)).To(Succeed()) })

		code, _, errOut := run(o)

		Expect(code).To(Equal(ExitOK), errOut)
		Expect(ca.csr).NotTo(BeNil(), "no CSR sent")
	})

	// The run that wrote the key may have failed to sync its directory. The
	// kernel resolves "link/.." through the link, so the key is read, while
	// the directory named by the cleaned path does not exist and cannot be
	// opened for a reason other than permission.
	It("does not send the CSR for an existing key whose directory it fails to sync", func() {
		ca := &fakeCA{}
		o := opts(serve(ca), ca)
		o.CertPath = filepath.Join(GinkgoT().TempDir(), "cert.pem")
		real, linked := GinkgoT().TempDir(), GinkgoT().TempDir()
		Expect(os.Mkdir(filepath.Join(real, "sub"), 0o700)).To(Succeed())
		Expect(os.Mkdir(filepath.Join(real, "keys"), 0o700)).To(Succeed())
		Expect(os.Symlink(filepath.Join(real, "sub"), filepath.Join(linked, "link"))).To(Succeed())
		o.KeyPath = filepath.Join(real, "keys", "key.pem")
		writeKey(o, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(newRSAKey()))
		o.KeyPath = linked + "/link/../keys/key.pem"

		code, _, errOut := run(o)

		Expect(code).To(Equal(ExitError), errOut)
		Expect(errOut).To(ContainSubstring("open " + filepath.Join(linked, "keys") + ": no such file or directory"))
		Expect(ca.csr).To(BeNil(), "CSR sent")
	})

	It("needs no read access to the parent of a directory that already exists", func() {
		ca := &fakeCA{}
		o := opts(serve(ca), ca)
		parent := filepath.Join(GinkgoT().TempDir(), "parent")
		Expect(os.MkdirAll(filepath.Join(parent, "keys"), 0o700)).To(Succeed())
		Expect(os.Chmod(parent, 0o300)).To(Succeed())
		DeferCleanup(func() { Expect(os.Chmod(parent, 0o700)).To(Succeed()) })
		o.KeyPath = filepath.Join(parent, "keys", "key.pem")

		code, _, errOut := run(o)

		Expect(code).To(Equal(ExitOK), errOut)
	})

	It("explains a rejected subject alternative name", func() {
		ca := &fakeCA{putStatus: 400, putBody: sanRefusal}
		code, out, errOut := run(opts(serve(ca), ca))
		Expect(code).To(Equal(ExitSANRefused), errOut)
		for _, want := range []string{"allow-subject-alt-names: true", "ca.conf", "restart puppetserver", "re-run `vx-muro setup`", "back to false and restart puppetserver again"} {
			Expect(errOut).To(ContainSubstring(want))
		}
		// The CA refuses the name to its own command too.
		Expect(errOut).NotTo(ContainSubstring("puppetserver ca generate"))
		Expect(out).To(BeEmpty(), "config printed despite refusal")
	})

	DescribeTable("a CA error that is not the SAN refusal",
		func(status int, body string) {
			ca := &fakeCA{putStatus: status, putBody: body}
			code, _, errOut := run(opts(serve(ca), ca))
			Expect(code).To(Equal(ExitError))
			Expect(errOut).To(ContainSubstring(fmt.Sprintf("CA rejected the CSR: HTTP %d: %s", status, body)))
			// Only a 400 can be the CA refusing the name.
			if status == http.StatusBadRequest {
				Expect(errOut).To(ContainSubstring("allow-subject-alt-names: true"))
			} else {
				Expect(errOut).NotTo(ContainSubstring("set `allow-subject-alt-names"))
			}
		},
		Entry("400 with another message", 400, "some other failure"),
		Entry("403 with the SAN message", 403, sanRefusal),
		Entry("500", 500, "boom"),
	)

	// Only a 404 means "not signed yet": anything else is the CA failing,
	// and must not end as ExitNotSigned asking the operator to sign.
	DescribeTable("a CA error while waiting for the certificate",
		func(status int) {
			ca := &fakeCA{getStatus: status}
			code, _, errOut := run(opts(serve(ca), ca))
			Expect(code).To(Equal(ExitError), errOut)
			Expect(errOut).To(ContainSubstring(fmt.Sprintf("HTTP %d: CA says no", status)))
			Expect(ca.gets).To(Equal(1), "polled again after an error")
		},
		Entry("403", http.StatusForbidden),
		Entry("500", http.StatusInternalServerError),
	)

	It("reports a transport error while fetching the certificate", func() {
		ca := &fakeCA{}
		o := opts(serve(ca), ca)
		trusted := o.HTTPTransport
		o.HTTPTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet {
				return nil, errors.New("connection lost")
			}
			return trusted.RoundTrip(r)
		})
		code, _, errOut := run(o)
		Expect(code).To(Equal(ExitError), errOut)
		Expect(errOut).To(And(ContainSubstring("fetching certificate"), ContainSubstring("connection lost")))
	})

	It("fails when include_catalog_edges is off", func() {
		ca := &fakeCA{}
		o := opts(serve(ca), ca)
		Expect(os.WriteFile(o.PuppetDBConf, []byte("[main]\nserver_urls = https://x:8081\ninclude_catalog_edges = false\n"), 0o644)).To(Succeed())
		code, out, errOut := run(o)
		Expect(code).To(Equal(ExitEdgesOff))
		Expect(out).To(BeEmpty())
		Expect(errOut).To(ContainSubstring("include_catalog_edges"))
		Expect(os.WriteFile(o.PuppetDBConf, []byte("[main]\ninclude_catalog_edges = true\n"), 0o644)).To(Succeed())
		code, _, errOut = run(o)
		Expect(code).To(Equal(0), "edges=true: %s", errOut)
	})

	It("fails on a puppetdb.conf it cannot read", func() {
		var hits atomic.Int32
		o := opts(serve(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) })), &fakeCA{})
		o.PuppetDBConf = GinkgoT().TempDir()
		code, out, errOut := run(o)
		Expect(code).To(Equal(ExitError), errOut)
		Expect(errOut).To(ContainSubstring("reading " + o.PuppetDBConf))
		Expect(out).To(BeEmpty())
		Expect(hits.Load()).To(BeZero(), "CA contacted")
	})

	It("fails when the configuration cannot be printed", func() {
		ca := &fakeCA{}
		stdout := gbytes.NewBuffer()
		Expect(stdout.Close()).To(Succeed()) // every write now fails
		var errOut bytes.Buffer
		code := Run(context.Background(), opts(serve(ca), ca), stdout, &errOut)
		Expect(code).To(Equal(ExitError), errOut.String())
		Expect(errOut.String()).To(ContainSubstring("writing configuration"))
	})

	It("exits 4 when the certificate is unsigned, then resumes", func() {
		ca := &fakeCA{signAfter: -1}
		o := opts(serve(ca), ca)
		o.Wait = 30 * time.Millisecond
		code, out, errOut := run(o)
		Expect(code).To(Equal(ExitNotSigned), errOut)
		Expect(out).To(BeEmpty())
		Expect(errOut).To(ContainSubstring("puppetserver ca sign --certname vx-muro.example"))
		// A stock CA refuses to sign it, and says why only in its own log.
		// Left on, the setting lets later requests carry extra names.
		for _, want := range []string{"allow-subject-alt-names: true", "ca.conf", "restart puppetserver",
			"back to false and restart puppetserver again"} {
			Expect(errOut).To(ContainSubstring(want))
		}
		Expect(o.CertPath).NotTo(BeAnExistingFile(), "cert written while unsigned")
		key1, _ := os.ReadFile(o.KeyPath)
		ca.mu.Lock()
		ca.signAfter, ca.putStatus, ca.putBody = 0, 400, "vx-muro.example already has a requested certificate; ignoring certificate request"
		ca.mu.Unlock()
		code, _, errOut = run(o)
		Expect(code).To(Equal(0), "resume: %s", errOut)
		key2, _ := os.ReadFile(o.KeyPath)
		Expect(key2).To(Equal(key1), "existing key was replaced")
	})

	// The operator has to sign while setup waits, so the command to run is
	// printed at the first answer that says "not signed", not at the end.
	It("says how to sign as soon as it starts to wait, and only once", func() {
		ca := &fakeCA{signAfter: -1}
		o := opts(serve(ca), ca)
		o.Wait = 100 * time.Millisecond
		var out, errOut bytes.Buffer
		var atSecondPoll string
		polls := 0
		trusted := o.HTTPTransport
		o.HTTPTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet {
				if polls++; polls == 2 {
					atSecondPoll = errOut.String()
				}
			}
			return trusted.RoundTrip(r)
		})

		Expect(Run(context.Background(), o, &out, &errOut)).To(Equal(ExitNotSigned), errOut.String())

		for _, want := range []string{"submitted but not signed yet", "puppetserver ca sign --certname vx-muro.example",
			"allow-subject-alt-names: true", "Waiting up to 100ms for it to be signed."} {
			Expect(atSecondPoll).To(ContainSubstring(want))
		}
		Expect(strings.Count(errOut.String(), "puppetserver ca sign")).To(Equal(1), errOut.String())
		Expect(errOut.String()).To(HaveSuffix("certificate for vx-muro.example was not signed within 100ms; once it is signed, re-run `vx-muro setup`.\n"))
	})

	It("prints the full instructions at the end when it does not wait", func() {
		ca := &fakeCA{signAfter: -1}
		o := opts(serve(ca), ca)
		o.Wait = 0

		code, _, errOut := run(o)

		Expect(code).To(Equal(ExitNotSigned), errOut)
		Expect(errOut).To(And(ContainSubstring("puppetserver ca sign --certname vx-muro.example\nthen re-run `vx-muro setup`.\n"),
			ContainSubstring("allow-subject-alt-names: true")))
		Expect(errOut).NotTo(ContainSubstring("Waiting"))
		Expect(errOut).NotTo(ContainSubstring("was not signed within"))
	})

	It("prints no sign instructions when the CA signs at once", func() {
		ca := &fakeCA{}
		code, _, errOut := run(opts(serve(ca), ca))
		Expect(code).To(Equal(ExitOK), errOut)
		Expect(errOut).NotTo(ContainSubstring("puppetserver ca sign"))
		Expect(errOut).NotTo(ContainSubstring("not signed"))
	})

	// Group bits are how systemd credentials and Kubernetes fsGroup give the
	// service its key, so only access by other users is worth a warning.
	DescribeTable("warns about a private key that other users can access",
		func(perm os.FileMode, symlink, warns bool) {
			ca := &fakeCA{}
			o := opts(serve(ca), ca)
			writeKey(o, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(newRSAKey()))
			Expect(os.Chmod(o.KeyPath, perm)).To(Succeed())
			if symlink {
				target := o.KeyPath
				o.KeyPath = filepath.Join(GinkgoT().TempDir(), "key.pem")
				Expect(os.Symlink(target, o.KeyPath)).To(Succeed())
			}

			// The first run requests a certificate, the second finds the pair.
			for range 2 {
				code, _, errOut := run(o)
				Expect(code).To(Equal(ExitOK), errOut)
				if warns {
					Expect(errOut).To(ContainSubstring(fmt.Sprintf("warning: private key %s is mode %04o, accessible to other users; run: chmod 0600 %s\n", o.KeyPath, perm, o.KeyPath)))
				} else {
					Expect(errOut).NotTo(ContainSubstring("warning:"))
				}
			}
		},
		Entry("world-readable", os.FileMode(0o644), false, true),
		Entry("readable by others only", os.FileMode(0o604), false, true),
		Entry("writable by others", os.FileMode(0o602), false, true),
		Entry("group-readable", os.FileMode(0o640), false, false),
		Entry("owner only", os.FileMode(0o400), false, false),
		Entry("a symlink to a world-readable key", os.FileMode(0o644), true, true),
		Entry("a symlink to a private key", os.FileMode(0o600), true, false),
	)

	// The CA's wording for a request it already has can change with any
	// release, so what it holds decides, not what it says.
	Describe("a CSR refused with a 400", func() {
		const refusal = "a certificate request by that name is on file"
		var (
			ca *fakeCA
			o  Options
		)
		// The CA holds a request for the key at o.KeyPath, and refuses another.
		BeforeEach(func() {
			ca = &fakeCA{signAfter: -1}
			o = opts(serve(ca), ca)
			o.Wait = 30 * time.Millisecond
			code, _, errOut := run(o)
			Expect(code).To(Equal(ExitNotSigned), errOut)
			ca.putStatus, ca.putBody = http.StatusBadRequest, refusal
		})

		It("continues when the CA holds a pending request for the key", func() {
			code, _, errOut := run(o)
			Expect(code).To(Equal(ExitNotSigned), errOut)
			Expect(errOut).To(ContainSubstring("puppetserver ca sign --certname vx-muro.example"))
		})

		It("continues when the CA holds a certificate for the key", func() {
			ca.signAfter = 0
			code, _, errOut := run(o)
			Expect(code).To(Equal(ExitOK), errOut)
			Expect(o.CertPath).To(BeAnExistingFile())
		})

		It("continues when the request is signed while setup asks for it", func() {
			trusted := o.HTTPTransport
			o.HTTPTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/certificate_request/") {
					ca.mu.Lock()
					ca.signAfter, ca.reqStatus = 0, http.StatusNotFound
					ca.mu.Unlock()
				}
				return trusted.RoundTrip(r)
			})
			code, _, errOut := run(o)
			Expect(code).To(Equal(ExitOK), errOut)
			Expect(o.CertPath).To(BeAnExistingFile())
		})

		DescribeTable("is refused when what the CA holds is for another key",
			func(signAfter int, held string) {
				ca.signAfter = signAfter
				Expect(os.Remove(o.KeyPath)).To(Succeed())
				code, out, errOut := run(o)
				Expect(code).To(Equal(ExitError), errOut)
				Expect(out).To(BeEmpty())
				Expect(errOut).To(And(ContainSubstring("HTTP 400: "+refusal), ContainSubstring("the "+held+" the CA holds"),
					ContainSubstring("puppetserver ca clean --certname vx-muro.example")))
				Expect(errOut).NotTo(ContainSubstring("allow-subject-alt-names"))
				Expect(o.CertPath).NotTo(BeAnExistingFile())
			},
			Entry("a pending request", -1, "certificate request"),
			Entry("a certificate", 0, "certificate"),
		)

		// The CA's words for a refused subject alternative name can change
		// too, so a refusal it holds nothing for names that remedy.
		It("suggests allow-subject-alt-names when the CA holds nothing by that name", func() {
			ca.csr = nil
			code, _, errOut := run(o)
			Expect(code).To(Equal(ExitError))
			Expect(errOut).To(HavePrefix("error: CA rejected the CSR: HTTP 400: " + refusal + "\n"))
			Expect(errOut).To(And(ContainSubstring("possible cause"), ContainSubstring("allow-subject-alt-names: true"),
				ContainSubstring("ca.conf"), ContainSubstring("re-run `vx-muro setup`"), ContainSubstring("back to false and restart puppetserver again")))
		})

		DescribeTable("is reported with the CA's failure to say what it holds",
			func(certStatus, reqStatus int) {
				ca.getStatus, ca.reqStatus = certStatus, reqStatus
				code, _, errOut := run(o)
				Expect(code).To(Equal(ExitError), errOut)
				Expect(errOut).To(And(ContainSubstring("HTTP 400: "+refusal), ContainSubstring("HTTP 503: CA says no")))
				Expect(errOut).NotTo(ContainSubstring("allow-subject-alt-names"))
			},
			Entry("certificate", http.StatusServiceUnavailable, 0),
			Entry("certificate_request", 0, http.StatusServiceUnavailable),
		)

		It("is reported when what the CA holds cannot be read", func() {
			trusted := o.HTTPTransport
			o.HTTPTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
				resp, err := trusted.RoundTrip(r)
				if err == nil && r.Method == http.MethodGet {
					Expect(resp.Body.Close()).To(Succeed())
					resp.StatusCode, resp.Body = http.StatusOK, io.NopCloser(strings.NewReader("not PEM"))
				}
				return resp, err
			})
			code, _, errOut := run(o)
			Expect(code).To(Equal(ExitError), errOut)
			Expect(errOut).To(And(ContainSubstring("HTTP 400: "+refusal), ContainSubstring("reading certificate: no PEM certificate or certificate request found")))
		})
	})

	It("skips the CA when the certificate matches the key", func() {
		ca := &fakeCA{}
		o := opts(serve(ca), ca)
		code, _, e := run(o)
		Expect(code).To(Equal(0), "first run: %s", e)
		ca.mu.Lock()
		ca.csr, ca.gets = nil, 0
		ca.mu.Unlock()
		code, out, errOut := run(o)
		Expect(code).To(Equal(0))
		Expect(errOut).To(Equal(fmt.Sprintf("certificate %s already matches key %s; nothing to request\n", o.CertPath, o.KeyPath)))
		Expect(ca.csr).To(BeNil(), "CA contacted")
		Expect(ca.gets).To(Equal(0))
		Expect(out).To(ContainSubstring("storeconfigs = true"))
	})

	DescribeTable("refuses to overwrite a file that is no usable key",
		func(content []byte) {
			ca := &fakeCA{}
			o := opts(serve(ca), ca)
			Expect(os.MkdirAll(filepath.Dir(o.KeyPath), 0o700)).To(Succeed())
			Expect(os.WriteFile(o.KeyPath, content, 0o600)).To(Succeed())
			code, _, errOut := run(o)
			Expect(code).To(Equal(ExitError))
			Expect(errOut).To(ContainSubstring("refusing to overwrite"))
			Expect(errOut).To(ContainSubstring("If --key names the wrong file, correct it; otherwise remove " + o.KeyPath))
			Expect(os.ReadFile(o.KeyPath)).To(Equal(content))
		},
		Entry("not PEM", []byte("not a key")),
		Entry("PEM that no key parser reads", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("cut short")})),
	)

	// `puppetserver ca generate` makes an RSA key.
	DescribeTable("accepts an existing key and its certificate without contacting the CA",
		func(blockType string, newKey func() (crypto.Signer, []byte)) {
			var hits atomic.Int32
			srv := serve(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
			ca := &fakeCA{}
			o := opts(srv, ca)
			o.WriteConfig = filepath.Join(GinkgoT().TempDir(), "vx-muro.yaml")
			o.ConfigYAML = []byte(validYAML)
			k, der := newKey()
			before := writeKey(o, blockType, der)
			writeIssuedCert(o, ca, leafTemplate(o.Certname), k.Public())
			code, out, errOut := run(o)
			Expect(code).To(Equal(ExitOK), errOut)
			Expect(errOut).To(ContainSubstring("already matches key"))
			Expect(errOut).NotTo(ContainSubstring("warning:"))
			Expect(out).To(ContainSubstring("storeconfigs = true"))
			Expect(o.WriteConfig).To(BeAnExistingFile())
			Expect(hits.Load()).To(BeZero(), "CA contacted")
			Expect(os.ReadFile(o.KeyPath)).To(Equal(before))
		},
		Entry("RSA PKCS#1", "RSA PRIVATE KEY", func() (crypto.Signer, []byte) {
			k := newRSAKey()
			return k, x509.MarshalPKCS1PrivateKey(k)
		}),
		Entry("RSA PKCS#8", "PRIVATE KEY", func() (crypto.Signer, []byte) {
			k := newRSAKey()
			der, err := x509.MarshalPKCS8PrivateKey(k)
			Expect(err).NotTo(HaveOccurred())
			return k, der
		}),
		Entry("ECDSA SEC1", "EC PRIVATE KEY", func() (crypto.Signer, []byte) {
			k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			Expect(err).NotTo(HaveOccurred())
			der, err := x509.MarshalECPrivateKey(k)
			Expect(err).NotTo(HaveOccurred())
			return k, der
		}),
	)

	// A pair copied by hand may work today, so it is warned about, not refused.
	DescribeTable("warns about an existing pair that does not pass the certificate checks",
		// breakIt spoils the options or the template and returns the issuing CA.
		// A certificate at fault comes with the way to replace it.
		func(breakIt func(o *Options, tpl *x509.Certificate, ca *fakeCA) *fakeCA, reason string, replace bool) {
			var hits atomic.Int32
			srv := serve(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
			ca := &fakeCA{}
			o := opts(srv, ca)
			o.WriteConfig = filepath.Join(GinkgoT().TempDir(), "vx-muro.yaml")
			o.ConfigYAML = []byte(validYAML)
			k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			Expect(err).NotTo(HaveOccurred())
			der, err := x509.MarshalPKCS8PrivateKey(k)
			Expect(err).NotTo(HaveOccurred())
			writeKey(o, "PRIVATE KEY", der)
			tpl := leafTemplate(o.Certname)
			issuer := breakIt(&o, tpl, ca)
			writeIssuedCert(o, issuer, tpl, k.Public())

			code, out, errOut := run(o)
			Expect(code).To(Equal(ExitOK), errOut)
			Expect(strings.Count(errOut, "warning:")).To(Equal(1), errOut)
			Expect(errOut).To(MatchRegexp(`(?m)^warning: certificate %s: .*%s.*; Puppet's connections to vx-muro can fail$`,
				regexp.QuoteMeta(o.CertPath), regexp.QuoteMeta(reason)))
			// The CA must accept the new request before the old certificate goes.
			remedy := And(MatchRegexp("(?s)allow-subject-alt-names: true.*restart puppetserver after changing it.*ca clean"), ContainSubstring("\n  puppetserver ca clean --certname vx-muro.example\n"), ContainSubstring("remove "+o.CertPath),
				ContainSubstring("re-run `vx-muro setup`"), ContainSubstring("restart vx-muro"), ContainSubstring("back to false and restart puppetserver again"))
			if !replace {
				remedy = Not(ContainSubstring("puppetserver ca clean"))
			}
			Expect(errOut).To(remedy)
			Expect(out).To(ContainSubstring("storeconfigs = true"))
			Expect(o.WriteConfig).To(BeAnExistingFile())
			Expect(hits.Load()).To(BeZero(), "CA contacted")
		},
		Entry("no localhost name", func(o *Options, tpl *x509.Certificate, ca *fakeCA) *fakeCA {
			tpl.DNSNames = []string{o.Certname}
			return ca
		}, "not valid for localhost", true),
		Entry("another certname", func(_ *Options, tpl *x509.Certificate, ca *fakeCA) *fakeCA {
			tpl.Subject.CommonName = "someone-else"
			return ca
		}, `subject CN "someone-else" is not "vx-muro.example"`, true),
		Entry("expired", func(_ *Options, tpl *x509.Certificate, ca *fakeCA) *fakeCA {
			tpl.NotBefore, tpl.NotAfter = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
			return ca
		}, "certificate has expired", true),
		Entry("another CA", func(*Options, *x509.Certificate, *fakeCA) *fakeCA {
			return &fakeCA{}
		}, "does not chain to the CA bundle", true),
		Entry("unreadable CA file", func(o *Options, _ *x509.Certificate, ca *fakeCA) *fakeCA {
			o.CACert = filepath.Join(GinkgoT().TempDir(), "absent.pem")
			return ca
		}, "reading CA certificate", false),
	)

	It("requests a certificate for an RSA key that has none", func() {
		ca := &fakeCA{}
		o := opts(serve(ca), ca)
		k := newRSAKey()
		writeKey(o, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(k))
		code, _, errOut := run(o)
		Expect(code).To(Equal(ExitOK), errOut)
		Expect(ca.csr.PublicKey).To(Equal(k.Public()), "CSR is not for the existing key")
		cert, err := loadCert(o.CertPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(cert.PublicKey).To(Equal(k.Public()))
	})

	// A file at CertPath that is not the certificate for the key may be
	// another service's: nothing is requested, created or written.
	DescribeTable("refuses a certificate path that holds something else, changing nothing",
		func(prepare func(o Options), reason string) {
			var hits atomic.Int32
			srv := serve(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
			o := opts(srv, &fakeCA{})
			o.WriteConfig = filepath.Join(GinkgoT().TempDir(), "vx-muro.yaml")
			o.ConfigYAML = []byte(validYAML)
			Expect(os.MkdirAll(filepath.Dir(o.CertPath), 0o700)).To(Succeed())
			prepare(o)
			before := snapshot(filepath.Dir(o.CertPath))

			code, out, errOut := run(o)

			Expect(code).To(Equal(ExitError), errOut)
			Expect(errOut).To(HavePrefix("error: "))
			for _, want := range []string{o.CertPath, o.KeyPath, reason, "Nothing was changed", "--cert", "--key",
				"remove " + o.CertPath, "puppetserver ca clean --certname vx-muro.example"} {
				Expect(errOut).To(ContainSubstring(want))
			}
			Expect(snapshot(filepath.Dir(o.CertPath))).To(Equal(before))
			Expect(hits.Load()).To(BeZero(), "CA contacted")
			Expect(out).To(BeEmpty())
			Expect(o.WriteConfig).NotTo(BeAnExistingFile())
		},
		Entry("a certificate for another key", func(o Options) {
			writeKey(o, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(newRSAKey()))
			writeCert(o, newRSAKey())
		}, "is not for the key"),
		Entry("a certificate with no key", func(o Options) {
			writeCert(o, newRSAKey())
		}, "there is no key"),
		Entry("a file that is no certificate, beside a key", func(o Options) {
			writeKey(o, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(newRSAKey()))
			Expect(os.WriteFile(o.CertPath, []byte("not a certificate"), 0o644)).To(Succeed())
		}, "cannot be read as a certificate"),
		Entry("a file that is no certificate, with no key", func(o Options) {
			Expect(os.WriteFile(o.CertPath, nil, 0o644)).To(Succeed())
		}, "cannot be read as a certificate"),
		Entry("a symlink to nothing", func(o Options) {
			Expect(os.Symlink(filepath.Join(filepath.Dir(o.CertPath), "absent"), o.CertPath)).To(Succeed())
		}, "cannot be read as a certificate"),
	)

	// Reading a dangling symlink finds no key, as before a key that appears
	// while setup runs, so publishing is what has to refuse.
	It("does not replace a symlink to nothing at the key path", func() {
		ca := &fakeCA{}
		o := opts(serve(ca), ca)
		target := filepath.Join(filepath.Dir(o.KeyPath), "absent")
		Expect(os.MkdirAll(filepath.Dir(o.KeyPath), 0o700)).To(Succeed())
		Expect(os.Symlink(target, o.KeyPath)).To(Succeed())

		code, out, errOut := run(o)

		Expect(code).To(Equal(ExitError), errOut)
		Expect(errOut).To(ContainSubstring(o.KeyPath + " appeared while setup ran, or is a symlink to nothing; not overwritten"))
		Expect(out).To(BeEmpty())
		Expect(snapshot(filepath.Dir(o.KeyPath))).To(Equal(map[string]string{filepath.Base(o.KeyPath): "-> " + target}))
	})

	It("does not replace a certificate that appears while it waits for the CA", func() {
		ca := &fakeCA{}
		o := opts(serve(ca), ca)
		trusted := o.HTTPTransport
		o.HTTPTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet {
				Expect(os.WriteFile(o.CertPath, []byte("someone else's"), 0o644)).To(Succeed())
			}
			return trusted.RoundTrip(r)
		})

		code, out, errOut := run(o)

		Expect(code).To(Equal(ExitError), errOut)
		Expect(errOut).To(ContainSubstring(o.CertPath + " appeared while setup ran; not overwritten"))
		Expect(out).To(BeEmpty())
		Expect(os.ReadFile(o.CertPath)).To(Equal([]byte("someone else's")))
		entries, err := os.ReadDir(filepath.Dir(o.CertPath))
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(HaveLen(2), "temp file left behind")
	})

	It("refuses a key that is neither ECDSA nor RSA and leaves it alone", func() {
		ca := &fakeCA{}
		o := opts(serve(ca), ca)
		_, k, err := ed25519.GenerateKey(rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		der, err := x509.MarshalPKCS8PrivateKey(k)
		Expect(err).NotTo(HaveOccurred())
		before := writeKey(o, "PRIVATE KEY", der)
		code, out, errOut := run(o)
		Expect(code).To(Equal(ExitError))
		Expect(out).To(BeEmpty())
		Expect(errOut).To(ContainSubstring("neither ECDSA nor RSA"))
		Expect(errOut).To(ContainSubstring("If --key names the wrong file, correct it; otherwise remove " + o.KeyPath))
		Expect(os.ReadFile(o.KeyPath)).To(Equal(before))
		Expect(ca.csr).To(BeNil(), "CA contacted")
	})

	It("rejects a certificate for another key", func() {
		ca := &fakeCA{wrongKey: true}
		o := opts(serve(ca), ca)
		code, out, errOut := run(o)
		Expect(code).To(Equal(ExitError))
		Expect(out).To(BeEmpty())
		Expect(errOut).To(ContainSubstring("does not match"))
		Expect(o.CertPath).NotTo(BeAnExistingFile(), "mismatched cert was written")
	})

	It("verifies the CA's TLS certificate", func() {
		ca := &fakeCA{}
		srv := httptest.NewTLSServer(ca)
		DeferCleanup(srv.Close)
		o := opts(srv, ca)
		o.HTTPTransport = nil

		o.CACert = filepath.Join(GinkgoT().TempDir(), "other.pem")
		otherKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		otherTpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "other"}, NotAfter: time.Now().Add(time.Hour)}
		otherDER, _ := x509.CreateCertificate(rand.Reader, otherTpl, otherTpl, otherKey.Public(), otherKey)
		Expect(os.WriteFile(o.CACert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: otherDER}), 0o644)).To(Succeed())
		code, _, errOut := run(o)
		Expect(code).To(Equal(ExitError), "untrusted CA")
		Expect(errOut).To(And(ContainSubstring("submitting CSR"), ContainSubstring("certificate signed by unknown authority")))
		Expect(ca.csr).To(BeNil(), "CSR sent to an untrusted CA")

		o.CACert = filepath.Join(GinkgoT().TempDir(), "ca.pem")
		Expect(os.WriteFile(o.CACert, append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), ca.caPEM()...), 0o644)).To(Succeed())
		code, _, e := run(o)
		Expect(code).To(Equal(0), "trusted CA: %s", e)
	})

	// Without TLS the CA is not verified, and anyone on the path could put
	// their own key in the request the operator is told to sign.
	DescribeTable("refuses a CA URL that is not https, whatever the transport",
		func(scheme string, injected bool) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
			DeferCleanup(srv.Close)
			o := opts(srv, &fakeCA{})
			o.CAURL = scheme + strings.TrimPrefix(srv.URL, "http")
			o.HTTPTransport = nil
			if injected {
				o.HTTPTransport = http.DefaultTransport
			}
			code, out, errOut := run(o)
			Expect(code).To(Equal(ExitError), errOut)
			Expect(out).To(BeEmpty())
			Expect(errOut).To(And(ContainSubstring("invalid CA URL"), ContainSubstring("https")))
			Expect(hits.Load()).To(BeZero(), "CA contacted")
		},
		Entry("http", "http", false),
		Entry("http with an injected transport", "http", true),
		Entry("another scheme", "ftp", false),
	)

	It("refuses a redirect from the CA to a URL that is not https", func() {
		var hits atomic.Int32
		plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
		DeferCleanup(plain.Close)
		srv := serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, plain.URL+r.URL.Path, http.StatusTemporaryRedirect)
		}))
		code, _, errOut := run(opts(srv, &fakeCA{}))
		Expect(code).To(Equal(ExitError), errOut)
		Expect(errOut).To(And(ContainSubstring("submitting CSR"), ContainSubstring("redirect"), ContainSubstring("https")))
		Expect(hits.Load()).To(BeZero(), "redirect followed")
	})

	It("follows a redirect to another https URL", func() {
		ca := &fakeCA{}
		target := serve(ca)
		front := serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
		}))
		code, _, errOut := run(opts(front, ca))
		Expect(code).To(Equal(ExitOK), errOut)
		Expect(ca.csr).NotTo(BeNil(), "no CSR received")
	})

	It("gives up on a CA that redirects in a loop", func() {
		var hits atomic.Int32
		srv := serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.Redirect(w, r, r.URL.Path, http.StatusTemporaryRedirect)
		}))
		code, _, errOut := run(opts(srv, &fakeCA{}))
		Expect(code).To(Equal(ExitError), errOut)
		Expect(errOut).To(ContainSubstring("stopped after 10 redirects"))
		Expect(hits.Load()).To(BeEquivalentTo(10))
	})

	// Puppet reads these files from its confdir, which is not always the
	// All-In-One one.
	It("names the Puppet files beside the puppetdb.conf in use", func() {
		ca := &fakeCA{}
		o := opts(serve(ca), ca)
		confdir := GinkgoT().TempDir()
		o.PuppetDBConf = filepath.Join(confdir, "puppetdb.conf")
		code, out, errOut := run(o)
		Expect(code).To(Equal(ExitOK), errOut)
		for _, name := range []string{"puppetdb.conf", "routes.yaml", "puppet.conf"} {
			Expect(out).To(MatchRegexp(`(?m)^# %s\b`, regexp.QuoteMeta(filepath.Join(confdir, name))))
		}
		Expect(out).NotTo(ContainSubstring("/etc/puppetlabs"))
	})

	It("refuses a certificate body that is no certificate", func() {
		ca := &fakeCA{certBody: "<html>proxy error</html>"}
		o := opts(serve(ca), ca)
		code, out, errOut := run(o)
		Expect(code).To(Equal(ExitError), errOut)
		Expect(out).To(BeEmpty())
		Expect(errOut).To(ContainSubstring("CA returned an unusable certificate: no PEM certificate found"))
		Expect(o.CertPath).NotTo(BeAnExistingFile(), "certificate was written")
	})

	It("stops polling when its context is cancelled", func() {
		ca := &fakeCA{signAfter: -1}
		o := opts(serve(ca), ca)
		o.Wait, o.PollInterval = 10*testenv.Patience, testenv.Patience
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		trusted := o.HTTPTransport
		// Cancels with the first "not signed yet" answer already read, so
		// that the wait between polls is what sees it.
		o.HTTPTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
			resp, err := trusted.RoundTrip(r)
			if err != nil || r.Method != http.MethodGet {
				return resp, err
			}
			body, err := io.ReadAll(resp.Body)
			if err := errors.Join(err, resp.Body.Close()); err != nil {
				return nil, err
			}
			resp.Body = io.NopCloser(bytes.NewReader(body))
			cancel()
			return resp, nil
		})
		var out, errOut bytes.Buffer
		Expect(Run(ctx, o, &out, &errOut)).To(Equal(ExitError), errOut.String())
		Expect(errOut.String()).To(HaveSuffix("for it to be signed.\nerror: context canceled\n"))
		Expect(out.String()).To(BeEmpty())
		Expect(o.CertPath).NotTo(BeAnExistingFile())
		Expect(ca.gets).To(Equal(1), "polled again after the cancellation")
	})

	// The CA client offers the configured groups and refuses a CA below the
	// configured minimum version.
	It("uses the configured TLS settings for the CA client", func() {
		start := func(maxVersion uint16, seen *atomic.Value) *httptest.Server {
			srv := httptest.NewUnstartedServer(&fakeCA{})
			srv.TLS = &tls.Config{MinVersion: tls.VersionTLS10, MaxVersion: maxVersion, VerifyConnection: func(cs tls.ConnectionState) error {
				seen.Store(cs.CurveID)
				return nil
			}}
			srv.Config.ErrorLog = log.New(io.Discard, "", 0)
			srv.StartTLS()
			DeferCleanup(srv.Close)
			return srv
		}
		trustServer := func(o *Options, srv *httptest.Server, ca *fakeCA) {
			o.CACert = filepath.Join(GinkgoT().TempDir(), "ca.pem")
			bundle := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), ca.caPEM()...)
			Expect(os.WriteFile(o.CACert, bundle, 0o644)).To(Succeed())
		}

		var seen atomic.Value
		srv := start(0, &seen)
		ca := srv.Config.Handler.(*fakeCA)
		o := opts(srv, ca)
		trustServer(&o, srv, ca)
		o.HTTPTransport, o.TLSGroups, o.TLSMinVersion = nil, []tls.CurveID{tls.SecP256r1MLKEM768}, tls.VersionTLS13
		code, _, e := run(o)
		Expect(code).To(Equal(ExitOK), e)
		Expect(seen.Load()).To(Equal(tls.SecP256r1MLKEM768), "negotiated group")

		var seen12 atomic.Value
		old := start(tls.VersionTLS12, &seen12)
		oca := old.Config.Handler.(*fakeCA)
		o = opts(old, oca)
		trustServer(&o, old, oca)
		o.HTTPTransport, o.TLSGroups, o.TLSMinVersion = nil, []tls.CurveID{tls.CurveP256}, tls.VersionTLS13
		code, _, e = run(o)
		Expect(code).To(Equal(ExitError), "TLS 1.2 CA with minimum 1.3: want a protocol version refusal; stderr %q", e)
		Expect(e).To(ContainSubstring("protocol version"))

		// tls_min_version 1.2 still reaches a CA that speaks only TLS 1.2 (R1),
		// over P-256, which FIPS mode also approves.
		o = opts(old, oca)
		trustServer(&o, old, oca)
		o.HTTPTransport, o.TLSGroups, o.TLSMinVersion = nil, []tls.CurveID{tls.CurveP256}, tls.VersionTLS12
		code, _, e = run(o)
		Expect(code).To(Equal(ExitOK), "TLS 1.2 CA with minimum 1.2; stderr %q", e)
		Expect(seen12.Load()).To(Equal(tls.CurveP256), "TLS 1.2 CA with minimum 1.2: negotiated group, want P-256")

		// A tls_min_version below 1.2 is for legacy listener clients; the CA
		// client never goes below 1.2.
		var seen11 atomic.Value
		legacy := start(tls.VersionTLS11, &seen11)
		lca := legacy.Config.Handler.(*fakeCA)
		o = opts(legacy, lca)
		trustServer(&o, legacy, lca)
		o.HTTPTransport, o.TLSGroups, o.TLSMinVersion = nil, []tls.CurveID{tls.CurveP256}, tls.VersionTLS10
		code, _, e = run(o)
		Expect(code).To(Equal(ExitError), "TLS 1.1 CA with minimum 1.0: want a protocol version refusal; stderr %q", e)
		Expect(e).To(ContainSubstring("protocol version"))
	})

	DescribeTable("refuses an unfit certificate",
		func(ca *fakeCA) {
			o := opts(serve(ca), ca)
			code, out, errOut := run(o)
			Expect(code).To(Equal(ExitError))
			Expect(out).To(BeEmpty())
			Expect(errOut).To(ContainSubstring("refusing the certificate"))
			Expect(o.CertPath).NotTo(BeAnExistingFile(), "certificate was written")
		},
		Entry("no localhost SAN", &fakeCA{noSAN: true}),
		Entry("wrong CN", &fakeCA{cn: "someone-else"}),
	)

	It("refuses a certificate from an untrusted CA", func() {
		ca := &fakeCA{}
		o := opts(serve(ca), ca)
		other := &fakeCA{}
		Expect(os.WriteFile(o.CACert, other.caPEM(), 0o644)).To(Succeed())
		code, _, errOut := run(o)
		Expect(code).To(Equal(ExitError))
		Expect(errOut).To(ContainSubstring("does not chain"))
	})

	It("rejects a bad certname without contacting the CA", func() {
		var hits atomic.Int32
		srv := serve(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
		for _, name := range []string{"../x", "A", "a?b", "a/b", "a#b", "a%2fb", "", ".", "..", ".a", "a.", ".a.b."} {
			o := opts(srv, &fakeCA{})
			o.Certname = name
			code, _, errOut := run(o)
			Expect(code).To(Equal(ExitError), "%q: %s", name, errOut)
			Expect(errOut).To(ContainSubstring("invalid certname"), "%q", name)
		}
		Expect(hits.Load()).To(BeZero(), "CA contacted")
	})

	DescribeTable("writes the config only on success",
		func(ca *fakeCA, want int) {
			o := opts(serve(ca), ca)
			o.Wait = 30 * time.Millisecond
			o.WriteConfig = filepath.Join(GinkgoT().TempDir(), "vx-muro.yaml")
			o.ConfigYAML = []byte(validYAML)
			code, _, errOut := run(o)
			Expect(code).To(Equal(want), errOut)
			if want == ExitOK {
				Expect(o.WriteConfig).To(BeAnExistingFile())
			} else {
				Expect(o.WriteConfig).NotTo(BeAnExistingFile())
			}
		},
		Entry("ok", &fakeCA{}, ExitOK),
		Entry("san refused", &fakeCA{putStatus: 400, putBody: sanRefusal}, ExitSANRefused),
		Entry("unsigned", &fakeCA{signAfter: -1}, ExitNotSigned),
	)

	It("reports an existing config instead of overwriting it", func() {
		ca := &fakeCA{}
		o := opts(serve(ca), ca)
		o.WriteConfig = filepath.Join(GinkgoT().TempDir(), "vx-muro.yaml")
		o.ConfigYAML = []byte(validYAML)
		Expect(os.WriteFile(o.WriteConfig, []byte("mine\n"), 0o600)).To(Succeed())
		code, _, errOut := run(o)
		Expect(code).To(Equal(ExitOK), errOut)
		Expect(errOut).To(ContainSubstring("exists; not overwritten"))
		got, _ := os.ReadFile(o.WriteConfig)
		Expect(string(got)).To(Equal("mine\n"), "overwritten")
	})

	It("fails on invalid config YAML", func() {
		ca := &fakeCA{}
		o := opts(serve(ca), ca)
		o.WriteConfig = filepath.Join(GinkgoT().TempDir(), "vx-muro.yaml")
		o.ConfigYAML = []byte("bogus: 1\n")
		code, _, errOut := run(o)
		Expect(code).To(Equal(ExitError))
		Expect(errOut).To(ContainSubstring("generated configuration is invalid, not written"))
		Expect(o.WriteConfig).NotTo(BeAnExistingFile())
	})
})

var _ = Describe("edgesDisabled", func() {
	DescribeTable("reads include_catalog_edges from [main]",
		func(conf string, want bool) { Expect(edgesDisabled([]byte(conf))).To(Equal(want)) },
		Entry("false", "[main]\ninclude_catalog_edges = false\n", true),
		Entry("FALSE with a comment", "[main]\ninclude_catalog_edges=FALSE ; no\n", true),
		Entry("true with a trailing comment", "[main]\ninclude_catalog_edges = true # false\n", false),
		Entry("commented out", "[main]\n# include_catalog_edges = false\n", false),
		Entry("another section", "[other]\ninclude_catalog_edges = false\n", false),
		Entry("main after another section", "[other]\nx = 1\n[main]\ninclude_catalog_edges = false\n", true),
		Entry("empty", "", false),
	)
})

var _ = Describe("WriteConfig", func() {
	It("creates an owner-only file", func() {
		path := filepath.Join(GinkgoT().TempDir(), "etc", "vx-muro.yaml")
		written, err := WriteConfig(path, []byte(validYAML))
		Expect(err).NotTo(HaveOccurred())
		Expect(written).To(BeTrue())
		got, _ := os.ReadFile(path)
		Expect(string(got)).To(Equal(validYAML))
		Expect(mode(path)).To(Equal(os.FileMode(0o600)))
		entries, _ := os.ReadDir(filepath.Dir(path))
		Expect(entries).To(HaveLen(1), "temp file left behind")
	})

	It("keeps an existing file", func() {
		path := filepath.Join(GinkgoT().TempDir(), "vx-muro.yaml")
		Expect(os.WriteFile(path, []byte("mine\n"), 0o640)).To(Succeed())
		written, err := WriteConfig(path, []byte(validYAML))
		Expect(err).NotTo(HaveOccurred())
		Expect(written).To(BeFalse())
		got, _ := os.ReadFile(path)
		Expect(string(got)).To(Equal("mine\n"))
		Expect(mode(path)).To(Equal(os.FileMode(0o640)))
	})

	It("refuses a symlink target", func() {
		dir := GinkgoT().TempDir()
		victim := filepath.Join(dir, "victim")
		for name, link := range map[string]string{"dangling": victim, "existing": filepath.Join(dir, "other")} {
			if name == "existing" {
				Expect(os.WriteFile(link, []byte("keep"), 0o600)).To(Succeed())
			}
			path := filepath.Join(dir, name+".yaml")
			Expect(os.Symlink(link, path)).To(Succeed())
			written, err := WriteConfig(path, []byte(validYAML))
			Expect(written).To(BeFalse(), name)
			Expect(errors.Is(err, ErrConfigSymlink)).To(BeTrue(), "%s: err=%v, want ErrConfigSymlink", name, err)
		}
		Expect(victim).NotTo(BeAnExistingFile(), "symlink was followed and its target created")
		got, _ := os.ReadFile(filepath.Join(dir, "other"))
		Expect(string(got)).To(Equal("keep"), "symlink target overwritten")
	})

	It("refuses an invalid config and leaves nothing behind", func() {
		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, "vx-muro.yaml")
		for name, data := range map[string]string{"unknown key": validYAML + "bogus: 1\n", "missing keys": "site: s\n", "not yaml": "{{{"} {
			written, err := WriteConfig(path, []byte(data))
			Expect(written).To(BeFalse(), name)
			Expect(err).To(HaveOccurred(), name)
		}
		entries, _ := os.ReadDir(dir)
		Expect(entries).To(BeEmpty(), "files left behind")
	})

	It("writes nothing while a new directory is not durable", func() {
		if os.Geteuid() == 0 {
			Skip("root opens a directory whatever its mode")
		}
		parent := filepath.Join(GinkgoT().TempDir(), "parent")
		Expect(os.Mkdir(parent, 0o300)).To(Succeed())
		DeferCleanup(func() { Expect(os.Chmod(parent, 0o700)).To(Succeed()) })
		path := filepath.Join(parent, "etc", "vx-muro.yaml")
		for range 2 { // and not on a retry
			written, err := WriteConfig(path, []byte(validYAML))
			Expect(written).To(BeFalse())
			Expect(err).To(MatchError(ContainSubstring("open " + parent + ": permission denied")))
			Expect(path).NotTo(BeAnExistingFile())
		}
	})

	It("writes nothing into a directory it could not sync", func() {
		if os.Geteuid() == 0 {
			Skip("root opens a directory whatever its mode")
		}
		dir := filepath.Join(GinkgoT().TempDir(), "etc")
		Expect(os.Mkdir(dir, 0o300)).To(Succeed())
		DeferCleanup(func() { Expect(os.Chmod(dir, 0o700)).To(Succeed()) })
		path := filepath.Join(dir, "vx-muro.yaml")
		written, err := WriteConfig(path, []byte(validYAML))
		Expect(written).To(BeFalse())
		Expect(err).To(MatchError(ContainSubstring("open " + dir + ": permission denied")))
		Expect(path).NotTo(BeAnExistingFile())
	})

	It("fails when the directory cannot be made", func() {
		blocker := filepath.Join(GinkgoT().TempDir(), "file")
		Expect(os.WriteFile(blocker, nil, 0o600)).To(Succeed())
		written, err := WriteConfig(filepath.Join(blocker, "vx-muro.yaml"), []byte(validYAML))
		Expect(written).To(BeFalse())
		Expect(err).To(HaveOccurred())
	})

	It("refuses a non-regular target", func() {
		dir := GinkgoT().TempDir()
		fifo := filepath.Join(dir, "fifo")
		Expect(syscall.Mkfifo(fifo, 0o600)).To(Succeed())
		for name, path := range map[string]string{"directory": GinkgoT().TempDir(), "fifo": fifo} {
			written, err := WriteConfig(path, []byte(validYAML))
			Expect(written).To(BeFalse(), name)
			Expect(errors.Is(err, ErrConfigNotRegular)).To(BeTrue(), "%s: err=%v, want ErrConfigNotRegular", name, err)
		}
	})
})
