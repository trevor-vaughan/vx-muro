package main

import (
	"context"
	"crypto/fips140"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/testpki"
)

// The client offers vx-muro's default key exchange groups, or o.curves
// when set, and records the group each connection negotiated: the compare
// harness pins X25519 and reports what both backends really used.
var _ = ginkgo.Describe("client negotiated groups", ginkgo.Ordered, func() {
	var (
		dir    string
		server *httptest.Server
	)

	ginkgo.BeforeAll(func() {
		dir = ginkgo.GinkgoT().TempDir()
		pki := filepath.Join(dir, "pki")
		Expect(os.Mkdir(pki, 0o700)).To(Succeed())
		ca := testpki.NewCA(ginkgo.GinkgoTB(), "Test CA")
		testpki.WriteFile(ginkgo.GinkgoTB(), pki, "ca.pem", ca.CertPEM())
		for _, name := range []string{"compiler", "reader"} {
			l := ca.Leaf(ginkgo.GinkgoTB(), name)
			testpki.WriteFile(ginkgo.GinkgoTB(), pki, name+".pem", l.CertPEM)
			testpki.WriteFile(ginkgo.GinkgoTB(), pki, name+".key", l.KeyPEM)
		}
		server = httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		server.TLS = &tls.Config{Certificates: []tls.Certificate{ca.Leaf(ginkgo.GinkgoTB(), "server").TLS}}
		server.StartTLS()
		ginkgo.DeferCleanup(server.Close)
	})

	// x25519: FIPS mode refuses X25519 (see the `FIPS refusals` specs in
	// internal/config): no handshake, no group.
	ginkgo.DescribeTable("records the groups negotiated",
		func(curves []tls.CurveID, want []string, x25519 bool) {
			refused := x25519 && fips140.Enabled()
			o := options{dir: dir, url: server.URL, curves: curves}
			o.tlsDefaults()
			cl, err := newClient(o, 1)
			Expect(err).NotTo(HaveOccurred())
			Expect(cl.negotiatedGroups()).To(BeEmpty(), "groups before any connection")
			for _, hc := range []*http.Client{cl.compiler, cl.reader} {
				resp, err := hc.Get(server.URL)
				if refused {
					if err == nil {
						Expect(resp.Body.Close()).To(Succeed())
					}
					Expect(err).To(HaveOccurred(), "connection succeeded, want refusal in FIPS mode")
					Expect(err.Error()).To(ContainSubstring("no supported key exchange methods"))
					continue
				}
				Expect(err).NotTo(HaveOccurred())
				Expect(resp.Body.Close()).To(Succeed())
			}
			if refused {
				Expect(cl.negotiatedGroups()).To(BeEmpty(), "negotiated groups")
				return
			}
			Expect(cl.negotiatedGroups()).To(Equal(want), "negotiated groups")
		},
		ginkgo.Entry("defaults", nil, []string{"X25519MLKEM768"}, false),
		ginkgo.Entry("pinned", compareCurves, []string{"X25519"}, true),
	)
})

// compare and ceiling also wait for OpenVoxDB, and the error ends up in the
// run's summary, so it must not name one backend.
var _ = ginkgo.Describe("waitReady", func() {
	ginkgo.It("times out without naming a backend", func() {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
		ginkgo.DeferCleanup(srv.Close)
		c := &client{base: srv.URL, compiler: srv.Client()}
		err := c.waitReady(context.Background(), 100*time.Millisecond)
		Expect(err).To(MatchError(HavePrefix("server not ready after 100ms: ")))
	})
})
