package graphapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/testenv"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// read serves GET path as certname and returns the response.
func (e *env) read(ctx context.Context, certname, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	cert := &x509.Certificate{Subject: pkix.Name{CommonName: certname}}
	r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}, VerifiedChains: [][]*x509.Certificate{{cert}}}
	w := httptest.NewRecorder()
	e.api.ServeHTTP(w, r)
	return w
}

var _ = Describe("the bounds on /v1 reads", func() {
	var (
		e    *env
		logs *bytes.Buffer
	)

	BeforeEach(func() {
		e = newEnv()
		logs = &bytes.Buffer{}
		e.api.log = slog.New(slog.NewTextHandler(logs, nil))
		e.catalog("h", []wire.Resource{rsrc("File", "/x", false)}, nil)
	})

	// fill takes every turn, as reads under way do.
	fill := func() {
		for range cap(e.api.reads) {
			e.api.reads <- struct{}{}
		}
	}

	DescribeTable("leave a read connection to the facts lookups of compiles",
		func(conns, want int) {
			a := New(e.st, e.idx, config.Config{MaxReadConnections: conns}, slog.New(slog.NewTextHandler(io.Discard, nil))).(*api)
			Expect(a.reads).To(HaveCap(want))
		},
		Entry("the default", 4, 3),
		Entry("two", 2, 1),
		Entry("the only one is shared", 1, 1),
	)

	It("refuse a read that gets no turn in time, saying when to retry", func() {
		fill()
		e.api.readWait = time.Millisecond

		w := e.read(context.Background(), "reader.example", "/v1/hosts/h")

		Expect(w.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(w.Header().Get("Retry-After")).To(Equal("5"))
		Expect(w.Body.String()).To(ContainSubstring("too many reads in progress"))
		Expect(logs.String()).To(And(ContainSubstring("level=WARN"), ContainSubstring("graph read refused: too many in progress"),
			ContainSubstring("sender=reader.example"), ContainSubstring("path=/v1/hosts/h")))
	})

	It("answer a waiting read once another ends", func() {
		fill()
		e.api.readWait = testenv.Patience
		done := make(chan int, 1)
		go func() { done <- e.read(context.Background(), "reader.example", "/v1/hosts/h").Code }()
		Consistently(done, "50ms").ShouldNot(Receive())

		<-e.api.reads

		Eventually(done, testenv.Patience).Should(Receive(Equal(http.StatusOK)))
	})

	It("stop waiting when the client goes away", func() {
		fill()
		e.api.readWait = testenv.Patience
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		w := e.read(ctx, "reader.example", "/v1/hosts/h")

		Expect(w.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(w.Header()).NotTo(HaveKey("Retry-After"))
		Expect(logs.String()).To(ContainSubstring("client went away during graph read"))
	})

	It("give the turn back whatever the answer", func() {
		for range cap(e.api.reads) + 1 {
			Expect(e.read(context.Background(), "r", "/v1/hosts/h").Code).To(Equal(http.StatusOK))
			Expect(e.read(context.Background(), "r", "/v1/hosts/none").Code).To(Equal(http.StatusNotFound))
			Expect(e.read(context.Background(), "r", "/v1/hosts?limit=x").Code).To(Equal(http.StatusBadRequest))
		}
		Expect(e.api.reads).To(BeEmpty())
	})

	It("do not hold up the root, which reads nothing", func() {
		fill()
		e.api.readWait = time.Millisecond

		Expect(e.read(context.Background(), "r", "/v1").Code).To(Equal(http.StatusOK))
	})

	It("end a read that takes too long", func() {
		e.api.readLimit = time.Nanosecond

		w := e.read(context.Background(), "reader.example", "/v1/hosts/h")

		Expect(w.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(w.Body.String()).To(ContainSubstring("was not answered within 1ns"))
		Expect(logs.String()).To(And(ContainSubstring("level=WARN"), ContainSubstring("graph read stopped: it took too long"),
			ContainSubstring("sender=reader.example"), ContainSubstring("path=/v1/hosts/h")))
		Expect(e.api.reads).To(BeEmpty())
	})

	It("log who read what, without the query", func() {
		Expect(e.read(context.Background(), "reader.example", "/v1/hosts?fact=secret&value=x").Code).To(Equal(http.StatusOK))

		Expect(logs.String()).To(And(ContainSubstring("level=INFO"), ContainSubstring(`msg="graph read"`),
			ContainSubstring("sender=reader.example"), ContainSubstring("path=/v1/hosts"), ContainSubstring("duration_seconds=")))
		Expect(logs.String()).NotTo(ContainSubstring("secret"))
	})
})
